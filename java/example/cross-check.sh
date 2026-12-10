#!/usr/bin/env bash
# Go판과 Java판 예제 서버가 같은 DB를 함께 쓰는 확인. 두 서버를 번갈아 켜서 서로 만든 테이블과 쓴 줄을 읽는지, 동시에 켜서 같은 사용자에게 동시에 써도
# 잔액을 넘지 않는지(사용자 줄 잠금을 함께 쓰는지) 본다. 대조 잠금(advisory lock) 이름이 같은지는 SharedDbTest가 따로 본다.
# 먼저 `./gradlew :example:bootJar`(java/에서)로 예제 jar를 만든다. 필요한 것: go, java 21, psql, curl, jq. 버려도 되는 PostgreSQL(테이블을 만들 권한이 있는 계정).
# 쓰는 법(저장소 맨 위에서):  CROSS_DB_URL='postgres://test:test@localhost:5432' java/example/cross-check.sh
#   CROSS_DB_URL은 서버 주소까지만(DB 이름 없이). 이 스크립트가 새 DB를 만들고 끝나면 지운다.
set -euo pipefail

BASE="${CROSS_DB_URL:?CROSS_DB_URL 이 필요하다 (예: postgres://test:test@localhost:5432)}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
DB="iapkit_cross_$$"
GO_PORT=18081
JAVA_PORT=18082
WORK="$(mktemp -d)"
PIDS=()

# postgres://user:pw@host:port 에서 JDBC 주소와 계정을 만든다
HOSTPART="${BASE#*://}"
CRED="${HOSTPART%@*}"
[[ "$HOSTPART" == *@* ]] || CRED=""
ADDR="${HOSTPART##*@}"
DB_USER="${CRED%%:*}"
DB_PASSWORD=""
[[ "$CRED" == *:* ]] && DB_PASSWORD="${CRED#*:}"
export PGPASSWORD="$DB_PASSWORD"

fail() { echo "실패: $*" >&2; exit 1; }
cleanup() {
  [[ -f "$WORK/java.log" ]] && { echo "--- java.log(끝)"; tail -15 "$WORK/java.log"; }
  [[ -f "$WORK/go.log" ]] && { echo "--- go.log(끝)"; tail -5 "$WORK/go.log"; }
  for p in "${PIDS[@]:-}"; do [[ -n "$p" ]] && kill "$p" 2>/dev/null || true; done
  psql "$BASE/postgres" -qc "DROP DATABASE IF EXISTS $DB WITH (FORCE)" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT

wait_up() { # 포트, 이름
  for _ in $(seq 1 90); do curl -sf "localhost:$1/healthz" >/dev/null && return 0; sleep 1; done
  fail "$2 서버가 켜지지 않았다"
}
start_go() {
  DATABASE_URL="$BASE/$DB?sslmode=disable" EXAMPLE_FAKE=1 PORT=$GO_PORT "$WORK/go-example" >"$WORK/go.log" 2>&1 &
  GO_PID=$!; PIDS+=("$GO_PID"); wait_up $GO_PORT Go
}
start_java() {
  JDBC_DATABASE_URL="jdbc:postgresql://${ADDR}/$DB" DB_USER="$DB_USER" DB_PASSWORD="$DB_PASSWORD" EXAMPLE_FAKE=1 PORT=$JAVA_PORT \
    java -jar "$ROOT/java/example/build/libs/example.jar" >"$WORK/java.log" 2>&1 &
  JAVA_PID=$!; PIDS+=("$JAVA_PID"); wait_up $JAVA_PORT Java
}
stop() { kill "$1" 2>/dev/null || true; wait "$1" 2>/dev/null || true; }

J='Content-Type: application/json'
me()      { curl -sf "localhost:$1/iap/me" -H "X-User: $2"; }
fake()    { curl -sf "localhost:$1/dev/fake-purchase" -H "$J" -d "{\"id\":\"$2\",\"productId\":\"$3\",\"accountToken\":\"$4\",\"days\":${5:-0}}" >/dev/null; }
submit()  { curl -sf "localhost:$1/iap/purchases" -H "X-User: $2" -H "$J" -d "{\"route\":\"apple\",\"productId\":\"$3\",\"proof\":\"$4\"}" >/dev/null; }
spend()   { curl -s -o /dev/null -w '%{http_code}' "localhost:$1/spend" -H "X-User: $2" -H "$J" -d "{\"amount\":$3}"; }
spendbody() { curl -s "localhost:$1/spend" -H "X-User: $2" -H "$J" -d "{\"amount\":$3}"; }
check() { # 설명, 기대, 실제
  [[ "$2" == "$3" ]] || fail "$1: 기대 '$2', 실제 '$3'"
  echo "확인: $1 = $3"
}

(cd "$ROOT" && go build -o "$WORK/go-example" ./example)
psql "$BASE/postgres" -qc "CREATE DATABASE $DB" >/dev/null

echo "--- 1. Go가 먼저: 테이블을 만들고, 구독 1건과 코인 100개를 지급하고, 코인 60개를 쓴다"
start_go
T7="$(me $GO_PORT 7 | jq -r .accountToken)"
fake $GO_PORT sub-1 com.example.pro "$T7" 30;     submit $GO_PORT 7 com.example.pro sub-1
fake $GO_PORT coin-1 com.example.coins.100 "$T7"; submit $GO_PORT 7 com.example.coins.100 coin-1
check "Go: 쓰기 60" 200 "$(spend $GO_PORT 7 60)"
stop "$GO_PID"

echo "--- 2. Java가 같은 DB를 이어받는다(Go가 만든 테이블과 줄)"
start_java
check "Java: 권한" '["pro"]' "$(me $JAVA_PORT 7 | jq -c .entitlements)"
check "Java: 코인 수량" 100 "$(me $JAVA_PORT 7 | jq '.unitsByTarget[""]')"
check "Java: 계정 연결 값이 같다" "$T7" "$(me $JAVA_PORT 7 | jq -r .accountToken)"
check "Java: 쓰기 60(Go가 이미 60을 썼다 -> 모자람)" 409 "$(spend $JAVA_PORT 7 60)"
check "Java: 쓰기 40" 200 "$(spend $JAVA_PORT 7 40)"
fake $JAVA_PORT coin-2 com.example.coins.100 "$T7"; submit $JAVA_PORT 7 com.example.coins.100 coin-2
check "Java: 코인 지급 뒤 수량" 200 "$(me $JAVA_PORT 7 | jq '.unitsByTarget[""]')"
check "Java: 구매 내역 건수" 3 "$(curl -sf "localhost:$JAVA_PORT/iap/purchases" -H 'X-User: 7' | jq '.purchases | length')"
stop "$JAVA_PID"

echo "--- 3. Go가 Java가 쓴 줄을 읽는다"
start_go
check "Go: 코인 수량" 200 "$(me $GO_PORT 7 | jq '.unitsByTarget[""]')"
check "Go: 쓰기 100(100을 썼으니 잔액 100 -> 됨)" 200 "$(spend $GO_PORT 7 100)"
check "Go: 쓰기 1(잔액 0)" 409 "$(spend $GO_PORT 7 1)"
stop "$GO_PID"

echo "--- 4. 두 서버를 동시에 켜고 같은 사용자에게 동시에 쓴다(사용자 줄 잠금을 함께 쓰는지)"
start_go; start_java
T9="$(me $GO_PORT 9 | jq -r .accountToken)"
fake $GO_PORT coin-9 com.example.coins.100 "$T9"; submit $GO_PORT 9 com.example.coins.100 coin-9
OK=0; NO=0
for i in $(seq 1 24); do
  port=$GO_PORT; [[ $((i % 2)) -eq 0 ]] && port=$JAVA_PORT
  ( code="$(spend "$port" 9 10)"; echo "$code" >"$WORK/r$i" ) &
done
wait_pids=$(jobs -p | grep -v -e "^$GO_PID$" -e "^$JAVA_PID$" || true)
for p in $wait_pids; do wait "$p" 2>/dev/null || true; done
for i in $(seq 1 24); do
  case "$(cat "$WORK/r$i")" in 200) OK=$((OK+1));; 409) NO=$((NO+1));; *) fail "예상 밖의 응답 $(cat "$WORK/r$i")";; esac
done
check "동시 쓰기 24건 중 성공(100/10)" 10 "$OK"
check "동시 쓰기 24건 중 모자람" 14 "$NO"
check "쓴 양" 100 "$(psql "$BASE/$DB" -Atc 'SELECT spent FROM coin_spent WHERE user_id=9')"

echo "모두 통과"
