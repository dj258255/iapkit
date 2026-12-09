package iapkit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// probeStore는 연결 시험을 할 수 있는 가짜 스토어다. results는 ProbeResult를 부를 때마다 앞에서 하나씩 준다
type probeStore struct {
	*iap.Fake
	requestErrs []error  // Probe를 부를 때마다 앞에서 하나씩. 다 쓰면 성공
	statusErrs  []error  // ProbeResult를 부를 때마다 앞에서 하나씩. nil이면 results를 본다
	results     []string // "": 아직 보내 보지 않음
	panics      bool
	requests    atomic.Int32 // 루프 시험에서 다른 고루틴이 읽는다
	statuses    int
}

func (p *probeStore) Probe(ctx context.Context) (string, error) {
	n := int(p.requests.Add(1))
	if p.panics {
		panic("boom")
	}
	if n <= len(p.requestErrs) {
		return "", p.requestErrs[n-1]
	}
	return "tok", nil
}

func (p *probeStore) ProbeResult(ctx context.Context, token string) (string, bool, bool, error) {
	p.statuses++
	if p.statuses <= len(p.statusErrs) && p.statusErrs[p.statuses-1] != nil {
		return "", false, false, p.statusErrs[p.statuses-1]
	}
	if token != "tok" || len(p.results) == 0 {
		return "", false, false, nil
	}
	r := p.results[0]
	p.results = p.results[1:]
	return r, r == "SUCCESS", r != "", nil
}

func TestIAPProbe(t *testing.T) {
	ctx := context.Background()
	down := errors.New("secret detail 4040009")
	for name, c := range map[string]struct {
		store    *probeStore
		want     string
		skipped  bool
		requests int32
		statuses int
	}{
		"delivered":             {&probeStore{results: []string{"SUCCESS"}}, "", false, 1, 1},
		"delivered on 3rd look": {&probeStore{results: []string{"", "", "SUCCESS"}}, "", false, 1, 3},
		"our server refused":    {&probeStore{results: []string{"UNSUCCESSFUL_HTTP_RESPONSE_CODE"}}, "delivery UNSUCCESSFUL_HTTP_RESPONSE_CODE", false, 1, 1},
		"odd result value":      {&probeStore{results: []string{"oops <b>secret</b>\n"}}, "delivery UNKNOWN", false, 1, 1},
		"never attempted":       {&probeStore{}, "no delivery attempt recorded", false, 1, 3},
		// 통신이 한 번 끊긴 것은 문제가 아니다. 다시 해 본다
		"request blip":       {&probeStore{requestErrs: []error{down}, results: []string{"SUCCESS"}}, "", false, 2, 1},
		"request refused":    {&probeStore{requestErrs: []error{down, down}}, "request failed", false, 2, 0},
		"status blip":        {&probeStore{statusErrs: []error{down}, results: []string{"SUCCESS"}}, "", false, 1, 2},
		"status unavailable": {&probeStore{statusErrs: []error{down, down, down}}, "status check failed", false, 1, 3},
		// 출시 전: 시험할 수 없다. 문제로 적지 않고 다시 해 보지도 않는다
		"not released yet": {&probeStore{requestErrs: []error{fmt.Errorf("401: %w", iap.ErrProbeNotReady)}}, "", true, 1, 0},
	} {
		got, skipped := iapProbe(ctx, c.store, time.Millisecond)
		if (c.want == "") != (got == "") || !strings.HasPrefix(got, c.want) || skipped != c.skipped {
			t.Fatalf("%s: got %q skipped=%v want %q", name, got, skipped, c.want)
		}
		if c.store.statuses != c.statuses || c.store.requests.Load() != c.requests {
			t.Fatalf("%s: requests %d statuses %d", name, c.store.requests.Load(), c.store.statuses)
		}
		// 스토어 오류 원문과 이상한 결과 값은 운영자 통계로 나가는 이유에 넣지 않는다
		if strings.Contains(got, "secret") || strings.ContainsAny(got, "<>\n") {
			t.Fatalf("%s: store text leaked: %q", name, got)
		}
	}
}

// 시험이 패닉하면 서버는 살고, 조용히 지나가지 않고 그 스토어의 문제로 남는다
func TestIAPProbePanic(t *testing.T) {
	apple := &probeStore{Fake: &iap.Fake{R: iap.RouteApple}, panics: true}
	k := &Kit{IAP: map[iap.Route]iap.Store{iap.RouteApple: apple}}
	if k.iapProbeSafely(context.Background(), time.Millisecond) {
		t.Fatalf("a panicking probe must not count as passed")
	}
	var b iapBacklog
	k.iapFillBacklog(&b)
	if b.ProbeProblems["apple"] != "probe panicked" {
		t.Fatalf("problems %v", b.ProbeProblems)
	}
}

// 출시 전이라 시험할 수 없으면 경보가 없고, 전에 있던 문제도 지운다. 다음 시험은 하루 뒤다(통과로 센다)
func TestIAPProbeNotReady(t *testing.T) {
	apple := &probeStore{Fake: &iap.Fake{R: iap.RouteApple}, requestErrs: []error{iap.ErrProbeNotReady}}
	k := &Kit{IAP: map[iap.Route]iap.Store{iap.RouteApple: apple}, iapProbeProblems: map[string]string{"apple": "old"}}
	if !k.iapProbeOnce(context.Background(), time.Millisecond) {
		t.Fatalf("not-ready should not ask for an early retry")
	}
	var b iapBacklog
	k.iapFillBacklog(&b)
	if len(b.ProbeProblems) != 0 || len(iapAlerts(b)) != 0 {
		t.Fatalf("not-ready raised an alert: %v", b.ProbeProblems)
	}
}

// 실패하면 통계와 경보에 나오고, 다음 시험이 성공하면 사라진다. 시험할 수 없는 스토어(구글)는 건너뛴다
func TestIAPProbeOnce(t *testing.T) {
	ctx := context.Background()
	apple := &probeStore{Fake: &iap.Fake{R: iap.RouteApple}, results: []string{"TIMED_OUT", "SUCCESS"}}
	google := &iap.Fake{R: iap.RouteGoogle}
	k := &Kit{IAP: map[iap.Route]iap.Store{iap.RouteApple: apple, iap.RouteGoogle: google}}

	if k.iapProbeOnce(ctx, time.Millisecond) {
		t.Fatalf("a failed probe must report false (retry sooner)")
	}
	var b iapBacklog
	k.iapFillBacklog(&b)
	if b.ProbeProblems["apple"] != "delivery TIMED_OUT" || len(b.ProbeProblems) != 1 {
		t.Fatalf("problems %v", b.ProbeProblems)
	}
	alerts := iapAlerts(b)
	if len(alerts) != 1 || alerts[0].Key != "probe:apple" || !strings.Contains(alerts[0].Msg, "TIMED_OUT") {
		t.Fatalf("alerts %+v", alerts)
	}
	// 통계로 준 값은 복사본이다. 밖에서 고쳐도 서버의 상태가 바뀌지 않는다
	b.ProbeProblems["apple"] = "changed"
	var again iapBacklog
	k.iapFillBacklog(&again)
	if again.ProbeProblems["apple"] != "delivery TIMED_OUT" {
		t.Fatalf("backlog shares the map with the kit")
	}

	if !k.iapProbeOnce(ctx, time.Millisecond) {
		t.Fatalf("second probe should pass")
	}
	var after iapBacklog
	k.iapFillBacklog(&after)
	if len(after.ProbeProblems) != 0 || len(iapAlerts(after)) != 0 {
		t.Fatalf("problem should clear: %v", after.ProbeProblems)
	}
	if apple.requests.Load() != 2 {
		t.Fatalf("requests %d", apple.requests.Load())
	}

	// 서버가 내려가는 중이면 결과를 적지 않는다
	apple.results = nil
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	k.iapProbeOnce(stopped, time.Hour)
	var down iapBacklog
	k.iapFillBacklog(&down)
	if len(down.ProbeProblems) != 0 {
		t.Fatalf("shutdown recorded a problem: %v", down.ProbeProblems)
	}
}

// 실패한 뒤에는 짧은 간격으로, 성공한 뒤에는 긴 간격으로 다시 시험한다
func TestIAPProbeLoop(t *testing.T) {
	apple := &probeStore{Fake: &iap.Fake{R: iap.RouteApple}, results: []string{"NO_RESPONSE", "SUCCESS"}}
	k := &Kit{IAP: map[iap.Route]iap.Store{iap.RouteApple: apple}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		k.iapProbeLoop(ctx, time.Millisecond, time.Hour, 5*time.Millisecond, time.Millisecond)
		close(done)
	}()
	deadline := time.After(5 * time.Second)
	for {
		k.iapMu.Lock()
		n, problems := apple.requests.Load(), len(k.iapProbeProblems)
		k.iapMu.Unlock()
		if n >= 2 && problems == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("loop did not retry after a failure: requests=%d problems=%d", n, problems)
		case <-time.After(2 * time.Millisecond):
		}
	}
	time.Sleep(50 * time.Millisecond) // 다시 해 보는 간격(5ms)의 열 배. 성공 뒤에도 짧은 간격으로 돌면 여기서 요청이 더 생긴다
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("loop did not stop")
	}
	if apple.requests.Load() != 2 {
		t.Fatalf("after success the next probe is a day away, got %d requests", apple.requests.Load())
	}
}
