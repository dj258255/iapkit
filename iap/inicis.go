package iap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// KG이니시스 표준결제(INIStdPay, https://manual.inicis.com/pay/stdpay_pc.html) 서버 승인 모델 + INIAPI v2(취소·조회).
//   - 결제창(INIStdPay.js)에 줄 값을 서버가 서명한다(Prepare). 이니시스를 부르지 않는다
//   - 결제창이 인증을 마치면 returnUrl로 resultCode·authToken·authUrl·netCancelUrl·idc_name이 온다. 앱은 이 값을 params로 넘기고
//     결제 키(tid)는 승인 뒤에야 생기므로 providerKey는 비운다. 서버가 authUrl로 승인한다(Confirm)
//   - authUrl·netCancelUrl은 앱이 보낸 값이라 믿지 않는다: https, {fc,ks,stg}stdpay.inicis.com, idc_name과 같은 센터만 받는다
//   - 성공은 resultCode "0000"이다(INIAPI 취소는 "00", 조회는 "SUCCESS")
//   - 승인 결과를 모르면(시간 초과, 5xx, 읽을 수 없는 답) 망취소(netCancelUrl)를 건다. 망취소가 성공하면 결제가 없었던 것이므로 실패로 닫고,
//     망취소도 모르면 결과 모름이다(주문 번호 조회로 닫는다). 망취소는 인증 뒤 10분 안에만 된다
//   - 승인은 됐는데 우리 쪽 확인(주문 번호·금액)이 틀려도 망취소로 되돌린다
//   - 멱등 키가 없다. 취소는 부르기 전에 조회해 두고, 결과를 모르면 다시 조회해 남은 금액이 줄었는지로 판단한다
//   - 가상 계좌는 승인이 계좌 발급이다(입금 대기). 입금 통보(NOTI)는 서명이 없어 본문을 믿지 않고 조회로 확인한다
//   - 원화만 받는다(금액은 원 단위 정수)

const RouteInicis Route = "inicis"

type InicisConfig struct {
	MID        string // 상점 아이디
	SignKey    string // 웹결제 Sign Key(상점관리자 > 계약정보 > KEY 정보). 결제창 서명과 승인 서명에 쓴다. 로그에 남기지 않는다
	APIKey     string // INIAPI 키(취소·조회). 비면 Cancel·Get·GetByOrder는 쓸 수 없다
	ClientIP   string // INIAPI 요청을 보내는 우리 서버 IP(이니시스가 거래 확인에 쓴다). INIAPI를 쓰면 필수
	Sandbox    bool   // true면 스테이징 결제 센터(stg)만 받는다. 아니면 운영 센터(fc, ks)만
	ReturnURL  string // 결제창 인증 결과가 POST될 주소(앱이나 앱 서버의 페이지)
	CloseURL   string // 결제창 닫기 주소(선택)
	APIBaseURL string // 기본 https://iniapi.inicis.com
	Client     *http.Client
	Now        func() time.Time
}

type Inicis struct {
	c InicisConfig
	// allowURL은 승인·망취소 주소를 받을지 정한다. 기본은 이니시스 결제 센터 도메인만. 시험에서만 바꾼다
	allowURL func(u *url.URL, idc string) bool
}

func NewInicis(c InicisConfig) *Inicis {
	c.MID, c.SignKey, c.APIKey = strings.TrimSpace(c.MID), strings.TrimSpace(c.SignKey), strings.TrimSpace(c.APIKey)
	if c.APIBaseURL == "" {
		c.APIBaseURL = "https://iniapi.inicis.com"
	}
	c.APIBaseURL = strings.TrimRight(c.APIBaseURL, "/")
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 35 * time.Second}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	n := &Inicis{c: c}
	n.allowURL = n.inicisHost
	return n
}

func (n *Inicis) Route() Route { return RouteInicis }

// KeyFromApprovalOnly: tid는 승인 응답에만 있다(ApprovalKeyed)
func (n *Inicis) KeyFromApprovalOnly() {}

func (n *Inicis) Env() Env {
	if n.c.Sandbox {
		return EnvSandbox
	}
	return EnvProduction
}

func (n *Inicis) WebhookAck() (string, string) { return "text/plain;charset=utf-8", "OK" }

// 이니시스 결제 센터 도메인. 공식 문서(PC 표준결제): 스테이징 stgstdpay, 운영 fcstdpay · ksstdpay (*.inicis.com)
func (n *Inicis) inicisHost(u *url.URL, idc string) bool {
	hosts := map[string]string{"fc": "fcstdpay.inicis.com", "ks": "ksstdpay.inicis.com"}
	if n.c.Sandbox {
		hosts = map[string]string{"stg": "stgstdpay.inicis.com"}
	}
	if u.Scheme != "https" || u.User != nil || u.Port() != "" && u.Port() != "443" {
		return false
	}
	if idc != "" {
		return hosts[idc] != "" && u.Hostname() == hosts[idc]
	}
	for _, h := range hosts {
		if u.Hostname() == h {
			return true
		}
	}
	return false
}

const inicisApprovePath, inicisNetCancelPath = "/api/payAuth", "/api/netCancel"

// checkURL은 앱이 준 주소가 이니시스 도메인의 정해진 경로인지 본다. 경로와 쿼리를 앱이 고를 수 있으면, 엉뚱한 답을 받게 해
// 이미 지급한 결제의 authToken으로 망취소를 걸게 하거나(물건은 받고 돈은 돌려받는다) 요청에 값을 끼워 넣을 수 있다
func (n *Inicis) checkURL(raw, idc, path string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.EscapedPath() != path || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !n.allowURL(u, idc) {
		return "", false
	}
	return u.String(), true
}

func inicisSHA256(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func inicisSHA512(s string) string {
	h := sha512.Sum512([]byte(s))
	return hex.EncodeToString(h[:])
}

// 결제창 서명 값. 공식 샘플은 "key=값"을 &로 잇고 키 이름은 사전순이다
//   - signature    = sha256("oid="+oid+"&price="+price+"&timestamp="+timestamp)
//   - verification = sha256("oid="+oid+"&price="+price+"&signKey="+signKey+"&timestamp="+timestamp)
//   - mKey         = sha256(signKey)
func (n *Inicis) windowSigns(oid, price, ts string) (sig, ver, mkey string) {
	sig = inicisSHA256("oid=" + oid + "&price=" + price + "&timestamp=" + ts)
	ver = inicisSHA256("oid=" + oid + "&price=" + price + "&signKey=" + n.c.SignKey + "&timestamp=" + ts)
	return sig, ver, inicisSHA256(n.c.SignKey)
}

// 승인·망취소 서명 값(같은 식)
//   - signature    = sha256("authToken="+authToken+"&timestamp="+timestamp)
//   - verification = sha256("authToken="+authToken+"&signKey="+signKey+"&timestamp="+timestamp)
func (n *Inicis) authSigns(tok, ts string) (sig, ver string) {
	return inicisSHA256("authToken=" + tok + "&timestamp=" + ts),
		inicisSHA256("authToken=" + tok + "&signKey=" + n.c.SignKey + "&timestamp=" + ts)
}

var inicisMethods = map[string]string{MethodCard: "Card", MethodTransfer: "DirectBank", MethodVirtualAccount: "VBank", MethodMobile: "HPP"}

// Prepare는 이니시스를 부르지 않는다. 결제창(INIStdPay.pay)에 넘길 값을 서명해 준다. 결제 키 tid는 승인 뒤에 생긴다.
// 구매자 이름·연락처(buyername, buyertel, buyeremail)는 앱이 폼에 더한다. stdjsUrl은 폼 칸이 아니라 불러올 스크립트 주소다
func (n *Inicis) Prepare(_ context.Context, r CheckoutRequest) (Checkout, error) {
	if !strings.EqualFold(r.Currency, "KRW") {
		return Checkout{}, fmt.Errorf("iap: inicis takes KRW only, got %s", r.Currency)
	}
	if r.Amount <= 0 || r.OrderID == "" {
		return Checkout{}, fmt.Errorf("iap: inicis needs an order id and a positive amount")
	}
	ts := strconv.FormatInt(n.c.Now().UnixMilli(), 10)
	price := strconv.FormatInt(r.Amount, 10)
	sig, ver, mkey := n.windowSigns(r.OrderID, price, ts)
	script := "https://stdpay.inicis.com/stdjs/INIStdPay.js"
	if n.c.Sandbox {
		script = "https://stgstdpay.inicis.com/stdjs/INIStdPay.js"
	}
	params := map[string]string{"version": "1.0", "mid": n.c.MID, "oid": r.OrderID, "price": price, "timestamp": ts, "use_chkfake": "Y",
		"signature": sig, "verification": ver, "mKey": mkey, "currency": "WON", "goodname": r.OrderName, "returnUrl": n.c.ReturnURL,
		"acceptmethod": "centerCd(Y)", "stdjsUrl": script}
	if n.c.CloseURL != "" {
		params["closeUrl"] = n.c.CloseURL
	}
	if r.Method != "" {
		m, ok := inicisMethods[r.Method]
		if !ok {
			return Checkout{}, fmt.Errorf("%w: inicis %s", ErrUnsupportedMethod, r.Method)
		}
		params["gopaymethod"] = m
	}
	return Checkout{Params: params}, nil
}

// Confirm은 인증 결과를 확인하고 승인한다. params에 authToken이 없으면(대조가 다시 부름) 승인을 다시 걸지 않고 조회만 한다
func (n *Inicis) Confirm(ctx context.Context, r ConfirmRequest) (Payment, error) {
	tok := r.Params["authToken"]
	if tok == "" {
		if r.ProviderKey != "" {
			return n.Get(ctx, r.ProviderKey)
		}
		return n.GetByOrder(ctx, r.OrderID)
	}
	fail := func(code, msg string) (Payment, error) {
		return Payment{}, &PaymentError{Status: 400, Code: code, Message: msg, Final: true}
	}
	if r.Amount <= 0 || !strings.EqualFold(r.Currency, "KRW") && r.Currency != "" {
		return fail("INVALID_REQUEST", "원화 양수 금액만 받는다")
	}
	if code := r.Params["resultCode"]; code != "0000" {
		return fail("AUTH_"+code, r.Params["resultMsg"])
	}
	if m := r.Params["mid"]; m != "" && m != n.c.MID {
		return fail("BAD_MID", "상점 아이디가 맞지 않는다")
	}
	if o := r.Params["orderNumber"]; o != "" && o != r.OrderID {
		return fail("BAD_ORDER", "주문 번호가 맞지 않는다")
	}
	if r.ProviderKey != "" {
		return fail("INVALID_REQUEST", "authToken과 결제 번호를 같이 보낼 수 없다") // tid는 승인 응답으로만 안다
	}
	idc := r.Params["idc_name"]
	authURL, ok := n.checkURL(r.Params["authUrl"], idc, inicisApprovePath)
	if !ok {
		return fail("BAD_AUTH_URL", "승인 주소가 이니시스 도메인이 아니다")
	}
	netCancelURL, ok := n.checkURL(r.Params["netCancelUrl"], idc, inicisNetCancelPath) // 없거나 틀리면 망취소를 걸지 못한다(아래에서 결과 모름으로 둔다)
	if !ok {
		netCancelURL = ""
	}

	ts := strconv.FormatInt(n.c.Now().UnixMilli(), 10)
	sig, ver := n.authSigns(tok, ts)
	price := strconv.FormatInt(r.Amount, 10)
	form := url.Values{"mid": {n.c.MID}, "authToken": {tok}, "timestamp": {ts}, "signature": {sig}, "verification": {ver},
		"charset": {"UTF-8"}, "format": {"JSON"}, "price": {price}}
	data, err := n.postForm(ctx, authURL, form)
	var head struct {
		ResultCode string `json:"resultCode"`
		ResultMsg  string `json:"resultMsg"`
	}
	if err == nil {
		if json.Unmarshal(data, &head) != nil || head.ResultCode == "" {
			err = fmt.Errorf("%w: inicis approval reply without resultCode", ErrPaymentUnknown)
		}
	}
	if err != nil {
		// 결과를 모른다: 승인됐을 수도 있으니 망취소로 되돌린다
		return Payment{}, n.netCancel(ctx, netCancelURL, tok, err)
	}
	if head.ResultCode != "0000" {
		return Payment{}, &PaymentError{Status: 200, Code: head.ResultCode, Message: head.ResultMsg, Final: true}
	}
	p, err := inicisDecodeApproval(data)
	if err != nil {
		return Payment{}, n.netCancel(ctx, netCancelURL, tok, fmt.Errorf("%w: %v", ErrPaymentUnknown, err))
	}
	if p.OrderID != r.OrderID {
		// 다른 주문의 승인이다. 이미 지급한 결제의 authToken을 다시 보냈을 수 있어 망취소하지 않는다
		log.Printf("iap alert: inicis approval belongs to another order: asked=%s approved=%s", r.OrderID, p.OrderID)
		return fail("BAD_ORDER", "다른 주문의 승인이다")
	}
	// 승인은 됐다. 금액이 다르면 되돌린다
	if p.Amount != r.Amount {
		mismatch := &PaymentError{Status: 200, Code: "MISMATCH", Message: "승인 금액이 주문과 다르다", Final: true}
		if nerr := n.netCancel(ctx, netCancelURL, tok, mismatch); nerr != mismatch {
			return Payment{}, nerr
		}
		return Payment{}, mismatch
	}
	return p, nil
}

// netCancel은 승인 결과가 불확실하거나 우리 확인이 틀렸을 때 망취소를 건다. cause는 그 원인이다.
// 되돌렸으면 cause가 *PaymentError면 그대로, 아니면 "망취소됨" 실패를 준다. 되돌리지 못했으면 결과 모름이다
func (n *Inicis) netCancel(ctx context.Context, ncURL, tok string, cause error) error {
	if ncURL == "" {
		return fmt.Errorf("%w: inicis approval unknown and no valid netCancelUrl: %v", ErrPaymentUnknown, cause)
	}
	// 승인이 시간 초과로 끝났으면 ctx의 마감도 지났다. 되돌리는 호출에는 새 마감을 준다
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	ts := strconv.FormatInt(n.c.Now().UnixMilli(), 10)
	sig, ver := n.authSigns(tok, ts)
	data, err := n.postForm(ctx, ncURL, url.Values{"mid": {n.c.MID}, "authToken": {tok}, "timestamp": {ts}, "signature": {sig},
		"verification": {ver}, "charset": {"UTF-8"}, "format": {"JSON"}})
	var head struct {
		ResultCode string `json:"resultCode"`
		ResultMsg  string `json:"resultMsg"`
	}
	if err != nil || json.Unmarshal(data, &head) != nil || head.ResultCode != "0000" {
		return fmt.Errorf("%w: inicis net cancel did not confirm (%v / %s): %v", ErrPaymentUnknown, err, head.ResultCode, cause)
	}
	if pe, ok := cause.(*PaymentError); ok {
		return pe
	}
	return &PaymentError{Status: 200, Code: "NET_CANCELED", Message: "승인 결과를 몰라 망취소했다", Final: true}
}

// postForm은 승인·망취소 주소로 폼을 보낸다. 전송 실패, 5xx, 429는 결과 모름이다
func (n *Inicis) postForm(ctx context.Context, target string, form url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=utf-8")
	req.Header.Set("Accept", "application/json")
	res, err := n.c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: inicis POST: %v", ErrPaymentUnknown, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: inicis read: %v", ErrPaymentUnknown, err)
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("%w: inicis http %d", ErrPaymentUnknown, res.StatusCode)
	}
	return data, nil
}

// inicisInt는 문자열("4900")이나 숫자로 오는 금액을 받는다
type inicisInt int64

func (i *inicisInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*i = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("inicis amount %q", s)
	}
	*i = inicisInt(v)
	return nil
}

var inicisSecretKeys = map[string]bool{"buyerName": true, "buyerTel": true, "buyerEmail": true, "custEmail": true, "CARD_Num": true,
	"VACT_Num": true, "VACT_Name": true, "VACT_InputName": true, "HPP_Num": true, "ACCT_Name": true, "CSHR_ResultCode": true,
	"cardInfo": true, "acctInfo": true, "vacctInfo": true, "cashReceiptInfo": true, "goodsName": true, "goodName": true}

// 이니시스 시각: applDate "20261219" + applTime "103001"(KST)
func inicisTime(d, t string) time.Time {
	if len(d) != 8 {
		return time.Time{}
	}
	if len(t) != 6 {
		t = "000000"
	}
	v, err := time.ParseInLocation("20060102150405", d+t, kst)
	if err != nil {
		return time.Time{}
	}
	return v
}

func inicisDecodeApproval(raw []byte) (Payment, error) {
	var p struct {
		ResultCode string    `json:"resultCode"`
		TID        string    `json:"tid"`
		MOID       string    `json:"MOID"`
		TotPrice   inicisInt `json:"TotPrice"`
		PayMethod  string    `json:"payMethod"`
		ApplDate   string    `json:"applDate"`
		ApplTime   string    `json:"applTime"`
		VactDate   string    `json:"VACT_Date"`
		VactTime   string    `json:"VACT_Time"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return Payment{}, fmt.Errorf("iap: inicis approval: %w", err)
	}
	if p.TID == "" || p.MOID == "" || p.TotPrice <= 0 {
		return Payment{}, fmt.Errorf("iap: inicis approval without tid, MOID or TotPrice")
	}
	st := PayPaid
	out := Payment{Route: RouteInicis, ProviderKey: p.TID, OrderID: p.MOID, ProviderState: p.ResultCode, Method: p.PayMethod, Amount: int64(p.TotPrice),
		Balance: int64(p.TotPrice), Currency: "KRW", ApprovedAt: inicisTime(p.ApplDate, p.ApplTime), Raw: scrubJSON(raw, inicisSecretKeys)}
	if strings.EqualFold(p.PayMethod, "VBank") || strings.EqualFold(p.PayMethod, "Vacct") {
		st = PayWaitingDeposit // 승인은 계좌 발급이다
		out.DepositDue = inicisTime(p.VactDate, p.VactTime)
	}
	out.State = st
	return out, nil
}

// ---- INIAPI v2 (취소, 조회) ----

// inicisAPI는 INIAPI v2를 부른다. hashData = sha512(INIAPIKey + mid + type + timestamp + data)이고 data는 요청에 실린 그 JSON 글자다.
// resultCode가 ok에 없으면 결과를 모르는 것으로 본다(조회) 또는 거절이다(취소는 호출한 쪽이 정한다)
func (n *Inicis) inicisAPI(ctx context.Context, path, typ string, data any) (head inicisAPIHead, raw []byte, err error) {
	if n.c.APIKey == "" || n.c.ClientIP == "" {
		return head, nil, fmt.Errorf("iap: inicis INIAPI needs APIKey and ClientIP")
	}
	var db bytes.Buffer
	enc := json.NewEncoder(&db)
	enc.SetEscapeHTML(false)
	if err = enc.Encode(data); err != nil {
		return head, nil, err
	}
	dj := strings.TrimRight(db.String(), "\n")
	ts := n.c.Now().In(kst).Format("20060102150405")
	body := map[string]any{"mid": n.c.MID, "type": typ, "timestamp": ts, "clientIp": n.c.ClientIP,
		"hashData": inicisSHA512(n.c.APIKey + n.c.MID + typ + ts + dj), "data": json.RawMessage(dj)}
	// 해시한 글자를 그대로 보낸다. json.Marshal은 data 안의 <, >, &를 \u003c 모양으로 바꾼다
	var rb bytes.Buffer
	enc = json.NewEncoder(&rb)
	enc.SetEscapeHTML(false)
	if err = enc.Encode(body); err != nil {
		return head, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.c.APIBaseURL+path, &rb)
	if err != nil {
		return head, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := n.c.Client.Do(req)
	if err != nil {
		return head, nil, fmt.Errorf("%w: inicis %s: %v", ErrPaymentUnknown, path, err)
	}
	defer res.Body.Close()
	raw, err = io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return head, nil, fmt.Errorf("%w: inicis read: %v", ErrPaymentUnknown, err)
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return head, nil, fmt.Errorf("%w: inicis http %d", ErrPaymentUnknown, res.StatusCode)
	}
	if json.Unmarshal(raw, &head) != nil || head.ResultCode == "" {
		return head, nil, fmt.Errorf("%w: inicis reply without resultCode (http %d)", ErrPaymentUnknown, res.StatusCode)
	}
	return head, raw, nil
}

type inicisAPIHead struct {
	ResultCode string `json:"resultCode"`
	ResultMsg  string `json:"resultMsg"`
}

func (h inicisAPIHead) ok() bool { return h.ResultCode == "00" || h.ResultCode == "SUCCESS" }

type inicisInquiry struct {
	TID                     string     `json:"tid"`
	OID                     string     `json:"oid"`
	TransactionStatus       string     `json:"transactionStatus"`
	Price                   inicisInt  `json:"price"`
	AvailablePartCancelPrce *inicisInt `json:"availablePartCancelPrice"`
	PayMethod               string     `json:"paymethod"`
	ApprovedDate            string     `json:"approvedDate"`
	ApprovedTime            string     `json:"approvedTime"`
	CancelDate              string     `json:"cancelDate"`
	CancelTime              string     `json:"cancelTime"`
}

var inicisStates = map[string]PayState{"APPROVAL": PayPaid, "CANCEL": PayCanceled, "PART_CANCEL": PayPartialCanceled,
	"DEPOSIT_COMPLETED": PayPaid, "NON_DEPOSIT": PayWaitingDeposit, "DEPOSIT_CANCELED": PayCanceled,
	"WAITING_FOR_REFUND": PayCanceled, "REFUND_COMPLETED": PayCanceled}

// INIAPI data는 문서 순서(tid, oid, msg, price, confirmPrice, currency)로 JSON을 만든다. 같은 글자를 해시하고 보낸다
type inicisData struct {
	TID          string `json:"tid,omitempty"`
	OID          string `json:"oid,omitempty"`
	Msg          string `json:"msg,omitempty"`
	Price        string `json:"price,omitempty"`
	ConfirmPrice string `json:"confirmPrice,omitempty"`
	Currency     string `json:"currency,omitempty"`
}

func (n *Inicis) inquire(ctx context.Context, data inicisData) (Payment, error) {
	h, raw, err := n.inicisAPI(ctx, "/v2/pg/inquiry", "inquiry", data)
	if err != nil {
		return Payment{}, err
	}
	if !h.ok() {
		// 없는 거래인지 계약이 없는지 가를 수 없다. 실패로 닫지 않고 결과 모름으로 둔다
		return Payment{}, fmt.Errorf("%w: inicis inquiry %s %s", ErrPaymentUnknown, h.ResultCode, h.ResultMsg)
	}
	var q inicisInquiry
	if err = json.Unmarshal(raw, &q); err != nil {
		return Payment{}, fmt.Errorf("iap: inicis inquiry: %w", err)
	}
	st, ok := inicisStates[q.TransactionStatus]
	if !ok {
		return Payment{}, fmt.Errorf("iap: inicis unknown transactionStatus %q", q.TransactionStatus)
	}
	out := Payment{Route: RouteInicis, ProviderKey: q.TID, OrderID: q.OID, State: st, ProviderState: q.TransactionStatus, Method: q.PayMethod,
		Amount: int64(q.Price), Balance: int64(q.Price), Currency: "KRW", ApprovedAt: inicisTime(q.ApprovedDate, q.ApprovedTime),
		Raw: scrubJSON(raw, inicisSecretKeys)}
	if q.AvailablePartCancelPrce != nil {
		out.Balance = int64(*q.AvailablePartCancelPrce)
	}
	if st == PayCanceled {
		out.Balance = 0
	}
	// 조회는 취소 내역을 한 건씩 주지 않는다: 지금까지 취소한 합을 한 줄로 둔다(키 하나, 금액은 늘어날 수 있다)
	if c := out.Amount - out.Balance; c > 0 && (st == PayCanceled || st == PayPartialCanceled) {
		out.Cancels = []PayCancel{{Key: q.TID + ":cancels", Amount: c, Cumulative: true, At: inicisTime(q.CancelDate, q.CancelTime)}}
	}
	return out, nil
}

// Get은 승인 거래 번호(tid)로 조회한다
func (n *Inicis) Get(ctx context.Context, tid string) (Payment, error) {
	return n.inquire(ctx, inicisData{TID: tid})
}

// GetByOrder는 주문 번호로 조회한다. 이니시스의 "주문번호 중복방지" 계약이 있어야 되고, 가상 계좌는 주문 번호로 못 찾는다
func (n *Inicis) GetByOrder(ctx context.Context, orderID string) (Payment, error) {
	return n.inquire(ctx, inicisData{OID: orderID})
}

// Cancel은 전액 또는 일부를 취소한다(INIAPI v2 refund · partialRefund). 취소 요청에는 멱등 키가 없어서
// 먼저 조회해 남은 금액을 알아 두고, 결과를 모르면 다시 조회해 남은 금액이 줄었는지로 판단한다.
// 가상 계좌 환불(환불 계좌 필요)은 다루지 않는다
func (n *Inicis) Cancel(ctx context.Context, r CancelRequest) (Payment, error) {
	if r.Amount < 0 {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "음수 취소 금액", Final: true}
	}
	cur, err := n.Get(ctx, r.ProviderKey)
	if err != nil {
		return Payment{}, err
	}
	if cur.State == PayCanceled {
		return cur, nil
	}
	if cur.State == PayWaitingDeposit || strings.EqualFold(cur.Method, "VBank") || strings.EqualFold(cur.Method, "Vacct") {
		return Payment{}, &PaymentError{Status: 400, Code: "VBANK_REFUND_UNSUPPORTED", Message: "가상 계좌는 환불 계좌가 필요해 여기서 취소하지 않는다", Final: true}
	}
	msg := r.Reason
	if msg == "" {
		msg = "취소"
	}
	for len(msg) > 80 { // 80바이트 한도. 글자 중간을 자르지 않는다
		_, size := lastRune(msg)
		msg = msg[:len(msg)-size]
	}
	if r.alreadyApplied(cur) {
		return cur, nil
	}
	if r.Amount > cur.Balance {
		return Payment{}, &PaymentError{Status: 400, Code: "INVALID_REQUEST", Message: "남은 금액보다 많이 취소할 수 없다", Final: true}
	}
	var h inicisAPIHead
	if r.Amount == 0 || r.Amount == cur.Balance {
		h, _, err = n.inicisAPI(ctx, "/v2/pg/refund", "refund", inicisData{TID: r.ProviderKey, Msg: msg})
	} else {
		h, _, err = n.inicisAPI(ctx, "/v2/pg/partialRefund", "partialRefund", inicisData{TID: r.ProviderKey, Msg: msg,
			Price: strconv.FormatInt(r.Amount, 10), ConfirmPrice: strconv.FormatInt(cur.Balance-r.Amount, 10), Currency: "WON"})
	}
	if err != nil {
		if got, gerr := n.Get(ctx, r.ProviderKey); gerr == nil && (got.State == PayCanceled || got.Balance < cur.Balance) {
			return got, nil // 요청은 처리됐고 답만 놓쳤다
		}
		return Payment{}, err
	}
	if !h.ok() {
		return Payment{}, &PaymentError{Status: 200, Code: h.ResultCode, Message: h.ResultMsg, Final: true}
	}
	return n.Get(ctx, r.ProviderKey)
}

func lastRune(s string) (rune, int) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i]&0xC0 != 0x80 {
			r := []rune(s[i:])
			return r[0], len(s) - i
		}
	}
	return 0, len(s)
}

// ParseWebhook은 가상 계좌 입금 통보(NOTI)를 읽는다. 통보에는 서명이 없다(이니시스는 보낸 IP 확인을 권한다:
// 203.238.37.15, 183.109.71.153. 앞단에서 막는다). 본문을 믿지 않고 키트가 조회로 확인하므로 어느 결제를 볼지만 꺼낸다.
// 모바일·PRO형은 P_TID(계좌 발급 거래)·P_OID, PC형은 no_oid(입금 거래 no_tid는 발급 tid와 달라 쓰지 않는다)를 쓴다
func (n *Inicis) ParseWebhook(_ http.Header, body []byte) (PaymentHint, error) {
	v, err := url.ParseQuery(string(body))
	if err != nil {
		return PaymentHint{}, fmt.Errorf("%w: inicis noti: %v", ErrBadNotice, err)
	}
	sum := sha256.Sum256(body)
	hint := PaymentHint{DedupID: "sha256:" + base64.RawURLEncoding.EncodeToString(sum[:])}
	switch {
	case v.Get("P_OID") != "":
		hint.OrderID, hint.ProviderKey, hint.Kind = v.Get("P_OID"), v.Get("P_TID"), "P_STATUS_"+v.Get("P_STATUS")
		if m := v.Get("P_MID"); m != "" && m != n.c.MID {
			return PaymentHint{}, ErrBadNotice
		}
	case v.Get("no_oid") != "":
		hint.OrderID, hint.Kind = v.Get("no_oid"), "deposit"
		if m := v.Get("id_merchant"); m != "" && m != n.c.MID {
			return PaymentHint{}, ErrBadNotice
		}
	default:
		return PaymentHint{}, fmt.Errorf("%w: inicis noti without order number", ErrBadNotice)
	}
	return hint, nil
}
