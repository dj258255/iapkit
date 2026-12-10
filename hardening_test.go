package iapkit

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dj258255/iapkit/iap"
)

// 수량 구매(2개 이상)는 알림이 제출보다 먼저 와도 받지 않는다(제출 경로와 같다). 1칸 값만 주면 2배를 내고 1칸을 받는다
func TestIAPNotifyRejectsQuantity(t *testing.T) {
	e := newIAPEnv(t)
	token, _ := e.user()
	tok := iapTestID(t, "tok")
	p := e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	p.Quantity = 2
	e.google.Purchases[tok] = p
	note := iapTestID(t, "n")
	e.notify("google", iap.Notice{ID: note, Type: "product/1", Target: &iap.Ref{Kind: iap.KindProduct, ID: tok}}, "Bearer pubsub")
	e.sweep()
	if n := unitsIn(e.me(token), 2026); n != 0 {
		t.Fatalf("수량 구매에 칸을 줌: %v", n)
	}
	if res, msg, _ := e.noticeResult("google", note); res != "processed" || !strings.Contains(msg, "수량") {
		t.Fatalf("알림 결과 %s %q", res, msg)
	}
	var rows int
	if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM iap_purchases WHERE route='google' AND original_id=$1", tok).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("수량 구매를 원장에 적음: %d %v", rows, err)
	}
	for _, id := range e.google.Confirmed {
		if id == tok {
			t.Fatal("받지 않는 수량 구매를 소비함(구글 자동 환불이 막힘)")
		}
	}
}

// 유효한 구독도 하루에 한 번 스토어에 다시 묻는다. 환불 알림을 놓쳐도 만료일까지 유효로 남지 않게
func TestIAPDailySubscriptionRecheck(t *testing.T) {
	e := newIAPEnv(t)
	token, _ := e.user()
	account := e.accountToken(token)
	orig := iapTestID(t, "orig")
	sub := e.subscription(orig, iapTestID(t, "txn"), account, time.Now().Add(300*24*time.Hour))
	e.apple.Purchases[orig] = sub
	if code, body := e.submit(token, "apple", e.plus, orig, false); code != 200 || !plusIn(body) {
		t.Fatalf("구독 제출 %d %v", code, body)
	}
	// 환불됐는데 알림이 오지 않았다
	sub.State = iap.StateRevoked
	e.apple.Purchases[orig] = sub
	if e.sweep(); !plusIn(e.me(token)) {
		t.Fatal("방금 확인한 구독을 바로 다시 물음(하루에 한 번이어야 함)")
	}
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_subscriptions SET updated_at = now() - interval '25 hours' WHERE original_id=$1", orig); err != nil {
		t.Fatal(err)
	}
	if e.sweep(); plusIn(e.me(token)) {
		t.Fatal("하루가 지나도 다시 묻지 않아 환불된 구독이 유효로 남음")
	}
	// 환불이 되돌려졌는데 알림이 오지 않았다. 환불된 구독도 만료 전이면 하루에 한 번 다시 묻는다
	sub.State = iap.StatePaid
	e.apple.Purchases[orig] = sub
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_subscriptions SET updated_at = now() - interval '25 hours' WHERE original_id=$1", orig); err != nil {
		t.Fatal(err)
	}
	if e.sweep(); !plusIn(e.me(token)) {
		t.Fatal("환불이 되돌려진 구독을 다시 묻지 않아 권한이 돌아오지 않음")
	}
}

// 실패한 알림은 30일까지 다시 시도한다. 8일에서 끊으면 키·권한 문제가 길어졌을 때 환불이 영영 반영되지 않는다
func TestIAPPendingNotificationsWindow(t *testing.T) {
	e := newIAPEnv(t)
	within, past := iapTestID(t, "d20"), iapTestID(t, "d31")
	for id, days := range map[string]int{within: 20, past: 31} {
		if _, err := iapRecordNotification(e.ctx, e.db, iap.Notice{Route: iap.RouteApple, ID: id, Type: "REFUND"}, `{}`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(e.ctx, "UPDATE iap_notifications SET result='failed', attempts=3, received_at = now() - make_interval(days => $2), processed_at = now() - interval '1 day' WHERE notification_id=$1", id, days); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := iapPendingNotifications(e.ctx, e.db, 1000)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.ID] = true
	}
	if !got[within] || got[past] {
		t.Fatalf("20일 된 알림 %v(다시 시도해야 함), 31일 된 알림 %v(그만둬야 함)", got[within], got[past])
	}
}

// 같은 권한의 다른 구독이 유효한데 한 구독이 끝나면 "구독이 끝났습니다"(T8)를 쓰지 않는다(구글 요금제 교체, 중복 구독).
// 마지막 구독이 끝날 때는 쓴다
func TestIAPExpiredNoticeSkippedWhenStillEntitled(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	account := e.accountToken(token)
	a, b := iapTestID(t, "a"), iapTestID(t, "b")
	subA := e.subscription(a, iapTestID(t, "ta"), account, time.Now().Add(time.Minute))
	subB := e.subscription(b, iapTestID(t, "tb"), account, time.Now().Add(30*24*time.Hour))
	e.apple.Purchases[a], e.apple.Purchases[b] = subA, subB
	for _, id := range []string{a, b} {
		if code, body := e.submit(token, "apple", e.plus, id, true); code != 200 {
			t.Fatalf("구독 제출 %d %v", code, body)
		}
	}
	expired := func() int {
		t.Helper()
		var n int
		if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM iap_notices WHERE user_id=$1 AND kind='expired'", user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	expire := func(id string, p iap.Purchase) {
		t.Helper()
		p.State, p.ExpiresAt, p.AutoRenew = iap.StateInactive, time.Now().Add(-time.Minute), false
		e.apple.Purchases[id] = p
		if _, err := e.db.Exec(e.ctx, "UPDATE iap_subscriptions SET expires_at=now()-interval '1 minute', updated_at=now()-interval '2 days' WHERE original_id=$1", id); err != nil {
			t.Fatal(err)
		}
		e.sweep()
	}
	expire(a, subA)
	if n := expired(); n != 0 || !plusIn(e.me(token)) {
		t.Fatalf("다른 구독이 유효한데 만료 고지 %d건", n)
	}
	expire(b, subB)
	if n := expired(); n != 1 || plusIn(e.me(token)) {
		t.Fatalf("마지막 구독이 끝났는데 만료 고지 %d건", n)
	}
}

// 구글 설정이 틀려도 애플은 켜지고, 틀린 설정은 경보로 올라간다(전에는 두 스토어가 함께 조용히 꺼졌다)
func TestIAPStoreConfigProblemIsAlerted(t *testing.T) {
	t.Setenv("IAP_ENABLED", "1")
	t.Setenv("IAP_APPLE_KEY_P8", "-----BEGIN PRIVATE KEY-----\\nabc\\n-----END PRIVATE KEY-----")
	t.Setenv("IAP_APPLE_KEY_ID", "K")
	t.Setenv("IAP_APPLE_ISSUER_ID", "I")
	t.Setenv("IAP_APPLE_BUNDLE_ID", "com.example.app")
	t.Setenv("IAP_GOOGLE_PACKAGE", "com.example.app") // 키 없이 패키지만
	t.Setenv("IAP_GOOGLE_KEY_JSON", "")
	stores := StoresFromEnv()
	t.Cleanup(func() { storeConfigProblem = "" })
	if stores[iap.RouteApple] == nil || stores[iap.RouteGoogle] != nil {
		t.Fatalf("구글만 틀렸는데 스토어 %v", stores)
	}
	k := New(nil, stores, Rules{}, false)
	alerts := iapAlerts(iapBacklog{ConfigProblems: k.iapConfigProblems})
	if len(alerts) != 1 || !strings.Contains(alerts[0].Msg, "IAP_GOOGLE_KEY_JSON") {
		t.Fatalf("설정 문제 경보 %v", alerts)
	}
	// 켜진 스토어가 하나도 없으면(운영처럼 애플만 쓰는데 그 키가 틀림) 대조가 없으니 따로 되풀이해 알릴 이유를 남긴다
	t.Setenv("IAP_GOOGLE_PACKAGE", "")
	t.Setenv("IAP_APPLE_KEY_ID", "")
	if off := New(nil, StoresFromEnv(), Rules{}, false); off.Enabled() || !strings.Contains(off.iapOffProblem, "IAP_APPLE_KEY_ID") {
		t.Fatalf("스토어가 모두 꺼졌는데 이유가 없음: %q", off.iapOffProblem)
	}
}

// txGuard는 스토어 호출 직전에 "열려 있는 DB 트랜잭션이 없음"을 확인하는 스토어 덮개다(이슈 #23).
// 풀에서 빌려 간 연결이 없어야 하고(트랜잭션은 연결을 쥔다), 따로 연 연결로 pg_stat_activity를 봐서
// 결제 테이블을 만진 채 'idle in transaction'인 세션이 없어야 한다.
type txGuard struct {
	t     *testing.T
	e     *iapEnv
	mu    sync.Mutex
	calls map[string]int
	cur   int32 // 지금 스토어 안에 있는 호출 수
	peak  int32
	slow  time.Duration
}

func (g *txGuard) enter(name string) func() {
	g.t.Helper()
	if g.slow == 0 { // 동시 요청 시험에서는 다른 요청의 DB 작업이 연결을 빌리므로 한 요청씩 돌 때만 호출마다 본다
		if n := g.e.db.Stat().AcquiredConns(); n != 0 {
			g.t.Errorf("%s: 스토어를 부르는데 풀에서 빌려 간 연결이 %d개(트랜잭션이 열려 있을 수 있음)", name, n)
		}
		g.checkActivity(name)
	}
	g.mu.Lock()
	g.calls[name]++
	g.mu.Unlock()
	n := atomic.AddInt32(&g.cur, 1)
	for {
		p := atomic.LoadInt32(&g.peak)
		if n <= p || atomic.CompareAndSwapInt32(&g.peak, p, n) {
			break
		}
	}
	return func() { atomic.AddInt32(&g.cur, -1) }
}

func (g *txGuard) checkActivity(name string) {
	g.t.Helper()
	ctx := context.Background()
	u, _ := url.Parse(iapTestDSN)
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		g.t.Errorf("%s: %v", name, err)
		return
	}
	defer conn.Close(ctx)
	var idle int
	// 시험 DB는 다른 패키지 시험과 함께 쓸 수 있어, 결제 테이블을 만진 세션만 센다
	err = conn.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
		AND pid <> pg_backend_pid() AND state LIKE 'idle in transaction%' AND query ILIKE '%iap\_%'`).Scan(&idle)
	if err != nil {
		g.t.Errorf("%s: %v", name, err)
	} else if idle != 0 {
		g.t.Errorf("%s: 스토어를 부르는데 결제 테이블을 만진 채 트랜잭션이 열린 세션이 %d개", name, idle)
	}
}

func (g *txGuard) wait(ctx context.Context) error {
	if g.slow <= 0 {
		return nil
	}
	select {
	case <-time.After(g.slow):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// 애플 덮개
type guardApple struct {
	*iap.Fake
	g *txGuard
}

func (a guardApple) Lookup(ctx context.Context, ref iap.Ref) (iap.Purchase, error) {
	defer a.g.enter("Lookup")()
	if err := a.g.wait(ctx); err != nil {
		return iap.Purchase{}, err
	}
	return a.Fake.Lookup(ctx, ref)
}

func (a guardApple) Subscription(ctx context.Context, id string) (iap.Purchase, error) {
	defer a.g.enter("Subscription")()
	return a.Fake.Subscription(ctx, id)
}

func (a guardApple) Confirm(ctx context.Context, ref iap.Ref, product string, consume bool) error {
	defer a.g.enter("Confirm")()
	return a.Fake.Confirm(ctx, ref, product, consume)
}

// 구글 덮개(환불까지)
type guardGoogle struct {
	*iap.FakeRefunder
	g *txGuard
}

func (a guardGoogle) Lookup(ctx context.Context, ref iap.Ref) (iap.Purchase, error) {
	defer a.g.enter("Lookup")()
	if err := a.g.wait(ctx); err != nil {
		return iap.Purchase{}, err
	}
	return a.FakeRefunder.Lookup(ctx, ref)
}

func (a guardGoogle) Subscription(ctx context.Context, id string) (iap.Purchase, error) {
	defer a.g.enter("Subscription")()
	return a.FakeRefunder.Subscription(ctx, id)
}

func (a guardGoogle) Confirm(ctx context.Context, ref iap.Ref, product string, consume bool) error {
	defer a.g.enter("Confirm")()
	return a.FakeRefunder.Confirm(ctx, ref, product, consume)
}

func (a guardGoogle) Refund(ctx context.Context, order string) error {
	defer a.g.enter("Refund")()
	return a.FakeRefunder.Refund(ctx, order)
}

func (e *iapEnv) guard(t *testing.T) *txGuard {
	g := &txGuard{t: t, e: e, calls: map[string]int{}}
	e.srv.IAP = map[iap.Route]iap.Store{iap.RouteApple: guardApple{e.apple, g}, iap.RouteGoogle: guardGoogle{e.google, g}}
	e.h = e.srv.Handler()
	return g
}

// 스토어를 부를 때는 DB 트랜잭션이 열려 있지 않다(이슈 #23). 제출(조회·확인·넘은 구매 환불), 구독 재확인, 확인 재시도를 모두 지나게 하고
// 호출마다 풀의 빌린 연결 수와 pg_stat_activity를 본다. 규칙이 깨지면(스토어 호출을 트랜잭션 안으로 옮기면) 이 시험이 실패한다
func TestIAPStoreCallsOutsideTransaction(t *testing.T) {
	e := newIAPEnv(t)
	g := e.guard(t)
	token, _ := e.user()
	account := e.accountToken(token)

	// 구글: 2칸 + 2칸(상한 3칸 초과) → 조회, 확인(소비), 환불
	y := e.oneTimeToken(token, 2026)
	e.oneTimeToken(token, 2026)
	a, b := iapTestID(t, "g1"), iapTestID(t, "g2")
	e.google.Purchases[a] = e.oneTimePurchase(a, y)
	e.google.Purchases[b] = e.oneTimePurchase(b, y)
	e.submit(token, "google", e.oneTime, a, false)
	if code, body := e.submit(token, "google", e.oneTime, b, false); code != 200 || body["overCap"] != true {
		t.Fatalf("넘은 구매: %d %v", code, body)
	}

	// 확인을 못 마친 거래를 대조가 다시 확인한다
	c := iapTestID(t, "g3")
	e.google.Purchases[c] = e.oneTimePurchase(c, e.oneTimeToken(token, 2027))
	e.google.ConfirmErr = errors.New("503")
	e.submit(token, "google", e.oneTime, c, false)
	e.google.ConfirmErr = nil
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_purchases SET created_at=now()-interval '5 minutes' WHERE transaction_id=$1", c); err != nil {
		t.Fatal(err)
	}
	e.sweep()

	// 애플 구독: 제출(조회), 만료 뒤 대조의 재확인(구독 조회)
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, account, time.Now().Add(time.Hour))
	e.submit(token, "apple", e.plus, txn, false)
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_subscriptions SET expires_at=now()-interval '1 minute', updated_at=now()-interval '1 hour' WHERE original_id=$1", orig); err != nil {
		t.Fatal(err)
	}
	if res := e.sweep(); res.Refreshed == 0 {
		t.Fatalf("구독 재확인이 돌지 않음: %+v", res)
	}

	// 시험이 지나가려던 호출을 실제로 모두 지났는지(지나지 않았으면 위 확인이 아무것도 안 본 것이다)
	for _, name := range []string{"Lookup", "Confirm", "Refund", "Subscription"} {
		if g.calls[name] == 0 {
			t.Errorf("%s 호출을 지나지 않음: %v", name, g.calls)
		}
	}
}

// 스토어가 수 초 느려도 DB 연결 풀이 마르지 않고 다른 요청이 바로 끝난다(이슈 #23).
// 풀 크기보다 많은 제출을 한꺼번에 스토어 안에 붙잡아 둔 채, 결제와 무관한 쿼리와 다른 사용자의 조회가 빠른지 본다
func TestIAPSlowStoreKeepsPoolFree(t *testing.T) {
	e := newIAPEnv(t)
	g := e.guard(t)
	g.slow = 3 * time.Second
	pool := int(e.db.Config().MaxConns)
	n := 3 * pool
	bystander, _ := e.user()

	type req struct {
		token, id string
	}
	var reqs []req
	for i := 0; i < n; i++ {
		token, _ := e.user()
		id := iapTestID(t, "slow") + "-" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		p := e.oneTimePurchase(id, e.oneTimeToken(token, 2027))
		p.Acknowledged = true // 확인 호출이 없게 한다(Fake의 Confirmed 기록은 잠금이 없다)
		e.google.Purchases[id] = p
		reqs = append(reqs, req{token, id})
	}

	codes := make(chan int, n)
	begin := time.Now()
	for _, r := range reqs {
		go func() {
			code, _ := e.submit(r.token, "google", e.oneTime, r.id, false)
			codes <- code
		}()
	}
	// 모든 제출이 스토어 안에 있을 때까지 기다린다(풀 크기보다 많으니, 연결을 쥐고 있었다면 여기서 못 들어간다)
	for atomic.LoadInt32(&g.cur) < int32(n) {
		if time.Since(begin) > 2500*time.Millisecond {
			t.Fatalf("제출 %d개 중 %d개만 스토어 안에 들어감(풀 %d)", n, atomic.LoadInt32(&g.cur), pool)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := e.db.Stat().AcquiredConns(); got != 0 {
		t.Errorf("느린 스토어를 기다리는 제출이 연결을 %d개 쥐고 있음", got)
	}

	var worst time.Duration
	for range 5 {
		start := time.Now()
		var one int
		if err := e.db.QueryRow(e.ctx, "SELECT 1").Scan(&one); err != nil {
			t.Fatal(err)
		}
		if code, _ := e.call("GET", "/iap/me", bystander, nil); code != 200 {
			t.Fatalf("다른 사용자의 조회: %d", code)
		}
		if took := time.Since(start); took > worst {
			worst = took
		}
	}
	t.Logf("느린 스토어에 제출 %d개(풀 %d)가 걸린 동안 SELECT 1 + /iap/me 최대 %v", n, pool, worst)
	if worst > time.Second {
		t.Fatalf("느린 스토어 중 다른 요청이 %v 걸림", worst)
	}
	for range n {
		if code := <-codes; code != 200 {
			t.Errorf("느린 스토어의 제출: %d", code)
		}
	}
}
