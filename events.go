package iapkit

// 권한 변경 이벤트(spec.md 14장, 이슈 #95). 넣는 일은 DB 트리거가 한다(migrations/015_events.sql).
// 여기는 꺼내 가기(Events), 계정 삭제 이벤트(UserDeleted), 정기 대조가 부르는 만료·정리만 있다.
//
// 꺼내 가기의 순서와 커서: (tx_id, seq). 끝난 트랜잭션(tx_id < 지금 스냅숏의 xmin)의 줄만 내준다.
// seq는 받은 순서라 커밋 순서와 다르다. seq로만 이어 읽으면 늦게 커밋된 줄을 건너뛴다(spec.md 14.3).

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	eventType        = "entitlements.changed"
	eventPageDefault = 100
	eventPageMax     = 500
	eventKeepDefault = 30 * 24 * time.Hour
	eventKeepMin     = 24 * time.Hour
)

var (
	// ErrEventsExpired는 받은 커서의 자리가 보존 기간 정리로 사라졌다는 뜻이다. 받는 쪽은 캐시를 모두 버리고 처음부터 다시 읽는다(410)
	ErrEventsExpired = errors.New("iapkit: 이벤트 커서가 보존 기간을 지났다")
	// ErrBadCursor는 커서 모양이 틀렸다는 뜻이다(400)
	ErrBadCursor = errors.New("iapkit: 이벤트 커서 모양이 틀렸다")
)

// Event는 권한 변경 이벤트 한 건이다. 권한 목록은 싣지 않는다. 받는 쪽은 Entitlements나 /iap/me로 지금 상태를 다시 읽는다.
type Event struct {
	ID     string    `json:"id"`     // 받는 쪽은 이것으로 중복을 거른다
	Type   string    `json:"type"`   // 지금은 entitlements.changed 하나
	UserID string    `json:"userId"` // BIGINT 번호도 글자로
	Reason string    `json:"reason"` // purchase, renew, refund, expire, grant, grant_revoke, transfer, delete. 모르는 값은 "다시 읽기"로 처리한다
	At     time.Time `json:"at"`
	Cursor string    `json:"cursor"` // 이 이벤트 다음부터 읽으려면 after에 그대로 넘긴다
	// 권한을 바꾼 요청의 ID(X-Request-Id, spec.md 2.6). 정기 작업이 바꿨거나 넣는 쪽이 심지 않았으면 없다
	RequestID string `json:"requestId,omitempty"`
}

// EventPage는 한 번 꺼낸 결과다. Next는 다음 요청의 after다(꺼낸 것이 없으면 받은 after 그대로).
type EventPage struct {
	Events  []Event `json:"events"`
	Next    string  `json:"next"`
	HasMore bool    `json:"hasMore"`
}

type eventCursor struct{ tx, seq int64 }

func (c eventCursor) String() string {
	return strconv.FormatInt(c.tx, 10) + "." + strconv.FormatInt(c.seq, 10)
}

func parseEventCursor(s string) (eventCursor, error) {
	if s == "" {
		return eventCursor{}, nil
	}
	a, b, ok := strings.Cut(s, ".")
	if !ok {
		return eventCursor{}, ErrBadCursor
	}
	tx, err1 := strconv.ParseInt(a, 10, 64)
	seq, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || tx < 0 || seq < 0 {
		return eventCursor{}, ErrBadCursor
	}
	return eventCursor{tx, seq}, nil
}

func (c eventCursor) less(o eventCursor) bool {
	return c.tx < o.tx || (c.tx == o.tx && c.seq < o.seq)
}

// Events는 after 다음의 이벤트를 limit개까지 준다. after가 빈 값이면 보관된 가장 앞부터다.
// limit이 0 이하면 100, 500보다 크면 500이다.
//
// 같은 after로 두 번 읽으면 같은 결과다(그사이 끝난 트랜잭션의 이벤트가 뒤에 붙을 수는 있다).
// 데이터베이스 어디선가 끝나지 않은 트랜잭션이 있으면 그 뒤의 이벤트는 그것이 끝날 때까지 나오지 않는다. 잃지는 않는다.
func (s *Kit) Events(ctx context.Context, after string, limit int) (EventPage, error) {
	if on, err := s.moduleOn(ctx, ModuleEvents); err != nil {
		return EventPage{}, err
	} else if !on {
		return EventPage{}, ErrModuleOff
	}
	cur, err := parseEventCursor(after)
	if err != nil {
		return EventPage{}, err
	}
	if limit <= 0 {
		limit = eventPageDefault
	}
	if limit > eventPageMax {
		limit = eventPageMax
	}
	page := EventPage{Events: []Event{}, Next: after}
	// 정리 기준선과 줄을 같은 스냅숏에서 본다. 사이에 정리가 돌아 커서 뒤의 줄이 지워지는 것을 놓치지 않게
	err = pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var purged eventCursor
		if err := tx.QueryRow(ctx, `SELECT tx_id, seq FROM iap_event_marks WHERE name='purged'`).Scan(&purged.tx, &purged.seq); err != nil {
			return err
		}
		if after != "" && cur.less(purged) {
			return ErrEventsExpired
		}
		rows, err := tx.Query(ctx, `SELECT tx_id, seq, event_id::text, user_id, reason, created_at, COALESCE(request_id, '') FROM iap_events
			WHERE (tx_id, seq) > ($1, $2) AND tx_id < txid_snapshot_xmin(txid_current_snapshot())
			ORDER BY tx_id, seq LIMIT $3`, cur.tx, cur.seq, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c eventCursor
			var e Event
			if err := rows.Scan(&c.tx, &c.seq, &e.ID, &e.UserID, &e.Reason, &e.At, &e.RequestID); err != nil {
				return err
			}
			if len(page.Events) == limit {
				page.HasMore = true
				break
			}
			e.Type, e.Cursor = eventType, c.String()
			page.Events = append(page.Events, e)
			page.Next = e.Cursor
		}
		return rows.Err()
	})
	if err != nil {
		return EventPage{}, err
	}
	return page, nil
}

// UserDeleted는 앱이 자기 사용자 줄을 지우는 트랜잭션에서 부른다(spec.md 15.4). 이벤트 reason "delete"를 쓴다.
// 다른 서비스가 그 사용자의 권한 캐시를 지우게 한다. 이벤트를 쓰지 않는 앱은 부를 필요가 없다.
// user는 사용자 테이블의 ID 칸 종류에 맞춘다(LockUser와 같다).
func (s *Kit) UserDeleted(ctx context.Context, tx pgx.Tx, user any) error {
	u, err := s.userOf(user)
	if err != nil {
		return err
	}
	if u.none() {
		return fmt.Errorf("iapkit: 사용자 번호가 비었다")
	}
	// 이벤트 모듈이 없으면 알릴 곳이 없다. 확인은 앱의 트랜잭션 안에서 한다(같은 스냅숏)
	var on bool
	if err = tx.QueryRow(ctx, `SELECT to_regclass('iap_events') IS NOT NULL`).Scan(&on); err != nil || !on {
		return err
	}
	_, err = tx.Exec(ctx, `SELECT iap_event($1, 'delete')`, u.String())
	return err
}

// eventKeep는 이벤트 보존 기간이다. 0이면 30일, 1일보다 짧으면 1일.
func (s *Kit) eventKeep() time.Duration {
	switch {
	case s.EventKeep == 0:
		return eventKeepDefault
	case s.EventKeep < eventKeepMin:
		return eventKeepMin
	}
	return s.EventKeep
}

// iapExpireEvents는 정기 대조가 1분마다 부른다. 지난 기준선과 지금 사이에 끝난 구독·지급의 주인에게 expire를 쓴다.
func (s *Kit) iapExpireEvents(ctx context.Context) (int, error) {
	if on, err := s.moduleOn(ctx, ModuleEvents); err != nil || !on {
		return 0, err
	}
	var n int
	err := s.DB.QueryRow(ctx, `SELECT iap_events_expire()`).Scan(&n)
	return n, err
}

// iapPurgeEvents는 보존 기간이 지난 이벤트를 앞에서부터 지운다(하루에 한 번, iapPurgeOldRecords 안에서).
func (s *Kit) iapPurgeEvents(ctx context.Context) (int64, error) {
	if on, err := s.moduleOn(ctx, ModuleEvents); err != nil || !on {
		return 0, err
	}
	var total int64
	for i := 0; i < 100; i++ { // 한 번에 1000줄씩, 많아야 10만 줄
		var n int64
		if err := s.DB.QueryRow(ctx, `SELECT iap_events_purge(make_interval(secs => $1), $2)`, s.eventKeep().Seconds(), iapPurgeBatch).Scan(&n); err != nil {
			return total, err
		}
		total += n
		if n < iapPurgeBatch {
			break
		}
	}
	return total, nil
}
