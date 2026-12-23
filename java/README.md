# iapkit-spring-boot-starter (Java판, 초기 판)

> 초기 판이다. 운영에 쓰기 전에 검증이 필요하다. 애플·구글 실제 스토어와는 한 번도 통신해 보지 못했다(아래 "확인 안 된 것").

Go판 iapkit(저장소 맨 위)을 Java(Spring Boot 3)로 옮긴 것이다. 같은 PostgreSQL 테이블, 같은 HTTP 경로·JSON·상태 코드·오류 코드를 쓴다.
앱(Flutter, React Native 패키지)은 서버가 Go인지 Java인지 몰라도 된다.

- 좌표: `io.github.dj258255:iapkit-spring-boot-starter` (아직 어디에도 배포하지 않았다)
- Java 21, Spring Boot 3.5, Gradle(Kotlin DSL). JPA는 쓰지 않는다. `JdbcTemplate` + `TransactionTemplate`
- 앱의 `DataSource`와 트랜잭션 매니저를 그대로 쓴다

## 붙이는 법

1. 의존성을 넣는다(`implementation("io.github.dj258255:iapkit-spring-boot-starter:…")`). 로컬이면 `./gradlew publishToMavenLocal`
2. 앱 DB에 사용자 테이블을 둔다. 기본은 `users (id BIGINT PRIMARY KEY)`. ID 칸이 UUID이면 `iapkit.users.id-type=UUID`(아래 "사용자 번호가 UUID인 앱")
3. `application.properties`에 `iapkit.enabled=true`
4. 앱이 빈을 준다
   - `IapUserResolver`(필수, UUID 앱은 대신 `IapUserIdResolver`): `HttpServletRequest` → `Optional<Long>`. 비면 401
   - `IapCatalog`: 파는 상품(구독, 한 번 사는 상품, 요금제). 켤 때마다 `ON CONFLICT DO NOTHING`으로 없는 줄만 넣는다
   - `IapRules`: 대상·상한·문구. 없으면 대상 없는 앱(`IapRules.none()`)
   - `IapAdminCheck`: 운영자 확인(`HttpServletRequest` → boolean). 없으면 `/admin/iap/*`는 모두 404
   - `IapAdminCheck`가 쿠키로 운영자를 확인하면 쿠키의 `SameSite`나 CSRF 토큰이 여전히 필요하다. 키트는 `Sec-Fetch-Site: cross-site`인 `/admin/iap/*`의 GET·HEAD 아닌 요청만 404로 거절한다(헤더 없는 요청은 지나간다)
5. 스토어: 아래 설정으로 실제 스토어를 켜거나, 앱이 `IapStore` 빈을 직접 준다(시험은 `FakeIapStore`)

```java
@Bean IapUserResolver resolver() { return req -> myAuth(req); }   // Optional<Long>
@Bean IapCatalog catalog() {
    return new IapCatalog(
        List.of(new IapCatalog.Subscription("apple", "com.example.pro.monthly", "pro")),
        List.of(new IapCatalog.OneTime("apple", "com.example.coins.100", 100)),
        List.of(new IapCatalog.Plan("apple", "com.example.pro.monthly", "", "month")));
}
@Bean IapRules rules() {
    return IapRules.builder().targetRequired(true).cap(3)
        .validTarget(s -> s.matches("^(20[0-9]{2}|2[1-9][0-9]{2}|[3-9][0-9]{3})$")).build();
}
```

시작 순서: 모든 빈이 만들어진 뒤(`SmartInitializingSingleton`) 키트 마이그레이션 → 상품 등록. 앱의 마이그레이션(Flyway 등)이 먼저 끝나 있다.

## 설정 (`iapkit.*`)

| 이름 | 뜻 | 기본 |
|---|---|---|
| `enabled` | 켠다. 꺼져 있으면 빈도 경로도 없다 | false |
| `migrate` | 시작할 때 마이그레이션을 돌린다 | true |
| `worker` | 켜자마자, 그 뒤 1분마다, 새 알림이 오면 바로 정기 대조를 돌리고, 웹훅·출구 보내기 스레드를 띄운다 | true |
| `events.keep` | 권한 변경 이벤트 보존 기간(`Duration`, 예 `45d`). 1일보다 짧으면 1일(Go판 `Kit.EventKeep`). 이벤트 모듈이 있어야 쓰인다 | 30일 |
| `webhooks[].name`, `url`, `secrets[]` | 이벤트를 밀어 줄 받는 곳(Go판 `Kit.Webhooks`). 이름은 소문자·숫자·`-`·`_` 63자까지, 서명 키는 `whsec_<base64>` 24바이트 이상(여럿이면 모두로 서명). 틀린 받는 곳은 경보만 남기고 건너뛴다 | |
| `sales-paused` | 새 판매만 막는다(`sales: false`, 결제 의도 `409 iap_sales_paused`). 이미 결제한 거래의 제출·알림·대조는 그대로 | false |
| `allow-sandbox` | 샌드박스 거래에도 지급(TestFlight, 심사). 켜 두면 결제하지 않은 사람도 권한을 받는다 | false |
| `seller-json` | 앱에 보여 줄 사업자 정보(JSON 객체: name, owner, address, phone, email, bizNo, saleNo, host). 없으면 환경 변수 `IAP_SELLER_JSON`. 저장소에 적지 않는다 | |
| `messages.locale` | 기본 오류 문구의 언어. `ko` 또는 `en`(Go판 `Rules.Locale`, 같은 영어 문구). 모르는 값은 `ko`. 앱이 `IapRules` 빈을 직접 만들면 이 설정은 쓰이지 않고 `IapRules.builder().locale("en")`로 정한다 | `ko` |
| `renewal-notice-days` | 갱신일 며칠 전부터 연 구독에 갱신 예정 고지(T4)를 쓰는지. 2~60 밖이면 14 | 14 |
| `refund-daily-cap` | 24시간에 서버가 스토어에 요청하는 환불 상한. 0이면 환불하지 않는다 | 20 |
| `users.table`, `users.id` | 사용자 테이블과 키 칸. 소문자·숫자·`_`만, 테이블에는 스키마(`app.members`)를 붙일 수 있다 | `users`, `id` |
| `users.id-type` | 키 칸의 타입 `BIGINT` 또는 `UUID`(대소문자 무관). 키트 테이블의 `user_id` 칸이 이 타입으로 만들어진다. 다른 값은 켤 때 거절 | `BIGINT` |
| `apple.key-p8`, `key-id`, `issuer-id`, `bundle-id`, `app-apple-id`, `root-certs`, `online-checks` | 애플. 앞의 넷이 모두 있어야 켜진다. 루트 인증서(.cer)는 앱이 직접 넣는다 | |
| `google.key-json`, `package-name` | 구글 서비스 계정 키와 패키지 | |
| `google.push-audience`, `push-email` | 구글 알림(Pub/Sub 푸시) OIDC 확인 값. 없으면 `/iap/notifications/google`은 404 | |

키 값은 저장소에 적지 않는다. 배포 환경의 설정으로만 준다.

## HTTP 경로 (Go판과 같다)

`GET /iap/me`, `GET /iap/purchases`, `POST /iap/intent`, `POST /iap/intent/release`, `POST /iap/purchases`, `GET /iap/notices`, `POST /iap/notices/read`, `POST /iap/notifications/apple`, `POST /iap/notifications/google`

운영자 경로(`IapAdminCheck`가 true일 때만, 아니면 404): `GET /admin/iap/stats`, `GET /admin/iap/users/{id}`, `GET /admin/iap/lookup?order=`, `GET /admin/iap/monthly?month=YYYY-MM[&env=sandbox]`, `GET /admin/iap/purchases`, `GET /admin/iap/daily`, `GET /admin/iap/subscriptions`, `GET /admin/iap/notifications`, `POST /admin/iap/purchases/{id}/resync`, `POST /admin/iap/extend?request=&days=[&user=][&dry=1]`(장애 보상으로 구독 기간 늘리기, `IapExtender`를 구현한 스토어만. 애플·구글 어댑터는 구현했지만 실제 호출은 시험하지 못했다), 운영자 지급 `POST /admin/iap/users/{id}/grants`, `POST /admin/iap/grants/{id}/revoke`, `GET /admin/iap/grants`(응답은 Go판과 같고 `GET /iap/me`에 `grants`가 실린다. `granted_by`·`revoked_by`는 `IapAdminName` 빈이 준 이름이고, 빈이 없거나 빈 값이면 `admin`이다). 거래 ID·구매 토큰은 응답에 내지 않는다.

- 오류는 `{"error":{"code","message"}}`. 코드와 상태는 `docs/server.md`와 같다
- 요청 본문은 1MiB까지. 넘으면 400(Go판의 `MaxBytesReader`와 같다). 구글 알림은 본문을 읽기 전에 인증부터 한다

붙인 앱의 전체 예: [`example/`](example/README.md)(가짜 스토어, `X-User` 인증, 코인 쓰기, curl 순서, 시험)

## 스토어 밖 결제(`spec.md` 16장)

`iapkit.modules=web`을 켜고 결제 공급자(`PaymentProvider` 빈)가 있으면 경로가 생긴다. 상품은 `iap_products`, 가격은 `iap_web_prices`에 넣는다. 금액과 통화는 이 표에서만 정한다.

| 설정 | 뜻 |
|---|---|
| `iapkit.toss.secret-key` (없으면 환경 변수 `IAP_TOSS_SECRET_KEY`) | 토스 시크릿 키. 있으면 `toss` 경로가 켜진다. `test_`로 시작하면 샌드박스 |
| `iapkit.toss.webhook-keys` (`IAP_TOSS_WEBHOOK_KEYS`) | 웹훅 서명 키(쉼표로 둘까지). 비면 서명을 보지 않고 조회로만 확인한다 |
| `iapkit.portone.api-secret` (`IAP_PORTONE_API_SECRET`) | PortOne V2. 나머지: `store-id`, `channel-key`, `test`, `webhook-secrets` |
| `iapkit.stripe.secret-key` (`IAP_STRIPE_SECRET_KEY`) | Stripe. `sk_test_`면 샌드박스. 나머지: `success-url`, `cancel-url`, `webhook-secrets`, `api-version` |
| `iapkit.paypal.client-id` (`IAP_PAYPAL_CLIENT_ID`) | PayPal. 나머지: `client-secret`, `sandbox`, `return-url`, `cancel-url`, `webhook-id`, `brand` |
| `iapkit.nicepay.client-key` (`IAP_NICEPAY_CLIENT_KEY`) | 나이스페이먼츠. 나머지: `secret-key`, `sandbox`, `return-url` |
| `iapkit.inicis.mid` (`IAP_INICIS_MID`) | KG이니시스. 나머지: `sign-key`, `api-key`, `client-ip`, `sandbox`, `return-url`, `close-url` |
| `iapkit.kcp.site-code` (`IAP_KCP_SITE_CODE`) | NHN KCP. 나머지: `cert`, `private-key`, `private-key-password`, `sandbox`, `mobile`, `return-url`. 키가 틀리면 KCP만 끄고 `iap alert:` 로그를 남긴다 |
| `iapkit.billing-keys` (`IAP_BILLING_KEYS`) | 빌링키를 암호화하는 키 `ID:base64(32바이트)`(쉼표로 여럿, 맨 앞이 새로 쓰는 키). 형식은 Go판과 같다. 없으면 정기 결제 등록을 받지 않는다 |

- 공급자마다 첫 줄의 값이 있으면 그 경로가 켜진다. 나머지 이름도 같은 규칙으로 환경 변수가 된다(`iapkit.stripe.success-url` = `IAP_STRIPE_SUCCESS_URL`)
- `sandbox`, `test`, `mobile`은 정확히 `true`일 때만 켜진다. 비면 운영이다
- 경로: `POST /iap/web/checkout`, `POST /iap/web/confirm`, `POST /iap/notifications/{route}`, `POST /iap/web/billing/start`, `POST /iap/web/billing/confirm`, `GET /iap/web/billing`, `POST /iap/web/billing/cancel`, `POST /iap/web/billing/resume`, `DELETE /iap/web/billing/cards/{id}`, `POST /iap/web/consents`. 운영자: `GET /admin/iap/web/payments`, `GET /admin/iap/web/payments/{id}`, `POST /admin/iap/web/payments/{id}/cancel`
- 결과 모름 대조와 갱신 청구는 `iapkit.worker`의 정기 작업이 한다
- 같은 DB에 Go판이 붙어도 되게 행 상태, 멱등 키, 잠금 이름, 빌링키 암호문 형식을 맞췄다
- 카드 번호와 CVC는 받지 않는다. 결제 키, 빌링키, 공급자 응답 본문은 로그와 오류 문구에 싣지 않는다
- 공급자: Go판과 같은 일곱(토스, PortOne, Stripe, PayPal, 나이스페이, KG이니시스, NHN KCP). 앱이 `io.github.dj258255.iapkit.pay`의 인터페이스를 구현한 빈을 줘도 그 경로가 켜진다. 같은 경로면 앱의 것을 쓴다. 시험에는 `FakePaymentProvider`, `FakeBiller`, `FakeSubscriptionProvider`를 쓴다
- PG 정산 대사: 토스, Stripe, PayPal은 공급자를 켜면 된다. 그 밖은 아래 장부 절의 `IapSettler` 빈을 앱이 준다

### 외부 구매 보고(`spec.md` 16.20, 16.21)

스토어 밖에서 끝난 결제를 애플·구글에 보고한다. 테이블, 본문 형식, 거래·환불 ID, 재시도, 잠금 이름이 Go판과 같아서 같은 DB를 함께 써도 된다. web 모듈이 필요하다.

| 설정 | 뜻 |
|---|---|
| `iapkit.apple.external-reports` (없으면 `IAP_APPLE_EXTERNAL_REPORTS`) | `on`이면 애플 보고(16.20). 키는 `iapkit.apple.key-p8`, `key-id`, `issuer-id`, `bundle-id`(없으면 Go판과 같은 `IAP_APPLE_*`) |
| `iapkit.google.external-reports` (없으면 `IAP_GOOGLE_EXTERNAL_REPORTS`) | `on`이면 구글 보고(16.21). 키는 `iapkit.google.key-json`, `package-name`(없으면 `IAP_GOOGLE_KEY_JSON`, `IAP_GOOGLE_PACKAGE`) |

- `on`, `off`, 빈 값이 아니거나, 켰는데 키가 모자라면 시작하지 않는다(설정 값은 YAML 때문에 `true`, `false`도 받는다)
- 세금은 앱이 `IapExternalTax` 빈으로 준다. 빈이 없으면 거래 줄을 만들지 않는다(애플의 거래 없음·모르는 토큰 보고만 한다)
- 경로: `POST /iap/web/apple/tokens`. 운영자: `GET /admin/iap/web/{apple|google}/reports`, `POST /admin/iap/web/{apple|google}/reports/{id}/requeue`. 켜지 않은 쪽은 404. 결제 공급자가 하나도 없으면 다른 web 경로처럼 404
- 결제: `POST /iap/web/checkout`의 `externalPurchaseId`, `googleExternalToken`. 보고를 켜지 않았으면 `404 iap_external_off`
- `AppleExternal`, `GoogleExternal` 빈을 앱이 직접 주면 그것을 쓴다
- Go판과 다른 것: 경보에 외부 구매 토큰 ID와 스토어의 사유 문장을 싣지 않는다(사유는 `last_error`와 운영자 목록에 있다). 운영자 목록의 시각은 다른 Java판 경로처럼 초 단위다

```java
@Bean IapExternalTax externalTax() {
    // 세율 값은 예시다. 세무 확인 뒤 정한다. 애플은 세 글자 나라, 구글은 두 글자 나라
    return in -> new IapExternalTax.Tax(in.store().equals("apple") ? "KOR" : "KR", in.amountMilli() / 11);
}
```

## 회계 장부와 정산 대사

하는 일, 분개 예, 마감·대사 절차, 한계는 [`docs/server.md`의 장부 절](../docs/server.md#회계-장부와-정산-대사), 경로마다의 요청·응답은 [`docs/spec.md` 3.8](../docs/spec.md#38-운영자-경로선택)과 같다. 선택 모듈이라 `iapkit.modules=ledger`를 켠다.

```java
// 요율 값은 자리 표시다. 스토어 계약과 세무사 확인 뒤 넣는다
@Bean IapAccounting accounting() {
    return IapAccounting.builder()
        .timezone("Asia/Seoul")          // 비우면 UTC
        .vatRate("KR", 1000)             // 만분율
        .fee("apple", new IapAccounting.StoreFee(appleFeeBP, null, appleOnNet, appleFeeVatBP))
        .fee("google", new IapAccounting.StoreFee(googleFeeBP, null, googleOnNet, googleFeeVatBP))
        .build();
}
@Bean IapAdminName adminName() { return req -> myAdminName(req); }   // 선택. 없으면 "admin"
```

| Go | Java |
|---|---|
| `WithAccounting(Accounting{…})` | `IapAccounting` 빈(`IapAccounting.builder()`). 빈이 없으면 UTC, 부가세·수수료 줄 없음 |
| `Kit.AdminName` | `IapAdminName` 빈 |
| `iap.Settler`(PG 정산 대사) | `IapSettler` 빈을 결제 경로마다 하나. 토스, Stripe, PayPal은 키트가 만든다 |
| 정기 대조의 7번째 단계 | 같다(`worker`가 켜져 있을 때) |

- 경로: `/admin/iap/ledger/*`, `/admin/iap/recon/*`(`IapAdminCheck`가 true일 때만)
- 시각은 초 단위 UTC로 낸다(Go판은 나노초까지 낼 수 있다)
- PG 정산 대사는 `iap_payments`에 있는 줄과 맞춘다. `web` 모듈이 없으면 그 경로는 404다

## 지급 후 앱 쪽 처리: 원장을 읽는 `IapLedger`

이벤트로 지급을 알려 주지 않는다. 지급·회수 경로가 여러 갈래(제출, 알림이 먼저 온 경우, 대상을 나중에 채움, 환불, 애플의 환불 되돌림, 상한 넘김)라서 "정확히 한 번, 정확한 증감"을 보장하는 이벤트를 만들기 어렵다.
대신 앱은 사본을 두지 않고 원장에서 합계를 읽는다. `IapLedger` 빈은 호출한 쪽의 `@Transactional`/`TransactionTemplate` 트랜잭션에 그대로 참여한다.

| 메서드 | 뜻 |
|---|---|
| `void lockUser(long userId)`, `lockUser(Object userId)` | 키트가 지급·환불 때 잡는 것과 같은 사용자 줄 잠금(`SELECT … FOR NO KEY UPDATE`, `users` 설정 반영). 트랜잭션 밖에서 부르면 예외 |
| `int units(long userId, String target)`, `units(Object userId, String target)` | 그 대상에서 환불되지 않고 상한을 넘지 않은 거래가 준 수량의 합. 대상이 없는 앱은 `""` |
| `List<String> entitlements(long userId)`, `entitlements(Object userId)` | 지금 유효한 구독 권한 |

쓰면 줄어드는 잔액(코인 등)을 만드는 법

- 앱은 자기 테이블에 쓴 양(`spent`)만 적는다. 잔액 = `units` − `spent`
- 쓸 때는 한 트랜잭션에서 `lockUser` → `units` 읽기 → `spent` 갱신
- 환불은 키트가 같은 사용자 줄을 잠그고 원장을 바꾸므로, 환불과 쓰기가 차례로 일어난다
- 잠금 순서: 사용자 줄 잠금을 항상 먼저, 그다음 앱의 다른 줄. 이 순서를 어기면 교착이 날 수 있다
- 잠금을 오래 잡지 않는다. 트랜잭션 안에서 외부 호출을 하지 않는다

```java
tx.execute(st -> {
    ledger.lockUser(userId);
    int bought = ledger.units(userId, "");
    int spent = jdbc.queryForObject("SELECT spent FROM app_wallet WHERE user_id=?", Integer.class, userId);
    if (bought - spent < amount) return false;
    jdbc.update("UPDATE app_wallet SET spent = spent + ? WHERE user_id=?", amount, userId);
    return true;
});
```

시험(`LedgerWalletTest`)이 고정한 것: 100 구매 뒤 60 쓰기 성공/다시 60 거절, 여러 스레드가 동시에 60씩 써도 한 번만 성공, 환불 처리 뒤 `units` 감소가 앱 트랜잭션에서 보임.

## Go판과 같은 것

- 테이블: 저장소 맨 위 `migrations/*.sql`과 `modules.txt` 한 벌을 빌드가 리소스로 넣는다(복사하지 않는다). 번호만 `iapkit_schema_history`에 기록, `{{users}}` 치환, 트랜잭션 advisory lock(`iapkit.migrate`), 새 번호가 있으면 시작 거부
- 선택 모듈(`spec.md` 6.1): 핵심 테이블은 늘 만들고 `iapkit.modules=ledger,events,web` 중 켠 것과 이미 깔린 것만 만든다. Java판이 쓰는 모듈은 `events`(트리거가 이벤트를 쌓고, 정기 작업이 만료·정리를 하고, 꺼내 가기·웹훅·출구가 읽는다)와 `web`(스토어 밖 결제), `ledger`(회계 장부와 정산 대사)다. 모듈이 없으면 그 정기 단계를 건너뛴다
- Go판이 적용한 DB에 Java판을, Java판이 적용한 DB에 Go판을 붙일 수 있게 만들었다(기록 모양이 같다는 것까지만 시험했다. Go 프로세스와 실제로 섞어 돌려 보지는 않았다)
- 동시성: 사용자 줄 `FOR NO KEY UPDATE`, 구독 단위 `pg_advisory_xact_lock(hashtextextended(...))`(키 문자열도 Go와 같다), 유일 제약 + `ON CONFLICT DO NOTHING`, `lock_timeout 5s`/`statement_timeout 10s`/`idle_in_transaction_session_timeout 30s`를 `set_config(..., true)`로 트랜잭션에만
- 순서: 스토어 조회(트랜잭션 밖) → 짧은 트랜잭션(잠금, 원장, 지급) → 커밋 뒤 스토어 확인(acknowledge/consume)
- 구매 제출의 판단 순서, 결제 의도(reservation), 상한 넘김 환불, 결제한 계정이 탈퇴한 거래, 다른 계정이 결제한 거래, 대상 모름 거래(소비하지 않음)

## Go판과 다른 것

- 설정: 환경 변수(`IAP_*`) 대신 Spring 설정(`iapkit.*`)
- 사용자 확인: `Kit.Auth` 함수 대신 `IapUserResolver`(번호가 UUID이면 Go의 `Kit.AuthID`처럼 `IapUserIdResolver`)
- 사용자 줄이 없으면 `lockUser`가 `IapUserNotFoundException`을 던지고 HTTP는 404(Go는 `pgx.ErrNoRows`가 404)
- 단계 마감은 항목 사이에서만 확인한다. 이미 시작한 스토어 호출은 단계 마감으로 끊지 않는다(Go판은 `context` 마감으로 끊는다. 호출마다 15초 제한은 있다)
- 한도(429) 쉬기는 Go판처럼 거래 조회와 목록 조회(이력, 환불 목록)를 따로 센다. 애플 라이브러리 오류에는 `Retry-After`가 없어 애플은 기본 1분만 쉰다
- 운영 지표는 `Kit.Metrics` 대신 Micrometer로 낸다. 앱에 `MeterRegistry` 빈(예: `spring-boot-starter-actuator`)이 있을 때만 켜지고, 없으면 지표는 없다. Micrometer는 선택 의존성이라 키트가 끌어오지 않는다. 앱이 `IapMetrics` 빈을 직접 주면 그것을 쓴다. 이름은 Go와 같은 뜻의 점 표기(`iapkit.verify.requests` 등)이고, Prometheus로 내보내면 Go와 같은 글자(`iapkit_verify_requests_total`)가 된다(`docs/spec.md` 13장)
- 경보는 `OnAlert` 함수 대신 Spring 이벤트 `IapAlertEvent`로 발행한다(`@EventListener`로 받는다). 로그에는 "iap alert:"로 남는다
- 스토어 호출 제한 시간(15초, 목록 조회 30초)은 호출을 별도 스레드에서 돌려 건다. `IapStore` 구현은 부른 쪽의 `ThreadLocal`(트랜잭션, MDC)에 기대지 않는다. 확인·환불·연장은 인터럽트와 떼어 둔다. 제한을 넘긴 호출은 어댑터의 연결·읽기 제한 시간까지 뒤에서 계속될 수 있다
- 정기 대조는 세션 advisory lock(`iapkit.sweep`, Go와 같은 이름)을 잡은 한 서버만 돈다. Go 서버와 Java 서버가 섞여 있어도 한쪽만 돈다
- 요청 JSON을 읽는 규칙은 Jackson이다. 예: `units`에 `1.0`을 주면 Go는 거절하고 Jackson은 받는다(시험하지 않음)

## 옮긴 것(Go판에만 있던 것)

- `GET /iap/purchases`(구매 내역)와 사업자 정보(`/iap/me`의 `seller`)
- 스토어 목록으로 빠진 알림·환불 메우기(`IapNoticeHistory`: 애플 알림 이력, `IapVoidedLister`: 구글 무효 구매 목록). 6시간에 한 번, 실패하면 15분 뒤
- 갱신 예정 고지(T4, 연 구독만, 6시간에 한 번 찾고 같은 갱신은 한 번만 쓴다)
- 보관 기간 지난 기록 삭제(탈퇴한 사람의 5년 지난 기록, 하루에 한 번, 1000줄씩)
- 경보(`IapAlertEvent`, 종류마다 한 시간에 한 번)와 설정 문제 경보(구글 알림 인증 없음, 스토어 설정 일부만 있음)
- 스토어 한도(429) 쉬기(`StoreException.Type.RATE_LIMITED`. 쉬는 동안 부르지 않고 시도 횟수도 쓰지 않는다), 단계 마감
- 새 알림이 오면 정기 처리 깨우기, 스토어 호출 15초 제한, 오류 로그 끝의 `req=<ID>`
- 알림 연결 시험(애플 테스트 알림, `IapProber`): 켠 지 10분 뒤, 그 뒤 하루마다(실패하면 1시간 뒤). 실패는 경보와 `/admin/iap/stats`의 `notificationProbeProblems`에 나온다
- 운영자 경로 5개, 운영자 지급 경로 3개와 `/iap/me`의 `grants`(UUID 사용자 포함)
- 권한 변경 이벤트 출구(`spec.md` 14장, 18행): 꺼내 가기 `IapEvents#events(after, limit)`(`Kit.Events`, 오류는 `BadCursorException`·`ExpiredException`·`ModuleOffException`), `IapEvents#userDeleted(user)`(`Kit.UserDeleted`, 앱의 트랜잭션에 참여), 웹훅(`iapkit.webhooks[]`, Standard Webhooks 서명, 약 27시간 재시도, 포기 기록 `iap_webhook_failed`와 경보, `IapWebhooks#resend(id)`, 운영자 경로 `GET /admin/iap/webhooks`·`POST /admin/iap/webhooks/failed/{id}/resend`), 출구 `IapEventPublisher`(`IapPublisher(name, out)` 빈으로 끼우면 정기 작업이 낸다. 따로 돌리려면 `IapPublishers#run`)
- 요청 ID(`spec.md` 2.6): `/iap/**`·`/admin/iap/**`에 필터 `IapRequestIdFilter`가 `X-Request-Id`를 받아 응답에 돌려주고, 키트의 트랜잭션이 심어 이벤트의 `requestId`로 간다. 앱의 트랜잭션에서는 `IapRequestId.tag(jdbcTemplate)`
- 웹훅 보내기는 받는 곳마다 스레드 하나가 1초마다 돈다(1분짜리 정기 대조와 따로). 서버가 여러 대여도 받는 곳 이름마다 한 대만 보낸다(DB 잠금)

## Kafka로 내기: `iapkit-kafka` 모듈

- 별도 Gradle 모듈(`java/iapkit-kafka`, 좌표 `io.github.dj258255:iapkit-kafka`, 아직 배포 전). 핵심 starter는 Kafka에 의존하지 않는다
- `IapKafkaPublisher`가 `IapEventPublisher`를 `kafka-clients`로 구현한다. spring-kafka는 쓰지 않는다

```java
@Bean IapKafkaPublisher kafkaOut() { return new IapKafkaPublisher(List.of("kafka:9092"), "iapkit.entitlements"); }
@Bean IapPublisher kafka(IapKafkaPublisher out) { return new IapPublisher("kafka", out); }
```

- 메시지(Go판 `kafka/`와 같다): 키는 사용자 번호, 값은 이벤트 JSON, 헤더 `event-id`·`event-type`·`request-id`(있으면)
- `acks=all`, 멱등 생산자, `linger.ms=0`. TLS·SASL은 셋째 인자(`Map<String, Object>`, `ProducerConfig` 키)로 준다
- 하나라도 실패하면 예외를 던지고 키트가 같은 묶음을 다시 낸다(최소 한 번). 토픽은 미리 만든다
- `iapkit.worker=true`와 이벤트 모듈(`iapkit.modules=events`)이 있어야 낸다
- 시험: `./gradlew :iapkit-kafka:test`. 브로커 시험은 `TEST_KAFKA_BROKERS`와 `TEST_DATABASE_URL`이 둘 다 있을 때만 돈다

## 옮기지 않은 것

- 거절한 알림 로그 제한(Go판의 `iapRejectLine`)
- `Rules.Messages` 외 앱별 문구 연결 예시
- 지급 이벤트(`IapGrantedEvent`)는 만들지 않기로 했다(위 `IapLedger`로 대신)
- 이벤트를 꺼내 가는 HTTP 경로(Go 단독 서버의 `GET /v1/events`): `IapEvents` 빈으로 앱이 만든다.

## 사용자 번호가 UUID인 앱

사용자 테이블의 ID 칸이 UUID이면(`users (id UUID PRIMARY KEY)`) 설정에 `iapkit.users.id-type=UUID`를 준다. Go판의 `Users{IDType: "UUID"}`와 같다.

- 마이그레이션: 파일은 그대로 한 벌이고(`BIGINT`로 적혀 있다), UUID 설정이면 실행기가 SQL을 돌리기 전에 `user_id` 칸 정의의 `BIGINT`를 `UUID`로 바꾼다(Go판 `migrate.go`와 같은 규칙). 5개 테이블의 `user_id`만 바뀌고 금액 칸 등은 그대로다. 기록(`iapkit_schema_history`)은 번호와 파일 이름뿐이라 Go판이 만든 UUID DB에 Java판을, 반대로도 붙일 수 있다
- **타입은 처음 마이그레이션할 때 정해진다.** 이미 BIGINT로 만든 DB에 설정만 UUID로 바꿔도 칸은 바뀌지 않는다(이미 적용한 번호는 다시 돌리지 않는다). 타입을 바꾸는 것은 앱의 마이그레이션이 한다. BIGINT 사용자 테이블에 UUID 설정으로 처음 마이그레이션하면 FK 타입이 맞지 않아 켤 때 실패한다
- 로그인한 사용자: `IapUserIdResolver` 빈(`Optional<?>`)이 `UUID`나 UUID 글자(`8-4-4-4-12`)를 준다. `IapUserResolver`와 둘 다 있으면 `IapUserIdResolver`를 쓴다
- 앱 코드: `ledger.lockUser(uuid)`, `ledger.units(uuid, target)`, `ledger.entitlements(uuid)`. UUID 글자(문자열)도 받는다
- 번호의 종류가 설정과 다르면 변환하지 않고 거절한다. UUID 설정에서 `lockUser(5L)`는 `IllegalArgumentException`, 리졸버가 `Long`을 주면 그 요청은 500이다(엉뚱한 사용자에게 지급하지 않게)
- 운영자 경로 `GET /admin/iap/users/{id}`의 `{id}`는 UUID 글자(36자)다. 응답의 `userId`도 UUID 글자이고, 주인 없는 거래는 `null`이다
- "주인 없음"(탈퇴한 계정의 거래)은 내부에서 `null`이다. DB에서는 예전처럼 NULL이다

## 확인 안 된 것

- 결제 공급자 일곱과 실제로 통신한 적이 없다. 어댑터는 로컬 가짜 서버로만 시험했다. 이니시스의 서명 문자열은 문서로 추정했다
- 외부 구매 보고(16.20, 16.21)는 애플·구글과 실제로 통신한 적이 없다. 로컬 가짜 서버로만 시험했다. 같은 DB를 Go 프로세스와 실제로 섞어 돌려 보지는 않았다
- 애플·구글과 실제로 통신한 적이 없다. 어댑터는 컴파일과 변환 규칙 단위 시험(`StoreAdaptersTest`)만 했다. 어댑터 안에 `확인 필요:` 주석으로 표시했다
  - 애플: `SignedDataVerifier` 생성자 인자 순서와 환경 처리, 운영 확인기가 샌드박스 JWS를 거부할 때의 오류로 가르는 방법, 운영에 거래가 없을 때 샌드박스로 넘기는 조건(404/`TRANSACTION_ID_NOT_FOUND`), 가격 단위, 알림의 환경 문자열
  - 애플 알림 이력(`getNotificationHistory`의 인자와 쪽 나누기, 운영 401일 때 샌드박스만 쓰는 판정), 429 응답을 `APIException`의 상태 코드로 가르는 것
  - 구글: 무효 구매 목록(`voidedpurchases.list`의 `type=1`과 시간 인자), 한도 오류(429, 403의 사유)를 가르는 것
  - 구글: `productsv2.getproductpurchasev2` 사용, 주문 조회(`orders.get`)의 `total`, 구독 acknowledge를 v1으로 하는 것, 환불의 `revoke=true`의 뜻, 무효 구매 알림의 `productType` 값(구독 1, 상품 2), Pub/Sub OIDC 확인이 Go판과 같은 검사인지
- `FakeIapStore`로만 흐름을 시험했다. 구독 갱신·유예·해지 예약·만료·환불·되돌림·복원 흐름은 `SubscriptionFlowTest`가 Go 시험의 사례를 옮겨 확인한다(가짜 스토어라 스토어의 실제 응답 모양은 확인하지 않는다)
- Testcontainers로 PostgreSQL을 띄우는 경로는 이 환경(Docker 꺼짐)에서 실행하지 못했다. `TEST_DATABASE_URL`이 있으면 그 DB를, 없고 Docker도 안 되면 DB 시험을 건너뛴다

## 시험

```sh
cd java
TEST_DATABASE_URL='postgres://user@127.0.0.1:5432/db?sslmode=disable' ./gradlew test
```

- 시험 클래스마다 스키마를 새로 만든다
- `ExampleFlowTest`: Go `example/app_test.go`와 같은 흐름
- `TargetTest`: 대상·상한이 있는 앱(결제 의도, 상한 넘김 환불, 다른 계정 결제, 탈퇴한 계정, 동시 제출, 확인 재시도, 환불 알림과 되돌림)
- `LedgerWalletTest`: 앱이 원장에서 잔액을 만드는 법
- `example/`의 `ExampleAppTest`: 예제 서버의 전체 흐름(`./gradlew test`가 함께 돈다)
- `SubscriptionFlowTest`: 구독 갱신·유예·해지 예약·만료·환불·복원, 알림이 먼저 오는 경우, 알림 재시도, 대조의 확인 표시
- `FeaturesTest`: 구매 내역·사업자 정보, 갱신 예정 고지, 보관 기간 삭제, 한도 쉬기, 빠진 알림·환불 메우기, 경보, 단계 마감, 운영자 경로
- `GrantsTest`, `UuidIdTest`: 운영자 지급(검증, 422·404, 다시 주기, 회수, 구독과 겹침, 이벤트 트리거, UUID 사용자). Go `grants_test.go`의 사례
- `ProbeTest`, `AppleProbeTest`, `StoreCallsTest`, `StoreTimeoutTest`, `WakeTest`: 알림 연결 시험(Go `probe_test.go`, `iap/apple_probe_test.go`의 사례), 스토어 호출 제한 시간, 새 알림에 깨우기
- `AppleOwnershipTest`: 가족 공유 등 본인 것이 아닌 거래는 지급하지 않는다(거래 조회와 구독 상태 조회 모두)
- `EdgeCasesTest`, `EdgeAdaptersTest`: 구독 예외 상황(결제 재시도, 무료 체험·할인, 가격 인상 동의)과 통계 두 값. Go `edge_test.go`의 사례
- `ExtendTest`: 구독 기간 연장(한 번만 늘리기, 응답 유실 뒤 재실행, 날수 불일치, 5번 실패 후 중단, 날수 검사). 가짜 스토어 기준이다
- `WebPayTest`, `WebBillingTest`, `WebProviderSubTest`, `WebSchemaTest`, `WebTossFlowTest`, `BillingCipherTest`, `CurrenciesTest`, `PgConfigTest`, `PgContextTest`, 공급자마다 `*PaymentProviderTest`, `*SettlerTest`: 스토어 밖 결제. 가짜 공급자와 로컬 가짜 서버를 쓴다
- `ExternalReportTest`, `GoogleExternalReportTest`, `ExternalAdaptersTest`, `ExternalConfigTest`: 외부 구매 보고. Go `external_test.go`·`google_external_test.go`·`iap/*external_test.go`의 사례. 애플·구글은 로컬 가짜 서버
- `MigrationTest`, `ChecksTest`, `StoreAdaptersTest`, `BodyLimitTest`
- `EventsTest`, `RequestIdTest`, `WebhookTest`, `PublisherTest`: 권한 변경 이벤트 꺼내 가기·커서·보존·거꾸로 커밋, `userDeleted`, 요청 ID(헤더·이벤트·지급·회수), 웹훅(서명 값, 재시도, 포기·다시 보내기, 한 대만 보내기, 본문이 멈춘 받는 쪽의 마감), 출구(재시도, 커서 적기 전에 죽기, 한 대만 내기). Go `events_test.go`·`requestid_test.go`·`webhook_test.go`·`publish_test.go`의 사례. 받는 쪽은 로컬 HTTP 서버
