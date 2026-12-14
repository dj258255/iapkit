-- 스토어가 확인해 준 거래별 서비스 기간. 현재 구독 만료와 따로 보관한다.
-- 예전 거래나 스토어에서 기간을 받지 못한 거래는 둘 다 NULL로 둔다.
ALTER TABLE iap_purchases
    ADD COLUMN service_period_start timestamptz,
    ADD COLUMN service_period_end timestamptz,
    ADD CONSTRAINT iap_purchase_service_period CHECK (
        (service_period_start IS NULL AND service_period_end IS NULL) OR
        (service_period_start IS NOT NULL AND service_period_end IS NOT NULL AND service_period_start < service_period_end)
    );

ALTER TABLE iap_withdrawn_purchases
    ADD COLUMN service_period_start timestamptz,
    ADD COLUMN service_period_end timestamptz,
    ADD CONSTRAINT iap_withdrawn_purchase_service_period CHECK (
        (service_period_start IS NULL AND service_period_end IS NULL) OR
        (service_period_start IS NOT NULL AND service_period_end IS NOT NULL AND service_period_start < service_period_end)
    );
