package iapkit

import (
	"testing"
	"time"
)

// 보관 기간이 지난 기록 지우기: 탈퇴로 연결이 끊긴 줄만, 5년이 지난 것만 지운다. 살아 있는 계정의 줄은 오래돼도 남는다.
// 지운 한 번 사는 상품 거래가 다른 계정으로 다시 제출돼도 한 번 사는 상품을 주지 않는다.
func TestIAPPurgeOldRecords(t *testing.T) {
	e := newIAPEnv(t)
	// 테이블에 다른 시험이 남긴 오래된 줄이 없게 이 시험이 만든 줄만 센다
	gone, goneID := e.user()
	live, liveID := e.user()
	buy := func(token, tok string) {
		t.Helper()
		e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
		if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 || body["status"] != "granted" {
			t.Fatalf("구매: %d %v", code, body)
		}
	}
	oldGone, newGone, oldLive := iapTestID(t, "old-gone"), iapTestID(t, "new-gone"), iapTestID(t, "old-live")
	buy(gone, oldGone)
	buy(gone, newGone)
	buy(live, oldLive)
	old := "now() - interval '5 years 1 day'"
	for _, q := range []string{
		"UPDATE iap_purchases SET purchased_at = " + old + " WHERE transaction_id IN ($1, $2)",
	} {
		if _, err := e.db.Exec(e.ctx, q, oldGone, oldLive); err != nil {
			t.Fatal(err)
		}
	}
	// 구독 · 고지 · 알림도 한 줄씩: 탈퇴한 계정의 오래된 것, 살아 있는 계정의 오래된 것
	sub := func(user int64, original, state, expires string) {
		t.Helper()
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew, updated_at)
			VALUES('apple', $1, $2, $3, 'production', $4, `+expires+`, false, `+expires+`)`, original, user, e.plus, state); err != nil {
			t.Fatal(err)
		}
	}
	subGone, subLive, subPaid := iapTestID(t, "sub-gone"), iapTestID(t, "sub-live"), iapTestID(t, "sub-paid")
	sub(goneID, subGone, "inactive", old)
	sub(liveID, subLive, "inactive", old)
	sub(goneID, subPaid, "paid", "now() + interval '1 day'")
	noticeGone, noticeLive := iapTestID(t, "n-gone"), iapTestID(t, "n-live")
	for user, key := range map[int64]string{goneID: noticeGone, liveID: noticeLive} {
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_notices(user_id, kind, template, dedupe_key, created_at) VALUES($1, 'expired', 'T8', $2, `+old+`)`, user, key); err != nil {
			t.Fatal(err)
		}
	}
	notifOld, notifNew, notifPending := iapTestID(t, "nf-old"), iapTestID(t, "nf-new"), iapTestID(t, "nf-pending")
	for id, v := range map[string][2]string{notifOld: {"processed", old}, notifNew: {"processed", "now() - interval '4 years'"}, notifPending: {"received", old}} {
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_notifications(route, notification_id, kind, payload, result, received_at) VALUES('apple', $1, 'TEST', '{}', $2, `+v[1]+`)`, id, v[0]); err != nil {
			t.Fatal(err)
		}
	}
	has := func(table, col, key string) bool {
		t.Helper()
		var n int
		if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM "+table+" WHERE "+col+"=$1", key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}

	// 계정이 살아 있는 동안에는 아무것도 지우지 않는다(알림 원문만 예외)
	if _, err := e.srv.iapPurgeOldRecords(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if !has("iap_purchases", "transaction_id", oldGone) || !has("iap_subscriptions", "original_id", subGone) || !has("iap_notices", "dedupe_key", noticeGone) {
		t.Fatal("계정이 있는데 기록이 지워짐")
	}
	if has("iap_notifications", "notification_id", notifOld) || !has("iap_notifications", "notification_id", notifNew) || !has("iap_notifications", "notification_id", notifPending) {
		t.Fatal("알림 원문: 5년 지난 처리된 줄만 지워야 함")
	}

	// 탈퇴: 연결이 끊긴다
	if _, err := e.db.Exec(e.ctx, "DELETE FROM users WHERE id=$1", goneID); err != nil {
		t.Fatal(err)
	}
	// 하루에 한 번만 돈다
	if out, err := e.srv.iapPurgeOldRecords(e.ctx, false); err != nil || out != (iapPurged{}) {
		t.Fatalf("하루 안에 다시 돎: %+v %v", out, err)
	}
	out, err := e.srv.iapPurgeOldRecords(e.ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if out.Purchases < 1 || out.Subscriptions < 1 || out.Notices < 1 {
		t.Fatalf("지운 수: %+v", out)
	}
	for name, c := range map[string]struct {
		table, col, key string
		want            bool
	}{
		"탈퇴 · 5년 지난 거래":    {"iap_purchases", "transaction_id", oldGone, false},
		"탈퇴 · 최근 거래":       {"iap_purchases", "transaction_id", newGone, true},
		"살아 있는 계정의 오래된 거래": {"iap_purchases", "transaction_id", oldLive, true},
		"탈퇴 · 끝난 구독":       {"iap_subscriptions", "original_id", subGone, false},
		"살아 있는 계정의 끝난 구독":  {"iap_subscriptions", "original_id", subLive, true},
		"탈퇴 · 유효한 구독":      {"iap_subscriptions", "original_id", subPaid, true},
		"탈퇴 · 오래된 고지":      {"iap_notices", "dedupe_key", noticeGone, false},
		"살아 있는 계정의 오래된 고지": {"iap_notices", "dedupe_key", noticeLive, true},
	} {
		if has(c.table, c.col, c.key) != c.want {
			t.Fatalf("%s: 남음=%v, 기대=%v", name, !c.want, c.want)
		}
	}
	// 살아 있는 계정의 한 번 사는 상품은 그대로다
	if code, body := e.call("GET", "/iap/me", live, nil); code != 200 || unitsIn(body, 2026) != 2 {
		t.Fatalf("살아 있는 계정의 한 번 사는 상품: %d %v", code, body)
	}
	// 지운 거래를 다른 계정이 다시 제출해도 한 번 사는 상품을 주지 않는다(계정 연결 값이 지워진 계정의 것)
	thief, _ := e.user()
	code, body := e.submit(thief, "google", e.oneTime, oldGone, false)
	if unitsIn(body, 2026) != 0 || body["status"] == "granted" {
		t.Fatalf("지운 거래로 한 번 사는 상품을 줌: %d %v", code, body)
	}
	// 계정 연결 값이 없는 거래는 검증을 그대로 통과한다. 지워진 뒤 다시 와도 보관 기간보다 오래돼 주지 않는다
	bare := iapTestID(t, "bare-old")
	p := e.oneTimePurchase(bare, "")
	p.PurchasedAt = time.Now().UTC().AddDate(-5, 0, -2)
	e.google.Purchases[bare] = p
	if code, body = e.submitYear(thief, "google", e.oneTime, bare, 2026); code != 409 || errCode(body) != "iap_too_old" {
		t.Fatalf("연결 값 없는 오래된 거래: %d %v", code, body)
	}
	if has("iap_purchases", "transaction_id", bare) {
		t.Fatal("거절한 오래된 거래가 원장에 남음")
	}
	// 경계: 지우는 기준(5년)에 닿기 전날부터 막는다. 그보다 최근 거래는 받는다
	now := time.Now()
	if !iapPastRetention(now.AddDate(-5, 0, 0), now) || iapPastRetention(now.AddDate(-5, 0, 2), now) || !iapPastRetention(time.Time{}, now) {
		t.Fatal("보관 기간 경계가 틀림")
	}
	recent := iapTestID(t, "bare-recent")
	e.google.Purchases[recent] = e.oneTimePurchase(recent, "")
	if code, body = e.submitYear(thief, "google", e.oneTime, recent, 2027); code != 200 || body["status"] != "granted" {
		t.Fatalf("연결 값 없는 최근 거래: %d %v", code, body)
	}
	if code, body = e.call("GET", "/iap/me", thief, nil); code != 200 || unitsIn(body, 2026) != 0 {
		t.Fatalf("다시 제출한 계정의 한 번 사는 상품: %d %v", code, body)
	}
}
