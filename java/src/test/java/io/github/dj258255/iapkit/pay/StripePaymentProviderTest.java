package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertInstanceOf;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.IapSettler;
import io.github.dj258255.iapkit.store.Env;
import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Instant;
import java.time.ZoneOffset;
import java.time.temporal.ChronoUnit;
import java.util.HexFormat;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;

/** Stripe 어댑터와 정산 조회. 로컬 가짜 서버에만 보낸다(Go판 iap/stripe_test.go · settle_test.go의 사례) */
class StripePaymentProviderTest {
    private static final Instant NOW = Instant.parse("2026-12-19T00:00:00Z");
    private static final Clock CLOCK = Clock.fixed(NOW, ZoneOffset.UTC);
    private final PgFakeServer.Servers servers = new PgFakeServer.Servers();

    @AfterEach
    void stop() { servers.close(); }

    private static StripePaymentProvider stripe(String url) {
        return new StripePaymentProvider(new StripePaymentProvider.Config("sk_test_abc",
                "https://app.example/pay/done?o={ORDER_ID}&s={CHECKOUT_SESSION_ID}", "https://app.example/pay/cancel?o={ORDER_ID}",
                List.of(), "2026-12-16", url, CLOCK));
    }

    private static final String PAID = """
            {"id":"cs_test_1","object":"checkout.session","status":"complete","payment_status":"paid","client_reference_id":"o_abc",
             "amount_total":1050,"currency":"usd","customer_details":{"email":"a@b.c","address":{"country":"us"}},
             "payment_intent":{"id":"pi_1","status":"succeeded","client_secret":"pi_1_secret","payment_method_types":["card"],
               "latest_charge":{"id":"ch_1","created":1798700000,"disputed":false,"payment_method_details":{"card":{"last4":"4242"}},
                 "refunds":{"data":[]}}}}""";

    private static CheckoutRequest checkout(String order, long amount, String method, String period, String plan) {
        return new CheckoutRequest(order, amount, "USD", "Bookmark", "p", method, period, plan, NOW.plus(30, ChronoUnit.MINUTES));
    }

    @Test
    void 결제창_만들기() {
        PgFakeServer f = servers.serve(r -> new PgFakeServer.Res(200,
                "{\"id\":\"cs_test_1\",\"url\":\"https://checkout.stripe.com/c/pay/cs_test_1\",\"expires_at\":1798680660}"));
        StripePaymentProvider s = stripe(f.url());
        assertEquals(Env.SANDBOX, s.env());
        Checkout c = s.prepare(checkout("o_abc", 1050, "card", "", ""));
        assertEquals("cs_test_1", c.providerKey());
        assertTrue(c.url().startsWith("https://checkout.stripe.com/"));
        assertNotNull(c.expiresAt());
        PgFakeServer.Req r = f.seen.get(0);
        assertEquals("/v1/checkout/sessions", r.path());
        assertEquals("checkout:o_abc", r.header("Idempotency-Key"));
        assertEquals("Bearer sk_test_abc", r.header("Authorization"));
        assertEquals("2026-12-16", r.header("Stripe-Version"));
        Map<String, String> want = Map.of("mode", "payment", "client_reference_id", "o_abc", "line_items[0][price_data][currency]", "usd",
                "line_items[0][price_data][unit_amount]", "1050", "line_items[0][price_data][product_data][name]", "Bookmark",
                "payment_method_types[0]", "card", "payment_intent_data[metadata][order_id]", "o_abc",
                "success_url", "https://app.example/pay/done?o=o_abc&s={CHECKOUT_SESSION_ID}",
                // Stripe 세션은 최소 30분이라 31분으로 늘린다
                "expires_at", Long.toString(NOW.plus(31, ChronoUnit.MINUTES).getEpochSecond()));
        want.forEach((k, v) -> assertEquals(v, r.form().get(k), k));
        assertThrows(UnsupportedMethodException.class, () -> s.prepare(checkout("o", 1, "virtual_account", "", "")));
        assertThrows(IllegalStateException.class, () -> new StripePaymentProvider(
                new StripePaymentProvider.Config("sk_live_x", null, null, null, null, null, null)).prepare(checkout("o", 1, "", "", "")));
    }

    @Test
    void 승인은_조회이고_원본을_지운다() {
        PgFakeServer f = servers.serve(r -> new PgFakeServer.Res(200, PAID));
        StripePaymentProvider s = stripe(f.url());
        Payment p = s.confirm(new ConfirmRequest("cs_test_1", "o_abc", 1050, "USD", "confirm:o_abc", null));
        assertEquals(PayState.PAID, p.state);
        assertEquals(1050, p.amount);
        assertEquals(1050, p.balance);
        assertEquals("USD", p.currency);
        assertEquals("o_abc", p.orderId);
        assertEquals("US", p.country);
        assertEquals("card", p.method);
        assertNotNull(p.approvedAt);
        assertNull(p.env);
        PgFakeServer.Req r = f.seen.get(0);
        assertEquals("GET", r.method());
        assertTrue(r.rawQuery().contains("expand"));
        assertNull(r.header("Idempotency-Key"));
        String raw = new String(p.raw, StandardCharsets.UTF_8);
        assertFalse(raw.contains("a@b.c") || raw.contains("4242") || raw.contains("pi_1_secret"), raw);
        assertTrue(raw.contains("pi_1"));
        PaymentException e = assertThrows(PaymentException.class, () -> s.confirm(new ConfirmRequest("pay_x", "o_abc", 1, "USD", "i", null)));
        assertTrue(e.isFinal());
    }

    @Test
    void 세션_상태() {
        StripePaymentProvider s = stripe("http://127.0.0.1:1");
        record Case(String body, PayState state) {}
        List<Case> cases = List.of(
                new Case("{\"id\":\"cs\",\"status\":\"open\",\"payment_status\":\"unpaid\",\"amount_total\":1,\"currency\":\"krw\"}", PayState.PENDING),
                new Case("{\"id\":\"cs\",\"status\":\"complete\",\"payment_status\":\"unpaid\",\"amount_total\":1,\"currency\":\"krw\"}", PayState.PENDING),
                new Case("{\"id\":\"cs\",\"status\":\"expired\",\"payment_status\":\"unpaid\",\"amount_total\":1,\"currency\":\"krw\"}", PayState.EXPIRED),
                new Case("""
                        {"id":"cs","status":"complete","payment_status":"paid","amount_total":5000,"currency":"krw","payment_intent":{"id":"pi","latest_charge":{"created":1,
                         "refunds":{"data":[{"id":"re_1","amount":1000,"status":"succeeded","created":2,"metadata":{"reason":"r"}},{"id":"re_2","amount":500,"status":"pending"}]}}}}""",
                        PayState.PARTIAL_CANCELED),
                new Case("""
                        {"id":"cs","status":"complete","payment_status":"paid","amount_total":5000,"currency":"krw","payment_intent":{"id":"pi","latest_charge":{"created":1,
                         "refunds":{"data":[{"id":"re_1","amount":5000,"status":"succeeded","created":2}]}}}}""", PayState.CANCELED));
        for (Case c : cases) {
            Payment p = s.decode(c.body().getBytes(StandardCharsets.UTF_8));
            assertEquals(c.state(), p.state, c.body());
            if (c.state() == PayState.PARTIAL_CANCELED) {
                assertEquals(4000, p.balance);
                assertEquals(1, p.cancels.size());
                assertEquals("r", p.cancels.get(0).reason());
            }
        }
        for (String bad : new String[] {"{\"id\":\"cs\",\"status\":\"weird\"}",
                // 펼치지 않은 참조를 "환불 없음"으로 읽지 않는다
                "{\"status\":\"complete\",\"payment_status\":\"paid\",\"payment_intent\":\"pi_1\"}",
                "{\"status\":\"open\",\"amount_total\":\"5\"}"}) {
            assertThrows(IllegalStateException.class, () -> s.decode(bad.getBytes(StandardCharsets.UTF_8)), bad);
        }
    }

    @Test
    void 오류를_가른다() {
        record Case(int status, String retry, String body, Class<? extends RuntimeException> type) {}
        List<Case> cases = List.of(
                new Case(404, "", "{\"error\":{\"type\":\"invalid_request_error\",\"code\":\"resource_missing\"}}", PaymentNotFoundException.class),
                new Case(500, "", "{\"error\":{\"type\":\"api_error\"}}", PaymentUnknownException.class),
                new Case(409, "", "{\"error\":{\"type\":\"idempotency_error\"}}", PaymentUnknownException.class),
                new Case(429, "", "", PaymentUnknownException.class),
                new Case(401, "", "{\"error\":{\"type\":\"invalid_request_error\"}}", PaymentUnknownException.class),
                new Case(400, "true", "{\"error\":{\"type\":\"invalid_request_error\"}}", PaymentUnknownException.class),
                new Case(307, "", "", PaymentUnknownException.class),
                new Case(402, "", "{\"error\":{\"type\":\"card_error\",\"code\":\"card_declined\",\"decline_code\":\"insufficient_funds\",\"message\":\"cs_hidden\"}}",
                        PaymentException.class));
        AtomicReference<PgFakeServer.Res> next = new AtomicReference<>();
        PgFakeServer f = servers.serve(r -> next.get());
        StripePaymentProvider s = stripe(f.url());
        for (Case c : cases) {
            next.set(new PgFakeServer.Res(c.status(), c.body(), c.retry().isEmpty()
                    ? Map.of("Location", f.url() + "/elsewhere") : Map.of("Stripe-Should-Retry", c.retry())));
            int before = f.seen.size();
            RuntimeException e = assertThrows(RuntimeException.class, () -> s.get("cs_hidden"));
            assertInstanceOf(c.type(), e, c.status() + " " + c.body());
            assertEquals(before + 1, f.seen.size(), "다시 부르거나 리다이렉트를 따르지 않는다");
            assertFalse(e.getMessage().contains("cs_hidden"), e.getMessage());
            if (e instanceof PaymentException pe) {
                assertTrue(pe.isFinal());
                assertEquals("card_declined:insufficient_funds", pe.code());
            }
        }
    }

    @Test
    void 연결이_끊기면_결과_모름이고_오류에_키가_없다() {
        for (String key : new String[] {"sk_test_abc", "sk_test_SECRET\nVALUE"}) {
            StripePaymentProvider s = new StripePaymentProvider(
                    new StripePaymentProvider.Config(key, null, null, null, null, "http://127.0.0.1:1", null));
            PaymentUnknownException e = assertThrows(PaymentUnknownException.class, () -> s.get("cs_SECRET"));
            assertFalse(e.getMessage().contains("SECRET"), e.getMessage());
            assertNull(e.getCause());
        }
        assertFalse(new StripePaymentProvider.Config("sk_SECRET", null, null, List.of("whsec_SECRET"), null, null, null).toString().contains("SECRET"));
    }

    @Test
    void 환불과_PaymentIntent로_찾기() {
        AtomicBoolean refunded = new AtomicBoolean();
        PgFakeServer f = servers.serve(r -> {
            if (r.path().equals("/v1/refunds")) {
                refunded.set(true);
                return new PgFakeServer.Res(200, "{\"id\":\"re_1\",\"status\":\"succeeded\"}");
            }
            if (r.path().equals("/v1/checkout/sessions")) {
                return new PgFakeServer.Res(200, "pi_1".equals(r.query().get("payment_intent")) ? "{\"data\":[{\"id\":\"cs_test_1\"}]}" : "{\"data\":[]}");
            }
            return new PgFakeServer.Res(200, refunded.get() ? PAID.replace("\"refunds\":{\"data\":[]}",
                    "\"refunds\":{\"data\":[{\"id\":\"re_1\",\"amount\":1050,\"status\":\"succeeded\",\"created\":1}]}") : PAID);
        });
        StripePaymentProvider s = stripe(f.url());
        Payment p = s.cancel(new CancelRequest("cs_test_1", 0, "USD", "over cap", "cancel:7:auto", null));
        assertEquals(PayState.CANCELED, p.state);
        assertEquals(0, p.balance);
        PgFakeServer.Req refund = f.seen.stream().filter(r -> r.path().equals("/v1/refunds")).findFirst().orElseThrow();
        assertEquals("cancel:7:auto", refund.header("Idempotency-Key"));
        assertEquals("pi_1", refund.form().get("payment_intent"));
        assertNull(refund.form().get("amount"));
        assertEquals("over cap", refund.form().get("metadata[reason]"));
        assertEquals("o_abc", refund.form().get("metadata[order_id]"));
        PaymentException e = assertThrows(PaymentException.class, () -> s.cancel(new CancelRequest("cs_test_1", -1, "USD", "", "i", null)));
        assertTrue(e.isFinal());
        // 웹훅이 PaymentIntent만 알려 주면 세션을 찾아 조회한다
        assertEquals("cs_test_1", s.get("pi_1").providerKey);
        assertThrows(PaymentNotFoundException.class, () -> s.get("pi_other"));
    }

    private static String sign(String secret, long ts, byte[] body) throws Exception {
        Mac m = Mac.getInstance("HmacSHA256");
        m.init(new SecretKeySpec(secret.getBytes(StandardCharsets.UTF_8), "HmacSHA256"));
        m.update((ts + ".").getBytes(StandardCharsets.UTF_8));
        return HexFormat.of().formatHex(m.doFinal(body));
    }

    private static HttpHeaders signature(String value) {
        HttpHeaders h = new HttpHeaders();
        h.set("Stripe-Signature", value);
        return h;
    }

    private static StripePaymentProvider webhooks(List<String> secrets) {
        return new StripePaymentProvider(new StripePaymentProvider.Config("", null, null, secrets, null, null, CLOCK));
    }

    /** 펼친 환불은 최근 10건뿐이다. 더 있으면 전부 읽는다 */
    @Test
    void 환불이_많으면_전부_읽는다() {
        PgFakeServer f = servers.serve(r -> {
            if (!r.path().equals("/v1/refunds")) {
                return new PgFakeServer.Res(200, PAID.replace("\"refunds\":{\"data\":[]}",
                        "\"refunds\":{\"has_more\":true,\"data\":[{\"id\":\"re_2\",\"amount\":100,\"status\":\"succeeded\",\"created\":2}]}"));
            }
            assertEquals("ch_1", r.query().get("charge"));
            return new PgFakeServer.Res(200, r.query().get("starting_after") == null
                    ? "{\"has_more\":true,\"data\":[{\"id\":\"re_2\",\"amount\":100,\"status\":\"succeeded\",\"created\":2}]}"
                    : "{\"has_more\":false,\"data\":[{\"id\":\"re_1\",\"amount\":950,\"status\":\"succeeded\",\"created\":1}]}");
        });
        Payment p = stripe(f.url()).get("cs_test_1");
        assertEquals(PayState.CANCELED, p.state);
        assertEquals(0, p.balance);
        assertEquals(2, p.cancels.size());
    }

    @Test
    void 웹훅_서명과_해석() throws Exception {
        StripePaymentProvider s = webhooks(List.of("whsec_old", "whsec_new"));
        byte[] body = ("{\"id\":\"evt_1\",\"type\":\"checkout.session.completed\",\"data\":{\"object\":{\"object\":\"checkout.session\","
                + "\"id\":\"cs_1\",\"client_reference_id\":\"o_abc\",\"payment_intent\":\"pi_1\"}}}").getBytes(StandardCharsets.UTF_8);
        long ts = NOW.getEpochSecond();
        PaymentHint hint = s.parseWebhook(signature("t=" + ts + ",v1=" + sign("whsec_new", ts, body) + ",v0=ignored"), body);
        assertEquals("cs_1", hint.providerKey());
        assertEquals("o_abc", hint.orderId());
        assertEquals("evt_1", hint.dedupId());
        assertEquals("checkout.session.completed", hint.kind());
        HttpHeaders old = signature("t=" + ts + ",v1=00,v1=" + sign("whsec_old", ts, body));
        s.parseWebhook(old, body);
        byte[] changed = (new String(body, StandardCharsets.UTF_8) + " ").getBytes(StandardCharsets.UTF_8);
        assertThrows(BadSignatureException.class, () -> s.parseWebhook(old, changed));
        long stale = NOW.minus(6, ChronoUnit.MINUTES).getEpochSecond();
        HttpHeaders late = signature("t=" + stale + ",v1=" + sign("whsec_new", stale, body));
        assertThrows(BadSignatureException.class, () -> s.parseWebhook(late, body));
        assertThrows(BadSignatureException.class, () -> s.parseWebhook(new HttpHeaders(), body));
        // 환불 이벤트는 PaymentIntent를 가리킨다
        StripePaymentProvider open = webhooks(List.of());
        PaymentHint refund = open.parseWebhook(new HttpHeaders(),
                "{\"id\":\"evt_2\",\"type\":\"charge.refunded\",\"data\":{\"object\":{\"object\":\"charge\",\"id\":\"ch_1\",\"payment_intent\":\"pi_1\"}}}".getBytes());
        assertEquals("pi_1", refund.providerKey());
        assertEquals("", refund.orderId());
        assertThrows(BadWebhookException.class, () -> open.parseWebhook(new HttpHeaders(), "{}".getBytes()));
    }

    @Test
    void 구독_읽기와_해지_예약() {
        long end = NOW.plus(31, ChronoUnit.DAYS).getEpochSecond();
        // basil(2025-03-31 이후): 기간 끝이 구독 항목에 있다. 해지 예약은 cancel_at
        String basil = """
                {"id":"sub_1","status":"active","cancel_at_period_end":false,"cancel_at":null,"metadata":{"order_id":"o_abc"},
                 "items":{"data":[{"current_period_end":END}]},
                 "latest_invoice":{"id":"in_1","status":"paid","amount_paid":999,"currency":"usd","status_transitions":{"paid_at":1798700000}}}"""
                .replace("END", Long.toString(end));
        // 옛 모양: 기간 끝이 구독에 있다
        String old = """
                {"id":"sub_1","status":"past_due","cancel_at_period_end":true,"current_period_end":END,"metadata":{"order_id":"o_abc"},
                 "items":{"data":[{}]},"latest_invoice":{"id":"in_2","status":"open","amount_paid":0,"currency":"usd"}}"""
                .replace("END", Long.toString(end));
        AtomicReference<String> reply = new AtomicReference<>(basil);
        PgFakeServer f = servers.serve(r -> new PgFakeServer.Res(200, reply.get()));
        StripePaymentProvider s = stripe(f.url());

        ProviderSubscription got = s.getSubscription("sub_1");
        assertEquals("o_abc", got.orderId);
        assertTrue(got.access && got.autoRenew);
        assertFalse(got.retrying || got.ended);
        assertEquals(end, got.periodEnd.getEpochSecond());
        assertEquals("in_1", got.invoice.id());
        assertTrue(got.invoice.paid());
        assertEquals(999, got.invoice.amount());
        assertEquals("USD", got.invoice.currency());
        PgFakeServer.Req r = f.seen.get(0);
        assertEquals("GET /v1/subscriptions/sub_1", r.method() + " " + r.path());
        assertEquals("latest_invoice", r.query().get("expand[]"));

        reply.set(old);
        got = s.getSubscription("sub_1");
        assertFalse(got.access || got.autoRenew || got.invoice.paid());
        assertTrue(got.retrying);
        assertEquals(end, got.periodEnd.getEpochSecond());

        reply.set(basil.replace("\"cancel_at_period_end\":false", "\"cancel_at_period_end\":true"));
        assertFalse(s.setAutoRenew("sub_1", false).autoRenew);
        assertEquals("true", f.last().form().get("cancel_at_period_end"));
        assertEquals("POST", f.last().method());

        reply.set(basil.replace("\"status\":\"active\"", "\"status\":\"canceled\""));
        got = s.getSubscription("sub_1");
        assertTrue(got.ended);
        assertFalse(got.access || got.autoRenew);
        reply.set(basil.replace("\"status\":\"active\"", "\"status\":\"strange\""));
        assertThrows(IllegalStateException.class, () -> s.getSubscription("sub_1"));
        assertThrows(PaymentNotFoundException.class, () -> s.getSubscription("cs_1"));
        assertThrows(PaymentNotFoundException.class, () -> s.setAutoRenew("cs_1", false));
    }

    @Test
    void 구독_결제창() {
        AtomicReference<String> reply = new AtomicReference<>(
                "{\"id\":\"cs_test_2\",\"url\":\"https://checkout.stripe.com/c/pay/cs_test_2\",\"expires_at\":1798680660}");
        PgFakeServer f = servers.serve(r -> new PgFakeServer.Res(200, reply.get()));
        StripePaymentProvider s = stripe(f.url());
        s.prepare(checkout("o_sub", 999, "", "month", "m1"));
        Map<String, String> form = f.seen.get(0).form();
        assertEquals("subscription", form.get("mode"));
        assertEquals("month", form.get("line_items[0][price_data][recurring][interval]"));
        assertEquals("o_sub", form.get("subscription_data[metadata][order_id]"));
        assertNull(form.get("payment_intent_data[metadata][order_id]"));
        assertEquals("m1", form.get("metadata[plan_id]"));
        assertEquals("m1", form.get("subscription_data[metadata][plan_id]"));
        assertThrows(IllegalArgumentException.class, () -> s.prepare(checkout("o_sub", 1, "", "week", "")));
        // 결제를 마친 구독 세션: payment_intent 없이 구독과 첫 인보이스가 있다
        reply.set("""
                {"id":"cs_test_2","object":"checkout.session","mode":"subscription","status":"complete","payment_status":"paid",
                 "client_reference_id":"o_sub","amount_total":999,"currency":"usd","payment_intent":null,"subscription":"sub_9","invoice":{"id":"in_9"},
                 "metadata":{"order_id":"o_sub","plan_id":"m1"}}""");
        Payment p = s.get("cs_test_2");
        assertEquals(PayState.PAID, p.state);
        assertEquals("sub_9", p.subscriptionId);
        assertEquals("in_9", p.invoiceId);
        assertEquals("o_sub", p.orderId);
        assertEquals("m1", p.planId);
    }

    @Test
    void 구독_웹훅() {
        StripePaymentProvider open = webhooks(List.of());
        for (String body : new String[] {
                "{\"id\":\"evt_3\",\"type\":\"invoice.paid\",\"data\":{\"object\":{\"object\":\"invoice\",\"id\":\"in_1\",\"subscription\":\"sub_1\"}}}",
                "{\"id\":\"evt_4\",\"type\":\"invoice.paid\",\"data\":{\"object\":{\"object\":\"invoice\",\"id\":\"in_1\",\"parent\":{\"subscription_details\":{\"subscription\":\"sub_1\"}}}}}",
                "{\"id\":\"evt_5\",\"type\":\"customer.subscription.updated\",\"data\":{\"object\":{\"object\":\"subscription\",\"id\":\"sub_1\"}}}"}) {
            PaymentHint hint = open.parseWebhook(new HttpHeaders(), body.getBytes(StandardCharsets.UTF_8));
            assertEquals("sub_1", hint.subscriptionId(), body);
            assertEquals("", hint.providerKey(), body);
        }
        // 구독과 상관없는 인보이스는 넘긴다
        assertEquals("", open.parseWebhook(new HttpHeaders(),
                "{\"id\":\"evt_6\",\"type\":\"invoice.paid\",\"data\":{\"object\":{\"object\":\"invoice\",\"id\":\"in_2\"}}}".getBytes()).subscriptionId());
    }

    @Test
    void 정산_내역() {
        PgFakeServer f = servers.serve(r -> {
            if (r.path().equals("/v1/checkout/sessions")) {
                assertEquals("pi_2", r.query().get("payment_intent"));
                return new PgFakeServer.Res(200, "{\"data\":[{\"id\":\"cs_2\",\"metadata\":{\"order_id\":\"o2\"}}]}");
            }
            if (r.query().get("starting_after") == null) {
                return new PgFakeServer.Res(200, """
                        {"has_more":true,"data":[
                         {"id":"txn_1","type":"charge","amount":1050,"fee":61,"net":989,"currency":"usd","created":1765000000,"available_on":1765400000,
                          "source":{"id":"ch_1","object":"charge","payment_intent":"pi_1","metadata":{"order_id":"o1"}}},
                         {"id":"txn_p","type":"payout","amount":-5000,"fee":0,"net":-5000,"currency":"usd","created":1765000100,"source":{"id":"po_1","object":"payout"}}]}""");
            }
            return new PgFakeServer.Res(200, """
                    {"has_more":false,"data":[
                     {"id":"txn_2","type":"refund","amount":-500,"fee":0,"net":-500,"currency":"usd","created":1765000200,
                      "source":{"id":"re_1","object":"refund","amount":700,"currency":"eur","payment_intent":"pi_2","metadata":{}}},
                     {"id":"txn_3","type":"adjustment","amount":-1050,"fee":1500,"net":-2550,"currency":"usd","created":1765000300,
                      "source":{"id":"dp_1","object":"dispute","payment_intent":"pi_1","metadata":{"order_id":"o1"}}}]}""");
        });
        IapSettler settler = new StripeSettler(stripe(f.url()));
        assertEquals("stripe", settler.route());
        assertEquals("sandbox", settler.env());
        List<IapSettler.Line> lines;
        try {
            lines = settler.settlements(Instant.parse("2026-11-30T15:00:00Z"), Instant.parse("2026-12-31T15:00:00Z"));
        } catch (Exception e) {
            throw new AssertionError(e);
        }
        assertEquals(3, lines.size(), "payout을 빼고 셋");
        assertTrue(f.seen.get(0).query().containsKey("created[gte]"));
        assertEquals("data.source", f.seen.get(0).query().get("expand[]"));
        assertEquals("txn_p", f.seen.get(1).query().get("starting_after"));
        IapSettler.Line pay = lines.get(0), refund = lines.get(1), dispute = lines.get(2);
        assertEquals(new IapSettler.Line(IapSettler.PAYMENT, "o1", "", "pi_1", 1050, 61, 989, "USD", "USD",
                Instant.ofEpochSecond(1765000000), Instant.ofEpochSecond(1765400000)), pay);
        assertEquals(IapSettler.CANCEL, refund.kind());
        assertEquals("o2", refund.orderId());
        assertEquals(700, refund.amount());
        assertEquals("EUR", refund.currency());
        assertEquals("USD", refund.netCurrency());
        assertEquals(-500, refund.net());
        assertNull(refund.payoutAt());
        assertEquals(IapSettler.DISPUTE, dispute.kind());
        assertEquals("o1", dispute.orderId());
        assertEquals(1500, dispute.fee());
    }
}
