package io.github.dj258255.iapkit.pay;

/** 그 공급자가 지정한 결제 수단을 바로 열 수 없다 */
public class UnsupportedMethodException extends RuntimeException {
    public UnsupportedMethodException() { super("iap: unsupported payment method"); }
}
