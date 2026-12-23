package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Duration;
import java.time.LocalDate;
import java.time.temporal.ChronoUnit;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

/** 서비스 기간과 인식 분개(Go판 recognize_test.go의 DB 시험) */
class LedgerRecognitionTest extends LedgerTestBase {
    private String day(java.time.Instant t) { return books.config.civil(t).toString(); }

    private void span(String txn, String start, String end, String source, int days) {
        IapRecognition.Span s = recognition.servicePeriod("apple", txn);
        assertNotNull(s, txn);
        assertEquals(start + " " + end + " " + source, day(s.start()) + " " + day(s.end()) + " " + s.source(), txn);
        assertEquals(days, ChronoUnit.DAYS.between(books.config.civil(s.start()), books.config.civil(s.end())), txn);
    }

    @Test
    void servicePeriod() {
        at("2033-06-01 00:00");
        plan("ledger.monthly", "month");
        plan("ledger.yearly", "year");
        buy("m31-1", "2031-01-31 10:00").original("m31").save();
        buy("m31-2", "2031-02-28 10:00").original("m31").save();
        buy("m31-3", "2031-03-31 10:00").original("m31").save();
        sub("m31", "ledger.monthly", "2031-04-30 10:00", null, "m31-3");
        buy("leap-1", "2032-01-31 09:00").original("leap").save();
        buy("leap-2", "2032-02-29 09:00").original("leap").save();
        sub("leap", "ledger.monthly", "2032-03-31 09:00", null, "leap-2");
        buy("y-1", "2031-02-28 12:00").original("y").productId("ledger.yearly").save();
        sub("y", "ledger.yearly", "2032-02-28 12:00", null, "y-1");
        buy("y2-1", "2032-02-29 12:00").original("y2").productId("ledger.yearly").save();
        buy("up-1", "2031-06-10 10:00").original("up").save();
        sub("up", "ledger.monthly", "2031-07-10 10:00", null, "up-1");
        buy("gap-1", "2031-01-10 10:00").original("gap").save();
        buy("gap-2", "2031-03-02 10:00").original("gap").save();
        sub("gap", "ledger.monthly", "2031-04-02 10:00", null, "gap-2");
        buy("ext-1", "2031-01-10 10:00").original("ext").save();
        sub("ext", "ledger.monthly", "2031-02-20 10:00", null, "ext-1");
        jdbc.update("INSERT INTO iap_extensions(request_id, route, original_id, days, expires_before, expires_after, attempts, done_at) VALUES('outage-1', 'apple', 'ext', 10, ?, ?, 1, now())",
                odt(kst("2031-02-10 10:00")), odt(kst("2031-02-20 10:00")));
        buy("gr-1", "2031-01-10 10:00").original("gr").productId("ledger.noplan").save();
        sub("gr", "ledger.noplan", "2031-02-26 10:00", "2031-02-26 10:00", "gr-1");
        buy("gr2-1", "2031-01-10 10:00").original("gr2").save();
        sub("gr2", "ledger.monthly", "2031-02-26 10:00", "2031-02-26 10:00", "gr2-1");
        buy("lag-1", "2031-01-15 10:00").original("lag").save();
        sub("lag", "ledger.monthly", "2031-03-15 10:00", null, "lag-2");

        span("m31-1", "2031-01-31", "2031-02-28", "next", 28);
        span("m31-2", "2031-02-28", "2031-03-31", "next", 31);
        span("m31-3", "2031-03-31", "2031-04-30", "store", 30);
        span("leap-1", "2032-01-31", "2032-02-29", "next", 29);
        span("leap-2", "2032-02-29", "2032-03-31", "store", 31);
        span("y-1", "2031-02-28", "2032-02-28", "store", 365);
        span("y2-1", "2032-02-29", "2033-02-28", "plan", 365);
        span("up-1", "2031-06-10", "2031-07-10", "store", 30);
        span("gap-1", "2031-01-10", "2031-02-10", "plan", 31);
        span("ext-1", "2031-01-10", "2031-02-10", "extension", 31);
        span("gr2-1", "2031-01-10", "2031-02-10", "plan", 31);
        span("lag-1", "2031-01-15", "2031-02-15", "plan", 31);
        assertNull(recognition.servicePeriod("apple", "gr-1"));
        assertNull(recognition.servicePeriod("apple", "nothing"));
        buy("up-2", "2031-06-25 15:00").original("up").save();
        IapRecognition.Span up = recognition.servicePeriod("apple", "up-1");
        assertEquals("2031-06-25 next", day(up.end()) + " " + up.source());
        buy("item-1", "2031-01-10 10:00").product().save();
        assertThrows(IllegalStateException.class, () -> recognition.servicePeriod("apple", "item-1"));
    }

    private void reported(String txn, String start, String end) {
        jdbc.update("UPDATE iap_purchases SET service_period_start=?, service_period_end=? WHERE transaction_id=?",
                odt(start == null ? null : kst(start)), odt(end == null ? null : kst(end)), txn);
    }

    @Test
    void reportedServicePeriodWins() {
        at("2033-06-01 00:00");
        plan("ledger.monthly", "month");
        buy("rep-1", "2031-01-10 10:00").original("rep").save();
        buy("rep-2", "2031-03-02 10:00").original("rep").save();
        sub("rep", "ledger.monthly", "2031-04-02 10:00", null, "rep-2");
        span("rep-1", "2031-01-10", "2031-02-10", "plan", 31);
        reported("rep-1", "2031-01-11 10:00", "2031-03-02 10:00");
        span("rep-1", "2031-01-11", "2031-03-02", "reported", 50);
        reported("rep-2", "2031-03-02 10:00", "2031-04-01 10:00");
        span("rep-2", "2031-03-02", "2031-04-01", "reported", 30);
        reported("rep-2", null, null);
        span("rep-2", "2031-03-02", "2031-04-02", "store", 31);
    }

    @Test
    void recognitionPosting() {
        at("2031-04-15 12:00");
        plan("ledger.monthly", "month");
        buy("m31-1", "2031-01-31 10:00").original("m31").save();
        buy("m31-2", "2031-02-28 10:00").original("m31").save();
        buy("m31-3", "2031-03-31 10:00").original("m31").save();
        sub("m31", "ledger.monthly", "2031-04-30 10:00", null, "m31-3");
        journal.fill();
        Map<String, Object> h = job.check();
        assertEquals(3, h.get("recognitionDue"));
        assertEquals(3, h.get("recognitionDueStale"));
        assertEquals(false, h.get("ok"));
        assertTrue(IapBooksJob.alertsOf(h).get(0).message().contains("recognitions=3"));
        fill();
        assertEquals(Map.of("2031-01", 357_000L, "2031-02", 9_643_000L), recog("m31-1"));
        assertEquals(Map.of("2031-02", 322_000L, "2031-03", 9_678_000L), recog("m31-2"));
        assertEquals(Map.of("2031-03", 333_000L), recog("m31-3"));
        assertEquals(-9_667_000L, balance("m31-3", "deferred_revenue"));
        String revenue = "SELECT coalesce(sum(l.credit_milli - l.debit_milli), 0)::int FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE l.account='revenue' AND j.period=?::date";
        assertEquals(9_965_000, count(revenue, "2031-02-01"));
        assertEquals(10_011_000, count(revenue, "2031-03-01"));
        fill();
        assertEquals(5, journals("recognition:%"));
        // 4월이 끝나면 정기 처리 단계가 적는다(거래 합은 정확히 N)
        at("2031-05-01 00:10");
        assertEquals(1, job.stage(Duration.ofSeconds(30)));
        for (String t : List.of("m31-1", "m31-2", "m31-3")) {
            assertEquals(10_000_000L, recog(t).values().stream().mapToLong(Long::longValue).sum(), t);
            assertEquals(0L, balance(t, "deferred_revenue"), t);
        }
        buy("up-1", "2031-06-10 10:00").original("up").save();
        sub("up", "ledger.monthly", "2031-07-10 10:00", null, "up-1");
        at("2031-07-05 00:00");
        fill();
        assertEquals(Map.of("2031-06", 7_000_000L), recog("up-1"));
        buy("up-2", "2031-06-25 15:00").original("up").save();
        sub("up", "ledger.monthly", "2031-07-25 15:00", null, "up-2");
        at("2031-08-01 00:00");
        fill();
        assertEquals(Map.of("2031-06", 7_000_000L, "2031-07", 3_000_000L), recog("up-1"));
        assertEquals(Map.of("2031-06", 2_000_000L, "2031-07", 8_000_000L), recog("up-2"));
    }

    @Test
    void refundRecognizesOnlyMonthsEndedBeforeIt() {
        at("2031-03-15 00:00");
        plan("ledger.monthly", "month");
        buy("r-1", "2031-01-10 10:00").revoked(kst("2031-02-05 09:00")).save();
        sub("r-1", "ledger.monthly", "2031-02-10 10:00", null, "r-1");
        journal.fill(); // 인식을 따로 돌리지 않아도 환불 단계가 먼저 적는다
        assertEquals(Map.of("2031-01", 7_096_000L), recog("r-1"));
        Journal refund = get("refund:apple:r-1:1");
        assertEquals("2031-02", refund.period());
        assertEquals(Map.of("refunds", 7_096_000L, "deferred_revenue", 2_904_000L, "vat_payable", 1_000_000L, "store_receivable", -11_000_000L), refund.lines());
        fill();
        assertEquals(1, recog("r-1").size());
        for (String a : List.of("deferred_revenue", "vat_payable", "store_receivable")) assertEquals(0L, balance("r-1", a), a);

        buy("r-2", "2031-01-10 10:00").save();
        sub("r-2", "ledger.monthly", "2031-02-10 10:00", null, "r-2");
        journal.fill();
        revoke("r-2", "2031-02-05 09:00");
        recognition.recognize();
        assertEquals(Map.of("2031-01", 7_096_000L), recog("r-2"));
        fill();
        Journal r2 = get("refund:apple:r-2:1");
        assertEquals(7_096_000L, r2.lines().get("refunds"));
        assertEquals(2_904_000L, r2.lines().get("deferred_revenue"));

        unrevoke("r-1");
        fill();
        assertEquals(Map.of("2031-01", 7_096_000L, "2031-02", 2_904_000L), recog("r-1"));
        assertEquals(0L, balance("r-1", "deferred_revenue"));
        revoke("r-1", "2031-03-01 10:00");
        fill();
        Journal again = get("refund:apple:r-1:2");
        assertEquals(10_000_000L, again.lines().get("refunds"));
        assertNull(again.lines().get("deferred_revenue"));
        assertEquals(-11_000_000L, again.lines().get("store_receivable"));
    }

    @Test
    void deferredScheduleMatchesLedgerBalance() {
        at("2031-04-15 12:00");
        plan("ledger.monthly", "month");
        plan("ledger.yearly", "year");
        buy("y-1", "2031-02-28 12:00").productId("ledger.yearly").save();
        sub("y-1", "ledger.yearly", "2032-02-28 12:00", null, "y-1");
        buy("m-1", "2031-03-20 12:00").save();
        sub("m-1", "ledger.monthly", "2031-04-20 12:00", null, "m-1");
        buy("g-1", "2031-03-05 12:00").productId("ledger.noplan").save();
        sub("g-1", "ledger.noplan", "2031-04-05 12:00", "2031-04-12 12:00", "g-1");
        buy("p-1", "2031-03-05 12:00").product().save();
        fill();
        for (String t : List.of("y-1", "m-1", "g-1")) {
            IapRecognition.Plan p = recognition.plan(books.config, "apple", t, null);
            long scheduled = p.entries.stream().mapToLong(IapLedgerConfig.RecogEntry::amount).sum();
            long left = -balance(t, "deferred_revenue");
            if (t.equals("g-1")) {
                assertTrue(p.unknown);
                assertEquals(0, scheduled);
                assertEquals(10_000_000L, left);
            } else {
                assertEquals(left, scheduled, t);
                assertTrue(left != 0, t);
            }
        }
        var y = recognition.plan(books.config, "apple", "y-1", null).entries;
        assertEquals(LocalDate.parse("2032-02-01"), y.get(y.size() - 1).month());
    }

    /** 다음 거래도 스토어 만료도 없는 갱신 거래의 끝(Go판 TestLedgerCalendarEndByStore의 원장 부분) */
    @Test
    void renewalEndByStoreFromLedger() throws Exception {
        at("2031-06-15 12:00");
        plan("ledger.monthly", "month");
        jdbc.update("INSERT INTO iap_products(route, product_id, kind, entitlement, units) VALUES('google', 'ledger.monthly', 'subscription', 'plus', NULL) ON CONFLICT DO NOTHING");
        jdbc.update("INSERT INTO iap_plans(route, product_id, plan_id, period) VALUES('google', 'ledger.monthly', '', 'month') ON CONFLICT DO NOTHING");
        for (String route : java.util.List.of("apple", "google")) {
            buy(route + "-c1", "2031-01-31 10:00").route(route).original(route + "-c").save();
            buy(route + "-c2", "2031-02-28 10:00").route(route).original(route + "-c").save();
        }
        for (var want : java.util.Map.of("apple", "2031-03-31", "google", "2031-03-28").entrySet()) {
            IapRecognition.Span sp = recognition.servicePeriod(want.getKey(), want.getKey() + "-c2");
            assertEquals("plan " + want.getValue(), sp.source() + " " + sp.end().atZone(java.time.ZoneId.of("Asia/Seoul")).toLocalDate(), want.getKey());
        }
    }

    /** 애플 부분 환불: Go판 TestLedgerPartialRefund와 같은 거래, 같은 분개 */
    @Test
    void partialRefund() {
        plan("ledger.monthly", "month");
        books.config = IapLedgerConfig.of(seoul().feeRate(in -> 3000).build());
        at("2031-02-20 10:00");
        buy("s", "2031-01-10 10:00").save();
        sub("s", "ledger.monthly", "2031-02-10 10:00", null, "s");
        buy("p", "2031-01-10 10:00").product().save();
        fill();
        java.time.Instant when = kst("2031-02-05 09:00");
        for (String t : java.util.List.of("s", "p")) service.sync.applyPurchaseState("apple", t, io.github.dj258255.iapkit.store.State.REVOKED, when, 40_000);
        fill();
        Journal first = get("refund:apple:s:1");
        assertEquals(Map.of("refunds", 2_838_000L, "deferred_revenue", 2_904_000L, "revenue", -1_742_000L, "vat_payable", 400_000L, "store_fee", -1_320_000L,
                "store_receivable", -3_080_000L), first.lines());
        assertEquals(Map.of("refunds", 4_000_000L, "vat_payable", 400_000L, "store_fee", -1_320_000L, "store_receivable", -3_080_000L), get("refund:apple:p:1").lines());
        at("2031-03-05 10:00");
        fill();
        assertEquals(4, count("SELECT count(*)::int FROM iap_journal WHERE transaction_id='s'"), "다시 돌려도, 2월이 끝나도 그대로");
        // 나머지도 환불되면 앞 환불을 되돌리고 같은 바퀴에 전액으로 다시 적는다
        service.sync.applyPurchaseState("apple", "s", io.github.dj258255.iapkit.store.State.REVOKED, kst("2031-03-02 09:00"), 0);
        fill();
        first.lines().forEach((a, v) -> assertEquals(-v, get("reversal:" + first.id()).lines().get(a), a));
        assertNotNull(get("refund:apple:s:2"));
        assertEquals(0, count("SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::int FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id"
                + " WHERE j.transaction_id='s' AND l.account IN ('store_receivable', 'deferred_revenue', 'vat_payable', 'store_fee')"));
    }

    /** 나눈 몫은 최소 단위의 배수이고, 가격 상한에서도 넘치지 않고, 줄의 합은 0이다 */
    @Test
    void partialRefundLinesBalance() {
        java.util.Random rng = new java.util.Random(171);
        for (int i = 0; i < 20_000; i++) {
            String cur = java.util.List.of("KRW", "USD", "BHD").get(rng.nextInt(3));
            long unit = IapLedgerConfig.currencyUnit(cur), price = (1 + (long) (rng.nextDouble() * 1e15 / unit)) * unit, vat = price / 11 / unit * unit;
            long revenue = (long) (rng.nextDouble() * (price - vat) / unit) * unit;
            Map<String, Long> bal = Map.of("store_receivable", price, "vat_payable", -vat, "revenue", -revenue, "deferred_revenue", -(price - vat - revenue));
            boolean closing = rng.nextBoolean();
            long sum = 0, deferred = bal.get("deferred_revenue");
            for (IapJournal.Line l : IapJournal.partialRefundLines(bal, 1 + rng.nextInt(99_999), cur, closing)) {
                assertTrue(l.debit() >= 0 && l.credit() >= 0 && (l.debit() + l.credit()) % unit == 0, l.toString());
                sum += l.debit() - l.credit();
                if (l.account().equals("deferred_revenue")) deferred += l.debit() - l.credit();
            }
            assertEquals(0, sum);
            if (closing) assertEquals(0, deferred);
        }
    }
}
