-- 정산 보고서 대사(2026-12-12)
-- 스토어가 주는 정산 보고서(구글 Earnings·Estimated sales, 애플 재무 보고서)를 운영자가 올리면, 원장(iap_purchases)과 맞춰 본 결과를 남긴다.
-- 회계의 기준은 스토어 보고서다. 서버가 받은 가격은 추정이다(애플 문서: 서버 API의 price는 매출 인식·대사에 쓰지 말라).
-- 규칙
--  * 올린 파일은 sha256으로 가린다. 같은 파일을 두 번 올리면 처음 것을 돌려주고 새로 만들지 않는다
--  * 원문을 보관한다(gzip, 32 MiB 상한). 구글 보고서는 구매자의 주·우편번호·도시와 기기 칸을 지운 뒤 보관한다
--    (새로 모으는 개인정보를 만들지 않는다. 지운 칸 이름은 raw_note에 남는다. 원래 파일은 스토어 콘솔과 구글 Cloud Storage에 있다)
--  * 대사 결과(iap_recon_items)는 보고서 하나가 아니라 (종류, 달)마다 하나의 묶음이다. 애플은 지역마다 파일이 따로 오고(여러 파일),
--    원장에만 있는 것은 그 달의 파일을 모두 합쳐야 알 수 있기 때문이다. 같은 (종류, 달, 맞춘 키)는 한 줄이다(UNIQUE). 다시 맞춰도 늘지 않는다
--  * 같은 달의 새 보고서가 앞 보고서를 대체하면(구글은 같은 종류·달이면 늘, 애플은 나라·통화가 겹치면) superseded_by를 적고 대사에서 뺀다
--  * 사람이 처리한 결과(resolved_*)는 다시 맞춘 결과가 같을 때(fingerprint)만 남는다. 달라지면 지워져 다시 본다
--  * 사용자 번호는 두지 않는다. 원장 줄은 번호(purchase_id)로만 가리킨다
--  * 보관: 장부와 같다(Accounting.JournalKeepYears, 기본 10년, 보고서 달이 든 해의 다음 해 1월 1일부터 센다). recon.go iapReconPurge

CREATE TABLE iap_recon_reports (
    id            BIGSERIAL PRIMARY KEY,
    kind          TEXT NOT NULL CHECK (kind IN ('google_earnings', 'google_sales', 'apple_financial', 'apple_financial_detail')),
    period        DATE NOT NULL CHECK (extract(day FROM period) = 1),   -- 보고서의 달(구글: 파일 이름의 YYYYMM, 애플: 회계 월의 이름)
    file_name     TEXT NOT NULL CHECK (length(file_name) BETWEEN 1 AND 200),
    sha256        TEXT NOT NULL UNIQUE CHECK (sha256 ~ '^[0-9a-f]{64}$'), -- 올린 바이트 그대로의 해시
    size_bytes    BIGINT NOT NULL CHECK (size_bytes > 0),                 -- 올린 크기
    raw           BYTEA NOT NULL CHECK (octet_length(raw) <= 33554432),   -- 원문(gzip)
    raw_note      TEXT,                                                    -- 원문에서 지운 칸
    timezone      TEXT NOT NULL,                                           -- 날짜만 있는 칸을 읽은 시간대
    line_count    INT NOT NULL CHECK (line_count >= 0),
    skipped       INT NOT NULL DEFAULT 0 CHECK (skipped >= 0),             -- 읽지 않은 줄(애플 꼬리 줄 등)
    range_start   TIMESTAMPTZ,                                             -- 보고서가 다루는 때 [range_start, range_end)
    range_end     TIMESTAMPTZ,
    superseded_by BIGINT REFERENCES iap_recon_reports (id) ON DELETE SET NULL,
    uploaded_by   TEXT NOT NULL,
    uploaded_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX iap_recon_reports_period_idx ON iap_recon_reports (kind, period, id);

-- 파싱한 줄. 칸은 보고서 종류마다 쓰는 것이 다르다(recon_parse.go). 금액은 원장과 같은 1/1000 단위 정수
CREATE TABLE iap_recon_lines (
    id                    BIGSERIAL PRIMARY KEY,
    report_id             BIGINT NOT NULL REFERENCES iap_recon_reports (id) ON DELETE CASCADE,
    line_no               INT NOT NULL,       -- 파일의 줄 번호(머리 줄이 1)
    order_id              TEXT,               -- 구글 주문 번호(Description, Order Number)
    txn_type              TEXT,               -- 구글 Transaction Type, Financial Status. 애플 Sale or Return(S, R)
    refund_type           TEXT,               -- 구글 Refund Type(Full, Partial)
    occurred_at           TIMESTAMPTZ,        -- 구글 거래 시각
    start_date            DATE,               -- 애플 Start Date
    end_date              DATE,               -- 애플 End Date
    product_id            TEXT,               -- 구글 SKU ID, 애플 Vendor Identifier
    country               TEXT,
    currency              TEXT,               -- 구매자 통화(Buyer Currency, Currency of Sale, Customer Currency)
    amount_milli          BIGINT,             -- 구글: 구매자 통화 금액, 애플: Customer Price(한 개 값)
    quantity              INT,                -- 애플 Quantity
    tax_milli             BIGINT,             -- 구글 Estimated sales의 Taxes Collected
    merchant_currency     TEXT,               -- 구글 Merchant Currency, 애플 Partner Share Currency
    merchant_amount_milli BIGINT,             -- 구글 Amount (Merchant Currency), 애플 Extended Partner Share
    UNIQUE (report_id, line_no)
);

-- 대사 결과. (종류, 달)마다 맞춘 키 하나에 한 줄
--   구글: 키는 주문 번호(구독은 원장의 transaction_id, 한 번 사는 상품은 order_id와 같다). 원장에 주문 번호가 없으면 '#원장 줄 번호'
--   애플: 키는 '상품|나라|통화'(보고서에 거래 번호가 없어 묶음의 수량과 금액으로 맞춘다)
CREATE TABLE iap_recon_items (
    id                  BIGSERIAL PRIMARY KEY,
    kind                TEXT NOT NULL,
    period              DATE NOT NULL,
    match_key           TEXT NOT NULL,
    status              TEXT NOT NULL CHECK (status IN ('matched', 'mismatch', 'only_store', 'only_ledger', 'pending')),
    reasons             TEXT[] NOT NULL DEFAULT '{}',  -- mismatch일 때 무엇이 다른가(amount, currency, refund, product, quantity, partial_refund)
    report_id           BIGINT REFERENCES iap_recon_reports (id) ON DELETE CASCADE,  -- 보고서 쪽 줄이 나온 보고서(원장에만 있으면 NULL)
    product_id          TEXT,
    country             TEXT,
    currency            TEXT,
    store_quantity      INT,
    store_amount_milli  BIGINT,
    store_refunded      BOOLEAN,
    store_fee_milli     BIGINT,   -- 보고서의 수수료(구글 Google fee 줄, 애플 Customer Price 합 − Extended Partner Share 합)
    store_net_milli     BIGINT,   -- 보고서의 정산액(구글 Merchant Currency 합, 애플 Extended Partner Share 합)
    store_net_currency  TEXT,
    ledger_quantity     INT,
    ledger_amount_milli BIGINT,
    ledger_refunded     BOOLEAN,
    purchase_id         BIGINT,   -- 원장 줄 번호(구글만). FK를 걸지 않는다(탈퇴 보관으로 옮겨지고 5년 뒤 지워진다)
    route               TEXT,     -- 수수료 차액 계산용. 응답에 내보내지 않는다
    transaction_id      TEXT,
    fingerprint         TEXT NOT NULL,
    checked_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at         TIMESTAMPTZ,
    resolved_by         TEXT,
    resolution          TEXT,
    UNIQUE (kind, period, match_key),
    CHECK ((resolved_at IS NULL) = (resolution IS NULL))
);
CREATE INDEX iap_recon_items_status_idx ON iap_recon_items (kind, period, status, id);
