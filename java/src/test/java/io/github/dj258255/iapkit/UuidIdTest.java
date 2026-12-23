package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.store.FakeIapStore;
import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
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
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * 사용자 번호가 UUID인 DB(users.id UUID, iapkit.users.id-type=uuid)에서 같은 흐름이 도는지 본다.
 * Go판 uuid_test.go의 사례를 옮겼다: 칸 타입, 구매 제출, 중복, 다른 사용자, 환불 회수, 주인 없는 거래, 운영자 조회, 잠금과 합계, 종류가 안 맞는 번호.
 */
@RequiresDb
@SpringBootTest(classes = UuidTestApp.class, webEnvironment = SpringBootTest.WebEnvironment.MOCK,
        properties = {"iapkit.enabled=true", "iapkit.worker=false", "iapkit.modules=ledger,events,web", "iapkit.users.id-type=uuid", "spring.main.banner-mode=off"})
@AutoConfigureMockMvc
class UuidIdTest {
    @Autowired MockMvc mvc;
    @Autowired JdbcTemplate jdbc;
    @Autowired ObjectMapper json;
    @Autowired FakeIapStore appleStore;
    @Autowired FakeIapStore.Refundable googleStore;
    @Autowired IapLedger ledger;
    @Autowired IapService service;
    @Autowired PlatformTransactionManager txm;

    @DynamicPropertySource
    static void db(DynamicPropertyRegistry r) throws Exception {
        TestDb.Schema s = TestDb.newSchema(true);
        r.add("spring.datasource.url", s::jdbcUrl);
        r.add("spring.datasource.username", s::user);
        r.add("spring.datasource.password", s::password);
        // 시험 DB의 접속 한도(기본 100)를 다른 시험 클래스의 컨텍스트와 나눠 쓰므로 작게 둔다
        r.add("spring.datasource.hikari.maximum-pool-size", () -> "6");
        r.add("spring.datasource.hikari.minimum-idle", () -> "1");
    }

    @BeforeEach
    void clean() {
        jdbc.execute("TRUNCATE iap_withdrawn_purchases, iap_withdrawn_subscriptions, iap_withdrawn_notices, iap_notices, iap_notifications, iap_purchases, iap_subscriptions, iap_account_tokens, iap_reservations, app_grant_log, app_wallet, users CASCADE");
        appleStore.purchases.clear();
        appleStore.confirmed.clear();
        googleStore.purchases.clear();
        googleStore.confirmed.clear();
        googleStore.refunded.clear();
    }

    record Resp(int status, Map<String, Object> body, String raw) {}

    @SuppressWarnings("unchecked")
    Resp call(String method, String path, String user, Object body, boolean admin) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), path);
        if (user != null) req.header("X-User", user);
        if (admin) req.header("X-Admin", "1");
        if (body != null) req.contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsBytes(body));
        MvcResult res = mvc.perform(req).andReturn();
        String text = res.getResponse().getContentAsString();
        return new Resp(res.getResponse().getStatus(), text.isEmpty() ? Map.of() : json.readValue(text, Map.class), text);
    }

    Resp call(String method, String path, String user, Object body) throws Exception { return call(method, path, user, body, false); }

    Resp submit(String user, String productId, String proof, Map<String, Object> extra) throws Exception {
        Map<String, Object> body = new LinkedHashMap<>(Map.of("route", "apple", "productId", productId, "proof", proof));
        if (extra != null) body.putAll(extra);
        return call("POST", "/iap/purchases", user, body);
    }

    @SuppressWarnings("unchecked")
    static Map<String, Object> err(Resp r) { return (Map<String, Object>) r.body().get("error"); }

    String tokenOf(String user) throws Exception { return (String) call("GET", "/iap/me", user, null).body().get("accountToken"); }

    int count(String sql, Object... args) {
        Integer n = jdbc.queryForObject(sql, Integer.class, args);
        return n == null ? 0 : n;
    }

    String newUser() { return UUID.randomUUID().toString(); }

    void put(String id, String product, String token, int days) {
        var p = IapTestBase.fakePurchase("apple", id, product, token, days);
        appleStore.purchases.put(id, p);
    }

    // ---- 칸 타입 ----

    @Test
    void everyUserIdColumnIsUuidAndHistoryIsSameAsGo() {
        List<String> types = jdbc.queryForList("""
                SELECT data_type FROM information_schema.columns
                WHERE table_schema=current_schema() AND column_name='user_id' AND table_name LIKE 'iap\\_%'
                  AND table_name <> 'iap_events'""", String.class); // iap_events.user_id는 외래 키 없는 글자 칸(015)
        assertEquals(10, types.size()); // 019가 셋, 020이 하나를 더함
        for (String t : types) assertEquals("uuid", t);
        // 다른 BIGINT 칸(금액)은 그대로다
        assertEquals("bigint", jdbc.queryForObject("SELECT data_type FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='iap_purchases' AND column_name='price_milli'", String.class));
        assertEquals(List.of("001_iap.sql", "002_notices.sql", "003_plans.sql", "004_intents.sql", "005_order_id.sql", "006_subscription_edge_cases.sql", "007_withdrawn_archive.sql", "008_extensions.sql", "009_ledger.sql", "010_recon.sql", "011_ledger_fees.sql", "012_next_product.sql", "013_service_period.sql", "014_grants.sql", "015_events.sql", "016_webhooks.sql", "017_rate.sql", "018_event_request_id.sql", "019_web_payments.sql", "020_apple_external.sql", "021_google_external.sql", "022_apple_external_lines.sql", "023_partial_refund.sql"),
                jdbc.queryForList("SELECT name FROM iapkit_schema_history ORDER BY version", String.class));
    }

    // ---- 구매 제출, 중복, 다른 사용자 ----

    @Test
    void submitDuplicateAndOtherUser() throws Exception {
        String u1 = newUser(), u2 = newUser();
        String token = tokenOf(u1);
        tokenOf(u2);
        put("c-1", "com.example.coins.100", token, 0);
        Resp r = submit(u1, "com.example.coins.100", "c-1", null);
        assertEquals(200, r.status(), r.raw());
        assertEquals("granted", r.body().get("status"));
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE user_id=?::uuid", u1));
        // 같은 거래를 다시 내면 한 줄이다
        assertEquals("already", submit(u1, "com.example.coins.100", "c-1", null).body().get("status"));
        assertEquals(1, count("SELECT count(*) FROM iap_purchases"));
        // 다른 사용자는 가져가지 못한다. 줄의 주인은 그대로다
        Resp other = submit(u2, "com.example.coins.100", "c-1", null);
        assertEquals(409, other.status());
        assertEquals("iap_other_account", err(other).get("code"));
        assertEquals(u1, jdbc.queryForObject("SELECT user_id::text FROM iap_purchases", String.class));
        assertEquals(100, ledger.units(UUID.fromString(u1), ""));
        assertEquals(0, ledger.units(UUID.fromString(u2), ""));
    }

    @Test
    void paidByOtherAccountGoesToOwner() throws Exception {
        String u1 = newUser(), u2 = newUser();
        String token1 = tokenOf(u1);
        tokenOf(u2);
        put("c-o", "com.example.coins.100", token1, 0);
        // u1이 결제했는데 u2가 제출했다. 계정 연결 값으로 u1에게 넣고 u2에게는 409
        Resp r = submit(u2, "com.example.coins.100", "c-o", null);
        assertEquals(409, r.status());
        assertEquals(u1, jdbc.queryForObject("SELECT user_id::text FROM iap_purchases", String.class));
        assertEquals(100, ledger.units(u1, ""));
    }

    @Test
    void subscriptionRestoreMovesBetweenUsers() throws Exception {
        String u1 = newUser(), u2 = newUser();
        String token = tokenOf(u1);
        tokenOf(u2);
        put("s-1", "com.example.pro", token, 5);
        assertEquals("granted", submit(u1, "com.example.pro", "s-1", null).body().get("status"));
        assertEquals(List.of("pro"), ledger.entitlements(UUID.fromString(u1)));
        assertEquals(409, submit(u2, "com.example.pro", "s-1", null).status());
        assertEquals(200, submit(u2, "com.example.pro", "s-1", Map.of("restore", true)).status());
        assertEquals(List.of(), ledger.entitlements(u1));
        assertEquals(List.of("pro"), ledger.entitlements(u2));
        assertEquals(u2, jdbc.queryForObject("SELECT user_id::text FROM iap_subscriptions", String.class));
    }

    // ---- 환불 회수 ----

    @Test
    void refundRevokesAndWritesNoticeForUuidUser() throws Exception {
        String u1 = newUser();
        put("c-r", "com.example.coins.100", tokenOf(u1), 0);
        assertEquals(200, submit(u1, "com.example.coins.100", "c-r", null).status());
        assertEquals(100, ledger.units(u1, ""));
        var a = service.sync.applyPurchaseState("apple", "c-r", State.REVOKED, Instant.now());
        assertTrue(a.changed());
        assertEquals(0, ledger.units(u1, ""), "환불하면 합계에서 빠진다");
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE user_id=?::uuid AND kind='product_refunded'", u1));
        // 되돌림
        assertTrue(service.sync.applyPurchaseState("apple", "c-r", State.PAID, null).changed());
        assertEquals(100, ledger.units(u1, ""));
    }

    /** 일부만 환불되면 남은 비율의 수량(내림)만 인정한다. 비율이 바뀌면 다시 맞추고, 번복되면 모두 돌아온다(Go판 TestIAPPartialRefundUnits) */
    @Test
    void partialRefundKeepsRemainingUnits() throws Exception {
        String u1 = newUser();
        put("c-p", "com.example.coins.100", tokenOf(u1), 0);
        assertEquals(200, submit(u1, "com.example.coins.100", "c-p", null).status());
        Instant at = Instant.now();
        assertTrue(service.sync.applyPurchaseState("apple", "c-p", State.REVOKED, at, 33_333).changed());
        assertEquals(66, ledger.units(u1, ""), "66.667개는 내려서 66개");
        assertEquals(34, count("SELECT (params->>'units')::int FROM iap_notices WHERE user_id=?::uuid AND kind='product_refunded'", u1));
        assertEquals(false, service.sync.applyPurchaseState("apple", "c-p", State.REVOKED, at, 33_333).changed(), "같은 비율이면 그대로");
        Map<String, Object> row = ((List<Map<String, Object>>) call("GET", "/iap/purchases", u1, null).body().get("purchases")).get(0);
        assertEquals(33_333, row.get("refundMilliPercent"));
        assertEquals(66, row.get("unitsKept"));
        assertTrue(service.sync.applyPurchaseState("apple", "c-p", State.REVOKED, at, 0).changed());
        assertEquals(0, ledger.units(u1, ""));
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE user_id=?::uuid AND kind='product_refunded'", u1));
        assertTrue(service.sync.applyPurchaseState("apple", "c-p", State.PAID, null).changed());
        assertEquals(100, ledger.units(u1, ""));
        // 탈퇴 보관 줄의 비율도 고친다
        jdbc.update("WITH m AS (DELETE FROM iap_purchases WHERE transaction_id='c-p' RETURNING " + IapRetention.PURCHASE_COLS + ") INSERT INTO iap_withdrawn_purchases ("
                + IapRetention.PURCHASE_COLS + ") SELECT " + IapRetention.PURCHASE_COLS + " FROM m");
        for (int percent : new int[] {40_000, 0, 70_000}) {
            assertTrue(service.sync.applyPurchaseState("apple", "c-p", State.REVOKED, at, percent).changed());
            assertEquals(percent, count("SELECT coalesce(refund_milli_percent, 0) FROM iap_withdrawn_purchases WHERE transaction_id='c-p' AND state='revoked'"));
        }
    }

    // ---- 주인 없는 거래 ----

    @Test
    void ownerGoneIsRefundedNotGranted() throws Exception {
        String u1 = newUser(), u2 = newUser();
        String token1 = tokenOf(u1);
        tokenOf(u2);
        googleStore.purchases.put("tok-g", IapTestBase.fakePurchase("google", "GPA.9", "com.example.coins.100", token1, 0));
        googleStore.purchases.get("tok-g").originalTransactionId = "tok-g";
        jdbc.update("DELETE FROM users WHERE id=?::uuid", u1); // 결제한 u1이 탈퇴(계정 연결 값도 지워진다)
        Resp g = call("POST", "/iap/purchases", u2, Map.of("route", "google", "productId", "com.example.coins.100", "proof", "tok-g"));
        assertEquals(409, g.status(), g.raw());
        assertEquals("iap_owner_gone", err(g).get("code"));
        assertEquals(List.of("GPA.9"), googleStore.refunded);
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE user_id IS NULL"));
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE user_id IS NOT NULL"));
        assertTrue(googleStore.confirmed.isEmpty(), "주지 않은 거래는 소비하지 않는다");
        // 다시 내도 같은 답이고 환불은 한 번이다
        assertEquals(409, call("POST", "/iap/purchases", u2, Map.of("route", "google", "productId", "com.example.coins.100", "proof", "tok-g")).status());
        assertEquals(1, googleStore.refunded.size());
    }

    @Test
    void ownerlessPurchaseCanBeRevokedByNotification() throws Exception {
        String u1 = newUser();
        put("c-n", "com.example.coins.100", tokenOf(u1), 0);
        assertEquals(200, submit(u1, "com.example.coins.100", "c-n", null).status());
        jdbc.update("DELETE FROM users WHERE id=?::uuid", u1); // 줄은 남고 user_id만 NULL
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE user_id IS NULL"));
        assertTrue(service.sync.applyPurchaseState("apple", "c-n", State.REVOKED, Instant.now()).changed(), "주인이 없어도 환불은 반영된다");
        assertEquals("revoked", jdbc.queryForObject("SELECT state FROM iap_purchases", String.class));
    }

    // ---- 알림함 ----

    @Test
    @SuppressWarnings("unchecked")
    void noticesListAndRead() throws Exception {
        String u1 = newUser();
        put("c-x", "com.example.coins.100", tokenOf(u1), 0);
        assertEquals(200, submit(u1, "com.example.coins.100", "c-x", null).status());
        Resp n = call("GET", "/iap/notices", u1, null);
        assertEquals(200, n.status(), n.raw());
        assertEquals(1, ((List<?>) n.body().get("notices")).size());
        Resp read = call("POST", "/iap/notices/read", u1, Map.of("all", true));
        assertEquals(200, read.status(), read.raw());
        assertEquals(0, read.body().get("unread"));
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE read_at IS NOT NULL AND user_id=?::uuid", u1));
    }

    // ---- 운영자 ----

    @Test
    @SuppressWarnings("unchecked")
    void adminLookupAndUserByUuid() throws Exception {
        String u1 = newUser();
        put("c-a", "com.example.coins.100", tokenOf(u1), 0);
        assertEquals(200, submit(u1, "com.example.coins.100", "c-a", null).status());
        Resp u = call("GET", "/admin/iap/users/" + u1, null, null, true);
        assertEquals(200, u.status(), u.raw());
        assertEquals(u1, u.body().get("userId"));
        assertEquals(1, ((List<?>) u.body().get("purchases")).size());
        assertEquals(1, ((List<?>) u.body().get("notices")).size());
        // 정수 모양과 UUID가 아닌 글자, 대문자 아닌 길이 틀린 글자는 400. 모르는 UUID는 빈 목록
        assertEquals(400, call("GET", "/admin/iap/users/7", null, null, true).status());
        assertEquals(400, call("GET", "/admin/iap/users/not-a-uuid", null, null, true).status());
        assertEquals(400, call("GET", "/admin/iap/users/" + u1.replace("-", ""), null, null, true).status());
        Resp none = call("GET", "/admin/iap/users/" + newUser(), null, null, true);
        assertEquals(200, none.status());
        assertEquals(0, ((List<?>) none.body().get("purchases")).size());
        // 주문 번호 조회: userId는 UUID 글자
        Resp l = call("GET", "/admin/iap/lookup?order=c-a", null, null, true);
        assertEquals(200, l.status(), l.raw());
        Map<String, Object> m = ((List<Map<String, Object>>) l.body().get("matches")).get(0);
        assertEquals(u1, m.get("userId"));
        assertEquals(true, m.get("linked"));
        // 탈퇴하면 linked=false, userId는 null
        jdbc.update("DELETE FROM users WHERE id=?::uuid", u1);
        m = ((List<Map<String, Object>>) call("GET", "/admin/iap/lookup?order=c-a", null, null, true).body().get("matches")).get(0);
        assertEquals(false, m.get("linked"));
        assertEquals(null, m.get("userId"));
    }

    // ---- 앱이 부르는 함수: 잠금, 합계, 권한 ----

    @Test
    void lockUserAndUnitsAcceptUuidAndText() throws Exception {
        String u1 = newUser();
        put("c-l", "com.example.coins.100", tokenOf(u1), 0);
        assertEquals(200, submit(u1, "com.example.coins.100", "c-l", null).status());
        TransactionTemplate tx = new TransactionTemplate(txm);
        tx.executeWithoutResult(st -> {
            ledger.lockUser(UUID.fromString(u1));
            ledger.lockUser(u1); // UUID 글자도 받는다
            ledger.lockUser(u1.toUpperCase()); // 대문자도 같은 사용자다
            assertEquals(100, ledger.units((Object) u1, ""));
        });
        assertEquals(100, ledger.units(u1.toUpperCase(), ""));
        // 없는 사용자는 잠글 줄이 없다
        tx.executeWithoutResult(st -> assertThrows(IapUserNotFoundException.class, () -> ledger.lockUser(UUID.randomUUID())));
        // 트랜잭션 밖에서는 잠글 수 없다
        assertThrows(IllegalStateException.class, () -> ledger.lockUser(UUID.fromString(u1)));
    }

    @Test
    void wrongKindOfUserNumberIsRefusedNotConverted() {
        String u1 = newUser();
        jdbc.update("INSERT INTO users(id) VALUES (?::uuid)", u1);
        TransactionTemplate tx = new TransactionTemplate(txm);
        // 정수(long)를 쓰던 앱 코드가 UUID 설정에서 컴파일은 되지만 부를 때 거절된다. 변환하지 않는다
        tx.executeWithoutResult(st -> {
            assertThrows(IllegalArgumentException.class, () -> ledger.lockUser(5L));
            assertThrows(IllegalArgumentException.class, () -> ledger.lockUser((Object) Integer.valueOf(5)));
            assertThrows(IllegalArgumentException.class, () -> ledger.lockUser("5"));
            assertThrows(IllegalArgumentException.class, () -> ledger.lockUser("not-a-uuid"));
            assertThrows(IllegalArgumentException.class, () -> ledger.lockUser((Object) null));
        });
        assertThrows(IllegalArgumentException.class, () -> ledger.units(5L, ""));
        assertThrows(IllegalArgumentException.class, () -> ledger.entitlements(5L));
        assertEquals(0, count("SELECT count(*) FROM iap_purchases"));
    }

    @Test
    void resolverReturningLongGets500() throws Exception {
        var req = MockMvcRequestBuilders.get("/iap/me").header("X-Wrong-Kind", "1");
        assertEquals(500, mvc.perform(req).andReturn().getResponse().getStatus());
        assertEquals(401, mvc.perform(MockMvcRequestBuilders.get("/iap/me")).andReturn().getResponse().getStatus());
    }

    /** 앱이 합계에서 쓴 양을 빼는 잔액(LedgerWalletTest와 같다)이 UUID에서도 동시에 한 번만 성공한다 */
    @Test
    void concurrentSpendSucceedsOnce() throws Exception {
        String u1 = newUser();
        put("c-w", "com.example.coins.100", tokenOf(u1), 0);
        assertEquals(200, submit(u1, "com.example.coins.100", "c-w", null).status());
        UUID id = UUID.fromString(u1);
        int n = 10;
        ExecutorService pool = Executors.newFixedThreadPool(n);
        CountDownLatch go = new CountDownLatch(1);
        AtomicInteger ok = new AtomicInteger();
        List<Future<?>> fs = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            fs.add(pool.submit(() -> {
                go.await();
                boolean done = Boolean.TRUE.equals(new TransactionTemplate(txm).execute(st -> {
                    ledger.lockUser(id);
                    int bought = ledger.units(id, "");
                    jdbc.update("INSERT INTO app_wallet(user_id, spent) VALUES (?, 0) ON CONFLICT DO NOTHING", id);
                    int spent = jdbc.queryForObject("SELECT spent FROM app_wallet WHERE user_id=?", Integer.class, id);
                    if (bought - spent < 60) return false;
                    jdbc.update("UPDATE app_wallet SET spent = spent + 60 WHERE user_id=?", id);
                    return true;
                }));
                if (done) ok.incrementAndGet();
                return null;
            }));
        }
        go.countDown();
        for (Future<?> f : fs) f.get();
        pool.shutdown();
        assertEquals(1, ok.get());
        assertEquals(60, count("SELECT spent FROM app_wallet"));
    }

    /** 운영자 지급도 UUID 사용자에게 된다: 번호는 UUID 글자이고, UUID가 아닌 번호는 400이다 */
    @Test
    @SuppressWarnings("unchecked")
    void operatorGrantWithUuidUser() throws Exception {
        String u = newUser();
        tokenOf(u);
        Resp g = call("POST", "/admin/iap/users/" + u + "/grants", null, Map.of("entitlement", "pro", "reason", "운영진"), true);
        assertEquals(201, g.status());
        assertEquals(u, ((Map<String, Object>) g.body().get("grant")).get("user_id"));
        Resp me = call("GET", "/iap/me", u, null);
        assertEquals(List.of("pro"), me.body().get("entitlements"));
        assertEquals(1, ((List<Object>) me.body().get("grants")).size());
        assertEquals(400, call("POST", "/admin/iap/users/7/grants", null, Map.of("entitlement", "pro", "reason", "x"), true).status());
        assertEquals(404, call("POST", "/admin/iap/users/" + newUser() + "/grants", null, Map.of("entitlement", "pro", "reason", "x"), true).status());
        assertEquals(1, ((List<Object>) call("GET", "/admin/iap/users/" + u, null, null, true).body().get("grants")).size());
    }
}
