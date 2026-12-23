package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.apple.itunes.storekit.model.Environment;
import com.apple.itunes.storekit.verification.SignedDataVerifier;
import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.store.AppleExternal;
import io.github.dj258255.iapkit.store.AppleIapStore;
import io.github.dj258255.iapkit.store.ExternalPurchaseToken;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 애플 외부 구매 보고(spec.md 16.20). Go판 external_test.go의 사례를 옮겼다. 애플은 로컬 가짜 서버다 */
class ExternalReportTest extends WebTestBase {
    @Autowired IapWeb web;
    @Autowired IapNotifications notifications;

    /** 애플 외부 구매 보고 서버 흉내 */
    class FakeApple {
        final Map<String, JsonNode> got = new LinkedHashMap<>();
        final List<String> order = new ArrayList<>();
        int fail, gets, noBearer;
        boolean reject;

        synchronized FakeHttp.Res handle(FakeHttp.Req r) throws Exception {
            if (r.auth() == null || !r.auth().startsWith("Bearer ey")) noBearer++;
            if (r.method().equals("PUT") && r.path().equals("/externalPurchase/v1/reports")) {
                if (fail > 0) {
                    fail--;
                    return new FakeHttp.Res(500, "");
                }
                if (reject) return new FakeHttp.Res(400, "{\"errorCode\":4000027,\"errorMessage\":\"An invalid value was provided\"}");
                JsonNode rep = json.readTree(r.body());
                String id = rep.get("requestIdentifier").asText();
                got.put(id, rep);
                order.add(id);
                return new FakeHttp.Res(200, "{\"requestIdentifier\":\"" + id + "\"}");
            }
            if (r.method().equals("GET") && r.path().startsWith("/externalPurchase/v1/reports/")) {
                gets++;
                return got.containsKey(r.path().substring("/externalPurchase/v1/reports/".length())) ? new FakeHttp.Res(200, "{}") : new FakeHttp.Res(404, "");
            }
            return new FakeHttp.Res(405, "");
        }

        synchronized JsonNode last() { return order.isEmpty() ? json.createObjectNode() : got.get(order.get(order.size() - 1)); }

        synchronized int count() { return order.size(); }
    }

    FakeApple apple;
    private FakeHttp server;
    private final List<String> alerts = new ArrayList<>();
    private java.util.function.Consumer<IapAlertEvent> before;

    @BeforeEach
    void external() {
        jdbc.execute("TRUNCATE iap_external_lines, iap_external_reports, iap_external_tokens CASCADE");
        apple = new FakeApple();
        server = new FakeHttp(apple::handle);
        web.appleExternal = new AppleExternal(ExternalTestKeys.p8(), "K1", "issuer", "com.example.app", server.url(), server.url());
        // 세금: 한국 부가가치세 10%(포함가의 1/11)
        web.externalTax = in -> new IapExternalTax.Tax("KOR", in.amountMilli() / 11);
        before = web.alerts;
        web.alerts = a -> alerts.add(a.message());
    }

    @AfterEach
    void off() {
        web.appleExternal = null;
        web.externalTax = null;
        web.alerts = before;
        server.close();
    }

    static String token(String id, String bundle, Instant created, Instant expires) {
        String body = "{\"externalPurchaseId\":\"" + id + "\",\"appAppleId\":1234567890,\"bundleId\":\"" + bundle + "\",\"tokenCreationDate\":" + created.toEpochMilli()
                + (expires == null ? "" : ",\"tokenExpirationDate\":" + expires.toEpochMilli() + ",\"tokenType\":\"SERVICES\"") + "}";
        return Base64.getUrlEncoder().withoutPadding().encodeToString(body.getBytes(StandardCharsets.UTF_8));
    }

    private static String token(String id) { return token(id, "com.example.app", Instant.now(), null); }

    private Resp send(long user, String tok) throws Exception { return call("POST", "/iap/web/apple/tokens", user, map("token", tok)); }

    private Resp buy(long user, String externalId) throws Exception {
        return call("POST", "/iap/web/checkout", user, map("route", "toss", "productId", ITEM, "target", "2026", "externalPurchaseId", externalId));
    }

    private String reportState(String token) { return sql("SELECT state FROM iap_external_reports WHERE external_purchase_id=?", token); }

    /** 탈퇴한 사용자의 원장 줄이 보관 정리로 옮겨진 것을 흉내 낸다. 되돌릴 줄을 준다 */
    private String takePurchase(String order) {
        return sql("WITH d AS (DELETE FROM iap_purchases WHERE id=(SELECT purchase_id FROM iap_payments WHERE order_id=?) RETURNING *) SELECT to_jsonb(d)::text FROM d", order);
    }

    @Test
    void 토큰_결제_구매와_환불_보고() throws Exception {
        long user = user(), other = user();
        assertEquals(400, send(user, token("ext_a1", "com.other.app", Instant.now(), null)).status(), "다른 앱 토큰");
        assertEquals(400, send(user, "not-base64!").status(), "깨진 토큰");
        String tok = token("ext_a1");
        Resp r = send(user, tok);
        assertEquals(200, r.status(), () -> r.body().toString());
        assertEquals("ext_a1", r.str("externalPurchaseId"));
        assertEquals("", r.str("tokenType"));
        assertEquals(200, send(user, tok).status(), "같은 토큰 다시");
        Resp taken = send(other, tok);
        assertEquals(409, taken.status());
        assertEquals("iap_external_token_taken", taken.code());
        // 남의 토큰 · 모르는 토큰으로 결제창을 열지 않는다
        assertEquals(409, buy(other, "ext_a1").status());
        assertEquals(400, buy(user, "nope").status());

        Resp c = buy(user, "ext_a1");
        assertEquals(200, c.status(), () -> c.body().toString());
        String order = c.str("orderId");
        Resp done = confirm(user, order, toss.authorize(order, 4900, "KRW"), 4900);
        assertEquals(200, done.status(), () -> done.body().toString());
        sweep();
        JsonNode rep = apple.last();
        assertEquals("ext_a1", rep.path("externalPurchaseId").asText());
        assertEquals("LINE_ITEM", rep.path("status").asText());
        assertEquals(1, rep.path("lineItems").size());
        JsonNode line = rep.path("lineItems").get(0);
        assertEquals("BUY", line.path("eventType").asText());
        assertEquals("ONE_TIME_BUY", line.path("productType").asText());
        assertEquals(ITEM, line.path("productIdentifier").asText());
        assertEquals(1, line.path("quantity").asInt());
        assertEquals(4_900_000, line.path("amountTaxInclusive").asLong());
        assertEquals(445_454, line.path("taxAmount").asLong());
        assertEquals(4_454_546, line.path("amountTaxExclusive").asLong());
        assertEquals(4_454_546, line.path("netAmountTaxExclusive").asLong());
        assertEquals("KOR", line.path("taxCountry").asText());
        assertEquals("KRW", line.path("pricingCurrency").asText());
        assertEquals("KRW", line.path("reportingCurrency").asText());
        // Go판 body의 생략 규칙과 같다
        for (String absent : List.of("exchangeRate", "referenceLineItemId", "subscriptionEvent", "subscriptionStartDate", "subscriptionEndDate",
                "subscriptionDaysOfPaidService")) {
            assertTrue(!line.has(absent), absent);
        }
        assertEquals(0, apple.noBearer, "JWT 없이 불렀다");
        sweep();
        assertEquals(1, apple.count(), "같은 줄을 두 번 보고했다");

        // 부분 환불 → REFUND 줄
        Resp partial = admin("POST", "/admin/iap/web/payments/" + payId(order) + "/cancel", map("amount", 980, "reason", "부분 환불"));
        assertEquals(200, partial.status(), () -> partial.body().toString());
        // 탈퇴한 사용자의 원장 줄이 보관 정리로 먼저 옮겨져도 취소는 BUY 줄을 찾는다(#146)
        String kept = takePurchase(order);
        sweep();
        jdbc.update("INSERT INTO iap_purchases SELECT * FROM jsonb_populate_record(NULL::iap_purchases, ?::jsonb)", kept);
        JsonNode second = apple.last();
        assertEquals(1, second.path("lineItems").size(), second::toString);
        JsonNode ref = second.path("lineItems").get(0);
        assertEquals("REFUND", ref.path("eventType").asText());
        assertEquals(line.path("lineItemId").asText(), ref.path("referenceLineItemId").asText());
        assertEquals(980_000, ref.path("amountTaxInclusive").asLong());
        assertEquals(89_091, ref.path("taxAmount").asLong());
        assertEquals(890_909, ref.path("amountTaxExclusive").asLong());
        assertEquals(4_454_546 - 890_909, ref.path("netAmountTaxExclusive").asLong());
        assertTrue(!ref.has("quantity") && !ref.has("productType"));

        Resp list = admin("GET", "/admin/iap/web/apple/reports?state=accepted", null);
        assertEquals(200, list.status());
        List<?> reports = (List<?>) list.body().get("reports");
        assertEquals(2, reports.size());
        assertEquals(java.util.Set.of("requestId", "externalPurchaseId", "status", "state", "attempts", "lastError", "createdAt", "acceptedAt", "lines"),
                ((Map<?, ?>) reports.get(0)).keySet());
    }

    @Test
    void 거래_없음_모르는_토큰_재시도_거절_다시_보내기() throws Exception {
        long user = user();
        // 거래 없이 지난 토큰: 7일 뒤 NO_LINE_ITEM
        assertEquals(200, send(user, token("ext_b1")).status());
        sweep();
        assertEquals(0, apple.count(), "기한 전에 거래 없음을 보고했다");
        jdbc.update("UPDATE iap_external_tokens SET token_created_at=now()-interval '8 days' WHERE external_purchase_id='ext_b1'");
        apple.fail = 1; // 첫 전송은 결과를 모른다
        sweep();
        assertEquals(0, apple.count());
        assertEquals("1", sql("SELECT attempts::text FROM iap_external_reports WHERE external_purchase_id='ext_b1'"));
        jdbc.update("UPDATE iap_external_reports SET next_try_at=now() WHERE external_purchase_id='ext_b1'");
        sweep();
        assertEquals("NO_LINE_ITEM", apple.last().path("status").asText());
        assertEquals("ext_b1", apple.last().path("externalPurchaseId").asText());
        assertTrue(!apple.last().has("lineItems"));
        assertEquals(1, apple.gets);

        // 애플 알림으로만 안 토큰: 하루가 지나도 앱이 보내지 않으면 UNRECOGNIZED_TOKEN
        assertEquals("", web.apple.noticed(ExternalPurchaseToken.decode(token("ext_c1"))));
        jdbc.update("UPDATE iap_external_tokens SET created_at=now()-interval '2 days' WHERE external_purchase_id='ext_c1'");
        sweep();
        assertEquals("UNRECOGNIZED_TOKEN", apple.last().path("status").asText());
        assertEquals("ext_c1", apple.last().path("externalPurchaseId").asText());
        // 앱이 늦게 보낸 토큰은 그 사용자에게 붙는다
        assertEquals(200, send(user, token("ext_c1")).status());

        // 애플이 거절한 보고는 다시 보내지 않고 경보
        assertEquals(200, send(user, token("ext_d1", "com.example.app", Instant.now().minus(Duration.ofDays(9)), null)).status());
        apple.reject = true;
        sweep();
        assertEquals("rejected", reportState("ext_d1"));
        String alert = alerts.stream().filter(a -> a.contains("rejected")).findFirst().orElse("");
        assertTrue(alert.contains("4000027"), alerts::toString);
        assertTrue(!alert.contains("ext_d1") && !alert.contains("invalid value"), "경보에 토큰 · 응답 본문: " + alert);
        assertEquals("4000027 An invalid value was provided", sql("SELECT last_error FROM iap_external_reports WHERE external_purchase_id='ext_d1'"));

        // 운영자가 풀면 토큰을 다시 판단해 새 요청 ID로 보낸다
        String rid = sql("SELECT request_id::text FROM iap_external_reports WHERE external_purchase_id='ext_d1'");
        String path = "/admin/iap/web/apple/reports/" + rid + "/requeue";
        assertEquals(404, call("POST", path, user, map()).status(), "운영자 아님");
        var cross = mvc.perform(MockMvcRequestBuilders.post(path).header("X-Admin", "1").header("Sec-Fetch-Site", "cross-site")
                .contentType("application/json").content("{}")).andReturn().getResponse();
        assertEquals(404, cross.getStatus(), "다른 사이트에서 온 요청");
        Resp again = admin("POST", path, map());
        assertEquals(200, again.status(), () -> again.body().toString());
        assertEquals("requeued", again.str("state"));
        assertEquals("iap_external_not_rejected", admin("POST", path, map()).code(), "두 번 풀기");
        apple.reject = false;
        sweep();
        assertEquals("ext_d1", apple.last().path("externalPurchaseId").asText());
        assertNotEquals(rid, apple.last().path("requestIdentifier").asText());
        assertEquals("NO_LINE_ITEM", apple.last().path("status").asText());
        // 이미 보고한 토큰으로는 결제창을 열지 않는다
        assertEquals("iap_external_token_expired", buy(user, "ext_d1").code());
        assertEquals(404, admin("POST", "/admin/iap/web/apple/reports/nope/requeue", map()).status());
    }

    @Test
    void 거절된_거래_줄_보고를_다시_만든다() throws Exception {
        long user = user();
        assertEquals(200, send(user, token("ext_r1")).status());
        String order = buy(user, "ext_r1").str("orderId");
        confirm(user, order, toss.authorize(order, 4900, "KRW"), 4900);
        apple.reject = true;
        sweep();
        String rid = sql("SELECT request_id::text FROM iap_external_reports WHERE external_purchase_id='ext_r1'");
        String line = sql("SELECT line_item_id::text FROM iap_external_lines WHERE external_purchase_id='ext_r1'");
        apple.reject = false;
        web.externalTax = in -> new IapExternalTax.Tax("KOR", 0);
        assertEquals(200, admin("POST", "/admin/iap/web/apple/reports/" + rid + "/requeue", map("rebuild", true)).status());
        sweep();
        JsonNode item = apple.last().path("lineItems").get(0);
        assertEquals(0, item.path("taxAmount").asLong());
        assertTrue(item.has("taxAmount"));
        assertNotEquals(line, item.path("lineItemId").asText());
    }

    // 애플이 받은 뒤 결과를 적지 못하고 꺼져도, 다음 바퀴는 조회로 받은 것을 알고 거절로 닫지 않는다
    @Test
    void 받았지만_적지_못한_보고() throws Exception {
        long user = user();
        assertEquals(200, send(user, token("ext_f1", "com.example.app", Instant.now().minus(Duration.ofDays(9)), null)).status());
        sweep();
        String rid = sql("SELECT request_id::text FROM iap_external_reports WHERE external_purchase_id='ext_f1'");
        jdbc.update("UPDATE iap_external_reports SET state='pending', accepted_at=NULL, next_try_at=now() WHERE request_id=?::uuid", rid);
        apple.reject = true; // 같은 요청 ID를 다시 보내면 중복 400이 온다
        sweep();
        assertEquals("accepted", reportState("ext_f1"));
        assertEquals(1, apple.count());
    }

    // 세금 함수가 결제 통화를 보고할 수 없게 주면 줄을 만들지 않는다
    @Test
    void 보고_통화와_환율() {
        assertThrows(IllegalArgumentException.class, () -> IapAppleReports.amounts("KRW", 4_900_000, new IapExternalTax.Tax("KOR", 1, "USD", 0.0007, "")));
        assertThrows(IllegalArgumentException.class, () -> IapAppleReports.amounts("ISK", 1_000_000, new IapExternalTax.Tax("ISL", 0)));
        var a = IapAppleReports.amounts("ISK", 1_000_000, new IapExternalTax.Tax("isl", 193_548, "EUR", 0.0066, ""));
        assertEquals(new IapAppleReports.Amounts(6600, 1277, 0.0066, "ISL", "ISK", "EUR"), a);
        assertThrows(IllegalArgumentException.class, () -> IapAppleReports.amounts("EUR", 1000, new IapExternalTax.Tax("DE", 1)));
    }

    // 알림으로 먼저 안 토큰을 앱이 가져가면 앱 토큰이다. 거래가 없으면 UNRECOGNIZED가 아니라 NO_LINE_ITEM으로 보고한다
    @Test
    void 알림으로_알고_앱이_가져간_토큰() throws Exception {
        long user = user();
        web.apple.noticed(ExternalPurchaseToken.decode(token("ext_e1")));
        assertEquals(200, send(user, token("ext_e1")).status());
        jdbc.update("UPDATE iap_external_tokens SET created_at=now()-interval '9 days', token_created_at=now()-interval '9 days' WHERE external_purchase_id='ext_e1'");
        sweep();
        assertEquals("NO_LINE_ITEM", apple.last().path("status").asText());
        assertEquals("ext_e1", apple.last().path("externalPurchaseId").asText());
        assertEquals(1, apple.count());
    }

    // 알림만 적고 토큰을 못 적은 채 끊겨도, 스토어가 다시 보낸 알림과 이력 메우기가 토큰을 적는다
    @Test
    void 끊긴_토큰_알림을_다시_받으면_토큰을_적는다() throws Exception {
        java.util.function.Function<String, io.github.dj258255.iapkit.store.Notice> notice = id -> {
            try {
                return new io.github.dj258255.iapkit.store.Notice("apple", "n-" + id, "EXTERNAL_PURCHASE_TOKEN/UNREPORTED", io.github.dj258255.iapkit.store.Env.PRODUCTION,
                        Instant.now(), false, null, "", "", false, ExternalPurchaseToken.decode(token(id)));
            } catch (Exception e) {
                throw new IllegalStateException(e);
            }
        };
        var again = notice.apply("ext_n1");
        var missed = notice.apply("ext_n2");
        var known = notice.apply("ext_n3");
        notifications.record(again, "{}"); // 앞선 요청이 알림 줄만 남기고 끊겼다
        notifications.record(known, "{}");
        var store = new io.github.dj258255.iapkit.store.FakeIapStore("apple", "com.example.app") {
            @Override public io.github.dj258255.iapkit.store.Notice parseNotice(byte[] body) { return again; }
        };
        store.history.addAll(List.of(missed, known));
        assertEquals(200, notifications.receive(store, new byte[] {'{', '}'}));
        var before = service.stores.put("apple", store);
        try {
            worker.catchUp.reset();
            worker.catchUp.run(() -> false);
        } finally {
            if (before == null) service.stores.remove("apple");
            else service.stores.put("apple", before);
        }
        assertEquals("ext_n1,ext_n2,ext_n3", sql("SELECT string_agg(external_purchase_id, ',' ORDER BY external_purchase_id) FROM iap_external_tokens"));
        assertEquals("3", sql("SELECT count(*)::text FROM iap_notifications WHERE result='processed'"));
    }

    // 가격이 없어 계속 실패하는 줄이 한 묶음보다 많아도 뒤의 줄은 보고한다
    @Test
    void 실패하는_줄이_뒤의_줄을_막지_않는다() throws Exception {
        long user = user();
        send(user, token("ext_f1"));
        String order = buy(user, "ext_f1").str("orderId");
        assertEquals(200, confirm(user, order, toss.authorize(order, 4900, "KRW"), 4900).status());
        jdbc.update("UPDATE iap_payments SET subscription_id='sub_f'");
        jdbc.update("""
                INSERT INTO iap_purchases SELECT (jsonb_populate_record(NULL::iap_purchases, to_jsonb(p) || jsonb_build_object('id', -i, 'transaction_id', 'f'||i,
                'original_id', 'sub_f', 'price_milli', NULL, 'target', 'f'||i))).* FROM iap_purchases p, generate_series(1, 120) i""");
        sweep();
        assertEquals("1", sql("SELECT count(*)::text FROM iap_external_lines"));
        assertEquals("LINE_ITEM", apple.last().path("status").asText());
    }

    // 지어낸 토큰을 쏟아붓지 못하게 결제 없는 보고 전 토큰 수를 묶는다
    @Test
    void 보고_전_토큰_상한과_앞날짜() throws Exception {
        long user = user();
        for (int i = 0; i < IapAppleReports.IDLE_MAX; i++) assertEquals(200, send(user, token("ext_cap" + i)).status(), "번째 " + i);
        Resp over = send(user, token("ext_cap_over"));
        assertEquals(429, over.status());
        assertEquals("iap_external_too_many", over.code());
        assertEquals(200, send(user, token("ext_cap0")).status(), "이미 가진 토큰은 다시 보내도 된다");
        assertEquals(400, send(user, token("ext_future", "com.example.app", Instant.now().plus(Duration.ofHours(48)), null)).status(), "앞날짜 토큰");
    }

    @Test
    void 글자_중간에서_자르지_않는다() {
        assertEquals("가", IapAppleReports.trim("가나다", 4));
        assertEquals("abc", IapAppleReports.trim("abc", 5));
    }

    // 구독 시작 줄을 만든 원장 줄이 보관 정리로 옮겨진 뒤에 온 갱신도 시작 줄을 가리킨다(#146)
    @Test
    void 보관_정리_뒤의_갱신() throws Exception {
        jdbc.update("INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('stripe','web.plus','subscription','plus',NULL)");
        jdbc.update("INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('stripe','web.plus','','month')");
        jdbc.update("INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('stripe','web.plus','USD',999)");
        web.externalTax = in -> new IapExternalTax.Tax("USA", 0);
        long user = user();
        assertEquals(200, send(user, token("ext_s1")).status());
        Resp c = call("POST", "/iap/web/checkout", user, map("route", "stripe", "productId", "web.plus", "externalPurchaseId", "ext_s1"));
        assertEquals(200, c.status(), () -> c.body().toString());
        String order = c.str("orderId");
        String[] paid = stripe.paySubscription(order);
        assertEquals(200, call("POST", "/iap/web/confirm", user, map("route", "stripe", "orderId", order, "providerKey", paid[0])).status());
        sweep();
        JsonNode start = apple.last().path("lineItems").get(0);
        assertEquals("SUBSCRIPTION_START", start.path("subscriptionEvent").asText());
        assertEquals("SUBSCRIPTION", start.path("productType").asText());
        assertEquals(0, start.path("subscriptionDaysOfPaidService").asInt(-1));
        takePurchase(order); // 되돌리지 않는다
        stripe.renew(paid[1], true);
        web.billing.sync("stripe", paid[1]);
        sweep();
        assertEquals(2, apple.count());
        JsonNode renew = apple.last().path("lineItems").get(0);
        assertEquals("RENEWAL", renew.path("subscriptionEvent").asText());
        assertEquals(start.path("lineItemId").asText(), renew.path("referenceLineItemId").asText());
        assertTrue(renew.path("subscriptionDaysOfPaidService").asInt() > 0);
    }

    @Test
    void 애플_알림의_토큰을_주인_없이_넣고_알림을_닫는다() throws Exception {
        SignedDataVerifier verifier = new SignedDataVerifier(ExternalTestKeys.roots(), "com.example.app", null, Environment.LOCAL_TESTING, false) {
            @Override protected void validateEnvironment(Environment e) {} // 서명 확인만 건너뛴다. 토큰 읽기는 라이브러리 그대로
        };
        AppleIapStore store = new AppleIapStore("com.example.app", new AppleIapStore.Side(null, verifier), null);
        String payload = "{\"notificationType\":\"EXTERNAL_PURCHASE_TOKEN\",\"subtype\":\"UNREPORTED\",\"notificationUUID\":\"u-ext\","
                + "\"externalPurchaseToken\":{\"externalPurchaseId\":\"SANDBOX_77\",\"tokenCreationDate\":1798700000000,\"appAppleId\":1,\"bundleId\":\"com.example.app\"}}";
        String signed = "eyJhbGciOiJFUzI1NiJ9." + Base64.getUrlEncoder().withoutPadding().encodeToString(payload.getBytes(StandardCharsets.UTF_8)) + ".sig";
        assertEquals(200, notifications.receive(store, json.writeValueAsBytes(Map.of("signedPayload", signed))));
        assertEquals("sandbox:notification", sql("SELECT env||':'||source FROM iap_external_tokens WHERE external_purchase_id='SANDBOX_77' AND user_id IS NULL"));
        assertEquals("processed", sql("SELECT result FROM iap_notifications WHERE notification_id='u-ext'"));
    }

    @Test
    void 끄면_경로가_없고_토큰_결제창은_404() throws Exception {
        web.appleExternal = null;
        long user = user();
        assertEquals(404, send(user, token("ext_off")).status());
        assertEquals(404, admin("GET", "/admin/iap/web/apple/reports", null).status());
        assertEquals(404, admin("GET", "/admin/iap/web/google/reports", null).status());
        Resp r = buy(user, "ext_off");
        assertEquals(404, r.status());
        assertEquals("iap_external_off", r.code());
        assertEquals(0, count("iap_payments"));
    }
}
