package iapkit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeOut은 받은 이벤트를 모은다. failNext번 실패하고, crashAfter가 있으면 낸 뒤에 그 함수를 부른다(커서를 적기 전에 죽기)
type fakeOut struct {
	mu         sync.Mutex
	got        []Event
	calls      int
	failNext   int
	crashAfter func()
}

func (f *fakeOut) Publish(_ context.Context, evs []Event) error {
	f.mu.Lock()
	f.calls++
	if f.failNext > 0 {
		f.failNext--
		f.mu.Unlock()
		return errors.New("브로커 없음")
	}
	f.got = append(f.got, evs...)
	crash := f.crashAfter
	f.mu.Unlock()
	if crash != nil {
		crash()
	}
	return nil
}

func (f *fakeOut) of(user int64) []Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Event
	for _, ev := range f.got {
		if ev.UserID == strconv.FormatInt(user, 10) {
			out = append(out, ev)
		}
	}
	return out
}

func newPubEnv(t *testing.T) (*iapEnv, *fakeOut, Publisher) {
	e := newIAPEnv(t)
	out := &fakeOut{}
	p := Publisher{Name: fmt.Sprintf("p%d", time.Now().UnixNano()), Out: out}
	if _, err := e.srv.publishRound(e.ctx, p); err != nil { // 상태 줄(지금 끝에서 시작)
		t.Fatal(err)
	}
	return e, out, p
}

// 묶음으로 차례대로 낸다. 실패하면 같은 묶음을 다시 내고, 기다리는 시각 전에는 내지 않는다
func TestPublisherRetry(t *testing.T) {
	old := publishBackoff
	publishBackoff = []time.Duration{0}
	t.Cleanup(func() { publishBackoff = old })
	e, out, p := newPubEnv(t)
	out.failNext = 2
	_, user := e.user()
	e.grantEvents(user, 5)
	eventually(t, "다섯 건", func() bool {
		if _, err := e.srv.publishRound(e.ctx, p); err != nil {
			t.Fatal(err)
		}
		return len(out.of(user)) == 5
	})
	got := out.of(user)
	for i, want := range []string{"grant", "renew", "refund", "grant", "renew"} {
		if got[i].Reason != want {
			t.Fatalf("순서 %+v", got)
		}
	}
	var attempts, delivered int
	if err := e.db.QueryRow(e.ctx, `SELECT attempts, delivered FROM iap_webhook_state WHERE name=$1`, p.Name).Scan(&attempts, &delivered); err != nil || attempts != 0 || delivered < 5 {
		t.Fatalf("상태 %d %d %v", attempts, delivered, err)
	}
	publishBackoff = []time.Duration{time.Hour}
	out.failNext = 1
	e.grantEvents(user, 1)
	eventually(t, "실패 한 번", func() bool {
		_, _ = e.srv.publishRound(e.ctx, p)
		return e.count(`SELECT attempts FROM iap_webhook_state WHERE name=$1`, p.Name) == 1
	})
	calls := out.calls
	for i := 0; i < 3; i++ {
		_, _ = e.srv.publishRound(e.ctx, p)
	}
	if out.calls != calls {
		t.Fatal("기다리는 시각 전에 다시 냄")
	}
}

// 내고 나서 커서를 적기 전에 죽어도(끄기) 빠지는 이벤트가 없다. 같은 묶음이 다시 나갈 뿐이다
func TestPublisherCrashBeforeCursor(t *testing.T) {
	old := publishBatch
	publishBatch = 7 // 묶음 여럿
	t.Cleanup(func() { publishBatch = old })
	e, out, p := newPubEnv(t)
	_, user := e.user()
	const n = 30
	e.grantEvents(user, n)
	// caughtUp: 커서 뒤에 이 사용자의 이벤트가 남지 않았다
	caughtUp := func() bool {
		var cursor string
		if err := e.db.QueryRow(e.ctx, `SELECT cursor FROM iap_webhook_state WHERE name=$1`, p.Name).Scan(&cursor); err != nil {
			t.Fatal(err)
		}
		page, err := e.srv.Events(e.ctx, cursor, eventPageMax)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range page.Events {
			if ev.UserID == strconv.FormatInt(user, 10) {
				return false
			}
		}
		return len(dedupe(out.of(user))) == n
	}
	var cancels int
	for round := 0; !caughtUp(); round++ {
		if round > 300 {
			t.Fatalf("끝나지 않음: %d/%d", len(dedupe(out.of(user))), n)
		}
		ctx, cancel := context.WithCancel(e.ctx)
		out.mu.Lock()
		if round%2 == 0 { // 두 번에 한 번은 낸 직후, 커서를 적기 전에 죽인다
			out.crashAfter = func() { cancels++; cancel() }
		} else {
			out.crashAfter = nil
		}
		out.mu.Unlock()
		_, _ = e.srv.publishRound(ctx, p)
		cancel()
	}
	if cancels == 0 || len(out.of(user)) <= n {
		t.Fatalf("죽이기 %d번, 받은 것 %d건(다시 나간 것이 있어야 한다)", cancels, len(out.of(user)))
	}
	t.Logf("죽이기 %d번, 받은 것 %d건, 서로 다른 것 %d건", cancels, len(out.of(user)), len(dedupe(out.of(user))))
}

func dedupe(evs []Event) map[string]bool {
	m := map[string]bool{}
	for _, ev := range evs {
		m[ev.ID] = true
	}
	return m
}

// 서버 여러 대가 RunPublisher를 돌려도 한 대만 낸다: 이벤트마다 정확히 한 번
func TestPublisherOneSender(t *testing.T) {
	e, out, p := newPubEnv(t)
	_, user := e.user()
	e.grantEvents(user, 250) // 묶음(100) 셋
	ctx, cancel := context.WithCancel(e.ctx)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = e.srv.RunPublisher(ctx, p) }()
	}
	eventually(t, "250건", func() bool { return len(out.of(user)) >= 250 })
	cancel()
	wg.Wait()
	if got := out.of(user); len(got) != 250 || len(dedupe(got)) != 250 {
		t.Fatalf("받은 것 %d건, 서로 다른 것 %d건", len(got), len(dedupe(got)))
	}
	if err := e.srv.RunPublisher(e.ctx, Publisher{Name: "Bad"}); err == nil {
		t.Fatal("틀린 이름이 통과")
	}
}
