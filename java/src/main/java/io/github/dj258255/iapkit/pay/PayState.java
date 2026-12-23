package io.github.dj258255.iapkit.pay;

/** 공급자가 알려 준 결제 상태를 키트의 말로 바꾼 것(spec.md 16.4). 원래 글자는 {@link Payment#providerState}에 둔다 */
public enum PayState {
    PENDING("pending"), WAITING_DEPOSIT("waiting_deposit"), PAID("paid"), PARTIAL_CANCELED("partial_canceled"),
    CANCELED("canceled"), FAILED("failed"), EXPIRED("expired");

    private final String value;

    PayState(String value) { this.value = value; }

    /** DB와 응답에 쓰는 글자(Go판 PayState와 같다) */
    public String value() { return value; }
}
