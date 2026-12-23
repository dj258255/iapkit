package iap

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// PayPal Orders v2(https://developer.paypal.com/docs/api/orders/v2/) 한 번 결제.
//   - checkout 때 주문을 만든다(Prepare). 결제 키는 PayPal 주문 ID다. 앱은 승인 주소(payer-action)로 보낸다
//   - 결제자가 승인하면 우리가 capture해야 돈이 나간다. 앱이 돌아오지 못해도 웹훅·대조가 NeedsConfirm을 보고 capture한다
//   - capture·환불에는 PayPal-Request-Id(멱등)를 단다. intent=CAPTURE 주문은 capture가 한 번뿐이다
//   - 웹훅은 PayPal 검증 API(verify-webhook-signature)로 확인한다. 상태는 조회로 확정한다
//   - 금액은 10진 글자다(MajorString). KRW는 PayPal이 받지 않는다

const RoutePayPal Route = "paypal"

type PayPalConfig struct {
	ClientID     string
	ClientSecret string
	Sandbox      bool
	// ReturnURL, CancelURL은 승인 화면이 돌아올 주소다. {ORDER_ID}는 우리 주문 번호로 바꾼다(PayPal은 token=<PayPal 주문 ID>를 붙인다)
	ReturnURL string
	CancelURL string
	BrandName string
	// WebhookID는 개발자 화면에 등록한 웹훅 ID다. 비면 웹훅 검증을 하지 않는다(본문을 믿지 않고 조회한다)
	WebhookID string
	BaseURL   string // 기본: Sandbox면 https://api-m.sandbox.paypal.com, 아니면 https://api-m.paypal.com
	Client    *http.Client
	Now       func() time.Time
}

type PayPal struct {
	c     PayPalConfig
	mu    sync.Mutex
	token string
	until time.Time
}

func NewPayPal(c PayPalConfig) *PayPal {
	c.ClientID, c.ClientSecret = strings.TrimSpace(c.ClientID), strings.TrimSpace(c.ClientSecret)
	if c.BaseURL == "" {
		c.BaseURL = "https://api-m.paypal.com"
		if c.Sandbox {
			c.BaseURL = "https://api-m.sandbox.paypal.com"
		}
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 20 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &PayPal{c: c}
}

func (p *PayPal) Route() Route { return RoutePayPal }
func (p *PayPal) Env() Env {
	if p.c.Sandbox {
		return EnvSandbox
	}
	return EnvProduction
}

// PayPal이 결제 통화로 받는 것(KRW 없음). 우리 통화 표(CurrencyExp)와 겹치는 것만 둔다
var paypalCurrencies = map[string]bool{"USD": true, "EUR": true, "GBP": true, "JPY": true}

func (p *PayPal) Prepare(ctx context.Context, r CheckoutRequest) (Checkout, error) {
	if p.c.ReturnURL == "" || p.c.CancelURL == "" {
		return Checkout{}, errors.New("iap: paypal ReturnURL·CancelURL이 없다")
	}
	cur := strings.ToUpper(r.Currency)
	if !paypalCurrencies[cur] {
		return Checkout{}, fmt.Errorf("iap: paypal does not take %s", cur)
	}
	value, err := MajorString(r.Amount, cur)
	if err != nil {
		return Checkout{}, err
	}
	exp := map[string]any{"user_action": "PAY_NOW", "shipping_preference": "NO_SHIPPING",
		"return_url": strings.ReplaceAll(p.c.ReturnURL, "{ORDER_ID}", url.QueryEscape(r.OrderID)),
		"cancel_url": strings.ReplaceAll(p.c.CancelURL, "{ORDER_ID}", url.QueryEscape(r.OrderID))}
	if p.c.BrandName != "" {
		exp["brand_name"] = p.c.BrandName
	}
	switch r.Method {
	case "":
	case MethodCard:
		exp["landing_page"] = "GUEST_CHECKOUT" // PayPal 계정 없이 카드로
	default:
		return Checkout{}, fmt.Errorf("%w: paypal %s", ErrUnsupportedMethod, r.Method)
	}
	name := r.OrderName
	if name == "" {
		name = r.ProductID
	}
	if len(name) > 127 {
		name = name[:127]
	}
	body := map[string]any{
		"intent": "CAPTURE",
		"purchase_units": []any{map[string]any{"reference_id": r.OrderID, "custom_id": r.OrderID, "description": name,
			"amount": map[string]string{"currency_code": cur, "value": value}}},
		"payment_source": map[string]any{"paypal": map[string]any{"experience_context": exp}},
	}
	data, err := p.call(ctx, http.MethodPost, "/v2/checkout/orders", body, "checkout:"+r.OrderID)
	if err != nil {
		return Checkout{}, err
	}
	var out struct {
		ID    string `json:"id"`
		Links []struct {
			Href string `json:"href"`
			Rel  string `json:"rel"`
		} `json:"links"`
	}
	if err = json.Unmarshal(data, &out); err != nil || out.ID == "" {
		return Checkout{}, fmt.Errorf("%w: paypal order reply", ErrPaymentUnknown)
	}
	c := Checkout{ProviderKey: out.ID}
	for _, l := range out.Links {
		if l.Rel == "payer-action" || (l.Rel == "approve" && c.URL == "") {
			c.URL = l.Href
		}
	}
	if c.URL == "" {
		return Checkout{}, fmt.Errorf("%w: paypal order without approve link", ErrPaymentUnknown)
	}
	return c, nil
}

// Confirm은 결제자가 승인한 주문을 capture한다. 승인 전이면 capture하지 않고 지금 상태(대기)를 준다
func (p *PayPal) Confirm(ctx context.Context, r ConfirmRequest) (Payment, error) {
	if r.ProviderKey == "" {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "PayPal 주문 ID가 없다", Final: true}
	}
	cur, err := p.Get(ctx, r.ProviderKey)
	if err != nil || cur.ProviderState != "APPROVED" {
		return cur, err
	}
	data, err := p.call(ctx, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(r.ProviderKey)+"/capture", map[string]any{}, r.IdempotencyKey)
	if err != nil {
		var pe *PaymentError
		if errors.As(err, &pe) && pe.Code == "ORDER_ALREADY_CAPTURED" {
			return p.Get(ctx, r.ProviderKey)
		}
		return Payment{}, err
	}
	return paypalDecode(data)
}

// Get은 PayPal 주문 ID로 조회한다. "capture:<ID>"를 주면 그 capture의 주문을 찾아 조회한다(환불·분쟁 웹훅)
func (p *PayPal) Get(ctx context.Context, key string) (Payment, error) {
	if id, ok := strings.CutPrefix(key, "capture:"); ok {
		data, err := p.call(ctx, http.MethodGet, "/v2/payments/captures/"+url.PathEscape(id), nil, "")
		if err != nil {
			return Payment{}, err
		}
		var c struct {
			Supplementary struct {
				Related struct {
					OrderID string `json:"order_id"`
				} `json:"related_ids"`
			} `json:"supplementary_data"`
		}
		if err = json.Unmarshal(data, &c); err != nil || c.Supplementary.Related.OrderID == "" {
			return Payment{}, fmt.Errorf("%w: paypal capture %s without order", ErrNotFound, id)
		}
		key = c.Supplementary.Related.OrderID
	}
	data, err := p.call(ctx, http.MethodGet, "/v2/checkout/orders/"+url.PathEscape(key), nil, "")
	if err != nil {
		return Payment{}, err
	}
	return paypalDecode(data)
}

// Cancel은 capture를 환불한다(금액 0이면 남은 전액)
func (p *PayPal) Cancel(ctx context.Context, r CancelRequest) (Payment, error) {
	if r.Amount < 0 {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "음수 취소 금액", Final: true}
	}
	cur, err := p.Get(ctx, r.ProviderKey)
	if err != nil {
		return Payment{}, err
	}
	capID := paypalCaptureID(cur.Raw)
	if capID == "" {
		return Payment{}, &PaymentError{Status: 400, Code: "NOT_CAPTURED", Message: "capture가 없는 주문", Final: true}
	}
	body := map[string]any{}
	if r.Amount > 0 {
		value, err := MajorString(r.Amount, cur.Currency)
		if err != nil {
			return Payment{}, err
		}
		body["amount"] = map[string]string{"currency_code": cur.Currency, "value": value}
	}
	if r.Reason != "" {
		reason := r.Reason
		if len(reason) > 255 {
			reason = reason[:255]
		}
		body["note_to_payer"] = reason
	}
	if _, err = p.call(ctx, http.MethodPost, "/v2/payments/captures/"+url.PathEscape(capID)+"/refund", body, r.IdempotencyKey); err != nil {
		var pe *PaymentError
		if errors.As(err, &pe) && pe.Code == "CAPTURE_FULLY_REFUNDED" {
			return p.Get(ctx, r.ProviderKey)
		}
		return Payment{}, err
	}
	return p.Get(ctx, r.ProviderKey)
}

func paypalCaptureID(raw []byte) string {
	var o paypalOrder
	if json.Unmarshal(raw, &o) != nil || len(o.PurchaseUnits) == 0 || len(o.PurchaseUnits[0].Payments.Captures) == 0 {
		return ""
	}
	return o.PurchaseUnits[0].Payments.Captures[0].ID
}

// auth는 access token을 준다. 만료 1분 전에 새로 받는다
func (p *PayPal) auth(ctx context.Context, force bool) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !force && p.token != "" && p.c.Now().Before(p.until) {
		return p.token, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.c.BaseURL+"/v1/oauth2/token", strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(p.c.ClientID+":"+p.c.ClientSecret)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := p.c.Client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: paypal token: %v", ErrPaymentUnknown, err)
	}
	defer res.Body.Close()
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&t) != nil || t.AccessToken == "" {
		// 키가 틀렸어도 결과 모름으로 둔다(우리 설정 실수라 고칠 때까지 같은 답이다. 실패로 닫지 않는다)
		return "", fmt.Errorf("%w: paypal token status %d", ErrPaymentUnknown, res.StatusCode)
	}
	p.token, p.until = t.AccessToken, p.c.Now().Add(time.Duration(t.ExpiresIn)*time.Second-time.Minute)
	return p.token, nil
}

func (p *PayPal) call(ctx context.Context, method, path string, body any, reqID string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		tok, err := p.auth(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		var rd io.Reader
		if body != nil {
			b, ok := body.([]byte) // 이미 만든 JSON은 그대로 보낸다
			if !ok {
				var err error
				if b, err = json.Marshal(body); err != nil {
					return nil, err
				}
			}
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, p.c.BaseURL+path, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Prefer", "return=representation")
		}
		if reqID != "" && method == http.MethodPost {
			req.Header.Set("PayPal-Request-Id", reqID)
		}
		res, err := p.c.Client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%w: paypal %s %s: %v", ErrPaymentUnknown, method, path, err)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 2<<20))
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%w: paypal read: %v", ErrPaymentUnknown, err)
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			continue // 토큰이 끝났다: 새로 받아 한 번 더(401은 처리 전에 거절된 것이다)
		}
		if res.StatusCode/100 == 2 {
			return data, nil
		}
		var e struct {
			Name    string `json:"name"`
			Message string `json:"message"`
			Details []struct {
				Issue string `json:"issue"`
			} `json:"details"`
		}
		_ = json.Unmarshal(data, &e)
		code := e.Name
		if len(e.Details) > 0 && e.Details[0].Issue != "" {
			code = e.Details[0].Issue
		}
		switch {
		case res.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("%w: paypal %s", ErrNotFound, code)
		case res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusConflict ||
			res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
			// 5xx·시간 초과면 capture가 일어났을 수 있다(PayPal 문서). 같은 Request-Id로 다시 부르거나 조회한다
			return nil, fmt.Errorf("%w: paypal %d %s: %s", ErrPaymentUnknown, res.StatusCode, code, e.Message)
		}
		return nil, &PaymentError{Status: res.StatusCode, Code: code, Message: e.Message, Final: true}
	}
}

type paypalMoney struct {
	CurrencyCode string `json:"currency_code"`
	Value        string `json:"value"`
}

type paypalOrder struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	PurchaseUnits []struct {
		ReferenceID string      `json:"reference_id"`
		CustomID    string      `json:"custom_id"`
		Amount      paypalMoney `json:"amount"`
		Payments    struct {
			Captures []struct {
				ID            string      `json:"id"`
				Status        string      `json:"status"`
				Amount        paypalMoney `json:"amount"`
				CreateTime    string      `json:"create_time"`
				StatusDetails *struct {
					Reason string `json:"reason"`
				} `json:"status_details"`
			} `json:"captures"`
			Refunds []struct {
				ID          string      `json:"id"`
				Status      string      `json:"status"`
				Amount      paypalMoney `json:"amount"`
				NoteToPayer string      `json:"note_to_payer"`
				CreateTime  string      `json:"create_time"`
			} `json:"refunds"`
		} `json:"payments"`
	} `json:"purchase_units"`
	Payer *struct {
		Address *struct {
			CountryCode string `json:"country_code"`
		} `json:"address"`
	} `json:"payer"`
	PaymentSource map[string]json.RawMessage `json:"payment_source"`
}

func paypalDecode(raw []byte) (Payment, error) {
	var o paypalOrder
	if err := json.Unmarshal(raw, &o); err != nil {
		return Payment{}, fmt.Errorf("iap: paypal order: %w", err)
	}
	if len(o.PurchaseUnits) != 1 {
		return Payment{}, fmt.Errorf("iap: paypal order %s has %d purchase units", o.ID, len(o.PurchaseUnits))
	}
	pu := o.PurchaseUnits[0]
	out := Payment{Route: RoutePayPal, ProviderKey: o.ID, OrderID: pu.CustomID, ProviderState: o.Status,
		Currency: strings.ToUpper(pu.Amount.CurrencyCode), Raw: scrubJSON(raw, paypalSecretKeys)}
	if out.OrderID == "" {
		out.OrderID = pu.ReferenceID
	}
	var err error
	if out.Amount, err = MinorFrom(pu.Amount.Value, out.Currency); err != nil {
		return Payment{}, err
	}
	out.Balance = out.Amount
	if o.Payer != nil && o.Payer.Address != nil {
		out.Country = strings.ToUpper(o.Payer.Address.CountryCode)
	}
	for k := range o.PaymentSource {
		out.Method = k // paypal, card, venmo…
	}
	switch o.Status {
	case "CREATED", "SAVED", "PAYER_ACTION_REQUIRED":
		out.State = PayPending
	case "APPROVED":
		out.State, out.NeedsConfirm = PayPending, true
	case "VOIDED":
		out.State = PayExpired
	case "COMPLETED":
		if len(pu.Payments.Captures) == 0 {
			return Payment{}, fmt.Errorf("iap: paypal completed order %s without capture", o.ID)
		}
		c := pu.Payments.Captures[0]
		out.ProviderState = "COMPLETED/" + c.Status
		switch c.Status {
		case "COMPLETED", "PARTIALLY_REFUNDED", "REFUNDED":
			out.State = PayPaid
		case "PENDING":
			out.State = PayPending // 입금 전(eCheck, 검토). capture는 끝났으니 다시 부르지 않는다
		case "DECLINED", "FAILED":
			out.State = PayFailed
			if c.StatusDetails != nil {
				out.FailCode = c.StatusDetails.Reason
			}
		default:
			return Payment{}, fmt.Errorf("iap: paypal unknown capture status %q", c.Status)
		}
		out.ApprovedAt, _ = time.Parse(time.RFC3339, c.CreateTime)
	default:
		return Payment{}, fmt.Errorf("iap: paypal unknown order status %q", o.Status)
	}
	if out.State == PayPaid {
		for _, r := range pu.Payments.Refunds {
			if r.Status != "COMPLETED" {
				continue
			}
			amt, err := MinorFrom(r.Amount.Value, out.Currency)
			if err != nil {
				return Payment{}, err
			}
			at, _ := time.Parse(time.RFC3339, r.CreateTime)
			out.Cancels = append(out.Cancels, PayCancel{Key: r.ID, Amount: amt, Reason: r.NoteToPayer, At: at})
			out.Balance -= amt
		}
		// 환불 목록이 비었거나 모자라도 capture의 상태를 따른다. 환불된 결제를 지급하지 않는다
		captured := pu.Payments.Captures[0].Status
		if captured == "PARTIALLY_REFUNDED" && out.Balance == out.Amount {
			return Payment{}, fmt.Errorf("iap: paypal order %s partially refunded without a completed refund", o.ID)
		}
		if out.Balance <= 0 || captured == "REFUNDED" {
			out.Balance, out.State = 0, PayCanceled
		} else if out.Balance < out.Amount {
			out.State = PayPartialCanceled
		}
	}
	return out, nil
}

// 저장할 원본에서 지울 칸(결제자 이름·이메일·주소, 결제 수단 상세)
var paypalSecretKeys = map[string]bool{"payer": true, "payment_source": true, "shipping": true, "email_address": true, "phone": true}

// ParseWebhook은 PayPal 검증 API로 서명을 확인하고(WebhookID가 있을 때) 이벤트가 가리키는 주문을 꺼낸다
func (p *PayPal) ParseWebhook(h http.Header, body []byte) (PaymentHint, error) {
	if p.c.WebhookID != "" {
		if err := p.verify(h, body); err != nil {
			return PaymentHint{}, err
		}
	}
	var ev struct {
		ID           string `json:"id"`
		EventType    string `json:"event_type"`
		ResourceType string `json:"resource_type"`
		Resource     struct {
			ID            string `json:"id"`
			CustomID      string `json:"custom_id"`
			Supplementary struct {
				Related struct {
					OrderID string `json:"order_id"`
				} `json:"related_ids"`
			} `json:"supplementary_data"`
			Links []struct {
				Href string `json:"href"`
				Rel  string `json:"rel"`
			} `json:"links"`
			Disputed []struct {
				SellerTransactionID string `json:"seller_transaction_id"`
			} `json:"disputed_transactions"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(body, &ev); err != nil || ev.ID == "" {
		return PaymentHint{}, fmt.Errorf("iap: paypal webhook: %v", err)
	}
	hint := PaymentHint{DedupID: ev.ID, Kind: ev.EventType}
	res := ev.Resource
	switch {
	case ev.ResourceType == "checkout-order":
		hint.ProviderKey = res.ID
	case ev.ResourceType == "capture":
		hint.ProviderKey, hint.OrderID = res.Supplementary.Related.OrderID, res.CustomID
		if hint.ProviderKey == "" {
			hint.ProviderKey = "capture:" + res.ID
		}
	case ev.ResourceType == "refund":
		for _, l := range res.Links {
			if l.Rel == "up" {
				if i := strings.LastIndex(l.Href, "/captures/"); i >= 0 {
					hint.ProviderKey = "capture:" + l.Href[i+len("/captures/"):]
				}
			}
		}
	case len(res.Disputed) > 0 && res.Disputed[0].SellerTransactionID != "":
		hint.ProviderKey = "capture:" + res.Disputed[0].SellerTransactionID
	}
	return hint, nil
}

func (p *PayPal) verify(h http.Header, body []byte) error {
	req := map[string]any{
		"auth_algo": h.Get("PAYPAL-AUTH-ALGO"), "cert_url": h.Get("PAYPAL-CERT-URL"), "transmission_id": h.Get("PAYPAL-TRANSMISSION-ID"),
		"transmission_sig": h.Get("PAYPAL-TRANSMISSION-SIG"), "transmission_time": h.Get("PAYPAL-TRANSMISSION-TIME"),
		"webhook_id": p.c.WebhookID,
	}
	if req["transmission_id"] == "" || req["transmission_sig"] == "" {
		return ErrBadSignature
	}
	if !json.Valid(body) {
		return ErrBadSignature
	}
	// 이벤트는 받은 바이트 그대로 붙인다. json.Marshal을 거치면 공백과 <, >, &가 바뀌어 서명이 어긋날 수 있다
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	b = append(append(append(b[:len(b)-1], `,"webhook_event":`...), body...), '}')
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	data, err := p.call(ctx, http.MethodPost, "/v1/notifications/verify-webhook-signature", b, "")
	if err != nil {
		// 확인하지 못했다: 401로 답해 PayPal이 다시 보내게 한다(3일 동안 25번)
		return fmt.Errorf("%w: paypal verify unavailable: %v", ErrBadSignature, err)
	}
	var out struct {
		Status string `json:"verification_status"`
	}
	if json.Unmarshal(data, &out) != nil || out.Status != "SUCCESS" {
		return ErrBadSignature
	}
	return nil
}
