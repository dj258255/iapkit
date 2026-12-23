package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import com.google.api.client.http.javanet.NetHttpTransport;
import com.google.api.client.json.gson.GsonFactory;
import com.google.api.services.androidpublisher.AndroidPublisher;
import io.github.dj258255.iapkit.store.GoogleExternal;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 구글 외부 거래 보고(spec.md 16.21). Go판 google_external_test.go의 사례를 옮겼다. 구글은 로컬 가짜 서버다 */
class GoogleExternalReportTest extends WebTestBase {
    private static final String PREFIX = "/androidpublisher/v3/applications/com.example.app/externalTransactions";

    @Autowired IapWeb web;

    /** Play Developer API externaltransactions 흉내 */
    class FakePlay {
        final Map<String, ObjectNode> txns = new LinkedHashMap<>();
        final Map<String, List<JsonNode>> refunds = new LinkedHashMap<>();
        final List<String> order = new ArrayList<>();
        int fail, gets, creates;
        boolean reject;

        private FakeHttp.Res error(int code, String message) {
            return new FakeHttp.Res(code, "{\"error\":{\"code\":" + code + ",\"message\":\"" + message + "\",\"errors\":[{\"reason\":\"badRequest\",\"message\":\""
                    + message + "\"}]}}");
        }

        synchronized FakeHttp.Res handle(FakeHttp.Req r) throws Exception {
            String path = r.path();
            if (r.method().equals("POST") && (fail > 0 || reject)) {
                if (fail > 0) {
                    fail--;
                    return error(500, "backend");
                }
                return error(400, "region not supported");
            }
            if (r.method().equals("POST") && path.equals(PREFIX)) {
                String id = r.query().replace("externalTransactionId=", "");
                creates++;
                if (txns.containsKey(id)) return error(409, "already exists");
                ObjectNode t = (ObjectNode) json.readTree(r.body());
                t.put("externalTransactionId", id);
                t.set("currentPreTaxAmount", t.get("originalPreTaxAmount").deepCopy());
                t.put("transactionState", "TRANSACTION_REPORTED");
                txns.put(id, t);
                order.add(id);
                return new FakeHttp.Res(200, t.toString());
            }
            if (r.method().equals("GET") && path.startsWith(PREFIX + "/")) {
                gets++;
                ObjectNode t = txns.get(path.substring(PREFIX.length() + 1));
                return t == null ? error(404, "not found") : new FakeHttp.Res(200, t.toString());
            }
            if (r.method().equals("POST") && path.endsWith(":refund")) {
                String id = path.substring(PREFIX.length() + 1, path.length() - ":refund".length());
                ObjectNode t = txns.get(id);
                if (t == null) return error(404, "not found");
                JsonNode req = json.readTree(r.body());
                ObjectNode cur = (ObjectNode) t.get("currentPreTaxAmount");
                long left = Long.parseLong(cur.get("priceMicros").asText());
                JsonNode partial = req.get("partialRefund");
                if (partial != null) {
                    for (JsonNode done : refunds.getOrDefault(id, List.of())) {
                        if (done.path("partialRefund").path("refundId").equals(partial.get("refundId"))) return error(400, "duplicate refund id");
                    }
                    long amount = Long.parseLong(partial.path("refundPreTaxAmount").path("priceMicros").asText());
                    if (amount >= left) return error(400, "partial refund must be less than the remaining amount");
                    left -= amount;
                } else {
                    left = 0;
                    t.put("transactionState", "TRANSACTION_CANCELED");
                }
                cur.put("priceMicros", Long.toString(left));
                refunds.computeIfAbsent(id, k -> new ArrayList<>()).add(req);
                return new FakeHttp.Res(200, t.toString());
            }
            return error(404, "no route");
        }
    }

    private FakePlay play;
    private FakeHttp server;
    private GoogleExternal client;
    private final List<String> alerts = new ArrayList<>();
    private java.util.function.Consumer<IapAlertEvent> before;

    /** 한국 부가가치세 10%(포함가의 1/11). 구글은 두 글자 나라 */
    private static final IapExternalTax TAX = in -> {
        assertEquals("google", in.store());
        return new IapExternalTax.Tax("kr", in.amountMilli() / 11);
    };

    @BeforeEach
    void external() {
        jdbc.execute("TRUNCATE iap_google_external_refunds, iap_google_external_txns");
        play = new FakePlay();
        server = new FakeHttp(play::handle);
        client = new GoogleExternal(new AndroidPublisher.Builder(new NetHttpTransport(), GsonFactory.getDefaultInstance(), r -> {})
                .setRootUrl(server.url() + "/").setApplicationName("iapkit-test").build(), "com.example.app");
        web.googleExternal = client;
        web.externalTax = TAX;
        before = web.alerts;
        web.alerts = a -> alerts.add(a.message());
    }

    @AfterEach
    void off() {
        web.googleExternal = null;
        web.externalTax = null;
        web.alerts = before;
        server.close();
    }

    private Resp buy(long user, int year, String token) throws Exception {
        return call("POST", "/iap/web/checkout", user, map("route", "toss", "productId", ITEM, "target", Integer.toString(year), "googleExternalToken", token));
    }

    /** 결제를 마치고 원장 줄 번호를 준다 */
    private long pay(long user, int year, String token) throws Exception {
        Resp r = buy(user, year, token);
        assertEquals(200, r.status(), () -> r.body().toString());
        String order = r.str("orderId");
        Resp c = confirm(user, order, toss.authorize(order, 4900, "KRW"), 4900);
        assertEquals(200, c.status(), () -> c.body().toString());
        return Long.parseLong(sql("SELECT purchase_id::text FROM iap_payments WHERE order_id=?", order));
    }

    private String txnOf(long purchase) {
        String id = sql("SELECT external_transaction_id FROM iap_google_external_txns WHERE purchase_id=?", purchase);
        assertTrue(GoogleExternal.validId(id) && id.startsWith("iapkit-t"), id);
        return id;
    }

    private String txnState(String id) { return sql("SELECT state FROM iap_google_external_txns WHERE external_transaction_id=?", id); }

    private static String micros(JsonNode t, String key) { return t.path(key).path("priceMicros").asText() + " " + t.path(key).path("currency").asText(); }

    @Test
    void 한_번_구매와_환불() throws Exception {
        long user = user();
        web.googleExternal = null;
        assertEquals(404, buy(user, 2026, "gx").status(), "꺼짐");
        web.googleExternal = client;
        Resp both = call("POST", "/iap/web/checkout", user, map("route", "toss", "productId", ITEM, "target", "2026", "googleExternalToken", "gx",
                "externalPurchaseId", "ext"));
        assertEquals(400, both.status(), "두 스토어 토큰");
        long purchase = pay(user, 2026, "gtok-1");
        play.fail = 1; // 첫 보고는 결과를 모른다
        sweep();
        String id = txnOf(purchase);
        assertTrue(!play.txns.containsKey(id));
        // 같은 DB를 Go판이 읽는다: body 칸 이름이 Go 구조체의 이름과 같다
        JsonNode body = json.readTree(sql("SELECT body::text FROM iap_google_external_txns WHERE external_transaction_id=?", id));
        java.util.Set<String> keys = new java.util.HashSet<>();
        body.fieldNames().forEachRemaining(keys::add);
        assertEquals(java.util.Set.of("ID", "PreTaxMicros", "TaxMicros", "Currency", "At", "RegionCode", "AdministrativeArea", "Token", "Recurring", "InitialID"), keys);
        jdbc.update("UPDATE iap_google_external_txns SET next_try_at=now()");
        sweep();
        JsonNode t = play.txns.get(id);
        assertEquals("4454546000 KRW", micros(t, "originalPreTaxAmount"));
        assertEquals("445454000 KRW", micros(t, "originalTaxAmount"));
        assertEquals("gtok-1", t.path("oneTimeTransaction").path("externalTransactionToken").asText());
        assertEquals("KR", t.path("userTaxAddress").path("regionCode").asText());
        assertTrue(!t.has("recurringTransaction"));
        assertTrue(!t.path("userTaxAddress").has("administrativeArea"));
        assertEquals(1, play.gets, "재시도는 조회부터");
        assertEquals(1, play.creates);
        sweep();
        assertEquals(1, play.creates, "같은 거래를 두 번 보냈다");

        // 부분 환불 → 남은 것 전부(전액 환불로)
        String order = sql("SELECT order_id FROM iap_payments WHERE purchase_id=?", purchase);
        String path = "/admin/iap/web/payments/" + payId(order) + "/cancel";
        assertEquals(200, admin("POST", path, map("amount", 980, "reason", "부분 환불")).status());
        // 탈퇴한 사용자의 원장 줄이 보관 정리로 먼저 옮겨져도 취소는 거래를 찾는다
        String kept = sql("WITH d AS (DELETE FROM iap_purchases WHERE id=? RETURNING *) SELECT to_jsonb(d)::text FROM d", purchase);
        sweep();
        // 나머지 취소는 원장 줄을 회수하므로 되돌려 둔다
        jdbc.update("INSERT INTO iap_purchases SELECT * FROM jsonb_populate_record(NULL::iap_purchases, ?::jsonb)", kept);
        assertEquals(1, play.refunds.get(id).size());
        assertEquals("890909200", play.refunds.get(id).get(0).path("partialRefund").path("refundPreTaxAmount").path("priceMicros").asText());
        assertEquals(200, admin("POST", path, map("reason", "나머지")).status());
        sweep();
        assertEquals(2, play.refunds.get(id).size());
        assertTrue(play.refunds.get(id).get(1).has("fullRefund"));
        assertEquals("TRANSACTION_CANCELED", play.txns.get(id).path("transactionState").asText());
        assertEquals("reported,reported", sql("SELECT string_agg(state, ',' ORDER BY created_at) FROM iap_google_external_refunds"));
    }

    @Test
    void 환불이_닿았는지_남은_금액으로_본다() throws Exception {
        long purchase = pay(user(), 2026, "gtok-r");
        sweep();
        String order = sql("SELECT order_id FROM iap_payments WHERE purchase_id=?", purchase);
        admin("POST", "/admin/iap/web/payments/" + payId(order) + "/cancel", map("amount", 980, "reason", "부분 환불"));
        sweep();
        String id = txnOf(purchase);
        jdbc.update("UPDATE iap_google_external_refunds SET state='pending', reported_at=NULL, next_try_at=now()");
        sweep();
        assertEquals(1, play.refunds.get(id).size(), "닿은 환불은 다시 보내지 않는다");
        assertEquals("reported", sql("SELECT state FROM iap_google_external_refunds"));
    }

    // 구글이 받은 뒤 결과를 적지 못하고 꺼져도 다시 만들지 않는다. 받지 않으면 거절로 두고 운영자가 다시 보낸다
    @Test
    void 재시도와_거절() throws Exception {
        long user = user();
        long p1 = pay(user, 2026, "gtok-a");
        sweep();
        String id = txnOf(p1);
        jdbc.update("UPDATE iap_google_external_txns SET state='pending', reported_at=NULL, next_try_at=now() WHERE external_transaction_id=?", id);
        sweep();
        assertEquals("reported", txnState(id));
        assertEquals(1, play.creates);

        play.reject = true;
        long p2 = pay(user, 2027, "gtok-b");
        sweep();
        String id2 = txnOf(p2);
        assertEquals("rejected", txnState(id2));
        String alert = alerts.stream().filter(a -> a.contains("rejected")).findFirst().orElse("");
        assertTrue(alert.contains(id2) && !alert.contains("region not supported") && !alert.contains("gtok-b"), alerts::toString);
        Resp list = admin("GET", "/admin/iap/web/google/reports?state=rejected", null);
        assertEquals(200, list.status());
        List<?> reports = (List<?>) list.body().get("reports");
        assertEquals(1, reports.size());
        assertEquals(java.util.Set.of("kind", "id", "externalTransactionId", "state", "attempts", "lastError", "createdAt", "reportedAt"),
                ((Map<?, ?>) reports.get(0)).keySet());
        assertEquals("400 badRequest region not supported", ((Map<?, ?>) reports.get(0)).get("lastError"));
        play.reject = false;
        String path = "/admin/iap/web/google/reports/" + id2 + "/requeue";
        var cross = mvc.perform(MockMvcRequestBuilders.post(path).header("X-Admin", "1").header("Sec-Fetch-Site", "cross-site")
                .contentType("application/json").content("{}")).andReturn().getResponse();
        assertEquals(404, cross.getStatus(), "다른 사이트에서 온 요청");
        assertEquals(404, call("POST", path, user, map()).status(), "운영자 아님");
        Resp rebuilt = admin("POST", path, map("rebuild", true));
        assertEquals(200, rebuilt.status(), () -> rebuilt.body().toString());
        assertEquals(true, rebuilt.body().get("rebuilt"));
        assertEquals(409, admin("POST", "/admin/iap/web/google/reports/" + id + "/requeue", map()).status(), "보고된 것을 다시");
        sweep();
        String id3 = txnOf(p2); // 다시 만들면 새 ID
        assertNotEquals(id2, id3);
        assertEquals("gtok-b", play.txns.get(id3).path("oneTimeTransaction").path("externalTransactionToken").asText());
    }

    @Test
    void 결과_모름이_다섯_번이면_경보() throws Exception {
        long purchase = pay(user(), 2026, "gtok-u");
        play.fail = 100;
        for (int i = 0; i < IapGoogleReports.ALERT_TRY; i++) {
            sweep();
            jdbc.update("UPDATE iap_google_external_txns SET next_try_at=now()");
        }
        assertEquals("pending", txnState(txnOf(purchase)));
        assertEquals(1, alerts.stream().filter(a -> a.contains("still unknown")).count(), alerts::toString);
    }

    // 구독: 첫 거래는 토큰, 갱신은 첫 거래 ID를 가리킨다
    @Test
    void 구독() throws Exception {
        jdbc.update("INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('stripe','web.plus','subscription','plus',NULL)");
        jdbc.update("INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('stripe','web.plus','','month')");
        jdbc.update("INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('stripe','web.plus','USD',999)");
        web.externalTax = in -> new IapExternalTax.Tax("US", 0);
        long user = user();
        Resp c = call("POST", "/iap/web/checkout", user, map("route", "stripe", "productId", "web.plus", "googleExternalToken", "gsub-1"));
        assertEquals(200, c.status(), () -> c.body().toString());
        String order = c.str("orderId");
        String[] paid = stripe.paySubscription(order);
        assertEquals(200, call("POST", "/iap/web/confirm", user, map("route", "stripe", "orderId", order, "providerKey", paid[0])).status());
        stripe.renew(paid[1], true);
        web.billing.sync("stripe", paid[1]);
        sweep();
        sweep(); // 갱신은 첫 거래가 보고된 뒤에 나간다
        assertEquals(2, play.order.size(), play.order::toString);
        JsonNode first = play.txns.get(play.order.get(0)), renew = play.txns.get(play.order.get(1));
        assertEquals("gsub-1", first.path("recurringTransaction").path("externalTransactionToken").asText());
        assertEquals("RECURRING", first.path("recurringTransaction").path("externalSubscription").path("subscriptionType").asText());
        assertEquals(play.order.get(0), renew.path("recurringTransaction").path("initialExternalTransactionId").asText());
        assertTrue(!renew.path("recurringTransaction").has("externalTransactionToken"));
        assertEquals("9990000 USD", micros(first, "originalPreTaxAmount"));
        // 갱신 거래가 가리키는 거래는 다시 만들 수 없다
        jdbc.update("UPDATE iap_google_external_txns SET state='rejected' WHERE external_transaction_id=?", play.order.get(0));
        assertEquals("iap_external_line_referenced", admin("POST", "/admin/iap/web/google/reports/" + play.order.get(0) + "/requeue", map("rebuild", true)).code());
    }

    @Test
    void 금액() {
        for (IapExternalTax.Tax bad : List.of(new IapExternalTax.Tax("KOR", 0), new IapExternalTax.Tax("KR", -1), new IapExternalTax.Tax("KR", 0, "USD", 0, ""),
                new IapExternalTax.Tax("KR", 0, "", 1, ""), new IapExternalTax.Tax("IN", 0))) {
            assertThrows(IllegalArgumentException.class, () -> IapGoogleReports.amounts("KRW", 1000, bad), bad::toString);
        }
        assertEquals(new IapGoogleReports.Amounts(100_000_000, 18_000_000, "IN", "KERALA"),
                IapGoogleReports.amounts("INR", 118_000, new IapExternalTax.Tax("in", 18_000, "", 0, "kerala")));
    }

    // 가격이 없어 계속 실패하는 줄이 한 묶음보다 많아도 뒤의 줄은 보고한다
    @Test
    void 실패하는_줄이_뒤의_줄을_막지_않는다() throws Exception {
        long user = user();
        String order = buy(user, 2026, "gtok-f").str("orderId");
        assertEquals(200, confirm(user, order, toss.authorize(order, 4900, "KRW"), 4900).status());
        jdbc.update("UPDATE iap_payments SET subscription_id='sub_f'");
        jdbc.update("""
                INSERT INTO iap_purchases SELECT (jsonb_populate_record(NULL::iap_purchases, to_jsonb(p) || jsonb_build_object('id', -i, 'transaction_id', 'f'||i,
                'original_id', 'sub_f', 'price_milli', NULL, 'target', 'f'||i))).* FROM iap_purchases p, generate_series(1, 120) i""");
        sweep();
        assertEquals(1, play.creates);
    }
}
