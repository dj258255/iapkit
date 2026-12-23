package iap

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// NHN KCP 표준결제(REST, https://developer.kcp.co.kr) 서버 승인 모델.
//   - 결제창(PC kcp_spay_hub.js, 모바일은 거래등록 뒤 PayUrl)이 인증을 마치면 res_cd·enc_data·enc_info·tran_cd가 온다.
//     앱은 enc_data·enc_info·tran_cd·pay_type을 params로 넘긴다. 서버가 POST /gw/enc/v1/payment로 승인한다.
//     결제 키(tno)는 승인 응답에 처음 나오므로 확인 요청의 providerKey는 빈 값이다
//   - 모든 서버 호출에 서비스 인증서(kcp_cert_info, PEM 본문)를 싣는다. 취소는 site_cd^tno^mod_type을 가맹점 개인키로
//     SHA256withRSA 서명해(Base64) kcp_sign_data로 보낸다
//   - 성공은 res_cd "0000"으로 본다
//   - 거래 조회 API가 문서에 없다. 그래서 Get은 결과를 알 수 없고(ErrPaymentUnknown), 주문 번호 조회(OrderLookup)도 없다.
//     승인 응답을 못 받았다면 tno를 모르니 이 어댑터가 닫을 수 없다(KCP 관리자 화면으로 확인한다)
//   - 취소·부분 취소에 멱등 키가 없다. 부분 취소는 남은 금액(rem_mny)을 같이 보내 KCP가 어긋난 재시도를 거절하게 한다.
//     그 값은 조회로 알 수 없어 CancelRequest.Payment로 받는다
//   - 웹훅은 가상계좌·에스크로 전용이고 서명이 없다. 카드·계좌이체·휴대폰은 알림이 없다
//   - 원화만 받는다(금액은 원 단위 정수)

const RouteKCP Route = "kcp"

type KCPConfig struct {
	SiteCode string // 사이트 코드(테스트 T0000)
	// CertPEM은 파트너관리자 인증센터가 준 서비스 인증서 파일(KCP_AUTH_사이트코드_CERT.pem)의 본문이다
	CertPEM string
	// PrivateKeyPEM은 같은 곳에서 받은 개인키 파일(…_PRIKEY.pem) 본문이다. 취소 서명에만 쓴다.
	// PKCS#8(암호화 여부 무관), PKCS#1, 옛 방식 암호화 PEM을 읽는다. 비밀번호로 잠겨 있으면 PrivateKeyPassword를 준다
	PrivateKeyPEM      string
	PrivateKeyPassword string
	Sandbox            bool
	ReturnURL          string // 결제창 인증 결과가 돌아올 https 주소(모바일 Ret_URL)
	// Mobile이 true면 Prepare가 거래등록을 불러 approval_key·PayUrl을 준다(모바일 결제창). 아니면 PC 결제창 값만 준다
	Mobile      bool
	BaseURL     string // 기본: Sandbox면 https://stg-spl.kcp.co.kr, 아니면 https://spl.kcp.co.kr
	RegisterURL string // 거래등록 기본: Sandbox면 https://testsmpay.kcp.co.kr, 아니면 https://smpay.kcp.co.kr
	Client      *http.Client
	Now         func() time.Time
}

type KCP struct {
	c   KCPConfig
	key *rsa.PrivateKey
}

// NewKCP는 개인키를 읽어 둔다. 인증서·개인키·사이트 코드가 틀리면 오류다(켤 때 알아야 한다)
func NewKCP(c KCPConfig) (*KCP, error) {
	c.SiteCode, c.CertPEM = strings.TrimSpace(c.SiteCode), strings.TrimSpace(c.CertPEM)
	if c.SiteCode == "" || c.CertPEM == "" {
		return nil, errors.New("iap: kcp needs SiteCode and CertPEM")
	}
	if b, _ := pem.Decode([]byte(c.CertPEM)); b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("iap: kcp CertPEM is not a PEM certificate")
	}
	key, err := kcpParseKey(c.PrivateKeyPEM, c.PrivateKeyPassword)
	if err != nil {
		return nil, err
	}
	if c.BaseURL == "" {
		c.BaseURL = "https://spl.kcp.co.kr"
		if c.Sandbox {
			c.BaseURL = "https://stg-spl.kcp.co.kr"
		}
	}
	if c.RegisterURL == "" {
		c.RegisterURL = "https://smpay.kcp.co.kr"
		if c.Sandbox {
			c.RegisterURL = "https://testsmpay.kcp.co.kr"
		}
	}
	c.BaseURL, c.RegisterURL = strings.TrimRight(c.BaseURL, "/"), strings.TrimRight(c.RegisterURL, "/")
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 35 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &KCP{c: c, key: key}, nil
}

// KCPFromEnv는 IAP_KCP_* 값으로 어댑터를 만든다. IAP_KCP_SITE_CODE가 없으면 nil이다. 값이 틀리면 오류다.
// 인증서·개인키 본문은 줄바꿈 대신 글자 그대로의 \n으로 적어도 된다(환경 변수 한 줄)
func KCPFromEnv(env func(string) string) (*KCP, error) {
	site := env("IAP_KCP_SITE_CODE")
	if site == "" {
		return nil, nil
	}
	unescape := func(s string) string { return strings.ReplaceAll(s, `\n`, "\n") }
	return NewKCP(KCPConfig{SiteCode: site, CertPEM: unescape(env("IAP_KCP_CERT")), PrivateKeyPEM: unescape(env("IAP_KCP_PRIVATE_KEY")),
		PrivateKeyPassword: env("IAP_KCP_PRIVATE_KEY_PASSWORD"), Sandbox: env("IAP_KCP_SANDBOX") == "true", ReturnURL: env("IAP_KCP_RETURN_URL"),
		Mobile: env("IAP_KCP_MOBILE") == "true"})
}

func (k *KCP) Route() Route { return RouteKCP }

// KeyFromApprovalOnly: tno는 승인 응답에만 있다(ApprovalKeyed)
func (k *KCP) KeyFromApprovalOnly() {}

func (k *KCP) Env() Env {
	if k.c.Sandbox {
		return EnvSandbox
	}
	return EnvProduction
}

// WebhookAck는 KCP가 요구하는 답이다(result=0000이 아니면 실패로 보고 10번까지 다시 보낸다)
func (k *KCP) WebhookAck() (string, string) { return "text/plain;charset=utf-8", "result=0000" }

// 결제창에 열 수단: [PC pay_method 12바이트, 모바일 pay_method 4글자, 승인 pay_type]
var kcpMethods = map[string][3]string{
	MethodCard:     {"100000000000", "CARD", "PACA"},
	MethodTransfer: {"010000000000", "BANK", "PABK"},
	MethodMobile:   {"000010000000", "MOBX", "PAMC"},
}

var kcpPayTypes = map[string]bool{"PACA": true, "PABK": true, "PAMC": true, "PAPT": true, "PATK": true}

// Prepare는 결제창에 넘길 값을 준다. Mobile 설정이면 거래등록을 불러 approval_key·PayUrl도 준다. 결제 키 tno는 승인 뒤에 생긴다
func (k *KCP) Prepare(ctx context.Context, r CheckoutRequest) (Checkout, error) {
	if !strings.EqualFold(r.Currency, "KRW") {
		return Checkout{}, fmt.Errorf("iap: kcp takes KRW only, got %s", r.Currency)
	}
	method := r.Method
	if method == "" {
		method = MethodCard
	}
	m, ok := kcpMethods[method]
	if !ok {
		return Checkout{}, fmt.Errorf("%w: kcp %s", ErrUnsupportedMethod, r.Method)
	}
	amt := strconv.FormatInt(r.Amount, 10)
	params := map[string]string{"site_cd": k.c.SiteCode, "ordr_idxx": r.OrderID, "good_mny": amt, "good_name": r.OrderName,
		"currency": "410", "pay_method": m[0], "pay_type": m[2]}
	if k.c.ReturnURL != "" {
		params["Ret_URL"] = k.c.ReturnURL
	}
	if !k.c.Mobile {
		return Checkout{Params: params}, nil
	}
	params["pay_method"] = m[1]
	var reg struct {
		Code        string `json:"Code"`
		Message     string `json:"Message"`
		ApprovalKey string `json:"approvalKey"`
		PayURL      string `json:"PayUrl"`
	}
	body := map[string]string{"site_cd": k.c.SiteCode, "ordr_idxx": r.OrderID, "good_mny": amt, "good_name": r.OrderName, "pay_method": m[1], "Ret_URL": k.c.ReturnURL}
	if _, err := k.post(ctx, k.c.RegisterURL+"/trade/register.do", body, &reg); err != nil {
		return Checkout{}, err
	}
	if reg.Code != "0000" || reg.ApprovalKey == "" || reg.PayURL == "" {
		return Checkout{}, fmt.Errorf("%w: kcp register %s %s", ErrPaymentUnknown, reg.Code, reg.Message)
	}
	params["approval_key"], params["PayUrl"] = reg.ApprovalKey, reg.PayURL
	return Checkout{Params: params}, nil
}

// Confirm은 인증 결과(enc_data·enc_info·tran_cd)로 승인한다. 승인 응답에서 tno가 나온다.
// params에 enc_data가 없으면(대조가 다시 부름) 조회할 방법이 없어 결과 모름이다
func (k *KCP) Confirm(ctx context.Context, r ConfirmRequest) (Payment, error) {
	if r.ProviderKey != "" {
		// 거래번호(tno)는 승인 응답으로만 안다. 앱이 보낸 번호와 인증 데이터를 같이 받으면 남의 결제 번호로 묶일 수 있어 받지 않는다
		if r.Params["enc_data"] != "" {
			return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "enc_data와 결제 번호를 같이 보낼 수 없다", Final: true}
		}
		return k.Get(ctx, r.ProviderKey)
	}
	encData, encInfo, tran := r.Params["enc_data"], r.Params["enc_info"], r.Params["tran_cd"]
	if encData == "" {
		return Payment{}, fmt.Errorf("%w: kcp has no inquiry API; order %s", ErrPaymentUnknown, r.OrderID)
	}
	if code := r.Params["res_cd"]; code != "" && code != "0000" {
		return Payment{}, &PaymentError{Status: 400, Code: "AUTH_" + code, Message: r.Params["res_msg"], Final: true}
	}
	if encInfo == "" || tran == "" || r.OrderID == "" {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "enc_info·tran_cd·주문 번호가 필요하다", Final: true}
	}
	payType := r.Params["pay_type"]
	if !kcpPayTypes[payType] {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "pay_type이 없거나 모르는 값이다", Final: true}
	}
	amt := strconv.FormatInt(r.Amount, 10)
	// ordr_mony·pay_type·ordr_no를 같이 보내면 KCP가 결제창에 넘긴 값과 맞춰 본다(금액 변조 S006, 수단·주문 8350)
	body := map[string]string{"site_cd": k.c.SiteCode, "kcp_cert_info": k.c.CertPEM, "enc_data": encData, "enc_info": encInfo, "tran_cd": tran,
		"ordr_mony": amt, "pay_type": payType, "ordr_no": r.OrderID, "ordr_idxx": r.OrderID}
	var res kcpApproval
	raw, err := k.post(ctx, k.c.BaseURL+"/gw/enc/v1/payment", body, &res)
	if err != nil {
		return Payment{}, err
	}
	if res.ResCd != "0000" {
		return Payment{}, &PaymentError{Status: 200, Code: res.ResCd, Message: res.ResMsg, Final: true}
	}
	if res.TNO == "" {
		return Payment{}, fmt.Errorf("%w: kcp approval without tno", ErrPaymentUnknown)
	}
	paid, err := MinorFrom(res.Amount, "KRW")
	if err != nil {
		return Payment{}, fmt.Errorf("%w: kcp approval amount %q", ErrPaymentUnknown, res.Amount)
	}
	if paid != r.Amount {
		// 승인됐는데 금액이 다르다. 돈이 나갔으니 되돌리고 거절로 닫는다
		if _, err = k.cancelCall(ctx, res.TNO, "STSC", 0, 0, "금액 불일치 자동 취소"); err != nil {
			// 되돌리지 못했다. 거절로 닫으면 받은 돈이 묻힌다. 결과 모름으로 두면 기한 뒤 키트가 운영자에게 경보한다
			return Payment{}, fmt.Errorf("%w: kcp approved a different amount and the cancel failed", ErrPaymentUnknown)
		}
		return Payment{}, &PaymentError{Status: 200, Code: "AMOUNT_MISMATCH", Message: "승인 금액이 주문 금액과 다르다", Final: true}
	}
	return Payment{Route: RouteKCP, ProviderKey: res.TNO, OrderID: r.OrderID, State: PayPaid, ProviderState: res.ResCd, Method: res.PayMethod,
		Amount: paid, Balance: paid, Currency: "KRW", ApprovedAt: kcpTime(res.AppTime), Raw: scrubJSON(raw, kcpSecretKeys)}, nil
}

type kcpApproval struct {
	ResCd     string `json:"res_cd"`
	ResMsg    string `json:"res_msg"`
	TNO       string `json:"tno"`
	Amount    string `json:"amount"`
	PayMethod string `json:"pay_method"`
	AppTime   string `json:"app_time"`
}

var kcpSecretKeys = map[string]bool{"card_no": true, "mobile_no": true, "cash_authno": true, "cash_no": true, "account": true, "bank_code": true,
	"app_no": true, "pnt_app_no": true, "tk_app_no": true, "app_cash_receipt_no": true}

// KCP 시각: "20260101235959"(KST). 없으면 zero
func kcpTime(s string) time.Time {
	t, err := time.ParseInLocation("20060102150405", s, kst)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Get은 항상 결과 모름이다: KCP 문서에 거래 조회 API가 없다
func (k *KCP) Get(_ context.Context, _ string) (Payment, error) {
	return Payment{}, fmt.Errorf("%w: kcp has no inquiry API", ErrPaymentUnknown)
}

// Cancel은 전액(STSC) 또는 일부(STPC)를 취소한다. 부분 취소에는 남은 금액이 필요해 r.Payment.Amount(승인 금액)와
// r.Payment.Cancels(이미 반영된 취소)를 받는다. 응답은 그 위에 이번 취소를 얹은 결제다
func (k *KCP) Cancel(ctx context.Context, r CancelRequest) (Payment, error) {
	if r.Amount < 0 {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "음수 취소 금액", Final: true}
	}
	if r.ProviderKey == "" {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "tno가 없다", Final: true}
	}
	base := r.Payment
	balance := base.Amount - base.Canceled()
	modType := "STSC"
	switch {
	case base.Amount <= 0:
		// 전액 취소도 승인 금액이 있어야 한다. 없으면 얼마를 돌려줬는지 0으로 적힌다
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "취소에는 승인 금액(Payment.Amount)이 필요하다", Final: true}
	case balance <= 0 || r.Amount > balance:
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "남은 금액보다 많이 취소할 수 없다", Final: true}
	case r.Amount > 0 && r.Amount < balance:
		modType = "STPC"
	}
	reason := r.Reason
	if reason == "" {
		reason = "취소"
	}
	if rs := []rune(reason); len(rs) > 80 {
		reason = string(rs[:80])
	}
	res, err := k.cancelCall(ctx, r.ProviderKey, modType, r.Amount, balance, reason)
	if err != nil {
		return Payment{}, err
	}
	out := base
	out.Route, out.ProviderKey, out.Currency = RouteKCP, r.ProviderKey, "KRW"
	at := kcpTime(res.CancTime)
	if at.IsZero() {
		at = k.c.Now()
	}
	c := PayCancel{Reason: reason, At: at}
	if modType == "STPC" {
		c.Amount, c.Key = r.Amount, res.ModPcanSeqNo
		if c.Key == "" {
			c.Key = r.ProviderKey + ":" + res.CancTime
		}
		out.State, out.ProviderState = PayPartialCanceled, "STPC"
	} else {
		c.Amount, c.Key = balance, r.ProviderKey+":STSC"
		out.State, out.ProviderState = PayCanceled, "STSC"
	}
	out.Cancels = append(append([]PayCancel(nil), base.Cancels...), c)
	out.Balance = out.Amount - out.Canceled()
	return out, nil
}

type kcpCancelRes struct {
	ResCd        string `json:"res_cd"`
	ResMsg       string `json:"res_msg"`
	TNO          string `json:"tno"`
	CancTime     string `json:"canc_time"`
	ModPcanSeqNo string `json:"mod_pcan_seq_no"`
}

// kcpSignData는 site_cd^tno^mod_type을 개인키로 SHA256withRSA(PKCS#1 v1.5) 서명해 Base64로 준다
func (k *KCP) kcpSignData(tno, modType string) (string, error) {
	sum := sha256.Sum256([]byte(k.c.SiteCode + "^" + tno + "^" + modType))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

func (k *KCP) cancelCall(ctx context.Context, tno, modType string, mod, rem int64, reason string) (kcpCancelRes, error) {
	sign, err := k.kcpSignData(tno, modType)
	if err != nil {
		return kcpCancelRes{}, err
	}
	body := map[string]string{"site_cd": k.c.SiteCode, "tno": tno, "kcp_cert_info": k.c.CertPEM, "kcp_sign_data": sign, "mod_type": modType,
		"mod_desc": reason, "mod_ip": "0.0.0.1"}
	if modType == "STPC" {
		body["mod_mny"], body["rem_mny"] = strconv.FormatInt(mod, 10), strconv.FormatInt(rem, 10)
	}
	var res kcpCancelRes
	if _, err = k.post(ctx, k.c.BaseURL+"/gw/mod/v1/cancel", body, &res); err != nil {
		return res, err
	}
	if res.ResCd != "0000" {
		return res, &PaymentError{Status: 200, Code: res.ResCd, Message: res.ResMsg, Final: true}
	}
	return res, nil
}

// post는 JSON을 보내고 답을 out에 푼다. 시간 초과·5xx·읽을 수 없는 답·res_cd 없는 4xx(인증서·서명 설정 실수 포함)는 결과 모름이다
func (k *KCP) post(ctx context.Context, u string, body any, out any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept-Charset", "UTF-8")
	res, err := k.c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: kcp %s: %v", ErrPaymentUnknown, kcpPath(u), err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: kcp read: %v", ErrPaymentUnknown, err)
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("%w: kcp http %d", ErrPaymentUnknown, res.StatusCode)
	}
	if err = json.Unmarshal(data, out); err != nil {
		return nil, fmt.Errorf("%w: kcp reply is not JSON (http %d)", ErrPaymentUnknown, res.StatusCode)
	}
	var head struct {
		ResCd string `json:"res_cd"`
		Code  string `json:"Code"`
	}
	_ = json.Unmarshal(data, &head)
	if head.ResCd == "" && head.Code == "" {
		return nil, fmt.Errorf("%w: kcp reply without result code (http %d)", ErrPaymentUnknown, res.StatusCode)
	}
	return data, nil
}

func kcpPath(u string) string {
	if p, err := url.Parse(u); err == nil {
		return p.Path
	}
	return ""
}

// ParseWebhook: KCP 알림은 가상계좌·에스크로 전용이라 이 어댑터가 쓰지 않는다(서명도 없다)
func (k *KCP) ParseWebhook(http.Header, []byte) (PaymentHint, error) {
	return PaymentHint{}, fmt.Errorf("%w: kcp webhooks (virtual account, escrow) are not supported", ErrBadNotice)
}

// ---- 개인키 읽기 ----

var (
	oidPBES2      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}
	oidPBKDF2     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12}
	oidHMACSHA1   = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 7}
	oidHMACSHA256 = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}
	oidHMACSHA512 = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 11}
	oidAES128CBC  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 2}
	oidAES192CBC  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 22}
	oidAES256CBC  = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}
)

type kcpAlgID struct {
	Algorithm  asn1.ObjectIdentifier
	Parameters asn1.RawValue `asn1:"optional"`
}

func kcpParseKey(pemText, password string) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(strings.TrimSpace(pemText)))
	if blk == nil {
		return nil, errors.New("iap: kcp private key is not PEM")
	}
	der := blk.Bytes
	switch {
	case blk.Type == "ENCRYPTED PRIVATE KEY":
		var err error
		if der, err = kcpDecryptPKCS8([]byte(password), blk.Bytes); err != nil {
			return nil, err
		}
	case x509.IsEncryptedPEMBlock(blk): //nolint:staticcheck // 옛 방식(DEK-Info) 암호화 PEM도 받는다
		var err error
		if der, err = x509.DecryptPEMBlock(blk, []byte(password)); err != nil { //nolint:staticcheck
			return nil, fmt.Errorf("iap: kcp private key password: %w", err)
		}
	}
	if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, errors.New("iap: kcp private key is not RSA")
	}
	if rk, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return rk, nil
	}
	return nil, errors.New("iap: kcp private key cannot be parsed (wrong password?)")
}

// kcpDecryptPKCS8은 암호화된 PKCS#8(PBES2: PBKDF2 + AES-CBC, openssl 기본)을 푼다
func kcpDecryptPKCS8(password, der []byte) ([]byte, error) {
	var info struct {
		Alg  kcpAlgID
		Data []byte
	}
	if rest, err := asn1.Unmarshal(der, &info); err != nil || len(rest) != 0 || !info.Alg.Algorithm.Equal(oidPBES2) {
		return nil, errors.New("iap: kcp private key: unsupported encryption (only PBES2)")
	}
	var p2 struct {
		KDF kcpAlgID
		Enc kcpAlgID
	}
	if _, err := asn1.Unmarshal(info.Alg.Parameters.FullBytes, &p2); err != nil || !p2.KDF.Algorithm.Equal(oidPBKDF2) {
		return nil, errors.New("iap: kcp private key: unsupported KDF")
	}
	var kdf struct {
		Salt   []byte
		Iter   int
		KeyLen int      `asn1:"optional"`
		PRF    kcpAlgID `asn1:"optional"`
	}
	if _, err := asn1.Unmarshal(p2.KDF.Parameters.FullBytes, &kdf); err != nil || kdf.Iter <= 0 {
		return nil, errors.New("iap: kcp private key: bad PBKDF2 parameters")
	}
	var h func() hash.Hash = sha1.New
	switch {
	case len(kdf.PRF.Algorithm) == 0 || kdf.PRF.Algorithm.Equal(oidHMACSHA1):
	case kdf.PRF.Algorithm.Equal(oidHMACSHA256):
		h = sha256.New
	case kdf.PRF.Algorithm.Equal(oidHMACSHA512):
		h = sha512.New
	default:
		return nil, errors.New("iap: kcp private key: unsupported PRF")
	}
	keyLen := 0
	switch {
	case p2.Enc.Algorithm.Equal(oidAES128CBC):
		keyLen = 16
	case p2.Enc.Algorithm.Equal(oidAES192CBC):
		keyLen = 24
	case p2.Enc.Algorithm.Equal(oidAES256CBC):
		keyLen = 32
	default:
		return nil, errors.New("iap: kcp private key: unsupported cipher")
	}
	var iv []byte
	if _, err := asn1.Unmarshal(p2.Enc.Parameters.FullBytes, &iv); err != nil || len(iv) != aes.BlockSize {
		return nil, errors.New("iap: kcp private key: bad IV")
	}
	key, err := pbkdf2.Key(h, string(password), kdf.Salt, kdf.Iter, keyLen)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(key)
	if err != nil || len(info.Data) == 0 || len(info.Data)%aes.BlockSize != 0 {
		return nil, errors.New("iap: kcp private key: bad ciphertext")
	}
	plain := make([]byte, len(info.Data))
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(plain, info.Data)
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("iap: kcp private key: wrong password")
	}
	return plain[:len(plain)-pad], nil
}
