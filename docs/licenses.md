# 의존성 라이선스

이 저장소는 Apache License 2.0이다([`LICENSE`](../LICENSE)). 직접 의존하는 것의 라이선스가 Apache-2.0 아래로 배포하는 데 걸림이 없는지 적었다.

- 확인한 날: 2026-12-10
- 확인 방법
  - Go: 모듈 캐시에 받은 `go.mod`의 판(`go.mod`에 적힌 판)의 `LICENSE` 파일을 읽었다
  - Flutter: 패키지 캐시에 받은 판의 `LICENSE`를 읽었다
  - Java: Maven Central의 `.pom`의 `<license>` 항목을 읽었다. 항목이 없으면 저장소의 `LICENSE`를 읽었다
  - React Native: 설치한 패키지의 `package.json`의 `license`를 읽었다. `react-native-iap`은 npm 레지스트리 정보를 읽었다
- 직접 의존만 적었다. 간접 의존(Go `go.mod`의 `// indirect`, Gradle·npm·pub의 하위 의존)은 확인하지 않았다
- 이 문서는 법률 자문이 아니다. 라이선스 판단이 필요한 배포(앱에 넣어 파는 경우 등)는 사용하는 쪽이 따로 확인한다

## 호환성 기준

| 라이선스 | Apache-2.0 저장소가 의존하거나 같이 배포해도 되는가 |
|---|---|
| MIT, BSD-2-Clause, BSD-3-Clause | 된다. 저작권 고지와 라이선스 문구를 유지해야 한다 |
| Apache-2.0 | 된다. 같은 라이선스다 |
| EPL-2.0 | 시험에만 쓰고 배포물에 넣지 않는 경우만 문제 삼지 않는다. 약한 카피레프트(수정한 EPL 파일은 공개)라 배포물에 넣으면 따로 검토한다 |
| GPL, AGPL 계열 | 이 저장소에는 없다(직접 의존 기준) |

## Go (`go.mod`)

| 모듈 | 판 | 라이선스 | 비고 |
|---|---|---|---|
| `github.com/awa/go-iap` | v1.59.1 | MIT | |
| `github.com/coreos/go-oidc/v3` | v3.14.1 | Apache-2.0 | |
| `github.com/golang-jwt/jwt/v5` | v5.2.2 | MIT | |
| `github.com/google/uuid` | v1.6.0 | BSD-3-Clause | |
| `github.com/jackc/pgx/v5` | v5.11.0 | MIT | |
| `golang.org/x/oauth2` | v0.37.0 | BSD-3-Clause | |
| `golang.org/x/text` | v0.43.0 | BSD-3-Clause | |
| `google.golang.org/api` | v0.299.0 | BSD-3-Clause | 모듈 안 하위 디렉터리(`internal/third_party` 등)의 라이선스는 확인하지 않았다 |

## Java (`java/build.gradle.kts`)

| 의존성 | 판 | 라이선스 | 범위 | 비고 |
|---|---|---|---|---|
| `spring-boot-dependencies`(BOM) | 3.5.16 | Apache-2.0 | api | |
| `spring-boot-starter-jdbc` | 3.5.16 | Apache-2.0 | api | |
| `spring-boot-starter-web` | 3.5.16 | Apache-2.0 | api | |
| `spring-boot-autoconfigure` | 3.5.16 | Apache-2.0 | implementation | |
| `spring-boot-configuration-processor` | 3.5.16 | Apache-2.0 | annotationProcessor | |
| `com.apple.itunes.storekit:app-store-server-library` | 5.2.0 | MIT | implementation | |
| `google-api-services-androidpublisher` | v3-rev20261117-2.9.3 | Apache-2.0 | implementation | |
| `google-auth-library-oauth2-http` | BOM이 정함 | BSD-3-Clause | implementation | 확인한 판 1.30.1의 `.pom`에는 `<license>` 항목이 없다. 저장소 `main`의 `LICENSE`가 BSD-3이다. BOM이 고르는 판의 라이선스는 확인 못 함 |
| `org.postgresql:postgresql` | BOM이 정함(42.7.7로 확인) | BSD-2-Clause | runtimeOnly | BOM이 고르는 판과 같은지는 확인 못 함 |
| `spring-boot-starter-test` | 3.5.16 | Apache-2.0 | test | |
| `org.testcontainers:postgresql` | 1.21.4 | MIT | test | |
| `org.testcontainers:junit-jupiter` | 1.21.4 | MIT | test | |
| `org.junit.platform:junit-platform-launcher` | BOM이 정함(1.12.2로 확인) | EPL-2.0 | test | 시험에만 쓰고 배포물에 들어가지 않는다 |

- Spring Boot BOM과 starter의 간접 의존은 확인하지 않았다

## React Native (`react-native/package.json`)

| 의존성 | 구분 | 판 | 라이선스 |
|---|---|---|---|
| `react` | peer(`>=18`) + dev | 19.3.1로 확인 | MIT |
| `react-native-iap` | peer(선택, `>=14.7.0`) | 17.6.2(npm 최신으로 확인) | MIT |
| `react-dom` | dev | 19.3.1 | MIT |
| `@types/react` | dev | 19.3.3 | MIT |
| `@types/react-dom` | dev | 19.3.0 | MIT |
| `typescript` | dev | 5.9.3 | Apache-2.0 |
| `vitest` | dev | 3.2.7 | MIT |

- 이 패키지는 `"private": true`라 npm에 올라가지 않는다. `license`는 `Apache-2.0`으로 적었다
- `react-native-iap`은 코드를 가져오지 않고 모듈을 넘겨 받는다(어댑터 머리말). 앱이 따로 설치한다. 판 `>=14.7.0` 범위 전체의 라이선스는 확인하지 않았고, 최신 17.6.2의 `license`만 읽었다

## Flutter (`flutter/pubspec.yaml`)

| 의존성 | 구분 | 판 | 라이선스 |
|---|---|---|---|
| `flutter` (SDK) | dependencies | SDK에 딸림 | BSD-3-Clause(Flutter SDK의 `LICENSE`는 확인 못 함) |
| `in_app_purchase` | dependencies | 3.3.1 | BSD-3-Clause |
| `in_app_purchase_android` | dependencies | 0.5.5 | BSD-3-Clause |
| `in_app_purchase_storekit` | dependencies | 0.4.17 | BSD-3-Clause |
| `flutter_test` (SDK) | dev | SDK에 딸림 | 확인 못 함 |
| `flutter_lints` | dev | 6.0.0 | BSD-3-Clause |

- `pubspec.yaml`에는 `license` 칸이 없다(pub는 `LICENSE` 파일을 본다). `flutter/` 폴더에 `LICENSE` 파일은 아직 없다. 저장소 맨 위의 `LICENSE`가 적용된다. pub.dev에 올릴 때(`publish_to: none`이라 지금은 올리지 않는다) 따로 둘지 정한다

## 이 저장소가 같이 두는 것

- `example/`: 시연용 서버. 같은 라이선스를 쓴다
- 법규 메모(`docs/LEGAL.md`)는 법률 자문이 아니다. 라이선스와 별개다
