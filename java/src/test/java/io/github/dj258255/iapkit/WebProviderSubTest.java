package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Duration;
import java.time.Instant;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;

/** 공급자가 갱신하는 구독(Stripe Billing 흉내). Go판 provider_sub_test.go의 사례를 옮겼다 */
class WebProviderSubTest extends WebTestBase {
    static final String PLUS = "web.plus";

    @Autowired IapWeb web;

    @BeforeEach
    void plans() {
        jdbc.update("INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('stripe',?,'subscription','plus',NULL)", PLUS);
        jdbc.update("INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('stripe',?,'','month')", PLUS);
        jdbc.update("INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('stripe',?,'USD',999)", PLUS);
    }

    private Resp open(long user, String planId) throws Exception {
        return call("POST", "/iap/web/checkout", user, map("route", "stripe", "productId", PLUS, "planId", planId));
    }

    /** 구독 결제창을 열고 결제를 마친 뒤 확인까지 낸다. 구독 ID를 준다 */
    private String start(long user) throws Exception {
        Resp r = open(user, "");
        assertEquals(200, r.status(), () -> r.body().toString());
        String order = r.str("orderId");
        String[] paid = stripe.paySubscription(order);
        Resp c = call("POST", "/iap/web/confirm", user, map("route", "stripe", "orderId", order, "providerKey", paid[0]));
        assertEquals("granted", c.str("status"), () -> c.body().toString());
        assertTrue(plus(c));
        return paid[1];
    }

    private static boolean plus(Resp r) { return r.body().get("entitlements") instanceof List<?> l && l.contains("plus"); }

    record Sub(String state, Instant expires, Instant grace, boolean autoRenew, int ledger) {}

    private Sub sub(String id) {
        return jdbc.queryForObject("""
                SELECT state, expires_at, grace_until, auto_renew, (SELECT count(*)::int FROM iap_purchases x WHERE x.route='stripe' AND x.original_id=?)
                FROM iap_subscriptions WHERE route='stripe' AND original_id=?""", (rs, i) -> new Sub(rs.getString(1), rs.getTimestamp(2).toInstant(),
                rs.getTimestamp(3) == null ? null : rs.getTimestamp(3).toInstant(), rs.getBoolean(4), rs.getInt(5)), id, id);
    }

    private void sync(String id) { web.billing.sync("stripe", id); }

    private Resp toggle(long user, String path, String orig) throws Exception { return call("POST", "/iap/web/billing/" + path, user, map("originalId", orig)); }

    @Test
    @SuppressWarnings("unchecked")
    void 시작_갱신_실패_해지_끝() throws Exception {
        long user = user();
        String id = start(user);
        assertEquals("month", stripe.prepared.get(0).period());
        assertEquals(999, stripe.prepared.get(0).amount());
        Sub s = sub(id);
        assertEquals("paid", s.state());
        assertTrue(s.autoRenew());
        assertEquals(1, s.ledger());
        assertEquals(id, sql("SELECT subscription_id FROM iap_payments WHERE route='stripe' AND user_id=?", user));
        assertEquals("iap_already_entitled", open(user, "").code());

        stripe.renew(id, true);
        sync(id);
        Sub s2 = sub(id);
        assertEquals(2, s2.ledger());
        assertTrue(s2.expires().isAfter(s.expires()));
        assertNull(s2.grace());
        sync(id);
        assertEquals(2, sub(id).ledger(), "같은 인보이스는 한 번만");

        stripe.renew(id, false);
        sync(id);
        Sub s3 = sub(id);
        assertEquals("paid", s3.state());
        assertNotNull(s3.grace());
        assertEquals(2, s3.ledger());
        assertEquals(s2.expires(), s3.expires());
        assertEquals(1, count("iap_notices WHERE user_id=? AND kind='payment_failed'", user));
        stripe.renew(id, true);
        sync(id);
        assertNull(sub(id).grace());
        assertEquals(3, sub(id).ledger());

        Resp cancel = toggle(user, "cancel", id);
        assertEquals(200, cancel.status(), () -> cancel.body().toString());
        assertEquals(false, cancel.body().get("autoRenew"));
        assertFalse(stripe.subs.get(id).autoRenew);
        assertFalse(sub(id).autoRenew());
        assertEquals(1, count("iap_notices WHERE user_id=? AND kind='cancel_scheduled'", user));
        assertEquals(1, count("iap_consents WHERE user_id=? AND kind='cancel'", user));
        assertEquals(true, toggle(user, "resume", id).body().get("autoRenew"));

        List<Map<String, Object>> subs = (List<Map<String, Object>>) call("GET", "/iap/web/billing", user, null).body().get("subscriptions");
        assertEquals(1, subs.size());
        assertEquals("provider", subs.get(0).get("renewedBy"));

        stripe.end(id);
        sync(id);
        Sub s5 = sub(id);
        assertEquals("inactive", s5.state());
        assertFalse(s5.autoRenew());
        assertFalse(s5.expires().isAfter(Instant.now()));
        assertFalse(plus(call("GET", "/iap/me", user, null)));
    }

    @Test
    void 알림으로_받고_놓쳐도_정기_처리가_읽는다() throws Exception {
        long user = user();
        String id = start(user);
        stripe.renew(id, true);
        assertEquals(200, notify("stripe", "id", "evt_" + id, "subscription", id));
        sweep();
        assertEquals(2, sub(id).ledger());
        stripe.renew(id, true);
        jdbc.update("UPDATE iap_subscriptions SET expires_at=now()-interval '1 minute', updated_at=now()-interval '1 hour' WHERE original_id=?", id);
        sweep();
        assertEquals(3, sub(id).ledger());
        assertTrue(sub(id).expires().isAfter(Instant.now()));
        assertEquals(404, toggle(user, "cancel", "nope").status());
    }

    @Test
    void 계정을_지우면_공급자의_자동_갱신을_끈다() throws Exception {
        long user = user();
        String id = start(user);
        jdbc.update("DELETE FROM users WHERE id=?", user);
        stripe.getError = null;
        sweep();
        assertFalse(stripe.subs.get(id).autoRenew);
        assertFalse(sub(id).autoRenew());
        stripe.renew(id, true); // 해지 전에 이미 청구된 회차
        sync(id);
        assertEquals(1, count("iap_subscriptions WHERE original_id=? AND user_id IS NULL", id));
        assertEquals(2, sub(id).ledger());
    }

    @Test
    void 결제_중에_계정을_지워도_구독_줄을_만들어_해지한다() throws Exception {
        long user = user();
        String order = open(user, "").str("orderId");
        jdbc.update("DELETE FROM users WHERE id=?", user);
        String[] paid = stripe.paySubscription(order);
        assertEquals(200, notify("stripe", "id", "evt_" + paid[0], "paymentKey", paid[0]));
        sweep();
        sweep();
        assertFalse(stripe.subs.get(paid[1]).autoRenew);
        Sub s = sub(paid[1]);
        assertFalse(s.autoRenew());
        assertEquals(1, s.ledger());
    }

    @Test
    void 요금제가_둘이면_고른_요금제로_만료를_정한다() throws Exception {
        jdbc.update("INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('stripe',?,'year','year')", PLUS);
        long user = user();
        assertEquals(422, open(user, "").status());
        Resp r = open(user, "year");
        assertEquals(200, r.status(), () -> r.body().toString());
        String[] paid = stripe.paySubscription(r.str("orderId"));
        assertEquals(200, call("POST", "/iap/web/confirm", user, map("route", "stripe", "orderId", r.str("orderId"), "providerKey", paid[0])).status());
        assertEquals("year", sql("SELECT plan_id FROM iap_subscriptions WHERE original_id=?", paid[1]));
        assertTrue(sub(paid[1]).expires().isAfter(Instant.now().plus(Duration.ofDays(330))));
    }

    @Test
    void 끝난_구독의_해지_취소는_409이고_공급자를_다시_부르지_않는다() throws Exception {
        long user = user();
        String id = start(user);
        stripe.end(id);
        Resp r = toggle(user, "resume", id);
        assertEquals("iap_subscription_ended", r.code(), () -> r.body().toString());
        assertEquals("inactive", sub(id).state(), "거절 뒤 다시 읽는다");
        int calls = stripe.calls("setAutoRenew");
        assertEquals(409, toggle(user, "cancel", id).status());
        assertEquals(calls, stripe.calls("setAutoRenew"));
    }
}
