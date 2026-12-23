// example은 iapkit을 붙인 가장 작은 서버다. 읽는 순서: build(조립) → main(켜기) → app_test.go(구매 제출부터 권한 조회까지).
// 로그인과 가짜 구매 등록(/dev/*)은 보여 주기용이다. 실제 앱에서는 자기 인증으로 바꾸고 /dev 경로는 두지 않는다.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/dj258255/iapkit/kit"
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
	// 앱의 사용자 테이블. 이미 있는 앱은 이 줄이 필요 없다. 이름이 users(id)가 아니면 Migrate와 New에 iapkit.WithUsers를 준다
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
	// 운영 지표(이슈 #52). 앱이 쓰는 지표 라이브러리가 있으면 그것으로 Metrics를 채운다. 여기서는 GET /metrics의 글로 보여 준다
	metrics := newTextMetrics()
	kit.Metrics = metrics

	// 앱의 테이블: 쓴 코인. 산 코인의 사본은 두지 않는다(원장에서 읽는다)
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS coin_spent (user_id BIGINT PRIMARY KEY REFERENCES users(id), spent INT NOT NULL DEFAULT 0)`); err != nil {
		return nil, nil, err
	}

	mux := http.NewServeMux()
	kit.Routes(mux)
	mux.Handle("GET /metrics", metrics)
	mux.HandleFunc("POST /spend", spend(db, kit))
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

var errNotEnough = errors.New("코인이 모자란다")

// spendCoins는 코인을 쓴다. 결제 원장과 앱 테이블을 한 트랜잭션에서 다루는 본보기다.
// 잔액 = 원장의 산 수량(kit.Units) − 쓴 양(coin_spent). 사용자 줄을 먼저 잠가서
// 같은 사용자의 다른 쓰기, 키트의 지급·환불과 차례로 일어난다(동시에 두 번 써도 잔액을 넘지 않는다).
func spendCoins(ctx context.Context, db *pgxpool.Pool, kit *iapkit.Kit, user int64, amount int) (left int, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	// 잠금 순서: 사용자 줄이 늘 먼저다
	if err = kit.LockUser(ctx, tx, user); err != nil {
		return 0, err
	}
	bought, err := kit.Units(ctx, tx, user, "")
	if err != nil {
		return 0, err
	}
	var spent int
	if err = tx.QueryRow(ctx, `INSERT INTO coin_spent(user_id) VALUES ($1) ON CONFLICT (user_id) DO UPDATE SET user_id = EXCLUDED.user_id RETURNING spent`, user).Scan(&spent); err != nil {
		return 0, err
	}
	// 환불로 산 수량이 줄면 잔액이 음수일 수 있다. 그때는 더 쓰지 못한다(이미 쓴 것을 어떻게 할지는 앱이 정한다)
	if bought-spent < amount {
		return bought - spent, errNotEnough
	}
	if _, err = tx.Exec(ctx, `UPDATE coin_spent SET spent = spent + $2 WHERE user_id = $1`, user, amount); err != nil {
		return 0, err
	}
	return bought - spent - amount, tx.Commit(ctx)
}

// spend는 POST /spend {"amount":60} 이다. 응답 200 {"left":40}, 모자라면 409 {"error":"...", "left":n}
func spend(db *pgxpool.Pool, kit *iapkit.Kit) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := kit.Auth(w, r)
		if !ok {
			return
		}
		var in struct {
			Amount int `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Amount <= 0 {
			http.Error(w, `{"error":"amount는 1 이상"}`, http.StatusBadRequest)
			return
		}
		left, err := spendCoins(r.Context(), db, kit, user, in.Amount)
		switch {
		case errors.Is(err, errNotEnough):
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "left": left})
		case err != nil:
			http.Error(w, `{"error":"db"}`, http.StatusInternalServerError)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"left": left})
		}
	}
}
