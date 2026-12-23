package iap

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var _ PaymentProvider = (*KCP)(nil)
var _ Preparer = (*KCP)(nil)
var _ WebhookAcker = (*KCP)(nil)

// 시험용 키와 자체 서명 인증서를 만든다(실제 KCP 값이 아니다)
func kcpTestKeys(t *testing.T) (*rsa.PrivateKey, string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "T0000"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	p8, _ := x509.MarshalPKCS8PrivateKey(key)
	return key, cert, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8}))
}

type kcpFake struct {
	t       *testing.T
	pub     *rsa.PublicKey
	cert    string
	reqs    []string
	bodies  []map[string]string
	approve func(m map[string]string) (int, string)
	cancel  func(m map[string]string) (int, string)
}

func newKCPTest(t *testing.T, mobile bool) (*KCP, *kcpFake) {
	key, cert, keyPEM := kcpTestKeys(t)
	f := &kcpFake{t: t, pub: &key.PublicKey, cert: strings.TrimSpace(cert)}
	f.approve = func(map[string]string) (int, string) {
		return 200, `{"res_cd":"0000","res_msg":"정상처리","tno":"25536002322422","amount":"4900","pay_method":"PACA","card_no":"4673090000000032","app_time":"20261219100000"}`
	}
	f.cancel = func(m map[string]string) (int, string) {
		if m["mod_type"] == "STPC" {
			return 200, `{"res_cd":"0000","res_msg":"정상처리","tno":"` + m["tno"] + `","mod_mny":"` + m["mod_mny"] + `","rem_mny":"3900","mod_pcan_seq_no":"24071031943029","canc_time":"20261219110000"}`
		}
		return 200, `{"res_cd":"0000","res_msg":"정상처리","tno":"` + m["tno"] + `","canc_time":"20261219110000"}`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m := map[string]string{}
		_ = json.Unmarshal(b, &m)
		f.reqs, f.bodies = append(f.reqs, r.URL.Path), append(f.bodies, m)
		var code int
		var out string
		switch r.URL.Path {
		case "/gw/enc/v1/payment":
			code, out = f.approve(m)
		case "/gw/mod/v1/cancel":
			code, out = f.cancel(m)
		case "/trade/register.do":
			code, out = 200, `{"Code":"0000","Message":"Success","approvalKey":"AK","PayUrl":"https://testsmpay.kcp.co.kr/pay/mobileGW.kcp"}`
		}
		w.WriteHeader(code)
		io.WriteString(w, out)
	}))
	t.Cleanup(srv.Close)
	k, err := NewKCP(KCPConfig{SiteCode: "T0000", CertPEM: cert, PrivateKeyPEM: keyPEM, Sandbox: true, ReturnURL: "https://app.example/kcp/return",
		Mobile: mobile, BaseURL: srv.URL, RegisterURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return k, f
}

func kcpConfirmReq() ConfirmRequest {
	return ConfirmRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW",
		Params: map[string]string{"enc_data": "ED", "enc_info": "EI", "tran_cd": "00100000", "pay_type": "PACA", "res_cd": "0000"}}
}

func TestKCPPrepare(t *testing.T) {
	k, f := newKCPTest(t, false)
	c, err := k.Prepare(context.Background(), CheckoutRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", OrderName: "책갈피", Method: MethodCard})
	if err != nil || c.ProviderKey != "" || c.Params["site_cd"] != "T0000" || c.Params["good_mny"] != "4900" || c.Params["pay_method"] != "100000000000" ||
		c.Params["ordr_idxx"] != "o_abc" || c.Params["Ret_URL"] != "https://app.example/kcp/return" || len(f.reqs) != 0 {
		t.Fatalf("Prepare %+v %v", c, err)
	}
	if _, err = k.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Amount: 1, Currency: "USD"}); err == nil {
		t.Fatal("원화만")
	}
	if _, err = k.Prepare(context.Background(), CheckoutRequest{OrderID: "o", Amount: 1, Currency: "KRW", Method: MethodVirtualAccount}); !errors.Is(err, ErrUnsupportedMethod) {
		t.Fatalf("가상계좌는 열 수 없다: %v", err)
	}
	for _, p := range c.Params {
		if strings.Contains(p, "PRIVATE") {
			t.Fatal("비밀 값이 창 값에 들어갔다")
		}
	}
}

func TestKCPPrepareMobileRegisters(t *testing.T) {
	k, f := newKCPTest(t, true)
	c, err := k.Prepare(context.Background(), CheckoutRequest{OrderID: "o_abc", Amount: 4900, Currency: "KRW", OrderName: "책갈피"})
	if err != nil || c.Params["approval_key"] != "AK" || c.Params["PayUrl"] == "" || c.Params["pay_method"] != "CARD" || len(f.reqs) != 1 || f.reqs[0] != "/trade/register.do" {
		t.Fatalf("Prepare %+v %v %v", c, err, f.reqs)
	}
	if f.bodies[0]["good_mny"] != "4900" || f.bodies[0]["Ret_URL"] != "https://app.example/kcp/return" {
		t.Fatalf("거래등록 본문 %+v", f.bodies[0])
	}
}

func TestKCPConfirmSuccess(t *testing.T) {
	k, f := newKCPTest(t, false)
	got, err := k.Confirm(context.Background(), kcpConfirmReq())
	if err != nil || got.State != PayPaid || got.ProviderKey != "25536002322422" || got.Amount != 4900 || got.OrderID != "o_abc" || got.Currency != "KRW" || got.ApprovedAt.IsZero() {
		t.Fatalf("Confirm %+v %v", got, err)
	}
	b := f.bodies[0]
	if b["kcp_cert_info"] != f.cert || b["enc_data"] != "ED" || b["enc_info"] != "EI" || b["tran_cd"] != "00100000" || b["ordr_mony"] != "4900" ||
		b["pay_type"] != "PACA" || b["ordr_no"] != "o_abc" || b["site_cd"] != "T0000" {
		t.Fatalf("승인 본문 %+v", b)
	}
	if strings.Contains(string(got.Raw), "4673090000000032") {
		t.Fatal("카드 번호가 Raw에 남았다")
	}
}

// 앱이 보낸 결제 번호와 인증 데이터를 같이 받지 않는다(남의 결제 번호로 묶이는 길)
func TestKCPConfirmRejectsClientKey(t *testing.T) {
	k, f := newKCPTest(t, false)
	r := kcpConfirmReq()
	r.ProviderKey = "남의번호"
	if _, err := k.Confirm(context.Background(), r); !IsPaymentFinal(err) || len(f.reqs) != 0 {
		t.Fatalf("%v %v", err, f.reqs)
	}
}

func TestKCPConfirmFailures(t *testing.T) {
	k, f := newKCPTest(t, false)
	// 거절: 확정 실패
	f.approve = func(map[string]string) (int, string) {
		return 200, `{"res_cd":"S006","res_msg":"거래금액 불일치 발생"}`
	}
	_, err := k.Confirm(context.Background(), kcpConfirmReq())
	var pe *PaymentError
	if !errors.As(err, &pe) || !pe.Final || pe.Code != "S006" || errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("거절 %v", err)
	}
	// 인증 실패 코드는 부르지 않고 닫는다
	n := len(f.reqs)
	r := kcpConfirmReq()
	r.Params["res_cd"] = "3001"
	if _, err = k.Confirm(context.Background(), r); !IsPaymentFinal(err) || len(f.reqs) != n {
		t.Fatalf("인증 실패 %v", err)
	}
	// pay_type 없음
	r = kcpConfirmReq()
	delete(r.Params, "pay_type")
	if _, err = k.Confirm(context.Background(), r); !IsPaymentFinal(err) || len(f.reqs) != n {
		t.Fatalf("pay_type %v", err)
	}
	// 승인 금액이 다르면 되돌리고 거절
	f.approve = func(map[string]string) (int, string) {
		return 200, `{"res_cd":"0000","tno":"T1","amount":"100","pay_method":"PACA","app_time":"20261219100000"}`
	}
	if _, err = k.Confirm(context.Background(), kcpConfirmReq()); !IsPaymentFinal(err) || f.reqs[len(f.reqs)-1] != "/gw/mod/v1/cancel" || f.bodies[len(f.bodies)-1]["mod_type"] != "STSC" {
		t.Fatalf("금액 불일치 %v %v", err, f.reqs)
	}
}

func TestKCPConfirmUnknown(t *testing.T) {
	k, f := newKCPTest(t, false)
	for name, fn := range map[string]func(map[string]string) (int, string){
		"5xx":       func(map[string]string) (int, string) { return 502, "bad gateway" },
		"not json":  func(map[string]string) (int, string) { return 200, "<html>" },
		"no code":   func(map[string]string) (int, string) { return 200, `{"foo":1}` },
		"4xx no cd": func(map[string]string) (int, string) { return 401, `{"message":"unauthorized"}` },
		"no tno":    func(map[string]string) (int, string) { return 200, `{"res_cd":"0000","amount":"4900"}` },
	} {
		f.approve = fn
		if _, err := k.Confirm(context.Background(), kcpConfirmReq()); !errors.Is(err, ErrPaymentUnknown) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// 금액이 다르게 승인됐는데 되돌리지 못했으면 거절로 닫지 않는다
	cancel := f.cancel
	f.approve = func(map[string]string) (int, string) { return 200, `{"res_cd":"0000","tno":"T9","amount":"100"}` }
	f.cancel = func(map[string]string) (int, string) { return 200, `{"res_cd":"8133","res_msg":"취소 불가"}` }
	if _, err := k.Confirm(context.Background(), kcpConfirmReq()); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("되돌리지 못한 금액 불일치: %v", err)
	}
	f.cancel = cancel
	// 시간 초과
	k.c.Client = &http.Client{Timeout: 30 * time.Millisecond}
	f.approve = func(map[string]string) (int, string) { time.Sleep(200 * time.Millisecond); return 200, "{}" }
	if _, err := k.Confirm(context.Background(), kcpConfirmReq()); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("timeout: %v", err)
	}
	// 대조가 params 없이 부르면 조회 수단이 없어 결과 모름
	if _, err := k.Confirm(context.Background(), ConfirmRequest{OrderID: "o_abc", Amount: 4900}); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("no params: %v", err)
	}
	if _, err := k.Get(context.Background(), "T1"); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("Get: %v", err)
	}
}

func (f *kcpFake) verify(m map[string]string) bool {
	sig, err := base64.StdEncoding.DecodeString(m["kcp_sign_data"])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(m["site_cd"] + "^" + m["tno"] + "^" + m["mod_type"]))
	return rsa.VerifyPKCS1v15(f.pub, crypto.SHA256, sum[:], sig) == nil
}

func TestKCPCancelSigned(t *testing.T) {
	k, f := newKCPTest(t, false)
	base := Payment{OrderID: "o_abc", ProviderKey: "T1", Amount: 5000}
	// 전액
	got, err := k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1", Reason: "단순변심", Payment: base})
	b := f.bodies[0]
	if err != nil || got.State != PayCanceled || got.Canceled() != 5000 || got.Balance != 0 || b["mod_type"] != "STSC" || b["tno"] != "T1" ||
		b["kcp_cert_info"] != f.cert || !f.verify(b) || b["mod_mny"] != "" {
		t.Fatalf("전액 %+v %v %+v", got, err, b)
	}
	// 부분: rem_mny는 승인 금액에서 이미 취소한 만큼을 뺀 값
	prior := base
	prior.Cancels = []PayCancel{{Key: "p0", Amount: 100}}
	got, err = k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1", Amount: 1000, Reason: "부분", Payment: prior})
	b = f.bodies[1]
	if err != nil || got.State != PayPartialCanceled || got.Canceled() != 1100 || got.Balance != 3900 || b["mod_type"] != "STPC" || b["mod_mny"] != "1000" ||
		b["rem_mny"] != "4900" || !f.verify(b) || got.Cancels[1].Key != "24071031943029" {
		t.Fatalf("부분 %+v %v %+v", got, err, b)
	}
	// 서명은 사이트 코드·tno·유형이 바뀌면 맞지 않는다
	tampered := map[string]string{"site_cd": "T0000", "tno": "T2", "mod_type": b["mod_type"], "kcp_sign_data": b["kcp_sign_data"]}
	if f.verify(tampered) {
		t.Fatal("서명이 tno에 묶이지 않았다")
	}
	// 남은 전액을 부분 취소로 보내면 전액 취소다
	if _, err = k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1", Amount: 5000, Payment: base}); err != nil || f.bodies[2]["mod_type"] != "STSC" {
		t.Fatalf("남은 전액 %v %v", err, f.bodies[2])
	}
	// 남은 금액 초과, 승인 금액 모르는 부분 취소는 부르지 않고 거절
	n := len(f.reqs)
	if _, err = k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1", Amount: 6000, Payment: base}); !IsPaymentFinal(err) {
		t.Fatalf("초과 %v", err)
	}
	if _, err = k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1", Amount: 10}); !IsPaymentFinal(err) || len(f.reqs) != n {
		t.Fatalf("금액 모름 %v", err)
	}
	if _, err = k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1"}); !IsPaymentFinal(err) || len(f.reqs) != n {
		t.Fatalf("전액 취소도 승인 금액이 있어야 한다 %v", err)
	}
}

func TestKCPCancelErrors(t *testing.T) {
	k, f := newKCPTest(t, false)
	f.cancel = func(map[string]string) (int, string) {
		return 200, `{"res_cd":"8112","res_msg":"이미 취소된 거래"}`
	}
	if _, err := k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1", Payment: Payment{Amount: 5000}}); !IsPaymentFinal(err) {
		t.Fatalf("거절 %v", err)
	}
	f.cancel = func(map[string]string) (int, string) { return 503, "" }
	if _, err := k.Cancel(context.Background(), CancelRequest{ProviderKey: "T1", Payment: Payment{Amount: 5000}}); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("5xx %v", err)
	}
}

func TestKCPWebhookUnsupported(t *testing.T) {
	k, _ := newKCPTest(t, false)
	if _, err := k.ParseWebhook(nil, []byte("tno=1")); !errors.Is(err, ErrBadNotice) {
		t.Fatalf("%v", err)
	}
	if ct, body := k.WebhookAck(); body != "result=0000" || ct == "" {
		t.Fatal("ack")
	}
}

func TestKCPConfigErrors(t *testing.T) {
	_, cert, keyPEM := kcpTestKeys(t)
	cases := map[string]KCPConfig{
		"no site":     {CertPEM: cert, PrivateKeyPEM: keyPEM},
		"no cert":     {SiteCode: "T0000", PrivateKeyPEM: keyPEM},
		"bad cert":    {SiteCode: "T0000", CertPEM: "x", PrivateKeyPEM: keyPEM},
		"bad key":     {SiteCode: "T0000", CertPEM: cert, PrivateKeyPEM: "x"},
		"cert as key": {SiteCode: "T0000", CertPEM: cert, PrivateKeyPEM: cert},
	}
	for name, c := range cases {
		if _, err := NewKCP(c); err == nil {
			t.Fatalf("%s: 오류여야 한다", name)
		}
	}
	env := map[string]string{"IAP_KCP_SITE_CODE": "T0000", "IAP_KCP_CERT": strings.ReplaceAll(cert, "\n", `\n`), "IAP_KCP_PRIVATE_KEY": strings.ReplaceAll(keyPEM, "\n", `\n`), "IAP_KCP_SANDBOX": "true"}
	k, err := KCPFromEnv(func(s string) string { return env[s] })
	if err != nil || k == nil || k.Env() != EnvSandbox || k.c.BaseURL != "https://stg-spl.kcp.co.kr" {
		t.Fatalf("env %v %v", k, err)
	}
	if k, err = KCPFromEnv(func(string) string { return "" }); k != nil || err != nil {
		t.Fatal("켜지 않은 값")
	}
}

// 비밀번호로 잠근 개인키(옛 방식 PEM, openssl PBES2 PKCS#8)를 읽는다
func TestKCPEncryptedKeys(t *testing.T) {
	key, _, keyPEM := kcpTestKeys(t)
	legacy, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key), []byte("pw"), x509.PEMCipherAES256) //nolint:staticcheck
	if err != nil {
		t.Fatal(err)
	}
	got, err := kcpParseKey(string(pem.EncodeToMemory(legacy)), "pw")
	if err != nil || !got.Equal(key) {
		t.Fatalf("legacy %v", err)
	}
	if _, err = kcpParseKey(string(pem.EncodeToMemory(legacy)), "bad"); err == nil {
		t.Fatal("틀린 비밀번호")
	}
	if _, err = exec.LookPath("openssl"); err != nil {
		t.Skip("openssl 없음")
	}
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.pem"), filepath.Join(dir, "out.pem")
	if err = os.WriteFile(in, []byte(keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"-v2", "aes-256-cbc"}, {"-v2", "aes-128-cbc", "-v2prf", "hmacWithSHA1"}} {
		a := append([]string{"pkcs8", "-topk8", "-in", in, "-out", out, "-passout", "pass:pw"}, args...)
		if b, err := exec.Command("openssl", a...).CombinedOutput(); err != nil {
			t.Skipf("openssl: %v %s", err, b)
		}
		enc, _ := os.ReadFile(out)
		got, err = kcpParseKey(string(enc), "pw")
		if err != nil || !got.Equal(key) {
			t.Fatalf("pkcs8 %v: %v", args, err)
		}
		if _, err = kcpParseKey(string(enc), "bad"); err == nil {
			t.Fatal("틀린 비밀번호")
		}
	}
}
