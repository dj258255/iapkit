package iap

import (
	"context"
	"fmt"
	"time"
)

// FakeSubPG는 구독을 스스로 갱신하는 시험용 공급자다(Stripe Billing 흉내). 결제창은 FakePG와 같고(KeyAtPrepare),
// 구독 결제창을 마치면 PaySubscription이 구독과 첫 인보이스를 만든다. Renew · Fail · End로 공급자 쪽 일을 일으킨다
type FakeSubPG struct {
	*FakePG
	Subs map[string]*ProviderSubscription
	// Period는 한 주기 길이다(기본 30일)
	Period time.Duration
}

func NewFakeSubPG(r Route) *FakeSubPG {
	f := &FakeSubPG{FakePG: NewFakePG(r), Subs: map[string]*ProviderSubscription{}, Period: 30 * 24 * time.Hour}
	f.KeyAtPrepare = true
	return f
}

// PaySubscription은 구독 결제창(Prepare의 Period)을 사용자가 마친 것으로 만든다. 세션 키와 구독 ID를 준다
func (f *FakeSubPG) PaySubscription(orderID string) (key, subID string) {
	key = f.PayPrepared(orderID)
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pays[key]
	subID = "fsub_" + orderID
	f.seq++
	inv := &ProviderInvoice{ID: fmt.Sprintf("fin_%s_%d", orderID, f.seq), Paid: true, Amount: p.Amount, Currency: p.Currency, PaidAt: time.Now()}
	p.SubscriptionID, p.InvoiceID = subID, inv.ID
	for _, r := range f.Prepared {
		if r.OrderID == orderID {
			p.PlanID = r.PlanID
		}
	}
	f.Subs[subID] = &ProviderSubscription{ID: subID, OrderID: orderID, Status: "active", Access: true, PeriodEnd: time.Now().Add(f.Period),
		AutoRenew: true, Invoice: inv}
	return key, subID
}

// Renew는 다음 주기를 청구한다. paid가 false면 결제 실패로 다시 시도하는 중(past_due)이 된다
func (f *FakeSubPG) Renew(subID string, paid bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.Subs[subID]
	f.seq++
	amount, cur := s.Invoice.Amount, s.Invoice.Currency
	s.Invoice = &ProviderInvoice{ID: fmt.Sprintf("fin_%s_%d", s.OrderID, f.seq), Paid: paid, Amount: amount, Currency: cur}
	s.PeriodEnd = s.PeriodEnd.Add(f.Period)
	if paid {
		s.Invoice.PaidAt = time.Now()
		s.Status, s.Access, s.Retrying = "active", true, false
	} else {
		s.Status, s.Access, s.Retrying = "past_due", false, true
	}
}

// End는 구독을 끝낸다(재시도를 다 쓰거나 운영자가 바로 해지)
func (f *FakeSubPG) End(subID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.Subs[subID]
	s.Status, s.Access, s.Retrying, s.Ended, s.AutoRenew = "canceled", false, false, true, false
}

func (f *FakeSubPG) GetSubscription(_ context.Context, id string) (ProviderSubscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("GetSubscription")
	s, ok := f.Subs[id]
	if !ok {
		return ProviderSubscription{}, fmt.Errorf("%w: fake subscription %s", ErrNotFound, id)
	}
	out := *s
	if s.Invoice != nil {
		inv := *s.Invoice
		out.Invoice = &inv
	}
	return out, nil
}

// SetAutoRenew는 Stripe처럼 끝난 구독을 고치려 하면 확정 거절(400)한다
func (f *FakeSubPG) SetAutoRenew(ctx context.Context, id string, on bool) (ProviderSubscription, error) {
	f.mu.Lock()
	f.count("SetAutoRenew")
	s, ok := f.Subs[id]
	if ok && s.Ended {
		f.mu.Unlock()
		return ProviderSubscription{}, &PaymentError{Status: 400, Code: "resource_missing", Message: "canceled subscription", Final: true}
	}
	if ok {
		s.AutoRenew = on
	}
	f.mu.Unlock()
	return f.GetSubscription(ctx, id)
}
