package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Consumer;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/**
 * 구독 예외 상황(이슈 #12 무료 체험·할인, #13 가격 인상 동의, #14 결제 재시도)을 Java판이 Go판과 같게 남기는지 가짜 스토어로 지킨다(이슈 #49).
 * Go판 edge_test.go의 사례를 옮겼다. 가짜 스토어는 우리가 정한 값을 돌려줄 뿐이라 실제 스토어가 이 값을 이렇게 주는지는 보장하지 않는다.
 */
@Import(EdgeCasesTest.Cfg.class)
class EdgeCasesTest extends IapTestBase {
    @Configuration
    static class Cfg {
        @Bean
        IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }
    }

    @Autowired IapWorker worker;

    private int seq;

    String id(String prefix) { return prefix + "-" + (++seq); }

    static Purchase sub(String orig, String txn, String account, Instant expires) {
        Purchase p = fakePurchase("apple", txn, "com.example.pro", account, 0);
        p.originalTransactionId = orig;
        p.expiresAt = expires;
        p.autoRenew = true;
        return p;
    }

    void put(Purchase p) { appleStore.purchases.put(p.transactionId, p); }

    void notifyType(String type, String txn, String orig) throws Exception {
        Map<String, Object> n = new LinkedHashMap<>();
        n.put("id", id("n"));
        n.put("type", type);
        n.put("targetKind", "subscription");
        n.put("targetId", txn);
        n.put("originalId", orig);
        var req = MockMvcRequestBuilders.post("/iap/notifications/apple").contentType(MediaType.APPLICATION_JSON).content(json.writeValueAsBytes(n));
        assertEquals(200, mvc.perform(req).andReturn().getResponse().getStatus());
        worker.sweepOnce();
    }

    /** 알림과 대조를 두 번 돌린다(알림 처리와 정기 재조회가 같은 상태를 두 번 보아도 고지는 한 번이다) */
    void twice(String txn, String orig) throws Exception {
        notifyType("DID_RENEW", txn, orig);
        notifyType("DID_RENEW", txn, orig);
    }

    @SuppressWarnings("unchecked")
    boolean pro(String user) throws Exception {
        return ((List<Object>) call("GET", "/iap/me", user, null).body().get("entitlements")).contains("pro");
    }

    List<String> kinds() {
        List<String> l = new ArrayList<>(jdbc.queryForList("SELECT kind FROM iap_notices", String.class));
        Collections.sort(l);
        return l;
    }

    void wantKinds(String when, String... want) {
        List<String> w = new ArrayList<>(List.of(want));
        Collections.sort(w);
        assertEquals(w, kinds(), when);
    }

    Map<String, Object> edgeSub(String orig) {
        return jdbc.queryForMap("SELECT state, billing_retry, offer_kind, price_change, price_change_deadline FROM iap_subscriptions WHERE route='apple' AND original_id=?", orig);
    }

    int pending() { return ((Number) IapBacklog.now(jdbc).get("priceIncreasePending")).intValue(); }

    // ---- 요금제 변경 예약(v0.10.0) ----

    @SuppressWarnings("unchecked")
    @Test
    void nextProductIsShownOnlyWhileRenewing() throws Exception {
        String token = tokenOf("8");
        Instant expires = Instant.now().plus(10, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS);
        Purchase p = sub("orig-n", "txn-n", token, expires);
        p.autoRenew = true;
        p.nextProductId = "com.example.pro.year";
        put(p);
        assertEquals(200, submit("8", "apple", "com.example.pro", "txn-n", null).status());
        Map<String, Object> me = (Map<String, Object>) call("GET", "/iap/me", "8", null).body().get("subscription");
        assertEquals("com.example.pro", me.get("productId"));
        assertEquals("com.example.pro.year", me.get("nextProductId"));
        // 해지 예약이면 다음 상품은 의미가 없어 싣지 않는다
        jdbc.update("UPDATE iap_subscriptions SET auto_renew=false WHERE original_id='orig-n'");
        me = (Map<String, Object>) call("GET", "/iap/me", "8", null).body().get("subscription");
        assertFalse(me.containsKey("nextProductId"), "해지 예약인데 다음 상품: " + me);
    }

    // ---- 결제 재시도(#14) ----

    @Test
    void billingRetryIsKeptApartFromExpiryAndNoticedOncePerPeriod() throws Exception {
        String token = tokenOf("7");
        Instant expires = Instant.now().plus(1, ChronoUnit.HOURS).truncatedTo(ChronoUnit.SECONDS);
        Purchase p = sub("orig-r", "txn-r", token, expires);
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-r", null).status());
        assertEquals(false, edgeSub("orig-r").get("billing_retry"), "처음엔 재시도가 아니다");

        // 갱신 결제가 실패해 재시도가 시작됐다: 권한은 없고, 줄에는 재시도로 남고, 만료가 아니라 결제 수단 확인을 알린다
        p.state = State.INACTIVE;
        p.billingRetry = true;
        twice("txn-r", "orig-r");
        Map<String, Object> s = edgeSub("orig-r");
        assertEquals("inactive", s.get("state"));
        assertEquals(true, s.get("billing_retry"));
        assertFalse(pro("7"), "재시도 중인데 권한이 있다");
        wantKinds("재시도 시작", IapNotices.PURCHASE_DONE, IapNotices.BILLING_RETRY);
        Map<String, Object> n = jdbc.queryForMap("SELECT template, params::text AS params, dedupe_key FROM iap_notices WHERE kind='billing_retry'");
        assertEquals("T16", n.get("template"));
        Map<?, ?> params = json.readValue((String) n.get("params"), Map.class);
        assertEquals(IapLedger.stamp(expires), params.get("expiresAt"));
        assertEquals("com.example.pro", params.get("productId"));
        assertEquals("billing_retry:apple:orig-r:" + IapLedger.stamp(expires), n.get("dedupe_key"));
        for (Object k : params.keySet()) assertFalse(List.of("price", "priceMilli", "currency").contains(k), "고지에 금액이 들어감: " + params);

        // 재시도가 이어지는 동안 다시 확인해도 같은 기간에는 더 알리지 않는다
        twice("txn-r", "orig-r");
        wantKinds("재시도 계속", IapNotices.PURCHASE_DONE, IapNotices.BILLING_RETRY);

        // 사용자가 결제 수단을 고쳐 되살아났다: 새 갱신 결제가 들어오고 정상(paid, 재시도 아님)으로 돌아온다. 갱신 결제 완료만 알린다
        Instant renewed = expires.plus(30, ChronoUnit.DAYS);
        Purchase p2 = sub("orig-r", "txn-r2", token, renewed);
        put(p2);
        twice("txn-r2", "orig-r");
        s = edgeSub("orig-r");
        assertEquals("paid", s.get("state"));
        assertEquals(false, s.get("billing_retry"));
        assertTrue(pro("7"), "되살아났는데 권한이 없다");
        wantKinds("되살아남", IapNotices.PURCHASE_DONE, IapNotices.PURCHASE_DONE, IapNotices.BILLING_RETRY);

        // 다음 갱신이 또 실패하면 새 재시도 기간이라 한 번 더 알린다. 그 재시도가 끝나 구독이 끝나면 그때 만료를 알린다
        p2.state = State.INACTIVE;
        p2.billingRetry = true;
        twice("txn-r2", "orig-r");
        wantKinds("두 번째 재시도", IapNotices.PURCHASE_DONE, IapNotices.PURCHASE_DONE, IapNotices.BILLING_RETRY, IapNotices.BILLING_RETRY);
        p2.billingRetry = false;
        p2.autoRenew = false;
        twice("txn-r2", "orig-r");
        wantKinds("재시도 끝", IapNotices.PURCHASE_DONE, IapNotices.PURCHASE_DONE, IapNotices.BILLING_RETRY, IapNotices.BILLING_RETRY, IapNotices.EXPIRED);
        s = edgeSub("orig-r");
        assertEquals("inactive", s.get("state"));
        assertEquals(false, s.get("billing_retry"));
    }

    @Test
    void billingRetryNoticeSkippedWhenAnotherSubscriptionStillEntitles() throws Exception {
        String token = tokenOf("7");
        Purchase a = sub("orig-a", "txn-a", token, Instant.now().plus(1, ChronoUnit.HOURS));
        Purchase b = sub("orig-b", "txn-b", token, Instant.now().plus(30, ChronoUnit.DAYS));
        put(a);
        put(b);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-a", Map.of("restore", true)).status());
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-b", Map.of("restore", true)).status());
        a.state = State.INACTIVE;
        a.billingRetry = true;
        twice("txn-a", "orig-a");
        assertEquals(0, count("SELECT count(*) FROM iap_notices WHERE kind='billing_retry'"), "같은 권한의 다른 구독이 유효한데 확인 고지를 씀");
        assertEquals(true, edgeSub("orig-a").get("billing_retry"), "고지를 안 써도 줄에는 남긴다");
    }

    /** 이 칸이 생기기 전에 만든 줄(새 칸이 NULL)도 정상으로 읽고, 그 줄이 재시도로 바뀌면 고지를 한 번 쓴다 */
    @Test
    void oldRowWithNullColumnsIsReadAsNotRetrying() throws Exception {
        String token = tokenOf("7");
        Instant expires = Instant.now().plus(1, ChronoUnit.HOURS).truncatedTo(ChronoUnit.SECONDS);
        // 006 전의 줄처럼 새 칸을 채우지 않고 넣는다
        jdbc.update("INSERT INTO iap_subscriptions (route,original_id,user_id,product_id,plan_id,env,state,expires_at,auto_renew) VALUES ('apple','orig-o',7,'com.example.pro','','production','paid',?,true)",
                java.sql.Timestamp.from(expires));
        Map<String, Object> s = edgeSub("orig-o");
        assertNull(s.get("billing_retry"));
        assertNull(s.get("offer_kind"));
        assertNull(s.get("price_change"));
        assertNull(s.get("price_change_deadline"));
        Purchase p = sub("orig-o", "txn-o", token, expires);
        p.state = State.INACTIVE;
        p.billingRetry = true;
        put(p);
        twice("txn-o", "orig-o");
        wantKinds("예전 줄이 재시도로", IapNotices.BILLING_RETRY);
        assertEquals(true, edgeSub("orig-o").get("billing_retry"));
    }

    // ---- 무료 체험·할인(#12) ----

    @Test
    void freeTrialToPaidIsSeparatedInTheLedger() throws Exception {
        String token = tokenOf("7");
        Instant trialEnds = Instant.now().plus(7, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS);
        Purchase trial = sub("orig-t", "txn-trial", token, trialEnds);
        trial.offerKind = Purchase.OFFER_FREE_TRIAL;
        put(trial);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-trial", null).status());
        Map<String, Object> s = edgeSub("orig-t");
        assertEquals("free_trial", s.get("offer_kind"));
        assertEquals("paid", s.get("state"));
        assertTrue(pro("7"), "체험 중에도 권한이 있다");

        // 체험이 끝나고 첫 유료 갱신이 들어온다: 혜택이 없는 거래 줄이 따로 생기고, 구독 줄의 혜택은 비워진다
        put(sub("orig-t", "txn-paid", token, trialEnds.plus(30, ChronoUnit.DAYS)));
        twice("txn-paid", "orig-t");
        s = edgeSub("orig-t");
        assertNull(s.get("offer_kind"));
        assertEquals("paid", s.get("state"));
        Map<String, Object> got = new LinkedHashMap<>();
        jdbc.query("SELECT transaction_id, offer_kind FROM iap_purchases WHERE route='apple' AND original_id='orig-t'", rs -> {
            got.put(rs.getString(1), String.valueOf(rs.getString(2)));
        });
        assertEquals(Map.of("txn-trial", "free_trial", "txn-paid", "null"), got, "원장에서 체험과 유료가 갈리지 않는다");

        // 할인은 같은 방식으로 남고 권한 판정은 그대로다
        Purchase disc = sub("orig-d", "txn-disc", token, Instant.now().plus(1, ChronoUnit.HOURS));
        disc.offerKind = Purchase.OFFER_INTRO_PRICE;
        put(disc);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-disc", Map.of("restore", true)).status());
        assertEquals("intro_price", edgeSub("orig-d").get("offer_kind"));
    }

    // ---- 가격 인상 동의(#13) ----

    @Test
    void priceIncreasePendingIsRecordedCountedAndNotNoticed() throws Exception {
        String token = tokenOf("7");
        Instant expires = Instant.now().plus(24, ChronoUnit.HOURS).truncatedTo(ChronoUnit.SECONDS);
        Instant deadline = Instant.now().plus(20, ChronoUnit.DAYS).truncatedTo(ChronoUnit.SECONDS);
        Purchase p = sub("orig-p", "txn-p", token, expires);
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-p", null).status());
        int before = pending();
        assertNull(edgeSub("orig-p").get("price_change"));

        // 인상이 알려져 동의 대기가 됐다(PRICE_INCREASE/PENDING 알림)
        p.priceChange = Purchase.PRICE_CHANGE_PENDING;
        p.priceChangeDeadline = deadline;
        notifyType("PRICE_INCREASE/PENDING", "txn-p", "orig-p");
        Map<String, Object> s = edgeSub("orig-p");
        assertEquals("pending", s.get("price_change"));
        assertEquals(deadline, ((java.sql.Timestamp) s.get("price_change_deadline")).toInstant());
        assertEquals("paid", s.get("state"));
        assertTrue(pro("7"), "동의 대기 중에도 권한은 그대로다");
        assertEquals(before + 1, pending());
        wantKinds("가격 인상 대기(고지 없음)", IapNotices.PURCHASE_DONE);

        // 해지(자동 갱신 끔)하면 더는 동의를 기다리지 않으니 세지 않는다
        p.autoRenew = false;
        notifyType("DID_CHANGE_RENEWAL_STATUS", "txn-p", "orig-p");
        assertEquals(before, pending(), "해지한 구독을 센다");
        p.autoRenew = true;
        notifyType("DID_CHANGE_RENEWAL_STATUS", "txn-p", "orig-p");
        assertEquals(before + 1, pending(), "다시 켠 뒤");

        // 동의했다(PRICE_INCREASE/ACCEPTED)
        p.priceChange = Purchase.PRICE_CHANGE_AGREED;
        notifyType("PRICE_INCREASE/ACCEPTED", "txn-p", "orig-p");
        assertEquals("agreed", edgeSub("orig-p").get("price_change"));
        assertEquals(before, pending());
        wantKinds("동의 뒤(가격 인상 고지는 없다. 해지 접수는 위에서 껐다 켠 것)", IapNotices.PURCHASE_DONE, IapNotices.CANCEL_SCHEDULED);
    }

    // ---- 운영자 통계 ----

    @Test
    @SuppressWarnings("unchecked")
    void adminStatsHasEdgeFieldsAndCountsOnlyProduction() throws Exception {
        String token = tokenOf("7");
        Purchase p = sub("orig-s", "txn-s", token, Instant.now().plus(1, ChronoUnit.DAYS));
        p.priceChange = Purchase.PRICE_CHANGE_PENDING;
        put(p);
        assertEquals(200, submit("7", "apple", "com.example.pro", "txn-s", null).status());
        jdbc.update("INSERT INTO iap_subscriptions (route,original_id,user_id,product_id,plan_id,env,state,expires_at,auto_renew,billing_retry) VALUES ('apple','orig-q',7,'com.example.pro','','production','inactive',now(),false,true)");
        jdbc.update("INSERT INTO iap_subscriptions (route,original_id,user_id,product_id,plan_id,env,state,expires_at,auto_renew,billing_retry) VALUES ('apple','orig-sb',7,'com.example.pro','','sandbox','inactive',now(),false,true)");

        var req = MockMvcRequestBuilders.get("/admin/iap/stats").header("X-Admin", "1");
        var res = mvc.perform(req).andReturn();
        assertEquals(200, res.getResponse().getStatus());
        Map<String, Object> body = json.readValue(res.getResponse().getContentAsString(), Map.class);
        assertEquals(1, body.get("priceIncreasePending"));
        assertEquals(1, body.get("billingRetrySubscriptions"), "샌드박스 줄은 세지 않는다");
        assertNotNull(body.get("noPlan"));
    }
}
