package io.github.dj258255.iapkit.pay;

import java.util.Map;

/**
 * 결제창에서 돌아온 결제를 승인하는 요청. amount와 currency는 서버가 정해 둔 값이다.
 * params는 결제창이 돌려준 그 밖의 값이다. 앱이 보낸 값이라 믿지 않는다: 어댑터는 쓰는 키만 꺼낸다. null이면 앱의 확인 요청 없이 부른 것이다
 */
public record ConfirmRequest(String providerKey, String orderId, long amount, String currency, String idempotencyKey, Map<String, String> params) {
    @Override public String toString() { return "ConfirmRequest[order=" + orderId + " amount=" + amount + " " + currency + "]"; }
}
