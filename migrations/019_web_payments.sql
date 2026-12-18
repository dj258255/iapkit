-- 스토어 밖 결제의 테이블(2026-12-18, #105, spec.md 16장). 아직 이 테이블을 쓰는 코드는 없다(#106부터)
-- 원장(iap_purchases)은 그대로 "끝난 결제만" 받는다. 결제창을 띄운 뒤 끝나기 전의 상태는 iap_payments가 맡는다.
-- 원장 · 구독 · 고지 테이블은 고치지 않는다(분리 보관 테이블과 칸을 맞추는 시험, Java판, 회계 장부 트리거가 그대로 돈다).
-- 결제가 끝나면 원장에 줄이 생기고(route = 공급자, transaction_id = 공급자 결제 키) 이벤트와 장부는 지금 경로를 탄다.

-- 웹 가격표: 스토어 결제는 스토어가 금액을 정하지만 PG 결제는 서버가 정한다(spec 16.5).
--  * 상품은 iap_products의 (route, product_id)다. PG 경로의 상품도 iap_products에 그 route로 넣는다
--  * 금액은 그 통화의 최소 단위 정수(원, 센트). 공급자 단위로 바꾸는 일은 어댑터가 한다
CREATE TABLE iap_web_prices (
    route      TEXT NOT NULL,
    product_id TEXT NOT NULL,
    currency   TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    amount     BIGINT NOT NULL CHECK (amount > 0),
    active     BOOLEAN NOT NULL DEFAULT true,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (route, product_id, currency),
    FOREIGN KEY (route, product_id) REFERENCES iap_products (route, product_id)
);

-- 결제 시도: 결제창을 한 번 여는 단위(spec 16.3). 상태 전이는 키트의 전이 함수 하나만 한다(16.4)
--  * 주문 번호는 서버가 만들어 공급자에 넘긴다. 사용자 번호 · 이메일을 넣지 않는다
--  * 금액 · 통화는 서버가 정한 값이다. 공급자가 다른 값을 알리면 conflicted로 두고 지급하지 않는다
--  * purchase_id는 결제가 끝나 넣은 원장 줄 번호다. 외래 키를 걸지 않는다: 원장 줄은 탈퇴 분리 보관(007)과
--    보관 기간 정리로 옮겨지거나 지워지는데, 그때 이 테이블을 함께 잠그지 않으려고
--  * 세금 · 위치 · 환율 칸은 해외 결제(5단계)에 쓴다. 결제 때 적지 않으면 나중에 만들 수 없어 지금 만든다(16.12)
--  * raw는 마지막 조회 응답 원본이다. 결제 수단 식별자는 지우고 넣는다
CREATE TABLE iap_payments (
    id                 BIGSERIAL PRIMARY KEY,
    route              TEXT NOT NULL,
    order_id           TEXT NOT NULL CHECK (order_id ~ '^[A-Za-z0-9_-]{6,64}$'),
    user_id            BIGINT REFERENCES {{users}} ON DELETE SET NULL,
    product_id         TEXT NOT NULL,
    target             TEXT,
    units              INT NOT NULL DEFAULT 1 CHECK (units > 0),
    env                TEXT NOT NULL CHECK (env IN ('production', 'sandbox')),
    amount             BIGINT NOT NULL CHECK (amount > 0),
    currency           TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    state              TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'unknown', 'waiting_deposit', 'paid',
                           'partial_canceled', 'canceled', 'disputed', 'failed', 'expired', 'conflicted')),
    provider_key       TEXT,
    provider_state     TEXT,
    method             TEXT,
    canceled_amount    BIGINT NOT NULL DEFAULT 0,
    deposit_due        TIMESTAMPTZ,
    check_after        TIMESTAMPTZ,
    expires_at         TIMESTAMPTZ,
    purchase_id        BIGINT,
    subscription_id    TEXT,
    attempt            INT NOT NULL DEFAULT 1 CHECK (attempt > 0),
    -- 수수료 · 정산(정산 대사 #108이 채운다)
    fee_amount         BIGINT,
    settled_amount     BIGINT,
    settled_currency   TEXT CHECK (settled_currency ~ '^[A-Z]{3}$'),
    fx_rate            NUMERIC,
    fx_source          TEXT,
    fx_at              TIMESTAMPTZ,
    settled_at         TIMESTAMPTZ,
    -- 세금 · 위치(5단계). 금액 칸은 amount와 같은 통화 · 단위
    merchant_of_record TEXT NOT NULL DEFAULT 'self',
    tax_collected_by   TEXT NOT NULL DEFAULT 'none' CHECK (tax_collected_by IN ('self', 'store', 'mor', 'none')),
    price_includes_tax BOOLEAN,
    net_amount         BIGINT,
    tax_amount         BIGINT,
    tax_rate_bp        INT,
    tax_type           TEXT,
    tax_jurisdiction   TEXT,
    customer_country   TEXT CHECK (customer_country ~ '^[A-Z]{2}$'),
    country_evidence   JSONB NOT NULL DEFAULT '[]',
    evidence_conflict  BOOLEAN NOT NULL DEFAULT false,
    raw                JSONB,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (route, order_id),
    CHECK (canceled_amount BETWEEN 0 AND amount),
    CHECK (state NOT IN ('paid', 'partial_canceled', 'disputed') OR purchase_id IS NOT NULL)
);
CREATE INDEX iap_payments_user_idx ON iap_payments (user_id, created_at);
-- 대조 작업이 다시 물을 결제(16.9)
CREATE INDEX iap_payments_check_idx ON iap_payments (check_after) WHERE state IN ('pending', 'unknown', 'waiting_deposit');
-- 공급자 결제 키 하나에 결제 시도 하나(웹훅 · 돌아온 경로 · 대조가 같은 줄을 찾는다)
CREATE UNIQUE INDEX iap_payments_provider_key ON iap_payments (route, provider_key) WHERE provider_key IS NOT NULL;
-- 한 사용자 · 한 상품 · 한 대상에 진행 중인 결제는 하나(결제창을 두 번 눌러 두 건이 돌지 않게).
-- unknown도 막는다: 돈이 나갔는지 모르는 동안 새 결제를 열면 두 번 걸릴 수 있다
CREATE UNIQUE INDEX iap_payments_open ON iap_payments (user_id, product_id, COALESCE(target, ''))
    WHERE state IN ('pending', 'unknown');

-- 취소 기록: 결제 하나에 여러 줄(부분 취소를 여러 번). 합이 iap_payments.canceled_amount다(16.7)
CREATE TABLE iap_payment_cancels (
    id                  BIGSERIAL PRIMARY KEY,
    payment_id          BIGINT NOT NULL REFERENCES iap_payments ON DELETE CASCADE,
    provider_cancel_key TEXT NOT NULL,
    amount              BIGINT NOT NULL CHECK (amount > 0),
    tax_amount          BIGINT,
    reason              TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 200),
    requested_by        TEXT NOT NULL,
    canceled_at         TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (payment_id, provider_cancel_key)
);

-- 분쟁(차지백): 결제 하나에 여럿일 수 있다(16.8). 늦게 이기는 경우가 있어 닫힌 줄도 다시 바뀔 수 있다
CREATE TABLE iap_payment_disputes (
    id                  BIGSERIAL PRIMARY KEY,
    payment_id          BIGINT NOT NULL REFERENCES iap_payments ON DELETE CASCADE,
    provider_dispute_id TEXT NOT NULL,
    state               TEXT NOT NULL CHECK (state IN ('open', 'won', 'lost', 'withdrawn')),
    amount              BIGINT NOT NULL CHECK (amount > 0),
    currency            TEXT NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    reason              TEXT,
    respond_by          TIMESTAMPTZ,
    opened_at           TIMESTAMPTZ NOT NULL,
    closed_at           TIMESTAMPTZ,
    raw                 JSONB,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (payment_id, provider_dispute_id)
);
CREATE INDEX iap_payment_disputes_open_idx ON iap_payment_disputes (respond_by) WHERE state = 'open';

-- 빌링키: 정기 결제에 쓰는 공급자 쪽 결제 수단 참조(16.6). 카드 번호가 아니지만 유출되면 결제를 걸 수 있어 암호화해 둔다
--  * key_cipher = 논스 + AES-GCM 암호문. 키는 앱이 환경 변수로 준다. key_id는 어느 키로 잠갔는지(키를 바꾸는 동안 둘을 읽는다)
--  * customer_ref는 공급자에 넘긴 고객 참조(토스 customerKey). 사용자 번호를 그대로 넣지 않는다
--  * 계정을 지우면 함께 지운다(공급자 쪽 빌링키 삭제는 키트 코드가 먼저 부른다)
CREATE TABLE iap_billing_keys (
    id           BIGSERIAL PRIMARY KEY,
    user_id      BIGINT NOT NULL REFERENCES {{users}} ON DELETE CASCADE,
    route        TEXT NOT NULL,
    customer_ref TEXT NOT NULL,
    key_cipher   BYTEA NOT NULL,
    key_id       TEXT NOT NULL,
    card_last4   TEXT CHECK (card_last4 ~ '^[0-9]{4}$'),
    card_issuer  TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at   TIMESTAMPTZ
);
CREATE INDEX iap_billing_keys_user_idx ON iap_billing_keys (user_id, route) WHERE deleted_at IS NULL;

-- 키트가 갱신을 거는 구독(state_owner = library, 16.6). 구독의 지금 상태는 iap_subscriptions 한 줄이고
-- (route = 공급자, original_id = 서버가 만든 구독 번호) 여기에는 갱신 일정만 둔다
--  * 빌링키가 지워지면(계정 삭제) billing_key_id가 NULL이 되고 갱신을 걸지 않는다
CREATE TABLE iap_web_subscriptions (
    route          TEXT NOT NULL,
    original_id    TEXT NOT NULL,
    billing_key_id BIGINT REFERENCES iap_billing_keys ON DELETE SET NULL,
    period         INTERVAL NOT NULL CHECK (period > interval '0'),
    cycle          INT NOT NULL DEFAULT 1 CHECK (cycle > 0),
    next_charge_at TIMESTAMPTZ,
    retry_count    INT NOT NULL DEFAULT 0,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (route, original_id),
    FOREIGN KEY (route, original_id) REFERENCES iap_subscriptions (route, original_id) ON DELETE CASCADE
);
CREATE INDEX iap_web_subscriptions_due_idx ON iap_web_subscriptions (next_charge_at) WHERE next_charge_at IS NOT NULL;

-- 결제 증적: 동의 · 고지 · 해지 · 청약 철회의 시각과 문구 판(16.15). 줄을 고치거나 지우지 않는다(보관 기간 정리만)
CREATE TABLE iap_consents (
    id         BIGSERIAL PRIMARY KEY,
    user_id    BIGINT REFERENCES {{users}} ON DELETE SET NULL,
    kind       TEXT NOT NULL CHECK (kind IN ('terms', 'recurring_notice', 'cancel', 'withdrawal')),
    version    TEXT NOT NULL CHECK (length(version) BETWEEN 1 AND 64),
    channel    TEXT NOT NULL CHECK (channel IN ('app', 'web', 'server')),
    ref        TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX iap_consents_user_idx ON iap_consents (user_id, created_at);
