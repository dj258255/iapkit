package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 예제 서버를 조립해 구매 제출부터 권한 조회까지 따라간다. README의 curl 순서와 같다.
// 다른 시험과 섞이지 않게 스키마를 따로 만들어 그 안에서 돈다.
func TestExampleFlow(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("iapkit_example_%d_%d", os.Getpid(), time.Now().UnixNano()%1_000_000)
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	stores := fakeStores()
	fake := stores[iap.RouteApple].(*iap.Fake)
	h, kit, err := build(ctx, db, stores, false)
	if err != nil {
		t.Fatal(err)
	}
	if !kit.Enabled() {
		t.Fatal("스토어를 넣었는데 결제가 꺼져 있다")
	}
	// 두 번 조립해도 된다(서버를 다시 켜는 경우): Migrate와 Seed는 이미 한 일을 건너뛴다
	if _, _, err = build(ctx, db, stores, false); err != nil {
		t.Fatalf("다시 조립: %v", err)
	}

	call := func(method, path, user string, body any) (int, map[string]any) {
		t.Helper()
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		if user != "" {
			req.Header.Set("X-User", user)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// 1. 로그인 없이는 401
	if code, _ := call("GET", "/iap/me", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("로그인 없이 /iap/me: %d", code)
	}
	// 2. 처음에는 권한이 없다. 스토어에 넘길 계정 연결 값을 받는다
	code, me := call("GET", "/iap/me", "7", nil)
	if code != 200 {
		t.Fatalf("/iap/me %d %v", code, me)
	}
	if list, _ := me["entitlements"].([]any); len(list) != 0 {
		t.Fatalf("사기 전인데 권한이 있다: %v", me)
	}
	token, _ := me["accountToken"].(string)
	if token == "" {
		t.Fatalf("계정 연결 값이 없다: %v", me)
	}

	// 3. 구독을 산다(스토어에 거래가 생긴다) → 앱이 증거를 서버에 낸다 → 권한이 생긴다
	fake.Purchases["sub-1"] = fakePurchase("sub-1", "com.example.pro", token, 30)
	if code, body := call("POST", "/iap/purchases", "7", map[string]any{"route": "apple", "productId": "com.example.pro", "proof": "sub-1"}); code != 200 {
		t.Fatalf("구독 제출 %d %v", code, body)
	}
	_, me = call("GET", "/iap/me", "7", nil)
	if list, _ := me["entitlements"].([]any); len(list) != 1 || list[0] != "pro" {
		t.Fatalf("구독 뒤 권한: %v", me)
	}

	// 4. 같은 증거를 또 내도 한 번만 준다(앱이 다시 보내는 경우)
	if code, body := call("POST", "/iap/purchases", "7", map[string]any{"route": "apple", "productId": "com.example.pro", "proof": "sub-1"}); code != 200 {
		t.Fatalf("같은 구독 다시 제출 %d %v", code, body)
	}

	// 5. 코인 100개를 산다 → 수량이 쌓인다. 같은 거래를 또 내도 100개 그대로다
	fake.Purchases["coin-1"] = fakePurchase("coin-1", "com.example.coins.100", token, 0)
	for i := 0; i < 2; i++ {
		if code, body := call("POST", "/iap/purchases", "7", map[string]any{"route": "apple", "productId": "com.example.coins.100", "proof": "coin-1"}); code != 200 {
			t.Fatalf("코인 제출(%d번째) %d %v", i+1, code, body)
		}
	}
	_, me = call("GET", "/iap/me", "7", nil)
	units, _ := me["unitsByTarget"].(map[string]any)
	var total float64
	for _, v := range units {
		n, _ := v.(float64)
		total += n
	}
	if total != 100 {
		t.Fatalf("코인 수량이 100이 아니다: %v", me)
	}

	// 6. 스토어에 없는 거래는 주지 않는다
	if code, body := call("POST", "/iap/purchases", "7", map[string]any{"route": "apple", "productId": "com.example.pro", "proof": "nothing"}); code == 200 {
		t.Fatalf("없는 거래가 통과했다: %v", body)
	}
	// 7. 다른 사용자는 권한이 없다
	_, other := call("GET", "/iap/me", "8", nil)
	if list, _ := other["entitlements"].([]any); len(list) != 0 {
		t.Fatalf("다른 사용자에게 권한이 있다: %v", other)
	}
}
