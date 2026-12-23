package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.AppleIapStore;
import io.github.dj258255.iapkit.store.GoogleIapStore;
import io.github.dj258255.iapkit.store.IapExtender;
import io.github.dj258255.iapkit.store.StoreException;
import java.sql.Timestamp;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/**
 * 구독 기간 연장(장애 보상)(Go의 extend_test.go, iap/extend_test.go). 유효한 구독을 한 번만 늘리고, 같은 보상을 다시 실행해도 두 번 늘리지 않는다.
 * 스토어는 처리했는데 응답을 못 받은 경우에도 다시 부르지 않는다(구글은 두 번 보내면 두 번 늘어난다).
 * 가짜 스토어로 시험한다. 실제 애플·구글 호출은 시험하지 못했다(날수 검사만 본다).
 */
@Import(ExtendTest.Cfg.class)
class ExtendTest extends IapTestBase {
    @Configuration
    static class Cfg {
        @Bean
        IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }
    }

    Resp post(String query, boolean admin) throws Exception {
        var req = MockMvcRequestBuilders.post("/admin/iap/extend?" + query);
        if (admin) req.header("X-Admin", "1");
        var res = mvc.perform(req).andReturn();
        String text = res.getResponse().getContentAsString();
        return new Resp(res.getResponse().getStatus(), text.isEmpty() ? Map.of() : json.readValue(text, Map.class), res);
    }

    static int num(Map<String, Object> out, String key) { return ((Number) out.get(key)).intValue(); }

    Instant expiry(String orig) {
        return jdbc.queryForObject("SELECT expires_at FROM iap_subscriptions WHERE original_id=?", Timestamp.class, orig).toInstant();
    }

    @Test
    void extendOnceAndNeverTwice() throws Exception {
        String user = "41";
        String orig = "ext-orig", txn = "ext-txn";
        Instant expires = Instant.now().plus(10, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS);
        appleStore.purchases.put(txn, SubscriptionFlowTest.sub("apple", orig, txn, tokenOf(user), expires));
        assertEquals(200, submit(user, "apple", "com.example.pro", txn, null).status());
        appleStore.extended.clear();
        appleStore.extendError = null;
        appleStore.extendLost = false;
        // 대상이 아닌 구독: 끝난 구독, 주인 없는 구독
        jdbc.update("""
                INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew) VALUES
                ('apple', 'ext-ended', 41, 'com.example.pro', 'production', 'inactive', now() - interval '1 day', false),
                ('apple', 'ext-ownerless', NULL, 'com.example.pro', 'production', 'paid', now() + interval '5 days', true)""");
        String u = "&user=41";

        // 운영자만, 날수는 1~90, 요청 이름은 꼭
        assertEquals(404, post("request=r&days=3", false).status());
        for (String bad : new String[] {"request=r&days=0", "request=r&days=91", "days=3", "request=r", "request=a b&days=3", "request=r&days=x", "request=r&days=3&user=abc"}) {
            assertEquals(400, post(bad + (bad.contains("user=") ? "" : u), true).status(), bad);
        }
        // 미리 보기는 스토어를 부르지 않는다
        Resp dry = post("request=outage-1&days=3&dry=1" + u, true);
        assertEquals(200, dry.status());
        assertEquals(1, num(dry.body(), "targets"));
        assertEquals(true, dry.body().get("dry"));
        assertTrue(appleStore.extended.isEmpty());

        // 한 번 늘린다. 구독 줄의 만료일이 스토어의 답으로 맞춰진다
        Resp r = post("request=outage-1&days=3" + u, true);
        assertEquals(200, r.status());
        assertEquals(1, num(r.body(), "extended"));
        assertEquals(0, num(r.body(), "failed"));
        assertEquals(0, num(r.body(), "remaining"));
        assertEquals("outage-1", r.body().get("request"));
        assertEquals(expires.plus(3, ChronoUnit.DAYS), expiry(orig));
        assertEquals(java.util.List.of(orig + "+3"), appleStore.extended);

        // 같은 보상을 다시 실행해도 더 늘리지 않는다
        r = post("request=outage-1&days=3" + u, true);
        assertEquals(200, r.status());
        assertEquals(0, num(r.body(), "targets"));
        assertEquals(0, num(r.body(), "extended"));
        assertEquals(1, appleStore.extended.size());
        assertEquals(expires.plus(3, ChronoUnit.DAYS), expiry(orig));
        assertEquals(1, count("""
                SELECT count(*) FROM iap_extensions WHERE request_id='outage-1' AND original_id=? AND done_at IS NOT NULL
                  AND expires_before=? AND expires_after=? AND attempts=1""", orig, Timestamp.from(expires), Timestamp.from(expires.plus(3, ChronoUnit.DAYS))));

        // 스토어는 늘렸는데 응답을 못 받음: 실패로 남고, 다시 실행하면 스토어를 다시 부르지 않고 끝난 것으로 적는다
        appleStore.extendLost = true;
        r = post("request=outage-2&days=2" + u, true);
        assertEquals(1, num(r.body(), "failed"));
        assertEquals(1, num(r.body(), "remaining"));
        r = post("request=outage-2&days=2" + u, true);
        assertEquals(1, num(r.body(), "extended"));
        assertEquals(0, num(r.body(), "remaining"));
        assertEquals(expires.plus(5, ChronoUnit.DAYS), expiry(orig), "두 번 늘어나면 안 된다");
        assertEquals(0, appleStore.extended.stream().filter(s -> s.endsWith("+2")).count(), "응답을 못 받은 호출만 있었고 다시 부르지 않았다");

        // 같은 이름으로 날수를 바꾸면 하지 않는다
        jdbc.update("UPDATE iap_extensions SET done_at=NULL WHERE request_id='outage-2'");
        r = post("request=outage-2&days=7" + u, true);
        assertEquals(1, num(r.body(), "failed"));
        assertEquals(expires.plus(5, ChronoUnit.DAYS), expiry(orig));

        // 스토어가 거절하면(무료 체험 중 등) 사유를 남기고, 5번 뒤에는 더 시도하지 않는다
        appleStore.extendError = new StoreException(StoreException.Type.UNAVAILABLE, "apple 연장: 상태 403");
        for (int i = 0; i < 5; i++) {
            r = post("request=outage-3&days=1" + u, true);
            assertEquals(1, num(r.body(), "failed"), i + "번째 거절");
        }
        r = post("request=outage-3&days=1" + u, true);
        assertEquals(0, num(r.body(), "targets"));
        assertEquals(0, num(r.body(), "remaining"));
        assertEquals("apple 연장: 상태 403", jdbc.queryForObject("SELECT error FROM iap_extensions WHERE request_id='outage-3'", String.class));
        assertEquals(expires.plus(5, ChronoUnit.DAYS), expiry(orig), "거절됐는데 만료일이 바뀜");
        appleStore.extendError = null;
    }

    @Test
    void withoutUserFilterTakesEveryValidSubscriptionInBatches() throws Exception {
        Instant expires = Instant.now().plus(10, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS);
        appleStore.extended.clear();
        for (String[] s : new String[][] {{"51", "all-a", "apple"}, {"52", "all-b", "google"}}) {
            var store = s[2].equals("apple") ? appleStore : googleStore;
            store.purchases.put(s[1] + "-t", SubscriptionFlowTest.sub(s[2], s[1], s[1] + "-t", tokenOf(s[0]), expires));
            assertEquals(200, submit(s[0], s[2], "com.example.pro", s[1] + "-t", null).status());
        }
        Resp r = post("request=all-1&days=4", true);
        assertEquals(200, r.status());
        assertEquals(2, num(r.body(), "targets"));
        assertEquals(2, num(r.body(), "extended"));
        assertEquals(expires.plus(4, ChronoUnit.DAYS), expiry("all-a"));
        assertEquals(expires.plus(4, ChronoUnit.DAYS), expiry("all-b"));
        assertEquals(java.util.List.of("all-b+4"), googleStore.extended);
    }

    @Test
    void daysAreCheckedBeforeCallingTheStore() {
        // 실제 클라이언트가 없어도(null) 날수 검사에서 먼저 막힌다. 스토어 호출 자체는 시험하지 못했다
        IapExtender[] stores = {new AppleIapStore("com.example.app", new AppleIapStore.Side(null, null), null), new GoogleIapStore(null, "com.example.app")};
        for (IapExtender e : stores) {
            for (int days : new int[] {0, -1, 91}) {
                assertThrows(IllegalArgumentException.class, () -> e.extend("orig", days, "r"));
            }
        }
        assertFalse(IapExtender.MAX_DAYS < 90);
    }
}
