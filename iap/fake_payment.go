package iap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// FakePG는 시험용 결제 공급자다. 결제창에서 사용자가 결제를 마친 것을 Authorize로 만든다.
// 승인 · 취소는 멱등 키마다 첫 결과를 기억한다(토스와 같다). Next…로 다음 호출의 결과를 바꿀 수 있다.
type FakePG struct {
	R Route
	E Env // 비면 production

	mu       sync.Mutex
	pays     map[string]*Payment // 결제 키 → 지금 상태
	idem     map[string]Payment  // 멱등 키 → 첫 결과
	seq      int
	Calls    map[string]int // 메서드 이름 → 부른 횟수
	nextConf []error        // 다음 Confirm들이 돌려줄 오류(앞에서부터). ErrPaymentUnknown이면 승인은 하고 응답만 잃는다(UnknownButDone)
	// ConfirmLost가 true면 Confirm이 승인은 하되 ErrPaymentUnknown을 돌려준다(응답을 잃은 경우)
	ConfirmLost bool
	// KeyAtPrepare가 true면 Prepare가 결제 키를 미리 만든다(Stripe·PayPal처럼). 사용자가 결제를 마치면 Authorize 대신 PayPrepared를 부른다
	KeyAtPrepare bool
	// CaptureByUs가 true면 결제창에서 승인만 되고 돈은 우리 승인(Confirm)에서 나간다(PayPal). false면 결제창에서 끝난다(Stripe Checkout, PortOne)
	CaptureByUs bool
	Prepared    []CheckoutRequest // Prepare가 받은 요청
	// SessionTTL이 있으면 Prepare가 그만큼 긴 세션 기한을 준다(Stripe 최소 30분처럼 우리 기한보다 길 때)
	SessionTTL time.Duration
	// Alias는 다른 번호 → 결제 키다. Get이 다른 번호로도 찾는다(Stripe PaymentIntent, PayPal capture)
	Alias map[string]string
	// Settled는 Settlements가 줄 정산 내역이다
	Settled []SettlementLine
}

func (f *FakePG) Prepare(_ context.Context, r CheckoutRequest) (Checkout, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("Prepare")
	if r.Method != "" && r.Method != MethodCard {
		return Checkout{}, ErrUnsupportedMethod
	}
	f.Prepared = append(f.Prepared, r)
	out := Checkout{}
	if r.Method != "" {
		out.Params = map[string]string{"method": r.Method}
	}
	if f.KeyAtPrepare {
		key := "fps_" + r.OrderID
		f.pays[key] = &Payment{Route: f.R, ProviderKey: key, OrderID: r.OrderID, State: PayPending, ProviderState: "CREATED",
			Amount: r.Amount, Balance: r.Amount, Currency: r.Currency, Method: "카드"}
		out.ProviderKey, out.URL = key, "https://pg.example/checkout/"+key
		if f.SessionTTL > 0 {
			out.ExpiresAt = time.Now().Add(f.SessionTTL)
		}
	}
	return out, nil
}

// PayPrepared는 Prepare로 만든 결제를 사용자가 결제창에서 마친 것으로 만든다(CaptureByUs면 승인만, 아니면 결제 끝)
func (f *FakePG) PayPrepared(orderID string) string {
	key := "fps_" + orderID
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pays[key]; p != nil {
		if f.CaptureByUs {
			p.ProviderState, p.NeedsConfirm = "APPROVED", true
		} else {
			p.State, p.ProviderState, p.ApprovedAt = PayPaid, "COMPLETE", time.Now()
		}
	}
	return key
}

func (f *FakePG) GetByOrder(_ context.Context, orderID string) (Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("GetByOrder")
	for _, p := range f.pays {
		if p.OrderID == orderID {
			return clonePayment(p), nil
		}
	}
	return Payment{}, fmt.Errorf("%w: fake order %s", ErrNotFound, orderID)
}

func NewFakePG(r Route) *FakePG {
	return &FakePG{R: r, pays: map[string]*Payment{}, idem: map[string]Payment{}, Calls: map[string]int{}}
}

func (f *FakePG) Route() Route { return f.R }
func (f *FakePG) Env() Env {
	if f.E == "" {
		return EnvProduction
	}
	return f.E
}

// Authorize는 사용자가 결제창에서 결제를 마쳐 승인을 기다리는 결제를 만들고 결제 키를 준다.
func (f *FakePG) Authorize(orderID string, amount int64, currency string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	key := fmt.Sprintf("fpk_%s_%d", orderID, f.seq)
	f.pays[key] = &Payment{Route: f.R, ProviderKey: key, OrderID: orderID, State: PayPending, ProviderState: "IN_PROGRESS",
		Amount: amount, Balance: amount, Currency: currency, Method: "카드"}
	return key
}

// SetState는 공급자 쪽에서 상태가 바뀐 것을 흉내 낸다(입금, 공급자 화면에서 취소 등).
func (f *FakePG) SetState(key string, st PayState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pays[key]; p != nil {
		p.State, p.ProviderState = st, string(st)
		if st == PayPaid && p.ApprovedAt.IsZero() {
			p.ApprovedAt = time.Now()
		}
	}
}

// AsVirtualAccount는 다음 승인이 가상 계좌 발급(입금 대기)으로 끝나게 한다.
func (f *FakePG) AsVirtualAccount(key, secret string, due time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.pays[key]; p != nil {
		p.Method, p.DepositSecret, p.DepositDue = "가상계좌", secret, due
	}
}

// FailNextConfirm은 다음 Confirm 하나가 err를 돌려주게 한다(승인하지 않는다).
func (f *FakePG) FailNextConfirm(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextConf = append(f.nextConf, err)
}

func (f *FakePG) count(m string) { f.Calls[m]++ }

func (f *FakePG) Confirm(_ context.Context, r ConfirmRequest) (Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("Confirm")
	if len(f.nextConf) > 0 {
		err := f.nextConf[0]
		f.nextConf = f.nextConf[1:]
		return Payment{}, err
	}
	if prev, ok := f.idem[r.IdempotencyKey]; ok && r.IdempotencyKey != "" {
		return prev, nil
	}
	p := f.pays[r.ProviderKey]
	if p == nil || p.OrderID != r.OrderID {
		return Payment{}, &PaymentError{Status: 404, Code: "NOT_FOUND_PAYMENT", Final: true}
	}
	if p.Amount != r.Amount || p.Currency != r.Currency {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "amount mismatch", Final: true}
	}
	if p.State == PayPending && p.ProviderState == "CREATED" {
		// 결제자가 아직 결제창을 마치지 않았다: 결제창형은 조회만 한 셈이다
	} else if p.State == PayPending {
		p.NeedsConfirm = false
		if p.Method == "가상계좌" {
			p.State, p.ProviderState = PayWaitingDeposit, "WAITING_FOR_DEPOSIT"
		} else {
			p.State, p.ProviderState, p.ApprovedAt = PayPaid, "DONE", time.Now()
		}
	}
	out := clonePayment(p)
	if r.IdempotencyKey != "" && p.ProviderState != "CREATED" {
		f.idem[r.IdempotencyKey] = out
	}
	if f.ConfirmLost {
		return Payment{}, fmt.Errorf("%w: fake response lost", ErrPaymentUnknown)
	}
	return out, nil
}

func (f *FakePG) Get(_ context.Context, key string) (Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("Get")
	if real, ok := f.Alias[key]; ok {
		key = real
	}
	p := f.pays[key]
	if p == nil {
		return Payment{}, fmt.Errorf("%w: fake %s", ErrNotFound, key)
	}
	return clonePayment(p), nil
}

func (f *FakePG) Cancel(_ context.Context, r CancelRequest) (Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("Cancel")
	if r.Amount < 0 {
		return Payment{}, fmt.Errorf("iap: negative cancel amount %d", r.Amount)
	}
	if prev, ok := f.idem[r.IdempotencyKey]; ok && r.IdempotencyKey != "" {
		return prev, nil
	}
	p := f.pays[r.ProviderKey]
	if p == nil {
		return Payment{}, fmt.Errorf("%w: fake %s", ErrNotFound, r.ProviderKey)
	}
	if p.State != PayPaid && p.State != PayPartialCanceled {
		return Payment{}, &PaymentError{Status: 403, Code: "NOT_CANCELABLE_PAYMENT", Final: true}
	}
	amt := r.Amount
	if amt == 0 {
		amt = p.Balance
	}
	if amt > p.Balance {
		return Payment{}, &PaymentError{Status: 403, Code: "NOT_CANCELABLE_AMOUNT", Final: true}
	}
	p.Balance -= amt
	p.Cancels = append(p.Cancels, PayCancel{Key: fmt.Sprintf("ftk_%d", len(p.Cancels)+1), Amount: amt, Reason: r.Reason, At: time.Now()})
	if p.Balance == 0 {
		p.State, p.ProviderState = PayCanceled, "CANCELED"
	} else {
		p.State, p.ProviderState = PayPartialCanceled, "PARTIAL_CANCELED"
	}
	out := clonePayment(p)
	if r.IdempotencyKey != "" {
		f.idem[r.IdempotencyKey] = out
	}
	return out, nil
}

// ParseWebhook: 가짜 알림 본문은 {"paymentKey": …} 또는 {"orderId": …, "secret": …}(입금)
func (f *FakePG) ParseWebhook(_ http.Header, body []byte) (PaymentHint, error) {
	var m struct {
		ID         string `json:"id"`
		PaymentKey string `json:"paymentKey"`
		OrderID    string `json:"orderId"`
		Secret     string `json:"secret"`
		// Subscription이 있으면 공급자 구독의 알림이다(FakeSubPG)
		Subscription string `json:"subscription"`
	}
	if err := json.Unmarshal(body, &m); err != nil || (m.PaymentKey == "" && m.OrderID == "" && m.Subscription == "") {
		return PaymentHint{}, ErrBadNotice
	}
	id := m.ID
	if id == "" {
		id = string(body)
	}
	return PaymentHint{ProviderKey: m.PaymentKey, OrderID: m.OrderID, DepositSecret: m.Secret, SubscriptionID: m.Subscription, DedupID: id, Kind: "fake"}, nil
}

func clonePayment(p *Payment) Payment {
	out := *p
	out.Cancels = append([]PayCancel(nil), p.Cancels...)
	return out
}
