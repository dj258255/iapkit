package iapkit

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// reasonsOf는 그 사용자의 이벤트 이유를 커서 순서대로 준다(DB를 바로 읽는다. 꺼내 가기는 아래 시험이 따로 본다)
func (e *iapEnv) reasonsOf(user int64) []string {
	e.t.Helper()
	rows, err := e.db.Query(e.ctx, `SELECT reason FROM iap_events WHERE user_id=$1 ORDER BY tx_id, seq`, strconv.FormatInt(user, 10))
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *iapEnv) wantReasons(user int64, when string, want ...string) {
	e.t.Helper()
	got := e.reasonsOf(user)
	if len(got) != len(want) {
		e.t.Fatalf("%s: 이벤트 %v, 기대 %v", when, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			e.t.Fatalf("%s: 이벤트 %v, 기대 %v", when, got, want)
		}
	}
}

// 구독: 구매 → 다시 제출(바뀐 것 없음) → 갱신 → 복원으로 옮김 → 환불 → 다시 결제 → 만료
func TestEventsSubscription(t *testing.T) {
	e := newIAPEnv(t)
	a, idA := e.user()
	b, idB := e.user()
	accountA := e.accountToken(a)
	e.accountToken(b)
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, accountA, time.Now().Add(time.Hour))
	if code, body := e.submit(a, "apple", e.plus, txn, false); code != 200 {
		t.Fatalf("구독 제출 %d %v", code, body)
	}
	e.wantReasons(idA, "구매", "purchase")
	if code, body := e.submit(a, "apple", e.plus, txn, false); code != 200 || body["status"] != "already" {
		t.Fatalf("다시 제출 %d %v", code, body)
	}
	e.wantReasons(idA, "같은 거래를 다시 냄(바뀐 것 없음)", "purchase")

	txn2 := iapTestID(t, "txn2")
	e.apple.Purchases[txn2] = e.subscription(orig, txn2, accountA, time.Now().Add(48*time.Hour))
	if code, body := e.submit(a, "apple", e.plus, txn2, false); code != 200 {
		t.Fatalf("갱신 %d %v", code, body)
	}
	e.wantReasons(idA, "갱신", "purchase", "renew")

	if code, body := e.submit(b, "apple", e.plus, txn2, true); code != 200 || !plusIn(body) {
		t.Fatalf("복원 %d %v", code, body)
	}
	e.wantReasons(idA, "옮김(옛 주인)", "purchase", "renew", "transfer")
	e.wantReasons(idB, "옮김(새 주인)", "transfer")

	// 어느 쓰기든(알림, 대조, 손으로 고친 SQL) 같은 규칙이다: 트리거가 본다
	for _, step := range []struct{ sql, want string }{
		{`UPDATE iap_subscriptions SET state='revoked' WHERE original_id=$1`, "refund"},
		{`UPDATE iap_subscriptions SET state='paid' WHERE original_id=$1`, "purchase"},
		{`UPDATE iap_subscriptions SET state='inactive' WHERE original_id=$1`, "expire"},
		{`UPDATE iap_subscriptions SET state='paid', expires_at=expires_at + interval '1 day' WHERE original_id=$1`, "renew"},
		{`UPDATE iap_subscriptions SET auto_renew=false WHERE original_id=$1`, ""}, // 권한과 상관없는 칸
	} {
		before := len(e.reasonsOf(idB))
		if _, err := e.db.Exec(e.ctx, step.sql, orig); err != nil {
			t.Fatal(err)
		}
		got := e.reasonsOf(idB)
		if step.want == "" {
			if len(got) != before {
				t.Fatalf("%s: 이벤트가 생김 %v", step.sql, got)
			}
			continue
		}
		if len(got) != before+1 || got[len(got)-1] != step.want {
			t.Fatalf("%s: %v (마지막이 %s여야 한다)", step.sql, got, step.want)
		}
	}
}

// 한 번 사는 상품: 대상이 정해져 세어질 때 purchase, 환불로 빠질 때 refund
func TestEventsOneTime(t *testing.T) {
	e := newIAPEnv(t)
	token, id := e.user()
	tok := iapTestID(t, "tok")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	if code, body := e.submitYear(token, "google", e.oneTime, tok, 2026); code != 200 {
		t.Fatalf("제출 %d %v", code, body)
	}
	e.wantReasons(id, "구매", "purchase")
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET state='revoked', revoked_at=now() WHERE route='google' AND transaction_id=$1`, tok); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "환불", "purchase", "refund")
	// 금액·영수증 번호를 채우는 쓰기는 권한과 상관없다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET order_id='GPA.1', price_milli=1000 WHERE route='google' AND transaction_id=$1`, tok); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "금액 채우기", "purchase", "refund")
}

// 운영자 지급, 한 트랜잭션에서 같은 이유는 한 건, 롤백하면 없음
func TestEventsGrantsOncePerTxAndRollback(t *testing.T) {
	e := newIAPEnv(t)
	_, id := e.user()
	grant := func(tx pgx.Tx, ent string) {
		if _, err := tx.Exec(e.ctx, `INSERT INTO iap_grants(user_id, entitlement, reason, granted_by) VALUES ($1,$2,'시험','t')`, id, ent); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	grant(tx, "a")
	grant(tx, "b")
	if err = tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "한 트랜잭션에서 두 번 줌", "grant")

	tx, _ = e.db.Begin(e.ctx)
	grant(tx, "c")
	_ = tx.Rollback(e.ctx)
	e.wantReasons(id, "롤백", "grant")

	if _, err = e.db.Exec(e.ctx, `UPDATE iap_grants SET revoked_at=now(), revoked_by='t' WHERE user_id=$1 AND entitlement='a'`, id); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "회수", "grant", "grant_revoke")
	// 이미 닫힌 것을 다시 닫으면(값이 그대로) 없음
	if _, err = e.db.Exec(e.ctx, `UPDATE iap_grants SET revoked_by='t2' WHERE user_id=$1 AND entitlement='a'`, id); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "회수한 줄 다시 고침", "grant", "grant_revoke")
}

// 시각이 지나서 끝난 구독·지급은 정기 대조가 expire를 쓴다. 한 번만 쓴다
func TestEventsExpireByTime(t *testing.T) {
	e := newIAPEnv(t)
	_, id := e.user()
	orig := iapTestID(t, "orig")
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew)
		VALUES ('apple',$1,$2,$3,'production','paid', now() + interval '1 second', true)`, orig, id, e.plus); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_grants(user_id, entitlement, reason, granted_by, expires_at) VALUES ($1,'x','시험','t', now() + interval '1 second')`, id); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "구매·지급", "purchase", "grant")
	if _, err := e.srv.iapExpireEvents(e.ctx); err != nil { // 기준선을 지금으로
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := e.srv.iapExpireEvents(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "시각이 지남(구독과 지급이 한 바퀴에 끝나 한 건)", "purchase", "grant", "expire")
	if _, err := e.srv.iapExpireEvents(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "다음 바퀴", "purchase", "grant", "expire")
}

// 계정 삭제: 외래 키의 SET NULL은 이벤트가 없고, UserDeleted가 delete를 쓴다
func TestEventsUserDeleted(t *testing.T) {
	e := newIAPEnv(t)
	token, id := e.user()
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, e.accountToken(token), time.Now().Add(time.Hour))
	e.submit(token, "apple", e.plus, txn, false)
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.srv.UserDeleted(e.ctx, tx, id); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, `DELETE FROM users WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.wantReasons(id, "삭제", "purchase", "delete")
}

// 꺼내 가기: 페이지, 같은 커서 두 번, 모양이 틀린 커서
func TestEventsPull(t *testing.T) {
	e := newIAPEnv(t)
	tail := e.eventTail()
	_, id := e.user()
	for i := 0; i < 5; i++ {
		if _, err := e.db.Exec(e.ctx, `SELECT iap_event($1, 'grant')`, strconv.FormatInt(id, 10)); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "다섯 건이 보임", func() bool { got, _ := e.pullAll(tail); return len(got) >= 5 })
	p1, err := e.srv.Events(e.ctx, tail, 3)
	if err != nil || len(p1.Events) != 3 || !p1.HasMore || p1.Next != p1.Events[2].Cursor {
		t.Fatalf("첫 쪽 %+v %v", p1, err)
	}
	again, _ := e.srv.Events(e.ctx, tail, 3)
	for i := range again.Events {
		if again.Events[i].ID != p1.Events[i].ID {
			t.Fatalf("같은 커서로 다른 결과")
		}
	}
	p2, err := e.srv.Events(e.ctx, p1.Next, 3)
	if err != nil || len(p2.Events) != 2 || p2.HasMore {
		t.Fatalf("둘째 쪽 %+v %v", p2, err)
	}
	p3, _ := e.srv.Events(e.ctx, p2.Next, 3)
	if len(p3.Events) != 0 || p3.Next != p2.Next {
		t.Fatalf("끝 %+v", p3)
	}
	ev := p1.Events[0]
	if ev.Type != "entitlements.changed" || ev.UserID != strconv.FormatInt(id, 10) || ev.Reason != "grant" || len(ev.ID) != 36 || ev.ID[14] != '4' {
		t.Fatalf("이벤트 모양 %+v", ev)
	}
	for _, bad := range []string{"x", "1", "1.", ".1", "-1.2", "1.2.3"} {
		if _, err = e.srv.Events(e.ctx, bad, 1); !errors.Is(err, ErrBadCursor) {
			t.Errorf("커서 %q: %v", bad, err)
		}
	}
}

// eventually는 cond가 참이 될 때까지 30초 동안 다시 본다.
// 꺼내 가기는 끝난 트랜잭션보다 오래된 트랜잭션이 열려 있으면 그 뒤 줄을 아직 내주지 않는다(spec.md 14.3).
// go test ./...는 패키지를 동시에 돌리고 DB를 함께 쓰므로, 다른 패키지의 트랜잭션이 끝나기를 기다려야 한다
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if cond() {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("30초 안에 되지 않음: %s", what)
		}
	}
}

// eventTail은 지금 보이는 마지막 커서다(다른 시험이 남긴 이벤트를 건너뛰려고).
// 먼저 지금보다 앞서 시작한 트랜잭션이 모두 끝나기를 기다린다. 다른 패키지의 트랜잭션이 xmin을 붙잡고 있으면
// 앞 시험이 쓴 이벤트가 아직 보이지 않다가 나중에 끝 뒤로 끼어든다(spec.md 14.3의 정상 동작)
func (e *iapEnv) eventTail() string {
	e.t.Helper()
	var now int64
	if err := e.db.QueryRow(e.ctx, `SELECT txid_current()`).Scan(&now); err != nil {
		e.t.Fatal(err)
	}
	eventually(e.t, "앞선 트랜잭션이 끝남", func() bool {
		var xmin int64
		if err := e.db.QueryRow(e.ctx, `SELECT txid_snapshot_xmin(txid_current_snapshot())`).Scan(&xmin); err != nil {
			e.t.Fatal(err)
		}
		return xmin > now
	})
	var after string
	for {
		p, err := e.srv.Events(e.ctx, after, eventPageMax)
		if err != nil {
			e.t.Fatal(err)
		}
		after = p.Next
		if !p.HasMore {
			return after
		}
	}
}

// pullAll은 after부터 지금 보이는 끝까지 읽어 사용자 번호들을 모은다
func (e *iapEnv) pullAll(after string) (users []string, next string) {
	e.t.Helper()
	for {
		p, err := e.srv.Events(e.ctx, after, eventPageMax)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, ev := range p.Events {
			users = append(users, ev.UserID)
		}
		after = p.Next
		if !p.HasMore {
			return users, after
		}
	}
}

// spec.md 14.6: 번호를 거꾸로 커밋해도 받는 쪽이 모든 이벤트를 받는다
func TestEventsReverseCommit(t *testing.T) {
	e := newIAPEnv(t)
	ctx := context.Background()
	write := func(tx pgx.Tx, user string) {
		if _, err := tx.Exec(ctx, `SELECT iap_event($1, 'grant')`, user); err != nil {
			t.Fatal(err)
		}
	}
	seen := func(users []string, want string) bool {
		for _, u := range users {
			if u == want {
				return true
			}
		}
		return false
	}
	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)

	// 경우 1: T1이 번호를 먼저 받고 늦게 커밋한다. T2는 나중 번호로 먼저 커밋한다
	cur := e.eventTail()
	t1, _ := e.db.Begin(ctx)
	t2, _ := e.db.Begin(ctx)
	write(t1, "rc1-a-"+stamp)
	write(t2, "rc1-b-"+stamp)
	if err := t2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, cur := e.pullAll(cur)
	if seen(got, "rc1-a-"+stamp) {
		t.Fatal("커밋 전 이벤트가 보임")
	}
	if err := t1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// 둘 다 기다린다: 같은 DB를 쓰는 다른 트랜잭션(CI의 다른 패키지 시험)이 T1과 T2 사이 번호로 열려 있으면 T2는 그것이 끝난 뒤에 보인다
	eventually(t, "경우 1의 T1·T2가 보임", func() bool {
		more, next := e.pullAll(cur)
		got, cur = append(got, more...), next
		return seen(got, "rc1-a-"+stamp) && seen(got, "rc1-b-"+stamp)
	})
	if !seen(got, "rc1-b-"+stamp) {
		t.Fatalf("경우 1에서 빠짐: %v", got)
	}

	// 경우 2: T2가 트랜잭션 ID를 먼저 받는다(다른 쓰기). T1이 번호를 먼저 받고, T2가 나중 번호로 먼저 커밋한다.
	// 번호로만 이어 읽거나 "xmin 조건 + 번호"로 읽으면 T1을 놓친다
	cur = e.eventTail()
	t2, _ = e.db.Begin(ctx)
	if _, err := t2.Exec(ctx, `SELECT txid_current()`); err != nil {
		t.Fatal(err)
	}
	t1, _ = e.db.Begin(ctx)
	write(t1, "rc2-a-"+stamp)
	write(t2, "rc2-b-"+stamp)
	if err := t2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, cur = e.pullAll(cur)
	if err := t1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "경우 2의 T1·T2가 보임", func() bool {
		more, next := e.pullAll(cur)
		got, cur = append(got, more...), next
		return seen(got, "rc2-a-"+stamp) && seen(got, "rc2-b-"+stamp)
	})
	if !seen(got, "rc2-b-"+stamp) {
		t.Fatalf("경우 2에서 빠짐: %v", got)
	}
}

// 보존 기간 정리: 앞에서부터 지우고, 지운 자리보다 앞의 커서는 410(ErrEventsExpired)
func TestEventsPurge(t *testing.T) {
	e := newIAPEnv(t)
	start := e.eventTail()
	_, id := e.user()
	for i := 0; i < 3; i++ {
		if _, err := e.db.Exec(e.ctx, `SELECT iap_event($1, 'grant')`, strconv.FormatInt(id, 10)); err != nil {
			t.Fatal(err)
		}
	}
	var p EventPage
	eventually(t, "세 건이 보임", func() bool { p, _ = e.srv.Events(e.ctx, start, 3); return len(p.Events) == 3 })
	middle := p.Events[1].Cursor
	// 앞의 둘까지(다른 시험의 이벤트 포함) 오래된 것으로 만든다
	c, _ := parseEventCursor(middle)
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_events SET created_at = now() - interval '40 days' WHERE (tx_id, seq) <= ($1, $2)`, c.tx, c.seq); err != nil {
		t.Fatal(err)
	}
	// 정리도 끝난 트랜잭션의 줄만 지우므로, 다른 패키지의 트랜잭션이 끝날 때까지 다시 부른다
	eventually(t, "지운 자리 앞의 커서가 410", func() bool {
		if _, err := e.srv.iapPurgeEvents(e.ctx); err != nil {
			t.Fatal(err)
		}
		_, err := e.srv.Events(e.ctx, start, 10)
		return errors.Is(err, ErrEventsExpired)
	})
	rest, err := e.srv.Events(e.ctx, middle, 10)
	if err != nil || len(rest.Events) == 0 || rest.Events[0].Cursor != p.Events[2].Cursor {
		t.Fatalf("지운 끝의 커서: %+v %v", rest, err)
	}
	// 처음부터(빈 커서)는 늘 된다
	if _, err = e.srv.Events(e.ctx, "", 1); err != nil {
		t.Fatal(err)
	}
	// 1일보다 짧은 보존은 DB 함수가 거절한다
	if _, err = e.db.Exec(e.ctx, `SELECT iap_events_purge(interval '1 hour', 10)`); err == nil {
		t.Fatal("1시간 보존이 통과")
	}
}
