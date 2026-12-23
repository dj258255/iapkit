package io.github.dj258255.iapkit.pay;

import java.time.Duration;
import java.time.Instant;
import java.util.HashMap;
import java.util.Map;

/** 구독을 스스로 갱신하는 시험용 공급자(Go판 iap.FakeSubPG). {@link #paySubscription}, {@link #renew}, {@link #end}로 공급자 쪽 일을 일으킨다 */
public class FakeSubscriptionProvider extends FakePaymentProvider implements SubscriptionProvider {
    public final Map<String, ProviderSubscription> subs = new HashMap<>();
    public volatile Duration period = Duration.ofDays(30);

    public FakeSubscriptionProvider(String route) {
        super(route);
        keyAtPrepare = true;
    }

    @Override public synchronized void reset() {
        super.reset();
        keyAtPrepare = true;
        subs.clear();
        period = Duration.ofDays(30);
    }

    /** 구독 결제창을 사용자가 마친 것으로 만든다. [세션 키, 구독 ID] */
    public synchronized String[] paySubscription(String orderId) {
        String key = payPrepared(orderId);
        Payment p = pays.get(key);
        String subId = "fsub_" + orderId;
        ProviderInvoice inv = new ProviderInvoice("fin_" + orderId + "_" + (++seq), true, p.amount, p.currency, Instant.now());
        p.subscriptionId = subId;
        p.invoiceId = inv.id();
        for (CheckoutRequest r : prepared) if (r.orderId().equals(orderId)) p.planId = r.planId();
        ProviderSubscription s = new ProviderSubscription();
        s.id = subId; s.orderId = orderId; s.status = "active"; s.access = true; s.periodEnd = Instant.now().plus(period); s.autoRenew = true; s.invoice = inv;
        subs.put(subId, s);
        return new String[] {key, subId};
    }

    /** 다음 주기를 청구한다. paid가 false면 다시 시도하는 중(past_due) */
    public synchronized void renew(String subId, boolean paid) {
        ProviderSubscription s = subs.get(subId);
        s.invoice = new ProviderInvoice("fin_" + s.orderId + "_" + (++seq), paid, s.invoice.amount(), s.invoice.currency(), paid ? Instant.now() : null);
        s.periodEnd = s.periodEnd.plus(period);
        s.status = paid ? "active" : "past_due";
        s.access = paid;
        s.retrying = !paid;
    }

    public synchronized void end(String subId) {
        ProviderSubscription s = subs.get(subId);
        s.status = "canceled"; s.access = false; s.retrying = false; s.ended = true; s.autoRenew = false;
    }

    @Override public synchronized ProviderSubscription getSubscription(String id) {
        count("getSubscription");
        ProviderSubscription s = subs.get(id);
        if (s == null) throw new PaymentNotFoundException("fake subscription");
        return s.copy();
    }

    /** Stripe처럼 끝난 구독을 고치려 하면 확정 거절한다 */
    @Override public synchronized ProviderSubscription setAutoRenew(String id, boolean on) {
        count("setAutoRenew");
        ProviderSubscription s = subs.get(id);
        if (s != null && s.ended) throw PaymentException.rejected(400, "resource_missing");
        if (s != null) s.autoRenew = on;
        return getSubscription(id);
    }
}
