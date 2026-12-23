# iapkit

[English](README.en.md)

앱 안 결제(App Store, Google Play)를 서버와 앱에 붙이는 라이브러리.

## 하는 일
- 구매 검증: 스토어에 직접 물어 진짜 거래인지 확인
- 지급: 같은 거래를 두 번 주지 않음, 동시에 사서 상한을 넘는 것을 막음
- 구독 상태: 갱신, 해지, 만료, 유예 기간
- 스토어 알림 수신, 놓친 알림 메우기
- 환불 반영, 환불 요청
- 사용자 고지 기록(결제 완료, 자동 갱신 꺼짐 등)
- 운영자 통계, 월별 집계
- 회계 장부: 결제를 차변·대변 분개로 적음, 구독 수익을 달마다 날짜 수로 나눠 인식, 스토어별 수수료와 수수료 부가세, 월 마감과 검토, 시산표·계정별 원장·총계정원장 조회, 보관 삭제 보류
- 정산 대사: 구글·애플 정산 보고서를 올려 원장과 맞춰 보고, 수수료 차액은 사람이 확인해 적음

## 하지 않는 일
- 무엇을 파는지 정하기: 상품 목록과 규칙은 앱이 넘김
- 가격 보관: 가격은 스토어에만 있음
- 쓰면 줄어드는 잔액 관리: "샀다"까지만 기록
- 세무 신고: 장부의 서버 금액은 추정이고 기준은 스토어 정산 보고서. 세무 처리는 세무사 확인([`docs/server.md`](docs/server.md#한계))

## 구성
| 위치 | 내용 |
|---|---|
| `/kit` | 서버 쪽 Go 패키지. PostgreSQL + pgx. 맨 위 `iapkit.go`는 예전 import 주소(`github.com/dj258255/iapkit`)를 위한 별칭 |
| `/iap` | 스토어와 PG 어댑터(애플, 구글, 토스, PortOne, Stripe, PayPal, 나이스, KCP, 이니시스) |
| `/migrations` | 결제 테이블 SQL. Go판과 Java판이 함께 씀 |
| `/flutter` | 앱 쪽 Flutter 패키지 `iap_kit` |
| `/react-native` | 앱 쪽 React Native 패키지. 실기기에서 확인 안 됨 |
| `/java` | 서버 쪽 Java(Spring Boot)판. 초기 판. 실제 스토어와 확인 안 됨(`java/README.md`) |
| `/docs` | 붙이는 법(`docs/server.md`), 서버 규격(`docs/spec.md`), MSA·Kafka(`docs/msa.md`), 로드맵(`docs/roadmap.md`), 앱 쪽 규칙(`docs/client-spec.md`), 법규 메모(`docs/LEGAL.md`), 의존성 라이선스(`docs/licenses.md`), 출시 전 점검(`docs/release-checklist.md`) |
| `/examples/msa` | MSA 예제와 compose 시험: 사용자 서비스(프록시), 주문 서비스 셋(꺼내 가기·웹훅·Kafka), 단독 서버(`docs/msa.md` 6장) |
| `/kafka` | 선택 사항: 권한 변경 이벤트를 Kafka로 내는 별도 Go 모듈과 중계기(`docs/msa.md` 4.3) |
| `/standalone` | 선택 사항: 앱 서버가 Go·Java가 아닐 때 Docker Compose로 켜는 단독 서버. 기본은 라이브러리 방식(`docs/standalone.md`) |
| `/example` | 붙여 본 가장 작은 서버. 가짜 스토어로 구매 제출부터 권한 조회까지(`example/README.md`) |

## 상태
- 이 저장소가 원본. 책장한켠 서버는 판 태그를 받아 씀(2026-12-10 전환, #5)
- 책장한켠 앱에서 떼어 낸 코드. 두 스토어 샌드박스 시험 통과(2026-12)
- 지금 판 `v0.15.1`(첫 판 `v0.1.0`). v0 동안의 약속과 변경 기록은 [`CHANGELOG.md`](CHANGELOG.md)
- 남은 일은 이슈와 마일스톤 참고. 앞으로의 순서는 [`docs/roadmap.md`](docs/roadmap.md), MSA·Kafka에서 쓰는 법은 [`docs/msa.md`](docs/msa.md)

## 설치
- 서버(Go): `go get github.com/dj258255/iapkit@v0.15.1`. import는 `github.com/dj258255/iapkit/kit`. 붙이는 법은 [`docs/server.md`](docs/server.md)
- 앱(Flutter): git 의존성. `pubspec.yaml`에 `url`, `path: flutter`, `ref`를 적는다([`flutter/README.md`](flutter/README.md)). pub.dev에는 올리지 않았다
- 앱(React Native): npm에 올리지 않았다. 폴더째 복사하거나 `file:` 의존성([`react-native/README.md`](react-native/README.md))
- 서버(Java): 어디에도 배포하지 않았다. 로컬에서 `./gradlew publishToMavenLocal`([`java/README.md`](java/README.md))

## 라이선스
Apache License 2.0([`LICENSE`](LICENSE)). 의존성 라이선스는 [`docs/licenses.md`](docs/licenses.md).
