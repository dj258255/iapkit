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

    public Purchase copy() {
        Purchase p = new Purchase();
        p.route = route; p.transactionId = transactionId; p.originalTransactionId = originalTransactionId;
        p.bundleId = bundleId; p.productId = productId; p.planId = planId; p.state = state;
        p.accountToken = accountToken; p.quantity = quantity; p.env = env; p.purchasedAt = purchasedAt;
        p.expiresAt = expiresAt; p.revokedAt = revokedAt; p.graceUntil = graceUntil; p.autoRenew = autoRenew;
        p.acknowledged = acknowledged; p.consumed = consumed; p.linkedId = linkedId; p.currency = currency;
        p.priceMilli = priceMilli; p.country = country;
        return p;
    }
}
