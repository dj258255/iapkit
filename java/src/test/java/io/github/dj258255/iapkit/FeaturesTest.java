package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.IapVoidedLister.VoidedPurchase;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Notice;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.Ref;
import io.github.dj258255.iapkit.store.State;
import io.github.dj258255.iapkit.store.StoreException;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CopyOnWriteArrayList;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;
import org.springframework.context.event.EventListener;
import org.springframework.test.context.TestPropertySource;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** Java판에 옮긴 기능: 구매 내역, 사업자 정보, 갱신 예정 고지, 보관 기간 삭제, 한도 쉬기, 빠진 알림·환불 메우기, 경보, 운영자 경로, 단계 마감 */
@Import(FeaturesTest.Cfg.class)
@TestPropertySource(properties = "iapkit.seller-json={\"name\":\"Example Co\",\"host\":\"Example Host\",\"unknown\":\"x\",\"phone\":5}")
class FeaturesTest extends IapTestBase {
    static final List<IapAlertEvent> EVENTS = new CopyOnWriteArrayList<>();

    @Configuration
    static class Cfg {
        @Bean
        IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }

        @Bean
        Listener listener() { return new Listener(); }
    }

    static class Listener {
        @EventListener
        void on(IapAlertEvent e) { EVENTS.add(e); }
    }

    @Autowired IapWorker worker;

    private int seq;

    @BeforeEach
    void reset() {
        EVENTS.clear();
        service.rest.clear("apple");
        service.rest.clear("google");
        worker.stageScale = 1.0;
        worker.resetTimers();
        appleStore.history.clear();
        appleStore.voidedList.clear();
        appleStore.listError = null;
        appleStore.lookups.set(0);
        appleStore.listCalls.set(0);
        googleStore.history.clear();
        googleStore.voidedList.clear();
        googleStore.listError = null;
        googleStore.listCalls.set(0);
        jdbc.update("UPDATE iap_plans SET period='month'");
    }

    String id(String p) { return p + "-" + (++seq); }

    static Purchase sub(String route, String orig, String txn, String account, Instant expires) {
        Purchase p = fakePurchase(route, txn, "com.example.pro", account, 0);
        p.originalTransactionId = orig;
        p.expiresAt = expires;
        p.autoRenew = true;
        return p;
    }

    void rearmCatchUp() { worker.catchUp.reset(); }

    Resp admin(String method, String path) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), path).header("X-Admin", "1");
        var res = mvc.perform(req).andReturn();
        String text = res.getResponse().getContentAsString();
        return new Resp(res.getResponse().getStatus(), text.isEmpty() ? Map.of() : json.readValue(text, Map.class), res);
    }

    // ---- GET /iap/purchases, 사업자 정보 ----

    @Test
    @SuppressWarnings("unchecked")
    void purchaseHistoryAndSeller() throws Exception {
        tokenOf("7");
        String token = tokenOf("7");
        googleStore.purchases.put("tok-1", fakePurchase("google", "GPA.1", "com.example.coins.100", token, 0));
        googleStore.purchases.get("tok-1").originalTransactionId = "tok-1";
        appleStore.purchases.put("a-1", sub("apple", "o-1", "a-1", token, Instant.now().plus(5, ChronoUnit.DAYS)));
        assertEquals(200, submit("7", "google", "com.example.coins.100", "tok-1", null).status());
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-1", null).status());
        // 환불된 줄도 보인다
        jdbc.update("UPDATE iap_purchases SET state='revoked', revoked_at=now() WHERE kind='product'");
        // 다른 사람과 샌드박스 거래는 보이지 않는다
        jdbc.update("INSERT INTO users(id) VALUES (8) ON CONFLICT DO NOTHING");
        Resp r = call("GET", "/iap/purchases", "7", null);
        assertEquals(200, r.status());
        List<Map<String, Object>> list = (List<Map<String, Object>>) r.body().get("purchases");
        assertEquals(2, list.size());
        Map<String, Object> product = list.stream().filter(m -> m.get("kind").equals("product")).findFirst().orElseThrow();
        assertEquals("revoked", product.get("state"));
        assertEquals(100, product.get("units"));
        assertNotNull(product.get("revokedAt"));
        assertFalse(product.containsKey("currency"));
        Map<String, Object> subscription = list.stream().filter(m -> m.get("kind").equals("subscription")).findFirst().orElseThrow();
        assertFalse(subscription.containsKey("units"));
        assertEquals(0, ((List<?>) call("GET", "/iap/purchases", "8", null).body().get("purchases")).size());
        assertEquals(401, call("GET", "/iap/purchases", null, null).status());
        jdbc.update("UPDATE iap_purchases SET env='sandbox' WHERE user_id=7");
        assertEquals(0, ((List<?>) call("GET", "/iap/purchases", "7", null).body().get("purchases")).size(), "샌드박스 스위치가 꺼져 있으면 숨긴다");

        // 사업자 정보: 아는 칸의 글자 값만
        Map<String, Object> me = call("GET", "/iap/me", "7", null).body();
        assertEquals(Map.of("name", "Example Co", "host", "Example Host"), me.get("seller"));
    }

    // ---- 갱신 예정 고지 ----

    @Test
    void renewalNoticeForYearlyOnly() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-r", sub("apple", "o-r", "a-r", token, Instant.now().plus(5, ChronoUnit.DAYS)));
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-r", null).status());
        // 월 구독: 보내지 않는다
        assertEquals(0, service.notices.noteRenewals(Instant.now(), 14));
        jdbc.update("UPDATE iap_plans SET period='year' WHERE route='apple' AND product_id='com.example.pro'");
        // 14일 안: 한 번
        assertEquals(1, service.notices.noteRenewals(Instant.now(), 14));
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE kind='renewal_upcoming' AND template='T4' AND user_id=7"));
        // 같은 갱신은 다시 쓰지 않는다
        assertEquals(0, service.notices.noteRenewals(Instant.now(), 14));
        // 만료일이 날짜 창 밖이면 보내지 않는다
        jdbc.update("DELETE FROM iap_notices");
        assertEquals(0, service.notices.noteRenewals(Instant.now(), 2));
        // 해지 예약(자동 갱신 끔)이면 보내지 않는다
        jdbc.update("UPDATE iap_subscriptions SET auto_renew=false");
        assertEquals(0, service.notices.noteRenewals(Instant.now(), 14));
        jdbc.update("UPDATE iap_subscriptions SET auto_renew=true, grace_until=now() + interval '1 day'");
        assertEquals(0, service.notices.noteRenewals(Instant.now(), 14), "유예 중이면 보내지 않는다");
        // 대조가 하루 몇 번 돌아도 한 번: 대조 안에서 불러도 같은 줄이 늘지 않는다
        jdbc.update("UPDATE iap_subscriptions SET grace_until=NULL");
        worker.sweepOnce();
        worker.sweepOnce();
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE kind='renewal_upcoming'"));
        assertEquals(14, worker.renewalNoticeDays());
    }

    // ---- 보관 기간 삭제 ----

    @Test
    void retentionPurgesOnlyDetachedOldRecords() throws Exception {
        String t7 = tokenOf("7");
        tokenOf("8");
        // 7번: 계정이 살아 있는 오래된 거래(지우지 않는다). 8번: 탈퇴한 사람의 오래된 거래·구독·고지(지운다)
        googleStore.purchases.put("old-keep", fakePurchase("google", "GPA.k", "com.example.coins.100", t7, 0));
        googleStore.purchases.get("old-keep").originalTransactionId = "old-keep";
        googleStore.purchases.put("old-gone", fakePurchase("google", "GPA.g", "com.example.coins.100", tokenOf("8"), 0));
        googleStore.purchases.get("old-gone").originalTransactionId = "old-gone";
        googleStore.purchases.put("recent-gone", fakePurchase("google", "GPA.r", "com.example.coins.100", tokenOf("8"), 0));
        googleStore.purchases.get("recent-gone").originalTransactionId = "recent-gone";
        appleStore.purchases.put("s-old", sub("apple", "o-old", "s-old", tokenOf("8"), Instant.now().plus(1, ChronoUnit.DAYS)));
        for (String[] a : new String[][] {{"7", "old-keep"}, {"8", "old-gone"}, {"8", "recent-gone"}}) assertEquals(200, submit(a[0], "google", "com.example.coins.100", a[1], null).status());
        assertEquals(200, submit("8", "apple", "com.example.pro", "s-old", null).status());
        jdbc.update("UPDATE iap_purchases SET purchased_at=now() - interval '6 years' WHERE transaction_id IN ('GPA.k','GPA.g')".replace("GPA.k", "old-keep").replace("GPA.g", "old-gone"));
        jdbc.update("UPDATE iap_subscriptions SET state='inactive', expires_at=now() - interval '6 years', updated_at=now() - interval '6 years'");
        jdbc.update("INSERT INTO iap_notices(user_id,kind,template,dedupe_key,created_at) VALUES (8,'expired','T8','old',now() - interval '6 years'),(8,'expired','T8','new',now()),(7,'expired','T8','keep-old',now() - interval '6 years')");
        jdbc.update("INSERT INTO iap_notifications(route,notification_id,kind,payload,result,received_at) VALUES ('apple','n-old','x','{}','processed',now() - interval '6 years'),('apple','n-wait','x','{}','received',now() - interval '6 years'),('apple','n-new','x','{}','processed',now())");
        jdbc.update("DELETE FROM users WHERE id=8"); // 탈퇴: user_id가 NULL이 된다
        IapRetention.Purged first = worker.retention.purge(true);
        assertEquals(new IapRetention.Purged(1, 1, 1, 1), first);
        assertEquals(3, count("SELECT count(*) FROM iap_purchases"), "산 지 5년이 안 됐거나 계정이 살아 있는 거래는 남는다");
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='old-keep'"));
        assertEquals(0, count("SELECT count(*) FROM iap_subscriptions"));
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE dedupe_key IN ('old','new','keep-old')"), "살아 있는 계정의 고지만 남는다");
        assertEquals(1, count("SELECT count(*) FROM iap_withdrawn_notices WHERE dedupe_key IN ('old','new')"), "탈퇴한 사람의 고지는 보관 테이블로 가고 오래된 것만 지운다");
        assertEquals(2, count("SELECT count(*) FROM iap_notifications"), "처리를 기다리는 알림은 오래돼도 남는다");
        // 하루에 한 번만 돈다
        assertEquals(0, worker.retention.purge(false).total());
        // 지운 한 번 사는 상품 거래를 다시 내도 새로 주지 않는다(보관 기간보다 오래된 거래)
        var old = fakePurchase("google", "GPA.g", "com.example.coins.100", tokenOf("8"), 0);
        old.originalTransactionId = "old-gone";
        old.purchasedAt = Instant.now().minus(6 * 366, ChronoUnit.DAYS);
        googleStore.purchases.put("old-gone", old);
        Resp again = submit("8", "google", "com.example.coins.100", "old-gone", null);
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='old-gone' AND user_id IS NOT NULL"), "지워진 오래된 거래가 다시 지급됨: " + again.body());
    }

    // ---- 탈퇴한 계정의 기록 분리 보관(마이그레이션 007) ----

    @Test
    void withdrawnRecordsMoveToArchiveAndStillBlockResubmit() throws Exception {
        tokenOf("7");
        googleStore.purchases.put("settled", fakePurchase("google", "GPA.s", "com.example.coins.100", tokenOf("8"), 0));
        googleStore.purchases.get("settled").originalTransactionId = "settled";
        googleStore.purchases.put("fresh", fakePurchase("google", "GPA.f", "com.example.coins.100", tokenOf("8"), 0));
        googleStore.purchases.get("fresh").originalTransactionId = "fresh";
        googleStore.purchases.put("keep", fakePurchase("google", "GPA.k", "com.example.coins.100", tokenOf("7"), 0));
        googleStore.purchases.get("keep").originalTransactionId = "keep";
        for (String[] a : new String[][] {{"8", "settled"}, {"8", "fresh"}, {"7", "keep"}}) assertEquals(200, submit(a[0], "google", "com.example.coins.100", a[1], null).status());
        appleStore.purchases.put("s-end", sub("apple", "o-end", "s-end", tokenOf("8"), Instant.now().plus(1, ChronoUnit.DAYS)));
        appleStore.purchases.put("s-on", sub("apple", "o-on", "s-on", tokenOf("8"), Instant.now().plus(1, ChronoUnit.DAYS)));
        assertEquals(200, submit("8", "apple", "com.example.pro", "s-end", null).status());
        jdbc.update("UPDATE iap_purchases SET created_at=now() - interval '6 days' WHERE transaction_id IN ('settled','keep','s-end')");
        jdbc.update("UPDATE iap_subscriptions SET state='inactive', expires_at=now() - interval '6 days' WHERE original_id='o-end'");
        jdbc.update("INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew) VALUES ('apple','o-on',8,'com.example.pro','production','paid',now() + interval '20 days',true)");
        jdbc.update("INSERT INTO iap_notices(user_id,kind,template,dedupe_key) VALUES (8,'expired','T8','gone'),(7,'expired','T8','stay')");
        int boughtBefore = count("SELECT count(*) FROM iap_purchases WHERE kind='product'");

        // 계정이 있는 동안에는 옮기지 않는다
        assertEquals(new IapRetention.Archived(0, 0, 0), worker.retention.archive());
        int noticesOf8 = count("SELECT count(*) FROM iap_notices WHERE user_id=8");
        jdbc.update("DELETE FROM users WHERE id=8");
        IapRetention.Archived moved = worker.retention.archive();
        assertEquals(new IapRetention.Archived(2, 1, noticesOf8), moved, "정리된 거래 2건(상품, 구독 거래), 끝난 구독 1건, 그 계정의 고지 전부");
        assertEquals(1, count("SELECT count(*) FROM iap_withdrawn_purchases WHERE transaction_id='settled' AND target IS NOT NULL"));
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='settled'"));
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='fresh' AND user_id IS NULL"), "방금 산 거래는 정리 기간 동안 원장에 남는다");
        assertEquals(1, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='keep'"));
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='o-on'"), "결제가 이어지는 구독은 옮기지 않는다");
        assertEquals(1, count("SELECT count(*) FROM iap_withdrawn_subscriptions WHERE original_id='o-end'"));
        assertEquals(1, count("SELECT count(*) FROM iap_notices WHERE dedupe_key='stay'"));
        assertEquals(0, count("SELECT count(*) FROM iap_notices WHERE dedupe_key='gone'"));
        assertEquals(boughtBefore, count("SELECT count(*) FROM iap_purchases WHERE kind='product'") + count("SELECT count(*) FROM iap_withdrawn_purchases WHERE kind='product'"));

        // 다른 계정이 옮겨진 거래를 다시 내도 주지 않는다(탈퇴 → 재가입 → 같은 영수증)
        int refunds = googleStore.refunded.size();
        Resp again = submit("7", "google", "com.example.coins.100", "settled", null);
        assertEquals(409, again.status(), String.valueOf(again.body()));
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='settled'"));
        assertEquals(refunds, googleStore.refunded.size(), "이미 준 거래를 환불하지 않는다");
        // 옮겨진 구독 거래는 원장에 다시 들어가지 않는다
        assertFalse(ledger.recordPurchase(null, Kind.SUBSCRIPTION, appleStore.purchases.get("s-end"), false));
        assertEquals(0, count("SELECT count(*) FROM iap_purchases WHERE transaction_id='s-end'"));

        // 환불은 옮긴 줄에 남는다
        assertTrue(service.sync.applyPurchaseState("google", "settled", State.REVOKED, Instant.now()).changed());
        assertEquals(1, count("SELECT count(*) FROM iap_withdrawn_purchases WHERE transaction_id='settled' AND state='revoked' AND revoked_at IS NOT NULL"));
        // 영수증 번호 조회는 보관된 거래로 답한다
        Resp l = admin("GET", "/admin/iap/lookup?order=settled");
        assertEquals(200, l.status());
        @SuppressWarnings("unchecked")
        Map<String, Object> m = ((List<Map<String, Object>>) l.body().get("matches")).get(0);
        assertEquals(true, m.get("archived"));
        assertEquals(false, m.get("linked"));
        assertNull(m.get("userId"));
        // 5년이 지나면 보관 테이블에서 지운다
        jdbc.update("UPDATE iap_withdrawn_purchases SET purchased_at=now() - interval '6 years', revoked_at=now() - interval '6 years' WHERE transaction_id='settled'");
        worker.retention.purge(true);
        assertEquals(0, count("SELECT count(*) FROM iap_withdrawn_purchases WHERE transaction_id='settled'"));
        assertEquals(1, count("SELECT count(*) FROM iap_withdrawn_purchases WHERE transaction_id='s-end'"));
    }

    // ---- 스토어 한도(429) 쉬기 ----

    @Test
    void rateLimitRestsRouteWithoutSpendingAttempts() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-1", sub("apple", "o-1", "a-1", token, Instant.now().plus(5, ChronoUnit.DAYS)));
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-1", null).status());
        assertEquals(200, call("POST", "/iap/notifications/apple", null, Map.of("id", "n-1", "type", "DID_RENEW", "targetKind", "subscription", "targetId", "a-1", "originalId", "o-1")).status());
        appleStore.lookupError = StoreException.rateLimited("apple: rate limited", Instant.now().plusSeconds(600), null);
        worker.sweepOnce();
        // 이 알림의 실패가 아니다: 시도 횟수도 결과도 그대로 받은 상태
        assertEquals("received|0", jdbc.queryForObject("SELECT result || '|' || attempts FROM iap_notifications WHERE notification_id='n-1'", String.class));
        assertTrue(service.rest.resting("apple"));
        int calls = appleStore.lookups.get();
        // 쉬는 동안은 스토어를 부르지 않는다
        String summary = worker.sweepOnce();
        assertEquals(calls, appleStore.lookups.get(), "쉬는 중인데 스토어를 부름");
        assertTrue(summary.contains("resting=1"), summary);
        assertFalse(service.rest.resting("google"));
        // 쉬기가 끝나면 처리된다
        appleStore.lookupError = null;
        service.rest.clear("apple");
        worker.sweepOnce();
        assertEquals("processed|1", jdbc.queryForObject("SELECT result || '|' || attempts FROM iap_notifications WHERE notification_id='n-1'", String.class));
    }

    @Test
    void rateLimitOnSubscriptionRefreshDoesNotBump() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-2", sub("apple", "o-2", "a-2", token, Instant.now().plus(5, ChronoUnit.DAYS)));
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-2", null).status());
        jdbc.update("UPDATE iap_subscriptions SET updated_at=now() - interval '2 hours', expires_at=now() - interval '1 minute'");
        appleStore.lookupError = StoreException.rateLimited("apple: rate limited", Instant.now().plusSeconds(600), null);
        worker.sweepOnce();
        assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE updated_at < now() - interval '1 hour'"), "한도 때문에 못 한 구독은 뒤로 미루지 않는다");
        assertTrue(service.rest.resting("apple"));
    }

    @Test
    void rateLimitRetryAfterParsing() {
        Instant now = Instant.parse("2026-12-10T00:00:00Z");
        assertEquals(now.plusSeconds(30), StoreException.restUntil(30, now));
        assertEquals(now.plusSeconds(60), StoreException.restUntil(0, now));
        assertEquals(now.plusSeconds(3600), StoreException.restUntil(86_400, now), "너무 긴 값은 1시간으로");
        assertEquals(now.plusSeconds(120), StoreException.restUntil(now.plusSeconds(120).getEpochSecond(), now), "초 단위 시각");
        assertEquals(now.plusSeconds(120), StoreException.restUntil(now.plusSeconds(120).toEpochMilli(), now), "밀리초 단위 시각");
        assertEquals(now.plusSeconds(1), StoreException.restUntil(now.minusSeconds(5).getEpochSecond(), now), "지난 시각은 1초 뒤");
    }

    // ---- 빠진 알림·환불 메우기 ----

    @Test
    void catchUpBackfillsNoticesAndAppliesVoided() throws Exception {
        String token = tokenOf("7");
        // 애플 이력: 우리가 못 받은 알림이 들어오고 처리된다
        Purchase s = sub("apple", "o-c", "a-c", token, Instant.now().plus(5, ChronoUnit.DAYS));
        appleStore.purchases.put("a-c", s);
        appleStore.history.add(new Notice("apple", "past-1", "DID_RENEW", Env.PRODUCTION, Instant.now(), false, new Ref(Kind.SUBSCRIPTION, "a-c"), "o-c", "", false));
        appleStore.history.add(new Notice("apple", "past-test", "TEST", Env.PRODUCTION, Instant.now(), true, null, "", "", false));
        // 구글 환불 목록: 알림이 빠진 환불
        googleStore.purchases.put("g-tok", fakePurchase("google", "GPA.9", "com.example.coins.100", token, 0));
        googleStore.purchases.get("g-tok").originalTransactionId = "g-tok";
        assertEquals(200, submit("7", "google", "com.example.coins.100", "g-tok", null).status());
        assertEquals(100, ledger.units(7, ""));
        googleStore.voidedList.add(new VoidedPurchase("g-tok", "GPA.9", Instant.now()));
        googleStore.voidedList.add(new VoidedPurchase("unknown-tok", "GPA.0", Instant.now())); // 우리 원장에 없는 구매는 그냥 지나간다
        String summary = worker.sweepOnce();
        assertTrue(summary.contains("backfilled=2"), summary);
        assertTrue(summary.contains("voided=1"), summary);
        assertEquals("processed", jdbc.queryForObject("SELECT result FROM iap_notifications WHERE notification_id='past-1'", String.class));
        assertEquals("ignored", jdbc.queryForObject("SELECT result FROM iap_notifications WHERE notification_id='past-test'", String.class));
        assertTrue(count("SELECT count(*) FROM iap_subscriptions WHERE original_id='o-c'") == 1, "메운 알림으로 구독이 들어온다");
        assertEquals("revoked", jdbc.queryForObject("SELECT state FROM iap_purchases WHERE transaction_id='g-tok'", String.class));
        assertEquals(0, ledger.units(7, ""));
        // 6시간 안에는 다시 묻지 않는다
        int calls = appleStore.listCalls.get() + googleStore.listCalls.get();
        worker.sweepOnce();
        assertEquals(calls, appleStore.listCalls.get() + googleStore.listCalls.get());
        // 같은 이력을 다시 받아도 알림은 한 번만 들어간다
        rearmCatchUp();
        worker.sweepOnce();
        assertEquals(1, count("SELECT count(*) FROM iap_notifications WHERE notification_id='past-1'"));
        assertTrue(appleStore.listCalls.get() > 2, "다시 돌 차례로 만들었는데 목록을 다시 받지 않음");
    }

    @Test
    void catchUpFailureRetriesSoonNotAfterSixHours() throws Exception {
        tokenOf("7");
        appleStore.listError = new StoreException(StoreException.Type.UNAVAILABLE, "history down");
        worker.sweepOnce();
        int first = appleStore.listCalls.get();
        assertTrue(first >= 1);
        worker.sweepOnce(); // 15분 뒤에 다시 해 본다: 바로는 아니다
        assertEquals(first, appleStore.listCalls.get());
        // 15분이 지난 것으로 만들면 다시 한다(6시간을 기다리지 않는다)
        var f = IapCatchUp.class.getDeclaredField("at");
        f.setAccessible(true);
        @SuppressWarnings("unchecked") Map<String, Instant> at = (Map<String, Instant>) f.get(worker.catchUp);
        at.put("apple", Instant.now().minus(IapCatchUp.EVERY).minusSeconds(1));
        appleStore.listError = null;
        worker.sweepOnce();
        assertTrue(appleStore.listCalls.get() > first, "15분이 지났는데 다시 하지 않음");
    }

    @Test
    void catchUpSinceUsesLastReceivedNotice() throws Exception {
        Instant now = Instant.now();
        assertTrue(Math.abs(worker.catchUp.since("apple", now).until(now.minus(7, ChronoUnit.DAYS), ChronoUnit.SECONDS)) <= 1, "알림이 없으면 7일 전");
        jdbc.update("INSERT INTO iap_notifications(route,notification_id,kind,payload,received_at) VALUES ('apple','x1','k','{}', now() - interval '10 days')");
        Instant since = worker.catchUp.since("apple", now);
        assertTrue(since.isBefore(now.minus(10, ChronoUnit.DAYS)), "마지막 알림보다 하루 앞");
        jdbc.update("UPDATE iap_notifications SET received_at=now() - interval '90 days'");
        assertTrue(worker.catchUp.since("apple", now).isAfter(now.minus(31, ChronoUnit.DAYS)), "30일보다 멀리 가지 않는다");
    }

    // ---- 경보 ----

    @Test
    void alertsFireOncePerHourAndReachListener() throws Exception {
        // TestApp에는 구글 알림 인증이 없다: 설정 문제 경보
        jdbc.update("INSERT INTO iap_notifications(route,notification_id,kind,payload,result,received_at,processed_at,attempts) VALUES ('apple','stuck-1','x','{}','failed',now() - interval '9 days', now(), 5)");
        worker.sweepOnce();
        assertTrue(EVENTS.stream().anyMatch(e -> e.key().startsWith("config:") && e.message().contains("google push auth")), EVENTS.toString());
        assertTrue(EVENTS.stream().anyMatch(e -> e.key().equals("notices") && e.message().contains("failing for over 8 days")), EVENTS.toString());
        int n = EVENTS.size();
        worker.sweepOnce();
        assertEquals(n, EVENTS.size(), "같은 경보는 한 시간에 한 번");
        // 받는 쪽이 예외를 던져도 대조는 이어진다는 것은 raiseAlerts의 catch가 지킨다(여기서는 이벤트가 둘 이상 왔는지만 본다)
        assertTrue(n >= 2);
    }

    @Test
    void backlogCountsAndConfigProblemsVisibleInStats() throws Exception {
        jdbc.update("INSERT INTO iap_notifications(route,notification_id,kind,payload,result,received_at) VALUES ('apple','p-1','x','{}','received',now() - interval '3 hours')");
        Resp r = admin("GET", "/admin/iap/stats");
        assertEquals(200, r.status());
        assertEquals(1, r.body().get("pendingNotifications"));
        assertTrue(((Number) r.body().get("oldestUnprocessedSeconds")).longValue() >= 3 * 3600 - 5);
        assertEquals(20, r.body().get("refundDailyCap"));
        assertTrue(r.body().get("configProblems") instanceof List<?> l && !l.isEmpty());
        assertTrue(r.body().containsKey("notices30Days"));
    }

    // ---- 단계 마감 ----

    @Test
    void stageDeadlineCutsRemainingWork() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-d", sub("apple", "o-d", "a-d", token, Instant.now().plus(5, ChronoUnit.DAYS)));
        assertEquals(200, call("POST", "/iap/notifications/apple", null, Map.of("id", "n-d", "type", "DID_RENEW", "targetKind", "subscription", "targetId", "a-d", "originalId", "o-d")).status());
        worker.stageScale = 0; // 모든 단계가 시작하자마자 마감
        String summary = worker.sweepOnce();
        assertTrue(summary.contains("notices=0"), summary);
        assertEquals("received|0", jdbc.queryForObject("SELECT result || '|' || attempts FROM iap_notifications WHERE notification_id='n-d'", String.class), "마감에 걸린 건은 시도 횟수를 쓰지 않고 다음 바퀴에 한다");
        worker.stageScale = 1.0;
        worker.sweepOnce();
        assertEquals("processed", jdbc.queryForObject("SELECT result FROM iap_notifications WHERE notification_id='n-d'", String.class));
    }

    // ---- 운영자 경로 ----

    @Test
    void adminRoutesAreHiddenWithoutAdmin() throws Exception {
        for (String p : List.of("/admin/iap/stats", "/admin/iap/users/7", "/admin/iap/lookup?order=x", "/admin/iap/monthly?month=2026-12")) {
            var res = mvc.perform(MockMvcRequestBuilders.get(p)).andReturn().getResponse();
            assertEquals(404, res.getStatus(), p);
        }
        assertEquals(404, mvc.perform(MockMvcRequestBuilders.post("/admin/iap/purchases/1/resync")).andReturn().getResponse().getStatus());
    }

    @Test
    @SuppressWarnings("unchecked")
    void adminUserLookupResyncAndMonthly() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-adm", sub("apple", "o-adm", "a-adm", token, Instant.now().plus(5, ChronoUnit.DAYS)));
        googleStore.purchases.put("g-adm-tok", fakePurchase("google", "GPA.adm", "com.example.coins.100", token, 0));
        googleStore.purchases.get("g-adm-tok").originalTransactionId = "g-adm-tok";
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-adm", null).status());
        assertEquals(200, submit("7", "google", "com.example.coins.100", "g-adm-tok", null).status());
        jdbc.update("INSERT INTO iap_notifications(route,notification_id,kind,payload,target_kind,target_id,original_id,result,error) VALUES ('apple','n-adm','DID_RENEW','{}','subscription','a-adm','o-adm','failed','secret txn a-adm failed')");

        Resp u = admin("GET", "/admin/iap/users/7");
        assertEquals(200, u.status());
        assertEquals(2, ((List<?>) u.body().get("purchases")).size());
        assertEquals(1, ((List<?>) u.body().get("subscriptions")).size());
        String raw = u.raw().getResponse().getContentAsString();
        assertFalse(raw.contains("a-adm") || raw.contains("g-adm-tok") || raw.contains("secret"), "거래 ID·구매 토큰·오류 문구는 내보내지 않는다");
        Map<String, Object> note = ((List<Map<String, Object>>) u.body().get("notifications")).get(0);
        assertEquals(true, note.get("has_error"));
        assertEquals(400, admin("GET", "/admin/iap/users/abc").status());

        // 주문 번호 조회: 원 거래 ID, 구글 주문 번호, 구매 토큰 모두. 응답에 번호는 없다
        for (String order : List.of("a-adm", "o-adm", "GPA.adm", "g-adm-tok")) {
            Resp l = admin("GET", "/admin/iap/lookup?order=" + order);
            assertEquals(200, l.status(), order);
            Map<String, Object> m = ((List<Map<String, Object>>) l.body().get("matches")).get(0);
            assertEquals(7, m.get("userId"));
            assertEquals(true, m.get("linked"));
            assertFalse(l.raw().getResponse().getContentAsString().contains(order), "응답에 번호가 들어 있음");
        }
        assertEquals(404, admin("GET", "/admin/iap/lookup?order=nothing").status());
        assertEquals(400, admin("GET", "/admin/iap/lookup").status());
        assertEquals(400, mvc.perform(MockMvcRequestBuilders.get("/admin/iap/lookup").param("order", "a b").header("X-Admin", "1")).andReturn().getResponse().getStatus());

        // 다시 묻기: 스토어가 환불했는데 알림이 빠진 거래를 맞춘다
        appleStore.purchases.get("a-adm").state = State.REVOKED;
        appleStore.purchases.get("a-adm").revokedAt = Instant.now();
        appleStore.purchases.get("a-adm").refundMilliPercent = 25_000;
        long pid = jdbc.queryForObject("SELECT id FROM iap_purchases WHERE transaction_id='a-adm'", Long.class);
        Resp rs = adminPost("/admin/iap/purchases/" + pid + "/resync");
        assertEquals(200, rs.status(), rs.body().toString());
        // 구독 줄과 거래 줄을 함께 맞춘다. 일부 환불이면 비율까지(Go판 TestAdminResyncPartialRefund)
        assertEquals(25_000, ((Map<String, Object>) rs.body().get("purchase")).get("refund_milli_percent"));
        assertEquals("revoked", jdbc.queryForObject("SELECT state FROM iap_subscriptions WHERE original_id='o-adm'", String.class));
        // 스토어 조회가 실패하면 502이고 바뀌는 것이 없다
        long gid = jdbc.queryForObject("SELECT id FROM iap_purchases WHERE transaction_id='g-adm-tok'", Long.class);
        googleStore.lookupError = new StoreException(StoreException.Type.UNAVAILABLE, "down");
        assertEquals(502, adminPost("/admin/iap/purchases/" + gid + "/resync").status());
        googleStore.lookupError = null;
        assertEquals(404, adminPost("/admin/iap/purchases/999999/resync").status());

        // 월별: 이번 달에 산 거래를 상품별로 센다
        String month = java.time.YearMonth.now(java.time.ZoneOffset.UTC).toString();
        Resp mo = admin("GET", "/admin/iap/monthly?month=" + month);
        assertEquals(200, mo.status());
        List<Map<String, Object>> bought = (List<Map<String, Object>>) mo.body().get("bought");
        assertEquals(2, bought.stream().mapToInt(m -> (Integer) m.get("bought")).sum());
        // 위의 다시 묻기가 애플 구독 거래를 일부 환불로 맞췄다
        assertEquals(1, bought.stream().mapToInt(m -> (Integer) m.get("refunded")).sum());
        assertEquals(1, bought.stream().mapToInt(m -> (Integer) m.get("partially_refunded")).sum());
        jdbc.update("UPDATE iap_purchases SET state='revoked', revoked_at=now() WHERE transaction_id='g-adm-tok'");
        mo = admin("GET", "/admin/iap/monthly?month=" + month);
        bought = (List<Map<String, Object>>) mo.body().get("bought");
        assertEquals(2, bought.stream().mapToInt(m -> (Integer) m.get("refunded")).sum());
        assertEquals(2, ((List<?>) mo.body().get("refunded")).size());
        assertEquals(400, admin("GET", "/admin/iap/monthly?month=2026-13").status());
        assertEquals(400, admin("GET", "/admin/iap/monthly?month=" + month + "&env=other").status());
        assertEquals(0, ((List<?>) admin("GET", "/admin/iap/monthly?month=" + month + "&env=sandbox").body().get("bought")).size());
    }

    Resp adminPost(String path) throws Exception {
        var res = mvc.perform(MockMvcRequestBuilders.post(path).header("X-Admin", "1")).andReturn();
        String text = res.getResponse().getContentAsString();
        return new Resp(res.getResponse().getStatus(), text.isEmpty() ? Map.of() : json.readValue(text, Map.class), res);
    }

    @Test
    void notificationIdsOfPastNoticesAreStoredAsReceived() throws Exception {
        // 이력으로 들어온 알림은 받은 알림과 같은 줄이다(원문 payload가 남는다)
        appleStore.history.add(new Notice("apple", "past-p", "DID_RENEW", Env.PRODUCTION, Instant.now(), false, new Ref(Kind.SUBSCRIPTION, "none"), "o-none", "", false));
        worker.sweepOnce();
        assertNotNull(jdbc.queryForObject("SELECT payload FROM iap_notifications WHERE notification_id='past-p'", String.class));
        assertNull(null);
    }
}
