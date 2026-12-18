-- 스토어가 거래에 적어 준 서비스 기간(2026-12-18, v0.11.0). 수익 인식은 지금까지 다음 거래의 산 시각, 구독 만료, 요금제 주기로 기간을 추정했다.
-- 애플 거래의 구매·만료 시각과 구글 주문의 서비스 기간을 그대로 적어 두고, 있으면 그 값을 먼저 쓴다(recognize.go iapServicePeriod).
-- 키트 전의 구매와 스토어가 기간을 안 준 거래는 둘 다 NULL로 두고 예전처럼 추정한다. 칸을 더하기만 하므로 기존 줄은 그대로다
ALTER TABLE iap_purchases
    ADD COLUMN service_period_start timestamptz,
    ADD COLUMN service_period_end timestamptz,
    ADD CONSTRAINT iap_purchase_service_period CHECK (
        (service_period_start IS NULL AND service_period_end IS NULL) OR
        (service_period_start IS NOT NULL AND service_period_end IS NOT NULL AND service_period_start < service_period_end)
    );
-- 탈퇴로 주인이 없어진 거래를 옮기는 보관 테이블도 같은 칸을 가진다(TestIAPArchiveColumns)
ALTER TABLE iap_withdrawn_purchases
    ADD COLUMN service_period_start timestamptz,
    ADD COLUMN service_period_end timestamptz,
    ADD CONSTRAINT iap_withdrawn_purchase_service_period CHECK (
        (service_period_start IS NULL AND service_period_end IS NULL) OR
        (service_period_start IS NOT NULL AND service_period_end IS NOT NULL AND service_period_start < service_period_end)
    );
