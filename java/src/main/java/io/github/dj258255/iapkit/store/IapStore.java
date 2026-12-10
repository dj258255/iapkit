package io.github.dj258255.iapkit.store;

/**
 * 결제 경로 하나(애플 또는 구글). 애플·구글 어댑터와 시험용 {@link FakeIapStore}가 이 모양을 따른다.
 * 지급 판단과 DB 저장은 여기서 하지 않는다.
 */
public interface IapStore {
    /** DB의 route 칸에 그대로 들어가는 값("apple", "google") */
    String route();

    /** 이 스토어에서 우리 앱을 가리키는 값(애플 번들 ID, 구글 패키지 이름). {@link IapChecks}의 기준 */
    String appId();

    /**
     * 앱이 낸 구매 증거에서 조회할 대상을 꺼낸다. 서명이 틀리면 BAD_PROOF, 다른 앱이면 WRONG_APP.
     * 애플은 스토어가 서명한 거래(JWS)여야 하고 거래 ID만 받지 않는다(숫자라 추측할 수 있다).
     * 구글은 구매 토큰 그대로다.
     */
    Ref verify(Kind kind, String proof);

    /** 스토어에 다시 물어본다. 없으면 NOT_FOUND, 통신 실패는 UNAVAILABLE. */
    Purchase lookup(Ref ref);

    /** 구독 1건의 지금 상태(가장 최근 거래). originalId는 {@link Purchase#originalTransactionId}. */
    Purchase subscription(String originalId);

    /**
     * 지급을 마쳤다고 스토어에 알린다. 구글은 3일 안에 하지 않으면 자동 환불한다. DB 커밋 뒤에 부른다.
     * consume이 true면 한 번 사는 상품을 소비 처리한다. 애플은 아무 일도 하지 않는다.
     */
    void confirm(Ref ref, String productId, boolean consume);
}
