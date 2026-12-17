-- 요금제 변경 예약(2026-12-18, v0.10.0). 애플은 같은 구독 그룹에서 요금제를 바꾸면(월간을 쓰다 연간을 사는 등) 지금 구독을 두고
-- 다음 갱신부터 새 상품으로 바꾼다. 그동안 거래와 상품 ID가 옛 것이라 앱이 "연간을 샀는데 월간으로 보인다"를 설명할 수 없었다(실기기 QA 2026-12-17).
-- 갱신 정보의 autoRenewProductId를 적는다. 바뀌지 않으면 NULL. 칸을 더하기만 하므로 기존 줄은 그대로다
ALTER TABLE iap_subscriptions ADD COLUMN next_product_id TEXT;
-- 탈퇴로 주인이 없어진 구독을 옮기는 보관 테이블도 같은 칸을 가진다(TestIAPArchiveColumns)
ALTER TABLE iap_withdrawn_subscriptions ADD COLUMN next_product_id TEXT;
