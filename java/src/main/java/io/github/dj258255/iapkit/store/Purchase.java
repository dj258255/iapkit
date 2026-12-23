package io.github.dj258255.iapkit.store;

import java.time.Instant;

/**
 * 스토어가 확인해 준 거래 한 건. 앱이 보낸 값이 아니라 스토어에 다시 물어 받은 값만 담는다.
 * 시각 칸은 null이면 "없음"이다(Go판의 zero time).
 */
public class Purchase {
    public String route;
    /** 애플: 거래 ID. 구글: 주문 ID(없을 수 있다) */
    public String transactionId = "";
    /** 구독이 갱신돼도 같은 값. 애플: 원 거래 ID. 구글: 구매 토큰 */
    public String originalTransactionId = "";
    public String bundleId = "";
    public String productId = "";
    /** 구글 구독의 요금제(base plan). 애플은 비어 있다 */
    public String planId = "";
    public State state = State.PAID;
    /** 우리가 계정마다 발급한 결제용 UUID. 스토어에 안 넘겼으면 빈 문자열 */
    public String accountToken = "";
    /** 구글 수량 구매에서 산 개수. 0이면 1개로 본다 */
    public int quantity;
    public Env env = Env.PRODUCTION;
    public Instant purchasedAt;
    public Instant expiresAt;
    public Instant revokedAt;
    /** 일부만 환불됐을 때 돌려준 비율. 1000분의 1퍼센트 단위(40% = 40000), 1~99999. 0이면 환불이 아니거나 전액 환불이다. 애플만 준다 */
    public int refundMilliPercent;
    /** 결제 실패 유예가 끝나는 시각. 유예 중이 아니면 null */
    public Instant graceUntil;
    public boolean autoRenew;
    /** 스토어 확인(acknowledge)이 이미 된 거래인가. 애플은 늘 true */
    public boolean acknowledged;
    public boolean consumed;
    /** 구글: 이 구독이 대신하는 옛 구독의 구매 토큰 */
    public String linkedId = "";
    public String currency = "";
    /** 금액 x 1000. 모르면 0 */
    public long priceMilli;
    /** ISO 3166-1 두 글자. 모르면 빈 값 */
    public String country = "";
    // 아래는 구독 예외 상황(이슈 #12~#14, #49)이다. 지급 판단에 쓰지 않는다. 기록과 고지, 운영 통계용이다

    /** 결제 재시도 중(애플 billing retry, 구글 계정 보류). 권한은 없다(state는 INACTIVE). subscription()으로 물었을 때만 믿는다 */
    public boolean billingRetry;
    /** 이 회차에 적용된 혜택(OFFER_FREE_TRIAL 등). 없으면 빈 값 */
    public String offerKind = "";
    /** 가격 변경 동의 상태(PRICE_CHANGE_PENDING 등). 없으면 빈 값 */
    public String priceChange = "";
    /** 동의 기한 또는 새 가격이 적용될 예정 시각. 모르면 null */
    public Instant priceChangeDeadline;
    /** 애플: 다음 갱신 때 바뀔 상품(같은 그룹의 다른 요금제로 바꾸기를 예약, autoRenewProductId). 바뀌지 않거나 자동 갱신이 꺼져 있으면 빈 값 */
    public String nextProductId = "";

    /** 거래 한 건이 결제한 서비스 기간(회계용). 스토어에 두 시각이 모두 있을 때만 채운다. 현재 구독 상태나 권한 만료에는 쓰지 않는다 */
    public Instant servicePeriodStart;
    public Instant servicePeriodEnd;

    /** 구독 회차에 적용된 혜택(offerKind). DB의 offer_kind 칸에 이 문자열이 그대로 들어간다 */
    public static final String OFFER_FREE_TRIAL = "free_trial";
    public static final String OFFER_INTRO_PRICE = "intro_price";
    public static final String OFFER_PROMOTION = "promotion";
    /** 가격 변경 동의 상태(priceChange). DB의 price_change 칸에 이 문자열이 그대로 들어간다 */
    public static final String PRICE_CHANGE_PENDING = "pending";
    public static final String PRICE_CHANGE_AGREED = "agreed";
    public static final String PRICE_CHANGE_NOTIFIED = "notified";

    public Purchase copy() {
        Purchase p = new Purchase();
        p.route = route; p.transactionId = transactionId; p.originalTransactionId = originalTransactionId;
        p.bundleId = bundleId; p.productId = productId; p.planId = planId; p.state = state;
        p.accountToken = accountToken; p.quantity = quantity; p.env = env; p.purchasedAt = purchasedAt;
        p.expiresAt = expiresAt; p.revokedAt = revokedAt; p.refundMilliPercent = refundMilliPercent; p.graceUntil = graceUntil; p.autoRenew = autoRenew;
        p.acknowledged = acknowledged; p.consumed = consumed; p.linkedId = linkedId; p.currency = currency;
        p.priceMilli = priceMilli; p.country = country;
        p.billingRetry = billingRetry; p.offerKind = offerKind; p.priceChange = priceChange; p.priceChangeDeadline = priceChangeDeadline;
        p.nextProductId = nextProductId;
        p.servicePeriodStart = servicePeriodStart; p.servicePeriodEnd = servicePeriodEnd;
        return p;
    }
}
