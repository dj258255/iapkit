package io.github.dj258255.iapkit.pay;

import java.time.Instant;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;

/** 시험용 빌링 공급자(Go판 iap.FakeBiller). {@link FakePaymentProvider}의 결제 장부를 함께 쓴다 */
public class FakeBiller extends FakePaymentProvider implements Biller {
    /** 빌링키 → 고객 참조 */
    public final Map<String, String> keys = new HashMap<>();
    public final List<String> deleted = new ArrayList<>();
    private final List<RuntimeException> declines = new ArrayList<>();
    public volatile RuntimeException deleteError;

    public FakeBiller(String route) { super(route); }

    @Override public synchronized void reset() {
        super.reset();
        keys.clear();
        deleted.clear();
        declines.clear();
        deleteError = null;
    }

    /** 다음 결제가 e를 던진다. {@link PaymentUnknownException}이면 결제는 하고 응답만 잃는다 */
    public synchronized void decline(RuntimeException e) { declines.add(e); }

    @Override public Map<String, String> billingParams(String customerRef) { return Map.of("customerKey", customerRef); }

    @Override public synchronized BillingKey issueBillingKey(String customerRef, Map<String, String> params) {
        count("issueBillingKey");
        if (params.getOrDefault("authKey", "").isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
        String key = "bk_" + customerRef + "_" + (++seq);
        keys.put(key, customerRef);
        return new BillingKey(key, customerRef, "4242", "11");
    }

    @Override public synchronized Payment chargeBillingKey(BillingChargeRequest r) {
        count("chargeBillingKey");
        Payment prev = idem.get(r.idempotencyKey());
        if (prev != null) return prev.copy();
        if (!r.customerRef().equals(keys.get(r.key()))) throw new PaymentException(400, "NOT_MATCHES_CUSTOMER_KEY", "", true, true);
        RuntimeException fail = declines.isEmpty() ? null : declines.remove(0);
        if (fail != null && !(fail instanceof PaymentUnknownException)) throw fail;
        String key = "fbp_" + r.orderId() + "_" + (++seq);
        Payment p = new Payment();
        p.route = route; p.providerKey = key; p.orderId = r.orderId(); p.state = PayState.PAID; p.providerState = "DONE";
        p.amount = r.amount(); p.balance = r.amount(); p.currency = r.currency(); p.method = "카드"; p.approvedAt = Instant.now();
        pays.put(key, p);
        idem.put(r.idempotencyKey(), p.copy());
        if (fail != null) throw fail;
        return p.copy();
    }

    @Override public synchronized void deleteBillingKey(String key, String customerRef) {
        count("deleteBillingKey");
        if (deleteError != null) throw deleteError;
        keys.remove(key);
        deleted.add(key);
    }
}
