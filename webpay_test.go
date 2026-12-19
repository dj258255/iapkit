package iapkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 스토어 밖 결제(#106) 시험. 실제 PostgreSQL과 가짜 PG(iap.FakePG)를 쓴다.
type webEnv struct {
	*iapEnv
	pg      *iap.FakePG
	product string // 웹에서 파는 한 번 사는 상품(2칸, 4900원)
}

func newWebEnv(t *testing.T) *webEnv {
	e := newIAPEnv(t)
	w := &webEnv{iapEnv: e, pg: iap.NewFakePG("toss"), product: iapTestID(t, "web.item")}
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('toss',$1,'product',NULL,2)`, w.product); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('toss',$1,'KRW',4900)`, w.product); err != nil {
		t.Fatal(err)
	}
	e.srv.Payments = map[iap.Route]iap.PaymentProvider{"toss": w.pg}
	e.h = e.srv.Handler()
	return w
}

func (w *webEnv) checkout(token string, year int) (int, map[string]any) {
	w.t.Helper()
	return w.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": w.product, "target": iapY(year)})
}

func (w *webEnv) confirm(token, order, key string, amount any) (int, map[string]any) {
	w.t.Helper()
	return w.call("POST", "/iap/web/confirm", token, map[string]any{"route": "toss", "orderId": order, "providerKey": key, "amount": amount})
}

// open은 결제창을 열고 가짜 PG에서 사용자가 결제를 마친 것까지 만든다. 주문 번호와 결제 키를 준다
func (w *webEnv) open(token string, year int) (order, key string) {
	w.t.Helper()
	code, body := w.checkout(token, year)
	if code != 200 {
		w.t.Fatalf("checkout %d %v", code, body)
	}
	order = body["orderId"].(string)
	return order, w.pg.Authorize(order, 4900, "KRW")
}

func (w *webEnv) payState(order string) (state string, purchase *int64, canceled int64) {
	w.t.Helper()
	if err := w.db.QueryRow(w.ctx, `SELECT state, purchase_id, canceled_amount FROM iap_payments WHERE order_id=$1`, order).Scan(&state, &purchase, &canceled); err != nil {
		w.t.Fatal(err)
	}
	return
}

func (w *webEnv) ledgerRows(key string) int {
	w.t.Helper()
	var n int
	if err := w.db.QueryRow(w.ctx, `SELECT count(*) FROM iap_purchases WHERE route='toss' AND transaction_id=$1`, key).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// webhook은 가짜 PG 알림을 보낸다(본문은 {"id","paymentKey"})
func (w *webEnv) webhook(id, key string) int {
	w.t.Helper()
	data, _ := json.Marshal(map[string]string{"id": id, "paymentKey": key})
	req := httptest.NewRequest("POST", "/iap/notifications/toss", bytes.NewReader(data))
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	return rec.Code
}

func (w *webEnv) sweep() {
	w.t.Helper()
	if _, err := w.srv.iapSweep(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

func TestWebPayCheckoutConfirm(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()

	// 앱은 /iap/me의 web에서 금액을 본다
	_, me := w.call("GET", "/iap/me", token, nil)
	found := false
	for _, p := range me["web"].([]any) {
		m := p.(map[string]any)
		if m["productId"] == w.product && m["amount"].(float64) == 4900 && m["currency"] == "KRW" && m["route"] == "toss" {
			found = true
		}
	}
	if !found {
		t.Fatalf("/iap/me web %v", me["web"])
	}
	// 가격은 서버가 정한다
	code, body := w.checkout(token, 2026)
	if code != 200 || body["amount"].(float64) != 4900 || body["currency"] != "KRW" || body["orderName"] != w.product {
		t.Fatalf("checkout %d %v", code, body)
	}
	// 대상 없음, 모르는 상품, 모르는 경로
	if code, _ := w.checkout(token, 0); code != 400 {
		t.Fatalf("대상 없음 %d", code)
	}
	if code, body := w.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": w.oneTime, "target": "2026"}); code != 422 {
		t.Fatalf("웹 가격 없는 상품 %d %v", code, body)
	}
	if code, _ := w.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": w.product, "target": "2026"}); code != 400 {
		t.Fatalf("모르는 경로 %d", code)
	}

	// 같은 상품·대상의 결제창을 다시 열면 앞의 것(승인 전)은 닫힌다
	first := body["orderId"].(string)
	order, key := w.open(token, 2026)
	if st, _, _ := w.payState(first); st != "expired" {
		t.Fatalf("버려진 결제창 %s", st)
	}

	// 남의 주문은 없는 주문
	other, _ := w.user()
	if code, _ := w.confirm(other, order, key, 4900); code != 404 {
		t.Fatalf("남의 주문 %d", code)
	}
	code, body = w.confirm(token, order, key, 4900)
	if code != 200 || body["status"] != "granted" || unitsIn(body, 2026) != 2 || body["target"] != "2026" {
		t.Fatalf("confirm %d %v", code, body)
	}
	st, pid, _ := w.payState(order)
	if st != "paid" || pid == nil || w.ledgerRows(key) != 1 {
		t.Fatalf("결제 줄 %s %v", st, pid)
	}
	// 원장 줄: 금액은 milli, 공급자 확인이 필요 없어 확인됨
	var milli int64
	var currency, env string
	var confirmed bool
	if err := w.db.QueryRow(w.ctx, `SELECT price_milli, currency, env, confirmed_at IS NOT NULL FROM iap_purchases WHERE id=$1`, *pid).Scan(&milli, &currency, &env, &confirmed); err != nil {
		t.Fatal(err)
	}
	if milli != 4_900_000 || currency != "KRW" || env != "production" || !confirmed {
		t.Fatalf("원장 %d %s %s %v", milli, currency, env, confirmed)
	}
	// 다시 확인해도 승인을 부르지 않고 같은 답
	calls := w.pg.Calls["Confirm"]
	code, body = w.confirm(token, order, key, 4900)
	if code != 200 || body["status"] != "already" || w.pg.Calls["Confirm"] != calls || unitsIn(body, 2026) != 2 {
		t.Fatalf("다시 confirm %d %v calls=%d", code, body, w.pg.Calls["Confirm"])
	}
	// 결제 완료 고지는 한 번
	var notices int
	if err := w.db.QueryRow(w.ctx, `SELECT count(*) FROM iap_notices n JOIN users u ON u.id=n.user_id WHERE n.user_id=(SELECT user_id FROM iap_payments WHERE order_id=$1) AND n.template='T3'`, order).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 1 {
		t.Fatalf("결제 완료 고지 %d", notices)
	}
}

// 금액이 다르면 승인을 부르지 않는다. 소수 통화 글자도 받는다
func TestWebPayAmountMismatch(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026)
	if code, body := w.confirm(token, order, key, 100); code != 409 || errCode(body) != "iap_amount_mismatch" {
		t.Fatalf("금액 다름 %d %v", code, body)
	}
	if w.pg.Calls["Confirm"] != 0 {
		t.Fatal("금액이 다른데 승인을 불렀다")
	}
	if st, _, _ := w.payState(order); st != "conflicted" {
		t.Fatalf("상태 %s", st)
	}
	// 닫힌 주문은 다시 확인해도 승인하지 않는다
	if code, _ := w.confirm(token, order, key, 4900); code != 409 || w.pg.Calls["Confirm"] != 0 {
		t.Fatalf("닫힌 주문 %d", code)
	}
	// "4900"(글자)도 같은 금액이다
	order2, key2 := w.open(token, 2026)
	if code, body := w.confirm(token, order2, key2, "4900"); code != 200 {
		t.Fatalf("글자 금액 %d %v", code, body)
	}
}

// 승인 거절은 failed, 402. 결제를 다시 열 수 있다
func TestWebPayRejected(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026)
	w.pg.FailNextConfirm(&iap.PaymentError{Status: 403, Code: "REJECT_CARD_PAYMENT", Final: true})
	if code, body := w.confirm(token, order, key, 4900); code != 402 || errCode(body) != "iap_payment_failed" {
		t.Fatalf("거절 %d %v", code, body)
	}
	if st, _, _ := w.payState(order); st != "failed" {
		t.Fatalf("상태 %s", st)
	}
	if _, key2 := w.open(token, 2026); key2 == "" {
		t.Fatal("다시 열지 못함")
	}
}

// 승인 결과를 모르면(응답을 잃음) unknown으로 두고 202. 대조가 같은 멱등 키로 다시 불러 지급한다. 지급은 한 번
func TestWebPayUnknownThenReconcile(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026)
	w.pg.ConfirmLost = true
	if code, body := w.confirm(token, order, key, 4900); code != 202 || body["status"] != "pending" {
		t.Fatalf("결과 모름 %d %v", code, body)
	}
	if st, pid, _ := w.payState(order); st != "unknown" || pid != nil || w.ledgerRows(key) != 0 {
		t.Fatalf("unknown이어야 한다: %s", st)
	}
	// 결과를 모르는 동안 같은 상품을 새로 열 수 없다(두 번 결제 막기)
	if code, body := w.checkout(token, 2026); code != 409 || errCode(body) != "iap_payment_in_progress" {
		t.Fatalf("진행 중 %d %v", code, body)
	}
	w.pg.ConfirmLost = false
	if _, err := w.db.Exec(w.ctx, `UPDATE iap_payments SET check_after=now() WHERE order_id=$1`, order); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	if st, pid, _ := w.payState(order); st != "paid" || pid == nil || w.ledgerRows(key) != 1 {
		t.Fatalf("대조 뒤 %s", st)
	}
	// 앱이 늦게 다시 확인해도 already
	if code, body := w.confirm(token, order, key, 4900); code != 200 || body["status"] != "already" || unitsIn(body, 2026) != 2 {
		t.Fatalf("늦은 확인 %d %v", code, body)
	}
}

// 웹훅을 여러 번, 순서를 바꿔, 확인과 동시에 보내도 원장 줄은 하나이고 수량은 한 번만 늘어난다
func TestWebPayWebhookIdempotent(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026)
	// 앱이 돌아오지 않았다: 승인 전 웹훅은 결제 키만 이어 둔다(아직 pending)
	if code := w.webhook("evt-0", key); code != 200 {
		t.Fatalf("웹훅 %d", code)
	}
	w.sweep()
	if st, _, _ := w.payState(order); st != "pending" {
		t.Fatalf("승인 전 웹훅 뒤 %s", st)
	}

	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range 6 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				codes[i], _ = w.confirm(token, order, key, 4900)
			} else {
				codes[i] = w.webhook(fmt.Sprintf("evt-%d", i%3), key) // 같은 알림 ID가 겹친다
			}
		}(i)
	}
	wg.Wait()
	w.sweep()
	w.sweep()
	for i, c := range codes {
		if c != 200 && c != 202 && c != 409 {
			t.Fatalf("요청 %d: %d", i, c)
		}
	}
	if st, _, _ := w.payState(order); st != "paid" || w.ledgerRows(key) != 1 {
		t.Fatalf("동시 처리 뒤 %s rows=%d", st, w.ledgerRows(key))
	}
	_, me := w.call("GET", "/iap/me", token, nil)
	if unitsIn(me, 2026) != 2 {
		t.Fatalf("수량 %v", me["unitsByTarget"])
	}
	var notices int
	if err := w.db.QueryRow(w.ctx, `SELECT count(*) FROM iap_notices WHERE user_id=(SELECT user_id FROM iap_payments WHERE order_id=$1) AND template='T3'`, order).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 1 {
		t.Fatalf("고지 %d", notices)
	}
}

// 공급자 쪽에서 취소되면(웹훅 → 조회) 부분 취소는 금액만, 전액 취소는 원장 줄을 회수한다
func TestWebPayProviderCancel(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026)
	if code, body := w.confirm(token, order, key, 4900); code != 200 {
		t.Fatalf("confirm %d %v", code, body)
	}
	if _, err := w.pg.Cancel(w.ctx, iap.CancelRequest{ProviderKey: key, Amount: 1000, Reason: "부분 환불", IdempotencyKey: "x1"}); err != nil {
		t.Fatal(err)
	}
	w.webhook("cancel-1", key)
	w.sweep()
	st, _, canceled := w.payState(order)
	if st != "partial_canceled" || canceled != 1000 {
		t.Fatalf("부분 취소 %s %d", st, canceled)
	}
	_, me := w.call("GET", "/iap/me", token, nil)
	if unitsIn(me, 2026) != 2 {
		t.Fatal("부분 취소는 수량을 그대로 둔다")
	}
	if _, err := w.pg.Cancel(w.ctx, iap.CancelRequest{ProviderKey: key, Reason: "나머지", IdempotencyKey: "x2"}); err != nil {
		t.Fatal(err)
	}
	w.webhook("cancel-2", key)
	w.sweep()
	st, _, canceled = w.payState(order)
	var ledger string
	if err := w.db.QueryRow(w.ctx, `SELECT state FROM iap_purchases WHERE route='toss' AND transaction_id=$1`, key).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if st != "canceled" || canceled != 4900 || ledger != "revoked" {
		t.Fatalf("전액 취소 %s %d %s", st, canceled, ledger)
	}
	var cancels int
	if err := w.db.QueryRow(w.ctx, `SELECT count(*) FROM iap_payment_cancels c JOIN iap_payments p ON p.id=c.payment_id WHERE p.order_id=$1`, order).Scan(&cancels); err != nil {
		t.Fatal(err)
	}
	if cancels != 2 {
		t.Fatalf("취소 기록 %d", cancels)
	}
	_, me = w.call("GET", "/iap/me", token, nil)
	if unitsIn(me, 2026) != 0 {
		t.Fatal("전액 취소는 수량을 회수한다")
	}
	// 끝난 결제는 같은 알림을 다시 받아도 그대로
	w.webhook("cancel-3", key)
	w.sweep()
	if st, _, _ := w.payState(order); st != "canceled" {
		t.Fatal(st)
	}
}

// 상한을 넘게 산 결제는 주지 않고 공급자에 자동 취소한다
func TestWebPayOverCapAutoCancel(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026) // 2칸
	if code, _ := w.confirm(token, order, key, 4900); code != 200 {
		t.Fatal(code)
	}
	// 상한 3칸: 2칸을 더 사려면 결제창부터 막힌다
	if code, body := w.checkout(token, 2026); code != 409 || errCode(body) != "iap_cap_full" {
		t.Fatalf("상한 %d %v", code, body)
	}
	// 그래도 넘게 결제된 경우(다른 경로로 1칸이 먼저 들어감): 결제창은 열려 있었다
	order2, key2 := w.open(token, 2027)
	if _, err := w.db.Exec(w.ctx, `UPDATE iap_payments SET target='2026' WHERE order_id=$1`, order2); err != nil {
		t.Fatal(err)
	}
	code, body := w.confirm(token, order2, key2, 4900)
	if code != 200 || body["overCap"] != true || body["autoRefund"] != true {
		t.Fatalf("넘김 %d %v", code, body)
	}
	if st, _, _ := w.payState(order2); st != "canceled" {
		t.Fatalf("자동 취소 뒤 %s", st)
	}
	if unitsIn(body, 2026) != 2 {
		t.Fatalf("수량 %v", body["unitsByTarget"])
	}
}

// 결제창을 열고 승인을 부르지 않은 결제는 기한이 지나면 대조가 expired로 닫는다(공급자를 부르지 않는다)
func TestWebPayAbandonedExpires(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	code, body := w.checkout(token, 2026)
	if code != 200 {
		t.Fatal(code)
	}
	order := body["orderId"].(string)
	if _, err := w.db.Exec(w.ctx, `UPDATE iap_payments SET expires_at=now()-interval '1 second', check_after=now()-interval '1 second' WHERE order_id=$1`, order); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	if st, _, _ := w.payState(order); st != "expired" || w.pg.Calls["Get"] != 0 {
		t.Fatalf("%s get=%d", st, w.pg.Calls["Get"])
	}
}

// 가상 계좌: 승인하면 입금 대기(202), 입금되면 웹훅·대조가 지급한다. 입금 알림의 secret이 틀리면 받지 않는다
func TestWebPayVirtualAccount(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026)
	w.pg.AsVirtualAccount(key, "sec-1", time.Now().Add(48*time.Hour))
	code, body := w.confirm(token, order, key, 4900)
	if code != 202 || body["status"] != "waiting_deposit" || body["depositDue"] == nil {
		t.Fatalf("입금 대기 %d %v", code, body)
	}
	post := func(secret string) int {
		data, _ := json.Marshal(map[string]string{"orderId": order, "secret": secret})
		rec := httptest.NewRecorder()
		w.h.ServeHTTP(rec, httptest.NewRequest("POST", "/iap/notifications/toss", bytes.NewReader(data)))
		return rec.Code
	}
	w.pg.SetState(key, iap.PayPaid)
	if c := post("wrong"); c != http.StatusUnauthorized {
		t.Fatalf("틀린 secret %d", c)
	}
	if c := post("sec-1"); c != 200 {
		t.Fatalf("입금 알림 %d", c)
	}
	w.sweep()
	if st, _, _ := w.payState(order); st != "paid" || w.ledgerRows(key) != 1 {
		t.Fatalf("입금 뒤 %s", st)
	}
}

// 결제 중 계정을 지우면 주인 없는 원장 줄로 남기고 자동 취소한다(다른 계정에 주지 않는다)
func TestWebPayOwnerGone(t *testing.T) {
	w := newWebEnv(t)
	token, id := w.user()
	order, key := w.open(token, 2026)
	w.pg.ConfirmLost = true
	if code, _ := w.confirm(token, order, key, 4900); code != 202 {
		t.Fatal(code)
	}
	w.pg.ConfirmLost = false
	if _, err := w.db.Exec(w.ctx, `DELETE FROM users WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.Exec(w.ctx, `UPDATE iap_payments SET check_after=now() WHERE order_id=$1`, order); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	var owner *int64
	var ledger string
	if err := w.db.QueryRow(w.ctx, `SELECT user_id, state FROM iap_purchases WHERE route='toss' AND transaction_id=$1`, key).Scan(&owner, &ledger); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := w.payState(order); owner != nil || st != "canceled" || ledger != "revoked" {
		t.Fatalf("주인 없음 %v %s %s", owner, st, ledger)
	}
}

// 공급자가 돌려준 금액·통화·주문 번호가 주문과 다르면 주지 않고 conflicted로 둔다(본문·응답을 믿지 않는다)
func TestWebPayProviderMismatch(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	for i, bad := range []iap.Payment{
		{State: iap.PayPaid, Amount: 100, Currency: "KRW"},
		{State: iap.PayPaid, Amount: 4900, Currency: "USD"},
		{State: iap.PayPaid, Amount: 4900, Currency: "KRW", OrderID: "o_someone_else"},
	} {
		order, key := w.open(token, 2026)
		var id int64
		if err := w.db.QueryRow(w.ctx, `UPDATE iap_payments SET provider_key=$2 WHERE order_id=$1 RETURNING id`, order, key).Scan(&id); err != nil {
			t.Fatal(err)
		}
		bad.ProviderKey = key
		if bad.OrderID == "" {
			bad.OrderID = order
		}
		out, err := w.srv.iapPayApply(w.ctx, id, bad)
		if err != nil {
			t.Fatal(err)
		}
		if st, pid, _ := w.payState(order); out.State != "conflicted" || st != "conflicted" || pid != nil || w.ledgerRows(key) != 0 {
			t.Fatalf("%d: %s %s %v", i, out.State, st, pid)
		}
	}
}

// 순서가 바뀌어 늦게 온 옛 답은 끝난 결제를 되돌리지 않는다(paid → pending, canceled → paid)
func TestWebPayOutOfOrder(t *testing.T) {
	w := newWebEnv(t)
	token, _ := w.user()
	order, key := w.open(token, 2026)
	if code, _ := w.confirm(token, order, key, 4900); code != 200 {
		t.Fatal(code)
	}
	var id int64
	if err := w.db.QueryRow(w.ctx, `SELECT id FROM iap_payments WHERE order_id=$1`, order).Scan(&id); err != nil {
		t.Fatal(err)
	}
	stale := iap.Payment{ProviderKey: key, OrderID: order, Amount: 4900, Currency: "KRW"}
	stale.State = iap.PayPending
	if _, err := w.srv.iapPayApply(w.ctx, id, stale); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := w.payState(order); st != "paid" {
		t.Fatalf("paid가 옛 답으로 %s", st)
	}
	if _, err := w.pg.Cancel(w.ctx, iap.CancelRequest{ProviderKey: key, Reason: "환불", IdempotencyKey: "c"}); err != nil {
		t.Fatal(err)
	}
	w.webhook("c1", key)
	w.sweep()
	stale.State = iap.PayPaid
	if _, err := w.srv.iapPayApply(w.ctx, id, stale); err != nil {
		t.Fatal(err)
	}
	var ledger string
	if err := w.db.QueryRow(w.ctx, `SELECT state FROM iap_purchases WHERE route='toss' AND transaction_id=$1`, key).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := w.payState(order); st != "canceled" || ledger != "revoked" {
		t.Fatalf("canceled가 옛 답으로 %s, 원장 %s", st, ledger)
	}
}

// 모듈을 켜지 않은 DB에서는 웹 결제 경로가 없는 경로처럼 404다
func TestWebPayModuleOff(t *testing.T) {
	ctx, db := coreDB(t)
	k := iapTestKit(db)
	k.IAP = map[iap.Route]iap.Store{}
	k.Payments = map[iap.Route]iap.PaymentProvider{"toss": iap.NewFakePG("toss")}
	h := k.Handler()
	req := httptest.NewRequest("POST", "/iap/web/checkout", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Authorization", "Bearer u1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("모듈 없음 %d", rec.Code)
	}
	if n, err := k.iapWebReconcile(ctx, func(context.Context) bool { return false }); err != nil || n != 0 {
		t.Fatalf("대조 %d %v", n, err)
	}
}

var _ = errors.New
