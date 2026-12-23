package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertArrayEquals;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.IapAccounting.StoreFee;
import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CompletableFuture;
import java.util.zip.GZIPInputStream;
import java.util.zip.ZipEntry;
import java.util.zip.ZipOutputStream;
import org.junit.jupiter.api.Test;
import org.springframework.mock.web.MockHttpServletResponse;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/**
 * 정산 보고서 대사(Go판 recon_test.go). 실제 정산 파일이 없어 스토어 공식 도움말의 칸 이름으로 지어낸 파일을 쓴다. 금액은 지어낸 값이다
 */
@SuppressWarnings("unchecked")
class ReconTest extends LedgerTestBase {
    private static final ZoneId PT = ZoneId.of("America/Los_Angeles");
    private static final List<String> EARNINGS_COLS = List.of("Description", "Transaction Date", "Transaction Time", "Tax Type", "Transaction Type",
            "Refund Type", "Product Title", "Package ID", "Product Type", "SKU ID", "Hardware", "Buyer Country", "Buyer State", "Buyer Postcode",
            "Buyer Currency", "Amount (Buyer Currency)", "Currency Conversion Rate", "Merchant Currency", "Amount (Merchant Currency)",
            "Base Plan or Purchase Option ID", "Offer ID", "Group ID", "First USD 1M Eligible", "Service Fee %", "Fee Description", "Promotion ID",
            "Sales Channel");
    private static final List<String> SALES_COLS = List.of("Order Number", "Order Charged Date", "Financial Status", "Currency of Sale", "Charged Amount");
    private static final String APPLE_HEAD = "Start Date\tEnd Date\tUPC\tISRC/ISBN\tVendor Identifier\tQuantity\tPartner Share\tExtended Partner Share\t"
            + "Partner Share Currency\tSale or Return\tApple Identifier\tArtist/Show/Developer/Author\tTitle\tLabel/Studio/Network/Developer/Publisher\tGrid\t"
            + "Product Type Identifier\tISAN/Other Identifier\tCountry Of Sale\tPre-order Flag\tPromo Code\tCustomer Price\tCustomer Currency";

    private static byte[] utf8(String s) { return s.getBytes(StandardCharsets.UTF_8); }

    private static byte[] csv(List<String> cols, List<Map<String, String>> rows) {
        List<String[]> records = new ArrayList<>();
        records.add(cols.toArray(String[]::new));
        for (var r : rows) records.add(cols.stream().map(c -> r.getOrDefault(c, "")).toArray(String[]::new));
        return utf8(IapReports.csv(records));
    }

    private static Map<String, String> map(String... kv) {
        Map<String, String> m = new LinkedHashMap<>();
        for (int i = 0; i < kv.length; i += 2) m.put(kv[i], kv[i + 1]);
        return m;
    }

    /** Earnings 줄 하나. 금액은 구매자 통화와 판매자 통화가 같다(KRW) */
    private static Map<String, String> earning(String order, String date, String clock, String type, String sku, String amount) {
        return map("Description", order, "Transaction Date", date, "Transaction Time", clock, "Transaction Type", type, "SKU ID", sku,
                "Buyer Country", "KR", "Buyer State", "Seoul", "Buyer Postcode", "99887", "Hardware", "phone-model-x", "Buyer Currency", "KRW",
                "Amount (Buyer Currency)", amount, "Currency Conversion Rate", "1.000000", "Merchant Currency", "KRW", "Amount (Merchant Currency)", amount,
                "Package ID", "com.example.app", "Product Title", "지어낸 상품");
    }

    private static byte[] zip(byte[] data, String... names) throws IOException {
        var out = new ByteArrayOutputStream();
        try (var z = new ZipOutputStream(out)) {
            for (String n : names) {
                z.putNextEntry(new ZipEntry(n));
                z.write(data);
                z.closeEntry();
            }
        }
        return out.toByteArray();
    }

    private static String gunzip(byte[] b) throws IOException {
        return new String(new GZIPInputStream(new ByteArrayInputStream(b)).readAllBytes(), StandardCharsets.UTF_8);
    }

    private Resp upload(String kind, String period, String name, byte[] body) throws Exception {
        String url = "/admin/iap/recon/reports?kind=" + kind + "&period=" + period + "&name=" + URLEncoder.encode(name, StandardCharsets.UTF_8);
        var req = MockMvcRequestBuilders.post(java.net.URI.create(url)).header("X-Admin", "1").header("X-Admin-Name", "ops-a")
                .contentType("application/x-www-form-urlencoded").content(body);
        MockHttpServletResponse res = mvc.perform(req).andReturn().getResponse();
        String text = res.getContentAsString(StandardCharsets.UTF_8);
        return new Resp(res.getStatus(), text.startsWith("{") ? json.readValue(text, Map.class) : Map.of(), null);
    }

    private Resp created(String kind, String period, String name, byte[] body) throws Exception {
        Resp r = upload(kind, period, name, body);
        assertEquals(201, r.status(), String.valueOf(r.body()));
        return r;
    }

    private void googleOrder(String token, String order) { jdbc.update("UPDATE iap_purchases SET order_id=? WHERE transaction_id=?", order, token); }

    private static long num(Object v) { return ((Number) v).longValue(); }

    private static Map<String, Object> report(Resp r) { return (Map<String, Object>) r.body().get("report"); }

    private static Map<String, Integer> counts(Resp r) { return (Map<String, Integer>) r.body().get("counts"); }

    private Map<String, Map<String, Object>> items(long report) throws Exception {
        Resp r = admin("GET", "/admin/iap/recon/reports/" + report + "?limit=500", "", null);
        assertEquals(200, r.status(), String.valueOf(r.body()));
        Map<String, Map<String, Object>> out = new HashMap<>();
        for (var it : (List<Map<String, Object>>) r.body().get("items")) out.put((String) it.get("key"), it);
        return out;
    }

    private static Map<String, Object> check(Map<String, Map<String, Object>> items, String key, String status, String reasons) {
        Map<String, Object> it = items.get(key);
        assertNotNull(it, key);
        assertEquals(status + " " + reasons, it.get("status") + " " + String.join(",", (List<String>) it.get("reasons")), key);
        return it;
    }

    private Map<String, Object> feeByCurrency(String kind, String currency) throws Exception {
        Resp r = admin("GET", "/admin/iap/recon/confirm?kind=" + kind + "&period=2031-04", "", null);
        assertEquals(200, r.status(), String.valueOf(r.body()));
        return ((List<Map<String, Object>>) r.body().get("currencies")).stream().filter(c -> c.get("currency").equals(currency)).findFirst().orElseThrow();
    }

    @Test
    void parseMilli() {
        Map.ofEntries(Map.entry("4900", 4_900_000L), Map.entry("4,900.00", 4_900_000L), Map.entry("12,345.67", 12_345_670L), Map.entry("-1.23", -1_230L),
                Map.entry("+3", 3_000L), Map.entry("(1.5)", -1_500L), Map.entry("0.005", 5L), Map.entry(".5", 500L), Map.entry("-0.495", -495L),
                Map.entry("1.2300", 1_230L), Map.entry(" 7 ", 7_000L)).forEach((in, want) -> assertEquals(want, IapReconParser.parseMilli(in), in));
        for (String in : List.of("1.2345", "", "abc", "1.2.3", "-", "1e3", "9999999999999999")) {
            assertThrows(IapReconParser.Unreadable.class, () -> IapReconParser.parseMilli(in), in);
        }
    }

    @Test
    void parser() throws Exception {
        List<String> cols = new ArrayList<>(EARNINGS_COLS);
        cols.add(0, "Future Column");
        Collections.reverse(cols);
        var third = earning("GPA.1111-1111-1111-11112", "Dec 4, 2031", "6:00:00 AM PST", "Charge refund", "item", "-3,300");
        third.put("Refund Type", "Full");
        byte[] data = csv(cols, List.of(earning("GPA.1111-1111-1111-11111..0", "Apr 4, 2031", "6:00:00 PM PDT", "Charge", "plus.monthly", "11,000"),
                earning("GPA.1111-1111-1111-11111..0", "Apr 4, 2031", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,650"), third));
        var p = IapReconParser.parse(IapReconParser.GOOGLE_EARNINGS, zip(data, "earnings_203104.csv"), PT);
        assertEquals(3, p.lines.size());
        assertEquals(11_000_000L, p.lines.get(0).amount);
        assertEquals(-1_650_000L, p.lines.get(1).merchantAmount);
        assertEquals("Full", p.lines.get(2).refundType);
        assertEquals("plus.monthly KRW 2", p.lines.get(0).productId + " " + p.lines.get(0).currency + " " + p.lines.get(0).lineNo);
        assertEquals(Instant.parse("2031-04-05T01:00:00Z"), p.lines.get(0).occurredAt);
        assertEquals(Instant.parse("2031-12-04T14:00:00Z"), p.lines.get(2).occurredAt);
        String kept = gunzip(p.raw);
        for (String s : List.of("Buyer Postcode", "Buyer State", "Hardware", "99887", "Seoul", "phone-model-x")) assertTrue(!kept.contains(s), s);
        assertTrue(kept.contains("GPA.1111-1111-1111-11111..0") && kept.contains("Future Column"));
        assertEquals(3, p.removed.size());
        String text = new String(data, StandardCharsets.UTF_8);
        byte[] le = ("\uFEFF" + text).getBytes(StandardCharsets.UTF_16LE);
        for (byte[] body : List.of(le, utf8("\uFEFF" + text))) {
            assertEquals(3, IapReconParser.parse(IapReconParser.GOOGLE_EARNINGS, body, PT).lines.size());
        }
        var missing = assertThrows(IapApiException.class, () -> IapReconParser.parse(IapReconParser.GOOGLE_EARNINGS,
                csv(List.of("Transaction Date", "Transaction Type", "Buyer Currency", "Amount (Buyer Currency)", "Amount (Merchant Currency)"), List.of()), PT));
        assertEquals("recon_missing_columns", missing.code());
        assertTrue(missing.getMessage().contains("Description") && missing.getMessage().contains("Merchant Currency"), missing.getMessage());
        var bad = assertThrows(IapApiException.class, () -> IapReconParser.parse(IapReconParser.GOOGLE_EARNINGS,
                csv(EARNINGS_COLS, List.of(earning("GPA.1", "Apr 4, 2031", "", "Charge", "x", "1.2345"))), PT));
        assertEquals("recon_bad_file", bad.code());
        assertTrue(bad.getMessage().contains("2번째 줄") && bad.getMessage().contains("Amount (Buyer Currency)"), bad.getMessage());
        byte[] two = zip(data, "a.csv", "b.csv");
        assertTrue(assertThrows(IapApiException.class, () -> IapReconParser.parse(IapReconParser.GOOGLE_EARNINGS, two, PT)).getMessage().contains("zip"));
        assertThrows(IapApiException.class, () -> IapReconParser.parse(IapReconParser.GOOGLE_EARNINGS, utf8("\n\n"), PT));
        assertThrows(IapApiException.class, () -> IapReconParser.parse(IapReconParser.APPLE_FINANCIAL, new byte[] {0x1f, (byte) 0x8b, 1, 2, 3}, PT));
        // CSV: 따옴표 칸의 쉼표·줄 바꿈·겹따옴표, 느슨한 따옴표, 빈 줄
        var rows = IapReconParser.csv("a,\"b,\"\"c\"\"\r\nd\",e\"f\n\n\"g\"h\",\n");
        assertEquals(2, rows.size());
        assertArrayEquals(new String[] {"a", "b,\"c\"\nd", "e\"f"}, rows.get(0));
        assertArrayEquals(new String[] {"g\"h", ""}, rows.get(1));
        // 애플: 탭 구분, 반품(R) 수량이 양수로 와도 음수, 꼬리 줄은 건너뛴다
        String apple = String.join("\n", APPLE_HEAD,
                "04/01/2031\t04/30/2031\t\t\tplus.monthly\t2\t7700.00\t15400.00\tKRW\tS\t1\tdev\t\"Plus\" 월간\t\t\tIAY\t\tKR\t\t\t11000.00\tKRW",
                "04/01/2031\t04/30/2031\t\t\tplus.monthly\t1\t7700.00\t7700.00\tKRW\tR\t1\tdev\tPlus\t\t\tIAY\t\tKR\t\t\t11000.00\tKRW",
                "04/01/2031\t04/30/2031\t\t\tplus.monthly\t-1\t7700.00\t-7700.00\tKRW\tR\t1\tdev\tPlus\t\t\tIAY\t\tKR\t\t\t-11000.00\tKRW",
                "Total_Rows\t3", "");
        var a = IapReconParser.parse(IapReconParser.APPLE_FINANCIAL, IapReconParser.gzip(utf8(apple)), PT);
        assertEquals(3, a.lines.size());
        assertEquals(1, a.skipped);
        assertEquals(List.of(2, -1, -1), a.lines.stream().map(l -> l.quantity).toList());
        assertEquals(-7_700_000L, a.lines.get(1).merchantAmount);
        assertEquals(-7_700_000L, a.lines.get(2).merchantAmount);
        assertEquals(11_000_000L, a.lines.get(2).amount);
        assertTrue(a.raw.length > 0 && a.removed.isEmpty());
        long old = IapReconParser.maxPlain;
        IapReconParser.maxPlain = 1 << 10;
        try {
            byte[] bomb = IapReconParser.gzip(utf8("0".repeat(1 << 12)));
            assertEquals("recon_too_large", assertThrows(IapApiException.class, () -> IapReconParser.parse(IapReconParser.APPLE_FINANCIAL, bomb, PT)).code());
        } finally {
            IapReconParser.maxPlain = old;
        }
    }

    /** 한 줄은 500칸까지(머리 줄 포함), 줄 수 상한은 담기 전에 본다 */
    @Test
    void columnAndLineLimits() throws Exception {
        for (String[] c : new String[][] {{IapReconParser.GOOGLE_SALES, ","}, {IapReconParser.APPLE_FINANCIAL, "\t"}}) {
            String wide = "a" + c[1].repeat(500), most = "a" + c[1].repeat(499);
            // 500칸은 지나가고 다음 검사(꼭 필요한 칸)에서 걸린다
            var ok = assertThrows(IapApiException.class, () -> IapReconParser.parse(c[0], utf8(most + "\n" + most + "\n"), PT));
            assertEquals("recon_missing_columns", ok.code(), c[0]);
            for (String body : List.of(wide + "\n", "a\n" + wide + "\n", "a\n\"q\"" + c[1].repeat(500))) {
                var e = assertThrows(IapApiException.class, () -> IapReconParser.parse(c[0], utf8(body), PT));
                assertEquals("recon_too_large 칸이 너무 많아요(500칸까지)", e.code() + " " + e.getMessage(), c[0]);
            }
            int old = IapReconParser.maxLines;
            IapReconParser.maxLines = 3;
            try {
                var e = assertThrows(IapApiException.class, () -> IapReconParser.parse(c[0], utf8("a\n".repeat(10)), PT));
                assertEquals("recon_too_large 줄이 너무 많아요(3줄까지)", e.code() + " " + e.getMessage(), c[0]);
            } finally {
                IapReconParser.maxLines = old;
            }
        }
        Resp r = upload("google_sales", "2031-04", "s.csv", utf8("a" + ",".repeat(500) + "\n"));
        assertEquals("413 recon_too_large", r.status() + " " + errCode(r.body()));
        assertEquals(0, count("SELECT count(*) FROM iap_recon_reports"));
    }

    @Test
    void googleEarnings() throws Exception {
        at("2031-06-15 12:00");
        books.config = IapLedgerConfig.of(seoul().feeRate(in -> 1500).build());
        buy("GPA.1000-0000-0000-00001..0", "2031-04-05 10:00").route("google").productId("plus.monthly").save();
        buy("GPA.1000-0000-0000-00002..0", "2031-04-06 10:00").route("google").productId("plus.monthly").save();
        buy("tok-secret-C", "2031-04-07 10:00").route("google").kind("product").productId("item.small").price(3_300_000L).save();
        googleOrder("tok-secret-C", "GPA.1000-0000-0000-00003");
        buy("GPA.1000-0000-0000-00005..0", "2031-04-10 10:00").route("google").productId("plus.monthly").save();
        buy("GPA.1000-0000-0000-00006..0", "2031-04-28 10:00").route("google").productId("plus.monthly").save();
        buy("tok-secret-G", "2031-04-08 10:00").route("google").kind("product").productId("item.big").save();
        googleOrder("tok-secret-G", "GPA.1000-0000-0000-00007");
        buy("tok-secret-H", "2031-04-09 10:00").route("google").kind("product").productId("item.small").price(3_300_000L).revoked(kst("2031-04-12 10:00")).save();
        googleOrder("tok-secret-H", "GPA.1000-0000-0000-00008");
        buy("GPA.1000-0000-0000-00010..0", "2031-05-02 10:00").route("google").productId("plus.monthly").save();
        assertNull(journal.fill().error);
        String[][] data = {
                {"00001..0", "4", "6:00:00 PM PDT", "Charge", "plus.monthly", "11,000"}, {"00001..0", "4", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,650"},
                {"00002..0", "5", "6:00:00 PM PDT", "Charge", "plus.monthly", "9,900"}, {"00002..0", "5", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,485"},
                {"00003", "6", "6:00:00 PM PDT", "Charge", "item.small", "3,300"}, {"00003", "6", "6:00:00 PM PDT", "Google fee", "item.small", "-495"},
                {"00003", "15", "9:00:00 AM PDT", "Charge refund", "item.small", "-3,300"}, {"00003", "15", "9:00:00 AM PDT", "Google fee refund", "item.small", "495"},
                {"00007", "7", "6:00:00 PM PDT", "Charge", "item.big", "10,000"}, {"00007", "7", "6:00:00 PM PDT", "Tax", "item.big", "1,000"},
                {"00007", "7", "6:00:00 PM PDT", "Google fee", "item.big", "-1,500"}, {"00008", "8", "6:00:00 PM PDT", "Charge", "item.small", "3,300"},
                {"00008", "8", "6:00:00 PM PDT", "Google fee", "item.small", "-495"}, {"00009", "20", "12:00:00 PM PDT", "Charge", "item.other", "4,900"},
                {"00009", "20", "12:00:00 PM PDT", "Google fee", "item.other", "-735"}};
        List<Map<String, String>> rows = new ArrayList<>();
        for (String[] r : data) rows.add(earning("GPA.1000-0000-0000-" + r[0], "Apr " + r[1] + ", 2031", r[2], r[3], r[4], r[5]));
        rows.get(6).put("Refund Type", "Full");
        byte[] file = zip(csv(EARNINGS_COLS, rows), "earnings_203104.csv");
        // 운영자가 아니면 없는 경로
        assertEquals(404, call("POST", "/admin/iap/recon/reports?kind=google_earnings&period=2031-04&name=a.zip", null, "x").status());
        Resp r = upload("google_earnings", "2031-03", "earnings_203104.zip", file);
        assertEquals("400 recon_period_mismatch", r.status() + " " + errCode(r.body()));
        r = created("google_earnings", "2031-04", "earnings_203104.zip", file);
        assertTrue(!r.body().toString().contains("tok-secret") && !r.body().toString().contains("transaction"), r.body().toString());
        Map<String, Integer> want = Map.of("matched", 2, "mismatch", 3, "only_store", 1, "only_ledger", 1, "pending", 1, "unresolved", 6);
        assertEquals(want, counts(r));
        long reportId = num(report(r).get("id"));
        assertEquals(15, report(r).get("lines"));
        assertEquals("ops-a", report(r).get("uploadedBy"));
        assertTrue(((String) report(r).get("rawNote")).contains("Buyer Postcode"));
        assertEquals("America/Los_Angeles", report(r).get("timezone"));
        var items = items(reportId);
        var a = check(items, "GPA.1000-0000-0000-00001..0", "matched", "");
        assertEquals(1_650_000L, num(a.get("storeFeeMilli")));
        assertEquals(9_350_000L, num(a.get("storeNetMilli")));
        assertNotNull(a.get("purchaseId"));
        assertEquals(11_000_000L, num(a.get("ledgerAmountMilli")));
        check(items, "GPA.1000-0000-0000-00002..0", "mismatch", "amount");
        var c = check(items, "GPA.1000-0000-0000-00003", "mismatch", "refund");
        assertEquals(true, c.get("storeRefunded"));
        assertEquals(false, c.get("ledgerRefunded"));
        assertEquals(0L, num(c.get("storeFeeMilli")));
        check(items, "GPA.1000-0000-0000-00007", "matched", "");
        check(items, "GPA.1000-0000-0000-00008", "mismatch", "refund");
        check(items, "GPA.1000-0000-0000-00009", "only_store", "");
        check(items, "GPA.1000-0000-0000-00005..0", "only_ledger", "");
        check(items, "GPA.1000-0000-0000-00006..0", "pending", "");
        assertEquals(8, items.size());
        r = upload("google_earnings", "2031-04", "다시.zip", file);
        assertEquals(200, r.status());
        assertEquals(true, r.body().get("duplicate"));
        assertEquals(reportId, num(report(r).get("id")));
        assertEquals(8, count("SELECT count(*) FROM iap_recon_items"));
        assertEquals(1, count("SELECT count(*) FROM iap_recon_reports"));
        // 처리
        java.util.function.BiFunction<String, String, Resp> resolve = (key, reason) -> {
            try {
                return admin("POST", "/admin/iap/recon/items/" + items.get(key).get("id") + "/resolve", "ops-b", reason == null ? null : Map.of("reason", reason));
            } catch (Exception e) {
                throw new IllegalStateException(e);
            }
        };
        r = resolve.apply("GPA.1000-0000-0000-00002..0", null);
        assertEquals("400 ledger_reason_required", r.status() + " " + errCode(r.body()));
        r = resolve.apply("GPA.1000-0000-0000-00002..0", "할인 쿠폰 금액, 스토어 기준이 맞음");
        assertEquals("200 ops-b", r.status() + " " + r.body().get("resolvedBy"));
        r = resolve.apply("GPA.1000-0000-0000-00002..0", "또");
        assertEquals("409 recon_already_resolved", r.status() + " " + errCode(r.body()));
        r = resolve.apply("GPA.1000-0000-0000-00001..0", "맞음");
        assertEquals("409 recon_nothing_to_resolve", r.status() + " " + errCode(r.body()));
        assertEquals(200, resolve.apply("GPA.1000-0000-0000-00008", "확인함").status());
        r = admin("GET", "/admin/iap/recon/confirm?kind=google_earnings&period=2031-04", "", null);
        assertEquals(1, ((List<?>) r.body().get("currencies")).size());
        assertEquals(1, ((Map<String, Object>) r.body().get("skipped")).get("noLedger"));
        var krw = feeByCurrency("google_earnings", "KRW");
        assertEquals(5_130_000L, num(krw.get("reportFeeMilli")));
        assertEquals(5_445_000L, num(krw.get("ledgerFeeMilli")));
        assertEquals(-315_000L, num(krw.get("diffMilli")));
        assertEquals(5, krw.get("items"));
        Map<String, Object> confirm = Map.of("kind", "google_earnings", "period", "2031-04", "currency", "KRW");
        r = admin("POST", "/admin/iap/recon/confirm", "ops-b", confirm);
        assertEquals("409 recon_unresolved", r.status() + " " + errCode(r.body()));
        assertNotNull(r.body().get("counts"));
        // 다시 맞춰도 결과가 그대로면 처리 표시가 남고, 원장이 바뀌면 지워진다
        jdbc.update("UPDATE iap_purchases SET price_milli=3000000 WHERE transaction_id='tok-secret-H'");
        assertEquals(200, admin("POST", "/admin/iap/recon/reconcile", "", Map.of("kind", "google_earnings", "period", "2031-04")).status());
        var again = items(reportId);
        assertEquals("ops-b", again.get("GPA.1000-0000-0000-00002..0").get("resolvedBy"));
        assertNull(check(again, "GPA.1000-0000-0000-00008", "mismatch", "amount,refund").get("resolvedAt"));
        assertEquals(8, again.size());
        r = admin("GET", "/admin/iap/recon/reports/" + reportId + "?status=open", "", null);
        for (var it : (List<Map<String, Object>>) r.body().get("items")) {
            assertEquals(200, admin("POST", "/admin/iap/recon/items/" + it.get("id") + "/resolve", "ops-b", Map.of("reason", "원본 확인")).status());
        }
        r = admin("POST", "/admin/iap/recon/confirm", "ops-b", confirm);
        assertEquals(201, r.status(), String.valueOf(r.body()));
        assertEquals(true, r.body().get("posted"));
        assertEquals(-315_000L, num(r.body().get("diffMilli")));
        assertEquals("2031-04", r.body().get("period"));
        long jid = num(r.body().get("id"));
        Map<String, Object> j = jdbc.queryForMap("SELECT basis, kind, memo, actor FROM iap_journal WHERE id=?", jid);
        assertEquals("confirmed adjustment ops-b", j.get("basis") + " " + j.get("kind") + " " + j.get("actor"));
        assertTrue(((String) j.get("memo")).contains("google_earnings 2031-04 KRW"));
        assertEquals(1, count("SELECT count(*) FROM iap_journal_lines WHERE journal_id=? AND account='store_receivable' AND debit_milli=315000", jid));
        assertEquals(1, count("SELECT count(*) FROM iap_journal_lines WHERE journal_id=? AND account='store_fee' AND credit_milli=315000", jid));
        r = admin("POST", "/admin/iap/recon/confirm", "ops-b", confirm);
        assertEquals(200, r.status());
        assertEquals(false, r.body().get("posted"));
        krw = feeByCurrency("google_earnings", "KRW");
        assertEquals(0L, num(krw.get("diffMilli")));
        assertEquals(-315_000L, num(krw.get("confirmedMilli")));
        r = admin("GET", "/admin/iap/recon/confirm?kind=google_sales&period=2031-04", "", null);
        assertEquals("400 recon_no_fee", r.status() + " " + errCode(r.body()));
        // 같은 달의 새 파일은 앞 파일을 대체한다
        r = created("google_earnings", "2031-04", "earnings_203104.zip", zip(csv(EARNINGS_COLS, rows.subList(0, 13)), "earnings_203104.csv"));
        assertEquals(List.of((int) reportId), r.body().get("superseded"));
        var n = counts(r);
        assertEquals(0, n.get("only_store"));
        assertEquals(7, n.get("matched") + n.get("mismatch") + n.get("only_ledger") + n.get("pending"));
        r = admin("GET", "/admin/iap/recon/reports?kind=google_earnings", "", null);
        var list = (List<Map<String, Object>>) r.body().get("items");
        assertEquals(2, list.size());
        assertNotNull(list.get(1).get("supersededBy"));
        assertNull(list.get(1).get("counts"));
        assertNotNull(list.get(0).get("counts"));
        var res = send("GET", "/admin/iap/recon/reports/" + reportId + "/raw", "", null);
        assertEquals(200, res.getStatus());
        assertEquals("application/gzip", res.getContentType());
        String kept = gunzip(res.getContentAsByteArray());
        assertTrue(!kept.contains("Buyer Postcode") && kept.contains("GPA.1000-0000-0000-00009"), kept);
        // 보관 기간: 장부와 같다. 보류한 달은 남긴다
        assertEquals(0, IapRecon.purge(books, Instant.parse("2041-12-31T00:00:00Z")));
        jdbc.update("UPDATE iap_periods SET purge_hold_until=(now() AT TIME ZONE 'UTC')::date + 100 WHERE period='2031-04-01'");
        assertEquals(1, count("SELECT count(*) FROM iap_periods WHERE period='2031-04-01'"));
        assertEquals(0, IapRecon.purge(books, Instant.parse("2042-01-02T00:00:00Z")));
        assertEquals(2, count("SELECT count(*) FROM iap_recon_reports"));
        jdbc.update("UPDATE iap_periods SET purge_hold_until=NULL WHERE period='2031-04-01'");
        assertEquals(2, IapRecon.purge(books, Instant.parse("2042-01-02T00:00:00Z")));
        for (String t : List.of("iap_recon_reports", "iap_recon_lines", "iap_recon_items")) assertEquals(0, count("SELECT count(*) FROM " + t), t);
    }

    @Test
    void googleSales() throws Exception {
        at("2031-06-15 12:00");
        buy("GPA.2000-0000-0000-00001..0", "2031-04-05 10:00").route("google").productId("plus.monthly").save();
        buy("GPA.2000-0000-0000-00002..0", "2031-04-06 10:00").route("google").productId("plus.monthly").revoked(kst("2031-04-08 10:00")).save();
        buy("GPA.2000-0000-0000-00003..0", "2031-04-07 10:00").route("google").productId("plus.monthly").save();
        List<String> cols = List.of("Order Number", "Order Charged Date", "Order Charged Timestamp", "Financial Status", "Device Model", "Product Title",
                "Package ID", "Product Type", "SKU ID", "Currency of Sale", "Item Price", "Taxes Collected", "Charged Amount", "City of Buyer",
                "State of Buyer", "Postal Code of Buyer", "Country of Buyer");
        List<Map<String, String>> rows = new ArrayList<>();
        for (String[] r : new String[][] {{"00001..0", "2031-04-05 10:00", "Charged", "10,000", "1,000", "11,000"},
                {"00002..0", "2031-04-06 10:00", "Charged", "10,000", "1,000", "11,000"}, {"00002..0", "2031-04-08 10:00", "Refund", "-10,000", "-1,000", "-11,000"},
                {"00003..0", "2031-04-20 10:00", "Charged", "10,000", "1,000", "11,000"}, {"00003..0", "2031-04-21 10:00", "Partial refund", "-5,000", "-500", "-5,500"}}) {
            rows.add(map("Order Number", "GPA.2000-0000-0000-" + r[0], "Order Charged Date", kst(r[1]).atZone(ZoneOffset.UTC).toLocalDate().toString(),
                    "Order Charged Timestamp", Long.toString(kst(r[1]).getEpochSecond()), "Financial Status", r[2], "SKU ID", "plus.monthly",
                    "Currency of Sale", "KRW", "Item Price", r[3], "Taxes Collected", r[4], "Charged Amount", r[5], "Country of Buyer", "KR",
                    "City of Buyer", "Seoul", "Device Model", "phone-model-x"));
        }
        Resp r = created("google_sales", "2031-04", "salesreport_203104.csv", csv(cols, rows));
        assertEquals("UTC", report(r).get("timezone"));
        assertTrue(((String) report(r).get("rawNote")).contains("Device Model"));
        var items = items(num(report(r).get("id")));
        check(items, "GPA.2000-0000-0000-00001..0", "matched", "");
        assertEquals(true, check(items, "GPA.2000-0000-0000-00002..0", "matched", "").get("storeRefunded"));
        check(items, "GPA.2000-0000-0000-00003..0", "mismatch", "partial_refund,refund");
    }

    private static String appleLine(String product, String qty, String share, String ext, String sr, String country, String price, String cur) {
        return String.join("\t", "04/01/2031", "04/30/2031", "", "", product, qty, share, ext, cur, sr, "1", "dev", product, "", "", "IAY", "", country,
                "", "", price, cur);
    }

    private static byte[] appleFile(String... lines) { return utf8(APPLE_HEAD + "\n" + String.join("\n", lines) + "\n"); }

    @Test
    void apple() throws Exception {
        at("2031-06-15 12:00");
        buy("a-1", "2031-04-05 10:00").productId("plus.monthly").save();
        buy("a-2", "2031-04-06 10:00").productId("plus.monthly").save();
        buy("a-3", "2031-03-20 10:00").productId("plus.monthly").revoked(kst("2031-04-10 10:00")).save();
        buy("a-4", "2031-04-07 10:00").kind("product").productId("item.small").price(3_300_000L).save();
        buy("a-5", "2031-04-08 10:00").kind("product").productId("item.two").price(3_300_000L).revoked(kst("2031-04-09 10:00")).save();
        buy("a-6", "2031-04-11 10:00").productId("plus.yearly").country("US").currency("USD").price(29_990L).save();
        buy("a-7", "2031-05-02 10:00").productId("plus.monthly").save();
        byte[] kr = appleFile(appleLine("plus.monthly", "2", "7700.00", "15400.00", "S", "KR", "11000.00", "KRW"),
                appleLine("plus.monthly", "1", "7700.00", "7700.00", "R", "KR", "11000.00", "KRW"),
                appleLine("item.small", "2", "2310.00", "4620.00", "S", "KR", "3300.00", "KRW"),
                appleLine("item.two", "1", "2310.00", "2310.00", "S", "KR", "3300.00", "KRW"),
                appleLine("item.two", "-1", "2310.00", "-2310.00", "R", "KR", "-3300.00", "KRW"),
                appleLine("app.paid", "1", "700.00", "700.00", "S", "KR", "1000.00", "KRW"));
        long reportId = num(report(created("apple_financial", "2031-04", "kr.txt.gz", IapReconParser.gzip(kr))).get("id"));
        var items = items(reportId);
        var m = check(items, "plus.monthly|KR|KRW", "matched", "");
        assertEquals(1, m.get("storeQuantity"));
        assertEquals(1, m.get("ledgerQuantity"));
        assertEquals(11_000_000L, num(m.get("storeAmountMilli")));
        assertEquals(3_300_000L, num(m.get("storeFeeMilli")));
        check(items, "item.small|KR|KRW", "mismatch", "quantity,amount");
        check(items, "item.two|KR|KRW", "matched", "");
        check(items, "app.paid|KR|KRW", "only_store", "");
        check(items, "plus.yearly|US|USD", "only_ledger", "");
        assertEquals(5, items.size());
        Resp r = created("apple_financial", "2031-04", "us.txt", appleFile(appleLine("plus.yearly", "1", "20.99", "20.99", "S", "US", "29.99", "USD")));
        assertEquals(List.of(), r.body().get("superseded"));
        items = items(reportId);
        check(items, "plus.yearly|US|USD", "matched", "");
        check(items, "plus.monthly|KR|KRW", "matched", "");
        var k = feeByCurrency("apple_financial", "KRW");
        assertEquals(5_280_000L, num(k.get("reportFeeMilli")));
        assertEquals(0L, num(k.get("ledgerFeeMilli")));
        assertEquals(5_280_000L, num(k.get("diffMilli")));
        assertEquals(9_000L, num(feeByCurrency("apple_financial", "USD").get("reportFeeMilli")));
        r = created("apple_financial", "2031-04", "all.txt", appleFile(appleLine("plus.monthly", "1", "7700.00", "7700.00", "S", "KR", "11000.00", "KRW"),
                appleLine("plus.yearly", "1", "20.99", "20.99", "S", "US", "29.99", "USD")));
        assertEquals(2, ((List<?>) r.body().get("superseded")).size());
        assertEquals(4, count("SELECT count(*) FROM iap_recon_items WHERE kind='apple_financial'"));
        r = upload("apple_financial_detail", "2031-04", "detail.txt", utf8("Start Date\tEnd Date\tQuantity\n04/01/2031\t04/30/2031\t1\n"));
        assertEquals("400 recon_missing_columns", r.status() + " " + errCode(r.body()));
        assertTrue(r.body().toString().contains("Vendor Identifier"));
    }

    /** 애플 재무와 상세 재무는 같은 판매를 담는다. 둘 다 확정해도 차액은 한 번만 적힌다 */
    @Test
    void appleFeeConfirmOnce() throws Exception {
        at("2031-06-15 12:00");
        buy("a-1", "2031-04-05 10:00").productId("plus.monthly").save();
        String file = "Start Date\tEnd Date\tVendor Identifier\tQuantity\tPartner Share\tExtended Partner Share\tPartner Share Currency\tSale or Return\t"
                + "Country Of Sale\tCustomer Price\tCustomer Currency\n04/01/2031\t04/30/2031\tplus.monthly\t1\t7700.00\t7700.00\tKRW\tS\tKR\t11000.00\tKRW\n";
        created("apple_financial", "2031-04", "a.txt", utf8(file + "\n"));
        created("apple_financial_detail", "2031-04", "b.txt", utf8(file + "\n\n"));
        Resp r = admin("POST", "/admin/iap/recon/confirm", "ops-a", Map.of("kind", "apple_financial", "period", "2031-04", "currency", "KRW"));
        assertEquals(201, r.status(), String.valueOf(r.body()));
        assertEquals(3_300_000L, num(r.body().get("diffMilli")));
        var cur = feeByCurrency("apple_financial_detail", "KRW");
        assertEquals(3_300_000L, num(cur.get("confirmedMilli")));
        assertEquals(0L, num(cur.get("diffMilli")));
        r = admin("POST", "/admin/iap/recon/confirm", "ops-a", Map.of("kind", "apple_financial_detail", "period", "2031-04", "currency", "KRW"));
        assertEquals(200, r.status());
        assertEquals(false, r.body().get("posted"));
        assertEquals(3_300_000L, jdbc.queryForObject("SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint FROM iap_journal j JOIN iap_journal_lines l"
                + " ON l.journal_id=j.id WHERE j.basis='confirmed' AND l.account='store_fee'", Long.class));
    }

    @Test
    void feeConfirmWithInputVat() throws Exception {
        at("2031-06-15 12:00");
        books.config = IapLedgerConfig.of(seoul().fee("google", new StoreFee(1500, null, true, 1000)).build());
        buy("GPA.2000-0000-0000-00001..0", "2031-04-05 10:00").route("google").productId("plus.monthly").save();
        assertNull(journal.fill().error);
        created("google_earnings", "2031-04", "earnings_203104.zip", zip(csv(EARNINGS_COLS, List.of(
                earning("GPA.2000-0000-0000-00001..0", "Apr 4, 2031", "6:00:00 PM PDT", "Charge", "plus.monthly", "11,000"),
                earning("GPA.2000-0000-0000-00001..0", "Apr 4, 2031", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,700"))), "earnings_203104.csv"));
        var krw = feeByCurrency("google_earnings", "KRW");
        assertEquals(1_700_000L, num(krw.get("reportFeeMilli")));
        assertEquals(1_500_000L, num(krw.get("ledgerFeeMilli")));
        assertEquals(150_000L, num(krw.get("ledgerFeeVatMilli")));
        assertEquals(50_000L, num(krw.get("diffMilli")));
        Resp r = admin("POST", "/admin/iap/recon/confirm", "ops-b", Map.of("kind", "google_earnings", "period", "2031-04", "currency", "KRW"));
        assertEquals(201, r.status(), String.valueOf(r.body()));
        assertEquals(50_000L, num(r.body().get("diffMilli")));
        Map<String, Object> sums = jdbc.queryForMap("SELECT coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account='store_fee'), 0)::bigint AS fee,"
                + " coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account='input_vat'), 0)::bigint AS vat"
                + " FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE j.event_key ^@ 'recon:fee:'");
        assertEquals("50000 0", sums.get("fee") + " " + sums.get("vat"));
        assertEquals(0L, num(feeByCurrency("google_earnings", "KRW").get("diffMilli")));
    }

    @Test
    void uploadLimitsAndPending() throws Exception {
        at("2031-04-25 12:00");
        int old = IapReconParser.maxBody;
        IapReconParser.maxBody = 1 << 10;
        try {
            Resp r = upload("google_sales", "2031-04", "salesreport_203104.csv", utf8("x".repeat(2 << 10)));
            assertEquals("413 recon_too_large", r.status() + " " + errCode(r.body()));
        } finally {
            IapReconParser.maxBody = old;
        }
        Resp r = upload("google_sales", "2031-04", "s.csv", new byte[0]);
        assertEquals("400 recon_bad_file", r.status() + " " + errCode(r.body()));
        for (String[] c : new String[][] {{"other_kind", "2031-04", "a.csv"}, {"google_sales", "2031-4", "a.csv"}, {"google_sales", "2031-04", ""}}) {
            assertEquals(400, upload(c[0], c[1], c[2], utf8("a")).status(), Arrays.toString(c));
        }
        r = upload("google_sales", "2031-04", "s.csv", utf8("not,a,report\n1,2,3\n"));
        assertEquals("400 recon_missing_columns", r.status() + " " + errCode(r.body()));
        buy("GPA.3000-0000-0000-00001..0", "2031-04-03 10:00").route("google").save();
        buy("GPA.3000-0000-0000-00002..0", "2031-04-02 10:00").route("google").save();
        byte[] file = csv(SALES_COLS, List.of(map("Order Number", "GPA.3000-0000-0000-00001..0", "Order Charged Date", "2031-04-03",
                "Financial Status", "Charged", "Currency of Sale", "KRW", "Charged Amount", "11000")));
        r = created("google_sales", "2031-04", "salesreport_203104.csv", file);
        assertEquals("1 1 0", counts(r).get("matched") + " " + counts(r).get("pending") + " " + counts(r).get("only_ledger"));
    }

    @Test
    void sameFileConcurrently() throws Exception {
        at("2031-06-15 12:00");
        byte[] file = csv(SALES_COLS, List.of(map("Order Number", "GPA.3000-0000-0000-00009..0", "Order Charged Date", "2031-04-03",
                "Financial Status", "Charged", "Currency of Sale", "KRW", "Charged Amount", "11000")));
        List<CompletableFuture<Integer>> runs = new ArrayList<>();
        for (int i = 0; i < 6; i++) {
            runs.add(CompletableFuture.supplyAsync(() -> {
                try {
                    return upload("google_sales", "2031-04", "salesreport_203104.csv", file).status();
                } catch (Exception e) {
                    throw new IllegalStateException(e);
                }
            }));
        }
        List<Integer> codes = runs.stream().map(CompletableFuture::join).toList();
        assertEquals(1, Collections.frequency(codes, 201), codes.toString());
        assertEquals(5, Collections.frequency(codes, 200), codes.toString());
        assertEquals(1, count("SELECT count(*) FROM iap_recon_reports"));
    }

    @Test
    void hiddenWithoutAdminAndCrossSite() throws Exception {
        at("2031-06-15 12:00");
        for (String route : List.of("POST reports?kind=google_sales&period=2031-04&name=a.csv", "GET reports", "GET reports/1", "GET reports/1/raw",
                "POST reconcile", "POST items/1/resolve", "GET confirm?kind=google_earnings&period=2031-04", "POST confirm",
                "POST pg/toss/sync", "GET pg/toss?period=2031-04")) {
            String[] r = route.split(" ");
            assertEquals(404, call(r[0], "/admin/iap/recon/" + r[1], null, "{\"reason\":\"x\"}").status(), route);
            if (r[0].equals("POST")) {
                var req = MockMvcRequestBuilders.post(java.net.URI.create("/admin/iap/recon/" + r[1])).header("X-Admin", "1").header("Sec-Fetch-Site", "cross-site");
                assertEquals(404, mvc.perform(req).andReturn().getResponse().getStatus(), route);
            }
        }
    }

    /** 애플 부분 환불: 원장 금액에서 환불한 비율만 뺀다(Go판 TestReconApplePartialRefund) */
    @Test
    void applePartialRefund() throws Exception {
        at("2031-06-15 12:00");
        buy("pr-1", "2031-04-05 10:00").productId("plus.monthly").save();
        buy("pr-2", "2031-04-06 10:00").productId("plus.monthly").save();
        service.sync.applyPurchaseState("apple", "pr-2", io.github.dj258255.iapkit.store.State.REVOKED, kst("2031-04-20 10:00"), 40_000);
        String head = "Start Date\tEnd Date\tVendor Identifier\tQuantity\tPartner Share\tExtended Partner Share\tPartner Share Currency\tSale or Return\tCountry Of Sale\tCustomer Price\tCustomer Currency\n";
        Resp r = upload("apple_financial", "2031-04", "kr.txt", utf8(head
                + "04/01/2031\t04/30/2031\tplus.monthly\t2\t7700.00\t15400.00\tKRW\tS\tKR\t11000.00\tKRW\n"
                + "04/01/2031\t04/30/2031\tplus.monthly\t-1\t3080.00\t-3080.00\tKRW\tR\tKR\t-4400.00\tKRW\n"));
        assertEquals(201, r.status(), String.valueOf(r.body()));
        assertEquals(java.util.List.of("matched"), jdbc.queryForList("SELECT status FROM iap_recon_items WHERE purchase_id IS NULL", String.class));
    }
}
