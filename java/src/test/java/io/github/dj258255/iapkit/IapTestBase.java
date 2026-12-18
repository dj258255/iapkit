package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.store.FakeIapStore;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.Map;
import org.junit.jupiter.api.BeforeEach;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.MvcResult;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 시험 클래스마다 스키마를 따로 만들고, 시험마다 사용자와 거래를 비운다(상품 목록은 둔다) */
@RequiresDb
@SpringBootTest(classes = TestApp.class, webEnvironment = SpringBootTest.WebEnvironment.MOCK,
        properties = {"iapkit.enabled=true", "iapkit.worker=false", "iapkit.modules=ledger,events,web", "spring.main.banner-mode=off"})
@AutoConfigureMockMvc
abstract class IapTestBase {
    @Autowired protected MockMvc mvc;
    @Autowired protected JdbcTemplate jdbc;
    @Autowired protected ObjectMapper json;
    @Autowired protected FakeIapStore appleStore;
    @Autowired protected FakeIapStore.Refundable googleStore;
    @Autowired protected IapLedger ledger;
    @Autowired protected IapService service;

    @DynamicPropertySource
    static void db(DynamicPropertyRegistry r) throws Exception {
        TestDb.Schema s = TestDb.newSchema();
        r.add("spring.datasource.url", s::jdbcUrl);
        r.add("spring.datasource.username", s::user);
        r.add("spring.datasource.password", s::password);
        r.add("spring.datasource.hikari.maximum-pool-size", () -> "20");
        // 시험 클래스마다 컨텍스트가 하나씩 남아 있으므로, 놀고 있는 연결을 20개씩 쥐지 않게 한다(시험 DB의 접속 한도는 기본 100)
        r.add("spring.datasource.hikari.minimum-idle", () -> "2");
    }

    @BeforeEach
    void clean() {
        jdbc.execute("TRUNCATE iap_withdrawn_purchases, iap_withdrawn_subscriptions, iap_withdrawn_notices, iap_notices, iap_notifications, iap_purchases, iap_subscriptions, iap_account_tokens, iap_reservations, app_grant_log, app_wallet, users CASCADE");
        appleStore.purchases.clear();
        appleStore.confirmed.clear();
        appleStore.lookupError = null;
        appleStore.confirmError = null;
        appleStore.loseRace = false;
        googleStore.loseRace = false;
        appleStore.delay = java.time.Duration.ZERO;
        googleStore.purchases.clear();
        googleStore.confirmed.clear();
        googleStore.refunded.clear();
        googleStore.refundError = null;
    }

    /** 요청을 보내고 (상태, 본문 JSON)을 돌려준다 */
    protected record Resp(int status, Map<String, Object> body, MvcResult raw) {}

    @SuppressWarnings("unchecked")
    protected Resp call(String method, String path, String user, Object body) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), path);
        if (user != null) req.header("X-User", user);
        if (body != null) req.contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsBytes(body));
        MvcResult res = mvc.perform(req).andReturn();
        String text = res.getResponse().getContentAsString();
        Map<String, Object> out = text.isEmpty() ? Map.of() : json.readValue(text, Map.class);
        return new Resp(res.getResponse().getStatus(), out, res);
    }

    protected Resp submit(String user, String route, String productId, String proof, Map<String, Object> extra) throws Exception {
        var body = new java.util.LinkedHashMap<String, Object>();
        body.put("route", route);
        body.put("productId", productId);
        body.put("proof", proof);
        if (extra != null) body.putAll(extra);
        return call("POST", "/iap/purchases", user, body);
    }

    /** 스토어에 "있는" 거래를 만든다. days가 0보다 크면 구독 */
    protected static Purchase fakePurchase(String route, String id, String product, String accountToken, int days) {
        Purchase p = new Purchase();
        p.route = route;
        p.transactionId = id;
        p.originalTransactionId = id;
        p.bundleId = TestApp.APP_ID;
        p.productId = product;
        p.accountToken = accountToken == null ? "" : accountToken;
        p.state = State.PAID;
        p.purchasedAt = Instant.now();
        p.acknowledged = true;
        if (days > 0) {
            p.expiresAt = Instant.now().plus(days, ChronoUnit.DAYS);
            p.autoRenew = true;
        }
        return p;
    }

    protected String tokenOf(String user) throws Exception {
        return (String) call("GET", "/iap/me", user, null).body().get("accountToken");
    }

    protected int count(String sql, Object... args) {
        Integer n = jdbc.queryForObject(sql, Integer.class, args);
        return n == null ? 0 : n;
    }
}
