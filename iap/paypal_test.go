package iap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

var _ PaymentProvider = (*PayPal)(nil)
var _ Preparer = (*PayPal)(nil)

type fakePayPal struct {
	reqs   []*http.Request
	bodies []string
	tokens atomic.Int32
	reply  func(r *http.Request, body string) (int, string)
}

func (f *fakePayPal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/v1/oauth2/token" {
		n := f.tokens.Add(1)
		user, pass, _ := r.BasicAuth()
		if user != "cid" || pass != "csec" || string(b) != "grant_type=client_credentials" {
			w.WriteHeader(401)
			return
		}
		io.WriteString(w, `{"access_token":"tok`+string(rune('0'+n))+`","token_type":"Bearer","expires_in":32400}`)
		return
	}
	f.reqs, f.bodies = append(f.reqs, r), append(f.bodies, string(b))
	code, out := f.reply(r, string(b))
	w.WriteHeader(code)
	io.WriteString(w, out)
}

func newFakePayPal(t *testing.T, reply func(r *http.Request, body string) (int, string)) (*PayPal, *fakePayPal) {
	f := &fakePayPal{reply: reply}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return NewPayPal(PayPalConfig{ClientID: "cid", ClientSecret: "csec", Sandbox: true, ReturnURL: "https://app.example/pp/ok?o={ORDER_ID}",
		CancelURL: "https://app.example/pp/no?o={ORDER_ID}", BaseURL: srv.URL}), f
}

func paypalOrderJSON(status, capture string, refunds string) string {
	pay := ""
	if capture != "" {
		pay = `,"payments":{"captures":[{"id":"CAP1","status":"` + capture + `","amount":{"currency_code":"USD","value":"10.50"},"create_time":"2026-12-19T01:00:00Z"}]` +
			`,"refunds":[` + refunds + `]}`
	}
	return `{"id":"PP1","status":"` + status + `","purchase_units":[{"reference_id":"o_abc","custom_id":"o_abc","amount":{"currency_code":"USD","value":"10.50"}` + pay + `}],
		"payer":{"email_address":"a@b.c","address":{"country_code":"us"}},"payment_source":{"paypal":{"email_address":"a@b.c"}}}`
}

func TestPayPalPrepare(t *testing.T) {
	p, f := newFakePayPal(t, func(*http.Request, string) (int, string) {
		return 201, `{"id":"PP1","status":"PAYER_ACTION_REQUIRED","links":[{"href":"https://api/self","rel":"self"},{"href":"https://www.sandbox.paypal.com/checkoutnow?token=PP1","rel":"payer-action"}]}`
	})
	if p.Env() != EnvSandbox {
		t.Fatal("샌드박스")
	}
	c, err := p.Prepare(context.Background(), CheckoutRequest{OrderID: "o_abc", Amount: 1050, Currency: "USD", OrderName: "Bookmark", Method: MethodCard})
	if err != nil || c.ProviderKey != "PP1" || !strings.Contains(c.URL, "checkoutnow") {
		t.Fatalf("Prepare %+v %v", c, err)
	}
	r := f.reqs[0]
	if r.URL.Path != "/v2/checkout/orders" || r.Header.Get("PayPal-Request-Id") != "checkout:o_abc" || r.Header.Get("Authorization") != "Bearer tok1" {
		t.Fatalf("요청 %s %v", r.URL.Path, r.Header)
	}
	var body struct {
		Intent string `json:"intent"`
		PU     []struct {
			CustomID string      `json:"custom_id"`
			Amount   paypalMoney `json:"amount"`
		} `json:"purchase_units"`
		PS struct {
			PayPal struct {
				Exp map[string]string `json:"experience_context"`
			} `json:"paypal"`
		} `json:"payment_source"`
	}
	_ = json.Unmarshal([]byte(f.bodies[0]), &body)
	if body.Intent != "CAPTURE" || body.PU[0].CustomID != "o_abc" || body.PU[0].Amount.Value != "10.50" || body.PU[0].Amount.CurrencyCode != "USD" ||
		body.PS.PayPal.Exp["return_url"] != "https://app.example/pp/ok?o=o_abc" || body.PS.PayPal.Exp["landing_page"] != "GUEST_CHECKOUT" {
		t.Fatalf("주문 본문 %s", f.bodies[0])
	}
	// 원화는 PayPal이 받지 않는다. 모르는 수단
	if _, err := p.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Amount: 4900, Currency: "KRW"}); err == nil {
		t.Fatal("원화")
	}
	if _, err := p.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Amount: 100, Currency: "USD", Method: MethodTransfer}); !errors.Is(err, ErrUnsupportedMethod) {
		t.Fatalf("모르는 수단 %v", err)
	}
	// 토큰은 한 번 받아 다시 쓴다
	if f.tokens.Load() != 1 {
		t.Fatalf("토큰 %d번", f.tokens.Load())
	}
}

func TestPayPalConfirm(t *testing.T) {
	state := paypalOrderJSON("CREATED", "", "")
	p, f := newFakePayPal(t, func(r *http.Request, _ string) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/capture") {
			state = paypalOrderJSON("COMPLETED", "COMPLETED", "")
			return 201, state
		}
		return 200, state
	})
	// 승인 전에는 capture하지 않는다
	got, err := p.Confirm(context.Background(), ConfirmRequest{ProviderKey: "PP1", OrderID: "o_abc", IdempotencyKey: "confirm:o_abc"})
	if err != nil || got.State != PayPending || got.NeedsConfirm || len(f.reqs) != 1 {
		t.Fatalf("승인 전 %+v %v %d", got, err, len(f.reqs))
	}
	// 승인됨 → NeedsConfirm, capture
	state = paypalOrderJSON("APPROVED", "", "")
	if g, _ := p.Get(context.Background(), "PP1"); !g.NeedsConfirm || g.State != PayPending {
		t.Fatalf("승인됨 %+v", g)
	}
	got, err = p.Confirm(context.Background(), ConfirmRequest{ProviderKey: "PP1", OrderID: "o_abc", IdempotencyKey: "confirm:o_abc"})
	if err != nil || got.State != PayPaid || got.Amount != 1050 || got.Currency != "USD" || got.OrderID != "o_abc" || got.Country != "US" || got.Method != "paypal" {
		t.Fatalf("capture %+v %v", got, err)
	}
	last := f.reqs[len(f.reqs)-1]
	if last.URL.Path != "/v2/checkout/orders/PP1/capture" || last.Header.Get("PayPal-Request-Id") != "confirm:o_abc" {
		t.Fatalf("capture 요청 %s %v", last.URL.Path, last.Header)
	}
	if strings.Contains(string(got.Raw), "a@b.c") {
		t.Fatalf("원본 지우기 %s", got.Raw)
	}
	if _, err := p.Confirm(context.Background(), ConfirmRequest{}); !IsPaymentFinal(err) {
		t.Fatalf("키 없음 %v", err)
	}
}

func TestPayPalErrorsAndToken(t *testing.T) {
	calls := 0
	p, f := newFakePayPal(t, func(r *http.Request, _ string) (int, string) {
		calls++
		if calls == 1 {
			return 401, `{"error":"invalid_token"}` // 토큰이 끝났다 → 새로 받아 다시
		}
		return 200, paypalOrderJSON("APPROVED", "", "")
	})
	if _, err := p.Get(context.Background(), "PP1"); err != nil || f.tokens.Load() != 2 || f.reqs[1].Header.Get("Authorization") != "Bearer tok2" {
		t.Fatalf("토큰 새로 받기 %v %d", err, f.tokens.Load())
	}
	cases := []struct {
		code  int
		body  string
		check func(error) bool
	}{
		{404, `{"name":"RESOURCE_NOT_FOUND"}`, func(e error) bool { return errors.Is(e, ErrNotFound) }},
		{500, `{"name":"INTERNAL_SERVER_ERROR"}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{409, `{"name":"RESOURCE_CONFLICT","details":[{"issue":"PREVIOUS_REQUEST_IN_PROGRESS"}]}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{422, `{"name":"UNPROCESSABLE_ENTITY","details":[{"issue":"INSTRUMENT_DECLINED"}]}`, func(e error) bool {
			var pe *PaymentError
			return errors.As(e, &pe) && pe.Final && pe.Code == "INSTRUMENT_DECLINED"
		}},
	}
	for _, c := range cases {
		p, _ := newFakePayPal(t, func(*http.Request, string) (int, string) { return c.code, c.body })
		if _, err := p.Get(context.Background(), "PP1"); !c.check(err) {
			t.Fatalf("%d %s: %v", c.code, c.body, err)
		}
	}
	bad := NewPayPal(PayPalConfig{ClientID: "x", ClientSecret: "y", BaseURL: httptest.NewServer(&fakePayPal{}).URL})
	if _, err := bad.Get(context.Background(), "PP1"); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("틀린 키는 결과 모름 %v", err)
	}
}

func TestPayPalRefundAndDecode(t *testing.T) {
	state := paypalOrderJSON("COMPLETED", "COMPLETED", "")
	p, f := newFakePayPal(t, func(r *http.Request, _ string) (int, string) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/refund"):
			state = paypalOrderJSON("COMPLETED", "PARTIALLY_REFUNDED", `{"id":"RF1","status":"COMPLETED","amount":{"currency_code":"USD","value":"2.00"},"note_to_payer":"r","create_time":"2026-12-19T02:00:00Z"},{"id":"RF2","status":"PENDING","amount":{"currency_code":"USD","value":"1.00"}}`)
			return 201, `{"id":"RF1","status":"COMPLETED"}`
		case r.URL.Path == "/v2/payments/captures/CAP1":
			return 200, `{"id":"CAP1","supplementary_data":{"related_ids":{"order_id":"PP1"}}}`
		}
		return 200, state
	})
	got, err := p.Cancel(context.Background(), CancelRequest{ProviderKey: "PP1", Amount: 200, Reason: "r", IdempotencyKey: "cancel:1:auto"})
	if err != nil || got.State != PayPartialCanceled || got.Balance != 850 || len(got.Cancels) != 1 || got.Cancels[0].Amount != 200 {
		t.Fatalf("부분 환불 %+v %v", got, err)
	}
	var refund *http.Request
	var body string
	for i, r := range f.reqs {
		if strings.HasSuffix(r.URL.Path, "/refund") {
			refund, body = r, f.bodies[i]
		}
	}
	if refund.URL.Path != "/v2/payments/captures/CAP1/refund" || refund.Header.Get("PayPal-Request-Id") != "cancel:1:auto" ||
		!strings.Contains(body, `"value":"2.00"`) || !strings.Contains(body, `"note_to_payer":"r"`) {
		t.Fatalf("환불 요청 %s %s", refund.URL.Path, body)
	}
	// capture ID로 주문 찾기(환불·분쟁 웹훅)
	if g, err := p.Get(context.Background(), "capture:CAP1"); err != nil || g.ProviderKey != "PP1" {
		t.Fatalf("capture로 찾기 %+v %v", g, err)
	}
	cases := map[string]PayState{
		paypalOrderJSON("VOIDED", "", ""):            PayExpired,
		paypalOrderJSON("COMPLETED", "PENDING", ""):  PayPending,
		paypalOrderJSON("COMPLETED", "DECLINED", ""): PayFailed,
		paypalOrderJSON("COMPLETED", "REFUNDED", ""): PayCanceled, // 환불 목록이 비어도 지급하지 않는다
		paypalOrderJSON("COMPLETED", "REFUNDED", `{"id":"RF","status":"COMPLETED","amount":{"currency_code":"USD","value":"10.50"}}`): PayCanceled,
	}
	for body, want := range cases {
		if g, err := paypalDecode([]byte(body)); err != nil || g.State != want || g.NeedsConfirm {
			t.Fatalf("%s → %+v %v", want, g, err)
		}
	}
	if _, err := paypalDecode([]byte(paypalOrderJSON("COMPLETED", "PARTIALLY_REFUNDED", ""))); err == nil {
		t.Fatal("환불 기록 없는 부분 환불")
	}
	if _, err := paypalDecode([]byte(paypalOrderJSON("WEIRD", "", ""))); err == nil {
		t.Fatal("모르는 상태")
	}
	if _, err := p.Cancel(context.Background(), CancelRequest{ProviderKey: "PP1", Amount: -1}); !IsPaymentFinal(err) {
		t.Fatalf("음수 %v", err)
	}
}

func TestPayPalWebhook(t *testing.T) {
	verified := "SUCCESS"
	p, f := newFakePayPal(t, func(r *http.Request, body string) (int, string) {
		return 200, `{"verification_status":"` + verified + `"}`
	})
	p.c.WebhookID = "WH-ID"
	h := http.Header{}
	for k, v := range map[string]string{"PAYPAL-AUTH-ALGO": "SHA256withRSA", "PAYPAL-CERT-URL": "https://api.paypal.com/cert", "PAYPAL-TRANSMISSION-ID": "t1",
		"PAYPAL-TRANSMISSION-SIG": "sig", "PAYPAL-TRANSMISSION-TIME": "2026-12-19T00:00:00Z"} {
		h.Set(k, v)
	}
	body := []byte(`{"id":"WH-1","event_type":"CHECKOUT.ORDER.APPROVED","resource_type":"checkout-order", "summary":"A&B <c>","resource":{"id":"PP1"}}`)
	hint, err := p.ParseWebhook(h, body)
	if err != nil || hint.ProviderKey != "PP1" || hint.DedupID != "WH-1" || hint.Kind != "CHECKOUT.ORDER.APPROVED" {
		t.Fatalf("주문 이벤트 %+v %v", hint, err)
	}
	var sent map[string]any
	_ = json.Unmarshal([]byte(f.bodies[0]), &sent)
	if f.reqs[0].URL.Path != "/v1/notifications/verify-webhook-signature" || sent["webhook_id"] != "WH-ID" || sent["transmission_sig"] != "sig" ||
		sent["webhook_event"].(map[string]any)["id"] != "WH-1" {
		t.Fatalf("검증 요청 %s", f.bodies[0])
	}
	if !strings.Contains(f.bodies[0], string(body)) {
		t.Fatalf("이벤트를 받은 그대로 보내지 않았다 %s", f.bodies[0])
	}
	verified = "FAILURE"
	if _, err := p.ParseWebhook(h, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("검증 실패 %v", err)
	}
	if _, err := p.ParseWebhook(http.Header{}, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("헤더 없음 %v", err)
	}

	open := NewPayPal(PayPalConfig{})
	for body, want := range map[string]string{
		`{"id":"WH-2","event_type":"PAYMENT.CAPTURE.COMPLETED","resource_type":"capture","resource":{"id":"CAP1","custom_id":"o_abc","supplementary_data":{"related_ids":{"order_id":"PP1"}}}}`:   "PP1",
		`{"id":"WH-3","event_type":"PAYMENT.CAPTURE.REFUNDED","resource_type":"refund","resource":{"id":"RF1","links":[{"href":"https://api.paypal.com/v2/payments/captures/CAP1","rel":"up"}]}}`: "capture:CAP1",
		`{"id":"WH-4","event_type":"CUSTOMER.DISPUTE.CREATED","resource_type":"dispute","resource":{"disputed_transactions":[{"seller_transaction_id":"CAP1"}]}}`:                                 "capture:CAP1",
	} {
		if hint, err := open.ParseWebhook(http.Header{}, []byte(body)); err != nil || hint.ProviderKey != want {
			t.Fatalf("%s → %+v %v", body, hint, err)
		}
	}
}
