package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

/** Go의 example/app_test.go와 같은 흐름: 구독 제출 → 권한, 같은 증거 두 번, 코인 수량, 없는 거래 거절, 다른 사용자 */
class ExampleFlowTest extends IapTestBase {

    @Test
    @SuppressWarnings("unchecked")
    void flow() throws Exception {
        // 1. 로그인 없이는 401
        assertEquals(401, call("GET", "/iap/me", null, null).status());
        // 2. 처음에는 권한이 없다. 계정 연결 값을 받는다
        Resp me = call("GET", "/iap/me", "7", null);
        assertEquals(200, me.status());
        assertTrue(((List<Object>) me.body().get("entitlements")).isEmpty());
        String token = (String) me.body().get("accountToken");
        assertNotNull(token);
        assertFalse(token.isEmpty());

        // 3. 구독을 산다 → 증거를 낸다 → 권한이 생긴다
        appleStore.purchases.put("sub-1", fakePurchase("apple", "sub-1", "com.example.pro", token, 30));
        Resp s = submit("7", "apple", "com.example.pro", "sub-1", null);
        assertEquals(200, s.status(), s.body().toString());
        assertEquals("granted", s.body().get("status"));
        me = call("GET", "/iap/me", "7", null);
        assertEquals(List.of("pro"), me.body().get("entitlements"));
        assertEquals("month", ((Map<String, Object>) me.body().get("subscription")).get("period"));

        // 4. 같은 증거를 또 내도 한 번만 준다
        Resp again = submit("7", "apple", "com.example.pro", "sub-1", null);
        assertEquals(200, again.status());
        assertEquals("already", again.body().get("status"));
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='sub-1'"));
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE kind='purchase_done'"));

        // 5. 코인 100개 → 수량이 쌓이고, 같은 거래를 또 내도 100개 그대로
        appleStore.purchases.put("coin-1", fakePurchase("apple", "coin-1", "com.example.coins.100", token, 0));
        for (int i = 0; i < 2; i++) {
            Resp c = submit("7", "apple", "com.example.coins.100", "coin-1", null);
            assertEquals(200, c.status(), c.body().toString());
        }
        me = call("GET", "/iap/me", "7", null);
        Map<String, Object> units = (Map<String, Object>) me.body().get("unitsByTarget");
        assertEquals(100, ((Number) units.get("")).intValue());

        // 6. 스토어에 없는 거래는 주지 않는다
        Resp none = submit("7", "apple", "com.example.pro", "nothing", null);
        assertEquals(404, none.status());
        assertEquals("iap_purchase_not_found", ((Map<String, Object>) none.body().get("error")).get("code"));
        // 7. 다른 사용자는 권한이 없다
        Resp other = call("GET", "/iap/me", "8", null);
        assertTrue(((List<Object>) other.body().get("entitlements")).isEmpty());
        assertNotEquals(token, other.body().get("accountToken"));
    }

    @Test
    @SuppressWarnings("unchecked")
    void errorCodes() throws Exception {
        // 형식이 틀린 요청 400, 모르는 경로 400, 모르는 상품 422, 위조 증거 422
        Resp r = call("POST", "/iap/purchases", "7", Map.of("route", "apple"));
        assertEquals(400, r.status());
        assertEquals("bad_request", ((Map<String, Object>) r.body().get("error")).get("code"));
        assertEquals(400, submit("7", "windows", "x", "p", null).status());
        assertEquals(422, submit("7", "apple", "com.example.unknown", "p", null).status());
        Resp forged = submit("7", "apple", "com.example.pro", "forged-1", null);
        assertEquals(422, forged.status());
        assertEquals("iap_bad_proof", ((Map<String, Object>) forged.body().get("error")).get("code"));
        // 스토어 장애는 503
        appleStore.lookupError = new io.github.dj258255.iapkit.store.StoreException(io.github.dj258255.iapkit.store.StoreException.Type.UNAVAILABLE, "down");
        Resp down = submit("7", "apple", "com.example.pro", "sub-9", null);
        assertEquals(503, down.status());
        assertEquals("iap_store_unavailable", ((Map<String, Object>) down.body().get("error")).get("code"));
    }
}
