package io.github.dj258255.iapkit.store;

/** 개발자가 거래를 환불할 수 있는 스토어(구글). 애플은 개발자가 환불하는 API가 없어 구현하지 않는다. */
public interface IapRefunder {
    /** orderId는 {@link Purchase#transactionId}(구글 주문 ID). 비어 있으면 오류다. */
    void refund(String orderId);
}
