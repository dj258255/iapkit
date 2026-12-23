package iap

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

var _ PaymentProvider = (*Inicis)(nil)
var _ Preparer = (*Inicis)(nil)
var _ OrderLookup = (*Inicis)(nil)
var _ WebhookAcker = (*Inicis)(nil)

func sha256Hex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func sha512Hex(s string) string { h := sha512.Sum512([]byte(s)); return hex.EncodeToString(h[:]) }

// fakeInicis는 결제 센터(승인 · 망취소)와 INIAPI를 한 서버로 흉내 낸다
type fakeInicis struct {
	mu       sync.Mutex
	approve  func(w http.ResponseWriter, f url.Values)
	netCan   func(w http.ResponseWriter, f url.Values)
	api      func(w http.ResponseWriter, path string, body map[string]any, data string)
	forms    []url.Values
	paths    []string
	apiCalls []map[string]any
}

func newFakeInicis(t *testing.T) (*Inicis, *fakeInicis, *httptest.Server) {
	f := &fakeInicis{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		switch r.URL.Path {
		case "/api/payAuth", "/api/netCancel":
			form, _ := url.ParseQuery(string(b))
			f.mu.Lock()
			f.forms = append(f.forms, form)
			f.mu.Unlock()
			if r.URL.Path == "/api/payAuth" {
				f.approve(w, form)
			} else {
				f.netCan(w, form)
			}
		default:
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			f.mu.Lock()
			f.apiCalls = append(f.apiCalls, m)
			f.mu.Unlock()
			var raw struct {
				Data json.RawMessage `json:"data"`
			}
			_ = json.Unmarshal(b, &raw)
			f.api(w, r.URL.Path, m, string(raw.Data))
		}
	}))
	t.Cleanup(srv.Close)
	now := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC) // KST 10:00
	n := NewInicis(InicisConfig{MID: "INIpayTest", SignKey: "test-sign-key", APIKey: "test-api-key", ClientIP: "10.0.0.1", Sandbox: true,
		ReturnURL: "https://app.example/inicis/return", APIBaseURL: srv.URL, Now: func() time.Time { return now }})
	// 시험 서버는 http 127.0.0.1이라 도메인 검사는 따로 시험하고 여기서는 시험 서버 주소만 받는다
	n.allowURL = func(u *url.URL, idc string) bool { return u.Host == strings.TrimPrefix(srv.URL, "http://") }
	return n, f, srv
}

func approvalJSON(oid string, price int, method string) string {
	return `{"resultCode":"0000","resultMsg":"성공","tid":"StdpayCARDINIpayTest20261219100001","MOID":"` + oid + `","TotPrice":"` + itoa(price) +
		`","payMethod":"` + method + `","applDate":"20261219","applTime":"100001","buyerEmail":"a@b.c","CARD_Num":"1234****","VACT_Date":"20261226","VACT_Time":"235959"}`
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func authParams(srv *httptest.Server) map[string]string {
	return map[string]string{"resultCode": "0000", "mid": "INIpayTest", "orderNumber": "o_abc", "authToken": "tok123", "idc_name": "stg",
		"authUrl": srv.URL + "/api/payAuth", "netCancelUrl": srv.URL + "/api/netCancel"}
}

func TestInicisPrepareSignatures(t *testing.T) {
	n, _, _ := newFakeInicis(t)
	c, err := n.Prepare(context.Background(), CheckoutRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", OrderName: "책갈피", Method: MethodCard})
	if err != nil {
		t.Fatal(err)
	}
	ts := "1797642000000" // 2026-12-19T01:00:00Z
	p := c.Params
	if c.ProviderKey != "" || p["timestamp"] != ts || p["mid"] != "INIpayTest" || p["price"] != "4900" || p["oid"] != "o_abc" || p["gopaymethod"] != "Card" ||
		p["currency"] != "WON" || p["returnUrl"] != "https://app.example/inicis/return" || p["acceptmethod"] != "centerCd(Y)" {
		t.Fatalf("params %+v", p)
	}
	if p["signature"] != sha256Hex("oid=o_abc&price=4900&timestamp="+ts) ||
		p["verification"] != sha256Hex("oid=o_abc&price=4900&signKey=test-sign-key&timestamp="+ts) ||
		p["mKey"] != sha256Hex("test-sign-key") {
		t.Fatalf("signatures %+v", p)
	}
	for k, v := range p {
		if strings.Contains(v, "test-sign-key") {
			t.Fatalf("signKey leaked in %s", k)
		}
	}
	if !strings.HasPrefix(p["stdjsUrl"], "https://stgstdpay.inicis.com/") {
		t.Fatalf("stdjsUrl %q", p["stdjsUrl"])
	}
	if _, err := n.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Amount: 1, Currency: "USD"}); err == nil {
		t.Fatal("원화만")
	}
	if _, err := n.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Amount: 1, Currency: "KRW", Method: MethodEasyPay}); !errors.Is(err, ErrUnsupportedMethod) {
		t.Fatalf("method %v", err)
	}
}

func TestInicisConfirmSuccess(t *testing.T) {
	n, f, srv := newFakeInicis(t)
	f.approve = func(w http.ResponseWriter, _ url.Values) { io.WriteString(w, approvalJSON("o_abc", 4900, "Card")) }
	got, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
	if err != nil || got.State != PayPaid || got.ProviderKey == "" || got.Amount != 4900 || got.OrderID != "o_abc" || got.Balance != 4900 || got.ApprovedAt.IsZero() {
		t.Fatalf("Confirm %+v %v", got, err)
	}
	if strings.Contains(string(got.Raw), "a@b.c") || strings.Contains(string(got.Raw), "1234****") {
		t.Fatalf("Raw에 개인 정보 %s", got.Raw)
	}
	form := f.forms[0]
	ts := "1797642000000"
	if form.Get("mid") != "INIpayTest" || form.Get("authToken") != "tok123" || form.Get("timestamp") != ts || form.Get("price") != "4900" || form.Get("format") != "JSON" ||
		form.Get("signature") != sha256Hex("authToken=tok123&timestamp="+ts) ||
		form.Get("verification") != sha256Hex("authToken=tok123&signKey=test-sign-key&timestamp="+ts) {
		t.Fatalf("approval form %v", form)
	}
	if len(f.forms) != 1 {
		t.Fatal("망취소를 부르면 안 된다")
	}
}

func TestInicisConfirmVirtualAccount(t *testing.T) {
	n, f, srv := newFakeInicis(t)
	f.approve = func(w http.ResponseWriter, _ url.Values) { io.WriteString(w, approvalJSON("o_abc", 4900, "VBank")) }
	got, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
	if err != nil || got.State != PayWaitingDeposit || got.DepositDue.IsZero() {
		t.Fatalf("vbank %+v %v", got, err)
	}
}

func TestInicisConfirmRejections(t *testing.T) {
	n, f, srv := newFakeInicis(t)
	f.approve = func(w http.ResponseWriter, _ url.Values) {
		io.WriteString(w, `{"resultCode":"V012","resultMsg":"카드 한도 초과"}`)
	}
	_, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
	var pe *PaymentError
	if !errors.As(err, &pe) || !pe.Final || pe.Code != "V012" || errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("approval fail %v", err)
	}
	if len(f.forms) != 1 {
		t.Fatalf("확정 거절에는 망취소를 부르지 않는다: %d", len(f.forms))
	}
	// 인증 단계 실패, 상점·주문 불일치, 토큰 없음은 이니시스를 부르지 않는다
	for name, mut := range map[string]func(m map[string]string){
		"auth":  func(m map[string]string) { m["resultCode"] = "01"; m["resultMsg"] = "사용자 취소" },
		"mid":   func(m map[string]string) { m["mid"] = "OTHER" },
		"order": func(m map[string]string) { m["orderNumber"] = "o_other" },
		"noRC":  func(m map[string]string) { delete(m, "resultCode") },
	} {
		p := authParams(srv)
		mut(p)
		before := len(f.forms)
		_, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: p})
		if !IsPaymentFinal(err) || len(f.forms) != before {
			t.Fatalf("%s: %v calls=%d", name, err, len(f.forms)-before)
		}
	}
}

func TestInicisConfirmDomainAllowList(t *testing.T) {
	n := NewInicis(InicisConfig{MID: "INIpayTest", SignKey: "k", Sandbox: true, Client: &http.Client{Transport: failTransport{t}}})
	base := map[string]string{"resultCode": "0000", "authToken": "tok", "idc_name": "stg", "authUrl": "https://stgstdpay.inicis.com/api/payAuth",
		"netCancelUrl": "https://stgstdpay.inicis.com/api/netCancel"}
	for name, mut := range map[string]func(m map[string]string){
		"evil host":    func(m map[string]string) { m["authUrl"] = "https://evil.example/api/payAuth" },
		"suffix trick": func(m map[string]string) { m["authUrl"] = "https://stgstdpay.inicis.com.evil.example/api/payAuth" },
		"userinfo":     func(m map[string]string) { m["authUrl"] = "https://stgstdpay.inicis.com@evil.example/api/payAuth" },
		"http":         func(m map[string]string) { m["authUrl"] = "http://stgstdpay.inicis.com/api/payAuth" },
		"production in sandbox": func(m map[string]string) {
			m["authUrl"] = "https://fcstdpay.inicis.com/api/payAuth"
			m["idc_name"] = "fc"
		},
		"idc mismatch": func(m map[string]string) { m["idc_name"] = "ks" },
		"port":         func(m map[string]string) { m["authUrl"] = "https://stgstdpay.inicis.com:8443/api/payAuth" },
		"empty":        func(m map[string]string) { delete(m, "authUrl") },
		"other path":   func(m map[string]string) { m["authUrl"] = "https://stgstdpay.inicis.com/stdjs/INIStdPay.js" },
		"dot path":     func(m map[string]string) { m["authUrl"] = "https://stgstdpay.inicis.com/api/x/../payAuth" },
		"query":        func(m map[string]string) { m["authUrl"] = "https://stgstdpay.inicis.com/api/payAuth?price=1" },
		"fragment":     func(m map[string]string) { m["authUrl"] = "https://stgstdpay.inicis.com/api/payAuth#x" },
	} {
		p := map[string]string{}
		for k, v := range base {
			p[k] = v
		}
		mut(p)
		_, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o", Amount: 100, Currency: "KRW", Params: p})
		var pe *PaymentError
		if !errors.As(err, &pe) || pe.Code != "BAD_AUTH_URL" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// 운영 설정은 운영 센터만, 스테이징은 받지 않는다
	prod := NewInicis(InicisConfig{MID: "m", SignKey: "k"})
	for host, want := range map[string]bool{"fcstdpay.inicis.com": true, "ksstdpay.inicis.com": true, "stgstdpay.inicis.com": false} {
		_, ok := prod.checkURL("https://"+host+"/api/payAuth", "", inicisApprovePath)
		if ok != want {
			t.Fatalf("prod %s = %v", host, ok)
		}
	}
	// 승인 주소는 맞고 망취소 주소만 틀리면 승인은 걸되 망취소를 걸지 못한다(여기서는 승인 호출이 실패하는 시험 전송이라 결과 모름)
}

type failTransport struct{ t *testing.T }

func (f failTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network down")
}

func TestInicisUnknownApprovalNetCancels(t *testing.T) {
	for name, approve := range map[string]func(w http.ResponseWriter, f url.Values){
		"5xx":      func(w http.ResponseWriter, _ url.Values) { w.WriteHeader(502) },
		"garbage":  func(w http.ResponseWriter, _ url.Values) { io.WriteString(w, "<html>oops</html>") },
		"no tid":   func(w http.ResponseWriter, _ url.Values) { io.WriteString(w, `{"resultCode":"0000","resultMsg":"ok"}`) },
		"mismatch": func(w http.ResponseWriter, _ url.Values) { io.WriteString(w, approvalJSON("o_abc", 100, "Card")) },
	} {
		t.Run(name, func(t *testing.T) {
			n, f, srv := newFakeInicis(t)
			f.approve = approve
			f.netCan = func(w http.ResponseWriter, _ url.Values) {
				io.WriteString(w, `{"resultCode":"0000","resultMsg":"망취소 성공"}`)
			}
			_, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
			if !IsPaymentFinal(err) || errors.Is(err, ErrPaymentUnknown) {
				t.Fatalf("망취소가 됐으면 확정 실패여야 한다: %v", err)
			}
			if len(f.forms) != 2 || f.paths[1] != "/api/netCancel" {
				t.Fatalf("망취소 호출 %v", f.paths)
			}
			nc := f.forms[1]
			if nc.Get("authToken") != "tok123" || nc.Get("signature") != sha256Hex("authToken=tok123&timestamp="+nc.Get("timestamp")) ||
				nc.Get("verification") != sha256Hex("authToken=tok123&signKey=test-sign-key&timestamp="+nc.Get("timestamp")) {
				t.Fatalf("망취소 서명 %v", nc)
			}
		})
	}
}

// 이미 지급한 다른 주문의 authToken을 다시 보내도 그 결제를 망취소하지 않는다
func TestInicisOtherOrderApprovalIsNotCanceled(t *testing.T) {
	n, f, srv := newFakeInicis(t)
	f.approve = func(w http.ResponseWriter, _ url.Values) {
		io.WriteString(w, approvalJSON("o_paid_before", 4900, "Card"))
	}
	f.netCan = func(w http.ResponseWriter, _ url.Values) { t.Error("망취소를 불렀다") }
	_, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
	var pe *PaymentError
	if !errors.As(err, &pe) || pe.Code != "BAD_ORDER" || len(f.forms) != 1 {
		t.Fatalf("%v %v", err, f.paths)
	}
}

// 답을 놓친 부분 취소를 다시 눌러도 같은 금액이 두 번 나가지 않는다. 사유의 <, >, &도 해시한 그대로 보낸다
func TestInicisPartialCancelRetry(t *testing.T) {
	n, f, _ := newFakeInicis(t)
	balance, lost, cancels, sent := 4900, true, 0, ""
	f.api = func(w http.ResponseWriter, path string, _ map[string]any, data string) {
		switch {
		case path == "/v2/pg/partialRefund":
			balance -= 1000
			cancels++
			sent = data
			w.WriteHeader(500)
		case lost && cancels == 1:
			w.WriteHeader(500)
		default:
			st := "APPROVAL"
			if balance < 4900 {
				st = "PART_CANCEL"
			}
			io.WriteString(w, inquiryJSON(st, 4900, balance))
		}
	}
	req := CancelRequest{ProviderKey: "TID1", Amount: 1000, Reason: "A&B <환불>", Payment: Payment{Amount: 4900}}
	if _, err := n.Cancel(context.Background(), req); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("답을 놓친 취소 %v", err)
	}
	if !strings.Contains(sent, "A&B <환불>") {
		t.Fatalf("보낸 data %s", sent)
	}
	lost = false
	if got, err := n.Cancel(context.Background(), req); err != nil || got.Balance != 3900 || cancels != 1 {
		t.Fatalf("다시 누름 %+v %v 취소 %d번", got, err, cancels)
	}
	// 키트가 그 취소를 반영한 뒤의 새 부분 취소는 나간다
	req.Payment.Cancels = []PayCancel{{Amount: 1000}}
	_, _ = n.Cancel(context.Background(), req)
	if cancels != 2 {
		t.Fatalf("새 부분 취소 %d", cancels)
	}
	if _, err := n.Cancel(context.Background(), CancelRequest{ProviderKey: "TID1", Amount: 5000}); !IsPaymentFinal(err) || cancels != 2 {
		t.Fatalf("남은 것보다 많은 취소 %v", err)
	}
}

// 승인이 마감을 넘겨도 망취소는 새 마감으로 나간다. 앱이 보낸 결제 번호와 authToken은 같이 받지 않는다
func TestInicisNetCancelAfterDeadline(t *testing.T) {
	n, f, srv := newFakeInicis(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.approve = func(w http.ResponseWriter, _ url.Values) { cancel(); w.WriteHeader(504) }
	f.netCan = func(w http.ResponseWriter, _ url.Values) { io.WriteString(w, `{"resultCode":"0000"}`) }
	if _, err := n.Confirm(ctx, ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)}); !IsPaymentFinal(err) {
		t.Fatalf("망취소가 나가지 않았다: %v", err)
	}
	if _, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", ProviderKey: "남의번호", Amount: 4900, Currency: "KRW", Params: authParams(srv)}); !IsPaymentFinal(err) {
		t.Fatalf("앱이 보낸 결제 번호를 받았다: %v", err)
	}
}

func TestInicisUnknownWhenNetCancelFails(t *testing.T) {
	n, f, srv := newFakeInicis(t)
	f.approve = func(w http.ResponseWriter, _ url.Values) { w.WriteHeader(504) }
	f.netCan = func(w http.ResponseWriter, _ url.Values) { w.WriteHeader(500) }
	_, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
	if !errors.Is(err, ErrPaymentUnknown) || IsPaymentFinal(err) {
		t.Fatalf("%v", err)
	}
	// 망취소가 "실패"로 답해도(승인이 없었는지 이미 취소됐는지 모른다) 결과 모름이다
	f.netCan = func(w http.ResponseWriter, _ url.Values) {
		io.WriteString(w, `{"resultCode":"9999","resultMsg":"no tx"}`)
	}
	_, err = n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
	if !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("%v", err)
	}
	// 망취소 주소가 없으면 부르지 않고 결과 모름이다
	p := authParams(srv)
	delete(p, "netCancelUrl")
	calls := len(f.forms)
	_, err = n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: p})
	if !errors.Is(err, ErrPaymentUnknown) || len(f.forms) != calls+1 {
		t.Fatalf("%v calls=%d", err, len(f.forms)-calls)
	}
}

func TestInicisTransportTimeoutIsUnknown(t *testing.T) {
	n, f, srv := newFakeInicis(t)
	f.approve = func(w http.ResponseWriter, _ url.Values) { time.Sleep(300 * time.Millisecond) }
	f.netCan = func(w http.ResponseWriter, _ url.Values) { io.WriteString(w, `{"resultCode":"0000"}`) }
	n.c.Client = &http.Client{Timeout: 50 * time.Millisecond}
	_, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", Params: authParams(srv)})
	if !IsPaymentFinal(err) { // 시간 초과 뒤 망취소가 성공했다
		t.Fatalf("%v", err)
	}
}

func inquiryJSON(status string, price, avail int) string {
	return `{"resultCode":"SUCCESS","resultMsg":"ok","tid":"TID1","oid":"o_abc","transactionStatus":"` + status + `","price":"` + itoa(price) +
		`","availablePartCancelPrice":"` + itoa(avail) + `","paymethod":"Card","approvedDate":"20261219","approvedTime":"100001","cardInfo":{"cardNumber":"1234****"}}`
}

func TestInicisInquiry(t *testing.T) {
	n, f, _ := newFakeInicis(t)
	f.api = func(w http.ResponseWriter, path string, m map[string]any, data string) {
		io.WriteString(w, inquiryJSON("PART_CANCEL", 4900, 1900))
	}
	got, err := n.Get(context.Background(), "TID1")
	if err != nil || got.State != PayPartialCanceled || got.Amount != 4900 || got.Balance != 1900 || got.Canceled() != 3000 || got.OrderID != "o_abc" {
		t.Fatalf("Get %+v %v", got, err)
	}
	if strings.Contains(string(got.Raw), "cardInfo") {
		t.Fatalf("Raw %s", got.Raw)
	}
	call := f.apiCalls[0]
	data := `{"tid":"TID1"}`
	if f.paths[0] != "/v2/pg/inquiry" || call["type"] != "inquiry" || call["mid"] != "INIpayTest" || call["clientIp"] != "10.0.0.1" || call["timestamp"] != "20261219100000" ||
		call["hashData"] != sha512Hex("test-api-key"+"INIpayTest"+"inquiry"+"20261219100000"+data) {
		t.Fatalf("inquiry request %v %v", f.paths[0], call)
	}
	if _, err = n.GetByOrder(context.Background(), "o_abc"); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]PayState{"APPROVAL": PayPaid, "CANCEL": PayCanceled, "NON_DEPOSIT": PayWaitingDeposit, "DEPOSIT_COMPLETED": PayPaid} {
		f.api = func(w http.ResponseWriter, _ string, _ map[string]any, _ string) {
			io.WriteString(w, inquiryJSON(status, 4900, 4900))
		}
		p, err := n.Get(context.Background(), "TID1")
		if err != nil || p.State != want {
			t.Fatalf("%s: %+v %v", status, p, err)
		}
	}
	// 조회 실패는 실패로 닫지 않는다
	f.api = func(w http.ResponseWriter, _ string, _ map[string]any, _ string) {
		io.WriteString(w, `{"resultCode":"E001","resultMsg":"no"}`)
	}
	if _, err = n.Get(context.Background(), "TID1"); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("%v", err)
	}
	f.api = func(w http.ResponseWriter, _ string, _ map[string]any, _ string) { w.WriteHeader(503) }
	if _, err = n.Get(context.Background(), "TID1"); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("%v", err)
	}
	// 키가 없으면 INIAPI를 부르지 않는다
	n2 := NewInicis(InicisConfig{MID: "m", SignKey: "k"})
	if _, err = n2.Get(context.Background(), "T"); err == nil || errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("%v", err)
	}
}

func TestInicisCancel(t *testing.T) {
	n, f, _ := newFakeInicis(t)
	balance := 4900
	f.api = func(w http.ResponseWriter, path string, m map[string]any, data string) {
		switch path {
		case "/v2/pg/inquiry":
			st := "APPROVAL"
			if balance < 4900 {
				st = "PART_CANCEL"
			}
			if balance == 0 {
				st = "CANCEL"
			}
			io.WriteString(w, inquiryJSON(st, 4900, balance))
		case "/v2/pg/partialRefund":
			balance = 1900
			io.WriteString(w, `{"resultCode":"00","resultMsg":"ok"}`)
		case "/v2/pg/refund":
			balance = 0
			io.WriteString(w, `{"resultCode":"00","resultMsg":"ok"}`)
		}
	}
	got, err := n.Cancel(context.Background(), CancelRequest{ProviderKey: "TID1", Amount: 3000, Reason: "고객 요청", IdempotencyKey: "k1"})
	if err != nil || got.State != PayPartialCanceled || got.Balance != 1900 {
		t.Fatalf("partial %+v %v", got, err)
	}
	var pr map[string]any
	for _, c := range f.apiCalls {
		if c["type"] == "partialRefund" {
			pr = c
		}
	}
	data := `{"tid":"TID1","msg":"고객 요청","price":"3000","confirmPrice":"1900","currency":"WON"}`
	if pr == nil || pr["hashData"] != sha512Hex("test-api-key"+"INIpayTest"+"partialRefund"+"20261219100000"+data) {
		t.Fatalf("partialRefund %v", pr)
	}
	got, err = n.Cancel(context.Background(), CancelRequest{ProviderKey: "TID1"})
	if err != nil || got.State != PayCanceled || got.Balance != 0 {
		t.Fatalf("full %+v %v", got, err)
	}
	// 이미 취소된 결제를 다시 취소하면 부르지 않고 지금 상태를 준다
	calls := len(f.apiCalls)
	if got, err = n.Cancel(context.Background(), CancelRequest{ProviderKey: "TID1"}); err != nil || got.State != PayCanceled || len(f.apiCalls) != calls+1 {
		t.Fatalf("again %+v %v", got, err)
	}
}

func TestInicisCancelFailureAndUnknown(t *testing.T) {
	n, f, _ := newFakeInicis(t)
	reply := "reject"
	balance := 4900
	f.api = func(w http.ResponseWriter, path string, m map[string]any, data string) {
		if path == "/v2/pg/inquiry" {
			io.WriteString(w, inquiryJSON("APPROVAL", 4900, balance))
			return
		}
		switch reply {
		case "reject":
			io.WriteString(w, `{"resultCode":"01","resultMsg":"취소 불가","detailResultCode":"X"}`)
		case "5xx-applied": // 처리는 됐는데 답이 5xx
			balance = 0
			w.WriteHeader(500)
		case "5xx-lost":
			w.WriteHeader(500)
		}
	}
	_, err := n.Cancel(context.Background(), CancelRequest{ProviderKey: "TID1"})
	if !IsPaymentFinal(err) {
		t.Fatalf("reject %v", err)
	}
	reply = "5xx-lost"
	if _, err = n.Cancel(context.Background(), CancelRequest{ProviderKey: "TID1"}); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("lost %v", err)
	}
	reply = "5xx-applied"
	got, err := n.Cancel(context.Background(), CancelRequest{ProviderKey: "TID1"})
	if err != nil || got.Balance != 0 {
		t.Fatalf("applied %+v %v", got, err)
	}
}

func TestInicisConfirmWithoutTokenLooksUp(t *testing.T) {
	n, f, _ := newFakeInicis(t)
	f.api = func(w http.ResponseWriter, path string, m map[string]any, data string) {
		if !strings.Contains(data, `"oid":"o_abc"`) {
			t.Errorf("data %s", data)
		}
		io.WriteString(w, inquiryJSON("APPROVAL", 4900, 4900))
	}
	got, err := n.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW"})
	if err != nil || got.State != PayPaid || len(f.forms) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestInicisWebhook(t *testing.T) {
	n, _, _ := newFakeInicis(t)
	if ct, body := n.WebhookAck(); body != "OK" || !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("ack %q %q", ct, body)
	}
	h, err := n.ParseWebhook(nil, []byte("P_STATUS=02&P_TID=INIVBANK1&P_TYPE=VBANK&P_MID=INIpayTest&P_OID=o_abc&P_AMT=4900&P_UNAME=%ED%99%8D"))
	if err != nil || h.ProviderKey != "INIVBANK1" || h.OrderID != "o_abc" || h.Kind != "P_STATUS_02" || !strings.HasPrefix(h.DedupID, "sha256:") {
		t.Fatalf("P_ %+v %v", h, err)
	}
	h, err = n.ParseWebhook(nil, []byte("no_tid=T9&no_oid=o_abc&id_merchant=INIpayTest&amt_input=4900"))
	if err != nil || h.ProviderKey != "" || h.OrderID != "o_abc" {
		t.Fatalf("PC %+v %v", h, err)
	}
	if _, err = n.ParseWebhook(nil, []byte("P_OID=o&P_MID=OTHER")); !errors.Is(err, ErrBadNotice) {
		t.Fatalf("mid %v", err)
	}
	if _, err = n.ParseWebhook(nil, []byte("x=1")); !errors.Is(err, ErrBadNotice) {
		t.Fatalf("empty %v", err)
	}
}
