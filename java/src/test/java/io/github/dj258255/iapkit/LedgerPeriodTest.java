package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Test;

/** 시산표, 마감·다시 열기·검토·보관 보류(Go판 period_test.go, ledger_fees_test.go의 보류) */
@SuppressWarnings("unchecked")
class LedgerPeriodTest extends LedgerTestBase {
    private IapPeriods periods() { return new IapPeriods(books, journal, recognition); }

    private IapJournal.Entry entry(String key, Instant at, long amount) {
        IapJournal.Entry e = new IapJournal.Entry(key, "adjustment");
        e.currency = "KRW";
        e.occurredAt = at;
        e.lines = List.of(IapJournal.Line.debit("adjustment", amount), IapJournal.Line.credit("revenue", amount));
        return e;
    }

    private Resp post(String path, String name, Object body) throws Exception { return admin("POST", path, name, body); }

    private static String status(Resp r) { return r.status() + " " + errCode(r.body()); }

    private String snapshot(String month) { return periods().snapshot(LocalDate.parse(month + "-01")); }

    private String current(String month) throws Exception { return json.writeValueAsString(periods().trialBalance(LocalDate.parse(month + "-01"))); }

    /** 저장된 jsonb는 칸 순서가 달라 값으로 비교한다 */
    private void assertSameTb(String a, String b, String message) throws Exception { assertEquals(json.readTree(a), json.readTree(b), message); }

    @Test
    void trialBalance() throws Exception {
        at("2031-06-15 12:00");
        books.config = IapLedgerConfig.of(seoul().feeRate(in -> 3000).build());
        plan("ledger.monthly", "month");
        buy("s-1", "2031-03-10 10:00").save();
        sub("s-1", "ledger.monthly", "2031-04-10 10:00", null, "s-1");
        buy("p-1", "2031-04-02 10:00").product().revoked(kst("2031-05-03 10:00")).save();
        buy("u-1", "2031-04-20 10:00").product().country("US").currency("USD").price(2_990L).save();
        fill();
        Map<String, Long> prev = new HashMap<>();
        for (String m : List.of("2031-03", "2031-04", "2031-05", "2031-06")) {
            Map<String, Object> tb = periods().trialBalance(LocalDate.parse(m + "-01"));
            assertEquals(true, tb.get("balanced"), m);
            for (Map<String, Object> r : (List<Map<String, Object>>) tb.get("rows")) {
                String k = r.get("currency") + "/" + r.get("account");
                long opening = (Long) r.get("openingMilli"), closing = (Long) r.get("closingMilli");
                assertEquals(opening + (Long) r.get("debitMilli") - (Long) r.get("creditMilli"), closing, m + " " + k);
                assertEquals(prev.getOrDefault(k, 0L), opening, m + " " + k);
                prev.put(k, closing);
            }
            for (Map<String, Object> t : (List<Map<String, Object>>) tb.get("totals")) {
                assertEquals(t.get("debitMilli"), t.get("creditMilli"));
                assertEquals(0L, t.get("closingMilli"));
            }
        }
        assertEquals(0L, prev.get("KRW/deferred_revenue"));
        Resp r = admin("GET", "/admin/iap/ledger/trial-balance?period=2031-04", "", null);
        assertEquals(200, r.status());
        assertEquals(true, r.body().get("balanced"));
        assertEquals(400, admin("GET", "/admin/iap/ledger/trial-balance?period=2031-4", "", null).status());
    }

    @Test
    void closeRules() throws Exception {
        at("2031-06-15 12:00");
        buy("a-1", "2031-04-02 10:00").product().save();
        buy("m-1", "2031-05-02 10:00").product().save();
        fill();
        String base = "/admin/iap/ledger/periods/";
        assertEquals("409 ledger_period_not_ended", status(post(base + "2031-06/close", "ops-a", null)));
        assertEquals("409 ledger_previous_open", status(post(base + "2031-05/close", "ops-a", null)));
        buy("boom-1", "2031-04-20 10:00").product().save();
        jdbc.execute("CREATE OR REPLACE FUNCTION ledger_test_boom() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN"
                + " IF NEW.transaction_id = 'boom-1' THEN RAISE EXCEPTION 'boom'; END IF; RETURN NEW; END $$");
        jdbc.execute("CREATE TRIGGER ledger_test_boom BEFORE INSERT ON iap_journal FOR EACH ROW EXECUTE FUNCTION ledger_test_boom()");
        Resp r;
        try {
            r = post(base + "2031-04/close", "ops-a", null);
            assertEquals("409 ledger_not_ready", status(r));
            assertEquals(1, ((Map<String, Object>) r.body().get("missing")).get("purchases"));
            assertEquals("open", jdbc.queryForObject("SELECT state FROM iap_periods WHERE period='2031-04-01'", String.class));
        } finally {
            jdbc.execute("DROP TRIGGER ledger_test_boom ON iap_journal");
        }
        r = post(base + "2031-04/close", "ops-a", Map.of("reason", "4월 마감"));
        assertEquals(200, r.status(), String.valueOf(r.body()));
        assertEquals("closed", r.body().get("state"));
        assertEquals("ops-a", r.body().get("closedBy"));
        assertSameTb(snapshot("2031-04"), current("2031-04"), "스냅샷");
        assertEquals(2, json.readTree(snapshot("2031-04")).get("journals").asInt());
        assertEquals("409 ledger_period_closed", status(post(base + "2031-04/close", "ops-a", null)));
        r = admin("GET", "/admin/iap/ledger/trial-balance?period=2031-04&snapshot=1", "", null);
        assertEquals(200, r.status());
        assertEquals("2031-04", r.body().get("period"));
        assertEquals(404, admin("GET", "/admin/iap/ledger/trial-balance?period=2031-05&snapshot=1", "", null).status());

        assertEquals("409 ledger_same_reviewer", status(post(base + "2031-04/review", "ops-a", null)));
        r = post(base + "2031-04/review", "ops-b", Map.of("reason", "원본과 맞춰 봄"));
        assertEquals(200, r.status());
        assertEquals("ops-b", r.body().get("reviewedBy"));
        assertEquals("409 ledger_already_reviewed", status(post(base + "2031-04/review", "ops-c", null)));
        assertEquals("409 ledger_period_open", status(post(base + "2031-05/review", "ops-b", null)));

        assertEquals(200, post(base + "2031-05/close", "ops-b", null).status());
        assertEquals("400 ledger_reason_required", status(post(base + "2031-04/reopen", "ops-a", Map.of("reason", "  "))));
        r = post(base + "2031-04/reopen", "ops-a", Map.of("reason", "정산 보고서 차이 반영"));
        assertEquals(200, r.status());
        assertEquals(List.of("2031-04", "2031-05"), r.body().get("reopened"));
        assertEquals(1, count("SELECT count(*) FROM iap_periods WHERE period='2031-04-01' AND snapshot IS NULL AND reviewed_at IS NULL"));
        assertEquals("409 ledger_period_open", status(post(base + "2031-04/reopen", "ops-a", Map.of("reason", "again"))));
        List<String> history = jdbc.query("SELECT to_char(period, 'YYYY-MM'), action, actor, coalesce(reason, ''), snapshot IS NOT NULL FROM iap_period_log ORDER BY id",
                (rs, i) -> rs.getString(1) + " " + rs.getString(2) + " " + rs.getString(3) + " " + rs.getString(4) + " " + rs.getBoolean(5));
        assertEquals(List.of("2031-04 close ops-a 4월 마감 true", "2031-04 review ops-b 원본과 맞춰 봄 false", "2031-05 close ops-b  true",
                "2031-04 reopen ops-a 정산 보고서 차이 반영 false", "2031-05 reopen ops-a 정산 보고서 차이 반영 false"), history);
        assertThrows(Exception.class, () -> jdbc.update("UPDATE iap_period_log SET actor='x'"));
        r = admin("GET", "/admin/iap/ledger/periods", "", null);
        assertEquals(200, r.status(), String.valueOf(r.body()));
        assertTrue(((List<?>) r.body().get("items")).size() >= 2);
        assertEquals("2031-04", r.body().get("firstOpen"));
        assertEquals("2031-06", r.body().get("current"));
        assertEquals(5, ((List<?>) r.body().get("log")).size());

        // 이름이 없으면 "admin"이고 다른 사람 조건은 보지 않는다. 예약된 이름 "admin"(대소문자 무시)도 같다
        for (String name : List.of("", "Admin")) {
            assertEquals("admin", post(base + "2031-04/close", name, null).body().get("closedBy"), name);
            r = post(base + "2031-04/review", name, null);
            assertEquals("admin", r.body().get("reviewedBy"), name);
            assertEquals(false, r.body().get("separationChecked"), name);
            assertEquals(200, post(base + "2031-04/reopen", "ops-a", Map.of("reason", "검토 이름 시험")).status());
        }
        assertEquals(200, post(base + "2031-04/close", "ops-a", null).status());
        assertEquals("409 ledger_same_reviewer", status(post(base + "2031-04/review", "ops-a", null)));
        assertEquals(true, post(base + "2031-04/review", "ops-b", null).body().get("separationChecked"));
        // 마감한 사람이 이름 없이("admin") 닫았으면 검토는 되지만 다른 사람인지 확인한 것이 아니다
        assertEquals(200, post(base + "2031-04/reopen", "ops-a", Map.of("reason", "검토 이름 시험")).status());
        assertEquals(200, post(base + "2031-04/close", "", null).status());
        r = post(base + "2031-04/review", "ops-b", null);
        assertEquals(200, r.status());
        assertEquals("ops-b", r.body().get("reviewedBy"));
        assertEquals(false, r.body().get("separationChecked"));
        // 운영자가 아니면 없는 경로
        assertEquals(404, call("POST", base + "2031-05/close", null, null).status());
    }

    @Test
    void closeConcurrentWithInserts() throws Exception {
        at("2031-06-15 12:00");
        Instant may = kst("2031-05-20 10:00");
        books.journalTx("test", "seed", () -> journal.insert(entry("seed", may, 1000)) != null);
        AtomicBoolean stop = new AtomicBoolean();
        AtomicInteger inserted = new AtomicInteger();
        List<CompletableFuture<Void>> writers = new ArrayList<>();
        var pool = java.util.concurrent.Executors.newFixedThreadPool(8);
        for (int w = 0; w < 8; w++) {
            String prefix = "c-" + w + "-";
            writers.add(CompletableFuture.runAsync(() -> {
                for (int i = 0; !stop.get(); i++) {
                    String key = prefix + i;
                    books.journalTx("test", key, () -> {
                        boolean posted = journal.insert(entry(key, may, 1000)) != null;
                        sql.query("SELECT pg_sleep(0.002)", (rs, n) -> 0); // 달 줄(FOR SHARE)을 잡은 채 잠깐 머문다
                        return posted;
                    });
                    inserted.incrementAndGet();
                }
            }, pool));
        }
        Thread.sleep(150);
        Map<String, Object> tb = periods().close(LocalDate.parse("2031-05-01"), "ops-a", "");
        Thread.sleep(150);
        stop.set(true);
        for (var f : writers) f.join();
        pool.shutdown();
        String closed = json.writeValueAsString(tb);
        assertSameTb(closed, current("2031-05"), "마감 뒤 5월");
        assertSameTb(closed, snapshot("2031-05"), "스냅샷");
        int inMay = count("SELECT count(*) FROM iap_journal WHERE period='2031-05-01' AND origin_period IS NULL");
        int inJune = count("SELECT count(*) FROM iap_journal WHERE period='2031-06-01' AND origin_period='2031-05-01'");
        assertEquals(((Number) tb.get("journals")).intValue(), inMay);
        assertTrue(inJune > 0);
        assertEquals(inserted.get() + 1, inMay + inJune);
        assertEquals(inMay + inJune, count("SELECT count(*) FROM iap_journal"));
    }

    @Test
    void lateRefundAndRecognitionAfterClose() throws Exception {
        at("2031-06-15 12:00");
        plan("ledger.monthly", "month");
        buy("s-1", "2031-03-10 10:00").save();
        sub("s-1", "ledger.monthly", "2031-04-10 10:00", null, "s-1");
        fill();
        assertEquals(Map.of("2031-03", 7_096_000L, "2031-04", 2_904_000L), recog("s-1"));
        Map<String, String> snaps = new HashMap<>();
        for (String m : List.of("2031-03", "2031-04", "2031-05")) {
            snaps.put(m, json.writeValueAsString(periods().close(LocalDate.parse(m + "-01"), "ops-a", "")));
        }
        revoke("s-1", "2031-04-05 09:00"); // 4월에 환불됐다는 소식이 6월에 온다
        fill();
        Journal refund = get("refund:apple:s-1:1");
        assertNotNull(refund);
        assertEquals("2031-06 2031-04", refund.period() + " " + refund.origin());
        assertEquals(Map.of("refunds", 10_000_000L, "vat_payable", 1_000_000L, "store_receivable", -11_000_000L), refund.lines());
        for (var s : snaps.entrySet()) assertSameTb(s.getValue(), current(s.getKey()), s.getKey());
        var june = periods().trialBalance(LocalDate.parse("2031-06-01"));
        assertEquals(true, june.get("balanced"));
        assertEquals(10_000_000L, ((List<Map<String, Object>>) june.get("rows")).stream().filter(x -> x.get("account").equals("refunds"))
                .mapToLong(x -> (Long) x.get("debitMilli")).sum());
        // 끝을 몰랐던 거래가 6월에 풀리면 3월분은 6월에 원래 달과 함께
        buy("g-1", "2031-03-20 10:00").productId("ledger.noplan").save();
        sub("g-1", "ledger.noplan", "2031-04-20 10:00", "2031-04-27 10:00", "g-1");
        fill();
        assertEquals(Map.of(), recog("g-1"));
        sub("g-1", "ledger.noplan", "2031-04-20 10:00", null, "g-1");
        fill();
        Journal late = get("recognition:apple:g-1:2031-03");
        assertNotNull(late);
        assertEquals("2031-06 2031-03", late.period() + " " + late.origin());
        for (var s : snaps.entrySet()) assertSameTb(s.getValue(), current(s.getKey()), s.getKey());
    }

    private Resp hold(String period, Map<String, Object> body) throws Exception {
        return post("/admin/iap/ledger/periods/" + period + "/hold", "ops-a", body);
    }

    @Test
    void purgeHold() throws Exception {
        at("2031-06-15 12:00");
        for (String[] j : new String[][] {{"h-mar", "1983-03-05"}, {"h-apr", "1983-04-05"}, {"h-may", "1983-05-05"}}) {
            books.journalTx("test", j[0], () -> journal.insert(entry(j[0], kst(j[1] + " 12:00"), 1000)) != null);
        }
        long orig = get("h-may").id();
        books.journalTx("test", "h-rev", () -> journal.reverse(orig, kst("1983-06-05 12:00"), "test", "tester") != null);
        jdbc.update("UPDATE iap_periods SET state='closed', closed_at=now(), closed_by='tester' WHERE period < '1984-01-01'");
        String future = LocalDate.now(ZoneOffset.UTC).plusYears(15).toString();
        assertEquals("400 ledger_reason_required", status(hold("1983-03", Map.of("until", future))));
        assertEquals(400, hold("1983-03", Map.of("until", LocalDate.now(ZoneOffset.UTC).toString(), "reason", "x")).status());
        assertEquals(400, hold("1983-03", Map.of("until", "2040-02-30", "reason", "x")).status());
        assertEquals(404, hold("1979-01", Map.of("until", future, "reason", "x")).status());
        Resp r;
        for (String p : List.of("1983-03", "1983-06")) {
            r = hold(p, Map.of("until", future, "reason", "1983년 결손금 이월공제"));
            assertEquals(200, r.status(), String.valueOf(r.body()));
            assertEquals(future, r.body().get("holdUntil"));
        }
        r = admin("GET", "/admin/iap/ledger/periods", "", null);
        Map<Object, Object> holds = new HashMap<>();
        for (Map<String, Object> m : (List<Map<String, Object>>) r.body().get("items")) holds.put(m.get("period"), m.get("holdUntil"));
        assertEquals(future, holds.get("1983-03"));
        assertEquals(null, holds.get("1983-04"));
        Map<String, Object> last = ((List<Map<String, Object>>) r.body().get("log")).get(0);
        assertEquals("hold", last.get("action"));
        assertEquals(future, last.get("holdUntil"));
        assertEquals("1983년 결손금 이월공제", last.get("reason"));
        assertEquals("ops-a", last.get("actor"));
        String left = "SELECT coalesce(string_agg(to_char(period, 'YYYY-MM'), ',' ORDER BY period), '') FROM iap_journal WHERE period < '1984-01-01'";
        String purge = "SELECT iap_ledger_purge('1984-01-01', 1000)";
        jdbc.queryForObject(purge, Long.class);
        assertEquals("1983-03,1983-05,1983-06", jdbc.queryForObject(left, String.class));
        Map<String, Object> release = new HashMap<>();
        release.put("until", null);
        release.put("reason", "공제 끝남");
        r = hold("1983-06", release);
        assertEquals(200, r.status());
        assertEquals(null, r.body().get("holdUntil"));
        jdbc.queryForObject(purge, Long.class);
        assertEquals("1983-03", jdbc.queryForObject(left, String.class));
        jdbc.update("UPDATE iap_periods SET purge_hold_until = (now() AT TIME ZONE 'UTC')::date - 1 WHERE period = '1983-03-01'");
        jdbc.queryForObject(purge, Long.class);
        assertEquals("", jdbc.queryForObject(left, String.class));
    }

    /** 다음에 닫을 달과 그 달까지 빠진 분개 수(Go판 TestLedgerPeriodsCloseCheck) */
    @Test
    void periodsCloseCheck() throws Exception {
        at("2031-06-15 12:00");
        buy("cc-1", "2031-03-10 10:00").product().productId("ledger.item").save();
        fill();
        buy("cc-2", "2031-03-20 10:00").product().productId("ledger.item").save(); // 아직 안 적힘
        buy("cc-3", "2031-05-20 10:00").product().productId("ledger.item").save(); // 닫을 달(3월) 뒤라 세지 않는다
        var cc = (Map<String, Object>) admin("GET", "/admin/iap/ledger/periods", "", null).body().get("closeCheck");
        assertEquals("2031-03 true", cc.get("period") + " " + cc.get("ended"));
        var missing = (Map<String, Object>) cc.get("missing");
        assertEquals("1 0", missing.get("purchases") + " " + missing.get("refunds"));
        fill();
        Resp r = post("/admin/iap/ledger/periods/2031-03/close", "ops-a", null);
        assertEquals(200, r.status(), String.valueOf(r.body()));
        cc = (Map<String, Object>) admin("GET", "/admin/iap/ledger/periods", "", null).body().get("closeCheck");
        assertTrue(List.of("2031-04", "2031-05").contains(cc.get("period")), cc.toString());
    }
}
