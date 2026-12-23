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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dj258255/iapkit/kit"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	testSecret = "test-shared-secret-0123456789abcdef"
	testAdmin  = "test-admin-secret-0123456789abcdef"
)

var testCatalog = iapkit.Catalog{
	Subscriptions: []iapkit.Subscription{{Route: "apple", ProductID: "com.example.pro", Entitlement: "pro"}},
	OneTimes:      []iapkit.OneTime{{Route: "apple", ProductID: "com.example.coins.100", Units: 100}},
}

// 시험마다 스키마를 따로 만들어 그 안에서 돈다(다른 시험과 섞이지 않게)
func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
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
	schema := fmt.Sprintf("iapkit_standalone_%d_%d", os.Getpid(), time.Now().UnixNano()%1_000_000)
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
	return db
}

type env struct {
	t    *testing.T
	h    http.Handler
	kit  *iapkit.Kit
	db   *pgxpool.Pool
	cfg  config
	call func(method, path string, hdr map[string]string, body any) (int, map[string]any)
}

func newEnv(t *testing.T, cfg config) *env {
	t.Helper()
	db := testDB(t)
	stores := fakeStores(appID)
	h, kit, err := build(context.Background(), db, cfg, stores)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, h: h, kit: kit, db: db, cfg: cfg}
	e.call = func(method, path string, hdr map[string]string, body any) (int, map[string]any) {
		t.Helper()
		var data []byte
		if body != nil {
			data, _ = json.Marshal(body)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	return e
}

func fakeCfg() config {
	return config{Secret: testSecret, AdminSecret: testAdmin, Fake: true, Catalog: testCatalog}
}

func app(user string) map[string]string {
	h := map[string]string{headerSecret: testSecret}
	if user != "" {
		h[headerUser] = user
	}
	return h
}

// 구매 제출부터 권한 조회, 수량 조회와 차감까지(README의 순서와 같다)
func TestStandaloneFlow(t *testing.T) {
	e := newEnv(t, fakeCfg())
	call := e.call
	// 다시 조립해도 된다(서버를 다시 켜는 경우)
	if _, _, err := build(context.Background(), e.db, e.cfg, fakeStores(appID)); err != nil {
		t.Fatalf("다시 조립: %v", err)
	}

	// 처음 보는 사용자: 권한 없음, 계정 연결 값을 받는다
	code, me := call("GET", "/iap/me", app("7"), nil)
	if code != 200 {
		t.Fatalf("/iap/me %d %v", code, me)
	}
	token, _ := me["accountToken"].(string)
	if token == "" {
		t.Fatalf("계정 연결 값이 없다: %v", me)
	}
	if list, _ := me["entitlements"].([]any); len(list) != 0 {
		t.Fatalf("사기 전인데 권한이 있다: %v", me)
	}

	// 가짜 스토어에 거래를 넣고 구독을 제출한다
	if code, body := call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "sub-1", "productId": "com.example.pro", "accountToken": token, "days": 30}); code != 200 {
		t.Fatalf("가짜 구매 %d %v", code, body)
	}
	if code, body := call("POST", "/iap/purchases", app("7"), map[string]any{"route": "apple", "productId": "com.example.pro", "proof": "sub-1"}); code != 200 {
		t.Fatalf("구독 제출 %d %v", code, body)
	}
	// 앱 서버가 부르는 경로: 권한 조회
	code, ent := call("GET", "/v1/users/7/entitlements", app(""), nil)
	if list, _ := ent["entitlements"].([]any); code != 200 || len(list) != 1 || list[0] != "pro" {
		t.Fatalf("권한 조회 %d %v", code, ent)
	}
	// 모르는 사용자는 빈 목록이고, 조회가 사용자를 만들지 않는다
	code, ent = call("GET", "/v1/users/999/entitlements", app(""), nil)
	if list, ok := ent["entitlements"].([]any); code != 200 || !ok || len(list) != 0 {
		t.Fatalf("모르는 사용자 권한 조회 %d %v", code, ent)
	}
	var n int
	if err := e.db.QueryRow(context.Background(), `SELECT count(*) FROM users WHERE id = 999`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("읽기 경로가 사용자를 만들었다 n=%d err=%v", n, err)
	}

	// 코인 100개: 같은 거래를 두 번 내도 100개
	call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "coin-1", "productId": "com.example.coins.100", "accountToken": token})
	for i := 0; i < 2; i++ {
		if code, body := call("POST", "/iap/purchases", app("7"), map[string]any{"route": "apple", "productId": "com.example.coins.100", "proof": "coin-1"}); code != 200 {
			t.Fatalf("코인 제출 %d %v", code, body)
		}
	}
	if code, u := call("GET", "/v1/users/7/units", app(""), nil); code != 200 || u["bought"] != float64(100) || u["left"] != float64(100) {
		t.Fatalf("수량 조회 %d %v", code, u)
	}
	// 차감: 60개는 되고, 같은 key 다시는 한 번만 차감, 모자라면 409, 같은 key에 다른 양은 422
	if code, b := call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 60, "key": "order-1"}); code != 200 || b["left"] != float64(40) || b["replayed"] != false {
		t.Fatalf("60개 쓰기 %d %v", code, b)
	}
	if code, b := call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 60, "key": "order-1"}); code != 200 || b["left"] != float64(40) || b["replayed"] != true {
		t.Fatalf("같은 key 다시 %d %v", code, b)
	}
	if code, _ := call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 10, "key": "order-1"}); code != http.StatusUnprocessableEntity {
		t.Fatalf("같은 key 다른 양 %d", code)
	}
	if code, b := call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 60, "key": "order-2"}); code != http.StatusConflict || b["left"] != float64(40) {
		t.Fatalf("모자란데 쓰기 %d %v", code, b)
	}
	// 잘못된 요청
	for _, body := range []map[string]any{{"amount": 0, "key": "k"}, {"amount": 5}, {"amount": 5, "key": strings.Repeat("k", 129)}} {
		if code, _ := call("POST", "/v1/users/7/spend", app(""), body); code != http.StatusBadRequest {
			t.Fatalf("잘못된 차감 요청 %v → %d", body, code)
		}
	}
	// 모르는 사용자 차감은 409(사용자를 만들지 않는다)
	if code, _ := call("POST", "/v1/users/999/spend", app(""), map[string]any{"amount": 1, "key": "x"}); code != http.StatusConflict {
		t.Fatalf("모르는 사용자 차감 %d", code)
	}
	if err := e.db.QueryRow(context.Background(), `SELECT count(*) FROM users WHERE id = 999`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("차감 경로가 사용자를 만들었다 n=%d", n)
	}
	// 사용자 번호 형식
	if code, _ := call("GET", "/v1/users/abc/units", app(""), nil); code != http.StatusBadRequest {
		t.Fatalf("잘못된 번호 %d", code)
	}
}

// 비밀이 없거나 틀리면 어떤 경로도 상태를 바꾸지 못한다
func TestStandaloneAuth(t *testing.T) {
	e := newEnv(t, fakeCfg())
	call := e.call
	paths := []struct{ method, path string }{
		{"GET", "/iap/me"}, {"POST", "/iap/purchases"}, {"POST", "/iap/intent"}, {"GET", "/iap/purchases"}, {"GET", "/iap/notices"},
		{"POST", "/iap/notices/read"}, {"POST", "/iap/intent/release"},
		{"GET", "/v1/users/7/entitlements"}, {"GET", "/v1/users/7/units"}, {"POST", "/v1/users/7/spend"}, {"GET", "/v1/events"},
		{"POST", "/dev/fake-purchase"},
		// 가짜 모드에서는 알림 주소도 비밀 뒤에 있다(가짜 스토어의 알림 해석은 서명을 보지 않는다)
		{"POST", "/iap/notifications/apple"},
	}
	for _, hdr := range []map[string]string{
		nil,
		{headerSecret: "wrong-secret-0123456789abcdef0123"},
		{headerSecret: testAdmin}, // 운영자 비밀로는 앱 경로를 열 수 없다
		{headerUser: "7"},         // 사용자 헤더만으로는 안 된다
		{"Authorization": "Bearer " + testSecret},
	} {
		for _, p := range paths {
			if code, _ := call(p.method, p.path, hdr, map[string]any{"id": "x", "productId": "com.example.pro"}); code != http.StatusUnauthorized {
				t.Errorf("%s %s 헤더 %v → %d (401이어야 한다)", p.method, p.path, hdr, code)
			}
		}
	}
	// 거절된 요청이 DB를 바꾸지 않았다
	var n int
	if err := e.db.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM iap_purchases) + (SELECT count(*) FROM iapsrv_spends)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("인증 실패 요청이 DB를 바꿨다 n=%d err=%v", n, err)
	}
	// 비밀은 맞는데 사용자 헤더가 없거나 틀리면 400
	for _, u := range []string{"", "0", "-3", "abc"} {
		if code, _ := call("GET", "/iap/me", app(u), nil); code != http.StatusBadRequest {
			t.Errorf("사용자 헤더 %q → %d", u, code)
		}
	}
	// /healthz는 비밀이 없어도 된다
	if code, b := call("GET", "/healthz", nil, nil); code != 200 || b["fake"] != true {
		t.Fatalf("healthz %d %v", code, b)
	}
	// 운영자 경로: 공유 비밀만으로는 404, 운영자 비밀이면 열린다
	for _, hdr := range []map[string]string{nil, app("7"), {headerAdmin: "wrong-secret-0123456789abcdef0123"}} {
		if code, _ := call("GET", "/admin/iap/stats", hdr, nil); code != http.StatusNotFound {
			t.Errorf("운영자 경로 헤더 %v → %d (404여야 한다)", hdr, code)
		}
	}
	if code, _ := call("GET", "/admin/iap/stats", map[string]string{headerAdmin: testAdmin}, nil); code != 200 {
		t.Fatalf("운영자 비밀로 stats %d", code)
	}
	// 운영자 비밀을 안 정했으면 운영자 경로는 아무 값으로도 열리지 않는다
	cfg := fakeCfg()
	cfg.AdminSecret = ""
	e2 := newEnv(t, cfg)
	if code, _ := e2.call("GET", "/admin/iap/stats", map[string]string{headerAdmin: testAdmin, headerSecret: testSecret}, nil); code != http.StatusNotFound {
		t.Fatalf("운영자 비밀 없는 서버의 stats %d", code)
	}
}

// 가짜 모드가 아니면 가짜 경로가 아예 없고, 알림 주소는 비밀 없이 도달한다(스토어가 부르므로)
func TestGateRoutes(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	cfg := config{Secret: testSecret, AdminSecret: testAdmin}
	h := gate(ok, cfg, newKeyring(nil, cfg.Secret))
	do := func(path string, hdr map[string]string) int {
		req := httptest.NewRequest("POST", path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, p := range []string{"/iap/notifications/apple", "/iap/notifications/google", "/healthz"} {
		if c := do(p, nil); c != 204 {
			t.Errorf("%s 비밀 없이 %d", p, c)
		}
	}
	for _, p := range []string{"/iap/me", "/iap/purchases", "/v1/users/1/spend", "/dev/fake-purchase", "/something/new", "/iap/notifications/apple/x", "//iap/me"} {
		if c := do(p, nil); c != http.StatusUnauthorized {
			t.Errorf("%s 비밀 없이 %d (기본은 막힘이어야 한다)", p, c)
		}
	}
	if c := do("/admin/iap/stats", map[string]string{headerSecret: testSecret}); c != http.StatusNotFound {
		t.Errorf("공유 비밀로 운영자 경로 %d", c)
	}
	fake := cfg
	fake.Fake = true
	if c := do("/iap/notifications/apple", nil); c != 204 {
		t.Errorf("가짜 아닐 때 알림 %d", c)
	}
	h = gate(ok, fake, newKeyring(nil, fake.Secret))
	if c := do("/iap/notifications/apple", nil); c != http.StatusUnauthorized {
		t.Errorf("가짜 모드 알림 %d", c)
	}
}

const whSecret = "whsec_AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=" // 32바이트

func TestConfigValidate(t *testing.T) {
	good := config{Secret: testSecret, Fake: true}
	cases := []struct {
		name   string
		cfg    config
		real   int
		dbKeys int
		wantOK bool
	}{
		{"가짜", good, 0, 0, true},
		{"진짜", config{Secret: testSecret}, 1, 0, true},
		{"비밀도 키도 없음", config{Fake: true}, 0, 0, false},
		{"비밀 없이 키 테이블만", config{Fake: true}, 0, 1, true},
		{"짧은 비밀", config{Secret: "short", Fake: true}, 0, 0, false},
		{"키가 있어도 짧은 비밀은 안 됨", config{Secret: "short", Fake: true}, 0, 1, false},
		{"스토어 없음", config{Secret: testSecret}, 0, 0, false},
		{"가짜와 진짜 혼합", config{Secret: testSecret, Fake: true}, 1, 0, false},
		{"운영자 비밀이 같음", config{Secret: testSecret, AdminSecret: testSecret, Fake: true}, 0, 0, false},
		{"짧은 운영자 비밀", config{Secret: testSecret, AdminSecret: "short", Fake: true}, 0, 0, false},
		{"웹훅", config{Secret: testSecret, Fake: true, WebhookURL: "https://hooks.example/iap", WebhookSecrets: []string{whSecret}}, 0, 0, true},
		{"웹훅 키 없음", config{Secret: testSecret, Fake: true, WebhookURL: "https://hooks.example/iap"}, 0, 0, false},
		{"웹훅 키만", config{Secret: testSecret, Fake: true, WebhookSecrets: []string{whSecret}}, 0, 0, false},
		{"웹훅 주소 틀림", config{Secret: testSecret, Fake: true, WebhookURL: "hooks.example", WebhookSecrets: []string{whSecret}}, 0, 0, false},
		{"웹훅 키 짧음", config{Secret: testSecret, Fake: true, WebhookURL: "https://hooks.example/iap", WebhookSecrets: []string{"whsec_c2hvcnQ="}}, 0, 0, false},
	}
	for _, c := range cases {
		if err := c.cfg.validate(c.real, c.dbKeys); (err == nil) != c.wantOK {
			t.Errorf("%s: err=%v", c.name, err)
		}
	}
}

// 동시에 여러 번 써도 산 수량을 넘지 않는다
func TestStandaloneConcurrentSpend(t *testing.T) {
	e := newEnv(t, fakeCfg())
	_, me := e.call("GET", "/iap/me", app("7"), nil)
	token, _ := me["accountToken"].(string)
	e.call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "coin-1", "productId": "com.example.coins.100", "accountToken": token})
	if code, b := e.call("POST", "/iap/purchases", app("7"), map[string]any{"route": "apple", "productId": "com.example.coins.100", "proof": "coin-1"}); code != 200 {
		t.Fatalf("제출 %d %v", code, b)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	okN, conflictN := 0, 0
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, _ := e.call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 10, "key": fmt.Sprintf("k%d", i)})
			mu.Lock()
			defer mu.Unlock()
			switch code {
			case 200:
				okN++
			case http.StatusConflict:
				conflictN++
			default:
				t.Errorf("뜻밖의 응답 %d", code)
			}
		}(i)
	}
	wg.Wait()
	if okN != 10 || conflictN != 20 {
		t.Fatalf("성공 %d, 거절 %d (10, 20이어야 한다)", okN, conflictN)
	}
	if _, u := e.call("GET", "/v1/users/7/units", app(""), nil); u["left"] != float64(0) {
		t.Fatalf("남은 양 %v", u)
	}
}

// 환불되면 남은 양이 줄어 더 쓰지 못한다
func TestStandaloneRefundBlocksSpend(t *testing.T) {
	e := newEnv(t, fakeCfg())
	_, me := e.call("GET", "/iap/me", app("7"), nil)
	token, _ := me["accountToken"].(string)
	e.call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "coin-1", "productId": "com.example.coins.100", "accountToken": token})
	e.call("POST", "/iap/purchases", app("7"), map[string]any{"route": "apple", "productId": "com.example.coins.100", "proof": "coin-1"})
	if code, _ := e.call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 60, "key": "a"}); code != 200 {
		t.Fatalf("쓰기 %d", code)
	}
	if _, err := e.db.Exec(context.Background(), `UPDATE iap_purchases SET state = 'revoked', revoked_at = now() WHERE kind = 'product'`); err != nil {
		t.Fatal(err)
	}
	if code, b := e.call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 1, "key": "b"}); code != http.StatusConflict || b["left"] != float64(-60) {
		t.Fatalf("환불 뒤 쓰기 %d %v", code, b)
	}
}
