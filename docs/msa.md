# MSA와 Kafka에서 쓰기

[English](msa.en.md)

- 기준: 2026-12-18, `v0.12.0`
- 이 문서가 답하는 것
  - iapkit을 어떤 구성으로 붙이나(모놀리식, MSA)
  - 서버 여러 대, 다른 언어 서비스에서 이미 되는 것과 아직 안 되는 것
  - 권한이 바뀐 것을 다른 서비스(Kafka 포함)에 어떻게 알리나
- 만드는 순서는 [`roadmap.md`](roadmap.md), 붙이는 법은 [`server.md`](server.md), 단독 서버는 [`standalone.md`](standalone.md)에 있다

## 1. 지금 쓸 수 있는 구성

| | A. 앱 서버 안(기본) | B. Go 결제 서비스 안 | C. 단독 서버 |
|---|---|---|---|
| 어울리는 곳 | 모놀리식 | MSA에서 Go로 결제 서비스를 따로 만들 때 | MSA·모놀리식에서 앱 서버가 Go·Java가 아닐 때 |
| 붙이는 법 | 앱 서버에 라이브러리 | 결제 서비스 코드에 라이브러리 | `standalone/` 이미지를 그대로 띄움 |
| DB | 앱 DB 공유 | 결제 서비스 전용 DB | 단독 서버 전용 DB |
| 사용자 테이블 | 앱의 `users` | 결제 서비스가 번호만 담은 테이블을 둠(`WithUsers`로 이름 지정) | 단독 서버의 `users`(번호만) |
| 다른 서비스가 권한을 읽는 법 | 같은 프로세스 함수 호출(`Kit.Entitlements`) | 결제 서비스가 직접 만든 API | `GET /v1/users/{id}/entitlements` |
| 앱 쓰기와 같은 트랜잭션 | 된다 | 결제 서비스 안에서만 된다 | 안 된다(차감은 멱등 키) |
| 사용자 번호 UUID | 된다 | 된다 | 된다(`IAPKIT_USER_ID_TYPE=UUID`) |
| 운영자 경로 | 앱의 운영자 확인 | 결제 서비스의 운영자 확인 | `X-Iapkit-Admin-Secret` |

- B는 A와 같은 코드다. "앱 서버"가 결제 서비스로 바뀌었을 뿐이다
  - 다른 서비스에 줄 API(권한 조회 등)를 결제 서비스가 직접 만들어야 한다
  - C의 `standalone/server.go`가 그 API를 만든 예시다
- C는 B를 미리 만들어 둔 것이다. 대신 C에서 정한 제약(BIGINT, 대상·상한 없음)을 그대로 받는다. 서비스 인증은 서비스마다 키를 주고 끊김 없이 바꾼다([`standalone.md`](standalone.md#서비스-키-바꾸기))

## 2. MSA에서 이미 되는 것

- **서버 여러 대**
  - 정기 대조는 `pg_try_advisory_lock`으로 한 대만 돈다. 다른 대는 그 회차를 건너뛴다
  - 마이그레이션도 잠금(`iapkit.migrate`)을 잡고 돈다. 여러 대가 동시에 켜져도 한 번만 적용된다
  - 지급은 사용자 줄 잠금(`FOR NO KEY UPDATE`)과 구독 단위 잠금으로 겹치지 않는다([`spec.md` 7장](spec.md#7-동시성-규칙))
- **스토어 알림**
  - 애플은 서명, 구글은 OIDC 토큰으로 보낸 쪽을 확인한다. 공유 비밀 없이 받아도 된다
  - 알림을 놓쳐도 정기 대조가 스토어 목록으로 메운다(Go판)
- **멱등**
  - 같은 거래를 다시 내면 `already`로 답한다(거래 키 UNIQUE)
  - 단독 서버의 차감은 `key`로 한 번만 뺀다. 같은 `key`에 금액이 다르면 `422`로 거절한다
- **앱 쪽 결제 누락 막기**([`client-spec.md`](client-spec.md) 3·7·8장)
  - 결제창을 띄우기 전에 기기에 기록을 남긴다(`iap-buying:v1`)
  - 서버가 확인한 뒤에만 스토어 거래를 끝낸다
  - 끝나지 않은 거래는 앱을 다시 켤 때 다시 낸다
- **운영자 지급과 스토어 구독이 겹칠 때**
  - 둘 다 권한 계산에 들어간다. 지급이 구독을 덮거나 구독이 지급을 지우지 않는다([`spec.md` 3.1](spec.md#31-get-iapme)의 `entitlements`)
- **지표**
  - `Kit.Metrics` 인터페이스(Go), Micrometer(Java). 특정 지표 라이브러리에 묶이지 않는다
- **언어가 다른 서비스**
  - 단독 서버는 HTTP만 부르면 되므로 Node, Python, Kotlin 서비스도 쓸 수 있다

## 3. MSA에서 아직 안 되는 것

| 빈칸 | 영향 | 지금 할 수 있는 우회 |
|---|---|---|
| 사용자 삭제 경로 없음(C) | 사용자 서비스에서 지운 계정의 결제 기록과 계정 연결 값이 남는다 | B로 만들고 결제 서비스가 삭제 이벤트를 받아 자기 `users` 줄을 지운다(CASCADE) |
| 차감 취소 없음(C) | 차감 뒤 앱의 쓰기가 실패하면 되돌릴 수 없다(사가의 보상 단계가 없음) | 앱 쓰기가 실패할 수 있는 흐름은 A·B로 만든다 |
| 여러 앱을 한 서버에 못 둠 | 앱(번들 ID)마다 서버와 DB를 하나씩 띄워야 한다 | 앱마다 C를 따로 띄운다 |
| DB가 PostgreSQL만 | MySQL 등 다른 DB를 쓰는 조직은 결제 DB만 따로 PostgreSQL을 둬야 한다 | 결제 서비스 전용 PostgreSQL |
| C를 실제 스토어로 켜 본 적 없음 | 알림 주소 연결, TLS 앞단 구성이 검증되지 않았다 | 샌드박스로 먼저 확인한다 |
| 분산 추적(trace) 연동 없음 | 스팬(span)을 만들지 않는다. 요청 하나는 `X-Request-Id`로만 맞춘다(로그, 응답 헤더, 이벤트 `requestId`, [`spec.md` 2.6](spec.md#26-요청-id)). `traceparent`가 오면 trace-id를 요청 ID로 쓴다 | 앞단(게이트웨이, 앱 서버)에서 OpenTelemetry로 스팬을 만들고 같은 trace-id를 넘긴다 |


## 4. 권한 변경을 다른 서비스에 알리기

- 꺼내 가기(DB 015, Go `Kit.Events`, 단독 서버 `GET /v1/events`)와 웹훅(DB 016, `Kit.Webhooks`, 단독 서버 `IAPKIT_WEBHOOK_URL`, [`spec.md` 14.7](spec.md#147-웹훅)), Kafka(별도 모듈 `iapkit/kafka`, 4.3)가 있다([`roadmap.md`](roadmap.md) 2단계)
- 진실은 결제 DB의 `iap_events` 테이블 하나다. 지급·회수·환불·만료를 정하는 같은 트랜잭션에서 DB 트리거가 한 줄 적는다(outbox)
- 그 테이블을 꺼내는 출구는 셋이고, 쓰는 곳이 고른다

| 출구 | 어울리는 곳 | 받는 쪽이 할 일 |
|---|---|---|
| HTTP 꺼내 가기 `GET /v1/events?after=<cursor>` | 서비스가 몇 개 안 되고 브로커가 없을 때 | 마지막으로 처리한 `cursor`를 자기 DB에 적고 이어서 읽는다 |
| 웹훅(Standard Webhooks 서명) | 받는 쪽이 HTTP 서버이고 바로 알고 싶을 때 | 서명과 시각을 확인하고 2xx로 빨리 답한다. 처리는 뒤에서 한다 |
| Kafka(별도 모듈) | 이미 Kafka를 쓰는 조직 | 소비자 그룹으로 읽는다. 메시지 키는 사용자 ID |

### 4.1 이벤트 모양(초안)

```json
{"id": "8f0c…", "type": "entitlements.changed", "userId": "7", "reason": "refund", "at": "2026-12-18T09:00:00Z", "cursor": "812345.1042"}
```

- 권한 목록은 싣지 않는다. "이 사용자의 권한이 바뀌었다"만 알린다
- `reason`: `purchase`, `renew`, `refund`, `expire`, `grant`, `grant_revoke`, `transfer`(구매 복원으로 주인이 바뀜). 4·5단계에서 더해질 수 있다
- 칸과 종류, 커서 규칙은 [`spec.md` 14장](spec.md#14-권한-변경-이벤트015)에 있다

### 4.2 받는 쪽 규칙(출구와 상관없이 같다)

- 최소 한 번 전달이다. 같은 이벤트가 두 번 올 수 있다
  - 처리한 이벤트 `id`를 자기 DB에 적는다. 이벤트를 처리하는 쓰기와 같은 트랜잭션에서 적는다
- 순서에 기대지 않는다
  - 이벤트를 받으면 `GET /v1/users/{id}/entitlements`(C) 또는 `Kit.Entitlements`(A·B)로 지금 권한을 다시 읽는다. 이벤트 본문으로 상태를 정하지 않는다
- 권한을 캐시하는 서비스는 이벤트를 받으면 그 사용자의 캐시를 지운다
  - 이벤트가 끊겨도 캐시가 영원히 틀리지 않게 짧은 TTL을 함께 둔다
- 모르는 `reason`은 건너뛰지 말고 "다시 읽기"로 처리한다. 종류가 늘어나도 받는 쪽을 고칠 필요가 없다

### 4.3 Kafka로 낼 때

- 핵심 라이브러리는 Kafka를 모른다. `EventPublisher` 인터페이스(`Publish(ctx, []Event) error`)에 Kafka 구현을 끼운다
  - Go 앱(A·B): 별도 모듈 `github.com/dj258255/iapkit/kafka`(go.mod 따로, franz-go). Kafka를 안 쓰는 앱은 이 의존성을 받지 않는다

    ```go
    pub, err := kafka.New([]string{"kafka:9092"}, "iapkit.entitlements")
    kit.Publishers = []iapkit.Publisher{{Name: "kafka", Out: pub}}
    kit.StartWorker(ctx)
    ```

  - Java 앱(A·B): 별도 Gradle 모듈 `java/iapkit-kafka`(좌표 `io.github.dj258255:iapkit-kafka`, 아직 배포 전, `kafka-clients`). 핵심 starter에는 Kafka 의존성이 없다

    ```java
    @Bean IapKafkaPublisher kafkaOut() { return new IapKafkaPublisher(List.of("kafka:9092"), "iapkit.entitlements"); }
    @Bean IapPublisher kafka(IapKafkaPublisher out) { return new IapPublisher("kafka", out); }
    ```

  - 단독 서버(C): 중계기 `iapkit-kafka-relay`를 옆에 띄운다(`docker build -f kafka/Dockerfile .`). 결제 DB에만 붙고 HTTP를 열지 않는다. 환경 변수 `DATABASE_URL`, `IAPKIT_KAFKA_BROKERS`, `IAPKIT_KAFKA_TOPIC`, `IAPKIT_KAFKA_NAME`(기본 `kafka`)
- 메시지: 키는 사용자 번호(같은 사용자는 같은 파티션에 차례대로), 값은 14.1의 이벤트 JSON, 헤더 `event-id`, `event-type`, 있으면 `request-id`. 생산자는 멱등(Go는 franz-go 기본, Java는 `enable.idempotence=true`), `acks=all`. 토픽은 미리 만든다
- 보내기 작업은 서버 여러 대 중 이름마다 한 대만 돈다(`pg_try_advisory_lock`). `iap_events`를 커서 순서대로 100건씩 읽어 내고, 모두 받아들여지면 커서를 DB(`iap_webhook_state`, 웹훅과 같은 테이블)에 적는다
  - 커서 이름은 웹훅 이름과 겹치면 안 된다
  - 처음 켠 출구는 그때 보이는 끝에서 시작한다. 소비자는 처음 붙을 때 권한을 한 번 모두 읽는다
- 낸 뒤 커서를 적기 전에 죽으면 같은 묶음을 다시 낸다. 그래서 최소 한 번이다. 소비자는 `event-id`로 거른다
- 브로커가 안 되면 포기하지 않고 1초~5분 간격으로 다시 낸다. 8번 연속 실패할 때마다 경보
- 시험(`kafka/kafka_test.go`, CI `kafka` 작업, 진짜 브로커): 7명에게 300건을 넣는 동안 중계기 둘을 10번 죽였다 살리고, 그중 일부는 낸 직후 커서를 적기 전에 죽였다. 토픽에 300건이 모두 있고(다시 나간 것 포함 410~440건), 같은 사용자 안의 차례가 커서 차례와 같았다
  - Java판의 같은 사례: `IapKafkaRelayTest`(같은 CI 작업)
- Debezium 같은 변경 추출 도구를 이미 쓰면 `iap_events`를 바로 읽어도 된다. 이때는 보내기 작업을 끈다

## 5. 계정 삭제를 결제 쪽에 알리기

규칙은 [`spec.md` 15장](spec.md#15-계정-삭제). 여기는 서비스 사이에서 할 일만 적는다.

- A·B: 사용자 서비스의 삭제 이벤트를 결제 서비스가 받아 자기 `users` 줄을 지운다. iapkit 테이블은 외래 키 규칙을 따른다(거래 원장은 `SET NULL`로 남는다)
- C: 사용자 서비스가 `DELETE /v1/users/{id}`를 부른다
  - 응답은 언제나 `204`다. 처음이든 다시 보낸 것이든 같다
  - 지운 번호는 다시 만들어지지 않는다(`410 iap_user_deleted`)
  - 결제 기록은 [`spec.md` 5.9](spec.md#59-보관-기간과-분리-보관)대로 분리 보관한다. 계정 연결 값, 예약, 운영자 지급만 지운다
- 사용자 서비스는 `204`를 받을 때까지 다시 보낸다. 실패한 건을 목록으로 둔다(outbox를 쓰면 이 목록이 그대로 outbox다)
- 결제 쪽이 지운 사실은 이벤트 `reason: "delete"`로 나간다. 권한을 캐시한 서비스는 이것을 받고 캐시를 지운다
- 계정 삭제는 스토어 구독을 해지하지 않는다. 앱이 삭제 화면에서 알린다

## 6. 예제와 시험(`examples/msa`)

위 4·5장을 실제로 돌리는 compose 예제다. 서비스는 키트 라이브러리를 쓰지 않고 HTTP와 Kafka로만 붙는다(Go가 아닌 서비스도 같은 방식으로 붙는다).

| 서비스 | 하는 일 |
|---|---|
| `appserver` | 사용자 서비스. 앱 요청 `/iap/*`를 단독 서버로 넘기며 `X-Iapkit-User`·`X-Iapkit-Secret`을 덮어쓴다(앱이 보낸 값은 버림). 계정을 지우면 `DELETE /v1/users/{id}`를 `204`가 올 때까지 다시 보낸다. 요청 ID를 정해 넘긴다 |
| `orders-pull`, `orders-webhook`, `orders-kafka` | 주문 서비스 하나를 출구만 바꿔 셋 띄운다. 권한을 캐시하고, 이벤트를 받으면 그 사용자의 캐시를 지운다. 이벤트 `id`로 거른다. 꺼내 가기는 커서를 파일(볼륨)에, Kafka는 소비자 그룹 오프셋에 적는다. 웹훅은 서명을 확인한다 |
| `server`, `relay`, `db`, `kafka` | 단독 서버(가짜 스토어, 웹훅 켬), Kafka 중계기, PostgreSQL, Kafka(KRaft) |

시험(`examples/msa/e2e_test.go`, CI `msa` 작업, 새로 띄워 약 50초)

1. 가입하고 주문 서비스 셋이 빈 권한을 캐시한다
2. 앱 서버를 거쳐 구매한다(앱이 보낸 `X-Iapkit-User`는 무시된다)
3. 셋 모두 `purchase` 이벤트를 받고(요청 ID가 앱 서버에서 보낸 값 그대로) 캐시를 지워 `pro`를 다시 읽는다
4. 셋을 모두 죽인 채 운영자가 지급했다가 회수한다. 웹훅이 한 번 실패한 것을 확인한다
5. 다시 켜면 셋 모두 내려간 사이의 `grant`, `grant_revoke`를 받는다. 이미 받은 `purchase`는 다시 오지 않는다(처음부터가 아니라 이어서 읽음)
6. 사용자 서비스가 계정을 지운다. 앱의 `/iap/me`는 `410`, 셋 모두 `delete` 이벤트를 받고 캐시를 지운다

이 시험이 찾은 것: 운영자 회수가 트랜잭션 밖 한 문장이라 `grant_revoke` 이벤트에 요청 ID가 빠졌다(고침, `TestRequestIDOnGrantAndRevoke`)

```sh
cd examples/msa
export IAPKIT_SHARED_SECRET=$(openssl rand -hex 32) IAPKIT_ADMIN_SECRET=$(openssl rand -hex 32) WEBHOOK_SECRET=whsec_$(openssl rand -base64 32)
docker compose up --build -d
MSA_E2E=1 go test -count=1 -v .
docker compose down -v
```
