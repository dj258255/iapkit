# 변경 기록

판 번호는 `v주.부.수`. Go 모듈, Flutter 패키지, React Native 패키지가 같은 번호를 쓴다.

## v0 동안의 약속

- 부 번호(v0.**x**.0)가 오르면 API가 깨질 수 있다. 깨지는 것은 그 판의 "깨지는 변경"에 적는다
- 수 번호(v0.1.**x**)는 고침만 담는다. API와 DB가 그대로다
- DB 마이그레이션이 든 판은 "DB" 줄에 번호를 적는다. 받는 쪽은 배포 때 `Migrate`가 그 번호를 적용한다는 뜻이다
- 이미 나간 마이그레이션 파일은 내용을 바꾸지 않는다(적용 기록은 번호만 본다)

## v0.16.0 (2026-12-24)

- Flutter: 다른 앱 계정에 연결된 구독을 결제 전에 알 수 있다. 서버, DB, React Native는 그대로다
  - `IapService.storeHasSubscription()`: 이 앱 계정에는 구독이 없는데 기기의 스토어 계정에는 이용 중인 구독이 있으면 참. 앱은 결제창 대신 `restorePurchases()`로 옮길지 물어볼 수 있다. 이미 끝난 구독은 보이지 않고, 스토어에 닿지 못하면 거짓이다
  - `IapService.lastMovable`: 마지막 결제가 `409 iap_other_account`(구글은 "이미 가진 상품")로 거절됐고 복원으로 옮길 수 있는 구독이면 참

## v0.15.1 (2026-12-24)

- 고침: 환경변수 `IAP_APPLE_KEY_P8`에 줄바꿈이 사라진 .p8을 넣으면, 켤 때는 멀쩡해 보이다가 애플에 물을 때마다 실패하던 것(Go판). 한 줄짜리 입력 칸에 붙여 넣은 키도 읽는다. DB와 API는 그대로다

## v0.15.0 (2026-12-24)

- DB: 023(`iap_purchases`, `iap_withdrawn_purchases`에 `refund_milli_percent`). 칸만 더하므로 기존 줄은 그대로다. 새 서버를 켜기 전에 적용한다
  - 되돌리기: 023이 적용된 DB에서는 v0.14 서버가 새로 켜지지 않는다(이미 켜진 서버는 계속 돈다). 돌아가려면 먼저 한 트랜잭션에서 `ALTER TABLE iap_purchases DROP COLUMN refund_milli_percent; ALTER TABLE iap_withdrawn_purchases DROP COLUMN refund_milli_percent; DELETE FROM iapkit_schema_history WHERE version=23;`. 저장한 비율은 사라지고, 다시 올린 뒤 '다시 확인'으로 채운다
- 고침: 애플 부분 환불(`REFUND_PRORATED`)을 전액 환불로 적던 것(#171, Go판, Java판)
  - 장부: 매출, 선수수익, 부가세, 수수료를 환불 비율만큼만 되돌린다. 구독이면 돌려주지 않은 선수수익은 매출이 된다
  - 한 번 사는 상품: 돌려주지 않은 비율의 수량(내림)은 남는다. 전에는 모두 회수했다. 1개짜리는 전과 같이 회수한다. 구독 권한은 바뀐 것이 없다
  - 정산 대사와 마감 확인도 비율을 따른다
  - 비율이 나중에 바뀌면 앞의 환불을 되돌리고 다시 적는다
- 응답에 더한 칸: `GET /iap/purchases`의 `refundMilliPercent`·`unitsKept`, 환불 고지의 `params.refundMilliPercent`, 운영자 거래 조회의 비율, 월별 집계의 `partially_refunded`. Flutter·React Native의 구매 내역에도 있다
- 고침: 운영자 '다시 확인'(`resync`)이 애플 구독이면 구독 상태만 보고 그 거래의 환불은 보지 않던 것. v0.14까지 전액으로 적힌 부분 환불은 이 경로로 고친다
- 하지 않은 것: 구글 부분 환불. 실제 애플 부분 환불 알림으로는 확인하지 못했다(가짜 스토어 시험만)

## v0.14.1 (2026-12-23)

- 고침: 결제 완료 고지(`purchase_done`)에 결제 시각 `params.purchasedAt`을 더했다(Go판, Java판). 전에는 고지를 쓴 시각뿐이라, 결제를 늦게 확인하면 앱이 결제일을 하루 이상 늦게 보일 수 있었다
  - 구글 구독의 주문 조회가 실패하면 이 칸이 없다. 앱은 없을 때 `createdAt`을 쓴다. 전에 쓴 고지에도 없다

## v0.14.0 (2026-12-23)

- Go 구현을 맨 위에서 `kit/`로 옮겼다. 새 주소는 `github.com/dj258255/iapkit/kit`, 패키지 이름은 그대로 `iapkit`
  - 예전 주소 `github.com/dj258255/iapkit`도 별칭으로 계속 된다. 고칠 코드는 없다. 다만 `iapkit.DefaultMessages = ...`처럼 변수를 통째로 바꾸는 것은 `kit/` 주소에서만 먹는다(맵의 값을 고치는 것은 둘 다 된다)
  - `migrations/`와 `iap/`은 제자리다

- PG 어댑터 둘: NHN KCP(#153, `IAP_KCP_*`), KG이니시스(#155, `IAP_INICIS_*`). 표준결제 승인과 취소. 가짜 서버 시험만 했다
  - KCP는 결제 조회 API가 없다. 취소의 남은 금액은 키트가 새 칸 `CancelRequest.Payment`로 넘긴다
  - 이니시스의 서명 문자열과 INIAPI v2 직렬화는 문서로 추정했다. 시험 MID로 확인한 뒤 쓴다. 모바일 결제와 가상계좌 환불은 없다
  - 새 선택 인터페이스 `iap.ApprovalKeyed`: 결제 키가 승인 응답에만 있는 공급자면 앱이 보낸 `providerKey`를 저장하기 전에 `400`으로 거절한다
- Java판이 Go판을 따라간 것
  - 운영자 지급 경로 셋과 `/iap/me`의 `grants`(#151)
  - 구독 기간 연장 `POST /admin/iap/extend`(#152)
  - 권한 변경 이벤트 꺼내 가기, 웹훅, `IapEventPublisher` 출구, 요청 ID(#154). 설정 `iapkit.events.keep`, `iapkit.webhooks[]`
- 고침: 웹훅·출구의 다음 시도 시각을 서버 시계로 비교해, DB와 시계가 어긋나면 늦게 보냈다. DB 시계로 비교한다(#154)
- Java판에 더한 것(#157): 새 모듈 `iapkit-kafka`(`IapKafkaPublisher`), 새 알림이 오면 바로 처리, 스토어 호출 15초 제한, 애플 테스트 알림으로 연결 시험
- Java판 회계 장부와 정산 대사: 분개, 수익 인식, 월 마감·검토, 조회·CSV, 조정 분개, 구글·애플 정산 보고서 대사. `iapkit.modules=ledger`, 빈 `IapAccounting`·`IapAdminName`
  - 같은 거래 600건으로 Go판과 분개 줄이 모두 같음을 확인했다. PG 정산 대사는 `IapSettler` 빈으로 한다
  - Java 운영자 경로도 다른 사이트에서 온 바꾸는 요청을 거절한다
- Java판 스토어 밖 결제: 일반 결제, 빌링키 정기 결제, 공급자가 갱신하는 구독, 운영자 조회·취소. `iapkit.modules=web`과 `PaymentProvider` 빈
  - 상태, 멱등 키, 잠금 이름, 빌링키 암호문 형식이 Go판과 같다. 실제 토스로는 확인하지 않았다
  - 어댑터 일곱: 토스, PortOne, Stripe, PayPal, 나이스페이, 이니시스, KCP. 환경 변수는 Go판과 같고 `iapkit.{공급자}.*`로도 준다. 가짜 서버 시험만 했다
  - PG 정산 대사: 토스, Stripe, PayPal은 공급자를 켜면 된다
  - `IAP_TOSS_SECRET_KEY`를 OS 환경 변수가 아닌 Spring 설정으로 주면 키가 빈 채 켜지던 것을 고쳤다
  - 외부 구매 보고(16.20, 16.21): Go판과 같은 테이블·경로·환경 변수(`IAP_APPLE_EXTERNAL_REPORTS`, `IAP_GOOGLE_EXTERNAL_REPORTS`). 세금은 `IapExternalTax` 빈. 가짜 서버 시험만 했다
  - 취소를 합계로만 주는 공급자(이니시스)의 거듭한 부분 취소를 건별로 적는다. `PayCancel`에 `cumulative` 칸
- Java판 운영자 조회 넷: `GET /admin/iap/purchases`, `daily`, `subscriptions`, `notifications`
- 보안: 스토어 밖 결제(Go판)
  - PortOne: 테스트 채널로 한 결제를 실연동 주문의 결제로 받을 수 있었다. 조회 응답의 `channel.type`을 보고 주문의 환경과 다르면 지급하지 않는다. 새 칸 `iap.Payment.Env`. PortOne을 쓰면 올린다
  - 웹훅 원문을 `iap_notifications.payload`에 적지 않는다. 입금 `secret`과 구매자 연락처가 남을 수 있었다
  - 남의 결제 키를 자기 주문에 붙이면 진짜 주문을 확인할 수 없던 것을 고쳤다
  - 정산 보고서는 한 줄 500칸까지 받는다
- 보안: 운영자 경로와 회계 장부(Go판)
  - 다른 사이트의 페이지가 보낸 바꾸는 요청(`Sec-Fetch-Site: cross-site`)을 `Kit.Admin`에 묻지 않고 거절한다
  - 장부 오류 문구에서 분개 키를 뺐다. 스토어 거래 번호가 로그와 경보에 남을 수 있었다
  - 월 마감 검토의 `separationChecked`는 마감한 사람과 검토한 사람의 이름을 모두 알 때만 `true`다. 전에는 이름 없이 마감한 달도 `true`였다
- 고침: 웹 정기 결제의 결제 완료 고지(T3)에 만료 시각 `expiresAt`이 `0001-01-01`로 적혔다(Go판). 구독의 만료 시각을 적는다
- 보안·고침: PG 어댑터(Go판). 이니시스나 PortOne을 쓰면 올린다
  - 이니시스: 이미 지급한 결제의 `authToken`을 다시 보내 그 결제를 망취소하게 할 수 있었다. 승인·망취소 주소는 정해진 경로만 받고, 다른 주문의 승인은 망취소하지 않는다
  - 이니시스·PortOne: 답을 놓친 부분 취소를 다시 누르면 같은 금액이 두 번 취소될 수 있었다. 키트가 모르는 취소가 있으면 보내지 않고 지금 상태를 반영한다
  - PayPal: 환불된 capture는 환불 목록이 비어도 취소로 본다. 웹훅 검증에 받은 본문을 그대로 보낸다. 정산에서 출금·환전·보류를 환불로 세지 않는다
  - 나이스: 전에 부분 취소한 결제의 새 취소가 거절돼도 성공으로 답하던 것을 고쳤다
  - KCP: 금액이 다른 승인을 되돌리지 못하면 거절로 닫지 않고 결과 모름으로 둔다(기한 뒤 경보)
  - Stripe: 환불이 10건을 넘어도 모두 센다. 정산 줄의 금액은 결제 통화로 준다
  - 토스: 정산 응답을 1MiB에서 자르던 것과 외화 금액의 소수점을 버리던 것을 고쳤다
  - 이니시스: 같은 결제의 세 번째 부분 취소가 실제로는 나가지 않았는데 성공으로 답하던 것을 고쳤다. 취소를 합계로만 주는 공급자는 늘어난 만큼을 새 취소로 적는다. 새 칸 `iap.PayCancel.Cumulative`
  - PortOne: 풀 수 없는 웹훅 시크릿만 있으면 서명 검사를 끄지 않고 거절한다
- 고침: 외부 구매 보고(Go판, 16.20·16.21)
  - 외부 구매 토큰 알림을 적은 뒤 토큰을 적지 못하고 끊기면, 다시 온 알림과 이력 메우기가 토큰을 건너뛰었다. 이제 둘 다 토큰을 적는다
  - 가격이나 세금을 몰라 계속 실패하는 줄이 50개를 넘으면 뒤의 줄이 보고되지 않았다. 실패한 줄을 넘겨 본다
- DB: 없음. 깨지는 변경: 없음

## v0.13.0 (2026-12-19)

스토어 밖 결제(PG 웹 결제, 빌링키 정기 결제, 공급자 구독)와 애플·구글 외부 결제 보고, 권한 변경 이벤트·웹훅·Kafka 출구, 선택 모듈. 책장한켠은 이 판을 심사가 끝난 뒤 dev에서 받는다.

- DB: 015~022. `events` 모듈(015, 016, 018), `web` 모듈(019~022), 핵심(017). 017은 UNLOGGED 테이블이다
- 깨지는 변경(아래 항목에서 모음)
  - 새로 까는 DB는 핵심 테이블만 만든다. 장부·정산 대사를 쓰면 `ModuleLedger`, 이벤트·웹훅·Kafka를 쓰면 `ModuleEvents`, 스토어 밖 결제를 쓰면 `ModuleWebPayments`를 켠다(#132). 이미 깔린 DB는 할 일이 없다
  - `GET /iap/web/billing`의 `subscriptions`에 공급자 구독도 나온다(`renewedBy`로 나눈다, #112)
  - 제출 속도 제한을 DB에서 센다. 셀 때 DB 오류면 요청이 실패한다(#100)
  - 마이그레이션 수(22), 키트 테이블 수(37), `user_id` 칸 수(10)를 고정한 시험이 있으면 고친다
- 실제 PG·스토어 계정으로는 시험하지 않았다(가짜 서버 시험만). 샌드박스 키로 한 번 돌려 본 뒤 쓴다

- 단독 서버: 서비스 키(#94). 키 테이블 `iapsrv_keys`(SHA-256 해시, 이름, 만료, 마지막 사용)에 여러 키를 두고 함께 받는다. `iapkit-server keys add|list|expire|delete`. 새 키는 바로 받고, 만료·삭제는 서버마다 10초 안에 보인다. 요청 로그에 키 이름. 키를 찾다가 DB 오류면 `503 iap_busy`
  - `IAPKIT_SHARED_SECRET`은 이름 `env`인 키로 계속 받는다. 키 테이블에 키가 있으면 비워도 켜진다
  - 깨지는 변경: 없음. 단독 서버가 켤 때 `iapsrv_keys`를 만든다(키트 마이그레이션이 아니다)
- 권한 변경 이벤트(#95). DB: 015(`iap_events`, `iap_event_marks`, 트리거 셋, 함수 다섯). 테이블을 더하고 기존 테이블에 트리거와 인덱스 둘을 단다
  - 넣기는 DB 트리거가 한다: 구독·한 번 사는 상품 거래·운영자 지급이 바뀌는 쓰기와 같은 트랜잭션에서. 그래서 Go판과 Java판이 함께 쓴다
  - Go: `Kit.Events(ctx, after, limit)`, `Kit.UserDeleted(ctx, tx, user)`, `Kit.EventKeep`(기본 30일), `ErrEventsExpired`, `ErrBadCursor`. 정기 대조가 시각이 지난 만료를 쓰고(`iap_events_expire`), 하루에 한 번 정리한다
  - Java: 정기 작업이 같은 만료·정리 함수를 부른다. 꺼내 가기 API는 없다
  - 단독 서버: `GET /v1/events`
  - 깨지는 변경: 없음. 다만 마이그레이션 수(15), 키트 테이블 수(22), `user_id` 칸 수를 고정해 둔 시험이 있으면 고친다(`iap_events.user_id`는 일부러 `TEXT`이고 외래 키가 없다)
- MSA compose 시험(#103): `examples/msa`(따로 된 Go 모듈), CI `msa` 작업
  - 사용자 서비스(앱 요청 프록시, 헤더 덮어쓰기, 계정 삭제 재시도) + 주문 서비스 셋(꺼내 가기, 웹훅, Kafka) + 단독 서버 + 중계기
  - 구매 → 세 출구의 캐시 무효화 → 주문 서비스를 죽인 채 권한 변경 → 다시 켜면 이어 받음 → 계정 삭제(410, delete 이벤트)
  - 고침: 운영자 회수(`POST /admin/iap/grants/{id}/revoke`)가 트랜잭션 밖 한 문장이라 `grant_revoke` 이벤트에 요청 ID가 빠졌다. `iapBegin` 트랜잭션으로 옮겼다
- 규격: 16장 스토어 밖 결제 초안(#104). 결제 시도 `iap_payments`, 상태 10가지와 전이, 한 번 결제·빌링키 정기 결제·부분 취소·분쟁·대조·웹훅 수신·증적 저장. 구현 전이라 코드와 테이블은 아직 없다
- 선택 모듈(#132): 핵심 테이블(14개)은 늘 만들고 회계 장부(`ledger`, 009~011), 이벤트(`events`, 015·016·018), 스토어 밖 결제(`web`, 019)는 켤 때만 만든다. 모듈 목록은 `migrations/modules.txt`(Go·Java가 함께 읽는다). 규칙은 `spec.md` 6.1
  - Go: `WithModules(...)`, `ModuleLedger`·`ModuleEvents`·`ModuleWebPayments`, `AllModules`, `ErrModuleOff`. Java: `iapkit.modules`. 단독 서버: `IAPKIT_MODULES`(비면 `events`)
  - 이미 깔린 모듈은 설정과 상관없이 따라간다. 그래서 v0.12.0 이전에 `Migrate`한 DB는 아무것도 바뀌지 않는다
  - 모듈이 없으면: 정기 처리·보관 정리가 그 단계를 건너뛰고, 운영자 경로는 `404 iap_module_off`, `Kit.Events`·`RunPublisher`는 `ErrModuleOff`, `UserDeleted`는 할 일 없이 끝난다
  - 앱이 할 일(새로 까는 DB만): 장부·정산 대사(`WithAccounting`)를 쓰면 `ModuleLedger`, 이벤트·웹훅·Kafka를 쓰면 `ModuleEvents`를 켠다. 기존 DB는 할 일이 없다
  - 키트 테이블을 쓰지 않거나 모양을 바꾸고 싶을 때의 길을 `spec.md` 6.2에 적었다
- 스토어 밖 결제 테이블(#105). DB: 019(`iap_web_prices`, `iap_payments`, `iap_payment_cancels`, `iap_payment_disputes`, `iap_billing_keys`, `iap_web_subscriptions`, `iap_consents`). 테이블만 더하고 기존 테이블은 고치지 않는다. 아직 쓰는 코드는 없다
  - 제약: 주문 번호 모양, 한 사용자·상품·대상에 진행 중(`pending`·`unknown`) 결제 하나, 공급자 결제 키 하나에 결제 하나, 끝난 결제는 원장 줄 번호 필수, 취소 합계 ≤ 결제 금액, 가격표는 있는 상품만
  - 계정 삭제: 결제 시도·증적은 주인 없이 남고 빌링키는 지워진다
  - 깨지는 변경: 없음. 다만 마이그레이션 수(19), 키트 테이블 수(32), `user_id` 칸 수(9)를 고정해 둔 시험이 있으면 고친다
- 스토어 밖 결제의 공급자 층(#106 앞부분, `iap` 패키지). 테이블과 지급 판단 없이 PG 호출만 한다. 키트가 아직 부르지 않는다
  - `PaymentProvider`(승인·조회·취소·웹훅 해석), `Payment`, `PayState`, `ErrPaymentUnknown`(결과를 모름), `PaymentError`(다시 해도 같은 거절), `ErrBadSignature`
  - 토스페이먼츠 `NewToss`: Basic 인증, `Idempotency-Key`, 상태 8가지 대응, 409 `IDEMPOTENT_REQUEST_PROCESSING`·5xx·연결 끊김은 결과를 모름으로, 웹훅 서명(HMAC-SHA256, 키 둘, 시각 5분) 선택
  - 금액은 최소 단위 정수. `MajorString`·`MinorFrom`이 공급자 10진 글자와 바꾼다(실수를 거치지 않고, 자릿수가 넘치면 반올림 대신 오류)
  - 시험용 `FakePG`
  - 키트 테이블 없이 이 층만 써도 된다(`spec.md` 6.2)
- 스토어 밖 한 번 결제(#106, Go판). 공급자 층(`iap.PaymentProvider`) 위에 키트 흐름을 더했다. **DB 변경 없음**(019를 쓴다. `ModuleWebPayments`가 필요하다)
  - `Kit.Payments`, `PaymentsFromEnv`(`IAP_TOSS_SECRET_KEY`, `IAP_TOSS_WEBHOOK_KEYS`)
  - `POST /iap/web/checkout`, `POST /iap/web/confirm`, `POST /iap/notifications/{pg}`. `GET /iap/me`에 `web`(웹 가격). web 모듈이 없으면 웹 경로는 404
  - 확인·웹훅·대조가 같은 전이 함수를 쓴다. 결과 모름은 대조가 같은 멱등 키로 승인을 다시 부른다. 상한 넘김·결제 중 탈퇴는 주지 않고 자동 취소
  - `Kit.Enabled()`는 PG만 켜도 true다
  - 깨지는 변경: 없음
- 여러 PG를 받는 흐름. **DB 변경 없음**
  - `iap.Preparer`(checkout 때 세션·주문·결제창 서명을 만드는 공급자), `iap.OrderLookup`(주문 번호 조회), `iap.CheckoutRequest`, `iap.Checkout`, `ConfirmRequest.Params`, `Payment.NeedsConfirm`, 수단 상수(`MethodCard` 등), `ErrUnsupportedMethod`
  - checkout: `method`(카드 바로 열기 등), 응답 `checkout {providerKey?, url?, params?}`. 실패하면 줄을 닫고 결과 모름이면 `502 iap_provider_unavailable`
  - confirm: `providerKey`·`amount`가 선택이 되고 `params`를 받는다(저장하지 않음)
  - 버린 세션은 원래 기한 뒤 대조가 한 번 더 묻는다(옛 창에서 결제가 끝났으면 준다). 결제자가 승인만 해 둔 결제는 웹훅·대조가 승인을 부른다. 키 없는 결과 모름은 주문 번호로 묻는다
  - 토스: `Prepare`(수단 → SDK `method`), `GetByOrder`. 빈 결제 키 승인은 거절
  - 깨지는 변경: 없음(`PaymentProvider` 인터페이스는 그대로다. 새 기능은 따로 된 인터페이스다)
- PG 어댑터 셋: PortOne V2(`iap.NewPortOne`), Stripe Checkout(`iap.NewStripe`), PayPal Orders v2(`iap.NewPayPal`). `PaymentsFromEnv`가 `IAP_PORTONE_*`, `IAP_STRIPE_*`, `IAP_PAYPAL_*`로 켠다. 차이는 spec.md 16.19
  - 웹훅이 우리 결제 키가 아닌 번호를 가리키면 공급자에 물어 주문을 찾는다. 공급자 세션이 우리 기한보다 길면 줄의 기한도 늘린다
  - 실제 계정 시험은 하지 않았다(가짜 서버 시험만). 샌드박스 키로 한 번 돌려 본 뒤 쓴다
- 나이스페이먼츠 Start API 어댑터(`iap.NewNicePay`, 경로 `nicepay`, `IAP_NICEPAY_*`). 결제창 인증 서명을 확인한 뒤 서버가 승인한다. 결과를 모르면 tid나 주문 번호로 조회한다
  - `iap.WebhookAcker`: 웹훅 답 본문을 정하는 공급자(나이스 `OK`). 키트 웹훅이 받은 뒤 이 본문으로 답한다
- 운영자 취소·부분 취소(spec.md 16.7). `GET /admin/iap/web/payments`, `GET /admin/iap/web/payments/{id}`, `POST /admin/iap/web/payments/{id}/cancel`. **DB 변경 없음**
  - 멱등 키를 지금까지 취소한 금액에서 만들어 같은 단추를 두 번 눌러도 한 번만 나간다. 취소 기록에 운영자와 사유를 적는다
- PG 정산 대사(#108, spec.md 16.9). `iap.Settler`(토스·Stripe·PayPal)로 한 달 정산 내역을 받아 주문마다 원장과 맞추고, 맞은 결제에 수수료·정산액을 적는다. `POST /admin/iap/recon/pg/{route}/sync`, `GET /admin/iap/recon/pg/{route}`. **DB 변경 없음**
  - PortOne V2·나이스는 건별 정산 API가 없어 지원하지 않는다. 실제 계정으로는 시험하지 않았다(가짜 서버 시험만)
- 앱 SDK 웹 결제(#109). Flutter `IapWebPay`, React Native `iap.webPay`: `checkout`(주문 열기, 결제창 주소·SDK 값), `handleReturn`(돌아온 주소를 읽어 확인, 권한 바로 반영), `resume`(결제 키를 받았는데 확인을 못 끝낸 주문을 다시 냄). 키트는 브라우저를 열지 않는다
  - 새 문구 키: `waiting_deposit`, `already_entitled`(앱 안 결제와 웹 결제로 두 번 사지 않게), `amount_mismatch`
- 요청 ID(#102). **DB 변경: `018_event_request_id`**(`iap_events.request_id`, 트리거 함수 `iap_event` 교체)
  - `X-Request-Id`를 받고(없으면 `traceparent`의 trace-id, 그것도 없으면 새로) 응답 헤더로 돌려준다. 키트 경로와 단독 서버 전체
  - 키트가 여는 트랜잭션에 심어 이벤트 `requestId`로 싣는다. 웹훅 본문, Kafka 헤더 `request-id`에도 간다
  - 새 공개 함수: `RequestIDMiddleware`, `WithRequestID`, `RequestID`, `TagTx`, 상수 `RequestIDHeader`
  - Java판은 받지 않는다(이벤트의 `request_id`는 `NULL`)
- 제출 속도 제한을 DB에서 센다(#100). **DB 변경: `017_rate`**(`iap_rate`, UNLOGGED)
  - 서버가 여러 대여도 한 사용자의 1분 30회가 하나다. Go·Java가 같은 SQL과 같은 키를 쓴다
  - 셀 때 DB 오류면 요청이 실패한다(전에는 메모리라 실패가 없었다)
  - 보존 정리가 하루 넘게 안 쓴 줄을 지운다
- 단독 서버 UUID 사용자 번호(#99). `IAPKIT_USER_ID_TYPE=UUID`
  - 키트 테이블(`WithUsers`), `users`, `iapsrv_spends`, `iapsrv_deleted_users`가 UUID 칸으로 생긴다. 헤더·경로의 번호는 대시가 있는 36자, 소문자로 맞춘다
  - 다른 종류로 만든 DB로 켜면 켜지지 않는다(옮기는 길 없음)
- Kafka 출구(#97). DB 변경 없음(커서는 016의 `iap_webhook_state`)
  - 핵심: `EventPublisher` 인터페이스, `Kit.Publishers`, `Kit.RunPublisher`(스토어 설정 없는 Kit으로도 돈다). 묶음 100건, 실패하면 포기하지 않고 1초~5분 간격으로 다시
  - 별도 모듈 `github.com/dj258255/iapkit/kafka`(franz-go): `kafka.New(brokers, topic)`. 키는 사용자 번호, 값은 이벤트 JSON, 헤더 `event-id`
  - 중계기 `kafka/cmd/iapkit-kafka-relay`와 `kafka/Dockerfile`: 단독 서버·Java판 옆에 띄운다
  - Java 모듈(`iapkit-kafka`)은 아직 없다
- 웹훅(#96). DB: 016(`iap_webhook_state`, `iap_webhook_failed`). 테이블 둘을 더한다
  - Go: `Kit.Webhooks []Webhook{Name, URL, Secrets}`, `Webhook.Check`, `WebhookSign`, `Kit.ResendWebhook`. `StartWorker`가 받는 곳마다 보낸다. 운영자 경로 `GET /admin/iap/webhooks`, `POST /admin/iap/webhooks/failed/{id}/resend`
  - Standard Webhooks 서명, 약 27시간 다시 보내기, 포기하면 본문째 보관하고 경보. 받는 곳마다 한 서버만 보낸다
  - 단독 서버: `IAPKIT_WEBHOOK_URL`, `IAPKIT_WEBHOOK_SECRET`
  - Java: 테이블만 생긴다. 마이그레이션 수(16), 키트 테이블 수(24)를 고정해 둔 시험이 있으면 고친다
- 단독 서버 계정 삭제(#98): `DELETE /v1/users/{id}`(언제나 204), 삭제 표시 `iapsrv_deleted_users`, 지운 번호는 `410 iap_user_deleted`. 쓴 기록과 삭제 표시는 5년 뒤 지운다
  - 단독 서버 DB 변경: `iapsrv_spends.user_id`를 `NULL` 허용, 외래 키를 `ON DELETE SET NULL`로. 켤 때 한 번 고친다(키트 마이그레이션 번호는 쓰지 않는다)
- 규격: 14장 권한 변경 이벤트(구현에 맞춤), 15장 계정 삭제(구현에 맞춤)
- 정기 결제(빌링키, #107). 토스페이먼츠 자동결제로 웹 구독을 판다. DB: 없음(019의 테이블을 쓰기 시작한다)
  - `iap.Biller`(카드 등록 창 값, 빌링키 발급·청구·삭제), 토스 구현, `iap.FakeBiller`, `PaymentError.Permanent`(카드 정지·분실 같은 다시 걸면 안 되는 거절). 토스 기본 호출 시간 제한 65초(자동결제 승인이 60초까지 걸린다)
  - 경로: `POST /iap/web/billing/start`·`confirm`·`cancel`·`resume`, `GET /iap/web/billing`, `DELETE /iap/web/billing/cards/{id}`, `POST /iap/web/consents`
  - 갱신은 정기 처리(스토어 밖 결제 단계)가 건다: 만료 하루 전, 거절이면 유예 3일 동안 하루 간격으로 두 번 더, 결과 모름이면 대조가 닫는다. 구독 상태·고지·이벤트는 스토어 구독과 같은 `iap_subscriptions` 한 줄과 같은 함수를 쓴다
  - 빌링키는 AES-256-GCM으로 잠근다. `Kit.BillingKeys`·`Kit.BillingKeyID`, `BillingKeysFromEnv`(`IAP_BILLING_KEYS`). 키가 없으면 정기 결제 경로가 `404 iap_billing_off`
  - 결제 줄 `iapPayRow`에 구독 번호가 생겼고, 전이 함수가 구독 회차면 구독을 늘리고(지급) 지금 회차의 전액 취소면 구독을 회수한다
  - 앱 SDK: Flutter `IapWebBilling`, React Native `iap.webBilling`. 카드 등록 창 값 받기, 돌아온 주소로 등록·첫 결제, 등록한 카드로 구독, 카드·웹 구독 목록, 해지·해지 취소, 카드 삭제, 동의 기록
  - 깨지는 변경: 없음
- 법 키트 `LEGAL.md` 6장: 스토어 밖 결제(#110). 스토어가 하던 일 중 앱이 넘겨받는 것(결제 직전 표시, 약관 동의, 해지, 청약 철회·환불, 결제 수단 보관), 정기 결제 점검표(2025-02-14 시행 개정 전자상거래법의 증액·유료 전환 30일 전 고지), 개인정보(PG 수탁, 빌링키), 스토어 규칙

- 공급자가 갱신하는 웹 구독(#112, Stripe Billing, `spec.md` 16.6.1). **DB 변경 없음**
  - `iap.SubscriptionProvider`(`GetSubscription`, `SetAutoRenew`), `iap.ProviderSubscription`, `iap.ProviderInvoice`, `CheckoutRequest.Period`, `Payment.SubscriptionID`·`InvoiceID`, `PaymentHint.SubscriptionID`. 시험용 `iap.FakeSubPG`
  - Stripe: 구독 상품의 Checkout Session(`mode=subscription`), 구독 조회와 기간 끝 해지, 인보이스·구독 웹훅. 2025-03-31(basil) 앞뒤 모양을 둘 다 읽는다
  - 키트: `POST /iap/web/checkout`이 구독 상품을 받는다(`planId`). 첫 결제에 구독 줄과 첫 인보이스 원장 줄, 알림·정기 처리가 구독을 다시 읽어 갱신·재시도 유예·끝을 반영, `/iap/web/billing/cancel`·`resume`이 공급자에 해지를 건다, 계정을 지우면 정기 처리가 공급자 구독을 해지한다
  - 고침: 구독 상품을 공급자 구독 없이 한 번 사는 상품으로 지급하지 않는다. 구독 상품의 결제창은 대상(`target`) 필수 규칙을 타지 않는다
  - SDK: `checkout(planId:)`, `IapWebSubscription.renewedBy`
  - 깨지는 변경: `GET /iap/web/billing`의 `subscriptions`에 공급자 구독도 나온다(`renewedBy`로 나눈다)

- 애플 외부 구매 보고(#113, External Purchase Server API, `spec.md` 16.20). DB: 020(web 모듈. `iap_external_tokens`, `iap_external_lines`, `iap_external_reports`, `iap_payments.external_purchase_id`)
  - `iap`: `DecodeExternalPurchaseToken`, `ExternalPurchaseToken`, `AppleExternal`(보고 `Send`, 조회 `Get`, App Store Server API와 같은 JWT), `AppleExternalFromEnv`(`IAP_APPLE_EXTERNAL_REPORTS=on`), `ExternalReport`, `ExternalLineItem`, `Notice.ExternalToken`(애플 `EXTERNAL_PURCHASE_TOKEN` 알림)
  - 키트: `Kit.AppleExternal`, `Kit.ExternalTax`(세금 · 보고 통화는 앱이 준다), `POST /iap/web/apple/tokens`, checkout의 `externalPurchaseId`. 정기 처리가 원장 줄·취소 기록에서 BUY·REFUND 줄을 만들고(구독은 시작·갱신), 토큰마다 묶어 보낸다. 거래 없이 지난 토큰은 `NO_LINE_ITEM`, 알림으로만 안 토큰은 `UNRECOGNIZED_TOKEN`. 결과를 모르면 조회한 뒤 같은 요청 ID로 다시, 거절은 경보하고 운영자가 `POST /admin/iap/web/apple/reports/{id}/requeue`로 다시 보낸다
  - SDK: Flutter `IapWebPay.sendAppleExternalToken`, `checkout(externalPurchaseId:)`. RN도 같다
  - 하지 않는 것: 정정 보고, `DUPLICATE_TOKEN`, 빌링키 카드 등록 경로의 토큰 연결
  - 깨지는 변경: 없음. 다만 마이그레이션 수(20), 키트 테이블 수(35), `user_id` 칸 수(10)를 고정해 둔 시험이 있으면 고친다

- 구글 대체 결제·외부 혜택 거래 보고(#114, Play Developer API `externaltransactions`, `spec.md` 16.21). DB: 021(web 모듈. `iap_google_external_txns`, `iap_google_external_refunds`, `iap_payments.google_external_token`)
  - `iap`: `GoogleExternal`(`Create`, `Refund`, `Get`), `GoogleExternalFromEnv`(`IAP_GOOGLE_EXTERNAL_REPORTS=on`), `GoogleExternalTransaction`, `GoogleExternalRefund`, `ValidGoogleExternalID`
  - 키트: `Kit.GoogleExternal`, checkout의 `googleExternalToken`. 정기 처리가 원장 줄마다 거래(한 번 구매, 구독 첫 거래·갱신), 취소 기록마다 환불(부분, 마지막은 전액)을 만들어 보낸다. 결과를 모르면 조회부터, 거절은 경보, 운영자 다시 보내기
  - `ExternalTaxInput.Store`("apple", "google"), `ExternalTax.AdministrativeArea`(구글 인도)
  - SDK: Flutter·RN `checkout(googleExternalToken)`
  - 깨지는 변경: 없음. 마이그레이션 수(21), 키트 테이블 수(37)를 고정한 시험이 있으면 고친다

- 앱 SDK: 지역별 결제 경로 훅(#115, `spec.md` 16.22). Flutter `IapPayments`(`chooser`, `choose`), `IapPaymentChoice`, `IapPaymentContext`, `IapWebOffer`, `EntitlementStore.webOffers`. RN `iap.payments`, `StoreAdapter.countryCode`(선택), `IapService.storefront`. 판단은 앱이 하고, 고를 수 없는 답은 앱 안 결제로 돌린다

- 문서: 영어판 `docs/spec.en.md`, `docs/server.en.md`, `docs/msa.en.md`(#116). 한국어판이 기준이고 영어판은 늦을 수 있다

- 고침: 애플 외부 구매 보고가 탈퇴 보관 정리 뒤에 온 취소·갱신을 놓치던 것(#146). 마이그레이션 022(web 모듈)가 `iap_external_lines.purchase_id`의 외래 키를 없애고 `route`, `original_id`를 더한다. 구독 시작 줄은 원장 줄을 JOIN하지 않고 이 칸으로 찾는다

## v0.12.0 (2026-12-18)

운영자 지급(grants). 운영자가 스토어 결제 없이 권한을 준다(운영진 · 시험 계정 · 보상). 책장한켠에서 "관리자 화면에서 특정 사용자에게 유료 기능을 주자"는 요청에서 나왔다.

- DB: 014(`iap_grants`). 테이블을 더하기만 한다. 구독 테이블에 가짜 구독을 넣지 않고 따로 둔다: 정기 대조와 알림 처리는 구독 줄을 스토어 답으로 맞추고, 돈이 오가지 않은 것이 거래 · 장부 · 매출 지표에 들어가면 안 된다. 계정을 지우면 함께 지운다(거래 기록이 아니다)
- 서버(Go): `POST /admin/iap/users/{id}/grants`(기한 또는 기한 없음, 사유), `POST /admin/iap/grants/{id}/revoke`, `GET /admin/iap/grants`. 같은 사람 · 같은 권한에 다시 주면 유저 줄을 잠그고 앞의 것을 닫는다(유효한 지급은 늘 하나). `GET /admin/iap/users/{id}`에 `grants`
- 서버(Go · Java): 권한 계산(`iapEntitlements`, `Kit.Entitlements`, Java `IapLedger.entitlements`)이 유효한 지급을 함께 센다. `/iap/me`(Go)에 `grants`(권한 이름, 기한, 준 때. 사유와 준 사람은 싣지 않는다)
- 클라이언트(Flutter · RN): `IapGrant`, `EntitlementStore.grants`, `grantFor(권한)`. 오프라인 사본은 유효한 지급이 있으면 끝난 구독이어도 믿고, 기한이 지난 지급만 있으면 끈다(`iapCachedEntitlementsValid`의 `grants` 인자, 기본값은 빈 목록이라 예전과 같다)
- 깨지는 변경: 없음. 다만 마이그레이션 수(14)와 `user_id` 칸 수(6)를 고정해 둔 시험이 있으면 고친다. Java판에는 지급 경로가 없다(spec 5장 17번)

## v0.11.0 (2026-12-18)

수익 인식이 서비스 기간을 추정하던 것을, 스토어가 거래에 적어 준 기간이 있으면 그 값으로 바꾼다. 추정은 구글 주문 조회가 실패한 갱신, 결제 재시도로 갱신일이 밀린 구독, 키트 전의 구매에서 어긋날 수 있었다.

- DB: 013(`iap_purchases.service_period_start`, `service_period_end`, 보관 테이블 `iap_withdrawn_purchases`에도 같은 칸). 칸을 더하기만 한다. 두 칸은 함께 채우거나 함께 NULL이다
- 스토어 어댑터(Go·Java): `Purchase.ServicePeriodStart`, `ServicePeriodEnd`(`servicePeriodStart`, `servicePeriodEnd`). 애플은 구독 거래의 구매~만료, 구글은 주문(`orders.get`)의 서비스 기간. 구독만, 둘 다 있고 끝이 늦을 때만 채운다. 현재 구독 만료와 지급 판단은 그대로다
- 서버(Go·Java): 거래를 저장할 때 기간을 함께 적고, 기간이 없던 거래를 다시 확인하면 한 번 채운다(채운 값은 바꾸지 않는다)
- 서버(Go): `iapServicePeriod`가 저장된 기간을 맨 먼저 쓴다(분개 메모의 출처 `reported`). 없으면 예전처럼 다음 거래, 스토어 만료, 연장, 요금제 주기 순으로 추정한다. Java판에는 수익 인식이 없다
- 이미 적은 분개는 바뀌지 않는다(분개는 고치지 않는다). 배포 뒤에 새로 적는 인식 분개와, 칸이 채워진 거래부터 적용된다
- 깨지는 변경: 없음. 다만 Java판 시험처럼 적용된 마이그레이션 수를 고정해 둔 곳이 있으면 13으로 고친다

## v0.10.0 (2026-12-18)

실기기 QA(2026-12-17)에서 월간을 쓰다 연간을 사면 앱이 계속 월간으로 보이던 일. 애플은 같은 그룹의 요금제 변경을 다음 갱신 때 적용한다. 그 예약을 앱에 알린다.

- DB: 012(`iap_subscriptions.next_product_id`, 보관 테이블 `iap_withdrawn_subscriptions`에도 같은 칸). 칸을 더하기만 한다
- 스토어 어댑터(Go·Java): `Purchase.NextProductID`(`nextProductId`). 애플 갱신 정보의 `autoRenewProductId`가 지금 상품과 다르고 자동 갱신이 켜져 있을 때만
- 서버(Go·Java): `/iap/me`의 `subscription`에 `nextProductId`. 자동 갱신이 켜져 있을 때만 싣는다
- 클라이언트(Flutter·RN): `IapSubscription.nextProductId`. 상태 문구는 그대로이고 안내는 앱이 쓴다
- 깨지는 변경: 없음. 다만 Java판 시험처럼 적용된 마이그레이션 수를 고정해 둔 곳이 있으면 12로 고친다

## v0.9.1 (2026-12-18)

실기기 QA(2026-12-17)에서 찾은 결제 뒤 안내 세 가지. API와 DB는 그대로이고, 응답 칸과 문구 키를 더하기만 했다.

- 서버(Go·Java): `/iap/me`의 `subscription`에 `billingRetry: true`. 결제가 실패해 스토어가 다시 시도하는 중(애플 billing retry, 구글 계정 보류)이고 권한이 없을 때만 싣는다. 전에는 앱이 이 구독을 끝난 구독으로 보여 해지 길이 없었다
- 클라이언트(Flutter·RN): `IapSubscription.billingRetry`. 이때 `statusLabel`은 `status_check_payment`(결제 확인 필요)
- 클라이언트(Flutter·RN): 같은 스토어 계정이 이미 구독 중이면 애플은 새로 고른 요금제 대신 지금 쓰는 구독의 거래를 돌려준다. 그 거래를 "다른 상품의 결제"로 보고 결과를 버려 버튼이 잠긴 채 남던 것을 고쳤다. 구독끼리는 같은 결제로 본다(한 그룹 안에서 바뀔 뿐 두 번 결제되지 않는다)
- 클라이언트(Flutter·RN): 구글이 새 결제를 "이미 가진 상품"으로 거절했는데 다시 낼 구매가 없으면(대개 다른 앱 계정에 연결된 구독) "결제가 이뤄지지 않았어요" 대신 새 문구 키 `owned_elsewhere`로 까닭과 구매 복원 길을 알리고 상태를 다시 읽는다. RN 어댑터는 `StoreEvent.alreadyOwned`로 넘긴다
- 클라이언트(Flutter·RN): `reset()`(로그아웃·계정 전환)이 지금 결제 중인 상품 기록도 비운다

## v0.9.0 (2026-12-16)

회계 장부의 후속 과제(Go판만). 지급 판정, 검증, 스토어 알림 처리는 그대로다. 장부는 전처럼 정기 대조가 원장을 읽어 뒤따라 적는다.

- DB: 011(`iap_journal_lines`의 계정 목록에 `input_vat`, `iap_periods.purge_hold_until`, `iap_period_log.hold_until`과 `action`의 `hold`, 보관 삭제 함수 `iap_ledger_purge` 교체). 칸을 더하고 CHECK를 넓히기만 하므로 기존 줄은 그대로다
- 깨지는 변경
  - `POST /admin/iap/ledger/adjustments`의 `period`가 필수다. 없거나 틀리면 `400 bad_request`(전에는 지금 달로 적었다)
  - 같은 경로에서 금액이 통화의 최소 단위의 배수가 아니면 `400 ledger_amount_unit`(새 오류 코드. KRW·JPY는 1000, 대부분 통화는 10의 배수)
  - 수수료 분개의 메모: `OnNet`이면 ` on net`, 수수료 부가세가 있으면 `, vat on fee <n>bp`가 붙는다(옛 설정만 쓰고 `FeeOnNet`이 꺼져 있으면 그대로 `fee <n>bp`)
- 서버(Go): 스토어별 수수료 설정 `Accounting.Fees map[string]StoreFee`(`"apple"`, `"google"`). `StoreFee{RateBP, Rate, OnNet, VATOnFeeBP}`
  - 기본값은 없다. 요율은 스토어 계약과 세무사 확인 뒤 넣는다
  - `FeeRate`, `FeeOnNet`은 Deprecated. `Fees`가 비어 있을 때만 보고(두 스토어에 같이, 수수료 부가세 없음), 둘 다 주면 `Fees`만 쓰고 로그를 남긴다. 건강 점검 `config`에 `fees`, `feeSource`, `feeLegacyIgnored`를 더했다
  - 요율이 0~10000을 벗어나거나 모르는 스토어 키면 설정 오류로 장부를 적지 않는다
- 서버(Go): 수수료 부가세. 새 계정 `input_vat`(부가세대급금, 자산, `debit`). 수수료 분개는 차변 `store_fee` F, `input_vat` FV / 대변 `store_receivable` F + FV. FV는 통화의 최소 단위로 반올림. 환불은 거래 잔액을 0으로 되돌리므로 `input_vat`도 함께 되돌린다. 시산표, 계정별 원장, 총계정원장, CSV, 건강 점검이 새 계정을 안다
- 서버(Go): `GET /admin/iap/ledger/summary`에 `inputVatMilli`(`feeMilli`에 들지 않음)와 `basis{estimated, confirmed}`
- 서버(Go): 정산 대사 수수료 확정(`/admin/iap/recon/confirm`)은 장부 쪽을 `store_fee` + `input_vat`로 견준다. 응답에 `ledgerFeeVatMilli`. 차액은 `store_fee`에만 적는다
- 서버(Go): 정기 대조의 수수료 분개 단계가 본 자리를 기억해 이어 간다. 끝까지 본 뒤에는 그 뒤의 새 거래만 보고 10분마다 처음부터 다시 훑는다. 수수료 설정을 나중에 켜면 지난 거래에도 적히는 동작은 그대로다(닫힌 달의 거래는 열린 달에 `originPeriod`와 함께)
- 서버(Go): 보관 삭제 보류 `POST /admin/iap/ledger/periods/{YYYY-MM}/hold {"until": "YYYY-MM-DD"|null, "reason"}`. 사유 필수, 기록에 `action: hold`. 보류 중인 달은 분개와 정산 보고서·대사 결과를 지우지 않는다. `iap_ledger_purge`의 5년 하한, `SECURITY DEFINER`, 고정한 `search_path`, PUBLIC 실행 권한 회수는 그대로
- 서버(Go): `GET /admin/iap/ledger/periods`의 `items`와 `log`에 `holdUntil`, 응답에 `closeCheck{period, ended, missing}`(다음에 닫을 달 기준의 빠진 분개 수)
- 서버(Go): 요금제 주기로 서비스 기간을 계산할 때(스토어 값이 없을 때만) 스토어마다 규칙을 따른다. 구글은 직전 갱신일에 더하고(1/31 → 2/28 → 3/28), 애플은 같은 구독의 첫 거래의 날로 돌아간다(1/31 → 2/28 → 3/31)
- Java 서버에는 없다(011은 Java판에서도 적용된다)

## v0.8.0 (2026-12-12)

회계 장부에 읽기만 하는 운영자 경로 둘을 더했다(Go판만). 장부에 쓰는 코드, 지급 판정, DB는 그대로다. 깨지는 변경 없음.

- DB: 변경 없음
- 서버(Go): `GET /admin/iap/ledger/accounts/{account}?period=YYYY-MM&currency=XXX` 계정별 원장
  - 한 계정, 한 달, 한 통화의 시작 잔액, 줄마다 상대 계정과 그 줄까지의 잔액, 달의 차변·대변 합, 끝 잔액. 끝 잔액은 시산표와 같다
  - 줄은 분개 번호, 줄 번호 순이다. 쪽 넘김은 `next`를 `after`로(오름차순, `limit` 기본 200). 다음 쪽의 잔액은 서버가 커서 앞까지의 합을 다시 구해 잇는다
- 서버(Go): `GET /admin/iap/ledger/general?year=YYYY&currency=XXX` 총계정원장. 계정마다 그 해 앞까지의 잔액과 1~12월의 차변·대변·끝 잔액, 닫힌 달 표시
- 서버(Go): `GET /admin/iap/ledger/export`에 `kind=account`(계정별 원장 CSV)를 더했다. 시작 잔액 행, 줄, 끝 행
- 잔액의 부호는 시산표와 같이 늘 차변 − 대변이다. 응답의 `normal`(`debit`·`credit`)은 계정의 성격을 보여 주기만 한다
- 거래 ID와 구매 토큰은 이 경로들에서도 내보내지 않는다(분개 목록과 같이 `purchaseId`로 가리킨다)
- Java 서버에는 없다

## v0.7.0 (2026-12-12)

회계 장부와 정산 대사를 더했다(Go판만). 지급 판정은 그대로다. 제출·알림·지급·회수 코드는 장부를 부르지 않고, 정기 대조의 새 단계가 원장을 읽어 뒤따라 적는다. 사용법과 한계는 [`docs/server.md`의 장부 절](docs/server.md#회계-장부와-정산-대사go판만).

- DB: 009(회계 장부: `iap_journal`, `iap_journal_lines`, `iap_periods`, `iap_period_log`, 보관 삭제 함수 `iap_ledger_purge`), 010(정산 대사: `iap_recon_reports`, `iap_recon_lines`, `iap_recon_items`)
- 깨지는 변경: 없음. 공개 API에는 더한 것만 있다. 다만 아래를 배포 전에 본다
  - 첫 정기 대조가 지금까지의 운영 거래를 모두 분개로 채운다. 회계 시간대를 쓰려면 `WithAccounting(Accounting{Timezone: ...})`을 **이 판으로 올리는 배포에서 같이** 준다. 나중에 바꾸면 이미 적은 분개의 달은 그대로다
  - 정기 대조 요약 로그 `iap sweep:`에 `journaled=` 칸이 생겼다. 로그를 글자로 나눠 읽는 곳이 있으면 고친다
  - `/admin/iap/stats` 응답에 `ledger`(장부 건강)가 더해졌다. 새 경보 `ledger:*`가 생긴다
- 서버(Go): 회계 장부
  - 운영 거래의 구매, 수수료(설정했을 때), 환불, 환불 되돌림을 차변·대변 분개로 적는다. 분개마다 합 0을 DB가 커밋 때 검사하고, 적은 분개는 고치거나 지울 수 없다(트리거)
  - 구독 수익은 서비스 기간을 회계 시간대의 날짜로 나눠 끝난 달마다 인식한다. 서비스 기간은 스토어가 준 다음 거래·만료 시각으로 정하고, 없을 때만 요금제 주기로 계산한다(1/31 + 1달 = 2/28, 윤년 2/29)
  - 설정 `WithAccounting(Accounting{Timezone, VATRates, VATRounding, FeeRate, FeeOnNet, ProductRecognition, JournalKeepYears})`, 운영자 이름 `Kit.AdminName`
  - 경로 `/admin/iap/ledger/*`: 건강 점검, 분개 목록·하나, 시산표, 월 요약(총액·순액), 이연수익 표, 달 목록, 마감·다시 열기·검토, CSV 내보내기, 조정 분개
  - 닫힌 달에 속할 일이 늦게 오면 가장 늦은 닫힌 달 뒤의 열린 달에 적고 원래 달을 남긴다(그 앞의 빈 달도 닫힌 것으로 본다. DB 트리거도 같은 규칙). 검토는 운영자 이름이 있을 때 마감한 사람과 다른 사람만 할 수 있다(응답 `separationChecked`)
  - 분개는 기본 10년(최소 5년) 뒤 닫힌 달만 지운다
  - 수익 인식은 끝난 달이 남았을 수 있는 거래만 보고, 한 바퀴(30초)에 다 못 하면 다음 바퀴에 이어서 한다
- 서버(Go): 정산 대사
  - 구글 Earnings·Estimated sales, 애플 재무 보고서(요약·상세)를 올리면 칸 이름으로 읽어 원장과 맞춘다. 구글은 주문 번호로 건마다, 애플은 (상품, 나라, 통화)마다 수량과 금액으로
  - 결과는 `matched`, `mismatch`, `only_store`, `only_ledger`, `pending`. 다른 것은 사유를 적어 처리한다. 수수료 차액은 보여 주기만 하고, 사람이 눌러야 `basis=confirmed` 조정 분개로 적힌다
  - 애플 재무 보고서와 상세 재무 보고서는 같은 판매라 수수료 확정을 함께 센다(두 번 적지 않는다)
  - 원문은 gzip으로 보관한다. 구글 보고서의 구매자 위치·기기 칸은 지우고 보관한다
- 실제 스토어 정산 파일로는 확인하지 못했다(출시 전). 서버 금액은 추정이고 회계의 기준은 스토어 보고서다. 세무 처리는 세무사 확인이 필요하다
- Java 서버에는 없다. 009와 010 테이블만 생긴다

## v0.6.0 (2026-12-11)

운영 화면에서 쓰는 조회 경로를 더했다. 읽기만 한다. 지급 판정, 원장, DB는 그대로다. 깨지는 변경 없음.

- 서버(Go): `GET /admin/iap/purchases` 전체 거래 장부
  - 조건: 환경, 스토어, 상태, 종류, 상품, 산 때의 범위, 문제 있는 것만(`issue`), 탈퇴 보관분 포함(`archived=1`)
  - 산 때가 늦은 순으로 쪽을 나눠 준다. 조건 전체의 건수와 통화별 합계를 쪽마다 같이 준다
- 서버(Go): `GET /admin/iap/daily` 날짜별 구매·환불 수와 소비자가 합계. 기간 제한이 없고 `tz`로 날짜를 끊는다
- 서버(Go): `GET /admin/iap/subscriptions` 구독 현황(지금 상태별 수, 상품별, 달마다 시작·끝)과 구독 목록
- 서버(Go): `GET /admin/iap/notifications` 받은 스토어 알림 목록과 결과별 건수
- 구매 토큰, 거래 ID, 알림 원문, 오류 문구는 이 경로들에서도 내보내지 않는다
- Java 서버에는 아직 없다. 다음 판에서 옮긴다

## v0.5.2 (2026-12-11)

결과를 모르는 호출을 훑어 찾은 틈 둘을 막았다.

- 서버(Go, Java): 환불을 아직 못 보낸 넘게 산 거래는 탈퇴 뒤에도 보관 테이블(`iap_withdrawn_purchases`)로 옮기지 않는다
  - 전에는 탈퇴한 계정의 거래를 5일 뒤 조건 없이 옮겼다. 환불 요청이 20번 실패해 운영자가 봐야 하는 거래도 옮겨져, 대조와 `/admin/iap/stats`의 `overCap`, 경보에서 사라졌다
  - 환불 요청이 나가거나 스토어가 환불을 알려 오면 그때 옮긴다
- 서버(Go): 넘게 산 거래의 환불을 다시 시도할 때, 스토어가 이미 환불됐다고 답하면 다시 요청하지 않고 요청한 것으로 적는다
  - 앞 요청의 답만 잃은 경우다. 전에는 같은 주문을 다시 환불하려 했고, 스토어가 거절하면 실패로 세어 가짜 경보가 날 수 있었다
  - Java판은 아직 다시 요청한다
- DB: 변경 없음
- 깨지는 변경: 없음

## v0.5.1 (2026-12-11)

- 서버(Go, Java), 앱(Flutter, React Native): 새 판매만 막는 스위치. 서버 환경 변수 `IAP_SALES_PAUSED=1`(Java `iapkit.sales-paused=true`)
  - 막는 것: 결제를 시작하는 길. `GET /iap/me`가 `"sales": false`를 주고, `POST /iap/intent`가 `409 iap_sales_paused`를 준다. 앱 키트의 `buy`는 `sales`가 false면 결제창을 띄우지 않고 `rejected`(문구 `sales_paused`)로 끝낸다
  - 막지 않는 것: 이미 스토어에서 결제한 거래의 제출(`POST /iap/purchases`), 구매 복원, 스토어 알림, 갱신, 환불, 정기 대조. 제출을 거절하면 돈만 내고 받지 못하는 사람이 생기기 때문이다
  - 한계: 구독은 결제 의도를 거치지 않아 서버가 결제 전에 막을 수 없다. 앱이 `sales: false`를 받은 뒤부터 막힌다(앱을 켜거나 `refresh`할 때 받는다). 그 사이에 결제한 구독은 정상 지급된다. 완전히 막으려면 스토어 콘솔에서 상품 판매를 멈춘다
  - `GET /admin/iap/stats`에 `salesPaused`가 붙는다
  - 결제 전체를 끄는 `IAP_ENABLED`와 다르다. 그쪽은 경로와 정기 처리가 모두 없어진다
- DB: 변경 없음
- 깨지는 변경: 없음. `sales`를 주지 않는 옛 서버에 새 앱을 붙이면 늘 열린 것으로 본다

## v0.5.0 (2026-12-11)

- DB: 마이그레이션 `007`(탈퇴한 계정의 기록 보관 테이블 3개), `008`(구독 기간 연장 기록)
- 서버(Go, Java): 탈퇴한 계정의 결제 기록을 따로 보관한다(이슈 #68). 계정을 지워 주인이 없어진 줄(`user_id IS NULL`)을 하루에 한 번 `iap_withdrawn_purchases`·`iap_withdrawn_subscriptions`·`iap_withdrawn_notices`로 옮긴다. 다른 법령 때문에 보존하는 기록은 이용 중인 회원의 기록과 분리해 저장하라는 요건(개인정보 보호법 제21조 제3항)에 맞춘 것이다
  - 거래는 넣은 지 5일 뒤(그 안에는 환불·확인 재시도가 그 줄을 쓴다), 구독은 끝난 뒤(탈퇴해도 결제가 이어지는 구독은 그대로 둔다), 고지는 바로 옮긴다
  - 옮긴 뒤에도 돈이 걸린 판단은 같다. 옮겨진 한 번 사는 상품을 다른 계정이 다시 내면 `409 iap_other_account`로 거절하고, 환불 알림은 옮긴 줄에 남기고, `GET /admin/iap/monthly`는 두 테이블을 더한다. 5년 뒤 삭제는 보관 테이블에서 한다
  - `GET /admin/iap/lookup` 응답의 줄마다 `archived`(보관 테이블에서 찾았는지)가 붙는다. 보관된 거래는 `purchaseId`로 상세 조회·재대조를 할 수 없다
  - 그 밖의 경로(권한 판정, 구매 내역, 알림함, 운영 지표)는 보관 테이블을 읽지 않는다. 운영 DB에서 분석·관리 도구용 역할을 따로 쓰면 그 역할에는 `iap_withdrawn_*` 권한을 주지 않는다([`docs/LEGAL.md`](docs/LEGAL.md))
- 서버(Go): 구독 기간 무료 연장 `POST /admin/iap/extend?request=이름&days=N[&user=번호][&dry=1]`. 서비스 장애 보상처럼 지금 유효한 구독의 기간을 스토어에서 늘린다(애플 갱신일 연장, 구글 `subscriptionsv2.defer`). 한 번에 1~90일, 50건씩
  - 같은 `request` 이름으로 다시 불러도 끝난 구독은 건너뛴다. 스토어가 처리했는데 응답을 못 받은 경우에는 만료일을 다시 물어 이미 늘었으면 부르지 않는다(구글은 같은 요청을 두 번 보내면 두 번 늘어난다)
  - 스토어 어댑터에 `iap.Extender`(선택 인터페이스)를 더했다. 직접 만든 `iap.Store`는 고치지 않아도 된다
  - 애플은 한 사람에게 365일 동안 2번까지만 되고, 무료 체험 중·결제 재시도 중인 구독은 거절한다. 성공하면 애플이 고객에게 메일을 보낸다. 구글은 고객에게 알리지 않는다
  - Java판에는 아직 없다(테이블만 생긴다). 고지(알림함)도 쓰지 않는다
- 깨지는 변경: 없음. 다만 주인 없는 줄을 `iap_purchases`·`iap_subscriptions`·`iap_notices`에서 직접 읽던 SQL이 있으면 보관 테이블도 봐야 한다

## v0.4.4 (2026-12-11)

- 앱(Flutter, React Native): 지금 산 결제의 제출 결과가 `already`로 와도 `granted`로 알린다. 결제 직후 스토어 알림(구글 RTDN, 애플 `SUBSCRIBED`)이 앱 제출보다 먼저 서버에 닿으면 서버가 구독 줄을 먼저 만들어 제출에 `already`로 답하는데, `granted`를 보고 결제 완료를 알리는 화면이 새 결제를 건너뛰었다(실기기 시험). 조건은 셋 다: 이번 실행에서 사기 시작한 상품, 복원이 아님, 스토어가 준 거래 시각이 10분 안(시각을 모르면 앞의 둘만). 복원과 앱을 켤 때 다시 낸 옛 거래는 그대로 `already`
- 앱(React Native): `StoreTransaction.purchasedAt`(거래 시각, 밀리초, 없어도 됨)을 더했다. `react-native-iap` 어댑터는 `transactionDate`로 채운다. 직접 만든 어댑터는 안 채워도 된다
- 서버·DB·API는 그대로

## v0.4.3 (2026-12-10)

- 앱(Flutter, React Native): 서버가 `iap_target_busy`(이 대상의 결제가 이미 진행 중)를 주면 `retryLater`가 아니라 `pending`으로 알린다. 실패가 아니라 앞 결제를 기다리는 상태라 화면이 오류처럼 보이지 않게
- 앱(Flutter, React Native): 결제 대기 중에 같은 상품을 다시 사려다 스토어 창(구글 "Purchase already pending")을 닫으면 대기 안내를 지우지 않고 다시 보인다. 이번 실행에서 대기로 남은 상품을 기억하고, 구매·복원이 오거나 진행 중인 결제 없이 그 상품의 취소·오류가 오면 뺀다. 서버·DB·API는 그대로

## v0.4.2 (2026-12-10)

- 서버(Go, Java): 앱 제출과 구글 알림(RTDN)이 같은 거래를 거의 같이 처리해 늦은 쪽의 소비·확인이 400(`productNotOwnedByUser`)으로 거절되면, 스토어에 다시 물어 이미 끝났을 때 그 자리에서 확인 완료로 적는다. 전에는 실패 로그를 남기고 정기 대조가 돌 때까지 미확인으로 남았다(실기기 시험에서 본 로그). 정기 대조에만 있던 같은 처리를 제출·알림 경로가 같이 쓴다. 지급 판정·API·DB는 그대로

## v0.4.1 (2026-12-10)

- 앱(Flutter, React Native): 안드로이드에서 제출이 실패한 구매를 서버가 스토어 알림(RTDN)으로 먼저 확인·지급했을 때, 앱을 다시 켜기 전까지 권한이 안 보이던 것을 고쳤다. 다시 내기가 낸 것 없이 끝나면 `/iap/me`를 한 번 다시 읽는다. 서버와 DB는 그대로

## v0.4.0 (2026-12-10)

- 서버(Java): 구독 예외 상황 칸(`billing_retry`, `offer_kind`, `price_change`, `price_change_deadline`)을 Go판과 같은 규칙으로 채운다(이슈 #49). 결제 재시도 고지(T16)와 만료 고지 순서, 운영자 통계 두 개도 Go판과 같다. 마이그레이션은 006 그대로
- 앱(Flutter, React Native): 안드로이드에서 제출이 실패한 구매를 앱이 켜진 채로 다시 낸다. 앞으로 올 때(onResume, onForeground)는 1분 제한 없이, 그 밖에는 15초부터 두 배씩(5번) 다시 낸다. 로그아웃 뒤에는 내지 않는다. `submit_failed` 문구를 "연결되면 이어서 확인해요"로 바꿨다(영어 묶음도). 서버와 지급 판정은 그대로, 새 의존성 없음
- 서버(Go, Java): 운영 지표(이슈 #52). Go는 `Kit.Metrics`(앱이 채우는 작은 인터페이스, nil이면 없음, 새 의존성 없음), Java는 `MeterRegistry` 빈이 있을 때 Micrometer로 낸다(선택 의존성). 이름과 뜻은 `docs/spec.md` 13장. 지급 판정은 그대로, 깨지는 변경 없음
- 문서: `SECURITY.md`, `CONTRIBUTING.md` 추가. Java 시험 `ShelfTest`를 `TargetTest`로 바꾸고 시험 상품 ID를 `com.example.item.*`로(동작 그대로)
- 기본 오류 문구에 영어 묶음을 더했다(이슈 #11). 서버(Go) `Rules.Locale: "en"`, Java `iapkit.messages.locale=en`, 앱 쪽 `locale: 'en'`으로 고른다. 기본은 한국어 그대로라 동작이 바뀌지 않는다. 문구 키·응답 코드는 그대로
- CI: 규격 사례(`conformance/`)를 Go판과 Java판 예제 서버에 똑같이 돌리는 작업(이슈 #50, #23). 코드와 DB는 그대로다
- 단독 서버(`standalone/`, 이슈 #51): Docker Compose로 켜는 선택 사항. 공유 비밀 헤더 인증, 앱 서버용 권한·수량 조회와 멱등 차감. 기본은 라이브러리 방식이다([`docs/standalone.md`](docs/standalone.md)). 깨지는 변경 없음, DB 변경 없음(차감 테이블 `iapsrv_spends`는 단독 서버가 만든다)

## v0.3.0 (2026-12-10)

- 서버(Go): 구독 예외 상황을 구독 줄과 거래 줄에 남긴다(이슈 #12, #13, #14). 권한 판정은 그대로다
  - 결제 재시도 중(애플 billing retry, 구글 계정 보류)을 만료와 구분해 `billing_retry`로 남긴다. 결제 수단 확인 고지 `billing_retry`(문구 번호 `T16`)를 재시도 기간마다 한 번 쓴다. 전에는 재시도가 시작될 때 만료 고지(`expired`, `T8`)가 나갔고, 이제는 재시도가 끝나 구독이 정말 끝날 때 나간다
  - 무료 체험·할인을 `offer_kind`(`free_trial`, `intro_price`, `promotion`)로 남긴다. 체험 회차와 그 뒤 첫 유료 회차가 원장에서 갈린다
  - 가격 인상 동의 상태를 `price_change`(`pending`, `agreed`, `notified`)로 남기고, `/admin/iap/stats`에 `priceIncreasePending`, `billingRetrySubscriptions`를 더했다. 고지는 쓰지 않는다
  - `iap.Purchase`에 `BillingRetry`, `OfferKind`, `PriceChange`, `PriceChangeDeadline`이 생겼다(칸 추가라 기존 코드는 그대로 컴파일된다)
- 앱 쪽(Flutter, React Native): `billing_retry`를 창으로 한 번 띄우는 중요 고지 목록에 넣었다. 문구는 앱이 정한다
- 앱 쪽: 고지 종류 `billing_retry`가 알림함에 새로 올 수 있다. 모르는 종류를 건너뛰지 않는 앱은 문구 `T16`을 준비해야 한다
- DB: 마이그레이션 006(`iap_subscriptions`에 4칸, `iap_purchases`에 1칸. 모두 NULL 허용). Java 스타터는 이 칸을 아직 채우지 않는다(파일은 같이 적용된다)
- 서버(Java): 사용자 번호가 UUID인 앱을 붙일 수 있다(이슈 #45). `iapkit.users.id-type=UUID`, `IapUserIdResolver`. 기본(BIGINT)은 그대로다
- 서버(Java): `IapLedger.lockUser`, `units`, `entitlements`에 `Object` 인자 판이 생겼다(`Long`, `UUID`, UUID 글자). `long`을 넘기던 앱은 고칠 것이 없다
- DB: 마이그레이션 파일은 바뀌지 않았고 새 번호도 없다. UUID 설정이면 Java 실행기가 SQL을 실행하기 전에 `user_id` 칸 정의의 `BIGINT`를 `UUID`로 바꾼다(Go판과 같은 규칙). 이미 적용된 DB는 바뀌지 않는다

## v0.2.0 (2026-12-10)

- 서버(Go): 앱의 트랜잭션에서 원장을 읽는 함수 `Kit.LockUser`, `Kit.Units`, `Kit.Entitlements`
- 서버(Go): 사용자 테이블 설정을 Kit과 `Migrate`가 각자 받는다(`WithUsers`, `Users.Validate`). 한 프로세스에 사용자 테이블이 다른 Kit을 여러 개 만들 수 있다(이슈 #7)
- **깨지는 변경**: 프로세스 전체 설정 `SetUsers`를 없앴다. 쓰던 앱은 `Migrate(ctx, db, iapkit.WithUsers(u))`, `New(db, stores, rules, sandbox, iapkit.WithUsers(u))`로 바꾼다. `SetUsers`를 안 쓰던 앱은 코드를 바꾸지 않아도 된다(`Migrate`와 `New`에 옵션이 뒤에 붙었을 뿐, 기본값 `users(id)`와 동작은 그대로)
- 서버(Go): 사용자 번호가 UUID인 앱을 붙일 수 있다(이슈 #6). `Users.IDType: "UUID"`, `Kit.AuthID`. 기본(BIGINT)은 그대로다
- **깨지는 변경(사용자 번호)**: `Kit.LockUser`, `Kit.Units`, `Kit.Entitlements`의 사용자 번호 인자가 `int64`에서 `any`로 바뀌었다. `int64`를 넘기는 앱은 고칠 것이 없다(그대로 컴파일되고 같은 동작). 함수 값을 `func(…, int64)` 타입 변수에 담는 코드만 영향을 받는다. `Kit.Auth`는 그대로(`int64`)이고 UUID용으로 `Kit.AuthID`가 따로 생겼다
- DB: 마이그레이션 파일은 바뀌지 않았고 새 번호도 없다. UUID 설정이면 `Migrate`가 SQL을 실행하기 전에 `user_id` 칸 정의의 `BIGINT`를 `UUID`로 바꾼다(기본 설정은 예전과 글자 단위로 같고 시험이 SHA-256으로 지킨다). 이미 적용된 DB는 바뀌지 않는다
- 문서: "앱의 트랜잭션과 함께 쓰기"(사본을 두지 않기, 잔액 만들기, 잠금 순서)
- 예제: 코인 쓰기(`POST /spend`)와 동시 요청 시험
- CI: 네트워크 장애 시험(Toxiproxy)
- 서버(Java): Spring Boot 스타터 첫 판(`java/`). 같은 테이블, 같은 HTTP 규격. 실제 스토어와 확인 안 됨
- 문서: 서버 규격 `docs/spec.md`(#21), 앱 쪽 규칙 `docs/client-spec.md`(#27), 의존성 라이선스 `docs/licenses.md`, 출시 전 점검 `docs/release-checklist.md`(#19), 영어 소개 `README.en.md`(#20)
- 라이선스: Apache License 2.0(`LICENSE`). `react-native/package.json`에 `license` 추가(#17)
- DB: 없음

## v0.1.0 (2026-12-10)

책장한켠 서버에서 떼어 낸 첫 판.

- 서버(Go): 구매 확인, 원장, 스토어 알림, 정기 대조, 환불, 결제 고지. `SetUsers`, `Migrate`, `Seed`, `New`, `Routes`, `StartWorker`
- DB: 마이그레이션 001~005
- 예제 서버: `example/`
- Flutter 패키지 `iap_kit`: `flutter/`
- React Native 패키지: `react-native/`. 실기기에서 확인 안 됨
- 제한: 사용자 번호는 `BIGINT`만, `SetUsers`는 프로세스 전체 설정, 라이선스 미정
