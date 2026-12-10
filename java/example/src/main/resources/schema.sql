-- 앱의 사용자 테이블. 이미 있는 앱은 이 줄이 필요 없다. 이름이 users(id)가 아니면 iapkit.users.table, iapkit.users.id를 설정한다
CREATE TABLE IF NOT EXISTS users (id BIGINT PRIMARY KEY);

-- 앱의 테이블: 쓴 코인. 산 코인의 사본은 두지 않는다(원장에서 읽는다)
CREATE TABLE IF NOT EXISTS coin_spent (user_id BIGINT PRIMARY KEY REFERENCES users(id), spent INT NOT NULL DEFAULT 0);
