package io.github.dj258255.iapkit.pay;

/** 구독을 스스로 갱신하는 공급자(spec.md 16.6.1) */
public interface SubscriptionProvider {
    /** 구독을 다시 읽는다. 없으면 {@link PaymentNotFoundException} */
    ProviderSubscription getSubscription(String id);

    /** 기간 끝 해지를 예약(false)하거나 푼다(true). 바뀐 구독을 준다 */
    ProviderSubscription setAutoRenew(String id, boolean on);
}
