package iap

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

var _ PaymentProvider = (*PortOne)(nil)
var _ Preparer = (*PortOne)(nil)
var _ OrderLookup = (*PortOne)(nil)

type fakePortOne struct {
	reqs   []*http.Request
	bodies []string
	reply  func(r *http.Request, body string) (int, string)
}

func (f *fakePortOne) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.reqs, f.bodies = append(f.reqs, r), append(f.bodies, string(b))
	code, out := f.reply(r, string(b))
	w.WriteHeader(code)
	io.WriteString(w, out)
}

const portOnePaid = `{"status":"PAID","id":"o_abc123","transactionId":"tx1","currency":"KRW","country":"KR",
	"paidAt":"2026-12-19T01:02:03Z","amount":{"total":4900,"paid":4900,"cancelled":0},
	"method":{"type":"PaymentMethodCard","card":{"number":"1234-****"}},
	"customer":{"email":"a@b.c","phoneNumber":"010"},"channel":{"type":"TEST","pgProvider":"TOSSPAYMENTS"}}`

func newFakePortOne(t *testing.T, reply func(r *http.Request, body string) (int, string)) (*PortOne, *fakePortOne) {
	f := &fakePortOne{reply: reply}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return NewPortOne(PortOneConfig{APISecret: " sec ", StoreID: "store-1", ChannelKey: "ch-1", Test: true, BaseURL: srv.URL}), f
}

func TestPortOnePrepareAndConfirm(t *testing.T) {
	p, f := newFakePortOne(t, func(r *http.Request, _ string) (int, string) { return 200, portOnePaid })
	if p.Env() != EnvSandbox {
		t.Fatal("테스트 채널")
	}
	c, err := p.Prepare(context.Background(), CheckoutRequest{OrderID: "o_abc123", Amount: 4900, Currency: "KRW", OrderName: "책갈피", Method: MethodCard})
	if err != nil || c.ProviderKey != "o_abc123" || c.Params["paymentId"] != "o_abc123" || c.Params["payMethod"] != "CARD" ||
		c.Params["totalAmount"] != "4900" || c.Params["storeId"] != "store-1" || c.Params["channelKey"] != "ch-1" {
		t.Fatalf("Prepare %+v %v", c, err)
	}
	if _, err := p.Prepare(context.Background(), CheckoutRequest{Method: "crypto"}); !errors.Is(err, ErrUnsupportedMethod) {
		t.Fatalf("모르는 수단 %v", err)
	}

	// 자동 승인 채널: 조회만 한다
	got, err := p.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc123", Amount: 4900, Currency: "KRW"})
	if err != nil || got.State != PayPaid || got.Env != EnvSandbox || got.Amount != 4900 || got.Balance != 4900 || got.OrderID != "o_abc123" || got.ProviderKey != "o_abc123" {
		t.Fatalf("Confirm %+v %v", got, err)
	}
	if len(f.reqs) != 1 || f.reqs[0].Method != "GET" || f.reqs[0].URL.Path != "/payments/o_abc123" || f.reqs[0].URL.Query().Get("storeId") != "store-1" {
		t.Fatalf("조회 요청 %v", f.reqs[0].URL)
	}
	if f.reqs[0].Header.Get("Authorization") != "PortOne sec" {
		t.Fatalf("인증 %q", f.reqs[0].Header.Get("Authorization"))
	}
	raw := string(got.Raw)
	if strings.Contains(raw, "a@b.c") || strings.Contains(raw, "1234-") || !strings.Contains(raw, "TOSSPAYMENTS") {
		t.Fatalf("원본 지우기 %s", raw)
	}
	// 다른 결제 번호는 받지 않는다
	if _, err := p.Confirm(context.Background(), ConfirmRequest{ProviderKey: "x", OrderID: "o_abc123"}); !IsPaymentFinal(err) {
		t.Fatalf("다른 결제 번호 %v", err)
	}
}

func TestPortOneManualConfirm(t *testing.T) {
	p, f := newFakePortOne(t, func(r *http.Request, _ string) (int, string) {
		if r.Method == "POST" {
			return 409, `{"type":"ALREADY_PAID","message":"이미 결제됨"}`
		}
		return 200, portOnePaid
	})
	got, err := p.Confirm(context.Background(), ConfirmRequest{ProviderKey: "o_abc123", OrderID: "o_abc123", Amount: 4900, Currency: "KRW",
		Params: map[string]string{"paymentToken": "ptok", "txId": "tx1", "authUrl": "https://evil.example"}})
	if err != nil || got.State != PayPaid {
		t.Fatalf("수동 승인(이미 결제됨) %+v %v", got, err)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(f.bodies[0]), &body)
	if f.reqs[0].URL.Path != "/payments/o_abc123/confirm" || body["paymentToken"] != "ptok" || body["txId"] != "tx1" ||
		body["totalAmount"].(float64) != 4900 || body["isTest"] != true || body["authUrl"] != nil {
		t.Fatalf("수동 승인 요청 %s %v", f.reqs[0].URL.Path, body)
	}
}

func TestPortOneErrors(t *testing.T) {
	cases := []struct {
		code  int
		body  string
		check func(error) bool
	}{
		{404, `{"type":"PAYMENT_NOT_FOUND"}`, func(e error) bool { return errors.Is(e, ErrNotFound) }},
		{500, `{"type":"INTERNAL"}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{429, ``, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{401, `{"type":"UNAUTHORIZED"}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{400, `{"type":"INVALID_REQUEST","message":"x"}`, IsPaymentFinal},
		{400, `{"type":"PG_PROVIDER","message":"한도 초과"}`, IsPaymentFinal},
	}
	for _, c := range cases {
		p, _ := newFakePortOne(t, func(*http.Request, string) (int, string) { return c.code, c.body })
		if _, err := p.Get(context.Background(), "o_1"); !c.check(err) {
			t.Fatalf("%d %s: %v", c.code, c.body, err)
		}
	}
}

func TestPortOneCancel(t *testing.T) {
	state := `{"status":"PAID","channel":{"type":"LIVE"},"id":"o_1","currency":"KRW","amount":{"total":4900,"cancelled":0}}`
	p, f := newFakePortOne(t, func(r *http.Request, body string) (int, string) {
		if r.Method == "POST" {
			state = `{"status":"PARTIAL_CANCELLED","channel":{"type":"LIVE"},"id":"o_1","currency":"KRW","amount":{"total":4900,"cancelled":1000},
				"cancellations":[{"status":"SUCCEEDED","id":"c1","totalAmount":1000,"reason":"r","cancelledAt":"2026-12-19T00:00:00Z"},
				{"status":"REQUESTED","id":"c2","totalAmount":500}]}`
			return 200, `{"cancellation":{"status":"SUCCEEDED"}}`
		}
		return 200, state
	})
	got, err := p.Cancel(context.Background(), CancelRequest{ProviderKey: "o_1", Amount: 1000, Reason: "r"})
	if err != nil || got.State != PayPartialCanceled || got.Balance != 3900 || len(got.Cancels) != 1 || got.Cancels[0].Amount != 1000 {
		t.Fatalf("부분 취소 %+v %v", got, err)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(f.bodies[1]), &body)
	if body["currentCancellableAmount"].(float64) != 4900 || body["amount"].(float64) != 1000 || body["reason"] != "r" {
		t.Fatalf("취소 요청 %v", body)
	}
	if _, err := p.Cancel(context.Background(), CancelRequest{ProviderKey: "o_1", Amount: -1}); !IsPaymentFinal(err) {
		t.Fatalf("음수 %v", err)
	}

	// 같은 취소를 다시 보냈는데 그사이 잔액이 바뀌었다 → 지금 상태를 준다(두 번 나가지 않는다)
	p2, _ := newFakePortOne(t, func(r *http.Request, _ string) (int, string) {
		if r.Method == "POST" {
			return 409, `{"type":"CANCELLABLE_AMOUNT_CONSISTENCY_BROKEN"}`
		}
		return 200, `{"status":"CANCELLED","channel":{"type":"LIVE"},"id":"o_2","currency":"KRW","amount":{"total":4900,"cancelled":4900}}`
	})
	if got, err := p2.Cancel(context.Background(), CancelRequest{ProviderKey: "o_2"}); err != nil || got.State != PayCanceled {
		t.Fatalf("다 취소된 결제 %+v %v", got, err)
	}
}

// 답을 놓친 부분 취소를 다시 눌러도 같은 금액이 두 번 나가지 않는다
func TestPortOnePartialCancelRetry(t *testing.T) {
	canceled, posts := 0, 0
	p, _ := newFakePortOne(t, func(r *http.Request, _ string) (int, string) {
		if r.Method == "POST" {
			posts++
			canceled += 1000
			return 502, "bad gateway" // 처리는 됐는데 답을 놓쳤다
		}
		st := "PAID"
		if canceled > 0 {
			st = "PARTIAL_CANCELLED"
		}
		return 200, `{"status":"` + st + `","channel":{"type":"LIVE"},"id":"o_1","currency":"KRW","amount":{"total":4900,"cancelled":` + strconv.Itoa(canceled) + `}}`
	})
	req := CancelRequest{ProviderKey: "o_1", Amount: 1000, Payment: Payment{Amount: 4900}}
	if _, err := p.Cancel(context.Background(), req); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("답을 놓친 취소 %v", err)
	}
	if got, err := p.Cancel(context.Background(), req); err != nil || got.Balance != 3900 || posts != 1 {
		t.Fatalf("다시 누름 %+v %v 취소 %d번", got, err, posts)
	}
	req.Payment.Cancels = []PayCancel{{Amount: 1000}} // 반영한 뒤의 새 부분 취소는 나간다
	_, _ = p.Cancel(context.Background(), req)
	if posts != 2 {
		t.Fatalf("새 부분 취소 %d", posts)
	}
}

func TestPortOneDecodeStates(t *testing.T) {
	va := `{"status":"VIRTUAL_ACCOUNT_ISSUED","channel":{"type":"LIVE"},"id":"o_3","currency":"KRW","amount":{"total":10000},
		"method":{"type":"PaymentMethodVirtualAccount","accountNumber":"110-123","expiredAt":"2026-12-20T14:59:59Z"}}`
	got, err := portOneDecode([]byte(va))
	if err != nil || got.State != PayWaitingDeposit || got.DepositDue.IsZero() || strings.Contains(string(got.Raw), "110-123") {
		t.Fatalf("가상 계좌 %+v %v", got, err)
	}
	if _, err := portOneDecode([]byte(`{"status":"WHO_KNOWS","id":"o","amount":{"total":1}}`)); err == nil {
		t.Fatal("모르는 상태")
	}
	got, err = portOneDecode([]byte(`{"status":"FAILED","channel":{"type":"LIVE"},"id":"o_4","currency":"USD","amount":{"total":1050},"failure":{"pgCode":"LIMIT"}}`))
	if err != nil || got.State != PayFailed || got.FailCode != "LIMIT" || got.Amount != 1050 || got.Currency != "USD" {
		t.Fatalf("실패 %+v %v", got, err)
	}
}

func portOneSign(secret []byte, id, ts string, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(id + "." + ts + "."))
	m.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func TestPortOneWebhook(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	oldKey, newKey := []byte("old-secret-bytes"), []byte("new-secret-bytes")
	p := NewPortOne(PortOneConfig{WebhookSecrets: []string{"whsec_" + base64.StdEncoding.EncodeToString(oldKey), base64.StdEncoding.EncodeToString(newKey)},
		Now: func() time.Time { return now }})
	body := []byte(`{"type":"Transaction.Paid","timestamp":"2026-12-19T00:00:00Z","data":{"storeId":"s","paymentId":"o_abc","transactionId":"t"}}`)
	ts := strconv.FormatInt(now.Unix(), 10)
	h := http.Header{}
	h.Set("webhook-id", "msg_1")
	h.Set("webhook-timestamp", ts)
	h.Set("webhook-signature", "v1,AAAA "+portOneSign(newKey, "msg_1", ts, body))
	hint, err := p.ParseWebhook(h, body)
	if err != nil || hint.ProviderKey != "o_abc" || hint.OrderID != "o_abc" || hint.DedupID != "msg_1" || hint.Kind != "Transaction.Paid" {
		t.Fatalf("웹훅 %+v %v", hint, err)
	}
	// 옛 키로도 받는다(바꾸는 동안)
	h.Set("webhook-signature", portOneSign(oldKey, "msg_1", ts, body))
	if _, err := p.ParseWebhook(h, body); err != nil {
		t.Fatalf("옛 키 %v", err)
	}
	// 본문이 바뀜, 시각이 5분 넘게 차이, 서명 없음
	if _, err := p.ParseWebhook(h, append(body, ' ')); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("바뀐 본문 %v", err)
	}
	old := strconv.FormatInt(now.Add(-6*time.Minute).Unix(), 10)
	h.Set("webhook-timestamp", old)
	h.Set("webhook-signature", portOneSign(newKey, "msg_1", old, body))
	if _, err := p.ParseWebhook(h, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("오래된 시각 %v", err)
	}
	if _, err := p.ParseWebhook(http.Header{}, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("서명 없음 %v", err)
	}
	// 시크릿이 없으면 서명을 보지 않는다. 구버전 본문
	open := NewPortOne(PortOneConfig{})
	hint, err = open.ParseWebhook(http.Header{}, []byte(`{"payment_id":"o_old","tx_id":"t","status":"Paid"}`))
	if err != nil || hint.ProviderKey != "o_old" || !strings.HasPrefix(hint.DedupID, "sha256:") || hint.Kind != "legacy:Paid" {
		t.Fatalf("구버전 %+v %v", hint, err)
	}
	// 풀 수 없는 시크릿만 있으면 검증을 끄지 않고 거절한다
	if _, err = NewPortOne(PortOneConfig{WebhookSecrets: []string{"whsec_***"}}).ParseWebhook(http.Header{}, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("틀린 시크릿 %v", err)
	}
	// 빌링키 이벤트는 결제 번호가 없다
	hint, err = open.ParseWebhook(http.Header{}, []byte(`{"type":"BillingKey.Issued","data":{"billingKey":"bk"}}`))
	if err != nil || hint.ProviderKey != "" || hint.Kind != "BillingKey.Issued" {
		t.Fatalf("빌링키 이벤트 %+v %v", hint, err)
	}
}

// 결제창은 앱에서 열린다. 어느 채널로 결제했는지는 조회 응답의 channel.type으로만 안다
func TestPortOneChannelEnv(t *testing.T) {
	for channel, want := range map[string]Env{`,"channel":{"type":"LIVE"}`: EnvProduction, `,"channel":{"type":"TEST"}`: EnvSandbox,
		`,"channel":{"type":"X"}`: "", `,"channel":{}`: "", ``: ""} {
		p, _ := newFakePortOne(t, func(*http.Request, string) (int, string) {
			return 200, `{"status":"PAID","id":"o_1","currency":"KRW","amount":{"total":4900}` + channel + `}`
		})
		got, err := p.Get(context.Background(), "o_1")
		if want == "" && err == nil || want != "" && (err != nil || got.Env != want) {
			t.Errorf("%q: %q %v", channel, got.Env, err)
		}
	}
}
