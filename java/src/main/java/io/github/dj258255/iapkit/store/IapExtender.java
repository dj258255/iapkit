package io.github.dj258255.iapkit.store;

/**
 * 구독 기간을 무료로 늘릴 수 있는 스토어(서비스 장애 보상. Go판 iap.Extender).
 * <ul>
 *   <li>애플: Extend a Subscription Renewal Date. 한 번에 1~90일, 한 사람에게 365일 동안 2번까지. 되돌릴 수 없다.
 *       결제 이력이 있는 유효한 구독만 된다(무료 체험 중, 결제 재시도 중, 만료된 구독은 안 된다). 성공하면 애플이 고객에게 메일을 보낸다</li>
 *   <li>구글: purchases.subscriptionsv2.defer. 다음 결제일을 미룬다. 구글은 고객에게 따로 알리지 않는다</li>
 * </ul>
 * 늘어난 만료일은 돌려주지 않는다. 부른 쪽이 {@link IapStore#subscription}으로 다시 물어 맞춘다.
 * 구글은 같은 요청을 두 번 보내면 두 번 늘어난다. 부르는 쪽이 한 번만 부르게 기록해야 한다(iap_extensions).
 */
public interface IapExtender {
    /** 한 번에 늘릴 수 있는 날수의 상한(애플의 상한에 맞춘다) */
    int MAX_DAYS = 90;

    /**
     * 구독 1건(originalId, 구글은 구매 토큰)의 기간을 days일 늘린다. requestId는 이 요청의 이름이다(애플이 같은 요청의 재전송을 가리는 데 쓴다. 128자까지).
     * 실패하면 던진다. 응답을 못 받은 경우도 던지므로, 스토어가 처리했을 수 있다.
     */
    void extend(String originalId, int days, String requestId);
}
