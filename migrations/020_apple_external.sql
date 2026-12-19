-- 애플 외부 구매 보고(External Purchase Server API, spec.md 16.20). web 모듈에 딸린다(modules.txt).
-- 앱이 받은 외부 구매 토큰을 사용자와 묶어 두고, 그 토큰으로 일어난 거래를 줄(line item)로 만들어 애플에 보고한다.
-- 거래가 없었던 토큰, 우리가 모르는 토큰도 보고한다. 보낸 보고는 그대로 남긴다(같은 requestIdentifier로 다시 보내기, 감사)

-- 외부 구매 토큰 하나. 앱이 보냈거나(source app) 애플 알림으로 처음 알았다(source notification)
CREATE TABLE iap_external_tokens (
    external_purchase_id TEXT PRIMARY KEY CHECK (length(external_purchase_id) BETWEEN 1 AND 128),
    user_id              BIGINT REFERENCES {{users}} ON DELETE SET NULL,
    env                  TEXT NOT NULL CHECK (env IN ('production', 'sandbox')),
    token_type           TEXT,                 -- ACQUISITION, SERVICES, CORE_TECHNOLOGY. 커스텀 링크 토큰만
    token_created_at     TIMESTAMPTZ NOT NULL,
    token_expires_at     TIMESTAMPTZ,          -- 커스텀 링크 토큰만
    source               TEXT NOT NULL CHECK (source IN ('app', 'notification')),
    -- 거래 없음·모르는 토큰 보고를 했는지. open이면 아직 하지 않았다(거래 줄 보고는 iap_external_lines가 따로 센다)
    report_state         TEXT NOT NULL DEFAULT 'open' CHECK (report_state IN ('open', 'no_line_item', 'unrecognized')),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX iap_external_tokens_user_idx ON iap_external_tokens (user_id);
CREATE INDEX iap_external_tokens_open_idx ON iap_external_tokens (created_at) WHERE report_state = 'open';

-- 결제 시도가 어느 토큰으로 일어났는지. 구독 회차는 첫 회차 결제의 토큰을 따른다
ALTER TABLE iap_payments ADD COLUMN external_purchase_id TEXT REFERENCES iap_external_tokens ON DELETE RESTRICT;
CREATE INDEX iap_payments_external_idx ON iap_payments (external_purchase_id) WHERE external_purchase_id IS NOT NULL;

-- 애플에 보낸(보낼) 보고 한 건. 본문을 먼저 적고 보낸다. 결과를 모르면 같은 request_id로 다시 확인·전송한다
CREATE TABLE iap_external_reports (
    request_id           UUID PRIMARY KEY,
    external_purchase_id TEXT NOT NULL REFERENCES iap_external_tokens ON DELETE RESTRICT,
    status               TEXT NOT NULL CHECK (status IN ('LINE_ITEM', 'NO_LINE_ITEM', 'UNRECOGNIZED_TOKEN', 'DUPLICATE_TOKEN')),
    body                 JSONB NOT NULL,
    state                TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'accepted', 'rejected', 'requeued')),
    attempts             INT NOT NULL DEFAULT 0,
    next_try_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error           TEXT,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    accepted_at          TIMESTAMPTZ
);
CREATE INDEX iap_external_reports_due_idx ON iap_external_reports (next_try_at) WHERE state = 'pending';

-- 보고할 거래 줄 하나(구매 BUY 또는 환불 REFUND). 원장 줄(구매)이나 취소 기록(환불)에서 만든다. 한 거래는 한 줄이다
CREATE TABLE iap_external_lines (
    line_item_id         UUID PRIMARY KEY,
    external_purchase_id TEXT NOT NULL REFERENCES iap_external_tokens ON DELETE RESTRICT,
    event_type           TEXT NOT NULL CHECK (event_type IN ('BUY', 'REFUND')),
    -- 원장 줄·취소 기록이 보관 정리로 지워져도 보고한 내용(body)은 남는다
    purchase_id          BIGINT REFERENCES iap_purchases ON DELETE SET NULL,           -- BUY
    cancel_id            BIGINT REFERENCES iap_payment_cancels ON DELETE SET NULL,     -- REFUND
    reference_line_id    UUID REFERENCES iap_external_lines,                           -- REFUND: 환불한 BUY, 갱신: 구독 시작 BUY
    body                 JSONB NOT NULL,
    -- 담아 보낸 보고. 없으면 아직 보내지 않았다. 줄을 고른 뒤 같은 트랜잭션에서 보고를 넣어 검사를 커밋 때로 미룬다
    request_id           UUID REFERENCES iap_external_reports DEFERRABLE INITIALLY DEFERRED,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((event_type = 'BUY' AND cancel_id IS NULL) OR (event_type = 'REFUND' AND purchase_id IS NULL))
);
CREATE UNIQUE INDEX iap_external_lines_buy ON iap_external_lines (purchase_id) WHERE purchase_id IS NOT NULL;
CREATE UNIQUE INDEX iap_external_lines_refund ON iap_external_lines (cancel_id) WHERE cancel_id IS NOT NULL;
CREATE INDEX iap_external_lines_unsent_idx ON iap_external_lines (external_purchase_id) WHERE request_id IS NULL;
