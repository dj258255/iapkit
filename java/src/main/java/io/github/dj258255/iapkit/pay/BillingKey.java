package io.github.dj258255.iapkit.pay;

/** 발급받은 빌링키와 화면에 보일 카드 정보. key는 로그와 응답에 싣지 않는다 */
public record BillingKey(String key, String customerRef, String cardLast4, String cardIssuer) {
    @Override public String toString() { return "BillingKey[issuer=" + cardIssuer + "]"; }
}
