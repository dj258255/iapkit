package io.github.dj258255.iapkit.pay;

/** 결제창을 열기 전에 서버가 할 일이 있는 공급자(세션 · 주문 만들기, 결제창 서명) */
public interface Preparer {
    Checkout prepare(CheckoutRequest req);
}
