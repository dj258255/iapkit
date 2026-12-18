-- 이벤트에 요청 ID(2026-12-18, spec.md 2.6·14.1, #102): 권한을 바꾼 요청을 다른 서비스의 로그에서 같은 값으로 찾는다.
--  * 넣는 쪽이 트랜잭션에 심은 값(set_config('iapkit.request_id', …, true))을 트리거가 읽는다. 쓰기 코드는 바꾸지 않는다
--  * 심지 않았으면 NULL이다(정기 작업, Java판, 키트 밖에서 연 트랜잭션). 같은 세션에서 앞서 심었다가 트랜잭션이 끝나면 빈 글자가 남으므로 NULLIF로 NULL로 만든다
--  * 넣는 쪽이 모양을 검사하지만 DB에서도 128자로 자른다
ALTER TABLE iap_events ADD COLUMN request_id TEXT;

CREATE OR REPLACE FUNCTION iap_event(p_user TEXT, p_reason TEXT) RETURNS void LANGUAGE plpgsql AS $$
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
    INSERT INTO iap_events (seq, event_id, user_id, reason, request_id)
        VALUES (s, h::uuid, p_user, p_reason, left(NULLIF(current_setting('iapkit.request_id', true), ''), 128))
        ON CONFLICT (tx_id, user_id, reason) DO NOTHING;
END $$;
