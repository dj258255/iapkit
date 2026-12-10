package iapkit

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func iapTestAlert(b iapBacklog, key string) bool {
	for _, a := range iapAlerts(b) {
		if a.Key == key {
			return true
		}
	}
	return false
}

// 서버가 24시간에 요청하는 환불에는 상한이 있다(이슈 #49). 닿으면 스토어를 부르지 않고, 시도 횟수도 쓰지 않고, 경보를 남긴다.
// 상한을 올리면 멈췄던 거래를 대조가 이어서 환불한다
func TestIAPRefundDailyCap(t *testing.T) {
	e := newIAPEnv(t)
	var today int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_purchases WHERE refund_requested_at > now() - interval '24 hours'`).Scan(&today); err != nil {
		t.Fatal(err)
	}
	e.srv.iapRefundCap = today // 이미 상한에 닿은 상태. 다른 시험이 0건을 남겼으면 아래에서 세기만 하는 모드와 같아진다
	if today == 0 {
		e.srv.iapRefundCap = -1
	}

	token, _ := e.user()
	y := e.oneTimeToken(token, 2027)
	e.oneTimeToken(token, 2027)
	a, b := iapTestID(t, "g1"), iapTestID(t, "g2")
	e.google.Purchases[a] = e.oneTimePurchase(a, y)
	e.google.Purchases[b] = e.oneTimePurchase(b, y)
	e.submit(token, "google", e.oneTime, a, false)
	if code, body := e.submit(token, "google", e.oneTime, b, false); code != 200 || body["overCap"] != true || body["autoRefund"] != false {
		t.Fatalf("상한에 닿았는데 환불했다고 답함: %d %v", code, body)
	}
	state := func() (attempts int, requested bool) {
		t.Helper()
		if err := e.db.QueryRow(e.ctx, "SELECT refund_attempts, refund_requested_at IS NOT NULL FROM iap_purchases WHERE route='google' AND transaction_id=$1", b).
			Scan(&attempts, &requested); err != nil {
			t.Fatal(err)
		}
		return
	}
	if n, requested := state(); n != 0 || requested || len(e.google.Refunded) != 0 {
		t.Fatalf("상한에 닿았는데 스토어를 불렀거나 시도 횟수를 씀: 시도=%d 요청=%v 호출=%v", n, requested, e.google.Refunded)
	}
	res, err := e.srv.iapSweep(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.RefundsHeld == 0 || res.Refunds != 0 || len(e.google.Refunded) != 0 {
		t.Fatalf("대조가 상한을 넘겨 환불함: %+v 호출=%v", res, e.google.Refunded)
	}
	if e.srv.iapRefundCap > 0 {
		back, err := iapBacklogNow(e.ctx, e.db)
		if err != nil {
			t.Fatal(err)
		}
		e.srv.iapFillBacklog(&back)
		if !iapTestAlert(back, "refund cap") {
			t.Fatalf("상한 경보가 없음: %d/%d", back.RefundsToday, back.RefundDailyCap)
		}
	}

	// 상한을 한 건 올리면 멈췄던 거래를 환불하고, 다시 닿는다
	e.srv.iapRefundCap = today + 1
	if _, err = e.srv.iapSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, requested := state(); !requested || len(e.google.Refunded) != 1 {
		t.Fatalf("상한을 올렸는데 환불하지 않음: 호출=%v", e.google.Refunded)
	}
	if e.srv.iapRefundAllowed(e.ctx) {
		t.Fatal("한 건을 환불한 뒤에도 상한 아래로 봄")
	}

	// 세기만 하는 모드(IAP_REFUND_DAILY_CAP=0): 환불하지 않고, 상한 경보도 없다(일부러 끈 것이라)
	e.srv.iapRefundCap = refundCapFromEnv("0")
	if e.srv.iapRefundAllowed(e.ctx) {
		t.Fatal("세기만 하는 모드인데 환불을 허락함")
	}
	if iapTestAlert(iapBacklog{RefundsToday: 5, RefundDailyCap: e.srv.iapRefundCapNow()}, "refund cap") {
		t.Fatal("세기만 하는 모드에 상한 경보가 남")
	}
}

func TestIAPRefundCapFromEnv(t *testing.T) {
	for in, want := range map[string]int{"": 0, "abc": 0, "-3": 0, "0": -1, " 50 ": 50} {
		if got := refundCapFromEnv(in); got != want {
			t.Errorf("%q: %d, 기대 %d", in, got, want)
		}
	}
	if (&Kit{}).iapRefundCapNow() != iapRefundDailyCapDefault || (&Kit{iapRefundCap: -1}).iapRefundCapNow() != 0 || (&Kit{iapRefundCap: 7}).iapRefundCapNow() != 7 {
		t.Fatal("상한 해석이 다름")
	}
}

// 구독이 끝났는데(운영 환경, 1~8일 전) 그 무렵부터 그 스토어의 알림이 한 건도 없으면 알림이 끊긴 것이다(이슈 #39).
// 다른 시험의 줄에 흔들리지 않게 트랜잭션 안에서 구글 줄을 치우고 보고, 끝나면 되돌린다
func TestIAPSilentRouteAlert(t *testing.T) {
	e := newIAPEnv(t)
	tx, err := e.db.BeginTx(e.ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(e.ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	silent := func() bool {
		t.Helper()
		b, err := iapBacklogNow(e.ctx, tx)
		if err != nil {
			t.Fatal(err)
		}
		return iapTestHas(b.SilentRoutes, "google") && iapTestAlert(b, "silent:google")
	}
	sub := func(id, env, ended string) {
		exec(`INSERT INTO iap_subscriptions(route,original_id,product_id,env,state,expires_at,auto_renew)
			VALUES('google',$1,$2,$3,'paid',now()-$4::interval,false)`, iapTestID(t, id), e.plus, env, ended)
	}
	exec(`UPDATE iap_subscriptions SET expires_at=now()+interval '30 days' WHERE route='google'`)
	exec(`DELETE FROM iap_notifications WHERE route='google'`)

	sub("old", "production", "9 days")    // 창 밖
	sub("fresh", "production", "2 hours") // 끝난 지 하루가 안 됨. 알림이 늦게 올 수 있다
	sub("sandbox", "sandbox", "2 days")   // 시험 거래는 보지 않는다
	if silent() {
		t.Fatal("볼 구독이 없는데 침묵으로 봄")
	}
	sub("ended", "production", "2 days")
	if !silent() {
		t.Fatal("구독이 이틀 전에 끝났고 알림이 없는데 침묵으로 보지 않음")
	}
	// 끝나기 훨씬 전의 알림은 근거가 못 된다
	exec(`INSERT INTO iap_notifications(route,notification_id,kind,payload,received_at) VALUES('google',$1,'4','{}',now()-interval '5 days')`, iapTestID(t, "early"))
	if !silent() {
		t.Fatal("끝나기 사흘 전 알림을 근거로 침묵이 아니라고 봄")
	}
	// 끝날 무렵 뒤에 한 건이라도 왔으면 알림은 살아 있다
	exec(`INSERT INTO iap_notifications(route,notification_id,kind,payload,received_at) VALUES('google',$1,'13','{}',now()-interval '1 day')`, iapTestID(t, "late"))
	if silent() {
		t.Fatal("알림이 왔는데 침묵으로 봄")
	}
}

// 받지 않은 알림 요청은 이유별로 세어 운영자 통계에 낸다(이슈 #39)
func TestIAPRejectedNotificationsCounted(t *testing.T) {
	e := newIAPEnv(t)
	post := func(auth string) int {
		r := httptest.NewRequest(http.MethodPost, "/iap/notifications/google", strings.NewReader("{}"))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		return w.Code
	}
	if code := post(""); code != 401 {
		t.Fatalf("인증 없는 알림: %d", code)
	}
	post("Bearer wrong")
	var b iapBacklog
	e.srv.iapFillBacklog(&b)
	if b.Rejected["google/auth"] != 2 {
		t.Fatalf("거절한 알림 수: %v", b.Rejected)
	}
	b.Rejected["google/auth"] = 99 // 돌려준 맵을 바꿔도 서버의 수는 그대로여야 한다
	var again iapBacklog
	e.srv.iapFillBacklog(&again)
	if again.Rejected["google/auth"] != 2 {
		t.Fatalf("통계가 서버의 맵을 그대로 내줌: %v", again.Rejected)
	}
}

// 스토어가 느려도 다른 요청은 기다리지 않는다(이슈 #23). 스토어를 부르는 동안에는 트랜잭션을 열지 않으므로
// 그 사용자의 줄에 잠금이 없고, 다른 사용자의 조회도 바로 끝난다
func TestIAPSlowStoreDoesNotBlockOthers(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	other, _ := e.user()
	id := iapTestID(t, "slow")
	e.google.Purchases[id] = e.oneTimePurchase(id, e.oneTimeToken(token, 2027))
	e.google.Delay = 800 * time.Millisecond

	done := make(chan int, 1)
	go func() {
		code, _ := e.submit(token, "google", e.oneTime, id, false)
		done <- code
	}()
	time.Sleep(200 * time.Millisecond) // 제출이 스토어 조회에서 기다리는 중

	start := time.Now()
	if code, _ := e.call("GET", "/iap/me", other, nil); code != 200 {
		t.Fatalf("다른 사용자의 조회: %d", code)
	}
	if took := time.Since(start); took > 300*time.Millisecond {
		t.Fatalf("느린 스토어 때문에 다른 사용자의 조회가 %v 걸림", took)
	}
	// 제출 중인 사용자의 줄도 잠겨 있지 않아야 한다. 잠겨 있으면 NOWAIT가 55P03으로 실패한다
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got int64
	err = tx.QueryRow(e.ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE NOWAIT", user).Scan(&got)
	_ = tx.Rollback(e.ctx)
	if err != nil {
		t.Fatalf("스토어를 기다리는 동안 유저 줄을 잠그고 있음: %v", err)
	}
	select {
	case code := <-done:
		t.Fatalf("제출이 스토어 조회보다 먼저 끝남(시험이 느린 구간을 보지 못함): %d", code)
	default:
	}
	if code := <-done; code != 200 {
		t.Fatalf("느린 스토어의 제출: %d", code)
	}
}

// 대조 도중에 상한에 닿으면 남은 거래는 스토어에 묻지 않고 넘긴다(리뷰 2026-12-01).
// 스토어 조회가 실패해 시도 횟수만 쌓이는 일을 막는다
func TestIAPRefundCapMidSweep(t *testing.T) {
	e := newIAPEnv(t)
	count := func() (n int) {
		t.Helper()
		if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_purchases WHERE refund_requested_at > now() - interval '24 hours'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return
	}
	e.srv.iapRefundCap = -1 // 제출 때는 환불하지 않고 대조에 남긴다
	// 사용자 둘이 각각 상한 넘김 거래를 하나씩 남긴다
	for _, name := range []string{"ma", "mb"} {
		token, _ := e.user()
		y := e.oneTimeToken(token, 2027)
		e.oneTimeToken(token, 2027)
		for _, id := range []string{iapTestID(t, name+"1"), iapTestID(t, name+"2")} {
			e.google.Purchases[id] = e.oneTimePurchase(id, y)
			e.submit(token, "google", e.oneTime, id, false)
		}
	}
	before := count()
	e.srv.iapRefundCap = before + 1 // 이번 바퀴에 한 건만 더 할 수 있다
	res, err := e.srv.iapSweep(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := count() - before; got != 1 || res.Refunds != 1 || res.RefundsHeld < 1 {
		t.Fatalf("상한까지 한 건만 환불하고 나머지는 넘겨야 함: 늘어난 환불=%d %+v", got, res)
	}
}
