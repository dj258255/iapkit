package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/dj258255/iapkit/kit"
)

// spec.md 15.5: 계정 삭제

// count는 SQL 한 줄의 정수 결과다.
func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// 산 것·쓴 것·운영자 지급이 있는 사용자를 지우면: 결제 기록과 쓴 기록은 주인 없이 남고, 연결 값·예약·지급은 없다.
// 두 번 지워도 둘 다 204, delete 이벤트는 한 건. 지운 번호로는 다시 만들 수 없다(410)
func TestDeleteUser(t *testing.T) {
	e := newEnv(t, fakeCfg())
	_, me := e.call("GET", "/iap/me", app("7"), nil)
	token, _ := me["accountToken"].(string)
	e.call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "sub-1", "productId": "com.example.pro", "accountToken": token, "days": 30})
	e.call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "coin-1", "productId": "com.example.coins.100", "accountToken": token})
	for _, p := range [][2]string{{"com.example.pro", "sub-1"}, {"com.example.coins.100", "coin-1"}} {
		if code, b := e.call("POST", "/iap/purchases", app("7"), map[string]any{"route": "apple", "productId": p[0], "proof": p[1]}); code != 200 {
			t.Fatalf("제출 %s %d %v", p[1], code, b)
		}
	}
	if code, b := e.call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 10, "key": "k1"}); code != 200 {
		t.Fatalf("spend %d %v", code, b)
	}
	e.call("POST", "/iap/intent", app("7"), map[string]any{"route": "apple", "productId": "com.example.coins.100"})
	if _, err := e.db.Exec(context.Background(), `INSERT INTO iap_grants(user_id, entitlement, reason, granted_by) VALUES (7,'pro','시험','t')`); err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT count(*) FROM iap_account_tokens WHERE user_id = 7`) == 0 {
		t.Fatal("시험 준비: 연결 값이 없다")
	}

	for i := 0; i < 2; i++ {
		if code, b := e.call("DELETE", "/v1/users/7", app(""), nil); code != http.StatusNoContent || len(b) != 0 {
			t.Fatalf("%d번째 DELETE %d %v", i+1, code, b)
		}
	}
	if n := e.count(`SELECT count(*) FROM iap_events WHERE user_id = '7' AND reason = 'delete'`); n != 1 {
		t.Fatalf("delete 이벤트 %d건", n)
	}
	// 주인이 없어진 줄에는 다른 이벤트(refund, expire 등)를 쓰지 않는다(15.4)
	if n := e.count(`SELECT count(*) FROM iap_events WHERE user_id = '7' AND reason NOT IN ('purchase','grant','delete')`); n != 0 {
		t.Fatalf("삭제 때 다른 이벤트 %d건", n)
	}
	for sql, want := range map[string]int{
		`SELECT count(*) FROM users WHERE id = 7`:                                       0,
		`SELECT count(*) FROM iap_account_tokens WHERE user_id = 7`:                     0,
		`SELECT count(*) FROM iap_reservations WHERE user_id = 7`:                       0,
		`SELECT count(*) FROM iap_grants WHERE user_id = 7`:                             0,
		`SELECT count(*) FROM iap_purchases WHERE transaction_id IN ('sub-1','coin-1')`: 2,
		`SELECT count(*) FROM iap_purchases WHERE user_id IS NOT NULL`:                  0,
		`SELECT count(*) FROM iap_subscriptions WHERE user_id IS NULL`:                  1,
		`SELECT count(*) FROM iapsrv_spends WHERE user_id IS NULL AND spend_key = 'k1'`: 1,
		`SELECT count(*) FROM iapsrv_deleted_users WHERE id = 7`:                        1,
	} {
		if got := e.count(sql); got != want {
			t.Errorf("%s = %d, 기대 %d", sql, got, want)
		}
	}
	// 지운 번호: 사용자를 만드는 요청은 410, 읽기는 처음 보는 번호와 같은 빈 값
	if code, b := e.call("GET", "/iap/me", app("7"), nil); code != http.StatusGone || b["error"] != "iap_user_deleted" {
		t.Fatalf("지운 번호 /iap/me %d %v", code, b)
	}
	if code, b := e.call("POST", "/v1/users/7/spend", app(""), map[string]any{"amount": 1, "key": "k2"}); code != http.StatusGone {
		t.Fatalf("지운 번호 spend %d %v", code, b)
	}
	if code, b := e.call("GET", "/v1/users/7/entitlements", app(""), nil); code != 200 || len(b["entitlements"].([]any)) != 0 {
		t.Fatalf("지운 번호 entitlements %d %v", code, b)
	}
	if code, b := e.call("GET", "/v1/users/7/units", app(""), nil); code != 200 || b["bought"] != float64(0) || b["spent"] != float64(0) {
		t.Fatalf("지운 번호 units %d %v", code, b)
	}
	if e.count(`SELECT count(*) FROM users WHERE id = 7`) != 0 {
		t.Fatal("지운 번호가 되살아남")
	}
}

// 처음 보는 번호의 DELETE도 204이고 표시를 남긴다(늦게 온 요청). 이벤트는 없다(지운 줄이 없다)
func TestDeleteUnknownUser(t *testing.T) {
	e := newEnv(t, fakeCfg())
	if code, _ := e.call("DELETE", "/v1/users/99", app(""), nil); code != http.StatusNoContent {
		t.Fatalf("DELETE %d", code)
	}
	if code, b := e.call("GET", "/iap/me", app("99"), nil); code != http.StatusGone || b["error"] != "iap_user_deleted" {
		t.Fatalf("/iap/me %d %v", code, b)
	}
	if n := e.count(`SELECT count(*) FROM iap_events WHERE user_id = '99'`); n != 0 {
		t.Fatalf("이벤트 %d건", n)
	}
	for _, p := range []string{"/v1/users/0", "/v1/users/x", "/v1/users/-1"} {
		if code, _ := e.call("DELETE", p, app(""), nil); code != http.StatusBadRequest {
			t.Errorf("%s → %d", p, code)
		}
	}
	if code, _ := e.call("DELETE", "/v1/users/5", map[string]string{headerSecret: "틀림"}, nil); code != http.StatusUnauthorized {
		t.Errorf("키 없이 DELETE → %d", code)
	}
}

// 삭제와 사용자 만들기를 동시에 돌려도 지운 번호가 되살아나지 않는다
func TestDeleteRacesCreate(t *testing.T) {
	e := newEnv(t, fakeCfg())
	for id := 100; id < 130; id++ {
		user := fmt.Sprint(id)
		var wg sync.WaitGroup
		codes := make(chan int, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i == 3 {
					code, _ := e.call("DELETE", "/v1/users/"+user, app(""), nil)
					codes <- code
					return
				}
				code, _ := e.call("GET", "/iap/me", app(user), nil)
				codes <- code
			}(i)
		}
		wg.Wait()
		close(codes)
		for c := range codes {
			// 404: 사용자 줄을 확인한 뒤 키트가 잠그기 전에 삭제가 커밋된 경우(spec.md 15.3 "삭제가 먼저 커밋되면")
			if c != 200 && c != http.StatusGone && c != http.StatusNoContent && c != http.StatusNotFound {
				t.Fatalf("사용자 %s: 응답 %d", user, c)
			}
		}
		if n := e.count(`SELECT count(*) FROM users WHERE id = $1`, id); n != 0 {
			t.Fatalf("사용자 %s가 삭제 뒤에 다시 생김", user)
		}
	}
}

// v0.12까지의 iapsrv_spends(NOT NULL, ON DELETE 규칙 없음)를 켤 때 고친다. 쓴 기록은 그대로다
func TestSpendsForeignKeyUpgrade(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	for _, sql := range []string{
		`CREATE TABLE users (id BIGINT PRIMARY KEY)`,
		`INSERT INTO users VALUES (5)`,
		`CREATE TABLE iapsrv_spends (id BIGSERIAL PRIMARY KEY, user_id BIGINT NOT NULL REFERENCES users(id),
			amount INT NOT NULL CHECK (amount > 0), spend_key TEXT NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now(), UNIQUE (user_id, spend_key))`,
		`INSERT INTO iapsrv_spends(user_id, amount, spend_key) VALUES (5, 3, 'old')`,
	} {
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ { // 두 번 켜도 같다
		if _, _, err := build(ctx, db, fakeCfg(), fakeStores(appID)); err != nil {
			t.Fatal(err)
		}
	}
	var rules string
	if err := db.QueryRow(ctx, `SELECT string_agg(confdeltype::text, '') FROM pg_constraint WHERE conrelid = 'iapsrv_spends'::regclass AND contype = 'f'`).Scan(&rules); err != nil || rules != "n" {
		t.Fatalf("외래 키 규칙 %q %v", rules, err)
	}
	e := &env{t: t, db: db}
	if _, err := db.Exec(ctx, `DELETE FROM users WHERE id = 5`); err != nil {
		t.Fatalf("고친 뒤 삭제: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM iapsrv_spends WHERE user_id IS NULL AND spend_key = 'old'`); n != 1 {
		t.Fatalf("쓴 기록 %d", n)
	}
}

// 5년이 지난 주인 없는 쓴 기록과 삭제 표시만 지운다
func TestPurgeDeleted(t *testing.T) {
	e := newEnv(t, fakeCfg())
	ctx := context.Background()
	for _, sql := range []string{
		`INSERT INTO users VALUES (1)`,
		`INSERT INTO iapsrv_spends(user_id, amount, spend_key, created_at) VALUES
			(NULL, 1, 'old', now() - interval '6 years'), (NULL, 1, 'new', now() - interval '4 years'), (1, 1, 'mine', now() - interval '6 years')`,
		`INSERT INTO iapsrv_deleted_users(id, deleted_at) VALUES (2, now() - interval '6 years'), (3, now())`,
	} {
		if _, err := e.db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	s, m, err := purgeDeleted(ctx, e.db)
	if err != nil || s != 1 || m != 1 {
		t.Fatalf("정리 %d %d %v", s, m, err)
	}
	if n := e.count(`SELECT count(*) FROM iapsrv_spends WHERE spend_key IN ('new','mine')`); n != 2 {
		t.Fatalf("남은 쓴 기록 %d", n)
	}
	if n := e.count(`SELECT count(*) FROM iapsrv_deleted_users WHERE id = 3`); n != 1 {
		t.Fatal("최근 삭제 표시가 지워짐")
	}
}

// 앱 서버가 넘긴 X-Request-Id가 응답 헤더와 delete 이벤트에 실린다(spec.md 2.6). 인증에 막힌 요청도 헤더가 있다
func TestRequestIDThroughStandalone(t *testing.T) {
	e := newEnv(t, fakeCfg())
	e.call("GET", "/iap/me", app("9"), nil)
	req := httptest.NewRequest("DELETE", "/v1/users/9", nil)
	for k, v := range app("") {
		req.Header.Set(k, v)
	}
	req.Header.Set(iapkit.RequestIDHeader, "user-svc:del-9")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get(iapkit.RequestIDHeader) != "user-svc:del-9" {
		t.Fatalf("DELETE %d, 헤더 %q", rec.Code, rec.Header().Get(iapkit.RequestIDHeader))
	}
	if n := e.count(`SELECT count(*) FROM iap_events WHERE user_id = '9' AND reason = 'delete' AND request_id = 'user-svc:del-9'`); n != 1 {
		t.Fatalf("요청 ID가 실린 delete 이벤트 %d건", n)
	}
	noauth := httptest.NewRecorder()
	e.h.ServeHTTP(noauth, httptest.NewRequest("GET", "/v1/users/9/units", nil))
	if noauth.Code != http.StatusUnauthorized || noauth.Header().Get(iapkit.RequestIDHeader) == "" {
		t.Fatalf("인증 없는 요청 %d, 헤더 %q", noauth.Code, noauth.Header().Get(iapkit.RequestIDHeader))
	}
}
