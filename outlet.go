package iapkit

// 이벤트 출구(웹훅, EventPublisher)가 함께 쓰는 부분: 받는 곳마다 한 서버만 돌게 잠그고, 커서를 읽고, 다음 묶음을 꺼낸다.
// 출구의 커서는 모두 iap_webhook_state에 있다(이름은 웹훅과 Publisher를 통틀어 겹치면 안 된다).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// outletBegin은 한 바퀴의 앞부분이다.
//   - 연결 하나에서 세션 advisory lock을 pg_try로 잡는다. 못 잡으면(다른 서버가 도는 중) conn이 nil이다
//   - 트랜잭션은 열지 않는다. 열린 트랜잭션은 스냅숏 xmin을 붙잡아 모든 출구의 꺼내 가기를 늦춘다(spec.md 14.3)
//   - 다시 보낼 시각 전이거나 보낼 것이 없으면 conn이 nil이다
//   - 보존 기간을 넘겨 뒤처졌으면 지금 끝으로 넘기고 경보를 남긴다(conn은 nil)
//
// conn이 nil이 아니면 호출한 쪽이 unlock을 불러야 한다(잠금을 풀고 연결을 돌려준다).
func (s *Kit) outletBegin(ctx context.Context, kind, name string, batch int) (conn *pgxpool.Conn, st webhookState, page EventPage, unlock func(), err error) {
	c, err := s.DB.Acquire(ctx)
	if err != nil {
		return nil, st, page, nil, err
	}
	var got bool
	if err = c.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('iapkit.webhook:' || current_schema() || ':' || $1, 0))`, name).Scan(&got); err != nil || !got {
		c.Release()
		return nil, st, page, nil, err
	}
	unlock = func() {
		// 요청이 취소돼도 풀어야 한다. 연결이 끊겼으면 DB가 이미 풀었다
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = c.Exec(uctx, `SELECT pg_advisory_unlock(hashtextextended('iapkit.webhook:' || current_schema() || ':' || $1, 0))`, name)
		c.Release()
	}
	done := func(e error) (*pgxpool.Conn, webhookState, EventPage, func(), error) {
		unlock()
		return nil, st, page, nil, e
	}
	if st, err = s.webhookLoad(ctx, c, name); err != nil || time.Now().Before(st.nextAt) {
		return done(err)
	}
	page, err = s.Events(ctx, st.cursor, batch)
	if errors.Is(err, ErrEventsExpired) {
		tail, terr := eventTail(ctx, c)
		if terr != nil {
			return done(terr)
		}
		s.alert(fmt.Sprintf("%s %s fell behind event retention: skipped to now, receivers must reload all users", kind, name))
		_, err = c.Exec(ctx, `UPDATE iap_webhook_state SET cursor=$2, attempts=0, next_at=now(), failing_since=NULL, updated_at=now() WHERE name=$1`, name, tail)
		return done(err)
	}
	if err != nil || len(page.Events) == 0 {
		return done(err)
	}
	return c, st, page, unlock, nil
}
