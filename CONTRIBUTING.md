# 기여 방법

## 시작 전에

- 큰 변경은 먼저 이슈로 이야기한다
- 읽어 둘 문서: [`docs/spec.md`](docs/spec.md), [`docs/server.md`](docs/server.md), [`CHANGELOG.md`](CHANGELOG.md)
- 보안 문제는 이슈가 아니라 [`SECURITY.md`](SECURITY.md)의 방법으로 제보한다

## 시험 돌리는 법

- Go(맨 위 모듈): PostgreSQL 14가 필요하다
  - `TEST_DATABASE_URL='postgres://user@127.0.0.1:5432/db?sslmode=disable' go test -count=1 ./...`
  - 버려도 되는 DB를 쓴다. DB가 없으면 DB 시험이 건너뛰어지고 CI는 건너뛴 시험이 있으면 실패한다
  - 네트워크 장애 시험(`TestIAPChaos*`)은 Toxiproxy가 있어야 돌고, CI의 `chaos` 작업에서 따로 돈다
  - `go vet ./...`도 돌린다
- Java(`java/`): `cd java && ./gradlew test`. `TEST_DATABASE_URL`을 주면 그 DB를 쓰고, 없으면 Testcontainers(Docker)를 쓴다([`java/README.md`](java/README.md))
- Flutter(`flutter/`): `flutter pub get && flutter analyze && flutter test`
- React Native(`react-native/`): `npm ci && npx tsc --noEmit && npm test`
- 정확한 명령과 버전은 `.github/workflows/`의 파일이 기준이다

## PR 규칙

- main에 직접 push하지 않는다. 브랜치를 만들어 PR로 올린다
- PR 하나에 한 가지 일만 담는다
- 바꾼 동작에는 시험을 함께 넣는다. 구매·권한·알림 쪽 변경은 특히 필요하다
- CI(go, chaos, java, flutter, react-native 중 해당하는 것)가 통과해야 한다
- 깨지는 변경은 피한다. 피할 수 없으면 [`CHANGELOG.md`](CHANGELOG.md)의 "다음 판"에 적는다
- DB 마이그레이션
  - `migrations/*.sql` 중 이미 나간 파일은 고치지 않는다. 새 번호 파일을 더한다
  - Java 스타터가 같은 파일을 읽으므로 Java 시험도 통과해야 한다
- 코드와 글에 실제 가격, 이메일, 키, 특정 앱 이름을 넣지 않는다. 시험용 상품 ID는 `com.example.*`를 쓴다
- 실제 스토어로 확인하지 못한 동작은 사실처럼 쓰지 말고 코드에 `확인 필요:` 주석으로 남기고 PR 본문에 적는다
- 커밋 메시지와 PR 글은 한국어로, 짧게 쓴다

## 라이선스

기여한 코드는 이 저장소와 같은 Apache License 2.0을 따른다([`LICENSE`](LICENSE)).
