# iap_kit (앱 쪽 결제 키트)

앱 안 결제(App Store, Google Play)의 앱 쪽 코드다. 서버 쪽(저장소 맨 위의 Go 모듈)과 짝으로 쓴다.

- 서버 키트 설명, API, 테이블: [`docs/server.md`](../docs/server.md)
- 법·고지 체크리스트: [`docs/LEGAL.md`](../docs/LEGAL.md)
- 결정 기록(이 키트를 떼어 낸 앱의 저장소): [`0002-iap-design.md`](https://github.com/covebook/covebook/blob/main/docs/adr/0002-iap-design.md)

## 키트가 하는 것과 앱이 할 것

| 키트 | 앱 |
|---|---|
| 스토어 결제 창 열기, 구매 스트림 듣기 | 결제 화면, 구독 관리, 구매 내역, 알림함 같은 화면 전부 |
| 구매 증거를 서버에 내고, 서버 답을 보고 거래를 끝낼지 정하기(`iapShouldFinish`) | 화면 문구(고지 문구 T1~T15). 고지·내역 한 줄의 글은 확장으로 붙인다 |
| 고지 읽기·읽음 표시, 창으로 띄울 고지 하나 고르기, 구매 내역 읽기, 연 구독 갱신 전 알림 시각(아래 "고지와 구매 내역") | 기기 알림 걸기(`flutter_local_notifications` 같은 플러그인, 권한 묻기) |
| 안드로이드: 확인하지 못한 구매를 앱이 앞으로 올 때 다시 내기 | 권한을 쓰는 곳(유료 꾸미기를 켜고 끄기 등) |
| iOS: 끝내지 않은 거래가 새 결제를 막을 때 꺼내서 다시 내기 | 서버 호출 함수, 기기 저장소, 결제 켜기 플래그 |
| 결제 상태 사본(`EntitlementStore`)을 기기에 남기고, 만료가 지난 구독의 권한은 끄기 | 앱 말로 읽는 확장(예: `plus`, `unitsFor(target)`) |
| 한 번 사는 상품의 결제 의도(`POST /iap/intent`)와 지우기. 결제 대기에는 지우지 않고, 고른 대상과 의도 번호를 기기에 남겨 앱을 다시 켜도 그 거래에 붙인다 | |

## 붙이는 법

1. `pubspec.yaml`

   ```yaml
   dependencies:
     iap_kit:
       git:
         url: https://github.com/dj258255/iapkit.git
         path: flutter
         ref: v0.16.0
   ```

   - `ref`에는 판 태그를 적는다. 안 적으면 받을 때마다 최신 `main`이 온다
   - pub.dev에는 올리지 않았다

2. 앱을 켤 때 한 번 `IapKit.configure`를 부른다(`main`, `runApp` 전)

   ```dart
   IapKit.configure(
     enabled: const bool.fromEnvironment('IAP'),       // 결제 화면을 켠 빌드인지
     api: (method, path, [body]) async {               // 로그인 토큰을 붙여 서버를 부른다
       final token = await readLoginToken();
       if (token == null) throw const IapSignedOut();  // 알림함은 이때 null(기기 기준으로 알릴 수 있다)
       try {
         return await myApi(method, path, token, body);
       } on MyApiError catch (e) {
         throw IapApiError(e.status, e.code, e.message); // 서버 오류 {"error":{"code","message"}}
       }
     },
     storage: IapStorage(get: kv.get, set: kv.set, remove: kv.remove),
     defaultTarget: () => '',                          // 대상이 있는 앱만 바꾼다(예: 올해 연도)
     messages: const {'over_cap': '...'},              // 바꿀 문구만
   );
   ```

3. 로그인한 뒤 첫 화면에서 `IapService.instance.start()`, 로그아웃할 때 `IapService.instance.reset()`과 `EntitlementStore.instance.clear()`
4. 서버 상품 테이블(`iap_products`)에 넣은 상품을 스토어 콘솔에도 같은 ID로 만든다

앱 쪽 연결은 앱마다 다르다. `configure`를 부르는 곳과 앱 말로 읽는 확장(`EntitlementStore` 같은 것)을 앱에 한 파일씩 둔다.

## 상태 읽기

- `EntitlementStore.instance`
  - `has('plus')`: 구독 권한이 있는지. 권한 이름은 서버 `iap_products.entitlement`
  - `unitsFor(target)`: 그 대상에서 산 수량. 대상이 없는 앱은 `unitsFor('')`
  - `capPerTarget`: 대상 하나의 상한(서버 규칙). 0이면 없음
  - `subscription`: 구독 상태(`statusLabel`은 T11 표시)
  - `products`, `seller`, `unreadNotices`
- `IapService.instance`
  - `plans`: 구독 요금제(월간, 연간). 할인·체험 제안은 뺀다
  - `details`: 스토어가 준 상품과 가격 문자열
  - `busy`, `loading`, `lastResult`, `lastMessage`

`ChangeNotifier`라서 `ListenableBuilder`나 `addListener`로 다시 그린다.

## 사기

```dart
// 구독: 고른 요금제
await IapService.instance.buy(product, plan: plan);
// 한 번 사는 상품: 대상이 있으면 대상을 준다
await IapService.instance.buy(product, target: '2026');
```

- 결과는 `lastResult`와 `lastMessage`로 온다. `buy`는 결제 창을 띄우기까지만 기다린다
- 한 번 사는 상품은 서버에서 그 대상의 계정 연결 값을 받아 스토어에 넘긴다. 앱이 결제 중 꺼지거나 스토어 알림으로 와도 서버가 대상을 잃지 않는다
- 구독을 팔기 전에 `storeHasSubscription()`이 참이면 이 스토어 계정의 구독이 다른 앱 계정에 연결돼 있는 것이다. 결제 창 대신 `restorePurchases()`로 옮길지 물어본다. 결제 뒤에 알게 되면 `lastMovable`이 참이다. 옮기면 먼저 쓰던 계정의 권한이 꺼지니 저절로 옮기지 않는다
- 상한에 닿았거나(`iap_cap_full`) 다른 기기가 결제 중이면(`iap_target_busy`) 결제 창을 띄우지 않는다. 문구는 서버 규칙의 문구를 그대로 보인다

## 웹 결제(스토어 밖 결제)

서버에 `web_payments` 모듈과 PG(토스, PortOne, Stripe, PayPal, 나이스)가 있을 때 쓴다([`docs/spec.md` 16장](../docs/spec.md#16-스토어-밖-결제)). 키트는 브라우저를 열지 않는다. 결제창을 여는 일(외부 브라우저, 인앱 브라우저, 앱이 둔 결제 페이지)과 돌아올 주소(딥 링크)를 받는 일은 앱이 한다.

```dart
// 1. 주문을 연다. 카드로 바로 열려면 method: 'card'
final c = await IapWebPay.instance.checkout(route: 'toss', productId: 'shelf.plus', target: '2026', method: 'card');
// 2. 결제창을 연다. url이 있으면 그 주소(Stripe, PayPal), 없으면 c.params와 c.orderId · c.amount를 결제창 SDK에 넣는 페이지
await launchUrl(c.url ?? myCheckoutPage(c));
// 3. 돌아온 주소를 넘긴다(app_links 등으로 받은 Uri). 권한은 응답으로 바로 반영된다
final r = await IapWebPay.instance.handleReturn(uri, route: 'toss');
// 4. 앱을 켤 때 · 앞으로 올 때
await IapWebPay.instance.resume();
```

- 결과는 `IapWebResult.status`: `granted`, `already`(이미 지급), `pending`(결과 모름, 서버가 이어서 확인), `waitingDeposit`(가상 계좌), `failed`, `rejected`, `retryLater`. 보일 문구는 `message`
- 돌아온 주소에서 `orderId`·`o`, 결제 키 `paymentKey`(토스)·`session_id`·`s`(Stripe)·`token`(PayPal)·`tid`(나이스), `amount`를 읽는다. 나머지 쿼리는 `params`로 서버에 넘긴다(PortOne `paymentToken` 등). 실패 주소(`code`만 있고 결제 키 없음, `cancel=1`)는 서버에 내지 않는다
- 결제 키를 받은 주문만 기기에 남기고(`IapStorage`), 확인이 끝나지 않았으면 `resume`이 다시 낸다(이틀까지). 같은 주문은 서버가 한 번만 지급한다. 결제 키를 받기 전에 앱이 꺼진 주문은 서버의 대조·웹훅이 닫는다
- 같은 권한을 앱 안 결제와 웹 결제로 두 번 사지 않게: 서버가 `409 iap_already_entitled`로 막으면 `already_entitled` 문구를 보인다. 결제 화면에서 `EntitlementStore.instance.has(...)`로 미리 감추는 것도 앱이 한다
- 로그아웃·계정 전환 때 `IapWebPay.instance.clear()`
- 애플 외부 구매 권한(EU 등)으로 앱 안에서 웹 결제를 안내하면: 네이티브에서 받은 StoreKit 외부 구매 토큰을 `sendAppleExternalToken(token)`으로 보내고, 돌려받은 번호를 `checkout(externalPurchaseId: ...)`에 넘긴다. 결제하지 않았어도 토큰은 보낸다. 보고는 서버가 한다(`spec.md` 16.20)
- 어느 경로로 팔지(앱 안 결제, 웹 결제, 애플 외부 구매, 구글 대체 결제)는 앱이 정한다. `IapPayments.instance.chooser`에 판단 함수를 넣고 `choose(productId)`로 묻는다. 함수는 플랫폼, 스토어 나라(iOS 세 글자, Android 두 글자), 웹으로 파는 PG와 금액을 받는다. 고를 수 없는 답은 앱 안 결제로 돌아온다(`spec.md` 16.22)

```dart
IapPayments.instance.chooser = (c) {
  if (c.platform == 'ios' && euStorefronts.contains(c.storefront)) return const IapPaymentChoice.appleExternal('stripe');
  return const IapPaymentChoice.store();
};
final choice = await IapPayments.instance.choose('plus.year'); // choice.offer에 PG 금액
```
- 구글 대체 결제(사용자 선택 결제 등)·외부 혜택이면: Play Billing Library가 준 `externalTransactionToken`을 `checkout(googleExternalToken: ...)`에 넘긴다. 결제가 끝나면 서버가 24시간 안에 구글에 보고한다(`spec.md` 16.21)

### 정기 결제(빌링키)

서버에 `IAP_BILLING_KEYS`와 빌링키를 다루는 PG(지금은 토스)가 있을 때 쓴다([`docs/spec.md` 16.6](../docs/spec.md#166-정기-결제빌링키-state_owner--library)). 카드 등록 창을 여는 일은 앱이 한다(토스 SDK `requestBillingAuth`).

```dart
// 1. 약관(금액, 주기, 자동 갱신, 해지하는 곳)을 보인 뒤
final s = await IapWebBilling.instance.start(route: 'toss', productId: 'shelf.plus.month', termsVersion: '2026-12');
// 2. 카드 등록 창을 s.params(customerKey, method)로 연다. successUrl · failUrl은 앱의 돌아올 주소
// 3. 돌아온 주소(customerKey · authKey, 실패면 code)를 넘긴다. 카드를 등록하고 첫 회차를 결제한다
final r = await IapWebBilling.instance.handleReturn(uri);
// 등록한 카드로 다시 구독: subscribeWithCard(route:, productId:, cardId:, termsVersion:)
```

- 결과는 웹 결제와 같은 `IapWebResult`다. 첫 회차가 거절되면 `failed`이고 구독은 열리지 않는다
- 웹 구독은 애플·구글 구독 관리 화면에 보이지 않는다. "구독 관리"에 `list()`(카드와 웹 구독)를 함께 보이고 해지 단추(`cancel(originalId)`, 만료일까지 이용), 해지 취소(`resume`), 카드 삭제(`deleteCard(id)`, 쓰는 중이면 `409 iap_billing_in_use`)를 둔다
- `IapWebSubscription.inGrace`면 결제가 실패해 유예 중이다. 카드를 바꾸라고 안내한다(새 카드로 `start` → 등록)
- 법이 따로 정한 고지(무료 체험 → 유료 전환, 가격 인상)나 청약 철회 신청은 `consent(kind:, version:)`로 증적을 남긴다
- Stripe 구독은 카드 등록 없이 웹 결제 `checkout(route: 'stripe', productId: <구독 상품>)`으로 연다. Stripe가 청구하고, 목록에서 `renewedBy == 'provider'`로 나온다. 해지·해지 취소는 같은 `cancel`·`resume`이고 카드는 Stripe 고객 화면에서 바꾼다([`docs/spec.md` 16.6.1](../docs/spec.md#1661-공급자가-갱신하는-구독stripe-billing-state_owner--provider))

## 고지와 구매 내역

거래 고지(L7, L11), 구매 내역(L17), 갱신 전 고지(L9)는 법이 요구한다. 앱마다 다시 짜다 빠뜨리지 않게 데이터와 판단은 키트가 맡는다.

| 이름 | 하는 일 |
|---|---|
| `fetchIapNotices()` | 알림함(`GET /iap/notices`). 로그인 안 함(`IapSignedOut`)·예전 서버(404)는 null, 그 밖의 실패는 `IapNoticesUnavailable` |
| `markIapNoticesRead([ids])` | 읽음 표시. 서버가 준 안 읽은 수를 `EntitlementStore.unreadNotices`에 반영 |
| `iapNoticeToShow(list, known:)` | 앱을 열 때 창으로 띄울 것 하나: 안 읽은 중요한 고지(`iapImportantNotices`) 가운데 가장 새것. 띄운 것만 읽음으로 남긴다. 닫은 고지를 다시 띄우지 않는다(다크패턴 규제) |
| `IapNotice` | 종류(`kind`)와 값(`params`, `units`, `target`, `date('expiresAt')`). 글은 없다 |
| `fetchIapPurchases()`, `IapHistoryItem` | 구매 내역(`GET /iap/purchases`). 금액은 통화 코드와 함께 그대로(`price`) |
| `renewalReminderAt(sub, now, days:, hour:)` | 연 구독 갱신 전 기기 알림을 걸 시각. 월 구독, 해지 예약, 결제 실패 유예면 null. 기본 14일 전(`iapRenewalNoticeDays`, 서버 `IAP_RENEWAL_NOTICE_DAYS`와 맞춘다) |

글은 앱이 확장으로 붙인다. 서버 키트의 "종류와 값은 서버, 글은 앱"과 같은 나눔이다.

```dart
extension MyNoticeText on IapNotice {
  (String, String)? get text => switch (kind) {
        'expired' => ('구독이 끝났습니다', '...'),
        _ => null, // 모르는 종류는 보이지 않는다
      };
}

final list = await fetchIapNotices();
final n = list == null ? null : iapNoticeToShow(list, known: (n) => n.text != null);
if (n != null) {
  await markIapNoticesRead([n.id]);
  showMyDialog(n.text!);
}
```

앱이 만드는 것: 고지 글과 창, 알림함 화면, 내역 글, 기기 알림(갱신 전 알림)

## 문구

키트가 직접 보이는 문구는 `defaultMessages`(한국어)에 있고 `configure(messages:)`로 바꾼다. 영어 묶음 `defaultMessagesEn`은 `configure(locale: 'en')`으로 고른다(기본은 한국어, 같은 키, 모르는 값은 한국어). `messages`가 먼저다.

| 키 | 언제 |
|---|---|
| `start_failed` | 결제 창을 띄우지 못함 |
| `pending` | 결제 대기(편의점 결제, 보호자 승인) |
| `checking` | 서버가 202(결제 확인 중) |
| `not_paid` | 스토어 오류 |
| `no_result` | 결제창에서 돌아왔는데 30초(iOS는 2분) 안에 스토어 결과가 오지 않음. 버튼 잠금을 푼다(결과가 늦게 와도 처리한다) |
| `submit_failed` | 서버에 닿지 못함. 안드로이드는 연결되면 앱이 켜진 채로 다시 낸다 |
| `restored`, `nothing_to_restore`, `restore_failed` | 구매 복원 |
| `expired` | 만료된 구독을 냄 |
| `over_cap` | 다른 기기에서 먼저 상한까지 사서 이번 결제가 반영되지 않음(T15) |
| `unfinished_cleared`, `unfinished_left` | 끝내지 않은 지난 거래를 먼저 냄. iOS는 같은 상품에 끝내지 않은 거래가 있을 때, 안드로이드는 결제가 스토어 오류로 끝났거나 결과를 받지 못했는데 서버가 소비하지 못한 지난 구매가 있을 때(서버가 받아 끝냈으면 `cleared`, 남았으면 `left`) |

서버가 문구를 정하는 오류(상한, 대상 모름, 결제한 계정 탈퇴 등)는 서버 `Rules.Messages`에서 바꾸고, 서버 쪽 기본 언어는 `Rules.Locale`로 고른다(앱의 `locale`과 따로 정한다).

## 시험

```sh
cd flutter && flutter analyze && flutter test
```

- 특정 앱 없이, 대상이 없는 앱 기준으로 돈다. 서버는 `configure(api:)`에 가짜 함수를 넣어 흉내 낸다
- 안드로이드 CI(`android-flutter-play.yml`)가 앱 시험 뒤에 이 패키지의 분석·시험도 돈다. 앱의 `flutter test`는 path 의존 패키지의 시험을 돌지 않는다
- 화면 시험은 앱에 있다(`app/test/iap_test.dart`)

## 하지 않는 것

- 화면을 그리지 않는다. 결제 화면의 법적 표시(가격, 주기, 해지 방법)는 앱 화면 책임이다(LEGAL.md)
- 안드로이드 확인(acknowledge·consume)을 하지 않는다. 서버가 한다. 서버가 거절한 구매를 앱이 확인해 버리지 않게
- 가격을 계산하지 않는다. 스토어가 준 문자열만 보인다
