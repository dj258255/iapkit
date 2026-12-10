# 예제 서버 (Java판)

iapkit Spring Boot 스타터를 붙인 가장 작은 서버. Go판 `example/`과 같은 일을 한다. 스토어 키 없이 가짜 스토어로 구매 제출부터 권한 조회까지 따라가 볼 수 있다.

## 필요한 것

- Java 21
- PostgreSQL 14 이상, 버려도 되는 DB 하나

## 켜기

```sh
createdb iapkit_example
cd java
JDBC_DATABASE_URL='jdbc:postgresql://localhost:5432/iapkit_example' DB_USER="$USER" EXAMPLE_FAKE=1 ./gradlew :example:bootRun
```

- 처음 켤 때 앱의 테이블(`users`, `coin_spent`: `schema.sql`)과 결제 테이블을 만든다. 다시 켜면 건너뛴다
- 설정은 환경 변수: `JDBC_DATABASE_URL`, `DB_USER`, `DB_PASSWORD`, `PORT`(기본 8080)
- `EXAMPLE_FAKE=1`을 빼면 `iapkit.apple.*`, `iapkit.google.*` 설정으로 진짜 스토어를 켠다([`../README.md`](../README.md)의 설정 표). 설정이 없으면 결제 경로는 있지만 켜진 스토어가 없다(`/healthz`의 `iap`가 `false`)

## 따라가 보기

로그인은 `X-User` 헤더의 숫자를 그대로 믿는다(보여 주기용).

```sh
# 1. 권한 조회. 처음에는 entitlements가 비어 있다. accountToken을 적어 둔다
curl -s localhost:8080/iap/me -H 'X-User: 7'

# 2. 가짜 스토어에 구독 거래를 넣는다(진짜 스토어에서는 결제 창이 하는 일)
curl -s localhost:8080/dev/fake-purchase -H 'Content-Type: application/json' -d '{"id":"sub-1","productId":"com.example.pro","accountToken":"<1의 값>","days":30}'

# 3. 앱이 구매 증거를 서버에 낸다
curl -s localhost:8080/iap/purchases -H 'X-User: 7' -H 'Content-Type: application/json' -d '{"route":"apple","productId":"com.example.pro","proof":"sub-1"}'

# 4. 다시 조회하면 entitlements에 "pro"가 있다
curl -s localhost:8080/iap/me -H 'X-User: 7'

# 5. 한 번 사는 상품(코인 100개). days를 빼면 구독이 아니다
curl -s localhost:8080/dev/fake-purchase -H 'Content-Type: application/json' -d '{"id":"coin-1","productId":"com.example.coins.100","accountToken":"<1의 값>"}'
curl -s localhost:8080/iap/purchases -H 'X-User: 7' -H 'Content-Type: application/json' -d '{"route":"apple","productId":"com.example.coins.100","proof":"coin-1"}'

# 6. 코인 쓰기. 100개 중 60개는 되고({"left":40}), 한 번 더 하면 409
curl -s localhost:8080/spend -H 'X-User: 7' -H 'Content-Type: application/json' -d '{"amount":60}'

# 7. 구매 내역
curl -s localhost:8080/iap/purchases -H 'X-User: 7'
```

같은 증거를 두 번 내도 한 번만 준다. 스토어에 없는 `proof`는 거절된다. 예제의 `/spend`, `/dev/fake-purchase`는 `Content-Type: application/json`이 없으면 415다(키트 경로는 헤더 없이도 읽는다).

## 읽는 순서

1. `ExampleApp.java`: 조립. 앱이 주는 빈은 `IapUserResolver`(필수)와 `IapCatalog`(파는 것)뿐이다. 마이그레이션, 상품 등록, 경로, 정기 대조는 키트가 한다
2. `CoinWallet.java`: 코인 쓰기. 결제 원장과 앱 테이블을 한 트랜잭션에서 다룬다
3. `DevFakePurchase.java`: 가짜 스토어에 거래 넣기(보여 주기용)
4. `src/test/java/example/ExampleAppTest.java`: 구매 제출부터 권한 조회까지, 동시 쓰기, 다시 켜기

## 자기 앱에 옮길 때 바꿀 것

| 예제 | 자기 앱 |
|---|---|
| `userResolver`(`X-User` 헤더) | 세션·토큰을 확인하는 자기 인증 |
| `schema.sql`의 `users (id BIGINT)` | 이미 있는 사용자 테이블. 이름이 다르면 `iapkit.users.table`, `iapkit.users.id` |
| `catalog` | 스토어에 등록한 상품 ID와 권한 이름 |
| `IapRules`(기본: 대상 없음) | 한 번 사는 상품이 붙는 대상과 상한이 있으면 `IapRules.builder()` 빈 |
| `DevFakePurchase`, `fakeAppleStore` | 지운다. 스토어는 `iapkit.apple.*`, `iapkit.google.*` 설정으로 켠다 |
| `project(":")` 의존 | 배포된 좌표 `io.github.dj258255:iapkit-spring-boot-starter:버전` |

## 코인 쓰기가 보여 주는 것

- 앱 테이블(`coin_spent`)에는 쓴 양만 있다. 산 양은 결제 원장에서 읽는다(`IapLedger.units`)
- 한 트랜잭션에서 사용자 줄을 잠그고(`IapLedger.lockUser`) 읽고 쓴다. 동시에 여러 요청이 와도 잔액을 넘지 않는다
- 설명: [`../README.md`](../README.md)의 "지급 후 앱 쪽 처리"

## 시험

```sh
cd java
TEST_DATABASE_URL='postgres://user@127.0.0.1:5432/db?sslmode=disable' ./gradlew :example:test
```

`TEST_DATABASE_URL`이 없으면 건너뛴다(통과한 것이 아니다). 시험마다 스키마를 따로 만든다.

## Go판과 같은 DB를 함께 쓰는 확인

`cross-check.sh`가 Go 예제와 Java 예제를 같은 DB에 번갈아, 또 동시에 붙인다(`users`, `coin_spent`, 결제 테이블을 두 서버가 함께 쓴다).

```sh
cd java && ./gradlew :example:bootJar && cd ..
CROSS_DB_URL='postgres://user:pw@localhost:5432' java/example/cross-check.sh   # go, java 21, psql, curl, jq 필요
```

- Go가 만든 테이블·구독·코인을 Java가 읽고 이어서 쓴다(계정 연결 값, 권한, 수량, 쓴 양), 그 반대도 같다
- 두 서버를 동시에 켜고 같은 사용자에게 24건을 동시에 써도 100개를 넘게 쓰지 않는다(사용자 줄 잠금을 함께 쓴다)
- 정기 대조 잠금 이름이 같은지는 `SharedDbTest`가 SQL로 본다. 하지 않은 것: 두 서버가 같은 알림·구독을 동시에 처리하는 경쟁, 환불·갱신 흐름의 교차

## 확인 안 된 것

- 진짜 스토어(`EXAMPLE_FAKE` 없이)로는 켜 보지 않았다
- 예제는 사용자 번호가 `BIGINT`인 앱만 보여 준다(스타터는 UUID도 된다: `java/README.md`의 "사용자 번호가 UUID인 앱")
