# 단독 서버

iapkit만 얹은 서버와 Dockerfile, docker-compose. Go·Java가 아닌 앱 서버가 HTTP로 부른다.
**라이브러리 방식이 기본이다.** 이 서버는 선택 사항이고 한계(앱의 트랜잭션과 묶을 수 없음)가 있다. 먼저 [`docs/standalone.md`](../docs/standalone.md)를 읽는다.

## 가짜 스토어로 켜 보기

저장소 맨 위에서(Docker 필요). 가짜 스토어는 `IAPKIT_FAKE=1`을 직접 줄 때만 켜진다.

```sh
export IAPKIT_FAKE=1 IAPKIT_SHARED_SECRET=$(openssl rand -hex 32) IAPKIT_ADMIN_SECRET=$(openssl rand -hex 32)
docker compose -f standalone/docker-compose.yaml up --build -d
```

앱 서버가 하는 일을 따라간다. 사용자 번호(7)는 앱 서버가 정한다.

```sh
S="X-Iapkit-Secret: $IAPKIT_SHARED_SECRET"; U='X-Iapkit-User: 7'

# 1. 사용자 7의 정보. accountToken을 적어 둔다
curl -s localhost:8080/iap/me -H "$S" -H "$U"

# 2. 가짜 스토어에 구독과 코인 거래를 넣는다(진짜 스토어에서는 결제 창이 하는 일)
curl -s localhost:8080/dev/fake-purchase -H "$S" -d '{"id":"sub-1","productId":"com.example.pro","accountToken":"<1의 값>","days":30}'
curl -s localhost:8080/dev/fake-purchase -H "$S" -d '{"id":"coin-1","productId":"com.example.coins.100","accountToken":"<1의 값>"}'

# 3. 앱이 낸 구매 증거를 앱 서버가 넘긴다
curl -s localhost:8080/iap/purchases -H "$S" -H "$U" -d '{"route":"apple","productId":"com.example.pro","proof":"sub-1"}'
curl -s localhost:8080/iap/purchases -H "$S" -H "$U" -d '{"route":"apple","productId":"com.example.coins.100","proof":"coin-1"}'

# 4. 권한 조회와 수량 조회
curl -s localhost:8080/v1/users/7/entitlements -H "$S"     # {"entitlements":["pro"],"userId":7}
curl -s localhost:8080/v1/users/7/units -H "$S"            # {"bought":100,"left":100,"spent":0,...}

# 5. 수량 차감. 같은 key를 다시 보내도 한 번만 차감된다. 모자라면 409
curl -s localhost:8080/v1/users/7/spend -H "$S" -d '{"amount":60,"key":"order-1"}'

# 끝내기(DB도 지운다)
docker compose -f standalone/docker-compose.yaml down -v
```

비밀 없이 부르면 401이다. 부르는 서비스마다 키를 따로 주려면 `docker compose -f standalone/docker-compose.yaml run --rm server keys add <이름>`(바꾸는 법은 [`docs/standalone.md`](../docs/standalone.md#서비스-키-바꾸기)). 운영자 경로(`/admin/iap/stats`)는 `X-Iapkit-Admin-Secret` 헤더로만 열린다.

## 진짜 스토어로 켜기

`IAPKIT_FAKE`를 주지 않고 `IAP_ENABLED=1`과 스토어 키(`IAP_APPLE_*`, `IAP_GOOGLE_*`)를 셸 환경이나 저장소에 넣지 않는 `.env`로 준다. 환경 변수 전체는 [`docs/standalone.md`](../docs/standalone.md). 상품은 `IAPKIT_CATALOG_FILE`의 목록을 자기 상품으로 바꿔 쓴다(`catalog.example.json`은 예시 ID다). compose는 서버 포트를 `127.0.0.1:8080`에만 연다. 앱 서버가 다른 기계에 있으면 안쪽 망이나 TLS 프록시 뒤에 둔다.

## 파일

| 파일 | 뜻 |
|---|---|
| `server.go` | 조립, 인증(`gate`), 앱 서버 경로 |
| `main.go` | 환경 변수 읽기, 켜기 |
| `server_test.go` | 시험. `TEST_DATABASE_URL`이 있어야 돈다 |
| `Dockerfile` | 빌드 맥락은 저장소 맨 위: `docker build -f standalone/Dockerfile .` |
| `docker-compose.yaml` | 서버 + PostgreSQL 14 |
| `catalog.example.json` | 상품 목록 예시(`com.example.*`) |
