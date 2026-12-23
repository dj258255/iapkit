package io.github.dj258255.iapkit.pay;

/**
 * 결제 호출의 결과를 모른다(시간 초과, 공급자 5xx, 같은 멱등 키가 처리 중). 돈이 나갔을 수도 있으므로 실패로 보지 않는다.
 * 같은 멱등 키로 다시 부르거나 조회로 닫는다(spec.md 16.9)
 */
public class PaymentUnknownException extends RuntimeException {
    public PaymentUnknownException(String message) { super("iap: payment result unknown: " + message); }
}
