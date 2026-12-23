package iap

import (
	"context"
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

var _ PaymentProvider = (*NicePay)(nil)
var _ Preparer = (*NicePay)(nil)
var _ OrderLookup = (*NicePay)(nil)
var _ WebhookAcker = (*NicePay)(nil)

func niceBody(status string, balance int64, extra string) string {
	return `{"resultCode":"0000","resultMsg":"정상 처리되었습니다.","tid":"nictest00m0101","orderId":"o_abc","ediDate":"2026-12-19T10:00:00.000+0900",
		"status":"` + status + `","paidAt":"2026-12-19T10:00:01.000+0900","payMethod":"card","amount":4900,"balanceAmt":` + strconv.FormatInt(balance, 10) + `,
		"currency":"KRW","buyerEmail":"a@b.c","card":{"cardNum":"1234****"}` + extra + `}`
}

func newFakeNice(t *testing.T, reply func(r *http.Request, body map[string]any) (int, string)) (*NicePay, *[]*http.Request, *[]map[string]any) {
	var reqs []*http.Request
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		reqs, bodies = append(reqs, r), append(bodies, m)
		code, out := reply(r, m)
		w.WriteHeader(code)
		io.WriteString(w, out)
	}))
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	return NewNicePay(NicePayConfig{ClientKey: "ck", SecretKey: "sk", Sandbox: true, ReturnURL: "https://app.example/nice/return", BaseURL: srv.URL,
		Now: func() time.Time { return now }}), &reqs, &bodies
}

func TestNicePayConfirm(t *testing.T) {
	n, reqs, bodies := newFakeNice(t, func(*http.Request, map[string]any) (int, string) { return 200, niceBody("paid", 4900, "") })
	c, err := n.Prepare(context.Background(), CheckoutRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", OrderName: "책갈피", Method: MethodCard})
	if err != nil || c.ProviderKey != "" || c.Params["clientId"] != "ck" || c.Params["method"] != "card" || c.Params["amount"] != "4900" ||
		c.Params["returnUrl"] != "https://app.example/nice/return" {
		t.Fatalf("Prepare %+v %v", c, err)
	}
	if _, err := n.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Amount: 1, Currency: "USD"}); err == nil {
		t.Fatal("원화만")
	}
	sig := niceHash("atok", "ck", "4900", "sk")
	got, err := n.Confirm(context.Background(), ConfirmRequest{ProviderKey: "nictest00m0101", OrderID: "o_abc", Amount: 4900, Currency: "KRW",
		Params: map[string]string{"authToken": "atok", "signature": sig, "authResultCode": "0000"}})
	if err != nil || got.State != PayPaid || got.Amount != 4900 || got.OrderID != "o_abc" || got.ApprovedAt.IsZero() || got.Balance != 4900 {
		t.Fatalf("Confirm %+v %v", got, err)
	}
	r, b := (*reqs)[0], (*bodies)[0]
	edi := "2026-12-19T01:00:00Z"
	if r.URL.Path != "/v1/payments/nictest00m0101" || b["ediDate"] != edi || b["signData"] != niceHash("nictest00m0101", "4900", edi, "sk") ||
		!strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
		t.Fatalf("승인 요청 %s %v", r.URL.Path, b)
	}
	if strings.Contains(string(got.Raw), "a@b.c") || strings.Contains(string(got.Raw), "1234****") {
		t.Fatalf("원본 지우기 %s", got.Raw)
	}
	// 금액을 바꾼 인증 결과(서명이 다른 금액으로 만들어짐)는 승인하지 않는다
	if _, err := n.Confirm(context.Background(), ConfirmRequest{ProviderKey: "t", OrderID: "o_abc", Amount: 4900,
		Params: map[string]string{"authToken": "atok", "signature": niceHash("atok", "ck", "100", "sk")}}); !IsPaymentFinal(err) {
		t.Fatalf("바뀐 금액 %v", err)
	}
	if _, err := n.Confirm(context.Background(), ConfirmRequest{ProviderKey: "t", Params: map[string]string{"authToken": "a", "authResultCode": "9999"}}); !IsPaymentFinal(err) {
		t.Fatalf("인증 실패 %v", err)
	}
	// 대조가 다시 부르면(결제창 값 없음) 조회만 한다
	before := len(*reqs)
	if got, err := n.Confirm(context.Background(), ConfirmRequest{ProviderKey: "nictest00m0101", OrderID: "o_abc"}); err != nil || got.State != PayPaid ||
		(*reqs)[before].Method != "GET" {
		t.Fatalf("다시 부름 %+v %v", got, err)
	}
}

func TestNicePayErrorsAndLookup(t *testing.T) {
	cases := []struct {
		code  int
		body  string
		check func(error) bool
	}{
		{200, `{"resultCode":"A123","resultMsg":"한도초과"}`, IsPaymentFinal},
		{500, ``, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{200, `not json`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{401, `{"resultCode":"U104"}`, func(e error) bool { return errors.Is(e, ErrPaymentUnknown) }},
		{404, `{"resultCode":"P001","resultMsg":"없음"}`, func(e error) bool { return errors.Is(e, ErrNotFound) }},
	}
	for _, c := range cases {
		n, _, _ := newFakeNice(t, func(*http.Request, map[string]any) (int, string) { return c.code, c.body })
		if _, err := n.Get(context.Background(), "t"); !c.check(err) {
			t.Fatalf("%d %s: %v", c.code, c.body, err)
		}
	}
	// 주문 번호 조회: 오늘(KST)에 없으면 어제
	n, reqs, _ := newFakeNice(t, func(r *http.Request, _ map[string]any) (int, string) {
		if r.URL.Query().Get("orderDate") == "20261219" {
			return 200, `{"resultCode":"P001","resultMsg":"없음"}`
		}
		return 200, niceBody("paid", 4900, "")
	})
	if got, err := n.GetByOrder(context.Background(), "o_abc"); err != nil || got.ProviderKey != "nictest00m0101" || len(*reqs) != 2 ||
		(*reqs)[1].URL.Query().Get("orderDate") != "20261218" || (*reqs)[0].URL.Path != "/v1/payments/find/o_abc" {
		t.Fatalf("주문 번호 조회 %+v %v", got, err)
	}
}

func TestNicePayCancelAndDecode(t *testing.T) {
	canceled := false
	n, reqs, bodies := newFakeNice(t, func(r *http.Request, _ map[string]any) (int, string) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			if canceled {
				return 200, `{"resultCode":"2015","resultMsg":"이미 처리된 취소"}`
			}
			canceled = true
		}
		if canceled {
			return 200, niceBody("partialCancelled", 3900, `,"cancels":[{"tid":"c1","amount":1000,"cancelledAt":"2026-12-19T11:00:00.000+0900","reason":"r"}]`)
		}
		return 200, niceBody("paid", 4900, "")
	})
	req := CancelRequest{ProviderKey: "nictest00m0101", Amount: 1000, Reason: "r", IdempotencyKey: "cancel:7:auto", Payment: Payment{Amount: 4900}}
	got, err := n.Cancel(context.Background(), req)
	if err != nil || got.State != PayPartialCanceled || got.Balance != 3900 || len(got.Cancels) != 1 || got.Cancels[0].At.IsZero() {
		t.Fatalf("부분 취소 %+v %v", got, err)
	}
	b := (*bodies)[0]
	if (*reqs)[0].URL.Path != "/v1/payments/nictest00m0101/cancel" || b["cancelAmt"].(float64) != 1000 || len(b["orderId"].(string)) > 64 || b["orderId"] == "" {
		t.Fatalf("취소 요청 %v", b)
	}
	// 같은 취소를 다시 보내면 같은 orderId라 나이스가 받지 않는다 → 지금 상태(취소됨)를 준다
	if got, err := n.Cancel(context.Background(), req); err != nil || got.State != PayPartialCanceled || (*bodies)[1]["orderId"] != b["orderId"] {
		t.Fatalf("다시 취소 %+v %v", got, err)
	}
	// 전에 반영한 부분 취소만 있으면 이번 취소는 거절된 것이다
	req.Payment.Cancels, req.Reason = []PayCancel{{Amount: 1000}}, strings.Repeat("가", 40)
	if _, err := n.Cancel(context.Background(), req); !IsPaymentFinal(err) {
		t.Fatalf("거절된 새 취소 %v", err)
	}
	if s := (*bodies)[len(*bodies)-2]["reason"]; s != strings.Repeat("가", 33) {
		t.Fatalf("사유 %v", s)
	}
	if _, err := n.Cancel(context.Background(), CancelRequest{ProviderKey: "t", Amount: -1}); !IsPaymentFinal(err) {
		t.Fatalf("음수 %v", err)
	}
	va, err := niceDecode([]byte(`{"resultCode":"0000","tid":"t","orderId":"o","status":"ready","payMethod":"vbank","amount":10000,"paidAt":"0",
		"vbank":{"vbankNumber":"123","vbankExpDate":"2026-12-20T23:59:59.000+0900"}}`))
	if err != nil || va.State != PayWaitingDeposit || va.DepositDue.IsZero() || !va.ApprovedAt.IsZero() || strings.Contains(string(va.Raw), `"123"`) {
		t.Fatalf("가상 계좌 %+v %v", va, err)
	}
	if _, err := niceDecode([]byte(`{"status":"who"}`)); err == nil {
		t.Fatal("모르는 상태")
	}
}

func TestNicePayWebhook(t *testing.T) {
	n := NewNicePay(NicePayConfig{ClientKey: "ck", SecretKey: "sk"})
	ct, body := n.WebhookAck()
	if body != "OK" || !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("답 %q %q", ct, body)
	}
	sig := niceHash("nictest00m0101", "4900", "2026-12-19T10:00:00.000+0900", "sk")
	ok := []byte(strings.Replace(niceBody("paid", 4900, ""), `"status"`, `"signature":"`+sig+`","status"`, 1))
	hint, err := n.ParseWebhook(nil, ok)
	if err != nil || hint.ProviderKey != "nictest00m0101" || hint.OrderID != "o_abc" || !strings.HasPrefix(hint.DedupID, "sha256:") || hint.Kind != "paid" {
		t.Fatalf("웹훅 %+v %v", hint, err)
	}
	if _, err := n.ParseWebhook(nil, []byte(strings.Replace(string(ok), `"amount":4900`, `"amount":49000`, 1))); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("바뀐 금액 %v", err)
	}
	if _, err := n.ParseWebhook(nil, []byte(niceBody("paid", 4900, ""))); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("서명 없음 %v", err)
	}
}
