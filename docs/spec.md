# 서버 규격 (언어와 무관)

[English](spec.en.md)

서버 구현(Go, Java, 그 밖의 언어)이 지켜야 할 HTTP 경로, 테이블, 동시성, 지급 판정 규칙. 앱 쪽 패키지(Flutter, React Native)는 이 규격만 보고 서버와 맞물린다.

- 기준: `main`의 `22315f3`(2026-12-10). 열린 PR #38(사용자 테이블 설정을 Kit 단위로), #39(Java판 고침), #40(사용자 번호 UUID 지원)이 머지되면 2장, 5장, 11장이 달라질 수 있다. 이 문서는 그 PR들을 반영하지 않았다
- 원본: Go판. 이 문서의 `*.go`는 따로 적지 않으면 `kit/` 아래 파일이다. `docs/server.md`, `purchase.go`, `notify.go`, `store.go`, `kit.go`, `rules.go`, `migrate.go`, `iap/`, `migrations/*.sql`
- 이 문서는 위 파일을 직접 읽고 적었다. 각 절 끝의 "근거"에 파일을 적었다. 실행해서 확인한 것이 아니라 코드를 읽은 결과다
- Java판(`java/`)과 다른 곳은 [11. 구현 간 차이](#11-구현-간-차이)에 모았다
- 앱 쪽 규칙은 [`client-spec.md`](client-spec.md)

## 목차

1. 용어
2. 공통 규약
3. HTTP 경로
4. 오류 코드
5. 테이블
6. 마이그레이션과 적용 기록
7. 동시성 규칙
8. 지급 판정 규칙
9. 알림 처리와 정기 대조
10. 고지(알림함) 기록
11. 구현 간 차이
12. 확인하지 못한 것
13. 운영 지표
14. 권한 변경 이벤트(015)
15. 계정 삭제
16. 스토어 밖 결제(초안, 구현 전)

## 1. 용어

| 용어 | 뜻 |
|---|---|
| route | 결제 경로. 문자열 `apple`, `google`. DB에 그대로 들어간다 |
| 구독(subscription) | 권한(entitlement) 이름을 주는 상품. 갱신돼도 같은 줄기를 `original_id`로 묶는다 |
| 한 번 사는 상품(product) | 수량(units)을 주는 상품 |
| 대상(target) | 한 번 사는 상품이 붙는 자리. 문자열이고 뜻은 앱이 정한다. 대상이 없는 앱은 빈 문자열 |
| 상한(cap) | 대상 하나에서 돈 내고 살 수 있는 수량의 최대. 0이면 상한 없음 |
| 결제 의도, 예약(reservation) | `iap_reservations` 한 줄. 두 가지 일을 한다: 결제 중 예약(`expires_at`까지 수량을 잡음), 결제 의도(`keep_until`까지 "이 유저가 이 대상에 이 수량을 사려 했다"를 기억) |
| 계정 연결 값(account token) | 유저마다 서버가 발급한 UUID. 스토어에 넘기는 값(애플 `appAccountToken`, 구글 `obfuscatedAccountId`)이고, 돌려받은 값으로 누구의 구매인지 본다 |
| 증거(proof) | 앱이 서버에 내는 구매 증거. 애플은 스토어가 서명한 거래(JWS), 구글은 구매 토큰 |
| 확인(confirm) | 스토어에 "지급을 마쳤다"고 알림. 구글은 acknowledge(구독, 소비하지 않는 상품) 또는 consume(소비하는 상품). 애플은 서버가 할 일이 없고 앱이 거래를 끝낸다 |
| 거래 키(transaction key) | 원장의 `transaction_id`에 넣는 값. [8.5](#85-거래-키) 참고 |

## 2. 공통 규약

### 2.1 요청과 응답

- 본문은 JSON, 응답도 JSON(`Content-Type: application/json`). 알림 수신과 `204`는 본문이 없다
- 요청 본문은 1 MiB(1<<20)까지. 넘거나 JSON이 아니면 `400 bad_request`
- 오류 응답: `{"error":{"code":"…","message":"…"}}`. 일부 오류는 맨 위에 칸이 더 붙는다(`iap_target_busy`의 `retryAfter`)
- `message`는 앱이 정한 문구(`Rules.Messages`)이고 없으면 기본 문구다. 앱은 `code`로 분기한다. `message`로 분기하지 않는다
- 시각은 UTC RFC 3339, 초 단위(`2026-12-10T01:02:03Z`)
- 금액 칸은 통화 1단위 = 1000인 정수(`price_milli`). 가격은 서버가 정하지 않는다(스토어가 정한다)

### 2.2 인증

- 앱 경로(`/iap/*`)는 앱의 로그인으로 유저 번호(BIGINT)를 얻는다. 인증 실패 응답은 앱의 인증이 쓴다(키트가 쓰지 않는다). 인증 함수가 없으면 `401 unauthorized`
- 운영자 경로(`/admin/iap/*`)는 운영자 확인 함수가 `false`이거나 없으면 `404 not_found`(없는 경로처럼)
- 스토어 알림 경로는 유저 인증이 없다. 애플은 서명, 구글은 OIDC 토큰으로 확인한다([3.7](#37-스토어-알림-수신))

### 2.3 경로가 생기는 조건

- 켜진 스토어(route)가 하나도 없으면 아래 경로가 하나도 없다
- `POST /iap/notifications/apple`: 애플 스토어가 켜져 있을 때만
- `POST /iap/notifications/google`: 구글 스토어가 켜져 있고 구글 알림 인증 설정(audience, 서비스 계정 이메일)이 있을 때만

### 2.4 제출 횟수 제한

- 유저당 1분에 30회. `POST /iap/purchases`와 `POST /iap/intent`가 같은 횟수를 쓴다
- DB(`iap_rate`, 017)에서 센다. 서버가 여러 대여도, Go판과 Java판이 섞여 있어도 한 사용자의 횟수는 하나다(#100). 초과하면 `429 iap_too_many`
  - 창은 고정 1분이다. 첫 요청 때 시작하고, 1분이 지난 뒤 오는 요청이 새 창을 연다. 시각은 DB의 `now()`
  - 세기는 한 문장이다: `INSERT … ON CONFLICT (user_key) DO UPDATE SET …(창이 지났으면 1, 아니면 +1) RETURNING hits`. 키는 사용자 번호 글자(BIGINT는 10진수, UUID는 소문자)
  - 막힌 요청도 센다. 그 창 안에서 계속 보내면 계속 막힌다
  - 셀 때 DB 오류면 그 요청은 실패한다(제한을 풀고 받지 않는다)
  - 테이블은 `UNLOGGED`다. DB가 비정상 종료하면 횟수가 비고 복제본에는 없다. 잃어도 한 창 동안 제한이 풀릴 뿐이다
  - 하루 넘게 안 쓴 줄은 보존 정리가 지운다
- 순서: 요청 형식 검사(`400`)를 먼저 하고 그 뒤에 횟수를 센다. 형식이 틀린 요청은 횟수를 쓰지 않는다

### 2.5 DB 오류의 응답

| DB 오류 | 응답 |
|---|---|
| SQLSTATE `22xxx`, `23xxx`(데이터 형식, 제약 위반) | `400 bad_request` |
| 줄 없음(유저 줄 잠금 대상이 없는 유저 등) | `404 not_found` |
| `55P03`(잠금 대기 시간 초과), `57014`(문장 시간 초과), `40P01`(교착) | `503 iap_busy` |
| 그 밖 | `500 internal_error` |

근거: `kit.go`(`Rules.fail`), `store.go`(`iapDBBusy`), `purchase.go`(`iapAllow`)

### 2.6 요청 ID

서비스를 넘나드는 요청 하나를 로그와 이벤트에서 같은 값으로 찾는다(#102). 분산 추적의 최소형이다.

- 헤더: `X-Request-Id`. 키트의 모든 경로(Go판)와 단독 서버의 모든 경로가 받는다
- 고르는 순서
  1. `X-Request-Id`가 모양에 맞으면 그 값. 모양: `[A-Za-z0-9._:/+=@-]` 1~128자(앞뒤 공백은 뗀다). 공백·줄바꿈·따옴표를 받지 않아 로그 줄을 꾸며 넣지 못한다
  2. 없거나 틀리면 W3C `traceparent`의 trace-id(32자리 16진수, 모두 0이면 무효)
  3. 둘 다 없으면 새로 만든다(UUID v4)
- 응답: 같은 값을 `X-Request-Id` 헤더로 돌려준다. 오류 응답(인증 실패 포함)도 같다
- 로그: 키트가 남기는 오류 로그 끝에 `req=<ID>`
- 이벤트: 키트가 여는 결제 트랜잭션에 `set_config('iapkit.request_id', <ID>, true)`로 심는다. 이 트랜잭션에서 트리거가 넣는 이벤트의 `request_id`(018)에 실린다(14.1 `requestId`)
  - 정기 작업(만료, 정기 대조)이 바꾼 것, 키트 밖에서 연 트랜잭션은 비어 있다. 앱이 연 트랜잭션에서 키트 함수를 부르면 `iapkit.TagTx(ctx, tx)`로 심는다
  - 트랜잭션 범위 설정이라 끝나면 사라진다. 같은 연결의 다음 트랜잭션에 남지 않는다(빈 글자는 `NULL`로 넣는다)
- 넘길 때: 앱 서버·다른 서비스는 받은 ID를 다음 호출의 `X-Request-Id`로 그대로 넘긴다
- Java판: 서블릿 필터 `IapRequestIdFilter`가 `/iap/**`, `/admin/iap/**`에 같은 규칙으로 정하고, 키트의 `inTx`가 트랜잭션에 심는다. 앱의 트랜잭션에서는 `IapRequestId.tag(jdbcTemplate)`(`TagTx`)를 쓴다. 바깥 필터가 정한 값은 `IapRequestId.with(id)`로 넘긴다. 요청 처리 중의 오류 로그(`iap request busy`, `iap request failed`) 끝에는 Go판처럼 `req=<ID>`가 붙는다

근거: `requestid.go`, `store.go`(`iapBegin`), `migrations/018_event_request_id.sql`, `requestid_test.go`

## 3. HTTP 경로

표기: 요청 칸의 `?`는 생략 가능. 응답에 없는 칸은 키 자체를 넣지 않는다(`null`이 아니라 생략). 예외는 각 절에 적었다.

| 메서드 경로 | 인증 | 필수 |
|---|---|---|
| `GET /iap/me` | 유저 | 필수 |
| `POST /iap/intent` | 유저 | 필수 |
| `POST /iap/intent/release` | 유저 | 필수 |
| `POST /iap/purchases` | 유저 | 필수 |
| `GET /iap/purchases` | 유저 | 앱이 구매 내역 화면을 쓰면 |
| `GET /iap/notices` | 유저 | 앱이 알림함을 쓰면 |
| `POST /iap/notices/read` | 유저 | 앱이 알림함을 쓰면 |
| `POST /iap/notifications/apple` | 스토어 | 애플을 켜면 |
| `POST /iap/notifications/google` | 스토어 | 구글을 켜면 |
| `GET /admin/iap/stats` 외 운영자 경로 | 운영자 | 선택 |

### 3.1 `GET /iap/me`

지금 상태와 스토어에 넘길 계정 연결 값을 준다. 앱은 결제를 시작하기 전에 부른다.

- 요청: 본문 없음
- 처리: 트랜잭션에서 유저 줄 잠금 → 계정 연결 값 조회(없으면 생성) → 커밋. 그 뒤 상태를 읽는다
- 응답 `200`

```json
{
  "entitlements": ["pro"],
  "unitsByTarget": {"2026": 2},
  "capPerTarget": 3,
  "subscription": {"route":"apple","productId":"…","planId":"","state":"paid","active":true,
                   "expiresAt":"…","autoRenew":true,"graceUntil":"…","period":"month"},
  "accountToken": "uuid",
  "unreadNotices": 0,
  "products": [{"route":"apple","productId":"…","kind":"subscription","entitlement":"pro"},
               {"route":"apple","productId":"…","kind":"product","units":1}],
  "routes": ["apple","google"],
  "sales": true,
  "seller": {"name":"…"},
  "grants": [{"entitlement":"pro","expiresAt":"…","grantedAt":"…"}]
}
```

| 칸 | 규칙 |
|---|---|
| `entitlements` | 지금 유효한 구독과 운영자 지급이 주는 권한 이름. 이름순, 중복 없음, 없으면 `[]`. 유효: 구독 `state='paid'`이고 (`expires_at > now()` 또는 `grace_until > now()`), 지급(`iap_grants`) `revoked_at IS NULL`이고 (`expires_at IS NULL` 또는 `expires_at > now()`). 시계는 DB 서버 시계. 샌드박스 거래는 서버가 샌드박스를 허용할 때만 센다 |
| `unitsByTarget` | 대상마다 `kind='product'`, `state='paid'`, `over_cap=false`, `target IS NOT NULL`인 거래의 `units` 합. 상한이 0보다 크면 합을 상한으로 자른다. 산 것이 없는 대상은 키가 없다. 대상 없는 상품은 키가 `""`. 일부만 환불된 거래(`state='revoked'`, `refund_milli_percent` 있음)는 `units × (100000 − 비율) ÷ 100000`을 내려서 더한다(3칸의 40% 환불 = 1칸, 1칸짜리는 0) |
| `capPerTarget` | 상한. 0이면 상한 없음 |
| `subscription` | 구독이 없으면 `null`. 있으면 하나만: 유효한 것(`active`)이 먼저, 그다음 `expires_at`이 늦은 것. 칸: `route`, `productId`, `planId`, `state`, `active`, `expiresAt`, `autoRenew`, 유예 중이면 `graceUntil`, 요금제 주기를 알면 `period`(`month`/`year`), 권한 없이 결제 재시도 중(애플 billing retry, 구글 계정 보류)이면 `billingRetry: true`, 자동 갱신이 켜져 있고 다음 결제일부터 다른 상품으로 바뀌면(애플 요금제 변경 예약) `nextProductId`. `active` = `state='paid'`이고 (`expires_at > now()` 또는 `grace_until > now()`) |
| `accountToken` | 유저의 계정 연결 값. 여러 개면 가장 먼저 만든 것(`created_at`, `token` 순) |
| `unreadNotices` | 안 읽은 고지 수. 샌드박스 거래의 고지는 서버가 샌드박스를 허용할 때만 센다 |
| `products` | 켜진 route의 상품 중 `active=true`인 것. 구독은 `entitlement`, 한 번 사는 상품은 `units`. 정렬: `route`, `kind`, `product_id` |
| `routes` | 켜진 route 이름, 이름순 |
| `sales` | 새 구매를 받는지. 판매를 막아 두면(`IAP_SALES_PAUSED`) false. 앱은 false면 결제를 시작하지 않는다 |
| `seller` | 사업자 정보가 설정돼 있을 때만. 칸: `name`, `owner`, `address`, `phone`, `email`, `bizNo`, `saleNo`, `host`(값이 있는 칸만) |
| `grants` | (v0.12.0, Java판도 같다) 지금 유효한 운영자 지급. 없으면 `[]`. 칸: `entitlement`, `expiresAt`(`null`이면 기한 없음), `grantedAt`. 정렬: `entitlement`, 최근 것. 사유와 준 사람은 싣지 않는다. 권한은 이미 `entitlements`에 들어 있다. 앱은 이것으로 "운영자가 준 것"을 보이고, 오프라인 사본의 유효 기간을 정한다 |

근거: `purchase.go`(`iapMe`, `iapStatus`), `store.go`(`iapEntitlements`, `iapCurrentSubscription`, `iapProductList`, `iapAccountToken`), `history.go`(`iapSeller`)

### 3.2 `POST /iap/intent`

한 번 사는 상품의 결제를 시작하기 직전에 부른다. 결제 의도를 남기고(상한이 있으면 수량을 잡고) 스토어에 넘길 계정 연결 값을 준다.

- 요청: `{"target"?: string, "units"?: int}`
  - `units`가 0이거나 없으면 1
  - `400`: `units < 1`, `units > cap`(cap이 0보다 클 때), `target` 검사 실패
  - `target` 검사: 빈 값은 통과. 빈 값이 아니면 앱이 대상을 쓰는 설정(`TargetRequired`)이어야 하고, 64바이트 이하이며, 앱의 `ValidTarget`이 참이어야 한다. `TargetRequired`인데 `target`이 비어 있어도 `400`
- 처리(한 트랜잭션): 유저 줄 잠금 → `paid` 계산(그 대상의 `over_cap=false`, `state='paid'` 거래의 `units` 합) → 상한 검사 → 의도 기록 → 계정 연결 값 → 커밋
  1. `cap > 0`이고 `paid >= cap`: `409 iap_cap_full`(문구 키 `iap_cap_full`)
  2. `cap > 0`이고 `paid + units > cap`: `409 iap_cap_full`(문구 키 `iap_cap_too_many`)
  3. `cap > 0` 또는 `target != ""`이면 의도를 기록한다. 아니면 기록하지 않는다(대상도 상한도 없는 앱)
     - 먼저 이 유저의 `keep_until <= now()`인 줄을 지운다
     - `cap > 0`이면 살아 있는 예약(`expires_at > now()`)의 수량 합 `held`를 구해 `paid + held + units > cap`이면 기록하지 않고 `409 iap_target_busy`. `retryAfter` = 가장 먼저 끝나는 예약까지 남은 시간(초, 올림, 최소 1). 헤더 `Retry-After`에도 같은 값
     - 아니면 `iap_reservations`에 한 줄: `expires_at = now() + Hold`, `keep_until = now() + Keep`. `cap <= 0`이면 `Hold`는 0으로 둔다(수량을 잡지 않고 의도만 남김)
- 응답 `200`: `{"token": 계정 연결 값, "target": 받은 대상, "units": 그 대상에서 이미 산 수량, "reservation"?: uuid, "expiresAt"?: 시각}`
  - 의도를 기록하지 않았으면 `reservation`, `expiresAt`이 없다
  - `Hold` 기본 5분(0이하면), `Keep` 기본 8일(0이하면), `Keep`이 `Hold`보다 짧으면 `Hold`
- 판매를 막아 뒀으면(`IAP_SALES_PAUSED`) 입력 확인 뒤, 요청 수 제한과 DB 작업 전에 `409 iap_sales_paused`. 예약을 만들지 않는다. `POST /iap/purchases`와 알림 처리는 이 스위치를 보지 않는다
- 오류: `400 bad_request`, `409 iap_cap_full`, `409 iap_target_busy`, `409 iap_sales_paused`, `429 iap_too_many`, `503 iap_busy`, `404 not_found`(유저 줄이 없음)

근거: `purchase.go`(`iapIntent`), `store.go`(`iapReserve`, `iapCheckHold`, `iapTargetPaid`), `rules.go`

### 3.3 `POST /iap/intent/release`

결제를 취소하거나 실패했을 때 의도를 지운다.

- 요청: `{"reservation": uuid}`
- 처리: 이 유저의 그 번호 줄을 지운다(`lower()`로 견줌). 없거나, 남의 것이거나, UUID 모양이 아니어도 같다
- 응답: 언제나 `204`(JSON이 아니면 `400`)
- 결제 대기(구글 현금 결제, 애플 보호자 승인)에는 부르지 않는다. 나중에 끝날 결제의 대상을 찾는 데 쓴다

근거: `purchase.go`(`iapRelease`), `store.go`(`iapReleaseReservation`)

### 3.4 `POST /iap/purchases`

앱이 낸 구매를 스토어에 다시 물어 확인하고 지급한다. 가장 중요한 경로다. 판정 규칙은 [8장](#8-지급-판정-규칙).

- 요청

```json
{"route":"apple|google", "productId":"…", "proof":"…", "restore":false,
 "target":"2026", "reservation":"uuid"}
```

  - `route`, `productId`, `proof`는 필수. `proof`는 16384바이트 이하. `route`가 켜진 스토어가 아니면 `400`
  - `restore`: 구매 복원이면 `true`. 다른 계정에 있던 구독을 이 계정으로 옮기는 것을 허용한다
  - `target`, `reservation`: 한 번 사는 상품에만 쓴다. `target` 검사는 3.2와 같고(빈 값 통과), 실패하면 `400`
- 처리 순서

| 단계 | 내용 | 실패 응답 |
|---|---|---|
| 0 | 본문 해석, 형식 검사 | `400 bad_request` |
| 1 | 제출 횟수 제한 | `429 iap_too_many` |
| 2 | `iap_products`에서 그 route의 `productId`를 찾는다(더 팔지 않는 `active=false`도 있으면 통과). 없으면 거절. 이 줄의 `kind`가 조회 종류를 정한다 | `422 iap_unknown_product` |
| 3 | 증거 확인(애플은 서명·인증서 사슬 확인 후 거래 ID를 꺼냄, 구글은 토큰 그대로). 이 단계의 값으로 지급하지 않는다 | 다른 앱의 거래: `422 iap_purchase_rejected`. 그 밖: `422 iap_bad_proof` |
| 4 | 스토어에 다시 묻는다(트랜잭션 밖). 구독이면 구독 1건의 지금 상태를 한 번 더 묻는다(`current`). 스토어 호출은 15초 제한 | 스토어가 "없음": `404 iap_purchase_not_found`. 그 밖의 실패(통신, 한도 429 포함): `503 iap_store_unavailable` |
| 5 | 판정([8.1](#81-판정-순서)). 이 요청에 지급해도 되는 거래인지 | 8.1의 표 |
| 6 | 스토어가 알려 준 상품이 물어본 상품과 `kind`가 다르면 거절. 구글 수량 구매 `quantity > 1`이면 거절 | `422 iap_purchase_rejected` |
| 7 | 짧은 트랜잭션: 잠금 → 주인 확인 → 원장 → 커밋([8.3](#83-구독-제출), [8.4](#84-한-번-사는-상품-제출)) | 8장 |
| 8 | 커밋 뒤 스토어 확인(confirm). 실패해도 지급은 유지 | 응답에 영향 없음 |
| 9 | 넘게 산 거래면 환불 요청(구글만) | 응답에 `autoRefund`로 반영 |

- 응답 `200`: [3.1](#31-get-iapme)의 `entitlements`, `unitsByTarget`, `capPerTarget`, `subscription`에 아래를 더한다

| 칸 | 규칙 |
|---|---|
| `status` | `granted`(새로 지급), `already`(전에 지급한 거래), `inactive`(구독이 만료·보류 상태라 권한 없음) |
| `target` | 한 번 사는 상품이고 대상이 정해졌을 때만 |
| `overCap` | 상한을 넘게 산 거래면 `true`(주지 않고 환불). 아니면 칸이 없다 |
| `autoRefund` | `overCap`일 때만. 서버가 스토어에 환불을 요청했으면 `true`(구글). `false`면 사용자가 스토어에 환불을 요청해야 한다(애플) |

- 응답 `202`: `{"status":"pending"}`. 결제가 아직 끝나지 않았다(구글 결제 대기 등). 지급하지 않았다
- 응답 `409`, `422`, `4xx`, `5xx`: [4장](#4-오류-코드)
- 같은 거래를 다시 내도 성공(`already`)으로 답한다. 오류를 주면 앱이 거래를 끝내지 못해 계속 다시 낸다

근거: `purchase.go`(`iapSubmit`, `iapStoreError`, `iapRefundOverCap`, `iapOwnerGoneReply`), `iap/check.go`

### 3.5 `GET /iap/purchases`

내 구매 내역. 원장 줄 그대로이고 환불된 줄도 보인다.

- 응답 `200`: `{"purchases":[{…}]}`. 최신순(`purchased_at DESC, id DESC`) 200건. 샌드박스 거래는 서버가 샌드박스를 허용할 때만
- 한 줄: `route`, `productId`, `kind`, `state`(`paid`/`revoked`), `purchasedAt`, 환불됐으면 `revokedAt`, 일부만 환불됐으면 `refundMilliPercent`(1000분의 1퍼센트, 40% = 40000)와 남은 수량 `unitsKept`(한 번 사는 상품만)
  - 한 번 사는 상품(`kind='product'`이고 상품의 `units > 0`)이면 `units`, 대상이 있으면 `target`, 상한을 넘은 거래면 `overCap: true`
  - 금액을 알면 `currency`와 `priceMilli`(둘 다 있을 때만)
- 근거: `history.go`(`iapPurchases`)

### 3.6 알림함

`GET /iap/notices`

- 응답 `200`: `{"notices":[{"id":1,"kind":"payment_failed","template":"T7","templateVersion":1,"createdAt":"…","readAt":"…","params":{…}}]}`
- 최신순(`created_at DESC, id DESC`) 100건. `readAt`은 읽은 것만. 샌드박스 거래의 고지는 서버가 샌드박스를 허용할 때만. 고지의 종류와 `params`는 [10장](#10-고지알림함-기록)

`POST /iap/notices/read`

- 요청: `{"ids":[1,2]}` 또는 `{"all":true}`. `ids`는 500개까지(넘으면 `400`)
- 처리: 이 유저의 읽지 않은 줄에만 `read_at = now()`. 남의 번호는 조용히 지나친다. 이미 읽은 줄의 시각은 바꾸지 않는다. 둘 다 비면 아무 일도 안 한다
- 응답 `200`: `{"unread": n}`
- 근거: `notices.go`(`iapNotices`, `iapNoticesRead`)

### 3.7 스토어 알림 수신

두 경로 모두 스토어가 부른다. 받은 알림은 저장만 하고 처리는 뒤에서 한다([9장](#9-알림-처리와-정기-대조)). 알림 내용으로 상태를 판단하지 않고 "이 거래를 다시 물어보라"는 신호로만 쓴다.

| 상황 | 애플 | 구글 |
|---|---|---|
| 인증 | 서명·인증서 사슬을 라이브러리가 확인 | 먼저 `Authorization: Bearer <OIDC 토큰>`을 확인한다(본문을 읽기 전). 토큰이 구글 서명이고, audience가 설정과 같고, 이메일이 확인됐고 설정한 서비스 계정과 같아야 한다. 실패하면 `401 unauthorized` |
| 다른 앱의 알림 | `200`(받았다고 답하고 버림) | `200` |
| 본문 형식 오류 | `400 bad_request` | `200`(Pub/Sub이 2xx가 아니면 계속 다시 보내서) |
| 서명 확인 실패 | `500 iap_notification_unverified` | `500 iap_notification_unverified` |
| 저장 실패 | 오류 응답(5xx)으로 스토어가 다시 보내게 한다 | 같음 |
| 정상, 이미 받은 알림 | `200`(5xx를 주면 애플이 재시도를 처음부터 다시 한다) | `200` |

- 알림 ID: 애플 `notificationUUID`, 구글 Pub/Sub `messageId`. `(route, notification_id)`가 유일해서 다시 와도 한 번만 저장한다
- 연결 확인용 알림(`test`)은 저장하면서 바로 `result='ignored'`로 닫는다
- 새로 저장한 알림이면 정기 처리를 깨운다(기다리지 않고 처리하려고)
- 거절한 요청은 종류별(`auth`, `otherApp`, `malformed`, `unverified`)로 센다. 알림 주소는 공개라 늘 틀린 요청이 온다. 경보로 올리지 않는다
- 근거: `notify.go`(`routeIAPNotify`, `iapNotify`, `iapGooglePushAuth`), `iap/apple.go`·`iap/google.go`(`ParseNotice`)

### 3.8 운영자 경로(선택)

`Kit.Admin`이 참일 때만 열린다. 읽기 위주이고 손으로 권한을 주거나 뺏는 길은 없다. 모든 경로가 Java판에도 있다.

| 경로 | 하는 일 |
|---|---|
| `GET /admin/iap/stats` | 운영 숫자와 경보 상태 |
| `GET /admin/iap/users/{id}` | 한 유저의 거래, 구독, 받은 알림(최근 50건), 보낸 고지(최근 100건). 구매 토큰과 거래 ID는 내보내지 않고 줄 번호(`id`)로 가리킨다 |
| `GET /admin/iap/lookup?order=` | 스토어 주문 번호와 정확히 일치하는 거래(거래 ID, 애플 원 거래 ID, `order_id`)의 줄 번호·유저 번호. 최근 20건. 없으면 `404`. 입력은 256자 이하의 보이는 ASCII만 |
| `GET /admin/iap/monthly?month=2027-01[&env=sandbox]` | 그 달(UTC)에 산 거래와 환불된 거래를 상품·통화별로 센다. 보관 테이블의 거래도 더한다. `partially_refunded`는 `refunded` 가운데 일부만 환불된 것의 수 |
| `GET /admin/iap/purchases` | 전체 거래 장부. 조건(`env`, `route`, `state`, `kind`, `product`, `from`·`to`, `issue`, `archived=1`)으로 거르고 `next`를 `beforeAt`·`beforeId`로 주어 다음 쪽을 본다. 조건 전체의 건수(`total`)와 통화별 합계(`sums`)가 같이 온다 |
| `GET /admin/iap/daily` | 날짜별 구매·환불 수와 소비자가 합계. `from`·`to`가 없으면 전체 기간, `tz`(예: `Asia/Seoul`)로 날짜를 끊는다 |
| `GET /admin/iap/subscriptions` | 구독 현황(`summary`, `byProduct`, `monthly`)과 구독 목록(`show=active\|cancelling\|grace\|retry\|ended\|revoked`, `before`로 다음 쪽) |
| `GET /admin/iap/notifications` | 받은 스토어 알림 목록(`result`, `route`, `from`·`to`, `before`)과 결과별 건수. 원문과 오류 문구는 없다 |
| `POST /admin/iap/extend?request=&days=[&user=][&dry=1]` | 지금 유효한 구독(`state='paid'`, 만료 전, 주인 있음)의 기간을 스토어에서 `days`일(1~90) 늘린다. 구독마다 `iap_extensions`에 `(request_id, route, original_id)` 한 줄을 먼저 쓰고 스토어를 부른다. 끝난 줄은 건너뛰고, 전에 시도한 줄은 만료일을 다시 물어 `expires_before + days`에 닿았으면 부르지 않고 끝낸다. 5번 실패하면 더 시도하지 않는다. 응답 `{"request","days","targets","extended","already","failed","remaining"}` |
| `POST /admin/iap/users/{id}/grants` | (Java판도 같다) 운영자 지급. 본문 `{"entitlement","expiresAt"(RFC 3339, 없거나 `null`이면 기한 없음),"reason"(1~200자)}`. `entitlement`는 `iap_products`에 있는 이름만(아니면 `422 iap_grant_unknown`). 기한은 지금보다 뒤이고 10년 안(아니면 `400`). 트랜잭션에서 유저 줄을 잠그고(없으면 `404`), 같은 사람·같은 권한의 유효한 지급을 닫은 뒤(`revoked_at`, `revoked_by`) 새 줄을 넣는다. `granted_by`는 `Kit.AdminName`(없으면 `admin`. Java판은 `IapAdminName` 빈). 응답 `201 {"grant": {…, "active"}, "replaced": [닫은 번호]}` |
| `POST /admin/iap/grants/{id}/revoke` | (Java판도 같다) 지급 회수. `revoked_at IS NULL`인 줄만 닫는다. 응답 `200 {"grant": {…}}`, 이미 닫혔으면 `"already": true`. 없는 번호는 `404` |
| `GET /admin/iap/grants` | (Java판도 같다) 지금 유효한 지급 목록(최근 것부터 500건). 칸: `id`, `user_id`, `entitlement`, `expires_at`, `reason`, `granted_by`, `created_at`, `revoked_at`, `revoked_by`. `GET /admin/iap/users/{id}`의 `grants`에는 그 사람의 지급이 닫힌 것까지(최근 100건, `active` 칸 포함) |
| `POST /admin/iap/purchases/{id}/resync` | 원장의 거래 한 줄을 스토어에 다시 묻고 알림 처리와 같은 함수로 맞춘다. 애플 구독의 거래면 구독 상태와 그 거래를 둘 다 묻는다. 응답 `{"result": 메모, "purchase": {…}}`. 스토어 조회 실패는 `502 iap_store_unavailable`, 그 route가 꺼져 있으면 `409 iap_store_off`, 줄이 없으면 `404` |

회계 장부와 정산 대사(v0.7.0, 계정별 원장·총계정원장은 v0.8.0, 수수료 부가세 계정·보관 삭제 보류는 v0.9.0, Go판·Java판). 금액은 1/1000 단위, 통화마다 따로다. 거래 ID, 구매 토큰, 분개의 멱등 키는 내보내지 않고 원장 줄 번호(`purchaseId`)로 가리킨다. 쪽 넘김은 번호가 큰 순이고 `next`를 `before`로, `limit` 1~500(기본 100). 계정별 원장만 오름차순이다(아래). 이름을 남기는 경로는 `Kit.AdminName`(없으면 `admin`)을 쓴다. 사용법과 한계는 [`server.md`의 장부 절](server.md#회계-장부와-정산-대사).

| 경로 | 하는 일 |
|---|---|
| `GET /admin/iap/ledger/health` | 완전성 점검. `{ok, journals, missingPurchases(Stale), missingRefunds(Stale), missingReversals, unbalanced, totals, skippedFree, skippedNoPrice, noCountry, recognitionDue(Stale), recognitionUnknown, lastRunAt, lastPosted, lastError, config}` |
| `GET /admin/iap/ledger/journal` | 분개 목록(줄 포함). 조건 `period`(YYYY-MM), `kind`, `account`, `route`, `product`, `purchase`(원장 줄 번호), `basis`, `from`·`to`(발생 시각). 응답 `{items[{id, kind, period, originPeriod, occurredAt, postedAt, route, productId, purchaseKind, country, currency, basis, memo, actor, reversesId, reversedBy, purchaseId, debitMilli, lines[{account, debitMilli, creditMilli}]}], next}` |
| `GET /admin/iap/ledger/journal/{id}` | 분개 하나. 목록의 한 줄에 `related`(같은 거래의 다른 분개)를 더한다 |
| `GET /admin/iap/ledger/trial-balance?period=YYYY-MM[&snapshot=1]` | 시산표. `{period, rows[{currency, account, openingMilli, debitMilli, creditMilli, closingMilli}], totals[{currency, debitMilli, creditMilli, openingMilli, closingMilli, balanced}], balanced, journals}`. 잔액은 차변 − 대변. `snapshot=1`은 마감할 때 남긴 것(없으면 `404`) |
| `GET /admin/iap/ledger/accounts/{account}?period=YYYY-MM&currency=XXX[&limit=&after=]` | 계정별 원장. `account`는 장부 계정 가운데 하나, `period`·`currency` 필수(틀리면 `400`). 응답 `{account, period, currency, normal(debit\|credit), openingMilli, debitMilli, creditMilli, closingMilli, lines[{journalId, lineId, occurredAt, postedAt, kind, originPeriod, memo, route, productId, purchaseId, basis, reversesId, counter[상대 계정], debitMilli, creditMilli, balanceMilli}], next}`. 잔액은 시산표와 같이 차변 − 대변이고 `closingMilli`는 시산표의 끝 잔액과 같다. 줄은 분개 번호, 줄 번호 순. 쪽 넘김은 이 경로만 오름차순: `next`(줄 번호)를 `after`로, `limit` 1~500(기본 200). 다음 쪽의 `balanceMilli`는 앞 쪽에서 이어진다 |
| `GET /admin/iap/ledger/general?year=YYYY&currency=XXX` | 총계정원장. `{year, currency, accounts[{account, normal, openingMilli(그 해 앞까지), months[{period, debitMilli, creditMilli, closingMilli, closed}]}]}`. 달은 1~12월 모두, 그 해 끝까지 줄이 없는 계정은 빠진다. `closed`는 닫힌 달(달 줄이 없는 빈 달은 뒤의 달이 닫혔으면 닫힌 것) |
| `GET /admin/iap/ledger/summary?[from=&to=]` | 달 × 통화마다 `billingsMilli, vatMilli, inputVatMilli, feeMilli, revenueMilli, refundsMilli, deferredChangeMilli, deferredEndMilli, receivableEndMilli, gross{revenueMilli, feeMilli, resultMilli}, net{revenueMilli}, basis{estimated, confirmed}`. `inputVatMilli`(수수료 부가세, v0.9.0)는 `feeMilli`에 들지 않는다. `basis`(v0.9.0)는 `vatMilli, inputVatMilli, feeMilli, revenueMilli, refundsMilli, deferredChangeMilli`를 분개의 `basis`로 나눈 것이고 두 칸의 합이 위의 값이다. 기본 지금 달까지 12달, 최대 120달 |
| `GET /admin/iap/ledger/deferred` | 이연수익 표. `{timezone, asOf, booked[{currency, purchasePeriod, month, amountMilli}], schedule(앞으로의 인식 일정), remaining[{currency, balanceMilli, scheduledMilli, unscheduledMilli, otherMilli, unknownCount}]}` |
| `GET /admin/iap/ledger/periods` | `{timezone, current, firstOpen, items[{period, state, closedAt, closedBy, reviewedAt, reviewedBy, journals, hasSnapshot, holdUntil}], log[{period, action, actor, reason, holdUntil, at}], closeCheck}`. `holdUntil`(v0.9.0)은 보관 삭제 보류 날짜(`YYYY-MM-DD`, 없으면 null). `closeCheck`(v0.9.0)는 다음에 닫을 달(가장 이른 열린 달, 없으면 가장 늦은 닫힌 달의 다음 달)의 `{period, ended, missing{purchases, refunds, reversals, recognitions}}`. `missing`은 그 달 끝까지 일어난 일 가운데 적히지 않은 분개 수로 마감이 막는 수와 같고, 달이 안 끝났으면 null. 닫을 달이 없으면 `closeCheck`가 null |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/close` | 본문 `{reason}` 선택. 그 달이 끝났고 앞 달이 모두 닫혔고 빠진 분개가 없을 때만. 응답 `{period, state, closedBy, trialBalance}`. 오류 `409 ledger_period_not_ended`, `ledger_previous_open`, `ledger_period_closed`, `ledger_not_ready`(+`missing{purchases, refunds, reversals, recognitions}`) |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/reopen` | 본문 `{reason}` 필수(`400 ledger_reason_required`). 그 달과 뒤의 닫힌 달을 모두 연다. 응답 `{reopened: [YYYY-MM…]}`. 닫힌 달이 아니면 `409 ledger_period_open` |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/hold` | (v0.9.0) 보관 삭제 보류. 본문 `{until: "YYYY-MM-DD" \| null, reason}`. 사유 필수(`400 ledger_reason_required`), `until`은 오늘(UTC)보다 늦어야 한다(아니면 `400 bad_request`), null이면 푼다. 그 날까지(그 날 포함) 그 달의 분개와 정산 보고서는 보관 기간이 지나도 지우지 않는다. 달 줄이 없는 달은 `404`. 응답 `{period, holdUntil}`. 기록에 `action=hold`로 남는다 |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/review` | 닫힌 달에 한 번. 운영자 이름이 있으면 마감한 사람과 같을 때 `409 ledger_same_reviewer`. 이름이 없거나 예약된 `admin`이면 그 조건을 볼 수 없다. 응답 `{period, reviewedBy, separationChecked}`. 두 번째는 `409 ledger_already_reviewed` |
| `GET /admin/iap/ledger/export?period=YYYY-MM&kind=totals\|lines\|account[&account=&currency=]` | CSV(UTF-8 BOM, 수식 주입 막음). `totals`: 통화 × 계정의 시작·차변·대변·끝. `lines`: 분개 줄마다 한 행. `account`: 계정별 원장(`account`, `currency` 필수). 시작 잔액 행, 줄마다 한 행(상대 계정, 잔액), 끝 행 |
| `POST /admin/iap/ledger/adjustments` | 사람이 적는 조정 분개. `{period, currency, reason, basis?, requestId?, lines[{account, debitMilli\|creditMilli}]}`. `period`는 v0.9.0부터 필수(없거나 틀리면 `400 bad_request`). 사유 필수, 줄 2~50개, 금액은 그 통화의 최소 단위의 배수(KRW는 1000, USD는 10의 배수. 아니면 `400 ledger_amount_unit`, v0.9.0), 합 0(`400 ledger_unbalanced`), 계정은 정해진 목록, 앞으로의 달 금지, 닫힌 달이면 `409 ledger_period_closed`. 새로 적으면 `201 {id, period, posted: true}`, 같은 `requestId`면 `200 posted: false` |
| `POST /admin/iap/recon/reports?kind=&period=YYYY-MM&name=[&timezone=]` | 정산 보고서 올리기. 본문은 파일 바이트 그대로(32 MiB, 푼 크기 256 MiB, 100만 줄, 한 줄 500칸까지). `kind`: `google_earnings`, `google_sales`, `apple_financial`, `apple_financial_detail`. 응답 `201 {report, counts, superseded}`, 같은 파일이면 `200 {report, counts, duplicate: true}`. 오류 `400 recon_bad_file`, `recon_missing_columns`, `recon_period_mismatch`, `413 recon_too_large` |
| `GET /admin/iap/recon/reports?[kind=&period=]` | `{items[{id, kind, period, fileName, sha256, sizeBytes, rawBytes, rawNote, timezone, lines, skipped, rangeStart, rangeEnd, supersededBy, uploadedBy, uploadedAt, counts}], next}` |
| `GET /admin/iap/recon/reports/{id}?[status=]` | 보고서와 그 (종류, 달)의 대사 결과. `status`는 다섯 상태 가운데 하나 또는 `open`(처리하지 않은 것). 응답 `{report, counts{matched, mismatch, only_store, only_ledger, pending, unresolved}, items[{id, key, status, reasons, reportId, productId, country, currency, storeQuantity, storeAmountMilli, storeRefunded, storeFeeMilli, storeNetMilli, storeNetCurrency, ledgerQuantity, ledgerAmountMilli, ledgerRefunded, purchaseId, checkedAt, resolvedAt, resolvedBy, resolution}], next}` |
| `GET /admin/iap/recon/reports/{id}/raw` | 보관한 원문(gzip). 구글은 구매자 위치·기기 칸을 지운 CSV |
| `POST /admin/iap/recon/reconcile` | `{kind, period}`를 다시 맞춘다. 응답 `{kind, period, counts}`. 올린 보고서가 없으면 `404` |
| `POST /admin/iap/recon/items/{id}/resolve` | `{reason}` 필수. 응답 `{id, resolvedBy, resolvedAt}`. `409 recon_nothing_to_resolve`(맞은 결과), `recon_already_resolved` |
| `GET /admin/iap/recon/confirm?kind=&period=` | 수수료 차액. `{kind, period, counts, currencies[{currency, items, reportFeeMilli, ledgerFeeMilli, ledgerFeeVatMilli, confirmedMilli, diffMilli, lines}], skipped{noLedger, crossCurrency[{currency, netCurrency, feeMilli, items}]}}`. `diffMilli = reportFeeMilli − ledgerFeeMilli − ledgerFeeVatMilli − confirmedMilli`(`ledgerFeeVatMilli`는 장부의 수수료 부가세 `input_vat`, v0.9.0). 차액은 `store_fee`에만 적는다. 구글 Earnings와 애플 재무 보고서만(`400 recon_no_fee`) |
| `POST /admin/iap/recon/confirm` | `{kind, period, currency}`. 처리하지 않은 결과가 있으면 `409 recon_unresolved`(+`counts`). 차액을 조정 분개(`kind=adjustment`, `basis=confirmed`, 키 `recon:fee:<kind>:<YYYY-MM>:<통화>:<n>`)로 적는다. 응답 `201 {id, period, posted: true, diffMilli}`, 차액이 0이면 `200 posted: false` |

근거: `admin.go`, `history.go`(`iapAdminStats`), `journal.go`, `recognize.go`, `period.go`, `admin_journal.go`, `admin_accounts.go`, `recon.go`, `recon_parse.go`

## 4. 오류 코드

"끝냄" = 앱이 스토어 거래를 끝내도 되는가. 앱은 `status`와 `code`로 정한다(`iapShouldFinish`, [client-spec](client-spec.md#7-거래를-끝낼지)). 서버는 앱이 이 규칙대로 움직인다고 보고 상태 코드를 고른다.

### 4.1 `POST /iap/purchases`

| 상태 | 코드 | 끝냄 | 언제 |
|---|---|---|---|
| 200 | | 끝냄 | 지급했거나 전에 지급함(`status`), 상한을 넘게 샀지만 접수함(`overCap`) |
| 202 | | 안 끝냄 | 결제 대기 |
| 400 | `bad_request` | 안 끝냄 | 형식 오류, 모르는 route |
| 404 | `iap_purchase_not_found` | 안 끝냄 | 스토어에 아직 없음 |
| 409 | `iap_purchase_refunded` | 끝냄 | 환불된 거래 |
| 409 | `iap_other_account` | 끝냄 | 다른 계정의 구매. 구독은 `restore=true`로 다시 내면 옮길 수 있다. 한 번 사는 상품은 결제한 계정을 알면 그 계정에 넣은 뒤 이 코드(문구 키 `iap_granted_owner`) |
| 409 | `iap_owner_gone` | 끝냄 | 결제한 계정이 탈퇴함. 주지 않고 환불(문구 키 `iap_owner_refunded`, `iap_owner_later`, `iap_owner_apple`) |
| 409 | `iap_too_old` | 끝냄 | 원장에 없는데 결제한 지 5년에서 하루 모자란 것보다 오래된 한 번 사는 상품 |
| 422 | `iap_purchase_rejected` | 끝냄 | 다른 앱의 거래, 종류 불일치, 수량 구매(2개 이상) |
| 422 | `iap_sandbox_not_allowed` | 끝냄 | 샌드박스 거래인데 서버가 허용하지 않음 |
| 422 | `iap_bad_proof` | 안 끝냄 | 증거를 확인하지 못함 |
| 422 | `iap_unknown_product` | 안 끝냄 | 상품 테이블에 없음(스토어는 알지만 우리가 모름 포함). 설정 문제라 고친 뒤 다시 낸다 |
| 422 | `iap_target_missing` | 안 끝냄 | 대상을 모름. 소비하지 않았으니 대상을 붙여 다시 낼 수 있다 |
| 429 | `iap_too_many` | 안 끝냄 | 1분 30회 초과 |
| 503 | `iap_store_unavailable` | 안 끝냄 | 스토어 조회 실패, 스토어 한도(429)로 쉬는 중 |
| 503 | `iap_busy` | 안 끝냄 | 잠금 대기 5초 초과, 문장 10초 초과, 교착 |
| 401 | `unauthorized` | 안 끝냄 | 로그인 필요 |
| 404 | `not_found` | 안 끝냄 | 유저 줄이 없음 |
| 500 | `internal_error` | 안 끝냄 | 그 밖 |

앱의 판정식: 상태 200이면 끝냄. 코드가 `iap_bad_proof`, `iap_target_missing`, `iap_unknown_product`이면 안 끝냄. 그 밖에는 상태가 409 또는 422일 때만 끝냄.

### 4.2 `POST /iap/intent`

| 상태 | 코드 | 뜻 |
|---|---|---|
| 409 | `iap_cap_full` | 상한까지 샀거나 남은 수량보다 많이 사려 함. 결제를 시작하지 않는다 |
| 409 | `iap_target_busy` | 다른 기기가 그 대상을 결제 중. `retryAfter`초 뒤 |
| 409 | `iap_sales_paused` | 서버가 새 판매를 막아 둠. 결제를 시작하지 않는다 |
| 400, 401, 404, 429, 503, 500 | 위 표와 같다 | |

### 4.3 문구 키와 응답 코드

같은 응답 코드에 상황마다 다른 문구를 주려고 문구 키를 따로 둔다. 앱이 `Rules.Messages`로 문구를 바꿀 때 문구 키를 쓴다.

| 문구 키 | 응답 코드 |
|---|---|
| `iap_cap_full`, `iap_cap_too_many` | `iap_cap_full` |
| `iap_target_busy` | `iap_target_busy` |
| `iap_target_missing` | `iap_target_missing` |
| `iap_sales_paused` | `iap_sales_paused` |
| `iap_granted_owner` | `iap_other_account` |
| `iap_owner_refunded`, `iap_owner_later`, `iap_owner_apple` | `iap_owner_gone` |
| `bad_request`, `unauthorized`, `not_found`, `iap_busy`, `internal_error`, `iap_store_off` | 같은 이름 |
| `iap_resync_failed` | `iap_store_unavailable`(운영자 다시 묻기 실패) |

기본 문구는 `rules.go`의 `DefaultMessages`(한국어)와 `DefaultMessagesEN`(영어)이다. 구현은 두 묶음에 같은 키를 두어야 한다(시험이 지킨다).
- 서버 설정으로 묶음을 고른다: Go `Rules.Locale`, Java `iapkit.messages.locale` 또는 `IapRules.builder().locale(...)`. 값은 `ko`(기본) 또는 `en`이고, 모르는 값은 `ko`다
- 순서: 앱이 준 `Messages` → 고른 묶음. 요청의 `Accept-Language`는 읽지 않는다(한 서버는 한 언어)
- 응답 코드, 문구 키, 응답 모양은 언어와 상관없이 같다. 앱은 `code`로 분기한다
- 앱 쪽 패키지의 `defaultMessages`도 같다: Flutter `IapKit.configure(locale: 'en')`, React Native `createIap({ locale: 'en' })`는 `defaultMessagesEn`을 쓴다

근거: `purchase.go`, `kit.go`, `rules.go`, 앱 쪽 `flutter/lib/src/kit.dart`(`iapShouldFinish`)

## 5. 테이블

모든 키트 테이블 이름은 `iap_`로 시작한다. 시각은 `TIMESTAMPTZ`(UTC). `route`는 문자열이라 CHECK를 두지 않는다(새 경로가 생겨도 테이블을 안 고친다). 원본은 `migrations/*.sql`(주석에 이유가 있다).

앱의 사용자 테이블을 가리키는 칸(`user_id`)은 `{{users}}`(기본 `users(id)`, `BIGINT`)를 FK로 가리킨다.

### 5.1 `iap_products` 파는 상품

| 칸 | 뜻 |
|---|---|
| `route`, `product_id` | 기본 키 |
| `kind` | `subscription` 또는 `product` |
| `entitlement` | 구독이 주는 권한 이름. 구독만 |
| `units` | 한 번 사는 상품이 주는 수량. 한 번 사는 상품만 |
| `consume` | 구글에서 소비 처리할지(기본 true). true면 같은 상품을 다시 살 수 있다. 구독에는 뜻이 없다 |
| `active` | false면 새로 팔지 않는다. 이미 산 것은 그대로 인정한다 |

- CHECK: (구독이고 `entitlement`가 있고 `units`가 없음) 또는 (한 번 사는 상품이고 `units > 0`이고 `entitlement`가 없음)
- 가격 칸은 없다. 상품은 운영자가 넣는다(`Seed`는 없는 줄만 넣는다). `Migrate`는 상품을 넣지 않는다

### 5.2 `iap_plans` 구독 요금제의 결제 주기

- 기본 키 `(route, product_id, plan_id)`, `period`는 `month` 또는 `year`, `(route, product_id)`가 `iap_products`를 가리킨다
- 애플은 상품 ID가 요금제라 `plan_id`가 빈 값이다. 구글은 base plan ID
- 줄이 없는 요금제는 주기를 모르는 것: 갱신 예정 고지를 안 보내고 `/iap/me`의 `period`를 넣지 않는다

### 5.3 `iap_account_tokens` 계정 연결 값

| 칸 | 뜻 |
|---|---|
| `token` | UUID 기본 키. 서버가 무작위(v4)로 만든다 |
| `user_id` | `ON DELETE CASCADE`. 계정을 지우면 연결 값도 지워진다 |
| `created_at` | |

- 계정마다 하나를 쓴다. 여러 개가 남아 있을 수 있다(2026-11-27 전에 대상마다 준 값). 그 값도 그 유저의 값으로 남겨 주인 찾기에 쓰고, 새로 줄 때는 가장 먼저 만든 것을 준다
- 인덱스: `(user_id, created_at)`

### 5.4 `iap_reservations` 결제 의도와 결제 중 예약

| 칸 | 뜻 |
|---|---|
| `id` | UUID 기본 키. 서버가 만든다 |
| `user_id` | `ON DELETE CASCADE` |
| `target` | `NOT NULL`, 64자 이하 |
| `units` | `> 0` |
| `created_at` | 결제 시각과 견주는 기준 |
| `expires_at` | 결제 중 예약이 상한을 잡는 마감 |
| `keep_until` | 결제 의도를 기억하는 마감 |

- 원장이 아니다. 지워도 된다
- 인덱스: `(user_id, units, created_at)`

### 5.5 `iap_purchases` 거래 원장

거래 1건 1줄. 줄을 지우지 않는다. 환불은 `state`와 `revoked_at`으로 남긴다. 단 [5.9](#59-보관-기간)의 보관 기간이 지난 줄은 지운다.

| 칸 | 뜻 |
|---|---|
| `id` | `BIGSERIAL` 기본 키 |
| `route`, `transaction_id` | **유일(`UNIQUE`)**. 같은 거래를 두 번 제출해도 한 번만 들어간다. 값은 [8.5](#85-거래-키) |
| `original_id` | 구독 1건을 묶는 값. 애플 원 거래 ID, 구글 구매 토큰 |
| `user_id` | 주인. `ON DELETE SET NULL`(계정을 지워도 거래는 남긴다) |
| `account_token` | 스토어가 돌려준 계정 연결 값(UUID 모양일 때만). 없는 구매도 있다 |
| `target` | 한 번 사는 상품이 붙은 대상. `NULL` = 대상을 모름(주지 않음), `''` = 대상 없는 상품, 그 밖 = 그 대상. 구독은 `NULL` |
| `over_cap` | 그 대상의 상한을 넘게 산 거래. 한 번 true가 되면 false로 돌리지 않는다 |
| `refund_requested_at` | 서버가 스토어에 환불을 요청한 시각(구글) |
| `refund_attempts` | 환불 요청을 시도한 횟수 |
| `product_id`, `kind` | `kind`는 `subscription` 또는 `product` |
| `env` | `production` 또는 `sandbox`. 샌드박스도 받되 매출 집계에서 뺀다 |
| `state` | `paid` 또는 `revoked` |
| `purchased_at`, `revoked_at` | |
| `refund_milli_percent` | 스토어가 일부만 돌려준 환불의 비율(023, 애플만). 1000분의 1퍼센트, 1~99999. `NULL`이면 환불되지 않았거나 전액 환불. 환불이 되돌려지면 `NULL` |
| `confirmed_at` | 스토어 확인(acknowledge, consume)을 마친 시각. 확인이 필요 없으면(애플, 이미 확인된 거래) 넣을 때 채운다 |
| `currency`, `price_milli`, `country` | `currency`는 `^[A-Z]{3}$`, `country`는 `^[A-Z]{2}$`(ISO 3166-1 두 글자, 애플 세 글자 `KOR`은 서버가 바꿔 넣는다). 모르면 `NULL`. 지급 판단에 쓰지 않는다 |
| `offer_kind` | 그 거래 회차에 적용된 혜택(006). `free_trial`, `intro_price`, `promotion`, 없으면 `NULL`. 체험 회차와 그 뒤 첫 유료 회차가 이 칸으로 갈린다. 지급 판단에 쓰지 않는다 |
| `service_period_start`, `service_period_end` | 스토어가 그 거래에 적어 준 서비스 기간(013). 애플은 구독 거래의 구매·만료 시각, 구글은 주문(orders.get)의 서비스 기간. 둘 다 있고 시작이 끝보다 빠를 때만 채우고 아니면 둘 다 `NULL`. 수익 인식의 서비스 기간이 이 값을 가장 먼저 쓴다(`docs/server.md`). 지급 판단과 구독 만료에는 쓰지 않는다. 기간이 없던 거래를 다시 확인하면 한 번 채우고, 채운 값은 바꾸지 않는다 |
| `order_id` | 찾는 데만 쓰는 칸(005). 구글 한 번 사는 상품의 영수증 번호(GPA.…). 유일 키와 지급 판단은 `transaction_id`가 맡는다 |
| `created_at`, `updated_at` | |

- 인덱스: `(user_id, kind)`, `(route, original_id)`, `(created_at) WHERE over_cap AND refund_requested_at IS NULL AND state='paid'`, `(created_at) WHERE confirmed_at IS NULL AND state='paid'`, `(order_id) WHERE order_id IS NOT NULL`
- 넣을 때: "먼저 조회하고 없으면 넣기"를 하지 않는다. `INSERT … ON CONFLICT (route, transaction_id) DO NOTHING`을 하고 들어간 줄 수로 새 거래인지 판단한다. 이미 있던 거래면 `order_id`가 비었을 때 채우고, 금액이 비었을 때(`price_milli IS NULL`) 채운다. 한 번 채운 금액은 바꾸지 않는다
- 넣는 거래는 `state='paid'`만이다(결제가 끝나지 않은 거래는 원장에 넣지 않는다)

### 5.6 `iap_subscriptions` 구독 1건의 지금 상태

| 칸 | 뜻 |
|---|---|
| `route`, `original_id` | **유일**. 구독 1건 |
| `user_id` | 지금 주인. `ON DELETE SET NULL`. 구매 복원을 누른 계정으로 바뀔 수 있다. 한 번에 한 계정만 가진다 |
| `product_id`, `plan_id` | `plan_id`는 구글 요금제, 애플은 빈 값(`NOT NULL DEFAULT ''`) |
| `env` | |
| `state` | `paid`, `inactive`, `revoked` |
| `expires_at` | 만료 시각 |
| `grace_until` | 결제 실패 유예가 끝나는 시각. 유예 중이 아니면 `NULL` |
| `auto_renew` | false면 해지 예약(만료일까지는 유효) |
| `latest_transaction_id` | |
| `billing_retry` | 결제 재시도 중(006). 애플 billing retry(상태 3), 구글 계정 보류(`ON_HOLD`)일 때 true. 이때 `state`는 `inactive`라 권한이 없다. 되살아나면 false. `NULL`은 이 칸이 생기기 전의 줄(false로 본다) |
| `offer_kind` | 지금 회차의 혜택(006). 값은 `iap_purchases.offer_kind`와 같다. 체험·할인 중에도 `state`는 `paid`라 권한이 있다 |
| `price_change`, `price_change_deadline` | 가격 변경 동의 상태(006). `pending`(인상에 동의 필요, 아직 동의 안 함), `agreed`(동의함), `notified`(동의가 필요 없는 인상), 없으면 `NULL`. `price_change_deadline`은 동의 기한 또는 새 가격 적용 예정 시각이고 스토어가 안 주면 `NULL`. 권한은 그대로다 |
| `created_at`, `updated_at` | `updated_at`은 대조가 "방금 확인했다"를 표시하는 데도 쓴다 |

- 인덱스: `(user_id)`
- 권한은 저장하지 않는다. `/iap/me`가 이 테이블과 `iap_products`에서 매번 계산한다

### 5.7 `iap_notifications` 받은 알림

| 칸 | 뜻 |
|---|---|
| `route`, `notification_id` | **유일**. 같은 알림이 다시 와도 한 번만 |
| `kind` | 스토어가 준 종류 값 그대로(구글 환불·취소는 `voided/…`로 시작) |
| `payload` | 원문. 스토어 밖 결제 공급자는 원문 대신 `{kind, providerKey, orderId, subscriptionId}`만 적는다(16.14) |
| `target_kind`, `target_id`, `original_id`, `order_id` | 다시 물어볼 대상. 받을 때 적어 둔다. 상태는 여기에 없다 |
| `result` | `received`, `processed`, `ignored`, `failed`. 기본 `received` |
| `error`, `attempts`, `received_at`, `processed_at` | |

- 인덱스: `(received_at) WHERE result IN ('received','failed')`

### 5.8 `iap_notices` 보낸 고지

- 칸: `id`, `user_id`(`ON DELETE SET NULL`), `kind`, `template`, `template_version`(기본 1), `params`(JSONB), `env`, `dedupe_key`, `created_at`, `read_at`
- **유일** `(user_id, dedupe_key)`: 같은 일을 두 번 알리지 않는다. `user_id`가 `NULL`인 줄은 서로 부딪히지 않는다(유일 키에서 `NULL`은 서로 다른 값). 주인 없는 줄에는 새 고지를 쓰지 않는다
- 문구를 저장하지 않는다. 문구 번호와 채울 값(`params`)만 남긴다. `params`에 금액은 두지 않는다
- 인덱스: `(user_id, created_at DESC)`
- 종류와 키는 [10장](#10-고지알림함-기록)

### 5.9 보관 기간과 분리 보관

- 계정과 연결이 끊긴 줄(`user_id IS NULL`)은 보관 테이블(`iap_withdrawn_purchases`, `iap_withdrawn_subscriptions`, `iap_withdrawn_notices`)로 옮긴다. 하루에 한 번, 한 번에 테이블마다 1000줄까지. 칸은 원래 테이블에서 `user_id`를 뺀 것에 `archived_at`을 더한 것이다
  - 거래: 넣은 지(`created_at`) 5일이 지난 줄
  - 구독: `state <> 'paid'`이고 만료(유예 중이면 유예 끝)가 5일 지난 줄. 옮겨진 구독이 되살아났다가 다시 끝나면 보관 줄을 덮어쓴다
  - 고지: 전부
  - 옮기는 일은 한 SQL 문(지우고 넣기)이다
- 보관 테이블을 읽는 곳: 한 번 사는 상품 제출(있으면 `409 iap_other_account`, 원장을 먼저 보고 보관 테이블을 나중에 본다), 거래 넣기(넣은 뒤 보관 테이블에 있으면 방금 넣은 줄을 지운다), 환불·환불 되돌림 반영, `GET /admin/iap/monthly`(두 테이블의 합), `GET /admin/iap/lookup`(`archived: true`), 보관 기간 삭제. 그 밖에는 읽지 않는다
- 5년 뒤 지운다. 하루에 한 번, 한 번에 테이블마다 1000줄까지. 보관 테이블과 원래 테이블(아직 옮기지 못한 주인 없는 줄)에 같은 조건을 쓴다
  - 거래: 결제한 지 5년이고, 환불된 거래는 환불한 지도 5년
  - 구독: `state <> 'paid'`이고 만료와 마지막 갱신이 5년 전
  - 고지: 쓴 지 5년
  - 받은 알림: 받은 지 5년이고 `result <> 'received'`(이 줄은 계정 번호가 없어 계정이 살아 있어도 지운다)
- 계정이 살아 있는 사람의 거래·구독·고지는 지우지 않는다(산 것의 근거)
- 지운 거래가 다시 오는 것을 막으려고 제출 경로가 `iap_too_old`를 쓴다([8.4](#84-한-번-사는-상품-제출))

  - 연장 기록(`iap_extensions`): 쓴 지 5년

근거: `migrations/001~008`, `store.go`, `retention.go`, `notices.go`

### 5.10 회계 장부(009)

- `iap_journal`: 분개 머리. `event_key`(멱등 키, UNIQUE: `purchase:<route>:<거래>`, `fee:…`, `refund:<route>:<거래>:<n>`, `reversal:<분개 번호>`, `recognition:<route>:<거래>:<YYYY-MM>`, `adjustment:<요청 번호>`, `recon:fee:…`), `kind`(purchase, fee, recognition, refund, settlement, adjustment, reversal), `route`, `transaction_id`, `product_id`, `purchase_kind`, `env`(production 또는 NULL), `country`, `currency`, `occurred_at`, `posted_at`, `period`(회계 시간대 달의 1일), `origin_period`(닫힌 달 대신 적었을 때 원래 달), `reverses_id`(UNIQUE, 한 분개는 한 번만 반대), `basis`(estimated, confirmed), `memo`, `actor`. 사용자 번호와 원장 FK가 없다
- 부분 환불(023, 애플 `REFUND_PRORATED`): 환불 분개를 비율만큼 적는다. 스토어는 비율만 알려 주므로 추정치이고, 실제 금액은 정산 보고서로 확인한다
  - 거래의 계정마다 잔액 × 비율을 통화의 최소 단위로 반올림해 되돌린다. 끝수는 `store_receivable`이 받는다. 비율이 없으면 전액
  - 구독은 환불과 함께 이용이 끝난다. 돌려주지 않은 선수수익은 같은 분개에서 `revenue`로 옮긴다
  - `memo`에 `partial refund <비율>/100000`을 적는다. 원장의 비율이 메모와 달라지면 반대 분개로 되돌린 뒤 같은 바퀴에 다시 적는다. 마감 확인의 `reversals`도 이런 거래를 센다
- `iap_journal_lines`: `journal_id`, `account`(10개 계정: `store_receivable`, `deferred_revenue`, `vat_payable`, `revenue`, `refunds`, `store_fee`, `cash`, `fx_difference`, `adjustment`, 011이 더한 `input_vat`), `debit_milli`, `credit_milli`(한쪽만 양수)
- `iap_periods`: 달마다 한 줄. `state`(open, closed), `closed_at/by`, `reviewed_at/by`, `snapshot`(마감 시산표), `purge_hold_until`(011, 보관 삭제 보류 날짜. NULL이면 없음). `iap_period_log`: 마감·다시 열기·검토·보류 기록(다시 열기와 보류는 사유 필수. 보류 기록의 `hold_until`은 그때 건 날짜, 푼 기록은 NULL)
- 불변식: 분개마다 차변 합 = 대변 합(커밋 때 검사하는 DEFERRABLE constraint trigger), 줄 없는 머리 금지, 닫힌 달에 넣기 금지(넣기는 달 줄을 `FOR SHARE`로 잡고 마감은 그 줄을 고친다), 분개·줄·기록의 UPDATE·DELETE·TRUNCATE 금지(`ENABLE ALWAYS` 트리거). 보관 기간이 지난 분개는 `iap_ledger_purge(p_before, p_limit)`(SECURITY DEFINER)로만 지운다. 이 함수는 5년보다 최근 날짜를 거부하고(42501) 닫힌 달만 지운다. 011부터 보류 중인 달(`purge_hold_until`이 오늘(UTC) 이후)은 건너뛰고, 보류 중인 달의 반대 분개가 가리키는 분개도 남긴다. search_path 고정과 PUBLIC 실행 권한 회수는 그대로다
- 보관: `Accounting.JournalKeepYears`(기본 10년, 최소 5년), 달이 든 해의 다음 해 1월 1일부터 센다. 보류 중인 달은 보류 날짜까지 더 남는다

### 5.11 정산 대사(010)

- `iap_recon_reports`: 올린 보고서. `kind`, `period`, `file_name`, `sha256`(UNIQUE, 같은 파일 두 번 막기), `size_bytes`, `raw`(gzip, 32 MiB 상한), `raw_note`(지운 칸), `timezone`, `line_count`, `skipped`, `range_start`·`range_end`, `superseded_by`, `uploaded_by`, `uploaded_at`
- `iap_recon_lines`: 파싱한 줄. 주문 번호, 거래 종류, 시각 또는 기간, 상품, 나라, 통화, 금액, 수량, 세금, 정산 통화와 금액
- `iap_recon_items`: (종류, 달, 맞춘 키)마다 한 줄(UNIQUE). `status`(matched, mismatch, only_store, only_ledger, pending), `reasons`, 보고서 쪽과 원장 쪽 값, `purchase_id`, `fingerprint`(다시 맞춘 결과가 같으면 `resolved_*`가 남는다), `resolved_at/by`, `resolution`
- 보관: 장부와 같은 기간. 장부의 보류가 걸린 달(`iap_periods.purge_hold_until`)의 보고서와 결과도 그때까지 남는다

근거: `migrations/009_ledger.sql`, `migrations/010_recon.sql`, `migrations/011_ledger_fees.sql`, `journal.go`, `period.go`, `recon.go`

## 6. 마이그레이션과 적용 기록

- 파일: `migrations/<번호>_<설명>.sql`. 번호는 1부터 빈틈없이 이어진다. 이름이 이 모양이 아니거나 번호에 빈틈이 있으면 시작을 거부한다
- 이미 나간 파일은 내용을 바꾸지 않는다(적용 기록은 번호만 본다)
- 파일 안의 `{{users}}`는 앱의 사용자 테이블(`table(id)`)로 바꾼다. 기본 `users(id)`. 이름은 소문자·숫자·`_`만, 테이블에는 스키마를 붙일 수 있다(`app.members`). ID 칸은 `BIGINT`여야 한다
- 적용 기록 테이블

```sql
CREATE TABLE IF NOT EXISTS iapkit_schema_history (
  version integer PRIMARY KEY,
  name text NOT NULL,
  installed_at timestamptz NOT NULL DEFAULT now()
);
```

- 절차: 한 트랜잭션 안에서
  1. `SELECT pg_advisory_xact_lock(hashtextextended('iapkit.migrate', 0))` (여러 서버가 동시에 불러도 한 번만 적용)
  2. 적용 기록 테이블이 없으면 만든다
  3. 파일 수보다 큰 `version`이 기록에 있으면 `iapkit schema has newer migrations; review before starting this server`로 실패한다(옛 서버가 새 DB에서 뜨지 않게)
  4. 번호 순으로, 기록에 `version`이 없는 파일 중 적용할 파일(6.1)만 실행하고 `(version, name)`을 기록한다
  5. 커밋
- 적용 여부는 번호(`version`)만 본다. 이름은 기록용이다
- 구현이 달라도 같은 DB를 쓸 수 있으려면 이 기록 모양과 락 키를 따른다

현재 파일: `001_iap`(원장, 구독, 알림, 상품, 계정 연결 값, 예약), `002_notices`(고지), `003_plans`(요금제 주기), `004_intents`(결제 의도: `keep_until`, 계정 연결 값의 대상 칸을 없앰), `005_order_id`(영수증 번호 칸), `006_subscription_edge_cases`(구독 예외 상황 칸: 결제 재시도, 체험·할인, 가격 인상 동의. 새 칸은 모두 NULL을 받는다), `007_withdrawn_archive`(탈퇴한 계정의 기록 보관), `008_extensions`(구독 기간 연장 기록), `009_ledger`(회계 장부, 5.10), `010_recon`(정산 대사, 5.11), `011_ledger_fees`(장부 계정 `input_vat`, 보관 삭제 보류 칸, 보관 삭제 함수 교체, 5.10), `012_next_product`, `013_service_period`, `014_grants`(운영자 지급), `015_events`(권한 변경 이벤트, 14장. 테이블 둘, 트리거 셋, 함수 다섯), `016_webhooks`(웹훅 상태와 포기 기록, 14.7), `017_rate`(제출 횟수, 2.4), `018_event_request_id`(이벤트의 요청 ID, 2.6), `019_web_payments`(스토어 밖 결제 테이블 7개, 16장). 009~011은 Java판도 쓴다. 019는 Java판도 쓴다(11장 19번). 009~011, 015, 016, 018, 019는 선택 모듈이다(6.1).

근거: `migrate.go`, `users.go`, `migrations/`

### 6.1 선택 모듈

- 핵심 테이블(14개)은 늘 만든다: 상품, 요금제, 계정 연결 값, 예약, 원장, 구독, 알림, 고지, 분리 보관 셋, 연장, 운영자 지급, 제출 횟수
- 나머지는 앱이 켤 때만 만든다. 모듈에 딸린 번호는 `migrations/modules.txt`에 있다

| 모듈 | 번호 | 테이블 | 켜야 쓰는 것 |
|---|---|---|---|
| `ledger` | 009, 010, 011 | 7 | 회계 장부(5.10), 정산 대사(5.11), `/admin/iap/ledger/*`, `/admin/iap/recon/*` |
| `events` | 015, 016, 018 | 4 | 권한 변경 이벤트(14장), 웹훅, `EventPublisher`, `/admin/iap/webhooks` |
| `web` | 019, 020, 021, 022 | 12 | 스토어 밖 결제(16장), 애플 외부 구매 보고(16.20), 구글 외부 거래 보고(16.21) |

- 켜는 법: Go `Migrate(ctx, db, WithModules(ModuleEvents, ...))`, Java `iapkit.modules=events,...`, 단독 서버 `IAPKIT_MODULES=events,...`(비면 `events`)
- 적용할 파일: 아직 적용하지 않은 핵심 파일, 그리고 켠 모듈과 **이미 깔린 모듈**(그 모듈의 번호가 하나라도 기록에 있다)의 파일. 깔린 모듈은 설정에서 빠져도 새 파일을 받는다. 끄는 방법은 없다
  - v0.12.0 이전에 `Migrate`한 DB는 모든 모듈이 깔려 있어 그대로 따라간다
- 나중에 켠 모듈은 번호가 더 큰 핵심 파일 뒤에 적용된다. 그래도 결과가 같도록
  - 핵심 파일은 모듈 테이블을 가리키지 않는다. 모듈 파일은 핵심 테이블과 같은 모듈의 테이블만 가리킨다(시험이 지킨다)
  - 시험: 핵심만 → 이벤트 → 장부·웹 결제 순으로 켠 DB와 처음부터 모두 켠 DB의 칸·인덱스·트리거·함수가 같다
- 모듈이 없을 때 키트는
  - 정기 처리와 보관 정리에서 그 모듈의 단계를 건너뛴다(장부는 `WithAccounting`을 줬을 때만 한 번 기록을 남긴다)
  - 그 모듈의 운영자 경로는 운영자에게 `404 iap_module_off`, 아닌 사람에게 `404 not_found`
  - Go `Kit.Events`·`RunPublisher`는 `ErrModuleOff`. `Kit.UserDeleted`는 할 일이 없어 그냥 끝난다. 웹훅은 켤 때 경보를 한 번 내고 돌지 않는다
  - 모듈이 깔렸는지는 대표 테이블(`iap_journal`, `iap_events`, `iap_payments`)이 있는지로 본다. 깔린 것만 기억하므로 서버를 켠 채로 다른 서버가 모듈을 켜도 다음 호출부터 보인다

### 6.2 키트 테이블을 쓰지 않으려면

키트는 DB 안의 제약(유일 키, 부분 유일 인덱스, 트리거, advisory lock)으로 "두 번 지급하지 않는다"를 지킨다. 그래서 테이블 모양을 앱마다 바꾸게 하지 않는다. 대신 아래 길이 있다

- 앱 테이블을 더한다: 주문·쿠폰·추천 같은 앱의 결제 정보는 앱 테이블에 두고 키트 줄의 번호(`iap_purchases.id`, `iap_payments.order_id`)로 잇는다. 키트 테이블에 칸을 더하지 않는다(다음 판의 마이그레이션과 부딪힌다)
- 다른 모양으로 읽는다: 이벤트 모듈(14장)을 켜고 이벤트를 받아 앱이 원하는 모양의 테이블로 옮긴다(읽기 모델). 키트 테이블은 쓰기 쪽 기록으로 둔다
- 테이블을 앱 DB에 두지 않는다: 단독 서버(`standalone`)가 자기 DB를 갖고 앱은 HTTP와 이벤트로만 쓴다
- 저장을 직접 한다: `iap` 패키지(스토어 확인·알림 해석·서명 확인, 테이블 없음)만 쓰고 저장·지급·대조는 앱이 만든다. 그러면 위의 보장도 앱이 진다

## 7. 동시성 규칙

원칙: 상한(대상마다 N칸) 합계는 유저 줄 잠금 위에서만 맞는다. READ COMMITTED에서 상한 개수를 바꾸는 쓰기가 잠금 없이 돌면 두 트랜잭션이 서로의 변경을 못 보고 센다.

### 7.1 잠금 종류

| 이름 | 잡는 법 | 잡는 곳 |
|---|---|---|
| 유저 줄 잠금 | `SELECT <id> FROM <users> WHERE <id>=$1 FOR NO KEY UPDATE`. 줄이 없으면 "줄 없음"(404). `FOR UPDATE`가 아니다: 유저 줄을 FK로 가리키는 다른 테이블의 INSERT(FK 확인이 `FOR KEY SHARE`)는 기다리지 않는다 | 제출, 의도, 계정 연결 값 발급, 환불·환불 되돌림 반영, 알림으로 먼저 온 구매 처리, 상한 판정 |
| 구독 단위 advisory lock A | `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, `$1 = "iap:" + route + ":" + original_id` | 구독 제출, 구독 알림 처리(`iapSyncSubscription`). 줄이 아직 없을 때의 경쟁을 막는다 |
| 구독 단위 advisory lock B | `SELECT pg_advisory_xact_lock(hashtextextended($1 \|\| '/' \|\| $2, 0))`, `$1 = route`, `$2 = original_id`, 즉 키 문자열은 `route + "/" + original_id` | 구독 줄을 읽고 고치는 함수(`iapSubscriptionOwner`, `iapUpsertSubscription`). `FOR UPDATE`는 없는 줄을 잠그지 못해서 이것을 쓴다 |
| 정기 처리 락 | 세션 락 `SELECT pg_try_advisory_lock(hashtextextended('iapkit.sweep', 0))`. 못 잡으면 그 회차를 건너뛴다. 끝나면 `pg_advisory_unlock`. 트랜잭션 락이 아니다(한 연결을 쥐고 있어야 한다) | 정기 대조 |
| 마이그레이션 락 | 트랜잭션 락 `hashtextextended('iapkit.migrate', 0)` | `Migrate` |
| 거래 줄 | `SELECT … FOR UPDATE` (대상 정하기 `iapSetTarget`) | 대상 채우기 |

키 문자열을 구현마다 다르게 만들면 같은 DB를 쓰는 서버들이 서로를 막지 못한다. A와 B는 서로 다른 키다(문자열이 다르다). 의도한 것인지는 코드에 적혀 있지 않다.

### 7.2 잠금 순서

- 구독 제출: A → 유저 줄 → B (B는 `iapSubscriptionOwner`에서 처음 잡는다)
- 구독 알림 처리: A → B → (구독 줄 INSERT의 FK 확인이 유저 줄에 `FOR KEY SHARE`)
- 한 번 사는 상품 제출, 알림으로 먼저 온 구매 처리, 환불·되돌림 반영, 의도: 유저 줄 하나(필요하면 이 안에서 거래 줄 `FOR UPDATE`)
- 앱의 트랜잭션에 쓰는 `LockUser`: 가장 먼저 잡는다. 앱의 다른 줄을 먼저 잠근 뒤 유저 줄을 잠그면 키트의 트랜잭션과 교착이 날 수 있다
- 유저 줄 잠금을 쥔 트랜잭션에서 외부 호출(HTTP 등)을 하지 않는다
- 이유(코드 주석): 구독 단위 잠금을 유저 줄보다 먼저 잡아야 한다. 순서가 엇갈리면 새 구독 직후 제출과 `SUBSCRIBED` 알림이 함께 올 때 교착이 난다

### 7.3 트랜잭션 제한 시간

결제 트랜잭션은 시작하자마자 `set_config(…, true)`(트랜잭션에만 걸림, 연결이 풀로 돌아갈 때 남지 않음)로 아래를 건다.

| 설정 | 값 |
|---|---|
| `lock_timeout` | 5초 |
| `statement_timeout` | 10초 |
| `idle_in_transaction_session_timeout` | 30초 |

넘으면 PostgreSQL이 문장을 끊고 트랜잭션은 롤백된다. 요청은 `503 iap_busy`.

### 7.4 스토어 호출과 확인의 위치

- 스토어 호출(조회, 환불)은 트랜잭션 밖에서 한다. 트랜잭션은 "주인 확인 → 원장 → 커밋"만 한다
- 스토어 확인(구글 acknowledge, consume)은 **커밋 뒤**에 한다. 실패해도 지급은 유지하고 `confirmed_at`이 비어 있는 줄을 정기 대조가 다시 확인한다. 구글은 3일 안에 확인하지 않으면 자동 환불한다
- 확인과 환불 요청은 요청이 끊겨도(클라이언트가 연결을 닫아도) 끝까지 한다. 스토어는 환불했는데 기록이 끊기면 다음 바퀴가 같은 주문을 또 환불하려 하기 때문이다. 스토어 호출마다 자기 제한 시간(15초)을 쓴다
- 구독을 제출할 때 스토어에서 읽기 시작한 시각을 기억한다. 그 뒤에 알림 처리가 고친 구독 줄(`updated_at`이 읽기 시작보다 뒤)은 이 요청이 읽은 옛 상태로 상태 칸을 덮어쓰지 않고 주인만 바꾼다. 시각은 DB의 `clock_timestamp()`에서 거슬러 잰다(서버와 DB의 시계 차이를 타지 않게)

### 7.5 멱등

- 거래: `(route, transaction_id)` 유일 + `ON CONFLICT DO NOTHING`
- 알림: `(route, notification_id)` 유일 + `ON CONFLICT DO NOTHING`
- 고지: `(user_id, dedupe_key)` 유일 + `ON CONFLICT DO NOTHING`
- 같은 거래를 다른 계정이 동시에 내면 진 쪽은 `ON CONFLICT`로 넣지 못하고, 주인을 다시 봐서 다르면 `409 iap_other_account`

근거: `store.go`(`iapBegin`, `iapLockUser`, `iapLockLine`, `iapLockSubscription`, `iapUpsertSubscription`), `purchase.go`, `notify.go`(`iapSweepLocked`, `iapSyncSubscription`, `iapApplyPurchaseState`, `iapSyncPurchase`), `ledger.go`, `migrate.go`

## 8. 지급 판정 규칙

### 8.1 판정 순서

스토어가 답한 거래(`current`, 구독이면 구독 1건의 지금 상태)를 `Check`로 본다. 앱이 보낸 값이 아니라 스토어의 답만 본다. 위에서부터 처음 걸리는 것이 결과다. 계정은 맨 뒤에 둔다: "다른 계정"은 구매 복원에서 구독을 넘겨받을 수 있는 경우라, 거래가 멀쩡한 것을 확인한 뒤에 판단한다.

| 순서 | 검사 | 걸리면 |
|---|---|---|
| 1 | 거래의 앱 ID(애플 번들 ID, 구글 패키지 이름)가 우리 앱과 같은가 | `422 iap_purchase_rejected` |
| 2 | 상품 ID가 `iap_products`에 있는가(더 팔지 않는 상품 포함) | `422 iap_unknown_product` |
| 3 | 환경이 `production`이거나 서버가 샌드박스를 허용하는가 | `422 iap_sandbox_not_allowed` |
| 4 | 환불·취소(`revoked`)가 아닌가 | `409 iap_purchase_refunded`. 알림을 놓쳤을 수 있으니 알림 처리와 같은 길(스토어에 다시 묻고 원장·구독 줄을 고침)로 반영한 뒤 답한다. 반영이 실패해도 409는 그대로 준다 |
| 5 | 결제가 끝났는가(`paid`) | 아니면 `202 pending`. 이 칸에는 결제 대기와, `inactive`인 한 번 사는 상품도 들어간다 |
| 6 | 거래의 계정 연결 값이 비었거나 이 유저의 값 중 하나(소문자 비교)인가 | 다르면 "다른 계정"(`wrongAccount`)으로 표시하고 계속 진행. 주인 확인에서 정한다 |

- 계정 연결 값이 빈 거래는 통과한다. 앱을 거치지 않은 구매(오퍼 코드, 스토어에서 직접 한 구독)는 값이 없고, 이때는 제출한 유저에게 붙인다
- 구독이 `inactive`(만료, 보류)이면 `paid`인 것처럼 바꿔 5번까지 본다. 기록은 하되 응답 `status`가 `inactive`다

### 8.2 "이 앱·이 계정의 거래인가"

- 앱: 1번(앱 ID). 애플 증거는 서명된 거래라 번들 ID가 다르면 증거 확인 단계에서 이미 `iap_purchase_rejected`다
- 계정: 6번과 주인 확인. 거래의 계정 연결 값은 우리가 유저마다 발급한 UUID와 대조한다. UUID 모양이 아닌 값(다른 앱이 넣은 값 등)은 빈 값처럼 다루며 원장의 `account_token` 칸에 넣지 않는다
- 샌드박스: 서버 스위치가 꺼져 있으면 거절하고, 켜면 받되 `env='sandbox'`로 남겨 매출에서 뺀다. 스위치를 끄면 전에 준 샌드박스 권한도 `/iap/me`에서 사라진다(읽을 때 거른다)

### 8.3 구독 제출

트랜잭션 안에서 순서대로(7.2의 잠금 순서):

1. 구독 단위 advisory lock A, 유저 줄 잠금
2. 구독 줄의 주인을 읽는다(B 잠금 + `FOR UPDATE`): `mine`(주인이 이 유저), `taken`(다른 유저가 주인), 없음, 주인 없음(`user_id IS NULL`)
3. `!mine`이고 (`taken` 또는 `wrongAccount`)이고 `restore=false`: `409 iap_other_account`
4. `mine`이면 응답 `status`를 `already`로. `!mine && taken`이면 소유자를 바꾼다(로그만 남김)
5. 고치기 전 줄을 읽고(`FOR UPDATE`) 구독 줄을 넣거나 고친다(스토어의 지금 상태로 덮어쓴다). 상태가 바뀐 순간에만 고지를 쓴다
6. 새로 지급한 구독이면(`!mine`, `restore=false`, `inactive`가 아님, `paid`) 결제 완료 고지(`purchase_done`)
7. 구글: 이 구독이 옛 구독을 대신한 것(`linked`)이면 옛 줄기를 `inactive`, `auto_renew=false`로 끝낸다(안 끝내면 한 구매로 두 줄이 권한을 준다)
8. 제출한 거래가 `paid`이면 원장에 넣는다. 처음 보는 거래이고 `mine`이고 `restore=false`이면 결제 완료 고지(갱신 결제)
9. `inactive`면 응답 `status`를 `inactive`로
10. 커밋 → 확인(confirm, 구독은 소비하지 않음)

### 8.4 한 번 사는 상품 제출

트랜잭션 안에서(유저 줄 잠금 후):

1. 원장에서 이 거래(`route`, 거래 키)의 주인을 읽는다
2. **주인 없는 거래**(줄은 있고 `user_id IS NULL`): 대상(`target`)도 `NULL`이면 한 번도 주지 않은 거래(결제한 계정이 탈퇴). 다시 내도 같은 답과 환불이다(→ 아래 "결제한 계정이 탈퇴"). 대상이 있으면 받은 뒤 탈퇴한 것이라 3으로
3. 줄이 있는데 주인이 다른 유저(또는 3으로 온 주인 없는 줄): `409 iap_other_account`(한 번 사는 상품은 계정을 옮기지 않는다)
4. 줄이 없고 결제한 지 오래됨(`purchased_at`이 `now - 5년 + 1일`보다 앞): `409 iap_too_old`. 보관 기간이 지나 지운 거래가 다시 온 경우를 막는다. 지급 기준은 시각이 없으면 오래된 것으로 본다
5. 줄이 없고 `wrongAccount`(결제한 뒤 제출하기 전에 계정을 바꿈): 거래의 계정 연결 값으로 결제한 계정(`grantee`)을 찾는다
   - 찾았으면: 결제한 계정에 넣는다(`grantee`). 확인(소비)까지 하고 `409 iap_other_account`(문구 키 `iap_granted_owner`)로 답한다. 그냥 거절하면 앱이 거래를 끝내 돈만 내고 못 받는다
   - UUID 모양이 아닌 값: 우리가 발급한 값이 아니다. 탈퇴로 보지 않고 남의 값으로 `409 iap_other_account`(환불하지 않는다)
   - UUID 모양인데 모르는 값: 결제한 계정이 탈퇴해 연결 값 줄도 지워졌다(→ 아래 "결제한 계정이 탈퇴")
6. 원장에 넣는다(`grantee` 앞으로). 못 넣었으면(그사이 누가 넣음) 주인을 다시 본다. 주인이 `grantee`와 다르면 `409 iap_other_account`. 같은데 그 줄이 `revoked`이면 `409 iap_purchase_refunded`. 아니면 `status = already`
7. 대상 정하기: [8.6](#86-대상-정하기). `grantee`가 제출한 유저가 아니면 앱이 보낸 `reservation`, `target`은 쓰지 않는다(그 계정의 의도만 본다)
8. 대상이 정해졌으면(`known`): 상한 판정(8.7). 처음 넣었거나 이번에 대상을 채웠고 `restore=false`이면 고지(줬으면 `purchase_done`, 상한을 넘었으면 `product_over_cap`)
9. 쓴 결제 의도를 지운다: 앱이 붙인 번호와 맞은 의도는 늘 지운다. 수량으로 찾은 의도는 처음 넣었거나 대상을 채운 거래일 때만(다시 낸 옛 거래가 다른 결제의 의도를 지우지 않게). 앱이 붙인 번호가 맞지 않았으면(결제보다 뒤에 남긴 번호) 두고 지우지 않는다
10. 커밋. 이어서 커밋 뒤 단계

커밋 뒤:
- 대상을 모르는 거래(`known=false`)는 확인·소비를 **하지 않는다**. 소비한 뒤 돌려보내면 앱이 거래를 끝내 돈만 받은 것이 된다. 소비하지 않으면 앱이 대상을 붙여 다시 낼 수 있고, 끝내 못 내면 서버가 2일 뒤 환불한다(구글 3일 자동 환불이 받친다). 응답은 `422 iap_target_missing`
- 그 밖에 스토어가 확인 안 한 `paid` 거래는 확인한다(`consume` = 상품의 `consume`). 성공하면 `confirmed_at`을 채운다
- 상한을 넘게 산 거래(`over_cap`)는 소비한 뒤 환불을 요청한다(구글만). 응답은 `200`에 `overCap: true`, `autoRefund`
- `grantee`가 제출한 유저가 아니면 `409 iap_other_account`(`iap_granted_owner`)

결제한 계정이 탈퇴(주인 없는 거래 처리):
- 주지 않는다. 원장에 주인 없이 남긴다(`user_id NULL`, `target NULL`). 기록 없이 거절하면 iOS는 거래를 끝내 돈만 나가고 남는 것이 없다
- 커밋 뒤 환불한다. 확인(소비)은 하지 않는다. 구글 환불이 실패해도 정기 대조가 2일 뒤 다시 환불하고, 그것도 안 되면 3일 자동 환불이 받친다
- 응답 `409 iap_owner_gone`. 문구 키: 환불하는 스토어가 아니면(애플) `iap_owner_apple`, 환불 요청이 성공하면 `iap_owner_refunded`, 실패하면 `iap_owner_later`

### 8.5 거래 키

원장의 `transaction_id`에 넣는 값.

| 거래 | 키 |
|---|---|
| 애플(모든 종류) | 거래 ID. 없으면 원 거래 ID |
| 구글 한 번 사는 상품 | 구매 토큰. 구글은 주문 ID를 유일 키로 쓰지 말라고 한다(프로모션 코드 구매는 주문 ID가 없다). 주문 번호(GPA.…)는 `order_id`에 따로 넣는다(거래 ID와 다를 때만) |
| 구글 구독 | 주문 ID. 갱신마다 구매 토큰은 그대로이고 주문 ID가 새로 생긴다. 주문 ID가 없으면 구매 토큰 |

구독의 `original_id`: 애플 원 거래 ID, 구글 구매 토큰.

### 8.6 대상 정하기

한 번 사는 상품 거래가 어느 대상의 구매인지(`Rules.TargetRequired`일 때)는 서버에 남긴 결제 의도로 찾는다. 스토어 값에 싣지 않는다(애플은 한 계정의 모든 구매에 같은 `appAccountToken`을 쓰라고 하고, 구글은 이 값을 계정 식별자로 본다).

원장에 넣을 때 `target`: 앱이 대상을 요구하면 `NULL`(모름), 아니면 `''`. 주인 없이 넣는 거래(탈퇴한 계정)는 `NULL`.

찾는 순서:

1. `reservation`: 앱이 결제 직전에 받아 제출에 붙인 번호. 이 유저의 줄이고 `created_at <= 결제 시각 + 1분`일 때만 쓴다(결제보다 먼저 남긴 것). 옛 거래를 지금 번호와 함께 내도 옛 거래가 지금 결제의 의도를 가져가지 않게
2. 번호가 없거나 맞지 않으면(알림이 먼저 온 경우, 번호를 잃은 경우, 늦게 끝난 결제): 이 유저의 `keep_until > now()`인 줄 중 결제 시각 72시간 전부터 결제 시각 + 1분 사이에 만든 것을 최근 순으로 20개까지 본다
   - 수량이 같은 것들이 있으면 그 묶음만, 없으면 전부를 한 묶음으로 본다
   - 묶음의 대상이 모두 같으면 가장 새것을 쓴다
   - 대상이 다른 의도가 섞여 있으면 **모른다**(두 기기에서 다른 대상을 동시에 결제). 알림이 정한 대상은 뒤에 바꾸지 않으므로 추측하지 않고 앱이 번호나 대상을 붙여 낼 때까지 둔다
3. 위 둘이 대상을 모르면 앱이 보낸 `target`(앱 밖에서 산 구매 등). 빈 값이면 모른다

정해지면 원장에 적는다: 이미 대상이 있으면(`NULL`이 아니면) 그대로 둔다. 비어 있을 때만 채운다(`filled`). `''`(대상 없는 앱)와 `NULL`(모름)을 구분한다.

### 8.7 상한 넘김

- 상한(`cap > 0`)은 두 겹으로 지킨다
  - 결제 전: 결제 중 예약(3.2)으로 두 기기가 동시에 상한을 넘게 사지 못하게 막는다
  - 결제 뒤: 그래도 넘은 거래는 `over_cap`으로 표시해 주지 않고 환불한다. 수량을 셀 때도 상한에서 한 번 더 자른다
- 판정(유저 줄 잠금 안에서): 그 거래의 대상이 정해졌을 때 `다른 거래의 수량 합 + 이 거래의 수량 > cap`이면 `over_cap = true`. 다른 거래 = 같은 유저, 같은 대상, `kind='product'`, `state='paid'`, `over_cap=false`, 이 거래가 아님, 환경 조건(샌드박스 허용 또는 `production`)
- 거래를 통째로 넘은 것으로 본다(묶음 상품의 일부만 인정하지 않는다)
- 한 번 true가 되면 false로 돌리지 않는다(앞선 거래가 나중에 환불돼도 이미 환불을 요청한 거래에 주지 않게)
- 환불된 거래가 되돌려지면(애플) 상한을 다시 판정한다. 환불된 동안 같은 대상을 또 샀으면 되돌린 거래가 넘은 거래가 된다(`product_over_cap` 고지)
- `cap = 0`이면 상한이 없다(예약, 넘김 환불을 하지 않는다)

### 8.8 환불(서버가 요청하는 것)

- 구글만 된다(`orders.refund`, 주문 ID 필요). 애플은 개발자가 환불할 수 없다(사용자가 애플에 요청). 고지가 그것을 안내한다
- 대상: 상한을 넘은 거래, 대상을 끝내 모르는 거래(2일 뒤), 주인 없는 거래(제출 때 이미 시도했으니 기다리지 않음)
- 이미 요청했으면(`refund_requested_at`이 있으면) 다시 요청하지 않고 성공으로 본다
- 주문 ID가 없으면(프로모션 코드 등) 요청할 수 없다. `refund_attempts`를 20으로 올려 대조에서 빼고 운영자가 처리한다
- 24시간 상한: 최근 24시간에 `refund_requested_at`이 있는 줄 수가 상한(기본 20, 환경 변수로 변경, 0이면 환불하지 않고 세기만 함)이면 요청하지 않는다. 세지 못해도 요청하지 않는다. 이때 시도 횟수를 쓰지 않는다
- 실패하면 시도 횟수를 올리고 정기 대조가 다시 한다. 간격은 `refund_attempts`가 0이면 바로, 아니면 `updated_at`에서 `min(1분 × 2^attempts, 6시간)` 뒤. 20번을 넘으면 그만둔다
- 스토어가 한도(429)에 걸린 것은 이 거래의 실패가 아니라 시도 횟수를 쓰지 않는다

근거: `purchase.go`, `store.go`, `iap/check.go`, `iap/apple.go`, `iap/google.go`

### 8.9 스토어 거래를 "지급 가능한 상태"로 바꾸는 규칙(어댑터)

스토어의 답을 우리 `state`(`paid`, `pending`, `inactive`, `revoked`)로 줄이는 규칙. 이것이 8.1의 5번과 가족 공유를 정한다.

애플

- 환경: `Production`이 아니면 모두 샌드박스(모르는 값은 매출에서 빠지는 쪽)
- 기본 `paid`. `revocationDate`가 있으면 `revoked`
- **가족 공유**: 소모성(`Consumable`)이 아닌 거래는 `inAppOwnershipType`이 `PURCHASED`이거나 비어 있을 때만 본인 것으로 본다. `FAMILY_SHARED`(가족이 산 것을 나눠 받음), `ASSIGNED`(멀티시트), 그 밖의 모르는 값은 `inactive`로 두고 지급하지 않는다. 소모성은 가족 공유가 되지 않아 소유 유형을 보지 않는다(모르는 값 때문에 돈을 낸 사람이 못 받고 재전송만 되풀이되는 일이 없게)
- 구독 상태: 구독 상태 조회 답의 줄기 중 물어본 원 거래 ID의 것을 고른다. 상태 `Active`, `GracePeriod`만 `paid`, `Revoked`는 `revoked`, 그 밖은 `inactive`. 거래 쪽이 `revoked`이면 `revoked`가 이긴다. 상태가 `paid`여도 소유 유형 검사에 걸리면 `inactive`로 다시 낮춘다
- `autoRenew`: 갱신 정보의 `autoRenewStatus`가 켜짐일 때. `graceUntil`: 갱신 정보의 유예 만료 시각
- `billingRetry`: 구독 상태가 `BillingRetry`(3)일 때만 true. 유예(4)에도 애플은 결제를 재시도하지만 권한이 있어 true로 두지 않는다
- `nextProductId`: 갱신 정보의 `autoRenewProductId`가 지금 상품과 다르고 자동 갱신이 켜져 있을 때 그 값(DB `next_product_id`, 012). 같은 그룹에서 요금제를 바꾸면 애플은 지금 구독을 두고 다음 갱신부터 바꾼다. 그동안 거래와 상품 ID는 옛 것이다. 구글은 미뤄진 새 요금제를 별도 항목으로 주고 그 항목을 지금 구독으로 읽어 이 값을 쓰지 않는다
- `offerKind`: 거래의 `offerDiscountType`이 `FREE_TRIAL`이면 `free_trial`, 아니면 `offerType` 1은 `intro_price`, 그 밖의 0이 아닌 값(프로모션 오퍼 2, 오퍼 코드 3, 윈백 4)은 `promotion`. 혜택이 없으면 빈 값
- `priceChange`: 갱신 정보의 `priceIncreaseStatus`가 없으면 빈 값, 0은 `pending`, 1은 `agreed`. 알림 `PRICE_INCREASE`(부가 종류 `PENDING`, `ACCEPTED`)는 다른 알림처럼 "다시 물어보라"는 신호일 뿐이고 값은 다시 물은 답에서 읽는다
- 확인(confirm)은 서버가 할 일이 없다(앱이 거래를 끝낸다). `acknowledged`는 항상 true

구글

- 구독 상태: `ACTIVE`, `IN_GRACE_PERIOD`, `CANCELED`(해지했지만 기간이 남음)는 `paid`, `PENDING`은 `pending`, 그 밖은 `inactive`. 유예 중이면 `graceUntil` = 만료 시각(구글이 유예 동안 만료 시각을 늘려 준다)
- `billingRetry`: 구독 상태가 `ON_HOLD`(계정 보류)일 때 true. 상태는 `inactive`다. 일시정지(`PAUSED`)는 재시도가 아니다
- `offerKind`: 구독 항목의 `offerPhase`가 `freeTrial`이면 `free_trial`, `introductoryPrice`면 `intro_price`. 그 밖에 `signupPromotion`이 있으면 `promotion`. 기본 가격 단계면 빈 값
- `priceChange`: 자동 갱신 요금제의 `priceStepUpConsentDetails.state`(`PENDING` → `pending`, `CONFIRMED` → `agreed`)를 먼저 보고, 없으면 `priceChangeDetails`를 본다(모드 `PRICE_INCREASE`의 `OUTSTANDING` → `pending`, `CONFIRMED` → `agreed`, 모드 `OPT_OUT_PRICE_INCREASE`의 `OUTSTANDING`·`CONFIRMED` → `notified`. `APPLIED`, `CANCELED`, `PRICE_DECREASE`는 기록하지 않는다). 기한은 `consentDeadlineTime`, 없으면 `expectedNewPriceChargeTime`
- 한 번 사는 상품 `purchaseState`: `PURCHASED` → `paid`, `PENDING` → `pending`, `CANCELLED` → `revoked`, 그 밖은 `inactive`. 상품 줄 항목이 정확히 1개여야 한다
- 테스트 구매(`testPurchase`)는 샌드박스. 그 밖은 운영
- 소비된 한 번 사는 상품(`CONSUMPTION_STATE_CONSUMED`)은 확인을 마친 것으로 본다(이미 소비한 구매에 확인을 다시 요청하면 구글이 400으로 거절)
- 수량 구매: `quantity > 1`이면 받지 않는다(1칸 값만 주지 않게). 소비하지 않으므로 구글이 3일 뒤 환불한다
- 구독 알림에서 구글은 환불 알림(`voided`)을 환불의 근거로 본다([9장](#9-알림-처리와-정기-대조))

## 9. 알림 처리와 정기 대조

### 9.1 알림 한 건 처리

대상: `result IN ('received','failed')`이고 받은 지 30일 안이며 (처리한 적이 없거나 마지막 처리가 `1분 × 2^min(attempts,10)` 전) 인 알림을 오래된 것부터 100건. 처리 결과는 `processed`, `ignored`, `failed`로 남기고 `attempts`를 올린다. 패닉·예외는 `failed`로 남겨 다른 알림을 막지 않게 한다.

| 알림 | 처리 |
|---|---|
| 다시 물어볼 거래(`target_id`)가 없음 | `ignored` |
| 그 route의 스토어가 꺼져 있음 | `failed` |
| 구글 환불·취소(`kind`가 `voided/`로 시작) | 인증을 통과한 알림이 환불의 근거다. 조회 결과로 판단하지 않는다(구글 구매 조회가 환불을 보장하지 않고 오래된 토큰은 조회되지 않는다). `target_id`와 `order_id`를 거래 키로 환불을 원장에 반영한다. 한 번 사는 상품이 원장에 없으면(제출 전 환불) `failed`로 두고 다시 시도한다. 그래야 늦게 온 제출이 조회만 믿고 열지 못한다. 구독이면 구독 상태도 스토어의 답으로 맞춘다 |
| 구독 알림 | 구독 1건을 스토어에 다시 묻고 구독 줄을 맞춘 뒤, 최신 거래도 맞춘다 |
| 그 밖 | 거래를 다시 묻고 원장의 환불 상태를 맞춘다. 한 번 사는 상품이 원장에 없으면(알림이 먼저 옴) 계정 연결 값으로 주인을 찾아 지급한다 |

구독 맞추기: 줄이 있으면 상태만 고치고 주인은 그대로다(주인은 우리 테이블이 정한다. 스토어의 계정 연결 값은 옮긴 뒤에도 옛 값이다). 줄이 없으면 계정 연결 값으로, 없으면 이 구독이 대신한 옛 줄기의 주인으로 주인을 찾아 만들고, 못 찾으면 만들지 않는다("앱이 제출하면 연결됨"). 스토어에 없으면 권한 없음(`inactive`)으로 확정하고(구글은 만료 60일 뒤 더 알려 주지 않는다) `paid`였으면 만료 고지. 결제 대기면 "방금 확인했다"만 남긴다(`updated_at`). 받지 않는 거래(다른 앱, 모르는 상품, 샌드박스 스위치 꺼짐)도 같다(대조가 이 줄만 되풀이하지 않게).

환불 반영(`iapApplyPurchaseState`): 거래의 주인을 읽고 유저 줄을 잠근 뒤(주인이 없으면 잠그지 않음) `paid` → `revoked`로(고지 포함) 또는 `revoked` → `paid`로(애플만) 바꾼다. 애플의 환불 비율이 적힌 것과 다르면 `paid`로 되돌렸다가 다시 `revoked`로 적는다(이벤트 `purchase`, `refund`가 다시 나간다. 고지는 거래마다 한 번). 구글은 환불 되돌림을 반영하지 않는다: 구글 조회는 "지금 유효한가"만 알려 줘서 환불 알림으로 표시한 줄을 다음 조회가 되살리기 때문이다.

### 9.2 정기 대조

서버가 여러 대여도 정기 처리 락(7.1)을 잡은 한 대만 돈다. 1분마다, 알림이 오면 바로.

1. 스토어 확인을 못 마친 거래: `confirmed_at IS NULL`, `state='paid'`, 만든 지 1분~4일, 대상을 모르는 한 번 사는 상품(`target IS NULL`)은 뺀다. 이미 확인됐으면(소비해야 하는 구글 상품은 소비까지) 기록만, 아니면 확인하고 기록한다
2. 스토어 목록으로 빠진 알림·환불 메우기(애플 알림 이력, 구글 무효 구매 30일). 6시간마다, 실패하면 15분 뒤(선택)
3. 밀린 알림 처리(9.1)
4. 상한을 넘은 거래의 환불 재요청, 대상을 끝내 모르는 거래(2일 뒤, 3일 안)와 주인 없는 거래의 환불(구글만)
5. 구독 다시 묻기: 유효한데 만료(유예 중이면 유예 끝)가 5분 안이고 마지막 갱신이 10분 전인 것, `inactive`인데 만료 60일 안이고 마지막 갱신이 24시간 전인 것, `paid` 또는 `revoked`인데 만료 전이고 마지막 갱신이 24시간 전인 것(놓친 환불·되돌림을 잡으려고)
6. 연 구독 갱신 예정 고지(선택, 6시간마다)

7. 회계 장부 채우기(선택): 빠진 분개, 10분마다 끝난 달의 수익 인식과 완전성 점검, 하루에 한 번 보관 기간이 지난 분개와 정산 보고서 삭제. 실패해도 1~6번의 결과에 영향이 없다

실패한 환불 재시도 간격은 8.8, 실패한 알림 재시도 간격은 9.1. 단계마다 마감 시각을 두는 것, 스토어 한도(429)로 쉬기, 경보, 알림 연결 시험, 장부는 운영 기능이라 규격의 필수가 아니다.

근거: `notify.go`, `store.go`(`iapPendingNotifications`, `iapUnconfirmedPurchases`, `iapDueSubscriptions`, `iapUngrantedToRefund`)

## 10. 고지(알림함) 기록

고지는 "상태가 바뀐 순간"에 한 번 쓴다. 고칠 줄의 이전 값을 먼저 읽고(`FOR UPDATE`) 새 값과 견준다. 상태를 바꾸는 같은 트랜잭션(또는 같은 SQL 문)에서 쓴다. 주인이 없으면(`user_id` 0) 쓰지 않는다.

| `kind` | `template` | `dedupe_key` | 언제 |
|---|---|---|---|
| `purchase_done` | `T3` | `purchase_done:<route>:<거래 키>` | 새로 지급한 구독, 구독의 처음 보는 갱신 거래, 줬을 때의 한 번 사는 상품 |
| `billing_retry` | `T16` | `billing_retry:<route>:<original_id>:<만료 시각>` | 결제 재시도 중이 새로 시작됨(`inactive`이고 `billing_retry`가 false에서 true). 재시도 기간 하나(같은 만료 시각)에 한 번이다. 이때 만료(`expired`)는 쓰지 않는다. 같은 권한의 다른 유효한 구독이 있으면 쓰지 않는다. `params.expiresAt` |
| `payment_failed` | `T7` | `payment_failed:<route>:<original_id>:<유예 끝 시각>` | 유예가 새로 시작됨(유예 끝 시각이 전과 다름) |
| `expired` | `T8` | `expired:<route>:<original_id>:<만료 시각>` | `paid`였는데 `inactive`가 됨(재시도가 아닐 때). 또는 결제 재시도 중이던 구독이 재시도 없이 `inactive`가 됨(재시도가 끝나 구독이 끝남). 방금 환불을 알렸거나(하루 안), 같은 권한의 다른 유효한 구독이 있으면 쓰지 않는다 |
| `cancel_scheduled` | `T10` | `cancel_scheduled:<route>:<original_id>:<만료 시각>` | 자동 갱신이 켜져 있다가 꺼졌고 이용 기간이 남음 |
| `subscription_refunded` | `T9` | `subscription_refunded:<route>:<original_id>:<거래 번호 또는 만료 시각>` | 구독이 `revoked`가 됨. 거래마다 한 번 |
| `product_refunded` | `T9` | `product_refunded:<route>:<거래 키>` | 한 번 사는 상품이 `revoked`가 됨. 상한을 넘게 산 거래는 쓰지 않는다(넘김 고지로 알렸다) |
| `renewal_upcoming` | `T4` | `renewal_upcoming:<route>:<original_id>:<만료 시각>` | 연 구독, 이용 중, 자동 갱신 켜짐, 유예 아님, 만료가 앞으로 N일(기본 14, 2~60) 안. 월 구독과 주기를 모르는 요금제는 안 쓴다 |
| `product_over_cap` | `T15` | `product_over_cap:<route>:<거래 키>` | 상한을 넘게 사서 주지 않고 환불. `params.autoRefund`는 처음 `false`, 서버가 환불을 요청하면 `true`로 고친다 |

- 시각 표기는 UTC 초 단위 RFC 3339(`2026-12-10T01:02:03Z`). SQL 쪽 표기(`YYYY-MM-DD"T"HH24:MI:SS"Z"`)와 같아야 같은 일이 한 줄로 모인다
- 환불은 `iapRevokePurchase`가 상태 변경과 같은 SQL 문에서 쓴다. 구독이 하루 안에 같은 구독의 환불을 이미 알렸으면 쓰지 않는다
- `params`: 공통 `route`, `productId`, `kind`. 구독은 `expiresAt`, 한 번 사는 상품은 `units`와 `target`(환불 고지의 `units`는 잠긴 수량). 일부만 환불됐으면 `refundMilliPercent`. `purchase_done`은 결제 시각 `purchasedAt`(구글 구독의 주문 조회가 실패하면 없다. 그때 앱은 `createdAt`을 쓴다). 대상을 몰라 주지 않은 거래의 환불 고지에는 `opened: false`. 금액은 두지 않는다

근거: `notices.go`, `store.go`(`iapRevokePurchase`)

## 11. 구현 간 차이

열린 PR #39(Java판: 가족 공유 구독 방어, 환불 주문 ID)가 1번과 5번을 다루는 것으로 제목에 나와 있다. 내용은 읽지 않았다.

Go판과 Java판(`java/`)을 코드로 견줬다. 실행해서 확인한 것이 아니다(Java 시험도 돌려 보지 않았다). 같은 것: 경로, 요청·응답 JSON, 상태 코드와 오류 코드, 잠금 순서와 키 문자열(A, B, `iapkit.sweep`, `iapkit.migrate`), 트랜잭션 제한 시간, `set_config`, 결제 의도·상한 넘김·탈퇴한 계정·다른 계정이 결제한 거래·대상 모름의 처리, 알림 응답 코드.

| # | 차이 | Go | Java | 영향 |
|---|---|---|---|---|
| 1 | 애플 구독의 가족 공유 재확인 | `Subscription`에서 상태를 `paid`로 만든 뒤 소유 유형을 한 번 더 보고 `inactive`로 낮춘다(`iap/apple.go`) | `fromApple`에서만 소유 유형을 본다. `subscription()`이 `appleStatus`로 상태를 다시 정하면서 `Active`이면 `PAID`로 덮어쓴다. 소유 유형 재확인이 없다(`AppleIapStore.java`) | 읽어서 본 것: 가족 공유로 받은 구독이 상태 `Active`이면 Java판은 지급할 수 있다. 시험은 `fromApple`만 본다(`AppleOwnershipTest`). 실행해 확인하지 못했다 |
| 2 | 구매 내역, 사업자 정보, 운영자 경로 | 있음(`GET /iap/purchases`, `seller`, `/admin/iap/*`) | 같다 | 줄의 시각은 초 단위 UTC다(Go판은 마이크로초와 DB 연결의 시간대). `purchases`의 `next.at`은 마이크로초까지 준다 |
| 3 | 새 알림이 오면 정기 처리를 깨움 | 깨운다 | 같다. 새 알림(연결 확인용 제외)이 저장되면 그 서버의 정기 처리를 바로 돌린다. 첫 실행도 켜자마자다 | 없음 |
| 4 | 정기 대조의 범위 | 단계별 마감, 스토어 한도(429) 쉬기, 스토어 목록으로 빠진 알림·환불 메우기, 갱신 예정 고지, 보관 기간 지난 기록 삭제, 경보, 알림 연결 시험, 알림 침묵 감지 | 같은 항목이 모두 있다. 남은 차이: 단계 마감은 항목 사이에서만 확인하고 진행 중인 스토어 호출은 끊지 않는다(호출마다 6번의 15초 제한은 있다). 거절한 알림 요청의 로그를 1분에 몇 줄로 줄이는 제한이 없다. 장부 단계(16번)는 없다. 스토어 밖 결제 단계는 있다(19번, PG 정산 대사는 제외) | 한 바퀴가 마감보다 최대 호출 한 번만큼 길어질 수 있다. 서명이 틀린 알림이 몰리면 로그가 요청마다 한 줄씩 쌓인다 |
| 5 | 환불 재요청의 주문 ID | 대조 때 구매 토큰으로 스토어에 다시 물어 주문 ID를 받는다 | 원장의 `coalesce(order_id, transaction_id)`를 쓴다. `order_id`가 비어 있으면(주문 번호를 못 받은 줄, 005 이전 줄) 구매 토큰을 주문 ID로 쓴다 | 읽어서 본 것: 그런 줄의 환불 요청이 실패를 되풀이할 수 있다(20번에서 그만둠). 실행 안 해 봄 |
| 6 | 스토어 호출 제한 시간 | 요청마다 15초, 확인·환불은 요청 취소와 떼어 따로 15초 | 같다(15초, 목록 조회는 30초). 호출을 별도 스레드에서 돌리고 부른 쪽이 제한 시간까지만 기다린다. 확인·환불·연장은 부른 스레드의 인터럽트와 떼어 둔다 | 제한 시간을 넘긴 호출은 소켓을 읽는 중이면 어댑터의 연결·읽기 제한 시간까지 뒤에서 계속될 수 있다 |
| 7 | 길이 제한의 단위 | `proof` 16384, `target` 64를 바이트로 센다(Go `len`) | 문자 수로 센다(`String.length()`, UTF-16 단위) | 한글 등 여러 바이트 문자가 든 값이 경계에서 다르게 판정된다 |
| 8 | 요청 JSON 해석 | `encoding/json`. 숫자 칸에 `1.0`은 거절 | Jackson. `1.0`을 받는다(Java README) | 형식이 느슨하다 |
| 9 | 계정 연결 값의 UUID 판정 | 원장에 넣을 때는 정규식, 주인 찾기·거절 판정(`iapTokenOwner`, `iapSubmit`)은 `uuid.Parse`(중괄호, `urn:uuid:`, 대시 없는 32자리도 받음) | 모두 정규식(대시 있는 36자) | 다른 모양의 UUID를 주는 스토어 값에서 다르게 판정될 수 있다. 스토어가 그런 값을 주는지는 확인 못 함 |
| 10 | 인증 실패 응답 | 앱의 인증 함수가 응답을 쓴다 | `IapUserResolver`(UUID 앱은 `IapUserIdResolver`)가 비면 키트가 `401 unauthorized`를 쓴다 | 오류 본문 모양이 앱 코드에 달려 있다(Go) |
| 11 | 경로가 없을 때 | 표준 라이브러리 라우터의 `404`(본문 문자열) | 스프링 `404`(빈 본문) 또는 알림 경로는 빈 `404` | 앱은 상태 코드만 본다 |
| 12 | 운영 설정 | 환경 변수 `IAP_*` | 스프링 설정 `iapkit.*` | 이름이 다르다 |
| 13 | 사용자 번호가 UUID인 앱(이슈 #6, #45) | `Users{IDType: "UUID"}`, `Kit.AuthID`. 내부 `userID`는 정수·UUID·없음 세 종류, 인자는 `any`. 정수 번호는 0도 정상 번호 | `iapkit.users.id-type=UUID`, `IapUserIdResolver`(`Optional<?>`). 내부 번호는 `Long`·`UUID`, 없음은 `null`. 앱이 부르는 `lockUser`·`units`·`entitlements`는 `long` 인자(기존)와 `Object` 인자(`Long`, `UUID`, UUID 글자) 둘 다 있다 | 같은 테이블 모양(`user_id`가 `uuid`), 같은 기록, 같은 HTTP 규격이라 서로의 DB에 붙는다. 번호 종류가 설정과 다르면 둘 다 거절한다(Go는 500, Java는 `IllegalArgumentException`과 HTTP 500). 다른 점: 기본(BIGINT)에서 Java는 거래를 넣을 때 번호 0을 "주인 없음"으로 다루는 예전 SQL을 그대로 둔다(Go는 0도 번호). UUID 설정은 NULL을 그대로 쓴다. Java는 `Integer`·`Short`도 정수 번호로 받는다 |
| 14 | 구독 예외 상황 칸(006, 이슈 #49) | `billing_retry`, `offer_kind`, `price_change`, `price_change_deadline`을 애플·구글 어댑터가 읽어 구독 줄과 거래 줄에 남긴다. 결제 수단 확인 고지(`T16`), 재시도 뒤 만료 고지, 통계 두 값(`priceIncreasePending`, `billingRetrySubscriptions`)을 쓴다 | Go판과 같은 규칙으로 같은 칸을 채운다(`AppleIapStore`, `GoogleIapStore`, `IapNotices`, `IapBacklog`). 시험은 `EdgeCasesTest`, `EdgeAdaptersTest`가 Go `edge_test.go`, `iap/edge_test.go`의 사례를 옮겼다 | 같은 DB를 쓰는 두 구현의 결과가 같다. 다른 점은 두 가지다. 애플의 구독 상태 조회 전체(`subscription()`)는 라이브러리 클라이언트가 필요해 시험하지 못하고, 그 안의 갱신 정보 읽기(`applyRenewal`)만 시험한다. 구글 가격 변경 기한 시각을 읽지 못하면 Go는 zero, Java는 `null`(둘 다 NULL로 저장). 스토어 응답 모양은 Go판과 마찬가지로 실제로 확인하지 못했다(코드의 `확인 필요:` 주석) |
| 15 | 구독 기간 연장(008) | `POST /admin/iap/extend`, `iap.Extender`(애플 갱신일 연장, 구글 `subscriptionsv2.defer`) | 있음(`IapExtend`, `IapExtender`). 요청·응답·`iap_extensions` 기록은 같다. 다른 점: 스토어가 한도로 쉬는 중이면 부르지 않고 시도 횟수를 쓰지 않는다(Go판은 시도 횟수를 쓴다). 실제 애플·구글 호출은 시험하지 못했다 | 없음 |
| 17 | 운영자 지급(014) | `POST /admin/iap/users/{id}/grants`, `POST /admin/iap/grants/{id}/revoke`, `GET /admin/iap/grants`, `/iap/me`의 `grants` | 같다. 지급 경로 셋, `/iap/me`의 `grants`, `GET /admin/iap/users/{id}`의 `grants`를 Java판도 낸다. `granted_by`·`revoked_by`는 Go판의 `Kit.AdminName`처럼 `IapAdminName` 빈이 준 이름이다(없으면 `admin`). 지급·회수 이벤트의 요청 ID는 Go판처럼 실린다(18행) | 없음 |
| 18 | 권한 변경 이벤트(015, 016, 018) | 넣기(트리거), `Kit.Events`, `Kit.UserDeleted`, 만료(정기 대조), 정리(`Kit.EventKeep`), 웹훅(`Kit.Webhooks`, `Kit.ResendWebhook`, 운영자 경로 둘), `EventPublisher`·`Kit.RunPublisher`, 요청 ID(2.6, `TagTx`) | 같다. 넣기(트리거), 만료·정리(정기 작업이 같은 DB 함수를 부른다, 보존 기간은 `iapkit.events.keep`)는 물론, 꺼내 가기 `IapEvents#events`(`Kit.Events`), `IapEvents#userDeleted`(`Kit.UserDeleted`), 웹훅 `iapkit.webhooks[]`(`IapWebhooks`, 같은 헤더·서명·재시도 간격·포기 기록·경보, 운영자 경로 `GET /admin/iap/webhooks`와 `POST /admin/iap/webhooks/failed/{id}/resend`), 출구 `IapEventPublisher`와 `IapPublishers#run`(`Kit.RunPublisher`), 요청 ID(필터 `IapRequestIdFilter`, `IapRequestId#tag`가 `TagTx`)를 모두 낸다. 차이: 이벤트를 꺼내는 HTTP 경로는 없다(앱이 `IapEvents`로 만든다. Go 단독 서버의 `GET /v1/events`에 해당하는 것은 Java에 없다), 웹훅·출구는 정기 대조(1분)가 아니라 받는 곳마다 따로 도는 스레드(1초)가 보낸다. Kafka 출구는 Java판도 별도 Gradle 모듈 `iapkit-kafka`(`IapKafkaPublisher`, `kafka-clients`)가 낸다. 메시지 키·값·헤더와 `acks=all`·멱등 생산자가 같다 | Java판 앱도 Go판과 같게 이벤트를 꺼내 가고 웹훅으로 받을 수 있다. 같은 DB를 Go판과 함께 쓰면 받는 곳 이름이 겹치지 않게 한다(잠금과 커서가 같은 테이블이다) |
| 19 | 스토어 밖 결제(019, 16장) | 일반 결제, 빌링키·공급자 구독, 운영자 경로, 어댑터 일곱(토스, PortOne, Stripe, PayPal, 나이스페이, 이니시스, KCP), PG 정산 대사, 외부 구매 보고(16.20, 16.21) | 일반 결제, 빌링키·공급자 구독, 운영자 경로가 같은 테이블·멱등 키·잠금 이름·빌링키 암호화로 있다. 어댑터 일곱이 같은 환경 변수로 켜지고(`iapkit.{공급자}.*`도 된다), 앱이 `PaymentProvider` 빈을 직접 줄 수도 있다. PG 정산 대사는 토스, Stripe, PayPal을 키트가 하고 그 밖은 `IapSettler` 빈으로 한다(16행). 외부 구매 보고(16.20, 16.21)가 같은 테이블·본문 형식·경로·환경 변수로 있다(가짜 서버 시험만) | 두 판 모두 실제 PG 계정으로 확인하지 않았다 |
| 16 | 회계 장부와 정산 대사(009, 010) | 정기 대조의 장부 단계, `/admin/iap/ledger/*`, `/admin/iap/recon/*`, `WithAccounting`, `Kit.AdminName` | 있음(`IapBooks`, `IapAccounting` 빈, `IapAdminName` 빈). 분개 키, 계정, 금액과 끝수, 응답 JSON, 오류 코드, advisory lock은 같다. Go 시험의 사례와 기대 값을 옮겨 확인했다. 다른 점: 장부·대사 응답의 시각은 초 단위 UTC다(Go판은 나노초까지 낼 수 있다). PG 정산 대사는 앱이 `IapSettler` 빈을 만든다(Java판 어댑터는 정산 조회를 내지 않는다). | 같은 DB를 두 구현이 함께 쓸 수 있게 키와 잠금을 맞췄다. 같은 거래 600건을 두 구현에 넣어 환불·되돌림·월 마감까지 거친 분개 줄이 모두 같음을 확인했다(2026-12-23). 두 프로세스를 동시에 띄워 보지는 않았다 |

### Java판이 README에서 직접 밝힌 것(위 표와 겹치지 않는 것)

- 사용자 줄이 없으면 `lockUser`가 예외를 던지고 `404`(Go는 줄 없음 오류 → `404`로 같은 결과)
- 정기 대조는 순차 처리이고 단계 마감은 항목 사이에서만 확인한다
- 지급 이벤트(콜백)는 만들지 않았다(Go도 없다)

## 12. 확인하지 못한 것

- 이 문서의 모든 항목은 코드를 읽어 적었다. Go 시험(DB 필요)과 Java 시험은 이번에 돌리지 않았다
- 애플·구글 실제 스토어의 응답 모양. 어댑터 규칙은 코드에 적힌 대로 옮겼다
- 규격의 필수와 선택을 나눈 것(3장 표, 9.2의 2·6번, 운영 기능)은 문서를 쓰는 쪽의 판단이다. 이슈 #21에서 정해야 한다
- A, B 두 구독 단위 잠금 키가 서로 다른 것이 의도인지: 코드의 주석은 둘의 역할을 각각 적고 있으나 둘이 다르다는 점을 따로 설명하지 않는다
- Java판이 Go 프로세스와 섞여 같은 DB에서 도는 경우(Java README도 시험하지 않았다고 적었다)
- 회계 장부와 정산 대사(5.10, 5.11, 2026-12-12): 실제 스토어 정산 파일로 확인하지 못했다(출시 전). 구글 Earnings의 `Tax`·`Google fee` 부호와 날짜 시간대, 환불이 잡히는 달, 애플 반품 줄의 부호와 꼬리 줄, 회계 달력의 시간대, `Vendor Identifier`가 상품 ID와 같은지. 구글 계정 보류 뒤 `expiryTime`, 애플 갱신일 연장이 그 거래의 `expiresDate`를 바꾸는지. 앱 역할을 소유자와 나눈 배포에서의 권한(시험 DB 사용자가 슈퍼유저였다)

## 13. 운영 지표

키트가 밖으로 내는 숫자(이슈 #52). 키트는 특정 지표 라이브러리를 쓰지 않는다. 필수는 아니고 운영 기능이다(Go판과 Java판에 있다).

- Go: `Kit.Metrics`(`iapkit.Metrics` 인터페이스: `Inc`, `Observe`, `Gauge`)를 앱이 채운다. nil이면 아무 일도 하지 않는다. `go.mod`에 의존성이 늘지 않는다
- Java: 앱에 Micrometer `MeterRegistry` 빈이 있을 때만 같은 이름으로 낸다(Micrometer는 선택 의존성). 앱이 `IapMetrics` 빈을 직접 주면 그것을 쓴다
- 지급 판정의 흐름과 트랜잭션 경계는 그대로다. 지표는 판정이 끝난 뒤(제출), 경로 처리가 끝난 뒤(알림 수신), 알림 한 건 처리가 끝난 뒤, 밀린 일을 센 뒤에만 낸다. 받는 쪽의 패닉·예외는 삼킨다
- 정기 대조의 지표(알림 처리 결과, 처리 대기 수)는 대조 잠금(`iapkit.sweep`)을 쥔 채 불린다. 지급 판정의 잠금(유저 줄, 구독 단위)은 아니다. 받는 쪽이 느리면 대조가 늦어질 수 있으니 받는 쪽은 바로 돌아와야 한다

이름은 Go(Prometheus 글 형식 기준)로 적는다. Micrometer 이름은 밑줄을 점으로 바꾸고 `_total`, `_seconds`를 뗀 것이다(예: `iapkit_verify_requests_total`은 `iapkit.verify.requests`). Prometheus 레지스트리를 쓰면 Java도 Go와 같은 글자로 나온다.

| 이름 | 종류 | 라벨 | 뜻 |
|---|---|---|---|
| `iapkit_verify_requests_total` | 세는 값 | `route`, `result` | 구매 제출(`POST /iap/purchases`) 요청 수. `result`는 `ok`(200), `pending`(202, 결제 대기), `failed`(오류 응답) |
| `iapkit_verify_failures_total` | 세는 값 | `route`, `reason` | 실패한 제출 수. `reason`은 응답의 오류 코드(`iap_unknown_product`, `iap_purchase_not_found`, `iap_store_unavailable`, `unauthorized`, `internal_error` 등) |
| `iapkit_verify_duration_seconds` | 걸린 시간 | `route`, `result` | 제출 요청이 처음부터 응답까지 걸린 시간(스토어 조회 포함). Go는 `_count`와 `_sum`을 내는 것이 최소 약속이다 |
| `iapkit_notifications_received_total` | 세는 값 | `route`, `result` | 알림 요청 수. `result`는 `accepted`(새로 저장), `duplicate`(이미 받음), `test`(연결 확인용), `rejected`(받지 않음) |
| `iapkit_notifications_rejected_total` | 세는 값 | `route`, `reason` | 받지 않은 알림 수. `reason`은 `auth`, `otherApp`, `malformed`, `unverified`(`/admin/iap/stats`의 `rejected`와 같은 분류) |
| `iapkit_notifications_processed_total` | 세는 값 | `route`, `result` | 정기 대조가 알림 한 건을 처리한 결과. `processed`, `ignored`, `failed`. 스토어 한도(429)로 건너뛴 것과 대조 마감으로 끊긴 것은 세지 않는다 |
| `iapkit_notification_retries_total` | 세는 값 | `route` | 처리에 실패해 다시 시도하게 남긴 알림 수(`failed`로 끝난 처리 한 번이 한 번의 재시도 예약이다). 다시 시도해 성공하면 `processed`에 센다 |
| `iapkit_notifications_pending` | 지금 값 | 없음 | 받았지만 아직 처리하지 않은 알림 수(`result='received'`) |
| `iapkit_notifications_failed` | 지금 값 | 없음 | 처리에 실패해 다시 시도를 기다리는 알림 수(30일 안) |
| `iapkit_purchases_unconfirmed` | 지금 값 | 없음 | 스토어 확인(acknowledge, consume)을 못 마친 거래 수 |
| `iapkit_oldest_pending_notification_age_seconds` | 지금 값 | 없음 | 처리하지 못한 알림 중 가장 오래된 것의 나이(초). 없으면 0 |
| `iapkit_oldest_unconfirmed_purchase_age_seconds` | 지금 값 | 없음 | 확인 못 한 거래 중 가장 오래된 것의 나이(초). 없으면 0. 구글은 3일 안에 확인하지 않으면 환불한다 |

- `route`는 `apple`, `google`. 경로를 읽기 전에 거절된 제출(인증 실패, 본문 오류)과 모르는 경로 값은 `unknown`이다(라벨 수가 요청 값으로 늘지 않게)
- 지금 값(gauge)은 정기 대조 한 바퀴(1분)마다 갱신한다. 서버가 여러 대면 대조를 잡은 한 대만 낸다. 그 값은 DB에서 센 것이라 서버마다 같다
- 세는 값은 그 서버 프로세스의 것이다. 다시 켜면 0부터이고, 서버가 여러 대면 합쳐서 본다
- 지표는 `/admin/iap/stats`와 같은 일을 센다. stats는 그 순간의 DB 숫자(JSON), 지표는 시간에 따른 변화를 보려는 것이다
- Java판은 `iapkit.oldest.*.age`에 단위 `seconds`를 붙여, Prometheus 이름 끝에 `_seconds`가 나오게 한다

근거: `metrics.go`, `purchase.go`(`iapSubmitMetered`), `notify.go`, `history.go`(`iapLogSweep`), Java `IapMetrics`, `IapMicrometerMetrics`

시험으로 확인한 것: 제출 성공·실패(사유별)·걸린 시간, 알림 수신 네 가지 결과, 처리 실패와 재시도, 처리 대기 수 gauge, 수집기가 패닉·예외를 내도 지급이 그대로인 것(Go `metrics_test.go`, Java `MetricsTest`), 예제 서버의 `/metrics`(Go `example/app_test.go`). 확인하지 못한 것: 실제 Prometheus·Micrometer 백엔드와 붙였을 때의 화면, 알림이 많이 몰릴 때 받는 쪽이 느린 경우의 대조 지연.

## 14. 권한 변경 이벤트(015)

- 상태: 넣기(트리거), 꺼내 가기(Go `Kit.Events`, 단독 서버 `GET /v1/events`), 만료, 보존 정리(#95), 웹훅(14.7, #96), Kafka 출구(`EventPublisher`, 별도 모듈, [`msa.md` 4.3](msa.md#43-kafka로-낼-때), #97)가 있다
- 근거: `migrations/015_events.sql`, `events.go`, `events_test.go`
- 목적: 다른 서비스가 권한을 캐시해도 환불·만료·회수를 알게 한다. 받는 쪽이 할 일은 [`msa.md`](msa.md) 4장

### 14.1 이벤트 한 건

```json
{"id":"8f0c…","type":"entitlements.changed","userId":"7","reason":"refund","at":"2026-12-18T09:00:00Z","cursor":"812345.1042"}
```

| 칸 | 뜻 |
|---|---|
| `id` | 이벤트 ID(UUID v4, 서버가 만든다). 같은 이벤트를 다시 보내도 같다. 받는 쪽은 이것으로 중복을 거른다 |
| `type` | 지금은 `entitlements.changed` 하나. 4·5단계에서 결제 종류가 더해질 수 있다 |
| `userId` | 권한이 바뀐 사용자. 문자열이다(BIGINT 번호도 문자열로 싣는다. UUID 사용자와 같은 모양을 쓰려고) |
| `reason` | 아래 표. 받는 쪽은 모르는 값이 와도 "다시 읽기"로 처리한다 |
| `at` | 상태가 바뀐 트랜잭션의 시각(DB 시계) |
| `cursor` | 꺼내 가기에서 이어 읽을 자리(14.3). 받는 쪽은 뜻을 풀지 않고 그대로 되돌려 준다 |
| `requestId` | 있으면: 권한을 바꾼 요청의 `X-Request-Id`(2.6). 정기 작업이 바꿨거나 넣는 쪽이 심지 않았으면 칸이 없다. Kafka에서는 헤더 `request-id`로도 싣는다 |

- 권한 목록과 만료 시각은 싣지 않는다. 받는 쪽은 권한 조회(`GET /v1/users/{id}/entitlements`, `Kit.Entitlements`)로 지금 상태를 읽는다
  - 이유: 순서가 바뀌어 와도 다시 읽으면 늘 맞다. 본문에 상태를 실으면 늦게 온 옛 이벤트가 새 상태를 덮을 수 있다

| `reason` | 언제 |
|---|---|
| `purchase` | 거래가 `paid`가 되어 권한이 생김(제출, 알림, 대조 어느 길이든) |
| `renew` | 구독 만료 시각이나 유예가 늘어남(갱신, 결제 재시도 성공, 기간 연장) |
| `refund` | 환불·취소로 거래나 구독이 `revoked`가 됨. 환불 되돌림으로 다시 `paid`가 되면 `purchase` |
| `expire` | 구독이 `inactive`가 됨, 또는 만료(유예 끝) 시각이나 지급 기한이 지남(14.4) |
| `grant` | 운영자 지급 |
| `grant_revoke` | 운영자 회수 |
| `transfer` | 구매 복원으로 구독 주인이 바뀜. 옛 주인과 새 주인에게 한 건씩 |
| `delete` | 계정 삭제([15.4](#154-삭제-이벤트)) |

- 쓰는 때: 위 상태를 바꾸는 **같은 트랜잭션**에서 쓴다(outbox). 상태가 바뀌지 않은 쓰기(같은 상태로 다시 고침, `already`)는 쓰지 않는다
- 한 트랜잭션에서 같은 사용자·같은 `reason`은 한 건만 쓴다
- 주인이 없는 줄(`user_id` NULL)은 쓰지 않는다
- 쓰는 곳은 DB 트리거다(`iap_subscriptions`, `iap_purchases`, `iap_grants`의 AFTER INSERT·UPDATE). 구현마다 함수에 넣지 않는다
  - 이유: 권한을 바꾸는 쓰기가 Go판에 9곳, Java판에 8곳 넘게 있고, 트랜잭션 밖에서 도는 곳도 있다. 함수마다 넣으면 한 곳만 빠져도 이벤트를 잃는다. 트리거는 어느 구현이 어느 함수로 쓰든 그 쓰기와 같은 트랜잭션에서 돈다
  - 줄 하나를 보고 정한다
    - 구독: 새 줄이 `paid`면 `purchase`. 주인이 바뀌면 옛 주인과 새 주인에게 `transfer`(옛 주인이 없었으면 새 주인에게 `purchase`). 주인이 같으면 `revoked`가 됨 → `refund`, `paid`에서 벗어남 → `expire`, `revoked`에서 `paid` → `purchase`, `inactive`에서 `paid` → `renew`, `paid`인 채 끝(만료·유예 중 늦은 것)이 늘면 `renew`, 줄면 `expire`
    - 한 번 사는 상품의 거래: "세어짐"(`paid`이고 대상이 있고 상한 넘김이 아님)이 거짓→참이면 `purchase`, 참→거짓이면 `refund`. 구독 거래 줄은 쓰지 않는다
    - 운영자 지급: 유효한 지급을 넣으면 `grant`, 유효하던 지급을 닫으면 `grant_revoke`
  - 한 트랜잭션 안에서 바뀌었다가 되돌아간 경우에도 쓸 수 있다(예: 거래를 넣은 뒤 같은 트랜잭션에서 상한 넘김으로 표시하면 `purchase`와 `refund`). 받는 쪽은 다시 읽으므로 결과는 같다

### 14.2 테이블 `iap_events`

| 칸 | 타입 | 뜻 |
|---|---|---|
| `seq` | `BIGINT` PK, 시퀀스 `iap_events_seq` | 넣은 순서. 커밋 순서가 아니다 |
| `tx_id` | `BIGINT NOT NULL DEFAULT txid_current()` | 쓴 트랜잭션 ID(epoch가 붙은 64비트). PostgreSQL 11에서도 되도록 `xid8` 대신 이것을 쓴다 |
| `event_id` | `UUID NOT NULL UNIQUE` | 14.1의 `id`. v4 모양. PostgreSQL 11에 `gen_random_uuid()`가 없어 DB 함수 `iap_event`가 번호와 무작위 값의 md5로 만든다(번호가 입력에 들어가 두 줄이 같은 값을 받지 않는다) |
| `user_id` | `TEXT NOT NULL` | 외래 키를 걸지 않는다(사용자 테이블 이름과 타입이 앱마다 다르다). 계정을 지워도 남는다([15.1](#151-지우는-것과-남기는-것)) |
| `reason` | `TEXT NOT NULL` | 14.1의 표. CHECK를 걸지 않는다(종류를 테이블 변경 없이 더하려고) |
| `created_at` | `TIMESTAMPTZ NOT NULL DEFAULT now()` | 14.1의 `at` |

- 인덱스: `(tx_id, seq)`(꺼내 가기 순서), 유일 `(tx_id, user_id, reason)`(한 트랜잭션에서 같은 사용자·같은 이유는 한 건. 넣기는 `ON CONFLICT DO NOTHING`)
- 기준선 테이블 `iap_event_marks`: `expire`(만료 이벤트를 어디까지 찾았는지, `at`), `purged`(정리로 어디까지 지웠는지, `tx_id`, `seq`)
- DB 함수: `iap_event(user, reason)`(한 줄 넣기, 주인이 없으면 아무것도 안 함), `iap_events_expire()`(14.4), `iap_events_purge(keep, limit)`(14.5). Go판과 Java판이 같은 함수를 부른다

### 14.3 꺼내 가기와 커서

- 순서는 `(tx_id, seq)`이다. `cursor`는 `"<tx_id>.<seq>"`
- 내주는 줄: `tx_id < txid_snapshot_xmin(txid_current_snapshot())`인 것만
  - 그보다 작은 트랜잭션은 모두 끝났다. 그래서 그 범위의 줄은 더는 늘지 않는다
  - 새 트랜잭션은 늘 지금 xmin 이상의 ID를 받는다. 그래서 나중에 보이는 줄은 언제나 이미 내준 커서보다 뒤다
- `seq`만으로 이어 읽으면 안 된다. 번호를 먼저 받은 트랜잭션이 늦게 커밋되면 받는 쪽이 그 번호를 건너뛴다. `tx_id < xmin`만 더해도 부족하다. 다른 줄을 먼저 써서 ID를 일찍 받은 트랜잭션이 더 큰 번호로 먼저 커밋할 수 있다
- 지연: 데이터베이스 클러스터 어디선가 끝나지 않은 트랜잭션이 있으면 그 뒤의 이벤트는 그것이 끝날 때까지 나가지 않는다. 잃지는 않는다. 결제 트랜잭션에는 제한 시간이 있지만(7.3), A 구성에서는 앱의 긴 트랜잭션도 지연을 만든다. 준비된 트랜잭션(`PREPARE TRANSACTION`)도 같다
- 라이브러리: `Kit.Events(ctx, after string, limit int)` → 이벤트 목록과 다음 커서
- 단독 서버: `GET /v1/events?after=<cursor>&limit=<1~500, 기본 100>`
  - 응답 `200 {"events":[…], "next":"<cursor>", "hasMore":bool}`. 내줄 것이 없으면 `events`는 `[]`이고 `next`는 받은 `after` 그대로
  - `after`가 없으면 보관된 가장 앞부터
  - `after`의 자리가 보존 기간 정리로 사라졌으면 `410 iap_events_expired`. 받는 쪽은 캐시를 모두 버리고 가장 앞부터 다시 읽는다
  - 모양이 틀린 `after`는 `400`
  - 인증은 다른 `/v1` 경로와 같다(서비스 키, #94)

### 14.4 만료 이벤트

- 구독 만료와 지급 기한은 시각이 지나면 생긴다. DB의 줄은 바뀌지 않는다
- 정기 대조(9.2)가 한 바퀴마다 `iap_events_expire()`를 부른다. "지난 기준선과 지금 사이에 끝난(유예 끝 포함) `paid` 구독과 기한이 지난 지급"의 주인에게 `expire`를 쓰고 기준선을 지금으로 옮긴다
  - 줄마다 표시하지 않는다. 구독 테이블에 칸을 더하면 보관 테이블(`iap_withdrawn_subscriptions`)과 보관 코드도 함께 고쳐야 하기 때문이다
  - 끝이 지나기 전에 갱신되면 그 줄은 구간에 들지 않는다. 지난 뒤에 갱신되면 `expire` 다음에 `renew`가 온다
  - 시각이 지난 뒤 스토어 알림으로 상태가 `inactive`가 되면 트리거가 `expire`를 한 번 더 쓴다(같은 이유가 두 번 올 수 있다)
- 그래서 `expire`는 실제 시각보다 최대 대조 간격(1분)만큼 늦을 수 있다. 바로 알아야 하는 받는 쪽은 권한 조회의 `expiresAt`으로 직접 계산한다

### 14.5 보존과 정리

- 기본 30일. Go판은 `Kit.EventKeep`으로 바꾼다(최소 1일, DB 함수도 1일보다 짧으면 거절한다). Java판은 `iapkit.events.keep`(기본 30일, 같은 최소값)
- 정기 대조가 하루에 한 번(보관 기간 삭제와 같은 때) 지난 줄을 지운다. `(tx_id, seq)` 순서로 앞에서부터, 끝난 트랜잭션의 줄만 지우고, 아직 보존할 줄을 처음 만나면 멈춘다. 그래서 지운 범위는 늘 앞쪽 한 덩어리다
- 지운 끝을 `iap_event_marks`의 `purged`에 적는다. 그보다 앞의 커서는 `410`(Go `ErrEventsExpired`)이다. 커서 확인과 읽기는 한 스냅숏(REPEATABLE READ)에서 한다

### 14.6 규격 시험에 넣을 것

- 두 트랜잭션이 번호를 거꾸로 커밋해도(14.3의 두 경우 모두) 받는 쪽이 모든 이벤트를 한 번 이상 받는다
- 같은 커서로 두 번 읽으면 같은 결과
- 상태가 바뀌지 않은 쓰기(`already`)는 이벤트를 쓰지 않는다
- 상태를 바꾼 트랜잭션이 롤백되면 이벤트도 없다
- 보존 기간이 지난 커서는 `410`

### 14.7 웹훅

- 상태: Go판(`Kit.Webhooks`, 단독 서버 `IAPKIT_WEBHOOK_URL`)과 Java판(`iapkit.webhooks[]`, `IapWebhooks`, 11장 18번). 근거: `webhook.go`, `webhook_test.go`, `migrations/016_webhooks.sql`
- 출구일 뿐이다. 진실은 `iap_events`이고, 받는 곳마다 14.3의 꺼내 가기를 서버가 대신 돈다
  - 받는 곳마다 커서 하나(`iap_webhook_state`). 이벤트마다 전달 상태를 두지 않는다
  - 이벤트를 차례로 하나씩 보내고 2xx를 받으면 커서를 넘긴다. 실패하면 그 이벤트에서 멈춰 다시 보낸다(뒤 이벤트는 기다린다)
  - 이유: 이벤트는 "다시 읽어라"만 담으므로(14.1) 순서가 밀려도 받는 쪽의 결과가 같다. 받는 곳이 내려가 있으면 어차피 모두 실패한다
- 처음 켠 받는 곳은 그때 보이는 끝에서 시작한다. 지난 이벤트를 한꺼번에 보내지 않는다. 받는 쪽은 처음 붙을 때 권한을 한 번 모두 읽는다
- 요청
  - `POST <URL>`, `Content-Type: application/json`, 본문 `{"type":"entitlements.changed","timestamp":"<이벤트 시각>","data":<14.1의 이벤트>}`
  - 헤더는 [Standard Webhooks](https://www.standardwebhooks.com/): `webhook-id`(이벤트 `id`), `webhook-timestamp`(보내는 때의 유닉스 초), `webhook-signature`(`v1,<base64(HMAC-SHA256(key, id.timestamp.body))>`)
  - 서명 키는 `whsec_<base64>`(24바이트 이상). 키가 여럿이면 모두로 서명해 공백으로 나란히 싣는다(키를 바꾸는 동안)
  - 시도마다 지금 시각으로 다시 서명한다. 받는 쪽은 5분보다 오래된 `webhook-timestamp`를 거절해도 된다
  - 넘겨주기(3xx)는 따라가지 않고 실패로 본다. 한 번에 15초
- 다시 보내기 간격: 5초, 5분, 30분, 2시간, 5시간, 10시간, 10시간(첫 시도를 포함해 8번, 약 27시간)
  - 4번째 실패에 경보 한 번(`OnAlert`)
  - 8번 모두 실패하면 포기한다: 보낸 본문째 `iap_webhook_failed`에 옮기고 경보를 남기고 다음 이벤트로 간다
  - 운영자가 `POST /admin/iap/webhooks/failed/{id}/resend`로 다시 보낸다(같은 본문, 같은 `webhook-id`, 새 서명). 상태와 포기 목록은 `GET /admin/iap/webhooks`
  - 포기 기록은 90일 뒤 지운다
- 보내지 못한 채 이벤트 보존 기간(14.5)이 지나면 그때 보이는 끝으로 넘기고 경보를 남긴다. 받는 쪽은 권한을 모두 다시 읽어야 한다
- 서버가 여러 대여도 받는 곳마다 한 대만 보낸다
  - 연결 하나에서 세션 advisory lock(`iapkit.webhook:<스키마>:<이름>`)을 `pg_try_advisory_lock`으로 잡는다. 못 잡은 서버는 그 바퀴를 건너뛴다
  - 트랜잭션을 연 채 HTTP를 기다리지 않는다. 열린 트랜잭션은 스냅숏 xmin을 붙잡아 14.3의 꺼내 가기 전체를 그만큼 늦춘다
- 최소 한 번 전달이다. 상태를 적기 전에 서버가 죽으면 같은 이벤트가 다시 간다. 받는 쪽은 `webhook-id`로 거른다([`msa.md` 4.2](msa.md#42-받는-쪽-규칙출구와-상관없이-같다))
- 시험: Standard Webhooks 저장소의 서명 시험 값, 차례 전달, 켜기 전 이벤트는 보내지 않음, 실패 뒤 다시 보내기, 기다리는 시각 전에는 보내지 않음, 포기와 운영자 다시 보내기, 서버 6대가 동시에 돌아도 이벤트 20건이 한 번씩(잠금을 빼면 같은 이벤트를 4~6번 받아 실패), 보존 기간을 넘긴 커서


## 15. 계정 삭제

- 상태: 단독 서버 `DELETE /v1/users/{id}`와 Go `Kit.UserDeleted`가 있다(#98). Java판에는 `UserDeleted`가 없다(11장 18번)
- 근거: `standalone/users.go`, `standalone/users_test.go`(15.5의 네 가지와 옛 판 테이블 고치기, 5년 정리)
- 구성 A·B: 앱이 자기 사용자 줄을 지운다. 키트 테이블은 외래 키 규칙(`ON DELETE`)대로 따라간다. 키트에 따로 부를 함수는 없다(이벤트를 쓸 때만 15.4)
- 구성 C: 사용자 테이블을 단독 서버가 가지므로 삭제 경로를 둔다(15.3)

### 15.1 지우는 것과 남기는 것

| 테이블 | 계정을 지우면 | 이유 |
|---|---|---|
| `iap_account_tokens` | 지운다(`CASCADE`) | 계정과 스토어 구매를 잇는 값. 지우면 스토어 기록만으로는 누구의 구매인지 찾을 수 없다 |
| `iap_reservations` | 지운다(`CASCADE`) | 원장이 아니다 |
| `iap_grants` | 지운다(`CASCADE`, 014) | 운영자가 준 권한. 거래 기록이 아니다 |
| `iap_purchases`, `iap_subscriptions` | 남긴다. `user_id`만 `NULL`(`SET NULL`) | 결제 기록 5년 보존. [5.9](#59-보관-기간과-분리-보관)대로 보관 테이블로 옮기고 5년 뒤 지운다 |
| `iap_notices` | 같음 | 고지를 보냈다는 기록 |
| `iap_notifications` | 그대로(계정 번호 칸이 없다) | 원문에 계정 연결 값이 있지만 연결 값 줄을 지웠으므로 사람을 찾을 수 없다. 5년 뒤 지운다 |
| `iap_extensions`, `iap_journal*`, `iap_periods`, `iap_recon_*` | 그대로(계정 번호 칸이 없다) | |
| `iap_events` | 그대로. 보존 기간(14.5, 기본 30일)이 지나면 지운다 | 다른 서비스가 아직 읽지 않은 이벤트를 지우면 받는 쪽 커서가 어긋난다. 남는 것은 사용자 번호와 이유뿐이다 |
| 단독 서버 `iapsrv_spends` | 남긴다. `user_id`만 `NULL`(`SET NULL`), 쓴 지 5년 뒤 지운다 | 산 수량을 쓴 기록이다. 환불·분쟁 때 근거가 된다. v0.12까지 만든 테이블은 외래 키에 규칙이 없어 사용자를 지울 수 없었다. 단독 서버가 켤 때 규칙을 고친다 |

- 사용자 번호를 다시 쓰지 않는다. 지운 번호를 새 사람에게 주면 보관 중인 기록과 이벤트가 새 사람의 것처럼 보인다
  - A·B: 앱의 사용자 테이블 기본 키가 번호를 다시 쓰지 않으면 된다(`BIGSERIAL`, UUID)
  - C: 사용자 번호를 앱 서버가 정하므로 단독 서버가 삭제 표시로 막는다(15.3)

### 15.2 스토어 구독과 앞으로의 결제

- 계정을 지워도 스토어 구독은 해지되지 않는다. 애플은 서버가 해지할 방법이 없고, 사용자가 기기 설정에서 해지한다
- 앱은 삭제 전에 "구독은 따로 해지해야 한다"를 알린다. 삭제를 막지 않는다([`LEGAL.md`](LEGAL.md) L4, T12)
- 삭제 뒤 오는 갱신·환불 알림은 주인 없는 줄로 처리한다([9.1](#91-알림-한-건-처리)). 같은 스토어 계정으로 다른 앱 계정이 구매 복원을 하면 그 계정에 붙는다([8.3](#83-구독-제출))
- 삭제한 계정으로 결제가 끝난 거래가 늦게 제출되면 [8.4](#84-한-번-사는-상품-제출)의 "결제한 계정이 탈퇴"대로 주지 않고 환불한다
- 스토어 밖 정기 결제는 다르다. 두면 계속 청구된다
  - 빌링키(16.6): 빌링키가 계정과 함께 지워져 키트가 더 걸 수 없다
  - 공급자가 갱신하는 구독(16.6.1): 구독 줄의 주인이 비면 정기 처리가 공급자에 해지를 건다

### 15.3 단독 서버(C): `DELETE /v1/users/{id}`

- 인증: 다른 `/v1` 경로와 같다(서비스 키, `X-Iapkit-Secret`)
- 한 트랜잭션에서 아래를 한다
  1. 사용자 advisory lock: `pg_advisory_xact_lock(hashtextextended('iapsrv.user:' || id, 0))`
  2. 삭제 표시 `iapsrv_deleted_users(id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ)`에 넣는다(`ON CONFLICT DO NOTHING`)
  3. `users`에서 지운다. 나머지는 15.1의 외래 키 규칙이 처리한다
  4. 3에서 지운 줄이 있으면 이벤트 1건(`reason: "delete"`, 15.4)
- 응답은 언제나 `204`(본문 없음)다. 처음 지울 때, 이미 지웠을 때, 처음 보는 번호일 때가 모두 같다
  - 보내는 쪽은 `204`를 받을 때까지 같은 요청을 다시 보내면 된다(멱등)
  - 처음 보는 번호에도 삭제 표시를 남긴다. 사용자 서비스에서 지운 뒤에 결제 쪽이 그 번호를 처음 만나는 경우(늦게 온 요청)도 막는다
- 진행 중·실패 상태는 두지 않는다. 한 트랜잭션이므로 다 끝났거나 아무것도 바뀌지 않았다
  - DB 오류면 [2.5](#25-db-오류의-응답)대로 `500` 또는 `503 iap_busy`이고 바뀐 것이 없다. 보내는 쪽이 다시 보낸다
  - 보관 테이블로 옮기기(5.9)는 하루에 한 번 따로 돈다. 삭제 응답과 상관없다
- 삭제 표시가 있는 번호
  - 사용자를 만드는 요청(사용자 헤더를 쓰는 키트 경로)과 `POST /v1/users/{id}/spend`는 `410 iap_user_deleted`로 거절한다. 사용자 줄을 만들지 않는다
  - 읽기(`GET /v1/users/{id}/entitlements`, `units`)는 처음 보는 번호와 같은 빈 값을 준다
  - 삭제 표시는 5년 뒤 지운다(보관 기간과 같다). 칸은 번호와 시각뿐이다
- 사용자 만들기도 같은 advisory lock을 잡고, 그 안에서 삭제 표시를 본 뒤 넣는다. 이미 있는 사용자는 잠그지 않고 한 번 읽고 끝난다(거의 모든 요청)
  - 이유: 잠금 없이 "삭제 표시가 없으면 넣기"를 하면, 삭제 트랜잭션이 커밋되기 전에 표시를 못 보고 넣기가 사용자 줄의 커밋을 기다린다. 삭제가 커밋되면 넣기가 충돌 없이 들어가 지운 번호가 되살아난다
- 삭제와 그 사용자의 제출이 겹칠 때
  - 제출이 유저 줄 잠금([7.1](#71-잠금-종류))을 먼저 잡으면 삭제(`DELETE`의 줄 잠금)가 기다린다. 제출이 커밋된 뒤 지워지고, 방금 넣은 거래는 `SET NULL`로 남는다
  - 삭제가 먼저 커밋되면 제출의 유저 줄 잠금은 줄이 없어 `404 not_found`다. 사용자 줄을 확인한 직후 삭제가 커밋되는 경우도 같다(시험 `TestDeleteRacesCreate`에서 나온다). 거래는 원장에 들어가지 않는다. 스토어 알림이나 정기 대조가 주인 없는 거래로 넣고 환불한다

### 15.4 삭제 이벤트

- 14.1의 `reason`에 `delete`를 더한다. "이 사용자가 지워졌다"는 뜻이다
- 받는 쪽은 그 사용자의 캐시를 지운다. 다시 읽으면 빈 권한이 온다
- 쓰는 곳
  - C: 15.3의 삭제 트랜잭션
  - A·B: 앱이 자기 사용자 줄을 지우는 트랜잭션에서 `Kit.UserDeleted(ctx, tx, user)`를 부른다(이벤트를 쓰는 앱만). 부르지 않으면 이벤트가 없다. 다른 서비스는 사용자 서비스의 삭제 이벤트로 알게 된다
- 외래 키의 `SET NULL`로 주인이 없어진 줄에는 다른 이벤트(`refund`, `expire` 등)를 쓰지 않는다(14.1의 "주인이 없는 줄")

### 15.5 규격 시험에 넣을 것

- 같은 번호로 `DELETE`를 두 번 보내면 둘 다 `204`, 이벤트는 1건
- 처음 보는 번호의 `DELETE`도 `204`, 그 번호로 사용자 헤더 요청을 보내면 `410 iap_user_deleted`
- 삭제 뒤 원장·구독·고지 줄은 `user_id IS NULL`로 남고, 계정 연결 값·예약·운영자 지급은 없다
- 삭제와 사용자 만들기를 동시에 돌려도 지운 번호의 사용자 줄이 다시 생기지 않는다

## 16. 스토어 밖 결제

- 상태: 한 번 결제(16.5)와 웹훅·대조(16.9, 16.14)는 Go판에 구현했다(#106, 토스). 정기 결제·분쟁·취소 API·증적은 아직이다(#107~#110). 구현하면서 바뀌는 것은 이 절을 먼저 고친다
- 범위: 앱 밖 웹 결제와 국내 PG(첫 공급자 토스페이먼츠). 해외 공급자(5단계)도 같은 틀을 쓴다. 공급자를 정하는 일은 [`roadmap.md`](roadmap.md) 5단계 결정 게이트다
- 근거: #53 조사, 해외·국내 결제 기술 자료와 법규 검토(2026-12-18), 토스페이먼츠·Stripe·PortOne 공개 문서

### 16.1 원칙

- 상품, 권한, 수량, 원장, 이벤트, 회계 장부는 스토어 결제와 같은 것을 쓴다. 경로(`route`)만 다르다(`toss`, `portone`, `stripe` 등. 5.5의 `route`는 CHECK가 없다)
- 원장(`iap_purchases`)에는 지금처럼 **결제가 끝난 거래만** 넣는다(5.5). 결제창을 띄운 뒤 끝나기 전의 상태는 결제 시도 테이블(`iap_payments`, 16.3)이 맡는다
- 금액은 서버가 정한다. 앱이 보낸 금액은 대조에만 쓴다(스토어 결제와 다른 점: 스토어는 스토어가 금액을 정한다)
- 공급자가 보낸 알림(웹훅)은 "다시 조회하라"는 신호로만 쓴다. 상태는 공급자 조회 API의 응답으로 정한다(9장 스토어 알림과 같다)
- 카드 번호·CVC를 받는 경로, 칸, 로그를 만들지 않는다. 결제창은 공급자 화면으로 넘긴다(redirect). 키트가 다루는 것은 주문 번호, 공급자 결제 키, 빌링키뿐이다
- 공급자 호출 중에는 DB 트랜잭션을 열지 않는다. 호출 결과를 반영하는 쓰기와 이벤트는 한 트랜잭션이다(7장)
- 어느 나라에 무엇을 보일지(웹 결제를 열지)는 앱이 정한다. 키트는 허용 국가 목록을 받는 훅만 둔다(16.12)

### 16.2 용어

| 용어 | 뜻 |
|---|---|
| 공급자(provider) | 결제를 처리하는 PG·결제 서비스. `route` 값과 같다 |
| 결제 시도 | 결제창을 한 번 띄우는 단위. `iap_payments` 한 줄. 주문 번호 하나 |
| 주문 번호(`order_id`) | 서버가 만든다. 공급자에 넘기고 돌려받아 결제 시도를 찾는다. 6~64자 `[A-Za-z0-9_-]`. 사용자 번호·이메일을 넣지 않는다 |
| 공급자 결제 키 | 공급자가 결제 한 건에 붙인 ID(토스 `paymentKey`, Stripe PaymentIntent ID). 원장의 `transaction_id`가 된다 |
| 빌링키 | 정기 결제에 쓰는 공급자 쪽 결제 수단 참조(토스 `billingKey`). 카드 번호가 아니다 |
| 상태 주인(`state_owner`) | 구독 갱신을 누가 거는가. `library`: 키트가 갱신 결제를 건다(토스 빌링). `provider`: 공급자가 갱신하고 키트는 반영만 한다(Stripe, 애플, 구글) |

### 16.3 결제 시도 `iap_payments`(마이그레이션 #105)

| 칸 | 뜻 |
|---|---|
| `id` | `BIGSERIAL` |
| `route`, `order_id` | 유일 |
| `user_id` | 결제를 시작한 사용자. `ON DELETE SET NULL` |
| `product_id`, `kind`, `target`, `units` | 결제창을 열 때 정한 상품. 한 번 사는 상품의 대상·수량은 8.6과 같은 규칙 |
| `amount`, `currency` | 서버가 정한 금액. 정수 최소 단위(원, 센트). 공급자 단위 변환은 어댑터 한 곳에서만 한다(16.11) |
| `state` | 16.4 |
| `provider_key` | 공급자 결제 키. 승인 전에는 없을 수 있다 |
| `provider_state` | 공급자의 원래 상태 글자(`DONE`, `WAITING_FOR_DEPOSIT` 등). 판단에 쓰지 않고 찾는 데 쓴다 |
| `canceled_amount` | 취소된 금액 합계(16.7) |
| `deposit_due` | 입금 기한(가상 계좌) |
| `check_after` | 이 시각이 지나면 대조 작업이 공급자에 다시 묻는다(16.9) |
| `expires_at` | 대기·결과 모름이 끝나는 시각. 지나면 `expired` |
| `purchase_id` | 결제가 끝나 원장에 넣은 줄(`iap_purchases.id`). 외래 키가 없다(원장 줄은 분리 보관·보관 정리로 옮겨진다). `paid`·`partial_canceled`·`disputed`면 반드시 있다(CHECK) |
| `method` | 결제 수단 종류(카드, 가상 계좌 등). 공급자 값을 그대로 |
| `subscription_id`, `attempt` | 정기 결제 회차면 구독 번호(`iap_subscriptions.original_id`)와 몇 번째 시도인지 |
| `fee_amount`, `settled_amount`, `settled_currency`, `fx_rate`, `fx_source`, `fx_at`, `settled_at` | 수수료와 정산. 정산 대사(#108)가 채운다 |
| 세금·위치 칸 | 16.12. 5단계에 쓰지만 이 마이그레이션에서 만든다 |
| `raw` | 마지막 조회 응답 원본(JSON). 결제 수단 식별자는 지우고 넣는다 |
| `created_at`, `updated_at` | |

- 인덱스: `(user_id, created_at)`, `(check_after) WHERE state IN ('pending','unknown','waiting_deposit')`, `(provider_key) WHERE provider_key IS NOT NULL`
- 부분 유일: 한 사용자·한 상품·한 대상에 `pending`·`unknown`인 줄은 하나(결제창을 두 번 눌러 두 건이 진행되지 않게)
- 취소 기록 `iap_payment_cancels`: 결제 하나에 여러 줄. `(payment_id, provider_cancel_key)` 유일, 금액, 세액, 사유, 요청한 쪽(운영자 이름 또는 `provider`), 시각. 부분 취소를 여러 번 해도 합이 `canceled_amount`다. `canceled_amount`는 0 이상 `amount` 이하(CHECK)
- 공급자 결제 키는 경로마다 유일(`(route, provider_key)`). 웹훅·돌아온 경로·대조가 같은 줄을 찾는다
- 웹 가격표 `iap_web_prices`: `(route, product_id, currency)` 기본 키, 금액(최소 단위 정수), 판매 중 여부. 상품은 `iap_products`의 같은 `(route, product_id)`여야 한다(외래 키). PG 경로의 상품도 `iap_products`에 그 `route`로 넣는다
- 키트가 갱신을 거는 구독의 일정 `iap_web_subscriptions`: `(route, original_id)`가 `iap_subscriptions`를 가리킨다. 빌링키, 주기(`period`), 회차, 다음 결제 시각, 재시도 수. 구독 줄이 지워지면 함께 지워진다
- 계정을 지우면: 결제 시도·증적은 `user_id`가 `NULL`이 되어 남고, 빌링키는 지워지며, 갱신 일정은 빌링키를 잃어 멈춘다. 주인 없는 결제 시도·증적의 분리 보관과 보관 기간 정리는 쓰는 코드(#106)와 함께 더한다

### 16.4 결제 상태

| 상태 | 뜻 | 권한 | 다음 |
|---|---|---|---|
| `pending` | 결제창을 열었다. 승인 전 | 없음 | `paid`, `waiting_deposit`, `failed`, `unknown`, `expired`, `conflicted` |
| `unknown` | 승인을 불렀는데 결과를 모른다(시간 초과, 연결 끊김) | 없음 | 대조가 다시 물어 정한다 |
| `waiting_deposit` | 가상 계좌 발급, 입금 전 | 없음 | `paid`, `expired`, `canceled` |
| `paid` | 결제 끝. 원장에 줄이 있다 | 있음 | `partial_canceled`, `canceled`, `disputed` |
| `partial_canceled` | 일부 금액만 취소 | 있음(16.7) | `partial_canceled`, `canceled`, `disputed` |
| `canceled` | 전액 취소·환불 | 회수 | 없음 |
| `disputed` | 분쟁(차지백) 중 | 정지(16.8) | `paid`(이김), `canceled`(짐) |
| `failed` | 승인 거절 | 없음 | 없음 |
| `expired` | 대기·입금 기한·결과 모름이 시간 안에 끝나지 않음 | 없음 | 없음(늦게 `paid`가 확인되면 16.9) |
| `conflicted` | 공급자 금액·통화가 서버가 정한 값과 다르다 | 없음 | 운영자가 본다. 자동으로 승인하지 않는다 |

- `unknown`에서 `pending`으로는 가지 않는다. 승인이 아직 반영되지 않았을 뿐이라 대조가 같은 멱등 키로 승인을 다시 부른다
- 공급자 응답의 금액·통화·주문 번호·결제 키가 줄과 다르면 주지 않고 `conflicted`로 둔다(이미 준 결제면 상태는 두고 경보만)
- 주지 않은 결제(상한 넘김, 결제 중 계정 삭제)는 주인 없이 또는 `over_cap`으로 원장에 남기고 공급자에 전액 취소한다(멱등 키 `cancel:<payment_id>:auto`). 하루 환불 상한(`IAP_REFUND_DAILY_CAP`)을 따르고, 실패하면 대조가 간격을 늘려 20번까지 다시 한다
- 전이는 함수 하나(`transition`, Go: `iapPayApply`)가 한다. 앱이 돌아온 경로, 웹훅, 대조 작업이 모두 같은 함수를 부르고, 사용자 줄 잠금(7장) 안에서 "지금 상태가 X일 때만 Y로" 바꾼다. 순서가 바뀌어 와도 결과가 같다
- `paid`로 바뀌는 쓰기가 원장 줄을 넣는다(`INSERT … ON CONFLICT (route, transaction_id) DO NOTHING`, 5.5). 원장 줄에서 이벤트가 나간다(14장 트리거)
- 토스 상태 대응: `READY`·`IN_PROGRESS` → `pending`, `WAITING_FOR_DEPOSIT` → `waiting_deposit`, `DONE` → `paid`, `PARTIAL_CANCELED` → `partial_canceled`, `CANCELED` → `canceled`, `ABORTED` → `failed`, `EXPIRED` → `expired`

### 16.5 한 번 결제 흐름

1. `POST /iap/web/checkout` `{route, productId, target?, currency?, method?}`(로그인 필요)
   - 서버가 웹 가격표(`iap_web_prices`, `(route, product_id, currency)` → 금액)에서 금액을 정하고 `iap_payments`에 `pending` 줄을 넣는다. 수량은 상품의 `units`다. 가격의 통화가 여럿이면 `currency`가 있어야 한다
   - 응답 `{orderId, amount, currency, orderName, expiresAt, checkout?}`. `orderName`의 기본은 상품 ID다(결제창에 보일 이름은 앱이 바꿔도 된다. 승인에서 대조하지 않는다)
   - 공급자가 `iap.Preparer`면(Stripe Checkout Session, PayPal 주문, PortOne, 이니시스 결제창 서명 등) 줄을 넣고 커밋한 뒤 `Prepare`를 부른다. 응답의 `checkout`은 `{providerKey?, url?, params?, expiresAt?}`다. 세션 키를 받으면 줄의 `provider_key`에 적는다. 공급자의 세션 기한은 우리 기한(`expiresAt`)에 맞춘다. `Prepare`가 실패하면 그 줄을 `expired`로 닫는다(결제 키가 없어 돈이 나갈 길이 없다). 결과 모름이면 `502 iap_provider_unavailable`
   - `method`는 결제창에서 바로 열 수단이다(`card`, `transfer`, `virtual_account`, `easy_pay`, `mobile`). 비우면 공급자 화면에서 고른다. 그 공급자가 열 수 없는 수단이면 400. 카드 번호는 서버로 받지 않는다(16.17)
   - 같은 상품·대상에 승인 전 결제(`pending`)가 있으면 그 줄을 `expired`로 닫고 새로 연다. 결제 키가 없으면 돈이 나갈 길이 없다. `Prepare`가 만든 세션 키가 있으면 옛 결제창에서 결제가 끝날 수 있으므로 원래 기한 5분 뒤에 대조가 한 번 더 묻는다(끝나 있으면 늦은 결제로 준다, 16.9). 승인을 불렀으면(`unknown`) `409 iap_payment_in_progress`
   - 오류: 상품이 없거나 웹 가격이 없으면 `422 iap_unknown_product`, 상한이 차면 `409 iap_cap_full`, 판매 중지면 `409 iap_sales_paused`, 제출 횟수 제한(2.4). 구독 상품은 정기 결제(16.6)에서 연다. 이미 가진 권한 확인(`409 iap_already_entitled`)은 정기 결제에 있다
2. 앱이 결제창을 띄운다. 결제가 끝나면 공급자가 앱의 돌아올 주소로 보낸다(토스: `paymentKey`, `orderId`, `amount`). 돌아올 주소는 공급자 설정에 둔다. 앱이 보낸 주소로 보내지 않는다
3. `POST /iap/web/confirm` `{route, orderId, providerKey?, amount?, params?}`(로그인 필요)
   - 주문 번호의 주인이 이 사용자가 아니면 `404`
   - `providerKey`: 결제창이 준 결제 키. `Prepare`가 만든 키가 있으면 비워도 된다. 승인 뒤에야 키가 생기는 PG(이니시스 `tid`, KCP `tno`)도 비운다
   - `amount`: 공급자가 돌려준 값 그대로다(원 정수, 소수 통화는 `"10.50"`도 된다). 보내면 저장한 금액과 먼저 맞춰 보고, 다르면 승인을 부르지 않고 `conflicted`, `409 iap_amount_mismatch`. 보내지 않아도 승인 뒤 공급자가 준 금액을 다시 맞춘다(16.4 불일치)
   - `params`: 결제창이 돌려준 그 밖의 값(이니시스 `authToken`·`authUrl`, KCP `enc_data`·`enc_info`, PortOne `paymentToken` 등). 16개, 값 4096자까지. 저장하지 않는다. 어댑터는 쓰는 키만 꺼내고, 주소 값은 그 PG의 도메인인지 확인한다(SSRF)
   - 부르기 전에 줄을 `unknown`으로 바꾸고 결제 키를 적는다(호출 도중 서버가 죽어도 대조가 닫는다). 다른 주문에 쓴 결제 키면 400
   - 승인을 부른다. 멱등 키는 `confirm:<order_id>`(16.13). 거절이면 공급자에 한 번 더 물어 확정한다(앞 호출이 승인됐는데 이번 답만 거절인 경우)
   - 결과: `paid`면 지급하고 `/iap/purchases`와 같은 모양으로 응답한다(`status: granted`). `waiting_deposit`이면 `202 {status: "waiting_deposit", depositDue}`. 시간 초과면 `unknown`으로 두고 `202 {status: "pending"}`(앱은 `/iap/me`를 다시 읽는다). 거절이면 `failed`, `402 iap_payment_failed`
   - 이미 `paid`인 주문을 다시 confirm하면 승인을 부르지 않고 같은 응답(`status: already`)
4. 웹훅과 대조 작업도 같은 결제를 볼 수 있다. 누가 먼저 오든 한 번만 지급한다(16.4 전이, 5.5 유일 키)
   - 결제자가 결제창에서 승인만 하고 돈은 우리 승인에서 나가는 PG(PayPal: 승인 뒤 capture)는 조회 결과에 `NeedsConfirm`을 싣는다. 앱이 돌아오지 못했어도 웹훅·대조가 이것을 보면 승인을 부른다
   - 결제창 안에서 결제가 끝나는 PG(Stripe Checkout, PortOne 자동 승인)는 `Confirm`이 조회만 한다. 아직 결제 전이면 `unknown`으로 두고 대조가 이어서 본다

### 16.6 정기 결제(빌링키, `state_owner = library`)

- 켜는 법: `Kit.BillingKeys`·`Kit.BillingKeyID`(`BillingKeysFromEnv`, `IAP_BILLING_KEYS`)와 `iap.Biller`를 구현한 공급자(지금은 토스페이먼츠). 둘 중 하나라도 없으면 아래 경로가 `404 iap_billing_off`다
- 등록: `POST /iap/web/billing/start` `{route, productId, planId?}` → `{customerRef, params, productId, planId, period, amount, currency}`. 앱은 `params`로 공급자의 카드 등록 창을 띄운다(토스 `requestBillingAuth`)
  - 돌아온 값으로 `POST /iap/web/billing/confirm` `{route, productId, planId?, customerRef, params, termsVersion}` → 서버가 빌링키를 발급받아 저장하고 첫 회차를 바로 결제한다. 응답은 한 번 결제의 confirm과 같다(200 `granted`, 202 `pending`, 402 `iap_payment_failed`)
  - 등록한 카드로 다시 구독하면 `customerRef`·`params` 대신 `billingKeyId`를 준다
  - 빌링키는 `iap_billing_keys`(사용자, 공급자, 고객 참조, 암호화한 빌링키, 키 ID, 카드 표시용 끝 4자리·발급사, 만든·지운 시각)에 둔다. AES-256-GCM으로 잠그고 덧붙인 데이터(AAD)에 경로와 고객 참조를 넣는다(다른 줄로 옮긴 암호문은 풀리지 않는다). 키 ID를 함께 적어 키를 바꾸는 동안 옛 키로 잠근 줄도 읽는다. 로그와 응답에 빌링키를 싣지 않는다
  - 약관 동의는 `termsVersion`으로 받아 증적(`iap_consents`, kind `terms`)에 남긴다. 없으면 400
- 고객 참조(토스 `customerKey`)는 지금 암호화 키로 만든 HMAC(경로 + 사용자)다. 사용자 번호를 그대로 쓰지 않는다. `confirm`의 `customerRef`가 이 값과 다르면 `400 iap_billing_customer`(남의 고객 참조로 등록한 카드를 붙이지 않는다)
- 같은 권한이 이미 유효하면(어느 경로든, 앱 안 결제 포함) `409 iap_already_entitled`. 사용자 잠금 안에서 한 번 더 본다
- 구독 줄: `iap_subscriptions`에 `route=<공급자>`, `original_id=ws_<무작위>`. 갱신 일정은 `iap_web_subscriptions`(주기, 회차, 다음 결제 시각, 센 거절 수). 회차마다 `iap_payments`(주문 번호 `b_…`, `subscription_id`, `attempt`)와 원장 줄이 하나씩 생긴다. 회차 결제도 한 번 결제와 같은 전이 함수를 탄다
- 첫 회차가 거절되면 구독을 열지 않는다(`auto_renew=false`, 다시 걸지 않는다). 카드는 남는다
- 갱신: 정기 작업이 `next_charge_at`(만료 - 1일)이 지난 `auto_renew` 구독에 결제를 건다. 진행 중인 회차 결제가 있으면 걸지 않는다. 멱등 키 `renew:<original_id>:<회차>:<시도>`
  - 성공: 원장 줄, `expires_at`을 한 주기 늘림(이미 지났으면 결제 시각부터), 유예·재시도 표시를 지움, 결제 완료 고지(T3), 이벤트 `renew`(트리거)
  - 거절: 다음 바퀴가 센다. 유예(`grace_until` = 만료 + 3일) 동안 권한을 두고 결제 실패 고지(T7)를 한 번 쓴다. 하루 간격으로 두 번 더 건다(모두 세 번). 유예가 끝나면 `inactive`, 만료 고지(T8), 이벤트 `expire`
  - 카드 정지·분실·도난 같은 거절(`PaymentError.Permanent`, 결제 기록 `provider_state`가 `permanent:<코드>`)은 다시 걸지 않는다. 사용자가 해지 취소(`resume`)하면 다시 건다
  - 결과 모름: 회차 결제를 `unknown`으로 두고 대조(16.9)가 `orderId`로 다시 묻는다. 자동 결제는 웹훅이 오지 않는다(토스). 24시간 안에 닫지 못하면 `expired`로 두고 경보만 낸다. 그 회차는 다시 걸지 않는다(실제로는 결제됐을 수 있어 사람이 본다)
- 해지: `POST /iap/web/billing/cancel` `{originalId}` → `auto_renew=false`, 다음 결제 없음. 만료일까지 권한이 있다. 증적(kind `cancel`)과 해지 접수 고지(T10). 해지 경로를 숨기지 않는다([`LEGAL.md`](LEGAL.md))
  - 해지 취소: `POST /iap/web/billing/resume` `{originalId}`. 만료 전 `paid`만(`409 iap_subscription_ended`)
- 카드: `GET /iap/web/billing` → `{cards: [{id, route, cardLast4, cardIssuer, createdAt, inUse}], subscriptions: [...]}`. `DELETE /iap/web/billing/cards/{id}`는 자동 갱신 중인 구독이 쓰면 `409 iap_billing_in_use`. 공급자 쪽 빌링키를 먼저 지우고(실패하면 502) 암호문을 비운 뒤 `deleted_at`을 적는다
- 계정 삭제: `iap_billing_keys`는 계정과 함께 지워진다(019). 공급자 쪽 빌링키는 남지만 키트에 키가 없어 걸 수 없다
- 환불: 지금 회차의 결제를 전액 취소하면 구독도 `revoked`, 자동 갱신 끔(16.7). 지난 회차의 환불은 구독을 바꾸지 않는다
- 갱신 예정 고지: 스토어 구독과 같은 T4(연 구독, `IAP_RENEWAL_NOTICE_DAYS`, 월 구독은 보내지 않음 L9)를 쓰고, 웹 구독이면 증적(kind `recurring_notice`, `channel=server`)에도 남긴다. 무료 체험 → 유료 전환, 가격 인상처럼 법이 따로 정한 고지는 앱이 `POST /iap/web/consents`로 남긴다(16.15)

### 16.6.1 공급자가 갱신하는 구독(Stripe Billing, `state_owner = provider`)

- 켜는 법: 공급자가 `iap.SubscriptionProvider`(`GetSubscription`, `SetAutoRenew`)와 `iap.Preparer`를 구현하면 된다. 지금은 Stripe다. 상품은 `iap_products`의 `kind='subscription'`, 주기는 `iap_plans.period`(`month`·`year`), 금액은 `iap_web_prices`에 둔다(빌링키 정기 결제와 같은 표)
- 시작: `POST /iap/web/checkout` `{route, productId, planId?}`. 한 번 결제와 같은 길이다. 대상(`target`)은 쓰지 않는다. 같은 권한이 이미 유효하면 `409 iap_already_entitled`(사용자 잠금 안에서 한 번 더 본다)
  - Stripe: Checkout Session `mode=subscription`, `price_data.recurring.interval`, 구독 metadata에 주문 번호. 결제창이 끝나면 세션의 `subscription`·`invoice`로 구독과 첫 인보이스를 안다
  - 고른 요금제는 결제 줄에 칸이 없어 공급자 세션 metadata(`plan_id`)에 실어 두고 결제 조회로 돌려받는다(`Payment.PlanID`)
  - 첫 결제가 끝나면(확인·웹훅·대조 중 먼저 온 쪽) 같은 트랜잭션에서 원장 줄(`transaction_id` = 첫 인보이스 ID), 구독 줄(`original_id` = 공급자 구독 ID, 만료는 그 요금제 주기로 어림), 결제 줄의 `subscription_id`를 쓴다. 공급자 값은 알림·정기 처리가 다시 읽어 맞춘다(트랜잭션 안에서 공급자를 부르지 않는다)
  - 지급하지 않고 오류로 남기는 경우(대조가 다시 시도하고 운영자가 본다): 구독 상품인데 공급자가 구독 ID를 주지 않음(기간 없는 권한이 되지 않게), 첫 인보이스 ID가 없음, 요금제가 여럿인데 어느 것인지 모름
  - 결제 중에 계정이 지워졌으면 주인 없는 구독 줄(자동 갱신 켜짐)을 만든다. 아래 계정 삭제 규칙대로 해지된다
  - 결제창을 둘 열어 둘 다 결제하면 둘 다 넣고 경보를 낸다. 운영자가 공급자 화면에서 하나를 해지·환불한다
- 갱신 일정(`iap_web_subscriptions`)은 두지 않는다. 키트는 청구하지 않는다
- 반영: 공급자 알림(Stripe `invoice.*`, `customer.subscription.*`)은 구독 ID만 꺼내 알림 테이블에 넣고(`target_kind=subscription`), 처리할 때 구독을 다시 읽는다. 알림을 놓쳐도 정기 처리가 만료 1시간 전부터 다시 읽는다(같은 구독은 30분에 한 번, 유예가 끝나고 30일까지)
  - 이용 중(Stripe `active`·`trialing`): `paid`, 만료 = 공급자 기간 끝. 결제된 최근 인보이스마다 원장 줄 하나(인보이스 ID로 한 번만), 결제 완료 고지
  - 재시도 중(Stripe `past_due`): 만료는 그대로, `grace_until` = 만료 + 3일, `billing_retry`. 결제 실패 고지
  - 끝(Stripe `canceled`·`unpaid`·`incomplete_expired`)·멈춤: `inactive`, 남은 기간을 지금에서 끊는다
  - 환불로 회수한(`revoked`) 구독은 되살리지 않는다
  - API 판: 기간 끝은 구독(옛 모양)과 구독 항목(`items.data[].current_period_end`, 2025-03-31 basil)을 둘 다 읽고, 인보이스의 구독은 `subscription`(옛 모양)과 `parent.subscription_details.subscription`(basil)을 둘 다 읽는다. 해지 예약은 `cancel_at_period_end`와 `cancel_at`을 둘 다 본다
- 해지·해지 취소: 빌링키와 같은 `POST /iap/web/billing/cancel`·`resume` `{originalId}`. 공급자에 기간 끝 해지를 걸거나 풀고(Stripe `cancel_at_period_end`), 돌아온 구독으로 맞춘다. 공급자를 부르지 못하면 `502 iap_provider_unavailable`. 해지 증적(kind `cancel`)과 해지 접수 고지는 빌링키와 같다
  - 키트에서 끝난 구독(`paid`가 아니거나 만료·유예가 지남)은 공급자를 부르지 않고 `409 iap_subscription_ended`(회수한 구독의 갱신을 다시 켜지 않게). 공급자가 확정 거절해도(Stripe: 끝난 구독은 고칠 수 없다) 구독을 다시 읽고 409
- 목록: `GET /iap/web/billing`의 `subscriptions`에 함께 나온다. `renewedBy`가 `provider`다(`kit`은 빌링키). 카드는 공급자 화면(Stripe Customer Portal)에서 바꾼다
- 계정 삭제: 구독 줄의 주인이 비면(`ON DELETE SET NULL`) 정기 처리가 공급자에 해지를 걸고 `auto_renew`를 끈다. 실패하면 경보를 내고 다음 바퀴에 다시 한다(15.2)
- 하지 않는 것: 구독 결제의 환불·분쟁 반영(첫 결제 포함), 무료 체험, 요금제 바꾸기, 수량
  - Stripe 구독 결제창은 PaymentIntent가 없어 키트의 취소(16.7)가 거절된다. 운영자는 Stripe 화면에서 환불하고 구독을 바로 해지한다. 해지가 반영되면 권한이 끝난다. 원장 줄은 `paid`로 남는다(회계 장부와 정산 대사에서 차이로 보인다)

### 16.7 취소·부분 취소

- 운영자: `POST /admin/iap/web/payments/{id}/cancel` `{amount?, reason}`. `amount`는 최소 단위 정수, 없으면 남은 전액. 사유는 200자까지 필수
  - 멱등 키 `cancel:<payment_id>:<지금까지 취소한 금액>:<이번 금액>`. 같은 단추를 두 번 눌러도(앞 요청의 결과를 몰라도) 같은 키라 한 번만 나간다. 앞 취소가 반영된 뒤의 새 부분 취소는 새 키다
  - `paid`·`partial_canceled`만 취소한다(`409 iap_not_cancelable`). 남은 금액보다 많으면 `400 iap_cancel_over_balance`. 공급자가 거절하면 `422 iap_cancel_rejected`, 결과를 모르면 `502 iap_provider_unavailable`(다시 눌러도 된다)
  - 취소 기록(`iap_payment_cancels`)의 `requested_by`는 `admin` 또는 `admin:<이름>`, `reason`은 운영자가 적은 사유다
  - 목록 `GET /admin/iap/web/payments`(`?user&state&route&order&before`, 최근 것부터 100건, `next`), 한 건 `GET /admin/iap/web/payments/{id}`(취소 기록 포함)
- 공급자 쪽에서 취소된 것(공급자 관리 화면, 가상 계좌 환불)은 웹훅·대조가 다시 조회해 반영한다
- 권한
  - 전액 취소(`canceled_amount = amount`): 원장 줄 `state='revoked'`(5.5). 이벤트 `refund`. 구독 회차면 그 구독도 스토어 환불과 같이 회수(9장)
  - 부분 취소: 금액만 줄인다. 권한·수량은 그대로다(구글 부분 환불과 같은 규칙). 수량을 돌려받으려면 운영자가 남은 금액 전액을 취소하고 새로 판다
- 분쟁 중인 결제는 취소하지 않는다(`409 iap_disputed`)

### 16.8 분쟁(차지백)

- 상태: `disputed`. 분쟁 기록 `iap_payment_disputes`(결제, 공급자 분쟁 ID 유일, 상태 `open`·`won`·`lost`·`withdrawn`, 금액, 응답 기한, 열린·닫힌 시각). 한 결제에 분쟁이 여럿일 수 있다. 사기 조기 경고는 상태를 바꾸지 않고 기록과 경보만 한다
- 권한: 열리면 정지(원장 줄 `state='disputed'`, 권한 계산에서 빠짐. 지금 원장 `state`의 CHECK는 `paid`·`revoked`뿐이다. `disputed`는 분쟁을 구현할 때 이벤트 트리거(015)·회계 장부(009)와 함께 더한다(019에는 없다). `Rules.KeepDuringDispute`로 유지할 수 있다) → 지면 `revoked` → 이기거나 철회되면 `paid`로 되돌린다. 늦게 이기는 경우가 있어 `revoked`에서 `paid`로 가는 전이를 닫지 않는다
- 이벤트: 열림 `dispute`, 이김·철회 `dispute_won`, 짐 `refund`
- 증거 제출은 공급자 화면에서 한다. 키트는 응답 기한 경보만 낸다

### 16.9 대조와 결과 모르는 호출 닫기

- 정기 작업(9장 정기 대조와 같은 잠금)이 `check_after`가 지난 `pending`·`unknown`·`waiting_deposit` 결제를 `id` 순으로 100건씩 공급자에 다시 묻는다. `unknown`은 조회 대신 같은 멱등 키로 승인을 다시 부른다(처리됐으면 같은 답, 안 됐으면 지금 처리). 결제창 값(`params`)은 저장하지 않았으므로 다시 부를 때는 없이 부른다. 결제 키도 없는 `unknown`(승인 뒤에야 키가 생기는 PG)은 공급자가 `iap.OrderLookup`이면 주문 번호로 묻고, 아니면 24시간 뒤 경보와 함께 닫는다. 결제 키가 없는 `pending`(승인을 부른 적 없음)은 공급자를 부르지 않고 기한이 지나면 `expired`로 닫는다. 간격: 결과 모름은 1분에서 시작해 최대 1시간, 입금 대기는 1시간(입금 기한이 더 이르면 기한 5분 뒤). 결과 모름은 24시간 안에 닫히지 않으면 경보를 내고 `expired`로 둔다. 어댑터가 수단마다 `check_after` 간격을 정한다(카드 승인 결과 모름 1분, 가상 계좌 1시간 등)
- 묻는 결과로 16.4 전이를 한다. `expires_at`이 지나도록 정해지지 않으면 `expired`(입금 기한, 결제창 방치)
- `expired`·`failed`인데 공급자가 나중에 `DONE`을 알리면 지급한다(돈을 받았으면 권한을 준다). 운영 경보를 함께 낸다
- 버린 세션(세션 키가 있는 `expired`, 16.5)은 `check_after`가 오면 한 번 조회한다. 결제가 끝나 있으면 위처럼 늦은 결제로 주고, 아니면 `check_after`를 비워 더 묻지 않는다
- 정산 대사(#108, `ledger`와 `web_payments` 모듈이 둘 다 있어야 한다): 공급자 정산 API(`iap.Settler`)에서 한 달 내역을 받아 원장과 맞춘다. 받은 내역은 보관하지 않는다. 결과는 스토어 대사와 같은 `iap_recon_items`에 `kind = "pg:<route>"`로 남고, 처리 표시도 같은 경로(`POST /admin/iap/recon/items/{id}/resolve`)다
  - `POST /admin/iap/recon/pg/{route}/sync {period: "YYYY-MM", timezone?}`(기본 `Asia/Seoul`), `GET /admin/iap/recon/pg/{route}?period&status[&limit&before]`
  - 주문 번호마다 한 줄. 보고서 쪽은 그 달 정산 내역의 결제 합·취소 합·수수료·정산액, 원장 쪽은 그 달에 승인됐으면 결제 금액과 그 달에 생긴 취소 기록의 합
  - 상태: `matched`, `mismatch`(`amount`, `refund`, `currency`, `dispute`, `period` = 금액은 맞는데 승인 시각이 달 경계 너머), `only_store`(주문 번호를 못 찾은 줄은 `?<공급자 번호>` 키), `only_ledger`, `pending`(원장에만 있고 3일이 안 됨. 정산 내역은 다음 날부터 보인다)
  - 결제 줄이 있는 주문은 `fee_amount`, `settled_amount`, `settled_currency`, `settled_at`(지급일을 알면)을 적는다. 원장·장부의 다른 값은 고치지 않는다. 금액이 다르면 단위 혼동을 먼저 의심한다
  - 건별 정산 API가 있는 곳만 된다: 토스(`/v1/settlements`, 정산 매출일), Stripe(`/v1/balance_transactions`, 거래 시각), PayPal(`/v1/reporting/transactions`, 31일씩 나눠 부름). PortOne V2는 건별 수수료 API가 없고(콘솔 엑셀) 나이스 Start는 정산 API 문서가 "개발 중"이라 `422 recon_pg_unsupported`다
  - 실제 응답으로 확인하지 못한 것: 토스 취소 건 금액의 부호(절댓값으로 받는다), PayPal 환불 줄에 `custom_field`가 오는지(없으면 같은 응답의 원 거래에서 이어받는다), Stripe 결제 줄의 `metadata`(없으면 PaymentIntent로 Checkout Session을 찾는다). 토스 정산 API는 한 번에 60초까지 걸린다고 해서 `TossConfig.Client`의 시간 제한을 그보다 길게 두어야 한다

### 16.10 앱 사용자 잇기와 두 경로로 산 경우

- 결제 시도는 시작할 때 로그인한 사용자에 묶인다. 승인·웹훅은 주문 번호로 그 사용자를 찾는다. 결제창 안에서 사용자가 바뀌지 않는다
- 권한은 경로와 상관없이 합집합이다: 스토어 구독, 웹 구독, 한 번 산 상품, 운영자 지급 중 하나라도 유효하면 있다(3.1 `entitlements`)
- 결제창을 열 때 같은 권한이 이미 유효하면(어느 경로든) `409 iap_already_entitled`로 막는다. 그래도 두 경로 구독이 겹치면(다른 기기에서 동시에) 나중 것이 공급자가 갱신하는 구독(16.6.1)일 때 운영자 경보(`duplicate web subscription paid`)를 낸다. 운영자가 한쪽을 해지·환불한다. 자동으로 해지하지 않는다
- 웹 구독은 애플·구글 구독 관리 화면에 보이지 않는다. 해지는 앱이 `/iap/web/billing/cancel`이나 공급자 고객 화면(Stripe Customer Portal)으로 안내한다
- 만료 시각이 지났는데 갱신 결과가 아직 없으면 바로 회수하지 않고 다시 조회해 확정한다(공급자 갱신 확인이 늦게 오는 경우)

### 16.11 금액과 통화

- 내부: 정수 + 통화 코드(ISO 4217 대문자) 한 쌍. 실수를 쓰지 않는다. 통화가 다른 값끼리 더하지 않는다
- 공급자 단위 변환은 어댑터 출구 한 곳에서만 한다: 토스 원 정수, Stripe 최소 단위(ISK 같은 예외가 있다), 구글 보고 micros
- 원장 `price_milli`는 `amount × 1000 / 10^지수`로 채운다(기존 칸과 같은 뜻). micros(백만분의 1)는 milli보다 잘아 손실이 생길 수 있으므로 보고용 금액은 원 단위 정수에서 다시 만든다
- 규격 시험에 KRW, JPY, USD, ISK, 3소수 통화(KWD) 왕복 사례를 넣는다
- 세액은 공급자 값을 그대로 적고 다시 계산하지 않는다

### 16.12 세금·위치·환율 칸(5단계용, #105에서 만든다)

- 판매 주체 `merchant_of_record`(`self`, `store`, MoR 이름), 세금 징수 주체 `tax_collected_by`(`self`, `store`, `mor`, `none`)
- `gross_amount`, `net_amount`, `tax_amount`, `tax_rate_bp`, `tax_type`, `tax_jurisdiction`, `price_includes_tax`
- 고객 국가 `customer_country`와 증거(`billing_address`, `ip`, `card_country`, 값, 출처, 시각) 배열, 증거끼리 다르면 `evidence_conflict`
- 고객이 본 금액·통화(presentment), 정산 금액·통화·환율·환율 출처·시각(settlement). 키트는 환산하지 않고 공급자가 준 값을 적는다
- 허용 국가 훅: `Rules.WebCountryAllowed(ctx, evidence) bool`. 없으면 모든 나라를 받는다. 키트는 판단하지 않는다

### 16.13 멱등 키

- 공급자 호출의 멱등 키는 안정적인 값으로 만든다: `confirm:<order_id>`, `renew:<original_id>:<회차>:<시도>`, `cancel:<payment_id>:<지금까지 취소한 금액>:<이번 금액>`. 시각, 사용자 번호, 이메일을 넣지 않는다
- 공급자마다 키 수명이 다르다(토스 15일, Stripe 24시간). 다시 부르는 작업은 짧은 쪽(24시간) 안에 끝낸다. 그 뒤에는 조회로 확인한 다음 새로 부른다
- 토스 `409 IDEMPOTENT_REQUEST_PROCESSING`은 "같은 키로 나중에 다시"로 다룬다(결과 모름, `unknown`)
- 웹 결제 경로(`/iap/web/*`)의 앱 요청 멱등은 주문 번호가 맡는다(같은 주문을 다시 confirm해도 한 번만 지급)

### 16.14 웹훅 수신

- 경로: `POST /iap/notifications/{route}`(3.7과 같은 자리). 본문을 파싱하기 전에 원본 바이트를 보존한다(서명이 원본에 걸린다)
- 순서
  1. 서명 확인. 키는 목록(바꾸는 동안 둘), 시각 차 5분까지, 시간이 같은 비교
  2. `iap_notifications`(5.7)에 `(route, notification_id)` 유일로 넣는다. 공급자 이벤트 ID가 없으면(토스 `PAYMENT_STATUS_CHANGED`, 전송마다 바뀌는 `transmission-id`는 쓰지 않는다) `(결제 키, 상태, 공급자 시각)`의 해시를 쓴다
  3. 바로 2xx(토스 10초, PortOne 30초 제한)
  4. 처리: 주문 번호로 결제를 찾고, 사용자 잠금 → 공급자 조회 → 16.4 전이 → 같은 트랜잭션에서 원장·이벤트
- 모르는 이벤트 종류와 칸은 무시한다(공급자가 알리지 않고 더한다)
- 가상 계좌 입금 알림(토스 `DEPOSIT_CALLBACK`)은 결제 객체가 아니다. 받을 때 주문 번호로 결제 키를 찾아 공급자에 조회하고, 본문의 `secret`을 조회한 결제의 `secret`과 시간이 같은 비교로 맞춘 뒤에 넣는다(틀리면 401). `secret`은 저장하지 않는다(`raw`에서도 지운다)
- 웹훅 원문은 저장하지 않는다. 입금 `secret`, 가상 계좌 번호, 구매자 연락처가 들어 있을 수 있다. 어느 결제인지만 적고 상태는 조회로 정한다
- 조회한 결제의 환경(시험·실연동)이 주문과 다르면 주지 않고 `conflicted`로 둔다. PortOne은 API Secret 하나로 두 채널을 모두 조회하므로 `channel.type`을 본다
- 앱이 보낸 결제 키가 공급자에 없거나 다른 주문의 것이면 그 주문의 `provider_key`를 비운다. 남겨 두면 그 키의 진짜 주문을 확인할 수 없다
- 서명 키를 주지 않으면(토스 `IAP_TOSS_WEBHOOK_KEYS`) 서명을 보지 않는다. 본문을 믿지 않고 조회로 정하므로 위조 본문으로는 지급되지 않는다. 서명이 틀리면 401(공급자가 다시 보낸다), 풀 수 없는 본문은 200으로 받고 버린다

### 16.15 결제 증적

- `iap_consents`: 사용자, 종류(`terms`, `recurring_notice`, `cancel`, `withdrawal`), 문구 판, 채널(앱, 웹), 시각, 결제·구독 참조. 줄을 지우지 않는다(5.9 보관 기간을 따른다)
- 키트는 적기만 한다. 어떤 문구를 언제 보일지, 청약 철회 기간과 환불액 계산은 앱과 [`LEGAL.md`](LEGAL.md)가 정한다
- `POST /iap/web/consents` `{kind, version, ref?, channel?}`(채널 `app`·`web`, 기본 `app`) → `201 {id}`로 앱이 남긴다. 약관 동의(`/iap/web/billing/confirm`의 `termsVersion`), 해지(`/iap/web/billing/cancel`)와 정기 결제 사전 고지(16.6)는 키트가 스스로 남긴다

### 16.16 이벤트(14장)에 더하는 것

- 기존 `reason`을 그대로 쓴다: 지급 `purchase`, 갱신 `renew`, 회수 `refund`, 만료 `expire`
- 더하는 `reason`: `dispute`(분쟁으로 정지), `dispute_won`(분쟁 뒤 복구). 받는 쪽은 모르는 `reason`을 "다시 읽기"로 다루므로(14장) 깨지는 변경이 아니다
- 대기·결과 모름·입금 대기는 권한이 바뀌지 않으므로 이벤트를 내지 않는다

### 16.17 하지 않는 것

- 카드 번호·CVC를 받는 경로·칸·로그. 결제창 안에 넣는 위젯(iframe)을 쓰면 그 페이지의 스크립트 관리가 앱의 책임이 된다는 것을 문서에 적는다(PCI SAQ A 판정은 카드사·심사 기관의 일)
- 여러 공급자 가중치 배분, 장애 자동 차단, 분할 정산, 여러 상점
- 가상 계좌의 환불 계좌 받기, 입금 부족·초과 처리(상태와 기한만)
- 지역별 결제 화면 판단, 세금 계산, 환율 환산(애플·구글 외부 거래 보고의 세금·환율도 앱이 준다, 16.20·16.21)

### 16.19 공급자별 차이

| 공급자(`route`) | 결제 키 | 결제창 준비(`Prepare`) | 승인(`Confirm`) | 멱등 | 웹훅 확인 | 통화 |
|---|---|---|---|---|---|---|
| 토스 `toss` | `paymentKey`(결제창이 줌) | 부르지 않음. 수단만 SDK `method`로 | `POST /v1/payments/confirm` | `Idempotency-Key` | HMAC(선택), 입금 알림은 `secret` 비교 | KRW |
| PortOne V2 `portone` | 결제 번호 = 주문 번호 | 부르지 않음. SDK 값(`storeId`, `channelKey`, `paymentId`, `payMethod`) | 조회. 수동 승인 채널이면 `params.paymentToken`으로 `/confirm` | 없음. 같은 결제 번호는 한 번만 성공, 취소는 `currentCancellableAmount` | Standard Webhooks(선택) | 최소 단위 정수 |
| Stripe `stripe` | Checkout Session ID(`cs_…`) | 세션 만들기, `url`로 보냄 | 조회(`payment_status=paid`) | `Idempotency-Key` | `Stripe-Signature`(선택) | 최소 단위 정수(3자리 통화는 끝자리 0) |
| PayPal `paypal` | PayPal 주문 ID | 주문 만들기, 승인 `url`로 보냄 | 승인된 주문만 capture(`NeedsConfirm`) | `PayPal-Request-Id` | 검증 API(선택, 실패하면 401로 다시 받음) | 10진 글자. KRW 없음 |
| 나이스페이 `nicepay` | `tid`(인증 뒤 생김) | 부르지 않음. SDK 값(`clientId`, `orderId`, `amount`, `method`, `returnUrl`) | 인증 서명 확인 뒤 `POST /v1/payments/{tid}`. 다시 부르면 조회만. 키 없는 결과 모름은 주문 번호(오늘·어제 KST)로 조회 | 없음. 취소는 요청마다 고유한 `orderId` | 본문 `signature`(필수), 답은 `OK` | KRW |
| KG이니시스 `inicis` | `tid`(승인 뒤에야 생김, 확인 요청의 `providerKey`는 비움) | 부르지 않음. 서명한 결제창 값(`mid`, `oid`, `price`, `timestamp`, `signature`, `verification`, `mKey` 등)과 스크립트 주소 `stdjsUrl` | 인증 결과(`resultCode`, `authToken`, `authUrl`, `netCancelUrl`, `idc_name`)로 `authUrl`에 승인. 주소는 `{fc,ks,stg}stdpay.inicis.com`(https, `idc_name`과 같은 센터)의 `/api/payAuth`, `/api/netCancel`만 쿼리 없이 받는다. 결과 모름과 금액 불일치는 망취소(`netCancelUrl`), 다른 주문의 승인은 망취소하지 않고 거절과 경보, 키 없는 결과 모름은 INIAPI 조회(`oid`) | 없음. 취소는 먼저 조회해 남은 금액을 보고, 결과를 모르면 다시 조회해 줄었는지로 판단 | 가상 계좌 입금 통보는 서명이 없다(본문을 믿지 않고 조회, 보낸 IP는 앞단에서 확인). 답은 `OK` | KRW |
| NHN KCP `kcp` | `tno`(승인 응답에 처음 나옴. 확인 요청은 비움) | 부르지 않음. PC 결제창 값(`site_cd`, `ordr_idxx`, `good_mny`, `good_name`, `pay_method`, `Ret_URL`). `IAP_KCP_MOBILE`이면 거래등록(`/trade/register.do`)을 불러 `approval_key`·`PayUrl`도 준다 | `params`의 `enc_data`·`enc_info`·`tran_cd`·`pay_type`으로 `POST /gw/enc/v1/payment`(서비스 인증서 `kcp_cert_info`, `ordr_mony`·`pay_type`·`ordr_no`로 KCP가 금액·수단·주문을 맞춰 봄). 거래 조회 API가 없어 결과 모름은 닫을 수 없다(`Get`은 늘 결과 모름, 키 없는 결과 모름은 24시간 뒤 경보와 함께 닫힘) | 없음. 부분 취소는 남은 금액(`rem_mny`)을 같이 보내 KCP가 어긋난 재시도를 거절하게 한다 | 카드·이체·휴대폰은 알림이 없다. 가상계좌·에스크로 알림은 서명이 없어 받지 않고, 답은 `result=0000` | KRW |

- KCP는 취소를 `POST /gw/mod/v1/cancel`로 하고, `site_cd^tno^mod_type`을 가맹점 개인키로 SHA256withRSA(PKCS#1 v1.5) 서명해 Base64로 `kcp_sign_data`에 싣는다(`STSC` 전액, `STPC` 부분). KCP에는 결제 조회가 없어서 남은 금액과 취소 합계를 어댑터가 알 길이 없다. 그래서 키트가 `CancelRequest.Payment`(주문 번호, 승인 금액, 이미 반영된 취소)를 채워 주고, 어댑터는 그 위에 이번 취소를 얹은 결제를 돌려준다. 조회가 되는 공급자는 이 값을 쓰지 않는다
- KCP 결과: `res_cd` `0000`이 성공이고 그 밖은 확정 거절이다. 시간 초과·5xx·읽을 수 없는 답·`res_cd` 없는 4xx(인증서 설정 실수 포함)는 결과 모름이다. 승인 금액이 주문과 다르면(KCP가 `ordr_mony`로 거절하는 게 정상) 승인된 건을 바로 전액 취소하고 거절로 닫는다
- KCP 환경: 서비스 인증서(`IAP_KCP_CERT`)는 모든 서버 호출에, 개인키(`IAP_KCP_PRIVATE_KEY`)는 취소 서명에만 쓴다. 인증서·키가 틀리면 그 공급자만 켜지지 않고 `iap alert:` 로그가 남는다
- 웹훅이 우리 결제 키가 아닌 번호를 가리키면(Stripe 환불·분쟁의 PaymentIntent, PayPal capture) 그 번호로 공급자에 물어 주문을 찾는다
- 키 오류(401·403)는 결과 모름으로 둔다. 우리 설정 실수라 고칠 때까지 같은 답이고, 실패로 닫으면 결제된 돈을 놓친다

### 16.18 정한 것(2026-12-18)

- 웹 가격표는 키트 테이블(`iap_web_prices`)에 둔다. 운영자 화면에서 바꾸고 Go판·Java판이 같은 값을 읽는다
- 빌링키는 앱이 준 키로 암호화해 둔다(16.6)
- 토스 결제 화면의 기본은 결제창 redirect다. 결제위젯(페이지에 UI를 넣는 방식)은 앱이 고를 수 있지만 그 페이지의 스크립트 관리는 앱의 책임이다(16.17)
- Go판을 먼저 만들고 규격 시험을 통과한 뒤 Java판이 따라간다. 그동안 11장 표에 "없음"으로 적는다. 마이그레이션은 처음부터 함께 쓴다

### 16.20 애플 외부 구매 보고(External Purchase Server API, #113)

- 대상: 앱 안에서 StoreKit 외부 구매 API(안내 시트, 링크 열기, 커스텀 링크)로 웹 결제를 안내해 외부 구매 토큰을 받는 앱(EU, 일본, 브라질 등). 토큰마다 그 토큰으로 일어난 거래를 애플에 보고한다. 거래가 없었던 토큰도 보고한다
  - 대한민국 외부 결제 권한은 한국 전용 앱에서만 쓰고 애플 인앱 결제와 같은 앱에 둘 수 없다. 보고도 이 API가 아니라 애플이 정한 양식이다. 키트는 다루지 않는다
  - 기한: 달이 끝난 뒤 15일 안(EU 지원 문서). 키트는 정기 처리마다 바로 보낸다
- 켜는 법: `Kit.AppleExternal`(`iap.AppleExternalFromEnv`, `IAP_APPLE_EXTERNAL_REPORTS=on`, 애플 스토어 키를 그대로 씀)과 `Kit.ExternalTax`. web 모듈(020)이 필요하다
  - `ExternalTax`가 없으면 거래 줄을 만들지 않는다(세율·환율을 키트가 모른다). 거래 없음·모르는 토큰 보고만 한다
  - Java: `IAP_APPLE_EXTERNAL_REPORTS=on` 또는 `iapkit.apple.external-reports=on`, 세금은 `IapExternalTax` 빈. 경보에는 요청 ID와 오류 코드만 싣는다(Go판은 토큰 ID와 애플의 사유 문장도 싣는다)
- 토큰: 서명 없는 base64url JSON(`externalPurchaseId`, `bundleId`, `appAppleId`, `tokenCreationDate`, 커스텀 링크만 `tokenType`·`tokenExpirationDate`). `externalPurchaseId`가 `SANDBOX`로 시작하면 샌드박스이고 샌드박스 주소로만 보낸다
  - 앱: `POST /iap/web/apple/tokens` `{token}` → `{externalPurchaseId, tokenType, expiresAt?}`. 우리 앱(번들 ID)의 토큰만 받는다. 같은 토큰을 다시 보내도 된다. 다른 계정의 토큰이면 `409 iap_external_token_taken`. 주인 없는 토큰(알림으로 먼저 알았거나 계정을 지움)은 보낸 사람에게 붙는다
  - 토큰은 서명이 없고 애플에 조회할 API도 없다. 그래서 지어낸 토큰이 거절 보고·경보를 넘치게 하지 못하게 묶는다: 제출 속도(1분 30번), 결제 없이 보고를 기다리는 토큰은 사용자마다 20개(넘으면 `429 iap_external_too_many`), 만든 시각이 한 시간 넘게 앞날짜면 400
  - 애플 알림 `EXTERNAL_PURCHASE_TOKEN`(서명됨): 토큰을 주인 없이 넣고(`source=notification`) 알림을 닫는다
- 결제: `POST /iap/web/checkout`의 `externalPurchaseId`. 이 사용자의 토큰이고, 결제 환경과 같고, 만료 전이고, 아직 거래 없음·모르는 토큰으로 보고하지 않은 것이어야 한다(아니면 400·409). 결제 줄 `external_purchase_id`에 적는다. 구독 회차(Stripe 인보이스, 빌링키 회차)는 그 구독 첫 결제의 토큰을 따른다
- 거래 줄(`iap_external_lines`, 정기 처리)
  - BUY: 토큰으로 일어난 원장 줄마다 하나. 한 번 사는 상품은 `ONE_TIME_BUY`(수량 1), 구독은 `SUBSCRIPTION`. 구독의 첫 줄은 `SUBSCRIPTION_START`(돈 낸 날 0), 다음 줄은 `RENEWAL`(구독 시작 줄을 가리키고, 돈 낸 날은 시작부터 이번 기간 시작까지). 기간은 원장의 서비스 기간
  - REFUND: BUY 줄이 있는 결제의 취소 기록마다 하나. 금액과 세금은 원래 줄에서 취소 비율로 나누고, `netAmountTaxExclusive`는 원래 세금 제외 금액에서 지금까지(이번 포함) 환불한 것을 뺀 값
  - 금액: 보고 통화의 milli-units(1 = 1/1000). 세금 포함 = 원장 금액, 세금 = `ExternalTax`가 준 값, 제외 = 포함 - 세금. 결제 통화가 애플 보고 통화 목록에 있으면 그 통화로(환율 없음), 없으면 EUR·USD와 환율. 어기면 줄을 만들지 않고 경보
  - 줄 하나는 한 번만 만든다(원장 줄·취소 기록마다 유일)
  - BUY 줄은 원장 줄 번호와 구독(경로, 원래 거래 ID)을 외래 키 없이 적어 둔다(022, #146). 탈퇴로 원장 줄이 보관 정리에 옮겨진 뒤에 온 취소·갱신도 BUY 줄과 구독 시작 줄을 찾는다. 022 전에 이미 원장 줄이 옮겨진 BUY 줄은 되살리지 못한다
- 보고(`iap_external_reports`): 본문을 먼저 적고, 보내기 전에 시도 횟수를 커밋한다. 두 번째 시도부터는 같은 `requestIdentifier`를 먼저 조회해 받았으면 끝, 없으면 다시 보낸다. 그래서 보낸 직후 꺼져도 받은 보고를 다시 보내 중복 400을 맞지 않는다
  - 결과를 모르면(401·429·5xx·연결 끊김) 기다렸다가(1분에서 6시간까지 늘림) 다시 한다
  - 400은 애플이 하나도 받지 않은 것이다. 한 번 더 조회해 없으면 `rejected`로 두고 경보한다
  - 운영자: `GET /admin/iap/web/apple/reports?state=rejected`로 보고, `POST /admin/iap/web/apple/reports/{id}/requeue`로 푼다. 보고는 `requeued`로 닫고 줄은 다음 정기 처리가 새 요청 ID로 다시 묶는다. `{rebuild: true}`면 줄을 지워 지금의 `ExternalTax`로 다시 만든다(세금·환율을 고친 뒤. 다른 보고의 줄이 가리키는 줄이면 409). 거래 없음·모르는 토큰 보고면 토큰을 다시 판단한다
  - `LINE_ITEM`: 아직 보내지 않은 줄을 토큰마다 묶어(한 건에 100줄까지)
  - `NO_LINE_ITEM`: 앱이 보낸 토큰인데 줄도, 진행 중이거나 끝난 결제도 없이 기한(커스텀 링크는 만료, 그 밖은 만든 지 7일)이 지났다. 애플은 10일 뒤 `UNREPORTED` 알림을 보낸다
  - `UNRECOGNIZED_TOKEN`: 알림으로만 알았고 하루가 지나도 앱이 보내지 않았다
- 하지 않는 것: 정정 보고(`restatement`, `erroneouslySubmitted`), `DUPLICATE_TOKEN`(같은 활성 기간의 ACQUISITION·SERVICES 토큰), 빌링키 카드 등록 경로의 토큰 연결, 커스텀 링크를 누른 뒤 7일 안 결제 세기, 수수료 계산
- 근거(2026-12-19 확인): developer.apple.com의 External Purchase Server API(보고·조회·줄 칸·오류), StoreKit 토큰 문서, EU·대한민국 지원 문서

### 16.21 구글 대체 결제·외부 혜택 거래 보고(Play Developer API `externaltransactions`, #114)

- 대상: Google Play의 사용자 선택 결제(user choice billing), 대체 결제만(alternative billing only), 외부 혜택(external offers)으로 앱 밖에서 끝난 거래. 구매가 끝난 뒤 24시간 안에 구글에 보고하고, 환불도 보고한다. 보고한 거래에 구글이 수수료를 매긴다(라이선스 테스터 거래는 매기지 않는다)
  - 프로그램 신청, 지역별 수수료율, 사용자에게 보이는 선택 화면은 Play Console과 앱의 일이다. 키트는 보고만 한다
- 켜는 법: `Kit.GoogleExternal`(`iap.GoogleExternalFromEnv`, `IAP_GOOGLE_EXTERNAL_REPORTS=on`, 구글 스토어 키를 그대로 씀. Play Console 권한 "주문 및 구독 관리")과 `Kit.ExternalTax`(`Store`가 `google`이면 `TaxCountry`는 사용자 세금 주소의 두 글자, 인도는 `AdministrativeArea`도. 보고 통화·환율은 쓰지 않는다). web 모듈(021)이 필요하다
  - Java: `IAP_GOOGLE_EXTERNAL_REPORTS=on` 또는 `iapkit.google.external-reports=on`, 세금은 `IapExternalTax` 빈. 경보에는 거래 ID, 상태, 사유 코드만 싣는다(Go판은 구글의 사유 문장도 싣는다)
- 결제: 앱이 Play Billing Library에서 받은 `externalTransactionToken`을 `POST /iap/web/checkout`의 `googleExternalToken`으로 넘긴다. 결제 줄 `google_external_token`에 적는다. 애플 토큰과 함께 줄 수 없다. 구독 회차는 그 구독 첫 결제의 토큰을 따른다
- 거래(`iap_google_external_txns`, 정기 처리): 토큰으로 일어난 원장 줄마다 하나. ID는 무작위 `iapkit-t…`(개인 정보 없음, `[a-zA-Z0-9_-]` 63자 이하. DB 번호로 지으면 개발·운영 DB가 같은 패키지에 보고할 때 겹친다). 원장 줄 번호·구독은 외래 키 없이 적어 둬서, 탈퇴로 원장 줄이 보관 정리돼도 뒤에 오는 취소·갱신이 거래를 찾는다
  - 한 번 구매: `oneTimeTransaction.externalTransactionToken`
  - 구독: 첫 거래는 `recurringTransaction.externalTransactionToken`, 갱신은 `initialExternalTransactionId`(첫 거래 ID). 둘 다 `externalSubscription.subscriptionType = RECURRING`. 갱신은 첫 거래가 보고된 뒤에 보낸다
  - 금액: 거래 통화의 micros. 세전 = 원장 금액 - 세금, 세금 = `ExternalTax`가 준 값. `transactionTime`은 원장의 구매 시각, `userTaxAddress.regionCode`는 `TaxCountry`
- 환불(`iap_google_external_refunds`): 거래가 있는 결제의 취소 기록마다 하나. 세전 금액은 원래 세전 금액에서 취소 비율로 나눈다. 같은 거래의 환불은 앞의 것이 보고된 뒤 차례대로 보낸다
  - 부분 환불은 `partialRefund{refundId = 무작위 iapkit-r…, refundPreTaxAmount}`. 구글은 부분 환불이 남은 세전 금액보다 작아야 하므로, 결제를 다 돌려주는 환불(또는 나눈 값이 남은 것 이상인 환불)은 `fullRefund`로 보낸다
- 보내기: 본문을 먼저 적고, 보내기 전에 시도 횟수를 커밋한다. 결과를 모르면(401·429·5xx·연결 끊김) 기다렸다가(1분에서 6시간까지 늘림) 다시 하는데, 두 번째부터는 먼저 조회한다
  - 거래: 조회해서 있으면 끝, 없으면 만든다. 만들기가 409(같은 ID 있음)나 400이면 조회로 한 번 더 확인한다
  - 환불: 환불은 ID로 조회할 수 없다. 그래서 거래를 조회해 남은 세전 금액이 이 환불까지 뺀 값 이하인지(전액이면 `TRANSACTION_CANCELED`인지)로 닿았는지 본다. 같은 거래의 환불을 하나씩 보내므로 이렇게 셀 수 있다
  - 400·403(지원하지 않는 나라 등. 할당량 사유의 403은 결과 모름)은 구글이 받지 않은 것이다. `rejected`로 두고 경보한다. 결과 모름이 다섯 번 이어져도 경보한다(24시간 기한)
  - 운영자: `GET /admin/iap/web/google/reports?state=rejected`, `POST /admin/iap/web/google/reports/{id}/requeue`(`{rebuild?}`. `rebuild`면 지워서 지금의 `ExternalTax`로 다시 만든다. 갱신 거래나 환불이 가리키는 거래는 409)
- 하지 않는 것: 외부 혜택의 앱 설치 정보(`externalOfferDetails`), 외부 콘텐츠 링크(`externalContentLinkDetails`), 수동 보고에서 옮기기(`migratedTransactionProgram`), 선불 구독(`PREPAID`)·여러 번 나눠 내는 상품(`otherRecurringProduct`), 파트너 프로그램 코드, 수수료 계산, 빌링키 카드 등록 경로의 토큰 연결
- 근거(2026-12-19 확인): developers.google.com의 `externaltransactions` 참조(만들기·조회·환불, 칸, ID 규칙), developer.android.com의 "outside-gpb-backend"(24시간 기한, 구독 회차, 환불)

### 16.22 앱 SDK: 지역별 결제 경로 훅(#115)

- 앱 안 결제와 스토어 밖 결제 중 무엇을 보일지는 앱이 정한다. 나라마다 스토어 규칙(애플 외부 구매 권한, 구글 대체 결제·외부 혜택)과 법이 다르고 자주 바뀌어서 키트에 지역 표를 두지 않는다
- 경로: `store`(앱 안 결제), `web`(웹 결제), `appleExternal`(iOS, 16.20), `googleExternal`(Android, 16.21). 스토어 밖 경로는 어느 PG(`route`)로 팔지도 고른다
- 앱은 판단 함수를 넣는다(Flutter `IapPayments.instance.chooser`, RN `iap.payments.chooser`). `choose(productId)`가 이 함수에 다음을 넘긴다
  - `platform`: `ios`, `android`, `other`
  - `storefront`: 스토어 계정의 나라(대문자). iOS는 세 글자(KOR), Android는 두 글자(KR), 모르면 빈 값. Flutter는 `InAppPurchase.countryCode()`, RN은 `react-native-iap`의 `getStorefront`(있는 판만)
  - `webOffers`: 이 상품을 웹으로 파는 PG와 금액(`/iap/me`의 `web`)
- 키트는 고를 수 없는 답을 앱 안 결제로 돌린다: 웹으로 팔지 않는 상품·PG, iOS가 아닌 기기의 `appleExternal`, Android가 아닌 기기의 `googleExternal`. 판단 함수가 없으면 늘 앱 안 결제다
- 화면은 앱이 만든다. 이 훅으로 사용자의 선택을 미리 정하거나 거절한 사람에게 같은 안내를 다시 띄우지 않는다(각 스토어의 안내 화면 규칙, 전자상거래법 다크패턴 규제). 스토어 나라는 사용자가 있는 곳과 다를 수 있어 법이 요구하는 지역 판단의 증거로는 모자랄 수 있다
