package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.IapReconParser.Line;
import io.github.dj258255.iapkit.IapReconParser.Parsed;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.util.ArrayList;
import java.util.HexFormat;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 정산 보고서 대사(Go판 recon.go, 마이그레이션 010). 원장과 장부를 고치지 않고 결과만 남긴다. 사람이 사유를 적어 닫고,
 * 수수료 차액은 사람이 확인해야 조정 분개(basis=confirmed)로 적힌다. 대사 키, fingerprint, 잠금 키는 Go판과 같다(DB를 함께 쓸 수 있다).
 *
 * 구글은 주문 번호로 건마다, 애플은 (상품, 나라, 통화)마다 수량과 금액 합으로 맞춘다. 상태는 matched, mismatch, only_store,
 * only_ledger, pending이다.
 */
class IapRecon {
    private static final Logger log = LoggerFactory.getLogger(IapRecon.class);
    static final int MAX_RAW = 32 << 20;
    static final List<String> STATUSES = List.of("matched", "mismatch", "only_store", "only_ledger", "pending");

    private final IapBooks books;
    private final IapJournal journal;

    IapRecon(IapBooks books, IapJournal journal) {
        this.books = books;
        this.journal = journal;
    }

    /** 한 (종류, 달)의 대사를 차례로 세운다 */
    static void lock(IapBooks books, String kind, LocalDate p) {
        books.sql.query("SELECT pg_advisory_xact_lock(hashtextextended('iapkit.recon:' || ?::text || ':' || ?::text, 0))", (rs, i) -> 0,
                kind, IapPeriods.MONTH.format(p));
    }

    // ---- 올리기 ----

    record Upload(long id, boolean duplicate, List<Long> superseded) {}

    static String sha256(byte[] data) {
        try {
            return HexFormat.of().formatHex(MessageDigest.getInstance("SHA-256").digest(data));
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }

    Long byHash(String hash) {
        return books.sql.first("SELECT id FROM iap_recon_reports WHERE sha256 = ?", (rs, i) -> rs.getLong(1), hash);
    }

    Upload upload(String kind, LocalDate p, String name, String tz, ZoneId zone, byte[] data, String actor) {
        String hash = sha256(data);
        Long old = byHash(hash);
        if (old != null) return new Upload(old, true, List.of());
        Parsed parsed = IapReconParser.parse(kind, data, zone);
        if (parsed.raw.length > MAX_RAW) throw IapReconParser.tooLarge();
        Instant[] range = range(kind, parsed.lines, zone);
        // 파일이 크면 오래 걸려 결제 트랜잭션의 짧은 제한을 쓰지 않는다
        Upload up = books.longTx(() -> {
            lock(books, kind, p);
            Long id = books.sql.first("INSERT INTO iap_recon_reports (kind, period, file_name, sha256, size_bytes, raw, raw_note, timezone, line_count, skipped,"
                            + " range_start, range_end, uploaded_by) VALUES (?, ?, ?, ?, ?, ?, nullif(?::text, ''), ?, ?, ?, ?, ?, ?)"
                            + " ON CONFLICT (sha256) DO NOTHING RETURNING id", (rs, i) -> rs.getLong(1),
                    kind, p, name, hash, (long) data.length, parsed.raw, parsed.removed.isEmpty() ? "" : "removed columns: " + String.join(", ", parsed.removed),
                    tz, parsed.lines.size(), parsed.skipped, range[0], range[1], actor);
            if (id == null) return null;
            insertLines(id, parsed.lines);
            List<Long> superseded = supersede(kind, p, id);
            reconcile(kind, p);
            return new Upload(id, false, superseded);
        });
        if (up == null) return new Upload(byHash(hash), true, List.of()); // 같은 파일이 막 들어왔다(동시에 두 번 올림)
        log.info("iap recon report uploaded: id={} kind={} period={} lines={} skipped={} superseded={} actor={}",
                up.id(), kind, IapPeriods.MONTH.format(p), parsed.lines.size(), parsed.skipped, up.superseded(), actor);
        return up;
    }

    /** 보고서가 다루는 때 [start, end). 구글은 줄의 가장 이른·늦은 시각(+1초), 애플은 Start Date 0시 ~ End Date 다음 날 0시 */
    private static Instant[] range(String kind, List<Line> lines, ZoneId zone) {
        Instant start = null, end = null;
        for (Line l : lines) {
            Instant a, b;
            if (IapReconParser.isGoogle(kind)) {
                a = l.occurredAt;
                b = a.plusSeconds(1);
            } else {
                a = l.startDate.atStartOfDay(zone).toInstant();
                b = l.endDate.plusDays(1).atStartOfDay(zone).toInstant();
            }
            if (start == null || a.isBefore(start)) start = a;
            if (end == null || b.isAfter(end)) end = b;
        }
        return new Instant[] {start, end};
    }

    private static String none(String v) { return v.isEmpty() ? null : v; }

    private void insertLines(long report, List<Line> lines) {
        List<Object[]> rows = new ArrayList<>(lines.size());
        for (Line l : lines) {
            rows.add(new Object[] {report, l.lineNo, none(l.orderId), none(l.txnType), none(l.refundType), l.occurredAt, l.startDate, l.endDate,
                    none(l.productId), none(l.country), none(l.currency), l.amount,
                    l.quantity != 0 || l.startDate != null ? (Object) l.quantity : null, l.tax != 0 ? (Object) l.tax : null,
                    none(l.merchantCur), l.merchantCur.isEmpty() ? null : (Object) l.merchantAmount});
        }
        books.sql.batch("INSERT INTO iap_recon_lines (report_id, line_no, order_id, txn_type, refund_type, occurred_at, start_date, end_date, product_id,"
                + " country, currency, amount_milli, quantity, tax_milli, merchant_currency, merchant_amount_milli)"
                + " VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", rows);
    }

    /** 새 보고서가 대체하는 앞 보고서: 구글은 같은 (종류, 달) 모두, 애플은 나라·통화가 겹치는 것만 */
    private List<Long> supersede(String kind, LocalDate p, long id) {
        String cond = "TRUE";
        List<Object> args = new ArrayList<>(List.of(id, kind, p, id));
        if (!IapReconParser.isGoogle(kind)) {
            cond = "EXISTS (SELECT 1 FROM iap_recon_lines o JOIN iap_recon_lines n ON n.report_id = ? AND n.country = o.country AND n.currency = o.currency"
                    + " WHERE o.report_id = r.id)";
            args.add(id);
        }
        List<Long> out = new ArrayList<>(books.sql.query("UPDATE iap_recon_reports r SET superseded_by = ?"
                + " WHERE r.kind = ? AND r.period = ? AND r.id <> ? AND r.superseded_by IS NULL AND " + cond + " RETURNING r.id",
                (rs, i) -> rs.getLong(1), args.toArray()));
        out.sort(null);
        return out;
    }

    // ---- 맞추기 ----

    /** 대사 결과 한 줄(iap_recon_items) */
    static final class Item {
        String key = "", status = "", productId = "", country = "", currency = "", storeNetCur = "", route = "", txnId = "";
        final List<String> reasons = new ArrayList<>();
        Long reportId, storeAmount, storeFee, storeNet, ledgerAmount, purchaseId;
        Integer storeQty, ledgerQty;
        Boolean storeRefunded, ledgerRefunded;

        /** 결과가 바뀌었는지 보는 값. 같으면 사람이 처리한 표시가 남는다 */
        String fingerprint() {
            return String.join("|", status, String.join(",", reasons), currency, show(storeQty), show(storeAmount), show(storeRefunded),
                    show(ledgerQty), show(ledgerAmount), show(ledgerRefunded));
        }

        private static String show(Object v) { return v == null ? "-" : v.toString(); }

        void judge() { status = reasons.isEmpty() ? "matched" : "mismatch"; }
    }

    /** (종류, 달)에서 대체되지 않은 보고서들 */
    private record Active(List<Long> ids, ZoneId zone, Instant start, Instant end) {}

    private Active active(String kind, LocalDate p) {
        List<Long> ids = new ArrayList<>();
        String[] tz = {null};
        Instant[] range = {null, null};
        books.sql.each("SELECT id, timezone, range_start, range_end FROM iap_recon_reports WHERE kind = ? AND period = ? AND superseded_by IS NULL ORDER BY id", rs -> {
            ids.add(rs.getLong(1));
            tz[0] = rs.getString(2); // 늦게 올린 보고서의 시간대
            Instant s = IapSql.instant(rs, 3), e = IapSql.instant(rs, 4);
            if (s != null && (range[0] == null || s.isBefore(range[0]))) range[0] = s;
            if (e != null && (range[1] == null || e.isAfter(range[1]))) range[1] = e;
        }, kind, p);
        return new Active(ids, tz[0] == null ? null : ZoneId.of(tz[0]), range[0], range[1]);
    }

    private record Stored(long report, Line line) {}

    private List<Stored> lines(List<Long> ids) {
        return books.sql.query("SELECT report_id, line_no, coalesce(order_id, ''), coalesce(txn_type, ''), coalesce(refund_type, ''), occurred_at,"
                + " start_date, end_date, coalesce(product_id, ''), coalesce(country, ''), coalesce(currency, ''), coalesce(amount_milli, 0),"
                + " coalesce(quantity, 0), coalesce(tax_milli, 0), coalesce(merchant_currency, ''), coalesce(merchant_amount_milli, 0)"
                + " FROM iap_recon_lines WHERE report_id = ANY(?) ORDER BY report_id, line_no", (rs, i) -> {
            Line l = new Line();
            l.lineNo = rs.getInt(2);
            l.orderId = rs.getString(3);
            l.txnType = rs.getString(4);
            l.refundType = rs.getString(5);
            l.occurredAt = IapSql.instant(rs, 6);
            l.startDate = rs.getObject(7, LocalDate.class);
            l.endDate = rs.getObject(8, LocalDate.class);
            l.productId = rs.getString(9);
            l.country = rs.getString(10);
            l.currency = rs.getString(11);
            l.amount = rs.getLong(12);
            l.quantity = rs.getInt(13);
            l.tax = rs.getLong(14);
            l.merchantCur = rs.getString(15);
            l.merchantAmount = rs.getLong(16);
            return new Stored(rs.getLong(1), l);
        }, (Object) ids.toArray(Long[]::new));
    }

    /** (종류, 달)을 다시 맞추고 저장한다. 부르는 쪽이 연 트랜잭션에서 lock을 먼저 잡고 부른다. 상태별 수를 준다 */
    Map<String, Integer> reconcile(String kind, LocalDate p) {
        Active act = active(kind, p);
        List<Item> items = List.of();
        if (!act.ids().isEmpty()) {
            List<Stored> lines = lines(act.ids());
            items = IapReconParser.isGoogle(kind) ? google(kind, p, act, lines) : apple(act, lines);
        }
        save(books, kind, p, items);
        return counts(books, kind, p);
    }

    /** 구글 주문 하나에 모은 보고서 값 */
    private static final class GoogleOrder {
        String product = "", country = "", currency, netCur;
        long report;
        boolean currencyMixed, hasCharge, hasRefund, partial, netMixed, hasFee;
        long charge, refund, tax; // 구매자 통화, 절댓값의 합
        long fee;                 // 판매자 통화. 수수료는 +, 수수료 환불은 −
        long net;                 // 판매자 통화. 파일에 적힌 부호 그대로의 합
    }

    /** 구글 원장 거래 한 줄 */
    private record GoogleLedger(long id, String kind, String txn, String order, String product, String country, String currency,
                                Long price, Instant purchased, Instant revoked) {
        String key() { return kind.equals("subscription") ? txn : !order.isEmpty() ? order : "#" + id; }
    }

    private static Long nullable(java.sql.ResultSet rs, int col) throws java.sql.SQLException {
        long v = rs.getLong(col);
        return rs.wasNull() ? null : v;
    }

    private List<Item> google(String kind, LocalDate p, Active act, List<Stored> lines) {
        boolean earnings = kind.equals(IapReconParser.GOOGLE_EARNINGS);
        Instant ps = p.atStartOfDay(act.zone()).toInstant(), pe = p.plusMonths(1).atStartOfDay(act.zone()).toInstant();
        Instant cover = act.end(), now = books.now(); // cover: 보고서가 다룬 마지막 시각(다음 초)
        Map<String, GoogleOrder> orders = new LinkedHashMap<>();
        for (Stored s : lines) {
            Line l = s.line();
            GoogleOrder o = orders.computeIfAbsent(l.orderId, k -> {
                GoogleOrder n = new GoogleOrder();
                n.report = s.report();
                n.currency = l.currency;
                n.netCur = l.merchantCur;
                return n;
            });
            if (o.product.isEmpty()) o.product = l.productId;
            if (o.country.isEmpty()) o.country = l.country;
            if (!l.currency.equals(o.currency)) o.currencyMixed = true;
            String t = l.txnType.toLowerCase(java.util.Locale.ROOT);
            long amt = Math.abs(l.amount);
            if (earnings) {
                if (!l.merchantCur.equals(o.netCur)) o.netMixed = true;
                o.net = Math.addExact(o.net, l.merchantAmount);
                if (t.contains("google fee")) {
                    o.hasFee = true;
                    o.fee += t.contains("refund") ? -Math.abs(l.merchantAmount) : Math.abs(l.merchantAmount);
                } else if (t.contains("tax")) {
                    if (!t.contains("refund")) o.tax += amt;
                } else if (t.equals("charge refund")) {
                    o.hasRefund = true;
                    o.refund += amt;
                    if (l.refundType.equalsIgnoreCase("partial")) o.partial = true;
                } else if (t.equals("charge") || t.equals("charge rebill")) {
                    o.hasCharge = true;
                    o.charge += amt;
                }
            } else if (t.contains("refund")) {
                o.hasRefund = true;
                o.refund += amt;
                if (t.contains("partial")) o.partial = true;
            } else {
                o.hasCharge = true;
                o.charge += amt;
                o.tax += Math.abs(l.tax);
            }
        }
        // 원장: 보고서의 주문 번호와 같은 거래, 그리고 그 달에 사거나 환불된 거래
        String[] keys = orders.keySet().toArray(String[]::new);
        List<GoogleLedger> ledger = books.sql.query("SELECT id, kind, transaction_id, coalesce(order_id, ''), product_id, coalesce(country, ''), coalesce(currency, ''),"
                + " price_milli, purchased_at, CASE WHEN state = 'revoked' THEN revoked_at END"
                + " FROM (SELECT id, route, kind, env, transaction_id, order_id, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_purchases"
                + " UNION ALL SELECT id, route, kind, env, transaction_id, order_id, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_withdrawn_purchases) src"
                + " WHERE route = 'google' AND env = 'production' AND (transaction_id = ANY(?) OR order_id = ANY(?)"
                + " OR (price_milli > 0 AND currency IS NOT NULL AND ((purchased_at >= ? AND purchased_at < ?)"
                + " OR (state = 'revoked' AND revoked_at >= ? AND revoked_at < ?)))) ORDER BY id",
                (rs, i) -> new GoogleLedger(rs.getLong(1), rs.getString(2), rs.getString(3), rs.getString(4), rs.getString(5), rs.getString(6),
                        rs.getString(7), nullable(rs, 8), IapSql.instant(rs, 9), IapSql.instant(rs, 10)),
                keys, keys, ps, pe, ps, pe);
        Map<String, Integer> byKey = new java.util.HashMap<>();
        for (int i = 0; i < ledger.size(); i++) {
            for (String k : new String[] {ledger.get(i).txn(), ledger.get(i).order()}) {
                if (!k.isEmpty()) byKey.putIfAbsent(k, i);
            }
        }
        java.util.Set<Integer> used = new java.util.HashSet<>();
        List<Item> items = new ArrayList<>();
        orders.forEach((k, o) -> {
            Item it = new Item();
            it.key = k;
            it.reportId = o.report;
            it.productId = o.product;
            it.country = o.country;
            it.currency = o.currency;
            it.storeRefunded = o.hasRefund;
            it.storeAmount = o.hasCharge ? o.charge : -o.refund;
            if (earnings) {
                it.storeNet = o.net;
                it.storeNetCur = o.netMixed ? "" : o.netCur; // 판매자 통화가 섞이면 정산액을 한 통화로 보일 수 없다
                if (o.hasFee) it.storeFee = o.fee;
            }
            Integer li = byKey.get(k);
            if (li == null) {
                it.status = "only_store";
                items.add(it);
                return;
            }
            used.add(li);
            GoogleLedger l = ledger.get(li);
            it.purchaseId = l.id();
            it.route = "google";
            it.txnId = l.txn();
            it.ledgerAmount = l.price();
            boolean refunded = l.revoked() != null;
            it.ledgerRefunded = refunded;
            if (it.productId.isEmpty()) it.productId = l.product();
            if (o.currencyMixed || (!l.currency().isEmpty() && !l.currency().equals(o.currency))) it.reasons.add("currency");
            if (l.price() == null) {
                it.reasons.add("amount");
            } else if (o.hasCharge) {
                long price = l.price();
                boolean ok = price == o.charge || price == (earnings ? o.charge + o.tax : o.charge - o.tax);
                if (!ok) it.reasons.add("amount");
            } else if (o.hasRefund && !o.partial && o.refund != l.price()) {
                it.reasons.add("amount");
            }
            if (o.partial) it.reasons.add("partial_refund"); // 원장은 부분 환불을 모른다
            boolean byCover = refunded && cover != null && l.revoked().isBefore(cover);
            if ((o.hasRefund && !byCover) || (!o.hasRefund && byCover && !l.revoked().isBefore(ps))) it.reasons.add("refund");
            if (!o.product.isEmpty() && !l.product().isEmpty() && !o.product.equals(l.product())) it.reasons.add("product");
            it.judge();
            items.add(it);
        });
        for (int i = 0; i < ledger.size(); i++) {
            GoogleLedger l = ledger.get(i);
            if (used.contains(i) || l.price() == null || l.price() <= 0 || l.currency().isEmpty()) continue;
            Instant at = l.purchased();
            if (at.isBefore(ps) || !at.isBefore(pe)) {
                if (l.revoked() == null) continue; // 그 달의 거래가 아니다(주문 번호로만 읽혔다)
                at = l.revoked();
            }
            Item it = new Item();
            it.key = l.key();
            it.productId = l.product();
            it.country = l.country();
            it.currency = l.currency();
            it.ledgerAmount = l.price();
            it.ledgerRefunded = l.revoked() != null;
            it.purchaseId = l.id();
            it.route = "google";
            it.txnId = l.txn();
            it.status = cover == null || !at.isBefore(cover) || now.isBefore(pe) ? "pending" : "only_ledger";
            items.add(it);
        }
        return items;
    }

    /** 애플 (상품, 나라, 통화) 묶음 */
    private static final class AppleGroup {
        String product, country, currency, netCur;
        long report, qty, amount, net;
        boolean netMixed;
    }

    private List<Item> apple(Active act, List<Stored> lines) {
        Map<String, AppleGroup> groups = new LinkedHashMap<>();
        for (Stored s : lines) {
            Line l = s.line();
            AppleGroup g = groups.computeIfAbsent(l.productId + "|" + l.country + "|" + l.currency, k -> {
                AppleGroup n = new AppleGroup();
                n.product = l.productId;
                n.country = l.country;
                n.currency = l.currency;
                n.report = s.report();
                n.netCur = l.merchantCur;
                return n;
            });
            g.qty += l.quantity;
            g.amount = Math.addExact(g.amount, Math.multiplyExact((long) l.quantity, l.amount));
            g.net = Math.addExact(g.net, l.merchantAmount);
            if (!l.merchantCur.equals(g.netCur)) g.netMixed = true;
        }
        Map<String, long[]> ledger = new LinkedHashMap<>();
        Instant s = act.start(), e = act.end();
        books.sql.each("SELECT product_id, coalesce(country, ''), currency,"
                + " (count(*) FILTER (WHERE purchased_at >= ? AND purchased_at < ?) - count(*) FILTER (WHERE state = 'revoked' AND revoked_at >= ? AND revoked_at < ?))::bigint,"
                + " (coalesce(sum(price_milli) FILTER (WHERE purchased_at >= ? AND purchased_at < ?), 0)"
                + " - coalesce(sum(price_milli) FILTER (WHERE state = 'revoked' AND revoked_at >= ? AND revoked_at < ?), 0))::bigint"
                + " FROM (SELECT route, env, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_purchases"
                + " UNION ALL SELECT route, env, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_withdrawn_purchases) src"
                + " WHERE route = 'apple' AND env = 'production' AND price_milli > 0 AND currency IS NOT NULL"
                + " AND ((purchased_at >= ? AND purchased_at < ?) OR (state = 'revoked' AND revoked_at >= ? AND revoked_at < ?))"
                + " GROUP BY 1, 2, 3 ORDER BY 1, 2, 3",
                rs -> { ledger.put(rs.getString(1) + "|" + rs.getString(2) + "|" + rs.getString(3), new long[] {rs.getLong(4), rs.getLong(5)}); },
                s, e, s, e, s, e, s, e, s, e, s, e);
        // 위에서는 환불을 모두 전액으로 뺐다. 일부만 환불된 거래는 돌려주지 않은 금액을 다시 더한다(건수는 보고서처럼 환불 1건이다)
        books.sql.each("SELECT product_id, coalesce(country, ''), currency, price_milli, refund_milli_percent"
                + " FROM (SELECT route, env, product_id, country, currency, price_milli, state, revoked_at, refund_milli_percent FROM iap_purchases"
                + " UNION ALL SELECT route, env, product_id, country, currency, price_milli, state, revoked_at, refund_milli_percent FROM iap_withdrawn_purchases) src"
                + " WHERE route = 'apple' AND env = 'production' AND price_milli > 0 AND currency IS NOT NULL"
                + " AND state = 'revoked' AND revoked_at >= ? AND revoked_at < ? AND refund_milli_percent IS NOT NULL", rs -> {
            long[] l = ledger.get(rs.getString(1) + "|" + rs.getString(2) + "|" + rs.getString(3));
            long price = rs.getLong(4);
            if (l != null) l[1] = Math.addExact(l[1], price - IapJournal.refundPart(price, rs.getInt(5), rs.getString(3)));
        }, s, e);
        Instant now = books.now();
        List<Item> items = new ArrayList<>();
        groups.forEach((k, g) -> {
            Item it = new Item();
            it.key = k;
            it.reportId = g.report;
            it.productId = g.product;
            it.country = g.country;
            it.currency = g.currency;
            it.storeQty = (int) g.qty;
            it.storeAmount = g.amount;
            it.storeNet = g.net;
            it.storeNetCur = g.netMixed ? "" : g.netCur;
            if (!g.netMixed && g.netCur.equals(g.currency)) it.storeFee = g.amount - g.net; // 애플이 뗀 것(수수료와 애플이 걷어 낸 세금)
            long[] l = ledger.get(k);
            if (l == null) {
                it.status = "only_store";
                items.add(it);
                return;
            }
            it.ledgerQty = (int) l[0];
            it.ledgerAmount = l[1];
            if (l[0] != g.qty) it.reasons.add("quantity");
            if (l[1] != g.amount) it.reasons.add("amount");
            it.judge();
            items.add(it);
        });
        ledger.forEach((k, l) -> {
            if (groups.containsKey(k)) return;
            String[] parts = k.split("\\|", 3);
            Item it = new Item();
            it.key = k;
            it.productId = parts[0];
            it.country = parts[1];
            it.currency = parts[2];
            it.ledgerQty = (int) l[0];
            it.ledgerAmount = l[1];
            it.status = e == null || now.isBefore(e) ? "pending" : "only_ledger";
            items.add(it);
        });
        return items;
    }

    /** 결과를 저장한다. 같은 키는 고치고(fingerprint가 바뀌면 처리 표시를 지운다), 이번에 없는 키는 지운다 */
    static void save(IapBooks books, String kind, LocalDate p, List<Item> items) {
        books.sql.update("DELETE FROM iap_recon_items WHERE kind = ? AND period = ? AND NOT (match_key = ANY(?))",
                kind, p, items.stream().map(i -> i.key).toArray(String[]::new));
        List<Object[]> rows = new ArrayList<>(items.size());
        for (Item it : items) {
            rows.add(new Object[] {kind, p, it.key, it.status, String.join(",", it.reasons), it.reportId, it.productId, it.country, it.currency,
                    it.storeQty, it.storeAmount, it.storeRefunded, it.storeFee, it.storeNet, it.storeNetCur, it.ledgerQty, it.ledgerAmount,
                    it.ledgerRefunded, it.purchaseId, it.route, it.txnId, it.fingerprint()});
        }
        books.sql.batch("""
                INSERT INTO iap_recon_items (kind, period, match_key, status, reasons, report_id, product_id, country, currency,
                    store_quantity, store_amount_milli, store_refunded, store_fee_milli, store_net_milli, store_net_currency,
                    ledger_quantity, ledger_amount_milli, ledger_refunded, purchase_id, route, transaction_id, fingerprint, checked_at)
                VALUES (?, ?, ?, ?, coalesce(string_to_array(nullif(?::text, ''), ','), '{}'), ?, nullif(?::text, ''), nullif(?::text, ''), nullif(?::text, ''),
                    ?, ?, ?, ?, ?, nullif(?::text, ''), ?, ?, ?, ?, nullif(?::text, ''), nullif(?::text, ''), ?, now())
                ON CONFLICT (kind, period, match_key) DO UPDATE SET status = EXCLUDED.status, reasons = EXCLUDED.reasons, report_id = EXCLUDED.report_id,
                    product_id = EXCLUDED.product_id, country = EXCLUDED.country, currency = EXCLUDED.currency,
                    store_quantity = EXCLUDED.store_quantity, store_amount_milli = EXCLUDED.store_amount_milli, store_refunded = EXCLUDED.store_refunded,
                    store_fee_milli = EXCLUDED.store_fee_milli, store_net_milli = EXCLUDED.store_net_milli, store_net_currency = EXCLUDED.store_net_currency,
                    ledger_quantity = EXCLUDED.ledger_quantity, ledger_amount_milli = EXCLUDED.ledger_amount_milli, ledger_refunded = EXCLUDED.ledger_refunded,
                    purchase_id = EXCLUDED.purchase_id, route = EXCLUDED.route, transaction_id = EXCLUDED.transaction_id, checked_at = now(),
                    resolved_at = CASE WHEN iap_recon_items.fingerprint = EXCLUDED.fingerprint THEN iap_recon_items.resolved_at END,
                    resolved_by = CASE WHEN iap_recon_items.fingerprint = EXCLUDED.fingerprint THEN iap_recon_items.resolved_by END,
                    resolution = CASE WHEN iap_recon_items.fingerprint = EXCLUDED.fingerprint THEN iap_recon_items.resolution END,
                    fingerprint = EXCLUDED.fingerprint""", rows);
    }

    /** (종류, 달)의 상태별 수와 처리하지 않은 수(matched가 아닌데 사유가 없는 것) */
    static Map<String, Integer> counts(IapBooks books, String kind, LocalDate p) {
        Map<String, Integer> out = new LinkedHashMap<>();
        for (String st : STATUSES) out.put(st, 0);
        out.put("unresolved", 0);
        books.sql.each("SELECT status, count(*)::int, count(*) FILTER (WHERE status <> 'matched' AND resolved_at IS NULL)::int"
                + " FROM iap_recon_items WHERE kind = ? AND period = ? GROUP BY 1", rs -> {
            out.put(rs.getString(1), rs.getInt(2));
            out.merge("unresolved", rs.getInt(3), Integer::sum);
        }, kind, p);
        return out;
    }

    // ---- 수수료 차액 ----

    /** 같은 판매를 담아 수수료 확정을 함께 세야 하는 보고서 종류(애플 재무와 상세 재무) */
    static List<String> feeFamily(String kind) {
        if (kind.equals(IapReconParser.APPLE_FINANCIAL) || kind.equals(IapReconParser.APPLE_DETAIL)) {
            return List.of(IapReconParser.APPLE_FINANCIAL, IapReconParser.APPLE_DETAIL);
        }
        return List.of(kind);
    }

    private static String feeKeyPrefix(String kind, LocalDate p, String currency) {
        return "recon:fee:" + kind + ":" + IapPeriods.MONTH.format(p) + ":" + currency + ":";
    }

    /** 차액의 줄. 더 적어야 하면 차변 store_fee / 대변 store_receivable, 줄여야 하면 반대 */
    static List<IapJournal.Line> feeLines(long diff) {
        if (diff > 0) return List.of(IapJournal.Line.debit("store_fee", diff), IapJournal.Line.credit("store_receivable", diff));
        if (diff < 0) return List.of(IapJournal.Line.debit("store_receivable", -diff), IapJournal.Line.credit("store_fee", -diff));
        return List.of();
    }

    /** 한 통화의 수수료 차액 */
    record Fee(String currency, int items, long reportFee, long ledgerFee, long ledgerFeeVat, long confirmed, long diff) {
        Map<String, Object> view() {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("currency", currency);
            m.put("items", items);
            m.put("reportFeeMilli", reportFee);
            m.put("ledgerFeeMilli", ledgerFee);
            m.put("ledgerFeeVatMilli", ledgerFeeVat);
            m.put("confirmedMilli", confirmed);
            m.put("diffMilli", diff);
            m.put("lines", feeLines(diff).stream().map(l -> Map.of("account", l.account(), "debitMilli", l.debit(), "creditMilli", l.credit())).toList());
            return m;
        }
    }

    record FeeView(String kind, String period, Map<String, Integer> counts, List<Fee> currencies, Map<String, Object> skipped) {
        Map<String, Object> view() {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("kind", kind);
            m.put("period", period);
            m.put("counts", counts);
            m.put("currencies", currencies.stream().map(Fee::view).toList());
            m.put("skipped", skipped);
            return m;
        }
    }

    private static final class FeeSum {
        int items;
        long report;
        final List<String> txns = new ArrayList<>();
        final List<String> products = new ArrayList<>(), countries = new ArrayList<>();
    }

    private static final class Cross {
        String currency, netCurrency;
        long fee;
        int items;
    }

    /**
     * 수수료 차액. 구매 통화 = 정산 통화인 것만 차액을 내고 다른 통화는 skipped로만 보인다. 장부 쪽은 그 거래들의 store_fee와 input_vat
     * 가운데 보고서 기간에 일어난 것만 센다
     */
    FeeView feeDiff(String kind, LocalDate p) {
        if (!(kind.equals(IapReconParser.GOOGLE_EARNINGS) || kind.equals(IapReconParser.APPLE_FINANCIAL) || kind.equals(IapReconParser.APPLE_DETAIL))) {
            throw IapService.api(400, "recon_no_fee", "수수료가 없는 보고서예요(구글 Earnings와 애플 재무 보고서만)");
        }
        Map<String, Integer> counts = counts(books, kind, p);
        Active act = active(kind, p);
        if (act.ids().isEmpty()) throw books.svc.keyed(404, "not_found", "not_found");
        boolean google = kind.equals(IapReconParser.GOOGLE_EARNINGS);
        Instant from = google ? p.atStartOfDay(act.zone()).toInstant() : act.start();
        Instant to = google ? p.plusMonths(1).atStartOfDay(act.zone()).toInstant() : act.end();
        Map<String, FeeSum> byCurrency = new TreeMap<>();
        Map<String, Cross> cross = new TreeMap<>();
        int[] noLedger = {0};
        books.sql.each("SELECT status, coalesce(currency, ''), coalesce(store_net_currency, ''), store_fee_milli, coalesce(transaction_id, ''),"
                + " coalesce(product_id, ''), coalesce(country, '') FROM iap_recon_items WHERE kind = ? AND period = ? AND store_fee_milli IS NOT NULL", rs -> {
            String status = rs.getString(1), currency = rs.getString(2), netCurrency = rs.getString(3);
            long fee = rs.getLong(4);
            if (!status.equals("matched") && !status.equals("mismatch")) {
                noLedger[0]++;
                return;
            }
            if (!netCurrency.equals(currency) || currency.isEmpty()) {
                Cross c = cross.computeIfAbsent(currency + netCurrency, k -> new Cross());
                c.currency = currency;
                c.netCurrency = netCurrency;
                c.fee += fee;
                c.items++;
                return;
            }
            FeeSum a = byCurrency.computeIfAbsent(currency, k -> new FeeSum());
            a.items++;
            a.report += fee;
            if (!rs.getString(5).isEmpty()) a.txns.add(rs.getString(5));
            a.products.add(rs.getString(6));
            a.countries.add(rs.getString(7));
        }, kind, p);
        String[] prefixes = null;
        List<Fee> currencies = new ArrayList<>();
        for (Map.Entry<String, FeeSum> e : byCurrency.entrySet()) {
            String cur = e.getKey();
            FeeSum a = e.getValue();
            // 수수료(store_fee)와 수수료 부가세(input_vat). 환불·반대 분개가 되돌린 것도 같은 계정이라 함께 더해진다
            String cols = "SELECT coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account = 'store_fee'), 0)::bigint,"
                    + " coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account = 'input_vat'), 0)::bigint"
                    + " FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id";
            long[] ledger = google
                    ? books.sql.first(cols + " WHERE j.route = 'google' AND j.transaction_id = ANY(?) AND j.currency = ? AND l.account IN ('store_fee', 'input_vat')"
                            + " AND j.occurred_at >= ? AND j.occurred_at < ?", (rs, i) -> new long[] {rs.getLong(1), rs.getLong(2)},
                            a.txns.toArray(String[]::new), cur, from, to)
                    : books.sql.first(cols + " JOIN unnest(?::text[], ?::text[]) AS g(prod, country) ON g.prod = j.product_id AND g.country = coalesce(j.country, '')"
                            + " WHERE j.route = 'apple' AND j.currency = ? AND l.account IN ('store_fee', 'input_vat') AND j.occurred_at >= ? AND j.occurred_at < ?",
                            (rs, i) -> new long[] {rs.getLong(1), rs.getLong(2)},
                            a.products.toArray(String[]::new), a.countries.toArray(String[]::new), cur, from, to);
            // 이미 적은 확정(같은 판매를 담은 보고서 종류 모두). ^@는 앞부분이 같은지다
            prefixes = feeFamily(kind).stream().map(k -> feeKeyPrefix(k, p, cur)).toArray(String[]::new);
            long confirmed = books.sql.count("SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint FROM iap_journal j"
                    + " JOIN iap_journal_lines l ON l.journal_id = j.id WHERE j.event_key ^@ ANY(?::text[]) AND l.account = 'store_fee'", (Object) prefixes);
            currencies.add(new Fee(cur, a.items, a.report, ledger[0], ledger[1], confirmed, a.report - ledger[0] - ledger[1] - confirmed));
        }
        Map<String, Object> skipped = new LinkedHashMap<>();
        skipped.put("noLedger", noLedger[0]);
        skipped.put("crossCurrency", cross.values().stream().map(c -> Map.<String, Object>of("currency", c.currency, "netCurrency", c.netCurrency,
                "feeMilli", c.fee, "items", c.items)).toList());
        return new FeeView(kind, IapPeriods.MONTH.format(p), counts, currencies, skipped);
    }

    record Confirmed(int status, Map<String, Object> body) {}

    private static Confirmed nothing() {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("posted", false);
        m.put("diffMilli", 0);
        return new Confirmed(200, m);
    }

    /** 한 통화의 수수료 차액을 조정 분개로 적는다. 대사 결과가 모두 처리돼 있어야 한다 */
    Confirmed confirm(String kind, LocalDate p, String currency, String actor) {
        IapLedgerConfig cfg = books.requireConfig();
        Confirmed out = books.longTx(() -> {
            // 같은 판매를 담은 보고서 종류를 모두 잠근다(늘 같은 순서)
            for (String k : feeFamily(kind)) lock(books, k, p);
            FeeView v = feeDiff(kind, p);
            if (v.counts().get("unresolved") > 0) {
                throw new IapApiException(409, "recon_unresolved", "처리하지 않은 대사 결과가 있어요. 먼저 사유를 적어 닫아 주세요", Map.of("counts", v.counts()));
            }
            Fee f = v.currencies().stream().filter(x -> x.currency().equals(currency)).findFirst()
                    .orElseThrow(() -> books.svc.keyed(404, "not_found", "not_found"));
            if (f.diff() == 0) return nothing();
            String prefix = feeKeyPrefix(kind, p, currency);
            long n = books.sql.count("SELECT count(*) FROM iap_journal WHERE event_key ^@ ?::text", prefix);
            Instant occurred = cfg.monthEnd(p).minusSeconds(1), now = books.now();
            if (now.isBefore(occurred)) occurred = now;
            String memo = "정산 대사 수수료 차액 " + kind + " " + IapPeriods.MONTH.format(p) + " " + currency + ": 보고서 " + IapReports.formatMilli(f.reportFee())
                    + ", 장부 추정 " + IapReports.formatMilli(f.ledgerFee()) + ", 앞서 확정 " + IapReports.formatMilli(f.confirmed());
            if (f.ledgerFeeVat() != 0) memo += ", 장부 수수료 부가세 " + IapReports.formatMilli(f.ledgerFeeVat());
            IapJournal.Entry e = new IapJournal.Entry(prefix + (n + 1), "adjustment");
            e.currency = currency;
            e.occurredAt = occurred;
            e.basis = "confirmed";
            e.memo = memo;
            e.actor = actor;
            e.lines = feeLines(f.diff());
            Long id = journal.insert(e);
            if (id == null) return nothing();
            LocalDate period = books.sql.first("SELECT period FROM iap_journal WHERE id = ?", (rs, i) -> rs.getObject(1, LocalDate.class), id);
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("id", id);
            m.put("period", IapPeriods.MONTH.format(period));
            m.put("posted", true);
            m.put("diffMilli", f.diff());
            return new Confirmed(201, m);
        });
        if (out.status() == 201) {
            log.info("iap recon fee confirmed: kind={} period={} currency={} diff={} journal={} actor={}", kind, IapPeriods.MONTH.format(p), currency,
                    out.body().get("diffMilli"), out.body().get("id"), actor);
        }
        return out;
    }

    // ---- 보관 삭제 ----

    /** 보관 기간이 지난 보고서와 대사 결과를 지운다(장부와 같은 기간, 보류한 달은 남긴다). 지운 보고서 수 */
    static long purge(IapBooks books, Instant now) {
        LocalDate before = books.requireConfig().purgeBefore(now);
        if (before == null) return 0;
        String held = "NOT EXISTS (SELECT 1 FROM iap_periods hp WHERE hp.period = x.period AND hp.purge_hold_until >= (now() AT TIME ZONE 'UTC')::date)";
        books.sql.update("DELETE FROM iap_recon_items WHERE id IN (SELECT id FROM iap_recon_items x WHERE period < ? AND " + held + " ORDER BY id LIMIT ?)",
                before, IapBooksJob.PURGE_BATCH);
        int n = books.sql.update("DELETE FROM iap_recon_reports WHERE id IN (SELECT id FROM iap_recon_reports x WHERE period < ? AND " + held + " ORDER BY id LIMIT ?)",
                before, IapBooksJob.PURGE_BATCH);
        if (n > 0) log.info("iap recon purge: reports={} (periods before {})", n, IapPeriods.MONTH.format(before));
        return n;
    }
}
