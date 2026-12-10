# 예제 서버

iapkit을 붙인 가장 작은 서버. 스토어 키 없이 가짜 스토어로 구매 제출부터 권한 조회까지 따라가 볼 수 있다.

## 필요한 것

- Go (맨 위 `go.mod`의 판)
- PostgreSQL 14 이상, 버려도 되는 DB 하나

## 켜기

```sh
createdb iapkit_example
DATABASE_URL='postgres://localhost:5432/iapkit_example?sslmode=disable' EXAMPLE_FAKE=1 go run ./example
```

- 처음 켤 때 `users` 테이블과 결제 테이블을 만든다(`Migrate`). 다시 켜면 건너뛴다
- `EXAMPLE_FAKE=1`을 빼면 환경 변수의 진짜 스토어 설정을 읽는다([`docs/server.md`](../docs/server.md)의 환경 변수 표). 설정이 없으면 결제 경로가 꺼진 채 켜진다(`/healthz`의 `iap`가 `false`)

## 따라가 보기

로그인은 `X-User` 헤더의 숫자를 그대로 믿는다(보여 주기용).

```sh
# 1. 권한 조회. 처음에는 entitlements가 비어 있다. accountToken을 적어 둔다
curl -s localhost:8080/iap/me -H 'X-User: 7'

# 2. 가짜 스토어에 구독 거래를 넣는다(진짜 스토어에서는 결제 창이 하는 일)
curl -s localhost:8080/dev/fake-purchase -d '{"id":"sub-1","productId":"com.example.pro","accountToken":"<1의 값>","days":30}'

# 3. 앱이 구매 증거를 서버에 낸다
curl -s localhost:8080/iap/purchases -H 'X-User: 7' -d '{"route":"apple","productId":"com.example.pro","proof":"sub-1"}'

# 4. 다시 조회하면 entitlements에 "pro"가 있다
curl -s localhost:8080/iap/me -H 'X-User: 7'

# 5. 한 번 사는 상품(코인 100개). days를 빼면 구독이 아니다
curl -s localhost:8080/dev/fake-purchase -d '{"id":"coin-1","productId":"com.example.coins.100","accountToken":"<1의 값>"}'
curl -s localhost:8080/iap/purchases -H 'X-User: 7' -d '{"route":"apple","productId":"com.example.coins.100","proof":"coin-1"}'
```

```sh
# 6. 코인 쓰기. 100개 중 60개는 되고({"left":40}), 한 번 더 하면 409
curl -s localhost:8080/spend -H 'X-User: 7' -d '{"amount":60}'
```

```sh
# 7. 운영 지표. 제출 요청 수, 실패 수(사유별), 걸린 시간, 알림, 처리 대기 수
curl -s localhost:8080/metrics
```

`/metrics`는 `Kit.Metrics`를 글로 보여 주는 본보기(`example/metrics.go`)다. 인증이 없으니 실제 앱에서는 내부망에만 연다. 이름과 뜻은 [`docs/spec.md` 13장](../docs/spec.md#13-운영-지표). 처리 대기 수는 정기 대조가 한 바퀴 돈 뒤(켠 지 1분 안팎)부터 보인다.

같은 증거를 두 번 내도 한 번만 준다. 스토어에 없는 `proof`는 거절된다.

## 자기 앱에 옮길 때 바꿀 것

| 예제 | 자기 앱 |
|---|---|
| `demoAuth`(`X-User` 헤더) | 세션·토큰을 확인하는 자기 인증 |
| `users (id BIGINT)` 새로 만들기 | 이미 있는 사용자 테이블. 이름이 다르면 `Migrate`와 `New`에 `iapkit.WithUsers` |
| `catalog` | 스토어에 등록한 상품 ID와 권한 이름 |
| `iapkit.Rules{}` | 한 번 사는 상품이 붙는 대상과 상한이 있으면 `TargetRequired`, `ValidTarget`, `Cap` |
| `/dev/fake-purchase`, `fakeStores` | 지운다. 스토어는 환경 변수로 켠다 |

## 코인 쓰기가 보여 주는 것

- 앱 테이블(`coin_spent`)에는 쓴 양만 있다. 산 양은 결제 원장에서 읽는다(`kit.Units`)
- 한 트랜잭션에서 사용자 줄을 잠그고(`kit.LockUser`) 읽고 쓴다. 동시에 여러 요청이 와도 잔액을 넘지 않는다
- 설명: [`docs/server.md`](../docs/server.md)의 "앱의 트랜잭션과 함께 쓰기"

## 제한

- 예제는 `BIGINT`다. UUID 사용자 테이블은 [`docs/server.md`](../docs/server.md)의 `Users{IDType: "UUID"}`와 `AuthID`
- 시험은 `app_test.go`. `TEST_DATABASE_URL`이 있어야 돈다
