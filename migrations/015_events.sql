-- 권한 변경 이벤트(2026-12-18, spec.md 14장, 이슈 #95): 다른 서비스가 권한을 캐시해도 환불·만료·회수를 알게 한다.
-- outbox다. 상태를 바꾸는 쓰기와 같은 트랜잭션에서 한 줄을 넣는다.
--  * 넣는 일은 트리거가 한다. 권한을 바꾸는 쓰기가 Go판에 9곳, Java판에 8곳 넘게 흩어져 있고(트랜잭션 밖에서 도는 곳도 있다),
--    함수마다 넣으면 한 곳만 빠져도 이벤트를 잃는다. 트리거는 어느 판이 어느 함수로 쓰든 같은 트랜잭션에서 돈다
--  * 이벤트에는 "이 사용자의 권한이 바뀌었다"만 싣는다. 받는 쪽은 권한 조회로 지금 상태를 다시 읽는다
--  * 한 트랜잭션에서 같은 사용자·같은 이유는 한 건만(유일 인덱스 iap_events_once + ON CONFLICT DO NOTHING)
--  * 주인이 없는 줄(user_id NULL, 계정 삭제의 SET NULL 포함)은 쓰지 않는다
--  * 한 트랜잭션 안에서 바뀌었다가 되돌아간 경우(넣은 뒤 상한 넘김으로 표시)에도 쓸 수 있다. 받는 쪽은 다시 읽으므로 결과는 같다
-- 꺼내 가는 순서는 (tx_id, seq)다. seq는 받은 순서라 커밋 순서와 다르다(spec.md 14.3).
-- PostgreSQL 11에서도 돌게 txid_current()(BIGINT)를 쓰고 gen_random_uuid()(13부터)를 쓰지 않는다.
CREATE SEQUENCE iap_events_seq;
CREATE TABLE iap_events (
    seq        BIGINT PRIMARY KEY DEFAULT nextval('iap_events_seq'),
    tx_id      BIGINT NOT NULL DEFAULT txid_current(),
    event_id   UUID   NOT NULL UNIQUE,
    user_id    TEXT   NOT NULL,   -- 외래 키 없음(사용자 테이블 이름과 타입이 앱마다 다르다). BIGINT·UUID 모두 글자로
    reason     TEXT   NOT NULL,   -- purchase, renew, refund, expire, grant, grant_revoke, transfer, delete. CHECK 없음(종류를 테이블 변경 없이 더하려고)
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER SEQUENCE iap_events_seq OWNED BY iap_events.seq;
CREATE INDEX iap_events_order_idx ON iap_events (tx_id, seq);
CREATE UNIQUE INDEX iap_events_once ON iap_events (tx_id, user_id, reason);

-- 정기 작업의 기준선. 'expire': 만료 이벤트를 어디까지 찾았는지(at). 'purged': 보존 기간 정리로 어디까지 지웠는지(tx_id, seq)
CREATE TABLE iap_event_marks (
    name   TEXT PRIMARY KEY CHECK (name IN ('expire', 'purged')),
    at     TIMESTAMPTZ,
    tx_id  BIGINT,
    seq    BIGINT
);
INSERT INTO iap_event_marks (name, at) VALUES ('expire', now());
INSERT INTO iap_event_marks (name, tx_id, seq) VALUES ('purged', 0, 0);

-- iap_event는 이벤트 한 줄을 넣는다. 주인이 없으면 아무것도 하지 않는다.
-- event_id는 UUID v4 모양이다. 고른 번호(seq)가 입력에 들어가므로 두 줄이 같은 값을 받지 않는다
CREATE FUNCTION iap_event(p_user TEXT, p_reason TEXT) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    s BIGINT;
    h TEXT;
BEGIN
    IF p_user IS NULL THEN
        RETURN;
    END IF;
    s := nextval('iap_events_seq');
    h := md5(s::text || '/' || txid_current()::text || '/' || random()::text || '/' || clock_timestamp()::text);
    h := overlay(h placing '4' from 13 for 1);
    h := overlay(h placing substr('89ab', 1 + get_byte(decode(substr(h, 17, 2), 'hex'), 0) % 4, 1) from 17 for 1);
    INSERT INTO iap_events (seq, event_id, user_id, reason) VALUES (s, h::uuid, p_user, p_reason)
        ON CONFLICT (tx_id, user_id, reason) DO NOTHING;
END $$;

-- 구독 줄: 새 주인·상태·만료가 바뀔 때
CREATE FUNCTION iap_subscriptions_event() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    old_end TIMESTAMPTZ;
    new_end TIMESTAMPTZ;
BEGIN
    IF NEW.user_id IS NULL THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.state = 'paid' THEN
            PERFORM iap_event(NEW.user_id::text, 'purchase');
        END IF;
        RETURN NULL;
    END IF;
    IF OLD.user_id IS DISTINCT FROM NEW.user_id THEN
        IF OLD.user_id IS NOT NULL THEN
            PERFORM iap_event(OLD.user_id::text, 'transfer');
            PERFORM iap_event(NEW.user_id::text, 'transfer');
        ELSIF NEW.state = 'paid' THEN
            PERFORM iap_event(NEW.user_id::text, 'purchase');   -- 주인 없던 줄을 복원으로 가져감
        END IF;
        RETURN NULL;
    END IF;
    old_end := greatest(OLD.expires_at, OLD.grace_until);
    new_end := greatest(NEW.expires_at, NEW.grace_until);
    IF NEW.state = 'revoked' AND OLD.state <> 'revoked' THEN
        PERFORM iap_event(NEW.user_id::text, 'refund');
    ELSIF OLD.state = 'paid' AND NEW.state <> 'paid' THEN
        PERFORM iap_event(NEW.user_id::text, 'expire');
    ELSIF OLD.state = 'revoked' AND NEW.state = 'paid' THEN
        PERFORM iap_event(NEW.user_id::text, 'purchase');       -- 환불 되돌림
    ELSIF OLD.state = 'inactive' AND NEW.state = 'paid' THEN
        PERFORM iap_event(NEW.user_id::text, 'renew');          -- 결제 재시도 성공, 늦은 갱신
    ELSIF NEW.state = 'paid' AND new_end > old_end THEN
        PERFORM iap_event(NEW.user_id::text, 'renew');
    ELSIF NEW.state = 'paid' AND new_end < old_end THEN
        PERFORM iap_event(NEW.user_id::text, 'expire');         -- 만료 시각이 당겨짐
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER iap_subscriptions_event AFTER INSERT OR UPDATE OF user_id, state, expires_at, grace_until ON iap_subscriptions
    FOR EACH ROW EXECUTE PROCEDURE iap_subscriptions_event();

-- 한 번 사는 상품의 거래 줄: 수량이 세어지기 시작하거나(대상이 정해짐, 환불 되돌림) 빠질 때(환불, 상한 넘김).
-- 구독 거래 줄은 쓰지 않는다(구독 권한은 구독 줄이 정한다)
CREATE FUNCTION iap_purchases_event() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    was BOOLEAN := false;
    now_counts BOOLEAN;
BEGIN
    IF NEW.kind <> 'product' OR NEW.user_id IS NULL THEN
        RETURN NULL;
    END IF;
    now_counts := NEW.state = 'paid' AND NEW.target IS NOT NULL AND NOT NEW.over_cap;
    IF TG_OP = 'UPDATE' AND OLD.user_id IS NOT DISTINCT FROM NEW.user_id THEN
        was := OLD.state = 'paid' AND OLD.target IS NOT NULL AND NOT OLD.over_cap;
    END IF;
    IF now_counts AND NOT was THEN
        PERFORM iap_event(NEW.user_id::text, 'purchase');
    ELSIF was AND NOT now_counts THEN
        PERFORM iap_event(NEW.user_id::text, 'refund');
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER iap_purchases_event AFTER INSERT OR UPDATE OF user_id, state, target, over_cap ON iap_purchases
    FOR EACH ROW EXECUTE PROCEDURE iap_purchases_event();

-- 운영자 지급: 줌, 닫음(회수, 같은 권한을 다시 줄 때 앞의 것을 닫음)
CREATE FUNCTION iap_grants_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.revoked_at IS NULL AND (NEW.expires_at IS NULL OR NEW.expires_at > now()) THEN
            PERFORM iap_event(NEW.user_id::text, 'grant');
        END IF;
    ELSIF OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL AND (OLD.expires_at IS NULL OR OLD.expires_at > now()) THEN
        PERFORM iap_event(NEW.user_id::text, 'grant_revoke');
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER iap_grants_event AFTER INSERT OR UPDATE OF revoked_at ON iap_grants
    FOR EACH ROW EXECUTE PROCEDURE iap_grants_event();

-- 시각이 지나서 생기는 만료(spec.md 14.4). 줄은 바뀌지 않으므로 트리거가 잡지 못한다.
-- 정기 대조가 1분마다 부른다: 지난 기준선과 지금 사이에 끝난(유예 끝 포함) 결제된 구독과 기한이 지난 지급을 찾아 쓰고 기준선을 옮긴다.
-- 줄마다 표시하지 않는다(구독 테이블과 보관 테이블에 칸을 더하지 않으려고). 돌려주는 값은 쓴 사용자 수다
CREATE FUNCTION iap_events_expire() RETURNS INT LANGUAGE plpgsql AS $$
DECLARE
    since TIMESTAMPTZ;
    upto  TIMESTAMPTZ := now();
    n     INT := 0;
    u     TEXT;
BEGIN
    SELECT at INTO since FROM iap_event_marks WHERE name = 'expire' FOR UPDATE;
    IF since IS NULL OR since >= upto THEN
        UPDATE iap_event_marks SET at = upto WHERE name = 'expire';
        RETURN 0;
    END IF;
    FOR u IN
        SELECT s.user_id::text FROM iap_subscriptions s
        WHERE s.user_id IS NOT NULL AND s.state = 'paid'
          AND greatest(s.expires_at, s.grace_until) > since AND greatest(s.expires_at, s.grace_until) <= upto
        UNION
        SELECT g.user_id::text FROM iap_grants g
        WHERE g.revoked_at IS NULL AND g.expires_at > since AND g.expires_at <= upto
    LOOP
        PERFORM iap_event(u, 'expire');
        n := n + 1;
    END LOOP;
    UPDATE iap_event_marks SET at = upto WHERE name = 'expire';
    RETURN n;
END $$;
CREATE INDEX iap_subscriptions_end_idx ON iap_subscriptions ((greatest(expires_at, grace_until))) WHERE state = 'paid' AND user_id IS NOT NULL;
CREATE INDEX iap_grants_expires_idx ON iap_grants (expires_at) WHERE revoked_at IS NULL AND expires_at IS NOT NULL;

-- 보존 기간 정리(spec.md 14.5). (tx_id, seq) 순서로 앞에서부터, 끝난 트랜잭션의 줄만 지운다. 처음 만난 "아직 보존할 줄"에서 멈춘다.
-- 그래서 지운 범위는 늘 앞쪽 한 덩어리이고, 'purged'에 그 끝을 적는다. 그보다 앞의 커서로 읽으면 410이다
CREATE FUNCTION iap_events_purge(p_keep INTERVAL, p_limit INT) RETURNS INT LANGUAGE plpgsql AS $$
DECLARE
    r RECORD;
    n INT := 0;
    last_tx BIGINT;
    last_seq BIGINT;
    horizon BIGINT := txid_snapshot_xmin(txid_current_snapshot());
BEGIN
    IF p_keep < interval '1 day' THEN
        RAISE EXCEPTION 'iap_events_purge: 보존 기간은 1일 이상이어야 한다(%)', p_keep;
    END IF;
    PERFORM 1 FROM iap_event_marks WHERE name = 'purged' FOR UPDATE;
    FOR r IN SELECT tx_id, seq, created_at FROM iap_events WHERE tx_id < horizon ORDER BY tx_id, seq LIMIT p_limit LOOP
        EXIT WHEN r.created_at >= now() - p_keep;
        last_tx := r.tx_id;
        last_seq := r.seq;
        n := n + 1;
    END LOOP;
    IF n > 0 THEN
        DELETE FROM iap_events WHERE (tx_id, seq) <= (last_tx, last_seq);
        UPDATE iap_event_marks SET tx_id = last_tx, seq = last_seq WHERE name = 'purged';
    END IF;
    RETURN n;
END $$;
