-- 탈퇴한 계정의 결제 기록 분리 보관(2026-12-11, 이슈 #68)
-- 계정을 지우면 거래·구독·고지 줄의 user_id가 NULL이 되고 줄은 법정 기간(5년) 동안 남는다(retention.go).
-- 다른 법령 때문에 보존하는 기록은 이용 중인 회원의 기록과 따로 저장해야 해서(개인정보 보호법 제21조 제3항),
-- 정리가 끝난 주인 없는 줄을 아래 테이블로 옮긴다. 옮기는 일은 정기 처리가 하루에 한 번 한다(iapArchiveDetached).
--  * 옮긴 뒤에도 같은 거래가 다시 제출되면 거절해야 하므로 제출 경로가 이 테이블을 본다(원장을 먼저, 이 테이블을 나중에)
--  * 환불 알림은 이 테이블의 줄에 남긴다. 월별 집계는 두 테이블을 더한다(매출이 탈퇴로 줄어들지 않게)
--  * 그 밖의 경로(권한 판정, 구매 내역, 알림함, 운영 지표)는 이 테이블을 읽지 않는다
--  * 칸은 원래 테이블과 같고 user_id가 없다. 원래 테이블에 칸을 더하면 여기에도 더한다(TestIAPArchiveColumns가 지킨다)
CREATE TABLE iap_withdrawn_purchases (LIKE iap_purchases INCLUDING DEFAULTS);
ALTER TABLE iap_withdrawn_purchases
    DROP COLUMN user_id,
    ALTER COLUMN id DROP DEFAULT,
    ADD COLUMN archived_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD PRIMARY KEY (id),
    ADD UNIQUE (route, transaction_id);
CREATE INDEX iap_withdrawn_purchases_original_idx ON iap_withdrawn_purchases (route, original_id);
CREATE INDEX iap_withdrawn_purchases_order_idx ON iap_withdrawn_purchases (order_id) WHERE order_id IS NOT NULL;

-- 구독 1건은 끝난 뒤에 옮긴다. 옮긴 구독이 되살아나면(결제 재시도 성공, 구매 복원) 원래 테이블에 새 줄이 생기고,
-- 다시 끝나 옮길 때 이 줄을 덮어쓴다
CREATE TABLE iap_withdrawn_subscriptions (LIKE iap_subscriptions INCLUDING DEFAULTS);
ALTER TABLE iap_withdrawn_subscriptions
    DROP COLUMN user_id,
    ALTER COLUMN id DROP DEFAULT,
    ADD COLUMN archived_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD PRIMARY KEY (id),
    ADD UNIQUE (route, original_id);

CREATE TABLE iap_withdrawn_notices (LIKE iap_notices INCLUDING DEFAULTS);
ALTER TABLE iap_withdrawn_notices
    DROP COLUMN user_id,
    ALTER COLUMN id DROP DEFAULT,
    ADD COLUMN archived_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD PRIMARY KEY (id);
