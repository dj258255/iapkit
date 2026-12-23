package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.ZoneOffset;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;
import java.util.function.Consumer;
import java.util.function.Function;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.HttpHeaders;

/** KG이니시스 어댑터(Go판 iap/inicis_test.go의 사례). 서명의 고정 값은 Go판으로 계산했다. 결제 센터와 INIAPI를 한 가짜 서버가 흉내 낸다 */
class InicisPaymentProviderTest {
    private static final Clock NOW = Clock.fixed(Instant.parse("2026-12-19T01:00:00Z"), ZoneOffset.UTC); // KST 10:00
    private static final String TS = "1797642000000";
    private static final String WINDOW_SIGNATURE = "8edbaa6ce0b81bbe0c1be9256b2d8b4cf085389edb08e90861cb3df70ad48d9e";
    private static final String WINDOW_VERIFICATION = "ff5bf29e68c9e1dad2b60287a70a2deaeaf3109484ce2f02a7b215247a640f04";
    private static final String MKEY = "05078eb589d52ccfd215ff727f49a6c476ead9e920820353fa2b20c8a085c633";
    private static final String AUTH_SIGNATURE = "0606bd0316ac97e61bdef5e7a440a40d4af477db56db47434994f71e93d768dc";
    private static final String AUTH_VERIFICATION = "fb9e2b6c19d7e73b34dbdec4189aaa5faac56f02a13c80ff00301e345d12fe2b";
    private static final String INQUIRY_HASH =
            "c4d4f1d4437cd58456311fb1742c4aa5100898fdb43f3d702e47e6d0ad621b20b8787bb3b89ed5e88fd61899e09efb6e3890f83eea12b2c1b64c3b82836fa3a0";
    private static final String PARTIAL_HASH =
            "afc464fa5263f1253d6a251ecd998f55c23cc5b540ffa2738b3a17033ff7c3e4adc6ad073f6c64d3cc237e138b57f0f399d50efe28f9b9a82e8930cb3ab5a420";
    private static final String ESCAPED_HASH =
            "207b51db0f978929b605d35850cd3cb572401f8f046f68a16f7d2ac68c1384a9abd4faad8ec95b65471b81b88dd5ed971cff9afb5088aeec28b72b8b8dc6d0da";

    private FakePgServer server;
    private Function<FakePgServer.Req, FakePgServer.Res> approve, netCancel, api;

    @AfterEach
    void stop() {
        if (server != null) server.close();
    }

    private InicisPaymentProvider inicis() { return inicis(Duration.ofSeconds(10)); }

    private InicisPaymentProvider inicis(Duration timeout) {
        server = new FakePgServer(r -> switch (r.path()) {
            case "/api/payAuth" -> approve.apply(r);
            case "/api/netCancel" -> netCancel.apply(r);
            default -> api.apply(r);
        });
        // 시험 서버는 http 127.0.0.1이라 도메인 검사는 따로 시험하고 여기서는 시험 서버 주소만 받는다
        String authority = server.url().substring("http://".length());
        return new InicisPaymentProvider(new InicisPaymentProvider.Config("INIpayTest", "test-sign-key", "test-api-key", "10.0.0.1", true,
                "https://app.example/inicis/return", "", server.url()), NOW, timeout, (u, idc) -> authority.equals(u.getRawAuthority()));
    }

    private static FakePgServer.Res res(int status, String body) { return new FakePgServer.Res(status, body); }

    private static FakePgServer.Res ok(String body) { return res(200, body); }

    private static String approval(String oid, long price, String method) {
        return """
                {"resultCode":"0000","resultMsg":"성공","tid":"StdpayCARDINIpayTest20261219100001","MOID":"%s","TotPrice":"%d",
                 "payMethod":"%s","applDate":"20261219","applTime":"100001","buyerEmail":"a@b.c","CARD_Num":"1234****",
                 "VACT_Date":"20261226","VACT_Time":"235959"}""".formatted(oid, price, method);
    }

    private static String inquiry(String status, long price, long available) {
        return """
                {"resultCode":"SUCCESS","resultMsg":"ok","tid":"TID1","oid":"o_abc","transactionStatus":"%s","price":"%d",
                 "availablePartCancelPrice":"%d","paymethod":"Card","approvedDate":"20261219","approvedTime":"100001",
                 "cardInfo":{"cardNumber":"1234****"}}""".formatted(status, price, available);
    }

    private Map<String, String> authParams() {
        Map<String, String> m = new LinkedHashMap<>();
        m.put("resultCode", "0000");
        m.put("mid", "INIpayTest");
        m.put("orderNumber", "o_abc");
        m.put("authToken", "tok123");
        m.put("idc_name", "stg");
        m.put("authUrl", server.url() + "/api/payAuth");
        m.put("netCancelUrl", server.url() + "/api/netCancel");
        return m;
    }

    private static ConfirmRequest confirm(String key, Map<String, String> params) {
        return new ConfirmRequest(key, "o_abc", 4900, "KRW", "i", params);
    }

    private static CheckoutRequest checkout(long amount, String currency, String method) {
        return new CheckoutRequest("o_abc", amount, currency, "책갈피", "p", method, "", "", null);
    }

    private static List<String> paths(FakePgServer s) { return s.requests.stream().map(FakePgServer.Req::path).toList(); }

    @Test
    void 결제창_서명() {
        InicisPaymentProvider n = inicis();
        Checkout c = n.prepare(checkout(4900, "KRW", CheckoutRequest.CARD));
        Map<String, String> p = c.params();
        assertEquals("", c.providerKey());
        Map.of("timestamp", TS, "mid", "INIpayTest", "price", "4900", "oid", "o_abc", "gopaymethod", "Card", "currency", "WON",
                "returnUrl", "https://app.example/inicis/return", "acceptmethod", "centerCd(Y)").forEach((k, v) -> assertEquals(v, p.get(k), k));
        assertEquals(WINDOW_SIGNATURE, p.get("signature"));
        assertEquals(WINDOW_VERIFICATION, p.get("verification"));
        assertEquals(MKEY, p.get("mKey"));
        assertNull(p.get("closeUrl"));
        assertTrue(p.values().stream().noneMatch(v -> v.contains("test-sign-key")), "signKey leaked");
        assertTrue(p.get("stdjsUrl").startsWith("https://stgstdpay.inicis.com/"));
        assertThrows(IllegalArgumentException.class, () -> n.prepare(checkout(1, "USD", "")));
        assertThrows(IllegalArgumentException.class, () -> n.prepare(checkout(0, "KRW", "")));
        assertThrows(UnsupportedMethodException.class, () -> n.prepare(checkout(1, "KRW", CheckoutRequest.EASY_PAY)));
        assertEquals(0, server.requests.size());
    }

    @Test
    void 승인() {
        InicisPaymentProvider n = inicis();
        approve = r -> ok(approval("o_abc", 4900, "Card"));
        Payment p = n.confirm(confirm("", authParams()));
        assertEquals(PayState.PAID, p.state);
        assertFalse(p.providerKey.isEmpty());
        assertEquals(4900, p.amount);
        assertEquals("o_abc", p.orderId);
        assertEquals(4900, p.balance);
        assertEquals(Instant.parse("2026-12-19T01:00:01Z"), p.approvedAt);
        String raw = new String(p.raw, StandardCharsets.UTF_8);
        assertFalse(raw.contains("a@b.c") || raw.contains("1234****"), raw);
        Map<String, String> form = server.requests.get(0).form();
        assertEquals(Map.of("mid", "INIpayTest", "authToken", "tok123", "timestamp", TS, "signature", AUTH_SIGNATURE, "verification",
                AUTH_VERIFICATION, "charset", "UTF-8", "format", "JSON", "price", "4900"), form);
        assertEquals(1, server.requests.size(), "망취소를 부르면 안 된다");
    }

    @Test
    void 가상_계좌_승인은_입금_대기다() {
        InicisPaymentProvider n = inicis();
        approve = r -> ok(approval("o_abc", 4900, "VBank"));
        Payment p = n.confirm(confirm("", authParams()));
        assertEquals(PayState.WAITING_DEPOSIT, p.state);
        assertEquals(Instant.parse("2026-12-26T14:59:59Z"), p.depositDue);
    }

    @Test
    void 승인_거절() {
        InicisPaymentProvider n = inicis();
        approve = r -> ok("{\"resultCode\":\"V012\",\"resultMsg\":\"카드 한도 초과\"}");
        PaymentException e = assertThrows(PaymentException.class, () -> n.confirm(confirm("", authParams())));
        assertTrue(e.isFinal());
        assertEquals("V012", e.code());
        assertFalse(e.getMessage().contains("한도") || e.getMessage().contains("tok123"), e.getMessage());
        assertEquals(1, server.requests.size(), "확정 거절에는 망취소를 부르지 않는다");
        // 인증 단계 실패, 상점·주문 불일치는 이니시스를 부르지 않는다
        for (Consumer<Map<String, String>> change : List.<Consumer<Map<String, String>>>of(
                m -> m.put("resultCode", "01"), m -> m.put("mid", "OTHER"), m -> m.put("orderNumber", "o_other"), m -> m.remove("resultCode"))) {
            Map<String, String> p = authParams();
            change.accept(p);
            assertTrue(assertThrows(PaymentException.class, () -> n.confirm(confirm("", p))).isFinal(), p.toString());
        }
        assertThrows(PaymentException.class, () -> n.confirm(new ConfirmRequest("", "o_abc", 0, "KRW", "i", authParams())));
        assertThrows(PaymentException.class, () -> n.confirm(new ConfirmRequest("", "o_abc", 1, "USD", "i", authParams())));
        assertEquals(1, server.requests.size());
    }

    private static InicisPaymentProvider offline(boolean sandbox) {
        return new InicisPaymentProvider(new InicisPaymentProvider.Config("INIpayTest", "k", "", "", sandbox, "", "", "http://127.0.0.1:1"));
    }

    @Test
    void 승인_주소는_이니시스_결제_센터만() {
        InicisPaymentProvider n = offline(true);
        Map<String, String> base = Map.of("resultCode", "0000", "authToken", "tok", "idc_name", "stg",
                "authUrl", "https://stgstdpay.inicis.com/api/payAuth", "netCancelUrl", "https://stgstdpay.inicis.com/api/netCancel");
        Map<String, Consumer<Map<String, String>>> cases = new LinkedHashMap<>();
        cases.put("evil host", m -> m.put("authUrl", "https://evil.example/api/payAuth"));
        cases.put("suffix trick", m -> m.put("authUrl", "https://stgstdpay.inicis.com.evil.example/api/payAuth"));
        cases.put("userinfo", m -> m.put("authUrl", "https://stgstdpay.inicis.com@evil.example/api/payAuth"));
        cases.put("backslash", m -> m.put("authUrl", "https://evil.example\\@stgstdpay.inicis.com/api/payAuth"));
        cases.put("http", m -> m.put("authUrl", "http://stgstdpay.inicis.com/api/payAuth"));
        cases.put("production in sandbox", m -> {
            m.put("authUrl", "https://fcstdpay.inicis.com/api/payAuth");
            m.put("idc_name", "fc");
        });
        cases.put("idc mismatch", m -> m.put("idc_name", "ks"));
        cases.put("port", m -> m.put("authUrl", "https://stgstdpay.inicis.com:8443/api/payAuth"));
        cases.put("empty", m -> m.remove("authUrl"));
        cases.put("other path", m -> m.put("authUrl", "https://stgstdpay.inicis.com/stdjs/INIStdPay.js"));
        cases.put("dot path", m -> m.put("authUrl", "https://stgstdpay.inicis.com/api/x/../payAuth"));
        cases.put("query", m -> m.put("authUrl", "https://stgstdpay.inicis.com/api/payAuth?price=1"));
        cases.put("empty query", m -> m.put("authUrl", "https://stgstdpay.inicis.com/api/payAuth?"));
        cases.put("fragment", m -> m.put("authUrl", "https://stgstdpay.inicis.com/api/payAuth#x"));
        cases.forEach((name, change) -> {
            Map<String, String> p = new LinkedHashMap<>(base);
            change.accept(p);
            PaymentException e = assertThrows(PaymentException.class, () -> n.confirm(new ConfirmRequest("", "o", 100, "KRW", "i", p)), name);
            assertEquals("BAD_AUTH_URL", e.code(), name);
        });
        assertNotNull(n.checkUrl("https://stgstdpay.inicis.com:443/api/payAuth", "stg", "/api/payAuth"));
        // 운영 설정은 운영 센터만, 스테이징은 받지 않는다
        InicisPaymentProvider prod = offline(false);
        assertNotNull(prod.checkUrl("https://fcstdpay.inicis.com/api/payAuth", "", "/api/payAuth"));
        assertNotNull(prod.checkUrl("https://ksstdpay.inicis.com/api/payAuth", "", "/api/payAuth"));
        assertNull(prod.checkUrl("https://stgstdpay.inicis.com/api/payAuth", "", "/api/payAuth"));
    }

    @Test
    void 결과를_모르거나_주문과_다르면_망취소한다() {
        for (FakePgServer.Res bad : List.of(res(502, ""), res(302, ""), ok("<html>oops</html>"), ok("{\"resultCode\":\"0000\",\"resultMsg\":\"ok\"}"),
                ok(approval("o_abc", 100, "Card")))) {
            stop();
            InicisPaymentProvider n = inicis();
            approve = r -> bad;
            netCancel = r -> ok("{\"resultCode\":\"0000\",\"resultMsg\":\"망취소 성공\"}");
            PaymentException e = assertThrows(PaymentException.class, () -> n.confirm(confirm("", authParams())), bad.status() + " " + bad.body());
            assertTrue(e.isFinal(), "망취소가 됐으면 확정 실패여야 한다");
            assertEquals(bad.body().contains("MOID") ? "MISMATCH" : "NET_CANCELED", e.code());
            assertEquals(List.of("/api/payAuth", "/api/netCancel"), paths(server));
            Map<String, String> form = server.requests.get(1).form();
            assertEquals("tok123", form.get("authToken"));
            assertEquals(AUTH_SIGNATURE, form.get("signature"));
            assertEquals(AUTH_VERIFICATION, form.get("verification"));
            assertNull(form.get("price"));
        }
    }

    @Test
    void 이미_지급한_다른_주문의_authToken으로_망취소하지_않는다() {
        InicisPaymentProvider n = inicis();
        approve = r -> ok(approval("o_paid_before", 4900, "Card"));
        PaymentException e = assertThrows(PaymentException.class, () -> n.confirm(confirm("", authParams())));
        assertEquals("BAD_ORDER", e.code());
        assertEquals(List.of("/api/payAuth"), paths(server));
    }

    @Test
    void 답을_놓친_부분_취소를_다시_눌러도_두_번_나가지_않는다() {
        InicisPaymentProvider n = inicis();
        int[] state = {4900, 0, 1}; // 남은 금액, 취소 횟수, 조회도 실패하는지
        api = r -> {
            if (r.path().equals("/v2/pg/partialRefund")) {
                state[0] -= 1000;
                state[1]++;
                return res(500, "");
            }
            if (state[2] == 1 && state[1] == 1) return res(500, "");
            return ok(inquiry(state[0] < 4900 ? "PART_CANCEL" : "APPROVAL", 4900, state[0]));
        };
        Payment known = new Payment();
        known.amount = 4900;
        CancelRequest req = new CancelRequest("TID1", 1000, "KRW", "r", "k", known);
        assertThrows(PaymentUnknownException.class, () -> n.cancel(req));
        state[2] = 0;
        assertEquals(3900, n.cancel(req).balance);
        assertEquals(1, state[1]);
        // 키트가 그 취소를 반영한 뒤의 새 부분 취소는 나간다
        known.cancels.add(new PayCancel("c", 1000, "", null));
        n.cancel(req);
        assertEquals(2, state[1]);
        assertThrows(PaymentException.class, () -> n.cancel(new CancelRequest("TID1", 5000, "KRW", "r", "k", null)));
        assertEquals(2, state[1]);
    }

    /** 부른 스레드가 인터럽트돼도(키트의 제한 시간) 망취소는 끝까지 나간다 */
    @Test
    void 인터럽트_뒤에도_망취소한다() {
        InicisPaymentProvider n = inicis();
        Thread caller = Thread.currentThread();
        approve = r -> {
            caller.interrupt();
            FakePgServer.sleep(300);
            return res(504, "");
        };
        netCancel = r -> {
            FakePgServer.sleep(100);
            return ok("{\"resultCode\":\"0000\"}");
        };
        try {
            PaymentException e = assertThrows(PaymentException.class, () -> n.confirm(confirm("", authParams())));
            assertTrue(e.isFinal());
            assertTrue(Thread.currentThread().isInterrupted(), "인터럽트 표시를 되돌린다");
        } finally {
            Thread.interrupted();
        }
        // 망취소를 기다리는 중의 인터럽트도 견딘다
        approve = r -> res(504, "");
        netCancel = r -> {
            caller.interrupt();
            FakePgServer.sleep(300);
            return ok("{\"resultCode\":\"0000\"}");
        };
        try {
            assertEquals("NET_CANCELED", assertThrows(PaymentException.class, () -> n.confirm(confirm("", authParams()))).code());
        } finally {
            Thread.interrupted();
        }
        // 앱이 보낸 결제 번호와 authToken은 같이 받지 않는다
        int before = server.requests.size();
        assertTrue(assertThrows(PaymentException.class, () -> n.confirm(confirm("남의번호", authParams()))).isFinal());
        assertEquals(before, server.requests.size());
    }

    @Test
    void 망취소를_확인하지_못하면_결과_모름() {
        InicisPaymentProvider n = inicis();
        approve = r -> res(504, "");
        netCancel = r -> res(500, "");
        assertThrows(PaymentUnknownException.class, () -> n.confirm(confirm("", authParams())));
        // 망취소가 "실패"로 답해도(승인이 없었는지 이미 취소됐는지 모른다) 결과 모름이다
        netCancel = r -> ok("{\"resultCode\":\"9999\",\"resultMsg\":\"no tx\"}");
        PaymentUnknownException e = assertThrows(PaymentUnknownException.class, () -> n.confirm(confirm("", authParams())));
        assertFalse(e.getMessage().contains("tok123") || e.getMessage().contains("no tx"), e.getMessage());
        // 망취소 주소가 없거나 틀리면 부르지 않고 결과 모름이다
        for (String url : new String[] {null, "https://evil.example/api/netCancel"}) {
            Map<String, String> p = authParams();
            if (url == null) p.remove("netCancelUrl");
            else p.put("netCancelUrl", url);
            int before = server.requests.size();
            assertThrows(PaymentUnknownException.class, () -> n.confirm(confirm("", p)));
            assertEquals(before + 1, server.requests.size());
        }
    }

    @Test
    void 승인_시간_초과_뒤_망취소() {
        InicisPaymentProvider n = inicis(Duration.ofMillis(500));
        approve = r -> {
            FakePgServer.sleep(1500);
            return ok("");
        };
        netCancel = r -> ok("{\"resultCode\":\"0000\"}");
        assertTrue(assertThrows(PaymentException.class, () -> n.confirm(confirm("", authParams()))).isFinal());
    }

    @Test
    void 조회() {
        InicisPaymentProvider n = inicis();
        api = r -> ok(inquiry("PART_CANCEL", 4900, 1900));
        Payment p = n.get("TID1");
        assertEquals(PayState.PARTIAL_CANCELED, p.state);
        assertEquals(4900, p.amount);
        assertEquals(1900, p.balance);
        assertEquals(3000, p.canceled());
        assertEquals("o_abc", p.orderId);
        assertEquals("TID1:cancels", p.cancels.get(0).key());
        assertFalse(new String(p.raw, StandardCharsets.UTF_8).contains("cardInfo"));
        FakePgServer.Req call = server.requests.get(0);
        assertEquals("/v2/pg/inquiry", call.path());
        assertEquals("{\"clientIp\":\"10.0.0.1\",\"data\":{\"tid\":\"TID1\"},\"hashData\":\"" + INQUIRY_HASH
                + "\",\"mid\":\"INIpayTest\",\"timestamp\":\"20261219100000\",\"type\":\"inquiry\"}", call.body());
        n.getByOrder("o_abc");
        assertEquals("o_abc", server.last().json().get("data").get("oid").asText());
        Map.of("APPROVAL", PayState.PAID, "CANCEL", PayState.CANCELED, "NON_DEPOSIT", PayState.WAITING_DEPOSIT, "DEPOSIT_COMPLETED",
                PayState.PAID, "DEPOSIT_CANCELED", PayState.CANCELED, "WAITING_FOR_REFUND", PayState.CANCELED, "REFUND_COMPLETED",
                PayState.CANCELED).forEach((status, want) -> {
            api = r -> ok(inquiry(status, 4900, 4900));
            assertEquals(want, n.get("TID1").state, status);
        });
        api = r -> ok(inquiry("WHAT", 4900, 4900));
        assertThrows(IllegalStateException.class, () -> n.get("TID1"));
        // 조회 실패는 실패로 닫지 않는다
        for (FakePgServer.Res bad : List.of(ok("{\"resultCode\":\"E001\",\"resultMsg\":\"no\"}"), res(503, ""), res(401, ""), res(302, ""))) {
            api = r -> bad;
            PaymentUnknownException e = assertThrows(PaymentUnknownException.class, () -> n.get("TID_SECRET"));
            assertFalse(e.getMessage().contains("SECRET"), e.getMessage());
        }
        // 키가 없으면 INIAPI를 부르지 않는다
        assertThrows(IllegalStateException.class, () -> offline(true).get("T"));
    }

    @Test
    void 해시한_글자를_그대로_보낸다() {
        InicisPaymentProvider n = inicis();
        api = r -> ok(r.path().endsWith("inquiry") ? inquiry("APPROVAL", 4900, 4900) : "{\"resultCode\":\"00\"}");
        String reason = "a<b>&\"\\\n\t\b\f\r\u0001\u001f\u2028é";
        n.cancel(new CancelRequest("T", 0, "KRW", reason, "k", null));
        String body = server.requests.get(1).body();
        assertTrue(body.contains("\"data\":{\"tid\":\"T\",\"msg\":\"a<b>&\\\"\\\\\\n\\t\\b\\f\\r\\u0001\\u001f\\u2028é\"}"), body);
        assertEquals(ESCAPED_HASH, server.requests.get(1).json().get("hashData").asText());
    }

    @Test
    void 취소() {
        InicisPaymentProvider n = inicis();
        long[] balance = {4900};
        api = r -> switch (r.path()) {
            case "/v2/pg/inquiry" -> ok(inquiry(balance[0] == 0 ? "CANCEL" : balance[0] < 4900 ? "PART_CANCEL" : "APPROVAL", 4900, balance[0]));
            case "/v2/pg/partialRefund" -> {
                balance[0] = 1900;
                yield ok("{\"resultCode\":\"00\",\"resultMsg\":\"ok\"}");
            }
            default -> {
                balance[0] = 0;
                yield ok("{\"resultCode\":\"00\",\"resultMsg\":\"ok\"}");
            }
        };
        Payment p = n.cancel(new CancelRequest("TID1", 3000, "KRW", "고객 요청", "k1", null));
        assertEquals(PayState.PARTIAL_CANCELED, p.state);
        assertEquals(1900, p.balance);
        FakePgServer.Req partial = server.requests.get(1);
        assertEquals("/v2/pg/partialRefund", partial.path());
        assertTrue(partial.body().contains("\"data\":{\"tid\":\"TID1\",\"msg\":\"고객 요청\",\"price\":\"3000\",\"confirmPrice\":\"1900\",\"currency\":\"WON\"}"),
                partial.body());
        assertEquals(PARTIAL_HASH, partial.json().get("hashData").asText());
        p = n.cancel(new CancelRequest("TID1", 0, "KRW", "", "k2", null));
        assertEquals(PayState.CANCELED, p.state);
        assertEquals(0, p.balance);
        // 이미 취소된 결제를 다시 취소하면 부르지 않고 지금 상태를 준다
        int calls = server.requests.size();
        assertEquals(PayState.CANCELED, n.cancel(new CancelRequest("TID1", 0, "KRW", "", "k3", null)).state);
        assertEquals(calls + 1, server.requests.size());
        assertThrows(PaymentException.class, () -> n.cancel(new CancelRequest("TID1", -1, "KRW", "", "", null)));
    }

    @Test
    void 긴_취소_사유는_80바이트_안에서_글자를_지켜_자른다() {
        InicisPaymentProvider n = inicis();
        api = r -> ok(r.path().endsWith("inquiry") ? inquiry("APPROVAL", 4900, 4900) : "{\"resultCode\":\"00\"}");
        n.cancel(new CancelRequest("T", 0, "KRW", "가".repeat(40), "k", null));
        assertEquals("가".repeat(26), server.requests.get(1).json().get("data").get("msg").asText());
    }

    @Test
    void 취소_거절과_결과_모름() {
        InicisPaymentProvider n = inicis();
        String[] mode = {"reject"};
        long[] balance = {4900};
        api = r -> {
            if (r.path().equals("/v2/pg/inquiry")) return ok(inquiry("APPROVAL", 4900, balance[0]));
            return switch (mode[0]) {
                case "reject" -> ok("{\"resultCode\":\"01\",\"resultMsg\":\"취소 불가\",\"detailResultCode\":\"X\"}");
                case "5xx-applied" -> { // 처리는 됐는데 답이 5xx
                    balance[0] = 0;
                    yield res(500, "");
                }
                default -> res(500, "");
            };
        };
        CancelRequest req = new CancelRequest("TID1", 0, "KRW", "", "k", null);
        PaymentException e = assertThrows(PaymentException.class, () -> n.cancel(req));
        assertTrue(e.isFinal());
        assertEquals("01", e.code());
        mode[0] = "5xx-lost";
        assertThrows(PaymentUnknownException.class, () -> n.cancel(req));
        mode[0] = "5xx-applied";
        assertEquals(0, n.cancel(req).balance);
    }

    @Test
    void 가상_계좌는_여기서_취소하지_않는다() {
        InicisPaymentProvider n = inicis();
        api = r -> ok(inquiry("NON_DEPOSIT", 4900, 4900));
        assertEquals("VBANK_REFUND_UNSUPPORTED",
                assertThrows(PaymentException.class, () -> n.cancel(new CancelRequest("TID1", 0, "KRW", "", "k", null))).code());
        assertEquals(1, server.requests.size());
    }

    @Test
    void 토큰이_없으면_조회만_한다() {
        InicisPaymentProvider n = inicis();
        api = r -> ok(inquiry("APPROVAL", 4900, 4900));
        assertEquals(PayState.PAID, n.confirm(confirm("", null)).state);
        assertEquals("o_abc", server.last().json().get("data").get("oid").asText());
        n.confirm(confirm("TID1", Map.of()));
        assertEquals("TID1", server.last().json().get("data").get("tid").asText());
        assertEquals(List.of("/v2/pg/inquiry", "/v2/pg/inquiry"), paths(server));
    }

    private static PaymentHint hook(InicisPaymentProvider n, String body) {
        return n.parseWebhook(new HttpHeaders(), body.getBytes(StandardCharsets.UTF_8));
    }

    @Test
    void 웹훅() {
        InicisPaymentProvider n = offline(true);
        assertEquals("OK", n.webhookAck().body());
        assertTrue(n.webhookAck().contentType().startsWith("text/plain"));
        PaymentHint h = hook(n, "P_STATUS=02&P_TID=INIVBANK1&P_TYPE=VBANK&P_MID=INIpayTest&P_OID=o_abc&P_AMT=4900&P_UNAME=%ED%99%8D");
        assertEquals("INIVBANK1", h.providerKey());
        assertEquals("o_abc", h.orderId());
        assertEquals("P_STATUS_02", h.kind());
        assertTrue(h.dedupId().startsWith("sha256:"));
        h = hook(n, "no_tid=T9&no_oid=o_abc&id_merchant=INIpayTest&amt_input=4900");
        assertEquals("", h.providerKey());
        assertEquals("o_abc", h.orderId());
        for (String bad : new String[] {"P_OID=o&P_MID=OTHER", "no_oid=o&id_merchant=OTHER", "x=1", "P_OID=%zz", "a=1;b=2"}) {
            assertThrows(BadWebhookException.class, () -> hook(n, bad), bad);
        }
    }
}
