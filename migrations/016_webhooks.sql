-- 웹훅 전송(2026-12-18, spec.md 14.7): 권한 변경 이벤트(015)를 받는 곳(엔드포인트)에 HTTP로 밀어 준다.
--  * 받는 곳마다 꺼내 가기 커서 하나를 둔다. 이벤트마다 전달 상태를 두지 않는다
--    이벤트는 "이 사용자의 권한이 바뀌었으니 다시 읽어라"만 담으므로, 한 건이 막혀 뒤가 기다려도 결과가 같다
--  * 한 건을 정해진 간격으로 다시 보내다가(약 27시간) 끝까지 안 되면 iap_webhook_failed에 본문째 옮기고 커서를 넘긴다
--    이벤트 줄은 30일 뒤 지워지므로, 운영자가 손으로 다시 보낼 수 있게 보낸 본문을 그대로 둔다(사용자 번호 칸은 따로 두지 않는다)
--  * 보내는 것은 Go판만 한다. Java판은 테이블만 생긴다
CREATE TABLE iap_webhook_state (
    name          TEXT PRIMARY KEY CHECK (name ~ '^[a-z0-9][a-z0-9_-]{0,62}$'),
    cursor        TEXT NOT NULL,           -- 마지막으로 보냈거나 포기한 이벤트의 커서(spec.md 14.3). 빈 값은 처음부터
    attempts      INT NOT NULL DEFAULT 0,  -- 지금 이벤트를 몇 번 실패했나
    next_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    failing_since TIMESTAMPTZ,             -- 지금 이벤트가 처음 실패한 때. 성공하면 NULL
    last_status   INT,                     -- 마지막 시도의 HTTP 응답 코드(연결 실패면 NULL)
    last_error    TEXT,
    delivered     BIGINT NOT NULL DEFAULT 0,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE iap_webhook_failed (
    id          BIGSERIAL PRIMARY KEY,
    name        TEXT NOT NULL,
    event_id    UUID NOT NULL,
    payload     TEXT NOT NULL,             -- 보낸 본문 그대로(다시 보낼 때 같은 바이트에 새로 서명한다)
    attempts    INT NOT NULL,
    last_status INT,
    last_error  TEXT,
    failed_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    resent_at   TIMESTAMPTZ,
    UNIQUE (name, event_id)
);
CREATE INDEX iap_webhook_failed_open_idx ON iap_webhook_failed (failed_at) WHERE resent_at IS NULL;
