# iapkit-react-native (앱 쪽 결제 키트, React Native)

앱 안 결제(App Store, Google Play)의 앱 쪽 코드. 서버 쪽(저장소 맨 위의 Go 모듈)과 짝으로 쓴다. [`flutter/`](../flutter/README.md)와 같은 동작을 TypeScript로 옮긴 것.

- 서버 API, 오류 코드, 테이블: [`docs/server.md`](../docs/server.md)
- 법·고지 체크리스트: [`docs/LEGAL.md`](../docs/LEGAL.md)
- 상태: 0.1.0, `private: true`. 핵심 로직은 시험으로, 어댑터의 타입은 실제 `react-native-iap` 17.6.2로 확인했고, 예제 앱이 Metro 번들과 Android 에뮬레이터 기동까지 간다. 스토어와 실제로 주고받는 동작은 실기기에서 돌려 본 적이 없다(아래 "확인된 것과 확인 안 된 것")
- 예제 앱: [`example/`](example/README.md)

## 구성

| 파일 | 역할 |
|---|---|
| `src/kit.ts` | 앱이 넣는 것(`IapConfig`), 오류(`IapApiError`, `IapSignedOut`), 기본 문구, 거래를 끝낼지 정하는 `iapShouldFinish` |
| `src/store.ts` | 스토어와 닿는 부분의 인터페이스 `StoreAdapter`와 관련 타입 |
| `src/service.ts` | 결제 흐름 전체(`IapService`): 결제 시작, 구매 증거 제출, 끝나지 않은 거래 다시 내기, 결제 의도, 복원, 잠금 풀기 |
| `src/entitlements.ts` | 권한·구독 상태 사본(`EntitlementStore`), 기기 저장, 오프라인 만료 |
| `src/notices.ts` | 고지 읽기·읽음 표시, 창으로 띄울 고지 고르기, 구매 내역, 연 구독 갱신 전 알림 시각 |
| `src/plan.ts` | 구독 요금제 가려내기(월·연, 할인 제안 제외) |
| `src/index.ts` | 위 전부 내보내기, `createIap` |
| `src/react.ts` | 얇은 React 훅: `IapProvider`, `useIap`, `useEntitlements` |
| `src/adapters/reactNativeIap.ts` | react-native-iap 어댑터 |
| `test/` | vitest 시험 |

- `react.ts`와 어댑터를 뺀 모든 파일은 React, React Native, 스토어 라이브러리를 가져오지 않는다. Node에서 시험이 돈다
- 상태 객체(`EntitlementStore`, `IapService`)는 `subscribe`/`getSnapshot`을 가진다. `useSyncExternalStore`에 그대로 넘길 수 있다

## 설치

- 아직 npm에 올리지 않았다. 저장소에서 폴더째 가져다 쓴다(예: 앱의 `packages/iapkit-react-native`로 복사하거나 `file:` 의존성)
- 소스가 TypeScript라 Metro 같은 번들러가 `.ts`를 읽어야 한다(`main`은 `src/index.ts`). 실제 Metro(RN 0.89)로 android·ios 번들이 만들어지는 것을 `example/`에서 확인했다. 그래서 빌드 산출물(`dist/`)은 두지 않았다
- `file:` 의존성처럼 앱 폴더 밖에 있는 패키지를 쓰려면 앱의 `metro.config.js`에서 `watchFolders`에 패키지 폴더를 넣어야 한다(안 넣으면 모듈을 못 찾는다). 폴더째 앱 안으로 복사하면 필요 없다. 예: `example/metro.config.js`
- 필요한 것
  - `react` 18 이상(peer)
  - `react-native-iap` 17.6.2 이상(peer, 선택): 기본 어댑터를 쓸 때만. 이 판의 타입으로 맞췄다. 14.x는 필드 이름이 달라(`subscriptionOfferDetailsAndroid`, `subscriptionInfoIOS`) 지원하지 않는다
  - `react-native-iap` 17.x는 `react-native-nitro-modules`도 필요하다(앱에 설치)
- 개발
  ```sh
  cd react-native
  npm ci
  npm test
  npx tsc --noEmit
  ```

## 붙이는 법

1. 앱을 켤 때 한 번 만든다

   ```ts
   import * as RNIap from 'react-native-iap';
   import { Platform } from 'react-native';
   import { createIap, IapApiError, IapSignedOut } from 'iapkit-react-native';
   import { createReactNativeIapAdapter } from 'iapkit-react-native/react-native-iap';

   export const iap = createIap({
     enabled: IAP_ENABLED,                             // 결제 화면을 켠 빌드인지
     api: async (method, path, body) => {              // 로그인 토큰을 붙여 서버를 부른다
       const token = await readLoginToken();
       if (!token) throw new IapSignedOut();           // 알림함은 이때 null(기기 기준으로 알릴 수 있다)
       const res = await fetch(BASE_URL + path, {
         method,
         headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
         body: body === undefined ? undefined : JSON.stringify(body),
       });
       if (res.status === 202 || res.status === 204) return null;
       const json = await res.json().catch(() => null);
       if (!res.ok) throw new IapApiError(res.status, json?.error?.code ?? '', json?.error?.message ?? '');
       return json;
     },
     storage: { get: (k) => kv.getItem(k), set: (k, v) => kv.setItem(k, v), remove: (k) => kv.removeItem(k) },
     store: () => createReactNativeIapAdapter(RNIap, { platform: Platform.OS === 'ios' ? 'ios' : 'android' }),
     defaultTarget: () => '',                          // 대상이 있는 앱만 바꾼다
     messages: { over_cap: '...' },                    // 바꿀 문구만
   });
   ```

2. 로그인한 뒤 화면 위에 `IapProvider`를 둔다. 마운트되면 `service.start()`를 부른다

   ```tsx
   import { AppState } from 'react-native';
   import { IapProvider } from 'iapkit-react-native/react';

   const onForeground = (cb: () => void) => {
     const sub = AppState.addEventListener('change', (s) => s === 'active' && cb());
     return () => sub.remove();
   };

   <IapProvider iap={iap} subscribeForeground={onForeground}>
     <App />
   </IapProvider>
   ```

3. 로그아웃할 때 `iap.service.reset()`과 `await iap.entitlements.clear()`
4. 서버 상품 테이블에 넣은 상품을 스토어 콘솔에도 같은 ID로 만든다

### 상태 읽기와 사기

```tsx
import { useEntitlements, useIap } from 'iapkit-react-native/react';

function Paywall() {
  const ent = useEntitlements();
  const { plans, busy, lastMessage, buy, restorePurchases } = useIap();
  if (ent.has('pro')) return <Text>이용 중</Text>;
  const sub = ent.products.find((p) => p.kind === 'subscription');
  return (
    <>
      {plans.map((plan) => (
        <Button key={plan.planId + plan.period} disabled={busy} title={plan.price}
                onPress={() => sub && buy(sub, { plan })} />
      ))}
      <Button disabled={busy} title="구매 복원" onPress={restorePurchases} />
      {lastMessage && <Text>{lastMessage}</Text>}
    </>
  );
}
```

- 구독: `buy(product, { plan })`. 한 번 사는 상품: `buy(product, { target: '2026' })`
- 결과는 `lastResult`(`granted`, `already`, `inactive`, `pending`, `rejected`, `retryLater`)와 `lastMessage`로 온다. `buy`는 결제 창을 띄우기까지만 기다린다
- `ent`: `has`, `unitsFor(target)`, `unitsTotal`, `capPerTarget`, `subscription`, `products`, `seller`, `unreadNotices`
- 구독 상태 문구: `iapStatusLabel(iap.kit, sub)`. 요금제 이름·주기 문구: `iapPlanName`, `iapPeriodLabel`

### 웹 결제(스토어 밖 결제)

Flutter판 README의 같은 절과 같다. `createIap`이 `iap.webPay`를 만든다. 키트는 브라우저를 열지 않는다(`Linking.openURL`이나 인앱 브라우저는 앱이 연다).

```ts
const c = await iap.webPay.checkout({ route: 'stripe', productId: 'plus.year' });
await Linking.openURL(c.url ?? myCheckoutPage(c));
// 딥 링크로 돌아오면
const r = await iap.webPay.handleReturn(url, 'stripe');
// 앱이 앞으로 올 때
await iap.webPay.resume();
```

- 결과 `status`: `granted`, `already`, `pending`, `waitingDeposit`, `failed`, `rejected`, `retryLater`. 문구는 `message`
- 주소 쿼리는 직접 읽는다(React Native의 `URLSearchParams`는 판에 따라 `get`이 없다)
- 애플 외부 구매 토큰: `iap.webPay.sendAppleExternalToken(token)` → `checkout({ ..., externalPurchaseId })`. Flutter판과 같다
- 구글 대체 결제·외부 혜택: `checkout({ ..., googleExternalToken })`
- 결제 경로 훅: `iap.payments.chooser = (c) => ({ path: 'store' })`, `await iap.payments.choose(productId)`. Flutter판과 같다. 스토어 나라는 어댑터가 `react-native-iap`의 `getStorefront`로 읽는다(없는 판이면 빈 값)

정기 결제(빌링키)는 `iap.webBilling`이다. Flutter판의 "정기 결제" 절과 같다.

```ts
const s = await iap.webBilling.start({ route: 'toss', productId: 'plus.month', termsVersion: '2026-12' });
// s.params로 토스 카드 등록 창을 연다. 돌아오면
const r = await iap.webBilling.handleReturn(url);
// 구독 관리 화면
const { cards, subscriptions } = await iap.webBilling.list();
await iap.webBilling.cancel(subscriptions[0]!.originalId);
```

Stripe 구독은 `iap.webPay.checkout({ route: 'stripe', productId })`로 연다. 목록에서 `renewedBy === 'provider'`이고 해지는 같은 `cancel`이다.

### 고지와 구매 내역

- `iap.fetchNotices()`: 로그인 안 함·예전 서버(404)는 null, 그 밖의 실패는 `IapNoticesUnavailable`
- `iap.markNoticesRead(ids?)`: 서버가 준 안 읽은 수를 `unreadNotices`에 반영
- `iapNoticeToShow(list, known)`: 앱을 열 때 창으로 띄울 것 하나. 띄운 것만 읽음으로 남기고, 닫은 고지는 다시 띄우지 않는다
- `iap.fetchPurchases()`와 `historyPrice(item)`: 구매 내역과 금액(통화 코드와 함께 그대로)
- `renewalReminderAt(sub, now, { days, hour })`: 연 구독 갱신 전 기기 알림 시각. 알림을 거는 일은 앱이 한다
- 글(고지 문구)과 화면은 앱이 만든다. 키트는 종류와 값만 준다

## 앱이 넣어 줄 것

Flutter판과 같은 모양이다.

| 항목 | 내용 |
|---|---|
| `api(method, path, body?)` | 서버 호출. 성공하면 JSON(본문이 없거나 202면 null), 실패하면 `IapApiError(status, code, message)`, 로그인 안 함이면 `IapSignedOut` |
| `storage` | 기기 저장소 `get`/`set`/`remove`(문자열 키·값). 권한 사본과 진행 중인 결제를 남긴다 |
| `messages` | 바꿀 문구만. 없는 키는 `locale`이 고른 묶음(`defaultMessages`) |
| `locale` | 기본 문구의 언어. `'ko'`(기본) 또는 `'en'`(`defaultMessagesEn`). 모르는 값은 한국어. 서버 쪽 언어는 서버 `Rules.Locale`로 따로 정한다 |
| `defaultTarget()` | 대상 없이 한 번 사는 상품을 살 때 쓸 대상. 기본 빈 값 |
| `enabled` | 켜짐 여부. 꺼져 있으면 키트는 아무 일도 하지 않고 스토어 어댑터도 만들지 않는다 |
| `store()` | (Flutter판에 없음) 스토어 어댑터를 만드는 함수 |

서비스 옵션(`createIap(config, options)`): `busyTimeoutMs`, `restoreWaitMs`, `resubmitMinIntervalMs`, `now`(시험용 시계)

## 어댑터

- `StoreAdapter`(`src/store.ts`)를 구현하면 어떤 결제 라이브러리든 붙일 수 있다
  - 상품 조회(`queryProducts`), 구매 시작(`purchase`, 계정 연결 값 `accountToken` 전달), 구매 갱신 흐름(`onEvent`), 끝나지 않은 거래(`getUnfinished`), 거래 끝내기(`finish`), 구매 복원(`restore`), 구독 관리 열기(`openManageSubscriptions`)
- 기본 어댑터: `react-native-iap`(`src/adapters/reactNativeIap.ts`)
  - 고른 이유
    - 구매 증거 `purchaseToken`이 iOS에서는 StoreKit 2의 서명된 거래(JWS), 안드로이드에서는 구매 토큰이라고 문서(OpenIAP Purchase 타입)에 적혀 있다. 서버가 받는 증거와 같다
    - 구매 요청에 iOS `appAccountToken`을 싣는다(UUID 형식, 아니면 애플이 null로 돌려준다고 문서에 있다)
    - `finishTransaction`을 앱이 직접 부른다. 요청 쪽의 `andDangerouslyFinishTransactionAutomatically`로 자동 끝내기를 끌 수 있다고 문서에 있다
    - iOS `getPendingTransactionsIOS`(끝내지 않은 거래), 안드로이드 `subscriptionOffers`의 `offerToken` 전달이 문서에 있다
    - 맨 React Native 앱에서 쓴다. Expo는 개발 빌드가 필요하다
  - `expo-iap`는 같은 개발자가 같은 OpenIAP 기반으로 만든, Expo 중심 라이브러리다. 문서가 Expo 설정 플러그인 중심이고 맨 React Native 지원 여부가 문서에서 확인되지 않아 기본으로 고르지 않았다. 호출 이름이 비슷해(`apple`/`google` 요청 구조, `finishTransaction`) 같은 어댑터에서 모듈만 바꿔 넣을 수 있을 가능성이 있으나 시험하지 않았다
- 어댑터는 라이브러리를 import하지 않고 모듈을 인자로 받는다(`createReactNativeIapAdapter(RNIap, { platform })`)
  - 타입 검사와 시험이 라이브러리 없이 돈다
  - `RnIapModule` 타입은 17.6.2의 실제 타입 정의를 보고 적었고, `example/`이 실제 모듈을 넘겨 `tsc`로 대조한다(CI). 다른 판에서 타입 오류가 나면 이 인터페이스를 고친다
- 옵션 `androidPackageName`: 구독 관리 열기(`deepLinkToSubscriptions`)에 넘길 패키지 이름. 타입 주석이 안드로이드에서 필수라 한다
- 옵션 `androidAccountField`는 없앴다. 타입으로 `google.obfuscatedAccountId`가 확정돼 그것만 싣는다

## Flutter판과 다른 점

옮기지 못한 것
- 앱이 앞으로 올 때의 처리(`AppLifecycleListener`)는 키트가 직접 듣지 않는다. 앱이 `service.onForeground()`를 부르거나 `IapProvider`의 `subscribeForeground`로 넘긴다(핵심에서 React Native를 가져오지 않기 위해)
- 원래 앱 쪽 코드(앱 말 확장, 화면)는 옮기지 않았다. Flutter판에도 없는 부분이다
- iOS 환불 신청 시트(원래 앱에만 있음)는 어댑터에 없다

일부러 다르게 한 것
- 전역 싱글톤(`IapKit.configure`, `IapService.instance`) 대신 `createIap(config)`가 돌려주는 객체를 쓴다. 시험과 계정 분리가 쉽다
- 상태 알림은 `ChangeNotifier` 대신 `subscribe`/`getSnapshot`(React `useSyncExternalStore`용). 필드를 직접 읽는 것도 된다
- 앱 시작 때 끝나지 않은 거래를 다시 내는 것을 iOS에서도 한다. Flutter판은 iOS 플러그인이 거래 스트림으로 다시 주는 것에 기대지만, react-native-iap이 그렇게 하는지 문서에서 확인하지 못했다. 같은 거래가 이벤트와 다시 내기로 겹쳐 가지 않게 막고, 서버는 같은 거래를 두 번 받아도 한 번만 지급한다
- 같은 거래를 동시에 두 번 내지 않는 장치(상품 ID + 증거 기준)가 새로 있다
- 어댑터 계약으로 바뀐 것: 플랫폼 분기는 `adapter.route`, 구글의 "확인 안 된 구매 조회"와 애플의 "끝내지 않은 거래 조회"는 둘 다 `getUnfinished()`
- 요금제: Flutter판은 스토어 상품 한 줄(구글은 제안마다 한 줄)을 요금제로 바꾼다. 여기서는 상품 하나에 제안 목록(`StoreOffer[]`)이 달려 있고 `iapPlansOf`가 요금제 여러 개로 펼친다. 가려내는 규칙(제안 ID 없음, 요금 단계 1개, 월·연)은 같다
- 취소·오류 이벤트에서 애플 거래를 끝내다 실패해도 뒤 처리를 이어 간다(Flutter판은 오류가 위로 올라가 뒤 처리가 빠진다)
- 날짜는 `YYYY-MM-DD`로 시작하는 문자열만 읽는다(JavaScript가 `"1"` 같은 것도 날짜로 읽기 때문)
- `iap_cap_full`/`iap_target_busy` 외의 의도 오류를 다시 던지는 Flutter판의 코드(`rethrow`)는 실제로 닿지 않는 길이라 같은 결과(시작 실패)로만 옮겼다
- 복원 중 `purchased`로 오는 구매도 복원으로 낸다. Flutter판은 `restored` 이벤트나 복원 중 표시로 가렸고, react-native-iap은 복원을 `purchased`로 주기 때문(문서 기준. 실기기 확인 전)
- 구글 `restore`는 라이브러리가 이벤트를 만들지 않아 어댑터가 `getAvailablePurchases` 결과를 `restored` 이벤트로 낸다

## 시험

```sh
cd react-native && npm test && npx tsc --noEmit
```

- 가짜 서버 호출(`api`)과 가짜 스토어(`test/helpers.ts`의 `FakeStore`)로 돈다. 스토어, 네트워크, 시계 대기는 쓰지 않는다(시계는 vitest 가짜 타이머)
- 옮긴 것: Flutter판 `iap_kit_test.dart`의 모든 항목
- 더한 것
  - 서버 응답별로 거래를 끝내는지(200, 409, 422 각 코드, 404, 429, 503, 202, 통신 실패)
  - 앱을 켤 때 끝나지 않은 거래 다시 내기(구글, 애플, 겹침 방지, 1분 제한)
  - 결제 의도(대상·수량, 기본 대상, 상한 도달, 다른 기기 결제 중, 의도 실패, 취소·실패 때 지우기, 결제 대기는 지우지 않기, 기기에 남긴 결제를 앱을 다시 켠 뒤 옛 거래에 붙이기)
  - 로그아웃·계정 전환 중 응답 버리기, 복원(대기, 서버에 내는 중 기다리기, 오류), 버튼 잠금 풀기 타이머(구글 30초, 애플 120초)
  - 요금제 가려내기, 오프라인 만료, 기기 사본, 어댑터의 호출 모양, 훅
- 어댑터 시험(vitest)은 가짜 모듈 기준이라 "정한 모양으로 호출했다"까지만 보인다. 실제 타입과의 대조는 `example/`의 `tsc`가 한다

## 확인된 것과 확인 안 된 것

확인된 것(시험으로)
- 핵심 로직의 규칙: 거래 끝내기 규칙, 다시 내기, 결제 의도, 복원, 잠금 풀기, 권한 사본, 고지, 요금제
- 서버 API 모양은 `docs/server.md`와 Flutter판 코드를 보고 맞췄다. 실제 서버와 붙여 보지 않았다

확인된 것(실제 `react-native-iap` 17.6.2 타입으로, `example/`의 `tsc`가 실제 모듈을 어댑터에 넘겨 통과)
- 구글 구매 요청의 계정 연결 값은 `request.google.obfuscatedAccountId`다. 안드로이드 접미사가 붙은 `obfuscatedAccountIdAndroid`는 구매 결과(`PurchaseAndroid`) 쪽 칸이다. 예전 어댑터는 두 이름을 모두 실었는데, 요청에 없는 이름이라 고쳤다
- 구독 `offerToken`의 위치: `request.google.subscriptionOffers: [{ sku, offerToken }]`. 맞다
- 상품 칸: `id`, `displayPrice`, `subscriptionOffers`(제안마다 `basePlanIdAndroid`, `offerTokenAndroid`, `pricingPhasesAndroid.pricingPhaseList[].billingPeriod/formattedPrice`). 예전 필드 `subscriptionOfferDetailsAndroid`는 17.x 타입에 없어 걷어 냈다
- 애플 구독 주기는 `subscriptionInfoIOS.subscriptionPeriod`가 아니라 `subscriptionPeriodUnitIOS`(`'day'|'week'|'month'|'year'|'empty'`, 소문자)와 `subscriptionPeriodNumberIOS`(문자열)다. 예전 어댑터는 이 값을 못 읽어 애플 구독 주기가 항상 비었다. 고쳤다
- 끝나지 않은 거래 목록: `getPendingTransactionsIOS(): Promise<PurchaseIOS[]>`(인자 없음). 안드로이드는 `getAvailablePurchases(options)`와 `PurchaseAndroid.isAcknowledgedAndroid`가 타입에 있다
- 결제창을 닫은 오류 코드: `ErrorCode.UserCancelled = 'user-cancelled'`(문자열 열거형)
- `purchaseToken`의 뜻: 타입 주석에 "iOS JWS, Android purchaseToken"
- `finishTransaction({ purchase, isConsumable })`(`isConsumable`은 null도 받음), `purchaseUpdatedListener`/`purchaseErrorListener`는 `remove()`를 가진 구독을 돌려준다, `showManageSubscriptionsIOS()`
- `deepLinkToSubscriptions({ skuAndroid, packageNameAndroid })`: 두 칸 모두 타입 주석이 "required on Android"라 한다. 예전 어댑터는 `skuAndroid`만 넘겼다. `androidPackageName` 옵션으로 `packageNameAndroid`를 넘길 수 있게 했다
- 17.x는 `restorePurchases()`(인자 없음)도 있다. 어댑터는 쓰지 않고 `getAvailablePurchases`로 복원한다(둘의 차이는 실기기 확인 필요)
- 안드로이드는 `finishTransaction`을 부르지 않고 서버가 확인(acknowledge)한다. 17.x 주석은 "Android purchases must be finalized within 3 days or Google auto-refunds"라고 한다. 서버가 확인하는 한 같은 효과지만, 서버가 느리거나 실패하면 이 기한 안에 다시 내야 한다(키트가 다시 낸다)

실제 번들러·기기로 확인된 것(`example/`)
- Metro(RN 0.89.0)가 `main`이 `.ts`인 패키지를 읽는다. android·ios 번들 모두 만들어진다(단, 앱 밖 폴더 링크는 `watchFolders` 필요)
- Android 디버그 빌드(`./gradlew assembleDebug`) 성공. 에뮬레이터(Google Play 이미지)에 설치하면 앱이 뜨고 logcat에 크래시가 없다
- 어댑터의 `isAvailable()`이 에뮬레이터에서 true를 돌려주고, 서버가 없을 때 통신 실패는 오류 처리로 떨어진다
- 구매 복원 버튼이 실제 `getAvailablePurchases`를 불러 빈 목록을 받는다(상품 조회·결제는 Play 등록이 없어 해 보지 않았다). 자세한 것은 `example/README.md`

확인 안 된 것: **스토어와 실제로 주고받는 동작을 실기기에서 돌려 본 적이 없다.** 타입으로는 모양까지만 확정되고, 아래는 값이 실제로 그렇게 오는지 실기기·실제 스토어가 있어야 안다
- 구글 기본 요금제(제안 없음)의 `SubscriptionOffer.id` 값. 타입에는 offerId 칸이 없고 `id`만 있다(주석: 안드로이드는 Play 제안의 offerId). 어댑터는 `id`가 비거나 요금제 ID와 같으면 기본 요금제, 아니면 제안으로 보는 추정을 쓴다. 틀리면 할인·체험 제안이 요금제로 잘못 보이거나 그 반대가 된다
- `getPendingTransactionsIOS`가 StoreKit 2의 끝나지 않은 거래와 같은 목록인지, 그 거래의 `purchaseToken`이 실제로 JWS인지
- 안드로이드 "확인되지 않은 구매"를 `isAcknowledgedAndroid`로 가리는 것이 맞는지, `getAvailablePurchases`가 확인 안 된 구매를 주는지
- 결제창을 닫을 때 `purchaseErrorListener`로 실제로 `user-cancelled`가 오는지(iOS, Android 각각)
- `alsoPublishToEventListenerIOS`로 복원이 구매 이벤트로 오는지, `restorePurchases()`와 어떻게 다른지
- 안드로이드 구독 관리 열기가 `skuAndroid`와 `packageNameAndroid`로 실제로 열리는지
- 같은 상품에 끝내지 않은 거래가 있을 때 새 결제가 막히는지, 막힌다면 어떤 오류인지(어댑터는 미리 목록을 보고 `StoreUnfinishedExistsError`를 던진다)
- 앱 시작 때 iOS 끝나지 않은 거래를 라이브러리가 이벤트로도 다시 주는지(겹치면 키트가 한 번만 낸다)
- 상품 조회 성공 경로(Play에 등록된 앱이 필요), 결제 화면, 스토어 샌드박스 결제, 서버와의 통합, iOS 시뮬레이터·기기 빌드
