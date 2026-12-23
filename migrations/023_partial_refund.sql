-- 애플 부분 환불(2026-12-24, #171). 스토어가 거래 금액의 일부만 돌려준 환불의 비율이다. 단위는 1000분의 1퍼센트(40% = 40000).
--  * NULL이면 환불되지 않았거나 전액 환불이다. 전액은 비율을 적지 않는다(023 전의 환불과 같은 뜻)
--  * state는 그대로 revoked다. 장부는 비율만큼만 되돌리고, 한 번 사는 상품은 남은 비율의 수량(내림)만 인정한다
--  * 환불이 되돌려지면(REFUND_REVERSED) 다시 NULL이 된다
-- 칸을 더하기만 하므로 기존 줄은 그대로다
ALTER TABLE iap_purchases ADD COLUMN refund_milli_percent INT,
    ADD CONSTRAINT iap_purchase_refund_percent CHECK (refund_milli_percent > 0 AND refund_milli_percent < 100000);
-- 보관 테이블도 같은 칸을 가진다(TestIAPArchiveColumns)
ALTER TABLE iap_withdrawn_purchases ADD COLUMN refund_milli_percent INT,
    ADD CONSTRAINT iap_withdrawn_purchase_refund_percent CHECK (refund_milli_percent > 0 AND refund_milli_percent < 100000);
