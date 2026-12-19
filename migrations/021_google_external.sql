-- 구글 Play 대체 결제 · 외부 혜택 거래 보고(Play Developer API externaltransactions, spec.md 16.21). web 모듈에 딸린다(modules.txt).
-- 앱이 Play Billing Library에서 받은 externalTransactionToken을 결제 시도에 적고, 그 결제로 생긴 원장 줄마다 거래 하나,
-- 취소 기록마다 환불 하나를 만들어 구글에 보낸다. 본문을 먼저 적고 보낸다. 거래 ID는 우리가 정하므로 결과를 모르면 조회로 확인한다

-- 결제 시도가 받은 구글 토큰. 구독 회차는 첫 회차 결제의 토큰을 따른다
ALTER TABLE iap_payments ADD COLUMN google_external_token TEXT CHECK (length(google_external_token) BETWEEN 1 AND 4096);

-- 구글에 보낼(보낸) 거래 하나. 원장 줄 하나에 하나
CREATE TABLE iap_google_external_txns (
    external_transaction_id TEXT PRIMARY KEY CHECK (external_transaction_id ~ '^[a-zA-Z0-9_-]{1,63}$'), -- 무작위(개발 · 운영이 같은 패키지를 써도 겹치지 않게)
    -- 원장 줄 번호와 구독. 외래 키를 두지 않는다: 탈퇴한 사용자의 원장 줄이 보관 정리로 지워져도 뒤에 오는 취소 · 갱신이 이 거래를 찾는다
    purchase_id             BIGINT NOT NULL,
    route                   TEXT NOT NULL,
    original_id             TEXT,                                                 -- 구독이면 원래 거래 ID
    initial_id              TEXT REFERENCES iap_google_external_txns,             -- 구독 갱신이면 첫 거래
    pre_tax_micros          BIGINT NOT NULL CHECK (pre_tax_micros >= 0),
    currency                TEXT NOT NULL,
    body                    JSONB NOT NULL,                                       -- iap.GoogleExternalTransaction
    state                   TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'reported', 'rejected')),
    attempts                INT NOT NULL DEFAULT 0,
    next_try_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error              TEXT,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    reported_at             TIMESTAMPTZ
);
CREATE UNIQUE INDEX iap_google_external_txns_purchase ON iap_google_external_txns (purchase_id);
CREATE INDEX iap_google_external_txns_sub ON iap_google_external_txns (route, original_id) WHERE original_id IS NOT NULL;
CREATE INDEX iap_google_external_txns_due_idx ON iap_google_external_txns (next_try_at) WHERE state = 'pending';

-- 보고한 거래의 환불 하나. 취소 기록 하나에 하나. 같은 거래의 환불은 차례대로 보낸다(부분 환불은 남은 금액보다 작아야 한다)
CREATE TABLE iap_google_external_refunds (
    refund_id               TEXT PRIMARY KEY CHECK (refund_id ~ '^[a-zA-Z0-9_-]{1,63}$'),
    external_transaction_id TEXT NOT NULL REFERENCES iap_google_external_txns,
    cancel_id               BIGINT REFERENCES iap_payment_cancels ON DELETE SET NULL,
    full_refund             BOOLEAN NOT NULL,
    pre_tax_micros          BIGINT NOT NULL CHECK (pre_tax_micros >= 0),          -- 이 환불의 세전 금액(전액이면 남은 금액)
    body                    JSONB NOT NULL,                                       -- iap.GoogleExternalRefund
    state                   TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'reported', 'rejected')),
    attempts                INT NOT NULL DEFAULT 0,
    next_try_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error              TEXT,
    created_at              TIMESTAMPTZ NOT NULL DEFAULT now(),
    reported_at             TIMESTAMPTZ
);
CREATE UNIQUE INDEX iap_google_external_refunds_cancel ON iap_google_external_refunds (cancel_id) WHERE cancel_id IS NOT NULL;
CREATE INDEX iap_google_external_refunds_due_idx ON iap_google_external_refunds (next_try_at) WHERE state = 'pending';
