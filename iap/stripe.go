package iap

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

// Stripe Checkout(https://docs.stripe.com/api/checkout/sessions) 한 번 결제.
//   - checkout 때 Checkout Session을 만든다(Prepare). 결제 키는 세션 ID(cs_…)다. 앱은 세션 URL로 보낸다
//   - 결제는 Stripe 결제창 안에서 끝난다. 서버의 승인은 세션 조회다(payment_status=paid면 결제됨)
//   - 환불은 PaymentIntent로 한다(Idempotency-Key 지원)
//   - 웹훅 서명: Stripe-Signature t=…,v1=…(HMAC-SHA256, "t.본문"). 상태는 조회로 확정한다
//   - 금액은 최소 단위 정수다(KRW·JPY 0자리, USD 2자리). 3자리 통화(KWD, BHD)는 끝자리가 0이어야 한다(Stripe 규칙)

const RouteStripe Route = "stripe"

type StripeConfig struct {
	SecretKey string // sk_test_…/sk_live_… 또는 제한 키 rk_…
	// SuccessURL, CancelURL은 결제창이 돌아올 주소다. {ORDER_ID}는 주문 번호로, {CHECKOUT_SESSION_ID}는 Stripe가 세션 ID로 바꾼다
	SuccessURL string
	CancelURL  string
	// WebhookSecrets는 엔드포인트 서명 시크릿(whsec_…)이다. 바꾸는 동안 둘까지. 비면 서명을 보지 않는다(본문을 믿지 않고 조회한다)
	WebhookSecrets []string
	APIVersion     string // Stripe-Version 헤더(비면 계정 기본)
	BaseURL        string // 기본 https://api.stripe.com
	Client         *http.Client
	Now            func() time.Time
}

type Stripe struct{ c StripeConfig }

func NewStripe(c StripeConfig) *Stripe {
	c.SecretKey = strings.TrimSpace(strings.TrimPrefix(c.SecretKey, "\ufeff"))
	if c.BaseURL == "" {
		c.BaseURL = "https://api.stripe.com"
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 20 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &Stripe{c: c}
}

func (s *Stripe) Route() Route { return RouteStripe }
func (s *Stripe) Env() Env {
	if strings.Contains(s.c.SecretKey, "_test_") {
		return EnvSandbox
	}
	return EnvProduction
}

// Stripe 세션 기한은 만든 때부터 30분~24시간이다
const stripeMinSession = 31 * time.Minute

// Prepare는 Checkout Session을 만든다. 같은 주문은 같은 멱등 키라 다시 불러도 세션이 하나다
func (s *Stripe) Prepare(ctx context.Context, r CheckoutRequest) (Checkout, error) {
	if s.c.SuccessURL == "" || s.c.CancelURL == "" {
		return Checkout{}, errors.New("iap: stripe SuccessURL·CancelURL이 없다")
	}
	f := url.Values{}
	f.Set("client_reference_id", r.OrderID)
	f.Set("metadata[order_id]", r.OrderID)
	switch r.Period {
	case "":
		f.Set("mode", "payment")
		f.Set("payment_intent_data[metadata][order_id]", r.OrderID)
	case "month", "year":
		// 구독: Stripe가 주기마다 청구한다. 구독에도 주문 번호를 남겨 웹훅 · 조회에서 우리 주문으로 잇는다
		f.Set("mode", "subscription")
		f.Set("subscription_data[metadata][order_id]", r.OrderID)
		f.Set("metadata[plan_id]", r.PlanID)
		f.Set("subscription_data[metadata][plan_id]", r.PlanID)
		f.Set("line_items[0][price_data][recurring][interval]", r.Period)
	default:
		return Checkout{}, fmt.Errorf("iap: stripe period %q", r.Period)
	}
	f.Set("line_items[0][quantity]", "1")
	f.Set("line_items[0][price_data][currency]", strings.ToLower(r.Currency))
	f.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(r.Amount, 10))
	name := r.OrderName
	if name == "" {
		name = r.ProductID
	}
	f.Set("line_items[0][price_data][product_data][name]", name)
	f.Set("success_url", strings.ReplaceAll(s.c.SuccessURL, "{ORDER_ID}", url.QueryEscape(r.OrderID)))
	f.Set("cancel_url", strings.ReplaceAll(s.c.CancelURL, "{ORDER_ID}", url.QueryEscape(r.OrderID)))
	switch r.Method {
	case "":
	case MethodCard:
		f.Set("payment_method_types[0]", "card")
	default:
		return Checkout{}, fmt.Errorf("%w: stripe %s", ErrUnsupportedMethod, r.Method)
	}
	exp := r.ExpiresAt
	if min := s.c.Now().Add(stripeMinSession); exp.Before(min) {
		exp = min
	}
	f.Set("expires_at", strconv.FormatInt(exp.Unix(), 10))
	data, err := s.call(ctx, http.MethodPost, "/v1/checkout/sessions", f, "checkout:"+r.OrderID)
	if err != nil {
		return Checkout{}, err
	}
	var out struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err = json.Unmarshal(data, &out); err != nil || out.ID == "" || out.URL == "" {
		return Checkout{}, fmt.Errorf("%w: stripe session reply", ErrPaymentUnknown)
	}
	c := Checkout{ProviderKey: out.ID, URL: out.URL}
	if out.ExpiresAt > 0 {
		c.ExpiresAt = time.Unix(out.ExpiresAt, 0)
	}
	return c, nil
}

// Confirm은 세션을 조회한다(Stripe Checkout은 결제창이 결제를 끝낸다)
func (s *Stripe) Confirm(ctx context.Context, r ConfirmRequest) (Payment, error) {
	if !strings.HasPrefix(r.ProviderKey, "cs_") {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "세션 ID가 아니다", Final: true}
	}
	return s.Get(ctx, r.ProviderKey)
}

const stripeExpand = "?expand[]=payment_intent&expand[]=payment_intent.latest_charge&expand[]=payment_intent.latest_charge.refunds"

// Get은 세션 ID(cs_…)로 조회한다. PaymentIntent ID(pi_…)를 주면 그 결제의 세션을 찾는다(웹훅의 charge·refund 이벤트)
func (s *Stripe) Get(ctx context.Context, key string) (Payment, error) {
	if strings.HasPrefix(key, "pi_") {
		data, err := s.call(ctx, http.MethodGet, "/v1/checkout/sessions?limit=1&payment_intent="+url.QueryEscape(key), nil, "")
		if err != nil {
			return Payment{}, err
		}
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err = json.Unmarshal(data, &list); err != nil {
			return Payment{}, fmt.Errorf("iap: stripe session list: %w", err)
		}
		if len(list.Data) == 0 {
			return Payment{}, fmt.Errorf("%w: stripe no session for %s", ErrNotFound, key)
		}
		key = list.Data[0].ID
	}
	data, err := s.call(ctx, http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(key)+stripeExpand, nil, "")
	if err != nil {
		return Payment{}, err
	}
	out, err := stripeDecode(data)
	if err != nil {
		return Payment{}, err
	}
	// 펼친 환불 목록은 최근 10건뿐이다. 더 있으면 전부 읽어 다시 센다
	var ss stripeSession
	if err = json.Unmarshal(data, &ss); err != nil {
		return Payment{}, fmt.Errorf("iap: stripe session: %w", err)
	}
	if ss.PaymentIntent != nil && ss.PaymentIntent.LatestCharge != nil {
		if ch := ss.PaymentIntent.LatestCharge; ch.Refunds != nil && ch.Refunds.HasMore && len(out.Cancels) > 0 {
			all, err := s.refundsOf(ctx, ch.ID)
			if err != nil {
				return Payment{}, err
			}
			out.Cancels, out.Balance, out.State = nil, out.Amount, PayPaid
			stripeApplyRefunds(&out, all)
		}
	}
	return out, nil
}

// refundsOf는 charge의 환불 전부다
func (s *Stripe) refundsOf(ctx context.Context, charge string) ([]stripeRefund, error) {
	var all []stripeRefund
	for {
		q := url.Values{"charge": {charge}, "limit": {"100"}}
		if len(all) > 0 {
			q.Set("starting_after", all[len(all)-1].ID)
		}
		data, err := s.call(ctx, http.MethodGet, "/v1/refunds?"+q.Encode(), nil, "")
		if err != nil {
			return nil, err
		}
		var page stripeRefunds
		if err = json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("iap: stripe refunds: %w", err)
		}
		all = append(all, page.Data...)
		if !page.HasMore || len(page.Data) == 0 {
			return all, nil
		}
	}
}

// Cancel은 PaymentIntent를 환불한다(금액 0이면 남은 전액). 사유는 metadata에 둔다(Stripe reason은 정해진 세 값뿐이다)
func (s *Stripe) Cancel(ctx context.Context, r CancelRequest) (Payment, error) {
	if r.Amount < 0 {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "음수 취소 금액", Final: true}
	}
	cur, err := s.Get(ctx, r.ProviderKey)
	if err != nil {
		return Payment{}, err
	}
	var sess struct {
		PaymentIntent struct {
			ID string `json:"id"`
		} `json:"payment_intent"`
	}
	if err = json.Unmarshal(cur.Raw, &sess); err != nil || sess.PaymentIntent.ID == "" {
		return Payment{}, &PaymentError{Status: 400, Code: "NOT_PAID", Message: "결제가 없는 세션", Final: true}
	}
	f := url.Values{}
	f.Set("payment_intent", sess.PaymentIntent.ID)
	if r.Amount > 0 {
		f.Set("amount", strconv.FormatInt(r.Amount, 10))
	}
	f.Set("metadata[order_id]", cur.OrderID)
	if r.Reason != "" {
		f.Set("metadata[reason]", r.Reason)
	}
	if _, err = s.call(ctx, http.MethodPost, "/v1/refunds", f, r.IdempotencyKey); err != nil {
		var pe *PaymentError
		if errors.As(err, &pe) && pe.Code == "charge_already_refunded" {
			return s.Get(ctx, r.ProviderKey)
		}
		return Payment{}, err
	}
	return s.Get(ctx, r.ProviderKey)
}

func (s *Stripe) call(ctx context.Context, method, path string, form url.Values, idem string) ([]byte, error) {
	var rd io.Reader
	if form != nil {
		rd = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, s.c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.c.SecretKey)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if s.c.APIVersion != "" {
		req.Header.Set("Stripe-Version", s.c.APIVersion)
	}
	if idem != "" && method == http.MethodPost {
		if len(idem) > 255 {
			return nil, errors.New("iap: idempotency key longer than 255")
		}
		req.Header.Set("Idempotency-Key", idem)
	}
	res, err := s.c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: stripe %s %s: %v", ErrPaymentUnknown, method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: stripe read: %v", ErrPaymentUnknown, err)
	}
	if res.StatusCode/100 == 2 {
		return data, nil
	}
	var e struct {
		Error struct {
			Type        string `json:"type"`
			Code        string `json:"code"`
			DeclineCode string `json:"decline_code"`
			Message     string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &e)
	code := e.Error.Code
	if code == "" {
		code = e.Error.Type
	}
	switch {
	case res.StatusCode == http.StatusNotFound || e.Error.Code == "resource_missing":
		return nil, fmt.Errorf("%w: stripe %s", ErrNotFound, code)
	case res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusConflict ||
		res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden || res.Header.Get("Stripe-Should-Retry") == "true":
		// 결과를 모른다(같은 멱등 키로 다시 부르거나 조회한다). 키·권한 오류는 우리 설정 실수라 실패로 닫지 않는다
		return nil, fmt.Errorf("%w: stripe %d %s: %s", ErrPaymentUnknown, res.StatusCode, code, e.Error.Message)
	}
	if e.Error.DeclineCode != "" {
		code += ":" + e.Error.DeclineCode
	}
	return nil, &PaymentError{Status: res.StatusCode, Code: code, Message: e.Error.Message, Final: true}
}

type stripeRefund struct {
	ID       string            `json:"id"`
	Amount   int64             `json:"amount"`
	Status   string            `json:"status"`
	Created  int64             `json:"created"`
	Metadata map[string]string `json:"metadata"`
}

type stripeRefunds struct {
	Data    []stripeRefund `json:"data"`
	HasMore bool           `json:"has_more"`
}

type stripeSession struct {
	ID                string            `json:"id"`
	Mode              string            `json:"mode"`
	Subscription      json.RawMessage   `json:"subscription"` // ID 글자 또는 펼친 객체
	Invoice           json.RawMessage   `json:"invoice"`
	Metadata          map[string]string `json:"metadata"`
	Status            string            `json:"status"`         // open, complete, expired
	PaymentStatus     string            `json:"payment_status"` // paid, unpaid, no_payment_required
	ClientReferenceID string            `json:"client_reference_id"`
	AmountTotal       int64             `json:"amount_total"`
	Currency          string            `json:"currency"`
	CustomerDetails   *struct {
		Address *struct {
			Country string `json:"country"`
		} `json:"address"`
	} `json:"customer_details"`
	PaymentIntent *struct {
		ID                 string   `json:"id"`
		Status             string   `json:"status"`
		PaymentMethodTypes []string `json:"payment_method_types"`
		LatestCharge       *struct {
			ID       string         `json:"id"`
			Created  int64          `json:"created"`
			Disputed bool           `json:"disputed"`
			Refunds  *stripeRefunds `json:"refunds"`
		} `json:"latest_charge"`
		LastPaymentError *struct {
			Code        string `json:"code"`
			DeclineCode string `json:"decline_code"`
		} `json:"last_payment_error"`
	} `json:"payment_intent"`
}

func stripeDecode(raw []byte) (Payment, error) {
	var ss stripeSession
	if err := json.Unmarshal(raw, &ss); err != nil {
		return Payment{}, fmt.Errorf("iap: stripe session: %w", err)
	}
	out := Payment{Route: RouteStripe, ProviderKey: ss.ID, OrderID: ss.ClientReferenceID, Amount: ss.AmountTotal,
		Currency: strings.ToUpper(ss.Currency), ProviderState: ss.Status + "/" + ss.PaymentStatus, Raw: scrubJSON(raw, stripeSecretKeys)}
	if ss.Mode == "subscription" {
		out.SubscriptionID, out.InvoiceID, out.PlanID = stripeRefID(ss.Subscription), stripeRefID(ss.Invoice), ss.Metadata["plan_id"]
	}
	if ss.CustomerDetails != nil && ss.CustomerDetails.Address != nil {
		out.Country = strings.ToUpper(ss.CustomerDetails.Address.Country)
	}
	switch {
	case ss.Status == "complete" && ss.PaymentStatus == "paid":
		out.State = PayPaid
	case ss.Status == "expired":
		out.State = PayExpired
	case ss.Status == "open" || ss.Status == "complete":
		out.State = PayPending // complete + unpaid: 지연 결제 수단이 처리 중이다
	default:
		return Payment{}, fmt.Errorf("iap: stripe unknown session status %q/%q", ss.Status, ss.PaymentStatus)
	}
	out.Balance = out.Amount
	if pi := ss.PaymentIntent; pi != nil {
		if len(pi.PaymentMethodTypes) > 0 {
			out.Method = pi.PaymentMethodTypes[0]
		}
		if pi.LastPaymentError != nil {
			out.FailCode = pi.LastPaymentError.Code
		}
		if ch := pi.LatestCharge; ch != nil && out.State == PayPaid {
			out.ApprovedAt = time.Unix(ch.Created, 0)
			if ch.Refunds != nil {
				stripeApplyRefunds(&out, ch.Refunds.Data)
			}
		}
	}
	return out, nil
}

// stripeApplyRefunds는 끝난 환불을 취소 기록으로 얹고 남은 금액과 상태를 정한다
func stripeApplyRefunds(out *Payment, refunds []stripeRefund) {
	for _, r := range refunds {
		if r.Status != "succeeded" {
			continue // 처리 중·실패한 환불은 세지 않는다
		}
		out.Cancels = append(out.Cancels, PayCancel{Key: r.ID, Amount: r.Amount, Reason: r.Metadata["reason"], At: time.Unix(r.Created, 0)})
		out.Balance -= r.Amount
	}
	if out.Balance <= 0 {
		out.Balance, out.State = 0, PayCanceled
	} else if out.Balance < out.Amount {
		out.State = PayPartialCanceled
	}
}

// stripeRefID는 ID 글자이거나 펼친 객체({"id": …})인 칸에서 ID를 꺼낸다
func stripeRefID(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return id
	}
	var o struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.ID
}

// GetSubscription은 구독과 최근 인보이스를 읽는다. 2025-03-31(basil) 앞뒤 모양을 둘 다 읽는다:
// 기간 끝은 구독(current_period_end, 옛 모양)이나 구독 항목(items.data[].current_period_end, basil)에 있다
func (s *Stripe) GetSubscription(ctx context.Context, id string) (ProviderSubscription, error) {
	if !strings.HasPrefix(id, "sub_") {
		return ProviderSubscription{}, fmt.Errorf("%w: stripe subscription %q", ErrNotFound, id)
	}
	data, err := s.call(ctx, http.MethodGet, "/v1/subscriptions/"+url.PathEscape(id)+"?expand[]=latest_invoice", nil, "")
	if err != nil {
		return ProviderSubscription{}, err
	}
	return stripeDecodeSub(data)
}

// SetAutoRenew는 기간 끝 해지 예약을 걸거나 푼다(cancel_at_period_end). 바로 끊지 않는다
func (s *Stripe) SetAutoRenew(ctx context.Context, id string, on bool) (ProviderSubscription, error) {
	if !strings.HasPrefix(id, "sub_") {
		return ProviderSubscription{}, fmt.Errorf("%w: stripe subscription %q", ErrNotFound, id)
	}
	f := url.Values{}
	f.Set("cancel_at_period_end", strconv.FormatBool(!on))
	f.Add("expand[]", "latest_invoice")
	data, err := s.call(ctx, http.MethodPost, "/v1/subscriptions/"+url.PathEscape(id), f, "")
	if err != nil {
		return ProviderSubscription{}, err
	}
	return stripeDecodeSub(data)
}

func stripeDecodeSub(raw []byte) (ProviderSubscription, error) {
	var v struct {
		ID                string            `json:"id"`
		Status            string            `json:"status"`
		CancelAtPeriodEnd bool              `json:"cancel_at_period_end"`
		CancelAt          *int64            `json:"cancel_at"`
		CurrentPeriodEnd  int64             `json:"current_period_end"`
		Metadata          map[string]string `json:"metadata"`
		Items             struct {
			Data []struct {
				CurrentPeriodEnd int64 `json:"current_period_end"`
			} `json:"data"`
		} `json:"items"`
		LatestInvoice json.RawMessage `json:"latest_invoice"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.ID == "" {
		return ProviderSubscription{}, fmt.Errorf("iap: stripe subscription: %v", err)
	}
	out := ProviderSubscription{ID: v.ID, OrderID: v.Metadata["order_id"], Status: v.Status}
	end := v.CurrentPeriodEnd
	for _, it := range v.Items.Data {
		end = max(end, it.CurrentPeriodEnd)
	}
	if end > 0 {
		out.PeriodEnd = time.Unix(end, 0)
	}
	switch v.Status {
	case "active", "trialing":
		out.Access = true
	case "past_due":
		out.Retrying = true
	case "canceled", "unpaid", "incomplete_expired":
		out.Ended = true
	case "incomplete", "paused":
		// 첫 결제 전이거나 멈춤. 이용하지 않고 끝나지도 않았다
	default:
		return ProviderSubscription{}, fmt.Errorf("iap: stripe unknown subscription status %q", v.Status)
	}
	// 기간 끝 해지 예약: cancel_at_period_end(옛 모양) 또는 cancel_at(2025-05-28부터 함께 쓰인다)
	out.AutoRenew = !out.Ended && !v.CancelAtPeriodEnd && v.CancelAt == nil
	var inv struct {
		ID                string `json:"id"`
		Status            string `json:"status"`
		AmountPaid        int64  `json:"amount_paid"`
		Currency          string `json:"currency"`
		StatusTransitions struct {
			PaidAt int64 `json:"paid_at"`
		} `json:"status_transitions"`
	}
	if json.Unmarshal(v.LatestInvoice, &inv) == nil && inv.ID != "" {
		out.Invoice = &ProviderInvoice{ID: inv.ID, Paid: inv.Status == "paid", Amount: inv.AmountPaid, Currency: strings.ToUpper(inv.Currency)}
		if inv.StatusTransitions.PaidAt > 0 {
			out.Invoice.PaidAt = time.Unix(inv.StatusTransitions.PaidAt, 0)
		}
	}
	return out, nil
}

// 저장할 원본에서 지울 칸(구매자 연락처·주소, 카드 정보, 클라이언트 시크릿)
var stripeSecretKeys = map[string]bool{"customer_details": true, "customer_email": true, "billing_details": true, "receipt_email": true,
	"shipping_details": true, "client_secret": true, "payment_method_details": true, "shipping": true}

// ParseWebhook은 Stripe-Signature를 보고 이벤트가 가리키는 세션(또는 PaymentIntent)을 꺼낸다
func (s *Stripe) ParseWebhook(h http.Header, body []byte) (PaymentHint, error) {
	if len(s.c.WebhookSecrets) > 0 {
		if err := s.checkSignature(h.Get("Stripe-Signature"), body); err != nil {
			return PaymentHint{}, err
		}
	}
	var ev struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object struct {
				Object            string          `json:"object"`
				ID                string          `json:"id"`
				ClientReferenceID string          `json:"client_reference_id"`
				PaymentIntent     any             `json:"payment_intent"`
				Mode              string          `json:"mode"`
				Subscription      json.RawMessage `json:"subscription"` // 인보이스(옛 모양) · 세션
				Parent            *struct {
					SubscriptionDetails *struct {
						Subscription json.RawMessage `json:"subscription"`
					} `json:"subscription_details"`
				} `json:"parent"` // 인보이스(basil)
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil || ev.ID == "" {
		return PaymentHint{}, fmt.Errorf("iap: stripe webhook: %v", err)
	}
	hint := PaymentHint{DedupID: ev.ID, Kind: ev.Type}
	o := ev.Data.Object
	switch o.Object {
	case "checkout.session":
		hint.ProviderKey, hint.OrderID = o.ID, o.ClientReferenceID
	case "subscription":
		hint.SubscriptionID = o.ID
	case "invoice":
		hint.SubscriptionID = stripeRefID(o.Subscription)
		if hint.SubscriptionID == "" && o.Parent != nil && o.Parent.SubscriptionDetails != nil {
			hint.SubscriptionID = stripeRefID(o.Parent.SubscriptionDetails.Subscription)
		}
	case "payment_intent":
		hint.ProviderKey = o.ID
	case "charge", "refund", "dispute":
		if pi, ok := o.PaymentIntent.(string); ok {
			hint.ProviderKey = pi
		}
	}
	return hint, nil
}

func (s *Stripe) checkSignature(header string, body []byte) error {
	var ts string
	var sigs [][]byte
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			if b, err := hex.DecodeString(v); err == nil {
				sigs = append(sigs, b)
			}
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return ErrBadSignature
	}
	if d := s.c.Now().Sub(time.Unix(sec, 0)); d > 5*time.Minute || d < -5*time.Minute {
		return ErrBadSignature
	}
	msg := append([]byte(ts+"."), body...)
	for _, secret := range s.c.WebhookSecrets {
		m := hmac.New(sha256.New, []byte(strings.TrimSpace(secret)))
		m.Write(msg)
		want := m.Sum(nil)
		for _, got := range sigs {
			if hmac.Equal(want, got) {
				return nil
			}
		}
	}
	return ErrBadSignature
}
