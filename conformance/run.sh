#!/usr/bin/env bash
# Go판과 Java판 예제 서버(가짜 스토어)에 같은 사례(conformance/cases.json)를 돌린다. 서버마다 새 DB를 만들고 끝나면 지운다.
# 먼저 `./gradlew :example:bootJar`(java/에서)로 Java 예제 jar를 만든다. 필요한 것: go, java 21, psql, python3. 버려도 되는 PostgreSQL.
# 쓰는 법(저장소 맨 위에서):  CROSS_DB_URL='postgres://test:test@localhost:5432' conformance/run.sh [go|java]   (서버를 안 적으면 둘 다)
#   CROSS_DB_URL은 서버 주소까지만(DB 이름 없이). cross-check.sh와 같다
set -euo pipefail

BASE="${CROSS_DB_URL:?CROSS_DB_URL 이 필요하다 (예: postgres://test:test@localhost:5432)}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WHICH="${1:-all}"
WORK="$(mktemp -d)"
PID=""
DB=""

HOSTPART="${BASE#*://}"
CRED="${HOSTPART%@*}"
[[ "$HOSTPART" == *@* ]] || CRED=""
ADDR="${HOSTPART##*@}"
DB_USER="${CRED%%:*}"
DB_PASSWORD=""
[[ "$CRED" == *:* ]] && DB_PASSWORD="${CRED#*:}"
export PGPASSWORD="$DB_PASSWORD"

stop_server() {
  [[ -n "$PID" ]] && { kill "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true; }
  PID=""
  [[ -n "$DB" ]] && psql "$BASE/postgres" -qc "DROP DATABASE IF EXISTS $DB WITH (FORCE)" >/dev/null 2>&1 || true
  DB=""
}
cleanup() { stop_server; rm -rf "$WORK"; }
trap cleanup EXIT

wait_up() { # 포트, 이름, 로그
  for _ in $(seq 1 90); do curl -sf "localhost:$1/healthz" >/dev/null && return 0; sleep 1; done
  echo "$2 서버가 켜지지 않았다" >&2; tail -20 "$3" >&2; exit 1
}

# 서버 하나에 사례를 돌린다. 결과 코드는 $WORK/<서버>.rc 가 아니라 이 함수의 반환값
conform() { # 이름, 포트
  local name="$1" port="$2"
  DB="iapkit_conf_${name}_$$"
  psql "$BASE/postgres" -qc "CREATE DATABASE $DB" >/dev/null
  if [[ "$name" == go ]]; then
    DATABASE_URL="$BASE/$DB?sslmode=disable" EXAMPLE_FAKE=1 PORT=$port "$WORK/go-example" >"$WORK/$name.log" 2>&1 &
  else
    JDBC_DATABASE_URL="jdbc:postgresql://${ADDR}/$DB" DB_USER="$DB_USER" DB_PASSWORD="$DB_PASSWORD" EXAMPLE_FAKE=1 PORT=$port \
      java -jar "$ROOT/java/example/build/libs/example.jar" >"$WORK/$name.log" 2>&1 &
  fi
  PID=$!
  wait_up "$port" "$name" "$WORK/$name.log"
  local rc=0
  python3 "$ROOT/conformance/run.py" --server "$name" --base "http://localhost:$port" --db "$BASE/$DB" || rc=$?
  stop_server
  return $rc
}

FAIL=0
if [[ "$WHICH" == all || "$WHICH" == go ]]; then
  (cd "$ROOT" && go build -o "$WORK/go-example" ./example)
  echo "=== Go판"; conform go 18091 || FAIL=1
fi
if [[ "$WHICH" == all || "$WHICH" == java ]]; then
  echo "=== Java판"; conform java 18092 || FAIL=1
fi
[[ $FAIL -eq 0 ]] && echo "규격 사례 통과" || { echo "규격 사례 실패" >&2; exit 1; }
