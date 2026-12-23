package io.github.dj258255.iapkit.pay;

/**
 * 웹훅 본문에서 꺼낸 "어느 결제를 다시 볼지". 상태는 담지 않는다(본문을 믿지 않는다).
 * dedupId는 같은 알림을 거르는 값, subscriptionId가 있으면 공급자 구독의 알림이다. 빈 값은 ""
 */
public record PaymentHint(String providerKey, String orderId, String dedupId, String kind, String depositSecret, String subscriptionId) {
    @Override public String toString() { return "PaymentHint[order=" + orderId + " kind=" + kind + "]"; }
}
