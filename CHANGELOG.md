# 변경 기록

판 번호는 `v주.부.수`. Go 모듈, Flutter 패키지, React Native 패키지가 같은 번호를 쓴다.

## v0 동안의 약속

- 부 번호(v0.**x**.0)가 오르면 API가 깨질 수 있다. 깨지는 것은 그 판의 "깨지는 변경"에 적는다
- 수 번호(v0.1.**x**)는 고침만 담는다. API와 DB가 그대로다
- DB 마이그레이션이 든 판은 "DB" 줄에 번호를 적는다. 받는 쪽은 배포 때 `Migrate`가 그 번호를 적용한다는 뜻이다
- 이미 나간 마이그레이션 파일은 내용을 바꾸지 않는다(적용 기록은 번호만 본다)

## 다음 판(아직 태그 없음)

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
