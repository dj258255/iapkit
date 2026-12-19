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
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMinorMajor(t *testing.T) {
	cases := []struct {
		cur   string
		minor int64
		major string
	}{
		{"KRW", 4900, "4900"}, {"KRW", 0, "0"}, {"JPY", 120, "120"},
		{"USD", 1050, "10.50"}, {"USD", 5, "0.05"}, {"USD", 100, "1.00"},
		{"KWD", 1234, "1.234"}, {"KWD", 7, "0.007"},
	}
	for _, c := range cases {
		got, err := MajorString(c.minor, c.cur)
		if err != nil || got != c.major {
			t.Errorf("MajorString(%d %s) = %q %v, %q여야 한다", c.minor, c.cur, got, err, c.major)
		}
		back, err := MinorFrom(got, c.cur)
		if err != nil || back != c.minor {
			t.Errorf("왕복 %s %s: %d %v", c.major, c.cur, back, err)
		}
	}
	// 공급자는 끝의 0을 빼고 줄 수 있다
	for in, want := range map[string]int64{"10.5": 1050, "10": 1000, "0.1": 10} {
		if got, err := MinorFrom(in, "USD"); err != nil || got != want {
			t.Errorf("MinorFrom(%q USD) = %d %v", in, got, err)
		}
	}
	// 반올림하지 않는다: 통화보다 자릿수가 많거나 모양이 틀리면 오류
	for _, bad := range []string{"10.505", "-1", "1e3", "", ".5", "5.", "abc"} {
		if _, err := MinorFrom(bad, "USD"); err == nil {
			t.Errorf("MinorFrom(%q)는 오류여야 한다", bad)
		}
	}
	if _, err := MinorFrom("1.5", "KRW"); err == nil {
		t.Error("원에 소수점은 오류여야 한다")
	}
	if _, err := MajorString(100, "XYZ"); err == nil {
		t.Error("모르는 통화는 오류여야 한다")
	}
}

// fakeToss는 토스 결제 API를 흉내 낸다(문서의 칸 이름 그대로). 요청을 기록한다
type fakeToss struct {
	mu   sync.Mutex
	reqs []*http.Request
	body []string
	// 경로별 응답(상태, 본문)
	reply func(r *http.Request, body string) (int, string)
}

func (f *fakeToss) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, r)
	f.body = append(f.body, string(b))
	f.mu.Unlock()
	code, out := f.reply(r, string(b))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, out)
}

const tossDone = `{"version":"2022-11-16","paymentKey":"pk_1","type":"NORMAL","orderId":"ord_123456","orderName":"선반 1칸",
 "currency":"KRW","method":"카드","totalAmount":4900,"balanceAmount":3900,"status":"PARTIAL_CANCELED",
 "requestedAt":"2026-12-18T10:00:00+09:00","approvedAt":"2026-12-18T10:00:05+09:00","secret":null,"country":"KR",
 "card":{"number":"12345678****000*"},
 "cancels":[{"cancelAmount":1000,"cancelReason":"부분 환불","canceledAt":"2026-12-18T11:00:00+09:00","transactionKey":"tk_1","cancelStatus":"DONE"}]}`

func TestTossConfirmAndDecode(t *testing.T) {
	f := &fakeToss{reply: func(r *http.Request, _ string) (int, string) { return 200, tossDone }}
	srv := httptest.NewServer(f)
	defer srv.Close()
	tc := NewToss(TossConfig{SecretKey: "\ufefftest_sk_abc ", BaseURL: srv.URL})
	p, err := tc.Confirm(context.Background(), ConfirmRequest{ProviderKey: "pk_1", OrderID: "ord_123456", Amount: 4900, Currency: "KRW", IdempotencyKey: "confirm:ord_123456"})
	if err != nil {
		t.Fatal(err)
	}
	r := f.reqs[0]
	if r.Method != "POST" || r.URL.Path != "/v1/payments/confirm" {
		t.Fatalf("요청: %s %s", r.Method, r.URL.Path)
	}
	// 키 뒤에 콜론, BOM과 공백은 지운다
	if got := r.Header.Get("Authorization"); got != "Basic "+base64.StdEncoding.EncodeToString([]byte("test_sk_abc:")) {
		t.Fatalf("인증 헤더: %s", got)
	}
	if r.Header.Get("Idempotency-Key") != "confirm:ord_123456" {
		t.Fatal("멱등 키가 없다")
	}
	var sent map[string]any
	dec := json.NewDecoder(strings.NewReader(f.body[0]))
	dec.UseNumber()
	_ = dec.Decode(&sent)
	if sent["paymentKey"] != "pk_1" || sent["orderId"] != "ord_123456" || sent["amount"] != json.Number("4900") {
		t.Fatalf("본문: %s", f.body[0])
	}
	if p.State != PayPartialCanceled || p.Amount != 4900 || p.Balance != 3900 || p.Canceled() != 1000 || p.Method != "카드" ||
		p.Country != "KR" || p.Cancels[0].Key != "tk_1" || p.ApprovedAt.IsZero() || len(p.Raw) == 0 || strings.Contains(string(p.Raw), "12345678") {
		t.Fatalf("해석: %+v", p)
	}
}

func TestTossErrors(t *testing.T) {
	cases := []struct {
		status  int
		body    string
		unknown bool
		final   bool
		missing bool
	}{
		{409, `{"code":"IDEMPOTENT_REQUEST_PROCESSING","message":"이전 멱등 요청이 처리중입니다."}`, true, false, false},
		{400, `{"code":"ALREADY_PROCESSED_PAYMENT","message":"이미 처리된 결제 입니다."}`, true, false, false},
		{400, `{"code":"PROVIDER_ERROR","message":"일시적인 오류"}`, true, false, false},
		{500, `{"code":"FAILED_INTERNAL_SYSTEM_PROCESSING","message":"x"}`, true, false, false},
		{502, `<html>bad gateway</html>`, true, false, false},
		{429, `{"code":"TOO_MANY_REQUESTS","message":"x"}`, true, false, false},
		{401, `{"code":"UNAUTHORIZED_KEY","message":"x"}`, true, false, false},
		{403, `{"code":"REJECT_CARD_PAYMENT","message":"한도초과 혹은 잔액부족으로 결제에 실패했습니다."}`, false, true, false},
		{403, `{"code":"NOT_CANCELABLE_AMOUNT","message":"x"}`, false, true, false},
		{404, `{"code":"NOT_FOUND_PAYMENT","message":"x"}`, false, false, true},
	}
	for _, c := range cases {
		srv := httptest.NewServer(&fakeToss{reply: func(*http.Request, string) (int, string) { return c.status, c.body }})
		tc := NewToss(TossConfig{SecretKey: "test_sk_x", BaseURL: srv.URL})
		_, err := tc.Confirm(context.Background(), ConfirmRequest{ProviderKey: "k", OrderID: "ord_123456", Amount: 1, Currency: "KRW"})
		srv.Close()
		if errors.Is(err, ErrPaymentUnknown) != c.unknown || IsPaymentFinal(err) != c.final || errors.Is(err, ErrNotFound) != c.missing {
			t.Errorf("%d %s: %v", c.status, c.body, err)
		}
	}
	// 연결이 끊기면 결과를 모른다(보냈는지 모름)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		c.Close()
	}))
	defer srv.Close()
	_, err := NewToss(TossConfig{SecretKey: "k", BaseURL: srv.URL}).Get(context.Background(), "pk")
	if !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("끊김: %v", err)
	}
}

func TestTossCancel(t *testing.T) {
	f := &fakeToss{reply: func(*http.Request, string) (int, string) { return 200, tossDone }}
	srv := httptest.NewServer(f)
	defer srv.Close()
	tc := NewToss(TossConfig{SecretKey: "k", BaseURL: srv.URL})
	if _, err := tc.Cancel(context.Background(), CancelRequest{ProviderKey: "pk/1", Amount: 1000, Currency: "KRW", Reason: "부분 환불", IdempotencyKey: "cancel:1:1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tc.Cancel(context.Background(), CancelRequest{ProviderKey: "pk_1", Currency: "KRW", Reason: "전액"}); err != nil {
		t.Fatal(err)
	}
	// 음수는 전액 취소로 바뀌지 않고 거절된다(요청을 보내지 않는다)
	if _, err := tc.Cancel(context.Background(), CancelRequest{ProviderKey: "pk_1", Amount: -1, Currency: "KRW", Reason: "x"}); err == nil || len(f.reqs) != 2 {
		t.Fatalf("음수 취소: %v, 요청 %d", err, len(f.reqs))
	}
	if _, err := NewFakePG("toss").Cancel(context.Background(), CancelRequest{ProviderKey: "x", Amount: -1}); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("가짜 음수 취소: %v", err)
	}
	if f.reqs[0].URL.EscapedPath() != "/v1/payments/pk%2F1/cancel" || !strings.Contains(f.body[0], `"cancelAmount":1000`) {
		t.Fatalf("부분 취소: %s %s", f.reqs[0].URL.EscapedPath(), f.body[0])
	}
	if strings.Contains(f.body[1], "cancelAmount") || !strings.Contains(f.body[1], `"cancelReason":"전액"`) {
		t.Fatalf("전액 취소에 금액이 있다: %s", f.body[1])
	}
}

func TestTossVirtualAccountAndUnknownStatus(t *testing.T) {
	va := `{"paymentKey":"pk_va","orderId":"ord_va0001","status":"WAITING_FOR_DEPOSIT","method":"가상계좌","totalAmount":4900,"balanceAmount":4900,
	 "currency":"KRW","secret":"ps_secret","virtualAccount":{"accountNumber":"X","dueDate":"2026-12-20T23:59:59"}}`
	p, err := NewToss(TossConfig{SecretKey: "k"}).decode([]byte(va))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(p.Raw), "ps_secret") || strings.Contains(string(p.Raw), "accountNumber") || !strings.Contains(string(p.Raw), "dueDate") {
		t.Fatalf("저장할 원본에 비밀 값이 남았다: %s", p.Raw)
	}
	if NewToss(TossConfig{SecretKey: "test_sk_x"}).Env() != EnvSandbox || NewToss(TossConfig{SecretKey: "live_sk_x"}).Env() != EnvProduction {
		t.Fatal("키 앞머리로 환경을 정해야 한다")
	}
	if p.State != PayWaitingDeposit || p.DepositSecret != "ps_secret" || !p.DepositDue.Equal(time.Date(2026, 12, 20, 23, 59, 59, 0, kst)) {
		t.Fatalf("가상 계좌: %+v", p)
	}
	if _, err := NewToss(TossConfig{SecretKey: "k"}).decode([]byte(`{"paymentKey":"x","status":"WHAT","totalAmount":1}`)); err == nil {
		t.Fatal("모르는 상태는 오류여야 한다(조용히 지급하지 않는다)")
	}
}

func TestTossWebhook(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, kst)
	key := []byte("security-key")
	tc := NewToss(TossConfig{SecretKey: "k", WebhookKeys: [][]byte{[]byte("old"), key}, Now: func() time.Time { return now }})
	body := []byte(`{"eventType":"PAYMENT_STATUS_CHANGED","createdAt":"2026-12-18T12:00:00.000000","data":{"paymentKey":"pk_1","orderId":"ord_123456","status":"DONE"}}`)
	sign := func(b []byte, at string, k []byte) string {
		m := hmac.New(sha256.New, k)
		m.Write(append(append(append([]byte{}, b...), ':'), at...))
		return "v1:" + base64.StdEncoding.EncodeToString(m.Sum(nil))
	}
	at := "2026-12-18T12:00:30+09:00"
	h := http.Header{}
	h.Set("tosspayments-webhook-transmission-time", at)
	h.Set("tosspayments-webhook-signature", "v1:AAAA,"+sign(body, at, key))
	hint, err := tc.ParseWebhook(h, body)
	if err != nil {
		t.Fatal(err)
	}
	if hint.ProviderKey != "pk_1" || hint.OrderID != "ord_123456" || !strings.HasPrefix(hint.DedupID, "sha256:") {
		t.Fatalf("hint: %+v", hint)
	}
	// 같은 본문은 같은 중복 값(다시 보내도 transmission-id만 바뀐다)
	again, _ := tc.ParseWebhook(h, body)
	if again.DedupID != hint.DedupID {
		t.Fatal("같은 본문인데 중복 값이 다르다")
	}
	// 본문을 바꾸면, 시각이 6분 어긋나면, 서명이 없으면 거절
	if _, err := tc.ParseWebhook(h, []byte(strings.Replace(string(body), "pk_1", "pk_2", 1))); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("바뀐 본문: %v", err)
	}
	old := "2026-12-18T11:54:00+09:00"
	h2 := http.Header{}
	h2.Set("tosspayments-webhook-transmission-time", old)
	h2.Set("tosspayments-webhook-signature", sign(body, old, key))
	if _, err := tc.ParseWebhook(h2, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("오래된 시각: %v", err)
	}
	if _, err := tc.ParseWebhook(http.Header{}, body); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("서명 없음: %v", err)
	}
	// 서명 키를 주지 않으면 서명을 보지 않는다(조회로 다시 읽는다)
	open := NewToss(TossConfig{SecretKey: "k"})
	if _, err := open.ParseWebhook(http.Header{}, body); err != nil {
		t.Fatal(err)
	}
	// 가상 계좌 입금: 결제 키 없이 주문 번호와 secret
	dep, err := open.ParseWebhook(http.Header{}, []byte(`{"createdAt":"2026-12-18T12:00:00.000000","secret":"ps_secret","status":"DONE","transactionKey":"tk","orderId":"ord_va0001"}`))
	if err != nil || dep.Kind != "DEPOSIT_CALLBACK" || dep.OrderID != "ord_va0001" || dep.DepositSecret != "ps_secret" || dep.ProviderKey != "" {
		t.Fatalf("입금 알림: %+v %v", dep, err)
	}
	// 모르는 종류는 Kind만
	other, err := open.ParseWebhook(http.Header{}, []byte(`{"eventType":"BILLING_DELETED","data":{}}`))
	if err != nil || other.Kind != "BILLING_DELETED" || other.ProviderKey != "" {
		t.Fatalf("모르는 종류: %+v %v", other, err)
	}
	if _, err := open.ParseWebhook(http.Header{}, []byte(`not json`)); !errors.Is(err, ErrBadNotice) {
		t.Fatalf("형식: %v", err)
	}
}

// 가짜 PG가 인터페이스를 따르는지(컴파일 확인)
var _ PaymentProvider = (*Toss)(nil)
var _ Preparer = (*Toss)(nil)
var _ OrderLookup = (*Toss)(nil)
var _ Preparer = (*FakePG)(nil)
var _ OrderLookup = (*FakePG)(nil)

func TestTossPrepareAndOrderLookup(t *testing.T) {
	tc := NewToss(TossConfig{SecretKey: "k"})
	c, err := tc.Prepare(context.Background(), CheckoutRequest{OrderID: "o_123456", Method: MethodCard})
	if err != nil || c.Params["method"] != "CARD" || c.URL != "" || c.ProviderKey != "" {
		t.Fatalf("카드 바로: %+v %v", c, err)
	}
	if _, err := tc.Prepare(context.Background(), CheckoutRequest{Method: "crypto"}); !errors.Is(err, ErrUnsupportedMethod) {
		t.Fatalf("모르는 수단: %v", err)
	}
	f := &fakeToss{reply: func(r *http.Request, _ string) (int, string) { return 200, tossDone }}
	srv := httptest.NewServer(f)
	defer srv.Close()
	if _, err := NewToss(TossConfig{SecretKey: "k", BaseURL: srv.URL}).GetByOrder(context.Background(), "ord_123456"); err != nil || f.reqs[0].URL.Path != "/v1/payments/orders/ord_123456" {
		t.Fatalf("주문 번호 조회: %v %s", err, f.reqs[0].URL.Path)
	}
}

var _ PaymentProvider = (*FakePG)(nil)

// 연결이 끊긴 청구의 오류 문장에 빌링키가 들어가지 않는다(주소에 키가 있다)
func TestTossBillingKeyNotInErrors(t *testing.T) {
	tc := NewToss(TossConfig{SecretKey: "test_sk_x", BaseURL: "http://127.0.0.1:1"})
	_, err := tc.ChargeBillingKey(context.Background(), BillingChargeRequest{Key: "bk_SECRET_VALUE", CustomerRef: "ck_aaaaaaaaaaaaaaaaaaaaaa",
		OrderID: "b_1", OrderName: "x", Amount: 1000, Currency: "KRW", IdempotencyKey: "renew:a:1:1"})
	if !errors.Is(err, ErrPaymentUnknown) || strings.Contains(err.Error(), "bk_SECRET_VALUE") {
		t.Fatalf("오류 %v", err)
	}
	err = tc.DeleteBillingKey(context.Background(), "bk_SECRET_VALUE", "ck_aaaaaaaaaaaaaaaaaaaaaa")
	if err == nil || strings.Contains(err.Error(), "bk_SECRET_VALUE") {
		t.Fatalf("삭제 오류 %v", err)
	}
	if tossLogPath("/v1/billing/authorizations/issue") != "/v1/billing/authorizations/issue" {
		t.Fatal("발급 경로까지 지웠다")
	}
}
