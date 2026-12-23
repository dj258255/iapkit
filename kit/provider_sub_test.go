package iapkit

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 공급자가 갱신하는 구독(Stripe Billing 흉내, iap.FakeSubPG) 시험
type provSubEnv struct {
	*iapEnv
	pg      *iap.FakeSubPG
	product string
}

func newProvSubEnv(t *testing.T) *provSubEnv {
	e := newIAPEnv(t)
	p := &provSubEnv{iapEnv: e, pg: iap.NewFakeSubPG("stripe"), product: iapTestID(t, "web.plus")}
	for _, q := range []string{
		`INSERT INTO iap_products(route,product_id,kind,entitlement,units) VALUES('stripe',$1,'subscription','plus',NULL)`,
		`INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('stripe',$1,'','month')`,
		`INSERT INTO iap_web_prices(route,product_id,currency,amount) VALUES('stripe',$1,'USD',999)`,
	} {
		if _, err := e.db.Exec(e.ctx, q, p.product); err != nil {
			t.Fatal(err)
		}
	}
	e.srv.Payments = map[iap.Route]iap.PaymentProvider{"stripe": p.pg}
	e.h = e.srv.Handler()
	return p
}

// start는 구독 결제창을 열고 결제를 마친 뒤 확인까지 낸다. 확인 응답과 구독 ID를 준다
func (p *provSubEnv) start(token string) (int, map[string]any, string) {
	p.t.Helper()
	code, body := p.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": p.product})
	if code != 200 {
		return code, body, ""
	}
	order := body["orderId"].(string)
	key, subID := p.pg.PaySubscription(order)
	code, body = p.call("POST", "/iap/web/confirm", token, map[string]any{"route": "stripe", "orderId": order, "providerKey": key})
	return code, body, subID
}

type provSub struct {
	state     string
	expires   time.Time
	grace     *time.Time
	autoRenew bool
	ledger    int
}

func (p *provSubEnv) sub(id string) provSub {
	p.t.Helper()
	var s provSub
	if err := p.db.QueryRow(p.ctx, `SELECT state, expires_at, grace_until, auto_renew,
			(SELECT count(*) FROM iap_purchases x WHERE x.route='stripe' AND x.original_id=$1)
		FROM iap_subscriptions WHERE route='stripe' AND original_id=$1`, id).Scan(&s.state, &s.expires, &s.grace, &s.autoRenew, &s.ledger); err != nil {
		p.t.Fatal(err)
	}
	return s
}

func (p *provSubEnv) sync(id string) {
	p.t.Helper()
	if err := p.srv.iapProviderSubSync(p.ctx, "stripe", id); err != nil {
		p.t.Fatal(err)
	}
}

func TestProviderSubLifecycle(t *testing.T) {
	p := newProvSubEnv(t)
	token, user := p.user()
	code, body, subID := p.start(token)
	if code != 200 || body["status"] != "granted" || !plusIn(body) {
		t.Fatalf("구독 시작 %d %v", code, body)
	}
	if p.pg.Prepared[0].Period != "month" || p.pg.Prepared[0].Amount != 999 {
		t.Fatalf("결제창 요청 %+v", p.pg.Prepared[0])
	}
	s := p.sub(subID)
	if s.state != "paid" || !s.autoRenew || s.ledger != 1 {
		t.Fatalf("시작 뒤 %+v", s)
	}
	var noticed bool
	if err := p.db.QueryRow(p.ctx, `SELECT (n.params->>'expiresAt')::timestamptz = date_trunc('second', s.expires_at) FROM iap_notices n
		JOIN iap_subscriptions s ON s.user_id=n.user_id AND s.original_id=$2 WHERE n.user_id=$1 AND n.kind='purchase_done'`, user, subID).Scan(&noticed); err != nil || !noticed {
		t.Fatalf("결제 완료 고지의 만료 시각 %v %v", noticed, err)
	}
	var linked string
	if err := p.db.QueryRow(p.ctx, `SELECT coalesce(subscription_id,'') FROM iap_payments WHERE route='stripe' AND user_id=$1`, user).Scan(&linked); err != nil || linked != subID {
		t.Fatalf("결제 줄의 구독 %q %v", linked, err)
	}
	// 같은 권한을 또 열지 않는다
	if code, body := p.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": p.product}); code != 409 || errCode(body) != "iap_already_entitled" {
		t.Fatalf("중복 %d %v", code, body)
	}

	// 갱신: 공급자가 청구했고 알림이 왔다
	p.pg.Renew(subID, true)
	p.sync(subID)
	s2 := p.sub(subID)
	if s2.ledger != 2 || !s2.expires.After(s.expires) || s2.grace != nil {
		t.Fatalf("갱신 뒤 %+v", s2)
	}
	p.sync(subID) // 같은 인보이스는 한 번만
	if p.sub(subID).ledger != 2 {
		t.Fatal("같은 인보이스를 두 번 넣었다")
	}

	// 갱신 실패: 공급자가 다시 시도하는 동안 유예
	p.pg.Renew(subID, false)
	p.sync(subID)
	s3 := p.sub(subID)
	if s3.state != "paid" || s3.grace == nil || s3.ledger != 2 || !s3.expires.Equal(s2.expires) {
		t.Fatalf("실패 뒤 %+v", s3)
	}
	if n := iapCount(t, p.iapEnv, `SELECT count(*) FROM iap_notices WHERE user_id=$1 AND kind='payment_failed'`, user); n != 1 {
		t.Fatalf("결제 실패 고지 %d", n)
	}
	// 다시 시도해 결제됨
	p.pg.Renew(subID, true)
	p.sync(subID)
	if s4 := p.sub(subID); s4.grace != nil || s4.ledger != 3 {
		t.Fatalf("되살아난 뒤 %+v", s4)
	}

	// 해지 · 해지 취소는 공급자에 건다
	if code, body := p.call("POST", "/iap/web/billing/cancel", token, map[string]any{"originalId": subID}); code != 200 || body["autoRenew"] != false {
		t.Fatalf("해지 %d %v", code, body)
	}
	if p.pg.Subs[subID].AutoRenew || p.sub(subID).autoRenew {
		t.Fatal("해지가 공급자 · 줄에 반영되지 않았다")
	}
	if n := iapCount(t, p.iapEnv, `SELECT count(*) FROM iap_notices WHERE user_id=$1 AND kind='cancel_scheduled'`, user); n != 1 {
		t.Fatalf("해지 접수 고지 %d", n)
	}
	if code, body := p.call("POST", "/iap/web/billing/resume", token, map[string]any{"originalId": subID}); code != 200 || body["autoRenew"] != true {
		t.Fatalf("해지 취소 %d %v", code, body)
	}

	// 목록에 공급자 구독이 보인다
	_, list := p.call("GET", "/iap/web/billing", token, nil)
	subs, _ := list["subscriptions"].([]any)
	if len(subs) != 1 || subs[0].(map[string]any)["renewedBy"] != "provider" {
		t.Fatalf("목록 %v", list)
	}

	// 끝: 권한이 바로 사라진다
	p.pg.End(subID)
	p.sync(subID)
	if s5 := p.sub(subID); s5.state != "inactive" || s5.autoRenew || s5.expires.After(time.Now()) {
		t.Fatalf("끝난 뒤 %+v", s5)
	}
	if _, me := p.call("GET", "/iap/me", token, nil); plusIn(me) {
		t.Fatal("끝난 구독의 권한이 남았다")
	}
}

// 알림으로 갱신을 받고, 알림을 놓쳐도 정기 처리가 기간 끝에 다시 읽는다
func TestProviderSubWebhookAndSweep(t *testing.T) {
	p := newProvSubEnv(t)
	token, _ := p.user()
	_, _, subID := p.start(token)

	p.pg.Renew(subID, true)
	data, _ := json.Marshal(map[string]string{"id": "evt_" + subID, "subscription": subID})
	rec := httptest.NewRecorder()
	p.h.ServeHTTP(rec, httptest.NewRequest("POST", "/iap/notifications/stripe", bytes.NewReader(data)))
	if rec.Code != 200 {
		t.Fatalf("알림 %d", rec.Code)
	}
	if _, err := p.srv.iapSweep(p.ctx); err != nil {
		t.Fatal(err)
	}
	if s := p.sub(subID); s.ledger != 2 {
		t.Fatalf("알림 뒤 %+v", s)
	}

	// 알림 없이 갱신됐다: 기간 끝이 지나면 정기 처리가 읽는다
	p.pg.Renew(subID, true)
	if _, err := p.db.Exec(p.ctx, `UPDATE iap_subscriptions SET expires_at=now()-interval '1 minute', updated_at=now()-interval '1 hour' WHERE route='stripe' AND original_id=$1`, subID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.srv.iapSweep(p.ctx); err != nil {
		t.Fatal(err)
	}
	if s := p.sub(subID); s.ledger != 3 || !s.expires.After(time.Now()) {
		t.Fatalf("정기 처리 뒤 %+v", s)
	}
	// 스토어 구독은 이 경로로 해지하지 않는다
	if code, _ := p.call("POST", "/iap/web/billing/cancel", token, map[string]any{"originalId": "nope"}); code != 404 {
		t.Fatalf("없는 구독 해지 %d", code)
	}
}

// 계정을 지우면 정기 처리가 공급자 구독의 자동 갱신을 끈다(두면 공급자가 계속 청구한다). 삭제 뒤 갱신 알림도 주인 없이 처리한다
func TestProviderSubAccountDeleted(t *testing.T) {
	p := newProvSubEnv(t)
	token, user := p.user()
	_, _, subID := p.start(token)
	if _, err := p.db.Exec(p.ctx, "DELETE FROM users WHERE id=$1", user); err != nil {
		t.Fatal(err)
	}
	if _, err := p.srv.iapSweep(p.ctx); err != nil {
		t.Fatal(err)
	}
	if p.pg.Subs[subID].AutoRenew || p.sub(subID).autoRenew {
		t.Fatal("지운 계정의 구독이 계속 갱신된다")
	}
	p.pg.Renew(subID, true) // 해지 전에 이미 청구된 회차
	p.sync(subID)
	var owner *int64
	if err := p.db.QueryRow(p.ctx, `SELECT user_id FROM iap_subscriptions WHERE route='stripe' AND original_id=$1`, subID).Scan(&owner); err != nil || owner != nil {
		t.Fatalf("주인 %v %v", owner, err)
	}
	if s := p.sub(subID); s.ledger != 2 {
		t.Fatalf("삭제 뒤 원장 %+v", s)
	}
}

// 결제창을 연 뒤 계정을 지우고 결제가 끝나도 구독 줄(주인 없음)을 만들어, 정기 처리가 공급자 구독을 해지한다
func TestProviderSubDeletedWhilePaying(t *testing.T) {
	p := newProvSubEnv(t)
	token, user := p.user()
	_, body := p.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": p.product})
	order := body["orderId"].(string)
	if _, err := p.db.Exec(p.ctx, "DELETE FROM users WHERE id=$1", user); err != nil {
		t.Fatal(err)
	}
	key, subID := p.pg.PaySubscription(order)
	// 결제 완료 웹훅(checkout.session.completed)이 지급을 부른다
	data, _ := json.Marshal(map[string]string{"id": "evt_" + key, "paymentKey": key})
	rec := httptest.NewRecorder()
	p.h.ServeHTTP(rec, httptest.NewRequest("POST", "/iap/notifications/stripe", bytes.NewReader(data)))
	if rec.Code != 200 {
		t.Fatalf("알림 %d", rec.Code)
	}
	if _, err := p.srv.iapSweep(p.ctx); err != nil { // 알림을 처리해 주인 없는 구독 줄을 만들고
		t.Fatal(err)
	}
	if _, err := p.srv.iapSweep(p.ctx); err != nil {
		t.Fatal(err)
	}
	if s, ok := p.pg.Subs[subID]; !ok || s.AutoRenew {
		t.Fatalf("지운 계정의 구독이 계속 갱신된다 %+v", s)
	}
	if s := p.sub(subID); s.autoRenew || s.ledger != 1 {
		t.Fatalf("줄 %+v", s)
	}
}

// 요금제가 둘(월 · 연)이면 결제창에서 고른 요금제로 구독 줄과 만료를 정한다
func TestProviderSubPlanChoice(t *testing.T) {
	p := newProvSubEnv(t)
	if _, err := p.db.Exec(p.ctx, `INSERT INTO iap_plans(route,product_id,plan_id,period) VALUES('stripe',$1,'year','year')`, p.product); err != nil {
		t.Fatal(err)
	}
	token, _ := p.user()
	if code, _ := p.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": p.product}); code != 422 {
		t.Fatalf("요금제를 고르지 않음 %d", code)
	}
	code, body := p.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": p.product, "planId": "year"})
	if code != 200 {
		t.Fatalf("연 요금제 %d %v", code, body)
	}
	order := body["orderId"].(string)
	key, subID := p.pg.PaySubscription(order)
	if code, body = p.call("POST", "/iap/web/confirm", token, map[string]any{"route": "stripe", "orderId": order, "providerKey": key}); code != 200 {
		t.Fatalf("확인 %d %v", code, body)
	}
	var plan string
	var expires time.Time
	if err := p.db.QueryRow(p.ctx, `SELECT plan_id, expires_at FROM iap_subscriptions WHERE route='stripe' AND original_id=$1`, subID).Scan(&plan, &expires); err != nil {
		t.Fatal(err)
	}
	if plan != "year" || expires.Before(time.Now().AddDate(0, 11, 0)) {
		t.Fatalf("요금제 %q 만료 %v", plan, expires)
	}
}

// 끝난 구독의 해지 · 해지 취소는 409다(공급자를 부르지 않는다)
func TestProviderSubEndedResume(t *testing.T) {
	p := newProvSubEnv(t)
	token, _ := p.user()
	_, _, subID := p.start(token)
	p.pg.End(subID)
	// 키트는 아직 모른다: 공급자가 확정 거절하면 다시 읽고 409
	if code, body := p.call("POST", "/iap/web/billing/resume", token, map[string]any{"originalId": subID}); code != 409 || errCode(body) != "iap_subscription_ended" {
		t.Fatalf("끝난 구독 해지 취소 %d %v", code, body)
	}
	if s := p.sub(subID); s.state != "inactive" {
		t.Fatalf("거절 뒤 다시 읽지 않음 %+v", s)
	}
	calls := p.pg.Calls["SetAutoRenew"]
	if code, _ := p.call("POST", "/iap/web/billing/cancel", token, map[string]any{"originalId": subID}); code != 409 {
		t.Fatalf("끝난 구독 해지 %d", code)
	}
	if p.pg.Calls["SetAutoRenew"] != calls {
		t.Fatal("끝난 구독에 공급자를 불렀다")
	}
}

func iapCount(t *testing.T, e *iapEnv, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.db.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
