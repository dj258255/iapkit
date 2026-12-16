-- 회계 장부 보강(2026-12-16, v0.9.0): 수수료 부가세 계정, 보관 삭제 보류
-- 이미 적은 분개와 줄은 건드리지 않는다(UPDATE, DELETE가 없다). 수정 금지 트리거와 닫힌 달 트리거는 그대로 둔다.
-- 제약을 바꾸는 ALTER TABLE은 줄을 고치는 일이 아니라서 그 트리거들(행 단위 UPDATE·DELETE, 문장 단위 TRUNCATE)이 불리지 않는다.
-- 새 CHECK는 붙일 때 기존 줄을 한 번 읽어 확인한다(목록을 넓히기만 하므로 늘 통과한다). 로컬 PostgreSQL 14에서 v0.8.0 상태
-- (분개가 있고 닫힌 달이 있는 DB)에 적용해 확인했다(TestMigration011OnLedgerDB)

-- 1. 수수료 부가세(매입세액) 계정. input_vat = 부가세대급금(자산). 스토어 수수료에 붙는 부가세를 스토어가 정산액에서 뗄 때 적는다
--    (Accounting.Fees의 VATOnFeeBP). 009의 계정 CHECK를 같은 이름으로 바꿔 단다
ALTER TABLE iap_journal_lines DROP CONSTRAINT iap_journal_lines_account_check;
ALTER TABLE iap_journal_lines ADD CONSTRAINT iap_journal_lines_account_check CHECK (account IN ('store_receivable', 'deferred_revenue', 'vat_payable',
    'revenue', 'refunds', 'store_fee', 'cash', 'fx_difference', 'adjustment', 'input_vat'));

-- 2. 보관 삭제 보류. 이월결손금 공제(15년) 때문에 적자 난 과세기간의 장부를 보관 기간(기본 10년)보다 오래 둬야 할 수 있다.
--    달 줄에 보류 날짜를 두면 그날까지(그날 포함, UTC 날짜) iap_ledger_purge가 그 달의 분개를 지우지 않는다. NULL이면 보류 없음
ALTER TABLE iap_periods ADD COLUMN purge_hold_until DATE;
-- 보류를 걸고 푼 기록. 사유가 있어야 한다. hold_until은 그때 건 날짜(푼 기록은 NULL)
ALTER TABLE iap_period_log ADD COLUMN hold_until DATE;
ALTER TABLE iap_period_log DROP CONSTRAINT iap_period_log_action_check;
ALTER TABLE iap_period_log ADD CONSTRAINT iap_period_log_action_check CHECK (action IN ('close', 'reopen', 'review', 'hold'));
ALTER TABLE iap_period_log ADD CONSTRAINT iap_period_log_hold_reason_check CHECK (action <> 'hold' OR length(btrim(coalesce(reason, ''))) > 0);

-- 보관 기간 삭제 함수를 바꾼다. 009와 달라진 것은 보류 중인 달을 건너뛰는 것 하나다(지우는 달에서 빼고, 남는 반대 분개로도 센다).
-- 안전 장치는 009 그대로다: SECURITY DEFINER, search_path 고정, PUBLIC 실행 권한 회수(CREATE OR REPLACE는 권한을 그대로 두지만 다시 적는다),
-- 함수 안의 5년 하한, 닫힌 달만 지움
CREATE OR REPLACE FUNCTION iap_ledger_purge(p_before DATE, p_limit INT) RETURNS BIGINT LANGUAGE plpgsql
    SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    n     BIGINT;
    bound DATE := make_date(extract(year FROM (now() AT TIME ZONE 'UTC') + interval '1 day')::int - 5, 1, 1);
    today DATE := (now() AT TIME ZONE 'UTC')::date;
BEGIN
    IF p_before IS NULL OR p_before > bound THEN
        RAISE EXCEPTION 'iap_ledger_purge: % is later than the minimum retention bound %', p_before, bound USING ERRCODE = '42501';
    END IF;
    PERFORM set_config('iap.allow_purge', 'on', true);
    WITH ids AS (
        SELECT j.id FROM iap_journal j
        WHERE j.period < p_before
          AND EXISTS (SELECT 1 FROM iap_periods p WHERE p.period = j.period AND p.state = 'closed'
                      AND (p.purge_hold_until IS NULL OR p.purge_hold_until < today))
          -- 지우지 않고 남는 반대 분개(기준보다 늦은 달, 열린 달, 보류 중인 달)가 가리키는 분개는 남긴다
          AND NOT EXISTS (SELECT 1 FROM iap_journal r WHERE r.reverses_id = j.id
                          AND (r.period >= p_before OR NOT EXISTS (SELECT 1 FROM iap_periods rp WHERE rp.period = r.period AND rp.state = 'closed'
                                                                   AND (rp.purge_hold_until IS NULL OR rp.purge_hold_until < today))))
        ORDER BY j.id DESC LIMIT p_limit
    ), gone AS (
        DELETE FROM iap_journal_lines WHERE journal_id IN (SELECT id FROM ids)
    )
    DELETE FROM iap_journal WHERE id IN (SELECT id FROM ids);
    GET DIAGNOSTICS n = ROW_COUNT;
    PERFORM set_config('iap.allow_purge', 'off', true);
    RETURN n;
END $$;
REVOKE ALL ON FUNCTION iap_ledger_purge(DATE, INT) FROM PUBLIC;
