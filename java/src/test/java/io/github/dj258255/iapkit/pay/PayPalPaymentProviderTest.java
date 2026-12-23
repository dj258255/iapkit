package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertInstanceOf;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.IapSettler;
import io.github.dj258255.iapkit.store.Env;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;
import java.util.function.Function;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;

/** PayPal 어댑터와 정산 조회. 로컬 가짜 서버에만 보낸다(Go판 iap/paypal_test.go · settle_test.go의 사례) */
class PayPalPaymentProviderTest {
    private final PgFakeServer.Servers servers = new PgFakeServer.Servers();

    @AfterEach
    void stop() { servers.close(); }

    /** 토큰 요청을 대신 받는 가짜 PayPal. reqs에는 토큰 밖의 요청만 남는다 */
    private final class Fake {
        final AtomicInteger tokens = new AtomicInteger();
        final List<PgFakeServer.Req> reqs = new ArrayList<>();
        final PgFakeServer server;

        Fake(Function<PgFakeServer.Req, PgFakeServer.Res> reply) {
            server = servers.serve(r -> {
                if (r.path().equals("/v1/oauth2/token")) {
                    int n = tokens.incrementAndGet();
                    if (!("Basic " + java.util.Base64.getEncoder().encodeToString("cid:csec".getBytes())).equals(r.header("Authorization"))
                            || !r.body().equals("grant_type=client_credentials")) return new PgFakeServer.Res(401, "");
                    return new PgFakeServer.Res(200, "{\"access_token\":\"tok" + n + "\",\"token_type\":\"Bearer\",\"expires_in\":32400}");
                }
                synchronized (reqs) { reqs.add(r); }
                return reply.apply(r);
            });
        }

        PayPalPaymentProvider provider(String webhookId) { return paypal(server.url(), webhookId); }

        PayPalPaymentProvider provider() { return provider(""); }
    }

    private static PayPalPaymentProvider paypal(String url, String webhookId) {
        return new PayPalPaymentProvider(new PayPalPaymentProvider.Config("cid", "csec", true, "https://app.example/pp/ok?o={ORDER_ID}",
                "https://app.example/pp/no?o={ORDER_ID}", "", webhookId, url, null));
    }

    private static String order(String status, String capture, String refunds) {
        String pay = capture.isEmpty() ? "" : ",\"payments\":{\"captures\":[{\"id\":\"CAP1\",\"status\":\"" + capture
                + "\",\"amount\":{\"currency_code\":\"USD\",\"value\":\"10.50\"},\"create_time\":\"2026-12-19T01:00:00Z\"}],\"refunds\":[" + refunds + "]}";
        return "{\"id\":\"PP1\",\"status\":\"" + status + "\",\"purchase_units\":[{\"reference_id\":\"o_abc\",\"custom_id\":\"o_abc\","
                + "\"amount\":{\"currency_code\":\"USD\",\"value\":\"10.50\"}" + pay + "}],"
                + "\"payer\":{\"email_address\":\"a@b.c\",\"address\":{\"country_code\":\"us\"}},\"payment_source\":{\"paypal\":{\"email_address\":\"a@b.c\"}}}";
    }

    private static CheckoutRequest checkout(String order, long amount, String currency, String method) {
        return new CheckoutRequest(order, amount, currency, "Bookmark", "p", method, "", "", Instant.now());
    }

    private static JsonNode json(String s) {
        try {
            return PgHttp.JSON.readTree(s);
        } catch (Exception e) {
            throw new AssertionError(e);
        }
    }

    @Test
    void 주문_만들기() {
        Fake f = new Fake(r -> new PgFakeServer.Res(201, "{\"id\":\"PP1\",\"status\":\"PAYER_ACTION_REQUIRED\",\"links\":["
                + "{\"href\":\"https://api/self\",\"rel\":\"self\"},{\"href\":\"https://www.sandbox.paypal.com/checkoutnow?token=PP1\",\"rel\":\"payer-action\"}]}"));
        PayPalPaymentProvider p = f.provider();
        assertEquals(Env.SANDBOX, p.env());
        Checkout c = p.prepare(checkout("o_abc", 1050, "USD", "card"));
        assertEquals("PP1", c.providerKey());
        assertTrue(c.url().contains("checkoutnow"));
        PgFakeServer.Req r = f.reqs.get(0);
        assertEquals("/v2/checkout/orders", r.path());
        assertEquals("checkout:o_abc", r.header("PayPal-Request-Id"));
        assertEquals("Bearer tok1", r.header("Authorization"));
        assertEquals("return=representation", r.header("Prefer"));
        JsonNode body = json(r.body()), unit = body.path("purchase_units").path(0), exp = body.path("payment_source").path("paypal").path("experience_context");
        assertEquals("CAPTURE", body.path("intent").asText());
        assertEquals("o_abc", unit.path("custom_id").asText());
        assertEquals("10.50", unit.path("amount").path("value").asText());
        assertEquals("USD", unit.path("amount").path("currency_code").asText());
        assertEquals("https://app.example/pp/ok?o=o_abc", exp.path("return_url").asText());
        assertEquals("GUEST_CHECKOUT", exp.path("landing_page").asText());
        // 원화는 PayPal이 받지 않는다. 모르는 수단
        assertThrows(IllegalArgumentException.class, () -> p.prepare(checkout("o", 4900, "KRW", "")));
        assertThrows(UnsupportedMethodException.class, () -> p.prepare(checkout("o", 100, "USD", "transfer")));
        // 토큰은 한 번 받아 다시 쓴다
        assertEquals(1, f.tokens.get());
        // 긴 이름은 글자 중간을 자르지 않고 127바이트까지
        p.prepare(new CheckoutRequest("o_long", 100, "USD", "가".repeat(100), "p", "", "", "", null));
        assertEquals("가".repeat(42), json(f.reqs.get(1).body()).path("purchase_units").path(0).path("description").asText());
    }

    @Test
    void 승인한_주문만_capture한다() {
        AtomicReference<String> state = new AtomicReference<>(order("CREATED", "", ""));
        Fake f = new Fake(r -> {
            if (r.path().endsWith("/capture")) {
                state.set(order("COMPLETED", "COMPLETED", ""));
                return new PgFakeServer.Res(201, state.get());
            }
            return new PgFakeServer.Res(200, state.get());
        });
        PayPalPaymentProvider p = f.provider();
        ConfirmRequest confirm = new ConfirmRequest("PP1", "o_abc", 1050, "USD", "confirm:o_abc", null);
        // 승인 전에는 capture하지 않는다
        Payment got = p.confirm(confirm);
        assertEquals(PayState.PENDING, got.state);
        assertFalse(got.needsConfirm);
        assertEquals(1, f.reqs.size());
        // 승인됨 → needsConfirm, capture
        state.set(order("APPROVED", "", ""));
        Payment approved = p.get("PP1");
        assertTrue(approved.needsConfirm);
        assertEquals(PayState.PENDING, approved.state);
        got = p.confirm(confirm);
        assertEquals(PayState.PAID, got.state);
        assertEquals(1050, got.amount);
        assertEquals("USD", got.currency);
        assertEquals("o_abc", got.orderId);
        assertEquals("US", got.country);
        assertEquals("paypal", got.method);
        PgFakeServer.Req last = f.reqs.get(f.reqs.size() - 1);
        assertEquals("/v2/checkout/orders/PP1/capture", last.path());
        assertEquals("confirm:o_abc", last.header("PayPal-Request-Id"));
        assertFalse(new String(got.raw, StandardCharsets.UTF_8).contains("a@b.c"));
        PaymentException e = assertThrows(PaymentException.class, () -> p.confirm(new ConfirmRequest("", "", 0, "", "", null)));
        assertTrue(e.isFinal());
    }

    @Test
    void 끝난_토큰은_한_번만_새로_받는다() {
        AtomicInteger calls = new AtomicInteger();
        Fake f = new Fake(r -> calls.incrementAndGet() == 1
                ? new PgFakeServer.Res(401, "{\"error\":\"invalid_token\"}") // 토큰이 끝났다 → 새로 받아 다시
                : new PgFakeServer.Res(200, order("APPROVED", "", "")));
        f.provider().get("PP1");
        assertEquals(2, f.tokens.get());
        assertEquals("Bearer tok2", f.reqs.get(1).header("Authorization"));
        // 계속 401이면 두 번에서 멈추고 결과 모름
        Fake always = new Fake(r -> new PgFakeServer.Res(401, "{}"));
        assertThrows(PaymentUnknownException.class, () -> always.provider().get("PP1"));
        assertEquals(2, always.reqs.size());
    }

    @Test
    void 오류를_가른다() {
        record Case(int status, String body, Class<? extends RuntimeException> type) {}
        List<Case> cases = List.of(
                new Case(404, "{\"name\":\"RESOURCE_NOT_FOUND\"}", PaymentNotFoundException.class),
                new Case(500, "{\"name\":\"INTERNAL_SERVER_ERROR\"}", PaymentUnknownException.class),
                new Case(409, "{\"name\":\"RESOURCE_CONFLICT\",\"details\":[{\"issue\":\"PREVIOUS_REQUEST_IN_PROGRESS\"}]}", PaymentUnknownException.class),
                new Case(429, "", PaymentUnknownException.class),
                new Case(302, "", PaymentUnknownException.class),
                new Case(422, "{\"name\":\"UNPROCESSABLE_ENTITY\",\"message\":\"PP_HIDDEN\",\"details\":[{\"issue\":\"INSTRUMENT_DECLINED\"}]}", PaymentException.class));
        for (Case c : cases) {
            Fake f = new Fake(r -> new PgFakeServer.Res(c.status(), c.body()));
            RuntimeException e = assertThrows(RuntimeException.class, () -> f.provider().get("PP_HIDDEN"));
            assertInstanceOf(c.type(), e, c.status() + " " + c.body());
            assertFalse(e.getMessage().contains("PP_HIDDEN"), e.getMessage());
            assertEquals(1, f.reqs.size());
            if (e instanceof PaymentException pe) {
                assertTrue(pe.isFinal());
                assertEquals("INSTRUMENT_DECLINED", pe.code());
            }
        }
        // 틀린 키는 결과 모름
        Fake f = new Fake(r -> new PgFakeServer.Res(200, "{}"));
        PayPalPaymentProvider bad = new PayPalPaymentProvider(new PayPalPaymentProvider.Config("x", "SECRET", false, "", "", "", "", f.server.url(), null));
        PaymentUnknownException e = assertThrows(PaymentUnknownException.class, () -> bad.get("PP1"));
        assertFalse(e.getMessage().contains("SECRET"));
        assertFalse(new PayPalPaymentProvider.Config("x", "SECRET", false, "", "", "", "", "", null).toString().contains("SECRET"));
    }

    @Test
    void 환불과_상태() {
        AtomicReference<String> state = new AtomicReference<>(order("COMPLETED", "COMPLETED", ""));
        Fake f = new Fake(r -> {
            if (r.path().endsWith("/refund")) {
                state.set(order("COMPLETED", "PARTIALLY_REFUNDED", "{\"id\":\"RF1\",\"status\":\"COMPLETED\",\"amount\":{\"currency_code\":\"USD\",\"value\":\"2.00\"},"
                        + "\"note_to_payer\":\"r\",\"create_time\":\"2026-12-19T02:00:00Z\"},{\"id\":\"RF2\",\"status\":\"PENDING\",\"amount\":{\"currency_code\":\"USD\",\"value\":\"1.00\"}}"));
                return new PgFakeServer.Res(201, "{\"id\":\"RF1\",\"status\":\"COMPLETED\"}");
            }
            if (r.path().equals("/v2/payments/captures/CAP1")) {
                return new PgFakeServer.Res(200, "{\"id\":\"CAP1\",\"supplementary_data\":{\"related_ids\":{\"order_id\":\"PP1\"}}}");
            }
            return new PgFakeServer.Res(200, state.get());
        });
        PayPalPaymentProvider p = f.provider();
        Payment got = p.cancel(new CancelRequest("PP1", 200, "USD", "r", "cancel:1:auto", null));
        assertEquals(PayState.PARTIAL_CANCELED, got.state);
        assertEquals(850, got.balance);
        assertEquals(1, got.cancels.size());
        assertEquals(200, got.cancels.get(0).amount());
        PgFakeServer.Req refund = f.reqs.stream().filter(r -> r.path().endsWith("/refund")).findFirst().orElseThrow();
        assertEquals("/v2/payments/captures/CAP1/refund", refund.path());
        assertEquals("cancel:1:auto", refund.header("PayPal-Request-Id"));
        assertEquals("2.00", json(refund.body()).path("amount").path("value").asText());
        assertEquals("r", json(refund.body()).path("note_to_payer").asText());
        // capture ID로 주문 찾기(환불 · 분쟁 웹훅)
        assertEquals("PP1", p.get("capture:CAP1").providerKey);

        Map<String, PayState> cases = Map.of(
                order("VOIDED", "", ""), PayState.EXPIRED,
                order("COMPLETED", "PENDING", ""), PayState.PENDING,
                order("COMPLETED", "DECLINED", ""), PayState.FAILED,
                order("COMPLETED", "REFUNDED", ""), PayState.CANCELED, // 환불 목록이 비어도 지급하지 않는다
                order("COMPLETED", "REFUNDED", "{\"id\":\"RF\",\"status\":\"COMPLETED\",\"amount\":{\"currency_code\":\"USD\",\"value\":\"10.50\"}}"), PayState.CANCELED);
        cases.forEach((body, want) -> {
            Payment d = p.decode(body.getBytes(StandardCharsets.UTF_8));
            assertEquals(want, d.state, body);
            assertFalse(d.needsConfirm);
        });
        assertThrows(IllegalStateException.class, () -> p.decode(order("COMPLETED", "PARTIALLY_REFUNDED", "").getBytes(StandardCharsets.UTF_8)));
        assertThrows(IllegalStateException.class, () -> p.decode(order("WEIRD", "", "").getBytes(StandardCharsets.UTF_8)));
        PaymentException e = assertThrows(PaymentException.class, () -> p.cancel(new CancelRequest("PP1", -1, "USD", "", "i", null)));
        assertTrue(e.isFinal());
    }

    private static HttpHeaders transmission() {
        HttpHeaders h = new HttpHeaders();
        Map.of("PAYPAL-AUTH-ALGO", "SHA256withRSA", "PAYPAL-CERT-URL", "https://api.paypal.com/cert", "PAYPAL-TRANSMISSION-ID", "t1",
                "PAYPAL-TRANSMISSION-SIG", "sig", "PAYPAL-TRANSMISSION-TIME", "2026-12-19T00:00:00Z").forEach(h::set);
        return h;
    }

    @Test
    void 웹훅_검증과_해석() {
        AtomicReference<String> verified = new AtomicReference<>("SUCCESS");
        Fake f = new Fake(r -> new PgFakeServer.Res(200, "{\"verification_status\":\"" + verified.get() + "\"}"));
        PayPalPaymentProvider p = f.provider("WH-ID");
        byte[] body = "{\"id\":\"WH-1\",\"event_type\":\"CHECKOUT.ORDER.APPROVED\",\"resource_type\":\"checkout-order\", \"summary\":\"A&B <c>\",\"resource\":{\"id\":\"PP1\"}}".getBytes();
        PaymentHint hint = p.parseWebhook(transmission(), body);
        assertEquals("PP1", hint.providerKey());
        assertEquals("WH-1", hint.dedupId());
        assertEquals("CHECKOUT.ORDER.APPROVED", hint.kind());
        assertEquals("/v1/notifications/verify-webhook-signature", f.reqs.get(0).path());
        JsonNode sent = json(f.reqs.get(0).body());
        assertEquals("WH-ID", sent.path("webhook_id").asText());
        assertEquals("sig", sent.path("transmission_sig").asText());
        assertEquals("WH-1", sent.path("webhook_event").path("id").asText());
        assertTrue(f.reqs.get(0).body().contains(new String(body)), "이벤트는 받은 그대로 보낸다");
        verified.set("FAILURE");
        assertThrows(BadSignatureException.class, () -> p.parseWebhook(transmission(), body));
        assertThrows(BadSignatureException.class, () -> p.parseWebhook(new HttpHeaders(), body));
        assertThrows(BadSignatureException.class, () -> p.parseWebhook(transmission(), "not json".getBytes()));
        // 검증 API에 닿지 못해도 401(다시 받는다)
        assertThrows(BadSignatureException.class, () -> paypal("http://127.0.0.1:1", "WH-ID").parseWebhook(transmission(), body));

        PayPalPaymentProvider open = paypal("http://127.0.0.1:1", "");
        Map.of("{\"id\":\"WH-2\",\"event_type\":\"PAYMENT.CAPTURE.COMPLETED\",\"resource_type\":\"capture\",\"resource\":{\"id\":\"CAP1\",\"custom_id\":\"o_abc\",\"supplementary_data\":{\"related_ids\":{\"order_id\":\"PP1\"}}}}", "PP1",
                "{\"id\":\"WH-3\",\"event_type\":\"PAYMENT.CAPTURE.REFUNDED\",\"resource_type\":\"refund\",\"resource\":{\"id\":\"RF1\",\"links\":[{\"href\":\"https://api.paypal.com/v2/payments/captures/CAP1\",\"rel\":\"up\"}]}}", "capture:CAP1",
                "{\"id\":\"WH-4\",\"event_type\":\"CUSTOMER.DISPUTE.CREATED\",\"resource_type\":\"dispute\",\"resource\":{\"disputed_transactions\":[{\"seller_transaction_id\":\"CAP1\"}]}}", "capture:CAP1")
                .forEach((b, want) -> assertEquals(want, open.parseWebhook(new HttpHeaders(), b.getBytes(StandardCharsets.UTF_8)).providerKey(), b));
        assertThrows(BadWebhookException.class, () -> open.parseWebhook(new HttpHeaders(), "{}".getBytes()));
    }

    private static final Instant FROM = Instant.parse("2026-11-30T15:00:00Z"), TO = Instant.parse("2026-12-31T15:00:00Z");

    @Test
    void 정산_내역() throws Exception {
        Fake f = new Fake(r -> {
            assertEquals("/v1/reporting/transactions", r.path());
            if ("2".equals(r.query().get("page"))) {
                return new PgFakeServer.Res(200, """
                        {"total_pages":2,"transaction_details":[
                         {"transaction_info":{"transaction_id":"R1","paypal_reference_id":"C1","transaction_event_code":"T1107",
                          "transaction_amount":{"currency_code":"USD","value":"-5.00"},"fee_amount":{"currency_code":"USD","value":"0.15"},"transaction_initiation_date":"2026-12-05T00:00:00Z"}}]}""");
            }
            return new PgFakeServer.Res(200, """
                    {"total_pages":2,"transaction_details":[
                     {"transaction_info":{"transaction_id":"C1","transaction_event_code":"T0006","custom_field":"o1",
                      "transaction_amount":{"currency_code":"USD","value":"10.50"},"fee_amount":{"currency_code":"USD","value":"-0.61"},"transaction_initiation_date":"2026-12-03T00:00:00Z"}},
                     {"transaction_info":{"transaction_id":"W1","transaction_event_code":"T0400",
                      "transaction_amount":{"currency_code":"USD","value":"-900.00"},"transaction_initiation_date":"2026-12-03T00:00:00Z"}},
                     {"transaction_info":{"transaction_id":"H1","transaction_event_code":"T1503","transaction_amount":{"currency_code":"USD","value":"-3.00"}}}]}""");
        });
        IapSettler settler = new PayPalSettler(f.provider());
        assertEquals("paypal", settler.route());
        assertEquals("sandbox", settler.env());
        List<IapSettler.Line> lines = settler.settlements(FROM, TO);
        Map<String, String> q = f.reqs.get(0).query();
        assertEquals("2026-11-30T15:00:00Z", q.get("start_date"));
        assertEquals("2026-12-31T14:59:59Z", q.get("end_date"));
        assertEquals("500", q.get("page_size"));
        assertEquals(2, lines.size());
        assertEquals(new IapSettler.Line(IapSettler.PAYMENT, "o1", "", "C1", 1050, 61, 989, "USD", "", Instant.parse("2026-12-03T00:00:00Z"), null),
                lines.get(0));
        // 환불 줄은 custom_field가 없어도 원 거래에서 주문 번호를 이어받는다. 돌려받은 수수료는 −, 정산액은 −500 + 15
        IapSettler.Line refund = lines.get(1);
        assertEquals(IapSettler.CANCEL, refund.kind());
        assertEquals("o1", refund.orderId());
        assertEquals(500, refund.amount());
        assertEquals(-15, refund.fee());
        assertEquals(-485, refund.net());
        assertNull(refund.payoutAt());
    }

    @Test
    void 정산은_31일씩_나눠_부른다() throws Exception {
        Fake f = new Fake(r -> new PgFakeServer.Res(200, "{\"total_pages\":1,\"transaction_details\":[]}"));
        Instant from = Instant.parse("2026-01-01T00:00:00Z");
        new PayPalSettler(f.provider()).settlements(from, from.plus(70, ChronoUnit.DAYS));
        assertEquals(3, f.reqs.size());
        assertEquals("2026-02-01T00:00:00Z", f.reqs.get(1).query().get("start_date"));
    }
}
