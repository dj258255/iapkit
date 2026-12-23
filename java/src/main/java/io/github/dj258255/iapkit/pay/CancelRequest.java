package io.github.dj258255.iapkit.pay;

/**
 * 취소 요청. amount가 0이면 남은 금액 전부다. payment는 키트가 아는 그 결제의 지금 모습이다(결제 조회가 없는 공급자가 쓴다).
 */
public record CancelRequest(String providerKey, long amount, String currency, String reason, String idempotencyKey, Payment payment) {
    @Override public String toString() { return "CancelRequest[amount=" + amount + " " + currency + "]"; }
}
