package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

/**
 * 계정별 원장과 총계정원장(Go판 admin_accounts_test.go): 구매·수수료·환불·인식·늦은 조정이 섞인 석 달, 두 통화.
 * 계정별 원장 = 시산표, 다음 달 시작 = 앞 달 끝, 쪽을 나눠도 잔액이 이어지고, 총계정원장의 달 끝 = 계정별 원장의 끝
 */
@SuppressWarnings("unchecked")
class LedgerAccountsTest extends LedgerTestBase {
    private static final List<String> SECRETS = List.of("acc-s-1", "acc-s-2", "acc-p-1", "acc-p-2", "acc-u-1", "acc-u-2", "purchase:", "refund:");

    private static long num(Object v) { return ((Number) v).longValue(); }

    private static List<Map<String, Object>> list(Map<String, Object> body, String key) { return (List<Map<String, Object>>) body.get(key); }

    private Map<String, Object> ok(String path) throws Exception {
        Resp r = admin("GET", path, "", null);
        assertEquals(200, r.status(), path + " " + r.body());
        for (String s : SECRETS) assertTrue(!r.body().toString().contains(s), path + " " + s);
        return r.body();
    }

    private List<String[]> csv(String path) throws Exception {
        var res = send("GET", path, "", null);
        assertEquals(200, res.getStatus());
        String body = new String(res.getContentAsByteArray(), StandardCharsets.UTF_8);
        assertTrue(body.startsWith("\uFEFF"));
        for (String s : SECRETS) assertTrue(!body.contains(s), s);
        return body.substring(1).lines().map(l -> l.split(",", -1)).toList();
    }

    @Test
    void accountAndGeneralLedger() throws Exception {
        at("2031-06-15 12:00");
        books.config = IapLedgerConfig.of(seoul().feeRate(in -> 3000).build());
        plan("ledger.monthly", "month");
        buy("acc-s-1", "2031-03-10 10:00").save();
        sub("acc-s-1", "ledger.monthly", "2031-04-10 10:00", null, "acc-s-1");
        buy("acc-p-2", "2031-03-20 10:00").product().save();
        buy("acc-p-1", "2031-04-02 10:00").product().revoked(kst("2031-05-03 10:00")).save();
        buy("acc-s-2", "2031-04-05 10:00").revoked(kst("2031-05-02 10:00")).save();
        sub("acc-s-2", "ledger.monthly", "2031-05-05 10:00", null, "acc-s-2");
        buy("acc-u-1", "2031-04-20 10:00").product().country("US").currency("USD").price(2_990L).save();
        buy("acc-u-2", "2031-05-11 10:00").product().country("US").currency("USD").price(4_990L).revoked(kst("2031-05-20 10:00")).save();
        fill();
        assertEquals(200, admin("POST", "/admin/iap/ledger/periods/2031-03/close", "ops-a", null).status());
        IapJournal.Entry late = new IapJournal.Entry("acc-late", "adjustment");
        late.currency = "KRW";
        late.occurredAt = kst("2031-03-25 10:00");
        late.lines = List.of(IapJournal.Line.debit("adjustment", 123_000), IapJournal.Line.credit("revenue", 123_000));
        long lateId = books.inTx(() -> journal.insert(late));
        assertEquals(201, admin("POST", "/admin/iap/ledger/adjustments", "ops-a", Map.of("currency", "USD", "reason", "=SUM(A1) 입금 확인", "period", "2031-05",
                "lines", List.of(Map.of("account", "cash", "debitMilli", 1_000), Map.of("account", "store_receivable", "creditMilli", 1_000)))).status());
        assertEquals("adjustment,fee,purchase,recognition,refund",
                jdbc.queryForObject("SELECT string_agg(DISTINCT kind, ',' ORDER BY kind) FROM iap_journal", String.class));

        List<String> accounts = new ArrayList<>(IapJournal.ACCOUNTS);
        accounts.sort(null);
        for (String a : accounts) assertNotNull(IapJournal.NORMAL.get(a), a);
        Map<String, Long> closing = new HashMap<>();
        int seen = 0;
        for (String cur : List.of("KRW", "USD")) {
            for (String a : accounts) {
                long prev = 0;
                for (String m : List.of("2031-02", "2031-03", "2031-04", "2031-05", "2031-06")) {
                    String at = cur + " " + a + " " + m;
                    var row = list(ok("/admin/iap/ledger/trial-balance?period=" + m), "rows").stream()
                            .filter(x -> x.get("currency").equals(cur) && x.get("account").equals(a)).findFirst().orElse(Map.of());
                    var l = ok("/admin/iap/ledger/accounts/" + a + "?period=" + m + "&currency=" + cur + "&limit=500");
                    assertEquals(null, l.get("next"), at);
                    assertEquals(IapJournal.NORMAL.get(a), l.get("normal"), at);
                    for (String k : List.of("openingMilli", "debitMilli", "creditMilli", "closingMilli")) {
                        assertEquals(num(row.getOrDefault(k, 0)), num(l.get(k)), at + " " + k);
                    }
                    assertEquals(prev, num(l.get("openingMilli")), at);
                    long bal = num(l.get("openingMilli")), d = 0, c = 0, lastJournal = 0, lastLine = 0;
                    for (var ln : list(l, "lines")) {
                        bal += num(ln.get("debitMilli")) - num(ln.get("creditMilli"));
                        d += num(ln.get("debitMilli"));
                        c += num(ln.get("creditMilli"));
                        assertEquals(bal, num(ln.get("balanceMilli")), at);
                        long j = num(ln.get("journalId")), id = num(ln.get("lineId"));
                        assertTrue(j > lastJournal || (j == lastJournal && id > lastLine), at);
                        lastJournal = j;
                        lastLine = id;
                        assertTrue(!((List<?>) ln.get("counter")).isEmpty(), at);
                        assertEquals(1, count("SELECT count(*) FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE l.id=? AND l.account=? AND j.currency=? AND to_char(j.period, 'YYYY-MM')=?",
                                id, a, cur, m), at);
                        seen++;
                    }
                    assertEquals(num(l.get("debitMilli")), d, at);
                    assertEquals(num(l.get("creditMilli")), c, at);
                    assertEquals(num(l.get("closingMilli")), bal, at);
                    prev = num(l.get("closingMilli"));
                    closing.put(cur + "/" + a + "/" + m, prev);
                }
            }
        }
        assertEquals(count("SELECT count(*) FROM iap_journal_lines"), seen);
        assertEquals(2_990L - 900 - 1_000, closing.get("USD/store_receivable/2031-05"));

        var purchases = list(ok("/admin/iap/ledger/accounts/store_receivable?period=2031-04&currency=KRW"), "lines").stream()
                .filter(x -> x.get("kind").equals("purchase") && num(x.get("debitMilli")) > 0).toList();
        assertTrue(!purchases.isEmpty());
        for (var ln : purchases) {
            assertTrue(List.of(List.of("deferred_revenue", "vat_payable"), List.of("revenue", "vat_payable")).contains(ln.get("counter")), String.valueOf(ln));
            assertNotNull(ln.get("purchaseId"));
        }
        var adj = list(ok("/admin/iap/ledger/accounts/adjustment?period=2031-04&currency=KRW"), "lines");
        assertEquals(1, adj.size());
        assertEquals(lateId, num(adj.get(0).get("journalId")));
        assertEquals("2031-03", adj.get(0).get("originPeriod"));
        assertEquals(List.of("revenue"), adj.get(0).get("counter"));

        for (String[] c : new String[][] {{"store_receivable", "2031-04", "KRW"}, {"deferred_revenue", "2031-04", "KRW"}, {"revenue", "2031-04", "KRW"}, {"store_receivable", "2031-05", "USD"}}) {
            String base = "/admin/iap/ledger/accounts/" + c[0] + "?period=" + c[1] + "&currency=" + c[2];
            var whole = list(ok(base), "lines");
            assertTrue(whole.size() >= 3, base);
            int at = 0, pages = 0;
            Object after = null;
            do {
                var page = ok(base + "&limit=2" + (after == null ? "" : "&after=" + after));
                assertTrue(list(page, "lines").size() <= 2);
                for (var ln : list(page, "lines")) {
                    assertEquals(whole.get(at).get("lineId"), ln.get("lineId"), base);
                    assertEquals(whole.get(at).get("balanceMilli"), ln.get("balanceMilli"), base);
                    at++;
                }
                pages++;
                after = page.get("next");
            } while (after != null);
            assertEquals(whole.size(), at, base);
            assertEquals((whole.size() + 1) / 2, pages, base);
        }

        for (String cur : List.of("KRW", "USD")) {
            var g = ok("/admin/iap/ledger/general?year=2031&currency=" + cur);
            assertEquals("2031", g.get("year"));
            List<String> names = new ArrayList<>();
            for (var a : list(g, "accounts")) {
                String name = (String) a.get("account");
                names.add(name);
                var months = list(a, "months");
                assertEquals(12, months.size());
                assertEquals(0L, num(a.get("openingMilli")));
                assertEquals(IapJournal.NORMAL.get(name), a.get("normal"));
                boolean moved = false;
                for (int i = 0; i < 12; i++) {
                    var mo = months.get(i);
                    String period = String.format("2031-%02d", i + 1);
                    assertEquals(period, mo.get("period"));
                    moved |= num(mo.get("debitMilli")) != 0 || num(mo.get("creditMilli")) != 0;
                    Long want = closing.get(cur + "/" + name + "/" + period);
                    if (want != null) assertEquals(want, num(mo.get("closingMilli")), cur + " " + name + " " + period);
                    assertEquals(period.compareTo("2031-03") <= 0, mo.get("closed"), period);
                }
                assertTrue(moved, name);
                assertEquals(closing.get(cur + "/" + name + "/2031-06"), num(months.get(11).get("closingMilli")));
            }
            assertEquals(cur.equals("KRW") ? "adjustment,deferred_revenue,refunds,revenue,store_fee,store_receivable,vat_payable"
                    : "cash,refunds,revenue,store_fee,store_receivable", String.join(",", names));
        }
        for (var a : list(ok("/admin/iap/ledger/general?year=2032&currency=KRW"), "accounts")) {
            assertEquals(closing.get("KRW/" + a.get("account") + "/2031-06"), num(a.get("openingMilli")));
            var jan = list(a, "months").get(0);
            assertEquals(num(a.get("openingMilli")), num(jan.get("closingMilli")));
            assertEquals(false, jan.get("closed"));
        }
        assertEquals(0, list(ok("/admin/iap/ledger/general?year=2030&currency=KRW"), "accounts").size());

        for (String path : List.of("accounts/revenue?period=2031-04&currency=KRW", "general?year=2031&currency=KRW",
                "export?period=2031-04&kind=account&account=revenue&currency=KRW")) {
            assertEquals(404, call("GET", "/admin/iap/ledger/" + path, null, null).status(), path);
        }
        for (String q : List.of("accounts/nope?period=2031-04&currency=KRW", "accounts/revenue?currency=KRW", "accounts/revenue?period=2031-13&currency=KRW",
                "accounts/revenue?period=2031-04", "accounts/revenue?period=2031-04&currency=krw", "accounts/revenue?period=2031-04&currency=KRWX",
                "accounts/revenue?period=2031-04&currency=KRW&limit=0", "accounts/revenue?period=2031-04&currency=KRW&limit=501",
                "accounts/revenue?period=2031-04&currency=KRW&after=-1", "accounts/revenue?period=2031-04&currency=KRW&after=x",
                "accounts/revenue?period=2031-04&currency=KRW&after=999999999", "general?currency=KRW", "general?year=31&currency=KRW",
                "general?year=20311&currency=KRW", "general?year=2031", "general?year=2031&currency=usd", "export?period=2031-04&kind=account&currency=KRW",
                "export?period=2031-04&kind=account&account=revenue", "export?period=2031-04&kind=account&account=x&currency=KRW")) {
            assertEquals(400, admin("GET", "/admin/iap/ledger/" + q, "", null).status(), q);
        }

        var res = send("GET", "/admin/iap/ledger/export?period=2031-05&kind=account&account=cash&currency=USD", "", null);
        assertTrue(res.getHeader("Content-Disposition").contains("iap-ledger-2031-05-account-cash-USD.csv"));
        var recs = csv("/admin/iap/ledger/export?period=2031-05&kind=account&account=cash&currency=USD");
        assertEquals("period,currency,account,journal_no,line_no,journal_date,kind,basis,route,product_id,purchase_id,origin_period,counter,debit,credit,balance,memo",
                String.join(",", recs.get(0)));
        assertEquals(4, recs.size());
        assertEquals("opening 0", recs.get(1)[6] + " " + recs.get(1)[15]);
        assertEquals("adjustment 1 store_receivable '=SUM(A1) 입금 확인", recs.get(2)[6] + " " + recs.get(2)[13] + " " + recs.get(2)[12] + " " + recs.get(2)[16]);
        assertEquals("closing 1", recs.get(3)[6] + " " + recs.get(3)[15]);
        recs = csv("/admin/iap/ledger/export?period=2031-04&kind=account&account=store_receivable&currency=KRW");
        String[] last = recs.get(recs.size() - 1);
        assertEquals("closing", last[6]);
        assertEquals(IapReports.formatMilli(closing.get("KRW/store_receivable/2031-04")), last[15]);
        assertEquals(last[15], recs.get(recs.size() - 2)[15]);
        assertEquals(IapReports.formatMilli(closing.get("KRW/store_receivable/2031-03")), recs.get(1)[15]);

        // 번호가 큰 분개의 줄이 먼저 들어가도 순서는 (분개, 줄)이고 커서가 그 순서를 따른다
        jdbc.update("INSERT INTO iap_periods(period) VALUES('2031-06-01') ON CONFLICT DO NOTHING");
        long[] ids = new long[2];
        new org.springframework.transaction.support.TransactionTemplate(txm).executeWithoutResult(s -> {
            String ins = "INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES(?, 'adjustment', 'EUR', ?, '2031-06-01', 'estimated') RETURNING id";
            ids[0] = jdbc.queryForObject(ins, Long.class, "test:a", odt(kst("2031-06-10 10:00")));
            ids[1] = jdbc.queryForObject(ins, Long.class, "test:b", odt(kst("2031-06-11 10:00")));
            for (long[] j : new long[][] {{ids[1], 7_000}, {ids[0], 5_000}, {ids[1], 1_000}}) {
                jdbc.update("INSERT INTO iap_journal_lines(journal_id, account, debit_milli) VALUES(?, 'cash', ?)", j[0], j[1]);
                jdbc.update("INSERT INTO iap_journal_lines(journal_id, account, credit_milli) VALUES(?, 'revenue', ?)", j[0], j[1]);
            }
        });
        List<String> got = new ArrayList<>();
        Object after = null;
        do {
            var page = ok("/admin/iap/ledger/accounts/cash?period=2031-06&currency=EUR&limit=1" + (after == null ? "" : "&after=" + after));
            var ln = list(page, "lines").get(0);
            got.add(ln.get("journalId") + ":" + ln.get("debitMilli") + ":" + ln.get("balanceMilli"));
            after = page.get("next");
        } while (after != null);
        assertEquals(List.of(ids[0] + ":5000:5000", ids[1] + ":7000:12000", ids[1] + ":1000:13000"), got);
    }

    @org.springframework.beans.factory.annotation.Autowired org.springframework.transaction.PlatformTransactionManager txm;
}
