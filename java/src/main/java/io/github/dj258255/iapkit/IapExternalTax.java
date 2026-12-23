package io.github.dj258255.iapkit;

import java.time.Instant;

/**
 * 외부 구매 보고(spec.md 16.20, 16.21)에 넣을 거래의 세금과 보고 통화를 앱이 정한다(Go판 Kit.ExternalTax). 키트는 세율 · 환율을 모른다.
 * 빈이 없으면 거래 줄을 만들지 않는다(애플의 거래 없음 · 모르는 토큰 보고만 한다).
 * 정기 작업 스레드에서 트랜잭션 밖에서 부른다. 던진 예외 문구는 로그와 경보에 남는다
 */
public interface IapExternalTax {
    Tax tax(Input input) throws Exception;

    /**
     * 세금을 정할 거래 하나.
     *
     * @param store 보고할 스토어: "apple" 또는 "google"
     * @param country 결제한 나라(ISO 3166-1 두 글자). 모르면 빈 값
     * @param currency 결제 통화(ISO 4217)
     * @param amountMilli 세금 포함 금액. 결제 통화의 milli-units(1 단위 = 1000)
     */
    record Input(String store, String productId, String country, String currency, long amountMilli, Instant at) {}

    /**
     * @param taxCountry 세금을 거두는 나라. 애플은 ISO 3166-1 세 글자(ESP), 구글은 사용자 세금 주소의 두 글자(KR)
     * @param taxMilli 금액에 든 세금(결제 통화 milli-units)
     * @param reportingCurrency 애플 보고 통화. 결제 통화가 애플 보고 통화 목록에 있으면 그 통화(환율 없음), 없으면 EUR · USD와 환율. 비면 결제 통화
     * @param exchangeRate 결제 통화 금액 × 환율 = 보고 통화 금액. 두 통화가 같으면 0
     * @param administrativeArea 구글 인도(IN) 거래에만 넣는 주 이름(구글 목록). 구글은 보고 통화 · 환율을 쓰지 않는다
     */
    record Tax(String taxCountry, long taxMilli, String reportingCurrency, double exchangeRate, String administrativeArea) {
        public Tax {
            taxCountry = taxCountry == null ? "" : taxCountry;
            reportingCurrency = reportingCurrency == null ? "" : reportingCurrency;
            administrativeArea = administrativeArea == null ? "" : administrativeArea;
        }

        /** 결제 통화 그대로 보고 */
        public Tax(String taxCountry, long taxMilli) { this(taxCountry, taxMilli, "", 0, ""); }
    }
}
