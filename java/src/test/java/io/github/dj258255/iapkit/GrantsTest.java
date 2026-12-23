package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.temporal.ChronoUnit;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 운영자 지급(Go판 grants_test.go): 권한이 바로 생기고, 기한 · 회수 · 다시 주기가 반영되며, 거래 · 구독에는 들어가지 않는다 */
@Import(GrantsTest.Cfg.class)
class GrantsTest extends IapTestBase {
    @Configuration
    static class Cfg {
        @Bean
        IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }
    }

    /** 운영자 경로를 본문과 함께 부른다. admin=false면 토큰 없는 요청이다 */
    Resp admin(String method, String path, boolean admin, Object body) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), path);
        if (admin) req.header("X-Admin", "1");
        if (body != null) req.contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsBytes(body));
        var res = mvc.perform(req).andReturn();
        String text = res.getResponse().getContentAsString();
        return new Resp(res.getResponse().getStatus(), text.isEmpty() ? Map.of() : json.readValue(text, Map.class), res);
    }

    static Map<String, Object> req(Object... kv) {
        Map<String, Object> m = new LinkedHashMap<>();
        for (int i = 0; i < kv.length; i += 2) m.put((String) kv[i], kv[i + 1]);
        return m;
    }

    @SuppressWarnings("unchecked")
    boolean has(Resp me, String name) { return ((List<Object>) me.body().get("entitlements")).contains(name); }

    @SuppressWarnings("unchecked")
    List<Map<String, Object>> list(Object v) { return (List<Map<String, Object>>) v; }

    @SuppressWarnings("unchecked")
    Map<String, Object> map(Object v) { return (Map<String, Object>) v; }

    @Test
    void grantLifecycle() throws Exception {
        tokenOf("7"); // 사용자 줄을 만든다
        String path = "/admin/iap/users/7/grants";
        String in30 = Instant.now().plus(30, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS).toString();

        // 운영자만. 토큰이 없으면 없는 경로다
        assertEquals(404, admin("POST", path, false, req("entitlement", "pro", "reason", "x")).status());
        assertEquals(404, admin("POST", "/admin/iap/grants/1/revoke", false, null).status());
        assertEquals(404, admin("GET", "/admin/iap/grants", false, null).status());
        // 잘못된 요청: 사유 없음, 지난 기한, 10년 넘는 기한, 날짜 모양이 아님, 사유가 너무 김, 권한 이름 없음
        String tooLong = "가".repeat(IapAdminController.GRANT_REASON_MAX + 1);
        List<Map<String, Object>> bad = List.of(
                req("entitlement", "pro", "reason", " "),
                req("entitlement", "pro", "reason", "x", "expiresAt", OffsetDateTime.now().minusHours(1).toString()),
                req("entitlement", "pro", "reason", "x", "expiresAt", OffsetDateTime.now().plusYears(11).toString()),
                req("entitlement", "pro", "reason", "x", "expiresAt", "2027-01-01"),
                req("entitlement", "pro", "reason", "x", "expiresAt", 5),
                req("entitlement", "pro", "reason", tooLong),
                req("entitlement", "", "reason", "x"),
                req("entitlement", "x".repeat(65), "reason", "x"));
        for (Map<String, Object> b : bad) {
            Resp r = admin("POST", path, true, b);
            assertEquals(400, r.status(), b.toString());
            assertEquals("bad_request", map(r.body().get("error")).get("code"));
        }
        assertEquals(400, admin("POST", path, true, null).status());
        assertEquals(400, admin("POST", "/admin/iap/users/abc/grants", true, req("entitlement", "pro", "reason", "x")).status());
        assertEquals(400, admin("POST", "/admin/iap/grants/0/revoke", true, null).status());
        // 상품 목록에 없는 권한, 없는 사용자
        Resp unknown = admin("POST", path, true, req("entitlement", "plsu", "reason", "x"));
        assertEquals(422, unknown.status());
        assertEquals("iap_grant_unknown", map(unknown.body().get("error")).get("code"));
        assertEquals(404, admin("POST", "/admin/iap/users/999999999/grants", true, req("entitlement", "pro", "reason", "x")).status());
        Resp before = call("GET", "/iap/me", "7", null);
        assertFalse(has(before, "pro"));
        assertEquals(List.of(), before.body().get("grants"));

        // 30일 지급 -> /iap/me에 권한과 지급이 보인다. 사유와 준 사람은 사용자에게 보이지 않는다
        Resp g1 = admin("POST", path, true, req("entitlement", "pro", "reason", "운영진", "expiresAt", in30));
        assertEquals(201, g1.status());
        assertEquals(List.of(), g1.body().get("replaced"));
        Map<String, Object> first = map(g1.body().get("grant"));
        assertEquals(true, first.get("active"));
        assertEquals("운영진", first.get("reason"));
        assertEquals("admin", first.get("granted_by"));
        assertEquals(7, first.get("user_id"));
        Resp me = call("GET", "/iap/me", "7", null);
        List<Map<String, Object>> grants = list(me.body().get("grants"));
        assertTrue(has(me, "pro"));
        assertEquals(1, grants.size());
        assertNull(me.body().get("subscription"));
        assertEquals("pro", grants.get(0).get("entitlement"));
        assertEquals(in30, grants.get(0).get("expiresAt"));
        assertNotNull(grants.get(0).get("grantedAt"));
        assertFalse(grants.get(0).containsKey("reason"));
        assertFalse(grants.get(0).containsKey("granted_by"));
        assertEquals(List.of("pro"), ledger.entitlements(7L));

        // 다시 주면 앞의 것을 닫고 새로 연다(기한 없음으로 바꾸기). 유효한 지급은 늘 하나다
        Resp g2 = admin("POST", path, true, req("entitlement", "pro", "reason", "기한 없앰", "expiresAt", null));
        assertEquals(201, g2.status());
        assertEquals(List.of(first.get("id")), g2.body().get("replaced"));
        Map<String, Object> second = map(g2.body().get("grant"));
        List<Map<String, Object>> now = list(call("GET", "/iap/me", "7", null).body().get("grants"));
        assertEquals(1, now.size());
        assertNull(now.get(0).get("expiresAt"));

        // 운영자 화면: 사용자 상세에는 닫힌 것까지, 목록에는 유효한 것만
        List<Map<String, Object>> rows = list(admin("GET", "/admin/iap/users/7", true, null).body().get("grants"));
        assertEquals(2, rows.size());
        assertEquals(true, rows.get(0).get("active"));
        assertNotNull(rows.get(1).get("revoked_at"));
        assertEquals(false, rows.get(1).get("active"));
        List<Map<String, Object>> active = list(admin("GET", "/admin/iap/grants", true, null).body().get("grants"));
        assertEquals(1, active.size());
        assertEquals(7, active.get(0).get("user_id"));

        // 회수 -> 권한이 바로 사라진다. 두 번 회수해도 같다. 없는 번호는 404
        String revoke = "/admin/iap/grants/" + second.get("id") + "/revoke";
        Resp r1 = admin("POST", revoke, true, null);
        assertEquals(200, r1.status());
        assertFalse(r1.body().containsKey("already"));
        assertEquals(false, map(r1.body().get("grant")).get("active"));
        Resp r2 = admin("POST", revoke, true, null);
        assertEquals(200, r2.status());
        assertEquals(true, r2.body().get("already"));
        assertEquals(404, admin("POST", "/admin/iap/grants/999999999/revoke", true, null).status());
        Resp after = call("GET", "/iap/me", "7", null);
        assertFalse(has(after, "pro"));
        assertEquals(List.of(), after.body().get("grants"));

        // 기한이 지난 지급은 권한이 없다(줄은 남는다)
        jdbc.update("INSERT INTO iap_grants(user_id, entitlement, expires_at, reason, granted_by, created_at) VALUES(7, 'pro', now() - interval '1 hour', '지난 것', 'admin', now() - interval '2 days')");
        assertFalse(has(call("GET", "/iap/me", "7", null), "pro"));

        // 돈이 오가지 않았다: 거래 · 구독 줄이 없다
        assertEquals(0, count("SELECT (SELECT count(*) FROM iap_purchases WHERE user_id=7) + (SELECT count(*) FROM iap_subscriptions WHERE user_id=7)"));
        // 권한 변경 이벤트는 DB 트리거(015)가 넣는다: 지급과 회수가 각각 한 번 이상
        assertTrue(count("SELECT count(*) FROM iap_events WHERE user_id='7' AND reason='grant'") >= 1);
        assertTrue(count("SELECT count(*) FROM iap_events WHERE user_id='7' AND reason='grant_revoke'") >= 1);
    }

    /** 스토어 구독과 지급이 겹쳐도 권한 이름은 하나다. 지급을 회수해도 구독이 있으면 권한이 남는다 */
    @Test
    @SuppressWarnings("unchecked")
    void grantWithSubscription() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-1", fakePurchase("apple", "a-1", "com.example.pro", token, 10));
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-1", null).status());
        Resp g = admin("POST", "/admin/iap/users/7/grants", true, req("entitlement", "pro", "reason", "보상"));
        assertEquals(201, g.status());
        Resp me = call("GET", "/iap/me", "7", null);
        assertEquals(List.of("pro"), me.body().get("entitlements"));
        assertNotNull(me.body().get("subscription"));
        assertEquals(200, admin("POST", "/admin/iap/grants/" + map(g.body().get("grant")).get("id") + "/revoke", true, null).status());
        assertTrue(has(call("GET", "/iap/me", "7", null), "pro"));
    }
}
