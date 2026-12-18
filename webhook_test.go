package iapkit

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Standard Webhooks 저장소의 시험 값(다른 언어 구현과 같은 서명이 나와야 받는 쪽이 기존 라이브러리로 확인할 수 있다)
func TestWebhookSignVector(t *testing.T) {
	got, err := WebhookSign("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", 1614265330, []byte(`{"test": 2432232314}`))
	if err != nil || got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Fatalf("서명 %q %v", got, err)
	}
	for _, bad := range []Webhook{
		{Name: "A", URL: "https://x", Secrets: []string{testWhSecret(1)}},
		{Name: "a", URL: "ftp://x", Secrets: []string{testWhSecret(1)}},
		{Name: "a", URL: "https://x"},
		{Name: "a", URL: "https://x", Secrets: []string{"whsec_c2hvcnQ="}},
	} {
		if webhookCheck(bad) == nil {
			t.Errorf("통과하면 안 됨: %+v", bad)
		}
	}
}

func testWhSecret(n byte) string {
	k := make([]byte, 32)
	for i := range k {
		k[i] = n
	}
	return "whsec_" + base64.StdEncoding.EncodeToString(k)
}

// whReceiver는 받는 쪽이다. 서명을 확인하고 받은 이벤트를 모은다. fail이 0보다 크면 그만큼 500으로 답한다
type whReceiver struct {
	mu     sync.Mutex
	got    []whGot
	fail   int
	secret string
	t      *testing.T
}

type whGot struct {
	id, user, reason, body string
}

func (rc *whReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	id, ts := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp")
	n, _ := strconv.ParseInt(ts, 10, 64)
	want, _ := WebhookSign(rc.secret, id, n, body)
	ok := false
	for _, s := range strings.Fields(r.Header.Get("webhook-signature")) {
		ok = ok || s == want
	}
	if !ok || time.Since(time.Unix(n, 0)) > 5*time.Minute {
		rc.t.Errorf("서명이나 시각이 틀림: %s", r.Header.Get("webhook-signature"))
		w.WriteHeader(400)
		return
	}
	var p webhookPayload
	if err := json.Unmarshal(body, &p); err != nil || p.Type != eventType || p.Data.ID != id {
		rc.t.Errorf("본문 %s", body)
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.fail > 0 {
		rc.fail--
		w.WriteHeader(500)
		return
	}
	rc.got = append(rc.got, whGot{id, p.Data.UserID, p.Data.Reason, string(body)})
	w.WriteHeader(204)
}

// of는 한 사용자의 받은 이벤트다(같은 스키마의 다른 시험이 남긴 이벤트는 거른다)
func (rc *whReceiver) of(user int64) []whGot {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	var out []whGot
	for _, g := range rc.got {
		if g.user == strconv.FormatInt(user, 10) {
			out = append(out, g)
		}
	}
	return out
}

func (e *iapEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func newWhEnv(t *testing.T, fail int) (*iapEnv, *whReceiver, Webhook) {
	return newWhEnvAfter(t, fail, nil)
}

// newWhEnvAfter는 before를 먼저 돌린 뒤 받는 곳을 켠다(켜기 전 이벤트를 만들려고)
func newWhEnvAfter(t *testing.T, fail int, before func(e *iapEnv)) (*iapEnv, *whReceiver, Webhook) {
	e := newIAPEnv(t)
	if before != nil {
		before(e)
	}
	rc := &whReceiver{secret: testWhSecret(2), fail: fail, t: t}
	ts := httptest.NewServer(rc)
	t.Cleanup(ts.Close)
	// 시험마다 다른 이름(같은 스키마를 여러 시험이 함께 쓴다). 서명 키 둘: 받는 쪽은 둘째만 안다(키 바꾸는 중)
	w := Webhook{Name: fmt.Sprintf("t%d", time.Now().UnixNano()), URL: ts.URL, Secrets: []string{testWhSecret(1), testWhSecret(2)}}
	e.srv.Webhooks = []Webhook{w}
	if err := e.srv.webhookRound(e.ctx, w); err != nil { // 상태 줄을 만든다(지금 끝에서 시작)
		t.Fatal(err)
	}
	return e, rc, w
}

func (e *iapEnv) grantEvents(user int64, n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		if _, err := e.db.Exec(e.ctx, `SELECT iap_event($1, $2)`, strconv.FormatInt(user, 10), []string{"grant", "renew", "refund"}[i%3]); err != nil {
			e.t.Fatal(err)
		}
	}
}

// 차례대로 한 번씩 간다. 처음 켠 받는 곳은 켜기 전 이벤트를 보내지 않는다
func TestWebhookDelivery(t *testing.T) {
	var before int64
	e, rc, w := newWhEnvAfter(t, 0, func(e *iapEnv) {
		_, before = e.user()
		tail := e.eventTail()
		e.grantEvents(before, 1)
		eventually(t, "켜기 전 이벤트가 보임", func() bool { got, _ := e.pullAll(tail); return len(got) > 0 })
	})
	_, user := e.user()
	e.grantEvents(user, 3)
	eventually(t, "세 건 도착", func() bool {
		if err := e.srv.webhookRound(e.ctx, w); err != nil {
			t.Fatal(err)
		}
		return len(rc.of(user)) >= 3
	})
	if len(rc.of(before)) != 0 {
		t.Fatal("켜기 전 이벤트를 보냄")
	}
	got := rc.of(user)
	if len(got) != 3 || got[0].reason != "grant" || got[1].reason != "renew" || got[2].reason != "refund" {
		t.Fatalf("받은 것 %+v", got)
	}
	var delivered int
	var failing *time.Time
	if err := e.db.QueryRow(e.ctx, `SELECT delivered, failing_since FROM iap_webhook_state WHERE name=$1`, w.Name).Scan(&delivered, &failing); err != nil || delivered < 3 || failing != nil {
		t.Fatalf("상태 %d %v %v", delivered, failing, err)
	}
}

// 실패하면 기다렸다가 같은 이벤트를 다시 보낸다. 성공하면 시도 수가 0으로 돌아간다
func TestWebhookRetry(t *testing.T) {
	old := webhookRetry
	webhookRetry = []time.Duration{0, 0, 0}
	t.Cleanup(func() { webhookRetry = old })
	e, rc, w := newWhEnv(t, 2)
	_, user := e.user()
	e.grantEvents(user, 1)
	eventually(t, "실패 두 번 뒤 도착", func() bool {
		if err := e.srv.webhookRound(e.ctx, w); err != nil {
			t.Fatal(err)
		}
		return len(rc.of(user)) == 1
	})
	var attempts int
	if err := e.db.QueryRow(e.ctx, `SELECT attempts FROM iap_webhook_state WHERE name=$1`, w.Name).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("시도 수 %d %v", attempts, err)
	}
	if n := e.count(`SELECT count(*) FROM iap_webhook_failed WHERE name=$1`, w.Name); n != 0 {
		t.Fatalf("포기 %d", n)
	}
}

// 기다리는 시각 전에는 보내지 않는다
func TestWebhookWaitsBetweenTries(t *testing.T) {
	old := webhookRetry
	webhookRetry = []time.Duration{time.Hour}
	t.Cleanup(func() { webhookRetry = old })
	e, rc, w := newWhEnv(t, 1)
	_, user := e.user()
	e.grantEvents(user, 1)
	eventually(t, "첫 실패", func() bool {
		_ = e.srv.webhookRound(e.ctx, w)
		return e.count(`SELECT attempts FROM iap_webhook_state WHERE name=$1`, w.Name) == 1
	})
	for i := 0; i < 3; i++ {
		_ = e.srv.webhookRound(e.ctx, w)
	}
	if len(rc.of(user)) != 0 || e.count(`SELECT attempts FROM iap_webhook_state WHERE name=$1`, w.Name) != 1 {
		t.Fatal("기다리는 시각 전에 다시 보냄")
	}
}

// 끝까지 안 되면 포기 테이블로 옮기고 다음 이벤트로 간다. 운영자가 다시 보내면 같은 본문·같은 webhook-id로 간다
func TestWebhookGiveUpAndResend(t *testing.T) {
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	old := webhookRetry
	webhookRetry = []time.Duration{0, 0}
	t.Cleanup(func() { webhookRetry = old })
	var alerts []string
	var amu sync.Mutex
	e, rc, w := newWhEnv(t, 3) // 세 번 실패 = 포기
	e.srv.OnAlert = func(m string) { amu.Lock(); alerts = append(alerts, m); amu.Unlock() }
	_, user := e.user()
	e.grantEvents(user, 2)
	eventually(t, "첫째 포기, 둘째 도착", func() bool {
		if err := e.srv.webhookRound(e.ctx, w); err != nil {
			t.Fatal(err)
		}
		return len(rc.of(user)) == 1
	})
	if got := rc.of(user); got[0].reason != "renew" {
		t.Fatalf("둘째가 아님 %+v", got)
	}
	var id int64
	var eventID string
	if err := e.db.QueryRow(e.ctx, `SELECT id, event_id::text FROM iap_webhook_failed WHERE name=$1`, w.Name).Scan(&id, &eventID); err != nil {
		t.Fatal(err)
	}
	amu.Lock()
	gaveUp := len(alerts) > 0 && strings.Contains(alerts[len(alerts)-1], "gave up event "+eventID)
	amu.Unlock()
	if !gaveUp {
		t.Fatalf("포기 경보 없음 %v", alerts)
	}
	code, list, _ := e.admin("GET", "/admin/iap/webhooks", "test-admin-token")
	if code != 200 || len(list["failed"].([]any)) == 0 || len(list["endpoints"].([]any)) == 0 {
		t.Fatalf("운영자 목록 %d %v", code, list)
	}
	if code, _, _ := e.admin("POST", fmt.Sprintf("/admin/iap/webhooks/failed/%d/resend", id), ""); code != 404 {
		t.Fatalf("토큰 없이 다시 보내기 %d", code)
	}
	if code, b, _ := e.admin("POST", fmt.Sprintf("/admin/iap/webhooks/failed/%d/resend", id), "test-admin-token"); code != 200 || b["status"] != float64(204) {
		t.Fatalf("다시 보내기 %d %v", code, b)
	}
	got := rc.of(user)
	if len(got) != 2 || got[1].id != eventID || got[1].reason != "grant" {
		t.Fatalf("다시 보낸 것 %+v", got)
	}
	if n := e.count(`SELECT count(*) FROM iap_webhook_failed WHERE id=$1 AND resent_at IS NOT NULL`, id); n != 1 {
		t.Fatal("resent_at 없음")
	}
	if code, _, _ := e.admin("POST", "/admin/iap/webhooks/failed/999999999/resend", "test-admin-token"); code != 404 {
		t.Fatalf("없는 번호 %d", code)
	}
}

// 서버 여러 대가 동시에 돌아도 받는 곳마다 한 대만 보낸다: 각 이벤트가 정확히 한 번 간다
func TestWebhookOneSender(t *testing.T) {
	e, rc, w := newWhEnv(t, 0)
	_, user := e.user()
	e.grantEvents(user, 20)
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for end := time.Now().Add(30 * time.Second); time.Now().Before(end) && len(rc.of(user)) < 20; {
				if err := e.srv.webhookRound(e.ctx, w); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	seen := map[string]int{}
	for _, g := range rc.of(user) {
		seen[g.id]++
	}
	if len(seen) != 20 {
		t.Fatalf("받은 이벤트 %d종", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("%s를 %d번 받음", id, n)
		}
	}
}

// 보내지 못한 채 보존 기간이 지나면 지금 끝으로 넘기고 경보를 남긴다
func TestWebhookFellBehind(t *testing.T) {
	e, _, w := newWhEnv(t, 0)
	var alerted string
	e.srv.OnAlert = func(m string) { alerted = m }
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_webhook_state SET cursor='0.1' WHERE name=$1`, w.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_event_marks SET tx_id=GREATEST(tx_id,1), seq=GREATEST(seq,1) WHERE name='purged'`); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.webhookRound(e.ctx, w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(alerted, "fell behind") {
		t.Fatalf("경보 %q", alerted)
	}
	if n := e.count(`SELECT count(*) FROM iap_webhook_state WHERE name=$1 AND cursor <> '0.1'`, w.Name); n != 1 {
		t.Fatal("커서를 넘기지 않음")
	}
}
