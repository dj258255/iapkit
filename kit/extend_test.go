package iapkit

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// 구독 기간 연장(장애 보상): 유효한 구독을 한 번만 늘리고, 같은 보상을 다시 실행해도 두 번 늘리지 않는다.
// 스토어는 처리했는데 응답을 못 받은 경우에도 다시 부르지 않는다(구글은 두 번 보내면 두 번 늘어난다).
func TestIAPAdminExtend(t *testing.T) {
	e := newIAPEnv(t)
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	token, user := e.user()
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	expires := time.Now().UTC().Add(10 * 24 * time.Hour).Truncate(time.Second)
	e.apple.Purchases[txn] = e.subscription(orig, txn, e.accountToken(token), expires)
	if code, body := e.submit(token, "apple", e.plus, txn, false); code != 200 {
		t.Fatalf("구독: %d %v", code, body)
	}
	// 대상이 아닌 구독: 끝난 구독, 주인 없는 구독
	ended, ownerless := iapTestID(t, "ended"), iapTestID(t, "ownerless")
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew) VALUES
		('apple', $1, $3, $4, 'production', 'inactive', now() - interval '1 day', false),
		('apple', $2, NULL, $4, 'production', 'paid', now() + interval '5 days', true)`, ended, ownerless, user, e.plus); err != nil {
		t.Fatal(err)
	}
	expiry := func() time.Time {
		t.Helper()
		var at time.Time
		if err := e.db.QueryRow(e.ctx, "SELECT expires_at FROM iap_subscriptions WHERE original_id=$1", orig).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at.UTC()
	}
	call := func(query string) (int, map[string]any) {
		t.Helper()
		code, out, _ := e.admin("POST", "/admin/iap/extend?"+query+fmt.Sprintf("&user=%d", user), "test-admin-token")
		return code, out
	}
	num := func(out map[string]any, key string) int { return int(out[key].(float64)) }

	// 운영자만, 날수는 1~90, 요청 이름은 꼭
	if code, _, _ := e.admin("POST", "/admin/iap/extend?request=r&days=3", ""); code != 404 {
		t.Fatalf("토큰 없이: %d", code)
	}
	for _, bad := range []string{"request=r&days=0", "request=r&days=91", "days=3", "request=r", "request=a%20b&days=3"} {
		if code, _ := call(bad); code != 400 {
			t.Fatalf("%s: %d", bad, code)
		}
	}
	// 미리 보기는 스토어를 부르지 않는다
	if code, out := call("request=outage-1&days=3&dry=1"); code != 200 || num(out, "targets") != 1 || len(e.apple.Extended) != 0 {
		t.Fatalf("미리 보기: %d %v %v", code, out, e.apple.Extended)
	}
	// 한 번 늘린다. 구독 줄의 만료일이 스토어의 답으로 맞춰진다
	code, out := call("request=outage-1&days=3")
	if code != 200 || num(out, "extended") != 1 || num(out, "failed") != 0 || num(out, "remaining") != 0 {
		t.Fatalf("연장: %d %v", code, out)
	}
	if got := expiry(); !got.Equal(expires.Add(3 * 24 * time.Hour)) {
		t.Fatalf("만료일: %v, 기대 %v", got, expires.Add(3*24*time.Hour))
	}
	if len(e.apple.Extended) != 1 || e.apple.Extended[0] != orig+"+3" {
		t.Fatalf("스토어 호출: %v", e.apple.Extended)
	}
	// 같은 보상을 다시 실행해도 더 늘리지 않는다
	if code, out = call("request=outage-1&days=3"); code != 200 || num(out, "targets") != 0 || num(out, "extended") != 0 || len(e.apple.Extended) != 1 {
		t.Fatalf("다시 실행: %d %v %v", code, out, e.apple.Extended)
	}
	if got := expiry(); !got.Equal(expires.Add(3 * 24 * time.Hour)) {
		t.Fatalf("다시 실행한 뒤 만료일: %v", got)
	}
	var doneRows int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_extensions WHERE request_id='outage-1' AND original_id=$1 AND done_at IS NOT NULL
		AND expires_before=$2 AND expires_after=$3 AND attempts=1`, orig, expires, expires.Add(3*24*time.Hour)).Scan(&doneRows); err != nil || doneRows != 1 {
		t.Fatalf("연장 기록: %d줄 %v", doneRows, err)
	}

	// 스토어는 늘렸는데 응답을 못 받음: 실패로 남고, 다시 실행하면 스토어를 다시 부르지 않고 끝난 것으로 적는다
	e.apple.ExtendLost = true
	if code, out = call("request=outage-2&days=2"); code != 200 || num(out, "failed") != 1 || num(out, "remaining") != 1 {
		t.Fatalf("응답을 못 받은 연장: %d %v", code, out)
	}
	if code, out = call("request=outage-2&days=2"); code != 200 || num(out, "extended") != 1 || num(out, "remaining") != 0 {
		t.Fatalf("다시 실행: %d %v", code, out)
	}
	if got := expiry(); !got.Equal(expires.Add(5 * 24 * time.Hour)) {
		t.Fatalf("두 번 늘어남: %v, 기대 %v", got, expires.Add(5*24*time.Hour))
	}
	// 같은 이름으로 날수를 바꾸면 하지 않는다
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_extensions SET done_at=NULL WHERE request_id='outage-2'"); err != nil {
		t.Fatal(err)
	}
	if code, out = call("request=outage-2&days=7"); code != 200 || num(out, "failed") != 1 || !expiry().Equal(expires.Add(5*24*time.Hour)) {
		t.Fatalf("같은 이름, 다른 날수: %d %v", code, out)
	}

	// 스토어가 거절하면(무료 체험 중 등) 사유를 남기고, 5번 뒤에는 더 시도하지 않는다
	e.apple.ExtendErr = errors.New("apple 연장: 상태 403")
	for i := 0; i < 5; i++ {
		if code, out = call("request=outage-3&days=1"); code != 200 || num(out, "failed") != 1 {
			t.Fatalf("%d번째 거절: %d %v", i, code, out)
		}
	}
	if code, out = call("request=outage-3&days=1"); code != 200 || num(out, "targets") != 0 || num(out, "remaining") != 0 {
		t.Fatalf("5번 실패한 뒤: %d %v", code, out)
	}
	var reason string
	if err := e.db.QueryRow(e.ctx, "SELECT error FROM iap_extensions WHERE request_id='outage-3'").Scan(&reason); err != nil || reason == "" {
		t.Fatalf("거절 사유: %q %v", reason, err)
	}
	if !expiry().Equal(expires.Add(5 * 24 * time.Hour)) {
		t.Fatal("거절됐는데 만료일이 바뀜")
	}
}
