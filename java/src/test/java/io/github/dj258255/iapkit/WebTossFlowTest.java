package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.system.CapturedOutput;
import org.springframework.boot.test.system.OutputCaptureExtension;
import org.springframework.http.HttpMethod;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 설정만으로 토스 어댑터가 붙고, 일반 결제와 정기 결제가 끝까지 도는지. 토스 대신 로컬 가짜 서버를 쓴다 */
@RequiresDb
@ExtendWith(OutputCaptureExtension.class)
@SpringBootTest(classes = TestApp.class, webEnvironment = SpringBootTest.WebEnvironment.MOCK,
        properties = {"iapkit.enabled=true", "iapkit.worker=false", "iapkit.modules=ledger,events,web", "spring.main.banner-mode=off",
                "iapkit.toss.secret-key=test_sk_flow_secret", "iapkit.billing-keys=k1:MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="})
@AutoConfigureMockMvc
class WebTossFlowTest {
    private static final ObjectMapper JSON = new ObjectMapper();
    private static final Map<String, String> PAYMENTS = new ConcurrentHashMap<>();
    private static final HttpServer STUB = stub();

    private static HttpServer stub() {
        try {
            HttpServer s = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
            s.createContext("/", x -> {
                String path = x.getRequestURI().getRawPath();
                JsonNode in = JSON.readTree(x.getRequestBody().readAllBytes());
                String reply = "{\"code\":\"NOT_FOUND_PAYMENT\"}";
                int status = 200;
                if (path.equals("/v1/payments/confirm")) {
                    reply = paid(in.path("paymentKey").asText(), in.path("orderId").asText(), in.path("amount").asLong());
                    PAYMENTS.put(in.path("paymentKey").asText(), reply);
                } else if (path.equals("/v1/billing/authorizations/issue")) {
                    reply = "{\"billingKey\":\"bk_flow_secret\",\"card\":{\"issuerCode\":\"61\",\"number\":\"43301234****1234\"}}";
                } else if (path.equals("/v1/billing/bk_flow_secret")) {
                    reply = paid("pk_bill_" + in.path("orderId").asText(), in.path("orderId").asText(), in.path("amount").asLong());
                } else if (path.startsWith("/v1/payments/") && PAYMENTS.containsKey(path.substring(13))) {
                    reply = PAYMENTS.get(path.substring(13));
                } else {
                    status = 404;
                }
                byte[] out = reply.getBytes(StandardCharsets.UTF_8);
                x.sendResponseHeaders(status, out.length);
                x.getResponseBody().write(out);
                x.close();
            });
            s.start();
            return s;
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }

    private static String paid(String key, String order, long amount) {
        return "{\"paymentKey\":\"" + key + "\",\"orderId\":\"" + order + "\",\"status\":\"DONE\",\"totalAmount\":" + amount
                + ",\"balanceAmount\":" + amount + ",\"currency\":\"KRW\",\"method\":\"카드\",\"approvedAt\":\"2026-12-18T10:00:00+09:00\"}";
    }

    @AfterAll
    static void stop() { STUB.stop(0); }

    @DynamicPropertySource
    static void props(DynamicPropertyRegistry r) throws Exception {
        TestDb.Schema s = TestDb.newSchema();
        r.add("spring.datasource.url", s::jdbcUrl);
        r.add("spring.datasource.username", s::user);
        r.add("spring.datasource.password", s::password);
        r.add("iapkit.toss.base-url", () -> "http://127.0.0.1:" + STUB.getAddress().getPort());
    }

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;

    private JsonNode call(int want, String path, Object body) throws Exception {
        var req = MockMvcRequestBuilders.request(body == null ? HttpMethod.GET : HttpMethod.POST, URI.create(path)).header("X-User", "7");
        if (body != null) req.contentType(MediaType.APPLICATION_JSON).content(JSON.writeValueAsBytes(body));
        var res = mvc.perform(req).andReturn().getResponse();
        String text = res.getContentAsString(StandardCharsets.UTF_8);
        assertEquals(want, res.getStatus(), text);
        return JSON.readTree(text);
    }

    @Test
    void 일반_결제와_정기_결제(CapturedOutput output) throws Exception {
        jdbc.update("INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('toss','item','product',NULL,1),('toss','plus','subscription','plus',NULL)");
        jdbc.update("INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('toss','plus','','month')");
        jdbc.update("INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('toss','item','KRW',4900),('toss','plus','KRW',9900)");

        JsonNode order = call(200, "/iap/web/checkout", Map.of("route", "toss", "productId", "item", "method", "card"));
        assertEquals("CARD", order.path("checkout").path("params").path("method").asText());
        String orderId = order.path("orderId").asText();
        JsonNode done = call(200, "/iap/web/confirm", Map.of("route", "toss", "orderId", orderId, "providerKey", "pk_flow_secret", "amount", 4900));
        assertEquals("granted", done.path("status").asText());
        assertEquals("sandbox", jdbc.queryForObject("SELECT env FROM iap_payments WHERE order_id=?", String.class, orderId));
        assertEquals(1, jdbc.queryForObject("SELECT count(*)::int FROM iap_purchases WHERE route='toss' AND transaction_id='pk_flow_secret'", Integer.class));

        JsonNode start = call(200, "/iap/web/billing/start", Map.of("route", "toss", "productId", "plus"));
        String ref = start.path("customerRef").asText();
        call(200, "/iap/web/billing/confirm", Map.of("route", "toss", "productId", "plus", "customerRef", ref,
                "params", Map.of("authKey", "auth_flow_secret", "customerKey", ref), "termsVersion", "1"));
        assertEquals("paid", jdbc.queryForObject("SELECT state FROM iap_subscriptions WHERE route='toss'", String.class));
        JsonNode list = call(200, "/iap/web/billing", null);
        assertEquals("1234", list.path("cards").get(0).path("cardLast4").asText());
        assertFalse(list.toString().contains("bk_flow_secret"));

        for (String secret : List.of("test_sk_flow_secret", "pk_flow_secret", "bk_flow_secret", "auth_flow_secret")) {
            assertFalse(output.getAll().contains(secret), "로그에 남았다: " + secret);
        }
    }
}
