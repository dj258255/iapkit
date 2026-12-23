package iapkit

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 보관 테이블의 칸은 원래 테이블에서 user_id만 뺀 것(+ archived_at)이고, 옮기는 칸 목록(iapArchive*Cols)과 같다.
// 원래 테이블에 칸을 더하고 보관 테이블·목록을 잊으면 여기서 걸린다(잊으면 옮길 때 그 칸의 값이 사라진다)
func TestIAPArchiveColumns(t *testing.T) {
	e := newIAPEnv(t)
	cols := func(table string) []string {
		t.Helper()
		rows, err := e.db.Query(e.ctx, "SELECT column_name::text FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=$1", table)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var c string
			if err = rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		}
		sort.Strings(out)
		return out
	}
	for live, c := range map[string]struct{ archive, list string }{
		"iap_purchases":     {"iap_withdrawn_purchases", iapArchivePurchaseCols},
		"iap_subscriptions": {"iap_withdrawn_subscriptions", iapArchiveSubscriptionCols},
		"iap_notices":       {"iap_withdrawn_notices", iapArchiveNoticeCols},
	} {
		var want []string
		for _, col := range cols(live) {
			if col != "user_id" {
				want = append(want, col)
			}
		}
		list := strings.Split(c.list, ", ")
		sort.Strings(list)
		if strings.Join(list, ",") != strings.Join(want, ",") {
			t.Fatalf("%s: 옮기는 칸 목록이 테이블과 다름\n목록 %v\n테이블 %v", live, list, want)
		}
		got := cols(c.archive)
		sort.Strings(got)
		wantArchive := append(append([]string{}, want...), "archived_at")
		sort.Strings(wantArchive)
		if strings.Join(got, ",") != strings.Join(wantArchive, ",") {
			t.Fatalf("%s: 칸이 다름\n보관 %v\n기대 %v", c.archive, got, wantArchive)
		}
		if contains(got, "user_id") {
			t.Fatalf("%s에 user_id가 있음", c.archive)
		}
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// 탈퇴한 계정의 기록은 보관 테이블로 옮겨지고, 옮긴 뒤에도 돈이 걸린 판단은 전과 같다:
// 다른 계정이 같은 거래를 다시 내도 주지 않고, 환불 알림은 옮긴 줄에 남고, 월별 집계에서 빠지지 않는다.
func TestIAPArchiveDetached(t *testing.T) {
	e := newIAPEnv(t)
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	gone, goneID := e.user()
	live, liveID := e.user()
	buy := func(token, tok string) {
		t.Helper()
		e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
		if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 || body["status"] != "granted" {
			t.Fatalf("구매: %d %v", code, body)
		}
	}
	settled, fresh, kept := iapTestID(t, "settled"), iapTestID(t, "fresh"), iapTestID(t, "kept")
	buy(gone, settled)
	buy(gone, fresh)
	buy(live, kept)
	// 금액을 넣어 월별 집계를 본다. settled·kept는 정리 기간(5일)이 지난 거래로 만든다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET created_at = now() - interval '6 days', currency='KRW', price_milli=1000000
		WHERE transaction_id IN ($1, $2)`, settled, kept); err != nil {
		t.Fatal(err)
	}
	sub := func(user int64, original, state, expires string) {
		t.Helper()
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew)
			VALUES('apple', $1, $2, $3, 'production', $4, `+expires+`, false)`, original, user, e.plus, state); err != nil {
			t.Fatal(err)
		}
	}
	subEnded, subJustEnded, subPaid, subLive := iapTestID(t, "sub-ended"), iapTestID(t, "sub-just"), iapTestID(t, "sub-paid"), iapTestID(t, "sub-live")
	sub(goneID, subEnded, "inactive", "now() - interval '6 days'")
	sub(goneID, subJustEnded, "inactive", "now() - interval '1 day'")
	sub(goneID, subPaid, "paid", "now() + interval '20 days'")
	sub(liveID, subLive, "inactive", "now() - interval '6 days'")
	// 끝난 구독의 갱신 거래 한 줄(탈퇴한 계정의 것)
	renewal := iapTestID(t, "renewal")
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases(route, transaction_id, original_id, user_id, product_id, kind, env, state, purchased_at, created_at)
		VALUES('apple', $1, $2, $3, $4, 'subscription', 'production', 'paid', now() - interval '40 days', now() - interval '40 days')`, renewal, subEnded, goneID, e.plus); err != nil {
		t.Fatal(err)
	}
	noticeGone, noticeLive := iapTestID(t, "n-gone"), iapTestID(t, "n-live")
	for user, key := range map[int64]string{goneID: noticeGone, liveID: noticeLive} {
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_notices(user_id, kind, template, dedupe_key) VALUES($1, 'expired', 'T8', $2)`, user, key); err != nil {
			t.Fatal(err)
		}
	}
	count := func(table, col, key string) int {
		t.Helper()
		var n int
		if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM "+table+" WHERE "+col+"=$1", key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	monthly := func() (bought, refunded float64) {
		t.Helper()
		code, out, raw := e.admin("GET", "/admin/iap/monthly?month="+time.Now().UTC().Format("2006-01"), "test-admin-token")
		if code != 200 {
			t.Fatalf("월별 집계: %d %s", code, raw)
		}
		for _, r := range out["bought"].([]any) {
			m := r.(map[string]any)
			if m["product_id"] == e.oneTime {
				bought += m["bought"].(float64)
				refunded += m["refunded"].(float64)
			}
		}
		return
	}
	boughtBefore, _ := monthly()

	// 계정이 있는 동안에는 아무것도 옮기지 않는다
	if out, err := e.srv.iapArchiveDetached(e.ctx); err != nil || out != (iapArchived{}) {
		// 다른 시험이 남긴 주인 없는 줄이 있을 수 있어 수는 아래에서 이 시험의 줄로 본다
		if err != nil {
			t.Fatal(err)
		}
	}
	if count("iap_purchases", "transaction_id", settled) != 1 || count("iap_withdrawn_purchases", "transaction_id", settled) != 0 {
		t.Fatal("계정이 있는데 거래가 옮겨짐")
	}

	// 탈퇴 → 옮기기
	if _, err := e.db.Exec(e.ctx, "DELETE FROM users WHERE id=$1", goneID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.iapArchiveDetached(e.ctx); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		live, archive, col, key string
		moved                   bool
	}{
		"탈퇴 · 정리된 거래":      {"iap_purchases", "iap_withdrawn_purchases", "transaction_id", settled, true},
		"탈퇴 · 방금 산 거래":     {"iap_purchases", "iap_withdrawn_purchases", "transaction_id", fresh, false},
		"살아 있는 계정의 거래":     {"iap_purchases", "iap_withdrawn_purchases", "transaction_id", kept, false},
		"탈퇴 · 구독의 갱신 거래":   {"iap_purchases", "iap_withdrawn_purchases", "transaction_id", renewal, true},
		"탈퇴 · 끝난 구독":       {"iap_subscriptions", "iap_withdrawn_subscriptions", "original_id", subEnded, true},
		"탈퇴 · 막 끝난 구독":     {"iap_subscriptions", "iap_withdrawn_subscriptions", "original_id", subJustEnded, false},
		"탈퇴 · 결제가 이어지는 구독": {"iap_subscriptions", "iap_withdrawn_subscriptions", "original_id", subPaid, false},
		"살아 있는 계정의 끝난 구독":  {"iap_subscriptions", "iap_withdrawn_subscriptions", "original_id", subLive, false},
		"탈퇴 · 고지":          {"iap_notices", "iap_withdrawn_notices", "dedupe_key", noticeGone, true},
		"살아 있는 계정의 고지":     {"iap_notices", "iap_withdrawn_notices", "dedupe_key", noticeLive, false},
	} {
		inLive, inArchive := count(c.live, c.col, c.key), count(c.archive, c.col, c.key)
		if c.moved && (inLive != 0 || inArchive != 1) || !c.moved && (inLive != 1 || inArchive != 0) {
			t.Fatalf("%s: 원래 %d줄, 보관 %d줄, 옮겨져야 함=%v", name, inLive, inArchive, c.moved)
		}
	}
	// 옮긴 값이 그대로다
	var target *string
	var price int64
	if err := e.db.QueryRow(e.ctx, "SELECT target, price_milli FROM iap_withdrawn_purchases WHERE transaction_id=$1", settled).Scan(&target, &price); err != nil || target == nil || *target != "2026" || price != 1000000 {
		t.Fatalf("옮긴 거래의 값: target=%v price=%d err=%v", target, price, err)
	}
	// 매출은 탈퇴로 줄지 않는다
	if b, _ := monthly(); b != boughtBefore {
		t.Fatalf("월별 집계가 옮긴 뒤 달라짐: %v → %v", boughtBefore, b)
	}

	// 다른 계정이 옮겨진 거래를 다시 내도 주지 않는다(탈퇴 → 재가입 → 같은 영수증). 원장에 새 줄도 생기지 않는다
	thief, _ := e.user()
	refundsBefore := len(e.google.Refunded)
	code, body := e.submitYear(thief, "google", e.oneTime, settled, 2026)
	if code != 409 || errCode(body) != "iap_other_account" {
		t.Fatalf("옮겨진 거래를 다시 냄: %d %v", code, body)
	}
	if code, body = e.submit(thief, "google", e.oneTime, settled, true); code != 409 {
		t.Fatalf("옮겨진 거래를 복원으로 냄: %d %v", code, body)
	}
	if count("iap_purchases", "transaction_id", settled) != 0 {
		t.Fatal("옮겨진 거래가 원장에 다시 생김")
	}
	if code, body = e.call("GET", "/iap/me", thief, nil); code != 200 || unitsIn(body, 2026) != 0 {
		t.Fatalf("다시 낸 계정이 칸을 받음: %d %v", code, body)
	}
	if len(e.google.Refunded) != refundsBefore {
		t.Fatalf("이미 준 거래를 환불함: %v", e.google.Refunded)
	}

	// 구독의 옮겨진 갱신 거래는 원장에 다시 들어가지 않는다(같은 거래가 매출에 두 번 잡히지 않게)
	p := e.subscription(subEnded, renewal, "", time.Now().Add(-6*24*time.Hour))
	if inserted, err := iapRecordPurchase(e.ctx, e.db, userID{}, iap.KindSubscription, p, false); err != nil || inserted {
		t.Fatalf("옮겨진 갱신 거래가 다시 들어감: %v %v", inserted, err)
	}
	if count("iap_purchases", "transaction_id", renewal) != 0 {
		t.Fatal("옮겨진 갱신 거래가 원장에 남음")
	}

	// 환불 알림은 옮긴 줄에 남는다. 처리는 끝나고(다시 시도하지 않는다) 집계에 환불로 잡힌다
	id := iapTestID(t, "void")
	e.notify("google", iap.Notice{ID: id, Type: "voided/2", Voided: true, Target: &iap.Ref{Kind: iap.KindProduct, ID: settled}}, "Bearer pubsub")
	e.sweep()
	var state string
	var revokedAt *time.Time
	if err := e.db.QueryRow(e.ctx, "SELECT state, revoked_at FROM iap_withdrawn_purchases WHERE transaction_id=$1", settled).Scan(&state, &revokedAt); err != nil || state != "revoked" || revokedAt == nil {
		t.Fatalf("옮긴 줄의 환불: state=%s revoked_at=%v err=%v", state, revokedAt, err)
	}
	if result, note, _ := e.noticeResult("google", id); result != "processed" {
		t.Fatalf("옮긴 거래의 환불 알림: %s %s", result, note)
	}
	if _, r := monthly(); r < 1 {
		t.Fatal("옮긴 거래의 환불이 집계에 없음")
	}

	// 영수증 번호로 찾으면 보관된 거래로 나온다(사용자 번호 없이)
	code, out, raw := e.admin("GET", "/admin/iap/lookup?order="+settled, "test-admin-token")
	if code != 200 {
		t.Fatalf("보관된 거래 조회: %d %s", code, raw)
	}
	m := out["matches"].([]any)[0].(map[string]any)
	if m["archived"] != true || m["linked"] != false || m["userId"] != nil || strings.Contains(raw, settled) {
		t.Fatalf("보관된 거래 조회 응답: %s", raw)
	}

	// 옮겨진 구독이 되살아났다가 다시 끝나면 보관 줄을 덮어쓴다(줄이 둘이 되지 않는다)
	sub(liveID, subEnded, "inactive", "now() - interval '5 days 1 hour'")
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_subscriptions SET user_id=NULL, plan_id='again' WHERE original_id=$1", subEnded); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.iapArchiveDetached(e.ctx); err != nil {
		t.Fatal(err)
	}
	var plan string
	if err := e.db.QueryRow(e.ctx, "SELECT plan_id FROM iap_withdrawn_subscriptions WHERE original_id=$1", subEnded).Scan(&plan); err != nil || plan != "again" || count("iap_subscriptions", "original_id", subEnded) != 0 {
		t.Fatalf("다시 끝난 구독: plan=%q err=%v", plan, err)
	}

	// 5년이 지나면 보관 테이블에서 지운다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_withdrawn_purchases SET purchased_at = now() - interval '5 years 1 day', revoked_at = now() - interval '5 years 1 day' WHERE transaction_id=$1`, settled); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.iapPurgeOldRecords(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if count("iap_withdrawn_purchases", "transaction_id", settled) != 0 || count("iap_withdrawn_purchases", "transaction_id", renewal) != 1 {
		t.Fatal("보관 테이블: 5년 지난 줄만 지워야 함")
	}
}

// 옮기는 일과 다시 내기가 겹쳐도: 주지 않고, 거래는 원장과 보관 테이블을 합쳐 늘 한 줄이다.
func TestIAPArchiveRacesSubmit(t *testing.T) {
	e := newIAPEnv(t)
	thief, thiefID := e.user()
	for i := 0; i < 25; i++ {
		gone, goneID := e.user()
		tok := iapTestID(t, "race") + "-" + string(rune('a'+i))
		e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(gone, 2026))
		if code, body := e.submit(gone, "google", e.oneTime, tok, false); code != 200 || body["status"] != "granted" {
			t.Fatalf("구매: %d %v", code, body)
		}
		if _, err := e.db.Exec(e.ctx, "UPDATE iap_purchases SET created_at = now() - interval '6 days' WHERE transaction_id=$1", tok); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(e.ctx, "DELETE FROM users WHERE id=$1", goneID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := e.srv.iapArchiveDetached(e.ctx)
			done <- err
		}()
		code, body := e.submitYear(thief, "google", e.oneTime, tok, 2027+i)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if code == 200 {
			t.Fatalf("%d번째: 탈퇴한 계정의 거래를 다른 계정에 줌: %v", i, body)
		}
		var n int
		if err := e.db.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM iap_purchases WHERE transaction_id=$1) + (SELECT count(*) FROM iap_withdrawn_purchases WHERE transaction_id=$1)`, tok).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%d번째: 거래가 %d줄(원장+보관), err=%v", i, n, err)
		}
	}
	var owned int
	if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM iap_purchases WHERE user_id=$1", thiefID).Scan(&owned); err != nil || owned != 0 {
		t.Fatalf("다시 낸 계정의 거래가 %d줄, err=%v", owned, err)
	}
}

// 환불을 아직 못 보낸 넘게 산 거래는 주인이 없어져도 보관 테이블로 옮기지 않는다. 옮기면 대조와 통계에서 사라진다.
// 환불 요청이 나간 뒤에는 옮긴다.
func TestIAPArchiveKeepsPendingRefund(t *testing.T) {
	e := newIAPEnv(t)
	_, goneID := e.user()
	pending := iapTestID(t, "pending-refund")
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases(route, transaction_id, original_id, user_id, product_id, kind, env, state, over_cap, refund_attempts, purchased_at, created_at)
		VALUES('google', $1, $1, $2, $3, 'product', 'production', 'paid', true, 20, now() - interval '9 days', now() - interval '9 days')`, pending, goneID, e.oneTime); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, "DELETE FROM users WHERE id=$1", goneID); err != nil {
		t.Fatal(err)
	}
	where := func() (main, archived int) {
		t.Helper()
		if err := e.db.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM iap_purchases WHERE transaction_id=$1),
			(SELECT count(*) FROM iap_withdrawn_purchases WHERE transaction_id=$1)`, pending).Scan(&main, &archived); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := e.srv.iapArchiveDetached(e.ctx); err != nil {
		t.Fatal(err)
	}
	if m, a := where(); m != 1 || a != 0 {
		t.Fatalf("환불 못 보낸 거래를 옮김: 원장 %d, 보관 %d", m, a)
	}
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_purchases SET refund_requested_at=now() WHERE transaction_id=$1", pending); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.iapArchiveDetached(e.ctx); err != nil {
		t.Fatal(err)
	}
	if m, a := where(); m != 0 || a != 1 {
		t.Fatalf("환불 요청이 나간 뒤: 원장 %d, 보관 %d", m, a)
	}
}
