package io.github.dj258255.iapkit.pay;

/** 빌링키로 한 번 결제하는 요청 */
public record BillingChargeRequest(String key, String customerRef, String orderId, String orderName, long amount, String currency,
                                   String idempotencyKey) {
    @Override public String toString() { return "BillingChargeRequest[order=" + orderId + " amount=" + amount + " " + currency + "]"; }
}
