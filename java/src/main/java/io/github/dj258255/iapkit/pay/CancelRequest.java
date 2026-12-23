package io.github.dj258255.iapkit.pay;

/**
 * 취소 요청. amount가 0이면 남은 금액 전부다. payment는 키트가 아는 그 결제의 지금 모습이다.
 * 결제 조회가 없는 공급자는 이것으로 남은 금액을 구하고, 멱등 키가 없는 공급자(PortOne, 이니시스)는 앞선 취소가 이미 처리됐는지 본다.
 */
public record CancelRequest(String providerKey, long amount, String currency, String reason, String idempotencyKey, Payment payment) {
    /**
     * 부분 취소를 보내기 전에, 키트가 아직 모르는 취소가 공급자에 이미 있는지 본다. 답을 놓친 취소를 다시 누른 때다.
     * 참이면 취소를 보내지 않고 지금 상태를 준다(같은 금액이 두 번 나가지 않는다). 전액 취소는 남은 것만 돌려주므로 보지 않는다
     */
    boolean alreadyApplied(Payment cur) {
        return amount > 0 && payment != null && payment.amount > 0 && cur.balance < payment.amount - payment.canceled();
    }

    @Override public String toString() { return "CancelRequest[amount=" + amount + " " + currency + "]"; }
}
