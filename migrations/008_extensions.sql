-- 구독 기간 무료 연장 기록(2026-12-11): 서비스 장애 보상처럼 운영자가 구독 기간을 늘려 준 일을 남긴다(extend.go)
-- 스토어에 연장을 요청하는 일은 되돌릴 수 없고, 구글은 같은 요청을 두 번 보내면 두 번 늘어난다.
-- 그래서 보상 1건(request_id)과 구독 1건마다 한 줄을 먼저 쓰고 스토어를 부른다. 같은 보상을 다시 실행해도 끝난 구독은 건너뛴다.
--  * expires_before: 요청하기 전의 만료일. 스토어 응답을 못 받고 끊겼을 때, 다시 물어본 만료일이 이만큼 늘어 있으면 이미 된 것으로 본다
--  * 계정 번호는 없다(구독 줄에서 찾는다). 5년 뒤 지운다(retention.go)
CREATE TABLE iap_extensions (
    id             BIGSERIAL PRIMARY KEY,
    request_id     TEXT NOT NULL,
    route          TEXT NOT NULL,
    original_id    TEXT NOT NULL,
    days           INT  NOT NULL CHECK (days BETWEEN 1 AND 90),
    expires_before TIMESTAMPTZ NOT NULL,
    expires_after  TIMESTAMPTZ,
    attempts       INT  NOT NULL DEFAULT 0,
    error          TEXT,
    done_at        TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (request_id, route, original_id)
);
