package iapkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 지표 수집기 시험용. 부른 것을 "이름{라벨}"로 센다
type metricRec struct {
	mu     sync.Mutex
	counts map[string]int
	gauges map[string]float64
	obs    map[string]int
}

func newMetricRec() *metricRec {
	return &metricRec{counts: map[string]int{}, gauges: map[string]float64{}, obs: map[string]int{}}
}

func metricKey(name string, labels map[string]string) string {
	var parts []string
	for k, v := range labels {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return name + "{" + strings.Join(parts, ",") + "}"
}

func (m *metricRec) Inc(name string, labels map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counts[metricKey(name, labels)]++
}

func (m *metricRec) Observe(name string, seconds float64, labels map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if seconds < 0 {
		panic("걸린 시간이 음수")
	}
	m.obs[metricKey(name, labels)]++
}

func (m *metricRec) Gauge(name string, v float64, labels map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gauges[metricKey(name, labels)] = v
}

func (m *metricRec) count(name string, labels map[string]string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[metricKey(name, labels)]
}

// 제출 요청 수·실패 수(사유별)·걸린 시간이 나간다. 라이브러리 없이 Metrics만 채우면 된다
func TestMetricsVerify(t *testing.T) {
	e := newIAPEnv(t)
	rec := newMetricRec()
	e.srv.Metrics = rec
	token, _ := e.user()
	account := e.oneTimeToken(token, 2026)
	id := iapTestID(t, "tok")

	// 스토어에 없는 구매: 실패(사유는 응답의 오류 코드)
	if code, _ := e.submit(token, "google", e.oneTime, id, false); code != 404 {
		t.Fatalf("없는 구매: %d", code)
	}
	// 모르는 상품: 실패
	if code, _ := e.submit(token, "google", "com.example.nothing", id, false); code != 422 {
		t.Fatalf("모르는 상품: %d", code)
	}
	// 정상 지급
	e.google.Purchases[id] = e.oneTimePurchase(id, account)
	if code, body := e.submit(token, "google", e.oneTime, id, false); code != 200 {
		t.Fatalf("지급: %d %v", code, body)
	}
	// 인증 실패(경로를 읽기 전)
	if code, _ := e.submit("bad", "google", e.oneTime, id, false); code != 401 {
		t.Fatalf("인증 실패: %d", code)
	}

	g := map[string]string{"route": "google", "result": "ok"}
	if n := rec.count(MetricVerifyRequests, g); n != 1 {
		t.Fatalf("성공 수 %d", n)
	}
	if n := rec.count(MetricVerifyRequests, map[string]string{"route": "google", "result": "failed"}); n != 2 {
		t.Fatalf("실패 수 %d", n)
	}
	for reason, want := range map[string]int{"iap_purchase_not_found": 1, "iap_unknown_product": 1} {
		if n := rec.count(MetricVerifyFailures, map[string]string{"route": "google", "reason": reason}); n != want {
			t.Fatalf("실패 사유 %s: %d", reason, n)
		}
	}
	if n := rec.count(MetricVerifyFailures, map[string]string{"route": "unknown", "reason": "unauthorized"}); n != 1 {
		t.Fatalf("인증 실패 사유: %d", n)
	}
	rec.mu.Lock()
	timed := rec.obs[metricKey(MetricVerifySeconds, g)]
	rec.mu.Unlock()
	if timed != 1 {
		t.Fatalf("걸린 시간 기록 %d", timed)
	}
}

// 알림 수신, 재시도, 처리 대기 수가 나간다
func TestMetricsNotifications(t *testing.T) {
	e := newIAPEnv(t)
	rec := newMetricRec()
	e.srv.Metrics = rec
	token, _ := e.user()
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, e.accountToken(token), time.Now().Add(time.Hour))
	id := iapTestID(t, "n")

	e.notify("apple", subNotice(id, txn, orig), "")
	e.notify("apple", subNotice(id, txn, orig), "") // 같은 알림
	e.notify("apple", "not json", "")
	e.notify("google", subNotice(iapTestID(t, "g"), "tok", "tok"), "") // 인증 없음
	recv := func(route, result string) int {
		return rec.count(MetricNotifyReceived, map[string]string{"route": route, "result": result})
	}
	if recv("apple", "accepted") != 1 || recv("apple", "duplicate") != 1 || recv("apple", "rejected") != 1 || recv("google", "rejected") != 1 {
		t.Fatalf("수신 지표: %v", rec.counts)
	}
	if rec.count(MetricNotifyRejected, map[string]string{"route": "google", "reason": "auth"}) != 1 ||
		rec.count(MetricNotifyRejected, map[string]string{"route": "apple", "reason": "malformed"}) != 1 {
		t.Fatalf("거절 지표: %v", rec.counts)
	}

	// 처리 실패 → 재시도, 그 뒤 성공
	e.apple.Err = errors.New("timeout")
	e.sweep()
	processed := func(result string) int {
		return rec.count(MetricNotifyProcessed, map[string]string{"route": "apple", "result": result})
	}
	if processed("failed") != 1 || rec.count(MetricNotifyRetries, map[string]string{"route": "apple"}) != 1 {
		t.Fatalf("실패·재시도 지표: %v", rec.counts)
	}
	e.apple.Err = nil
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_notifications SET processed_at=now()-interval '10 minutes' WHERE notification_id=$1", id); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	if processed("processed") != 1 {
		t.Fatalf("처리 지표: %v", rec.counts)
	}

	// 처리 대기 수. 한 바퀴를 돌리면(iapSweepLocked가 iapLogSweep을 부른다) 나온다
	e.srv.iapLogSweep(e.ctx, iapSweepResult{})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, name := range []string{MetricNotifyPending, MetricNotifyFailed, MetricUnconfirmed, MetricOldestPendingSecs, MetricOldestUnconfirmedS} {
		if _, ok := rec.gauges[name+"{}"]; !ok {
			t.Fatalf("%s가 안 나감: %v", name, rec.gauges)
		}
	}
}

type panicMetrics struct{}

func (panicMetrics) Inc(string, map[string]string)              { panic("지표 패닉") }
func (panicMetrics) Observe(string, float64, map[string]string) { panic("지표 패닉") }
func (panicMetrics) Gauge(string, float64, map[string]string)   { panic("지표 패닉") }

// 지표 수집기가 패닉을 내도 지급과 알림 처리는 그대로다
func TestMetricsPanicDoesNotAffectGrant(t *testing.T) {
	e := newIAPEnv(t)
	e.srv.Metrics = panicMetrics{}
	token, _ := e.user()
	account := e.oneTimeToken(token, 2026)
	id := iapTestID(t, "tok")
	e.google.Purchases[id] = e.oneTimePurchase(id, account)
	if code, body := e.submit(token, "google", e.oneTime, id, false); code != 200 || body["status"] != "granted" {
		t.Fatalf("지표 패닉이 지급을 막음: %d %v", code, body)
	}
	if code := e.notify("apple", subNotice(iapTestID(t, "n"), "t", "o"), ""); code != 200 {
		t.Fatalf("지표 패닉이 알림 수신을 막음: %d", code)
	}
	e.sweep()
	e.srv.iapLogSweep(e.ctx, iapSweepResult{})
}

// 같은 오류에 대해 응답의 오류 코드와 지표 사유가 같다(Rules.fail과 verifyReason이 한 분류를 쓴다)
func TestVerifyReasonMatchesResponse(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"사용자 없음", pgx.ErrNoRows, 404, "not_found"},
		{"감싼 사용자 없음", fmt.Errorf("조회: %w", pgx.ErrNoRows), 404, "not_found"},
		{"22021 NUL 문자", &pgconn.PgError{Code: "22021"}, 400, "bad_request"},
		{"22P02 형식 오류", &pgconn.PgError{Code: "22P02"}, 400, "bad_request"},
		{"23505 중복", &pgconn.PgError{Code: "23505"}, 400, "bad_request"},
		{"23503 외래 키", fmt.Errorf("쓰기: %w", &pgconn.PgError{Code: "23503"}), 400, "bad_request"},
		{"55P03 잠금", &pgconn.PgError{Code: "55P03"}, 503, "iap_busy"},
		{"40P01 교착", &pgconn.PgError{Code: "40P01"}, 503, "iap_busy"},
		{"keyedError", unauthorized, 401, "unauthorized"},
		{"apiError", apiError{status: 422, code: "unknown_product", message: "x"}, 422, "unknown_product"},
		{"그 밖의 DB 오류", &pgconn.PgError{Code: "42P01"}, 500, "internal_error"},
		{"모르는 오류", errors.New("boom"), 500, "internal_error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			Rules{}.fail(w, c.err)
			var body struct {
				Error struct{ Code string } `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != c.status || body.Error.Code != c.code {
				t.Fatalf("응답 %d %q, 기대 %d %q", w.Code, body.Error.Code, c.status, c.code)
			}
			if got := verifyReason(c.err); got != body.Error.Code {
				t.Fatalf("지표 사유 %q, 응답 코드 %q", got, body.Error.Code)
			}
		})
	}
}
