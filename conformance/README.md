# 규격 사례 (Go판과 Java판 공통)

HTTP 요청, 기대 응답, 기대 DB 결과를 적은 사례 한 벌(`cases.json`)을 Go 예제 서버(`example/`)와 Java 예제 서버(`java/example/`)에 똑같이 돌린다. 이슈 #50, #23.

## 돌리기

저장소 맨 위에서. 필요한 것: go, java 21, psql, python3, 버려도 되는 PostgreSQL.

```sh
(cd java && ./gradlew :example:bootJar)
CROSS_DB_URL='postgres://test:test@localhost:5432' conformance/run.sh        # 둘 다
CROSS_DB_URL='postgres://test:test@localhost:5432' conformance/run.sh java   # 한쪽만(go | java)
```

- `CROSS_DB_URL`은 서버 주소까지만(DB 이름 없이). 서버마다 새 DB를 만들고 끝나면 지운다
- 두 서버 모두 가짜 스토어(`EXAMPLE_FAKE=1`)로 켠다. 구매는 `POST /dev/fake-purchase`로 넣는다
- 실행기(`run.py`)는 표준 라이브러리만 쓴다. DB 확인은 `psql`

## 사례 형식

```json
{"scenarios": [{"name": "…", "steps": [{
  "name": "한 줄 설명",
  "request": {"method": "POST", "path": "/iap/purchases", "user": 101, "body": {"…": "…"}},
  "capture": {"tok": "accountToken"},
  "expect": {"status": 200, "json": {"status": "granted"}},
  "db": [{"sql": "SELECT count(*) FROM iap_purchases WHERE user_id = 101", "expect": [["1"]]}],
  "knownDifferences": [{"server": "java", "reason": "왜 다른가"}]
}]}]}
```

- 시나리오 안의 단계는 차례로 돈다. 시나리오끼리는 사용자 번호를 다르게 둔다(같은 DB를 이어 쓴다)
- `user`가 있으면 `X-User` 헤더를 단다
- `capture`: 응답 JSON의 칸을 `{{이름}}`으로 뒤 단계의 요청, 기대값, SQL에 쓴다
- `expect.json`: 응답이 이 값을 품어야 한다(객체는 적은 칸만 비교). 목록은 길이와 순서까지 같아야 한다. `status`만 적으면 본문은 보지 않는다
- `db`: SQL 결과를 `psql -At`로 받아 줄과 칸(`|`로 나눔) 단위의 글자로 비교한다. 줄 순서가 정해지지 않는 쿼리는 쓰지 않는다
- 오류 응답은 `error.code`로 비교한다. `message`는 앱이 정하는 문구라 비교하지 않는다

## 알려진 차이

한쪽 서버가 사례와 다르게 답하면 서버 코드를 고치지 않고 그 단계에 `knownDifferences`를 적는다(`server`는 `go` 또는 `java`, `reason`은 왜 다른지).

- 그 서버에서 이 단계가 어긋나면 "알려진 차이"로 세고 CI는 통과한다. 목록으로 출력된다
- 그 서버에서 이 단계가 통과하면 "낡은 표시"로 CI가 실패한다. 차이가 없어졌으니 표시를 지운다
- 새 거절 조건을 한쪽에만 넣으면 사례가 어긋나 CI가 실패한다. 의도한 차이면 표시를 적고, 아니면 다른 쪽도 맞춘다

## 지금 범위(첫 판)

구매 제출(구독, 한 번 사는 상품), 중복 제출, 다른 사용자 거절, 권한 조회, 구매 내역, 제출 거절(모르는 상품, 스토어에 없는 거래, 형식 오류, 로그인 없음).

아직 없는 것(이슈 #50의 나머지): 알림 수신, 환불, 정기 대조, 결제 의도(`/iap/intent`), 고지(알림함), 가족 공유, 한쪽에만 있는 기능 목록.
