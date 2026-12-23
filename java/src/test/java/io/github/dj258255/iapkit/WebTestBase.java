package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.pay.FakeBiller;
import io.github.dj258255.iapkit.pay.FakePaymentProvider;
import io.github.dj258255.iapkit.pay.FakeSubscriptionProvider;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicLong;
import org.junit.jupiter.api.BeforeEach;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Import;
import org.springframework.context.annotation.Primary;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.MvcResult;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 스토어 밖 결제 시험의 바탕. 가짜 공급자(toss: 일반 · 빌링키, stripe: 공급자 구독)와 실제 PostgreSQL을 쓴다 */
@RequiresDb
@SpringBootTest(classes = TestApp.class, webEnvironment = SpringBootTest.WebEnvironment.MOCK,
        properties = {"iapkit.enabled=true", "iapkit.worker=false", "iapkit.modules=ledger,events,web", "spring.main.banner-mode=off",
                "iapkit.billing-keys=k1:MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="})
@AutoConfigureMockMvc
@Import(WebTestBase.Providers.class)
abstract class WebTestBase {
    /** 2칸, 4900원 */
    static final String ITEM = "web.item";

    @TestConfiguration
    static class Providers {
        @Bean FakeBiller toss() { return new FakeBiller("toss"); }

        @Bean FakeSubscriptionProvider stripe() { return new FakeSubscriptionProvider("stripe"); }

        @Bean KeyedProvider kcp() { return new KeyedProvider(); }

        @Bean AckingProvider nicepay() { return new AckingProvider(); }

        @Bean CumulativeProvider inicis() { return new CumulativeProvider(); }

        @Bean @Primary IapRules webRules() {
            return IapRules.builder().targetRequired(true).validTarget(t -> t.matches("20[0-9]{2}")).cap(3).build();
        }

        @Bean IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }

        @Bean IapAdminName adminName() { return req -> req.getHeader("X-Admin-Name"); }
    }

    /** 결제 키가 승인 응답에서만 나오는 공급자(KCP) 흉내 */
    static class KeyedProvider extends FakePaymentProvider implements io.github.dj258255.iapkit.pay.ApprovalKeyed {
        KeyedProvider() { super("kcp"); }
    }

    /** 이니시스처럼 취소를 건별이 아니라 합계 하나로 주고, 멱등 키가 없는 공급자 */
    static class CumulativeProvider extends FakePaymentProvider {
        int sent;

        CumulativeProvider() { super("inicis"); }

        private static io.github.dj258255.iapkit.pay.Payment sum(io.github.dj258255.iapkit.pay.Payment p) {
            long n = p.canceled();
            p.cancels = new java.util.ArrayList<>();
            if (n > 0) p.cancels.add(new io.github.dj258255.iapkit.pay.PayCancel(p.providerKey + ":cancels", n, "", null, true));
            return p;
        }

        @Override public synchronized io.github.dj258255.iapkit.pay.Payment get(String key) { return sum(super.get(key)); }

        @Override public synchronized io.github.dj258255.iapkit.pay.Payment cancel(io.github.dj258255.iapkit.pay.CancelRequest r) {
            var cur = get(r.providerKey());
            // 키트가 모르는 취소가 있으면 보내지 않는다(어댑터의 alreadyApplied와 같은 판단)
            if (r.amount() > 0 && cur.balance < r.payment().amount - r.payment().canceled()) return cur;
            sent++;
            return sum(super.cancel(r));
        }
    }

    /** 웹훅 답 본문을 정하는 공급자(나이스 "OK") 흉내 */
    static class AckingProvider extends FakePaymentProvider implements io.github.dj258255.iapkit.pay.WebhookAcker {
        AckingProvider() { super("nicepay"); }

        @Override public Ack webhookAck() { return new Ack("text/html;charset=utf-8", "OK"); }
    }

    private static final AtomicLong USERS = new AtomicLong(1000);

    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired ObjectMapper json;
    @Autowired IapService service;
    @Autowired IapWorker worker;
    @Autowired FakeBiller toss;
    @Autowired FakeSubscriptionProvider stripe;
    @Autowired KeyedProvider kcp;
    @Autowired AckingProvider nicepay;
    @Autowired CumulativeProvider inicis;

    @DynamicPropertySource
    static void db(DynamicPropertyRegistry r) throws Exception {
        TestDb.Schema s = TestDb.newSchema();
        r.add("spring.datasource.url", s::jdbcUrl);
        r.add("spring.datasource.username", s::user);
        r.add("spring.datasource.password", s::password);
        r.add("spring.datasource.hikari.maximum-pool-size", () -> "20");
        r.add("spring.datasource.hikari.minimum-idle", () -> "2");
    }

    @BeforeEach
    void cleanWeb() {
        jdbc.execute("TRUNCATE iap_payment_cancels, iap_payments, iap_web_subscriptions, iap_billing_keys, iap_consents, iap_web_prices, iap_plans, iap_products, "
                + "iap_withdrawn_purchases, iap_withdrawn_subscriptions, iap_withdrawn_notices, iap_notices, iap_notifications, iap_purchases, iap_subscriptions, "
                + "iap_account_tokens, iap_reservations, iap_grants, iap_rate, users CASCADE");
        for (String route : List.of("toss", "kcp", "nicepay", "inicis")) {
            jdbc.update("INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES(?,?,'product',NULL,2)", route, ITEM);
            jdbc.update("INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES(?,?,'KRW',4900)", route, ITEM);
        }
        for (FakePaymentProvider p : new FakePaymentProvider[] {toss, stripe, kcp, nicepay, inicis}) p.reset();
        inicis.sent = 0;
    }

    record Resp(int status, Map<String, Object> body, MvcResult raw) {
        String code() {
            return body.get("error") instanceof Map<?, ?> e ? (String) e.get("code") : null;
        }

        String str(String key) { return (String) body.get(key); }
    }

    static Map<String, Object> map(Object... kv) {
        Map<String, Object> m = new LinkedHashMap<>();
        for (int i = 0; i < kv.length; i += 2) m.put((String) kv[i], kv[i + 1]);
        return m;
    }

    @SuppressWarnings("unchecked")
    private Resp send(org.springframework.test.web.servlet.request.MockHttpServletRequestBuilder req, Object body) throws Exception {
        if (body != null) req.contentType(MediaType.APPLICATION_JSON).content(body instanceof byte[] b ? b : json.writeValueAsBytes(body));
        MvcResult res = mvc.perform(req).andReturn();
        String text = res.getResponse().getContentAsString(java.nio.charset.StandardCharsets.UTF_8);
        Map<String, Object> out = text.startsWith("{") ? json.readValue(text, Map.class) : Map.of();
        return new Resp(res.getResponse().getStatus(), out, res);
    }

    Resp call(String method, String path, Long user, Object body) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), java.net.URI.create(path));
        if (user != null) req.header("X-User", Long.toString(user));
        return send(req, body);
    }

    Resp admin(String method, String path, Object body) throws Exception {
        return send(MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), java.net.URI.create(path)).header("X-Admin", "1"), body);
    }

    /** 사용자를 만든다(TestApp의 확인 함수가 처음 요청에 줄을 넣는다) */
    long user() throws Exception {
        long id = USERS.incrementAndGet();
        assertEquals(200, call("GET", "/iap/me", id, null).status());
        return id;
    }

    @SuppressWarnings("unchecked")
    static int units(Map<String, Object> body, int year) {
        Map<String, Object> m = (Map<String, Object>) body.get("unitsByTarget");
        Object v = m == null ? null : m.get(Integer.toString(year));
        return v == null ? 0 : ((Number) v).intValue();
    }

    int count(String sql, Object... args) {
        Integer n = jdbc.queryForObject("SELECT count(*)::int FROM " + sql, Integer.class, args);
        return n == null ? 0 : n;
    }

    String sql(String sql, Object... args) { return jdbc.queryForObject(sql, String.class, args); }

    void sweep() { worker.sweepOnce(); }

    /** 공급자 알림을 보낸다 */
    int notify(String route, Object... kv) throws Exception { return call("POST", "/iap/notifications/" + route, null, map(kv)).status(); }

    // ---- 결제 ----

    Resp checkout(long user, int year) throws Exception {
        return call("POST", "/iap/web/checkout", user, map("route", "toss", "productId", ITEM, "target", year == 0 ? "" : Integer.toString(year)));
    }

    Resp confirm(long user, String order, String key, Object amount) throws Exception {
        return call("POST", "/iap/web/confirm", user, map("route", "toss", "orderId", order, "providerKey", key, "amount", amount));
    }

    record Opened(String order, String key) {}

    /** 결제창을 열고 가짜 PG에서 사용자가 결제를 마친 것까지 만든다 */
    Opened open(long user, int year) throws Exception {
        Resp r = checkout(user, year);
        assertEquals(200, r.status(), () -> "checkout " + r.body());
        return new Opened(r.str("orderId"), toss.authorize(r.str("orderId"), 4900, "KRW"));
    }

    String payState(String order) { return sql("SELECT state FROM iap_payments WHERE order_id=?", order); }

    int ledgerRows(String key) { return count("iap_purchases WHERE transaction_id=?", key); }

    long payId(String order) { return jdbc.queryForObject("SELECT id FROM iap_payments WHERE order_id=?", Long.class, order); }

    void checkNow(String order) { jdbc.update("UPDATE iap_payments SET check_after=now() - interval '1 second' WHERE order_id=?", order); }
}
