package iapkit

import (
	"fmt"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// PG 정산 대사: 맞음 · 부분 취소 · 금액 다름 · 원장에만(최근이라 보류) · 보고서에만, 그리고 맞은 결제에 수수료 · 정산액이 적힌다
func TestReconPG(t *testing.T) {
	w := newWebEnv(t)
	t.Setenv("ADMIN_TOKEN", "recon-admin")
	token, _ := w.user()
	paid := func(year int) (order, key string) {
		order, key = w.open(token, year)
		if code, body := w.confirm(token, order, key, 4900); code != 200 {
			t.Fatalf("confirm %d %v", code, body)
		}
		return
	}
	okOrder, okKey := paid(2031)
	cutOrder, cutKey := paid(2032)
	badOrder, badKey := paid(2033)
	newOrder, _ := paid(2034)
	var cutID int64
	if err := w.db.QueryRow(w.ctx, `SELECT id FROM iap_payments WHERE order_id=$1`, cutOrder).Scan(&cutID); err != nil {
		t.Fatal(err)
	}
	if code, body := w.grantCall("POST", fmt.Sprintf("/admin/iap/web/payments/%d/cancel", cutID), "recon-admin",
		map[string]any{"amount": 1000, "reason": "부분 환불"}); code != 200 {
		t.Fatalf("부분 취소 %d %v", code, body)
	}
	now := time.Now()
	w.pg.Settled = []iap.SettlementLine{
		{Kind: iap.SettlePayment, ProviderKey: okKey, Amount: 4900, Fee: 160, Net: 4740, Currency: "KRW", At: now, PayoutOn: now.AddDate(0, 0, 3)},
		{Kind: iap.SettlePayment, OrderID: cutOrder, Ref: cutKey, Amount: 4900, Fee: 160, Net: 4740, Currency: "KRW", At: now},
		{Kind: iap.SettleCancel, OrderID: cutOrder, Ref: cutKey, Amount: 1000, Fee: -30, Net: -970, Currency: "KRW", At: now},
		{Kind: iap.SettlePayment, OrderID: badOrder, Ref: badKey, Amount: 4000, Fee: 130, Net: 3870, Currency: "KRW", At: now},
		{Kind: iap.SettlePayment, Ref: "tx_stranger", Amount: 700, Fee: 20, Net: 680, Currency: "KRW", At: now},
	}
	period := now.In(time.FixedZone("KST", 9*3600)).Format("2006-01")
	if code, _ := w.grantCall("POST", "/admin/iap/recon/pg/toss/sync", "", map[string]any{"period": period}); code != 404 {
		t.Fatalf("운영자 아님 %d", code)
	}
	if code, _ := w.grantCall("POST", "/admin/iap/recon/pg/nope/sync", "recon-admin", map[string]any{"period": period}); code != 422 {
		t.Fatalf("정산 API 없는 경로 %d", code)
	}
	if code, _ := w.grantCall("POST", "/admin/iap/recon/pg/toss/sync", "recon-admin", map[string]any{"period": "2999-01"}); code != 400 {
		t.Fatalf("앞으로의 달 %d", code)
	}
	code, body := w.grantCall("POST", "/admin/iap/recon/pg/toss/sync", "recon-admin", map[string]any{"period": period})
	if code != 200 {
		t.Fatalf("sync %d %v", code, body)
	}
	code, list := w.grantCall("GET", "/admin/iap/recon/pg/toss?limit=500&period="+period, "recon-admin", nil)
	if code != 200 {
		t.Fatalf("목록 %d %v", code, list)
	}
	byKey := map[string]map[string]any{}
	for _, v := range list["items"].([]any) {
		it := v.(map[string]any)
		byKey[it["key"].(string)] = it
	}
	want := map[string]string{okOrder: "matched", cutOrder: "matched", badOrder: "mismatch", newOrder: "pending", "?tx_stranger": "only_store"}
	for k, st := range want {
		if byKey[k] == nil || byKey[k]["status"] != st {
			t.Fatalf("%s: 기대 %s, 결과 %v", k, st, byKey[k])
		}
	}
	if r := byKey[badOrder]["reasons"].([]any); len(r) != 1 || r[0] != "amount" {
		t.Fatalf("금액 다름 사유 %v", r)
	}
	if v := byKey[cutOrder]["storeAmountMilli"]; v != float64(3900*1000) {
		t.Fatalf("부분 취소 보고서 금액 %v", v)
	}
	var fee, net int64
	var settledAt *time.Time
	if err := w.db.QueryRow(w.ctx, `SELECT fee_amount, settled_amount, settled_at FROM iap_payments WHERE order_id=$1`, okOrder).Scan(&fee, &net, &settledAt); err != nil {
		t.Fatal(err)
	}
	if fee != 160 || net != 4740 || settledAt == nil {
		t.Fatalf("수수료 · 정산액 %d %d %v", fee, net, settledAt)
	}
	// 처리 표시는 스토어 대사와 같은 경로. 다시 받아도 결과가 같으면 남는다
	id := int64(byKey[badOrder]["id"].(float64))
	if code, body := w.grantCall("POST", fmt.Sprintf("/admin/iap/recon/items/%d/resolve", id), "recon-admin", map[string]any{"reason": "결제사 문의함"}); code != 200 {
		t.Fatalf("처리 %d %v", code, body)
	}
	if code, body := w.grantCall("POST", "/admin/iap/recon/pg/toss/sync", "recon-admin", map[string]any{"period": period}); code != 200 {
		t.Fatalf("다시 받기 %d %v", code, body)
	}
	var resolved *time.Time
	if err := w.db.QueryRow(w.ctx, `SELECT resolved_at FROM iap_recon_items WHERE id=$1`, id).Scan(&resolved); err != nil || resolved == nil {
		t.Fatalf("다시 받은 뒤 처리 표시 %v %v", resolved, err)
	}
}
