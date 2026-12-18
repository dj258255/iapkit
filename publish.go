package iapkit

// 이벤트를 다른 시스템(Kafka 등)으로 내기(docs/msa.md 4.3, 이슈 #97).
// 핵심 라이브러리는 Kafka를 모른다. EventPublisher를 구현한 쪽(iapkit/kafka 모듈)을 끼운다.
//
//   - 출구마다 커서 하나(iap_webhook_state, 웹훅과 같은 테이블). 묶음(최대 publishBatch건)을 내고, 다 받아들여지면 커서를 넘긴다
//   - 내다가 실패하면 같은 묶음을 다시 낸다. 포기하지 않는다(브로커가 돌아오면 이어서 낸다). 최소 한 번이다
//   - 내고 나서 커서를 적기 전에 죽으면 같은 묶음이 다시 나간다. 받는 쪽은 이벤트 id로 거른다

import (
	"context"
	"fmt"
	"log"
	"time"
)

// EventPublisher는 이벤트 묶음을 밖으로 낸다.
type EventPublisher interface {
	// Publish는 events를 주어진 순서대로 낸다. 모두 받아들여졌을 때만 nil이다.
	// 일부만 나가고 오류를 돌려도 된다: 키트가 같은 묶음을 처음부터 다시 낸다
	Publish(ctx context.Context, events []Event) error
}

// Publisher는 이름 붙은 출구다. Name은 커서 줄의 키이고 웹훅 이름과 겹치면 안 된다(소문자·숫자·-·_ 63자까지).
type Publisher struct {
	Name string
	Out  EventPublisher
}

var (
	publishBatch = 100
	publishPoll  = time.Second
	// publishBackoff는 n번째 연속 실패 뒤 기다리는 시간이다. 마지막 값(5분)을 계속 쓴다
	publishBackoff = []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}
	// publishAlertEvery번 연속 실패할 때마다 경보(처음은 약 4분 뒤)
	publishAlertEvery = 8
)

// RunPublisher는 ctx가 끝날 때까지 p로 이벤트를 낸다. 서버가 여러 대여도 이름마다 한 대만 낸다.
// 앱 서버 안에서는 Kit.Publishers에 넣으면 StartWorker가 부른다. 따로 띄우는 중계기(iapkit/kafka/cmd)는 이것을 직접 부른다:
// 스토어 설정이 없는 Kit(New(db, nil, Rules{}, false))으로도 돈다.
func (s *Kit) RunPublisher(ctx context.Context, p Publisher) error {
	if !webhookNameRe.MatchString(p.Name) || p.Out == nil {
		return fmt.Errorf("iapkit: Publisher %q: 이름은 소문자·숫자·-·_ 63자까지, Out이 있어야 한다", p.Name)
	}
	if on, err := s.moduleOn(ctx, ModuleEvents); err == nil && !on {
		return fmt.Errorf("iapkit: Publisher %q: %w", p.Name, ErrModuleOff)
	} // DB 오류면 그대로 돈다(바퀴마다 다시 시도한다)
	t := time.NewTicker(publishPoll)
	defer t.Stop()
	for {
		// 밀린 이벤트가 많으면 쉬지 않고 이어서 낸다
		for {
			more, err := s.publishRound(ctx, p)
			if err != nil && ctx.Err() == nil {
				log.Printf("iap publish %s: %v", p.Name, err)
			}
			if !more || err != nil || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

func (s *Kit) startPublishers(ctx context.Context) {
	for _, p := range s.Publishers {
		go func(p Publisher) {
			if err := s.RunPublisher(ctx, p); err != nil {
				s.alert("publisher off: " + err.Error())
			}
		}(p)
	}
}

// publishRound는 한 묶음을 낸다. more는 꺼낸 것 뒤에 더 있는지다.
func (s *Kit) publishRound(ctx context.Context, p Publisher) (more bool, err error) {
	conn, st, page, unlock, err := s.outletBegin(ctx, "publisher", p.Name, publishBatch)
	if err != nil || conn == nil {
		return false, err
	}
	defer unlock()
	perr := p.Out.Publish(ctx, page.Events)
	if ctx.Err() != nil {
		// 끄는 중: 커서를 적지 않는다. 다음에 켜면 같은 묶음을 다시 낸다
		return false, ctx.Err()
	}
	if perr == nil {
		_, err = conn.Exec(ctx, `UPDATE iap_webhook_state SET cursor=$2, attempts=0, next_at=now(), failing_since=NULL,
			last_status=NULL, last_error=NULL, delivered=delivered+$3, updated_at=now() WHERE name=$1`, p.Name, page.Next, len(page.Events))
		return page.HasMore, err
	}
	st.attempts++
	wait := publishBackoff[min(st.attempts, len(publishBackoff))-1]
	if st.attempts%publishAlertEvery == 0 {
		s.alert(fmt.Sprintf("publisher %s failing for %d attempts (%v): events are waiting", p.Name, st.attempts, perr))
	}
	_, err = conn.Exec(ctx, `UPDATE iap_webhook_state SET attempts=$2, next_at=now() + $3::interval, failing_since=COALESCE(failing_since, now()),
		last_status=NULL, last_error=$4, updated_at=now() WHERE name=$1`, p.Name, st.attempts, wait.String(), perr.Error())
	return false, err
}
