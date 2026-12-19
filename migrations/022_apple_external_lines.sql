-- 애플 외부 구매 보고 줄이 원장 줄을 외래 키 없이 가리킨다(#146). web 모듈에 딸린다(modules.txt).
-- 탈퇴한 사용자의 원장 줄이 보관 정리(007)로 옮겨지면 ON DELETE SET NULL이 purchase_id를 비워서,
-- 그 뒤에 온 취소는 REFUND 줄을 만들지 못하고(BUY 줄을 purchase_id로 찾음) 갱신은 구독 시작 줄을 찾지 못했다.
-- 구글판(021)처럼 원장 줄 번호와 구독(경로, 원래 거래 ID)을 줄에 적어 둔다

ALTER TABLE iap_external_lines DROP CONSTRAINT iap_external_lines_purchase_id_fkey;
ALTER TABLE iap_external_lines
    ADD COLUMN route       TEXT,  -- BUY: 원장 줄의 경로
    ADD COLUMN original_id TEXT;  -- BUY이고 구독이면 원래 거래 ID

UPDATE iap_external_lines l SET route = pu.route, original_id = CASE WHEN pu.kind = 'subscription' THEN pu.original_id END
FROM iap_purchases pu WHERE pu.id = l.purchase_id AND l.event_type = 'BUY';

-- 이미 purchase_id가 비워진 BUY 줄은 되살릴 수 없다(보관 테이블에 원장 줄이 있어도 어느 줄인지 모른다)
CREATE INDEX iap_external_lines_sub ON iap_external_lines (route, original_id) WHERE original_id IS NOT NULL;
