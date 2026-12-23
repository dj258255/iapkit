package iapkit

import (
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 앱의 트랜잭션에서 읽은 수량은 지급과 환불을 따라간다
func TestLedgerUnitsFollowGrantAndRefund(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	units := func() int {
		t.Helper()
		tx, err := e.db.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(e.ctx)
		if err = e.srv.LockUser(e.ctx, tx, user); err != nil {
			t.Fatal(err)
		}
		n, err := e.srv.Units(e.ctx, tx, user, "2026")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := units(); n != 0 {
		t.Fatalf("사기 전 수량 %d", n)
	}
	p := e.oneTimePurchase(iapTestID(t, "ledger"), e.oneTimeToken(token, 2026))
	e.google.Purchases[p.TransactionID] = p
	if code, body := e.submit(token, "google", e.oneTime, p.TransactionID, false); code != 200 {
		t.Fatalf("제출 %d %v", code, body)
	}
	if n := units(); n != 2 {
		t.Fatalf("산 뒤 수량 %d, 2여야 한다", n)
	}
	// 다른 대상은 세지 않는다
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.srv.Units(e.ctx, tx, user, "2025")
	tx.Rollback(e.ctx)
	if err != nil || other != 0 {
		t.Fatalf("다른 대상 수량 %d err=%v", other, err)
	}
	if _, _, err = e.srv.iapApplyPurchaseState(e.ctx, iap.RouteGoogle, iapTransactionKey(iap.KindProduct, p), iap.StateRevoked, time.Now().UTC(), 0); err != nil {
		t.Fatal(err)
	}
	if n := units(); n != 0 {
		t.Fatalf("환불 뒤 수량 %d, 0이어야 한다", n)
	}
}

// 앱이 LockUser를 쥔 동안에는 키트의 환불이 기다린다. 앱이 읽은 수량이 트랜잭션 도중에 바뀌지 않는다
func TestLedgerLockHoldsBackRefund(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	p := e.oneTimePurchase(iapTestID(t, "ledgerlock"), e.oneTimeToken(token, 2026))
	e.google.Purchases[p.TransactionID] = p
	if code, body := e.submit(token, "google", e.oneTime, p.TransactionID, false); code != 200 {
		t.Fatalf("제출 %d %v", code, body)
	}
	app, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Rollback(e.ctx)
	if err = e.srv.LockUser(e.ctx, app, user); err != nil {
		t.Fatal(err)
	}
	before, err := e.srv.Units(e.ctx, app, user, "2026")
	if err != nil || before != 2 {
		t.Fatalf("잠근 뒤 수량 %d err=%v", before, err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := e.srv.iapApplyPurchaseState(e.ctx, iap.RouteGoogle, iapTransactionKey(iap.KindProduct, p), iap.StateRevoked, time.Now().UTC(), 0)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("앱이 사용자 줄을 쥔 동안 환불이 끝남(err=%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	// 앱의 트랜잭션에서는 여전히 2다
	if n, err := e.srv.Units(e.ctx, app, user, "2026"); err != nil || n != 2 {
		t.Fatalf("환불이 기다리는 동안 수량 %d err=%v", n, err)
	}
	if err = app.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("앱이 커밋한 뒤에도 환불이 끝나지 않음")
	}
}

// 구독 권한을 서버에서 읽는다
func TestLedgerEntitlements(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	if list, err := e.srv.Entitlements(e.ctx, user); err != nil || len(list) != 0 {
		t.Fatalf("사기 전 권한 %v err=%v", list, err)
	}
	original, txn := iapTestID(t, "ledger-sub"), iapTestID(t, "ledger-txn")
	e.apple.Purchases[txn] = e.subscription(original, txn, e.accountToken(token), time.Now().Add(24*time.Hour))
	if code, body := e.submit(token, "apple", e.plus, txn, false); code != 200 {
		t.Fatalf("제출 %d %v", code, body)
	}
	if list, err := e.srv.Entitlements(e.ctx, user); err != nil || len(list) != 1 || list[0] != "plus" {
		t.Fatalf("산 뒤 권한 %v err=%v", list, err)
	}
}
