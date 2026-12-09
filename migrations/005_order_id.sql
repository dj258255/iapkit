-- 구글 한 번 사는 상품의 주문 번호(2026-12-05, 이슈 #51)
-- 사용자가 받는 구글 영수증에는 주문 번호(GPA.…)가 적히는데, 원장의 거래 ID 칸에는 구매 토큰이 들어간다
-- (구글 한 번 사는 상품은 토큰으로 확인·소비하고 알림도 토큰으로 온다). 그래서 영수증 번호로는 거래를 찾을 수 없었다.
-- 찾는 데만 쓰는 칸이다. 유일 키와 지급 판단은 그대로 transaction_id가 맡는다. 다른 거래 종류는 거래 ID가 곧 영수증 번호라 비워 둔다.
ALTER TABLE iap_purchases ADD COLUMN order_id TEXT;
CREATE INDEX iap_purchases_order_idx ON iap_purchases (order_id) WHERE order_id IS NOT NULL;
