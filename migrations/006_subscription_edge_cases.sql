-- 구독 예외 상황(이슈 #12 무료 체험·할인, #13 가격 인상 동의, #14 결제 재시도)
-- 새 칸은 모두 NULL을 받는다. 이미 있는 줄은 NULL이고 NULL은 "해당 없음 또는 아직 모름"이다. 권한 판정은 이 칸을 보지 않는다.
--  * billing_retry: 결제 재시도 중이다(애플 billing retry, 구글 계정 보류). 권한은 없다. state는 그대로 inactive다
--  * offer_kind: 지금 회차에 적용된 혜택. free_trial(무료 체험), intro_price(첫 구독 할인 가격), promotion(프로모션·오퍼 코드 같은 그 밖의 할인). 없으면 NULL
--  * price_change: 가격 변경 동의 상태. pending(동의 대기), agreed(동의함, 새 가격 적용 전), notified(동의가 필요 없는 인상, 알림만 감). 없으면 NULL
--  * price_change_deadline: 동의 기한 또는 새 가격이 적용될 예정 시각. 스토어가 주지 않으면 NULL
ALTER TABLE iap_subscriptions
    ADD COLUMN billing_retry BOOLEAN,
    ADD COLUMN offer_kind TEXT,
    ADD COLUMN price_change TEXT,
    ADD COLUMN price_change_deadline TIMESTAMPTZ;

-- 거래 줄에도 그 거래 회차의 혜택을 남긴다. 체험 회차와 그 뒤 첫 유료 회차가 원장에서 갈린다
ALTER TABLE iap_purchases ADD COLUMN offer_kind TEXT;
