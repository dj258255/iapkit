# 앱 쪽 패키지 규칙

앱 쪽 패키지(`flutter/lib/src`, `react-native/src`)가 따르는 규칙. 서버 쪽 규칙은 [`spec.md`](spec.md).

- 이 문서는 두 패키지의 코드를 읽고 적었다. 실행해서 확인한 것이 아니다
- 두 구현이 다른 곳은 각 절의 "차이"와 [10장](#10-두-구현의-차이)에 따로 적었다
- 근거 파일: Flutter `kit.dart`, `service.dart`, `entitlements.dart`, `notices.dart`, `plan.dart` / RN `kit.ts`, `service.ts`, `entitlements.ts`, `notices.ts`, `plan.ts`, `store.ts`, `adapters/reactNativeIap.ts`
- 표기: Flutter 이름 / RN 이름이 다르면 `a` / `b`로 적는다

## 1. 앱이 키트에 넣는 것

| 항목 | 뜻 |
|---|---|
| `enabled` | 결제를 켠 빌드인지. 꺼져 있으면 키트는 아무 일도 하지 않는다(스토어 플러그인도 만들지 않는다) |
| `api` | 서버 호출 함수 `(method, path, body?)`. 성공하면 JSON 본문(본문이 없거나 `202`면 `null`), 실패하면 `IapApiError(status, code, message)`를 던진다. 로그인하지 않았거나 서버가 없는 빌드면 `IapSignedOut`을 던진다(Flutter만 정의) |
| `storage` | 기기 저장소(문자열 키·값: `get`, `set`, `remove`). 설정 전에는 메모리에 둔다(Flutter). RN은 필수 |
| `messages` | 앱이 바꿀 문구. 없는 키는 기본 문구(`defaultMessages`). 그것도 없으면 키 문자열 |
| `defaultTarget` | 대상을 정하지 않고 한 번 사는 상품을 살 때 쓸 대상. 대상이 없는 앱은 빈 값 |
| `store` | RN만: 스토어 어댑터를 만드는 함수. 쓸 때 처음 만든다 |

- 서버가 문구를 주는 오류(`iap_cap_full`, `iap_target_busy` 등)는 서버가 준 `message`를 그대로 보인다
- 앱은 `code`와 `status`로 분기한다. `message`로 분기하지 않는다

## 2. 구매 흐름

1. 서버에서 상태를 받는다: `GET /iap/me` (`refresh`)
2. 한 번 사는 상품이면 결제 의도를 남긴다: `POST /iap/intent` (3장)
3. 스토어 결제창을 띄운다. 스토어에 계정 연결 값을 넘긴다(5장)
4. 스토어가 구매 결과를 준다(구매 스트림 / 이벤트)
5. 구매 증거를 서버에 낸다: `POST /iap/purchases` (6장)
6. 서버 응답을 보고 거래를 끝낼지 정한다(7장)

- 지급 근거는 서버가 스토어에 다시 물어 받은 답이다. 앱은 증거를 전달만 한다
- 거래를 끝내는 것은 서버 응답을 받은 뒤다. 안드로이드의 확인(acknowledge, consume)은 서버가 한다. 앱은 거래를 끝내거나 확인하지 않는다(서버가 거절한 구매를 앱이 확인해 버리지 않게)
- 구매 증거: 애플은 스토어가 서명한 거래(StoreKit 2의 JWS), 구글은 구매 토큰
- 구독은 `POST /iap/intent`를 부르지 않는다. 한 번 사는 상품만 부른다
- 시작 조건: 한 번 사는 상품이 아닌데 계정 연결 값이 비었거나, 스토어 상품 정보(`details`)가 없으면 결제를 시작하지 않고 `start_failed` 문구를 알린 뒤 상태를 다시 받는다

## 3. 구매 의도와 대상

한 번 사는 상품(`kind != 'subscription'`)만 해당한다.

| 단계 | 규칙 |
|---|---|
| 대상 | `buy`에 준 `target`, 없으면 `defaultTarget()` |
| 의도 남기기 | `POST /iap/intent {target?, units}`. `target`이 빈 값이면 키를 보내지 않는다. `units`는 상품의 `units` |
| 응답에서 쓰는 값 | `token`(스토어에 넘길 계정 연결 값), `reservation`(의도 번호, 없을 수 있음) |
| 상한 | `409 iap_cap_full`: 결제창을 띄우지 않는다. 상태를 다시 받고(`refresh`) 서버 문구를 보이며 결과를 `rejected`로 끝낸다 |
| 다른 기기가 결제 중 | `409 iap_target_busy`: 결제창을 띄우지 않는다. 서버 문구를 보이며 `retryLater`로 끝낸다 |
| 그 밖의 의도 실패 | `null`로 받는다. 받은 계정 연결 값이 없으면 `entitlements`에 있는 값을 쓰고, 그것도 없으면 시작 실패(`start_failed`) |
| 기기에 남기기 | 결제창을 띄우기 전에 `iap-buying:v1` 키에 `{"product", "target", "reservation"}` JSON을 남긴다(앱이 결제 중 꺼져도 다시 켰을 때 그 거래에 붙이려고) |

### 3.1 의도를 지우는 때

- `POST /iap/intent/release {reservation}`: 지금 결제가 취소되거나 오류로 끝나거나 결제창을 띄우지 못했을 때. 실패해도 넘어간다(서버의 `Hold`, `Keep` 시간이 지나면 풀린다)
- 결제 대기(`pending`)에는 지우지 않는다. 앱을 닫아도 서버가 스토어 알림과 의도를 맞춰 대상을 찾는다
- 지우는 것도 지금 결제의 것일 때만이다. 다른 상품의 옛 취소·오류 이벤트가 지금 결제의 의도를 지우지 않게 한다
- 서버가 제출을 처리하면 의도는 서버가 지운다. 앱은 `_reservation`, `_buying`만 비운다

### 3.2 구매를 낼 때 붙이는 대상과 의도 번호

`POST /iap/purchases`를 낼 때:

1. 낸 거래의 상품이 지금 결제 중인 상품(`_buying`)이면 지금의 `target`, `reservation`
2. 아니면 기기에 남긴 `iap-buying:v1`의 `product`가 이 상품이면 거기 적힌 `target`, `reservation`(`saved`)
3. 둘 다 없으면 대상 없음. 이때 `defaultTarget()`을 쓴다
4. `target`이 빈 값이면 키를 보내지 않고, `reservation`이 없으면 키를 보내지 않는다

- 성공 응답을 받으면: 지금 결제의 것이면 `reservation`, `buying`을 비운다. 지금 결제이거나 기기에 남긴 것을 썼으면 `iap-buying:v1`을 지운다
- 결제가 취소·실패하면 `iap-buying:v1`도 지운다. 남겨 두면 뒤에 같은 상품의 옛 거래에 이번 대상이 붙는다
- 서버의 대상 정하기 규칙은 [`spec.md` 8.6](spec.md#86-대상-정하기)

## 4. 앱이 가진 상태

| 이름 | 뜻 |
|---|---|
| `busy` | 결제 또는 복원이 진행 중. 버튼을 잠근다(연타, 결제 중 계정 전환을 막는다). 새 작업을 시작하면 이전 결과(`lastResult`, `lastMessage`)를 비운다 |
| `loading` | 스토어에서 상품과 가격을 받는 중 |
| `synced` | 이번 실행에서 서버 상태를 받았는지(기기에 남긴 지난번 값이 아니라) |
| `lastResult` | `granted`, `already`, `inactive`, `pending`, `rejected`, `retryLater` |
| `lastMessage` | 사용자에게 보일 말 |
| `details` | 스토어가 준 상품(가격 문자열 포함). 키는 상품 ID |
| `plans` | 살 수 있는 구독 요금제. 결제 주기 순(월간이 연간보다 먼저) |
| 계정 세대(`_epoch`, `epoch`) | 로그아웃·계정 전환(`reset`)마다 1 오른다. 비동기 일은 시작할 때 값을 잡아 두고, 끝났을 때 값이 다르면 앞 계정의 응답을 지금 계정에 넣지 않는다 |

### 4.1 계정이 바뀔 때(`reset`)

- 세대를 올리고 `loading`, `synced`, `details`, `plans`, `busy`, 결과, 지금 결제(`buying`, `target`, `reservation`), 마지막 다시 내기 시각, 잠금 타이머, `sheetUp`을 비운다. `iap-buying:v1`도 지운다
- `synced`를 비우는 이유(코드 주석): 남아 있으면 새 계정의 상태를 받기 전에 비워진 수량(0)으로 앱이 산 것을 닫는 일이 돈다
- 스토어 듣기는 그대로 둔다(앱 실행당 한 번)
- 앞 계정의 응답이 늦게 와도 세대가 달라 버린다. 이 규칙이 적용된 곳: `refresh`, 의도 받기, 구매 제출 응답, 복원 기다림, 다시 내기 반복, 잠금 타이머
- 서버가 앞 계정으로 처리를 마친 제출 응답이 계정이 바뀐 뒤에 오면 거래는 끝낸다(`finish=true`)고 알리되 결과는 지금 계정에 넣지 않는다
- 권한 사본은 `EntitlementStore.clear()`가 비운다(`reset`과 따로 부른다)

### 4.2 시작(`start`)

- 스토어 듣기는 앱 실행당 한 번이고, 상태 받기는 계정마다 한다
- 순서: 스토어 듣기 시작(처음만) → 기기 사본 읽기(`restore`) → `refresh` → 끝나지 않은 거래 다시 내기(8장)
- Flutter만: 앱 생명주기 감시를 처음 한 번 건다. RN은 앱이 앞으로 올 때 `onForeground()`를 부른다

### 4.3 버튼 잠금 해제 타이머

- 결제창에서 앱이 앞으로 돌아왔는데 `busy`이면 타이머를 건다. 시간 안에 스토어 결과가 오지 않으면 잠금을 푼다
  - 시간: 애플 120초, 구글 30초(RN은 `busyTimeoutMs`로 바꿀 수 있다)
  - 애플이 긴 이유(코드 주석): 한 번 사는 상품은 버튼이 풀리면 두 번째 결제가 그대로 들어간다. 구글은 "이미 가진 상품"으로 막는다. 은행 인증 앱을 다녀오는 결제가 30초를 넘길 수 있다
- 풀지 않는 때: 서버에 내는 중, 복원 중, 결제창을 띄우기 전(의도를 남기는 중)
- 풀 때 구글은 먼저 구글에 직접 묻는다(`force` 다시 내기). 결제가 됐으면 서버에 낸다. 결과는 `retryLater`와 `no_result` 문구(다시 내서 보냈으면 `unfinished_cleared` 또는 `unfinished_left`)
- 풀어도 지금 결제의 대상과 의도 번호는 지우지 않는다. 늦게 온 결제 결과가 그 대상으로 들어가야 한다

## 5. 계정 연결 값을 스토어에 넘기기

- 값: 서버가 유저마다 발급한 UUID. `GET /iap/me`의 `accountToken` 또는 `POST /iap/intent`의 `token`
- 한 번 사는 상품: `POST /iap/intent`가 준 `token`(없으면 실패 처리). 구독: `GET /iap/me`의 `accountToken`
- 넘기는 곳
  - 애플: `appAccountToken`. UUID 모양이어야 하고 아니면 애플이 `null`로 돌려준다(RN 어댑터 주석, 문서에서 확인했다고 적혀 있다)
  - 구글: `obfuscatedAccountId`
  - Flutter: `PurchaseParam(applicationUserName: account)` 하나로 넘긴다. 플러그인이 플랫폼에 맞게 쓴다
  - RN 어댑터: 애플은 `apple.appAccountToken`, 구글은 옵션 `androidAccountField`(`obfuscatedAccountId`, `obfuscatedAccountIdAndroid`, 기본 `both`로 둘 다)
- 서버가 이 값으로 누구의 구매인지 본다. 대상은 스토어 값에 싣지 않는다(서버가 결제 의도로 찾는다)
- 구매 복원에도 계정 연결 값을 넘긴다(9장)

## 6. 구매 제출(`POST /iap/purchases`)

- 요청: `{route, productId, proof, restore, target?, reservation?}`
  - `route`: Flutter는 `iapRoute`(플랫폼에 따라 `apple`/`google`), RN은 어댑터의 `route`
  - `proof`가 빈 값이면 서버를 부르지 않고 `retryLater`, 끝내지 않음, `submit_failed`
  - `restore`: 복원 중이거나 스토어가 복원 거래(`restored`)로 알렸을 때 `true`. 끝나지 않은 거래를 다시 낼 때는 늘 `false`(다른 계정의 구독을 이 계정으로 옮기지 않게)
- 응답과 결과

| 서버 응답 | 앱 결과 | 끝냄 | 문구 |
|---|---|---|---|
| `202` 또는 본문이 JSON 객체가 아님 | `pending` | 안 끝냄 | `checking` |
| `200`, `overCap: true` | `granted` | 끝냄 | `over_cap` |
| `200`, `status: already` | `already` | 끝냄 | 복원이면 `restored` |
| `200`, `status: inactive` | `inactive` | 끝냄 | `expired` |
| 그 밖의 `200`(`granted`) | `granted` | 끝냄 | 복원이면 `restored` |
| `IapApiError`, 끝내도 됨 | `rejected` | 끝냄 | 서버의 `message` |
| `IapApiError`, 끝내면 안 됨 | `retryLater` | 안 끝냄 | 서버의 `message` |
| 그 밖의 실패(통신 등) | `retryLater` | 안 끝냄 | `submit_failed` |

- `200`이면 응답을 권한 사본에 반영한다(`apply`). 응답에는 `entitlements`, `unitsByTarget`, `capPerTarget`, `subscription`이 들어 있다([spec.md 3.4](spec.md#34-post-iappurchases))
- 안드로이드: 끝내지 않은 채 끝난 제출(`retryLater`, `pending`)이 있으면 "못 낸 구매"로 표시하고, 앱이 켜져 있는 동안 다시 낸다. 구매 스트림은 같은 구매를 다시 주지 않고, 구글은 3일(시험 구매 3분) 안에 확인되지 않으면 환불하기 때문이다
  - 앞으로 올 때(`onResume`, `onForeground`): 못 낸 구매가 있으면 1분 제한 없이 바로 다시 낸다. 이미 내는 중이면 겹치지 않는다. iOS는 거래가 스트림으로 다시 오므로 하지 않는다
  - 백오프: 실패 뒤 15, 30, 60, 120, 240초(5번)로 다시 낸다. 연결 복구 이벤트를 받는 새 의존성을 넣지 않으려고 시간으로 두드린다. 다 쓰면 다음 앞으로 올 때나 실행 때 본다. `reset`은 표시와 타이머를 지운다
- 제출 중 계정이 바뀌면: 응답은 반영하지 않고 `retryLater`, 끝냄, 문구 없음

## 7. 거래를 끝낼지

`iapShouldFinish(status, code)` (Dart는 이름 있는 인자 `status:`, `code:`)

```
status == 200                                             -> 끝낸다
code in (iap_bad_proof, iap_target_missing, iap_unknown_product) -> 끝내지 않는다
status == 409 또는 422                                    -> 끝낸다
그 밖                                                     -> 끝내지 않는다
```

| 응답 | 끝냄 | 이유(코드 주석) |
|---|---|---|
| 200 | 끝냄 | 지급했거나 전에 지급함 |
| 409, 422(아래 세 코드 제외) | 끝냄 | 환불됐거나 다른 계정·다른 앱의 구매. 다시 내도 결과가 같다. 다른 계정이 결제한 상품은 서버가 결제한 계정에 넣은 뒤 409를 준다 |
| `iap_bad_proof` | 안 끝냄 | 서버 쪽 문제일 수 있어 구매를 버리지 않는다 |
| `iap_target_missing` | 안 끝냄 | 서버가 소비하지 않았다. 대상을 붙여 다시 낼 수 있다 |
| `iap_unknown_product` | 안 끝냄 | 설정 문제라 고친 뒤 다시 낸다 |
| 404(`iap_purchase_not_found`) | 안 끝냄 | 스토어에 아직 없다 |
| 202, 429, 503, 통신 실패 | 안 끝냄 | 다시 낼 수 있어야 한다 |

- 서버 쪽 오류 목록은 [spec.md 4장](spec.md#4-오류-코드)
- 애플만 앱이 거래를 끝낸다(`finishTransaction` / `completePurchase`). 구매 이벤트가 오고, 끝내도 된다는 답이 왔고, 거래가 끝낼 것이 있을 때(`pendingCompletePurchase` / `needsFinish`)만 부른다
- 취소·오류 이벤트: 애플은 끝낼 것이 있으면 앱이 끝낸다(끝내기가 실패해도 뒤 처리를 이어 간다: RN). 서버를 부르지 않는다
- 안드로이드는 앱이 끝내지 않는다

## 8. 끝나지 않은 거래를 다시 내기

### 8.1 안드로이드(구글)

- 이유(코드 주석): 구매 스트림은 앱이 떠 있을 때만 온다. 제출이 실패한 채 앱이 꺼지면 다시 오지 않는다. 3일 안에 서버가 확인하지 않으면 구글이 환불한다
- 때: 앱을 켤 때(`start`), 앱이 앞으로 올 때(이 규칙은 `busy`가 아닐 때만), 결제가 "이미 가진 상품"으로 실패했을 때, 결제창을 닫은 뒤 결과가 안 와서 잠금을 풀 때
- 대상: 스토어의 구매 목록에서 결제됐고 확인되지 않은 것(Flutter: `status == purchased && !isAcknowledged`. RN: `purchaseState == 'purchased' && isAcknowledgedAndroid != true`)
- 한 번 낸 뒤 1분 안에는 다시 하지 않는다(`force`이면 건너뜀). RN은 `resubmitMinIntervalMs`로 바꿀 수 있다
- 낼 때 `restore=false`
- 결과로 두 수를 센다: `sent`(서버에 낸 수), `left`(그중 서버가 끝내도 된다고 답하지 않은 수)
- 내는 동안 `submitting`을 올려 복원과 잠금 타이머가 기다리게 한다
- 도중에 계정이 바뀌면 멈춘다. 앞 계정의 구매를 새 계정으로 내지 않는다
- 스토어에 닿지 못하면 조용히 끝낸다. 다음 실행에 다시 본다
- 실패한 결제(오류 이벤트)에서 부를 때는 `restoring`이 아닐 때만 한다

### 8.2 애플

- iOS는 끝내지 않은 거래를 스토어가 앱을 켤 때 다시 준다. Flutter는 이것을 구매 스트림으로 받아 그대로 처리한다
- 같은 상품에 끝내지 않은 거래가 있으면 스토어가 새 결제를 받지 않는다. 이때(Flutter `storekit_duplicate_product_object` 오류, RN `StoreUnfinishedExistsError`):
  1. 지금 결제의 의도를 지우고 대상을 비운다
  2. 끝나지 않은 거래 전부를 서버에 `restore=false`로 다시 낸다
  3. 끝내도 된다고 답한 것만 끝낸다. 하나라도 남았으면 `cleared=false`
  4. 결과 `retryLater`, 문구는 `unfinished_cleared`(전부 끝남) 또는 `unfinished_left`
- RN: 시작할 때마다(계정마다) 이 다시 내기를 한 번 한다. 그 외에는 Flutter와 같다

## 9. 구매 복원

- 앱이 `restorePurchases`를 부르면: `busy` 중이면 아무것도 하지 않는다. 아니면 `busy`로 만들고 `restoring`을 켠다
- 스토어에 복원을 요청한다(계정 연결 값을 넘긴다. Flutter: `restorePurchases(applicationUserName)`)
- 복원할 것이 없으면 스토어가 아무것도 보내지 않는다. 그래서 3초 기다린다(RN은 `restoreWaitMs`)
- 서버에 내는 중이면(`submitting > 0`) 끝날 때까지 기다린다. 0.5초마다 최대 60번(30초). 먼저 "복원할 것이 없어요"가 보이지 않게
- 끝날 때: 아직 `busy`이고 세대가 같으면 마지막 결과(`lastResult`, 없으면 `inactive`)와 마지막 문구(없으면 `nothing_to_restore`)로 끝낸다. 복원 중 오류는 `retryLater`, `restore_failed`
- 복원으로 받은 거래는 `restore=true`로 낸다. 서버는 다른 계정에 있던 구독을 이 계정으로 옮긴다([spec.md 8.3](spec.md#83-구독-제출))
- 한 번 사는 상품은 복원으로 계정을 옮기지 않는다(서버 규칙)

## 10. 두 구현의 차이

코드를 읽어 견준 것이다. 실행해서 확인하지 못했다.

| # | 항목 | Flutter | React Native |
|---|---|---|---|
| 1 | 스토어 연결 | `in_app_purchase` 플러그인을 직접 쓴다 | 어댑터 인터페이스(`StoreAdapter`)를 거친다. 기본 어댑터는 `react-native-iap`(14.7 이상) 용이다. 라이브러리를 import하지 않고 모듈을 넘겨 받는다 |
| 2 | 실기기 검증 | 코드 주석에 없음(이 저장소의 상태는 README의 "현재 상태") | 어댑터 파일 머리말이 "실기기에서 돌려 본 적이 없다"고 적었고, 확정하지 못한 호출 곳곳에 "실기기에서 확인 필요" 표시가 있다 |
| 3 | 애플의 끝나지 않은 거래 | 스트림으로 앱을 켤 때 스토어가 다시 준다. 앱이 직접 꺼내는 것은 새 결제가 중복 오류로 막혔을 때만 | `start`마다 어댑터에서 꺼내 다시 낸다(`resubmitApple`). 중복 오류가 났을 때도 같은 함수 |
| 4 | 같은 거래의 동시 제출 | 막지 않는다 | `inflight` 집합(키: 상품 ID + 증거)으로 같은 거래를 동시에 두 번 내지 않는다. 겹치면 뒤의 것은 처리하지 않고 건너뛴다(결과 없음) |
| 5 | 애플 취소·오류 이벤트에서 끝내기 | 플러그인이 알려 주는 `pendingCompletePurchase`가 참이면 끝낸다 | 어댑터가 오류 이벤트에 `needsFinish=false`를 넣는다(구매 정보가 없다). 그래서 오류·취소 이벤트로는 끝내지 않는다. 다음 `start`의 다시 내기가 처리한다 |
| 6 | 안드로이드 복원 | 플러그인이 복원 구매를 `restored` 상태로 준다 | `getAvailablePurchases`로 목록을 받고 어댑터가 `restored` 이벤트를 직접 만들어 낸다 |
| 7 | 앱이 앞으로 올 때 | `AppLifecycleListener`(`onResume`)를 키트가 건다 | 앱이 `onForeground()`를 불러야 한다(AppState `active`) |
| 8 | 계정 연결 값 넘기기 | `applicationUserName` 하나 | 애플 `appAccountToken`, 구글은 옵션으로 칸 이름을 고른다(문서가 버전마다 달라 기본은 둘 다). 구독의 제안 토큰도 어댑터가 싣는다 |
| 9 | 서버 호출 로그아웃 | `IapSignedOut` 예외를 정의한다. 알림함이 `null`을 돌려 앱이 기기 기준으로 알릴 수 있다 | `IapSignedOut`이 없다 |
| 10 | 상태 보관 | `ChangeNotifier`(싱글턴) | `Observable`(클래스 인스턴스를 앱이 만든다), `react.ts`에 React 연결 |
| 11 | 구독 요금제 | `iapPlanOf(ProductDetails)` | `iapPlansOf(StoreProduct)`: 한 상품에서 요금제 여러 개를 만든다 |
| 12 | 안드로이드 구독 변경(구독 갈아타기) | 이 문서 범위에서 확인하지 못했다 | 확인하지 못했다 |

## 11. 권한 사본(`EntitlementStore`)

서버(`GET /iap/me`)가 기준이고 앱의 값은 사본이다. 서버에 닿지 못해도 지난번 값을 보여 주려고 기기에 남긴다.

### 11.1 저장

- 키 `iap-status:v2`에 JSON 한 개: `entitlements`, `unitsByTarget`, `capPerTarget`, (있으면) `subscription`, `seller`
- 저장하지 않는 것: `accountToken`, `products`, `routes`, `unreadNotices`(서버에서 매번 받는다)
- 저장 실패는 무시한다. 읽은 사본이 깨졌으면 무시하고 서버 값으로 다시 채운다

### 11.2 반영(`apply`)

- 서버 응답(`/iap/me`, `/iap/purchases` 제출 응답)을 반영한다. 응답에 없는 칸은 그대로 둔다. `subscription` 키가 있으면(값이 `null`이어도) 덮어쓴다
- `entitlements`: 문자열만
- `unitsByTarget`: 0보다 큰 값만. RN은 정수로 자른다
- `seller`: 값을 다듬은 뒤 비지 않은 칸만
- 서버가 칸을 주지 않으면(예: 제출 응답에 `products`가 없음) 그 칸은 그대로 둔다

### 11.3 오프라인에서 믿는 범위(`iapCachedEntitlementsValid`)

- 권한은 구독에서만 온다
- 구독 정보가 없는 사본은 그대로 둔다(서버에 닿으면 고쳐진다)
- 있으면: 만료 시각(유예 중이면 유예 끝)까지만 믿는다. 유예 끝(`graceUntil`)이 만료 시각보다 늦을 때만 유예 끝을 쓴다
- 서버에 닿지 못할 때(`refresh` 실패)와 사본을 읽은 직후 `expireIfStale`을 부른다. 권한이 비어 있지 않고 위 기준을 넘었으면 권한을 비운다
- 서버에 닿으면 서버 값이 맞다. 기기 시계가 틀린 사람이 돈 낸 기능을 잃지 않게 이때는 기기 시계를 보지 않는다
- 날짜는 스토어가 준 값을 그대로 쓰고 앱에서 더하지 않는다

### 11.4 구독 상태 문구(`statusLabel`)

| 조건 | 문구 키 |
|---|---|
| `active`가 아니고 `billingRetry` | `status_check_payment` |
| `active`가 아님 | `status_inactive` |
| `graceUntil`이 있고 `expiresAt`보다 늦음 | `status_check_payment` |
| 자동 갱신 켜짐 | `status_active` |
| 자동 갱신 꺼짐 | `status_canceling` |

`nextProductId`가 있으면 다음 결제일(`expiresAt`)부터 그 상품으로 바뀐다(애플 요금제 변경 예약). 상태 문구는 그대로이고, 바뀐다는 안내는 앱이 상품 이름으로 쓴다

### 11.5 지우기(`clear`)

- 로그아웃·계정 전환 때. 권한, 수량, 구독, 계정 연결 값, 안 읽은 고지, 상품 목록, `loaded`를 비우고 `iap-status:v2`를 지운다

## 12. 알림함과 구매 내역

- `GET /iap/notices`: 서버의 알림함. 로그인하지 않았거나 서버가 없는 빌드(`IapSignedOut`)이거나 알림함이 없는 예전 서버(`404`)이면 `null`을 돌려준다. 앱은 기기 기준으로 알릴 수 있다. 그 밖의 실패는 `IapNoticesUnavailable`을 던진다. 이때는 아무것도 띄우지 않고 다음에 다시 본다(기기 기준으로 대신 띄우면 다음 실행에 같은 일이 알림함에서 안 읽음으로 다시 떠서 두 번 보인다)
- `POST /iap/notices/read`: `{ids}` 또는 `{all:true}`. 응답의 `unread`를 안 읽은 수에 반영한다. 실패해도 넘어간다
- 앱을 열었을 때 창으로 띄우는 고지: 안 읽은 중요한 것 가운데 가장 새것 하나. 한 번에 여러 창을 쌓지 않는다
  - 중요한 종류: `payment_failed`, `billing_retry`, `expired`, `subscription_refunded`, `product_refunded`, `product_over_cap`
  - 띄운 것만 읽음으로 하고 나머지는 알림함에 안 읽음으로 둔다
  - 닫은 고지는 다시 띄우지 않는다(전자상거래법 다크패턴 규제)
  - 글이 없는 고지(앱이 모르는 종류, 값이 빠진 것)는 고르지 않는다(`known` 함수로 거름)
- `GET /iap/purchases`: 구매 내역. 날짜는 스토어가 준 시각 그대로, 금액은 서버가 가진 줄에만 있다. 금액 표기는 통화 코드와 함께 그대로 보이고 환율·세금 계산을 하지 않는다. `priceMilli`는 통화 1단위 = 1000인 정수라 3자리마다 쉼표를 넣고, 소수 자리는 0이 아닌 끝자리까지 보인다
- 연 구독 갱신 전 기기 알림(`renewalReminderAt`): 대상은 연 구독, 이용 중, 자동 갱신 켜짐, 결제 실패 유예가 아님. 만료 14일 전(`iapRenewalNoticeDays`, 서버 `IAP_RENEWAL_NOTICE_DAYS` 기본값과 같음) 오전 10시(기기 시각). 월 구독은 알리지 않는다. 결제일까지 하루도 안 남으면 알려도 해지할 틈이 없어 걸지 않는다. 알림을 거는 일(플러그인, 권한)은 앱이 한다

## 13. 확인하지 못한 것

- 이 문서의 모든 항목은 코드를 읽어 적었다. 두 패키지의 시험은 이번에 돌리지 않았다
- RN 어댑터가 쓰는 `react-native-iap`의 실제 동작. 어댑터 머리말이 실기기에서 확인하지 못했다고 적고 있다
- Flutter 패키지가 실제 스토어에서 어떻게 도는지. README의 "현재 상태"에 적힌 시험 결과는 이 저장소만으로 확인하지 못했다
- 10장 12번(구독 갈아타기)은 다루지 않았다
