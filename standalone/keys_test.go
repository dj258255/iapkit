package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func keysCmd(t *testing.T, e *env, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := runKeys(context.Background(), e.db, args, &out); err != nil {
		t.Fatalf("keys %v: %v", args, err)
	}
	return strings.TrimSpace(out.String())
}

func withKey(key string) map[string]string { return map[string]string{headerSecret: key} }

// 키를 만들면 바로 받고, 만료·삭제하면 막고, 환경 변수 비밀은 이름 "env"로 계속 받는다
func TestServiceKeys(t *testing.T) {
	old := keyRecheck
	keyRecheck = 0 // 매 요청 DB를 다시 본다(만료·삭제가 바로 보이게)
	t.Cleanup(func() { keyRecheck = old })
	e := newEnv(t, fakeCfg())
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	get := func(hdr map[string]string) int {
		code, _ := e.call("GET", "/v1/users/7/entitlements", hdr, nil)
		return code
	}

	a := keysCmd(t, e, "add", "app-a")
	if !strings.HasPrefix(a, keyPrefix) || len(a) != len(keyPrefix)+64 {
		t.Fatalf("키 모양 %q", a)
	}
	if c := get(withKey(a)); c != 200 {
		t.Fatalf("만든 키를 바로 못 씀 %d", c)
	}
	if c := get(withKey(testSecret)); c != 200 {
		t.Fatalf("환경 변수 비밀 %d", c)
	}
	// 같은 모양의 모르는 키, 옛 비밀을 바꾼 값
	if c := get(withKey(keyPrefix + strings.Repeat("0", 64))); c != http.StatusUnauthorized {
		t.Fatalf("모르는 키 %d", c)
	}
	// 앞으로 만료될 키는 그때까지 받는다
	b := keysCmd(t, e, "add", "app-b", "-expires", "1h")
	if c := get(withKey(b)); c != 200 {
		t.Fatalf("만료 전 키 %d", c)
	}
	keysCmd(t, e, "expire", "app-a", "-in", "0")
	if c := get(withKey(a)); c != http.StatusUnauthorized {
		t.Fatalf("만료한 키 %d", c)
	}
	keysCmd(t, e, "delete", "app-b")
	if c := get(withKey(b)); c != http.StatusUnauthorized {
		t.Fatalf("지운 키 %d", c)
	}
	// 목록에는 원문과 해시가 없고 마지막 사용 시각이 있다
	list := keysCmd(t, e, "list")
	if strings.Contains(list, a[len(keyPrefix):]) || !strings.Contains(list, "app-a") {
		t.Fatalf("목록 %q", list)
	}
	var used int
	if err := e.db.QueryRow(context.Background(), `SELECT count(*) FROM iapsrv_keys WHERE last_used_at IS NOT NULL`).Scan(&used); err != nil || used != 1 {
		t.Fatalf("마지막 사용 시각 used=%d err=%v", used, err)
	}
	// 요청 로그에 키 이름이 있고 원문은 없다
	if !strings.Contains(logs.String(), "key=app-a") || !strings.Contains(logs.String(), "key=env") || strings.Contains(logs.String(), a) {
		t.Fatalf("요청 로그 %q", logs.String())
	}

	// 잘못된 명령
	for _, args := range [][]string{
		{"add", "env"}, {"add", "Bad Name"}, {"add", ""}, {"add", "app-a"}, // 이미 있는 이름
		{"expire", "nope"}, {"delete", "nope"}, {"add", "x", "-expires", "-1h"}, {"what"},
	} {
		if err := runKeys(context.Background(), e.db, args, &bytes.Buffer{}); err == nil {
			t.Errorf("keys %v가 성공했다", args)
		}
	}
}

// 끝 기준(#94): 키를 바꾸는 동안 요청이 한 건도 실패하지 않는다.
// 부르는 쪽 여럿이 계속 요청하는 중에 새 키 만들기 → 부르는 쪽을 새 키로 바꾸기 → 옛 키 만료를 한다.
func TestKeyRotationNoFailure(t *testing.T) {
	e := newEnv(t, fakeCfg())
	log.SetOutput(&bytes.Buffer{})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var cur atomic.Value
	cur.Store(keysCmd(t, e, "add", "app-2026a"))

	var fails, total atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				code, _ := e.call("GET", "/v1/users/7/units", withKey(cur.Load().(string)), nil)
				total.Add(1)
				if code != 200 {
					fails.Add(1)
				}
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	next := keysCmd(t, e, "add", "app-2026b")
	time.Sleep(50 * time.Millisecond)
	cur.Store(next) // 부르는 쪽이 새 키로 바꿈
	time.Sleep(50 * time.Millisecond)
	// 모든 부르는 쪽이 바꾼 뒤 옛 키를 만료한다. 진행 중이던 옛 키 요청이 끝나도록 잠깐 기다린다
	time.Sleep(20 * time.Millisecond)
	keysCmd(t, e, "expire", "app-2026a", "-in", "0")
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
	if fails.Load() != 0 || total.Load() < 50 {
		t.Fatalf("바꾸는 동안 실패 %d / %d", fails.Load(), total.Load())
	}
}

// 서비스 키 테이블에 키가 있으면 환경 변수 비밀 없이 켜진다. 둘 다 없으면 켜지지 않는다
func TestStartWithoutEnvSecret(t *testing.T) {
	db := testDB(t)
	cfg := fakeCfg()
	cfg.Secret = ""
	if _, _, err := build(context.Background(), db, cfg, fakeStores(appID)); err == nil {
		t.Fatal("키가 하나도 없는데 켜졌다")
	}
	var out bytes.Buffer
	if err := runKeys(context.Background(), db, []string{"add", "app"}, &out); err != nil {
		t.Fatal(err)
	}
	h, _, err := build(context.Background(), db, cfg, fakeStores(appID))
	if err != nil {
		t.Fatal(err)
	}
	log.SetOutput(&bytes.Buffer{})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	for _, c := range []struct {
		key  string
		want int
	}{{strings.TrimSpace(out.String()), 200}, {"", 401}, {testSecret, 401}} {
		req, _ := http.NewRequest("GET", "/v1/users/7/units", nil)
		req.Header.Set(headerSecret, c.key)
		rec := &recorder{h: http.Header{}}
		h.ServeHTTP(rec, req)
		if rec.code != c.want {
			t.Errorf("키 %.8q → %d (%d이어야 한다)", c.key, rec.code, c.want)
		}
	}
}

type recorder struct {
	h    http.Header
	code int
}

func (r *recorder) Header() http.Header { return r.h }
func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = 200
	}
	return len(b), nil
}
func (r *recorder) WriteHeader(c int) { r.code = c }

// GET /v1/events: 구매가 이벤트로 나오고, 커서로 이어 읽고, 틀린 값은 400
func TestStandaloneEvents(t *testing.T) {
	e := newEnv(t, fakeCfg())
	log.SetOutput(&bytes.Buffer{})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	code, first := e.call("GET", "/v1/events?limit=500", app(""), nil)
	if code != 200 {
		t.Fatalf("events %d %v", code, first)
	}
	// 앞에 다른 이벤트가 없다(시험마다 스키마가 새로 만들어진다)
	if evs, _ := first["events"].([]any); len(evs) != 0 {
		t.Fatalf("빈 스키마에 이벤트 %v", evs)
	}
	if code, b := e.call("POST", "/v1/users/42/spend", app(""), map[string]any{"amount": 1, "key": "k"}); code != 409 {
		t.Fatalf("spend %d %v", code, b) // 산 것이 없음. 이벤트는 생기지 않는다
	}
	if _, err := e.db.Exec(context.Background(), `INSERT INTO users(id) VALUES (42) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(context.Background(), `INSERT INTO iap_grants(user_id, entitlement, reason, granted_by) VALUES (42,'pro','시험','t')`); err != nil {
		t.Fatal(err)
	}
	// 다른 패키지 시험의 트랜잭션이 열려 있으면 끝날 때까지 내주지 않는다(spec.md 14.3). 30초까지 다시 본다
	var page map[string]any
	var evs []any
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		code, page = e.call("GET", "/v1/events", app(""), nil)
		evs, _ = page["events"].([]any)
		if code != 200 || len(evs) > 0 || time.Now().After(end) {
			break
		}
	}
	if code != 200 || len(evs) != 1 {
		t.Fatalf("지급 뒤 events %d %v", code, page)
	}
	ev := evs[0].(map[string]any)
	if ev["userId"] != "42" || ev["reason"] != "grant" || ev["type"] != "entitlements.changed" || page["next"] != ev["cursor"] {
		t.Fatalf("이벤트 %v", page)
	}
	if code, page = e.call("GET", "/v1/events?after="+page["next"].(string), app(""), nil); code != 200 || len(page["events"].([]any)) != 0 {
		t.Fatalf("이어 읽기 %d %v", code, page)
	}
	for _, q := range []string{"after=x", "after=1.2.3", "limit=0", "limit=501", "limit=a"} {
		if code, _ := e.call("GET", "/v1/events?"+q, app(""), nil); code != 400 {
			t.Errorf("%s → %d", q, code)
		}
	}
}
