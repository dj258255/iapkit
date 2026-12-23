package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.pay.Payment;

/** 일반 결제(IapWebPay)가 정기 결제에 맡기는 일 */
interface IapWebSubs {
    /** 구독 상품의 요금제와 가격 */
    record Plan(String productId, String planId, String entitlement, String period, long amount, String currency) {}

    /** 요금제를 정한다. planId가 비면 하나뿐이어야 한다 */
    Plan plan(String route, String productId, String planId);

    /** 새로 결제해도 되는지(같은 권한이 있거나 진행 중이면 409) */
    void guard(Object user, Plan plan);

    /** 빌링키 회차가 결제됐다. 원장 줄 번호. 전이 트랜잭션 안에서 부른다 */
    Long grantBilled(IapPayRow row, Payment p);

    /** 결제창이 공급자 구독을 만들었다. 원장 줄 번호. 전이 트랜잭션 안에서 부른다 */
    Long grantProvider(IapPayRow row, Payment p);

    /** 빌링키 회차가 전액 취소됐다. 전이 트랜잭션 안에서 부른다 */
    void refunded(IapPayRow row);

    /** 공급자 구독을 다시 읽어 맞춘다 */
    void sync(String route, String subscriptionId);
}
