# iapkit (서버 쪽 결제 키트)

[English](server.en.md)

앱 안 결제(Apple App Store, Google Play)를 처리하는 서버 패키지다. 책장한켠에서 떼어 냈고, 다른 앱에도 같은 방식으로 붙인다.

- 다른 언어로 서버를 만들 때의 규격(경로, 테이블, 잠금, 지급 판정): [`spec.md`](spec.md). 앱 쪽 패키지가 지키는 규칙: [`client-spec.md`](client-spec.md)
- 앱 쪽 짝: [`flutter/`](../flutter/README.md)(Flutter), [`react-native/`](../react-native/README.md)(React Native)
- 법·고지 체크리스트: [`LEGAL.md`](LEGAL.md)
- 결정 기록(책장한켠에서 내린 것): [`0001-iap-server-go.md`](https://github.com/covebook/covebook/blob/main/docs/adr/0001-iap-server-go.md)(서버·라이브러리), [`0002-iap-design.md`](https://github.com/covebook/covebook/blob/main/docs/adr/0002-iap-design.md)(설계 D1~D23), [`0003-iap-compliance.md`](https://github.com/covebook/covebook/blob/main/docs/adr/0003-iap-compliance.md)(법규 L1~L23)
- 운영 설정(스토어 콘솔·알림 주소·키): [책장한켠의 `iap-store-setup.md`](https://github.com/covebook/covebook/blob/main/docs/guides/iap-store-setup.md)

앱 서버가 Go·Java가 아니면 단독 서버로 켤 수도 있다(선택 사항, 한계가 있다): [`standalone.md`](standalone.md)

## 하는 일

| 일 | 어디 |
|---|---|
| 구매 확인: 앱이 낸 증거로 스토어에 다시 물어 지급 | `purchase.go` `POST /iap/purchases` |
| 원장: 거래 1건 1줄, 지우지 않음. 권한은 저장하지 않고 원장에서 계산 | `store.go`, `migrations/001_iap.sql` |
| 한 번 사는 상품의 대상(결제 의도)·상한(결제 중 예약) | `purchase.go` `POST /iap/intent` |
| 스토어 알림 받기(애플 App Store Server Notifications v2, 구글 RTDN Pub/Sub) | `notify.go` |
| 정기 대조: 밀린 알림, 확인 못 한 거래, 스토어 목록으로 빠진 환불 메우기, 넘김 환불 | `notify.go` `StartWorker` |
| 결제 고지 기록(알림함): 결제 완료, 실패, 만료, 환불, 갱신 예정, 넘김 | `notices.go` |
| 구매 내역, 사업자 정보, 운영자 통계 | `history.go` |
| 스토어 API 호출(서명 확인, 조회, 확인·소비, 환불) | `iap/` 하위 패키지 |
| 회계 장부(분개, 수익 인식, 월 마감)와 정산 보고서 대사. 왼쪽은 Go 파일, Java판은 `IapBooks`·`IapRecon` 계열 | `journal.go`, `recognize.go`, `period.go`, `admin_journal.go`, `admin_accounts.go`, `recon.go`, `recon_parse.go`. [아래 절](#회계-장부와-정산-대사) |

## 붙이는 법

### 1. 요구 사항

- 모듈: `github.com/dj258255/iapkit`, 패키지는 `kit/`(위 표의 Go 파일도 여기). 예전 주소(맨 위)도 별칭으로 계속 된다. 자기 `go.mod`를 가진 독립 모듈이다(앱 서버의 코드를 가져다 쓰지 않는다). 같은 저장소의 서버는 `replace ./iapkit`으로, 다른 저장소는 `go get`으로 쓴다
- Go: 키트 `go.mod`의 판(1.27). `net/http`의 메서드 경로 패턴(`"POST /iap/purchases"`)을 쓴다
- PostgreSQL: CI는 14로 시험한다. `hashtextextended`를 쓰므로 11 이상
- 앱 DB에 사용자 테이블. 기본은 `users (id BIGINT PRIMARY KEY)`. 키트 테이블이 이 테이블을 가리키고, 유저 단위 잠금에 `SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE`를 쓴다(FK를 가진 다른 테이블의 쓰기는 막지 않음)
  - 이름이 다르면 `Migrate`와 `New`에 같은 옵션을 준다: `iapkit.WithUsers(iapkit.Users{Table: "members", ID: "member_id"})`. 스키마를 붙일 수 있다(`app.members`). 이름은 소문자·숫자·`_`만
  - 설정은 Kit과 `Migrate` 호출마다 따로 갖는다(프로세스 전체 설정이 없다). 사용자 테이블이 다른 Kit을 한 프로세스에 여러 개 만들 수 있다. 이름이 틀렸는지는 `Users.Validate()`로 켤 때 미리 볼 수 있다. 틀린 이름으로 만든 Kit은 유저 줄 잠금이 모두 실패해서 지급하지 않는다
  - ID 칸이 `UUID`인 앱은 `Users{IDType: "UUID"}`를 준다(`Migrate`와 `New` 모두). 키트 테이블의 `user_id` 칸이 `UUID`로 만들어지고(마이그레이션 파일은 그대로 두고 `Migrate`가 칸 타입만 바꿔 실행한다. `java/` 스타터도 같은 규칙으로 바꾼다. 설정은 `iapkit.users.id-type=UUID`), 앱이 넘기는 사용자 번호는 문자열이나 `uuid.UUID`다. 기본(`IDType` 비움 또는 `"BIGINT"`)은 예전과 같다
  - **타입은 `Migrate`를 처음 돌릴 때 정해진다.** 이미 BIGINT로 만든 DB에 `IDType`만 UUID로 바꿔도 칸 타입은 바뀌지 않는다(키트는 이미 적용된 마이그레이션을 다시 돌리지 않는다). 타입을 바꾸는 것은 앱의 마이그레이션이 한다
  - 마이그레이션 파일의 `{{users}}`가 이 테이블로 바뀐다. 이미 `Migrate`를 돌린 DB에서 설정만 바꿔도 FK는 그대로다
- 키트가 쓰는 테이블 이름은 모두 `iap_`로 시작하고, 마이그레이션 이력은 `iapkit_schema_history`에 따로 남는다. 앱 테이블과 이름이 겹치면 안 된다

### 2. 코드

```go
import "github.com/dj258255/iapkit/kit" // 패키지 이름은 iapkit

// 사용자 테이블이 users(id BIGINT)가 아니면 Migrate와 New에 같은 옵션을 준다:
//   users := iapkit.WithUsers(iapkit.Users{Table: "members", ID: "member_id"})            // 이름이 다름
//   users := iapkit.WithUsers(iapkit.Users{IDType: "UUID"})                               // ID 칸이 UUID
// 앱 마이그레이션(사용자 테이블 포함) 뒤에. 핵심 테이블(14개)은 늘 만들고, 선택 모듈은 켜는 것만 만든다(spec.md 6.1):
//   iapkit.ModuleLedger(회계 장부·정산 대사), iapkit.ModuleEvents(이벤트·웹훅·Publisher), iapkit.ModuleWebPayments(스토어 밖 결제)
// 이미 깔린 모듈은 적지 않아도 따라간다
if err := iapkit.Migrate(ctx, db /*, users */, iapkit.WithModules( /* 쓰는 모듈 */ )); err != nil { ... }

// 파는 것을 알려 준다(DB에 없는 줄만 넣는다. 켤 때마다 불러도 된다)
if err := iapkit.Seed(ctx, db, iapkit.Catalog{
    Subscriptions: []iapkit.Subscription{{Route: "apple", ProductID: "com.example.pro.monthly", Entitlement: "pro"}},
    OneTimes:      []iapkit.OneTime{{Route: "apple", ProductID: "com.example.coins.100", Units: 100}},
    Plans:         []iapkit.Plan{{Route: "apple", ProductID: "com.example.pro.monthly", Period: "month"}},
}); err != nil { ... }

kit := iapkit.New(db, iapkit.StoresFromEnv(), myRules, iapkit.SandboxFromEnv())
kit.Auth = func(w http.ResponseWriter, r *http.Request) (int64, bool) {
    user, err := myAuth(r)              // 앱의 로그인 확인
    if err != nil {
        myWriteError(w, err)            // 응답은 앱이 쓴다
        return 0, false
    }
    return user, true
}
// 사용자 번호가 UUID이면 Auth 대신 AuthID를 쓴다(둘 다 있으면 AuthID). 번호는 string 또는 uuid.UUID
//   kit.AuthID = func(w http.ResponseWriter, r *http.Request) (any, bool) { ... return userUUID, true }
// 번호의 종류가 사용자 테이블과 다르면(UUID 테이블에 int64 등) 그 요청은 500이다. 조용히 변환하지 않는다
kit.Admin = myAdminCheck                // 없으면 운영자 경로는 404
// 스토어 밖 결제(PG)를 쓰면(ModuleWebPayments를 켠 DB): 공급자를 채운다. 경로 이름은 스토어와 겹치지 않게
//   kit.Payments = iapkit.PaymentsFromEnv()   // IAP_TOSS_*, IAP_PORTONE_*, IAP_STRIPE_*, IAP_PAYPAL_*. 웹 가격은 iap_web_prices에 넣는다
//   kit.BillingKeys, kit.BillingKeyID, err = iapkit.BillingKeysFromEnv() // IAP_BILLING_KEYS. 정기 결제(빌링키)를 쓸 때만

mux := http.NewServeMux()
kit.Routes(mux)                         // 결제가 꺼져 있으면 아무것도 붙지 않는다
kit.StartWorker(ctx)                    // 고루틴을 직접 띄워 1분마다 정기 대조한다(go를 붙이지 않는다, 한 번만 부른다). 결제가 꺼져 있으면 바로 돌아온다
```

운영자 경로의 바꾸는 요청(`GET`, `HEAD` 말고 모두)은 `Sec-Fetch-Site: cross-site`이면 `Kit.Admin`에 묻지 않고 거절한다. `Kit.Admin`이 쿠키로 확인하면 쿠키에 `SameSite`를 걸거나 CSRF 토큰을 함께 본다(이 헤더를 보내지 않는 옛 브라우저가 있다).

책장한켠의 실제 연결: `server/internal/server/iap.go`(규칙·인증 연결), `server/internal/server/migrate.go`(`iapkit.Migrate`를 부른 다음 `seedIAPCatalog`를 부른다. 상품 시드는 `iap.go`)

새 앱도 `iap_products`·`iap_plans`에 시드를 직접 넣어야 한다. `Migrate`는 테이블만 만들고 파는 상품은 넣지 않는다.

### 3. 앱 규칙(Rules)

키트는 앱의 말(연도, 칸, 코인 같은 것)을 모른다. 앱마다 다른 것은 `Rules`로 받는다.

| 필드 | 뜻 | 대상이 연도인 앱의 예 | 대상이 없는 앱 |
|---|---|---|---|
| `TargetRequired` | 한 번 사는 상품이 어느 대상에 붙는지 정해져야 지급하는가 | `true` | `false` |
| `ValidTarget` | 앱이 보낸 대상 문자열이 맞는지(64자 이하는 키트가 먼저 본다) | 2000~9999 연도, `"02026"` 거절 | `nil` |
| `Cap` | 대상 하나에서 돈 내고 살 수 있는 수량의 최대. 0이면 상한 없음 | 3(연도마다 3칸) | 0 |
| `Hold` | 결제 중 예약이 상한을 잡는 시간. 0이면 5분 | 5분 | 상한이 없으면 쓰지 않음 |
| `Keep` | 결제 의도(어느 대상에 얼마를 사려 했는지)를 기억하는 시간. 0이면 8일(애플 알림 재전송 약 6.5일, 구글 Pub/Sub 보관 7일보다 길게) | 0(8일) | 쓰지 않음 |
| `Messages` | 오류 문구(문구 키 → 문장). 없는 키는 `Locale`이 고른 기본 문구 | 앱의 말로 바꾼 8개 | 비워 둠 |
| `Locale` | 기본 문구의 언어. `""`·`"ko"`는 한국어(`DefaultMessages`), `"en"`은 영어(`DefaultMessagesEN`). 모르는 값은 한국어. 서버 하나가 한 언어를 쓴다(요청마다 바꾸지 않는다) | 비워 둠(한국어) | `"en"` |

- 대상(target): 한 번 사는 상품이 붙는 자리. 문자열이고 뜻은 앱이 정한다. 대상이 없는 앱은 `''`
- 수량(units): 상품 하나가 대상에 더하는 양. `iap_products.units`
- 권한(entitlement): 구독이 주는 이름. `iap_products.entitlement`. 지금 유효한 구독이 주는 이름만 `entitlements`에 나온다

대상은 스토어에 싣지 않는다. 계정 연결 값(애플 `appAccountToken`, 구글 `obfuscatedAccountId`)은 계정마다 하나이고, 어느 대상의 구매인지는 서버에 남긴 결제 의도로 찾는다(D1, D7, 2026-11-27 개정)

1. 앱이 제출에 붙인 결제 의도 번호(`reservation`). 이 유저의 것이고 결제보다 먼저 남긴 것만
2. 결제 전 72시간 안에 남긴 의도(보관 시간 `Keep` 안) 중 수량이 같은 것들, 없으면 전부를 본다. 그 대상이 하나로 모이면 가장 새것을 쓰고, 갈리면(두 기기에서 다른 대상을 동시에 결제) 모른다고 둔다. 스토어 알림이 먼저 온 경우도 이 길로 찾는다. 알림이 정한 대상은 뒤에 바꾸지 않으므로 추측하지 않고 앱 제출을 기다린다
3. 앱이 보낸 `target`(앱 밖에서 산 구매 등)

- 왜 스토어에 싣지 않나: 애플은 한 계정의 모든 구매에 같은 `appAccountToken`을 쓰라고 권하고(WWDC25 세션 249), 구매마다 새 값을 넣었는데 첫 값이 돌아왔다는 보고가 있다(애플 포럼 800411). 구글은 이 값을 계정 식별자로 보고 사기 탐지에 쓴다
- 왜 며칠 기억하나: 결제가 늦게 끝나거나(구글 현금 결제 대기, 애플 보호자 승인) 서버가 내려가 알림이 늦게 와도(애플은 약 6.5일까지 다시 보내고, 구글 Pub/Sub은 7일 보관) 알림만으로 대상을 찾으려고

DB 값의 뜻(`iap_purchases.target`)

| 값 | 뜻 |
|---|---|
| `NULL` | 대상을 모름(거래만 기록, 지급하지 않음, 2일 뒤 환불) |
| `''` | 대상이 없는 앱의 상품 |
| `'2026'` 등 | 그 대상 |

### 4. 상품 넣기

상품은 코드가 아니라 테이블에 둔다(D21). 운영자가 SQL로 넣는다. 가격은 두지 않는다(스토어가 정한다, D22).

```sql
-- 구독: 권한 이름을 준다
INSERT INTO iap_products (route, product_id, kind, entitlement) VALUES ('apple', 'pro_monthly', 'subscription', 'pro');
-- 한 번 사는 상품: 수량을 준다. consume=false면 구글에서 소비하지 않는다(다시 살 수 없는 상품)
INSERT INTO iap_products (route, product_id, kind, units) VALUES ('google', 'coins_100', 'product', 100);
-- 구독 요금제 주기(갱신 예정 고지에 쓴다. 구글은 base plan ID, 애플은 빈 값)
INSERT INTO iap_plans (route, product_id, plan_id, period) VALUES ('google', 'pro', 'yearly', 'year');
```

### 5. 환경 변수

| 이름 | 뜻 |
|---|---|
| `IAP_ENABLED` | `1`이면 켠다. 꺼져 있으면 경로도 정기 처리도 없다(`StoresFromEnv`가 nil) |
| `IAP_APPLE_KEY_P8`, `IAP_APPLE_KEY_ID`, `IAP_APPLE_ISSUER_ID`, `IAP_APPLE_BUNDLE_ID` | App Store Server API 키. 넷 다 있어야 애플 경로가 생긴다. .p8 내용은 그대로, 줄바꿈 없이 한 줄로, base64로 넣어도 된다(Go) |
| `IAP_GOOGLE_KEY_JSON`, `IAP_GOOGLE_PACKAGE` | Google Play Developer API 서비스 계정 키와 패키지 이름 |
| `IAP_GOOGLE_PUSH_AUDIENCE`, `IAP_GOOGLE_PUSH_EMAIL` | 구글 알림(Pub/Sub 푸시)의 OIDC 토큰 확인 값. 없으면 구글 알림 경로를 열지 않고 경보(`configProblems`)를 남긴다 |
| `IAP_SALES_PAUSED` | `1`이면 새 판매만 막는다. `GET /iap/me`의 `sales`가 false가 되고 결제 의도를 `409 iap_sales_paused`로 거절한다. 이미 결제한 거래의 제출·복원·알림·갱신·환불·대조는 그대로다. 구독은 앱이 `sales`를 받은 뒤부터 막힌다 |
| `IAP_ALLOW_SANDBOX` | `1`이면 샌드박스 거래에도 지급(TestFlight, 심사). 매출 집계에서는 빠진다 |
| `IAP_REFUND_DAILY_CAP` | 서버가 24시간에 스토어에 요청하는 환불의 상한. 없으면 20. `0`이면 환불하지 않고 세기만 한다(처음 켤 때 무엇을 환불하려는지 `overCap`·`noTarget`으로 먼저 볼 때). 구글의 3일 자동 환불은 이 값과 상관없다 |
| `IAP_SELLER_JSON` | 앱에 보일 사업자 정보 JSON(`name, owner, address, phone, email, bizNo, saleNo, host`). 공개 저장소에 적지 않는다 |
| `IAP_TOSS_SECRET_KEY` | 토스페이먼츠 시크릿 키(`PaymentsFromEnv`). `test_`로 시작하면 샌드박스로 적는다. web 모듈이 필요하다 |
| `IAP_TOSS_WEBHOOK_KEYS` | 토스 웹훅 서명 키(쉼표로 둘까지, 선택). 비면 서명을 보지 않는다. 본문을 믿지 않고 조회 API로 다시 읽으므로 위조 본문으로는 지급되지 않는다 |
| `IAP_PORTONE_API_SECRET` | PortOne V2 API Secret(채널의 PG 시크릿이 아니다). 경로 `portone`. 결제 번호 = 우리 주문 번호 |
| `IAP_PORTONE_STORE_ID`, `IAP_PORTONE_CHANNEL_KEY` | 결제창 SDK에 넘길 상점 ID·채널 키. checkout 응답 `checkout.params`에 실린다 |
| `IAP_PORTONE_TEST` | `true`면 테스트 채널(샌드박스로 적는다). 시크릿으로는 구분되지 않는다 |
| `IAP_PORTONE_WEBHOOK_SECRETS` | 웹훅 시크릿(`whsec_…`, 쉼표로 둘까지, 선택). Standard Webhooks 서명 |
| `IAP_STRIPE_SECRET_KEY` | Stripe 시크릿 키(`sk_test_…`면 샌드박스). 경로 `stripe`. 제한 키(`rk_…`)를 권한다 |
| `IAP_STRIPE_SUCCESS_URL`, `IAP_STRIPE_CANCEL_URL` | 결제창이 돌아올 주소(필수). `{ORDER_ID}`는 주문 번호, `{CHECKOUT_SESSION_ID}`는 Stripe가 바꾼다 |
| `IAP_STRIPE_WEBHOOK_SECRETS` | 엔드포인트 서명 시크릿(`whsec_…`, 쉼표로 둘까지, 선택). 받을 이벤트: `checkout.session.*`, `charge.*`, `charge.dispute.*`, 구독을 팔면 `invoice.paid`·`invoice.payment_failed`·`customer.subscription.updated`·`customer.subscription.deleted`. 제한 키에는 구독 읽기·쓰기 권한을 더한다 |
| `IAP_STRIPE_API_VERSION` | `Stripe-Version` 헤더(선택. 비면 계정 기본) |
| `IAP_GOOGLE_EXTERNAL_REPORTS` | `on`이면 구글 대체 결제·외부 혜택 거래 보고를 켠다(`iap.GoogleExternalFromEnv` → `Kit.GoogleExternal`). 키는 `IAP_GOOGLE_*`를 그대로 쓴다(서비스 계정에 "주문 및 구독 관리" 권한). 세금은 코드로 `Kit.ExternalTax`에 준다([`spec.md` 16.21](spec.md#1621-구글-대체-결제외부-혜택-거래-보고play-developer-api-externaltransactions-114)) |
| `IAP_APPLE_EXTERNAL_REPORTS` | `on`이면 애플 외부 구매 보고를 켠다(`iap.AppleExternalFromEnv` → `Kit.AppleExternal`). 키는 `IAP_APPLE_*`를 그대로 쓴다. 세금·보고 통화는 코드로 `Kit.ExternalTax`에 준다([`spec.md` 16.20](spec.md#1620-애플-외부-구매-보고external-purchase-server-api-113)). App Store Connect의 서버 알림(V2)을 켜 두어야 `EXTERNAL_PURCHASE_TOKEN` 알림을 받는다 |
| `IAP_PAYPAL_CLIENT_ID`, `IAP_PAYPAL_CLIENT_SECRET` | PayPal REST 앱 자격. 경로 `paypal`. 원화는 받지 않는다(USD·EUR·GBP·JPY) |
| `IAP_PAYPAL_SANDBOX` | `true`면 샌드박스(`api-m.sandbox.paypal.com`) |
| `IAP_PAYPAL_RETURN_URL`, `IAP_PAYPAL_CANCEL_URL` | 승인 화면이 돌아올 주소(필수). `{ORDER_ID}`는 주문 번호 |
| `IAP_PAYPAL_WEBHOOK_ID` | 등록한 웹훅 ID(선택). 있으면 PayPal 검증 API로 서명을 확인하고, 확인하지 못하면 401로 답해 다시 받는다 |
| `IAP_PAYPAL_BRAND` | 승인 화면에 보일 이름(선택) |
| `IAP_NICEPAY_CLIENT_KEY`, `IAP_NICEPAY_SECRET_KEY` | 나이스페이먼츠 Start API 키. 경로 `nicepay`. 원화만 |
| `IAP_NICEPAY_SANDBOX` | `true`면 샌드박스(`sandbox-api.nicepay.co.kr`, 키가 운영과 다르다) |
| `IAP_NICEPAY_RETURN_URL` | 결제창 인증 결과가 POST될 주소. 그 페이지가 `tid`를 `providerKey`로, `authToken`·`signature`·`authResultCode`를 `params`로 confirm에 넘긴다 |
| `IAP_INICIS_MID`, `IAP_INICIS_SIGN_KEY` | KG이니시스 표준결제(INIStdPay) 상점 아이디와 웹결제 Sign Key(상점관리자 > 계약정보 > KEY 정보). 경로 `inicis`. 원화만 |
| `IAP_INICIS_API_KEY`, `IAP_INICIS_CLIENT_IP` | INIAPI 키와 이 서버의 IP(이니시스에 등록한 값). 있어야 취소와 조회(대조)가 된다 |
| `IAP_INICIS_SANDBOX` | `true`면 스테이징 결제 센터(`stgstdpay.inicis.com`)만 받는다. 아니면 운영 센터(`fcstdpay`, `ksstdpay`)만 받는다 |
| `IAP_INICIS_RETURN_URL`, `IAP_INICIS_CLOSE_URL` | 결제창 인증 결과(`resultCode`, `authToken`, `authUrl`, `netCancelUrl`, `idc_name`)가 POST될 주소와 닫기 주소(선택). 그 페이지가 `providerKey`는 비우고 이 값들을 `params`로 confirm에 넘긴다. 가상 계좌 입금 통보 주소는 이니시스 상점관리자에 등록하고, 보낸 IP(`203.238.37.15`, `183.109.71.153`)만 앞단에서 받는다 |
| `IAP_KCP_SITE_CODE` | NHN KCP 사이트 코드(테스트 `T0000`). 경로 `kcp`. 원화만. 이 값이 있으면 켠다 |
| `IAP_KCP_CERT`, `IAP_KCP_PRIVATE_KEY`, `IAP_KCP_PRIVATE_KEY_PASSWORD` | 파트너관리자 인증센터가 준 서비스 인증서(`…_CERT.pem`)와 개인키(`…_PRIKEY.pem`) 본문. 줄바꿈은 글자 그대로의 `\n`으로 적어도 된다. 개인키는 PKCS#8(암호화 포함)·PKCS#1을 읽고, 잠겨 있으면 비밀번호를 준다. 틀리면 KCP만 켜지지 않고 `iap alert:` 로그가 남는다 |
| `IAP_KCP_SANDBOX` | `true`면 테스트 서버(`stg-spl.kcp.co.kr`, 거래등록 `testsmpay.kcp.co.kr`). 인증서·키도 테스트용을 쓴다 |
| `IAP_KCP_RETURN_URL` | 결제창 인증 결과가 돌아올 https 주소(모바일 `Ret_URL`). 그 페이지가 `enc_data`·`enc_info`·`tran_cd`를 `params`로 넘기고, `pay_type`(`PACA` 카드, `PABK` 이체, `PAMC` 휴대폰)도 같이 넘긴다. `providerKey`는 비운다 |
| `IAP_KCP_MOBILE` | `true`면 결제창을 열 때 거래등록을 불러 `approval_key`·`PayUrl`을 준다(모바일 결제창). 아니면 PC 결제창 값만 준다 |
| `IAP_BILLING_KEYS` | 정기 결제(빌링키)를 잠그는 AES-256 키. `키ID:base64(32바이트)`를 쉼표로 잇고 앞이 지금 잠그는 키다(`BillingKeysFromEnv` → `Kit.BillingKeys`, `Kit.BillingKeyID`). 키를 바꿀 때는 새 키를 앞에 두고 옛 키를 뒤에 남긴다. 비우면 정기 결제가 꺼진다(`404 iap_billing_off`). 키를 잃으면 저장한 빌링키를 못 쓰니 비밀 저장소에 따로 둔다 |
| `IAP_RENEWAL_NOTICE_DAYS` | 연 구독 갱신 예정 고지를 며칠 전에 쓸지(2~60, 기본 14) |

키 값은 저장소·이슈·PR에 적지 않는다. 배포 환경에만 둔다.

스토어 설정은 스토어마다 따로 본다. 한 스토어의 값이 일부만 있거나 키 형식이 틀리면 그 스토어만 켜지지 않고, 나머지는 켜진다. 구글 키를 잘못 넣고 재배포했다고 이미 돌던 애플 결제까지 꺼지면 돈을 낸 사용자의 제출이 모두 실패하기 때문이다. 틀린 설정은 켤 때 `iap alert:` 로그로 남고, 대조가 돌 때마다 한 시간에 한 번 다시 알리며, `/admin/iap/stats`의 `configProblems`에 나온다. 켜진 스토어가 하나도 없으면(애플만 쓰는데 그 키가 틀린 경우) 결제 경로와 통계 주소가 없으니, 같은 경보 로그를 한 시간에 한 번 남기고 `/healthz`의 `iap`가 false가 된다.

## API

모든 응답은 JSON이고 오류는 `{"error":{"code","message"}}`다. 로그인이 필요한 경로는 `Kit.Auth`가 확인한다.

모든 경로는 `X-Request-Id`를 받아 응답 헤더로 돌려주고, 그 요청이 바꾼 권한 이벤트에 싣는다([`spec.md` 2.6](spec.md#26-요청-id)). 앱의 다른 경로도 같은 ID를 쓰려면 mux 전체를 `iapkit.RequestIDMiddleware`로 감싼다. 앱이 연 트랜잭션에서 키트 함수를 부를 때는 `iapkit.TagTx(ctx, tx)`로 심는다.

| 경로 | 하는 일 |
|---|---|
| `GET /iap/me` | 지금 상태: `entitlements`, `unitsByTarget`, `capPerTarget`, `subscription`, `accountToken`(계정 연결 값), `products`, `routes`, `sales`(새 구매를 받는지), `seller`, `unreadNotices`, `web`(PG로 파는 상품과 금액. PG가 켜져 있을 때만) |
| `POST /iap/intent` | 한 번 사는 상품의 결제를 시작하기 직전. 결제 의도를 남기고 계정 연결 값을 준다. 요청 `{target, units}`, 응답 `{token, target, units(이미 산 수량), reservation?, expiresAt?}`. 대상도 상한도 없는 앱은 `reservation`이 없다 |
| `POST /iap/intent/release` | 결제 의도 지우기(결제 취소·실패). 결제 대기에는 부르지 않는다. 요청 `{reservation}`. 언제나 204 |
| `POST /iap/purchases` | 구매 제출. 요청 `{route, productId, proof, restore, target?, reservation?}`, 응답 `{status: granted\|already\|inactive, target?, overCap?, autoRefund?, ...상태}` 또는 202 |
| `GET /iap/purchases` | 구매 내역(L17) |
| `GET /iap/notices`, `POST /iap/notices/read` | 결제 고지 알림함(L8, L11) |
| `POST /iap/notifications/apple` | 애플 알림 수신(스토어가 부른다) |
| `POST /iap/notifications/google` | 구글 알림 수신(Pub/Sub 푸시) |
| `POST /iap/web/checkout` | 스토어 밖 결제창 열기(web 모듈). 요청 `{route, productId, target?, currency?, method?, planId?, externalPurchaseId?, googleExternalToken?}`. 구독 상품은 공급자가 갱신하는 곳(Stripe)만 연다([`spec.md` 16.6.1](spec.md#1661-공급자가-갱신하는-구독stripe-billing-state_owner--provider)), 응답 `{orderId, amount, currency, orderName, expiresAt, checkout?}`. `checkout`은 공급자가 서버에서 결제창을 준비할 때(`iap.Preparer`)의 `{providerKey?, url?, params?}`다. `method`(`card` 등)를 주면 그 수단으로 바로 연다. 금액은 서버의 웹 가격표(`iap_web_prices`)에서 정한다. 앱은 이 값으로 공급자 결제창을 띄운다([`spec.md` 16.5](spec.md#165-한-번-결제-흐름)) |
| `GET /admin/iap/web/payments` | 스토어 밖 결제 목록(운영자). `?user&state&route&order&before`, 최근 것부터 100건 |
| `GET /admin/iap/web/payments/{id}` | 결제 한 건과 취소 기록(운영자) |
| `GET /admin/iap/web/apple/reports` | 애플 외부 구매 보고 목록(운영자). `?state=`(`pending`, `accepted`, `rejected`, `requeued`), 최근 것부터 100건 |
| `POST /admin/iap/web/apple/reports/{id}/requeue` | 애플이 거절한 보고를 다시 보낸다(운영자). `{rebuild?}`. `rebuild`면 줄을 지금의 `ExternalTax`로 다시 만든다([`spec.md` 16.20](spec.md#1620-애플-외부-구매-보고external-purchase-server-api-113)) |
| `GET /admin/iap/web/google/reports` | 구글 외부 거래·환불 보고 목록(운영자). `?state=`(`pending`, `reported`, `rejected`), 최근 것부터 100건 |
| `POST /admin/iap/web/google/reports/{id}/requeue` | 구글이 받지 않은 거래·환불을 다시 보낸다(운영자). `{rebuild?}` |
| `POST /admin/iap/web/payments/{id}/cancel` | 취소·부분 취소(운영자). `{amount?, reason}`. 전액이면 원장 줄을 회수한다. 결과를 모르면 502이고 다시 눌러도 한 번만 나간다([`spec.md` 16.7](spec.md#167-취소부분-취소)) |
| `POST /admin/iap/recon/pg/{route}/sync` | PG 정산 대사(운영자). `{period, timezone?}`. 공급자 정산 API에서 그 달 내역을 받아 맞춘다. 토스·Stripe·PayPal만([`spec.md` 16.9](spec.md#169-대조와-결과-모르는-호출-닫기)) |
| `GET /admin/iap/recon/pg/{route}` | PG 정산 대사 결과(운영자). `?period&status`. 처리 표시는 `POST /admin/iap/recon/items/{id}/resolve` |
| `POST /iap/web/confirm` | 결제창에서 돌아온 결제의 승인. 요청 `{route, orderId, providerKey?, amount?, params?}`(`params`는 결제창이 돌려준 그 밖의 값, 저장하지 않음), 응답은 `/iap/purchases`와 같은 모양(`status: granted\|already`) 또는 202(`pending`, `waiting_deposit`). 오류 `402 iap_payment_failed`, `409 iap_amount_mismatch`·`iap_order_closed`·`iap_payment_in_progress` |
| `POST /iap/web/billing/start` | 정기 결제 카드 등록 창 정보(web 모듈, `IAP_BILLING_KEYS`). `{route, productId, planId?}` → `{customerRef, params, period, amount, currency}`. 이미 같은 권한이 있으면 `409 iap_already_entitled` |
| `POST /iap/web/billing/confirm` | 카드 등록(또는 등록한 카드 `billingKeyId`)과 첫 회차 결제. `{route, productId, planId?, customerRef, params, termsVersion}`. 응답은 `/iap/web/confirm`과 같다([`spec.md` 16.6](spec.md#166-정기-결제빌링키-state_owner--library)) |
| `GET /iap/web/billing` | 등록한 카드(끝 4자리, 발급사, 쓰는 중인지)와 웹 구독(만료, 유예, 자동 갱신, 다음 결제, `renewedBy` `kit`·`provider`) |
| `POST /iap/web/billing/cancel`, `/resume` | 웹 구독 해지(자동 갱신 끄기, 만료일까지 이용)와 해지 취소. `{originalId}`. Stripe 구독이면 공급자에 기간 끝 해지를 건다 |
| `DELETE /iap/web/billing/cards/{id}` | 카드 삭제. 자동 갱신 중인 구독이 쓰면 `409 iap_billing_in_use` |
| `POST /iap/web/apple/tokens` | 애플 외부 구매 토큰 등록(`IAP_APPLE_EXTERNAL_REPORTS=on`). `{token}` → `{externalPurchaseId, tokenType, expiresAt?}`. 결제창(`/iap/web/checkout`)에 `externalPurchaseId`를 주면 그 결제를 이 토큰으로 애플에 보고한다 |
| `POST /iap/web/consents` | 앱이 보인 동의·고지 증적. `{kind, version, ref?, channel?}`(kind `terms`·`recurring_notice`·`cancel`·`withdrawal`) |
| `POST /iap/notifications/{pg}` | PG 웹훅 수신(예: `toss`). 본문은 다시 조회하라는 신호로만 쓴다 |
| `GET /admin/iap/stats` | 운영자 통계(`Kit.Admin`) |
| `GET /admin/iap/users/{id}` | 운영자용. 한 사용자의 거래·구독·받은 알림·보낸 고지(문의 응대). 구매 토큰과 거래 ID는 내보내지 않고 줄 번호로 가리킨다 |
| `GET /admin/iap/lookup?order=` | 운영자용. 스토어 주문 번호(애플 거래 ID·원 거래 ID, 구글 구독 주문 ID·구매 토큰·한 번 사는 상품의 주문 번호)와 정확히 일치하는 거래의 줄 번호와 사용자 번호를 준다. 번호는 되돌려 보내지 않는다. 탈퇴로 연결이 끊긴 거래는 `linked:false`. 구글 한 번 사는 상품은 영수증의 주문 번호(GPA.…)로도 찾는다(`order_id`, 찾는 데만 쓰는 칸) |
| `GET /admin/iap/monthly?month=2027-01` | 운영자용. 그 달(UTC)에 산 거래와 환불된 거래를 상품·통화별로 센다. 월별 대조에서 스토어 보고서와 건수를 견줄 때 쓴다. `env=sandbox`를 주면 시험 거래를 센다. 금액은 소비자 가격의 합이라 정산 금액과 다르다 |
| `GET /admin/iap/purchases` | 운영자용. 전체 거래 장부. 조건(`env`, `route`, `state`, `kind`, `product`, `from`·`to`, `issue`, `archived=1`)으로 거르고 `next`를 `beforeAt`·`beforeId`로 주어 다음 쪽을 본다. 조건 전체의 건수(`total`)와 통화별 합계(`sums`)가 같이 온다 |
| `GET /admin/iap/daily` | 운영자용. 날짜별 구매·환불 수와 소비자가 합계. `from`·`to`가 없으면 전체 기간, `tz`(예: `Asia/Seoul`)로 날짜를 끊는다 |
| `GET /admin/iap/subscriptions` | 운영자용. 구독 현황(`summary`, `byProduct`, `monthly`)과 구독 목록(`show=active\|cancelling\|grace\|retry\|ended\|revoked`, `before`로 다음 쪽) |
| `GET /admin/iap/notifications` | 운영자용. 받은 스토어 알림 목록(`result`, `route`, `from`·`to`, `before`)과 결과별 건수. 원문과 오류 문구는 없다 |
| `POST /admin/iap/purchases/{id}/resync` | 운영자용. 원장의 거래 한 줄을 스토어에 다시 묻고 그 답으로 맞춘다. 알림 처리와 같은 함수라 스토어가 말한 것만 반영된다. 손으로 주거나 뺏는 길은 없다 |
| `POST /admin/iap/users/{id}/grants` | 운영자용. 스토어 결제 없이 권한을 준다(운영진 · 시험 계정 · 보상). 본문 `{"entitlement":"plus","expiresAt":"2027-01-17T23:59:59+09:00","reason":"운영진"}`, `expiresAt`이 `null`이면 기한이 없다. 같은 사람 · 같은 권한에 다시 주면 앞의 것을 닫고 새로 연다(기한 바꾸기). 거래 · 장부 · 매출 지표에는 들어가지 않는다. 사용자는 `/iap/me`의 `entitlements`와 `grants`로 받는다 |
| `POST /admin/iap/grants/{id}/revoke` · `GET /admin/iap/grants` | 운영자용. 지급 회수(권한이 바로 사라진다)와 지금 유효한 지급 목록. 한 사람의 지급 이력은 `GET /admin/iap/users/{id}`의 `grants` |
| `POST /admin/iap/extend?request=이름&days=N` | 운영자용. 지금 유효한 구독의 기간을 스토어에서 N일(1~90) 무료로 늘린다(서비스 장애 보상). `user=번호`면 한 사용자만, `dry=1`이면 대상 수만 센다. 한 번에 50건이고 응답의 `remaining`이 0이 될 때까지 같은 요청을 다시 부른다. 같은 `request` 이름은 구독마다 한 번만 늘린다. 되돌릴 수 없다. 애플은 한 사람에게 365일 동안 2번까지다 |
| `/admin/iap/ledger/*` | 운영자용. 회계 장부: 건강 점검, 분개, 시산표, 계정별 원장, 총계정원장, 월 요약, 이연수익 표, 달 마감·다시 열기·검토, CSV 내보내기, 조정 분개. [아래 절](#회계-장부와-정산-대사), 경로마다의 요청·응답은 [`spec.md` 3.8](spec.md#38-운영자-경로선택) |
| `/admin/iap/recon/*` | 운영자용. 정산 보고서 올리기, 대사 결과, 처리, 다시 맞추기, 수수료 차액 확정. 같은 곳에 있다 |

요청·응답의 자세한 규칙은 각 핸들러 위 주석에 있다(`purchase.go`의 `iapSubmit`, `iapTargetTokenFor`).

### 오류 코드와 앱이 거래를 끝낼지

| 상태 | 코드 | 거래를 끝내나 | 뜻 |
|---|---|---|---|
| 200 | | 끝냄 | 지급했거나 전에 지급함 |
| 202 | | 안 끝냄 | 결제 대기(구글) |
| 404 | `iap_purchase_not_found` | 안 끝냄 | 스토어에 아직 없음 |
| 409 | `iap_purchase_refunded` | 끝냄 | 환불된 거래 |
| 409 | `iap_other_account` | 끝냄 | 다른 계정의 구매(한 번 사는 상품은 결제한 계정에 넣은 뒤 이 코드) |
| 409 | `iap_owner_gone` | 끝냄 | 결제한 계정이 탈퇴함 |
| 409 | `iap_too_old` | 끝냄 | 원장에 없는데 결제한 지 5년 가까이 된 한 번 사는 상품. 보관 기간이 지나 지운 거래가 다시 온 경우를 막는다(`retention.go`) |
| 409 | `iap_cap_full` | (결제 전) | 상한까지 샀거나 남은 수량보다 많음 |
| 409 | `iap_target_busy` | (결제 전) | 다른 기기가 그 대상을 결제 중. `retryAfter`초 뒤 |
| 422 | `iap_purchase_rejected`, `iap_sandbox_not_allowed` | 끝냄 | 받지 않는 거래 |
| 422 | `iap_bad_proof`, `iap_unknown_product` | 안 끝냄 | 증거를 확인 못 함, 상품 테이블에 없음 |
| 422 | `iap_target_missing` | 안 끝냄 | 대상을 모름. 대상을 붙여 다시 낸다 |
| 429 | `iap_too_many` | 안 끝냄 | 유저당 1분 제출 횟수 넘음 |
| 503 | `iap_store_unavailable` | 안 끝냄 | 스토어 조회 실패, 스토어가 한도(429)에 걸려 쉬는 중 |
| 503 | `iap_busy` | 안 끝냄 | DB 잠금을 5초 넘게 기다림(결제 트랜잭션의 `lock_timeout`), 문장이 10초를 넘김, 교착(40P01) |

같은 응답 코드에 상황마다 다른 문구를 주려고 문구 키를 따로 둔다.

| 문구 키(`Rules.Messages`) | 응답 코드 |
|---|---|
| `iap_cap_full`, `iap_cap_too_many` | `iap_cap_full` |
| `iap_target_busy` | `iap_target_busy` |
| `iap_target_missing` | `iap_target_missing` |
| `iap_granted_owner` | `iap_other_account` |
| `iap_owner_refunded`, `iap_owner_later`, `iap_owner_apple` | `iap_owner_gone` |
| `bad_request`, `unauthorized`, `not_found`, `iap_busy`, `internal_error`, `iap_store_off` | 같은 이름 |
| `iap_resync_failed` | `iap_store_unavailable`(운영자 다시 묻기 실패) |

## 앱의 트랜잭션과 함께 쓰기

키트는 같은 프로세스, 같은 PostgreSQL을 쓰는 라이브러리다. 결제 트랜잭션은 키트 안에서 끝나고, 지급은 키트 테이블(원장)의 줄이다.

### 기본: 사본을 두지 않는다

- 앱은 산 것을 자기 테이블에 복사하지 않고 원장에서 읽는다
  - 앱 화면: `GET /iap/me`의 `entitlements`, `unitsByTarget`
  - 서버 코드: `kit.Entitlements(ctx, user)`, `kit.Units(ctx, tx, user, target)`. `user`는 `any`다: BIGINT이면 `int64`, UUID이면 `string`이나 `uuid.UUID`(종류가 다르면 오류)
- 사본이 없으면 "결제 기록은 있는데 지급은 안 됨" 같은 어긋남이 생기지 않는다. 환불, 애플의 환불 되돌림, 상한 넘김을 앱이 몰라도 된다

### 지급과 같은 트랜잭션이 필요할 때(쓰면 줄어드는 잔액 등)

키트는 지급 때 앱 코드를 부르지 않는다. 앱이 자기 트랜잭션을 키트 함수에 넘긴다.

```go
tx, _ := db.Begin(ctx)
defer tx.Rollback(ctx)
kit.LockUser(ctx, tx, user)                 // 1. 사용자 줄 잠금. 키트의 지급·환불과 같은 잠금
bought, _ := kit.Units(ctx, tx, user, "")   // 2. 산 수량(환불·상한 넘김 제외)
// 3. 앱 테이블: 쓴 양을 읽고, bought - spent >= amount면 쓴 양을 올린다
tx.Commit(ctx)
```

- 앱 테이블에는 "쓴 양"만 적는다. 잔액 = `Units` − 쓴 양
- 환불되면 `Units`가 줄어 잔액이 음수가 될 수 있다. 그 처리(더 못 쓰게, 계정 제한 등)는 앱이 정한다
- 돌아가는 본보기: [`example/app.go`](../example/app.go)의 `spendCoins`, 동시 요청 시험은 `example/app_test.go`

### 잠금 순서

- 사용자 줄(`LockUser`)을 **가장 먼저** 잡는다. 앱의 다른 줄을 먼저 잠근 뒤 `LockUser`를 부르면 키트의 트랜잭션과 교착이 날 수 있다
- `LockUser`를 쥔 트랜잭션에서 외부 호출(HTTP 등)을 하지 않는다. 그동안 그 사용자의 결제 제출과 환불이 기다린다(키트 쪽 대기 한도 5초, 넘으면 503으로 답하고 앱이 다시 낸다)
- 잠금은 `FOR NO KEY UPDATE`다. 사용자를 FK로 가리키는 다른 테이블의 쓰기는 막지 않는다

### 하지 않는 것

- 지급 때 앱 코드를 부르는 콜백: 없다. 지급 경로가 여러 갈래(제출, 알림이 먼저 온 경우, 대상을 나중에 채움, 환불, 환불 되돌림, 상한 넘김)라 "정확히 한 번"을 보장하기 어렵고, 앱 코드가 결제 트랜잭션의 잠금 시간을 늘린다
- 다른 DB: 사용자 테이블과 키트 테이블은 같은 PostgreSQL에 있어야 한다

## 테이블

| 테이블 | 담는 것 |
|---|---|
| `iap_products` | 파는 상품과 주는 것(권한 이름 또는 수량) |
| `iap_plans` | 구독 요금제의 결제 주기 |
| `iap_account_tokens` | 스토어에 넘기는 계정 연결 값(유저 번호를 밖에 내보내지 않는다, D7). 계정마다 하나(2026-11-27 전에 대상마다 준 값도 그 유저의 값으로 남는다) |
| `iap_reservations` | 결제 의도(`keep_until`까지)와 결제 중 예약(`expires_at`까지). 원장이 아니라 지워도 된다 |
| `iap_purchases` | 거래 원장. 계정을 지워도 남는다(`ON DELETE SET NULL`, 5년 보존 L13). 계정과 끊긴 줄은 거래 5년 뒤 지운다(`retention.go`, 하루에 한 번). 계정이 살아 있는 줄은 지우지 않는다(대상마다 산 수량의 근거) |
| `iap_subscriptions` | 구독 1건의 지금 상태 |
| `iap_notifications` | 받은 스토어 알림 원문 |
| `iap_notices` | 보낸 결제 고지(L11) |
| `iap_withdrawn_purchases`, `iap_withdrawn_subscriptions`, `iap_withdrawn_notices` | 탈퇴한 계정의 기록 보관(007). 주인 없는 줄을 하루에 한 번 여기로 옮기고 5년 뒤 지운다. `user_id` 칸이 없다. 제출(다시 내기 거절), 환불 알림, 월별 집계, 영수증 번호 조회만 읽는다 |
| `iap_events`, `iap_event_marks` | 권한 변경 이벤트(015, `spec.md` 14장). 구독·한 번 사는 상품 거래·운영자 지급이 바뀌는 쓰기와 같은 트랜잭션에서 트리거가 넣는다. `Kit.Events`로 꺼내 간다. 기본 30일(`Kit.EventKeep`) 뒤 지운다 |
| `iap_webhook_state`, `iap_webhook_failed` | 웹훅(016, `spec.md` 14.7). 받는 곳마다 커서 하나와, 끝까지 못 보낸 이벤트의 본문. 포기 기록은 90일 뒤 지운다 |
| `iap_rate` | 구매 제출 횟수(017, `spec.md` 2.4). 사용자마다 한 줄, 1분 창. `UNLOGGED`(잃어도 되는 값). 하루 넘게 안 쓴 줄은 지운다 |
| `iap_extensions` | 구독 기간 연장 기록(008). 보상 1건과 구독 1건마다 한 줄 |
| `iap_journal`, `iap_journal_lines`, `iap_periods`, `iap_period_log` | 회계 장부(009). 분개 머리와 줄, 달의 상태(열림·닫힘, 마감 시산표), 마감·다시 열기·검토 기록. 분개·줄·기록은 고치거나 지울 수 없다(트리거). 사용자 번호가 없다 |
| `iap_recon_reports`, `iap_recon_lines`, `iap_recon_items` | 정산 대사(010). 올린 보고서(원문 gzip), 파싱한 줄, (종류, 달)마다의 대사 결과 |

## 정기 대조(StartWorker)

1분마다 돌고, 스토어 알림이 오면 바로 깨어난다. 서버가 여러 대면 advisory lock(`iapkit.sweep`)을 잡은 한 대만 돈다. 나머지는 그 회차를 건너뛴다.

1. 스토어 확인(acknowledge·consume)을 못 마친 거래를 다시 확인한다. 구글은 3일 안에 확인하지 않으면 환불한다
2. 스토어 목록(애플 알림 이력, 구글 무효 구매 30일)으로 빠진 알림과 환불을 메운다(6시간에 한 번, 실패하면 15분 뒤 다시)
   - 애플 알림 이력은 운영과 샌드박스를 모두 묻는다. 애플은 샌드박스 알림을 다시 보내 주지 않고, 심사·TestFlight 결제는 모두 샌드박스다
   - 앱이 App Store에 출시되기 전에는 운영 이력이 401로 답한다(같은 키로 샌드박스는 된다). 이때는 샌드박스 이력만 쓰고 로그 `production answered 401`을 남긴다. 샌드박스까지 실패하면 키가 틀린 것이다
   - 운영 이력이 한 번이라도 성공한 뒤의 401은 오류로 올린다(서버를 다시 띄우면 이 기억은 사라진다). 출시 뒤에도 `production answered 401` 로그가 계속 나오면 키 권한을 확인한다
   - 두 환경 중 한쪽이라도 실패하면 받은 쪽도 넣지 않고 15분 뒤 통째로 다시 받는다
3. 밀린 알림을 처리한다
4. 상한을 넘게 산 거래 중 환불 요청을 못 마친 것을 다시 요청한다(구글)
5. 대상을 끝내 모르는 거래(2일 뒤)와 주인 없는 거래를 환불한다
6. 연 구독의 갱신 예정 고지를 쓴다(6시간에 한 번)
7. 회계 장부를 채운다. 빠진 분개를 적고, 10분마다 끝난 달의 수익 인식과 완전성 점검을, 하루에 한 번 보관 기간이 지난 분개와 정산 보고서 삭제를 한다. 앞 단계가 남긴 시간 안에서 최대 30초만 쓰고, 실패하거나 잠금에 걸려도 다른 단계를 막지 않는다(로그와 경보로 알리고 다음 바퀴에 다시 한다). 수익 인식을 30초 안에 다 못 하면 본 자리를 기억했다가 다음 바퀴에 이어서 한다. 수수료 분개도 같다(v0.9.0): 끝까지 본 뒤에는 그 자리 뒤의 새 거래만 보고, 10분마다 처음부터 다시 훑는다(요율 함수가 0을 주던 거래, 환불이 되돌려져 이제 적을 수 있는 거래). 서버를 켠 뒤 첫 바퀴는 처음부터 본다

구독 재조회는 만료가 다가온 구독(10분에 한 번), 만료 뒤 60일 안의 구독(하루에 한 번), 그리고 만료 전인 유효·환불 구독(하루에 한 번)을 고른다. 마지막 것은 환불·환불 되돌림 알림을 놓쳤을 때를 위해서다. 실패한 알림은 시도할수록 간격을 늘려 30일까지 다시 한다.

한 바퀴는 2분이 기준이다. 단계마다 마감 시각(`iapSweepStages`, 시작부터 30·60·80·95·115초)이 있어 느린 스토어가 앞 단계를 붙잡아도 뒤 단계가 돈다. 마감에 걸린 건은 다음 바퀴에 이어서 한다. 마감은 새 일을 시작하지 않게만 하고, 이미 시작한 환불 요청·스토어 확인과 그 기록은 끝까지 한다(최대 15초 넘김).

스토어가 한도 초과(429, 구글은 403의 한도 사유도)로 답하면 그 경로는 `Retry-After`까지 부르지 않는다(`iap.RateLimitError`, `iap.Rester`). 쉬는 동안 건너뛴 건과 처리 도중 한도에 걸린 건은 시도 횟수를 쓰지 않는다. 목록 조회(애플 알림 이력, 구글 무효 구매 목록)의 한도는 구매 조회·확인과 따로 센다(`iap.ListRester`). 목록이 쉬어도 결제 제출은 막히지 않고, 쉬는 동안 건너뛴 메우기는 쉬기가 끝난 다음 바퀴에 바로 돈다. 요약 로그의 `resting`은 건너뛴 건, `cut`은 마감에 걸린 단계 수다.

사람이 봐야 하는 일은 `iap alert:`로 시작하는 로그를 한 시간에 한 번 남긴다. 로그 기반 경보를 이 문자열에 건다. 같은 글을 `Kit.OnAlert`로도 넘긴다. 앱이 이 함수를 채우면 메신저로 보낼 수 있다(정기 처리 안에서 불리므로 바로 돌아와야 한다).

운영 지표: `Kit.Metrics`에 `iapkit.Metrics`(`Inc`, `Observe`, `Gauge` 세 메서드)를 채우면 제출 요청 수·실패 수(사유별)·걸린 시간, 알림 수신·재시도, 처리 대기 수가 나간다. 쓰는 지표 라이브러리(Prometheus 클라이언트, OpenTelemetry 등)에 맞춰 얇게 감싸면 되고, 키트는 의존성을 더하지 않는다. nil이면 지표는 없다. 이름과 뜻은 [`spec.md` 13장](spec.md#13-운영-지표), 본보기는 `example/metrics.go`(`GET /metrics`).

| 경보 | 조건 | 할 일 |
|---|---|---|
| 구글 구매 미확인 | 확인 못 한 구글 구매가 48시간을 넘김(72시간이면 구글이 환불) | 구글 API 상태·키를 본다 |
| 환불 포기 | 주지 않은 거래의 환불 요청이 20번 실패했거나 주문 ID가 없음(`refundsGaveUp`) | 콘솔에서 직접 환불한다 |
| 알림 실패 지속 | 8일 넘게 처리하지 못한 알림(`notificationsGaveUp30Days`). 앱이 제출하기 전에 환불된 구글 거래의 알림은 할 일이 없어 뺀다 | 30일 전에 원인(키·권한)을 고친다. 고치면 다음 재시도에서 반영된다 |
| 알림 버려짐 | 30일이 지나 다시 시도하지 않는 알림(`notificationsAbandoned90Days`, 받은 지 90일 안) | 그 알림의 거래를 스토어 화면과 맞춰 보고 권한을 손으로 고친다. 90일이 지나면 경보에서 빠진다 |
| 알림 침묵 | 운영 구독이 1~8일 전에 끝났는데, 끝나기 하루 전부터 그 스토어의 알림이 한 건도 없음(`silentRoutes`) | 알림 주소(애플 서버 알림 URL, 구글 Pub/Sub 구독)와 인증 값을 본다. `rejectedNotificationsSinceStart`에 `auth`·`unverified`가 쌓였으면 인증·서명 설정 문제다 |
| 알림 연결 시험 실패 | 애플에 테스트 알림을 요청했는데 우리 서버에 전달되지 않음(`notificationProbeProblems`). 서버를 켠 뒤 10분에 처음, 그 뒤 하루 한 번, 실패하면 한 시간마다 시험한다(`probe.go`) | 이유를 본다. `request failed`: App Store Connect의 운영 서버 알림 URL이 비었거나 API 키가 틀렸거나 애플 API가 죽음(두 번 해 보고 남긴다). `delivery ...`: 애플이 보냈지만 우리 서버가 받지 못함(주소, 인증서, 서버 응답 코드). 고치면 한 시간 안에 사라진다. 출시 전(운영 API가 401)에는 시험하지 않고 `iap probe skipped` 로그만 남긴다 |
| 환불 상한 | 24시간에 요청한 환불이 상한에 닿음(`refundsRequested24Hours` ≥ `refundDailyCap`). 자동 환불이 멈춘다 | 환불이 왜 몰렸는지(버그인지 실제인지) 먼저 본다. 실제면 `IAP_REFUND_DAILY_CAP`을 올리고 재배포한다. 멈춘 거래는 원장에 남아 이어서 환불된다 |
| 알림 처리 멈춤 | 한 번도 처리하지 않은 알림이 2시간을 넘음(`oldestUnprocessedSeconds`) | 대조가 도는지(로그의 `iap sweep:`) 본다 |
| 설정 문제 | 틀린 스토어 설정, 구글 알림 인증 없음(`configProblems`) | 환경 변수를 고치고 재배포한다 |

- `/admin/iap/stats`에는 경보는 아니고 보기만 하는 숫자가 있다. `priceIncreasePending`(가격 인상에 동의하지 않아 기다리는 운영 구독. 이용 중이고 자동 갱신이 켜진 것만 센다. 끝내 동의하지 않으면 구독이 끝난다), `billingRetrySubscriptions`(결제 재시도 중인 운영 구독. 권한이 없고 사용자가 결제 수단을 고치면 되살아난다)
- 알림 침묵 감지의 한계
  - 구독이 끝난 사건이 있어야 본다. 갱신만 이어지는 동안에는 잡지 못한다(매일 재조회가 만료일을 미래로 옮긴다)
  - 애플은 6시간마다 알림 이력을 받아 넣으므로, 푸시가 끊겨도 이력 조회가 되면 침묵으로 보지 않는다(환불·만료는 반영된다)
  - 구글 알림에는 환경 값이 없어, 운영 서버로 온 시험 알림도 "알림이 왔다"로 센다
- `rejectedNotificationsSinceStart`는 경보가 아니다. 알림 주소가 공개라 틀린 요청은 늘 온다. 서버를 다시 켜면 0부터 센다

받지 않은 알림 요청(`iap notification rejected: route=… reason=auth|otherApp|malformed|unverified`)의 로그는 종류마다 1분에 5줄까지만 남긴다(알림 주소는 공개라 도배가 오면 로그가 끝없이 쌓인다). 총 건수는 `/admin/iap/stats`의 `rejected`에 있다.

경보는 종류마다 따로 한 시간에 한 번 남긴다. 대조 안에서 남기므로 대조 자체가 멈추면 경보도 멈춘다. 그것은 바깥에서 `/admin/iap/stats`를 주기적으로 보는 것으로 잡는다.

<a id="회계-장부와-정산-대사go판만"></a>
## 회계 장부와 정산 대사

v0.7.0에 더했다(v0.8.0에 계정별 원장·총계정원장, v0.9.0에 스토어별 수수료·수수료 부가세·보관 삭제 보류). 지급 판정과는 떨어져 있다. 제출, 알림, 권한 지급·회수 코드는 장부를 부르지 않고, 정기 대조의 7번째 단계가 원장을 읽어 뒤따라 적는다. 그래서 장부가 실패하거나 느려도 결제는 그대로 돈다. Java판에도 있다. 아래 설정 예는 Go 기준이고, Java판의 설정과 다른 점은 [`java/README.md`](../java/README.md#회계-장부와-정산-대사)에 있다.

### 무엇을 적나

- 운영(production) 거래만 적는다. 샌드박스는 매출이 아니다. 가격이 0이거나 모르는 거래(무료 체험, 구글 주문 조회 실패)는 적지 않고 건강 점검에서 따로 센다
- 분개 하나에 줄이 여럿이고 분개마다 차변 합 = 대변 합이다. DB가 커밋 때 검사한다(합이 안 맞으면 커밋이 실패한다)
- 같은 사건은 한 번만 적는다(분개마다 원천 사건에서 만든 키가 UNIQUE). 처음 돌면 지금까지의 거래를 모두 채운다
- 적은 분개는 고치지 않는다. 정정은 반대 분개나 조정 분개로 한다
- 금액은 원장과 같은 단위다(통화 1단위 = 1000). 통화마다 따로 적고 환산하지 않는다
- 서버가 받은 가격으로 적는 분개는 모두 `basis=estimated`(추정)다. 정산 보고서로 확인한 값만 `confirmed`다

| 계정 | 뜻 |
|---|---|
| `store_receivable` | 자산. 스토어에서 받을 돈 |
| `deferred_revenue` | 부채. 선수수익(아직 제공하지 않은 기간의 구독료) |
| `vat_payable` | 부채. 부가세 예수금 |
| `revenue` | 수익. 인식한 매출(부가세 제외) |
| `refunds` | 수익 차감. 이미 인식한 매출의 환불 |
| `store_fee` | 비용. 스토어 수수료 |
| `input_vat` | 자산. 부가세대급금(수수료에 붙은 부가세, 매입세액으로 공제받을 것). `Fees`의 `VATOnFeeBP`를 줬을 때만 쓴다(v0.9.0) |
| `cash`, `fx_difference`, `adjustment` | 사람이 적는 조정 분개에서만 쓴다(실제 입금, 환차, 상대 계정) |

### 분개 예

서울 1월 31일에 산 월 구독, 소비자가 11,000원(지어낸 값), 한국 부가세 10%, 애플 수수료를 소비자가의 15%, 수수료 부가세 10%로 설정했을 때(요율은 계산을 보이려는 예시이고 권고값이 아니다). 스토어가 다음 갱신을 2월 28일로 정했다면 서비스 기간은 1월 31일부터 2월 28일 전까지 28일이다.

| 때 | 분개 | 차변 | 대변 |
|---|---|---|---|
| 1/31 | 구매 | `store_receivable` 11,000 | `deferred_revenue` 10,000, `vat_payable` 1,000 |
| 1/31 | 수수료(설정했을 때만) | `store_fee` 1,650, `input_vat` 165 | `store_receivable` 1,815 |
| 1월이 끝난 뒤 | 수익 인식 1월(1일분) | `deferred_revenue` 357 | `revenue` 357 |
| 2월이 끝난 뒤 | 수익 인식 2월(27일분) | `deferred_revenue` 9,643 | `revenue` 9,643 |

2월 10일에 환불되면 2월 인식은 적히지 않고 환불 분개 하나가 그 거래의 잔액을 모두 되돌린다: 차변 `refunds` 357(인식한 매출), `deferred_revenue` 9,643, `vat_payable` 1,000 / 대변 `store_fee` 1,650, `input_vat` 165, `store_receivable` 9,185. 애플이 환불을 되돌리면 그 환불 분개의 반대 분개를 적고 인식을 이어 간다. 한 번 사는 상품은 기본(`RecognizeImmediate`)이면 산 때 바로 `revenue`로 적는다.

애플이 일부만 돌려주면(`REFUND_PRORATED`) 매출, 선수수익, 부가세, 수수료를 그 비율만큼만 되돌린다. 구독이면 돌려주지 않은 선수수익은 그 분개에서 매출이 된다. 비율로 계산한 추정치라 정산 보고서로 확인한다. v0.14까지 전액으로 적힌 부분 환불은 `POST /admin/iap/purchases/{id}/resync`로 거래를 다시 확인하면 다음 정기 처리에서 고쳐 적힌다.

### 달 길이(2월 28일, 3월 31일)

- 갱신일은 스토어가 정한다. 키트는 다음 결제일을 계산하지 않고 스토어가 준 만료 시각을 그대로 저장한다
- 수익을 나누는 서비스 기간은 이 순서로 정한다(0번이 없을 때의 추정이 1~5번이다)
  0. 스토어가 그 거래에 적어 준 서비스 기간(`iap_purchases.service_period_start`, `service_period_end`, 013). 있으면 시작과 끝을 모두 이 값으로 쓰고 아래 추정은 하지 않는다(분개 메모의 출처는 `reported`). 애플은 구독 거래의 구매·만료 시각, 구글은 주문의 서비스 기간이다. 013 전에 쌓은 거래와 스토어가 기간을 주지 않은 거래는 `NULL`이라 아래로 간다. 새로 적는 분개에만 해당한다. 이미 적은 분개는 고치지 않는다
  1. 같은 구독의 다음 거래 시각. 요금제 주기를 알고 다음 거래가 "주기로 계산한 끝 + 4일"보다 늦으면 계산한 끝에서 자른다(결제 재시도로 빈 날은 대가가 없다)
  2. 다음 거래가 없으면 스토어 만료 시각(유예 중에는 쓰지 않는다. 구글은 유예 동안 만료 시각을 밀어 둔다)
  3. 구독 기간 연장(`POST /admin/iap/extend`)이 있으면 연장 전 만료 시각(연장한 날은 무료라 인식하지 않는다)
  4. 스토어 값이 없을 때만 그 거래의 시작에 요금제 주기(`iap_plans.period`, 1달 또는 12달)를 더한다. 말일을 넘기지 않는다: 1/31 + 1달 = 2/28(윤년 2/29), 3/31 + 1달 = 4/30, 2/29 + 1년 = 다음 해 2/28. Go의 `AddDate(0, 1, 0)`은 1/31을 3/3으로 넘기므로 쓰지 않는다. 스토어마다 규칙이 다르다(v0.9.0부터 따로 계산한다). 구글 Play는 공식 문서(Subscription lifecycle)에 따르면 평년 2월에 28일로 옮긴 뒤 계속 28일에 갱신한다(1/31 → 2/28 → 3/28 → 4/28, 3/31 시작이면 4/30 뒤 계속 30일). 그래서 구글은 직전 갱신일에 더한다. 애플은 31일에 시작한 월 구독을 2/28에 갱신한 뒤 3/31로 되돌린다(애플 문서의 예는 1/30 → 2/28 → 3/30). 그래서 애플은 시작이 그 달의 말일이고 같은 구독의 첫 거래의 날이 더 크면 그 날로 돌아간다(그 달에 없으면 말일). 첫 거래를 원장에서 못 찾거나 결제 재시도로 갱신일이 바뀐 애플 구독은 이 계산이 최대 3일 이르다. 그래서 1번의 여유를 4일로 두었다. 어느 쪽이든 1번(다음 거래 시각)이 실제 기간을 준다
  5. 그래도 모르면 인식하지 않고 기다린다(건강 점검의 `recognitionUnknown`. 끝난 달이 있는 거래만 센다)
- 금액은 날짜 수로 나눈다. 28일 달과 31일 달의 금액이 다르다. 예: 59일 동안 59,000원이면 2월 28,000원, 3월 31,000원
- 끝수는 통화의 최소 단위로 내리고 남는 돈은 마지막 달에 넣는다(누적 내림). 그래서 한 거래의 인식 합은 늘 정확히 부가세를 뺀 금액이다
- 날짜는 회계 시간대(`Accounting.Timezone`)의 날짜다. UTC로 자르면 서울 1월 31일 오전이 1월 30일이 된다
- 진행 중인 달은 인식하지 않는다. 끝난 달만 적어 마감한 숫자가 매일 바뀌지 않게 했다
- 다음 갱신이 들어와 서비스 기간의 끝이 바뀌면, 이미 적은 달은 그대로 두고 다음 인식 달에 차액을 적는다(음수일 수 있다)

### 설정

```go
// 요율 값은 예시가 아니라 자리 표시다. 스토어 계약과 세무사 확인 뒤 넣는다
kit := iapkit.New(db, stores, rules, sandbox, iapkit.WithAccounting(iapkit.Accounting{
    Timezone: "Asia/Seoul",               // 분개의 달을 정하는 시간대. 비우면 UTC
    VATRates: map[string]int{"KR": 1000}, // 나라마다 부가세율(만분율, 10% = 1000). 없으면 부가세 줄이 없다
    Fees: map[string]iapkit.StoreFee{     // 스토어마다 수수료. 없는 스토어는 수수료 분개가 없다
        "apple":  {RateBP: appleFeeBP, OnNet: appleOnNet, VATOnFeeBP: appleFeeVATBP},
        "google": {RateBP: googleFeeBP, OnNet: googleOnNet, VATOnFeeBP: googleFeeVATBP},
    },
}))
kit.AdminName = func(r *http.Request) string { return myAdminName(r) } // 마감·검토·조정을 누가 했는지. 없으면 "admin"
```

| 필드 | 뜻 |
|---|---|
| `Timezone` | IANA 이름. 비우면 UTC. **키트를 v0.7.0으로 올리는 배포에서 바로 준다.** 첫 실행이 지금까지의 거래를 모두 채우고, 나중에 바꾸면 이미 적은 분개의 달은 그대로다 |
| `VATRates` | 소비자가에 부가세가 들어 있다고 보고 V = P × r ÷ (10000 + r)로 뗀다. 나라를 모르는 거래와 표에 없는 나라는 부가세 줄이 없다 |
| `VATRounding` | `RoundDown`(기본, 내림) 또는 `RoundHalfUp`. 통화의 최소 단위(원, 센트)로 맞춘다 |
| `Fees` | 스토어(`apple`, `google`)마다 `StoreFee{RateBP, Rate, OnNet, VATOnFeeBP}`(v0.9.0). 기본값은 없다. 아래 표 |
| `FeeRate`, `FeeOnNet` | Deprecated. `Fees`가 비어 있을 때만 본다. 두 스토어에 같은 요율 함수를 쓰고 수수료 부가세는 없다. `Fees`와 함께 주면 `Fees`만 쓰고 로그를 남기며 건강 점검의 `config.feeLegacyIgnored`가 true다(`Fees`에 없는 스토어도 옛 설정으로 돌아가지 않는다) |
| `ProductRecognition` | 한 번 사는 상품: `RecognizeImmediate`(기본, 산 때 매출) 또는 `RecognizeDeferred`(선수수익으로 적고 사람이 조정 분개로 옮긴다) |
| `JournalKeepYears` | 분개와 정산 보고서를 남기는 해 수. 0이면 10년(상법의 상업장부 10년), 5보다 작으면 5, 음수면 지우지 않는다. 달이 든 해의 다음 해 1월 1일부터 센다 |

`StoreFee`의 필드:

| 필드 | 뜻 |
|---|---|
| `RateBP` | 수수료율(만분율, 30% = 3000). 0이고 `Rate`도 없으면 그 스토어는 수수료 분개가 없다 |
| `Rate` | 선택. 거래마다 요율을 정하는 함수(상품이나 산 날에 따라 다를 때). 있으면 `RateBP` 대신 쓴다. 같은 거래에는 늘 같은 값을 줘야 한다(한 번 적은 수수료는 고치지 않는다). 0이면 그 거래의 수수료 분개가 없다 |
| `OnNet` | true면 소비자가에서 그 거래의 부가세(구매 분개의 `vat_payable`)를 뺀 금액에 매긴다. 아니면 소비자가 전체에 매긴다. 어느 쪽이 맞는지는 정산 보고서로 확인한다 |
| `VATOnFeeBP` | 수수료에 얹는 부가세율(만분율). 0이면 없다. 수수료 부가세 FV = F × 비율 ÷ 10000을 통화의 최소 단위로 반올림하고, 분개는 차변 `store_fee` F, `input_vat` FV / 대변 `store_receivable` F + FV다. 매입세액으로 공제받을 수 있는 부가세만 넣는다 |

요율 범위는 0~10000이다. 벗어나면(또는 `apple`, `google`이 아닌 키) 설정 오류로 장부를 적지 않는다. 건강 점검의 `config.fees`에 스토어마다 `{rateBP, rateFunc, onNet, vatOnFeeBP}`, `config.feeSource`(`stores`, `legacy`, 빈 값)가 나온다.

수수료 설정을 나중에 켜거나 바꾸면: 이미 적은 수수료 분개는 그대로다(새 요율로 다시 적지 않는다). 수수료 분개가 없는 지난 거래는 다음 정기 처리에서 새 설정으로 적힌다. 그 거래가 닫힌 달에 속하면 가장 늦은 닫힌 달 뒤의 열린 달에 `originPeriod`와 함께 적힌다. 이미 환불된 거래는 적지 않는다. 달을 닫아 두어도 그 달 거래의 수수료는 열린 달에 적히므로, 지난 거래의 수수료를 넣고 싶지 않으면 조정 분개로 되돌린다.

설정이 틀리면(모르는 시간대 등) 장부를 적지 않고 `configProblems`와 경보에 남는다. 설정 없이 올려도 장부는 UTC로 적힌다(부가세·수수료 없이).

`Kit.AdminName`이 이름을 주면 검토는 마감한 사람과 다른 사람만 할 수 있다. 이름이 없거나 빈 값이거나 예약된 `admin`이면 모두 `admin`으로 적혀 같은 사람인지 알 수 없다. 마감이나 검토 가운데 한쪽이라도 이름이 없으면 검토 응답의 `separationChecked`가 false다.

### 월 마감 절차

달이 끝난 뒤(회계 시간대) 한 사람이 처리하고 다른 사람이 검토한다.

1. `GET /admin/iap/ledger/health`가 `ok: true`인지 본다. 빠진 분개(`missingPurchases`, `missingRefunds`, `missingReversals`, `recognitionDue` 등)가 있으면 정기 대조가 채울 때까지 기다리거나 원인을 고친다
2. `GET /admin/iap/ledger/trial-balance?period=YYYY-MM`으로 시산표를 본다. `balanced`가 true여야 한다(통화마다 차변 합 = 대변 합)
3. `GET /admin/iap/ledger/summary`, `GET /admin/iap/ledger/deferred`로 매출, 환불, 수수료, 선수수익 잔액을 본다. 총액 방식과 순액 방식을 둘 다 준다(어느 쪽으로 신고할지는 세무사 확인 항목). 수수료 부가세는 `inputVatMilli`로 따로 나오고 `feeMilli`에 들지 않는다. `basis`는 서버 추정(`estimated`)과 정산 보고서로 확정한 값(`confirmed`)을 나눈 것이다(v0.9.0)
4. 고칠 것이 있으면 `POST /admin/iap/ledger/adjustments`로 열린 달에 조정 분개를 적는다(`period` 필수, 사유 필수, 합 0, 금액은 통화의 최소 단위의 배수. v0.9.0부터 서버도 검사한다)
5. `POST /admin/iap/ledger/periods/YYYY-MM/close`. `GET /admin/iap/ledger/periods`의 `closeCheck`가 다음에 닫을 달과 그 달 기준으로 빠진 분개 수(`missing`)를 미리 보여 준다(v0.9.0). 앞 달이 모두 닫혀 있고 그 달까지의 분개가 다 적혔을 때만 닫힌다(빠졌으면 `409 ledger_not_ready`와 `missing`). 닫는 순간의 시산표가 남는다
6. 다른 사람이 원본 자료(스토어 보고서, 정산 대사 결과)와 견준 뒤 `POST /admin/iap/ledger/periods/YYYY-MM/review`
7. 회계 프로그램에 옮길 때는 `GET /admin/iap/ledger/export?period=YYYY-MM&kind=totals|lines`(CSV, UTF-8 BOM). 계정 하나의 원장은 `kind=account&account=계정&currency=통화`

계정 하나의 움직임은 `GET /admin/iap/ledger/accounts/{계정}?period=YYYY-MM&currency=통화`(계정별 원장: 시작 잔액, 줄마다 상대 계정과 잔액, 끝 잔액), 한 해의 계정 × 달은 `GET /admin/iap/ledger/general?year=YYYY&currency=통화`(총계정원장)로 본다. 잔액은 시산표와 같이 차변 − 대변이라 부채·수익 계정은 보통 음수다. 응답의 `normal`(`debit` 또는 `credit`)이 계정의 성격이다. `refunds`(수익 차감)와 `cash`, `fx_difference`, `adjustment`는 `debit`으로 둔다(v0.8.0)

닫힌 달에 속할 일이 늦게 오면(늦은 환불 등) 가장 늦은 닫힌 달 뒤의 가장 이른 열린 달에 적고 `originPeriod`에 원래 달을 남긴다. 분개가 없어 달 줄이 없던 달(빈 달)도 그 뒤의 달이 닫혔으면 닫힌 것으로 본다(빈 달에 적으면 닫힌 달의 시작 잔액이 바뀌어서다). 닫힌 달 자체를 고쳐야 하면 `POST .../reopen`(사유 필수)으로 연다. 그 뒤의 닫힌 달도 함께 열린다.

### 보관 삭제 보류(v0.9.0)

세무조사나 분쟁으로 보관 기간이 지난 달의 기록을 더 남겨야 하면 `POST /admin/iap/ledger/periods/YYYY-MM/hold`에 `{"until": "YYYY-MM-DD", "reason": "사유"}`를 보낸다. 그 날까지(그 날 포함, UTC 날짜) 그 달의 분개와 정산 보고서·대사 결과는 정기 처리의 보관 삭제에서 빠진다. 푸는 것은 `{"until": null, "reason": "사유"}`다. 사유는 필수이고 걸고 푼 기록이 `log`에 `action: "hold"`로 남는다. 달 목록의 `holdUntil`이 지금 걸린 날짜다. 분개가 한 번도 없어 달 줄이 없는 달에는 걸 수 없다(`404`).

보류는 지우기를 늦추기만 한다. 보관 삭제 함수(`iap_ledger_purge`)의 5년 하한과 닫힌 달만 지우는 조건은 그대로다.

### 정산 대사 절차

1. 스토어에서 보고서를 받는다
   - 구글: Play Console 보고서 저장소(Cloud Storage)의 `earnings/earnings_YYYYMM.zip`(보통 다음 달 5일까지), `sales/salesreport_YYYYMM.zip`(Estimated sales, 분석용)
   - 애플: App Store Connect의 재무 보고서(GZIP 안의 탭 구분 `.txt`). 기본은 지역마다 파일이 따로 온다. 같은 달의 지역 파일을 모두 올린다
2. 올린다: `POST /admin/iap/recon/reports?kind=google_earnings|google_sales|apple_financial|apple_financial_detail&period=YYYY-MM&name=파일이름`, 본문은 파일 그대로(32 MiB까지). 날짜만 있는 칸의 시간대는 `timezone`으로 바꿀 수 있다(기본: 구글 Earnings와 애플은 `America/Los_Angeles`, Estimated sales는 `UTC`)
   - 칸은 이름으로 읽는다. 꼭 필요한 칸이 없으면 `400 recon_missing_columns`가 무엇이 없는지 알려 준다. 금액이나 날짜를 못 읽으면 `400 recon_bad_file`이 줄 번호와 칸 이름을 알려 준다
   - 같은 파일을 다시 올리면 처음 것을 준다(`duplicate: true`). 같은 달의 새 파일은 앞 파일을 대체한다(구글은 늘, 애플은 나라·통화가 겹칠 때)
3. 결과를 본다: `GET /admin/iap/recon/reports/{id}?status=open`

   | 상태 | 뜻 |
   |---|---|
   | `matched` | 맞음 |
   | `mismatch` | 둘 다 있는데 다름. `reasons`: `amount`, `currency`, `refund`, `product`, `quantity`, `partial_refund` |
   | `only_store` | 보고서에만 있음(원장에 없는 거래, 키트 밖에서 판 것) |
   | `only_ledger` | 원장에만 있음 |
   | `pending` | 원장에만 있지만 보고서가 아직 그 때까지 다루지 않음(보고서의 마지막 거래보다 뒤, 그 달이 아직 안 끝남) |

   - 구글은 주문 번호로 건마다 맞춘다(구독은 원장의 거래 ID, 한 번 사는 상품은 `order_id`). 탈퇴 보관 테이블의 거래도 본다
   - 애플은 보고서에 거래 번호가 없어 (상품, 나라, 통화)마다 수량과 금액(Customer Price × Quantity)의 합으로 맞춘다. 원장은 보고서 기간 안에 산 거래 수 − 환불된 거래 수다. 금액은 일부만 환불됐으면 그 비율만 뺀다
4. 다른 것은 원인을 보고 사유를 적어 닫는다: `POST /admin/iap/recon/items/{id}/resolve {"reason"}`. 원장에 늦게 들어온 거래를 반영하려면 `POST /admin/iap/recon/reconcile {"kind","period"}`. 다시 맞춘 결과가 바뀌면 처리 표시가 지워진다
5. 수수료 차액을 본다: `GET /admin/iap/recon/confirm?kind=&period=`. 통화마다 보고서 수수료, 장부 추정, 이미 적은 확정 조정, 차액과 적게 될 줄을 준다. 구매 통화와 정산 통화가 다른 것은 환산이 필요해 `skipped.crossCurrency`로만 보인다
6. 사람이 확인한 뒤 적는다: `POST /admin/iap/recon/confirm {"kind","period","currency"}`. 장부 추정은 `store_fee`와 수수료 부가세(`input_vat`, 응답의 `ledgerFeeVatMilli`)를 더한 값으로 견주고, 차액은 `store_fee`에만 적는다(보고서의 수수료가 부가세를 포함한 금액이라고 본다. 부가세를 따로 바로잡으려면 조정 분개로 한다). 처리하지 않은 결과가 있으면 `409 recon_unresolved`다. 조정 분개(`basis=confirmed`)가 보고서 달에(닫혀 있으면 가장 늦은 닫힌 달 뒤의 열린 달에) 적힌다. 자동으로 적는 길은 없다. 애플 재무 보고서와 상세 재무 보고서는 같은 판매라 확정을 함께 센다(한쪽으로 확정하면 다른 쪽의 차액은 0이다)

- 원문은 gzip으로 보관한다. 구글 보고서는 구매자의 주·우편번호·도시와 기기 칸을 지운 뒤 보관한다(새로 모으는 개인정보를 만들지 않으려고. 지운 칸은 `rawNote`). 원래 파일은 스토어 쪽에 남는다
- 보고서, 줄, 결과는 분개와 같은 기간(`JournalKeepYears`) 뒤에 지운다. 보류가 걸린 달은 보류 날짜까지 남긴다

### 한계

- **회계의 기준은 스토어 정산 보고서다.** 서버 금액은 추정이다. 애플 문서도 서버 API의 가격을 매출 인식·대사에 쓰지 말고 App Store Connect 보고서를 기준으로 하라고 적는다
- **실제 정산 파일로 확인하지 못했다**(출시 전이라 파일이 없다). 파서는 스토어 도움말의 칸 이름으로 만들었고 시험은 그 칸 이름으로 지어낸 파일로 했다. 확인하지 못한 것:
  - 구글 Earnings의 `Tax`, `Google fee` 줄의 부호(부호를 믿지 않고 절댓값과 `Transaction Type`으로 판단한다), `Charge` 금액에 세금이 들었는지(원장 가격이 `Charge`나 `Charge + Tax`와 같으면 맞다고 본다), 날짜의 시간대(도움말끼리 태평양 시간과 UTC로 어긋난다), 환불이 어느 달 보고서에 잡히는지, zip 안의 파일 이름과 인코딩
  - 애플 반품(`R`) 줄의 수량·금액 부호(어느 쪽으로 와도 음수로 맞춘다), 꼬리 줄이 있는지, 회계 달력의 시간대, `Vendor Identifier`가 앱 내 구입의 상품 ID와 같은지
- **세무 처리는 세무사 확인이 필요하다.** 스토어마다 수수료율, 수수료를 소비자가와 부가세를 뺀 금액 가운데 어디에 매기는지(`OnNet`), 수수료 부가세를 공제받을 수 있는지(`VATOnFeeBP`), 부가세 끝수(기본 내림), 총액 방식과 순액 방식, 해외 매출의 영세율, 환산 환율의 기준일, 애플 보고서의 "수수료"(Customer Price − Partner Share)에 애플이 걷어 낸 세금이 섞이는지
- 원장이 모르는 것은 장부도 모른다: 구글의 부분 환불, 업그레이드 때 스토어가 돌려준 일할 금액, 실제 입금과 환차(사람이 조정 분개로 적는다)
- 장부 테이블의 수정 금지는 트리거라 테이블 소유자와 슈퍼유저는 우회할 수 있다(`ALTER TABLE ... DISABLE TRIGGER`, 트리거·함수 바꾸기). 또 장부 테이블에 `DELETE` 권한이 있는 역할은 트랜잭션에서 `SET LOCAL iap.allow_purge = 'on'`을 켜면 지우기 막이를 지난다(보관 삭제 함수가 쓰는 표시라 누구나 켤 수 있다). 앱이 접속하는 역할을 테이블 소유자와 나누고 장부 테이블에는 `INSERT, SELECT`만 주는 배포를 권한다. 그러면 지우는 길은 `iap_ledger_purge`(5년 하한, 닫힌 달만) 하나다(이 권한 구성은 시험하지 못했다)
- 성능(로컬 PostgreSQL 14, 구독 5만 개 = 원장 10만 줄, 분개 약 25만 개, K4 검토에서 잰 값): 첫 채우기 약 1분 30초(정기 대조가 30초씩 나눠 이어서 한다), 할 일이 없는 채우기 약 0.8초(1분마다), 할 일이 없는 수익 인식 약 1.5초(고치기 전 26초), 건강 점검 약 3.5초(고치기 전 23초. `/admin/iap/stats`도 이것을 부른다), 달이 끝난 직후에는 살아 있는 구독마다 인식을 계산한다(5만 개에 약 1분 30초, 여러 바퀴에 이어서). 채우기는 원장 전체를 읽는 쿼리라 원장 크기에 비례한다. 운영 DB가 다른 기계에 있으면 왕복 지연만큼 더 걸린다
- `GET /admin/iap/ledger/deferred`(앞으로의 일정)는 인식할 것이 남은 거래마다 서비스 기간을 계산한다. 구독이 아주 많으면 느리다

## 시험

```sh
# 일회용 PostgreSQL이 필요하다. 키트 시험은 그 안에 스키마를 새로 만들어 users 테이블 하나만 두고 돈다
TEST_DATABASE_URL=postgres://... go test -race ./iapkit/...
```

- `chaos_test.go`: 네트워크 장애 시험(toxiproxy). 평소에는 건너뛴다. 구매 제출과 환불 알림 처리 도중 서버와 DB 사이 연결을 여러 지점에서 끊고(`limit_data`, 요청 방향과 응답 방향을 따로), 장애가 걷힌 뒤 다시 냈을 때 정확히 한 번만 주고 한 번만 회수하는지 본다. "DB는 커밋했는데 서버는 실패로 아는" 경우가 여기에 들어 있다

```sh
brew install toxiproxy
toxiproxy-server &
toxiproxy-cli create -l 127.0.0.1:55433 -u 127.0.0.1:55432 pg   # 55432가 일회용 PostgreSQL
TEST_DATABASE_URL='postgres://test@127.0.0.1:55433/test?sslmode=disable' \
TEST_TOXIPROXY='http://127.0.0.1:8474/proxies/pg' go test ./iapkit/ -run TestIAPChaos -count=1 -v
# 시험 전체를 지연이 낀 연결로: toxiproxy-cli toxic add -n lat -t latency -a latency=3 -a jitter=3 pg
```

- `rules_test.go`: 대상이 없는 앱 규칙(`Rules{}`, `Rules{Cap: 3}`)으로 사고, 넘기고, 환불한다
- `kit_test.go`의 `testRules`: 대상이 연도이고 대상마다 3칸까지인 규칙으로 연도·상한을 시험한다
- `iap/`: 스토어 API는 가짜(`fake.go`)로 시험한다

## 하지 않는 것

- 화면과 문구 전체. 앱이 만든다(LEGAL.md의 앱 체크리스트)
- 로그인. `Kit.Auth`로 앱의 인증을 받는다
- 가격 저장과 계산. 스토어가 정한다
- 세무 신고. 원장은 결제 사실의 기록이다. 장부(009)는 그 기록을 차변·대변으로 다시 적은 추정 장부이고, 회계의 기준은 스토어 정산 보고서다. 세무 처리는 세무사가 확인한다(L22, [아래 절의 한계](#한계))
- 계정 삭제. 앱이 `users` 줄을 지우면 원장은 주인만 비운 채 남는다
