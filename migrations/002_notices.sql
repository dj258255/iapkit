-- 결제 고지(앱 안 알림함, ADR-0003 L8·L11). 유저에게 알린 것을 한 줄씩 남긴다. 알림함이 고지의 기준이고 푸시·이메일은 보조다.
-- 규칙
--  * 문구를 저장하지 않는다. 어떤 문구(template, 버전)에 어떤 값(params)을 넣었는지만 남긴다. 문구는 docs/legal/notice-templates.md에 있다.
--  * params에는 화면이 문구를 채울 값만 둔다. 금액은 두지 않는다(스토어가 정한다, ADR-0002 D22).
--  * (user_id, dedupe_key)가 유일해서 같은 일을 두 번 알리지 않는다. 같은 스토어 알림을 다시 처리해도 한 줄이다.
--  * 상태를 바꾸는 같은 트랜잭션(또는 같은 SQL 문)에서 쓴다. 상태만 바뀌고 고지가 빠지는 일이 없게.
--  * 계정을 지워도 줄은 남기고 user_id만 비운다(알렸다는 증빙, ADR-0003 L11). 구매 테이블과 같다.
--    유일 키에서 NULL은 서로 다른 값으로 치므로 주인 없는 줄끼리 부딪히지 않는다. 주인 없는 줄에는 새 고지를 쓰지 않는다.
--    보관 기간(처리방침 초안 5년)이 지난 줄을 지우는 작업은 아직 없다.
CREATE TABLE iap_notices (
    id               BIGSERIAL PRIMARY KEY,
    user_id          {{user_id_type}} REFERENCES {{users}} ON DELETE SET NULL,
    kind             TEXT   NOT NULL,   -- purchase_done, payment_failed, expired, cancel_scheduled, subscription_refunded, product_refunded, product_over_cap
    template         TEXT   NOT NULL,   -- 고지 문구 번호: T3, T7, T8, T9, T10, T15
    template_version INT    NOT NULL DEFAULT 1,
    params           JSONB  NOT NULL DEFAULT '{}',
    env              TEXT   NOT NULL DEFAULT 'production' CHECK (env IN ('production', 'sandbox')),  -- 샌드박스 거래의 고지는 스위치가 꺼지면 보이지 않는다(D15)
    dedupe_key       TEXT   NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    read_at          TIMESTAMPTZ,
    UNIQUE (user_id, dedupe_key)
);
CREATE INDEX iap_notices_user_idx ON iap_notices (user_id, created_at DESC);
