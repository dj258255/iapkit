package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertInstanceOf;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.sun.net.httpserver.HttpServer;
import io.github.dj258255.iapkit.store.Env;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.Base64;
import java.util.List;
import java.util.Map;
import java.util.function.Function;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;

/** 토스 어댑터. 실제 토스를 부르지 않고 로컬 가짜 서버에 보낸다(Go판 iap/toss_test.go · billing_test.go의 사례) */
class TossPaymentProviderTest {
    record Req(String method, String path, String auth, String idempotency, String body) {}

    record Res(int status, String body) {}

    private final List<Req> seen = new ArrayList<>();
    private HttpServer server;

    private String serve(Function<Req, Res> reply) throws IOException {
        server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/", x -> {
            Req r = new Req(x.getRequestMethod(), x.getRequestURI().getRawPath(), x.getRequestHeaders().getFirst("Authorization"),
                    x.getRequestHeaders().getFirst("Idempotency-Key"), new String(x.getRequestBody().readAllBytes(), StandardCharsets.UTF_8));
            synchronized (seen) { seen.add(r); }
            Res res = reply.apply(r);
            byte[] out = res.body().getBytes(StandardCharsets.UTF_8);
            x.sendResponseHeaders(res.status(), out.length == 0 ? -1 : out.length);
            if (out.length > 0) x.getResponseBody().write(out);
            x.close();
        });
        server.start();
        return "http://127.0.0.1:" + server.getAddress().getPort();
    }

    @AfterEach
    void stop() {
        if (server != null) server.stop(0);
    }

    private static TossPaymentProvider toss(String url) { return new TossPaymentProvider("test_sk_x", List.of(), url, Clock.systemUTC()); }

    private static final String DONE = """
            {"paymentKey":"pk_1","orderId":"ord_123456","currency":"KRW","method":"카드","totalAmount":4900,"balanceAmount":3900,
             "status":"PARTIAL_CANCELED","approvedAt":"2026-12-18T10:00:05+09:00","secret":null,"country":"KR","card":{"number":"12345678****000*"},
             "cancels":[{"cancelAmount":1000,"cancelReason":"부분 환불","canceledAt":"2026-12-18T11:00:00+09:00","transactionKey":"tk_1","cancelStatus":"DONE"},
                        {"cancelAmount":500,"transactionKey":"tk_2","cancelStatus":"IN_PROGRESS"}]}""";

    @Test
    void 승인_요청과_응답() throws Exception {
        TossPaymentProvider t = new TossPaymentProvider("\ufefftest_sk_abc ", List.of(), serve(r -> new Res(200, DONE)), Clock.systemUTC());
        Payment p = t.confirm(new ConfirmRequest("pk_1", "ord_123456", 4900, "KRW", "confirm:ord_123456", null));
        Req r = seen.get(0);
        assertEquals("POST /v1/payments/confirm", r.method() + " " + r.path());
        assertEquals("Basic " + Base64.getEncoder().encodeToString("test_sk_abc:".getBytes()), r.auth());
        assertEquals("confirm:ord_123456", r.idempotency());
        assertEquals("{\"paymentKey\":\"pk_1\",\"orderId\":\"ord_123456\",\"amount\":4900}", r.body());
        assertEquals(PayState.PARTIAL_CANCELED, p.state);
        assertEquals(4900, p.amount);
        assertEquals(3900, p.balance);
        assertEquals(1000, p.canceled(), "끝나지 않은 취소는 세지 않는다");
        assertEquals("tk_1", p.cancels.get(0).key());
        assertEquals("KR", p.country);
        assertEquals("카드", p.method);
        assertNotNull(p.approvedAt);
        assertEquals(null, p.env);
        assertFalse(new String(p.raw, StandardCharsets.UTF_8).contains("12345678"));
        assertEquals(Env.SANDBOX, t.env());
        assertEquals(Env.PRODUCTION, new TossPaymentProvider("live_sk_x", List.of()).env());
    }

    @Test
    void 오류_코드를_가른다() throws Exception {
        record Case(int status, String body, Class<? extends RuntimeException> type) {}
        List<Case> cases = List.of(
                new Case(409, "{\"code\":\"IDEMPOTENT_REQUEST_PROCESSING\"}", PaymentUnknownException.class),
                new Case(400, "{\"code\":\"ALREADY_PROCESSED_PAYMENT\"}", PaymentUnknownException.class),
                new Case(400, "{\"code\":\"PROVIDER_ERROR\"}", PaymentUnknownException.class),
                new Case(500, "{\"code\":\"FAILED_INTERNAL_SYSTEM_PROCESSING\"}", PaymentUnknownException.class),
                new Case(502, "<html>bad gateway</html>", PaymentUnknownException.class),
                new Case(429, "{\"code\":\"TOO_MANY_REQUESTS\"}", PaymentUnknownException.class),
                new Case(401, "{\"code\":\"UNAUTHORIZED_KEY\"}", PaymentUnknownException.class),
                new Case(403, "{\"code\":\"REJECT_CARD_PAYMENT\",\"message\":\"secret detail pk_hidden\"}", PaymentException.class),
                new Case(404, "{\"code\":\"NOT_FOUND_PAYMENT\"}", PaymentNotFoundException.class));
        Res[] next = {null};
        String url = serve(r -> next[0]);
        for (Case c : cases) {
            next[0] = new Res(c.status(), c.body());
            RuntimeException e = assertThrows(RuntimeException.class, () -> toss(url).confirm(new ConfirmRequest("pk_hidden", "ord_123456", 1, "KRW", "i", null)));
            assertInstanceOf(c.type(), e, c.body());
            assertFalse(e.getMessage().contains("pk_hidden"), e.getMessage());
            if (e instanceof PaymentException pe) assertTrue(pe.isFinal() && !pe.permanent());
        }
        next[0] = new Res(200, "{\"paymentKey\":\"x\",\"status\":\"WHAT\",\"totalAmount\":1}");
        assertThrows(IllegalStateException.class, () -> toss(url).get("x"), "모르는 상태는 지급하지 않는다");
        next[0] = new Res(200, "not json");
        assertThrows(PaymentUnknownException.class, () -> toss(url).get("x"));
    }

    @Test
    void 연결이_끊기면_결과_모름이고_오류에_키가_없다() {
        TossPaymentProvider t = toss("http://127.0.0.1:1");
        for (Runnable call : new Runnable[] {
                () -> t.chargeBillingKey(new BillingChargeRequest("bk_SECRET_VALUE", "ck_aaaaaaaaaaaaaaaaaaaaaa", "b_1", "x", 1000, "KRW", "renew:a:1:1")),
                () -> t.deleteBillingKey("bk_SECRET_VALUE", "ck_aaaaaaaaaaaaaaaaaaaaaa"),
                () -> t.get("bk_SECRET_VALUE")}) {
            PaymentUnknownException e = assertThrows(PaymentUnknownException.class, call::run);
            assertFalse(e.getMessage().contains("SECRET_VALUE"), e.getMessage());
            assertEquals(null, e.getCause());
        }
    }

    @Test
    void 취소() throws Exception {
        TossPaymentProvider t = toss(serve(r -> new Res(200, DONE)));
        t.cancel(new CancelRequest("pk/1", 1000, "KRW", "부분 환불", "cancel:1:0:1000", null));
        t.cancel(new CancelRequest("pk_1", 0, "KRW", "전액", "cancel:1:auto", null));
        assertThrows(IllegalArgumentException.class, () -> t.cancel(new CancelRequest("pk_1", -1, "KRW", "x", "i", null)));
        assertEquals(2, seen.size());
        assertEquals("/v1/payments/pk%2F1/cancel", seen.get(0).path());
        assertEquals("{\"cancelReason\":\"부분 환불\",\"cancelAmount\":1000}", seen.get(0).body());
        assertEquals("{\"cancelReason\":\"전액\"}", seen.get(1).body());
    }

    @Test
    void 가상_계좌의_기한은_한국_시간이고_비밀_값은_저장하지_않는다() throws Exception {
        TossPaymentProvider t = toss(serve(r -> new Res(200, """
                {"paymentKey":"pk_va","orderId":"ord_va0001","status":"WAITING_FOR_DEPOSIT","method":"가상계좌","totalAmount":4900,"balanceAmount":4900,
                 "currency":"KRW","secret":"ps_secret","virtualAccount":{"accountNumber":"X-ACCOUNT","dueDate":"2026-12-20T23:59:59"}}""")));
        Payment p = t.get("pk_va");
        String raw = new String(p.raw, StandardCharsets.UTF_8);
        assertFalse(raw.contains("ps_secret") || raw.contains("X-ACCOUNT"), raw);
        assertTrue(raw.contains("dueDate"));
        assertEquals("ps_secret", p.depositSecret);
        assertEquals(Instant.parse("2026-12-20T14:59:59Z"), p.depositDue);
    }

    private static String sign(byte[] body, String at, String key) throws Exception {
        Mac m = Mac.getInstance("HmacSHA256");
        m.init(new SecretKeySpec(key.getBytes(), "HmacSHA256"));
        m.update(body);
        m.update((":" + at).getBytes());
        return "v1:" + Base64.getEncoder().encodeToString(m.doFinal());
    }

    private static HttpHeaders headers(String at, String sig) {
        HttpHeaders h = new HttpHeaders();
        h.set("Tosspayments-Webhook-Transmission-Time", at);
        h.set("Tosspayments-Webhook-Signature", sig);
        return h;
    }

    @Test
    void 웹훅_서명과_해석() throws Exception {
        Clock now = Clock.fixed(OffsetDateTime.parse("2026-12-18T12:00:00+09:00").toInstant(), ZoneOffset.UTC);
        TossPaymentProvider t = new TossPaymentProvider("k", List.of("old", "security-key"), null, now);
        byte[] body = "{\"eventType\":\"PAYMENT_STATUS_CHANGED\",\"data\":{\"paymentKey\":\"pk_1\",\"orderId\":\"ord_123456\"}}".getBytes();
        String at = "2026-12-18T12:00:30+09:00";
        HttpHeaders h = headers(at, "v1:AAAA," + sign(body, at, "security-key"));
        PaymentHint hint = t.parseWebhook(h, body);
        assertEquals("pk_1", hint.providerKey());
        assertEquals("ord_123456", hint.orderId());
        assertTrue(hint.dedupId().startsWith("sha256:"));
        assertEquals(hint.dedupId(), t.parseWebhook(h, body).dedupId());
        assertThrows(BadSignatureException.class, () -> t.parseWebhook(h, new String(body).replace("pk_1", "pk_2").getBytes()));
        String old = "2026-12-18T11:54:00+09:00";
        assertThrows(BadSignatureException.class, () -> t.parseWebhook(headers(old, sign(body, old, "security-key")), body));
        assertThrows(BadSignatureException.class, () -> t.parseWebhook(new HttpHeaders(), body));
        // 시간대가 없는 시각은 한국 시간이다
        String local = "2026-12-18T12:00:10.123456";
        assertNotNull(t.parseWebhook(headers(local, sign(body, local, "old")), body));

        TossPaymentProvider open = new TossPaymentProvider("k", List.of());
        PaymentHint dep = open.parseWebhook(new HttpHeaders(), "{\"secret\":\"ps_secret\",\"status\":\"DONE\",\"orderId\":\"ord_va0001\"}".getBytes());
        assertEquals("DEPOSIT_CALLBACK", dep.kind());
        assertEquals("ps_secret", dep.depositSecret());
        assertEquals("", dep.providerKey());
        PaymentHint other = open.parseWebhook(new HttpHeaders(), "{\"eventType\":\"BILLING_DELETED\",\"data\":{}}".getBytes());
        assertEquals("BILLING_DELETED", other.kind());
        assertEquals("", other.providerKey());
        for (String bad : new String[] {"not json", "{}", "[]", "{\"eventType\":\"PAYMENT_STATUS_CHANGED\"}"}) {
            assertThrows(BadWebhookException.class, () -> open.parseWebhook(new HttpHeaders(), bad.getBytes()), bad);
        }
    }

    @Test
    void 결제_수단과_주문_번호_조회() throws Exception {
        TossPaymentProvider t = toss(serve(r -> new Res(200, DONE)));
        Function<String, CheckoutRequest> req = m -> new CheckoutRequest("o_123456", 1, "KRW", "n", "p", m, "", "", Instant.now());
        assertEquals(Map.of("method", "CARD"), t.prepare(req.apply("card")).params());
        assertThrows(UnsupportedMethodException.class, () -> t.prepare(req.apply("crypto")));
        t.getByOrder("ord_123456");
        assertEquals("/v1/payments/orders/ord_123456", seen.get(0).path());
    }

    @Test
    void 자동결제() throws Exception {
        String ck = "ck_aaaaaaaaaaaaaaaaaaaaaaaa";
        TossPaymentProvider t = toss(serve(r -> switch (r.method() + " " + r.path()) {
            case "POST /v1/billing/authorizations/issue" -> new Res(200,
                    "{\"billingKey\":\"bk_1\",\"card\":{\"issuerCode\":\"61\",\"number\":\"43301234****1234\"}}");
            case "POST /v1/billing/bk_1" -> new Res(200, "{\"paymentKey\":\"pk_1\",\"orderId\":\"b_1\",\"status\":\"DONE\",\"totalAmount\":9900,\"currency\":\"KRW\"}");
            case "POST /v1/billing/bk_stopped" -> new Res(400, "{\"code\":\"INVALID_STOPPED_CARD\"}");
            case "POST /v1/billing/bk_poor" -> new Res(400, "{\"code\":\"REJECT_CARD_PAYMENT\"}");
            case "DELETE /v1/billing/bk_1" -> new Res(200, "");
            default -> new Res(404, "{\"code\":\"NOT_FOUND_BILLING\"}");
        }));
        assertEquals(Map.of("customerKey", ck, "method", "CARD"), t.billingParams(ck));
        assertThrows(PaymentException.class, () -> t.issueBillingKey("short", Map.of("authKey", "a")));
        assertThrows(PaymentException.class, () -> t.issueBillingKey(ck, Map.of("authKey", "a", "customerKey", "ck_other_bbbbbbbbbbbbbbbbbb")));
        assertEquals(0, seen.size());
        BillingKey key = t.issueBillingKey(ck, Map.of("authKey", "auth_1", "customerKey", ck));
        assertEquals("bk_1", key.key());
        assertEquals("61", key.cardIssuer());
        assertEquals("1234", key.cardLast4());
        assertEquals("{\"authKey\":\"auth_1\",\"customerKey\":\"" + ck + "\"}", seen.get(0).body());
        Function<String, BillingChargeRequest> charge = k -> new BillingChargeRequest(k, ck, "b_1", "plus", 9900, "KRW", "renew:ws_1:1:1");
        assertEquals(PayState.PAID, t.chargeBillingKey(charge.apply("bk_1")).state);
        assertEquals("renew:ws_1:1:1", seen.get(1).idempotency());
        assertThrows(PaymentException.class, () -> t.chargeBillingKey(new BillingChargeRequest("bk_1", ck, "b_1", "p", 1, "USD", "x")));
        assertThrows(IllegalArgumentException.class, () -> t.chargeBillingKey(new BillingChargeRequest("bk_1", ck, "b_1", "p", 1, "KRW", "")));
        assertEquals(2, seen.size());
        PaymentException stopped = assertThrows(PaymentException.class, () -> t.chargeBillingKey(charge.apply("bk_stopped")));
        assertTrue(stopped.isFinal() && stopped.permanent());
        PaymentException poor = assertThrows(PaymentException.class, () -> t.chargeBillingKey(charge.apply("bk_poor")));
        assertTrue(poor.isFinal() && !poor.permanent());
        t.deleteBillingKey("bk_1", ck);
        t.deleteBillingKey("bk_gone", ck);
    }
}
