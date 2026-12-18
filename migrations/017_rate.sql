-- 구매 제출 속도 제한(2026-12-18, #100, spec.md 3장): 서버 여러 대가 한 사용자의 횟수를 함께 센다.
--  * 사용자마다 한 줄. 1분 창의 시작 시각과 그 창에서 받은 횟수. 시각은 DB의 now()라 서버 시계와 상관없다
--  * 세기는 한 문장(INSERT … ON CONFLICT DO UPDATE … RETURNING)이라 동시에 와도 줄 잠금으로 차례가 된다
--  * 잃어도 되는 값이다(최악은 한 창 동안 제한이 풀림). 그래서 UNLOGGED: WAL을 쓰지 않고, DB가 비정상 종료하면 비고, 복제본에는 없다
--  * 사용자 번호 종류(BIGINT·UUID)와 상관없게 글자로 둔다. 사용자 테이블과 외래 키를 걸지 않는다(삭제·정리와 엮지 않으려고)
--  * 하루 넘게 안 쓴 줄은 보존 정리가 지운다
CREATE UNLOGGED TABLE iap_rate (
    user_key     TEXT PRIMARY KEY,
    window_start TIMESTAMPTZ NOT NULL,
    hits         INT NOT NULL
);
