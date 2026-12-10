package iapkit

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 구독 예외 상황(이슈 #12 무료 체험·할인, #13 가격 인상 동의, #14 결제 재시도)을 가짜 스토어로 지킨다.
// 가짜 스토어는 우리가 정한 값을 돌려줄 뿐이라, 실제 스토어가 이 값을 이렇게 주는지는 이 시험이 보장하지 않는다

// edgeSub는 구독 줄의 예외 상황 칸을 읽는다.
type edgeSub struct {
	state         string
	billingRetry  *bool
	offerKind     *string
	priceChange   *string
	priceDeadline *time.Time
}

func (e *iapEnv) edgeSub(route, orig string) edgeSub {
	e.t.Helper()
	var s edgeSub
	if err := e.db.QueryRow(e.ctx, `SELECT state, billing_retry, offer_kind, price_change, price_change_deadline FROM iap_subscriptions WHERE route=$1 AND original_id=$2`,
		route, orig).Scan(&s.state, &s.billingRetry, &s.offerKind, &s.priceChange, &s.priceDeadline); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func str(p *string) string {
	if p == nil {
		return "<NULL>"
	}
	return *p
}

// 결제 재시도: 만료와 구분해 남기고, 권한은 없고, 결제 수단 확인 고지는 재시도 기간마다 한 번이다. 되살아나면 정상으로 돌아온다.
func TestIAPBillingRetry(t *testing.T) {
	e := newIAPEnv(t)
	token, _ := e.user()
	account := e.accountToken(token)
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	set := func(id string, expires time.Time, change func(p *iap.Purchase)) {
		p := e.subscription(orig, id, account, expires)
		change(&p)
		e.apple.Purchases[id] = p
	}
	twice := func(name, id string) {
		for _, suffix := range []string{"a", "b"} {
			if code := e.notify("apple", subNotice(iapTestID(t, name+suffix), id, orig), ""); code != 200 {
				t.Fatal(code)
			}
			e.sweep()
		}
	}

	set(txn, expires, func(*iap.Purchase) {})
	if code, body := e.submit(token, "apple", e.plus, txn, false); code != 200 || !plusIn(body) {
		t.Fatalf("구독 제출: %d %v", code, body)
	}
	if s := e.edgeSub("apple", orig); s.billingRetry == nil || *s.billingRetry {
		t.Fatalf("처음엔 재시도가 아니다: %+v", s)
	}

	// 갱신 결제가 실패해 재시도가 시작됐다: 권한은 없고, 줄에는 재시도로 남고, 만료가 아니라 결제 수단 확인을 알린다
	set(txn, expires, func(p *iap.Purchase) { p.State, p.BillingRetry = iap.StateInactive, true })
	twice("retry", txn)
	if s := e.edgeSub("apple", orig); s.state != "inactive" || s.billingRetry == nil || !*s.billingRetry {
		t.Fatalf("재시도 중인 줄: %+v", s)
	}
	if plusIn(e.me(token)) {
		t.Fatalf("재시도 중인데 권한이 있다: %v", e.me(token))
	}
	e.wantKinds(token, "재시도 시작", noticePurchaseDone, noticeBillingRetry)
	n := e.notices(token)[0]
	params := n["params"].(map[string]any)
	if n["kind"] != noticeBillingRetry || n["template"] != "T16" || params["expiresAt"] != expires.Format(time.RFC3339) || params["productId"] != e.plus {
		t.Fatalf("결제 수단 확인 고지: %v", n)
	}
	for k := range params { // 금액을 넣지 않는다
		if k == "price" || k == "priceMilli" || k == "currency" {
			t.Fatalf("고지에 금액이 들어감: %v", params)
		}
	}

	// 재시도가 이어지는 동안 다시 확인해도(알림, 대조) 같은 기간에는 더 알리지 않는다
	twice("retry-more", txn)
	e.wantKinds(token, "재시도 계속", noticePurchaseDone, noticeBillingRetry)

	// 사용자가 결제 수단을 고쳐 되살아났다: 새 갱신 결제가 들어오고 정상(paid, 재시도 아님)으로 돌아온다. 갱신 결제 완료만 알린다
	renewed := expires.Add(30 * 24 * time.Hour)
	txn2 := iapTestID(t, "txn2")
	set(txn2, renewed, func(*iap.Purchase) {})
	twice("recovered", txn2)
	s := e.edgeSub("apple", orig)
	if s.state != "paid" || s.billingRetry == nil || *s.billingRetry {
		t.Fatalf("되살아난 줄: %+v", s)
	}
	if !plusIn(e.me(token)) {
		t.Fatalf("되살아났는데 권한이 없다: %v", e.me(token))
	}
	e.wantKinds(token, "되살아남", noticePurchaseDone, noticePurchaseDone, noticeBillingRetry)

	// 다음 갱신이 또 실패하면 새 재시도 기간이라 한 번 더 알린다. 그 재시도가 끝나 구독이 끝나면 그때 만료를 알린다
	set(txn2, renewed, func(p *iap.Purchase) { p.State, p.BillingRetry = iap.StateInactive, true })
	twice("retry2", txn2)
	e.wantKinds(token, "두 번째 재시도", noticePurchaseDone, noticePurchaseDone, noticeBillingRetry, noticeBillingRetry)
	set(txn2, renewed, func(p *iap.Purchase) { p.State, p.BillingRetry, p.AutoRenew = iap.StateInactive, false, false })
	twice("gone", txn2)
	e.wantKinds(token, "재시도 끝", noticePurchaseDone, noticePurchaseDone, noticeBillingRetry, noticeBillingRetry, noticeExpired)
	if s = e.edgeSub("apple", orig); s.state != "inactive" || *s.billingRetry {
		t.Fatalf("끝난 줄: %+v", s)
	}
}

// 이 칸이 생기기 전에 만든 줄(새 칸이 NULL)도 정상으로 읽고, 그 줄이 재시도로 바뀌면 고지를 한 번 쓴다.
func TestIAPBillingRetryOldRowNull(t *testing.T) {
	e := newIAPEnv(t)
	token, id := e.user()
	account := e.accountToken(token)
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	// 006 전의 줄처럼 새 칸을 채우지 않고 넣는다
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_subscriptions (route,original_id,user_id,product_id,plan_id,env,state,expires_at,auto_renew)
		VALUES ('apple',$1,$2,$3,'','production','paid',$4,true)`, orig, id, e.plus, expires); err != nil {
		t.Fatal(err)
	}
	if s := e.edgeSub("apple", orig); s.billingRetry != nil || s.offerKind != nil || s.priceChange != nil || s.priceDeadline != nil {
		t.Fatalf("예전 줄은 NULL이다: %+v", s)
	}
	p := e.subscription(orig, txn, account, expires)
	p.State, p.BillingRetry = iap.StateInactive, true
	e.apple.Purchases[txn] = p
	for _, name := range []string{"a", "b"} {
		e.notify("apple", subNotice(iapTestID(t, name), txn, orig), "")
		e.sweep()
	}
	e.wantKinds(token, "예전 줄이 재시도로", noticeBillingRetry)
	if s := e.edgeSub("apple", orig); s.billingRetry == nil || !*s.billingRetry {
		t.Fatalf("재시도로 고쳐졌다: %+v", s)
	}
}

// 무료 체험·할인: 권한은 그대로 주고, 구독 줄과 거래 줄에 혜택을 남긴다. 체험 회차와 그 뒤 첫 유료 회차가 원장에서 갈린다.
func TestIAPFreeTrialToPaid(t *testing.T) {
	e := newIAPEnv(t)
	token, _ := e.user()
	account := e.accountToken(token)
	orig, trial, paid := iapTestID(t, "orig"), iapTestID(t, "trial"), iapTestID(t, "paid")
	trialEnds := time.Now().Add(7 * 24 * time.Hour).UTC().Truncate(time.Second)

	p := e.subscription(orig, trial, account, trialEnds)
	p.OfferKind = iap.OfferFreeTrial
	e.apple.Purchases[trial] = p
	if code, body := e.submit(token, "apple", e.plus, trial, false); code != 200 || !plusIn(body) {
		t.Fatalf("체험 구독 제출: %d %v", code, body)
	}
	if s := e.edgeSub("apple", orig); str(s.offerKind) != iap.OfferFreeTrial || s.state != "paid" {
		t.Fatalf("체험 중인 줄: %+v", s)
	}
	if !plusIn(e.me(token)) {
		t.Fatalf("체험 중에도 권한이 있다: %v", e.me(token))
	}

	// 체험이 끝나고 첫 유료 갱신이 들어온다: 혜택이 없는 거래 줄이 따로 생기고, 구독 줄의 혜택은 비워진다
	p2 := e.subscription(orig, paid, account, trialEnds.Add(30*24*time.Hour))
	e.apple.Purchases[paid] = p2
	for _, name := range []string{"a", "b"} {
		e.notify("apple", subNotice(iapTestID(t, "conv"+name), paid, orig), "")
		e.sweep()
	}
	if s := e.edgeSub("apple", orig); s.offerKind != nil || s.state != "paid" {
		t.Fatalf("유료로 바뀐 줄: %+v", s)
	}
	rows, err := e.db.Query(e.ctx, `SELECT transaction_id, offer_kind FROM iap_purchases WHERE route='apple' AND original_id=$1 ORDER BY id`, orig)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id string
		var kind *string
		if err = rows.Scan(&id, &kind); err != nil {
			t.Fatal(err)
		}
		got[id] = str(kind)
	}
	if len(got) != 2 || got[trial] != iap.OfferFreeTrial || got[paid] != "<NULL>" {
		t.Fatalf("원장에서 체험과 유료가 갈리지 않는다: %v", got)
	}
	// 할인은 같은 방식으로 남고 권한 판정은 그대로다
	disc, discOrig := iapTestID(t, "disc"), iapTestID(t, "discorig")
	d := e.subscription(discOrig, disc, account, time.Now().Add(time.Hour))
	d.OfferKind = iap.OfferIntroPrice
	e.apple.Purchases[disc] = d
	if code, _ := e.submit(token, "apple", e.plus, disc, false); code != 200 {
		t.Fatal(code)
	}
	if s := e.edgeSub("apple", discOrig); str(s.offerKind) != iap.OfferIntroPrice {
		t.Fatalf("할인 줄: %+v", s)
	}
}

// 가격 인상 동의: 동의 대기를 줄에 남기고 운영자 통계에 센다. 동의하면 빠진다. 사용자 고지는 쓰지 않는다.
// PRICE_INCREASE 알림도 다른 알림처럼 스토어에 다시 물어 상태를 정한다.
func TestIAPPriceIncreasePending(t *testing.T) {
	e := newIAPEnv(t)
	token, _ := e.user()
	account := e.accountToken(token)
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	expires := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Second)
	deadline := time.Now().Add(20 * 24 * time.Hour).UTC().Truncate(time.Second)
	pending := func() int {
		b, err := iapBacklogNow(e.ctx, e.db)
		if err != nil {
			t.Fatal(err)
		}
		return b.PriceIncreasePending
	}
	before := pending()

	p := e.subscription(orig, txn, account, expires)
	e.apple.Purchases[txn] = p
	e.submit(token, "apple", e.plus, txn, false)
	if s := e.edgeSub("apple", orig); s.priceChange != nil || pending() != before {
		t.Fatalf("인상 전: %+v", s)
	}

	// 인상이 알려져 동의 대기가 됐다(PRICE_INCREASE/PENDING 알림)
	p.PriceChange, p.PriceChangeDeadline = iap.PriceChangePending, deadline
	e.apple.Purchases[txn] = p
	e.notify("apple", iap.Notice{ID: iapTestID(t, "pi"), Type: "PRICE_INCREASE/PENDING", Target: &iap.Ref{Kind: iap.KindSubscription, ID: txn}, OriginalID: orig}, "")
	e.sweep()
	s := e.edgeSub("apple", orig)
	if str(s.priceChange) != iap.PriceChangePending || s.priceDeadline == nil || !s.priceDeadline.Equal(deadline) || s.state != "paid" {
		t.Fatalf("동의 대기 줄: %+v", s)
	}
	if !plusIn(e.me(token)) {
		t.Fatalf("동의 대기 중에도 권한은 그대로다: %v", e.me(token))
	}
	if pending() != before+1 {
		t.Fatalf("통계의 가격 인상 대기: %d, 기대 %d", pending(), before+1)
	}
	e.wantKinds(token, "가격 인상 대기(고지 없음)", noticePurchaseDone)

	// 해지(자동 갱신 끔)하면 더는 동의를 기다리지 않으니 세지 않는다
	off := p
	off.AutoRenew = false
	e.apple.Purchases[txn] = off
	e.notify("apple", subNotice(iapTestID(t, "off"), txn, orig), "")
	e.sweep()
	if pending() != before {
		t.Fatalf("해지한 구독을 센다: %d, 기대 %d", pending(), before)
	}
	e.apple.Purchases[txn] = p
	e.notify("apple", subNotice(iapTestID(t, "on"), txn, orig), "")
	e.sweep()
	if pending() != before+1 {
		t.Fatalf("다시 켠 뒤: %d", pending())
	}

	// 동의했다(PRICE_INCREASE/ACCEPTED)
	p.PriceChange = iap.PriceChangeAgreed
	e.apple.Purchases[txn] = p
	e.notify("apple", iap.Notice{ID: iapTestID(t, "pa"), Type: "PRICE_INCREASE/ACCEPTED", Target: &iap.Ref{Kind: iap.KindSubscription, ID: txn}, OriginalID: orig}, "")
	e.sweep()
	if s = e.edgeSub("apple", orig); str(s.priceChange) != iap.PriceChangeAgreed || pending() != before {
		t.Fatalf("동의한 줄: %+v 대기 %d", s, pending())
	}
	e.wantKinds(token, "동의 뒤(가격 인상 고지는 없다. 해지 접수는 위에서 껐다 켠 것)", noticePurchaseDone, noticeCancelScheduled)
}

// 운영자 통계 응답에 새 숫자가 나온다
func TestIAPAdminStatsEdgeFields(t *testing.T) {
	e := newIAPEnv(t)
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	req := httptest.NewRequest("GET", "/admin/iap/stats", nil)
	req.Header.Set("X-Admin-Token", "test-admin-token")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	body := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != 200 {
		t.Fatalf("운영자 조회 %d %v", rec.Code, body)
	}
	for _, k := range []string{"priceIncreasePending", "billingRetrySubscriptions"} {
		if _, ok := body[k].(float64); !ok {
			t.Fatalf("%s 없음: %v", k, body)
		}
	}
}
