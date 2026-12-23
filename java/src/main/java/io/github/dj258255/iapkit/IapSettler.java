package io.github.dj258255.iapkit;

import java.time.Instant;
import java.util.List;

/**
 * PG 정산 내역을 주는 앱의 빈(Go판 iap.Settler). 결제 경로마다 하나씩 만든다. PG 정산 대사(/admin/iap/recon/pg/{route})가 부른다.
 * 토스, Stripe, PayPal은 공급자를 설정하면 키트가 만든다. 그 밖의 공급자는 앱이 구현한다(호출 시간 제한도 구현에 둔다). 같은 경로면 앱의 것을 쓴다.
 */
public interface IapSettler {
    String PAYMENT = "payment", CANCEL = "cancel", DISPUTE = "dispute";

    /** 결제 경로 이름(iap_payments.route) */
    String route();

    /** 맞춰 볼 원장 줄의 환경(iap_payments.env) */
    default String env() { return "production"; }

    /** [from, to) 사이의 결제·취소·분쟁 줄. 지급(payout)이나 계정 수수료 같은 줄은 빼고 준다 */
    List<Line> settlements(Instant from, Instant to) throws Exception;

    /**
     * 정산 내역 한 건. 금액은 통화의 최소 단위 정수다.
     *
     * @param kind        PAYMENT, CANCEL, DISPUTE
     * @param orderId     우리 주문 번호(알면)
     * @param providerKey 우리가 저장한 결제 키(알면)
     * @param ref         공급자 쪽 이 거래의 번호(주문 번호를 못 찾았을 때 줄을 가리킨다)
     * @param amount      거래 금액의 절댓값
     * @param fee         공급자가 뗀 수수료(부가세 포함). 취소에서 수수료를 돌려주면 음수
     * @param net         정산액. 받으면 +, 돌려주면 −
     * @param currency    거래 통화(대문자)
     * @param netCurrency 정산 통화(비면 currency와 같다)
     * @param at          거래 시각
     * @param payoutAt    지급(예정)일. 모르면 null
     */
    record Line(String kind, String orderId, String providerKey, String ref, long amount, long fee, long net, String currency,
                String netCurrency, Instant at, Instant payoutAt) {}
}
