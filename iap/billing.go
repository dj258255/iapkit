package iap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// 정기 결제(빌링키, spec.md 16.6). 결제창에서 카드를 한 번 등록하면 공급자가 빌링키를 주고, 그 뒤 서버가 사용자 없이 결제한다.
// 카드 번호는 서버를 지나지 않는다(등록은 공급자 창에서). 빌링키는 카드 번호가 아니지만 유출되면 결제를 걸 수 있어 키트가 암호화해 둔다.

// BillingKey는 발급받은 빌링키와 화면에 보일 카드 정보다. Key는 로그와 응답에 싣지 않는다
type BillingKey struct {
	Key         string
	CustomerRef string
	CardLast4   string // 마스킹된 번호의 끝 네 자리 중 숫자인 것만(모르면 빈 값)
	CardIssuer  string // 발급사 코드나 이름
}

// BillingChargeRequest는 빌링키로 한 번 결제하는 요청이다. IdempotencyKey가 같으면 공급자가 한 번만 결제한다
type BillingChargeRequest struct {
	Key, CustomerRef string
	OrderID          string
	OrderName        string
	Amount           int64
	Currency         string
	IdempotencyKey   string
}

// Biller는 빌링키를 다루는 공급자다
type Biller interface {
	// BillingParams는 카드 등록 창(공급자 SDK)에 넣을 값이다. customerRef는 키트가 만든 고객 참조
	BillingParams(customerRef string) map[string]string
	// IssueBillingKey는 등록 창이 돌려준 값(params)으로 빌링키를 발급받는다
	IssueBillingKey(ctx context.Context, customerRef string, params map[string]string) (BillingKey, error)
	// ChargeBillingKey는 결제한다. 거절은 *PaymentError(Final), 다시 걸어도 소용없는 거절은 Permanent=true다.
	// 결과를 모르면 ErrPaymentUnknown(같은 IdempotencyKey로 다시 부르거나 주문 번호로 조회한다)
	ChargeBillingKey(ctx context.Context, r BillingChargeRequest) (Payment, error)
	// DeleteBillingKey는 공급자 쪽 빌링키를 지운다. 이미 없으면 nil
	DeleteBillingKey(ctx context.Context, key, customerRef string) error
}

// ErrBillingDeclinedPermanently는 Permanent 거절을 errors.Is로 가릴 때 쓴다
var ErrBillingDeclinedPermanently = errors.New("iap: billing declined permanently")

// tossCustomerKey는 토스 customerKey 규칙이다(영숫자와 - _ = . @, 22~255자)
var tossCustomerKey = regexp.MustCompile(`^[A-Za-z0-9\-_=.@]{22,255}$`)

// tossPermanent는 다시 걸어도 소용없는 자동결제 거절이다(카드 정지 · 분실 · 만료, 빌링키와 고객 불일치 등).
// 잔액 부족(REJECT_CARD_PAYMENT), 카드사 거절(REJECT_CARD_COMPANY)은 며칠 뒤 될 수 있어 여기 넣지 않는다
var tossPermanent = map[string]bool{
	"INVALID_STOPPED_CARD": true, "INVALID_CARD_LOST_OR_STOLEN": true, "INVALID_CARD_EXPIRATION": true, "INVALID_CARD_NUMBER": true,
	"NOT_SUPPORTED_CARD_TYPE": true, "NOT_REGISTERED_CARD_COMPANY": true, "NOT_MATCHES_CUSTOMER_KEY": true, "INVALID_REJECT_CARD": true,
	"KYC_BLOCKED": true, "INVALID_BILL_KEY_REQUEST": true, "NOT_SUPPORTED_METHOD": true,
}

func (t *Toss) BillingParams(customerRef string) map[string]string {
	return map[string]string{"customerKey": customerRef, "method": "CARD"}
}

// IssueBillingKey는 등록 창의 successUrl로 온 authKey로 빌링키를 발급받는다(POST /v1/billing/authorizations/issue)
func (t *Toss) IssueBillingKey(ctx context.Context, customerRef string, params map[string]string) (BillingKey, error) {
	auth := params["authKey"]
	if !tossCustomerKey.MatchString(customerRef) || auth == "" || len(auth) > 300 {
		return BillingKey{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "customerKey or authKey", Final: true}
	}
	if ck := params["customerKey"]; ck != "" && ck != customerRef {
		return BillingKey{}, &PaymentError{Status: 400, Code: "NOT_MATCHES_CUSTOMER_KEY", Message: "customerKey differs", Final: true}
	}
	data, err := t.call(ctx, http.MethodPost, "/v1/billing/authorizations/issue", map[string]string{"authKey": auth, "customerKey": customerRef}, "")
	if err != nil {
		return BillingKey{}, err
	}
	var b struct {
		BillingKey  string `json:"billingKey"`
		CustomerKey string `json:"customerKey"`
		Card        *struct {
			IssuerCode string `json:"issuerCode"`
			Number     string `json:"number"`
		} `json:"card"`
	}
	if err = json.Unmarshal(data, &b); err != nil || b.BillingKey == "" {
		return BillingKey{}, fmt.Errorf("%w: toss billing issue: bad reply", ErrPaymentUnknown)
	}
	out := BillingKey{Key: b.BillingKey, CustomerRef: customerRef}
	if b.Card != nil {
		out.CardIssuer, out.CardLast4 = b.Card.IssuerCode, last4(b.Card.Number)
	}
	return out, nil
}

// ChargeBillingKey는 자동결제 승인이다(POST /v1/billing/{billingKey}). 승인에 60초까지 걸릴 수 있다(TossConfig.Client 시간 제한).
// 자동결제 승인은 웹훅이 오지 않는다: 결과를 모르면 주문 번호 조회(GetByOrder)로 닫는다
func (t *Toss) ChargeBillingKey(ctx context.Context, r BillingChargeRequest) (Payment, error) {
	if r.Currency != "" && r.Currency != "KRW" {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_CURRENCY", Message: r.Currency, Final: true}
	}
	if r.IdempotencyKey == "" {
		return Payment{}, errors.New("iap: billing charge needs an idempotency key")
	}
	data, err := t.call(ctx, http.MethodPost, "/v1/billing/"+url.PathEscape(r.Key), map[string]any{
		"customerKey": r.CustomerRef, "amount": r.Amount, "orderId": r.OrderID, "orderName": r.OrderName,
	}, r.IdempotencyKey)
	if err != nil {
		var pe *PaymentError
		if errors.As(err, &pe) && tossPermanent[pe.Code] {
			pe.Permanent = true
		}
		return Payment{}, err
	}
	return t.decode(data)
}

// DeleteBillingKey는 DELETE /v1/billing/{billingKey}다. 응답 본문은 비어 있거나 {billingKey}다(문서가 둘 다 보인다)
func (t *Toss) DeleteBillingKey(ctx context.Context, key, _ string) error {
	_, err := t.call(ctx, http.MethodDelete, "/v1/billing/"+url.PathEscape(key), nil, "")
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func last4(masked string) string {
	var digits []rune
	for _, c := range masked {
		if c >= '0' && c <= '9' {
			digits = append(digits, c)
		} else {
			digits = digits[:0] // 마스킹 뒤에 오는 숫자만
		}
	}
	if len(digits) < 4 {
		return ""
	}
	return string(digits[len(digits)-4:])
}

// FakeBiller는 시험용 빌링 공급자다. FakePG의 결제 장부를 함께 쓴다(조회 · 대조가 같은 결제를 본다)
type FakeBiller struct {
	*FakePG
	Keys     map[string]string // 빌링키 → 고객 참조
	Deleted  []string
	Declines []error // 다음 결제들이 돌려줄 오류(앞에서부터). ErrPaymentUnknown이면 결제는 하고 응답만 잃는다
}

func NewFakeBiller(r Route) *FakeBiller {
	return &FakeBiller{FakePG: NewFakePG(r), Keys: map[string]string{}}
}

func (f *FakeBiller) BillingParams(customerRef string) map[string]string {
	return map[string]string{"customerKey": customerRef}
}

func (f *FakeBiller) IssueBillingKey(_ context.Context, customerRef string, params map[string]string) (BillingKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("IssueBillingKey")
	if params["authKey"] == "" {
		return BillingKey{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Final: true}
	}
	f.seq++
	key := fmt.Sprintf("bk_%s_%d", customerRef, f.seq)
	f.Keys[key] = customerRef
	return BillingKey{Key: key, CustomerRef: customerRef, CardLast4: "4242", CardIssuer: "11"}, nil
}

func (f *FakeBiller) ChargeBillingKey(_ context.Context, r BillingChargeRequest) (Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("ChargeBillingKey")
	if p, ok := f.idem[r.IdempotencyKey]; ok {
		return p, nil
	}
	if f.Keys[r.Key] != r.CustomerRef {
		return Payment{}, &PaymentError{Status: 400, Code: "NOT_MATCHES_CUSTOMER_KEY", Final: true, Permanent: true}
	}
	var fail error
	if len(f.Declines) > 0 {
		fail, f.Declines = f.Declines[0], f.Declines[1:]
		if !errors.Is(fail, ErrPaymentUnknown) {
			return Payment{}, fail
		}
	}
	f.seq++
	key := fmt.Sprintf("fbp_%s_%d", r.OrderID, f.seq) // 주문 번호를 넣어 시험끼리 겹치지 않게
	p := Payment{Route: f.R, ProviderKey: key, OrderID: r.OrderID, State: PayPaid, ProviderState: "DONE", Amount: r.Amount, Balance: r.Amount,
		Currency: r.Currency, Method: "카드", ApprovedAt: time.Now()}
	f.pays[key] = &p
	f.idem[r.IdempotencyKey] = p
	if fail != nil {
		return Payment{}, fail
	}
	return p, nil
}

func (f *FakeBiller) DeleteBillingKey(_ context.Context, key, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("DeleteBillingKey")
	delete(f.Keys, key)
	f.Deleted = append(f.Deleted, key)
	return nil
}

// CardLast4ForTest는 시험이 마스킹 처리를 볼 때 쓴다
func CardLast4ForTest(masked string) string { return strings.TrimSpace(last4(masked)) }
