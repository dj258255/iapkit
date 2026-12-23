package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.pay.CancelRequest;
import io.github.dj258255.iapkit.pay.PaymentException;
import io.github.dj258255.iapkit.pay.PaymentUnknownException;
import java.sql.Timestamp;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;

/** 정기 결제(빌링키). Go판 billing_test.go의 사례를 옮겼다 */
class WebBillingTest extends WebTestBase {
    static final String PLUS = "web.plus";

    @Autowired IapWeb web;

    @BeforeEach
    void plans() {
        jdbc.update("INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('toss',?,'subscription','plus',NULL)", PLUS);
        jdbc.update("INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('toss',?,'','month')", PLUS);
        jdbc.update("INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('toss',?,'KRW',9900)", PLUS);
    }

    record Sub(String state, Instant expires, Instant grace, boolean autoRenew, int cycle, int retries, Instant nextCharge, int ledger) {}

    private Sub sub(String orig) {
        return jdbc.queryForObject("""
                SELECT s.state, s.expires_at, s.grace_until, s.auto_renew, ws.cycle, ws.retry_count, ws.next_charge_at,
                  (SELECT count(*)::int FROM iap_purchases p WHERE p.route='toss' AND p.original_id=s.original_id)
                FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
                WHERE s.route='toss' AND s.original_id=?""", (rs, i) -> new Sub(rs.getString(1), instant(rs.getTimestamp(2)), instant(rs.getTimestamp(3)),
                rs.getBoolean(4), rs.getInt(5), rs.getInt(6), instant(rs.getTimestamp(7)), rs.getInt(8)), orig);
    }

    private static Instant instant(Timestamp t) { return t == null ? null : t.toInstant(); }

    private Resp subscribe(long user) throws Exception {
        Resp start = call("POST", "/iap/web/billing/start", user, map("route", "toss", "productId", PLUS));
        if (start.status() != 200) return start;
        String ref = start.str("customerRef");
        return call("POST", "/iap/web/billing/confirm", user, map("route", "toss", "productId", PLUS, "customerRef", ref,
                "params", map("authKey", "auth_1", "customerKey", ref), "termsVersion", "2026-12"));
    }

    private String lastOrig() { return sql("SELECT original_id FROM iap_subscriptions WHERE route='toss' AND product_id=? ORDER BY created_at DESC LIMIT 1", PLUS); }

    /** 다음 회차를 지금 걸리게 한다(시계를 앞당기는 대신) */
    private void due(String orig) { jdbc.update("UPDATE iap_web_subscriptions SET next_charge_at=now() - interval '1 second' WHERE original_id=?", orig); }

    private String lastPayState(String orig) { return sql("SELECT state FROM iap_payments WHERE subscription_id=? ORDER BY id DESC LIMIT 1", orig); }

    private static boolean plus(Resp r) { return r.body().get("entitlements") instanceof List<?> l && l.contains("plus"); }

    private Resp me(long user) throws Exception { return call("GET", "/iap/me", user, null); }

    private Resp toggle(long user, String path, String orig) throws Exception { return call("POST", "/iap/web/billing/" + path, user, map("originalId", orig)); }

    @Test
    @SuppressWarnings("unchecked")
    void 구독하고_갱신하고_해지한다() throws Exception {
        long user = user();
        Resp r = subscribe(user);
        assertEquals(200, r.status(), () -> r.body().toString());
        assertEquals("granted", r.str("status"));
        assertTrue(plus(r));
        String orig = lastOrig();
        assertTrue(orig.startsWith("ws_"));
        Sub s = sub(orig);
        assertEquals("paid", s.state());
        assertTrue(s.autoRenew());
        assertEquals(2, s.cycle());
        assertEquals(1, s.ledger());
        assertEquals(Duration.ofHours(24), Duration.between(s.nextCharge(), s.expires()), "다음 결제는 만료 하루 전");
        assertEquals(1, count("iap_consents WHERE user_id=? AND kind='terms' AND version='2026-12'", user));
        assertEquals(0, count("iap_billing_keys WHERE user_id=? AND position('bk_'::bytea in key_cipher) > 0", user), "빌링키 평문");
        // 결제 완료 고지의 만료일은 이 회차의 끝이다
        assertEquals(IapLedger.stamp(s.expires()), sql("SELECT params->>'expiresAt' FROM iap_notices WHERE user_id=? AND kind='purchase_done'", user));
        assertEquals("iap_already_entitled", call("POST", "/iap/web/billing/start", user, map("route", "toss", "productId", PLUS)).code());

        due(orig);
        sweep();
        Sub s2 = sub(orig);
        assertEquals(3, s2.cycle());
        assertEquals(2, s2.ledger());
        assertTrue(s2.expires().isAfter(s.expires().plus(Duration.ofDays(27))));
        assertNull(s2.grace());
        sweep();
        assertEquals(2, toss.calls("chargeBillingKey"), "때가 아니면 걸지 않는다");

        Resp list = call("GET", "/iap/web/billing", user, null);
        List<Map<String, Object>> cards = (List<Map<String, Object>>) list.body().get("cards");
        assertEquals(1, cards.size(), () -> list.body().toString());
        assertEquals(1, ((List<?>) list.body().get("subscriptions")).size());
        assertEquals(true, cards.get(0).get("inUse"));
        assertEquals("4242", cards.get(0).get("cardLast4"));
        assertFalse(list.body().toString().contains("bk_"), "빌링키를 내보냈다");
        long card = ((Number) cards.get(0).get("id")).longValue();
        assertEquals("iap_billing_in_use", call("DELETE", "/iap/web/billing/cards/" + card, user, null).code());

        Resp cancel = toggle(user, "cancel", orig);
        assertEquals(200, cancel.status(), () -> cancel.body().toString());
        assertEquals(false, cancel.body().get("autoRenew"));
        Sub s3 = sub(orig);
        assertFalse(s3.autoRenew());
        assertNull(s3.nextCharge());
        assertEquals("paid", s3.state());
        assertEquals(1, count("iap_consents WHERE user_id=? AND kind='cancel'", user));
        assertEquals(1, count("iap_notices WHERE user_id=? AND kind='cancel_scheduled'", user));
        assertTrue(plus(me(user)), "해지해도 만료일까지는 이용한다");
        assertEquals(true, toggle(user, "resume", orig).body().get("autoRenew"));
        assertNotNull(sub(orig).nextCharge());
        toggle(user, "cancel", orig);

        toss.deleteError = new PaymentUnknownException("down");
        assertEquals("iap_provider_unavailable", call("DELETE", "/iap/web/billing/cards/" + card, user, null).code());
        assertEquals(1, count("iap_billing_keys WHERE id=? AND deleted_at IS NULL", card));
        toss.deleteError = null;
        assertEquals(204, call("DELETE", "/iap/web/billing/cards/" + card, user, null).status());
        assertEquals(1, toss.deleted.size());
        assertEquals(1, count("iap_billing_keys WHERE user_id=? AND deleted_at IS NOT NULL AND length(key_cipher)=0", user));
        assertEquals(404, toggle(user(), "cancel", orig).status(), "남의 구독");
        assertEquals(404, call("DELETE", "/iap/web/billing/cards/" + card, user, null).status());
    }

    @Test
    void 갱신_거절은_유예를_두고_두_번_더_건다() throws Exception {
        long user = user();
        assertEquals(200, subscribe(user).status());
        String orig = lastOrig();
        for (int i = 0; i < 3; i++) toss.decline(PaymentException.rejected(400, "REJECT_CARD_PAYMENT"));
        for (int attempt = 1; attempt <= 3; attempt++) {
            due(orig);
            sweep();
            assertEquals("failed", lastPayState(orig));
            sweep();
            Sub s = sub(orig);
            assertEquals(attempt, s.retries());
            assertEquals("paid", s.state());
            assertNotNull(s.grace());
            if (attempt < 3) assertNotNull(s.nextCharge());
            else assertNull(s.nextCharge(), "세 번 거절된 뒤에는 걸지 않는다");
        }
        assertTrue(plus(me(user)), "유예 중에는 이용한다");
        assertEquals(1, count("iap_notices WHERE user_id=? AND kind='payment_failed'", user));
        jdbc.update("UPDATE iap_subscriptions SET expires_at=now()-interval '4 days', grace_until=now()-interval '1 second' WHERE original_id=?", orig);
        sweep();
        Sub s = sub(orig);
        assertEquals("inactive", s.state());
        assertFalse(s.autoRenew());
        assertFalse(plus(me(user)));
        assertEquals(4, toss.calls("chargeBillingKey"));
    }

    @Test
    void 영구_거절은_다시_걸지_않고_해지_취소로_되살린다() throws Exception {
        long user = user();
        subscribe(user);
        String orig = lastOrig();
        toss.decline(new PaymentException(400, "INVALID_STOPPED_CARD", "", true, true));
        due(orig);
        sweep();
        sweep();
        assertEquals("permanent:INVALID_STOPPED_CARD", sql("SELECT provider_state FROM iap_payments WHERE subscription_id=? ORDER BY id DESC LIMIT 1", orig));
        assertNull(sub(orig).nextCharge());
        assertNotNull(sub(orig).grace());
        toggle(user, "cancel", orig);
        toggle(user, "resume", orig);
        assertNotNull(sub(orig).nextCharge());
        assertEquals(1, sub(orig).retries());
        due(orig);
        sweep();
        Sub s = sub(orig);
        assertNull(s.grace());
        assertEquals(0, s.retries());
        assertEquals(2, s.ledger());
        assertEquals(3, s.cycle());
    }

    @Test
    void 갱신_결과를_모르면_다시_걸지_않고_대조가_닫는다() throws Exception {
        long user = user();
        subscribe(user);
        String orig = lastOrig();
        toss.decline(new PaymentUnknownException("lost"));
        due(orig);
        sweep();
        assertEquals("unknown", lastPayState(orig));
        due(orig);
        sweep();
        assertEquals(2, toss.calls("chargeBillingKey"));
        jdbc.update("UPDATE iap_payments SET check_after=now() WHERE subscription_id=? AND state='unknown'", orig);
        sweep();
        assertEquals("paid", lastPayState(orig));
        assertEquals(3, sub(orig).cycle());
        assertEquals(2, sub(orig).ledger());
        assertEquals(2, toss.calls("chargeBillingKey"));
    }

    @Test
    void 첫_회차가_거절되면_구독을_열지_않고_카드는_남는다() throws Exception {
        long user = user();
        toss.decline(PaymentException.rejected(400, "REJECT_CARD_PAYMENT"));
        Resp r = subscribe(user);
        assertEquals(402, r.status(), () -> r.body().toString());
        assertEquals("iap_payment_failed", r.code());
        String orig = lastOrig();
        sweep();
        sweep();
        Sub s = sub(orig);
        assertEquals("inactive", s.state());
        assertFalse(s.autoRenew());
        assertNull(s.nextCharge());
        assertEquals(0, s.ledger());
        assertEquals(1, toss.calls("chargeBillingKey"));
        long card = jdbc.queryForObject("SELECT id FROM iap_billing_keys WHERE user_id=?", Long.class, user);
        Resp again = call("POST", "/iap/web/billing/confirm", user, map("route", "toss", "productId", PLUS, "billingKeyId", card, "termsVersion", "2026-12"));
        assertEquals(200, again.status(), () -> again.body().toString());
        assertTrue(plus(again));
        // 남의 카드 번호로는 열 수 없다
        assertEquals(404, call("POST", "/iap/web/billing/confirm", user(), map("route", "toss", "productId", PLUS, "billingKeyId", card, "termsVersion", "1")).status());
    }

    @Test
    void 지금_회차를_환불하면_구독이_끝난다() throws Exception {
        long user = user();
        subscribe(user);
        String orig = lastOrig();
        String key = sql("SELECT provider_key FROM iap_payments WHERE subscription_id=?", orig);
        long id = jdbc.queryForObject("SELECT id FROM iap_payments WHERE subscription_id=?", Long.class, orig);
        toss.cancel(new CancelRequest(key, 0, "KRW", "test", "c1", null));
        web.pay.apply(id, toss.get(key));
        Sub s = sub(orig);
        assertEquals("revoked", s.state());
        assertFalse(s.autoRenew());
        assertNull(s.nextCharge());
        assertFalse(plus(me(user)));
    }

    @Test
    void 막아야_하는_요청() throws Exception {
        long user = user();
        Resp other = call("POST", "/iap/web/billing/confirm", user, map("route", "toss", "productId", PLUS, "customerRef", "ck_someone_else_aaaaaaaaaaaaaaa",
                "params", map("authKey", "a"), "termsVersion", "1"));
        assertEquals("iap_billing_customer", other.code(), () -> other.body().toString());
        assertEquals(400, call("POST", "/iap/web/billing/confirm", user, map("route", "toss", "productId", PLUS)).status(), "약관 판 없음");
        assertEquals(422, call("POST", "/iap/web/billing/start", user, map("route", "toss", "productId", ITEM)).status());
        assertEquals("iap_billing_off", call("POST", "/iap/web/billing/start", user, map("route", "kcp", "productId", PLUS)).code());
        IapBillingCipher cipher = web.billing.cipher;
        web.billing.cipher = null;
        try {
            assertEquals("iap_billing_off", call("POST", "/iap/web/billing/start", user, map("route", "toss", "productId", PLUS)).code());
        } finally {
            web.billing.cipher = cipher;
        }
        assertEquals(201, call("POST", "/iap/web/consents", user, map("kind", "withdrawal", "version", "v1", "ref", "x")).status());
        assertEquals(400, call("POST", "/iap/web/consents", user, map("kind", "marketing", "version", "v1")).status());
    }

    @Test
    void 다른_경로로_같은_권한이_있으면_열지_않는다() throws Exception {
        long user = user();
        jdbc.update("INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('apple','app.plus','subscription','plus',NULL)");
        jdbc.update("INSERT INTO iap_subscriptions(route,original_id,user_id,product_id,plan_id,env,state,expires_at,auto_renew) "
                + "VALUES('apple','1000',?,'app.plus','','production','paid',now()+interval '10 days',true)", user);
        assertEquals("iap_already_entitled", call("POST", "/iap/web/billing/start", user, map("route", "toss", "productId", PLUS)).code());
        assertEquals(404, toggle(user, "cancel", "1000").status(), "스토어 구독은 스토어에서 해지한다");
    }

    @Test
    void 두_곳이_함께_걸어도_한_번만_나간다() throws Exception {
        long user = user();
        subscribe(user);
        String orig = lastOrig();
        due(orig);
        toss.delay = Duration.ofMillis(200);
        var pool = Executors.newFixedThreadPool(4);
        try {
            List<Future<?>> done = new ArrayList<>();
            // 두 서버의 정기 처리(정기 처리 잠금 없이)와 확인 응답이 겹친 모양
            for (int i = 0; i < 4; i++) {
                int n = i;
                done.add(pool.submit(() -> {
                    if (n < 2) web.billing.sweep(() -> false);
                    else web.billing.charge("toss", orig);
                }));
            }
            for (Future<?> f : done) f.get();
        } finally {
            pool.shutdown();
        }
        assertEquals(2, toss.calls("chargeBillingKey"), "첫 회차 + 갱신 한 번");
        assertEquals(2, sub(orig).ledger());
        assertEquals(3, sub(orig).cycle());

        // 첫 회차를 모르는 동안 새 구독을 열지 않는다
        long other = user();
        toss.decline(new PaymentUnknownException("lost"));
        Resp r = subscribe(other);
        assertEquals(202, r.status(), () -> r.body().toString());
        assertEquals("iap_payment_in_progress", call("POST", "/iap/web/billing/start", other, map("route", "toss", "productId", PLUS)).code());
    }

    @Test
    void 빌링키를_풀지_못하면_걸지_않고_다시_시도하지_않는다() throws Exception {
        long user = user();
        subscribe(user);
        String orig = lastOrig();
        jdbc.update("UPDATE iap_billing_keys SET key_cipher=decode(repeat('00', 40),'hex') WHERE user_id=?", user);
        due(orig);
        sweep();
        assertEquals("key_unreadable", sql("SELECT provider_state FROM iap_payments WHERE subscription_id=? ORDER BY id DESC LIMIT 1", orig));
        assertEquals("failed", lastPayState(orig));
        sweep();
        assertNull(sub(orig).nextCharge());
        assertNotNull(sub(orig).grace());
        assertEquals(1, toss.calls("chargeBillingKey"));
    }

    @Test
    void 계정을_지우면_빌링키가_없어지고_걸지_않는다() throws Exception {
        long user = user();
        subscribe(user);
        String orig = lastOrig();
        jdbc.update("DELETE FROM users WHERE id=?", user);
        assertEquals(0, count("iap_billing_keys"));
        due(orig);
        sweep();
        assertEquals(1, toss.calls("chargeBillingKey"));
    }

    @Test
    void 연_구독의_갱신_예정_고지를_증적에도_남긴다() throws Exception {
        jdbc.update("UPDATE iap_plans SET period='year' WHERE product_id=?", PLUS);
        long user = user();
        subscribe(user);
        jdbc.update("UPDATE iap_subscriptions SET expires_at=now()+interval '10 days' WHERE original_id=?", lastOrig());
        worker.resetTimers();
        sweep();
        assertEquals(1, count("iap_notices WHERE user_id=? AND kind='renewal_upcoming'", user));
        sweep();
        sweep();
        assertEquals(1, count("iap_consents WHERE user_id=? AND kind='recurring_notice' AND channel='server'", user));
    }
}
