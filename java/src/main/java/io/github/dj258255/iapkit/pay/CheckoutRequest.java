package io.github.dj258255.iapkit.pay;

import java.time.Instant;

/**
 * 결제창을 열기 전에 공급자에 넘길 주문({@link Preparer}). method는 바로 열 수단(빈 값이면 공급자 화면에서 고른다).
 * period(month · year)가 있으면 정기 결제를 연다. expiresAt은 우리 쪽 결제창 기한이다
 */
public record CheckoutRequest(String orderId, long amount, String currency, String orderName, String productId, String method,
                              String period, String planId, Instant expiresAt) {
    public static final String CARD = "card";
    public static final String TRANSFER = "transfer";
    public static final String VIRTUAL_ACCOUNT = "virtual_account";
    public static final String EASY_PAY = "easy_pay";
    public static final String MOBILE = "mobile";
}
