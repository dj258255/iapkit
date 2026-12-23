package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Duration;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneOffset;
import java.time.ZonedDateTime;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.concurrent.CompletableFuture;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/** 회계 불변식, 달 길이, 경합을 한꺼번에 보는 시험(Go판 ledger_review_test.go) */
@SuppressWarnings("unchecked")
class LedgerReviewTest extends LedgerTestBase {
    @Autowired PlatformTransactionManager txm;

    private Map<String, Object> ok(String method, String path, Object body) throws Exception {
        Resp r = admin(method, path, "ops-a", body);
        assertEquals(200, r.status(), path + " " + r.body());
        return r.body();
    }

    private Object trialBalance(String month) throws Exception { return ok("GET", "/admin/iap/ledger/trial-balance?period=" + month, null).get("rows"); }

    @Test
    void gapMonthAfterClose() throws Exception {
        at("2031-06-15 12:00");
        buy("p-mar", "2031-03-10 10:00").product().save();
        fill();
        ok("POST", "/admin/iap/ledger/periods/2031-03/close", null);
        Object snap = trialBalance("2031-03");
        buy("p-jan", "2031-01-20 10:00").product().save();
        fill();
        Journal j = get("purchase:apple:p-jan");
        assertEquals("2031-04 2031-01", j.period() + " " + j.origin());
        assertEquals(snap, trialBalance("2031-03"));
        assertEquals(0, count("SELECT count(*) FROM iap_periods WHERE state='open' AND period < '2031-03-01'"));
        Resp r = admin("POST", "/admin/iap/ledger/adjustments", "ops-a", Map.of("period", "2031-02", "currency", "KRW", "reason", "빈 달 시험",
                "lines", List.of(Map.of("account", "adjustment", "debitMilli", 1000), Map.of("account", "revenue", "creditMilli", 1000))));
        assertEquals("409 ledger_period_closed", r.status() + " " + errCode(r.body()));
        jdbc.update("INSERT INTO iap_periods(period) VALUES ('2031-02-01') ON CONFLICT DO NOTHING");
        String message = "";
        try {
            jdbc.update("INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES ('direct-gap', 'adjustment', 'KRW', '2031-02-02', '2031-02-01', 'estimated')");
        } catch (org.springframework.dao.DataAccessException e) {
            message = e.getMessage();
        }
        assertTrue(message.contains("is not open"), message);
    }

    @Test
    void stageGivesUpOnSlowLock() throws Exception {
        at("2031-06-15 12:00");
        buy("slow-1", "2031-06-10 10:00").product().save();
        jdbc.update("INSERT INTO iap_periods(period) VALUES ('2031-06-01') ON CONFLICT DO NOTHING");
        Duration old = job.stageMax;
        job.stageMax = Duration.ofMillis(1500);
        try (var hold = jdbc.getDataSource().getConnection()) {
            hold.setAutoCommit(false);
            try (var st = hold.createStatement()) {
                st.execute("SELECT pg_advisory_xact_lock(hashtextextended('iapkit.ledger.periods', 0))");
                st.execute("SELECT 1 FROM iap_periods WHERE period='2031-06-01' FOR UPDATE");
            }
            long start = System.nanoTime();
            assertEquals(0, job.stage(Duration.ofSeconds(30)));
            assertTrue(Duration.ofNanos(System.nanoTime() - start).compareTo(Duration.ofSeconds(7)) < 0);
            assertNull(get("purchase:apple:slow-1"));
            hold.rollback();
            hold.setAutoCommit(true);
        } finally {
            job.stageMax = old;
        }
        job.stage(Duration.ofSeconds(30));
        assertNotNull(get("purchase:apple:slow-1"));
    }

    @Test
    void recognitionResumes() throws Exception {
        at("2031-05-15 12:00");
        plan("ledger.monthly", "month");
        for (int i = 0; i < 7; i++) {
            buy("res-" + i, "2031-03-10 10:00").save();
            sub("res-" + i, "ledger.monthly", "2031-04-10 10:00", null, "res-" + i);
        }
        journal.fill();
        IapRecognition.Cursor cur = IapRecognition.Cursor.START;
        int calls = 0;
        while (true) {
            calls++;
            IapRecognition.Result r = recognition.recognize(cur, 3, () -> false);
            assertNull(r.error);
            if (r.done) break;
            assertTrue(!r.next.equals(cur) && calls <= 10, String.valueOf(r.next));
            cur = r.next;
        }
        assertEquals(3, calls);
        for (int i = 0; i < 7; i++) assertEquals(0L, balance("res-" + i, "deferred_revenue"));
    }

    @Test
    void purgedSourceRaisesNoAlarm() throws Exception {
        at("2031-06-15 12:00");
        plan("ledger.monthly", "month");
        buy("gone-1", "2031-03-10 10:00").save();
        sub("gone-1", "ledger.monthly", "2031-04-10 10:00", null, "gone-1");
        buy("gone-2", "2031-03-11 10:00").product().revoked(kst("2031-03-12 10:00")).save();
        fill();
        int before = journals("%");
        jdbc.update("DELETE FROM iap_subscriptions");
        jdbc.update("DELETE FROM iap_purchases");
        fill();
        assertEquals(before, journals("%"));
        Map<String, Object> h = ok("GET", "/admin/iap/ledger/health", null);
        assertEquals(true, h.get("ok"), String.valueOf(h));
        for (String k : List.of("missingPurchases", "missingRefunds", "missingReversals", "recognitionDue", "recognitionUnknown")) {
            assertEquals(0, ((Number) h.get(k)).intValue(), k);
        }
        for (String m : List.of("2031-03", "2031-04", "2031-05")) ok("POST", "/admin/iap/ledger/periods/" + m + "/close", null);
    }

    @Test
    void hiddenWithoutAdminAndNoLeak() throws Exception {
        at("2031-06-15 12:00");
        for (String route : List.of("GET health", "GET journal", "GET journal/1", "GET trial-balance?period=2031-04", "GET summary", "GET deferred", "GET periods",
                "POST periods/2031-04/close", "POST periods/2031-04/reopen", "POST periods/2031-04/review", "POST periods/2031-04/hold",
                "GET export?period=2031-04", "POST adjustments", "GET accounts/revenue?period=2031-04&currency=KRW", "GET general?year=2031&currency=KRW")) {
            String[] r = route.split(" ");
            assertEquals(404, call(r[0], "/admin/iap/ledger/" + r[1], null, "{\"reason\":\"x\"}").status(), route);
        }
        String token = "purchase-token-must-not-leak-123456";
        buy(token, "2031-04-10 10:00").route("google").product().save();
        fill();
        for (String p : List.of("journal", "export?period=2031-04&kind=lines", "health", "deferred", "summary", "accounts/revenue?period=2031-04&currency=KRW")) {
            var res = send("GET", "/admin/iap/ledger/" + p, "", null);
            String body = res.getContentAsString();
            assertEquals(200, res.getStatus(), p);
            assertTrue(!body.contains(token) && !body.contains("\"userId\""), p + " " + body);
        }
    }

    @Test
    void concurrentRecognition() throws Exception {
        at("2031-06-15 12:00");
        plan("ledger.monthly", "month");
        for (int i = 0; i < 12; i++) {
            buy("cr-" + i, String.format("2031-01-%02d 10:00", 20 + i)).save();
            sub("cr-" + i, "ledger.monthly", String.format("2031-02-%02d 10:00", 17 + i % 12), null, "cr-" + i);
        }
        journal.fill();
        List<CompletableFuture<IapRecognition.Result>> runs = new ArrayList<>();
        for (int i = 0; i < 4; i++) runs.add(CompletableFuture.supplyAsync(() -> recognition.recognize()));
        for (var f : runs) assertNull(f.get().error);
        assertEquals(0, count("SELECT count(*) FROM (SELECT transaction_id, period FROM iap_journal WHERE kind='recognition' GROUP BY 1, 2 HAVING count(*) > 1) d"));
        for (int i = 0; i < 12; i++) assertEquals(0L, balance("cr-" + i, "deferred_revenue"), "cr-" + i);
    }

    @Test
    void googleMonthEndChain() {
        at("2031-07-15 12:00");
        plan("ledger.monthly", "month");
        String[] ats = {"2031-01-31 10:00", "2031-02-28 10:00", "2031-03-28 10:00", "2031-04-28 10:00"};
        for (int i = 0; i < ats.length; i++) buy("g31-" + i, ats[i]).original("g31").save();
        sub("g31", "ledger.monthly", "2031-05-28 10:00", null, "g31-3");
        buy("g331-0", "2031-03-31 10:00").original("g331").save();
        buy("g331-1", "2031-04-30 10:00").original("g331").save();
        sub("g331", "ledger.monthly", "2031-05-30 10:00", null, "g331-1");
        for (String[] c : new String[][] {{"g31-0", "2031-02-28", "next", "28"}, {"g31-1", "2031-03-28", "next", "28"}, {"g31-2", "2031-04-28", "next", "31"},
                {"g31-3", "2031-05-28", "store", "30"}, {"g331-0", "2031-04-30", "next", "30"}, {"g331-1", "2031-05-30", "store", "30"}}) {
            IapRecognition.Span sp = recognition.servicePeriod("apple", c[0]);
            LocalDate start = sp.start().atZone(SEOUL).toLocalDate(), end = sp.end().atZone(SEOUL).toLocalDate();
            assertEquals(c[1] + " " + c[2] + " " + c[3], end + " " + sp.source() + " " + java.time.temporal.ChronoUnit.DAYS.between(start, end), c[0]);
        }
        fill();
        assertEquals(Map.of("2031-02", 357_000L, "2031-03", 9_643_000L), recog("g31-1"));
        for (String txn : List.of("g31-0", "g31-1", "g31-2", "g31-3", "g331-0", "g331-1")) assertEquals(0L, balance(txn, "deferred_revenue"), txn);
    }

    record Event(Instant at, Runnable run) {}

    record Txn(String txn, String currency, long price) {}

    private static String fmt(ZonedDateTime t) { return t.format(java.time.format.DateTimeFormatter.ofPattern("yyyy-MM-dd HH:mm")); }

    /**
     * 여러 시작일(28~31일, 윤년), 월·연 구독과 갱신 사슬, 한 번 사는 상품, 세 통화, 늦게 아는 환불과 되돌림, 달마다 마감을 섞어 몇 해를 흘린 뒤:
     * 분개의 차대가 맞고, 환불로 끝난 거래의 잔액은 0, 살아 있는 거래는 선수수익 0에 매출 = P − V, 받을 돈 = P − F, 닫힌 달은 그대로
     */
    @ParameterizedTest
    @ValueSource(longs = {1, 2, 3, 4, 5, 6, 7, 8})
    void invariants(long seed) throws Exception {
        Random rng = new Random(seed);
        books.config = IapLedgerConfig.of(seoul().feeRate(in -> in.kind().equals("product") ? 3000 : 1500).build());
        plan("ledger.monthly", "month");
        plan("ledger.yearly", "year");
        List<Event> events = new ArrayList<>();
        List<Txn> txns = new ArrayList<>();
        String[][] currencies = {{"KRW", "KR", "11000000"}, {"USD", "US", "9990"}, {"BHD", "BH", "3995"}};
        for (int i = 0; i < 36; i++) {
            String[] c = currencies[rng.nextInt(currencies.length)];
            long price = Long.parseLong(c[2]);
            int day = new int[] {1, 15, 28, 29, 30, 31}[rng.nextInt(6)];
            LocalDate month = LocalDate.of(2031 + rng.nextInt(2), 1 + rng.nextInt(12), 1);
            ZonedDateTime start = month.withDayOfMonth(Math.min(day, month.lengthOfMonth())).atTime(rng.nextInt(24), rng.nextInt(60)).atZone(SEOUL);
            String original = "o" + i;
            int shape = rng.nextInt(5);
            if (shape <= 1) {
                String txn = (shape == 0 ? "p" : "y") + i;
                Buy b = buy(txn, fmt(start)).currency(c[0]).country(c[1]).price(price);
                if (shape == 0) b.product();
                else b.original(original).productId("ledger.yearly");
                txns.add(new Txn(txn, c[0], price));
                String expires = fmt(start.plusMonths(12));
                events.add(new Event(start.toInstant(), () -> {
                    b.save();
                    if (shape == 1) sub(original, "ledger.yearly", expires, null, txn);
                }));
                if (rng.nextInt(shape == 0 ? 2 : 3) == 0) {
                    ZonedDateTime rt = start.plusHours(1 + rng.nextInt(300 * 24));
                    events.add(new Event(rt.plusHours(rng.nextInt(80 * 24)).toInstant(), () -> revoke(txn, fmt(rt))));
                }
                continue;
            }
            int n = 1 + rng.nextInt(4);
            for (int k = 0; k < n; k++) {
                String txn = "m" + i + "-" + k;
                ZonedDateTime at = start.plusMonths(k);
                String expires = fmt(start.plusMonths(k + 1));
                Buy b = buy(txn, fmt(at)).original(original).currency(c[0]).country(c[1]).price(price);
                txns.add(new Txn(txn, c[0], price));
                events.add(new Event(at.toInstant(), () -> {
                    b.save();
                    sub(original, "ledger.monthly", expires, null, txn);
                }));
                int fate = rng.nextInt(6);
                if (fate == 0) {
                    ZonedDateTime rt = at.plusHours(rng.nextInt(40 * 24));
                    events.add(new Event(rt.plusHours(rng.nextInt(50 * 24)).toInstant(), () -> revoke(txn, fmt(rt))));
                } else if (fate == 1) {
                    ZonedDateTime rt = at.plusHours(rng.nextInt(20 * 24)), back = rt.plusHours(1 + rng.nextInt(40 * 24)), again = back.plusHours(1 + rng.nextInt(40 * 24));
                    events.add(new Event(rt.toInstant(), () -> revoke(txn, fmt(rt))));
                    events.add(new Event(back.toInstant(), () -> unrevoke(txn)));
                    if (rng.nextInt(2) == 0) events.add(new Event(again.toInstant(), () -> revoke(txn, fmt(again))));
                }
            }
        }
        events.sort(Comparator.comparing(Event::at));
        Map<String, Object> snaps = new LinkedHashMap<>();
        LocalDate nextClose = LocalDate.of(2031, 1, 1);
        Instant now = kst("2031-01-01 00:00"), end = kst("2034-03-01 00:00");
        int applied = 0;
        while (now.isBefore(end)) {
            now = now.plus(Duration.ofDays(5 + rng.nextInt(35)));
            Instant clock = now;
            books.clock = () -> clock;
            while (applied < events.size() && !events.get(applied).at().isAfter(now)) events.get(applied++).run().run();
            fill();
            while (rng.nextInt(4) != 0 && !books.config.monthEnd(nextClose).isAfter(now)) {
                String m = IapPeriods.MONTH.format(nextClose);
                ok("POST", "/admin/iap/ledger/periods/" + m + "/close", null);
                snaps.put(m, trialBalance(m));
                nextClose = nextClose.plusMonths(1);
            }
        }
        assertEquals(events.size(), applied);
        at("2036-01-01 00:00");
        fill();
        for (Txn x : txns) {
            String state = jdbc.queryForObject("SELECT state FROM iap_purchases WHERE transaction_id=?", String.class, x.txn());
            Map<String, Long> bal = new HashMap<>();
            jdbc.query("SELECT l.account, sum(l.debit_milli - l.credit_milli)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE j.transaction_id=? GROUP BY 1",
                    rs -> { bal.put(rs.getString(1), rs.getLong(2)); }, x.txn());
            java.util.function.Function<String, Long> of = a -> bal.getOrDefault(a, 0L);
            assertEquals(0, count("SELECT count(*) FROM iap_journal WHERE transaction_id=? AND currency <> ?", x.txn(), x.currency()), x.txn());
            if (state.equals("revoked")) {
                for (String a : List.of("store_receivable", "deferred_revenue", "vat_payable", "store_fee")) assertEquals(0L, of.apply(a), x.txn() + " " + bal);
                assertEquals(0L, of.apply("revenue") + of.apply("refunds"), x.txn() + " " + bal);
                continue;
            }
            long v = x.currency().equals("KRW") ? IapLedgerConfig.vatIncluded(x.price(), 1000, "KRW", books.config.vatRound) : 0;
            long f = IapLedgerConfig.feeAmount(x.price(), x.txn().startsWith("p") ? 3000 : 1500, x.currency());
            assertEquals(List.of(0L, -(x.price() - v), -v, x.price() - f, f, 0L),
                    List.of(of.apply("deferred_revenue"), of.apply("revenue"), of.apply("vat_payable"), of.apply("store_receivable"), of.apply("store_fee"), of.apply("refunds")),
                    x.txn() + " " + bal);
        }
        Map<String, Object> h = ok("GET", "/admin/iap/ledger/health", null);
        for (String k : List.of("unbalanced", "missingPurchases", "missingRefunds", "missingReversals", "recognitionDue")) {
            assertEquals(0, ((Number) h.get(k)).intValue(), k + " " + h);
        }
        assertTrue(snaps.size() >= 20, "닫은 달 " + snaps.size());
        for (var s : snaps.entrySet()) assertEquals(s.getValue(), trialBalance(s.getKey()), s.getKey());
        assertEquals(0, count("SELECT count(*) FROM iap_journal WHERE origin_period IS NOT NULL AND origin_period >= period"));
    }
}
