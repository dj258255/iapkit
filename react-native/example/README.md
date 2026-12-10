# iapkit-react-native 예제 앱

맨 React Native 0.89.0 앱(Expo 아님). 패키지(`../`)를 `file:..`로 연결하고 실제 `react-native-iap` 17.6.2를 쓴다. 화면 하나: 서버 주소, 스토어 연결 상태, 권한, 상품 목록 불러오기, 구매, 복원, 최근 오류.

- 실제 결제는 하지 않는다. 앱 ID는 `com.example.iapkit`(Play에 등록되지 않음)이라 상품 조회는 실패하는 것이 정상이다

## 켜는 법

```sh
cd react-native/example
npm ci
npx tsc --noEmit                      # 실제 react-native-iap 타입으로 어댑터 대조
npx react-native bundle --platform android --dev false --entry-file index.js --bundle-output /tmp/android.bundle
npx react-native bundle --platform ios --dev false --entry-file index.js --bundle-output /tmp/ios.bundle
cd android && ./gradlew assembleDebug  # JDK 17, Android SDK, NDK 28.2 필요. 빌드 두 개를 동시에 돌리지 않는다
npx react-native start                 # 다른 터미널에서. 에뮬레이터는 adb reverse tcp:8081 tcp:8081
adb install -r android/app/build/outputs/apk/debug/app-debug.apk
adb shell am start -n com.example.iapkit/.MainActivity
```

- 서버 주소 기본값: 안드로이드 `http://10.0.2.2:8080`(에뮬레이터에서 본 호스트), iOS `http://localhost:8080`. 화면에서 바꿀 수 있다
- 서버: 저장소 맨 위 `example/`의 Go 서버를 `EXAMPLE_FAKE=1`로 켠다(PostgreSQL 필요). 로그인은 `X-User: 7` 헤더. 이 앱은 서버 없이도 켜지고, 서버가 없으면 "최근 오류"에 통신 실패가 뜬다
- `metro.config.js`: 패키지가 앱 폴더 밖이라 `watchFolders`로 상위 폴더를 감시하고, 상위 `node_modules`는 막는다

## 확인된 것 (2026-12-10, macOS, Android 에뮬레이터 arm64)

- `tsc --noEmit`: 통과. `import * as RNIap`를 어댑터에 그대로 넘긴다(처음에는 타입 불일치로 실패했고 어댑터를 고쳤다)
- Metro 번들: android, ios 모두 생성(패키지 `main`이 `.ts`인 채로)
- `./gradlew assembleDebug`: 성공(약 2분 반). 디버그 APK 약 90MB
- 에뮬레이터 설치·기동: 앱이 뜬다. `adb logcat`에 `FATAL EXCEPTION`, `AndroidRuntime` 오류 없음
- 스토어 연결: 어댑터의 `isAvailable()`(`initConnection`)이 이 에뮬레이터(Google Play 이미지)에서 true를 돌려줬다. 화면에 "연결됨"
- 서버가 없을 때: `GET /iap/me` 통신 실패가 오류 처리로 떨어져 "최근 오류"에 표시되고 앱은 살아 있다
- "구매 복원": 실제 `getAvailablePurchases`가 불려 빈 목록을 받고 "복원할 구매가 없어요."가 나온다
- 스크린샷: [`docs/android-emulator.png`](docs/android-emulator.png), [`docs/android-emulator-restore.png`](docs/android-emulator-restore.png)

## 확인 안 된 것

- 상품 조회 성공 경로(Play에 등록된 앱과 상품이 필요). 이 화면의 상품 목록은 서버의 `/iap/me`에서 오는데 서버를 붙여 보지 않았다
- 결제창, 구매·취소·오류 이벤트, 샌드박스 결제, 거래 끝내기, 구독 관리 열기
- iOS 시뮬레이터·기기 빌드(번들까지만 확인)
- 서버와의 통합(가짜 스토어 서버에 구매 증거를 내는 흐름)
- 나머지 "실기기 필요" 목록은 [`../README.md`](../README.md)의 "확인 안 된 것"
