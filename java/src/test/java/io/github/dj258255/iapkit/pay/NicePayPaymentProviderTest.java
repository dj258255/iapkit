package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.Env;
import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Instant;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.function.Function;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;

/** 나이스페이먼츠 어댑터(Go판 iap/nicepay_test.go의 사례). 서명의 고정 값은 Go판 niceHash로 계산했다 */
class NicePayPaymentProviderTest {
    private static final Clock NOW = Clock.fixed(Instant.parse("2026-12-19T01:00:00Z"), ZoneOffset.UTC);
    private static final String TID = "nictest00m0101";
    private static final String AUTH_SIGNATURE = "1108cd02e3b3f95043c85550e8de9f153ffe468ffde01b06c6496ec3af8f9d8a";
    private static final String APPROVE_SIGN = "b583659135c469f5a1261026d5ff92bc808d949a1b480466cebca09cdc93bcc5";
    private static final String CANCEL_ID = "ccfbcb318c2a2b616418f660315c6559c38cbfd73";
    private static final String CANCEL_SIGN = "b4b779b4c7f80804a0618114de5b67b67f56d8192cf84804dacb891c2d304c43";
    private static final String HOOK_SIGNATURE = "d981ea17af21a1f8b5695177bcb8bd4578fa37e16001047cb4172a92249ccbba";

    private FakePgServer server;

    @AfterEach
    void stop() {
        if (server != null) server.close();
    }

    private NicePayPaymentProvider nice(Function<FakePgServer.Req, FakePgServer.Res> reply) {
        server = new FakePgServer(reply);
        return new NicePayPaymentProvider(new NicePayPaymentProvider.Config("ck", "sk", true, "https://app.example/nice/return", server.url()), NOW);
    }

    private static String body(String status, long balance, String extra) {
        return """
                {"resultCode":"0000","resultMsg":"정상 처리되었습니다.","tid":"nictest00m0101","orderId":"o_abc","ediDate":"2026-12-19T10:00:00.000+0900",
                 "status":"%s","paidAt":"2026-12-19T10:00:01.000+0900","payMethod":"card","amount":4900,"balanceAmt":%d,
                 "currency":"KRW","buyerEmail":"a@b.c","card":{"cardNum":"1234****"}%s}""".formatted(status, balance, extra);
    }

    private static FakePgServer.Res ok(String body) { return new FakePgServer.Res(200, body); }

    private static ConfirmRequest confirm(String key, String order, long amount, Map<String, String> params) {
        return new ConfirmRequest(key, order, amount, "KRW", "i", params);
    }

    @Test
    void 결제창_값과_승인() {
        NicePayPaymentProvider n = nice(r -> ok(body("paid", 4900, "")));
        Checkout c = n.prepare(new CheckoutRequest("o_abc", 4900, "KRW", "책갈피", "p", CheckoutRequest.CARD, "", "", null));
        assertEquals("", c.providerKey());
        assertEquals(Map.of("clientId", "ck", "orderId", "o_abc", "amount", "4900", "goodsName", "책갈피", "returnUrl",
                "https://app.example/nice/return", "method", "card"), c.params());
        assertThrows(IllegalArgumentException.class, () -> n.prepare(new CheckoutRequest("o", 1, "USD", "n", "p", "", "", "", null)));
        assertThrows(UnsupportedMethodException.class,
                () -> n.prepare(new CheckoutRequest("o", 1, "KRW", "n", "p", CheckoutRequest.EASY_PAY, "", "", null)));
        assertEquals(Env.SANDBOX, n.env());

        assertEquals(AUTH_SIGNATURE, NicePayPaymentProvider.hash("atok", "ck", "4900", "sk"));
        Payment p = n.confirm(confirm(TID, "o_abc", 4900,
                Map.of("authToken", "atok", "signature", AUTH_SIGNATURE.toUpperCase(), "authResultCode", "0000")));
        assertEquals(PayState.PAID, p.state);
        assertEquals(4900, p.amount);
        assertEquals(4900, p.balance);
        assertEquals("o_abc", p.orderId);
        assertEquals(Instant.parse("2026-12-19T01:00:01Z"), p.approvedAt);
        FakePgServer.Req r = server.requests.get(0);
        assertEquals("POST /v1/payments/" + TID, r.method() + " " + r.path());
        assertEquals("2026-12-19T01:00:00Z", r.json().get("ediDate").asText());
        assertEquals(APPROVE_SIGN, r.json().get("signData").asText());
        assertEquals(4900, r.json().get("amount").asInt());
        assertEquals("Basic Y2s6c2s=", r.authorization());
        String raw = new String(p.raw, StandardCharsets.UTF_8);
        assertFalse(raw.contains("a@b.c") || raw.contains("1234****"), raw);

        // 금액을 바꾼 인증 결과(서명이 다른 금액으로 만들어짐)는 승인하지 않는다
        PaymentException changed = assertThrows(PaymentException.class, () -> n.confirm(confirm("t", "o_abc", 4900,
                Map.of("authToken", "atok", "signature", NicePayPaymentProvider.hash("atok", "ck", "100", "sk")))));
        assertTrue(changed.isFinal());
        assertEquals("BAD_AUTH_SIGNATURE", changed.code());
        PaymentException auth = assertThrows(PaymentException.class,
                () -> n.confirm(confirm("t", "o", 1, Map.of("authToken", "a", "authResultCode", "9999"))));
        assertEquals("AUTH_9999", auth.code());
        assertThrows(PaymentException.class, () -> n.confirm(confirm("", "o", 1, null)));
        assertEquals(1, server.requests.size());
        // 대조가 다시 부르면(결제창 값 없음) 조회만 한다
        assertEquals(PayState.PAID, n.confirm(confirm(TID, "o_abc", 4900, null)).state);
        assertEquals("GET", server.last().method());
    }

    @Test
    void 시간대가_있는_시계는_그_시간대로_ediDate를_쓴다() {
        server = new FakePgServer(r -> ok(body("paid", 4900, "")));
        new NicePayPaymentProvider(new NicePayPaymentProvider.Config("ck", "sk", true, "", server.url()), NOW.withZone(ZoneId.of("Asia/Seoul")))
                .confirm(confirm(TID, "o_abc", 4900, Map.of("authToken", "atok", "signature", AUTH_SIGNATURE)));
        assertEquals("2026-12-19T10:00:00+09:00", server.last().json().get("ediDate").asText());
    }

    @Test
    void 오류를_가른다() {
        record Case(int status, String body, Class<? extends RuntimeException> type) {}
        NicePayPaymentProvider n = nice(r -> ok(""));
        for (Case c : List.of(
                new Case(200, "{\"resultCode\":\"A123\",\"resultMsg\":\"한도초과\"}", PaymentException.class),
                new Case(500, "", PaymentUnknownException.class),
                new Case(429, "{\"resultCode\":\"A\"}", PaymentUnknownException.class),
                new Case(200, "not json", PaymentUnknownException.class),
                new Case(401, "{\"resultCode\":\"U104\"}", PaymentUnknownException.class),
                new Case(403, "{\"resultCode\":\"U104\"}", PaymentUnknownException.class),
                new Case(302, "{\"resultCode\":\"0000\"}", PaymentUnknownException.class),
                new Case(404, "{\"resultCode\":\"P001\",\"resultMsg\":\"없음\"}", PaymentNotFoundException.class))) {
            server.reply = r -> new FakePgServer.Res(c.status(), c.body());
            int before = server.requests.size();
            RuntimeException e = assertThrows(c.type(), () -> n.get("tid_SECRET"), c.status() + " " + c.body());
            assertFalse(e.getMessage().contains("SECRET") || e.getMessage().contains("한도"), e.getMessage());
            assertNull(e.getCause());
            assertEquals(before + 1, server.requests.size(), "리다이렉트를 따라가지 않는다");
            if (e instanceof PaymentException pe) assertTrue(pe.isFinal());
        }
        NicePayPaymentProvider down = new NicePayPaymentProvider(new NicePayPaymentProvider.Config("ck", "sk", true, "", "http://127.0.0.1:1"), NOW);
        PaymentUnknownException e = assertThrows(PaymentUnknownException.class, () -> down.get("tid_SECRET"));
        assertFalse(e.getMessage().contains("SECRET"), e.getMessage());
    }

    @Test
    void 주문_번호_조회는_오늘에_없으면_어제를_본다() {
        NicePayPaymentProvider n = nice(r -> ok(r.query().equals("orderDate=20261219") ? "{\"resultCode\":\"P001\",\"resultMsg\":\"없음\"}"
                : body("paid", 4900, "")));
        assertEquals(TID, n.getByOrder("o_abc").providerKey);
        assertEquals(2, server.requests.size());
        assertEquals("/v1/payments/find/o_abc", server.requests.get(0).path());
        assertEquals("orderDate=20261218", server.requests.get(1).query());
        server.reply = r -> r.query().equals("orderDate=20261219") ? new FakePgServer.Res(404, "{\"resultCode\":\"P001\"}") : ok(body("paid", 4900, ""));
        assertEquals(TID, n.getByOrder("o_abc").providerKey);
        server.reply = r -> ok("{\"resultCode\":\"P001\"}");
        assertThrows(PaymentNotFoundException.class, () -> n.getByOrder("o_abc"));
    }

    @Test
    void 취소와_해석() {
        AtomicBoolean canceled = new AtomicBoolean();
        NicePayPaymentProvider n = nice(r -> {
            if (r.path().endsWith("/cancel") && canceled.getAndSet(true)) return ok("{\"resultCode\":\"2015\",\"resultMsg\":\"이미 처리된 취소\"}");
            return ok(canceled.get() ? body("partialCancelled", 3900,
                    ",\"cancels\":[{\"tid\":\"c1\",\"amount\":1000,\"cancelledAt\":\"2026-12-19T11:00:00.000+0900\",\"reason\":\"r\"}]")
                    : body("paid", 4900, ""));
        });
        Payment known = new Payment();
        known.amount = 4900;
        CancelRequest req = new CancelRequest(TID, 1000, "KRW", "r", "cancel:7:auto", known);
        Payment p = n.cancel(req);
        assertEquals(PayState.PARTIAL_CANCELED, p.state);
        assertEquals(3900, p.balance);
        assertEquals(1, p.cancels.size());
        assertEquals(Instant.parse("2026-12-19T02:00:00Z"), p.cancels.get(0).at());
        FakePgServer.Req first = server.requests.get(0);
        assertEquals("/v1/payments/" + TID + "/cancel", first.path());
        assertEquals(1000, first.json().get("cancelAmt").asInt());
        assertEquals(CANCEL_ID, first.json().get("orderId").asText());
        assertEquals(CANCEL_SIGN, first.json().get("signData").asText());
        // 같은 취소를 다시 보내면 같은 orderId라 나이스가 받지 않는다 → 지금 상태(취소됨)를 준다
        assertEquals(PayState.PARTIAL_CANCELED, n.cancel(req).state);
        assertEquals(CANCEL_ID, server.requests.get(1).json().get("orderId").asText());
        // 전에 반영한 부분 취소만 있으면 이번 취소는 거절된 것이다. 사유는 글자 단위로 자른다
        known.cancels.add(new PayCancel("c1", 1000, "", null));
        assertThrows(PaymentException.class, () -> n.cancel(new CancelRequest(TID, 1000, "KRW", "가".repeat(40), "cancel:8", known)));
        assertEquals("가".repeat(33), server.requests.get(server.requests.size() - 2).json().get("reason").asText());
        PaymentException negative = assertThrows(PaymentException.class, () -> n.cancel(new CancelRequest("t", -1, "KRW", "", "", null)));
        assertTrue(negative.isFinal());

        Payment va = n.decode("""
                {"resultCode":"0000","tid":"t","orderId":"o","status":"ready","payMethod":"vbank","amount":10000,"paidAt":"0",
                 "vbank":{"vbankNumber":"123","vbankExpDate":"2026-12-20T23:59:59.000+0900"}}""".getBytes(StandardCharsets.UTF_8));
        assertEquals(PayState.WAITING_DEPOSIT, va.state);
        assertEquals(Instant.parse("2026-12-20T14:59:59Z"), va.depositDue);
        assertNull(va.approvedAt);
        assertFalse(new String(va.raw, StandardCharsets.UTF_8).contains("\"123\""));
        assertThrows(IllegalStateException.class, () -> n.decode("{\"status\":\"who\"}".getBytes(StandardCharsets.UTF_8)));
    }

    @Test
    void 긴_취소_사유는_100바이트에서_자른다() {
        NicePayPaymentProvider n = nice(r -> ok(body("cancelled", 0, "")));
        n.cancel(new CancelRequest(TID, 0, "KRW", "a".repeat(150), "k", null));
        assertEquals("a".repeat(100), server.last().json().get("reason").asText());
        assertNull(server.last().json().get("cancelAmt"));
    }

    @Test
    void 웹훅() {
        NicePayPaymentProvider n = new NicePayPaymentProvider(new NicePayPaymentProvider.Config("ck", "sk", false, "", null));
        assertEquals(Env.PRODUCTION, n.env());
        assertEquals("OK", n.webhookAck().body());
        assertTrue(n.webhookAck().contentType().startsWith("text/html"));
        String signed = body("paid", 4900, "").replace("\"status\"", "\"signature\":\"" + HOOK_SIGNATURE + "\",\"status\"");
        PaymentHint hint = n.parseWebhook(new HttpHeaders(), signed.getBytes(StandardCharsets.UTF_8));
        assertEquals(TID, hint.providerKey());
        assertEquals("o_abc", hint.orderId());
        assertEquals("paid", hint.kind());
        assertNotNull(hint.dedupId());
        assertTrue(hint.dedupId().startsWith("sha256:"));
        assertEquals("sha256:qRhGdKXCqAudP9DczFM3dxVs2nbdYJKHV-i_VY9mr6E", PgSupport.bodyDedup("{\"tid\":\"t\"}".getBytes(StandardCharsets.UTF_8)));
        assertThrows(BadSignatureException.class,
                () -> n.parseWebhook(new HttpHeaders(), signed.replace("\"amount\":4900", "\"amount\":49000").getBytes(StandardCharsets.UTF_8)));
        assertThrows(BadSignatureException.class, () -> n.parseWebhook(new HttpHeaders(), body("paid", 4900, "").getBytes(StandardCharsets.UTF_8)));
        assertThrows(BadWebhookException.class, () -> n.parseWebhook(new HttpHeaders(), "not json".getBytes(StandardCharsets.UTF_8)));
        assertThrows(BadWebhookException.class, () -> n.parseWebhook(new HttpHeaders(), "{}".getBytes(StandardCharsets.UTF_8)));
        assertFalse(new NicePayPaymentProvider.Config("ck", "SECRET", true, "", "").toString().contains("SECRET"));
    }
}
