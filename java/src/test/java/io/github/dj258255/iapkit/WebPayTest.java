package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.pay.CancelRequest;
import io.github.dj258255.iapkit.pay.CheckoutRequest;
import io.github.dj258255.iapkit.pay.PayState;
import io.github.dj258255.iapkit.pay.Payment;
import io.github.dj258255.iapkit.pay.PaymentException;
import io.github.dj258255.iapkit.pay.PaymentUnknownException;
import io.github.dj258255.iapkit.store.Env;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;

/** 일반 결제(Go판 webpay_test.go의 사례를 옮겼다) */
class WebPayTest extends WebTestBase {
    @Autowired IapWeb web;

    private void providerCancel(String key, long amount, String idem) { toss.cancel(new CancelRequest(key, amount, "KRW", "환불", idem, null)); }

    @Test
    @SuppressWarnings("unchecked")
    void 결제창을_열고_확인하면_한_번_지급한다() throws Exception {
        long user = user();
        // 앱은 /iap/me의 web에서 금액을 본다
        List<Map<String, Object>> prices = (List<Map<String, Object>>) call("GET", "/iap/me", user, null).body().get("web");
        assertTrue(prices.stream().anyMatch(m -> m.get("productId").equals(ITEM) && m.get("route").equals("toss")
                && ((Number) m.get("amount")).longValue() == 4900 && m.get("currency").equals("KRW")), () -> prices.toString());
        Resp r = checkout(user, 2026);
        assertEquals(200, r.status(), () -> r.body().toString());
        assertEquals(4900, ((Number) r.body().get("amount")).intValue());
        assertEquals("KRW", r.str("currency"));
        assertEquals(ITEM, r.str("orderName"));
        assertEquals(400, checkout(user, 0).status(), "대상 없음");
        assertEquals(422, call("POST", "/iap/web/checkout", user, map("route", "toss", "productId", "com.example.coins.100", "target", "2026")).status());
        assertEquals(400, call("POST", "/iap/web/checkout", user, map("route", "none", "productId", ITEM, "target", "2026")).status());
        assertEquals("iap_external_off", call("POST", "/iap/web/checkout", user,
                map("route", "toss", "productId", ITEM, "target", "2026", "externalPurchaseId", "t")).code());

        // 같은 상품 · 대상의 결제창을 다시 열면 앞의 것(승인 전)은 닫힌다
        String first = r.str("orderId");
        Opened o = open(user, 2026);
        assertEquals("expired", payState(first));

        assertEquals(404, confirm(user(), o.order(), o.key(), 4900).status(), "남의 주문");
        Resp c = confirm(user, o.order(), o.key(), 4900);
        assertEquals(200, c.status(), () -> c.body().toString());
        assertEquals("granted", c.str("status"));
        assertEquals(2, units(c.body(), 2026));
        assertEquals("2026", c.str("target"));
        assertEquals("paid", payState(o.order()));
        assertEquals(1, ledgerRows(o.key()));
        // 원장 줄: 금액은 milli, 공급자 확인이 필요 없어 확인됨
        assertEquals(1, count("iap_purchases WHERE transaction_id=? AND price_milli=4900000 AND currency='KRW' AND env='production' AND confirmed_at IS NOT NULL", o.key()));
        int calls = toss.calls("confirm");
        Resp again = confirm(user, o.order(), o.key(), 4900);
        assertEquals("already", again.str("status"), () -> again.body().toString());
        assertEquals(calls, toss.calls("confirm"));
        assertEquals(2, units(again.body(), 2026));
        assertEquals(1, count("iap_notices WHERE user_id=? AND template='T3'", user));
    }

    @Test
    void 금액이_다르면_승인을_부르지_않는다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        Resp r = confirm(user, o.order(), o.key(), 100);
        assertEquals(409, r.status());
        assertEquals("iap_amount_mismatch", r.code());
        assertEquals(0, toss.calls("confirm"));
        assertEquals("conflicted", payState(o.order()));
        assertEquals(409, confirm(user, o.order(), o.key(), 4900).status());
        assertEquals(0, toss.calls("confirm"));
        Opened o2 = open(user, 2026);
        assertEquals(200, confirm(user, o2.order(), o2.key(), "4900").status());
    }

    @Test
    void 거절은_failed이고_다시_열_수_있다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        toss.failNextConfirm(PaymentException.rejected(403, "REJECT_CARD_PAYMENT"));
        Resp r = confirm(user, o.order(), o.key(), 4900);
        assertEquals(402, r.status());
        assertEquals("iap_payment_failed", r.code());
        assertEquals("failed", payState(o.order()));
        assertEquals("REJECT_CARD_PAYMENT", sql("SELECT provider_state FROM iap_payments WHERE order_id=?", o.order()));
        open(user, 2026);
    }

    @Test
    void 결과를_모르면_unknown이고_대조가_한_번_지급한다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        toss.confirmLost = true;
        Resp r = confirm(user, o.order(), o.key(), 4900);
        assertEquals(202, r.status());
        assertEquals("pending", r.str("status"));
        assertEquals("unknown", payState(o.order()));
        assertEquals(0, ledgerRows(o.key()));
        assertEquals("iap_payment_in_progress", checkout(user, 2026).code());
        toss.confirmLost = false;
        jdbc.update("UPDATE iap_payments SET check_after=now() WHERE order_id=?", o.order());
        sweep();
        assertEquals("paid", payState(o.order()));
        assertEquals(1, ledgerRows(o.key()));
        Resp late = confirm(user, o.order(), o.key(), 4900);
        assertEquals("already", late.str("status"));
        assertEquals(2, units(late.body(), 2026));
    }

    @Test
    void 공급자_호출이_제한_시간을_넘기면_실패가_아니라_결과_모름이다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        Duration before = service.calls.timeout;
        service.calls.timeout = Duration.ofMillis(100);
        toss.delay = Duration.ofMillis(600);
        try {
            assertEquals(202, confirm(user, o.order(), o.key(), 4900).status());
            assertEquals("unknown", payState(o.order()));
        } finally {
            service.calls.timeout = before;
        }
    }

    @Test
    void 웹훅과_확인이_겹쳐도_원장_줄은_하나다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, notify("toss", "id", "evt-0", "paymentKey", o.key()));
        sweep();
        assertEquals("pending", payState(o.order()), "승인 전 웹훅");
        var pool = Executors.newFixedThreadPool(6);
        try {
            List<Future<Integer>> codes = new ArrayList<>();
            for (int i = 0; i < 6; i++) {
                int n = i;
                codes.add(pool.submit(() -> n % 2 == 0 ? confirm(user, o.order(), o.key(), 4900).status()
                        : notify("toss", "id", "evt-" + (n % 3), "paymentKey", o.key())));
            }
            for (Future<Integer> f : codes) assertTrue(List.of(200, 202, 409).contains(f.get()), "" + f.get());
        } finally {
            pool.shutdown();
        }
        sweep();
        sweep();
        assertEquals("paid", payState(o.order()));
        assertEquals(1, ledgerRows(o.key()));
        assertEquals(2, units(call("GET", "/iap/me", user, null).body(), 2026));
        assertEquals(1, count("iap_notices WHERE user_id=? AND template='T3'", user));
    }

    @Test
    void 같은_알림은_한_번만_넣는다() throws Exception {
        Opened o = open(user(), 2026);
        assertEquals(200, notify("toss", "id", "evt-dup", "paymentKey", o.key()));
        assertEquals(200, notify("toss", "id", "evt-dup", "paymentKey", o.key()));
        assertEquals(1, count("iap_notifications WHERE route='toss' AND notification_id='evt-dup'"));
        assertEquals(200, call("POST", "/iap/notifications/toss", null, "not json".getBytes()).status(), "풀 수 없는 본문은 200");
        assertEquals(400, call("POST", "/iap/notifications/toss", null, new byte[(1 << 20) + 1]).status());
        assertEquals(404, call("POST", "/iap/notifications/nobody", null, map("paymentKey", "x")).status());
    }

    @Test
    void 공급자_쪽_부분_취소는_금액만_전액_취소는_회수한다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, confirm(user, o.order(), o.key(), 4900).status());
        providerCancel(o.key(), 1000, "x1");
        notify("toss", "id", "cancel-1", "paymentKey", o.key());
        sweep();
        assertEquals("partial_canceled", payState(o.order()));
        assertEquals(1, count("iap_payments WHERE order_id=? AND canceled_amount=1000", o.order()));
        assertEquals(2, units(call("GET", "/iap/me", user, null).body(), 2026));
        providerCancel(o.key(), 0, "x2");
        notify("toss", "id", "cancel-2", "paymentKey", o.key());
        sweep();
        assertEquals("canceled", payState(o.order()));
        assertEquals(1, count("iap_payments WHERE order_id=? AND canceled_amount=4900", o.order()));
        assertEquals("revoked", sql("SELECT state FROM iap_purchases WHERE transaction_id=?", o.key()));
        assertEquals(2, count("iap_payment_cancels WHERE payment_id=?", payId(o.order())));
        assertEquals(0, units(call("GET", "/iap/me", user, null).body(), 2026));
        notify("toss", "id", "cancel-3", "paymentKey", o.key());
        sweep();
        assertEquals("canceled", payState(o.order()));
    }

    @Test
    void 상한을_넘게_산_결제는_자동_취소한다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, confirm(user, o.order(), o.key(), 4900).status());
        assertEquals("iap_cap_full", checkout(user, 2026).code());
        Opened o2 = open(user, 2027);
        jdbc.update("UPDATE iap_payments SET target='2026' WHERE order_id=?", o2.order());
        Resp r = confirm(user, o2.order(), o2.key(), 4900);
        assertEquals(200, r.status(), () -> r.body().toString());
        assertEquals(true, r.body().get("overCap"));
        assertEquals(true, r.body().get("autoRefund"));
        assertEquals("canceled", payState(o2.order()));
        assertEquals(2, units(r.body(), 2026));
    }

    @Test
    void 실패한_자동_취소는_대조가_다시_한다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, confirm(user, o.order(), o.key(), 4900).status());
        Opened o2 = open(user, 2027);
        jdbc.update("UPDATE iap_payments SET target='2026' WHERE order_id=?", o2.order());
        toss.failNextCancel(new PaymentUnknownException("down"));
        Resp r = confirm(user, o2.order(), o2.key(), 4900);
        assertEquals(false, r.body().get("autoRefund"));
        assertEquals("paid", payState(o2.order()));
        jdbc.update("UPDATE iap_purchases SET updated_at=now() - interval '1 hour' WHERE transaction_id=?", o2.key());
        sweep();
        assertEquals("canceled", payState(o2.order()));
    }

    @Test
    void 승인을_부르지_않은_결제창은_기한이_지나면_닫는다() throws Exception {
        long user = user();
        String order = checkout(user, 2026).str("orderId");
        jdbc.update("UPDATE iap_payments SET expires_at=now()-interval '1 second', check_after=now()-interval '1 second' WHERE order_id=?", order);
        sweep();
        assertEquals("expired", payState(order));
        assertEquals(0, toss.calls("get"));
    }

    @Test
    void 가상_계좌는_입금_알림의_secret을_맞춰_본다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        toss.asVirtualAccount(o.key(), "sec-1", Instant.now().plus(Duration.ofHours(48)));
        Resp r = confirm(user, o.order(), o.key(), 4900);
        assertEquals(202, r.status(), () -> r.body().toString());
        assertEquals("waiting_deposit", r.str("status"));
        assertNotNull(r.body().get("depositDue"));
        toss.setState(o.key(), PayState.PAID);
        assertEquals(401, notify("toss", "orderId", o.order(), "secret", "wrong"));
        toss.getError = new PaymentUnknownException("down");
        assertEquals(503, notify("toss", "orderId", o.order(), "secret", "sec-1"));
        toss.getError = null;
        assertEquals(200, notify("toss", "orderId", o.order(), "secret", "sec-1", "accountNumber", "110-123-456789"));
        // 웹훅 원문은 저장하지 않는다(입금 secret, 계좌 번호)
        String payload = sql("SELECT payload::text FROM iap_notifications WHERE route='toss' AND order_id=?", o.order());
        assertTrue(!payload.contains("sec-1") && !payload.contains("110-123") && payload.contains(o.order()) && payload.contains(o.key()), payload);
        sweep();
        assertEquals("paid", payState(o.order()));
        assertEquals(1, ledgerRows(o.key()));
    }

    @Test
    void 결제_중_계정을_지우면_주인_없이_남기고_취소한다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        toss.confirmLost = true;
        assertEquals(202, confirm(user, o.order(), o.key(), 4900).status());
        toss.confirmLost = false;
        jdbc.update("DELETE FROM users WHERE id=?", user);
        jdbc.update("UPDATE iap_payments SET check_after=now() WHERE order_id=?", o.order());
        sweep();
        assertEquals(1, count("iap_purchases WHERE transaction_id=? AND user_id IS NULL AND state='revoked'", o.key()));
        assertEquals("canceled", payState(o.order()));
    }

    @Test
    void 금액_통화_주문_번호가_다른_결제는_주지_않는다() throws Exception {
        long user = user();
        String[][] bad = {{"100", "KRW", null}, {"4900", "USD", null}, {"4900", "KRW", "o_someone_else"}};
        for (String[] b : bad) {
            Opened o = open(user, 2026);
            jdbc.update("UPDATE iap_payments SET provider_key=? WHERE order_id=?", o.key(), o.order());
            Payment p = payment(o, PayState.PAID);
            p.amount = Long.parseLong(b[0]);
            p.currency = b[1];
            if (b[2] != null) p.orderId = b[2];
            assertEquals("conflicted", web.pay.apply(payId(o.order()), p).state);
            assertEquals("conflicted", payState(o.order()));
            assertEquals(0, ledgerRows(o.key()));
        }
    }

    @Test
    void 실연동_주문을_시험_결제로_치르면_주지_않는다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        toss.edit(o.key(), p -> p.env = Env.SANDBOX);
        Resp r = confirm(user, o.order(), o.key(), 4900);
        assertEquals(409, r.status(), () -> r.body().toString());
        assertEquals("conflicted", payState(o.order()));
        assertEquals(0, ledgerRows(o.key()));
        assertEquals(1, count("iap_payments WHERE order_id=? AND provider_key=?", o.order(), o.key()), "환경만 다른 결제의 키는 남긴다");
    }

    @Test
    void 남의_결제_키를_자기_주문에_내도_주인은_확인할_수_있다() throws Exception {
        long victim = user(), other = user();
        Opened o = open(victim, 2026);
        Opened theirs = open(other, 2026);
        assertEquals(402, confirm(other, theirs.order(), o.key(), 4900).status());
        assertEquals("failed", payState(theirs.order()));
        assertNull(sql("SELECT provider_key FROM iap_payments WHERE order_id=?", theirs.order()));
        Resp r = confirm(victim, o.order(), o.key(), 4900);
        assertEquals(200, r.status(), () -> r.body().toString());
        assertEquals(1, ledgerRows(o.key()));
    }

    @Test
    void 주문_번호가_달라_conflicted가_되면_결제_키를_비운다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        jdbc.update("UPDATE iap_payments SET provider_key=? WHERE order_id=?", o.key(), o.order());
        Payment p = payment(o, PayState.PAID);
        p.orderId = "o_someone_else";
        assertEquals("conflicted", web.pay.apply(payId(o.order()), p).state);
        assertNull(sql("SELECT provider_key FROM iap_payments WHERE order_id=?", o.order()));
    }

    private static Payment payment(Opened o, PayState state) {
        Payment p = new Payment();
        p.providerKey = o.key();
        p.orderId = o.order();
        p.state = state;
        p.amount = 4900;
        p.currency = "KRW";
        return p;
    }

    @Test
    void 늦게_온_옛_답은_끝난_결제를_되돌리지_않는다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, confirm(user, o.order(), o.key(), 4900).status());
        web.pay.apply(payId(o.order()), payment(o, PayState.PENDING));
        assertEquals("paid", payState(o.order()));
        providerCancel(o.key(), 0, "c");
        notify("toss", "id", "c1", "paymentKey", o.key());
        sweep();
        web.pay.apply(payId(o.order()), payment(o, PayState.PAID));
        assertEquals("canceled", payState(o.order()));
        assertEquals("revoked", sql("SELECT state FROM iap_purchases WHERE transaction_id=?", o.key()));
    }

    // ---- 세션을 만드는 공급자(Stripe · PayPal) ----

    record Session(String order, String key) {}

    @SuppressWarnings("unchecked")
    private Session session(long user, int year) throws Exception {
        Resp r = checkout(user, year);
        assertEquals(200, r.status(), () -> r.body().toString());
        Map<String, Object> c = (Map<String, Object>) r.body().get("checkout");
        assertNotNull(c.get("providerKey"));
        assertNotNull(c.get("url"));
        return new Session(r.str("orderId"), (String) c.get("providerKey"));
    }

    private Resp confirmNoKey(long user, String order) throws Exception {
        return call("POST", "/iap/web/confirm", user, map("route", "toss", "orderId", order));
    }

    @Test
    void 세션_결제는_키_없이_확인하고_결제_전이면_대조가_이어_본다() throws Exception {
        toss.keyAtPrepare = true;
        long user = user();
        Resp r = call("POST", "/iap/web/checkout", user, map("route", "toss", "productId", ITEM, "target", "2026", "method", "card"));
        assertEquals(200, r.status(), () -> r.body().toString());
        CheckoutRequest got = toss.prepared.get(toss.prepared.size() - 1);
        assertEquals("card", got.method());
        assertEquals(4900, got.amount());
        assertNotNull(got.expiresAt());
        assertEquals(400, call("POST", "/iap/web/checkout", user, map("route", "toss", "productId", ITEM, "target", "2026", "method", "crypto")).status());
        assertEquals(0, count("iap_payments WHERE user_id=? AND state='pending'", user));

        Session s = session(user, 2026);
        assertTrue(s.key().startsWith("fps_"));
        assertEquals(202, confirmNoKey(user, s.order()).status());
        assertEquals("unknown", payState(s.order()));
        toss.payPrepared(s.order());
        checkNow(s.order());
        sweep();
        assertEquals("paid", payState(s.order()));
        assertEquals(1, ledgerRows(s.key()));
        Resp again = confirmNoKey(user, s.order());
        assertEquals("already", again.str("status"));
        assertEquals(2, units(again.body(), 2026));
    }

    @Test
    void 버린_세션에서_늦게_결제하면_대조가_준다() throws Exception {
        toss.keyAtPrepare = true;
        long user = user();
        Session old = session(user, 2026);
        Session next = session(user, 2026);
        assertEquals(1, count("iap_payments WHERE order_id=? AND state='expired' AND check_after IS NOT NULL", old.order()));
        toss.payPrepared(old.order());
        checkNow(old.order());
        sweep();
        assertEquals("paid", payState(old.order()));
        assertEquals(1, ledgerRows(old.key()));
        String first = session(user, 2027).order();
        session(user, 2027);
        checkNow(first);
        sweep();
        assertEquals(1, count("iap_payments WHERE order_id=? AND state='expired' AND check_after IS NULL", first));
        assertEquals("pending", payState(next.order()));
    }

    @Test
    void 승인만_해_둔_결제는_웹훅과_대조가_승인한다() throws Exception {
        toss.keyAtPrepare = true;
        toss.captureByUs = true;
        long user = user();
        Session a = session(user, 2026);
        toss.payPrepared(a.order());
        assertEquals(200, notify("toss", "id", "evt_approved", "paymentKey", a.key()));
        sweep();
        assertEquals("paid", payState(a.order()));
        assertEquals(1, ledgerRows(a.key()));
        Session b = session(user, 2027);
        toss.payPrepared(b.order());
        checkNow(b.order());
        sweep();
        assertEquals("paid", payState(b.order()));
        Session c = session(user, 2028);
        checkNow(c.order());
        int before = toss.calls("confirm");
        sweep();
        assertEquals("pending", payState(c.order()));
        assertEquals(before, toss.calls("confirm"));
    }

    @Test
    void 결제_키를_모르면_주문_번호로_묻는다() throws Exception {
        long user = user();
        String order = checkout(user, 2026).str("orderId");
        String key = toss.authorize(order, 4900, "KRW");
        toss.setState(key, PayState.PAID);
        jdbc.update("UPDATE iap_payments SET state='unknown', check_after=now() - interval '1 second', expires_at=now()+interval '1 day' WHERE order_id=?", order);
        sweep();
        assertEquals(key, sql("SELECT coalesce(provider_key,'') FROM iap_payments WHERE order_id=?", order));
        assertEquals("paid", payState(order));
    }

    @Test
    void 승인에서만_키가_나오는_공급자는_앱의_키를_저장하지_않는다() throws Exception {
        long user = user();
        Resp r = call("POST", "/iap/web/checkout", user, map("route", "kcp", "productId", ITEM, "target", "2026"));
        String order = r.str("orderId");
        assertEquals(400, call("POST", "/iap/web/confirm", user, map("route", "kcp", "orderId", order, "providerKey", "tno-1")).status());
        assertNull(sql("SELECT provider_key FROM iap_payments WHERE order_id=?", order));
        assertEquals("pending", payState(order));
    }

    @Test
    void 우리_키가_아닌_번호의_알림도_주문을_찾는다() throws Exception {
        toss.keyAtPrepare = true;
        toss.sessionTtl = Duration.ofHours(2);
        long user = user();
        Session s = session(user, 2026);
        assertEquals(1, count("iap_payments WHERE order_id=? AND expires_at > now() + interval '90 minutes'", s.order()));
        toss.payPrepared(s.order());
        assertEquals("granted", confirmNoKey(user, s.order()).str("status"));
        toss.setState(s.key(), PayState.CANCELED);
        toss.alias.put("pi_other", s.key());
        assertEquals(200, notify("toss", "id", "evt_refund", "paymentKey", "pi_other"));
        sweep();
        assertEquals("canceled", payState(s.order()));
        assertEquals(200, notify("toss", "id", "evt_foreign", "paymentKey", "pi_nobody"));
        sweep();
        assertEquals("ignored", sql("SELECT result FROM iap_notifications WHERE route='toss' AND target_id='pi_nobody' ORDER BY id DESC LIMIT 1"));
    }

    @Test
    void 웹훅_답_본문을_정하는_공급자() throws Exception {
        for (int i = 0; i < 2; i++) {
            Resp r = call("POST", "/iap/notifications/nicepay", null, map("id", "evt_ack", "paymentKey", "k"));
            assertEquals(200, r.status());
            assertEquals("OK", r.raw().getResponse().getContentAsString());
            assertTrue(r.raw().getResponse().getContentType().startsWith("text/html"));
        }
    }

    @Test
    @SuppressWarnings("unchecked")
    void 운영자_취소와_목록() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, confirm(user, o.order(), o.key(), 4900).status());
        long id = payId(o.order());
        String path = "/admin/iap/web/payments/" + id;
        assertEquals(404, call("POST", path + "/cancel", user, map("reason", "x")).status(), "운영자 아님");
        assertEquals(400, admin("POST", path + "/cancel", map("amount", 1000)).status(), "사유 없음");
        assertEquals("iap_cancel_over_balance", admin("POST", path + "/cancel", map("amount", 5000, "reason", "x")).code());
        Resp r = admin("POST", path + "/cancel", map("amount", 1000, "reason", "배송 지연 보상"));
        assertEquals(200, r.status(), () -> r.body().toString());
        assertEquals("partial_canceled", payState(o.order()));
        List<Map<String, Object>> cancels = (List<Map<String, Object>>) r.body().get("cancels");
        assertEquals(1, cancels.size());
        assertEquals("admin", cancels.get(0).get("requested_by"));
        assertEquals("배송 지연 보상", cancels.get(0).get("reason"));
        assertEquals("paid", sql("SELECT state FROM iap_purchases WHERE transaction_id=?", o.key()));
        assertEquals(200, admin("POST", path + "/cancel", map("reason", "고객 요청")).status());
        assertEquals("canceled", payState(o.order()));
        assertEquals("revoked", sql("SELECT state FROM iap_purchases WHERE transaction_id=?", o.key()));
        assertEquals("iap_not_cancelable", admin("POST", path + "/cancel", map("reason", "또")).code());
        Resp list = admin("GET", "/admin/iap/web/payments?order=" + o.order() + "&user=" + user, null);
        assertEquals(1, ((List<?>) list.body().get("payments")).size(), () -> list.body().toString());
        Resp one = admin("GET", path, null);
        assertEquals(2, ((List<?>) one.body().get("cancels")).size());
        assertEquals("canceled", ((Map<String, Object>) one.body().get("payment")).get("state"));
        assertEquals(404, admin("GET", "/admin/iap/web/payments/999999999", null).status());
    }

    private int cancelFrom(String path, String header, String value) throws Exception {
        var req = org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post(path).header("X-Admin", "1").header(header, value)
                .contentType("application/json").content("{\"amount\":1000,\"reason\":\"x\"}");
        return mvc.perform(req).andReturn().getResponse().getStatus();
    }

    @Test
    void 다른_사이트에서_보낸_취소는_막고_취소한_사람의_이름을_적는다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, confirm(user, o.order(), o.key(), 4900).status());
        String path = "/admin/iap/web/payments/" + payId(o.order()) + "/cancel";
        assertEquals(404, cancelFrom(path, "Sec-Fetch-Site", "cross-site"));
        assertEquals("paid", payState(o.order()));
        assertEquals(200, cancelFrom(path, "X-Admin-Name", "kim"));
        assertEquals("admin:kim", sql("SELECT requested_by FROM iap_payment_cancels WHERE payment_id=?", payId(o.order())));
    }

    @Test
    void 취소_결과를_모르면_다시_눌러도_한_번만_취소한다() throws Exception {
        long user = user();
        Opened o = open(user, 2026);
        assertEquals(200, confirm(user, o.order(), o.key(), 4900).status());
        String path = "/admin/iap/web/payments/" + payId(o.order()) + "/cancel";
        toss.cancelLost = true;
        assertEquals("iap_provider_unavailable", admin("POST", path, map("amount", 1000, "reason", "x")).code());
        toss.cancelLost = false;
        assertEquals(200, admin("POST", path, map("amount", 1000, "reason", "x")).status());
        assertEquals(1, count("iap_payment_cancels WHERE payment_id=?", payId(o.order())));
        assertEquals(1, count("iap_payments WHERE order_id=? AND canceled_amount=1000", o.order()));
    }

    // 취소를 합계로만 주는 공급자에서도 부분 취소를 거듭하면 매번 공급자에 나가고, 건별로 기록된다
    @Test
    void 합계로만_오는_취소를_거듭한다() throws Exception {
        long user = user();
        Resp c = call("POST", "/iap/web/checkout", user, map("route", "inicis", "productId", ITEM, "target", "2026"));
        String order = c.str("orderId");
        String key = inicis.authorize(order, 4900, "KRW");
        assertEquals(200, call("POST", "/iap/web/confirm", user, map("route", "inicis", "orderId", order, "providerKey", key, "amount", 4900)).status());
        for (int i = 1; i <= 3; i++) {
            assertEquals(200, admin("POST", "/admin/iap/web/payments/" + payId(order) + "/cancel", map("amount", 1000, "reason", "부분")).status());
            assertEquals(i, inicis.sent, "공급자에 나간 취소");
            assertEquals(1, count("iap_payments WHERE order_id=? AND canceled_amount=" + 1000 * i, order));
            notify("inicis", "id", "cum-" + i, "paymentKey", key); // 같은 합계를 다시 받아도 기록이 늘지 않는다
            sweep();
        }
        assertEquals("1000,1000,1000", sql("SELECT string_agg(amount::text, ',' ORDER BY id) FROM iap_payment_cancels WHERE payment_id=?", payId(order)));
    }
}
