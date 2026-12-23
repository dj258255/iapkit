package io.github.dj258255.iapkit;

import java.time.Instant;
import java.time.LocalDate;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.function.BooleanSupplier;

/**
 * 회계 장부(분개장, 마이그레이션 009, Go판 journal.go). 거래 원장(iap_purchases, iap_withdrawn_purchases)을 읽어 돈의 흐름을 차변·대변으로 적는다.
 * 채우기는 멱등이다(분개마다 event_key가 UNIQUE). 키는 Go판과 같아서 두 판이 한 DB를 써도 한 번만 적힌다.
 *
 * <ul>
 *   <li>purchase: 차변 store_receivable P / 대변 deferred_revenue(한 번 사는 상품은 기본 revenue) P−V, vat_payable V</li>
 *   <li>fee: 차변 store_fee F, input_vat FV / 대변 store_receivable F+FV</li>
 *   <li>refund: 그 거래의 분개 잔액을 모두 되돌린다(인식한 매출은 refunds)</li>
 *   <li>reversal: 환불이 되돌려지면(애플) 그 환불 분개를 뒤집는다</li>
 *   <li>recognition: {@link IapRecognition}</li>
 * </ul>
 */
class IapJournal {
    /** 채우기 한 쪽의 줄 수 */
    static final int BATCH = 500;
    static final Set<String> ACCOUNTS = Set.of("store_receivable", "deferred_revenue", "vat_payable", "revenue", "refunds",
            "store_fee", "cash", "fx_difference", "adjustment", "input_vat");
    /** 계정의 성격(잔액이 보통 서는 쪽). 보여 주기만 한다. 잔액의 부호는 늘 차변 − 대변이다 */
    static final Map<String, String> NORMAL = Map.of("store_receivable", "debit", "cash", "debit", "store_fee", "debit", "refunds", "debit",
            "fx_difference", "debit", "adjustment", "debit", "input_vat", "debit", "deferred_revenue", "credit", "vat_payable", "credit", "revenue", "credit");

    /** 장부가 읽는 거래: 원장과 탈퇴 보관 테이블 */
    static final String SOURCE = """
            (SELECT id, route, transaction_id, product_id, kind, env, state, country, currency, price_milli, purchased_at, revoked_at, refund_milli_percent, created_at, updated_at FROM iap_purchases
            UNION ALL SELECT id, route, transaction_id, product_id, kind, env, state, country, currency, price_milli, purchased_at, revoked_at, refund_milli_percent, created_at, updated_at FROM iap_withdrawn_purchases)""";
    /** 장부에 적을 수 있는 거래: 운영 거래, 가격이 양수, 통화를 앎 */
    static final String POSTABLE = "src.env = 'production' AND src.price_milli > 0 AND src.currency IS NOT NULL";
    private static final String ROW_COLS = "src.id, src.route, src.transaction_id, src.product_id, src.kind, src.state, src.country, src.currency, src.price_milli, src.purchased_at, src.revoked_at, coalesce(src.refund_milli_percent, 0)";
    static final String HAS_PURCHASE = "EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'purchase:' || src.route || ':' || src.transaction_id)";
    static final String OPEN_REFUND = "EXISTS (SELECT 1 FROM iap_journal r WHERE r.route = src.route AND r.transaction_id = src.transaction_id AND r.kind = 'refund'"
            + " AND NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id))";

    /** 되돌려야 할 환불 분개가 있는 거래: 거래가 다시 paid이거나, 애플의 환불 비율이 분개에 적은 것(메모)과 다르다(Go의 iapStaleRefund) */
    static final String STALE_REFUND = "((src.state = 'paid' OR (src.state = 'revoked' AND src.route = 'apple')) AND EXISTS (SELECT 1 FROM iap_journal r"
            + " WHERE r.route = src.route AND r.transaction_id = src.transaction_id AND r.kind = 'refund'"
            + " AND NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id)"
            + " AND (src.state = 'paid' OR coalesce(r.memo, '') <> coalesce('partial refund ' || src.refund_milli_percent || '/100000', ''))))";

    /** 원장의 거래 한 줄. partial은 일부만 환불된 비율(1000분의 1퍼센트), 0이면 전액 환불이거나 환불이 아니다 */
    record Row(long id, String route, String txn, String productId, String kind, String state, String country, String currency, long price,
               Instant purchasedAt, Instant revokedAt, int partial) {}

    /** 분개의 줄 하나. debit과 credit 중 하나만 양수다 */
    record Line(String account, long debit, long credit) {
        static Line debit(String account, long amount) { return new Line(account, amount, 0); }

        static Line credit(String account, long amount) { return new Line(account, 0, amount); }
    }

    /** 넣을 분개 하나. 빈 문자열 칸은 NULL로 들어간다 */
    static final class Entry {
        final String key, kind;
        String route = "", txn = "", productId = "", purchaseKind = "", country = "", currency = "";
        Instant occurredAt;
        /** 원장 줄 번호. 오류 문구는 키 대신 이 번호로 거래를 가리킨다(없으면 0) */
        long rowId;
        long reversesId;
        String basis = "", memo = "", actor = "";
        List<Line> lines = List.of();
        /** 발생 시각의 달이 닫혀 있으면 다른 달로 옮기지 않고 거절한다(사람이 적는 조정 분개) */
        boolean strict;

        Entry(String key, String kind) {
            this.key = key;
            this.kind = kind;
        }

        void of(Row r) {
            rowId = r.id();
            route = r.route();
            txn = r.txn();
            productId = r.productId();
            purchaseKind = r.kind();
            country = r.country();
            currency = r.currency();
        }
    }

    /** 채우기 한 번의 결과. feeNext·feeDone은 수수료 단계가 끝까지 본 자리와 후보를 다 봤는지 */
    static final class Fill {
        int purchases, fees, refunds, reversals, recognitions, failed;
        long feeNext;
        boolean feeDone;
        RuntimeException error; // 첫 실패

        int posted() { return purchases + fees + refunds + reversals + recognitions; }
    }

    private final IapBooks books;
    IapRecognition recognition;

    IapJournal(IapBooks books) { this.books = books; }

    static String purchaseKey(String route, String txn) { return "purchase:" + route + ":" + txn; }

    static String feeKey(String route, String txn) { return "fee:" + route + ":" + txn; }

    static IapApiException periodClosed() {
        return IapService.api(409, "ledger_period_closed", "닫힌 달이에요. 그 달을 다시 열거나 열린 달에 적어 주세요");
    }

    /**
     * 분개를 넣을 달. 원래 달이 열려 있으면 그 달, 닫혀 있으면 그 뒤의 가장 이른 열린 달이다. 가장 늦은 닫힌 달보다 앞선 달에는
     * (달 줄이 없는 빈 달도) 넣지 않는다. 고른 달 줄은 FOR SHARE로 잠가 마감이 커밋까지 기다리게 한다
     */
    private LocalDate openPeriod(LocalDate p) {
        books.sql.query("SELECT pg_advisory_xact_lock_shared(hashtextextended('iapkit.ledger.periods', 0))", (rs, i) -> 0);
        LocalDate lastClosed = books.sql.first("SELECT max(period) FROM iap_periods WHERE state = 'closed'", (rs, i) -> rs.getObject(1, LocalDate.class));
        if (lastClosed != null && !p.isAfter(lastClosed)) p = lastClosed.plusMonths(1);
        for (int i = 0; i < 1200; i++) {
            books.sql.update("INSERT INTO iap_periods (period) VALUES (?) ON CONFLICT DO NOTHING", p);
            String state = books.sql.first("SELECT state FROM iap_periods WHERE period=? FOR SHARE", (rs, n) -> rs.getString(1), p);
            if ("open".equals(state)) return p;
            p = p.plusMonths(1);
        }
        throw new IllegalStateException("iap journal: no open period after " + p);
    }

    /** 오류 문구에 event_key를 넣지 않는다(키에 거래 ID나 구매 토큰이 들어 있다). 종류와 원장 줄 번호로만 가리킨다 */
    private static void check(Entry e, List<Line> lines) {
        String name = "iap journal " + e.kind + (e.rowId > 0 ? " id=" + e.rowId : "");
        if (e.key.isEmpty() || e.kind.isEmpty() || e.occurredAt == null || e.currency.length() != 3) {
            throw new IllegalStateException(name + ": key, kind, currency and occurred_at are required");
        }
        if (lines.isEmpty()) throw new IllegalStateException(name + ": no lines");
        long d = 0, c = 0;
        for (Line l : lines) {
            if (!ACCOUNTS.contains(l.account()) || l.debit() < 0 || l.credit() < 0 || (l.debit() > 0) == (l.credit() > 0)) {
                throw new IllegalStateException(name + ": bad line " + l);
            }
            d = Math.addExact(d, l.debit());
            c = Math.addExact(c, l.credit());
        }
        if (d != c) throw new IllegalStateException(name + ": unbalanced (debit " + d + ", credit " + c + ")");
    }

    /**
     * 분개 하나를 넣는다. 장부의 모든 분개가 이 메서드를 지난다. event_key가 이미 있으면 넣지 않고 null이다.
     * 부르는 쪽의 트랜잭션에서 돈다(머리와 줄이 한 트랜잭션이어야 합 검사가 커밋 때 돈다).
     */
    Long insert(Entry e) {
        IapLedgerConfig cfg = books.requireConfig();
        List<Line> lines = new ArrayList<>();
        for (Line l : e.lines) {
            if (l.debit() != 0 || l.credit() != 0) lines.add(l); // 0인 줄은 넣지 않는다(CHECK가 막는다)
        }
        check(e, lines);
        LocalDate origin = cfg.period(e.occurredAt);
        LocalDate period = openPeriod(origin);
        LocalDate originArg = null;
        if (!period.equals(origin)) {
            if (e.strict) throw periodClosed();
            originArg = origin;
        }
        String env = e.route.isEmpty() ? null : "production"; // 원장에서 온 분개는 운영 거래뿐이다
        Long id = books.sql.first("""
                INSERT INTO iap_journal (event_key, kind, route, transaction_id, product_id, purchase_kind, env, country, currency,
                    occurred_at, period, origin_period, reverses_id, basis, memo, actor)
                VALUES (?, ?, nullif(?,''), nullif(?,''), nullif(?,''), nullif(?,''), ?, nullif(?,''), ?, ?, ?, ?, ?, ?, nullif(?,''), nullif(?,''))
                ON CONFLICT (event_key) DO NOTHING RETURNING id""", (rs, i) -> rs.getLong(1),
                e.key, e.kind, e.route, e.txn, e.productId, e.purchaseKind, env, e.country, e.currency,
                e.occurredAt, period, originArg, e.reversesId == 0 ? null : e.reversesId, e.basis.isEmpty() ? "estimated" : e.basis, e.memo, e.actor);
        if (id == null) return null; // 이미 적힌 사건
        books.sql.update("INSERT INTO iap_journal_lines (journal_id, account, debit_milli, credit_milli)"
                        + " SELECT ?, a, d, c FROM unnest(?::text[], ?::bigint[], ?::bigint[]) AS t(a, d, c)", id,
                lines.stream().map(Line::account).toArray(String[]::new), lines.stream().map(Line::debit).toArray(Long[]::new),
                lines.stream().map(Line::credit).toArray(Long[]::new));
        return id;
    }

    /** 분개 하나를 뒤집는 반대 분개(차변과 대변을 바꾼다). 한 분개는 한 번만 뒤집힌다. 부르는 쪽의 트랜잭션에서 돈다 */
    Long reverse(long id, Instant at, String memo, String actor) {
        Entry e = new Entry("reversal:" + id, "reversal");
        books.sql.each("SELECT coalesce(route,''), coalesce(transaction_id,''), coalesce(product_id,''), coalesce(purchase_kind,''), coalesce(country,''), currency FROM iap_journal WHERE id=?",
                rs -> {
                    e.route = rs.getString(1);
                    e.txn = rs.getString(2);
                    e.productId = rs.getString(3);
                    e.purchaseKind = rs.getString(4);
                    e.country = rs.getString(5);
                    e.currency = rs.getString(6);
                }, id);
        e.lines = books.sql.query("SELECT account, debit_milli, credit_milli FROM iap_journal_lines WHERE journal_id=? ORDER BY id",
                (rs, i) -> new Line(rs.getString(1), rs.getLong(3), rs.getLong(2)), id); // 바꿔 읽는다
        e.reversesId = id;
        e.occurredAt = at;
        e.memo = memo;
        e.actor = actor;
        return insert(e);
    }

    private List<Row> rows(String where, Object... args) {
        return books.sql.query("SELECT " + ROW_COLS + " FROM " + SOURCE + " src WHERE " + where, (rs, i) -> new Row(rs.getLong(1), rs.getString(2),
                rs.getString(3), rs.getString(4), rs.getString(5), rs.getString(6), rs.getString(7) == null ? "" : rs.getString(7), rs.getString(8),
                rs.getLong(9), IapSql.instant(rs, 10), IapSql.instant(rs, 11), rs.getInt(12)), args);
    }

    /** 잠근 뒤 거래를 다시 읽는다(고른 뒤 환불되거나 되돌려졌을 수 있다). 없으면 null */
    Row reread(String route, String txn) {
        List<Row> r = rows("src.route=? AND src.transaction_id=? AND " + POSTABLE + " ORDER BY src.id LIMIT 1", route, txn);
        return r.isEmpty() ? null : r.get(0);
    }

    /** 그 거래의 환불 분개 수와, 되돌려지지 않은 환불 분개(없으면 0)의 번호 */
    record Refunds(int count, long open) {}

    Refunds refunds(String route, String txn) {
        return books.sql.first("""
                SELECT count(*)::int, coalesce(max(r.id) FILTER (WHERE NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id)), 0)
                FROM iap_journal r WHERE r.route=? AND r.transaction_id=? AND r.kind='refund'""",
                (rs, i) -> new Refunds(rs.getInt(1), rs.getLong(2)), route, txn);
    }

    /** 그 거래의 모든 분개를 계정별로 합친 잔액(차변 − 대변) */
    private Map<String, Long> balances(String route, String txn) {
        Map<String, Long> out = new TreeMap<>();
        books.sql.each("SELECT l.account, sum(l.debit_milli - l.credit_milli)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id"
                + " WHERE j.route=? AND j.transaction_id=? GROUP BY l.account", rs -> out.put(rs.getString(1), rs.getLong(2)), route, txn);
        return out;
    }

    /** 거래의 잔액을 모두 0으로 되돌리는 환불 줄. 인식한 매출(revenue 대변 잔액)은 refunds 차변으로 적는다 */
    static List<Line> refundLines(Map<String, Long> bal) {
        List<Line> out = new ArrayList<>();
        new TreeMap<>(bal).forEach((a, b) -> {
            if (b == 0) return;
            if (a.equals("revenue") && b < 0) out.add(Line.debit("refunds", -b));
            else if (b < 0) out.add(Line.debit(a, -b));
            else out.add(Line.credit(a, b));
        });
        return out;
    }

    /** 부분 환불 분개의 메모. 비율이 달라졌는지도 이 글자로 본다. 전액이면 빈 값 */
    static String partialMemo(int milliPercent) { return milliPercent <= 0 ? "" : "partial refund " + milliPercent + "/100000"; }

    /** 금액 가운데 환불된 비율의 몫. 통화의 최소 단위로 반올림한다. 가격 상한에 비율을 곱하면 long을 넘어 나눠 곱한다 */
    static long refundPart(long amount, int milliPercent, String currency) {
        long unit = IapLedgerConfig.currencyUnit(currency), units = amount / unit;
        return Math.min((units / 100_000 * milliPercent + (units % 100_000 * milliPercent + 50_000) / 100_000) * unit, amount);
    }

    /**
     * 일부만 환불된 거래의 환불 줄(Go의 partialRefundLines). 계정마다 잔액의 그 비율만 되돌리고, 반올림에서 남는 끝수는 store_receivable이 받는다.
     * closing(구독)이면 환불과 함께 서비스가 끝난 것이므로 돌려주지 않은 선수수익을 같은 분개에서 매출로 옮긴다.
     */
    static List<Line> partialRefundLines(Map<String, Long> bal, int milliPercent, String currency, boolean closing) {
        Map<String, Long> part = new TreeMap<>();
        long sum = 0;
        for (Map.Entry<String, Long> e : bal.entrySet()) {
            if (e.getKey().equals("store_receivable")) continue;
            long v = refundPart(Math.abs(e.getValue()), milliPercent, currency);
            if (e.getValue() < 0) v = -v;
            part.put(e.getKey(), v);
            sum += v;
        }
        part.put("store_receivable", -sum);
        List<Line> out = refundLines(part);
        long rest = part.getOrDefault("deferred_revenue", 0L) - bal.getOrDefault("deferred_revenue", 0L);
        if (closing && rest > 0) {
            out.add(Line.debit("deferred_revenue", rest));
            out.add(Line.credit("revenue", rest));
        }
        return out;
    }

    /** 원장에 있는데 장부에 없는 분개를 모두 채운다(마감 전 따라잡기와 시험이 쓴다) */
    Fill fill() { return fill(0, 0, () -> false); }

    private interface Post {
        boolean post(Row r);
    }

    private record Step(String where, Post post, java.util.function.ObjIntConsumer<Fill> add, boolean off, boolean fee) {}

    /**
     * 순서: 구매 → 수수료 → 환불 되돌림 → 환불(비율이 바뀐 거래는 되돌린 뒤 같은 바퀴에 다시 적는다). 한 쪽은 {@link #BATCH}줄이고 stop이 참이 될 때까지 다음 쪽으로 넘어간다.
     * 수수료 단계만 원장 번호 feeFrom 다음부터 본다(feeMax &gt; 0이면 그만큼의 후보만). 줄 하나의 실패는 세고 넘어간다.
     */
    Fill fill(long feeFrom, int feeMax, BooleanSupplier stop) {
        IapLedgerConfig cfg = books.requireConfig();
        Instant now = books.now();
        Fill res = new Fill();
        res.feeNext = feeFrom;
        String routes = cfg.feeRoutesSql();
        String feeWhere = routes.isEmpty() ? "false" : "src.route IN (" + routes + ")";
        List<Step> steps = List.of(
                // 구매 분개가 없는 거래
                new Step("NOT " + HAS_PURCHASE, r -> books.journalTx(r.route(), r.txn(), () -> {
                    Row cur = reread(r.route(), r.txn());
                    return cur != null && insert(cfg.purchaseEntry(cur).entry()) != null;
                }), (f, n) -> f.purchases += n, false, false),
                // 구매 분개는 있고 수수료 분개가 없는 거래(환불 분개가 걸린 거래는 고르지 않는다)
                new Step(feeWhere + " AND " + HAS_PURCHASE
                        + " AND NOT EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'fee:' || src.route || ':' || src.transaction_id)"
                        + " AND NOT " + OPEN_REFUND, r -> books.journalTx(r.route(), r.txn(), () -> {
                    // 환불이 이미 적혔으면 적지 않는다(지금 적으면 되돌리지 못한 수수료가 남는다)
                    if (refunds(r.route(), r.txn()).open() != 0) return false;
                    Row cur = reread(r.route(), r.txn());
                    if (cur == null) return false;
                    // 부가세는 구매 분개에 적힌 값을 쓴다
                    long vat = books.sql.count("SELECT coalesce(sum(l.credit_milli), 0)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id"
                            + " WHERE j.event_key=? AND l.account='vat_payable'", purchaseKey(r.route(), r.txn()));
                    Entry e = cfg.feeEntry(cur, vat);
                    return e != null && insert(e) != null;
                }), (f, n) -> f.fees += n, cfg.fees.isEmpty(), true),
                // 환불이 되돌려졌거나(애플) 환불 비율이 달라진 거래: 되돌려지지 않은 환불 분개를 뒤집는다. 비율이 달라진 거래는 바로 아래에서 다시 적는다
                new Step(STALE_REFUND, r -> books.journalTx(r.route(), r.txn(), () -> {
                    Row cur = reread(r.route(), r.txn());
                    if (cur == null) return false;
                    long open = refunds(r.route(), r.txn()).open();
                    if (open == 0) return false;
                    String memo = "refund reversed at store";
                    if (!cur.state().equals("paid")) {
                        String was = books.sql.first("SELECT coalesce(memo, '') FROM iap_journal WHERE id=?", (rs, i) -> rs.getString(1), open);
                        if (!cur.route().equals("apple") || !cur.state().equals("revoked") || partialMemo(cur.partial()).equals(was)) return false;
                        memo = "refund percentage changed at store";
                    }
                    return reverse(open, now, memo, "") != null;
                }), (f, n) -> f.reversals += n, false, false),
                // 환불됐는데 되돌려지지 않은 환불 분개가 없는 거래
                new Step("src.state = 'revoked' AND " + HAS_PURCHASE + " AND NOT " + OPEN_REFUND, r -> {
                    int[] recognized = new int[1];
                    boolean posted = books.journalTx(r.route(), r.txn(), () -> {
                        Row cur = reread(r.route(), r.txn());
                        if (cur == null || !cur.state().equals("revoked")) return false;
                        Refunds rf = refunds(r.route(), r.txn());
                        if (rf.open() != 0) return false;
                        // 환불 시각 전에 끝난 달의 인식을 먼저 적는다. 그래야 아래 잔액의 revenue가 "환불 때까지 인식한 금액"이다
                        recognized[0] = recognition.post(cfg, r.route(), r.txn(), now);
                        Map<String, Long> bal = balances(r.route(), r.txn());
                        List<Line> lines = cur.partial() > 0 ? partialRefundLines(bal, cur.partial(), cur.currency(), cur.kind().equals("subscription")) : refundLines(bal);
                        if (lines.isEmpty()) return false;
                        Entry e = new Entry("refund:" + r.route() + ":" + r.txn() + ":" + (rf.count() + 1), "refund");
                        e.of(cur);
                        e.occurredAt = cur.revokedAt() != null ? cur.revokedAt() : cur.purchasedAt();
                        e.memo = partialMemo(cur.partial());
                        e.lines = lines;
                        return insert(e) != null;
                    });
                    if (posted) res.recognitions += recognized[0];
                    return posted;
                }, (f, n) -> f.refunds += n, false, false));
        for (Step st : steps) {
            if (st.off()) {
                if (st.fee()) res.feeDone = true; // 볼 것이 없다
                continue;
            }
            long cursor = st.fee() ? feeFrom : 0, last = cursor;
            int max = st.fee() ? feeMax : 0, seen = 0;
            boolean done = false;
            pages:
            while (!stop.getAsBoolean()) {
                int page = BATCH;
                if (max > 0 && max - seen < page) page = max - seen;
                List<Row> list;
                try {
                    list = rows(POSTABLE + " AND src.id > ? AND " + st.where() + " ORDER BY src.id LIMIT ?", cursor, page);
                } catch (RuntimeException e) {
                    fail(res, new IllegalStateException(safeMessage(e)));
                    break;
                }
                for (Row r : list) {
                    if (stop.getAsBoolean()) break pages;
                    cursor = r.id();
                    try {
                        if (st.post().post(r)) st.add().accept(res, 1);
                    } catch (RuntimeException e) {
                        if (stop.getAsBoolean()) break pages; // 시간이 다 돼 끊긴 줄은 다음에 다시 본다
                        fail(res, new IllegalStateException("route=" + r.route() + " id=" + r.id() + ": " + safeMessage(e))); // 원인을 달지 않는다
                    }
                    last = r.id();
                    seen++;
                }
                if (list.size() < page) {
                    done = true;
                    break;
                }
                if (max > 0 && seen >= max) break;
            }
            if (st.fee()) {
                res.feeNext = last;
                res.feeDone = done;
            }
        }
        return res;
    }

    private static void fail(Fill res, RuntimeException e) {
        res.failed++;
        if (res.error == null) res.error = e;
    }

    /**
     * 로그와 운영자 응답에 내도 되는 오류 문구. DB 오류는 서버의 message와 SQLState만 쓴다.
     * getMessage() 전체의 DETAIL·WHERE에는 event_key나 거래 ID 같은 줄의 값이 들어갈 수 있다.
     */
    static String safeMessage(Throwable t) {
        for (Throwable c = t; c != null; c = c.getCause()) {
            if (c instanceof java.sql.SQLException s) {
                // pgjdbc는 첫 줄이 "ERROR: 서버 message"이고 DETAIL·WHERE·HINT는 다음 줄부터다
                String m = s.getMessage() == null ? "database error" : s.getMessage().split("\\R", 2)[0];
                return m + " (SQLSTATE " + s.getSQLState() + ")";
            }
            if (c.getCause() == c) break;
        }
        while (t.getCause() != null && t.getCause() != t) t = t.getCause();
        return String.valueOf(t.getMessage());
    }
}
