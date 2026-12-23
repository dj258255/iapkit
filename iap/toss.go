package iap

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// RouteToss는 토스페이먼츠 경로다.
const RouteToss Route = "toss"

// TossConfig는 토스페이먼츠 설정이다.
type TossConfig struct {
	SecretKey string // 시크릿 키(test_sk… / live_sk…, 결제창형 test_gsk…). 로그에 남기지 않는다
	BaseURL   string // 비면 https://api.tosspayments.com. 시험이 가짜 서버로 바꾼다
	// WebhookKeys는 웹훅 서명(tosspayments-webhook-signature)을 확인할 키다. 바꾸는 동안 둘을 준다.
	// 비면 서명을 보지 않는다: 키트는 알림 본문을 믿지 않고 조회 API로 다시 읽으므로 서명이 없어도 위조 본문으로 지급할 수 없다
	WebhookKeys [][]byte
	Client      *http.Client // 비면 제한 시간 65초
	Now         func() time.Time
}

// Toss는 토스페이먼츠 결제 API 클라이언트다(일반 결제: 승인, 조회, 취소, 웹훅).
type Toss struct {
	c    TossConfig
	auth string
	env  Env
}

func NewToss(c TossConfig) *Toss {
	if c.BaseURL == "" {
		c.BaseURL = "https://api.tosspayments.com"
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Client == nil {
		// 자동결제 승인 · 정산 조회는 60초까지 걸릴 수 있다(토스 문서). 끊기면 결과 모름으로 두고 멱등 키 · 조회로 닫는다
		c.Client = &http.Client{Timeout: 65 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	// 시크릿 키 뒤에 콜론을 붙여 base64(토스 문서). 키 앞의 BOM·공백은 지운다(77u/로 시작하는 인증 오류를 막는다)
	key := strings.TrimSpace(strings.TrimPrefix(c.SecretKey, "\ufeff"))
	env := EnvProduction
	if strings.HasPrefix(key, "test_") {
		env = EnvSandbox
	}
	return &Toss{c: c, auth: "Basic " + base64.StdEncoding.EncodeToString([]byte(key+":")), env: env}
}

func (t *Toss) Route() Route { return RouteToss }
func (t *Toss) Env() Env     { return t.env }

// 토스 결제 객체 중 쓰는 칸. 금액은 json.Number로 받아 실수를 거치지 않는다
type tossPayment struct {
	PaymentKey     string      `json:"paymentKey"`
	OrderID        string      `json:"orderId"`
	Status         string      `json:"status"`
	Method         *string     `json:"method"`
	TotalAmount    json.Number `json:"totalAmount"`
	BalanceAmount  json.Number `json:"balanceAmount"`
	Currency       string      `json:"currency"`
	Country        string      `json:"country"`
	ApprovedAt     *string     `json:"approvedAt"`
	Secret         *string     `json:"secret"`
	VirtualAccount *struct {
		DueDate string `json:"dueDate"`
	} `json:"virtualAccount"`
	Cancels []struct {
		CancelAmount   json.Number `json:"cancelAmount"`
		CancelReason   string      `json:"cancelReason"`
		CanceledAt     string      `json:"canceledAt"`
		TransactionKey string      `json:"transactionKey"`
		CancelStatus   string      `json:"cancelStatus"`
	} `json:"cancels"`
	Failure *struct {
		Code string `json:"code"`
	} `json:"failure"`
}

var tossStates = map[string]PayState{
	"READY": PayPending, "IN_PROGRESS": PayPending, "WAITING_FOR_DEPOSIT": PayWaitingDeposit, "DONE": PayPaid,
	"PARTIAL_CANCELED": PayPartialCanceled, "CANCELED": PayCanceled, "ABORTED": PayFailed, "EXPIRED": PayExpired,
}

// 가상 계좌 입금 기한은 시간대 없이 온다(yyyy-MM-dd'T'HH:mm:ss). 토스는 한국 시간이다
var kst = time.FixedZone("KST", 9*60*60)

func (p tossPayment) payment(raw []byte) (Payment, error) {
	st, ok := tossStates[p.Status]
	if !ok {
		return Payment{}, fmt.Errorf("iap: toss unknown status %q", p.Status)
	}
	cur := p.Currency
	if cur == "" {
		cur = "KRW"
	}
	out := Payment{Route: RouteToss, ProviderKey: p.PaymentKey, OrderID: p.OrderID, State: st, ProviderState: p.Status,
		Currency: cur, Country: strings.ToUpper(p.Country), Raw: tossScrub(raw)}
	var err error
	if out.Amount, err = MinorFrom(p.TotalAmount.String(), cur); err != nil {
		return Payment{}, err
	}
	if p.BalanceAmount != "" {
		if out.Balance, err = MinorFrom(p.BalanceAmount.String(), cur); err != nil {
			return Payment{}, err
		}
	}
	if p.Method != nil {
		out.Method = *p.Method
	}
	if p.ApprovedAt != nil && *p.ApprovedAt != "" {
		if out.ApprovedAt, err = time.Parse(time.RFC3339, *p.ApprovedAt); err != nil {
			return Payment{}, fmt.Errorf("iap: toss approvedAt: %w", err)
		}
	}
	if p.Secret != nil {
		out.DepositSecret = *p.Secret
	}
	if p.VirtualAccount != nil && p.VirtualAccount.DueDate != "" {
		if out.DepositDue, err = time.ParseInLocation("2006-01-02T15:04:05", p.VirtualAccount.DueDate, kst); err != nil {
			if out.DepositDue, err = time.Parse(time.RFC3339, p.VirtualAccount.DueDate); err != nil {
				return Payment{}, fmt.Errorf("iap: toss dueDate: %w", err)
			}
		}
	}
	for _, c := range p.Cancels {
		if c.CancelStatus != "" && c.CancelStatus != "DONE" {
			continue // 끝나지 않은 취소(해외 간편결제의 비동기 취소)는 세지 않는다
		}
		amt, err := MinorFrom(c.CancelAmount.String(), cur)
		if err != nil {
			return Payment{}, err
		}
		at, _ := time.Parse(time.RFC3339, c.CanceledAt)
		out.Cancels = append(out.Cancels, PayCancel{Key: c.TransactionKey, Amount: amt, Reason: c.CancelReason, At: at})
	}
	if p.Failure != nil {
		out.FailCode = p.Failure.Code
	}
	return out, nil
}

// tossScrub은 저장할 원본에서 비밀 값과 결제 수단 식별자를 지운다. 풀 수 없으면 원본을 버린다(저장하지 않는 쪽이 안전하다)
func tossScrub(raw []byte) []byte {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	delete(m, "secret")
	for _, k := range []string{"virtualAccount", "card", "transfer", "mobilePhone"} {
		if sub, ok := m[k].(map[string]any); ok {
			for _, f := range []string{"accountNumber", "number", "customerMobilePhone", "refundReceiveAccount"} {
				delete(sub, f)
			}
		}
	}
	delete(m, "refundReceiveAccount")
	out, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return out
}

// tossUnknown은 "다시 부르거나 조회로 확인"할 오류 코드다. 나머지 4xx는 다시 해도 같은 거절이다
var tossUnknown = map[string]bool{
	"IDEMPOTENT_REQUEST_PROCESSING": true, // 같은 멱등 키가 처리 중(409)
	"ALREADY_PROCESSED_PAYMENT":     true, // 이미 승인됨: 조회로 상태를 읽는다
	"ALREADY_PROCESSING_REQUEST":    true,
	"PROVIDER_ERROR":                true, // 일시적인 오류
	// 우리 설정 실수(키). 결제는 일어나지 않았지만 고칠 때까지 같은 답이다. 실패로 닫지 않고 경보로 알린다
	"INVALID_API_KEY": true, "UNAUTHORIZED_KEY": true, "INCORRECT_BASIC_AUTH_FORMAT": true,
}

func (t *Toss) call(ctx context.Context, method, path string, body any, idem string) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", t.auth)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idem != "" {
		if len(idem) > 300 {
			return nil, fmt.Errorf("iap: idempotency key longer than 300")
		}
		req.Header.Set("Idempotency-Key", idem)
	}
	res, err := t.c.Client.Do(req)
	if err != nil {
		// 보냈는지 모른다(연결 끊김, 시간 초과). 주소에 빌링키가 들어갈 수 있어 오류 문장에 주소를 싣지 않는다
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("%w: toss %s %s: %v", ErrPaymentUnknown, method, tossLogPath(path), err)
	}
	defer res.Body.Close()
	limit := int64(1 << 20)
	if strings.HasPrefix(path, "/v1/settlements?") {
		limit = 32 << 20 // 한 쪽에 5000건까지 온다
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("%w: toss read: %v", ErrPaymentUnknown, err)
	}
	if res.StatusCode/100 == 2 {
		return data, nil
	}
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(data, &e)
	switch {
	case res.StatusCode == http.StatusNotFound && (e.Code == "NOT_FOUND_PAYMENT" || e.Code == "NOT_FOUND"):
		return nil, fmt.Errorf("%w: toss %s", ErrNotFound, e.Code)
	case res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || tossUnknown[e.Code] || e.Code == "":
		return nil, fmt.Errorf("%w: toss %d %s: %s", ErrPaymentUnknown, res.StatusCode, e.Code, e.Message)
	}
	return nil, &PaymentError{Status: res.StatusCode, Code: e.Code, Message: e.Message, Final: true}
}

// tossLogPath는 로그·오류 문장에 쓸 경로다. 빌링키가 든 경로(/v1/billing/{billingKey})는 키를 지운다
func tossLogPath(path string) string {
	if rest, ok := strings.CutPrefix(path, "/v1/billing/"); ok && !strings.HasPrefix(rest, "authorizations/") {
		return "/v1/billing/{billingKey}"
	}
	return path
}

func (t *Toss) decode(data []byte) (Payment, error) {
	var p tossPayment
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		return Payment{}, fmt.Errorf("%w: toss payment body: %v", ErrPaymentUnknown, err)
	}
	return p.payment(data)
}

func (t *Toss) Confirm(ctx context.Context, r ConfirmRequest) (Payment, error) {
	if r.ProviderKey == "" {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "paymentKey가 없다", Final: true}
	}
	amt, err := MajorString(r.Amount, r.Currency)
	if err != nil {
		return Payment{}, err
	}
	data, err := t.call(ctx, http.MethodPost, "/v1/payments/confirm",
		map[string]any{"paymentKey": r.ProviderKey, "orderId": r.OrderID, "amount": json.Number(amt)}, r.IdempotencyKey)
	if err != nil {
		return Payment{}, err
	}
	return t.decode(data)
}

func (t *Toss) Get(ctx context.Context, key string) (Payment, error) {
	if key == "" {
		return Payment{}, fmt.Errorf("%w: empty payment key", ErrNotFound)
	}
	data, err := t.call(ctx, http.MethodGet, "/v1/payments/"+url.PathEscape(key), nil, "")
	if err != nil {
		return Payment{}, err
	}
	return t.decode(data)
}

// 토스 결제창(SDK v2 requestPayment)의 method 값
var tossMethods = map[string]string{MethodCard: "CARD", MethodTransfer: "TRANSFER", MethodVirtualAccount: "VIRTUAL_ACCOUNT", MethodMobile: "MOBILE_PHONE"}

// Prepare는 토스를 부르지 않는다. 결제창은 앱이 SDK로 주문 번호·금액을 넘겨 연다. 수단을 지정했으면 SDK에 넘길 method 값만 준다
func (t *Toss) Prepare(_ context.Context, r CheckoutRequest) (Checkout, error) {
	out := Checkout{Params: map[string]string{}}
	if r.Method != "" {
		m, ok := tossMethods[r.Method]
		if !ok {
			return Checkout{}, fmt.Errorf("%w: toss %s", ErrUnsupportedMethod, r.Method)
		}
		out.Params["method"] = m
	}
	return out, nil
}

// GetByOrder는 주문 번호로 조회한다. 결제창형 키(test_gsk, live_gsk)로는 토스가 이 조회를 받지 않는다
func (t *Toss) GetByOrder(ctx context.Context, orderID string) (Payment, error) {
	data, err := t.call(ctx, http.MethodGet, "/v1/payments/orders/"+url.PathEscape(orderID), nil, "")
	if err != nil {
		return Payment{}, err
	}
	return t.decode(data)
}

func (t *Toss) Cancel(ctx context.Context, r CancelRequest) (Payment, error) {
	// 음수는 거절한다. 0만 "남은 금액 전부"다(음수를 0처럼 다루면 일부 취소가 전액 취소가 된다)
	if r.Amount < 0 {
		return Payment{}, fmt.Errorf("iap: negative cancel amount %d", r.Amount)
	}
	body := map[string]any{"cancelReason": r.Reason}
	if r.Amount > 0 {
		amt, err := MajorString(r.Amount, r.Currency)
		if err != nil {
			return Payment{}, err
		}
		body["cancelAmount"] = json.Number(amt)
	}
	data, err := t.call(ctx, http.MethodPost, "/v1/payments/"+url.PathEscape(r.ProviderKey)+"/cancel", body, r.IdempotencyKey)
	if err != nil {
		return Payment{}, err
	}
	return t.decode(data)
}

// ParseWebhook은 PAYMENT_STATUS_CHANGED(본문 data가 결제 객체)와 DEPOSIT_CALLBACK(가상 계좌 입금)을 읽는다.
// 다른 종류는 Kind만 채워 돌려준다(키트는 모르는 알림을 무시한다).
// 중복 거르기: 이 알림에는 이벤트 ID가 없고 transmission-id는 보낼 때마다 바뀌어 쓸 수 없다. 본문 해시를 쓴다
func (t *Toss) ParseWebhook(h http.Header, body []byte) (PaymentHint, error) {
	if len(t.c.WebhookKeys) > 0 {
		if err := t.checkSignature(h, body); err != nil {
			return PaymentHint{}, err
		}
	}
	var msg struct {
		EventType string `json:"eventType"`
		Data      *struct {
			PaymentKey string `json:"paymentKey"`
			OrderID    string `json:"orderId"`
		} `json:"data"`
		// DEPOSIT_CALLBACK은 결제 객체 없이 이 칸들만 온다
		Secret  string `json:"secret"`
		Status  string `json:"status"`
		OrderID string `json:"orderId"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return PaymentHint{}, fmt.Errorf("%w: %v", ErrBadNotice, err)
	}
	sum := sha256.Sum256(body)
	hint := PaymentHint{DedupID: "sha256:" + hex.EncodeToString(sum[:]), Kind: msg.EventType}
	switch {
	case msg.EventType == "PAYMENT_STATUS_CHANGED":
		if msg.Data == nil || msg.Data.PaymentKey == "" {
			return PaymentHint{}, fmt.Errorf("%w: no data.paymentKey", ErrBadNotice)
		}
		hint.ProviderKey, hint.OrderID = msg.Data.PaymentKey, msg.Data.OrderID
	case msg.EventType == "" && msg.Secret != "" && msg.OrderID != "":
		hint.Kind, hint.OrderID, hint.DepositSecret = "DEPOSIT_CALLBACK", msg.OrderID, msg.Secret
	case msg.EventType == "":
		return PaymentHint{}, fmt.Errorf("%w: no eventType", ErrBadNotice)
	}
	return hint, nil
}

// checkSignature: HMAC-SHA256(본문 + ":" + transmission-time), 값은 "v1:<base64>"를 쉼표로 여럿. 시각 차는 5분까지
func (t *Toss) checkSignature(h http.Header, body []byte) error {
	sig, at := h.Get("tosspayments-webhook-signature"), h.Get("tosspayments-webhook-transmission-time")
	if sig == "" || at == "" {
		return ErrBadSignature
	}
	sent, err := parseTossTime(at)
	if err != nil {
		return ErrBadSignature
	}
	if d := t.c.Now().Sub(sent); d > 5*time.Minute || d < -5*time.Minute {
		return ErrBadSignature
	}
	msg := append(append(append([]byte{}, body...), ':'), at...)
	for _, part := range strings.Split(sig, ",") {
		v, ok := strings.CutPrefix(strings.TrimSpace(part), "v1:")
		if !ok {
			continue
		}
		got, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			continue
		}
		for _, k := range t.c.WebhookKeys {
			m := hmac.New(sha256.New, k)
			m.Write(msg)
			if hmac.Equal(m.Sum(nil), got) {
				return nil
			}
		}
	}
	return ErrBadSignature
}

// 토스 웹훅 시각은 문서마다 모양이 조금 다르다(초 이하 자릿수, 시간대 유무). 시간대가 없으면 한국 시간으로 본다
func parseTossTime(s string) (time.Time, error) {
	for _, f := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
		loc := time.UTC
		if !strings.ContainsAny(s[min(len(s), 19):], "Z+-") {
			loc = kst
		}
		if t, err := time.ParseInLocation(f, s, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("bad time")
}
