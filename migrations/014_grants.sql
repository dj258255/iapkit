-- 운영자 지급(2026-12-18): 운영자가 스토어 결제 없이 권한을 준다(운영진 · 시험 계정 · 보상).
-- 구독 테이블(iap_subscriptions)에 가짜 구독을 넣지 않고 따로 둔다:
--  * 구독 줄은 스토어가 기준이다. 정기 대조 · 알림 처리가 스토어에 다시 물어 맞추므로, 스토어에 없는 줄은 회수되거나 경보가 된다
--  * 돈이 오가지 않아 거래(iap_purchases) · 장부(iap_journal) · 매출 지표에 들어가면 안 된다
-- 권한 계산(iapEntitlements, GET /iap/me)만 이 테이블을 함께 본다.
--  * expires_at이 비어 있으면 기한이 없다(운영진 계정). 지났거나 revoked_at이 있으면 권한이 없다
--  * 같은 사람 · 같은 권한에 새로 주면 앞의 것은 revoked_at을 채워 닫는다(키트가 유저 줄을 잠그고 한다). 줄은 지우지 않아 이력이 남는다
--  * 거래 기록이 아니라서 계정을 지우면 함께 지운다(ON DELETE CASCADE)
--  * reason은 운영자가 적는 사유다(사용자에게 보이지 않는다). granted_by · revoked_by는 Kit.AdminName이 준 운영자 이름이다
CREATE TABLE iap_grants (
    id          BIGSERIAL PRIMARY KEY,
    user_id     BIGINT NOT NULL REFERENCES {{users}} ON DELETE CASCADE,
    entitlement TEXT NOT NULL,
    expires_at  TIMESTAMPTZ,
    reason      TEXT NOT NULL CHECK (length(reason) BETWEEN 1 AND 200),
    granted_by  TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ,
    revoked_by  TEXT,
    CHECK (expires_at IS NULL OR expires_at > created_at)
);
CREATE INDEX iap_grants_user_idx ON iap_grants (user_id, entitlement) WHERE revoked_at IS NULL;
