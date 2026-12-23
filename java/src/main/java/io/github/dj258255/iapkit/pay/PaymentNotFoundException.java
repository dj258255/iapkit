package io.github.dj258255.iapkit.pay;

/** 그런 결제 · 구독이 공급자에 없다. 문구에 결제 키를 넣지 않는다 */
public class PaymentNotFoundException extends RuntimeException {
    public PaymentNotFoundException(String message) { super("iap: payment not found: " + message); }
}
