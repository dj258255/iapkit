# 단독 서버로 켜기(선택 사항)

**기본은 라이브러리 방식이다.** 앱 서버가 Go나 Java(Spring Boot)면 [`server.md`](server.md)대로 앱 서버 안에 붙인다. 단독 서버는 Node, Python 등 Go·Java가 아닌 앱 서버를 위한 길이고, 아래 한계를 받아들일 때만 쓴다.

코드와 실행법: [`standalone/`](../standalone/README.md). 스토어 쪽 규격과 지급 판정은 라이브러리와 같은 코드다(단독 서버는 키트를 그대로 얹은 것이다).

## 라이브러리 방식과의 차이

| | 라이브러리(기본) | 단독 서버 |
|---|---|---|
| 앱 서버 언어 | Go, Java | 상관없음(HTTP만 부른다) |
| DB | 앱의 DB와 사용자 테이블을 공유 | 단독 서버가 자기 DB(PostgreSQL)와 `users` 테이블(번호만)을 가진다 |
| 사용자 | 앱의 로그인이 정한다(`Kit.Auth`) | 앱 서버가 정해 헤더로 넘긴다(`X-Iapkit-User`) |
| 권한을 읽는 법 | 함수 호출(`Kit.Entitlements`), 같은 트랜잭션 | HTTP 호출(`GET /v1/users/{id}/entitlements`) |
| 수량을 쓰는 법 | 앱의 트랜잭션에서 `LockUser` + `Units` | HTTP 호출(`POST /v1/users/{id}/spend`) |
| 운영할 것 | 앱 서버 하나 | 서버 하나와 DB 하나가 더 |

## 한계

- **앱의 트랜잭션과 묶을 수 없다.** 라이브러리 방식은 "수량을 쓰고 앱의 행을 바꾸기"를 한 트랜잭션에 넣을 수 있다. 단독 서버는 다른 DB이므로 앱 DB의 변경과 이 서버의 차감을 원자적으로 묶지 못한다. 차감이 성공한 뒤 앱의 쓰기가 실패하면 앱이 되돌려야 하고, 응답을 못 받고 다시 보내는 경우를 위해 차감에 멱등 키(`key`)를 받는다
- 되돌리는 길은 아직 없다(차감 취소 경로가 없다). 앱의 쓰기가 실패할 수 있는 흐름이면 라이브러리 방식이 맞다
- 앱 서버와 이 서버 사이에 네트워크 호출이 끼므로, 이 서버가 내려가면 권한 조회가 실패한다. 앱 서버가 어떻게 할지(막기, 마지막 값 쓰기)를 정해야 한다. 권한이 바뀌면 웹훅(`IAPKIT_WEBHOOK_URL`)이나 꺼내 가기(`GET /v1/events`)로 알 수 있으니, 앱 서버는 캐시를 두고 이벤트를 받을 때 지운다(`spec.md` 14장)
- 사용자 번호 종류(`IAPKIT_USER_ID_TYPE`)는 처음 켤 때 정한다. 이미 만든 DB의 종류는 바꿀 수 없다(켜지 않는다). 옮기는 길은 없다
- 한 번 사는 상품의 대상(target)·상한(`Cap`)은 쓰지 않는다(`Rules{}`: 대상 없음, 상한 없음). 수량은 계정 전체에 붙는다
- 차감은 대상이 없는 수량(`target=""`)만 센다. 환불로 산 수량이 줄어 남은 양이 음수가 될 수 있고, 그때는 더 쓰지 못한다(이미 쓴 것을 어떻게 할지는 앱이 정한다)
- 서버 여러 대로 늘려도 된다(DB 잠금으로 겹치지 않는다). 구매 제출 속도 제한도 DB에서 세므로 대수와 상관없다
- Java 스타터와는 별개다. 단독 서버는 Go 코드다

## 인증

- **앱 서버·다른 서비스 → 단독 서버**: 모든 요청에 `X-Iapkit-Secret: <서비스 키>`. 키는 코드·이미지·저장소에 두지 않는다. 틀리거나 만료됐으면 401이고 DB에 아무것도 쓰지 않는다
  - 서비스 키 두 가지. 둘 다 받는다
    - 키 테이블(`iapsrv_keys`)의 키: `iapkit-server keys add <이름>`으로 만든다. 부르는 서비스마다 하나씩 만든다
    - 환경 변수 `IAPKIT_SHARED_SECRET`(24자 이상): 이름이 `env`인 키로 받는다. 키 테이블 전의 설정이 그대로 돈다. 키 테이블에 쓸 수 있는 키가 있으면 비워도 된다(둘 다 없으면 서버가 켜지지 않는다)
  - 테이블에는 SHA-256 해시만 둔다. 원문은 만들 때 한 번만 출력한다. 키는 서버가 만든 32바이트 무작위 값이라 salt 없이 해시로 바로 찾는다
  - 요청 로그에 키 이름이 남는다(`GET /v1/users/7/units 200 3ms key=orders`). 어느 서비스가 불렀는지, 옛 키를 아직 쓰는 곳이 있는지 본다. 키 원문과 요청 본문은 남기지 않는다
  - 키를 찾다가 DB 오류가 나면 401이 아니라 `503 iap_busy`다(맞는 키를 틀렸다고 답하지 않으려고)
  - TLS는 이 서버가 하지 않는다. 앱 서버와 같은 안쪽 망에 두거나 TLS를 끝내는 프록시 뒤에 둔다. 키가 평문으로 인터넷을 다니면 안 된다
- **사용자 번호**: 앱 서버가 자기 로그인을 확인한 뒤 정한다. 키트 경로(`/iap/*`)는 `X-Iapkit-User: <번호>` 헤더, 앱 서버 경로(`/v1/users/{id}/...`)는 주소의 번호. 번호 모양은 `IAPKIT_USER_ID_TYPE`을 따른다: `BIGINT`(기본)는 1 이상의 정수, `UUID`는 대시가 있는 36자(대문자도 받고 소문자로 맞춘다. 모두 0인 값은 받지 않는다). 모양이 틀리면 400. 모바일 앱이 이 서버에 직접 붙으면 안 된다(헤더를 아무나 정할 수 있다). 앱의 요청은 앱 서버가 받아 이 서버로 넘긴다
  - `/iap/*`를 넘길 때 앱이 보낸 `X-Iapkit-User`·`X-Iapkit-Secret`을 그대로 믿지 말고 앱 서버가 덮어쓴다
- **요청 ID**: 앱 서버가 자기 요청 ID를 `X-Request-Id`로 넘기면 이 서버의 응답 헤더, 오류 로그, 그 요청이 바꾼 권한 이벤트(`requestId`)에 같은 값이 실린다. 없으면 이 서버가 만들어 응답 헤더로 준다([`spec.md` 2.6](spec.md#26-요청-id))
- **운영자 경로**(`/admin/iap/*`): 공유 비밀과 다른 `X-Iapkit-Admin-Secret`(`IAPKIT_ADMIN_SECRET`). 환경 변수가 없으면 운영자 경로는 404다. 공유 비밀로는 열리지 않는다
- **스토어가 부르는 주소**(`/iap/notifications/apple`, `/iap/notifications/google`)와 `/healthz`만 공유 비밀 없이 받는다. 스토어는 비밀을 모른다. 알림은 키트가 보낸 쪽을 직접 확인한다(애플은 서명, 구글은 OIDC 토큰과 `IAP_GOOGLE_PUSH_*`). 확인에 실패한 알림은 아무것도 바꾸지 못한다
- 새로 붙는 경로는 기본이 막힘이다(허용 목록은 `standalone/server.go`의 `isPublic`). 인증 없이 권한이 바뀌는 길은 위 알림 주소 둘뿐이다

## 서비스 키 바꾸기

여러 키를 동시에 받으므로 끊김 없이 바꾼다. Docker로 띄웠으면 `docker compose run --rm server keys …`처럼 같은 실행 파일로 부른다(`DATABASE_URL`만 있으면 된다).

1. 새 키를 만든다: `iapkit-server keys add orders-2027`. 출력된 원문을 부르는 서비스의 비밀 저장소에 넣는다
   - 새 키는 바로 받는다. 서버가 여럿이어도 기다릴 필요가 없다(메모리에 없는 키는 그 자리에서 DB를 본다)
2. 부르는 서비스를 새 키로 바꾼다(배포·재시작)
3. `iapkit-server keys list`의 `마지막 사용`이나 요청 로그의 `key=`로 옛 키를 더 쓰지 않는지 본다
4. 옛 키를 만료한다: `iapkit-server keys expire orders-2026 -in 168h`(7일 뒤). 바로 막으려면 `-in 0`. 지우려면 `keys delete`
   - 만료·삭제는 서버마다 최대 10초 안에 보인다(받아 둔 키 정보를 10초마다 DB에서 다시 읽는다)
- 환경 변수 비밀(`env`)을 키 테이블로 옮기기: 1~3을 한 뒤 `IAPKIT_SHARED_SECRET`을 지우고 서버를 다시 켠다
- 선례: Stripe도 키·웹훅 비밀을 바꿀 때 옛 값을 최대 7일 함께 받는다
- `keys` 명령: `add <이름> [-expires 720h]`, `list`, `expire <이름> [-in 168h]`, `delete <이름>`. 이름은 소문자·숫자·`_`·`-` 32자 이하이고 `env`는 쓸 수 없다

## 가짜 스토어

- `IAPKIT_FAKE=1`을 **직접 줄 때만** 켜진다. 기본값은 꺼짐이고 compose 파일도 켜 두지 않는다
- 켜면 `/dev/fake-purchase`가 붙어서 공유 비밀을 가진 쪽이 아무 권한이나 만들 수 있다. 운영에서 켜지 않는다. 시작 로그에 경고가 남고 `/healthz`에 `"fake":true`가 나온다
- 진짜 스토어 설정(`IAP_ENABLED=1`)과 함께 줄 수 없다(서버가 켜지지 않는다)
- 켜면 알림 주소도 공유 비밀 뒤에 둔다. 가짜 스토어의 알림 해석은 서명을 보지 않기 때문이다
- 켜지 않았는데 진짜 스토어도 없으면 서버가 켜지지 않는다(결제가 꺼진 채 뜨지 않는다)

## 앱 서버가 부르는 경로

모두 `X-Iapkit-Secret`이 필요하다.

| 경로 | 뜻 |
|---|---|
| `GET /v1/users/{id}/entitlements` | `{"userId":7,"entitlements":["pro"]}`. 읽기만 하고 사용자를 만들지 않는다(모르는 사용자는 빈 목록) |
| `GET /v1/users/{id}/units` | `{"bought":100,"spent":60,"left":40}`. 산 양은 결제 원장, 쓴 양은 `iapsrv_spends` |
| `GET /v1/events?after=<커서>&limit=<1~500>` | 권한이 바뀐 사용자를 차례로 준다(`spec.md` 14장). `200 {"events":[{"id","type","userId","reason","at","cursor"}],"next":"…","hasMore":bool}`. `next`를 기억했다가 다음 `after`로 넘긴다. 받으면 그 사용자의 권한을 다시 읽는다. 커서가 보존 기간(30일)을 지났으면 `410 iap_events_expired`: 캐시를 모두 버리고 `after` 없이 다시 읽는다. 모양이 틀리면 `400` |
| `POST /v1/users/{id}/spend` | 본문 `{"amount":60,"key":"order-123"}`. 200 `{"left":40,"replayed":false}`. 모자라면 409 `{"error":"...","left":n}`. 같은 `key`를 다시 보내면 한 번만 차감하고 `replayed:true`. 같은 `key`에 다른 `amount`면 422. 모르는 사용자는 409, 지운 사용자는 `410 iap_user_deleted` |
| `DELETE /v1/users/{id}` | 계정 삭제(`spec.md` 15장). 언제나 `204`(처음, 다시, 처음 보는 번호 모두). 사용자 서비스는 `204`를 받을 때까지 다시 보낸다. 거래·구독·쓴 기록은 주인 없이 남고(5년 보존), 계정 연결 값·예약·운영자 지급은 지운다. 지운 번호는 다시 만들 수 없다. 지운 줄이 있었으면 이벤트 `reason: "delete"` 한 건. 스토어 구독은 해지되지 않으니 앱이 삭제 화면에서 알린다 |
| `GET /iap/me`, `POST /iap/purchases`, `POST /iap/intent` 등 | 키트의 앱 경로 그대로([`spec.md`](spec.md)). 사용자 번호는 `X-Iapkit-User`. 처음 보는 번호면 `users`에 만든다. 지운 번호면 `410 iap_user_deleted` |

앱 서버가 모바일 앱의 `POST /iap/purchases`를 이 서버로 넘기는 것이 구매의 흐름이다. 지급은 이 서버가 스토어에 다시 물어 정한다(앱이 보낸 값을 믿지 않는다).

## 환경 변수

| 이름 | 뜻 |
|---|---|
| `DATABASE_URL` | 필수. PostgreSQL 14 이상. 이 서버만 쓰는 DB |
| `IAPKIT_SHARED_SECRET` | 앱 서버와 나눈 공유 비밀(24자 이상, 키 이름 `env`). 키 테이블에 쓸 수 있는 키가 있으면 없어도 된다 |
| `IAPKIT_ADMIN_SECRET` | 없으면 운영자 경로 꺼짐. 공유 비밀과 달라야 한다(24자 이상) |
| `IAPKIT_USER_ID_TYPE` | 사용자 번호 종류. `BIGINT`(기본) 또는 `UUID`. 사용자 서비스가 UUID를 쓰면 `UUID`. 처음 켤 때 테이블 칸 타입이 정해지고, 다른 종류로 만든 DB로는 켜지지 않는다 |
| `IAPKIT_MODULES` | 만들 선택 모듈(`spec.md` 6.1). 쉼표로 `ledger`, `events`, `web`. 비면 `events`(꺼내 가기 `/v1/events`와 웹훅이 이것을 쓴다). 이미 깔린 모듈은 적지 않아도 따라간다 |
| `IAPKIT_WEBHOOK_URL` | 권한이 바뀔 때 이벤트를 POST할 주소(`spec.md` 14.7). 없으면 보내지 않는다(꺼내 가기는 늘 된다). 받는 곳 이름은 `default` |
| `IAPKIT_WEBHOOK_SECRET` | 서명 키 `whsec_<base64>`(24바이트 이상, 예: `echo whsec_$(openssl rand -base64 32)`). 바꾸는 동안은 쉼표로 둘을 주면 둘 다로 서명한다. 주소가 있으면 꼭 있어야 한다 |
| `IAPKIT_CATALOG_FILE` | 파는 상품 목록 JSON 경로([`standalone/catalog.example.json`](../standalone/catalog.example.json)). 켤 때 DB에 없는 줄만 넣는다 |
| `IAPKIT_FAKE` | `1`이면 가짜 스토어. 위 절 |
| `PORT` | 기본 8080 |
| `IAP_*` | 라이브러리와 같다([`server.md`](server.md)의 환경 변수 표): `IAP_ENABLED`, `IAP_APPLE_*`, `IAP_GOOGLE_*`, `IAP_ALLOW_SANDBOX`, `IAP_REFUND_DAILY_CAP`, `IAP_SELLER_JSON`, `IAP_RENEWAL_NOTICE_DAYS` |

## 확인한 것과 못 한 것

- 확인: 가짜 스토어로 compose를 켜 구매 제출 → 권한 조회 → 수량 조회·차감을 따라갔다(`standalone/README.md`의 순서). 시험은 `standalone/server_test.go`(인증, 멱등 차감, 동시 차감, 환불 뒤 차감), `standalone/keys_test.go`(키 만들기·만료·삭제, 요청 8개가 계속 도는 중에 키를 바꿔도 실패 0건, 키 테이블만으로 켜기, 이벤트 꺼내 가기), `standalone/users_test.go`(계정 삭제: 지우는 것과 남기는 것, 두 번 지우기, 처음 보는 번호, 삭제와 만들기 동시 30번, 옛 판 테이블 고치기, 5년 정리)
- 삭제와 만들기 동시 시험은 사용자 잠금을 빼면 실패한다(세 번 돌려 세 번 모두 지운 번호가 되살아났다)
- 확인 필요: 진짜 스토어(애플·구글)로는 켜 보지 않았다. 알림 주소를 스토어 콘솔에 연결하는 일(공개 주소, TLS)은 이 서버 밖의 일이고 해 보지 않았다
- 앱 서버 쪽 프록시 예제: [`examples/msa/appserver`](../examples/msa/appserver/main.go)(`httputil.ReverseProxy`로 인증 헤더를 지우고 덮어쓴다). compose 시험이 앱이 보낸 `X-Iapkit-User`를 무시하는지 확인한다([`msa.md` 6장](msa.md#6-예제와-시험examplesmsa))
