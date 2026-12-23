package io.github.dj258255.iapkit;

import java.sql.ResultSet;
import java.sql.SQLException;
import java.time.Instant;
import java.time.LocalDate;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;

/**
 * 장부의 읽기 전용 보고(Go판 admin_journal.go, admin_accounts.go): 분개 목록, 계정별 원장, 총계정원장, 월 요약, 이연수익, CSV.
 * 구매 토큰, 거래 ID, 사용자 번호, 분개의 event_key는 내보내지 않는다. 거래는 원장 줄 번호(purchaseId)로 가리킨다.
 */
class IapReports {
    static final List<String> KINDS = List.of("purchase", "fee", "recognition", "refund", "settlement", "adjustment", "reversal");
    private static final DateTimeFormatter MONTH = IapPeriods.MONTH;

    /** 분개의 거래를 원장 줄 번호로 바꾸는 SQL 조각(원장, 탈퇴 보관 순) */
    private static final String PURCHASE_ID = """
            (SELECT b.id FROM (SELECT id, route, transaction_id FROM iap_purchases
                    UNION ALL SELECT id, route, transaction_id FROM iap_withdrawn_purchases) b
                WHERE b.route = j.route AND b.transaction_id = j.transaction_id ORDER BY b.id LIMIT 1)""";
    /** 분개 머리를 내보낼 때의 칸(event_key, transaction_id는 뺀다) */
    private static final String JOURNAL_COLS = "j.id, j.kind, to_char(j.period, 'YYYY-MM') AS period, to_char(j.origin_period, 'YYYY-MM') AS \"originPeriod\","
            + " j.occurred_at AS \"occurredAt\", j.posted_at AS \"postedAt\", j.route, j.product_id AS \"productId\", j.purchase_kind AS \"purchaseKind\","
            + " j.country, j.currency, j.basis, j.memo, j.actor, j.reverses_id AS \"reversesId\","
            + " (SELECT v.id FROM iap_journal v WHERE v.reverses_id = j.id) AS \"reversedBy\", " + PURCHASE_ID + " AS \"purchaseId\"";

    private final IapBooks books;
    private final IapRecognition recognition;

    IapReports(IapBooks books, IapRecognition recognition) {
        this.books = books;
        this.recognition = recognition;
    }

    // ---- 분개 ----

    /** 분개 목록. where와 args는 부르는 쪽이 만든 조건(값은 모두 자리 표시) */
    Map<String, Object> journal(List<String> where, List<Object> args, int limit) {
        List<Object> all = new ArrayList<>(args);
        all.add(limit + 1);
        String cond = where.isEmpty() ? "true" : String.join(" AND ", where);
        List<Map<String, Object>> items = books.sql.rows("SELECT " + JOURNAL_COLS + " FROM iap_journal j WHERE " + cond + " ORDER BY j.id DESC LIMIT ?", all.toArray());
        Object next = null;
        if (items.size() > limit) {
            items = new ArrayList<>(items.subList(0, limit));
            next = items.get(limit - 1).get("id");
        }
        attachLines(items);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("items", items);
        out.put("next", next);
        return out;
    }

    /** 원장 줄 번호의 거래(route, transaction_id). 없으면 null */
    String[] transaction(long purchaseId) {
        return books.sql.first("SELECT route, transaction_id FROM (SELECT id, route, transaction_id FROM iap_purchases"
                        + " UNION ALL SELECT id, route, transaction_id FROM iap_withdrawn_purchases) b WHERE b.id = ?",
                (rs, i) -> new String[] {rs.getString(1), rs.getString(2)}, purchaseId);
    }

    /** 분개 하나(같은 거래의 다른 분개는 related). 없으면 null */
    Map<String, Object> journalOne(long id) {
        List<Map<String, Object>> items = books.sql.rows("SELECT " + JOURNAL_COLS + " FROM iap_journal j WHERE j.id = ?", id);
        if (items.isEmpty()) return null;
        attachLines(items);
        Map<String, Object> out = items.get(0);
        out.put("related", books.sql.rows("""
                SELECT o.id, o.kind, to_char(o.period, 'YYYY-MM') AS period, to_char(o.origin_period, 'YYYY-MM') AS "originPeriod",
                    o.occurred_at AS "occurredAt", (SELECT coalesce(sum(l.debit_milli), 0)::bigint FROM iap_journal_lines l WHERE l.journal_id = o.id) AS "debitMilli"
                FROM iap_journal j JOIN iap_journal o ON o.route = j.route AND o.transaction_id = j.transaction_id AND o.id <> j.id
                WHERE j.id = ? AND j.transaction_id IS NOT NULL ORDER BY o.id""", id));
        return out;
    }

    /** 분개에 줄을 붙인다(lines, debitMilli = 차변 합) */
    @SuppressWarnings("unchecked")
    private void attachLines(List<Map<String, Object>> items) {
        if (items.isEmpty()) return;
        Map<Long, Map<String, Object>> byId = new LinkedHashMap<>();
        for (Map<String, Object> it : items) {
            byId.put((Long) it.get("id"), it);
            it.put("lines", new ArrayList<Map<String, Object>>());
            it.put("debitMilli", 0L);
        }
        books.sql.each("SELECT journal_id, account, debit_milli, credit_milli FROM iap_journal_lines WHERE journal_id = ANY(?) ORDER BY id", rs -> {
            Map<String, Object> it = byId.get(rs.getLong(1));
            Map<String, Object> line = new LinkedHashMap<>();
            line.put("account", rs.getString(2));
            line.put("debitMilli", rs.getLong(3));
            line.put("creditMilli", rs.getLong(4));
            ((List<Map<String, Object>>) it.get("lines")).add(line);
            it.put("debitMilli", (Long) it.get("debitMilli") + rs.getLong(3));
        }, (Object) byId.keySet().toArray(Long[]::new));
    }

    // ---- 계정별 원장, 총계정원장 ----

    private static Long nullableLong(ResultSet rs, int col) throws SQLException {
        long v = rs.getLong(col);
        return rs.wasNull() ? null : v;
    }

    /** 계정별 원장의 한 줄 */
    record AccountLine(long journalId, long lineId, Instant occurredAt, Instant postedAt, String kind, String originPeriod, String memo, String route,
                       String productId, Long purchaseId, String basis, Long reversesId, List<String> counter, long debit, long credit, long balance) {
        Map<String, Object> view() {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("journalId", journalId);
            m.put("lineId", lineId);
            m.put("occurredAt", IapLedger.stamp(occurredAt));
            m.put("postedAt", IapLedger.stamp(postedAt));
            m.put("kind", kind);
            m.put("originPeriod", originPeriod);
            m.put("memo", memo);
            m.put("route", route);
            m.put("productId", productId);
            m.put("purchaseId", purchaseId);
            m.put("basis", basis);
            m.put("reversesId", reversesId);
            m.put("counter", counter);
            m.put("debitMilli", debit);
            m.put("creditMilli", credit);
            m.put("balanceMilli", balance);
            return m;
        }
    }

    /** 한 계정, 한 달, 한 통화의 원장 */
    record AccountLedger(String account, String period, String currency, long opening, long debit, long credit, long closing, List<AccountLine> lines, Long next) {
        Map<String, Object> view() {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("account", account);
            m.put("period", period);
            m.put("currency", currency);
            m.put("normal", IapJournal.NORMAL.get(account));
            m.put("openingMilli", opening);
            m.put("debitMilli", debit);
            m.put("creditMilli", credit);
            m.put("closingMilli", closing);
            m.put("lines", lines.stream().map(AccountLine::view).toList());
            m.put("next", next);
            return m;
        }
    }

    /**
     * 계정별 원장. 줄은 분개 번호, 줄 번호 순이고 after(줄 번호)를 주면 그 줄 뒤부터다. limit이 0 이하면 모든 줄(내보내기).
     * 부르는 쪽이 REPEATABLE READ 트랜잭션을 준다
     */
    AccountLedger accountLedger(String account, LocalDate p, String currency, long after, int limit) {
        long afterJournal = 0;
        if (after > 0) {
            Long j = books.sql.first("SELECT journal_id FROM iap_journal_lines WHERE id = ?", (rs, i) -> rs.getLong(1), after);
            if (j == null) throw IapAdminInput.bad();
            afterJournal = j;
        }
        long[] sums = books.sql.first("""
                SELECT coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE j.period < ?), 0)::bigint,
                    coalesce(sum(l.debit_milli) FILTER (WHERE j.period = ?), 0)::bigint,
                    coalesce(sum(l.credit_milli) FILTER (WHERE j.period = ?), 0)::bigint,
                    coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE j.period = ? AND (l.journal_id, l.id) <= (?::bigint, ?::bigint)), 0)::bigint
                FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
                WHERE j.period <= ? AND j.currency = ? AND l.account = ?""",
                (rs, i) -> new long[] {rs.getLong(1), rs.getLong(2), rs.getLong(3), rs.getLong(4)}, p, p, p, p, afterJournal, after, p, currency, account);
        long[] balance = {sums[0] + sums[3]};
        List<AccountLine> lines = books.sql.query("SELECT pg.journal_id, pg.line_id, j.occurred_at, j.posted_at, j.kind, to_char(j.origin_period, 'YYYY-MM'), j.memo, j.route,"
                + " j.product_id, " + PURCHASE_ID + ", j.basis, j.reverses_id,"
                + " ARRAY(SELECT o.account FROM iap_journal_lines o WHERE o.journal_id = pg.journal_id AND (o.debit_milli > 0) = (pg.credit_milli > 0)"
                + " GROUP BY o.account ORDER BY min(o.id)),"
                + " pg.debit_milli, pg.credit_milli"
                + " FROM (SELECT l.journal_id, l.id AS line_id, l.debit_milli, l.credit_milli"
                + " FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id"
                + " WHERE j.period = ? AND j.currency = ? AND l.account = ? AND (l.journal_id, l.id) > (?::bigint, ?::bigint)"
                + " ORDER BY l.journal_id, l.id LIMIT ?::bigint) pg"
                + " JOIN iap_journal j ON j.id = pg.journal_id ORDER BY pg.journal_id, pg.line_id", (rs, i) -> {
            long debit = rs.getLong(14), credit = rs.getLong(15);
            balance[0] += debit - credit;
            java.sql.Array counter = rs.getArray(13);
            return new AccountLine(rs.getLong(1), rs.getLong(2), IapSql.instant(rs, 3), IapSql.instant(rs, 4), rs.getString(5), rs.getString(6),
                    rs.getString(7), rs.getString(8), rs.getString(9), nullableLong(rs, 10), rs.getString(11), nullableLong(rs, 12),
                    counter == null ? List.of() : List.of((String[]) counter.getArray()), debit, credit, balance[0]);
        }, p, currency, account, afterJournal, after, limit > 0 ? (Object) (limit + 1) : null); // NULL이면 LIMIT이 없다
        Long next = null;
        if (limit > 0 && lines.size() > limit) {
            lines = lines.subList(0, limit);
            next = lines.get(limit - 1).lineId();
        }
        return new AccountLedger(account, MONTH.format(p), currency, sums[0], sums[1], sums[2], sums[0] + sums[1] - sums[2], lines, next);
    }

    /**
     * 한 해, 한 통화의 총계정원장. closed는 달 줄이 닫혀 있는지이고, 달 줄이 없는 빈 달은 그 뒤의 달이 닫혀 있으면 닫힌 것으로 본다
     */
    Map<String, Object> generalLedger(int year, String currency) {
        LocalDate start = LocalDate.of(year, 1, 1), end = start.plusYears(1);
        LocalDate lastClosed = books.sql.first("SELECT max(period) FROM iap_periods WHERE state = 'closed'", (rs, i) -> rs.getObject(1, LocalDate.class));
        Map<LocalDate, String> state = new TreeMap<>();
        books.sql.each("SELECT period, state FROM iap_periods WHERE period >= ? AND period < ?",
                rs -> state.put(rs.getObject(1, LocalDate.class), rs.getString(2)), start, end);
        // 계정 → [0]: 그 해 앞의 모든 달, 1~12: 그 달의 차변과 대변
        Map<String, long[][]> accounts = new LinkedHashMap<>();
        books.sql.each("SELECT l.account, CASE WHEN j.period < ? THEN 0 ELSE extract(month FROM j.period)::int END AS m,"
                + " sum(l.debit_milli)::bigint, sum(l.credit_milli)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id"
                + " WHERE j.period < ? AND j.currency = ? GROUP BY 1, 2 ORDER BY 1, 2", rs -> {
            long[][] a = accounts.computeIfAbsent(rs.getString(1), k -> new long[13][2]);
            a[rs.getInt(2)] = new long[] {rs.getLong(3), rs.getLong(4)};
        }, start, end, currency);
        List<Map<String, Object>> out = new ArrayList<>();
        accounts.forEach((account, a) -> {
            long opening = a[0][0] - a[0][1], balance = opening;
            List<Map<String, Object>> months = new ArrayList<>();
            for (int k = 0; k < 12; k++) {
                LocalDate m = start.plusMonths(k);
                balance += a[k + 1][0] - a[k + 1][1];
                Map<String, Object> mo = new LinkedHashMap<>();
                mo.put("period", MONTH.format(m));
                mo.put("debitMilli", a[k + 1][0]);
                mo.put("creditMilli", a[k + 1][1]);
                mo.put("closingMilli", balance);
                String st = state.get(m);
                mo.put("closed", st != null ? st.equals("closed") : lastClosed != null && m.isBefore(lastClosed));
                months.add(mo);
            }
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("account", account);
            m.put("normal", IapJournal.NORMAL.get(account));
            m.put("openingMilli", opening);
            m.put("months", months);
            out.add(m);
        });
        Map<String, Object> r = new LinkedHashMap<>();
        r.put("year", Integer.toString(year));
        r.put("currency", currency);
        r.put("accounts", out);
        return r;
    }

    // ---- 월 요약, 이연수익 ----

    private static final String[] AMOUNTS = {"vatMilli", "inputVatMilli", "feeMilli", "revenueMilli", "refundsMilli", "deferredChangeMilli"};

    /** 월 요약의 금액 칸 SQL(AMOUNTS 순). basis가 있으면 그 basis의 분개만 */
    private static String summaryCols(String basis) {
        String cond = basis.isEmpty() ? "" : " AND j.basis = '" + basis + "'", prefix = basis.isEmpty() ? "" : "c_";
        String dc = "l.debit_milli - l.credit_milli", cd = "l.credit_milli - l.debit_milli";
        String[][] cols = {{cd, "vat_payable", "vat"}, {dc, "input_vat", "input_vat"}, {dc, "store_fee", "fee"}, {cd, "revenue", "revenue"},
                {dc, "refunds", "refunds"}, {cd, "deferred_revenue", "deferred"}};
        List<String> out = new ArrayList<>();
        for (String[] c : cols) {
            out.add("coalesce(sum(" + c[0] + ") FILTER (WHERE l.account = '" + c[1] + "'" + cond + "), 0)::bigint AS " + prefix + c[2]);
        }
        return String.join(", ", out);
    }

    private static Map<String, Object> amounts(long[] v) {
        Map<String, Object> m = new LinkedHashMap<>();
        for (int i = 0; i < AMOUNTS.length; i++) m.put(AMOUNTS[i], v[i]);
        return m;
    }

    /** 달마다의 요약(적힌 달 기준, 통화별) */
    List<Map<String, Object>> summary(LocalDate from, LocalDate to) {
        String sql = "WITH m AS (SELECT j.period, j.currency,"
                + " coalesce(sum(l.debit_milli) FILTER (WHERE j.kind = 'purchase' AND l.account = 'store_receivable'), 0)::bigint AS billings, "
                + summaryCols("") + ", " + summaryCols("confirmed") + ","
                + " coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account = 'store_receivable'), 0)::bigint AS receivable,"
                + " count(DISTINCT j.id) FILTER (WHERE j.kind = 'purchase') AS purchases,"
                + " count(DISTINCT j.id) FILTER (WHERE j.kind = 'refund') AS refund_count"
                + " FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id WHERE j.period <= ? GROUP BY 1, 2)"
                + " SELECT to_char(period, 'YYYY-MM'), currency, billings, vat, input_vat, fee, revenue, refunds, deferred,"
                + " c_vat, c_input_vat, c_fee, c_revenue, c_refunds, c_deferred, purchases, refund_count,"
                + " (sum(deferred) OVER w)::bigint, (sum(receivable) OVER w)::bigint"
                + " FROM m WINDOW w AS (PARTITION BY currency ORDER BY period) ORDER BY period, currency";
        String first = MONTH.format(from);
        List<Map<String, Object>> items = new ArrayList<>();
        books.sql.each(sql, rs -> {
            String period = rs.getString(1);
            if (period.compareTo(first) < 0) return; // 앞 달은 끝 잔액을 쌓으려고만 읽었다
            long[] all = new long[6], conf = new long[6], est = new long[6];
            for (int i = 0; i < 6; i++) {
                all[i] = rs.getLong(4 + i);
                conf[i] = rs.getLong(10 + i);
                est[i] = all[i] - conf[i];
            }
            long fee = all[2], revenue = all[3], refunds = all[4];
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("period", period);
            m.put("currency", rs.getString(2));
            m.put("purchases", rs.getLong(16));
            m.put("refunds", rs.getLong(17));
            m.put("billingsMilli", rs.getLong(3));
            m.put("vatMilli", all[0]);
            m.put("inputVatMilli", all[1]);
            m.put("feeMilli", fee);
            m.put("revenueMilli", revenue);
            m.put("refundsMilli", refunds);
            m.put("deferredChangeMilli", all[5]);
            m.put("deferredEndMilli", rs.getLong(18));
            m.put("receivableEndMilli", rs.getLong(19));
            m.put("gross", Map.of("revenueMilli", revenue - refunds, "feeMilli", fee, "resultMilli", revenue - refunds - fee));
            m.put("net", Map.of("revenueMilli", revenue - refunds - fee));
            m.put("basis", Map.of("estimated", amounts(est), "confirmed", amounts(conf)));
            items.add(m);
        }, to);
        return items;
    }

    /** 이연수익 표: 적은 인식(booked), 앞으로의 일정(schedule), 통화별 남은 내역(remaining) */
    Map<String, Object> deferred() {
        IapLedgerConfig cfg = books.requireConfig();
        List<Map<String, Object>> booked = books.sql.rows("""
                SELECT j.currency, to_char(p.period, 'YYYY-MM') AS "purchasePeriod", to_char(j.period, 'YYYY-MM') AS month,
                    sum(l.debit_milli - l.credit_milli)::bigint AS "amountMilli"
                FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id AND l.account = 'deferred_revenue'
                JOIN iap_journal p ON p.event_key = 'purchase:' || j.route || ':' || j.transaction_id
                WHERE j.kind = 'recognition' GROUP BY 1, 2, 3 ORDER BY 1, 2, 3""");
        Instant now = books.now();
        IapRecognition.Deferred d = recognition.deferred(cfg, now);
        books.sql.each("SELECT j.currency, sum(l.credit_milli - l.debit_milli)::bigint FROM iap_journal j"
                + " JOIN iap_journal_lines l ON l.journal_id = j.id WHERE l.account = 'deferred_revenue' GROUP BY 1 ORDER BY 1",
                rs -> d.remain().computeIfAbsent(rs.getString(1), k -> new IapRecognition.Remain()).balance = rs.getLong(2));
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("timezone", cfg.tz);
        out.put("asOf", IapLedger.stamp(now));
        out.put("booked", booked);
        out.put("schedule", d.schedule());
        out.put("remaining", new TreeMap<>(d.remain()).entrySet().stream().map(e -> e.getValue().view(e.getKey())).toList());
        return out;
    }

    // ---- CSV ----

    /** 1/1000 단위 금액을 통화 단위의 십진 문자열로(4900000 → "4900", 2990 → "2.99") */
    static String formatMilli(long v) {
        String sign = "";
        if (v < 0) {
            sign = "-";
            v = -v;
        }
        long whole = v / 1000, frac = v % 1000;
        if (frac == 0) return sign + whole;
        String f = String.format("%03d", frac);
        while (f.endsWith("0")) f = f.substring(0, f.length() - 1);
        return sign + whole + "." + f;
    }

    /** 표 계산 프로그램이 수식으로 읽을 수 있는 칸의 앞에 '를 붙인다(CSV 수식 주입 방지) */
    static String csvSafe(String v) {
        if (v == null) return "";
        return !v.isEmpty() && "=+-@\t\r".indexOf(v.charAt(0)) >= 0 ? "'" + v : v;
    }

    private static String str(String v) { return v == null ? "" : v; }

    /** Go의 encoding/csv와 같은 규칙으로 따옴표를 붙인다. 줄 끝은 \n */
    static String csv(List<String[]> records) {
        StringBuilder b = new StringBuilder();
        for (String[] r : records) {
            for (int i = 0; i < r.length; i++) {
                if (i > 0) b.append(',');
                String f = r[i];
                boolean quote = !f.isEmpty() && (f.equals("\\.") || f.indexOf(',') >= 0 || f.indexOf('"') >= 0 || f.indexOf('\r') >= 0
                        || f.indexOf('\n') >= 0 || Character.isWhitespace(f.codePointAt(0)));
                if (quote) b.append('"').append(f.replace("\"", "\"\"")).append('"');
                else b.append(f);
            }
            b.append('\n');
        }
        return b.toString();
    }

    List<String[]> accountCsv(IapLedgerConfig cfg, AccountLedger al) {
        List<String[]> out = new ArrayList<>();
        out.add(new String[] {"period", "currency", "account", "journal_no", "line_no", "journal_date", "kind", "basis", "route", "product_id",
                "purchase_id", "origin_period", "counter", "debit", "credit", "balance", "memo"});
        out.add(new String[] {al.period(), al.currency(), al.account(), "", "", "", "opening", "", "", "", "", "", "", "", "", formatMilli(al.opening()), ""});
        for (AccountLine l : al.lines()) {
            out.add(new String[] {al.period(), al.currency(), al.account(), Long.toString(l.journalId()), Long.toString(l.lineId()),
                    cfg.civil(l.occurredAt()).toString(), l.kind(), l.basis(), str(l.route()), csvSafe(l.productId()),
                    l.purchaseId() == null ? "" : l.purchaseId().toString(), str(l.originPeriod()), String.join(" ", l.counter()),
                    formatMilli(l.debit()), formatMilli(l.credit()), formatMilli(l.balance()), csvSafe(l.memo())});
        }
        out.add(new String[] {al.period(), al.currency(), al.account(), "", "", "", "closing", "", "", "", "", "", "", formatMilli(al.debit()),
                formatMilli(al.credit()), formatMilli(al.closing()), ""});
        return out;
    }

    @SuppressWarnings("unchecked")
    List<String[]> totalsCsv(Map<String, Object> trialBalance) {
        List<String[]> out = new ArrayList<>();
        out.add(new String[] {"period", "currency", "account", "opening", "debit", "credit", "closing"});
        for (Map<String, Object> r : (List<Map<String, Object>>) trialBalance.get("rows")) {
            out.add(new String[] {(String) trialBalance.get("period"), (String) r.get("currency"), (String) r.get("account"),
                    formatMilli((Long) r.get("openingMilli")), formatMilli((Long) r.get("debitMilli")), formatMilli((Long) r.get("creditMilli")),
                    formatMilli((Long) r.get("closingMilli"))});
        }
        return out;
    }

    List<String[]> linesCsv(IapLedgerConfig cfg, LocalDate p) {
        List<String[]> out = new ArrayList<>();
        out.add(new String[] {"journal_no", "journal_date", "period", "origin_period", "kind", "basis", "route", "product_id", "purchase_id",
                "country", "currency", "account", "debit", "credit", "memo", "actor", "posted_at"});
        books.sql.each("SELECT j.id, j.occurred_at, to_char(j.period, 'YYYY-MM'), coalesce(to_char(j.origin_period, 'YYYY-MM'), ''), j.kind, j.basis,"
                + " coalesce(j.route, ''), coalesce(j.product_id, ''), coalesce(" + PURCHASE_ID + "::text, ''), coalesce(j.country, ''), j.currency,"
                + " l.account, l.debit_milli, l.credit_milli, coalesce(j.memo, ''), coalesce(j.actor, ''), j.posted_at"
                + " FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id WHERE j.period = ? ORDER BY j.id, l.id", rs -> {
            out.add(new String[] {Long.toString(rs.getLong(1)), cfg.civil(IapSql.instant(rs, 2)).toString(), rs.getString(3), rs.getString(4),
                    rs.getString(5), rs.getString(6), rs.getString(7), csvSafe(rs.getString(8)), rs.getString(9), rs.getString(10), rs.getString(11),
                    rs.getString(12), formatMilli(rs.getLong(13)), formatMilli(rs.getLong(14)), csvSafe(rs.getString(15)), csvSafe(rs.getString(16)),
                    IapLedger.stamp(IapSql.instant(rs, 17))});
        }, p);
        return out;
    }
}
