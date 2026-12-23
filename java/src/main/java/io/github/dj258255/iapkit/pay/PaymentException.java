package io.github.dj258255.iapkit.pay;

/**
 * 공급자가 결과를 알려 준 오류. isFinal이면 같은 요청을 다시 해도 같다(카드 거절, 취소할 수 없는 금액 등).
 * permanent는 다시 걸어도 소용없는 정기 결제 거절이다(카드 정지 · 분실 · 만료 등)
 */
public class PaymentException extends RuntimeException {
    private final int status;
    private final String code;
    private final boolean isFinal;
    private final boolean permanent;

    public PaymentException(int status, String code, String message, boolean isFinal, boolean permanent) {
        super("iap: payment " + status + " " + code + ": " + message);
        this.status = status;
        this.code = code;
        this.isFinal = isFinal;
        this.permanent = permanent;
    }

    /** 다시 해도 같은 거절 */
    public static PaymentException rejected(int status, String code) { return new PaymentException(status, code, "", true, false); }

    public int status() { return status; }

    public String code() { return code; }

    public boolean isFinal() { return isFinal; }

    public boolean permanent() { return permanent; }
}
