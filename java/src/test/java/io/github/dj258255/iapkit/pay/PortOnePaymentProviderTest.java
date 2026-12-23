package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertInstanceOf;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.store.Env;
import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Instant;
import java.time.ZoneOffset;
import java.time.temporal.ChronoUnit;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;

/** PortOne V2 어댑터. 로컬 가짜 서버에만 보낸다(Go판 iap/portone_test.go의 사례) */
class PortOnePaymentProviderTest {
    private final PgFakeServer.Servers servers = new PgFakeServer.Servers();

    @AfterEach
    void stop() { servers.close(); }

    private static final String PAID = """
            {"status":"PAID","id":"o_abc123","transactionId":"tx1","currency":"KRW","country":"KR",
             "paidAt":"2026-12-19T01:02:03Z","amount":{"total":4900,"paid":4900,"cancelled":0},
             "method":{"type":"PaymentMethodCard","card":{"number":"1234-****"}},
             "customer":{"email":"a@b.c","phoneNumber":"010"},"channel":{"type":"TEST","pgProvider":"TOSSPAYMENTS"}}""";

    private static PortOnePaymentProvider portOne(String url) {
        return new PortOnePaymentProvider(new PortOnePaymentProvider.Config(" sec ", "store-1", "ch-1", true, List.of(), url, null));
    }

    private static CheckoutRequest checkout(String method) {
        return new CheckoutRequest("o_abc123", 4900, "KRW", "책갈피", "p", method, "", "", Instant.now());
    }

    private static JsonNode json(String s) {
        try {
            return PgHttp.JSON.readTree(s);
        } catch (Exception e) {
            throw new AssertionError(e);
        }
    }

    @Test
    void 결제창_값과_자동_승인() {
        PgFakeServer f = servers.serve(r -> new PgFakeServer.Res(200, PAID));
        PortOnePaymentProvider p = portOne(f.url());
        assertEquals(Env.SANDBOX, p.env());
        Checkout c = p.prepare(checkout("card"));
        assertEquals("o_abc123", c.providerKey());
        Map<String, String> want = Map.of("paymentId", "o_abc123", "payMethod", "CARD", "totalAmount", "4900", "storeId", "store-1",
                "channelKey", "ch-1", "orderName", "책갈피", "currency", "KRW");
        assertEquals(want, c.params());
        assertThrows(UnsupportedMethodException.class, () -> p.prepare(checkout("crypto")));
        assertEquals(0, f.seen.size(), "결제창 값은 PortOne을 부르지 않는다");

        // 자동 승인 채널: 조회만 한다
        Payment got = p.confirm(new ConfirmRequest("", "o_abc123", 4900, "KRW", "i", null));
        assertEquals(PayState.PAID, got.state);
        assertEquals(Env.SANDBOX, got.env);
        assertEquals(4900, got.amount);
        assertEquals(4900, got.balance);
        assertEquals("o_abc123", got.orderId);
        assertEquals("o_abc123", got.providerKey);
        assertEquals(1, f.seen.size());
        PgFakeServer.Req r = f.seen.get(0);
        assertEquals("GET /payments/o_abc123", r.method() + " " + r.path());
        assertEquals("store-1", r.query().get("storeId"));
        assertEquals("PortOne sec", r.header("Authorization"));
        String raw = new String(got.raw, StandardCharsets.UTF_8);
        assertFalse(raw.contains("a@b.c") || raw.contains("1234-"), raw);
        assertTrue(raw.contains("TOSSPAYMENTS"));
        // 다른 결제 번호는 받지 않는다
        PaymentException e = assertThrows(PaymentException.class, () -> p.confirm(new ConfirmRequest("x", "o_abc123", 4900, "KRW", "i", null)));
        assertTrue(e.isFinal());
        p.getByOrder("o_abc123");
        assertEquals("/payments/o_abc123", f.last().path());
    }

    @Test
    void 수동_승인() {
        PgFakeServer f = servers.serve(r -> r.method().equals("POST")
                ? new PgFakeServer.Res(409, "{\"type\":\"ALREADY_PAID\",\"message\":\"이미 결제됨\"}") : new PgFakeServer.Res(200, PAID));
        Payment got = portOne(f.url()).confirm(new ConfirmRequest("o_abc123", "o_abc123", 4900, "KRW", "i",
                Map.of("paymentToken", "ptok", "txId", "tx1", "authUrl", "https://evil.example")));
        assertEquals(PayState.PAID, got.state);
        assertEquals("/payments/o_abc123/confirm", f.seen.get(0).path());
        JsonNode body = json(f.seen.get(0).body());
        assertEquals("ptok", body.path("paymentToken").asText());
        assertEquals("tx1", body.path("txId").asText());
        assertEquals(4900, body.path("totalAmount").asLong());
        assertTrue(body.path("isTest").asBoolean());
        assertFalse(body.has("authUrl"));
    }

    @Test
    void 오류를_가른다() {
        record Case(int status, String body, Class<? extends RuntimeException> type) {}
        List<Case> cases = List.of(
                new Case(404, "{\"type\":\"PAYMENT_NOT_FOUND\"}", PaymentNotFoundException.class),
                new Case(500, "{\"type\":\"INTERNAL\"}", PaymentUnknownException.class),
                new Case(429, "", PaymentUnknownException.class),
                new Case(401, "{\"type\":\"UNAUTHORIZED\"}", PaymentUnknownException.class),
                new Case(403, "{\"type\":\"FORBIDDEN\"}", PaymentUnknownException.class),
                new Case(400, "<html>", PaymentUnknownException.class),
                new Case(301, "", PaymentUnknownException.class),
                new Case(400, "{\"type\":\"INVALID_REQUEST\",\"message\":\"o_hidden\"}", PaymentException.class),
                new Case(400, "{\"type\":\"PG_PROVIDER\",\"message\":\"한도 초과\"}", PaymentException.class));
        for (Case c : cases) {
            PgFakeServer f = servers.serve(r -> new PgFakeServer.Res(c.status(), c.body()));
            RuntimeException e = assertThrows(RuntimeException.class, () -> portOne(f.url()).get("o_hidden"));
            assertInstanceOf(c.type(), e, c.status() + " " + c.body());
            assertFalse(e.getMessage().contains("o_hidden"), e.getMessage());
            assertEquals(1, f.seen.size());
            if (e instanceof PaymentException pe) assertTrue(pe.isFinal());
        }
        assertFalse(new PortOnePaymentProvider.Config("SECRET", "", "", false, List.of("whsec_SECRET"), "", null).toString().contains("SECRET"));
    }

    @Test
    void 답을_놓친_부분_취소를_다시_눌러도_두_번_나가지_않는다() {
        int[] posts = {0};
        PgFakeServer f = servers.serve(r -> {
            if (r.method().equals("POST")) {
                posts[0]++;
                return new PgFakeServer.Res(502, "bad gateway");
            }
            return new PgFakeServer.Res(200, "{\"status\":\"" + (posts[0] > 0 ? "PARTIAL_CANCELLED" : "PAID")
                    + "\",\"channel\":{\"type\":\"LIVE\"},\"id\":\"o_1\",\"currency\":\"KRW\",\"amount\":{\"total\":4900,\"cancelled\":" + posts[0] * 1000 + "}}");
        });
        Payment known = new Payment();
        known.amount = 4900;
        CancelRequest req = new CancelRequest("o_1", 1000, "KRW", "r", "i", known);
        assertThrows(PaymentUnknownException.class, () -> portOne(f.url()).cancel(req));
        assertEquals(3900, portOne(f.url()).cancel(req).balance);
        assertEquals(1, posts[0]);
        known.cancels.add(new PayCancel("c", 1000, "", null)); // 반영한 뒤의 새 부분 취소는 나간다
        assertThrows(PaymentUnknownException.class, () -> portOne(f.url()).cancel(req));
        assertEquals(2, posts[0]);
    }

    @Test
    void 취소() {
        AtomicReference<String> state = new AtomicReference<>(
                "{\"status\":\"PAID\",\"channel\":{\"type\":\"LIVE\"},\"id\":\"o_1\",\"currency\":\"KRW\",\"amount\":{\"total\":4900,\"cancelled\":0}}");
        PgFakeServer f = servers.serve(r -> {
            if (r.method().equals("POST")) {
                state.set("""
                        {"status":"PARTIAL_CANCELLED","channel":{"type":"LIVE"},"id":"o_1","currency":"KRW","amount":{"total":4900,"cancelled":1000},
                         "cancellations":[{"status":"SUCCEEDED","id":"c1","totalAmount":1000,"reason":"r","cancelledAt":"2026-12-19T00:00:00Z"},
                         {"status":"REQUESTED","id":"c2","totalAmount":500}]}""");
                return new PgFakeServer.Res(200, "{\"cancellation\":{\"status\":\"SUCCEEDED\"}}");
            }
            return new PgFakeServer.Res(200, state.get());
        });
        PortOnePaymentProvider p = portOne(f.url());
        Payment got = p.cancel(new CancelRequest("o_1", 1000, "KRW", "r", "i", null));
        assertEquals(PayState.PARTIAL_CANCELED, got.state);
        assertEquals(3900, got.balance);
        assertEquals(1, got.cancels.size());
        assertEquals(1000, got.cancels.get(0).amount());
        JsonNode body = json(f.seen.get(1).body());
        assertEquals(4900, body.path("currentCancellableAmount").asLong());
        assertEquals(1000, body.path("amount").asLong());
        assertEquals("r", body.path("reason").asText());
        PaymentException e = assertThrows(PaymentException.class, () -> p.cancel(new CancelRequest("o_1", -1, "KRW", "", "i", null)));
        assertTrue(e.isFinal());

        // 그사이 잔액이 바뀌었다 → 지금 상태를 준다
        PgFakeServer broken = servers.serve(r -> r.method().equals("POST")
                ? new PgFakeServer.Res(409, "{\"type\":\"CANCELLABLE_AMOUNT_CONSISTENCY_BROKEN\"}")
                : new PgFakeServer.Res(200, "{\"status\":\"CANCELLED\",\"channel\":{\"type\":\"LIVE\"},\"id\":\"o_2\",\"currency\":\"KRW\",\"amount\":{\"total\":4900,\"cancelled\":4900}}"));
        assertEquals(PayState.CANCELED, portOne(broken.url()).cancel(new CancelRequest("o_2", 0, "KRW", "", "i", null)).state);
    }

    @Test
    void 상태() {
        PortOnePaymentProvider p = portOne("http://127.0.0.1:1");
        Payment va = p.decode("""
                {"status":"VIRTUAL_ACCOUNT_ISSUED","channel":{"type":"LIVE"},"id":"o_3","currency":"KRW","amount":{"total":10000},
                 "method":{"type":"PaymentMethodVirtualAccount","accountNumber":"110-123","expiredAt":"2026-12-20T14:59:59Z"}}""".getBytes(StandardCharsets.UTF_8));
        assertEquals(PayState.WAITING_DEPOSIT, va.state);
        assertNotNull(va.depositDue);
        assertFalse(new String(va.raw, StandardCharsets.UTF_8).contains("110-123"));
        assertThrows(IllegalStateException.class, () -> p.decode("{\"status\":\"WHO_KNOWS\",\"id\":\"o\",\"amount\":{\"total\":1}}".getBytes()));
        Payment failed = p.decode("{\"status\":\"FAILED\",\"channel\":{\"type\":\"LIVE\"},\"id\":\"o_4\",\"currency\":\"USD\",\"amount\":{\"total\":1050},\"failure\":{\"pgCode\":\"LIMIT\"}}".getBytes());
        assertEquals(PayState.FAILED, failed.state);
        assertEquals("LIMIT", failed.failCode);
        assertEquals(1050, failed.amount);
        assertEquals("USD", failed.currency);
    }

    private static String sign(byte[] key, String id, String ts, byte[] body) throws Exception {
        Mac m = Mac.getInstance("HmacSHA256");
        m.init(new SecretKeySpec(key, "HmacSHA256"));
        m.update((id + "." + ts + ".").getBytes(StandardCharsets.UTF_8));
        return "v1," + Base64.getEncoder().encodeToString(m.doFinal(body));
    }

    private static HttpHeaders headers(String ts, String sig) {
        HttpHeaders h = new HttpHeaders();
        h.set("Webhook-Id", "msg_1");
        h.set("Webhook-Timestamp", ts);
        h.set("Webhook-Signature", sig);
        return h;
    }

    @Test
    void 웹훅_서명과_해석() throws Exception {
        Instant now = Instant.parse("2026-12-19T00:00:00Z");
        byte[] oldKey = "old-secret-bytes".getBytes(), newKey = "new-secret-bytes".getBytes();
        PortOnePaymentProvider p = new PortOnePaymentProvider(new PortOnePaymentProvider.Config("", "", "", false,
                List.of("whsec_" + Base64.getEncoder().encodeToString(oldKey), Base64.getEncoder().encodeToString(newKey)), null,
                Clock.fixed(now, ZoneOffset.UTC)));
        byte[] body = "{\"type\":\"Transaction.Paid\",\"timestamp\":\"2026-12-19T00:00:00Z\",\"data\":{\"storeId\":\"s\",\"paymentId\":\"o_abc\",\"transactionId\":\"t\"}}".getBytes();
        String ts = Long.toString(now.getEpochSecond());
        PaymentHint hint = p.parseWebhook(headers(ts, "v1,AAAA " + sign(newKey, "msg_1", ts, body)), body);
        assertEquals("o_abc", hint.providerKey());
        assertEquals("o_abc", hint.orderId());
        assertEquals("msg_1", hint.dedupId());
        assertEquals("Transaction.Paid", hint.kind());
        // 옛 키로도 받는다(바꾸는 동안)
        HttpHeaders old = headers(ts, sign(oldKey, "msg_1", ts, body));
        p.parseWebhook(old, body);
        // 본문이 바뀜, 시각이 5분 넘게 차이, 서명 없음
        byte[] changed = (new String(body) + " ").getBytes();
        assertThrows(BadSignatureException.class, () -> p.parseWebhook(old, changed));
        String stale = Long.toString(now.minus(6, ChronoUnit.MINUTES).getEpochSecond());
        HttpHeaders late = headers(stale, sign(newKey, "msg_1", stale, body));
        assertThrows(BadSignatureException.class, () -> p.parseWebhook(late, body));
        assertThrows(BadSignatureException.class, () -> p.parseWebhook(new HttpHeaders(), body));
        // 시크릿이 없으면 서명을 보지 않는다. 구버전 본문
        PortOnePaymentProvider open = portOne("http://127.0.0.1:1");
        PaymentHint legacy = open.parseWebhook(new HttpHeaders(), "{\"payment_id\":\"o_old\",\"tx_id\":\"t\",\"status\":\"Paid\"}".getBytes());
        assertEquals("o_old", legacy.providerKey());
        assertTrue(legacy.dedupId().startsWith("sha256:"));
        assertEquals("legacy:Paid", legacy.kind());
        // 풀 수 없는 시크릿만 있으면 검증을 끄지 않고 거절한다
        PortOnePaymentProvider broken = new PortOnePaymentProvider(new PortOnePaymentProvider.Config("", "", "", false, List.of("whsec_***"), null, null));
        assertThrows(BadSignatureException.class, () -> broken.parseWebhook(new HttpHeaders(), body));
        // 빌링키 이벤트는 결제 번호가 없다
        PaymentHint billing = open.parseWebhook(new HttpHeaders(), "{\"type\":\"BillingKey.Issued\",\"data\":{\"billingKey\":\"bk\"}}".getBytes());
        assertEquals("", billing.providerKey());
        assertEquals("BillingKey.Issued", billing.kind());
        assertThrows(BadWebhookException.class, () -> open.parseWebhook(new HttpHeaders(), "not json".getBytes()));
    }

    /** 결제창은 앱에서 열린다. 어느 채널로 결제했는지는 조회 응답의 channel.type으로만 안다 */
    @Test
    void 채널이_결제의_환경을_정한다() {
        Map<String, Env> cases = new LinkedHashMap<>();
        cases.put(",\"channel\":{\"type\":\"LIVE\"}", Env.PRODUCTION);
        cases.put(",\"channel\":{\"type\":\"TEST\"}", Env.SANDBOX);
        cases.put(",\"channel\":{\"type\":\"X\"}", null);
        cases.put(",\"channel\":{}", null);
        cases.put("", null);
        cases.forEach((channel, want) -> {
            PgFakeServer f = servers.serve(r -> new PgFakeServer.Res(200,
                    "{\"status\":\"PAID\",\"id\":\"o_1\",\"currency\":\"KRW\",\"amount\":{\"total\":4900}" + channel + "}"));
            if (want == null) assertThrows(IllegalStateException.class, () -> portOne(f.url()).get("o_1"), channel);
            else assertEquals(want, portOne(f.url()).get("o_1").env, channel);
        });
        // 끝나지 않은 결제는 채널이 없어도 된다
        assertNull(portOne("http://127.0.0.1:1").decode("{\"status\":\"READY\",\"id\":\"o\",\"amount\":{\"total\":1}}".getBytes()).env);
    }
}
