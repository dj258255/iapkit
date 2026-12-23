package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import io.github.dj258255.iapkit.store.StoreException;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/**
 * 구독의 갱신, 유예(grace), 해지 예약, 만료, 환불, 복원 흐름(Go의 renewal·notify·hardening·purchase 시험의 구독 사례).
 * 스토어는 가짜이고, 알림은 가짜 스토어가 읽는 JSON({"id","type","targetKind","targetId","originalId",...})으로 보낸다.
 */
@Import(SubscriptionFlowTest.Auth.class)
class SubscriptionFlowTest extends IapTestBase {
    @Configuration
    static class Auth {
        @Bean
        IapPushAuth pushAuth() {
            return h -> {
                if (!"Bearer pubsub".equals(h)) throw new SecurityException("bad token");
            };
        }
    }

    @Autowired IapWorker worker;
    @Autowired IapNotifications notifications;

    private int seq;

    String id(String prefix) { return prefix + "-" + (++seq); }

    /** 구독 거래. orig는 원 거래 ID, txn은 이번 거래 ID */
    static Purchase sub(String route, String orig, String txn, String account, Instant expires) {
        Purchase p = fakePurchase(route, txn, "com.example.pro", account, 0);
        p.originalTransactionId = orig;
        p.expiresAt = expires;
        p.autoRenew = true;
        return p;
    }

    /** 스토어에 거래를 넣는다. 가짜 스토어는 거래 ID(조회 대상)로 찾는다 */
    void put(Purchase p) {
        (p.route.equals("apple") ? appleStore : googleStore).purchases.put(p.transactionId, p);
    }

    int notify(String route, String noticeId, String txn, String orig) throws Exception {
        Map<String, Object> n = new LinkedHashMap<>();
        n.put("id", noticeId);
        n.put("type", "DID_RENEW");
        n.put("targetKind", "subscription");
        n.put("targetId", txn);
        n.put("originalId", orig);
        var req = MockMvcRequestBuilders.post("/iap/notifications/" + route).contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsBytes(n));
        if (route.equals("google")) req.header("Authorization", "Bearer pubsub");
        return mvc.perform(req).andReturn().getResponse().getStatus();
    }

    /** 알림 한 건을 보내고 대조를 한 번 돌린다(알림 처리 단계가 스토어에 다시 물어 구독을 맞춘다) */
    void resync(String route, String txn, String orig) throws Exception {
        assertEquals(200, notify(route, id("n"), txn, orig));
        worker.sweepOnce();
    }

    @SuppressWarnings("unchecked")
    boolean pro(String user) throws Exception {
        return ((List<Object>) call("GET", "/iap/me", user, null).body().get("entitlements")).contains("pro");
    }

    @SuppressWarnings("unchecked")
    Map<String, Object> subscription(String user) throws Exception {
        return (Map<String, Object>) call("GET", "/iap/me", user, null).body().get("subscription");
    }

    int notices(String kind) { return count("SELECT count(*) FROM iap_notices WHERE kind=?", kind); }

    String noticeResult(String route, String id) {
        return jdbc.queryForObject("SELECT result || '|' || attempts || '|' || coalesce(error,'') FROM iap_notifications WHERE route=? AND notification_id=?", String.class, route, id);
    }

    // ---- 갱신 ----

    @Test
    void renewalAndOrderOfNotices() throws Exception {
        String token = tokenOf("7");
        Instant first = Instant.now().plus(1, ChronoUnit.HOURS);
        put(sub("apple", "orig-1", "txn-1", token, first));
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-1", null).status());
        // 스토어에서 갱신됨: 새 거래와 새 만료일
        Instant renewed = Instant.now().plus(31, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS);
        put(sub("apple", "orig-1", "txn-2", token, renewed));
        // 알림이 겹치고 순서가 섞여 와도 결과는 스토어의 지금 상태다
        List<String[]> notes = new ArrayList<>(List.of(
                new String[] {"a", "txn-2"}, new String[] {"b", "txn-1"}, new String[] {"c", "txn-2"}, new String[] {"a", "txn-2"}));
        Collections.shuffle(notes, new java.util.Random(7));
        for (String[] n : notes) assertEquals(200, notify("apple", n[0], n[1], "orig-1"));
        worker.sweepOnce();
        for (String n : List.of("a", "b", "c")) assertTrue(noticeResult("apple", n).startsWith("processed|1|"), noticeResult("apple", n));
        Map<String, Object> s = subscription("7");
        assertEquals(IapLedger.stamp(renewed), s.get("expiresAt"));
        assertEquals(true, s.get("active"));
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='orig-1'"));
        assertEquals(2, count("SELECT count(*) FROM iap_purchases WHERE original_id='orig-1'"));
        assertEquals(2, notices("purchase_done"), "처음 결제와 갱신 결제를 한 번씩만 알린다");
        assertEquals(2, count("SELECT count(*) FROM iap_notices n JOIN iap_purchases p ON n.dedupe_key = 'purchase_done:' || p.route || ':' || p.transaction_id"
                + " WHERE p.original_id='orig-1' AND (n.params->>'purchasedAt')::timestamptz = date_trunc('second', p.purchased_at)"), "고지의 결제일은 거래의 결제 시각이다");
        // 한 번 처리한 알림은 다시 처리하지 않는다
        worker.sweepOnce();
        assertTrue(noticeResult("apple", "a").startsWith("processed|1|"));
    }

    @Test
    void transferKeepsOwnerAfterNotice() throws Exception {
        String a = tokenOf("7");
        tokenOf("8");
        put(sub("apple", "orig-t", "txn-t", a, Instant.now().plus(1, ChronoUnit.HOURS)));
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-t", null).status());
        assertEquals(200, submit("8", "apple", "com.example.pro", "txn-t", Map.of("restore", true)).status());
        resync("apple", "txn-t", "orig-t");
        // 스토어는 옮긴 뒤에도 옛 주인의 계정 연결 값을 보낸다. 알림이 주인을 되돌리면 안 된다
        assertFalse(pro("7"));
        assertTrue(pro("8"));
    }

    // ---- 유예, 해지 예약, 만료 ----

    @Test
    void graceThenExpired() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-g", "txn-g", token, Instant.now().plus(30, ChronoUnit.DAYS));
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-g", null).status());
        assertEquals(0, notices("payment_failed"));

        // 갱신 결제가 실패했다: 만료 시각은 지났지만 유예 중이라 권한이 있다
        p.expiresAt = Instant.now().minus(1, ChronoUnit.HOURS);
        p.graceUntil = Instant.now().plus(2, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS);
        resync("apple", "txn-g", "orig-g");
        assertTrue(pro("7"), "유예 중에는 권한을 유지한다");
        assertEquals(1, notices("payment_failed"));
        assertNotNull(subscription("7").get("graceUntil"));
        // 같은 유예를 다시 확인해도 고지는 한 번
        resync("apple", "txn-g", "orig-g");
        assertEquals(1, notices("payment_failed"));
        assertEquals(0, notices("expired"));

        // 유예가 끝나도 결제가 안 됐다: 권한 없음, 만료 고지 한 번
        p.state = State.INACTIVE;
        p.graceUntil = null;
        p.autoRenew = false;
        resync("apple", "txn-g", "orig-g");
        assertFalse(pro("7"));
        assertEquals(1, notices("expired"));
        resync("apple", "txn-g", "orig-g");
        assertEquals(1, notices("expired"), "같은 만료는 한 번만 알린다");

        // 결제 재시도가 늦게 성공해 되살아난다(만료된 지 60일 안은 대조가 다시 본다)
        p.state = State.PAID;
        p.expiresAt = Instant.now().plus(30, ChronoUnit.DAYS);
        p.autoRenew = true;
        resync("apple", "txn-g", "orig-g");
        assertTrue(pro("7"));
    }

    @Test
    void graceOnSubmitKeepsEntitlement() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-gs", "txn-gs", token, Instant.now().minus(1, ChronoUnit.HOURS));
        p.graceUntil = Instant.now().plus(1, ChronoUnit.HOURS);
        put(p);
        Resp r = submit("7", "apple", "com.example.pro", "txn-gs", null);
        assertEquals(200, r.status(), r.body().toString());
        assertTrue(pro("7"), "유예 중이면 만료 시각이 지나도 권한이 있다");
    }

    @Test
    void cancelScheduledKeepsEntitlementUntilExpiry() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("google", "gtok-c", "GPA.c1", token, Instant.now().plus(10, ChronoUnit.DAYS));
        p.originalTransactionId = "gtok-c";
        googleStore.purchases.put("gtok-c", p);
        assertEquals(200, submit("7", "google", "com.example.pro", "gtok-c", null).status());
        assertEquals(0, notices("cancel_scheduled"));

        // 해지했지만 기간이 남았다(구글 CANCELED는 만료일까지 유효)
        p.autoRenew = false;
        resync("google", "gtok-c", "gtok-c");
        assertTrue(pro("7"));
        assertEquals(1, notices("cancel_scheduled"));
        assertEquals(false, subscription("7").get("autoRenew"));
        resync("google", "gtok-c", "gtok-c");
        assertEquals(1, notices("cancel_scheduled"), "같은 해지 접수는 한 번만");

        // 기간이 끝나면 권한이 없고 만료 고지
        p.state = State.INACTIVE;
        p.expiresAt = Instant.now().minus(1, ChronoUnit.MINUTES);
        resync("google", "gtok-c", "gtok-c");
        assertFalse(pro("7"));
        assertEquals(1, notices("expired"));
    }

    @Test
    void expiredNoticeSkippedWhenStillEntitled() throws Exception {
        // 같은 권한의 다른 구독이 유효한데 한 구독이 끝나면 만료 고지를 쓰지 않는다. 마지막 구독이 끝날 때는 쓴다
        String token = tokenOf("7");
        Purchase a = sub("apple", "orig-a", "txn-a", token, Instant.now().plus(1, ChronoUnit.MINUTES));
        Purchase b = sub("apple", "orig-b", "txn-b", token, Instant.now().plus(30, ChronoUnit.DAYS));
        put(a);
        put(b);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-a", Map.of("restore", true)).status());
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-b", Map.of("restore", true)).status());
        a.state = State.INACTIVE;
        a.expiresAt = Instant.now().minus(1, ChronoUnit.MINUTES);
        a.autoRenew = false;
        resync("apple", "txn-a", "orig-a");
        assertEquals(0, notices("expired"), "다른 구독이 유효한데 만료 고지를 씀");
        assertTrue(pro("7"));
        b.state = State.INACTIVE;
        b.expiresAt = Instant.now().minus(1, ChronoUnit.MINUTES);
        b.autoRenew = false;
        resync("apple", "txn-b", "orig-b");
        assertEquals(1, notices("expired"));
        assertFalse(pro("7"));
    }

    @Test
    void renewalOfSubscriptionWhoseOwnerLeftIsNotRecordedAgainstNobody() throws Exception {
        // 구독 줄의 주인이 탈퇴해 없으면(user_id NULL) 상태만 고치고, 갱신 거래를 주인 없이 원장에 넣지 않는다
        String token = tokenOf("7");
        put(sub("apple", "orig-l", "txn-l1", token, Instant.now().plus(1, ChronoUnit.HOURS)));
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-l1", null).status());
        jdbc.update("DELETE FROM users WHERE id=7");
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='orig-l' AND user_id IS NULL"));
        put(sub("apple", "orig-l", "txn-l2", token, Instant.now().plus(40, ChronoUnit.DAYS)));
        resync("apple", "txn-l2", "orig-l");
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='txn-l2'"));
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='orig-l' AND expires_at > now() + interval '30 days'"), "상태는 고친다");
    }

    // ---- 환불 ----

    @Test
    void subscriptionRefundAndReversal() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-r", "txn-r", token, Instant.now().plus(1, ChronoUnit.HOURS));
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-r", null).status());
        p.state = State.REVOKED;
        p.revokedAt = Instant.now();
        resync("apple", "txn-r", "orig-r");
        assertFalse(pro("7"), "환불된 구독에 권한이 남음");
        assertEquals(1, notices("subscription_refunded"));
        assertEquals("revoked", jdbc.queryForObject("SELECT state FROM iap_purchases WHERE transaction_id='txn-r'", String.class));
        // 환불된 거래를 다시 내면 환불됐다고 답한다
        Resp again = submit("7", "apple", "com.example.pro", "txn-r", null);
        assertEquals(409, again.status());
        // 같은 환불이 다시 와도 고지는 한 번
        resync("apple", "txn-r", "orig-r");
        assertEquals(1, notices("subscription_refunded"));
        // 애플의 환불 되돌림
        p.state = State.PAID;
        p.revokedAt = null;
        resync("apple", "txn-r", "orig-r");
        assertTrue(pro("7"));
        assertEquals("paid", jdbc.queryForObject("SELECT state FROM iap_purchases WHERE transaction_id='txn-r'", String.class));
    }

    @Test
    void googleSubscriptionVoidedByOrderId() throws Exception {
        // 구글 구독 갱신 거래의 환불은 주문 ID로 원장 줄을 찾는다. 그 뒤 다른 알림이 와도 환불 표시가 남는다
        String token = tokenOf("7");
        Purchase p = sub("google", "gtok-v", "GPA.v1", token, Instant.now().plus(1, ChronoUnit.HOURS));
        googleStore.purchases.put("gtok-v", p);
        assertEquals(200, submit("7", "google", "com.example.pro", "gtok-v", null).status());
        Map<String, Object> n = new LinkedHashMap<>();
        n.put("id", "void-1");
        n.put("type", "voided/1");
        n.put("voided", true);
        n.put("orderId", "GPA.v1");
        n.put("targetKind", "subscription");
        n.put("targetId", "gtok-v");
        n.put("originalId", "gtok-v");
        assertEquals(200, mvc.perform(MockMvcRequestBuilders.post("/iap/notifications/google").header("Authorization", "Bearer pubsub")
                .contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsBytes(n))).andReturn().getResponse().getStatus());
        worker.sweepOnce();
        resync("google", "gtok-v", "gtok-v"); // 조회는 계속 "결제됨"이라고 답해도
        assertEquals("revoked", jdbc.queryForObject("SELECT state FROM iap_purchases WHERE transaction_id='GPA.v1'", String.class));
    }

    @Test
    void refundedSubscriptionOnSubmitIsSyncedAndRejected() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-rs", "txn-rs", token, Instant.now().plus(1, ChronoUnit.HOURS));
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-rs", null).status());
        p.state = State.REVOKED;
        p.revokedAt = Instant.now();
        // 환불 알림을 놓쳤다: 제출에서 스토어가 환불이라고 답하면 409이고 원장·구독 줄도 고친다
        Resp r = submit("7", "apple", "com.example.pro", "txn-rs", null);
        assertEquals(409, r.status());
        assertFalse(pro("7"));
        assertEquals("revoked", jdbc.queryForObject("SELECT state FROM iap_subscriptions WHERE original_id='orig-rs'", String.class));
    }

    // ---- 제출 ----

    @Test
    void restoreMovesSubscriptionAndRenewalAddsTransaction() throws Exception {
        String a = tokenOf("7");
        tokenOf("8");
        put(sub("apple", "orig-m", "txn-m", a, Instant.now().plus(1, ChronoUnit.HOURS)));
        Resp first = submit("7", "apple", "com.example.pro", "txn-m", null);
        assertEquals("granted", first.body().get("status"));
        assertEquals("already", submit("7", "apple", "com.example.pro", "txn-m", null).body().get("status"));
        // 다른 계정은 그냥은 못 가져간다
        Resp other = submit("8", "apple", "com.example.pro", "txn-m", null);
        assertEquals(409, other.status());
        // 구매 복원이면 옮긴다. 한 번에 한 계정만 가진다
        assertEquals(200, submit("8", "apple", "com.example.pro", "txn-m", Map.of("restore", true)).status());
        assertFalse(pro("7"));
        assertTrue(pro("8"));
        // 옮겨 받은 계정은 계정 연결 값이 옛 주인의 것이어도 그냥 제출할 수 있다
        assertEquals("already", submit("8", "apple", "com.example.pro", "txn-m", null).body().get("status"));
        // 원래 계정은 복원 없이는 되찾지 못한다
        assertEquals(409, submit("7", "apple", "com.example.pro", "txn-m", null).status());
        // 갱신: 같은 줄기에 새 거래. 구독 줄은 하나로 유지되고 거래 줄은 늘어난다
        put(sub("apple", "orig-m", "txn-m2", a, Instant.now().plus(48, ChronoUnit.HOURS)));
        assertEquals(200, submit("8", "apple", "com.example.pro", "txn-m2", null).status());
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='orig-m'"));
        assertEquals(2, count("SELECT count(*) FROM iap_purchases WHERE original_id='orig-m'"));
    }

    @Test
    @SuppressWarnings("unchecked")
    void inactiveSubscriptionIsRecordedWithoutEntitlement() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-i", "txn-i", token, Instant.now().minus(1, ChronoUnit.HOURS));
        p.state = State.INACTIVE;
        put(p);
        Resp r = submit("7", "apple", "com.example.pro", "txn-i", Map.of("restore", true));
        assertEquals(200, r.status());
        assertEquals("inactive", r.body().get("status"));
        assertFalse(pro("7"));
        Map<String, Object> s = (Map<String, Object>) r.body().get("subscription");
        assertEquals(false, s.get("active"));
        assertEquals("inactive", s.get("state"));
        // 만료 시각은 지났는데 스토어 상태를 아직 못 받아 "결제됨"으로 남은 줄: /iap/me는 정상 응답해야 한다(유예 끝이 NULL일 때의 회귀)
        jdbc.update("UPDATE iap_subscriptions SET state='paid', expires_at=now()-interval '1 minute', grace_until=NULL WHERE original_id='orig-i'");
        Resp me = call("GET", "/iap/me", "7", null);
        assertEquals(200, me.status());
        assertFalse(pro("7"));
        assertEquals("paid", ((Map<String, Object>) me.body().get("subscription")).get("state"));
    }

    @Test
    void pendingSubscriptionIsNotGranted() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("google", "gtok-p", "GPA.p", token, Instant.now().plus(1, ChronoUnit.DAYS));
        p.state = State.PENDING;
        googleStore.purchases.put("gtok-p", p);
        Resp r = submit("7", "google", "com.example.pro", "gtok-p", null);
        assertEquals(202, r.status());
        assertEquals("pending", r.body().get("status"));
        assertFalse(pro("7"));
        assertEquals(0, count("SELECT count(*) FROM iap_subscriptions"));
        assertTrue(googleStore.confirmed.isEmpty());
    }

    @Test
    void sandboxSubscriptionIsRejectedWhenSwitchOff() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-sb", "txn-sb", token, Instant.now().plus(1, ChronoUnit.HOURS));
        p.env = Env.SANDBOX;
        put(p);
        Resp r = submit("7", "apple", "com.example.pro", "txn-sb", null);
        assertEquals(422, r.status());
        assertEquals("iap_sandbox_not_allowed", ((Map<?, ?>) r.body().get("error")).get("code"));
        assertFalse(pro("7"));
        assertEquals(0, count("SELECT count(*) FROM iap_subscriptions"));
    }

    @Test
    void otherAppAndUnknownProductAreRejected() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-x", "txn-x", token, Instant.now().plus(1, ChronoUnit.HOURS));
        p.bundleId = "com.example.other";
        put(p);
        Resp r = submit("7", "apple", "com.example.pro", "txn-x", null);
        assertEquals(422, r.status());
        assertEquals("iap_purchase_rejected", ((Map<?, ?>) r.body().get("error")).get("code"));
        Purchase q = sub("apple", "orig-y", "txn-y", token, Instant.now().plus(1, ChronoUnit.HOURS));
        q.productId = "com.example.unlisted";
        put(q);
        Resp u = submit("7", "apple", "com.example.pro", "txn-y", null);
        assertEquals(422, u.status());
        assertEquals("iap_unknown_product", ((Map<?, ?>) u.body().get("error")).get("code"));
        assertEquals(0, count("SELECT count(*) FROM iap_subscriptions"));
    }

    @Test
    void subscriptionBoughtOnOtherAccountTokenNeedsRestore() throws Exception {
        // 계정 연결 값이 다른 계정의 것이면 거절하고, 복원이면 옮긴다. 값이 빈 거래(앱 밖 구매)는 낸 사람에게 붙는다
        String a = tokenOf("7");
        tokenOf("8");
        put(sub("apple", "orig-w", "txn-w", a, Instant.now().plus(1, ChronoUnit.HOURS)));
        Resp r = submit("8", "apple", "com.example.pro", "txn-w", null);
        assertEquals(409, r.status());
        assertEquals("iap_other_account", ((Map<?, ?>) r.body().get("error")).get("code"));
        put(sub("apple", "orig-n", "txn-n", "", Instant.now().plus(1, ChronoUnit.HOURS)));
        assertEquals(200, submit("8", "apple", "com.example.pro", "txn-n", null).status());
        assertTrue(pro("8"));
    }

    // ---- 알림이 먼저 오는 경우, 재시도, 대조 ----

    @Test
    void noticeBeforeSubmitGrantsByAccountTokenAndConfirms() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("google", "gtok-nb", "GPA.nb", token, Instant.now().plus(1, ChronoUnit.HOURS));
        p.acknowledged = false;
        googleStore.purchases.put("gtok-nb", p);
        resync("google", "gtok-nb", "gtok-nb");
        assertTrue(pro("7"), "알림만으로 지급");
        assertEquals(List.of("gtok-nb"), googleStore.confirmed, "앱이 꺼져 있어도 3일 기한을 지키게 서버가 확인한다");
        assertEquals(1, notices("purchase_done"));
        // 뒤늦게 앱이 같은 구매를 내도 한 번만 센다
        Resp r = submit("7", "google", "com.example.pro", "gtok-nb", null);
        assertEquals("already", r.body().get("status"));
        assertEquals(1, notices("purchase_done"));
        assertEquals(1, count("SELECT count(*) FROM iap_purchases"));
    }

    @Test
    void noticeWithUnknownOwnerCreatesNothing() throws Exception {
        put(sub("apple", "orig-u", "txn-u", "", Instant.now().plus(1, ChronoUnit.HOURS)));
        resync("apple", "txn-u", "orig-u");
        assertEquals(0, count("SELECT count(*) FROM iap_subscriptions"));
        assertTrue(noticeResult("apple", jdbc.queryForObject("SELECT notification_id FROM iap_notifications", String.class)).startsWith("processed|1|주인을 모르는 구독"));
    }

    @Test
    void failedNoticeIsRetriedWithBackoff() throws Exception {
        String token = tokenOf("7");
        put(sub("apple", "orig-f", "txn-f", token, Instant.now().plus(1, ChronoUnit.HOURS)));
        assertEquals(200, notify("apple", "nf-1", "txn-f", "orig-f"));
        appleStore.lookupError = new StoreException(StoreException.Type.UNAVAILABLE, "timeout");
        worker.sweepOnce();
        assertTrue(noticeResult("apple", "nf-1").startsWith("failed|1|"), noticeResult("apple", "nf-1"));
        appleStore.lookupError = null;
        worker.sweepOnce(); // 방금 실패한 것은 바로 다시 시도하지 않는다
        assertTrue(noticeResult("apple", "nf-1").startsWith("failed|1|"));
        jdbc.update("UPDATE iap_notifications SET processed_at=now()-interval '10 minutes' WHERE notification_id='nf-1'");
        worker.sweepOnce();
        assertTrue(noticeResult("apple", "nf-1").startsWith("processed|2|"), noticeResult("apple", "nf-1"));
        assertTrue(pro("7"));
    }

    @Test
    void pendingNoticesWindowIs30Days() {
        for (var e : Map.of("d20", 20, "d31", 31).entrySet()) {
            jdbc.update("INSERT INTO iap_notifications(route,notification_id,kind,payload) VALUES('apple',?,'REFUND','{}')", e.getKey());
            jdbc.update("UPDATE iap_notifications SET result='failed', attempts=3, received_at=now()-make_interval(days => ?), processed_at=now()-interval '1 day' WHERE notification_id=?",
                    e.getValue(), e.getKey());
        }
        var got = notifications.pending(1000).stream().map(r -> r.id()).toList();
        assertTrue(got.contains("d20"), "20일 된 알림은 다시 시도해야 한다");
        assertFalse(got.contains("d31"), "31일 된 알림은 그만둔다");
    }

    @Test
    void sweepRechecksSubscriptionsOnceADay() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-d", "txn-d", token, Instant.now().plus(300, ChronoUnit.DAYS));
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-d", null).status());
        // 환불됐는데 알림이 오지 않았다. 방금 확인한 구독은 바로 다시 묻지 않는다
        p.state = State.REVOKED;
        worker.sweepOnce();
        assertTrue(pro("7"), "방금 확인한 구독을 바로 다시 물음(하루에 한 번이어야 함)");
        jdbc.update("UPDATE iap_subscriptions SET updated_at=now()-interval '25 hours' WHERE original_id='orig-d'");
        worker.sweepOnce();
        assertFalse(pro("7"), "하루가 지나도 다시 묻지 않아 환불된 구독이 유효로 남음");
        // 환불이 되돌려졌는데 알림이 오지 않았다. 환불된 구독도 만료 전이면 하루에 한 번 다시 묻는다
        p.state = State.PAID;
        jdbc.update("UPDATE iap_subscriptions SET updated_at=now()-interval '25 hours' WHERE original_id='orig-d'");
        worker.sweepOnce();
        assertTrue(pro("7"));
    }

    @Test
    void sweepRefreshesExpiredSubscriptionAndFinalizesUnknownOne() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-e", "txn-e", token, Instant.now().plus(1, ChronoUnit.HOURS));
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-e", null).status());
        Runnable age = () -> jdbc.update("UPDATE iap_subscriptions SET expires_at=now()-interval '1 minute', updated_at=now()-interval '1 hour' WHERE original_id='orig-e'");
        age.run();
        try {
            assertFalse(pro("7"));
            worker.sweepOnce();
            assertTrue(pro("7"), "만료 뒤 재확인으로 갱신이 반영되지 않음");
            // 방금 확인한 구독은 다시 묻지 않는다
            p.expiresAt = Instant.now().plus(72, ChronoUnit.HOURS);
            Object before = subscription("7").get("expiresAt");
            worker.sweepOnce();
            assertEquals(before, subscription("7").get("expiresAt"));
            // 스토어가 더는 그 구독을 모르면 권한 없음으로 확정하고 만료 고지를 쓴다
            age.run();
            appleStore.purchases.clear();
            worker.sweepOnce();
            assertEquals("inactive", jdbc.queryForObject("SELECT state FROM iap_subscriptions WHERE original_id='orig-e'", String.class));
            assertEquals(1, notices("expired"));
        } finally {
            appleStore.purchases.clear();
        }
    }

    @Test
    void sweepMarksUnacceptedAndFailedLinesAsChecked() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-k", "txn-k", token, Instant.now().plus(1, ChronoUnit.HOURS));
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-k", null).status());
        // 다른 앱의 거래가 된 줄(받지 않는 거래): 대조가 이 줄만 되풀이하지 않게 확인했다고 남긴다
        p.env = Env.SANDBOX;
        jdbc.update("UPDATE iap_subscriptions SET expires_at=now()-interval '1 minute', updated_at=now()-interval '1 hour' WHERE original_id='orig-k'");
        worker.sweepOnce();
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='orig-k' AND updated_at > now()-interval '1 minute'"));
        // 스토어 조회가 실패한 줄도 마찬가지다
        jdbc.update("UPDATE iap_subscriptions SET updated_at=now()-interval '1 hour' WHERE original_id='orig-k'");
        appleStore.lookupError = new StoreException(StoreException.Type.UNAVAILABLE, "timeout");
        worker.sweepOnce();
        appleStore.lookupError = null;
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='orig-k' AND updated_at > now()-interval '1 minute'"));
    }

    @Test
    void sweepSkipsLinesOfDisabledRoutes() throws Exception {
        // 꺼진 경로(스토어 빈이 없는 경로)의 줄이 매번 맨 앞에 뽑히지 않게 확인했다고 남긴다
        tokenOf("7");
        jdbc.update("INSERT INTO iap_subscriptions(route,original_id,user_id,product_id,plan_id,env,state,expires_at,auto_renew,updated_at) VALUES('windows','w-1',7,'com.example.pro','','production','paid',now()-interval '1 minute',true,now()-interval '1 hour')");
        worker.sweepOnce();
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='w-1' AND updated_at > now()-interval '1 minute'"));
    }

    @Test
    void googleLinkedTokenEndsOldLineAndInheritsOwner() throws Exception {
        String token = tokenOf("7");
        Purchase old = sub("google", "gtok-old", "GPA.1", token, Instant.now().plus(1, ChronoUnit.HOURS));
        googleStore.purchases.put("gtok-old", old);
        assertEquals(200, submit("7", "google", "com.example.pro", "gtok-old", null).status());
        // 새 토큰에는 계정 연결 값이 없다(앱이 다시 넘기지 않은 경우). 옛 줄기의 주인을 이어받는다
        Purchase fresh = sub("google", "gtok-new", "GPA.2", "", Instant.now().plus(48, ChronoUnit.HOURS));
        fresh.linkedId = "gtok-old";
        fresh.acknowledged = false;
        googleStore.purchases.put("gtok-new", fresh);
        resync("google", "gtok-new", "gtok-new");
        assertEquals("inactive", jdbc.queryForObject("SELECT state FROM iap_subscriptions WHERE original_id='gtok-old'", String.class));
        assertEquals("paid", jdbc.queryForObject("SELECT state FROM iap_subscriptions WHERE original_id='gtok-new'", String.class));
        assertEquals(1, count("SELECT count(DISTINCT user_id) FROM iap_subscriptions WHERE original_id IN ('gtok-old','gtok-new')"));
        assertTrue(pro("7"));
        assertEquals(0, notices("expired"), "요금제 교체로 옛 줄기가 끝난 것은 만료가 아니다");
    }

    @Test
    void sandboxNoticeDoesNotGrant() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("apple", "orig-sn", "txn-sn", token, Instant.now().plus(1, ChronoUnit.HOURS));
        p.env = Env.SANDBOX;
        put(p);
        assertEquals(200, notify("apple", "sn-1", "txn-sn", "orig-sn"));
        worker.sweepOnce();
        assertTrue(noticeResult("apple", "sn-1").startsWith("processed|"));
        assertEquals(0, count("SELECT count(*) FROM iap_subscriptions"));
        assertEquals(0, count("SELECT count(*) FROM iap_purchases"));
        assertFalse(pro("7"));
    }

    @Test
    void submitLimitPerUser() throws Exception {
        // 한 유저가 1분에 30번을 넘게 내면 429
        int last = 0;
        for (int i = 0; i < IapService.SUBMIT_LIMIT + 2; i++) last = submit("9", "apple", "com.example.pro", "forged-" + i, null).status();
        assertEquals(429, last);
        assertEquals(200, call("GET", "/iap/me", "9", null).status(), "다른 요청은 막지 않는다");
    }
}
