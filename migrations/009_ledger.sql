-- 회계 장부(분개장)와 달 마감(2026-12-12)
-- 거래 원장(iap_purchases)은 "스토어가 확인해 준 거래"이고, 이 장부는 그 거래를 돈의 흐름(차변·대변)으로 다시 적은 것이다.
-- 원장과 지급 판정은 그대로 두고, 정기 처리(iapSweep의 장부 단계, journal.go)가 원장을 읽어 뒤따라 적는다.
-- 규칙
--  * 분개(iap_journal) 하나에 줄(iap_journal_lines)이 여럿이다. 분개마다 차변 합 = 대변 합이어야 한다.
--    줄을 넣을 때마다 검사하면 첫 줄에서 실패하므로 커밋 때 검사한다(DEFERRABLE INITIALLY DEFERRED constraint trigger).
--    PostgreSQL 14 문서: constraint trigger는 FOR EACH ROW만 되고 DEFERRABLE은 constraint trigger에만 줄 수 있다.
--    그래서 줄마다 불리되, 그 줄의 분개 번호로 합을 다시 구한다(줄이 몇 개라 비용은 작다). 줄 없는 분개 머리도 커밋 때 막는다
--  * 적은 것은 고치지 않는다. 분개, 줄, 마감 기록은 UPDATE, DELETE, TRUNCATE를 트리거로 막는다. 정정은 반대 분개로 한다
--    (reverses_id가 UNIQUE라 한 분개는 한 번만 반대된다). 보관 기간이 지난 분개를 지우는 길은 iap_ledger_purge 함수 하나다.
--    트리거는 사고와 코드 실수를 막는다. 테이블 소유자(DISABLE TRIGGER)와 슈퍼유저는 못 막는다(로컬 PostgreSQL 14에서 시험함).
--    ENABLE ALWAYS로 session_replication_role=replica 우회만 막는다. 더 막으려면 앱 역할을 소유자와 나누고 INSERT, SELECT만 준다
--  * 같은 사건을 두 번 적지 않는다. event_key(원천 사건에서 만든 키)가 UNIQUE다. 정기 처리가 두 곳에서 같이 돌아도 한 번만 들어간다
--  * 운영 거래만 적는다(env는 production이거나 비어 있다). 샌드박스는 매출이 아니다(D15)
--  * 통화가 다른 줄을 한 분개에 섞지 않는다. 통화는 분개 머리에 하나만 있다
--  * 금액은 거래 원장과 같은 단위(통화 1단위 = 1000, D20)의 정수다. 줄은 차변이나 대변 한쪽만 양수다
--  * 사용자 번호는 두지 않는다. 거래는 (route, transaction_id)로 가리키고 FK를 걸지 않는다
--    (탈퇴한 계정의 거래는 iap_withdrawn_purchases로 옮겨지고, 원장 줄은 5년 뒤 지워져도 분개는 남아야 한다)
--  * 기간(period)은 회계 시간대(Accounting.Timezone) 기준 달의 1일이다. 닫힌 달에는 분개가 들어가지 않는다.
--    닫힌 달에 귀속될 사건이 늦게 오면 넣는 함수가 가장 이른 열린 달에 적고 origin_period에 원래 달을 남긴다.
--    마감(iap_periods UPDATE)과 넣기가 겹쳐도 틈이 없게 넣기는 달 줄을 FOR SHARE로 잠근다. 마감은 넣기의 커밋을 기다린다
--  * 정산 보고서 대사 테이블은 010에서 만든다

CREATE TABLE iap_periods (
    period      DATE PRIMARY KEY CHECK (extract(day FROM period) = 1),
    state       TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'closed')),
    closed_at   TIMESTAMPTZ,
    closed_by   TEXT,
    reviewed_at TIMESTAMPTZ,
    reviewed_by TEXT,
    snapshot    JSONB,   -- 마감할 때의 시산표
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 마감, 다시 열기, 검토의 기록. 추가만 한다. 달 줄(iap_periods)은 상태가 바뀌므로 바뀐 이력은 여기에 남는다.
-- 마감 줄에는 그때의 시산표(snapshot)를 함께 남긴다(다시 열고 다시 마감해도 앞 마감의 숫자가 남게). 다시 열기는 사유가 있어야 한다
CREATE TABLE iap_period_log (
    id       BIGSERIAL PRIMARY KEY,
    period   DATE NOT NULL REFERENCES iap_periods (period),
    action   TEXT NOT NULL CHECK (action IN ('close', 'reopen', 'review')),
    actor    TEXT NOT NULL,
    reason   TEXT,
    snapshot JSONB,
    at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (action <> 'reopen' OR length(btrim(coalesce(reason, ''))) > 0)
);
CREATE INDEX iap_period_log_period_idx ON iap_period_log (period, at);

CREATE TABLE iap_journal (
    id             BIGSERIAL PRIMARY KEY,
    event_key      TEXT NOT NULL UNIQUE,  -- 멱등 키. purchase:<route>:<거래>, fee:<route>:<거래>, refund:<route>:<거래>:<n>, reversal:<분개 번호>
    kind           TEXT NOT NULL CHECK (kind IN ('purchase', 'fee', 'recognition', 'refund', 'settlement', 'adjustment', 'reversal')),
    route          TEXT,
    transaction_id TEXT,                  -- 거래 원장의 transaction_id. 사람이 적는 조정에는 없다
    product_id     TEXT,
    purchase_kind  TEXT CHECK (purchase_kind IN ('subscription', 'product')),
    env            TEXT CHECK (env = 'production'),
    country        TEXT CHECK (country ~ '^[A-Z]{2}$'),
    currency       TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    occurred_at    TIMESTAMPTZ NOT NULL,  -- 스토어에서 일어난 때(산 때, 환불된 때)
    posted_at      TIMESTAMPTZ NOT NULL DEFAULT now(),  -- 장부에 적은 때
    period         DATE NOT NULL REFERENCES iap_periods (period),
    origin_period  DATE CHECK (origin_period < period),  -- 원래 달이 닫혀 있어 다른 달에 적었을 때만 원래 달
    reverses_id    BIGINT UNIQUE REFERENCES iap_journal (id),
    basis          TEXT NOT NULL CHECK (basis IN ('estimated', 'confirmed')),  -- 서버 값으로 적으면 estimated, 정산 보고서로 확인한 값이면 confirmed
    memo           TEXT,
    actor          TEXT,                  -- 사람이 적은 분개만
    CHECK ((kind = 'reversal') = (reverses_id IS NOT NULL))
);
CREATE INDEX iap_journal_txn_idx ON iap_journal (route, transaction_id, kind) WHERE transaction_id IS NOT NULL;
CREATE INDEX iap_journal_period_idx ON iap_journal (period, kind);

CREATE TABLE iap_journal_lines (
    id           BIGSERIAL PRIMARY KEY,
    journal_id   BIGINT NOT NULL REFERENCES iap_journal (id),
    account      TEXT   NOT NULL CHECK (account IN ('store_receivable', 'deferred_revenue', 'vat_payable', 'revenue', 'refunds',
                                                    'store_fee', 'cash', 'fx_difference', 'adjustment')),
    debit_milli  BIGINT NOT NULL DEFAULT 0 CHECK (debit_milli >= 0),
    credit_milli BIGINT NOT NULL DEFAULT 0 CHECK (credit_milli >= 0),
    CHECK ((debit_milli > 0) <> (credit_milli > 0))
);
CREATE INDEX iap_journal_lines_journal_idx ON iap_journal_lines (journal_id);
CREATE INDEX iap_journal_lines_account_idx ON iap_journal_lines (account, journal_id);

-- 분개마다 차변 합 = 대변 합(커밋 때)
CREATE FUNCTION iap_journal_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    jid BIGINT;
    d   BIGINT;
    c   BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN jid := OLD.journal_id; ELSE jid := NEW.journal_id; END IF;
    SELECT coalesce(sum(debit_milli), 0), coalesce(sum(credit_milli), 0) INTO d, c FROM iap_journal_lines WHERE journal_id = jid;
    IF d <> c THEN
        RAISE EXCEPTION 'unbalanced journal %: debit % credit %', jid, d, c USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER iap_journal_lines_balanced AFTER INSERT OR UPDATE OR DELETE ON iap_journal_lines
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION iap_journal_balanced();

-- 줄 없는 분개 머리를 막는다(커밋 때)
CREATE FUNCTION iap_journal_has_lines() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM iap_journal_lines WHERE journal_id = NEW.id) THEN
        RAISE EXCEPTION 'journal % has no lines', NEW.id USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER iap_journal_has_lines AFTER INSERT ON iap_journal
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION iap_journal_has_lines();

-- 닫힌 달(또는 줄이 없는 달)에는 분개도 줄도 넣지 않는다. 달 줄을 FOR SHARE로 잠가 마감과 차례로 선다.
-- 뒤의 달이 닫혀 있으면 열린 달이어도 넣지 않는다(닫힌 달 앞의 빈 달에 넣으면 닫힌 달의 시작 잔액이 바뀐다).
-- 키트는 넣기 전에 가장 늦은 닫힌 달 뒤의 열린 달로 옮기므로(journal.go iapOpenPeriod) 이 검사는 다른 길로 넣을 때의 막이다
CREATE FUNCTION iap_journal_open_period() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    p DATE;
    s TEXT;
BEGIN
    IF TG_TABLE_NAME = 'iap_journal' THEN
        p := NEW.period;
    ELSE
        SELECT period INTO p FROM iap_journal WHERE id = NEW.journal_id;
    END IF;
    SELECT state INTO s FROM iap_periods WHERE period = p FOR SHARE;
    IF s IS DISTINCT FROM 'open' THEN
        RAISE EXCEPTION 'period % is not open (state=%)', p, s USING ERRCODE = '23514';
    END IF;
    IF EXISTS (SELECT 1 FROM iap_periods WHERE period > p AND state = 'closed') THEN
        RAISE EXCEPTION 'period % is not open (a later period is closed)', p USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER iap_journal_open BEFORE INSERT ON iap_journal FOR EACH ROW EXECUTE FUNCTION iap_journal_open_period();
CREATE TRIGGER iap_journal_lines_open BEFORE INSERT ON iap_journal_lines FOR EACH ROW EXECUTE FUNCTION iap_journal_open_period();

-- 고치기·지우기 금지. 지우기는 iap_ledger_purge가 이 트랜잭션에만 iap.allow_purge를 켰을 때만 된다(분개와 줄만, 고치기는 끝까지 막는다)
CREATE FUNCTION iap_ledger_no_mutate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND TG_TABLE_NAME IN ('iap_journal', 'iap_journal_lines')
       AND current_setting('iap.allow_purge', true) = 'on' THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION '% on % is not allowed (ledger is append-only)', TG_OP, TG_TABLE_NAME USING ERRCODE = '42501';
END $$;
CREATE TRIGGER iap_journal_guard BEFORE UPDATE OR DELETE ON iap_journal FOR EACH ROW EXECUTE FUNCTION iap_ledger_no_mutate();
CREATE TRIGGER iap_journal_truncate_guard BEFORE TRUNCATE ON iap_journal FOR EACH STATEMENT EXECUTE FUNCTION iap_ledger_no_mutate();
CREATE TRIGGER iap_journal_lines_guard BEFORE UPDATE OR DELETE ON iap_journal_lines FOR EACH ROW EXECUTE FUNCTION iap_ledger_no_mutate();
CREATE TRIGGER iap_journal_lines_truncate_guard BEFORE TRUNCATE ON iap_journal_lines FOR EACH STATEMENT EXECUTE FUNCTION iap_ledger_no_mutate();
CREATE TRIGGER iap_period_log_guard BEFORE UPDATE OR DELETE ON iap_period_log FOR EACH ROW EXECUTE FUNCTION iap_ledger_no_mutate();
CREATE TRIGGER iap_period_log_truncate_guard BEFORE TRUNCATE ON iap_period_log FOR EACH STATEMENT EXECUTE FUNCTION iap_ledger_no_mutate();
ALTER TABLE iap_journal ENABLE ALWAYS TRIGGER iap_journal_guard;
ALTER TABLE iap_journal ENABLE ALWAYS TRIGGER iap_journal_truncate_guard;
ALTER TABLE iap_journal_lines ENABLE ALWAYS TRIGGER iap_journal_lines_guard;
ALTER TABLE iap_journal_lines ENABLE ALWAYS TRIGGER iap_journal_lines_truncate_guard;
ALTER TABLE iap_period_log ENABLE ALWAYS TRIGGER iap_period_log_guard;
ALTER TABLE iap_period_log ENABLE ALWAYS TRIGGER iap_period_log_truncate_guard;

-- 보관 기간이 지난 분개 지우기. p_before보다 앞선 달의 분개를 줄과 함께 지운다(줄을 분개 단위로 모두 지워야 합 검사를 지난다).
-- 남는 반대 분개가 가리키는 분개는 남긴다(FK). 한 번에 p_limit개까지. 지운 분개 수를 준다.
-- SECURITY DEFINER: 앱 역할을 소유자와 나눠 장부 테이블에 INSERT, SELECT만 준 배포에서도 이 함수로만 지울 수 있게.
-- search_path는 만들 때의 값으로 고정한다(키트 테이블이 public이 아닌 스키마에 있어도 찾게)
-- 함수 안의 막이(이 함수를 부를 수 있는 쪽이 최근 분개를 지우지 못하게. 수정 금지 트리거를 여는 유일한 길이라 여기서 지킨다)
--  * p_before는 "올해 1월 1일 − 최소 보관 5년"보다 늦을 수 없다(키트 설정 JournalKeepYears의 하한 iapJournalKeepYearsMin과 같은 값).
--    올해는 UTC 시각에 하루를 더해 정한다(회계 시간대가 UTC보다 최대 14시간 앞서도 새해 첫날 키트의 계산이 거부되지 않게. 하루 일찍 허용될 뿐 5년은 지킨다)
--  * 닫힌 달(iap_periods.state = 'closed')의 분개만 지운다. 열린 달은 아무리 오래돼도 남긴다
CREATE FUNCTION iap_ledger_purge(p_before DATE, p_limit INT) RETURNS BIGINT LANGUAGE plpgsql
    SECURITY DEFINER SET search_path FROM CURRENT AS $$
DECLARE
    n     BIGINT;
    bound DATE := make_date(extract(year FROM (now() AT TIME ZONE 'UTC') + interval '1 day')::int - 5, 1, 1);
BEGIN
    IF p_before IS NULL OR p_before > bound THEN
        RAISE EXCEPTION 'iap_ledger_purge: % is later than the minimum retention bound %', p_before, bound USING ERRCODE = '42501';
    END IF;
    PERFORM set_config('iap.allow_purge', 'on', true);
    -- 한 문장이라 FK(줄 → 분개, 반대 분개 → 분개)는 문장 끝에 한 번 검사된다
    WITH ids AS (
        SELECT j.id FROM iap_journal j
        WHERE j.period < p_before
          AND EXISTS (SELECT 1 FROM iap_periods p WHERE p.period = j.period AND p.state = 'closed')
          -- 지우지 않고 남는 반대 분개(기준보다 늦은 달이거나 열린 달)가 가리키는 분개는 남긴다
          AND NOT EXISTS (SELECT 1 FROM iap_journal r WHERE r.reverses_id = j.id
                          AND (r.period >= p_before OR NOT EXISTS (SELECT 1 FROM iap_periods rp WHERE rp.period = r.period AND rp.state = 'closed')))
        -- 번호가 큰 것부터: 반대 분개는 원래 분개보다 번호가 커서, 묶음이 끊겨도 원래 분개만 먼저 지워지는 일이 없다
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
