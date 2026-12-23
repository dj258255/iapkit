package io.github.dj258255.iapkit.pay;

/** 주문 번호로 결제를 찾을 수 있는 공급자. 결제 키를 모르는 채 결과를 모르게 된 결제를 닫는 데 쓴다 */
public interface OrderLookup {
    Payment getByOrder(String orderId);
}
