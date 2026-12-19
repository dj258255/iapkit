package iap

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/awa/go-iap/appstore/api"
)

// 애플 외부 구매 보고(External Purchase Server API). 앱이 StoreKit 외부 구매 API(안내 시트, 링크 열기, 커스텀 링크)로 받은
// 외부 구매 토큰과 그 토큰으로 일어난 거래를 애플에 보고한다. 거래가 없었던 토큰도 보고해야 한다.
//   - 토큰은 서명 없는 base64url JSON이다. 우리 앱의 토큰인지(번들 ID)만 본다
//   - 보고는 PUT /externalPurchase/v1/reports, 확인은 GET /externalPurchase/v1/reports/{requestIdentifier}. 인증은 App Store Server API와 같은 JWT
//   - 샌드박스 토큰(externalPurchaseId가 SANDBOX로 시작)은 샌드박스 주소로만 보낸다
// 근거: developer.apple.com/documentation/externalpurchaseserverapi, storekit/receiving-and-decoding-external-purchase-tokens

// 외부 구매 토큰 종류(커스텀 링크 토큰만 있다. 안내 시트 · 링크 토큰은 빈 값)
const (
	ExternalTokenAcquisition    = "ACQUISITION"
	ExternalTokenServices       = "SERVICES"
	ExternalTokenCoreTechnology = "CORE_TECHNOLOGY"
)

// 보고 상태(ExternalPurchaseReport.status)
const (
	ExternalReportLineItem          = "LINE_ITEM"
	ExternalReportNoLineItem        = "NO_LINE_ITEM"
	ExternalReportUnrecognizedToken = "UNRECOGNIZED_TOKEN"
	ExternalReportDuplicateToken    = "DUPLICATE_TOKEN"
)

// ExternalPurchaseToken은 외부 구매 토큰을 푼 값이다
type ExternalPurchaseToken struct {
	ExternalPurchaseID string    `json:"externalPurchaseId"`
	AppAppleID         int64     `json:"appAppleId"`
	BundleID           string    `json:"bundleId"`
	TokenType          string    `json:"tokenType"` // 커스텀 링크 토큰만
	CreatedAt          time.Time `json:"-"`
	ExpiresAt          time.Time `json:"-"` // 커스텀 링크 토큰만. 없으면 zero
}

// Sandbox는 샌드박스 토큰인지다
func (t ExternalPurchaseToken) Sandbox() bool {
	return strings.HasPrefix(t.ExternalPurchaseID, "SANDBOX")
}

// Env는 토큰의 환경이다
func (t ExternalPurchaseToken) Env() Env {
	if t.Sandbox() {
		return EnvSandbox
	}
	return EnvProduction
}

// DecodeExternalPurchaseToken은 앱이 보낸 토큰 글자를 푼다. base64url(패딩 있든 없든)과 표준 base64를 받는다
func DecodeExternalPurchaseToken(s string) (ExternalPurchaseToken, error) {
	s = strings.TrimSpace(s)
	var raw []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.StdEncoding, base64.RawStdEncoding} {
		if raw, err = enc.DecodeString(s); err == nil {
			break
		}
	}
	if err != nil || len(s) > 8192 {
		return ExternalPurchaseToken{}, fmt.Errorf("apple 외부 구매 토큰: %w", ErrBadNotice)
	}
	return decodeExternalToken(raw)
}

func decodeExternalToken(raw []byte) (ExternalPurchaseToken, error) {
	var v struct {
		ExternalPurchaseToken
		TokenCreationDate   int64 `json:"tokenCreationDate"`
		TokenExpirationDate int64 `json:"tokenExpirationDate"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.ExternalPurchaseID == "" || len(v.ExternalPurchaseID) > 128 || v.TokenCreationDate <= 0 {
		return ExternalPurchaseToken{}, fmt.Errorf("apple 외부 구매 토큰: %w", ErrBadNotice)
	}
	t := v.ExternalPurchaseToken
	t.CreatedAt = time.UnixMilli(v.TokenCreationDate)
	if v.TokenExpirationDate > 0 {
		t.ExpiresAt = time.UnixMilli(v.TokenExpirationDate)
	}
	return t, nil
}

// ExternalReport는 보고 한 건이다(ExternalPurchaseReport)
type ExternalReport struct {
	RequestIdentifier  string             `json:"requestIdentifier"` // UUID. 같은 보고를 다시 보낼 때 같은 값
	ExternalPurchaseID string             `json:"externalPurchaseId"`
	Status             string             `json:"status"`
	LineItems          []ExternalLineItem `json:"lineItems,omitempty"`
}

// ExternalLineItem은 거래 한 건이다(OneTimeBuyLineItem, SubscriptionBuyLineItem, RefundLineItem). 금액은 보고 통화의 milli-units(1 = 1/1000)
type ExternalLineItem struct {
	LineItemID                    string  `json:"lineItemId"`
	CreationDate                  int64   `json:"creationDate"` // UNIX 밀리초
	EventType                     string  `json:"eventType"`    // BUY, REFUND
	ProductType                   string  `json:"productType,omitempty"`
	ProductIdentifier             string  `json:"productIdentifier,omitempty"`
	Quantity                      int64   `json:"quantity,omitempty"` // 구매만
	AmountTaxInclusive            int64   `json:"amountTaxInclusive"`
	AmountTaxExclusive            int64   `json:"amountTaxExclusive"`
	TaxAmount                     int64   `json:"taxAmount"`
	NetAmountTaxExclusive         int64   `json:"netAmountTaxExclusive"`
	TaxCountry                    string  `json:"taxCountry"` // ISO 3166-1 alpha-3
	PricingCurrency               string  `json:"pricingCurrency"`
	ReportingCurrency             string  `json:"reportingCurrency"`
	ExchangeRate                  float64 `json:"exchangeRate,omitempty"` // 두 통화가 다를 때만
	ReferenceLineItemID           string  `json:"referenceLineItemId,omitempty"`
	SubscriptionEvent             string  `json:"subscriptionEvent,omitempty"`
	SubscriptionStartDate         int64   `json:"subscriptionStartDate,omitempty"`
	SubscriptionEndDate           int64   `json:"subscriptionEndDate,omitempty"`
	SubscriptionDaysOfPaidService *int32  `json:"subscriptionDaysOfPaidService,omitempty"`
}

// ErrExternalReportNotFound는 그 requestIdentifier로 받은 보고가 없다는 뜻이다(보낸 적 없거나 받지 않았다)
var ErrExternalReportNotFound = errors.New("apple: external purchase report not found")

// AppleExternalConfig는 보고 클라이언트 설정이다. 키는 App Store Server API 키를 그대로 쓴다
type AppleExternalConfig struct {
	KeyP8    []byte
	KeyID    string
	IssuerID string
	BundleID string
	// 비면 https://api.storekit.apple.com, https://api.storekit-sandbox.apple.com
	BaseURL, SandboxURL string
	Client              *http.Client
}

// AppleExternal은 외부 구매 보고 클라이언트다
type AppleExternal struct {
	c          AppleExternalConfig
	prod, sbox *api.Token
}

func NewAppleExternal(c AppleExternalConfig) *AppleExternal {
	if c.BaseURL == "" {
		c.BaseURL = "https://api.storekit.apple.com"
	}
	if c.SandboxURL == "" {
		c.SandboxURL = "https://api.storekit-sandbox.apple.com"
	}
	c.BaseURL, c.SandboxURL = strings.TrimRight(c.BaseURL, "/"), strings.TrimRight(c.SandboxURL, "/")
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 20 * time.Second}
	}
	mk := func(sandbox bool) *api.Token {
		t := &api.Token{}
		t.WithConfig(&api.StoreConfig{KeyContent: c.KeyP8, KeyID: c.KeyID, BundleID: c.BundleID, Issuer: c.IssuerID, Sandbox: sandbox})
		return t
	}
	return &AppleExternal{c: c, prod: mk(false), sbox: mk(true)}
}

// BundleID는 보고하는 앱이다. 토큰의 bundleId와 같아야 받는다
func (a *AppleExternal) BundleID() string { return a.c.BundleID }

// Send는 보고 한 건을 보낸다. 400은 *PaymentError(Final, 본문의 오류)다. 애플은 그 보고를 하나도 받지 않았다.
// 401 · 429 · 5xx · 연결 끊김은 ErrPaymentUnknown을 감싼다(같은 requestIdentifier로 다시 보내기 전에 Get으로 받았는지 본다)
func (a *AppleExternal) Send(ctx context.Context, r ExternalReport) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = a.do(ctx, http.MethodPut, strings.HasPrefix(r.ExternalPurchaseID, "SANDBOX"), "/externalPurchase/v1/reports", body)
	return err
}

// Get은 보낸 보고를 확인한다. 받지 않았으면 ErrExternalReportNotFound
func (a *AppleExternal) Get(ctx context.Context, requestID string, sandbox bool) error {
	_, err := a.do(ctx, http.MethodGet, sandbox, "/externalPurchase/v1/reports/"+url.PathEscape(requestID), nil)
	return err
}

func (a *AppleExternal) do(ctx context.Context, method string, sandbox bool, path string, body []byte) ([]byte, error) {
	base, tok := a.c.BaseURL, a.prod
	if sandbox {
		base, tok = a.c.SandboxURL, a.sbox
	}
	jwt, err := tok.GenerateIfExpired()
	if err != nil {
		return nil, fmt.Errorf("apple 외부 구매 보고 JWT: %w", err)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.c.Client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // 주소를 오류에 싣지 않는다
		}
		return nil, fmt.Errorf("apple 외부 구매 보고 %s: %v: %w", method, err, ErrPaymentUnknown)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	switch {
	case res.StatusCode == http.StatusOK:
		return out, nil
	case res.StatusCode == http.StatusNotFound && method == http.MethodGet:
		return nil, ErrExternalReportNotFound
	case res.StatusCode == http.StatusBadRequest:
		var e struct {
			ErrorCode    int64  `json:"errorCode"`
			ErrorMessage string `json:"errorMessage"`
		}
		_ = json.Unmarshal(out, &e)
		msg := e.ErrorMessage
		if msg == "" {
			msg = strings.TrimSpace(string(out))
			if len(msg) > 500 {
				msg = msg[:500]
			}
		}
		return nil, &PaymentError{Status: 400, Code: fmt.Sprint(e.ErrorCode), Message: msg, Final: true}
	default:
		return nil, fmt.Errorf("apple 외부 구매 보고 %s: 상태 %d: %w", method, res.StatusCode, ErrPaymentUnknown)
	}
}

// jwsBody는 JWS의 본문(가운데 부분)을 JSON으로 푼다. 서명은 보지 않는다. 서명을 이미 확인한 문자열에만 쓴다
func jwsBody(signed string, into any) error {
	parts := strings.Split(signed, ".")
	if len(parts) != 3 {
		return ErrBadNotice
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ErrBadNotice
	}
	if err = json.Unmarshal(raw, into); err != nil {
		return ErrBadNotice
	}
	return nil
}
