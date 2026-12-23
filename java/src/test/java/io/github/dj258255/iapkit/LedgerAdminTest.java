package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.IapAccounting.StoreFee;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import org.junit.jupiter.api.Test;
import org.springframework.mock.web.MockHttpServletResponse;

/** 장부 조회 경로와 조정 분개(Go판 admin_journal_test.go, ledger_fees_test.go의 화면 시험) */
@SuppressWarnings("unchecked")
class LedgerAdminTest extends LedgerTestBase {
    private Map<String, Object> ok(String path) throws Exception {
        Resp r = admin("GET", path, "", null);
        assertEquals(200, r.status(), path + " " + r.body());
        return r.body();
    }

    private static List<Map<String, Object>> list(Map<String, Object> body, String key) { return (List<Map<String, Object>>) body.get(key); }

    private static long num(Object v) { return ((Number) v).longValue(); }

    private String text(MockHttpServletResponse res) throws Exception { return new String(res.getContentAsByteArray(), StandardCharsets.UTF_8); }

    private List<String[]> csv(String body) {
        assertTrue(body.startsWith("\uFEFF"), "BOM");
        return body.substring(1).lines().map(l -> l.split(",", -1)).toList();
    }

    private static Map<String, Object> line(String account, long debit, long credit) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("account", account);
        if (debit != 0) m.put("debitMilli", debit);
        if (credit != 0) m.put("creditMilli", credit);
        return m;
    }

    private static Map<String, Object> body(Object... kv) {
        Map<String, Object> m = new LinkedHashMap<>();
        for (int i = 0; i < kv.length; i += 2) m.put((String) kv[i], kv[i + 1]);
        return m;
    }

    private Resp adjust(Map<String, Object> b) throws Exception { return admin("POST", "/admin/iap/ledger/adjustments", "ops-a", b); }

    @Test
    void adminPaths() throws Exception {
        at("2031-06-15 12:00");
        books.config = IapLedgerConfig.of(seoul().feeRate(in -> 3000).build());
        plan("ledger.monthly", "month");
        String secret = "GPA.0000-SECRET-TOKEN-LIKE-0001";
        buy(secret, "2031-04-02 10:00").route("google").product().revoked(kst("2031-05-03 10:00")).save();
        buy("sub-secret-1", "2031-03-10 10:00").save();
        sub("sub-secret-1", "ledger.monthly", "2031-04-10 10:00", null, "sub-secret-1");
        buy("usd-secret-1", "2031-04-20 10:00").product().country("US").currency("USD").price(2_990L).save();
        fill();
        java.util.function.Consumer<Object> noSecret = raw -> {
            for (String s : List.of(secret, "sub-secret-1", "usd-secret-1", "purchase:", "refund:")) assertTrue(!raw.toString().contains(s), s);
        };
        Map<String, Object> out = ok("/admin/iap/ledger/journal?limit=3");
        noSecret.accept(out);
        assertEquals(3, list(out, "items").size());
        Map<String, Object> first = list(out, "items").get(0);
        assertTrue(((List<?>) first.get("lines")).size() >= 2);
        assertNotNull(first.get("debitMilli"));
        assertNotNull(first.get("purchaseId"));
        Set<Long> seen = new HashSet<>();
        while (true) {
            for (var it : list(out, "items")) assertTrue(seen.add(num(it.get("id"))), "쪽이 겹침");
            if (out.get("next") == null) break;
            out = ok("/admin/iap/ledger/journal?limit=3&before=" + out.get("next"));
            noSecret.accept(out);
        }
        assertEquals(count("SELECT count(*) FROM iap_journal"), seen.size());
        assertEquals(2, list(ok("/admin/iap/ledger/journal?kind=recognition"), "items").size());
        assertEquals(1, list(ok("/admin/iap/ledger/journal?account=refunds"), "items").size());
        assertEquals(1, list(ok("/admin/iap/ledger/journal?period=2031-05"), "items").size());
        long pid = jdbc.queryForObject("SELECT id FROM iap_purchases WHERE transaction_id=?", Long.class, secret);
        out = ok("/admin/iap/ledger/journal?purchase=" + pid);
        noSecret.accept(out);
        assertEquals(3, list(out, "items").size());
        assertEquals(0, list(ok("/admin/iap/ledger/journal?purchase=999999"), "items").size());
        for (String bad : List.of("kind=nope", "account=cashx", "period=2031-13", "route=paypal", "basis=maybe", "from=yesterday", "limit=0", "before=-1", "purchase=x")) {
            assertEquals(400, admin("GET", "/admin/iap/ledger/journal?" + bad, "", null).status(), bad);
        }
        long refundId = jdbc.queryForObject("SELECT id FROM iap_journal WHERE kind='refund'", Long.class);
        out = ok("/admin/iap/ledger/journal/" + refundId);
        noSecret.accept(out);
        assertEquals("refund", out.get("kind"));
        assertEquals(2, list(out, "related").size());
        assertEquals(pid, num(out.get("purchaseId")));
        assertEquals(404, admin("GET", "/admin/iap/ledger/journal/999999", "", null).status());

        Map<String, Map<String, Object>> by = new HashMap<>();
        for (var it : list(ok("/admin/iap/ledger/summary?from=2031-03&to=2031-06"), "items")) by.put(it.get("period") + "/" + it.get("currency"), it);
        var apr = by.get("2031-04/KRW");
        assertEquals(11_000_000L, num(apr.get("billingsMilli")));
        assertEquals(12_904_000L, num(apr.get("revenueMilli")));
        assertEquals(3_300_000L, num(apr.get("feeMilli")));
        assertEquals(1_000_000L, num(apr.get("vatMilli")));
        assertEquals(0L, num(apr.get("deferredEndMilli")));
        var gross = (Map<String, Object>) apr.get("gross");
        assertEquals(12_904_000L, num(gross.get("revenueMilli")));
        assertEquals(3_300_000L, num(gross.get("feeMilli")));
        assertEquals(9_604_000L, num(gross.get("resultMilli")));
        assertEquals(9_604_000L, num(((Map<String, Object>) apr.get("net")).get("revenueMilli")));
        var may = by.get("2031-05/KRW");
        assertEquals(10_000_000L, num(may.get("refundsMilli")));
        assertEquals(-3_300_000L, num(may.get("feeMilli")));
        assertEquals(1L, num(may.get("refunds")));
        assertEquals(-10_000_000L, num(((Map<String, Object>) may.get("gross")).get("revenueMilli")));
        var mar = by.get("2031-03/KRW");
        assertEquals(11_000_000L, num(mar.get("billingsMilli")));
        assertEquals(7_096_000L, num(mar.get("revenueMilli")));
        assertEquals(2_904_000L, num(mar.get("deferredEndMilli")));
        assertEquals(2_990L, num(by.get("2031-04/USD").get("billingsMilli")));
        assertEquals(900L, num(by.get("2031-04/USD").get("feeMilli")));
        assertEquals(400, admin("GET", "/admin/iap/ledger/summary?from=2031-06&to=2031-01", "", null).status());

        var res = send("GET", "/admin/iap/ledger/export?period=2031-04&kind=lines", "", null);
        assertEquals(200, res.getStatus());
        assertTrue(res.getContentType().startsWith("text/csv"));
        noSecret.accept(text(res));
        List<String[]> recs = csv(text(res));
        assertEquals("journal_no", recs.get(0)[0]);
        assertEquals("debit", recs.get(0)[12]);
        assertTrue(recs.size() >= 5);
        boolean usd = false;
        for (String[] r : recs.subList(1, recs.size())) {
            if (r[10].equals("USD") && r[11].equals("store_receivable") && r[12].equals("2.99")) usd = true;
            if (r[10].equals("KRW") && r[11].equals("store_receivable")) assertTrue(List.of("", "0", "11000").contains(r[12]), r[12]);
        }
        assertTrue(usd);
        recs = csv(text(send("GET", "/admin/iap/ledger/export?period=2031-04", "", null)));
        assertEquals("period,currency,account,opening,debit,credit,closing", String.join(",", recs.get(0)));
        assertTrue(recs.size() >= 4);
        assertEquals(400, send("GET", "/admin/iap/ledger/export?period=2031-04&kind=all", "", null).getStatus());

        var lines2 = List.of(line("store_fee", 500_000, 0), line("store_receivable", 0, 500_000));
        List<Map<String, Object>> bads = List.of(
                body("currency", "KRW", "lines", lines2),
                body("currency", "KRW", "reason", "x", "lines", List.of(line("store_fee", 500, 0), line("store_receivable", 0, 400))),
                body("currency", "KRW", "reason", "x", "lines", List.of(line("bonus", 500, 0), line("store_receivable", 0, 500))),
                body("currency", "KRW", "reason", "x", "lines", List.of(line("store_fee", 500, 500), line("store_receivable", 0, 500))),
                body("currency", "KRW", "reason", "x", "lines", lines2.subList(0, 1)),
                body("currency", "won", "reason", "x", "lines", lines2),
                body("currency", "KRW", "reason", "x", "period", "2031-07", "lines", lines2),
                body("currency", "KRW", "reason", "x", "basis", "guess", "lines", lines2));
        for (var b : bads) assertEquals(400, adjust(b).status(), b.toString());
        String memo = "4월 수수료 정산 차이(보고서 기준)";
        Resp r = adjust(body("currency", "KRW", "reason", memo, "period", "2031-04", "basis", "confirmed", "requestId", "fee-2031-04", "lines", lines2));
        assertEquals(201, r.status(), String.valueOf(r.body()));
        assertEquals(true, r.body().get("posted"));
        assertEquals("2031-04", r.body().get("period"));
        long id = num(r.body().get("id"));
        r = adjust(body("currency", "KRW", "reason", memo, "period", "2031-04", "requestId", "fee-2031-04", "lines", lines2));
        assertEquals(200, r.status());
        assertEquals(false, r.body().get("posted"));
        assertEquals(id, num(r.body().get("id")));
        out = ok("/admin/iap/ledger/journal/" + id);
        assertEquals("adjustment", out.get("kind"));
        assertEquals("ops-a", out.get("actor"));
        assertEquals("confirmed", out.get("basis"));
        assertEquals(memo, out.get("memo"));
        assertNull(out.get("purchaseId"));
        r = adjust(body("currency", "KRW", "reason", "현금 입금 확인", "period", "2031-06",
                "lines", List.of(line("cash", 7_700_000, 0), line("store_receivable", 0, 7_700_000))));
        assertEquals(201, r.status());
        assertEquals("2031-06", r.body().get("period"));
        for (String m : List.of("2031-04", "2031-06")) assertEquals(true, ok("/admin/iap/ledger/trial-balance?period=" + m).get("balanced"));
        assertEquals(201, adjust(body("currency", "KRW", "reason", "=HYPERLINK(\"x\")", "period", "2031-06", "lines", lines2)).status());
        assertTrue(text(send("GET", "/admin/iap/ledger/export?period=2031-06&kind=lines", "", null)).contains("'=HYPERLINK"));
    }

    @Test
    void formatAndCsvSafe() {
        Map.of(0L, "0", 4_900_000L, "4900", 2_990L, "2.99", 2_900L, "2.9", 1L, "0.001", -1_500L, "-1.5", -11_000_000L, "-11000")
                .forEach((in, want) -> assertEquals(want, IapReports.formatMilli(in)));
        Map.of("=1+1", "'=1+1", "+x", "'+x", "-3", "'-3", "@a", "'@a", "plain", "plain", "", "").forEach((in, want) -> assertEquals(want, IapReports.csvSafe(in)));
    }

    @Test
    void closedMonthRejectsAdjustment() throws Exception {
        at("2031-06-15 12:00");
        assertEquals(200, admin("POST", "/admin/iap/ledger/periods/2031-04/close", "ops-a", null).status());
        Resp r = adjust(body("period", "2031-04", "currency", "KRW", "reason", "늦은 조정",
                "lines", List.of(line("adjustment", 1000, 0), line("revenue", 0, 1000))));
        assertEquals("409 ledger_period_closed", r.status() + " " + errCode(r.body()));
    }

    @Test
    void adjustmentValidation() throws Exception {
        at("2031-06-15 12:00");
        java.util.function.LongFunction<List<Map<String, Object>>> ln = d -> List.of(line("cash", d, 0), line("store_receivable", 0, d));
        record Bad(String name, Map<String, Object> body, String code) {}
        for (Bad c : List.of(
                new Bad("KRW 0.5원", body("period", "2031-06", "currency", "KRW", "reason", "x", "lines", ln.apply(1_000_500)), "ledger_amount_unit"),
                new Bad("USD 0.005", body("period", "2031-06", "currency", "USD", "reason", "x", "lines", ln.apply(1_005)), "ledger_amount_unit"),
                new Bad("JPY 1.5엔", body("period", "2031-06", "currency", "JPY", "reason", "x", "lines", ln.apply(1_500)), "ledger_amount_unit"),
                new Bad("달 없음", body("currency", "KRW", "reason", "x", "lines", ln.apply(1_000)), "bad_request"),
                new Bad("빈 달", body("period", "", "currency", "KRW", "reason", "x", "lines", ln.apply(1_000)), "bad_request"),
                new Bad("13월", body("period", "2031-13", "currency", "KRW", "reason", "x", "lines", ln.apply(1_000)), "bad_request"),
                new Bad("날짜 모양", body("period", "2031-06-01", "currency", "KRW", "reason", "x", "lines", ln.apply(1_000)), "bad_request"))) {
            Resp r = adjust(c.body());
            assertEquals("400 " + c.code(), r.status() + " " + errCode(r.body()), c.name());
        }
        for (Map<String, Object> b : List.of(
                body("period", "2031-06", "currency", "KRW", "reason", "x", "lines", ln.apply(1_000)),
                body("period", "2031-06", "currency", "USD", "reason", "x", "lines", ln.apply(10)),
                body("period", "2031-06", "currency", "BHD", "reason", "x", "lines", ln.apply(1)),
                body("period", "2031-05", "currency", "XYZ", "reason", "x", "lines", ln.apply(20)))) {
            assertEquals(201, adjust(b).status(), b.toString());
        }
    }

    @Test
    void inputVat() throws Exception {
        at("2031-06-15 12:00");
        books.config = IapLedgerConfig.of(seoul().fee("apple", new StoreFee(3000, null, true, 1000)).fee("google", new StoreFee(1500, null, true, 0)).build());
        buy("iv-1", "2031-04-05 10:00").product().save();
        buy("iv-g", "2031-04-06 10:00").route("google").product().save();
        fill();
        assertEquals(Map.of("store_fee", 3_000_000L, "input_vat", 300_000L, "store_receivable", -3_300_000L), get("fee:apple:iv-1").lines());
        assertEquals(Map.of("store_fee", 1_500_000L, "store_receivable", -1_500_000L), get("fee:google:iv-g").lines());
        assertEquals(7_700_000L, balance("iv-1", "store_receivable"));
        revoke("iv-1", "2031-05-03 10:00");
        fill();
        assertEquals(Map.of("refunds", 10_000_000L, "vat_payable", 1_000_000L, "store_fee", -3_000_000L, "input_vat", -300_000L, "store_receivable", -7_700_000L),
                get("refund:apple:iv-1:1").lines());
        for (String a : List.of("input_vat", "store_fee", "store_receivable", "vat_payable")) assertEquals(0L, balance("iv-1", a), a);
        unrevoke("iv-1");
        fill();
        assertEquals(300_000L, balance("iv-1", "input_vat"));
        Map<String, Object> tb = ok("/admin/iap/ledger/trial-balance?period=2031-04");
        assertEquals(true, tb.get("balanced"));
        var row = list(tb, "rows").stream().filter(x -> x.get("account").equals("input_vat") && x.get("currency").equals("KRW")).findFirst().orElseThrow();
        assertEquals(300_000L, num(row.get("debitMilli")));
        assertEquals(300_000L, num(row.get("closingMilli")));
        var out = ok("/admin/iap/ledger/accounts/input_vat?period=2031-04&currency=KRW");
        assertEquals("debit", out.get("normal"));
        assertEquals(300_000L, num(out.get("closingMilli")));
        var gl = list(ok("/admin/iap/ledger/general?year=2031&currency=KRW"), "accounts").stream().filter(a -> a.get("account").equals("input_vat")).findFirst().orElseThrow();
        assertEquals("debit", gl.get("normal"));
        var months = list(gl, "months");
        assertEquals(300_000L, num(months.get(3).get("closingMilli")));
        assertEquals(0L, num(months.get(4).get("closingMilli")));
        assertEquals(300_000L, num(months.get(5).get("closingMilli")));
        String raw = text(send("GET", "/admin/iap/ledger/export?period=2031-04&kind=account&account=input_vat&currency=KRW", "", null));
        assertTrue(raw.contains("input_vat") && raw.contains("closing"), raw);
        raw = text(send("GET", "/admin/iap/ledger/export?period=2031-04&kind=totals", "", null));
        assertTrue(raw.contains("KRW,input_vat,0,300,0,300"), raw);
        assertEquals(3, list(ok("/admin/iap/ledger/journal?account=input_vat"), "items").size());
        out = ok("/admin/iap/ledger/health");
        var cfg = (Map<String, Object>) out.get("config");
        var apple = (Map<String, Object>) ((Map<String, Object>) cfg.get("fees")).get("apple");
        assertEquals(true, out.get("ok"), String.valueOf(out));
        assertEquals("stores", cfg.get("feeSource"));
        assertEquals(1000, apple.get("vatOnFeeBP"));
        assertEquals(3000, apple.get("rateBP"));
        assertEquals(true, apple.get("onNet"));
        String path = "/admin/iap/ledger/summary?from=2031-04&to=2031-04";
        var item = list(ok(path), "items").get(0);
        var basis = (Map<String, Map<String, Object>>) item.get("basis");
        assertEquals(300_000L, num(item.get("inputVatMilli")));
        assertEquals(4_500_000L, num(item.get("feeMilli")));
        assertEquals(300_000L, num(basis.get("estimated").get("inputVatMilli")));
        assertEquals(4_500_000L, num(basis.get("estimated").get("feeMilli")));
        assertEquals(0L, num(basis.get("confirmed").get("feeMilli")));
        assertEquals(201, adjust(body("period", "2031-04", "currency", "KRW", "reason", "보고서 확인", "basis", "confirmed",
                "lines", List.of(line("store_fee", 50_000, 0), line("store_receivable", 0, 50_000)))).status());
        item = list(ok(path), "items").get(0);
        basis = (Map<String, Map<String, Object>>) item.get("basis");
        assertEquals(4_550_000L, num(item.get("feeMilli")));
        assertEquals(4_500_000L, num(basis.get("estimated").get("feeMilli")));
        assertEquals(50_000L, num(basis.get("confirmed").get("feeMilli")));
    }

    @Test
    void feeEnabledLater() throws Exception {
        at("2031-06-15 12:00");
        buy("late-fee", "2031-03-10 10:00").product().save();
        fill();
        assertEquals(200, admin("POST", "/admin/iap/ledger/periods/2031-03/close", "ops-a", null).status());
        assertNull(get("fee:apple:late-fee"));
        books.config = IapLedgerConfig.of(seoul().fee("apple", new StoreFee(3000, null, true, 1000)).build());
        job.stage(Duration.ofSeconds(30));
        Journal j = get("fee:apple:late-fee");
        assertNotNull(j);
        assertEquals("2031-04 2031-03", j.period() + " " + j.origin());
        assertEquals(300_000L, j.lines().get("input_vat"));
    }

    @Test
    void deferredPath() throws Exception {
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
        var out = ok("/admin/iap/ledger/deferred");
        assertEquals(1, list(out, "remaining").size());
        var r = list(out, "remaining").get(0);
        assertEquals(num(r.get("balanceMilli")), num(r.get("scheduledMilli")) + num(r.get("unscheduledMilli")) + num(r.get("otherMilli")));
        assertEquals(10_000_000L, num(r.get("unscheduledMilli")));
        assertEquals(0L, num(r.get("otherMilli")));
        assertEquals(1L, num(r.get("unknownCount")));
        List<String> months = new ArrayList<>();
        long sum = 0;
        for (var c : list(out, "schedule")) {
            if (!c.get("purchasePeriod").equals("2031-02")) continue;
            months.add((String) c.get("month"));
            sum += num(c.get("amountMilli"));
        }
        assertEquals("2032-02", months.get(months.size() - 1));
        assertEquals(-balance("y-1", "deferred_revenue"), sum);
        assertTrue(!list(out, "booked").isEmpty());
    }

    /** 직접 지급과 회수에 IapAdminName이 준 이름이 남는다. 이름이 없으면 "admin" */
    @Test
    void grantsRecordTheOperatorName() throws Exception {
        plan("ledger.monthly", "month");
        String path = "/admin/iap/users/" + user + "/grants";
        Map<String, Object> grant = body("entitlement", "plus", "reason", "x");
        jdbc.update("DELETE FROM iap_grants WHERE user_id=?", user);
        Resp first = admin("POST", path, "ops-a", grant);
        assertEquals(201, first.status(), String.valueOf(first.body()));
        assertEquals("ops-a", ((Map<String, Object>) first.body().get("grant")).get("granted_by"));
        Resp second = admin("POST", path, "", grant);
        var g = (Map<String, Object>) second.body().get("grant");
        assertEquals("admin", g.get("granted_by"));
        assertEquals("admin", jdbc.queryForObject("SELECT revoked_by FROM iap_grants WHERE id=?", String.class, num(((Map<String, Object>) first.body().get("grant")).get("id"))));
        Resp revoked = admin("POST", "/admin/iap/grants/" + g.get("id") + "/revoke", "ops-b", null);
        assertEquals("ops-b", ((Map<String, Object>) revoked.body().get("grant")).get("revoked_by"));
        jdbc.update("DELETE FROM iap_grants WHERE user_id=?", user);
    }
}
