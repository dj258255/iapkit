package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.IapAccounting.StoreFee;
import java.time.Duration;
import java.time.Instant;
import java.time.LocalDate;
import java.time.temporal.ChronoUnit;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import org.junit.jupiter.api.Test;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/** 장부의 분개, 트리거, 닫힌 달, 정기 처리 단계(Go판 journal_test.go, ledger_fees_test.go) */
class LedgerJournalTest extends LedgerTestBase {
    @org.springframework.beans.factory.annotation.Autowired PlatformTransactionManager txm;
    @org.springframework.beans.factory.annotation.Autowired IapWorker worker;

    private void useFees(Map<String, StoreFee> fees) {
        var b = seoul();
        fees.forEach(b::fee);
        books.config = IapLedgerConfig.of(b.build());
    }

    private IapJournal.Entry adjustment(String key, Instant at, long amount) {
        IapJournal.Entry e = new IapJournal.Entry(key, "adjustment");
        e.currency = "KRW";
        e.occurredAt = at;
        e.lines = List.of(IapJournal.Line.debit("adjustment", amount), IapJournal.Line.credit("revenue", amount));
        return e;
    }

    private static final Map<String, Long> SUB = Map.of("store_receivable", 11_000_000L, "deferred_revenue", -10_000_000L, "vat_payable", -1_000_000L);

    @Test
    void fillPostsRefundsAndReversalsOnce() {
        at("2041-07-15 12:00");
        useFees(Map.of("apple", StoreFee.of(3000), "google", StoreFee.of(1500)));
        buy("p1", "2041-03-02 10:00").product().price(4_900_000L).save();
        // 서울 3월 1일 0시 1초 전은 2월, 0시는 3월. 구독은 선수수익
        new Buy("s0", kst("2041-03-01 00:00").minusSeconds(1)).route("google").save();
        new Buy("s1", kst("2041-03-01 00:00")).route("google").save();
        buy("free", "2041-03-03 10:00").product().price(0L).save();
        buy("noprice", "2041-03-03 10:00").route("google").product().price(null).currency(null).save();
        buy("sandbox", "2041-03-03 10:00").product().env("sandbox").save();
        buy("r1", "2041-03-04 10:00").product().revoked(kst("2041-04-05 10:00")).save();
        buy("gone", "2041-03-05 10:00").route("google").product().revoked(kst("2041-05-05 10:00")).archived().save();
        IapJournal.Fill res = journal.fill();
        assertNull(res.error);

        assertJournal("purchase:apple:p1", "purchase", "2041-03", Map.of("store_receivable", 4_900_000L, "revenue", -4_455_000L, "vat_payable", -445_000L));
        assertJournal("fee:apple:p1", "fee", "2041-03", Map.of("store_fee", 1_470_000L, "store_receivable", -1_470_000L));
        assertJournal("purchase:google:s0", "purchase", "2041-02", SUB);
        assertJournal("purchase:google:s1", "purchase", "2041-03", SUB);
        assertJournal("fee:google:s1", "fee", "2041-03", Map.of("store_fee", 1_650_000L, "store_receivable", -1_650_000L));
        for (String t : List.of("free", "noprice", "sandbox")) assertEquals(0, journals("%:" + t), t);
        assertJournal("purchase:apple:r1", "purchase", "2041-03", Map.of("store_receivable", 11_000_000L, "revenue", -10_000_000L, "vat_payable", -1_000_000L));
        Journal refund = assertJournal("refund:apple:r1:1", "refund", "2041-04",
                Map.of("refunds", 10_000_000L, "vat_payable", 1_000_000L, "store_fee", -3_300_000L, "store_receivable", -7_700_000L));
        assertJournal("purchase:google:gone", "purchase", "2041-03", Map.of("store_receivable", 11_000_000L, "revenue", -10_000_000L, "vat_payable", -1_000_000L));
        assertJournal("refund:google:gone:1", "refund", "2041-05",
                Map.of("refunds", 10_000_000L, "vat_payable", 1_000_000L, "store_fee", -1_650_000L, "store_receivable", -9_350_000L));

        // 멱등: 다시 돌려도 새 분개가 없다(구매·수수료 각 5, 환불 2)
        assertEquals(12, journals("%"));
        assertEquals(0, journal.fill().posted());
        assertEquals(12, journals("%"));

        // 가격이 나중에 채워지면 다음 바퀴에 적힌다
        jdbc.update("UPDATE iap_purchases SET currency='KRW', price_milli=3300000 WHERE transaction_id='noprice'");
        journal.fill();
        assertJournal("purchase:google:noprice", "purchase", "2041-03", Map.of("store_receivable", 3_300_000L, "revenue", -3_000_000L, "vat_payable", -300_000L));

        // 환불 되돌림: 환불 분개를 뒤집는 반대 분개. 다시 환불되면 두 번째 환불 분개
        unrevoke("r1");
        journal.fill();
        Journal rev = get("reversal:" + refund.id());
        assertNotNull(rev);
        assertEquals("reversal", rev.kind());
        assertEquals(refund.id(), rev.reverses());
        refund.lines().forEach((a, v) -> assertEquals(-v, rev.lines().get(a), a));
        revoke("r1", "2041-06-03 09:00");
        journal.fill();
        assertJournal("refund:apple:r1:2", "refund", "2041-06", refund.lines());
        assertEquals(1, journals("purchase:apple:r1"));
        assertEquals(4, journals("%:r1%"));
        assertEquals(0, count("SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::int FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id"));
    }

    private Journal assertJournal(String key, String kind, String period, Map<String, Long> lines) {
        Journal j = get(key);
        assertNotNull(j, key);
        assertEquals(kind, j.kind(), key);
        assertEquals(period, j.period(), key);
        assertEquals(lines, j.lines(), key);
        return j;
    }

    private String sqlState(Runnable r) {
        RuntimeException e = assertThrows(RuntimeException.class, r::run);
        return IapController.Errors.sqlState(e) + " " + IapJournal.safeMessage(e);
    }

    @Test
    void balanceTrigger() {
        jdbc.update("INSERT INTO iap_periods(period) VALUES ('2042-01-01')");
        var tx = new TransactionTemplate(txm);
        String head = "INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES (?, 'adjustment', 'KRW', '2042-01-05', '2042-01-01', 'estimated') RETURNING id";
        java.util.function.BiConsumer<String, long[][]> put = (key, lines) -> tx.executeWithoutResult(s -> {
            Long id = jdbc.queryForObject(head, Long.class, key);
            String[] accounts = {"store_receivable", "revenue", "vat_payable"};
            for (int i = 0; i < lines.length; i++) {
                jdbc.update("INSERT INTO iap_journal_lines(journal_id, account, debit_milli, credit_milli) VALUES (?, ?, ?, ?)", id, accounts[i], lines[i][0], lines[i][1]);
            }
        });
        put.accept("balanced", new long[][] {{11000, 0}, {0, 10000}, {0, 1000}});
        String unbalanced = sqlState(() -> put.accept("unbalanced", new long[][] {{11000, 0}, {0, 10000}}));
        assertTrue(unbalanced.startsWith("23514") && unbalanced.contains("unbalanced journal"), unbalanced);
        String empty = sqlState(() -> put.accept("empty", new long[0][]));
        assertTrue(empty.startsWith("23514") && empty.contains("has no lines"), empty);
        assertEquals(1, journals("%"));
        // 넣는 메서드도 불균형을 먼저 막는다
        IapJournal.Entry e = adjustment("java", kst("2042-01-05 09:00"), 5);
        e.lines = List.of(IapJournal.Line.debit("revenue", 5), IapJournal.Line.credit("refunds", 4));
        RuntimeException err = assertThrows(RuntimeException.class, () -> books.inTx(() -> journal.insert(e)));
        assertTrue(err.getMessage().contains("unbalanced"), err.getMessage());
    }

    @Test
    void appendOnlyAndPurge() {
        Instant old = kst("1981-03-05 09:00");
        Long id = books.inTx(() -> {
            Long j = journal.insert(adjustment("keep", old, 1000));
            journal.reverse(j, kst("1981-04-05 09:00"), "test", "tester");
            return j;
        });
        jdbc.update("INSERT INTO iap_period_log(period, action, actor, reason) VALUES ('1981-03-01', 'review', 'tester', 'test')");
        for (String s : List.of("UPDATE iap_journal SET memo='x' WHERE id=" + id, "DELETE FROM iap_journal WHERE id=" + id,
                "UPDATE iap_journal_lines SET debit_milli=debit_milli+1 WHERE journal_id=" + id, "DELETE FROM iap_journal_lines WHERE journal_id=" + id,
                "UPDATE iap_period_log SET reason='x'", "DELETE FROM iap_period_log", "TRUNCATE iap_journal_lines", "TRUNCATE iap_journal CASCADE",
                "TRUNCATE iap_period_log")) {
            assertTrue(sqlState(() -> jdbc.execute(s)).startsWith("42501"), s);
        }
        // 열린 달은 아무리 오래돼도 남는다
        assertEquals(0L, job.purge(kst("1992-06-01 00:00")));
        assertEquals(2, journals("%"));
        // 올해 1월 1일 − 5년보다 늦은 날짜는 함수가 거부한다
        for (LocalDate d : List.of(LocalDate.now(), LocalDate.now().minusYears(4))) {
            String err = sqlState(() -> jdbc.queryForObject("SELECT iap_ledger_purge(?, 1000)", Long.class, d));
            assertTrue(err.startsWith("42501") && err.contains("minimum retention"), err);
        }
        jdbc.update("UPDATE iap_periods SET state='closed', closed_at=now(), closed_by='tester' WHERE period IN ('1981-03-01', '1981-04-01')");
        assertTrue(job.purge(kst("1992-06-01 00:00")) >= 2);
        assertEquals(0, journals("%"));
        assertEquals(0, count("SELECT count(*) FROM iap_journal_lines"));
    }

    @Test
    void closedPeriod() throws Exception {
        for (String p : List.of("2043-05-01", "2043-06-01")) {
            jdbc.update("INSERT INTO iap_periods(period, state, closed_at, closed_by) VALUES (?::date, 'closed', now(), 'tester')", p);
        }
        buy("late", "2043-05-20 09:00").product().price(1_000_000L).save();
        journal.fill();
        Journal j = get("purchase:apple:late");
        assertEquals("2043-07", j.period());
        assertEquals("2043-05", j.origin());
        String direct = sqlState(() -> jdbc.update("INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES ('direct', 'adjustment', 'KRW', '2043-05-02', '2043-05-01', 'estimated')"));
        assertTrue(direct.contains("is not open"), direct);
        jdbc.update("UPDATE iap_periods SET state='closed' WHERE period='2043-07-01'");
        String added = sqlState(() -> jdbc.update("INSERT INTO iap_journal_lines(journal_id, account, debit_milli, credit_milli) VALUES (?, 'revenue', 5, 0), (?, 'refunds', 0, 5)", j.id(), j.id()));
        assertTrue(added.contains("is not open"), added);

        // 마감은 진행 중인 넣기를 기다리고, 마감 뒤의 넣기는 다음 달로 간다
        jdbc.update("INSERT INTO iap_periods(period) VALUES ('2044-01-01')");
        var tx = new TransactionTemplate(txm);
        CompletableFuture<Integer> closed = tx.execute(s -> {
            journal.insert(adjustment("first", kst("2044-01-01 10:00"), 10));
            var f = CompletableFuture.supplyAsync(() -> jdbc.update("UPDATE iap_periods SET state='closed' WHERE period='2044-01-01'"));
            assertThrows(TimeoutException.class, () -> f.get(300, TimeUnit.MILLISECONDS));
            return f;
        });
        closed.get(10, TimeUnit.SECONDS);
        assertEquals("2044-01", get("first").period());
        books.inTx(() -> journal.insert(adjustment("second", kst("2044-01-01 10:00"), 10)));
        assertEquals("2044-02", get("second").period());
        assertEquals("2044-01", get("second").origin());
    }

    @Test
    void concurrentFill() {
        useFees(Map.of("apple", StoreFee.of(3000)));
        for (int i = 0; i < 20; i++) {
            Buy b = buy("c" + (100 + i), "2045-02-10 09:00").product().price(1_000_000L);
            if (i % 4 == 0) b.revoked(kst("2045-03-01 09:00"));
            b.save();
        }
        var runs = java.util.stream.IntStream.range(0, 4).mapToObj(i -> CompletableFuture.supplyAsync(journal::fill)).toList();
        for (var r : runs) assertNull(r.join().error);
        for (int i = 0; i < 20; i++) assertEquals(i % 4 == 0 ? 3 : 2, count("SELECT count(*) FROM iap_journal WHERE transaction_id=?", "c" + (100 + i)));
    }

    @Test
    @SuppressWarnings("unchecked")
    void health() throws Exception {
        Instant old = Instant.now().minus(2, ChronoUnit.HOURS);
        buy("missing", "2046-01-10 09:00").product().price(1_000_000L).created(old).save();
        buy("refunded", "2046-01-11 09:00").product().price(1_000_000L).created(old).save();
        journal.fill();
        jdbc.update("UPDATE iap_purchases SET state='revoked', revoked_at='2046-02-01T00:00:00Z', updated_at=now()-interval '2 hours' WHERE transaction_id='refunded'");
        buy("later", "2046-01-12 09:00").product().price(1_000_000L).created(old).save();
        Map<String, Object> h = job.check();
        assertEquals(false, h.get("ok"));
        assertEquals(1L, h.get("missingPurchasesStale"));
        assertEquals(1L, h.get("missingRefundsStale"));
        assertEquals(0L, h.get("unbalanced"));
        assertEquals("ledger:missing", IapBooksJob.alertsOf(h).get(0).key());
        journal.fill();
        h = job.check();
        for (String k : List.of("missingPurchases", "missingRefunds", "missingReversals", "unbalanced")) assertEquals(0L, h.get(k), k);
        for (Map<String, Object> t : (List<Map<String, Object>>) h.get("totals")) assertEquals(t.get("debitMilli"), t.get("creditMilli"));
        assertEquals(List.of(), IapBooksJob.alertsOf(h));

        assertEquals(404, call("GET", "/admin/iap/ledger/health", null, null).status());
        Resp r = admin("GET", "/admin/iap/ledger/health", "", null);
        assertEquals(200, r.status());
        assertNotNull(r.body().get("ok"));
        assertNotNull(r.body().get("totals"));
        assertEquals("Asia/Seoul", ((Map<String, Object>) r.body().get("config")).get("timezone"));
        assertTrue(!r.body().toString().contains("missing="));
        r = admin("GET", "/admin/iap/stats", "", null);
        assertNotNull(((Map<String, Object>) r.body().get("ledger")).get("missingPurchases"));
        assertNotNull(r.body().get("pendingNotifications"));
    }

    @Test
    void sweepStageKeepsGoingWhenAJournalFails() {
        buy("fine", "2047-01-10 09:00").product().price(1_000_000L).save();
        buy("boom", "2047-01-11 09:00").product().price(1_000_000L).save();
        jdbc.execute("CREATE OR REPLACE FUNCTION ledger_test_boom() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN"
                + " IF NEW.transaction_id = 'boom' THEN RAISE EXCEPTION 'boom'; END IF; RETURN NEW; END $$");
        jdbc.execute("CREATE TRIGGER ledger_test_boom BEFORE INSERT ON iap_journal FOR EACH ROW EXECUTE FUNCTION ledger_test_boom()");
        try {
            String summary = worker.sweepOnce();
            assertTrue(summary.endsWith(" journaled=1"), summary);
            assertNotNull(get("purchase:apple:fine"));
            assertNull(get("purchase:apple:boom"));
            Map<String, Object> h = job.check();
            assertEquals(false, h.get("ok"));
            assertTrue(((String) h.get("lastError")).startsWith("1 failed, first: route=apple"), String.valueOf(h.get("lastError")));
            assertTrue(IapBooksJob.alertsOf(h).stream().anyMatch(a -> a.key().equals("ledger:error")));
        } finally {
            jdbc.execute("DROP TRIGGER ledger_test_boom ON iap_journal");
        }
        job.stage(Duration.ofSeconds(30));
        assertNotNull(get("purchase:apple:boom"));
    }

    /** 오류 문구에 거래 ID와 분개 키를 넣지 않는다: DB 오류의 DETAIL, 분개 검사 문구 모두 */
    @Test
    void errorsNeverCarryTransactionIds() throws Exception {
        String txn = "SECRET-TXN-4711";
        buy(txn, "2047-02-10 09:00").product().price(1_000_000L).save();
        jdbc.execute("CREATE OR REPLACE FUNCTION ledger_test_leak() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN"
                + " RAISE EXCEPTION 'leak test' USING ERRCODE = '23505', DETAIL = 'Key (event_key)=(' || NEW.event_key || ') already exists.'; END $$");
        jdbc.execute("CREATE TRIGGER ledger_test_leak BEFORE INSERT ON iap_journal FOR EACH ROW EXECUTE FUNCTION ledger_test_leak()");
        try {
            IapJournal.Fill f = journal.fill();
            assertEquals(1, f.failed);
            assertTrue(f.error.getMessage().contains("leak test (SQLSTATE 23505)"), f.error.getMessage());
            assertNull(f.error.getCause());
            assertTrue(!f.error.getMessage().contains(txn), f.error.getMessage());
            job.stage(Duration.ofSeconds(30));
            assertTrue(job.lastError.contains("leak test") && !job.lastError.contains(txn), job.lastError);
            for (String path : List.of("/admin/iap/ledger/health", "/admin/iap/stats")) {
                String body = send("GET", path, "", null).getContentAsString();
                assertTrue(body.contains("leak test") && !body.contains(txn), body);
            }
        } finally {
            jdbc.execute("DROP TRIGGER ledger_test_leak ON iap_journal");
        }
        IapJournal.Entry bad = adjustment("purchase:apple:" + txn, kst("2047-02-10 09:00"), 5);
        bad.lines = List.of(IapJournal.Line.debit("revenue", 5), IapJournal.Line.credit("refunds", 4));
        RuntimeException err = assertThrows(RuntimeException.class, () -> books.inTx(() -> journal.insert(bad)));
        assertTrue(err.getMessage().contains("iap journal adjustment: unbalanced") && !err.getMessage().contains(txn), err.getMessage());
    }

    /** 수수료 단계는 앞 바퀴가 멈춘 자리에서 이어 간다. 한 바퀴의 상한(시험은 3건) 안에서도 뒤쪽 거래에 닿는다 */
    @Test
    void feeCursor() {
        at("2031-06-15 12:00");
        useFees(Map.of("google", new StoreFee(0, in -> in.priceMilli() == 2_000_000L ? 1500 : 0, false, 0)));
        job.feeRoundMax = 3;
        for (int i = 0; i < 10; i++) buy("skip-0" + i, "2031-04-05 10:00").route("google").product().price(1_000_000L).save();
        buy("tail", "2031-04-06 10:00").route("google").product().price(2_000_000L).save();
        for (int i = 0; i < 3; i++) {
            IapJournal.Fill f = journal.fill(0, 3, () -> false);
            assertTrue(!f.feeDone && f.feeNext != 0);
        }
        assertNull(get("fee:google:tail"));
        int rounds = 0;
        while (rounds < 6) {
            rounds++;
            job.stage(Duration.ofSeconds(30));
            if (get("fee:google:tail") != null) break;
        }
        assertEquals(4, rounds);
        assertTrue(!job.feeFull && job.feeCur != 0);
        buy("fresh", "2031-04-09 10:00").route("google").product().price(2_000_000L).save();
        job.stage(Duration.ofSeconds(30));
        assertNotNull(get("fee:google:fresh"));
        jdbc.update("UPDATE iap_purchases SET price_milli = 2000000 WHERE transaction_id = 'skip-00'");
        job.stage(Duration.ofSeconds(30));
        assertNull(get("fee:google:skip-00"));
        job.feeAt = Instant.now().minus(IapBooksJob.FEE_RESCAN_EVERY).minusSeconds(60);
        job.stage(Duration.ofSeconds(30));
        assertNotNull(get("fee:google:skip-00"));
    }
}
