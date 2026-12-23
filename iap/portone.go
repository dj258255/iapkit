package iap

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// PortOne V2 결제 연동(https://developers.portone.io/api/rest-v2).
//   - 결제 번호(paymentId)를 가맹점이 정한다: 우리 주문 번호를 그대로 쓴다. 그래서 결제 키 = 주문 번호다
//   - 결제창(브라우저 SDK requestPayment)이 닫히면 승인이 끝난다(자동 승인). 서버는 조회로 확인만 한다.
//     채널에서 수동 승인을 켰으면 결제창이 준 paymentToken으로 POST /payments/{id}/confirm을 부른다
//   - 멱등 키 헤더가 없다. 승인은 같은 paymentId로 한 번만 성공하고, 취소는 currentCancellableAmount로 두 번 나가지 않게 한다
//   - 웹훅(2024-04-25)은 Standard Webhooks 서명이다. 상태가 없으니 받으면 조회한다

const RoutePortOne Route = "portone"

type PortOneConfig struct {
	APISecret  string // V2 API Secret(콘솔 연동 정보). 채널의 PG 시크릿이 아니다
	StoreID    string // 결제창 SDK에 넘길 상점 ID
	ChannelKey string // 결제창 SDK에 넘길 채널 키
	// Test는 테스트 채널이다(시크릿으로는 구분되지 않는다. 채널이 테스트/실연동을 정한다)
	Test bool
	// WebhookSecrets는 웹훅 시크릿(whsec_…)이다. 바꾸는 동안 둘까지. 비면 서명을 보지 않는다(본문을 믿지 않고 조회한다)
	WebhookSecrets []string
	BaseURL        string // 기본 https://api.portone.io
	Client         *http.Client
	Now            func() time.Time
}

type PortOne struct {
	c         PortOneConfig
	keys      [][]byte
	badSecret bool // 풀지 못한 웹훅 시크릿이 있다
}

func NewPortOne(c PortOneConfig) *PortOne {
	c.APISecret = strings.TrimSpace(strings.TrimPrefix(c.APISecret, "\ufeff"))
	if c.BaseURL == "" {
		c.BaseURL = "https://api.portone.io"
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 20 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	p := &PortOne{c: c}
	for _, s := range c.WebhookSecrets {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if k, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "whsec_")); err == nil {
			p.keys = append(p.keys, k)
		} else {
			p.badSecret = true
		}
	}
	return p
}

func (p *PortOne) Route() Route { return RoutePortOne }
func (p *PortOne) Env() Env {
	if p.c.Test {
		return EnvSandbox
	}
	return EnvProduction
}

// 결제창 SDK의 payMethod 값
var portOneMethods = map[string]string{MethodCard: "CARD", MethodTransfer: "TRANSFER", MethodVirtualAccount: "VIRTUAL_ACCOUNT",
	MethodEasyPay: "EASY_PAY", MethodMobile: "MOBILE"}

// Prepare는 PortOne을 부르지 않는다. 결제 번호를 주문 번호로 정하고 결제창 SDK에 넘길 값을 준다
func (p *PortOne) Prepare(_ context.Context, r CheckoutRequest) (Checkout, error) {
	params := map[string]string{"storeId": p.c.StoreID, "channelKey": p.c.ChannelKey, "paymentId": r.OrderID,
		"orderName": r.OrderName, "totalAmount": strconv.FormatInt(r.Amount, 10), "currency": r.Currency}
	if r.Method != "" {
		m, ok := portOneMethods[r.Method]
		if !ok {
			return Checkout{}, fmt.Errorf("%w: portone %s", ErrUnsupportedMethod, r.Method)
		}
		params["payMethod"] = m
	}
	return Checkout{ProviderKey: r.OrderID, Params: params}, nil
}

// Confirm은 수동 승인 채널이면 paymentToken으로 승인을 부르고, 아니면 조회만 한다(결제창이 이미 승인했다)
func (p *PortOne) Confirm(ctx context.Context, r ConfirmRequest) (Payment, error) {
	id := r.ProviderKey
	if id == "" {
		id = r.OrderID
	}
	if id != r.OrderID {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "paymentId가 주문 번호와 다르다", Final: true}
	}
	if tok := r.Params["paymentToken"]; tok != "" {
		body := map[string]any{"paymentToken": tok, "totalAmount": r.Amount, "currency": r.Currency, "isTest": p.c.Test}
		if p.c.StoreID != "" {
			body["storeId"] = p.c.StoreID
		}
		if txID := r.Params["txId"]; txID != "" {
			body["txId"] = txID
		}
		if _, err := p.call(ctx, http.MethodPost, "/payments/"+url.PathEscape(id)+"/confirm", body); err != nil {
			var pe *PaymentError
			if !(errors.As(err, &pe) && pe.Code == "ALREADY_PAID") {
				return Payment{}, err
			}
		}
	}
	return p.Get(ctx, id)
}

func (p *PortOne) Get(ctx context.Context, key string) (Payment, error) {
	q := ""
	if p.c.StoreID != "" {
		q = "?storeId=" + url.QueryEscape(p.c.StoreID)
	}
	data, err := p.call(ctx, http.MethodGet, "/payments/"+url.PathEscape(key)+q, nil)
	if err != nil {
		return Payment{}, err
	}
	return portOneDecode(data)
}

// GetByOrder는 Get과 같다(결제 번호 = 주문 번호)
func (p *PortOne) GetByOrder(ctx context.Context, orderID string) (Payment, error) {
	return p.Get(ctx, orderID)
}

// Cancel은 지금 남은 금액을 currentCancellableAmount로 함께 보낸다(그사이 바뀌었으면 PortOne이 거절한다).
// 멱등 키가 없어서, 키트가 모르는 취소가 이미 있으면 부분 취소를 보내지 않고 지금 상태를 준다
func (p *PortOne) Cancel(ctx context.Context, r CancelRequest) (Payment, error) {
	if r.Amount < 0 {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "음수 취소 금액", Final: true}
	}
	cur, err := p.Get(ctx, r.ProviderKey)
	if err != nil {
		return Payment{}, err
	}
	if cur.Balance == 0 || cur.State == PayCanceled {
		return cur, nil // 이미 다 취소됐다(다시 부른 취소)
	}
	if r.alreadyApplied(cur) {
		return cur, nil
	}
	reason := r.Reason
	if reason == "" {
		reason = "취소"
	}
	body := map[string]any{"reason": reason, "currentCancellableAmount": cur.Balance}
	if r.Amount > 0 {
		body["amount"] = r.Amount
	}
	if p.c.StoreID != "" {
		body["storeId"] = p.c.StoreID
	}
	if _, err = p.call(ctx, http.MethodPost, "/payments/"+url.PathEscape(r.ProviderKey)+"/cancel", body); err != nil {
		var pe *PaymentError
		if errors.As(err, &pe) && (pe.Code == "CANCELLABLE_AMOUNT_CONSISTENCY_BROKEN" || pe.Code == "PAYMENT_ALREADY_CANCELLED") {
			return p.Get(ctx, r.ProviderKey) // 그사이 다른 취소가 있었다: 지금 상태를 준다
		}
		return Payment{}, err
	}
	return p.Get(ctx, r.ProviderKey)
}

// portOneUnknown은 다시 묻거나 조회로 확인할 오류다. 키·권한 오류는 우리 설정 실수라 실패로 닫지 않는다
var portOneUnknown = map[string]bool{"UNAUTHORIZED": true, "FORBIDDEN": true, "": true}

func (p *PortOne) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "PortOne "+p.c.APISecret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := p.c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: portone %s %s: %v", ErrPaymentUnknown, method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: portone read: %v", ErrPaymentUnknown, err)
	}
	if res.StatusCode/100 == 2 {
		return data, nil
	}
	var e struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &e)
	switch {
	case e.Type == "PAYMENT_NOT_FOUND":
		return nil, fmt.Errorf("%w: portone %s", ErrNotFound, e.Type)
	case res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || portOneUnknown[e.Type]:
		return nil, fmt.Errorf("%w: portone %d %s: %s", ErrPaymentUnknown, res.StatusCode, e.Type, e.Message)
	}
	return nil, &PaymentError{Status: res.StatusCode, Code: e.Type, Message: e.Message, Final: true}
}

var portOneStates = map[string]PayState{
	"READY": PayPending, "PENDING": PayPending, "PAY_PENDING": PayPending, "VIRTUAL_ACCOUNT_ISSUED": PayWaitingDeposit,
	"PAID": PayPaid, "FAILED": PayFailed, "PARTIAL_CANCELLED": PayPartialCanceled, "CANCELLED": PayCanceled,
}

type portOnePayment struct {
	Status   string `json:"status"`
	ID       string `json:"id"`
	Currency string `json:"currency"`
	Country  string `json:"country"`
	PaidAt   string `json:"paidAt"`
	Channel  *struct {
		Type string `json:"type"` // LIVE, TEST
	} `json:"channel"`
	Amount struct {
		Total     json.Number `json:"total"`
		Cancelled json.Number `json:"cancelled"`
	} `json:"amount"`
	Method *struct {
		Type      string `json:"type"`
		ExpiredAt string `json:"expiredAt"`
	} `json:"method"`
	Cancellations []struct {
		Status      string      `json:"status"`
		ID          string      `json:"id"`
		TotalAmount json.Number `json:"totalAmount"`
		Reason      string      `json:"reason"`
		CancelledAt string      `json:"cancelledAt"`
	} `json:"cancellations"`
	Failure *struct {
		PgCode string `json:"pgCode"`
		Reason string `json:"reason"`
	} `json:"failure"`
}

func portOneDecode(raw []byte) (Payment, error) {
	var p portOnePayment
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		return Payment{}, fmt.Errorf("iap: portone payment: %w", err)
	}
	st, ok := portOneStates[p.Status]
	if !ok {
		return Payment{}, fmt.Errorf("iap: portone unknown status %q", p.Status)
	}
	out := Payment{Route: RoutePortOne, ProviderKey: p.ID, OrderID: p.ID, State: st, ProviderState: p.Status,
		Currency: strings.ToUpper(p.Currency), Country: strings.ToUpper(p.Country), Raw: scrubJSON(raw, portOneSecretKeys)}
	// 결제창은 앱에서 열려서 채널 키를 테스트 채널로 바꿔 부를 수 있다. API Secret은 두 채널을 모두 조회한다
	if p.Channel != nil {
		switch p.Channel.Type {
		case "LIVE":
			out.Env = EnvProduction
		case "TEST":
			out.Env = EnvSandbox
		default:
			return Payment{}, fmt.Errorf("iap: portone unknown channel type %q", p.Channel.Type)
		}
	}
	// 결제가 끝났는데 채널을 모르면 시험 결제인지 알 수 없다(명세에서 channel은 필수 칸이다)
	if out.Env == "" && (st == PayPaid || st == PayPartialCanceled || st == PayWaitingDeposit) {
		return Payment{}, errors.New("iap: portone payment without channel type")
	}
	var err error
	if out.Amount, err = p.Amount.Total.Int64(); err != nil {
		return Payment{}, fmt.Errorf("iap: portone amount: %w", err)
	}
	canceled := int64(0)
	if p.Amount.Cancelled != "" {
		if canceled, err = p.Amount.Cancelled.Int64(); err != nil {
			return Payment{}, fmt.Errorf("iap: portone cancelled: %w", err)
		}
	}
	out.Balance = out.Amount - canceled
	if p.Method != nil {
		out.Method = p.Method.Type
		if st == PayWaitingDeposit && p.Method.ExpiredAt != "" {
			out.DepositDue, _ = time.Parse(time.RFC3339, p.Method.ExpiredAt)
		}
	}
	if p.PaidAt != "" {
		if out.ApprovedAt, err = time.Parse(time.RFC3339, p.PaidAt); err != nil {
			return Payment{}, fmt.Errorf("iap: portone paidAt: %w", err)
		}
	}
	for _, c := range p.Cancellations {
		if c.Status != "SUCCEEDED" {
			continue // 요청됨·실패한 취소는 세지 않는다
		}
		amt, err := c.TotalAmount.Int64()
		if err != nil {
			return Payment{}, fmt.Errorf("iap: portone cancellation: %w", err)
		}
		at, _ := time.Parse(time.RFC3339, c.CancelledAt)
		out.Cancels = append(out.Cancels, PayCancel{Key: c.ID, Amount: amt, Reason: c.Reason, At: at})
	}
	if p.Failure != nil {
		out.FailCode = p.Failure.PgCode
	}
	return out, nil
}

// 저장할 원본에서 지울 칸(구매자 연락처, 계좌·카드 번호, 환불 계좌)
var portOneSecretKeys = map[string]bool{"customer": true, "accountNumber": true, "number": true, "refundAccount": true,
	"phoneNumber": true, "email": true, "cashReceipt": true}

// scrubJSON은 이름이 keys에 있는 칸을 어느 깊이에 있든 지운다. 풀 수 없으면 원본을 버린다(저장하지 않는 쪽이 안전하다)
func scrubJSON(raw []byte, keys map[string]bool) []byte {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, sub := range t {
				if keys[k] {
					delete(t, k)
					continue
				}
				walk(sub)
			}
		case []any:
			for _, sub := range t {
				walk(sub)
			}
		}
	}
	walk(v)
	out, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return out
}

// ParseWebhook은 Standard Webhooks 서명(webhook-id, webhook-timestamp, webhook-signature)을 보고 결제 번호를 꺼낸다.
// 구버전(2024-01-01) 본문 {payment_id, status}도 받는다
func (p *PortOne) ParseWebhook(h http.Header, body []byte) (PaymentHint, error) {
	id := h.Get("webhook-id")
	if p.badSecret && len(p.keys) == 0 {
		return PaymentHint{}, fmt.Errorf("%w: portone webhook secret is not base64", ErrBadSignature) // 설정이 틀렸다고 검증을 끄지 않는다
	}
	if len(p.keys) > 0 {
		if err := p.checkSignature(id, h.Get("webhook-timestamp"), h.Get("webhook-signature"), body); err != nil {
			return PaymentHint{}, err
		}
	}
	var b struct {
		Type string `json:"type"`
		Data struct {
			PaymentID  string `json:"paymentId"`
			BillingKey string `json:"billingKey"`
		} `json:"data"`
		OldPaymentID string `json:"payment_id"`
		OldStatus    string `json:"status"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		return PaymentHint{}, fmt.Errorf("iap: portone webhook: %w", err)
	}
	dedup := id
	if dedup == "" {
		sum := sha256.Sum256(body)
		dedup = "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:])
	}
	pid, kind := b.Data.PaymentID, b.Type
	if pid == "" && b.OldPaymentID != "" {
		pid, kind = b.OldPaymentID, "legacy:"+b.OldStatus
	}
	return PaymentHint{ProviderKey: pid, OrderID: pid, DedupID: dedup, Kind: kind}, nil
}

func (p *PortOne) checkSignature(id, ts, sigs string, body []byte) error {
	if id == "" || ts == "" || sigs == "" {
		return ErrBadSignature
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return ErrBadSignature
	}
	if d := p.c.Now().Sub(time.Unix(sec, 0)); d > 5*time.Minute || d < -5*time.Minute {
		return ErrBadSignature
	}
	msg := []byte(id + "." + ts + ".")
	msg = append(msg, body...)
	for _, s := range strings.Fields(sigs) {
		ver, val, ok := strings.Cut(s, ",")
		if !ok || ver != "v1" {
			continue
		}
		got, err := base64.StdEncoding.DecodeString(val)
		if err != nil {
			continue
		}
		for _, k := range p.keys {
			m := hmac.New(sha256.New, k)
			m.Write(msg)
			if hmac.Equal(m.Sum(nil), got) {
				return nil
			}
		}
	}
	return ErrBadSignature
}
