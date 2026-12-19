package iap

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

var _ PaymentProvider = (*Stripe)(nil)
var _ Preparer = (*Stripe)(nil)

type fakeStripe struct {
	reqs  []*http.Request
	forms []url.Values
	reply func(r *http.Request, f url.Values) (int, string)
}

func (f *fakeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(b))
	f.reqs, f.forms = append(f.reqs, r), append(f.forms, form)
	code, out := f.reply(r, form)
	w.WriteHeader(code)
	io.WriteString(w, out)
}

func newFakeStripe(t *testing.T, now time.Time, reply func(r *http.Request, f url.Values) (int, string)) (*Stripe, *fakeStripe) {
	f := &fakeStripe{reply: reply}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return NewStripe(StripeConfig{SecretKey: "sk_test_abc", SuccessURL: "https://app.example/pay/done?o={ORDER_ID}&s={CHECKOUT_SESSION_ID}",
		CancelURL: "https://app.example/pay/cancel?o={ORDER_ID}", APIVersion: "2026-12-16", BaseURL: srv.URL, Now: func() time.Time { return now }}), f
}

const stripePaid = `{"id":"cs_test_1","object":"checkout.session","status":"complete","payment_status":"paid","client_reference_id":"o_abc",
	"amount_total":1050,"currency":"usd","customer_details":{"email":"a@b.c","address":{"country":"us"}},
	"payment_intent":{"id":"pi_1","status":"succeeded","client_secret":"pi_1_secret","payment_method_types":["card"],
	  "latest_charge":{"id":"ch_1","created":1798700000,"disputed":false,"payment_method_details":{"card":{"last4":"4242"}},
	    "refunds":{"data":[]}}}}`

func TestStripePrepare(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	s, f := newFakeStripe(t, now, func(*http.Request, url.Values) (int, string) {
		return 200, `{"id":"cs_test_1","url":"https://checkout.stripe.com/c/pay/cs_test_1","expires_at":1798680660}`
	})
	if s.Env() != EnvSandbox {
		t.Fatal("시험 키")
	}
	c, err := s.Prepare(context.Background(), CheckoutRequest{OrderID: "o_abc", Amount: 1050, Currency: "USD", OrderName: "Bookmark",
		Method: MethodCard, ExpiresAt: now.Add(30 * time.Minute)})
	if err != nil || c.ProviderKey != "cs_test_1" || !strings.HasPrefix(c.URL, "https://checkout.stripe.com/") || c.ExpiresAt.IsZero() {
		t.Fatalf("Prepare %+v %v", c, err)
	}
	r, form := f.reqs[0], f.forms[0]
	if r.URL.Path != "/v1/checkout/sessions" || r.Header.Get("Idempotency-Key") != "checkout:o_abc" || r.Header.Get("Authorization") != "Bearer sk_test_abc" ||
		r.Header.Get("Stripe-Version") != "2026-12-16" {
		t.Fatalf("요청 %s %v", r.URL.Path, r.Header)
	}
	want := map[string]string{"mode": "payment", "client_reference_id": "o_abc", "line_items[0][price_data][currency]": "usd",
		"line_items[0][price_data][unit_amount]": "1050", "line_items[0][price_data][product_data][name]": "Bookmark",
		"payment_method_types[0]": "card", "payment_intent_data[metadata][order_id]": "o_abc",
		"success_url": "https://app.example/pay/done?o=o_abc&s={CHECKOUT_SESSION_ID}",
		// Stripe 세션은 최소 30분이라 31분으로 늘린다
		"expires_at": strconv.FormatInt(now.Add(31*time.Minute).Unix(), 10)}
	for k, v := range want {
		if form.Get(k) != v {
			t.Fatalf("%s = %q, want %q", k, form.Get(k), v)
		}
	}
	if _, err := s.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Method: MethodVirtualAccount}); !errors.Is(err, ErrUnsupportedMethod) {
		t.Fatalf("모르는 수단 %v", err)
	}
	if _, err := NewStripe(StripeConfig{SecretKey: "sk_live_x"}).Prepare(context.Background(), CheckoutRequest{OrderID: "o"}); err == nil {
		t.Fatal("돌아올 주소 없이")
	}
}

func TestStripeConfirmAndDecode(t *testing.T) {
	s, f := newFakeStripe(t, time.Now(), func(*http.Request, url.Values) (int, string) { return 200, stripePaid })
	got, err := s.Confirm(context.Background(), ConfirmRequest{ProviderKey: "cs_test_1", OrderID: "o_abc"})
	if err != nil || got.State != PayPaid || got.Amount != 1050 || got.Currency != "USD" || got.OrderID != "o_abc" || got.Country != "US" ||
		got.Method != "card" || got.ApprovedAt.IsZero() || got.Balance != 1050 {
		t.Fatalf("Confirm %+v %v", got, err)
	}
	if !strings.Contains(f.reqs[0].URL.RawQuery, "expand") || f.reqs[0].Method != "GET" || f.reqs[0].Header.Get("Idempotency-Key") != "" {
		t.Fatalf("조회 %s", f.reqs[0].URL)
	}
	raw := string(got.Raw)
	if strings.Contains(raw, "a@b.c") || strings.Contains(raw, "4242") || strings.Contains(raw, "pi_1_secret") || !strings.Contains(raw, "pi_1") {
		t.Fatalf("원본 지우기 %s", raw)
	}
	if _, err := s.Confirm(context.Background(), ConfirmRequest{ProviderKey: "pay_x"}); !IsPaymentFinal(err) {
		t.Fatalf("세션 아님 %v", err)
	}

	cases := map[string]PayState{
		`{"id":"cs","status":"open","payment_status":"unpaid","amount_total":1,"currency":"krw"}`:     PayPending,
		`{"id":"cs","status":"complete","payment_status":"unpaid","amount_total":1,"currency":"krw"}`: PayPending,
		`{"id":"cs","status":"expired","payment_status":"unpaid","amount_total":1,"currency":"krw"}`:  PayExpired,
		`{"id":"cs","status":"complete","payment_status":"paid","amount_total":5000,"currency":"krw","payment_intent":{"id":"pi","latest_charge":{"created":1,
		  "refunds":{"data":[{"id":"re_1","amount":1000,"status":"succeeded","created":2,"metadata":{"reason":"r"}},{"id":"re_2","amount":500,"status":"pending"}]}}}}`: PayPartialCanceled,
		`{"id":"cs","status":"complete","payment_status":"paid","amount_total":5000,"currency":"krw","payment_intent":{"id":"pi","latest_charge":{"created":1,
		  "refunds":{"data":[{"id":"re_1","amount":5000,"status":"succeeded","created":2}]}}}}`: PayCanceled,
	}
	for body, want := range cases {
		p, err := stripeDecode([]byte(body))
		if err != nil || p.State != want {
			t.Fatalf("%s → %s %v", body, p.State, err)
		}
		if want == PayPartialCanceled && (p.Balance != 4000 || len(p.Cancels) != 1 || p.Cancels[0].Reason != "r") {
			t.Fatalf("부분 환불 %+v", p)
		}
	}
	if _, err := stripeDecode([]byte(`{"id":"cs","status":"weird"}`)); err == nil {
		t.Fatal("모르는 상태")
	}
}

func TestStripeErrors(t *testing.T) {
	cases := []struct {
		code  int
		retry string
		body  string
		check func(error) bool
	}{
		{404, "", `{"error":{"type":"invalid_request_error","code":"resource_missing"}}`, func(e error) bool { return errors.Is(e, ErrNotFound) }},
		{500, "", `{"error":{"type":"api_error"}}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{409, "", `{"error":{"type":"idempotency_error"}}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{401, "", `{"error":{"type":"invalid_request_error"}}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{400, "true", `{"error":{"type":"invalid_request_error"}}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{402, "", `{"error":{"type":"card_error","code":"card_declined","decline_code":"insufficient_funds"}}`, func(e error) bool {
			var pe *PaymentError
			return errors.As(e, &pe) && pe.Final && pe.Code == "card_declined:insufficient_funds"
		}},
	}
	for _, c := range cases {
		s, _ := newFakeStripe(t, time.Now(), nil)
		s.c.Client = &http.Client{Transport: roundTrip(func(r *http.Request) *http.Response {
			h := http.Header{}
			if c.retry != "" {
				h.Set("Stripe-Should-Retry", c.retry)
			}
			return &http.Response{StatusCode: c.code, Header: h, Body: io.NopCloser(strings.NewReader(c.body))}
		})}
		if _, err := s.Get(context.Background(), "cs_1"); !c.check(err) {
			t.Fatalf("%d %s: %v", c.code, c.body, err)
		}
	}
}

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func TestStripeCancelAndPaymentIntentLookup(t *testing.T) {
	refunded := false
	s, f := newFakeStripe(t, time.Now(), func(r *http.Request, form url.Values) (int, string) {
		switch {
		case r.URL.Path == "/v1/refunds":
			refunded = true
			return 200, `{"id":"re_1","status":"succeeded"}`
		case r.URL.Path == "/v1/checkout/sessions" && r.URL.Query().Get("payment_intent") == "pi_1":
			return 200, `{"data":[{"id":"cs_test_1"}]}`
		case r.URL.Path == "/v1/checkout/sessions":
			return 200, `{"data":[]}`
		}
		if refunded {
			return 200, strings.Replace(stripePaid, `"refunds":{"data":[]}`, `"refunds":{"data":[{"id":"re_1","amount":1050,"status":"succeeded","created":1}]}`, 1)
		}
		return 200, stripePaid
	})
	got, err := s.Cancel(context.Background(), CancelRequest{ProviderKey: "cs_test_1", Reason: "over cap", IdempotencyKey: "cancel:7:auto"})
	if err != nil || got.State != PayCanceled || got.Balance != 0 {
		t.Fatalf("환불 %+v %v", got, err)
	}
	var refund *http.Request
	var form url.Values
	for i, r := range f.reqs {
		if r.URL.Path == "/v1/refunds" {
			refund, form = r, f.forms[i]
		}
	}
	if refund == nil || refund.Header.Get("Idempotency-Key") != "cancel:7:auto" || form.Get("payment_intent") != "pi_1" || form.Get("amount") != "" ||
		form.Get("metadata[reason]") != "over cap" || form.Get("metadata[order_id]") != "o_abc" {
		t.Fatalf("환불 요청 %v", form)
	}
	if _, err := s.Cancel(context.Background(), CancelRequest{ProviderKey: "cs_test_1", Amount: -1}); !IsPaymentFinal(err) {
		t.Fatalf("음수 %v", err)
	}
	// 웹훅이 PaymentIntent만 알려 주면 세션을 찾아 조회한다
	if p, err := s.Get(context.Background(), "pi_1"); err != nil || p.ProviderKey != "cs_test_1" {
		t.Fatalf("PaymentIntent로 찾기 %+v %v", p, err)
	}
	if _, err := s.Get(context.Background(), "pi_other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("세션 없는 PaymentIntent %v", err)
	}
}

func stripeSign(secret string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(strconv.FormatInt(ts, 10) + "."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func TestStripeWebhook(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	s := NewStripe(StripeConfig{WebhookSecrets: []string{"whsec_old", "whsec_new"}, Now: func() time.Time { return now }})
	body := []byte(`{"id":"evt_1","type":"checkout.session.completed","data":{"object":{"object":"checkout.session","id":"cs_1","client_reference_id":"o_abc","payment_intent":"pi_1"}}}`)
	ts := now.Unix()
	h := http.Header{}
	h.Set("Stripe-Signature", "t="+strconv.FormatInt(ts, 10)+",v1="+stripeSign("whsec_new", ts, body)+",v0=ignored")
	hint, err := s.ParseWebhook(h, body)
	if err != nil || hint.ProviderKey != "cs_1" || hint.OrderID != "o_abc" || hint.DedupID != "evt_1" || hint.Kind != "checkout.session.completed" {
		t.Fatalf("세션 이벤트 %+v %v", hint, err)
	}
	h.Set("Stripe-Signature", "t="+strconv.FormatInt(ts, 10)+",v1=00,v1="+stripeSign("whsec_old", ts, body))
	if _, err := s.ParseWebhook(h, body); err != nil {
		t.Fatalf("옛 시크릿 %v", err)
	}
	if _, err := s.ParseWebhook(h, append(body, ' ')); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("바뀐 본문 %v", err)
	}
	old := now.Add(-6 * time.Minute).Unix()
	h.Set("Stripe-Signature", "t="+strconv.FormatInt(old, 10)+",v1="+stripeSign("whsec_new", old, body))
	if _, err := s.ParseWebhook(h, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("오래된 시각 %v", err)
	}
	// 환불 이벤트는 PaymentIntent를 가리킨다
	open := NewStripe(StripeConfig{})
	hint, err = open.ParseWebhook(http.Header{}, []byte(`{"id":"evt_2","type":"charge.refunded","data":{"object":{"object":"charge","id":"ch_1","payment_intent":"pi_1"}}}`))
	if err != nil || hint.ProviderKey != "pi_1" || hint.OrderID != "" {
		t.Fatalf("환불 이벤트 %+v %v", hint, err)
	}
	if _, err := open.ParseWebhook(http.Header{}, []byte(`{}`)); err == nil {
		t.Fatal("빈 이벤트")
	}
}
