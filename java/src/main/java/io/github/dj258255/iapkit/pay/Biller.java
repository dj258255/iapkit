package io.github.dj258255.iapkit.pay;

import java.util.Map;

/** 빌링키를 다루는 공급자(spec.md 16.6). 카드 번호는 서버를 지나지 않는다 */
public interface Biller {
    /** 카드 등록 창(공급자 SDK)에 넣을 값 */
    Map<String, String> billingParams(String customerRef);

    /** 등록 창이 돌려준 값으로 빌링키를 발급받는다 */
    BillingKey issueBillingKey(String customerRef, Map<String, String> params);

    /**
     * 결제한다. 거절은 {@link PaymentException}(다시 걸어도 소용없으면 permanent), 결과를 모르면 {@link PaymentUnknownException}.
     * 같은 idempotencyKey면 공급자가 한 번만 결제한다
     */
    Payment chargeBillingKey(BillingChargeRequest req);

    /** 공급자 쪽 빌링키를 지운다. 이미 없으면 그냥 돌아온다 */
    void deleteBillingKey(String key, String customerRef);
}
