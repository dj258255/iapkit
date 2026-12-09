package iapkit

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 알림 연결 시험(이슈 #39). 스토어에 "연결 확인용 알림을 보내 달라"고 하고, 스토어가 우리 서버에 전달했는지 되묻는다.
//
// 왜 필요한가: 알림이 끊기면 아무 일도 일어나지 않는다. 받은 알림 기록만 보면 "끊겼다"와 "일이 없었다"가 똑같다.
// silentRoutes 경보는 구독이 끝난 뒤 알림이 없었는지를 보는데, 6시간마다 스토어 목록으로 메운 줄도 받은 것으로 세어 거의 울리지 않는다.
// 이 시험은 스토어가 적어 둔 전달 결과를 묻기 때문에 우리 쪽 기록과 상관없이 끊김을 안다.
//
// 지급에는 관여하지 않는다. 실패하면 경보(iap alert:)와 /admin/iap/stats의 notificationProbeProblems로 알릴 뿐이다.
// 상태는 서버 메모리에 둔다. 서버가 다시 뜨면 처음부터 다시 시험한다(배포마다 한 번 더 시험하는 셈이라 괜찮다).
// 한계: 서버가 10분도 못 버티고 계속 다시 뜨면 시험은 한 번도 돌지 않는다. 그때는 다른 경보(서버 내려감)가 먼저다
const (
	iapProbeFirst = 10 * time.Minute // 서버를 켠 뒤 처음 시험할 때까지. 배포 직후에는 새·옛 서버가 겹치니 조금 기다린다
	iapProbeEvery = 24 * time.Hour   // 성공한 뒤 다음 시험까지
	iapProbeRetry = time.Hour        // 실패한 뒤 다음 시험까지. 고치면 한 시간 안에 경보가 사라진다
	iapProbeWait  = time.Minute      // 요청한 뒤 결과를 묻기까지, 그리고 다시 해 보기까지. 애플이 보내 볼 시간을 준다
)

// iapProbeLoop는 서버가 켜져 있는 동안 연결 시험을 되풀이한다.
func (s *Kit) iapProbeLoop(ctx context.Context, first, every, retry, wait time.Duration) {
	next := first
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(next):
		}
		next = every
		if !s.iapProbeSafely(ctx, wait) {
			next = retry
		}
	}
}

// iapProbeSafely는 한 번 시험하되 패닉이 서버를 내리지 않게 한다. 모든 스토어가 통과했으면 true다
func (s *Kit) iapProbeSafely(ctx context.Context, wait time.Duration) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("iap probe panic: %v", r)
			ok = false
		}
	}()
	return s.iapProbeOnce(ctx, wait)
}

// iapProbeOnce는 시험할 수 있는 스토어마다 한 번 시험하고 결과를 적는다. 모두 통과했으면(또는 아직 시험할 수 없으면) true다.
func (s *Kit) iapProbeOnce(ctx context.Context, wait time.Duration) bool {
	all := true
	for route, store := range s.IAP {
		prober, can := store.(iap.Prober)
		if !can {
			continue
		}
		problem, skipped := iapProbeGuarded(ctx, prober, wait)
		if ctx.Err() != nil {
			return false // 서버가 내려가는 중이다. 결과를 적지 않는다
		}
		s.iapMu.Lock()
		if s.iapProbeProblems == nil {
			s.iapProbeProblems = map[string]string{}
		}
		if problem == "" {
			delete(s.iapProbeProblems, string(route))
		} else {
			s.iapProbeProblems[string(route)] = problem
			all = false
		}
		s.iapMu.Unlock()
		switch {
		case skipped:
			log.Printf("iap probe skipped: route=%s (store API not available yet, app not released?)", route)
		case problem == "":
			log.Printf("iap probe ok: route=%s", route)
		default:
			log.Printf("iap probe failed: route=%s problem=%s", route, problem)
		}
	}
	return all
}

// iapProbeGuarded는 스토어 하나의 시험에서 난 패닉을 그 스토어의 문제로 적는다(조용히 지나가면 시험이 죽은 것을 아무도 모른다)
func iapProbeGuarded(ctx context.Context, p iap.Prober, wait time.Duration) (problem string, skipped bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("iap probe panic: %v", r)
			problem, skipped = "probe panicked", false
		}
	}()
	return iapProbe(ctx, p, wait)
}

// iapProbeTries는 요청과 결과 묻기를 각각 몇 번까지 해 보는지다. 통신이 한 번 끊긴 것으로 경보를 내지 않으려는 것이다
const iapProbeRequestTries, iapProbeResultTries = 2, 3

// iapProbe는 스토어 하나를 시험한다. 통과하면 빈 문자열, 아니면 이유다. 아직 시험할 수 없는 스토어면 skipped가 true다(문제가 아니다).
// 이유에는 정해진 문구와 스토어의 결과 값(대문자와 밑줄만)만 넣는다. 스토어 오류 원문은 로그에만 남긴다(운영자 통계로 나가는 값이라)
func iapProbe(ctx context.Context, p iap.Prober, wait time.Duration) (problem string, skipped bool) {
	pause := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
			return true
		}
	}
	var token string
	for try := 1; ; try++ {
		c, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		t, err := p.Probe(c)
		cancel()
		if err == nil {
			token = t
			break
		}
		if errors.Is(err, iap.ErrProbeNotReady) {
			return "", true
		}
		log.Printf("iap probe request failed (try %d): %v", try, err)
		if try == iapProbeRequestTries {
			return "request failed (notification URL not set in the store console, store API key wrong, or the store API is down)", false
		}
		if !pause() {
			return "interrupted", false
		}
	}
	// 스토어가 보내 볼 시간을 주고 묻는다. 아직이거나 묻기가 실패하면 다시 기다린다
	failed := false
	for try := 1; try <= iapProbeResultTries; try++ {
		if !pause() {
			return "interrupted", false
		}
		c, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		result, ok, sent, err := p.ProbeResult(c, token)
		cancel()
		if failed = err != nil; failed {
			log.Printf("iap probe status failed (try %d): %v", try, err)
			continue
		}
		if sent {
			if ok {
				return "", false
			}
			return "delivery " + iapProbeResultName(result), false
		}
	}
	if failed {
		return "status check failed", false
	}
	return "no delivery attempt recorded", false
}

// iapProbeResultName은 스토어가 준 결과 값을 그대로 내보내도 되는 모양으로 줄인다(대문자·숫자·밑줄, 40자). 운영자 통계와 로그로 나가는 값이다
func iapProbeResultName(result string) string {
	out := make([]byte, 0, 40)
	for i := 0; i < len(result) && len(out) < 40; i++ {
		if c := result[i]; c == '_' || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return "UNKNOWN"
	}
	return string(out)
}
