package io.github.dj258255.iapkit;

import java.time.Duration;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZonedDateTime;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.function.BooleanSupplier;

/**
 * 수익 인식(recognition 분개)과 구독 거래의 서비스 기간(Go판 recognize.go).
 * 구독 구매가 적은 선수수익을 서비스 기간에 걸쳐 끝난 달마다 매출로 옮긴다. 거래 하나와 달 하나마다 분개 하나
 * (키 recognition:&lt;route&gt;:&lt;거래&gt;:&lt;YYYY-MM&gt;). 누적 내림이라 거래 하나의 인식 합은 정확히 구매 분개의 선수수익이다.
 * 환불된 거래는 환불 시각 전에 끝난 달까지만 인식한다. 적은 달은 고치지 않고 다음 달에 차액을 함께 적는다.
 */
class IapRecognition {
    /** 다음 거래의 시작이 달력 계산의 끝보다 이만큼 넘게 늦으면 결제가 비어 있던 날로 본다 */
    static final Duration SERVICE_SLACK = Duration.ofDays(4);
    private static final DateTimeFormatter MONTH = DateTimeFormatter.ofPattern("yyyy-MM");

    private static final String CHAIN = """
            (SELECT id, route, transaction_id, original_id, product_id, kind, env, purchased_at, service_period_start, service_period_end FROM iap_purchases
            UNION ALL SELECT id, route, transaction_id, original_id, product_id, kind, env, purchased_at, service_period_start, service_period_end FROM iap_withdrawn_purchases)""";
    /** 탈퇴 보관 테이블보다 원래 테이블을 먼저 본다 */
    private static final String SUBS = """
            (SELECT 0 AS src, route, original_id, product_id, plan_id, expires_at, grace_until, latest_transaction_id FROM iap_subscriptions
            UNION ALL SELECT 1, route, original_id, product_id, plan_id, expires_at, grace_until, latest_transaction_id FROM iap_withdrawn_subscriptions)""";

    /**
     * 인식할 것이 남은 구독 거래((route, transaction_id) 순 keyset). 끝난 달만 볼 때는 끝난 달이 남았을 수 있는 거래만 고른다.
     * 자리 표시: route, txn, 거름 경계(limit이 든 달, 없으면 null), 앞 달 경계, 거름 경계, LIMIT
     */
    private static final String CANDIDATES = """
            SELECT p.route, p.transaction_id FROM iap_journal p
            CROSS JOIN LATERAL (SELECT sum(l.credit_milli - l.debit_milli) AS remaining, max(j.occurred_at) FILTER (WHERE j.kind = 'recognition') AS last_recog
                FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
                WHERE j.route = p.route AND j.transaction_id = p.transaction_id AND l.account = 'deferred_revenue') b
            WHERE p.kind = 'purchase' AND p.purchase_kind = 'subscription' AND p.transaction_id IS NOT NULL
              AND (p.route, p.transaction_id) > (?, ?) AND b.remaining <> 0
              AND (?::timestamptz IS NULL OR coalesce(b.last_recog < ?::timestamptz, p.occurred_at < ?::timestamptz))
            ORDER BY p.route, p.transaction_id LIMIT ?""";

    /** 서비스 기간 [start, end). source는 end를 어디서 얻었는지(reported, next, extension, plan, store) */
    record Span(Instant start, Instant end, String source) {}

    /** 후보를 도는 자리. 빈 값이면 처음부터 */
    record Cursor(String route, String txn) {
        static final Cursor START = new Cursor("", "");

        boolean isStart() { return route.isEmpty() && txn.isEmpty(); }
    }

    record Walk(Cursor next, boolean done) {}

    static final class Plan {
        boolean ok, unknown, revoked;
        long n, posted, rowId;
        Span span;
        int days;
        String productId = "", country = "", currency = "";
        LocalDate purchasePeriod;
        List<IapLedgerConfig.RecogEntry> entries = List.of();

        long remaining() { return n - posted; }
    }

    static final class Status {
        int due, dueStale, unknown;
    }

    /** 처음 실패를 함께 돌려준다 */
    static final class Result {
        int posted;
        Cursor next;
        boolean done;
        RuntimeException error;
    }

    private final IapBooks books;
    private final IapJournal journal;

    IapRecognition(IapBooks books, IapJournal journal) {
        this.books = books;
        this.journal = journal;
    }

    private record Txn(long id, String original, String product, String kind, Instant purchasedAt, Instant reportedStart, Instant reportedEnd) {}

    private record Sub(Instant expires, Instant grace, String latest, String product, String plan) {}

    /**
     * 구독 거래 하나의 서비스 기간(Go판 iapServicePeriod). 스토어가 거래에 준 기간이 있으면 그것, 없으면 다음 거래의 시작,
     * 스토어 만료 시각, 요금제 주기의 달력 계산 순이고 운영자 연장 전의 만료 시각에서 자른다. 끝을 아직 모르면 null.
     */
    Span servicePeriod(String route, String txn) {
        Txn t = books.sql.first("SELECT c.id, coalesce(c.original_id,''), c.product_id, c.kind, c.purchased_at, c.service_period_start, c.service_period_end FROM "
                        + CHAIN + " c WHERE c.route=? AND c.transaction_id=? ORDER BY c.id LIMIT 1",
                (rs, i) -> new Txn(rs.getLong(1), rs.getString(2), rs.getString(3), rs.getString(4), IapSql.instant(rs, 5), IapSql.instant(rs, 6), IapSql.instant(rs, 7)),
                route, txn);
        if (t == null) return null; // 원장 줄이 없다
        if (!t.kind().equals("subscription")) throw new IllegalStateException("iapkit: service period is only for subscriptions");
        Instant start = t.purchasedAt();
        if (t.reportedStart() != null && t.reportedEnd() != null && t.reportedEnd().isAfter(t.reportedStart())) {
            return new Span(t.reportedStart(), t.reportedEnd(), "reported");
        }
        Sub sub = books.sql.first("SELECT s.expires_at, s.grace_until, coalesce(s.latest_transaction_id, ''), s.product_id, s.plan_id FROM " + SUBS
                        + " s WHERE s.route=? AND s.original_id=? ORDER BY s.src LIMIT 1",
                (rs, i) -> new Sub(IapSql.instant(rs, 1), IapSql.instant(rs, 2), rs.getString(3), rs.getString(4), rs.getString(5) == null ? "" : rs.getString(5)),
                route, t.original());
        String plan = sub != null && sub.product().equals(t.product()) ? sub.plan() : "";
        int months = planMonths(route, t.product(), plan);
        Instant calEnd = null;
        if (months > 0) {
            // 달력 계산은 회계 시간대의 날짜로 한다
            var zone = books.config.zone;
            ZonedDateTime first = null;
            if (route.equals("apple")) {
                Instant at = books.sql.first("SELECT min(c.purchased_at) FROM " + CHAIN + " c WHERE c.route=? AND c.original_id=? AND c.env='production'",
                        (rs, i) -> IapSql.instant(rs, 1), route, t.original());
                if (at != null) first = at.atZone(zone);
            }
            calEnd = IapLedgerConfig.calendarEnd(route, start.atZone(zone), first, months).toInstant();
        }
        Instant next = books.sql.first("SELECT c.purchased_at FROM " + CHAIN + " c WHERE c.route=? AND c.original_id=? AND c.env='production'"
                + " AND (c.purchased_at, c.id) > (?, ?) ORDER BY c.purchased_at, c.id LIMIT 1", (rs, i) -> IapSql.instant(rs, 1), route, t.original(), start, t.id());
        if (next != null) {
            Span sp = new Span(start, next, "next");
            Instant ext = extendedFrom(route, t.original(), start, next);
            if (ext != null) sp = new Span(start, ext, "extension");
            if (calEnd != null && sp.end().isAfter(calEnd.plus(SERVICE_SLACK))) sp = new Span(start, calEnd, "plan");
            return sp;
        }
        if (sub != null && sub.grace() == null && (sub.latest().isEmpty() || sub.latest().equals(txn)) && sub.expires().isAfter(start)) {
            Instant ext = extendedFrom(route, t.original(), start, sub.expires());
            return ext != null ? new Span(start, ext, "extension") : new Span(start, sub.expires(), "store");
        }
        return calEnd != null ? new Span(start, calEnd, "plan") : null;
    }

    /** 이 거래의 기간 안에서 처음 한 운영자 연장 전의 만료 시각. 없으면 null */
    private Instant extendedFrom(String route, String original, Instant start, Instant before) {
        return books.sql.first("SELECT min(expires_before) FROM iap_extensions WHERE route=? AND original_id=? AND done_at IS NOT NULL"
                + " AND expires_before > ? AND expires_before < ?", (rs, i) -> IapSql.instant(rs, 1), route, original, start, before);
    }

    /** 요금제 주기의 달 수(month 1, year 12, 모르면 0) */
    private int planMonths(String route, String product, String plan) {
        Map<String, String> periods = new HashMap<>();
        books.sql.each("SELECT plan_id, period FROM iap_plans WHERE route=? AND product_id=?", rs -> periods.put(rs.getString(1), rs.getString(2)), route, product);
        String period = periods.get(plan);
        if (period == null) period = periods.get("");
        if (period == null) {
            var distinct = new java.util.HashSet<>(periods.values());
            if (distinct.size() == 1) period = distinct.iterator().next();
        }
        if ("month".equals(period)) return 1;
        return "year".equals(period) ? 12 : 0;
    }

    /** 거래 하나에서 limit까지 끝난 달의 인식 분개를 계산한다(넣지는 않는다). limit이 null이면 남은 일정 전부 */
    Plan plan(IapLedgerConfig cfg, String route, String txn, Instant limit) {
        Plan p = new Plan();
        String[] kind = new String[1];
        books.sql.each("""
                SELECT coalesce(j.product_id, ''), coalesce(j.purchase_kind, ''), coalesce(j.country, ''), j.currency, j.period,
                    coalesce(sum(l.credit_milli - l.debit_milli) FILTER (WHERE l.account = 'deferred_revenue'), 0)::bigint
                FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id WHERE j.event_key = ?
                GROUP BY j.id""", rs -> {
            p.productId = rs.getString(1);
            kind[0] = rs.getString(2);
            p.country = rs.getString(3);
            p.currency = rs.getString(4);
            p.purchasePeriod = rs.getObject(5, LocalDate.class);
            p.n = rs.getLong(6);
        }, IapJournal.purchaseKey(route, txn));
        if (!"subscription".equals(kind[0]) || p.n <= 0) return p;
        if (journal.refunds(route, txn).open() != 0) return p; // 환불 분개가 선수수익을 0으로 만들었다
        Instant[] last = new Instant[1];
        books.sql.each("""
                SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint, max(j.occurred_at)
                FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
                WHERE j.route=? AND j.transaction_id=? AND j.kind='recognition' AND l.account='deferred_revenue'""", rs -> {
            p.posted = rs.getLong(1);
            last[0] = IapSql.instant(rs, 2);
        }, route, txn);
        p.ok = true;
        IapJournal.Row cur = journal.reread(route, txn);
        if (cur != null) p.rowId = cur.id();
        if (cur != null && cur.state().equals("revoked") && cur.revokedAt() != null) {
            p.revoked = true;
            if (limit == null || cur.revokedAt().isBefore(limit)) limit = cur.revokedAt();
        }
        p.span = servicePeriod(route, txn);
        if (p.span == null) {
            p.unknown = true;
            return p;
        }
        LocalDate first = last[0] == null ? null : cfg.period(last[0]).plusMonths(1); // 적은 달은 고치지 않는다
        IapLedgerConfig.Schedule s = cfg.schedule(p.span.start(), p.span.end(), p.n, p.posted, p.currency, first, limit);
        p.days = s.days();
        p.entries = s.entries();
        return p;
    }

    /** 거래 하나의 끝난 달 인식 분개를 넣는다(부르는 쪽의 트랜잭션, 그 거래의 장부 잠금 안에서). 넣은 수를 준다 */
    int post(IapLedgerConfig cfg, String route, String txn, Instant now) {
        Plan p = plan(cfg, route, txn, now);
        if (!p.ok) return 0;
        int n = 0;
        for (IapLedgerConfig.RecogEntry r : p.entries) {
            IapJournal.Entry e = new IapJournal.Entry("recognition:" + route + ":" + txn + ":" + MONTH.format(r.month()), "recognition");
            e.rowId = p.rowId;
            e.route = route;
            e.txn = txn;
            e.productId = p.productId;
            e.purchaseKind = "subscription";
            e.country = p.country;
            e.currency = p.currency;
            e.occurredAt = cfg.monthEnd(r.month()).minusSeconds(1);
            e.memo = "service " + cfg.civil(p.span.start()) + "~" + cfg.civil(p.span.end()) + " " + p.days + "d (" + p.span.source()
                    + "), through " + r.through() + "d";
            e.lines = List.of(IapJournal.Line.debit("deferred_revenue", r.amount()), IapJournal.Line.credit("revenue", r.amount()));
            if (r.amount() < 0) {
                e.lines = List.of(IapJournal.Line.debit("revenue", -r.amount()), IapJournal.Line.credit("deferred_revenue", -r.amount()));
                e.memo += ", true-up";
            }
            if (journal.insert(e) != null) n++;
        }
        return n;
    }

    private interface Visit {
        void visit(String route, String txn);
    }

    /**
     * from 다음의 후보마다 f를 부른다. due가 null이면 모든 후보. max가 0보다 크면 그만큼만.
     * stop이 참이 돼 끊긴 후보는 자리에 넣지 않는다(다음에 다시 본다).
     */
    private Walk each(IapLedgerConfig cfg, Cursor from, Instant due, int max, BooleanSupplier stop, Visit f) {
        Instant dueCur = null, duePrev = null;
        if (due != null) {
            LocalDate m = cfg.period(due);
            dueCur = m.atStartOfDay(cfg.zone).toInstant();
            duePrev = m.minusMonths(1).atStartOfDay(cfg.zone).toInstant();
        }
        Cursor cur = from;
        int seen = 0;
        while (!stop.getAsBoolean()) {
            int page = IapJournal.BATCH;
            if (max > 0 && max - seen < page) page = max - seen;
            List<Cursor> list = books.sql.query(CANDIDATES, (rs, i) -> new Cursor(rs.getString(1), rs.getString(2)),
                    cur.route(), cur.txn(), dueCur, duePrev, dueCur, page);
            for (Cursor c : list) {
                f.visit(c.route(), c.txn());
                if (stop.getAsBoolean()) return new Walk(cur, false);
                cur = c;
                seen++;
            }
            if (list.size() < page) return new Walk(cur, true);
            if (max > 0 && seen >= max) return new Walk(cur, false);
        }
        return new Walk(cur, false);
    }

    /** 끝난 달의 수익 인식을 처음부터 끝까지 채운다(마감 전 따라잡기) */
    Result recognize() { return recognize(Cursor.START, 0, () -> false); }

    Result recognize(Cursor from, int max, BooleanSupplier stop) {
        IapLedgerConfig cfg = books.requireConfig();
        Instant now = books.now();
        Result res = new Result();
        res.next = from;
        try {
            Walk w = each(cfg, from, now, max, stop, (route, txn) -> {
                int[] n = new int[1];
                try {
                    books.journalTx(route, txn, () -> {
                        n[0] = post(cfg, route, txn, now);
                        return n[0] > 0;
                    });
                    res.posted += n[0];
                } catch (RuntimeException e) {
                    if (!stop.getAsBoolean() && res.error == null) {
                        res.error = new IllegalStateException("recognition route=" + route + ": " + IapJournal.safeMessage(e));
                    }
                }
            });
            res.next = w.next();
            res.done = w.done();
        } catch (RuntimeException e) {
            if (!stop.getAsBoolean() && res.error == null) res.error = new IllegalStateException(IapJournal.safeMessage(e));
        }
        return res;
    }

    /** limit까지 끝난 달 가운데 인식되지 않은 것이 있는 거래를 센다(건강 점검, 마감 확인) */
    Status status(IapLedgerConfig cfg, Instant limit, Instant staleBefore) {
        Status st = new Status();
        each(cfg, Cursor.START, limit, 0, () -> false, (route, txn) -> {
            Plan p = plan(cfg, route, txn, limit);
            if (!p.ok) return;
            if (p.unknown) st.unknown++;
            else if (!p.entries.isEmpty()) {
                st.due++;
                if (!cfg.monthEnd(p.entries.get(0).month()).isAfter(staleBefore)) st.dueStale++;
            }
        });
        return st;
    }

    /** 통화별 남은 선수수익의 내역. balance = scheduled + unscheduled + other */
    static final class Remain {
        long balance, scheduled, unscheduled;
        int unknown;

        Map<String, Object> view(String currency) {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("currency", currency);
            m.put("balanceMilli", balance);
            m.put("scheduledMilli", scheduled);
            m.put("unscheduledMilli", unscheduled);
            m.put("otherMilli", balance - scheduled - unscheduled);
            m.put("unknownCount", unknown);
            return m;
        }
    }

    private record Cell(String currency, String purchasePeriod, String month) {}

    /** 앞으로의 인식 일정(결제한 달 × 인식하는 달)과 통화별 남은 내역 */
    record Deferred(List<Map<String, Object>> schedule, Map<String, Remain> remain) {}

    Deferred deferred(IapLedgerConfig cfg, Instant now) {
        Map<Cell, long[]> cells = new TreeMap<>(Comparator.comparing(Cell::currency).thenComparing(Cell::purchasePeriod).thenComparing(Cell::month));
        Map<String, Remain> remain = new TreeMap<>();
        each(cfg, Cursor.START, null, 0, () -> false, (route, txn) -> {
            Plan p = plan(cfg, route, txn, null);
            if (!p.ok) return;
            Remain r = remain.computeIfAbsent(p.currency, k -> new Remain());
            long left = p.remaining();
            if (p.unknown) r.unknown++;
            for (IapLedgerConfig.RecogEntry e : p.entries) {
                long[] c = cells.computeIfAbsent(new Cell(p.currency, MONTH.format(p.purchasePeriod), MONTH.format(e.month())), k -> new long[2]);
                c[0] += e.amount();
                if (!cfg.monthEnd(e.month()).isAfter(now)) c[1] = 1;
                r.scheduled += e.amount();
                left -= e.amount();
            }
            r.unscheduled += left;
        });
        List<Map<String, Object>> out = new ArrayList<>();
        cells.forEach((k, v) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("currency", k.currency());
            m.put("purchasePeriod", k.purchasePeriod());
            m.put("month", k.month());
            m.put("amountMilli", v[0]);
            if (v[1] == 1) m.put("due", true);
            out.add(m);
        });
        return new Deferred(out, remain);
    }
}
