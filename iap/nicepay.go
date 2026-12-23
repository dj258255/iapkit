package iap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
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

// 나이스페이먼츠 Start API(v1 REST, https://github.com/nicepayments/nicepay-manual) 서버 승인 모델.
//   - 결제창(JS SDK AUTHNICE.requestPay)이 인증을 마치면 returnUrl로 tid·authToken·signature가 온다. 앱은 tid를 providerKey로,
//     authToken·signature·amount를 params로 넘긴다. 서버가 서명을 확인하고 POST /v1/payments/{tid}로 승인한다
//   - 성공은 HTTP 상태가 아니라 resultCode "0000"으로 본다
//   - 멱등 키가 없다. 결과를 모르면 tid(또는 주문 번호)로 조회한다. 취소는 취소 요청마다 고유한 orderId를 붙여 같은 취소가 두 번 나가지 않게 한다
//   - 웹훅 본문은 승인 응답과 같고 signature를 확인한다. 답은 200 text/html "OK"여야 한다
//   - 원화만 받는다(금액은 원 단위 정수)

const RouteNicePay Route = "nicepay"

type NicePayConfig struct {
	ClientKey string // 클라이언트 키(결제창 clientId)
	SecretKey string
	Sandbox   bool
	ReturnURL string // 결제창 인증 결과가 POST될 주소(앱이나 앱 서버의 페이지)
	BaseURL   string // 기본: Sandbox면 https://sandbox-api.nicepay.co.kr, 아니면 https://api.nicepay.co.kr
	Client    *http.Client
	Now       func() time.Time
}

type NicePay struct {
	c    NicePayConfig
	auth string
}

func NewNicePay(c NicePayConfig) *NicePay {
	c.ClientKey, c.SecretKey = strings.TrimSpace(c.ClientKey), strings.TrimSpace(c.SecretKey)
	if c.BaseURL == "" {
		c.BaseURL = "https://api.nicepay.co.kr"
		if c.Sandbox {
			c.BaseURL = "https://sandbox-api.nicepay.co.kr"
		}
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Client == nil {
		// 나이스 권장: 연결 5초, 읽기 30초
		c.Client = &http.Client{Timeout: 35 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &NicePay{c: c, auth: "Basic " + base64.StdEncoding.EncodeToString([]byte(c.ClientKey+":"+c.SecretKey))}
}

func (n *NicePay) Route() Route { return RouteNicePay }
func (n *NicePay) Env() Env {
	if n.c.Sandbox {
		return EnvSandbox
	}
	return EnvProduction
}

func (n *NicePay) WebhookAck() (string, string) { return "text/html;charset=utf-8", "OK" }

var niceMethods = map[string]string{MethodCard: "card", MethodTransfer: "bank", MethodVirtualAccount: "vbank", MethodMobile: "cellphone"}

// Prepare는 나이스를 부르지 않는다. 결제창 SDK에 넘길 값을 준다(결제 키 tid는 인증 뒤에 생긴다)
func (n *NicePay) Prepare(_ context.Context, r CheckoutRequest) (Checkout, error) {
	if !strings.EqualFold(r.Currency, "KRW") {
		return Checkout{}, fmt.Errorf("iap: nicepay takes KRW only, got %s", r.Currency)
	}
	params := map[string]string{"clientId": n.c.ClientKey, "orderId": r.OrderID, "amount": strconv.FormatInt(r.Amount, 10),
		"goodsName": r.OrderName, "returnUrl": n.c.ReturnURL}
	if r.Method != "" {
		m, ok := niceMethods[r.Method]
		if !ok {
			return Checkout{}, fmt.Errorf("%w: nicepay %s", ErrUnsupportedMethod, r.Method)
		}
		params["method"] = m
	}
	return Checkout{Params: params}, nil
}

func niceHash(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(h[:])
}

func (n *NicePay) ediDate() string { return n.c.Now().Format(time.RFC3339) }

// Confirm은 인증 결과를 확인하고 승인한다. params에 authToken이 없으면(대조가 다시 부름) 승인을 다시 걸지 않고 조회만 한다
func (n *NicePay) Confirm(ctx context.Context, r ConfirmRequest) (Payment, error) {
	tid := r.ProviderKey
	if tid == "" {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "tid가 없다", Final: true}
	}
	tok := r.Params["authToken"]
	if tok == "" {
		return n.Get(ctx, tid)
	}
	if code := r.Params["authResultCode"]; code != "" && code != "0000" {
		return Payment{}, &PaymentError{Status: 400, Code: "AUTH_" + code, Message: r.Params["authResultMsg"], Final: true}
	}
	// 결제창이 준 서명: sha256(authToken + clientId + amount + SecretKey). 금액은 우리 주문 금액으로 계산한다(바뀐 금액이면 틀린다)
	want := niceHash(tok, n.c.ClientKey, strconv.FormatInt(r.Amount, 10), n.c.SecretKey)
	if subtle.ConstantTimeCompare([]byte(want), []byte(strings.ToLower(r.Params["signature"]))) != 1 {
		return Payment{}, &PaymentError{Status: 400, Code: "BAD_AUTH_SIGNATURE", Message: "인증 결과 서명이 맞지 않는다", Final: true}
	}
	edi := n.ediDate()
	amt := strconv.FormatInt(r.Amount, 10)
	data, err := n.call(ctx, http.MethodPost, "/v1/payments/"+url.PathEscape(tid),
		map[string]any{"amount": r.Amount, "ediDate": edi, "signData": niceHash(tid, amt, edi, n.c.SecretKey)})
	if err != nil {
		return Payment{}, err
	}
	return niceDecode(data)
}

func (n *NicePay) Get(ctx context.Context, tid string) (Payment, error) {
	data, err := n.call(ctx, http.MethodGet, "/v1/payments/"+url.PathEscape(tid), nil)
	if err != nil {
		return Payment{}, err
	}
	return niceDecode(data)
}

// GetByOrder는 주문 번호로 찾는다. 나이스는 주문 날짜(KST)가 필요해 오늘과 어제를 본다(대조는 24시간 안에 끝난다)
func (n *NicePay) GetByOrder(ctx context.Context, orderID string) (Payment, error) {
	today := n.c.Now().In(kst)
	var last error
	for _, d := range []time.Time{today, today.AddDate(0, 0, -1)} {
		data, err := n.call(ctx, http.MethodGet, "/v1/payments/find/"+url.PathEscape(orderID)+"?orderDate="+d.Format("20060102"), nil)
		if err == nil {
			return niceDecode(data)
		}
		last = err
		if !IsPaymentFinal(err) && !errors.Is(err, ErrNotFound) {
			return Payment{}, err
		}
	}
	return Payment{}, fmt.Errorf("%w: nicepay order %s: %v", ErrNotFound, orderID, last)
}

// Cancel은 취소 요청마다 고유한 orderId(멱등 키에서 만든다)를 붙인다. 같은 취소를 다시 보내면 나이스가 받지 않고 지금 상태를 준다
func (n *NicePay) Cancel(ctx context.Context, r CancelRequest) (Payment, error) {
	if r.Amount < 0 {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "음수 취소 금액", Final: true}
	}
	reason := r.Reason
	if reason == "" {
		reason = "취소"
	}
	for len(reason) > 100 { // 100바이트 한도. 글자 중간을 자르지 않는다
		_, size := lastRune(reason)
		reason = reason[:len(reason)-size]
	}
	cancelID := "c" + niceHash(r.IdempotencyKey)[:40]
	edi := n.ediDate()
	body := map[string]any{"reason": reason, "orderId": cancelID, "ediDate": edi, "signData": niceHash(r.ProviderKey, edi, n.c.SecretKey)}
	if r.Amount > 0 {
		body["cancelAmt"] = r.Amount
	}
	data, err := n.call(ctx, http.MethodPost, "/v1/payments/"+url.PathEscape(r.ProviderKey)+"/cancel", body)
	if err != nil {
		if IsPaymentFinal(err) {
			// 이미 처리한 취소(같은 orderId)일 수 있다: 다 취소됐거나 키트가 모르는 취소가 있으면 지금 상태를 준다.
			// 전에 반영한 부분 취소만 있으면 이번 취소는 거절된 것이다
			if cur, gerr := n.Get(ctx, r.ProviderKey); gerr == nil && (cur.State == PayCanceled || r.alreadyApplied(cur)) {
				return cur, nil
			}
		}
		return Payment{}, err
	}
	return niceDecode(data)
}

func (n *NicePay) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, n.c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", n.auth)
	if body != nil {
		req.Header.Set("Content-Type", "application/json;charset=utf-8")
	}
	res, err := n.c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: nicepay %s %s: %v", ErrPaymentUnknown, method, path, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: nicepay read: %v", ErrPaymentUnknown, err)
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: nicepay http %d", ErrPaymentUnknown, res.StatusCode)
	}
	var head struct {
		ResultCode string `json:"resultCode"`
		ResultMsg  string `json:"resultMsg"`
	}
	if err = json.Unmarshal(data, &head); err != nil || head.ResultCode == "" {
		return nil, fmt.Errorf("%w: nicepay reply without resultCode (http %d)", ErrPaymentUnknown, res.StatusCode)
	}
	if head.ResultCode != "0000" {
		if res.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: nicepay %s %s", ErrNotFound, head.ResultCode, head.ResultMsg)
		}
		return nil, &PaymentError{Status: res.StatusCode, Code: head.ResultCode, Message: head.ResultMsg, Final: true}
	}
	return data, nil
}

type nicePayment struct {
	ResultCode string `json:"resultCode"`
	TID        string `json:"tid"`
	OrderID    string `json:"orderId"`
	EdiDate    string `json:"ediDate"`
	Signature  string `json:"signature"`
	Status     string `json:"status"`
	PaidAt     string `json:"paidAt"`
	PayMethod  string `json:"payMethod"`
	Amount     int64  `json:"amount"`
	BalanceAmt *int64 `json:"balanceAmt"`
	Currency   string `json:"currency"`
	Vbank      *struct {
		ExpDate string `json:"vbankExpDate"`
	} `json:"vbank"`
	Cancels []struct {
		TID         string `json:"tid"`
		Amount      int64  `json:"amount"`
		CancelledAt string `json:"cancelledAt"`
		Reason      string `json:"reason"`
	} `json:"cancels"`
}

var niceStates = map[string]PayState{"paid": PayPaid, "failed": PayFailed, "cancelled": PayCanceled, "partialCancelled": PayPartialCanceled, "expired": PayExpired}

// 나이스 시각: "2021-03-15T15:43:16.000+0900"(쌍점 없는 시간대). 없으면 "0"
func niceTime(s string) time.Time {
	if s == "" || s == "0" {
		return time.Time{}
	}
	for _, l := range []string{"2006-01-02T15:04:05.000-0700", "2006-01-02T15:04:05-0700", time.RFC3339} {
		if t, err := time.Parse(l, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func niceDecode(raw []byte) (Payment, error) {
	var p nicePayment
	if err := json.Unmarshal(raw, &p); err != nil {
		return Payment{}, fmt.Errorf("iap: nicepay payment: %w", err)
	}
	st, ok := niceStates[p.Status]
	if p.Status == "ready" {
		st, ok = PayPending, true
		if p.PayMethod == "vbank" {
			st = PayWaitingDeposit
		}
	}
	if !ok {
		return Payment{}, fmt.Errorf("iap: nicepay unknown status %q", p.Status)
	}
	cur := strings.ToUpper(p.Currency)
	if cur == "" {
		cur = "KRW"
	}
	out := Payment{Route: RouteNicePay, ProviderKey: p.TID, OrderID: p.OrderID, State: st, ProviderState: p.Status, Method: p.PayMethod,
		Amount: p.Amount, Balance: p.Amount, Currency: cur, ApprovedAt: niceTime(p.PaidAt), Raw: scrubJSON(raw, niceSecretKeys)}
	if p.BalanceAmt != nil {
		out.Balance = *p.BalanceAmt
	}
	if p.Vbank != nil {
		out.DepositDue = niceTime(p.Vbank.ExpDate)
	}
	for _, c := range p.Cancels {
		out.Cancels = append(out.Cancels, PayCancel{Key: c.TID, Amount: c.Amount, Reason: c.Reason, At: niceTime(c.CancelledAt)})
	}
	if st == PayFailed {
		out.FailCode = p.ResultCode
	}
	return out, nil
}

var niceSecretKeys = map[string]bool{"buyerName": true, "buyerTel": true, "buyerEmail": true, "cardNum": true, "vbankNumber": true,
	"vbankHolder": true, "mallUserId": true, "signature": true}

// ParseWebhook은 본문의 signature(sha256(tid + amount + ediDate + SecretKey))를 확인한다. 나이스는 이벤트 ID가 없어 본문 해시로 거른다
func (n *NicePay) ParseWebhook(_ http.Header, body []byte) (PaymentHint, error) {
	var p nicePayment
	if err := json.Unmarshal(body, &p); err != nil || p.TID == "" {
		return PaymentHint{}, fmt.Errorf("%w: nicepay webhook: %v", ErrBadNotice, err)
	}
	want := niceHash(p.TID, strconv.FormatInt(p.Amount, 10), p.EdiDate, n.c.SecretKey)
	if subtle.ConstantTimeCompare([]byte(want), []byte(strings.ToLower(p.Signature))) != 1 {
		return PaymentHint{}, ErrBadSignature
	}
	sum := sha256.Sum256(body)
	return PaymentHint{ProviderKey: p.TID, OrderID: p.OrderID, DedupID: "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:]), Kind: p.Status}, nil
}
