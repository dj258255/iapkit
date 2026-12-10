package example;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.IapLedger;
import io.github.dj258255.iapkit.store.FakeIapStore;
import java.net.URI;
import java.sql.Connection;
import java.sql.DriverManager;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import org.junit.jupiter.api.Assumptions;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.WebApplicationType;
import org.springframework.boot.builder.SpringApplicationBuilder;
import org.springframework.boot.test.autoconfigure.web.servlet.AutoConfigureMockMvc;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.http.MediaType;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.web.servlet.MockMvc;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/**
 * 예제 서버를 띄워 구매 제출부터 권한 조회까지 따라간다. README의 curl 순서와 같다(Go판 example/app_test.go와 같은 흐름).
 * 다른 시험과 섞이지 않게 스키마를 따로 만들어 그 안에서 돈다. TEST_DATABASE_URL이 없으면 건너뛴다.
 */
@SpringBootTest(classes = ExampleApp.class, webEnvironment = SpringBootTest.WebEnvironment.MOCK,
        properties = {"example.fake=1", "iapkit.worker=false", "spring.main.banner-mode=off"})
@AutoConfigureMockMvc
class ExampleAppTest {
    static String jdbcUrl, user, password;

    @BeforeAll
    static void requireDb() {
        Assumptions.assumeTrue(System.getenv("TEST_DATABASE_URL") != null && !System.getenv("TEST_DATABASE_URL").isBlank(),
                "TEST_DATABASE_URL이 없어 건너뜀(버려도 되는 PostgreSQL DB를 가리켜야 한다)");
    }

    /** postgres://user:pw@host:port/db?query 를 JDBC 형식으로 바꾸고, 시험 전용 스키마를 만든다 */
    static synchronized void prepare() throws Exception {
        if (jdbcUrl != null) return;
        URI u = URI.create(System.getenv("TEST_DATABASE_URL").trim());
        String info = u.getUserInfo();
        user = "";
        password = "";
        if (info != null) {
            int i = info.indexOf(':');
            user = i < 0 ? info : info.substring(0, i);
            password = i < 0 ? "" : info.substring(i + 1);
        }
        String base = "jdbc:postgresql://" + u.getHost() + (u.getPort() > 0 ? ":" + u.getPort() : "") + u.getPath() + (u.getQuery() == null ? "" : "?" + u.getQuery());
        String schema = "iapkit_example_" + ProcessHandle.current().pid() + "_" + (System.nanoTime() % 1_000_000);
        try (Connection c = DriverManager.getConnection(base, user, password)) {
            c.createStatement().execute("CREATE SCHEMA " + schema);
        }
        jdbcUrl = base + (base.contains("?") ? "&" : "?") + "currentSchema=" + schema;
    }

    @DynamicPropertySource
    static void db(DynamicPropertyRegistry r) throws Exception {
        if (System.getenv("TEST_DATABASE_URL") == null || System.getenv("TEST_DATABASE_URL").isBlank()) return;
        prepare();
        r.add("spring.datasource.url", () -> jdbcUrl);
        r.add("spring.datasource.username", () -> user);
        r.add("spring.datasource.password", () -> password);
    }

    @Autowired MockMvc mvc;
    @Autowired ObjectMapper json;
    @Autowired JdbcTemplate jdbc;
    @Autowired IapLedger ledger;
    @Autowired FakeIapStore fake;
    @Autowired CoinWallet wallet;

    record Resp(int status, Map<String, Object> body) {}

    @SuppressWarnings("unchecked")
    Resp call(String method, String path, String userId, Object body) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), path);
        if (userId != null) req.header("X-User", userId);
        if (body != null) req.contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsBytes(body));
        var res = mvc.perform(req).andReturn().getResponse();
        String text = res.getContentAsString();
        return new Resp(res.getStatus(), text.isEmpty() ? Map.of() : json.readValue(text, Map.class));
    }

    /** README의 2번과 5번: 가짜 스토어에 거래를 넣고 증거(proof)를 받는다 */
    void fakePurchase(String id, String product, String token, int days) throws Exception {
        Resp r = call("POST", "/dev/fake-purchase", null, Map.of("id", id, "productId", product, "accountToken", token, "days", days));
        assertEquals(200, r.status(), r.body().toString());
        assertEquals(id, r.body().get("proof"));
    }

    Resp submit(String userId, String product, String proof) throws Exception {
        return call("POST", "/iap/purchases", userId, Map.of("route", "apple", "productId", product, "proof", proof));
    }

    @SuppressWarnings("unchecked")
    @Test
    void flow() throws Exception {
        assertEquals(Map.of("ok", true, "iap", true), call("GET", "/healthz", null, null).body());
        // 1. 로그인 없이는 401
        assertEquals(401, call("GET", "/iap/me", null, null).status());
        assertEquals(401, call("POST", "/spend", null, Map.of("amount", 1)).status());
        // 2. 처음에는 권한이 없다. 스토어에 넘길 계정 연결 값을 받는다
        Resp me = call("GET", "/iap/me", "7", null);
        assertEquals(200, me.status());
        assertTrue(((List<Object>) me.body().get("entitlements")).isEmpty());
        String token = (String) me.body().get("accountToken");
        assertFalse(token == null || token.isEmpty());

        // 3. 구독을 산다 → 앱이 증거를 서버에 낸다 → 권한이 생긴다
        fakePurchase("sub-1", "com.example.pro", token, 30);
        Resp s = submit("7", "com.example.pro", "sub-1");
        assertEquals(200, s.status(), s.body().toString());
        assertEquals(List.of("pro"), call("GET", "/iap/me", "7", null).body().get("entitlements"));

        // 4. 같은 증거를 또 내도 한 번만 준다
        assertEquals(200, submit("7", "com.example.pro", "sub-1").status());
        assertEquals(1, jdbc.queryForObject("SELECT count(*) FROM iap_purchases WHERE transaction_id='sub-1'", Integer.class));

        // 5. 코인 100개를 산다 → 수량이 쌓인다. 같은 거래를 또 내도 100개 그대로다
        fakePurchase("coin-1", "com.example.coins.100", token, 0);
        for (int i = 0; i < 2; i++) assertEquals(200, submit("7", "com.example.coins.100", "coin-1").status());
        Map<String, Object> units = (Map<String, Object>) call("GET", "/iap/me", "7", null).body().get("unitsByTarget");
        assertEquals(100, units.values().stream().mapToInt(v -> ((Number) v).intValue()).sum());

        // 5-1. 코인 쓰기: 100개 중 60개는 되고, 또 60개는 모자라서 안 된다. 서버에서 읽은 권한도 같다
        Resp ok = call("POST", "/spend", "7", Map.of("amount", 60));
        assertEquals(200, ok.status());
        assertEquals(40, ok.body().get("left"));
        Resp no = call("POST", "/spend", "7", Map.of("amount", 60));
        assertEquals(409, no.status());
        assertEquals(40, no.body().get("left"));
        assertEquals(400, call("POST", "/spend", "7", Map.of("amount", 0)).status());
        assertEquals(List.of("pro"), ledger.entitlements(7));

        // 6. 스토어에 없는 거래는 주지 않는다
        assertNotEquals(200, submit("7", "com.example.pro", "nothing").status());
        // 7. 다른 사용자는 권한이 없다
        assertTrue(((List<Object>) call("GET", "/iap/me", "8", null).body().get("entitlements")).isEmpty());
    }

    @Test
    void concurrentSpendNeverExceedsBalance() throws Exception {
        String token = (String) call("GET", "/iap/me", "9", null).body().get("accountToken");
        fakePurchase("coin-9", "com.example.coins.100", token, 0);
        assertEquals(200, submit("9", "com.example.coins.100", "coin-9").status());
        // 100개를 가진 사용자에게 60개 쓰기 8건이 한꺼번에 오면 1건만 된다
        int n = 8;
        ExecutorService pool = Executors.newFixedThreadPool(n);
        CountDownLatch go = new CountDownLatch(1);
        List<Future<Boolean>> results = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            results.add(pool.submit(() -> {
                go.await();
                return wallet.spend(9, 60).ok();
            }));
        }
        go.countDown();
        int okCount = 0;
        for (Future<Boolean> f : results) if (f.get()) okCount++;
        pool.shutdown();
        assertEquals(1, okCount, "동시에 쓴 8건 중 1건만 되어야 한다");
        assertEquals(60, jdbc.queryForObject("SELECT spent FROM coin_spent WHERE user_id=9", Integer.class));
    }

    @Test
    void restartingAgainstSameDatabaseIsIdempotent() throws Exception {
        // 서버를 다시 켜는 경우: 마이그레이션과 상품 등록은 이미 한 일을 건너뛴다
        // 명령줄 인자로 준다(application.properties보다 앞선다)
        try (var again = new SpringApplicationBuilder(ExampleApp.class).web(WebApplicationType.NONE)
                .run("--example.fake=1", "--iapkit.worker=false", "--spring.main.banner-mode=off",
                        "--spring.datasource.url=" + jdbcUrl, "--spring.datasource.username=" + user, "--spring.datasource.password=" + password)) {
            assertTrue(again.isRunning());
        }
        assertEquals(2, jdbc.queryForObject("SELECT count(*) FROM iap_products WHERE kind='subscription'", Integer.class));
    }
}
