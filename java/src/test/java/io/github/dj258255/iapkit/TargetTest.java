package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Callable;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;

/** 대상이 있는 앱(예: 연도 같은 문자열 대상, 상한 3). Go의 purchase_test.go·store_test.go의 주요 사례 */
@Import(TargetTest.Rules.class)
class TargetTest extends IapTestBase {
    @Configuration
    static class Rules {
        @Bean
        IapRules rules() {
            return IapRules.builder().targetRequired(true).cap(3)
                    .validTarget(s -> s.matches("^(20[0-9]{2}|2[1-9][0-9]{2}|[3-9][0-9]{3})$")).build();
        }
    }

    @Autowired IapWorker worker;

    static io.github.dj258255.iapkit.store.Purchase unacked(io.github.dj258255.iapkit.store.Purchase p) {
        p.acknowledged = false;
        return p;
    }

    @SuppressWarnings("unchecked")
    static Map<String, Object> err(Resp r) { return (Map<String, Object>) r.body().get("error"); }

    /** 결제 의도를 남기고 (reservation, token)을 돌려준다 */
    Resp intent(String user, String target, int units) throws Exception {
        return call("POST", "/iap/intent", user, Map.of("target", target, "units", units));
    }

    /** 새 판매만 막기: 결제 의도와 sales만 바뀐다. 가진 것 조회는 그대로다(Go판 TestIAPSalesPaused) */
    @Test
    void salesPausedRejectsIntentOnly() throws Exception {
        assertEquals(true, call("GET", "/iap/me", "7", null).body().get("sales"));
        service.props.setSalesPaused(true);
        try {
            Resp me = call("GET", "/iap/me", "7", null);
            assertEquals(200, me.status());
            assertEquals(false, me.body().get("sales"));
            assertFalse(((java.util.List<?>) me.body().get("products")).isEmpty(), "막아도 상품 목록은 준다");
            Resp in = intent("7", "2026", 1);
            assertEquals(409, in.status());
            assertEquals("iap_sales_paused", err(in).get("code"));
            assertEquals(0, jdbc.queryForObject("SELECT count(*) FROM iap_reservations WHERE user_id = 7 AND expires_at > now()", Integer.class));
        } finally {
            service.props.setSalesPaused(false);
        }
        assertEquals(200, intent("7", "2026", 1).status());
    }

    @Test
    @SuppressWarnings("unchecked")
    void buyWithIntent() throws Exception {
        Resp in = intent("7", "2026", 1);
        assertEquals(200, in.status(), in.body().toString());
        String reservation = (String) in.body().get("reservation");
        String token = (String) in.body().get("token");
        assertNotNull(reservation);
        assertEquals(token, tokenOf("7"), "계정 연결 값은 계정마다 하나");
        appleStore.purchases.put("sh-1", fakePurchase("apple", "sh-1", "com.example.item.1", token, 0));
        Resp r = submit("7", "apple", "com.example.item.1", "sh-1", Map.of("reservation", reservation));
        assertEquals(200, r.status(), r.body().toString());
        assertEquals("granted", r.body().get("status"));
        assertEquals("2026", r.body().get("target"));
        assertEquals(1, ((Map<String, Object>) r.body().get("unitsByTarget")).get("2026"));
        assertEquals(0, count("SELECT count(*) FROM iap_reservations"), "쓴 결제 의도는 지운다");
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE confirmed_at IS NOT NULL"));
    }

    @Test
    void invalidTargetsRejected() throws Exception {
        assertEquals(400, intent("7", "02026", 1).status());
        assertEquals(400, intent("7", "1999", 1).status());
        assertEquals(400, intent("7", "", 1).status(), "대상이 필수인 앱");
        assertEquals(400, intent("7", "2026", 4).status(), "상한보다 많은 수량");
        assertEquals(400, submit("7", "apple", "com.example.item.1", "x", Map.of("target", "abc")).status());
    }

    @Test
    void targetMissingIsNotConsumed() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("sh-2", unacked(fakePurchase("apple", "sh-2", "com.example.item.1", token, 0)));
        Resp r = submit("7", "apple", "com.example.item.1", "sh-2", null);
        assertEquals(422, r.status());
        assertEquals("iap_target_missing", err(r).get("code"));
        assertTrue(appleStore.confirmed.isEmpty(), "대상을 모르면 소비하지 않는다");
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE target IS NULL"));
        // 앱이 대상을 붙여 다시 내면 받는다
        Resp again = submit("7", "apple", "com.example.item.1", "sh-2", Map.of("target", "2027"));
        assertEquals(200, again.status(), again.body().toString());
        assertEquals("already", again.body().get("status"));
        assertEquals("2027", again.body().get("target"));
        assertEquals(1, appleStore.confirmed.size());
    }

    @Test
    void capAndBusy() throws Exception {
        String token = tokenOf("7");
        // 3칸 묶음의 결제 의도를 잡으면 다른 기기의 결제 의도는 기다리라고 한다
        Resp three = intent("7", "2026", 3);
        assertEquals(200, three.status());
        Resp busy = intent("7", "2026", 1);
        assertEquals(409, busy.status());
        assertEquals("iap_target_busy", err(busy).get("code"));
        assertTrue(((Number) busy.body().get("retryAfter")).intValue() >= 1);
        assertNotNull(busy.raw().getResponse().getHeader("Retry-After"));
        // 취소하면 풀린다
        assertEquals(204, call("POST", "/iap/intent/release", "7", Map.of("reservation", three.body().get("reservation"))).status());
        assertEquals(200, intent("7", "2026", 1).status());
        // 남의 번호나 없는 번호의 release도 204
        assertEquals(204, call("POST", "/iap/intent/release", "8", Map.of("reservation", "nope")).status());

        // 3칸을 사고 나면 같은 대상은 더 못 산다
        appleStore.purchases.put("sh-3", fakePurchase("apple", "sh-3", "com.example.item.3", token, 0));
        assertEquals(200, submit("7", "apple", "com.example.item.3", "sh-3", Map.of("target", "2026")).status());
        Resp full = intent("7", "2026", 1);
        assertEquals(409, full.status());
        assertEquals("iap_cap_full", err(full).get("code"));
        assertEquals(200, intent("7", "2027", 1).status(), "다른 대상은 별개");
    }

    @Test
    @SuppressWarnings("unchecked")
    void overCapIsRefundedNotGranted() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-3", fakePurchase("apple", "a-3", "com.example.item.3", token, 0));
        assertEquals(200, submit("7", "apple", "com.example.item.3", "a-3", Map.of("target", "2026")).status());
        // 예약을 거치지 않고 한 칸을 더 샀다: 상한 초과. 애플은 개발자가 환불할 수 없다
        appleStore.purchases.put("a-1", fakePurchase("apple", "a-1", "com.example.item.1", token, 0));
        Resp r = submit("7", "apple", "com.example.item.1", "a-1", Map.of("target", "2026"));
        assertEquals(200, r.status());
        assertEquals(true, r.body().get("overCap"));
        assertEquals(false, r.body().get("autoRefund"));
        assertEquals(3, ((Map<String, Object>) r.body().get("unitsByTarget")).get("2026"), "넘은 거래는 세지 않는다");
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE kind='product_over_cap'"));
        // 구글은 서버가 환불을 요청한다
        String gtoken = tokenOf("9");
        googleStore.purchases.put("g-3", fakePurchase("google", "g-3", "com.example.item.3", gtoken, 0));
        assertEquals(200, submit("9", "google", "com.example.item.3", "g-3", Map.of("target", "2026")).status());
        var over = fakePurchase("google", "GPA.1", "com.example.item.1", gtoken, 0);
        over.originalTransactionId = "tok-over";
        googleStore.purchases.put("tok-over", over);
        Resp g = submit("9", "google", "com.example.item.1", "tok-over", Map.of("target", "2026"));
        assertEquals(200, g.status(), g.body().toString());
        assertEquals(true, g.body().get("overCap"));
        assertEquals(true, g.body().get("autoRefund"));
        assertEquals(List.of("GPA.1"), googleStore.refunded);
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE refund_requested_at IS NOT NULL"));
    }

    @Test
    void paidByOtherAccountGoesToOwner() throws Exception {
        String token7 = tokenOf("7");
        appleStore.purchases.put("sh-o", unacked(fakePurchase("apple", "sh-o", "com.example.item.1", token7, 0)));
        // 7이 결제했는데 8이 제출했다. 7의 결제 의도로 대상을 찾아 7에게 넣고 8에게는 409
        Resp in = intent("7", "2026", 1);
        assertEquals(200, in.status());
        Resp r = submit("8", "apple", "com.example.item.1", "sh-o", null);
        assertEquals(409, r.status());
        assertEquals("iap_other_account", err(r).get("code"));
        assertEquals(1, count("SELECT count(*) FROM iap_purchases p JOIN users u ON u.id=p.user_id WHERE p.user_id=7 AND p.target='2026'"));
        // 이미 7의 것인 거래를 8이 다시 내도 옮기지 않는다
        assertEquals(409, submit("8", "apple", "com.example.item.1", "sh-o", null).status());
        assertEquals(1, appleStore.confirmed.size());
    }

    @Test
    void ownerGoneIsRefundedNotGranted() throws Exception {
        String token7 = tokenOf("7");
        googleStore.purchases.put("tok-g", fakePurchase("google", "GPA.9", "com.example.item.1", token7, 0));
        googleStore.purchases.get("tok-g").originalTransactionId = "tok-g";
        appleStore.purchases.put("ap-g", fakePurchase("apple", "ap-g", "com.example.item.1", token7, 0));
        call("GET", "/iap/me", "8", null); // 낸 사람 8 (사용자 줄 만들기)
        jdbc.update("DELETE FROM users WHERE id=7"); // 결제한 7이 탈퇴(계정 연결 값도 함께 지워진다)
        Resp g = submit("8", "google", "com.example.item.1", "tok-g", null);
        assertEquals(409, g.status());
        assertEquals("iap_owner_gone", err(g).get("code"));
        assertEquals(List.of("GPA.9"), googleStore.refunded);
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE user_id IS NULL AND target IS NULL"));
        assertTrue(googleStore.confirmed.isEmpty(), "주지 않은 거래는 소비하지 않는다");
        // 다시 내도 같은 답, 환불은 한 번만
        assertEquals(409, submit("8", "google", "com.example.item.1", "tok-g", null).status());
        assertEquals(1, googleStore.refunded.size());
        // 애플은 사용자가 직접 환불을 요청해야 한다는 문구
        Resp a = submit("8", "apple", "com.example.item.1", "ap-g", null);
        assertEquals(409, a.status());
        assertEquals("iap_owner_gone", err(a).get("code"));
        assertEquals(IapRules.DEFAULT_MESSAGES.get("iap_owner_apple"), err(a).get("message"));
    }

    @Test
    void sweepRefundAsksStoreForOrderIdAndNeverSendsPurchaseToken() throws Exception {
        // 주문 ID가 없는 구매(프로모션 코드): 대조가 구매 토큰을 주문 ID처럼 환불 API에 보내면 안 된다. 스토어에 다시 물어 주문 ID가 없으면 그만둔다
        String token7 = tokenOf("7");
        var promo = fakePurchase("google", "", "com.example.item.1", token7, 0);
        promo.originalTransactionId = "tok-promo";
        promo.acknowledged = false; // 소비하지 않은 구매라야 대조가 다시 뽑는다
        googleStore.purchases.put("tok-promo", promo);
        call("GET", "/iap/me", "8", null);
        jdbc.update("DELETE FROM users WHERE id=7");
        Resp g = submit("8", "google", "com.example.item.1", "tok-promo", null);
        assertEquals(409, g.status());
        assertTrue(googleStore.refunded.isEmpty());
        // 제출 때 이미 그만뒀다. 시도 횟수를 되돌려 대조가 다시 뽑게 한다
        jdbc.update("UPDATE iap_purchases SET refund_attempts=0, created_at=now()-interval '3 hours', updated_at=now()-interval '3 hours'");
        jdbc.update("UPDATE iap_purchases SET created_at=now()-interval '1 hour'"); // 3일 안
        worker.sweepOnce();
        assertTrue(googleStore.refunded.isEmpty(), "구매 토큰을 주문 ID로 보냄: " + googleStore.refunded);
        assertEquals(20, count("SELECT refund_attempts FROM iap_purchases"), "주문 ID가 없으면 시도 상한으로 올려 대조에서 뺀다");
    }

    @Test
    void sweepRefundsUsingOrderIdFromStore() throws Exception {
        String token7 = tokenOf("7");
        var p = fakePurchase("google", "GPA.77", "com.example.item.1", token7, 0);
        p.originalTransactionId = "tok-77";
        p.acknowledged = false;
        googleStore.purchases.put("tok-77", p);
        call("GET", "/iap/me", "8", null);
        jdbc.update("DELETE FROM users WHERE id=7");
        googleStore.refundError = new RuntimeException("503");
        assertEquals(409, submit("8", "google", "com.example.item.1", "tok-77", null).status());
        assertTrue(googleStore.refunded.isEmpty());
        googleStore.refundError = null;
        jdbc.update("UPDATE iap_purchases SET updated_at=now()-interval '3 hours', created_at=now()-interval '1 hour'");
        worker.sweepOnce();
        assertEquals(List.of("GPA.77"), googleStore.refunded);
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE refund_requested_at IS NOT NULL"));
    }

    @Test
    void concurrentSubmitGrantsOnce() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("race", fakePurchase("apple", "race", "com.example.item.1", token, 0));
        appleStore.delay = java.time.Duration.ofMillis(100); // 스토어 조회가 겹치게
        int n = 8;
        ExecutorService pool = Executors.newFixedThreadPool(n);
        CountDownLatch go = new CountDownLatch(1);
        List<Future<Resp>> fs = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            Callable<Resp> c = () -> {
                go.await();
                return submit("7", "apple", "com.example.item.1", "race", Map.of("target", "2026"));
            };
            fs.add(pool.submit(c));
        }
        go.countDown();
        int granted = 0, already = 0;
        for (Future<Resp> f : fs) {
            Resp r = f.get();
            assertEquals(200, r.status(), r.body().toString());
            if ("granted".equals(r.body().get("status"))) granted++;
            else if ("already".equals(r.body().get("status"))) already++;
        }
        pool.shutdown();
        assertEquals(1, granted);
        assertEquals(n - 1, already);
        assertEquals(1, count("SELECT count(*) FROM iap_purchases"));
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE kind='purchase_done'"), "결제 완료 고지도 한 번");
        assertEquals(1, count("SELECT coalesce(sum(p.units),0)::int FROM iap_purchases b JOIN iap_products p USING (route, product_id)"));
    }

    @Test
    void confirmIsRetriedByWorker() throws Exception {
        String token = tokenOf("7");
        var p = fakePurchase("apple", "cf-1", "com.example.item.1", token, 0);
        p.acknowledged = false;
        appleStore.purchases.put("cf-1", p);
        appleStore.confirmError = new RuntimeException("store down");
        Resp r = submit("7", "apple", "com.example.item.1", "cf-1", Map.of("target", "2026"));
        assertEquals(200, r.status(), "확인이 실패해도 지급은 유지한다");
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE confirmed_at IS NULL"));
        // 대조는 1분 지난 거래부터 다시 본다
        jdbc.update("UPDATE iap_purchases SET created_at = now() - interval '5 minutes'");
        appleStore.confirmError = null;
        worker.sweepOnce();
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE confirmed_at IS NULL"));
        assertEquals(List.of("cf-1"), appleStore.confirmed);
    }

    @Test
    void confirmLostRaceIsRecorded() throws Exception {
        // 앱 제출과 스토어 알림이 같은 거래를 거의 같이 확인하면 늦은 쪽은 거절당한다. 스토어에 다시 물어 이미 끝났으면 바로 확인 완료로 적는다
        String token = tokenOf("7");
        var p = fakePurchase("apple", "lr-1", "com.example.item.1", token, 0);
        p.acknowledged = false;
        appleStore.purchases.put("lr-1", p);
        appleStore.loseRace = true;
        assertEquals(200, submit("7", "apple", "com.example.item.1", "lr-1", Map.of("target", "2026")).status());
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE confirmed_at IS NULL"), "이미 확인된 거래가 미확인으로 남음");
        // 스토어도 아직 확인 안 됐다고 하면(진짜 실패) 미확인으로 남긴다
        appleStore.loseRace = false;
        appleStore.confirmError = new RuntimeException("400");
        var q = fakePurchase("apple", "lr-2", "com.example.item.1", token, 0);
        q.acknowledged = false;
        appleStore.purchases.put("lr-2", q);
        assertEquals(200, submit("7", "apple", "com.example.item.1", "lr-2", Map.of("target", "2026")).status());
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE confirmed_at IS NULL"));
    }

    @Test
    @SuppressWarnings("unchecked")
    void refundNotificationRevokes() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("rf-1", fakePurchase("apple", "rf-1", "com.example.item.3", token, 0));
        assertEquals(200, submit("7", "apple", "com.example.item.3", "rf-1", Map.of("target", "2026")).status());
        // 스토어가 환불했고 알림이 온다
        appleStore.purchases.get("rf-1").state = State.REVOKED;
        appleStore.purchases.get("rf-1").revokedAt = Instant.now();
        Resp n = call("POST", "/iap/notifications/apple", null, Map.of("id", "n-1", "type", "REFUND", "targetKind", "product", "targetId", "rf-1"));
        assertEquals(200, n.status());
        assertEquals(200, call("POST", "/iap/notifications/apple", null, Map.of("id", "n-1", "type", "REFUND", "targetKind", "product", "targetId", "rf-1")).status());
        assertEquals(1, count("SELECT count(*) FROM iap_notifications"), "같은 알림은 한 번만 저장");
        worker.sweepOnce();
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE state='revoked' AND revoked_at IS NOT NULL"));
        assertEquals(1, count("SELECT count(*) FROM iap_notifications WHERE result='processed'"));
        Resp me = call("GET", "/iap/me", "7", null);
        assertTrue(((Map<String, Object>) me.body().get("unitsByTarget")).isEmpty());
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE kind='product_refunded'"));
        // 환불된 거래를 다시 내면 환불됐다고 답한다
        Resp again = submit("7", "apple", "com.example.item.3", "rf-1", Map.of("target", "2026"));
        assertEquals(409, again.status());
        assertEquals("iap_purchase_refunded", err(again).get("code"));
        // 애플의 환불 되돌림: 다시 paid로
        appleStore.purchases.get("rf-1").state = State.PAID;
        appleStore.purchases.get("rf-1").revokedAt = null;
        call("POST", "/iap/notifications/apple", null, Map.of("id", "n-2", "type", "REFUND_REVERSED", "targetKind", "product", "targetId", "rf-1"));
        worker.sweepOnce();
        me = call("GET", "/iap/me", "7", null);
        assertEquals(3, ((Map<String, Object>) me.body().get("unitsByTarget")).get("2026"));
    }

    @Test
    void notificationRequestHandling() throws Exception {
        assertEquals(200, call("POST", "/iap/notifications/apple", null, Map.of("app", "other")).status(), "다른 앱 알림은 받았다고 답하고 버린다");
        assertEquals(500, call("POST", "/iap/notifications/apple", null, Map.of("bad", "signature")).status(), "서명 실패는 5xx로 스토어가 다시 보내게");
        assertEquals(400, call("POST", "/iap/notifications/apple", null, Map.of("x", 1)).status(), "형식 오류");
        assertEquals(200, call("POST", "/iap/notifications/apple", null, Map.of("id", "t-1", "type", "TEST", "test", true)).status());
        assertEquals(1, count("SELECT count(*) FROM iap_notifications WHERE result='ignored'"));
        assertEquals(404, call("POST", "/iap/notifications/google", null, Map.of("id", "g")).status(), "구글 푸시 인증이 없으면 경로를 열지 않는다");
        assertNull(null);
        assertFalse(false);
    }
}
