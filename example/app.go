// example은 iapkit을 붙인 가장 작은 서버다. 읽는 순서: build(조립) → main(켜기) → app_test.go(구매 제출부터 권한 조회까지).
// 로그인과 가짜 구매 등록(/dev/*)은 보여 주기용이다. 실제 앱에서는 자기 인증으로 바꾸고 /dev 경로는 두지 않는다.
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/dj258255/iapkit"
	"github.com/dj258255/iapkit/iap"
	"github.com/jackc/pgx/v5/pgxpool"
)

// appID는 스토어에서 이 앱을 가리키는 값이다(애플 번들 ID, 구글 패키지 이름).
const appID = "com.example.app"

// catalog는 이 앱이 파는 것이다. 키트는 상품 이름의 뜻을 모르고 이 목록만 본다.
var catalog = iapkit.Catalog{
	Subscriptions: []iapkit.Subscription{
		{Route: "apple", ProductID: "com.example.pro", Entitlement: "pro"},
		{Route: "google", ProductID: "com.example.pro", Entitlement: "pro"},
	},
	OneTimes: []iapkit.OneTime{
		{Route: "apple", ProductID: "com.example.coins.100", Units: 100},
		{Route: "google", ProductID: "com.example.coins.100", Units: 100},
	},
	Plans: []iapkit.Plan{
		{Route: "apple", ProductID: "com.example.pro", Period: "month"},
	},
}

// build는 사용자 테이블을 만들고 키트를 붙인 서버를 돌려준다. 순서가 중요하다:
// 사용자 테이블 → Migrate(결제 테이블이 사용자 테이블을 가리킨다) → Seed(상품) → New → Routes.
func build(ctx context.Context, db *pgxpool.Pool, stores map[iap.Route]iap.Store, sandbox bool) (http.Handler, *iapkit.Kit, error) {
	// 앱의 사용자 테이블. 이미 있는 앱은 이 줄이 필요 없다. 이름이 users(id)가 아니면 Migrate 전에 iapkit.SetUsers를 부른다
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS users (id BIGINT PRIMARY KEY)`); err != nil {
		return nil, nil, err
	}
	if err := iapkit.Migrate(ctx, db); err != nil {
		return nil, nil, err
	}
	if err := iapkit.Seed(ctx, db, catalog); err != nil {
		return nil, nil, err
	}
	// 코인은 계정 전체에 붙으므로 대상이 없다(Rules의 기본값). 대상이 있는 앱은 TargetRequired, ValidTarget, Cap을 채운다
	kit := iapkit.New(db, stores, iapkit.Rules{}, sandbox)
	kit.Auth = demoAuth(db)

	mux := http.NewServeMux()
	kit.Routes(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "iap": kit.Enabled()})
	})
	return mux, kit, nil
}

// demoAuth는 X-User 헤더의 숫자를 사용자 번호로 믿고, 없는 사용자면 만든다. 보여 주기용이다.
// 실제 앱에서는 세션이나 토큰을 확인하는 자기 인증을 여기에 넣는다. 실패하면 응답을 직접 쓰고 false를 돌려준다.
func demoAuth(db *pgxpool.Pool) func(http.ResponseWriter, *http.Request) (int64, bool) {
	return func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		id, err := strconv.ParseInt(r.Header.Get("X-User"), 10, 64)
		if err != nil || id <= 0 {
			http.Error(w, `{"error":"X-User 헤더에 사용자 번호를 넣는다"}`, http.StatusUnauthorized)
			return 0, false
		}
		if _, err = db.Exec(r.Context(), `INSERT INTO users(id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
			return 0, false
		}
		return id, true
	}
}

// fakeStores는 스토어 키 없이 흐름을 따라가 보려고 쓰는 가짜 스토어다(EXAMPLE_FAKE=1).
func fakeStores() map[iap.Route]iap.Store {
	return map[iap.Route]iap.Store{
		iap.RouteApple: &iap.Fake{R: iap.RouteApple, App: appID, Purchases: map[string]iap.Purchase{}},
	}
}

// devFakePurchase는 가짜 스토어에 "스토어에 있는 거래"를 하나 넣는다. 진짜 스토어에서는 결제 창이 하는 일이다.
// 요청: {"id":"t1", "productId":"com.example.pro", "accountToken":"<GET /iap/me의 값>", "days":30}
// days가 있으면 구독(그만큼 뒤에 만료), 없으면 한 번 사는 상품이다. 이 id를 POST /iap/purchases의 proof로 낸다.
func devFakePurchase(fake *iap.Fake) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID           string `json:"id"`
			ProductID    string `json:"productId"`
			AccountToken string `json:"accountToken"`
			Days         int    `json:"days"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ID == "" || in.ProductID == "" {
			http.Error(w, `{"error":"id와 productId가 필요하다"}`, http.StatusBadRequest)
			return
		}
		fake.Purchases[in.ID] = fakePurchase(in.ID, in.ProductID, in.AccountToken, in.Days)
		_ = json.NewEncoder(w).Encode(map[string]any{"proof": in.ID})
	}
}

func fakePurchase(id, product, accountToken string, days int) iap.Purchase {
	p := iap.Purchase{Route: iap.RouteApple, TransactionID: id, OriginalTransactionID: id, BundleID: appID, ProductID: product,
		AccountToken: accountToken, State: iap.StatePaid, Env: iap.EnvProduction, PurchasedAt: time.Now().UTC(), Acknowledged: true}
	if days > 0 {
		p.ExpiresAt, p.AutoRenew = time.Now().UTC().AddDate(0, 0, days), true
	}
	return p
}
