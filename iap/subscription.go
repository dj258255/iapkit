package iap

import (
	"context"
	"time"
)

// 공급자가 갱신하는 구독(state_owner = provider, spec.md 16.6). Stripe Billing처럼 결제창에서 구독을 만들면
// 공급자가 주기마다 청구하고, 키트는 구독을 다시 읽어 상태와 원장을 맞춘다. 키트가 청구하는 빌링키(Biller)와 반대다.

// ProviderSubscription은 공급자에 다시 물어 받은 구독 하나다
type ProviderSubscription struct {
	ID      string
	OrderID string // 구독을 연 결제창의 주문 번호(Stripe subscription metadata order_id)
	Status  string // 공급자 글자 그대로(Stripe: active, trialing, past_due, canceled, unpaid, incomplete …). 판단에 쓰지 않는다
	// Access는 공급자가 이 구독을 지금 이용 중으로 보는지다(Stripe active · trialing)
	Access bool
	// Retrying은 갱신 결제가 실패해 공급자가 다시 시도하는 중이다(Stripe past_due). 키트는 유예로 다룬다
	Retrying bool
	// Ended는 구독이 끝났다(Stripe canceled · unpaid · incomplete_expired). 다시 살아나지 않는다
	Ended     bool
	PeriodEnd time.Time // 지금 기간의 끝(다음 청구 시각)
	AutoRenew bool      // 기간 끝에 갱신되는지(해지 예약이 없음)
	// Invoice는 가장 최근 청구다. 결제됐으면 원장 줄 하나가 된다
	Invoice *ProviderInvoice
}

// ProviderInvoice는 구독 청구 한 번이다
type ProviderInvoice struct {
	ID       string
	Paid     bool
	Amount   int64 // 최소 단위 정수
	Currency string
	PaidAt   time.Time
}

// SubscriptionProvider는 구독을 스스로 갱신하는 공급자다
type SubscriptionProvider interface {
	// GetSubscription은 구독을 다시 읽는다. 없으면 ErrNotFound
	GetSubscription(ctx context.Context, id string) (ProviderSubscription, error)
	// SetAutoRenew는 기간 끝 해지를 예약(false)하거나 푼다(true). 바뀐 구독을 준다
	SetAutoRenew(ctx context.Context, id string, on bool) (ProviderSubscription, error)
}
