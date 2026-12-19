package iap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/androidpublisher/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// 구글 Play 대체 결제 · 외부 혜택 거래 보고(Play Developer API externaltransactions).
// 사용자 선택 결제(user choice billing), 대체 결제만(alternative billing only), 외부 혜택(external offers)으로
// 앱 밖에서 끝난 거래를 구매 완료 뒤 24시간 안에 구글에 알린다. 환불도 알린다. 거래 ID는 우리가 정한다.
// 근거: developers.google.com/android-publisher/api-ref/rest/v3/externaltransactions,
// developer.android.com/google/play/billing/outside-gpb-backend (2026-12-19 확인)

// GoogleExternalTransaction은 보고할 거래 하나다. 금액은 거래 통화의 micros(1 단위 = 1,000,000)
type GoogleExternalTransaction struct {
	ID           string // externalTransactionId. 1~63자 [a-zA-Z0-9_-], 패키지 안에서 유일, 개인 정보를 넣지 않는다
	PreTaxMicros int64
	TaxMicros    int64
	Currency     string
	At           time.Time // 거래가 끝난 시각
	RegionCode   string    // 사용자 세금 주소의 나라(ISO 3166-1 두 글자)
	// AdministrativeArea는 인도 거래에서만 필요한 주 이름(구글 목록, 예: KERALA)
	AdministrativeArea string
	// Token은 Play Billing Library가 앱에 준 externalTransactionToken. 한 번 구매와 구독의 첫 거래에 넣는다
	Token     string
	Recurring bool   // 구독(자동 갱신)
	InitialID string // 구독 갱신이면 첫 거래의 ID(이때 Token은 넣지 않는다)
}

// GoogleExternalRefund는 보고한 거래의 환불 하나다. 부분 환불이면 RefundID와 PreTaxMicros, 남은 전부면 Full
type GoogleExternalRefund struct {
	TransactionID string
	Full          bool
	RefundID      string // 부분 환불마다 고유. 같은 거래 안에서 다시 쓰면 실패한다
	PreTaxMicros  int64  // 환불하는 세전 금액. 남은 세전 금액보다 작아야 한다
	Currency      string
	At            time.Time
}

// GoogleExternalState는 구글에 적힌 거래의 지금 상태다(조회)
type GoogleExternalState struct {
	Canceled            bool  // 전액 환불됨(TRANSACTION_CANCELED)
	CurrentPreTaxMicros int64 // 환불을 뺀 세전 금액
	Test                bool  // 라이선스 테스터 거래(수수료 없음)
}

var (
	// ErrGoogleExternalNotFound는 조회한 거래가 구글에 없다는 뜻이다(만들지 않았다)
	ErrGoogleExternalNotFound = errors.New("google external transaction not found")
	// ErrGoogleExternalExists는 같은 ID의 거래가 이미 있다는 뜻이다(앞선 시도가 닿았다. 조회로 확인한다)
	ErrGoogleExternalExists = errors.New("google external transaction already exists")
)

// googleQuotaReasons는 403이지만 기다리면 풀리는 사유다(구글 API 공통 오류 사유)
var googleQuotaReasons = map[string]bool{"rateLimitExceeded": true, "userRateLimitExceeded": true, "quotaExceeded": true, "dailyLimitExceeded": true}

var googleExternalIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,63}$`)

// ValidGoogleExternalID는 거래 · 환불 ID가 구글 규칙에 맞는지 본다
func ValidGoogleExternalID(id string) bool { return googleExternalIDRe.MatchString(id) }

// GoogleExternalConfig는 보고 클라이언트 설정이다. KeyJSON은 스토어 검증과 같은 서비스 계정 키
// (Play Console 권한 "주문 및 구독 관리"). Endpoint · Client는 시험용(인증 없이 그 주소로 부른다)
type GoogleExternalConfig struct {
	KeyJSON     []byte
	PackageName string
	Endpoint    string
	Client      *http.Client
}

// GoogleExternal은 구글 외부 거래 보고 클라이언트다
type GoogleExternal struct {
	svc *androidpublisher.Service
	pkg string
}

func NewGoogleExternal(c GoogleExternalConfig) (*GoogleExternal, error) {
	if c.PackageName == "" {
		return nil, errors.New("google 외부 거래: 패키지 이름이 없다")
	}
	var opts []option.ClientOption
	if c.Endpoint != "" {
		hc := c.Client
		if hc == nil {
			hc = &http.Client{Timeout: 10 * time.Second}
		}
		opts = append(opts, option.WithEndpoint(c.Endpoint), option.WithHTTPClient(hc))
	} else {
		conf, err := google.JWTConfigFromJSON(c.KeyJSON, androidpublisher.AndroidpublisherScope)
		if err != nil {
			return nil, fmt.Errorf("google 외부 거래: %w", err)
		}
		ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: 10 * time.Second})
		opts = append(opts, option.WithHTTPClient(conf.Client(ctx)))
	}
	svc, err := androidpublisher.NewService(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("google 외부 거래: %w", err)
	}
	return &GoogleExternal{svc: svc, pkg: c.PackageName}, nil
}

func (g *GoogleExternal) PackageName() string { return g.pkg }

func googlePrice(micros int64, currency string) *androidpublisher.Price {
	return &androidpublisher.Price{Currency: currency, PriceMicros: strconv.FormatInt(micros, 10)}
}

// Create는 거래를 보고한다. 같은 ID가 이미 있으면 ErrGoogleExternalExists, 구글이 받지 않으면 *PaymentError(Final),
// 결과를 모르면 ErrPaymentUnknown
func (g *GoogleExternal) Create(ctx context.Context, t GoogleExternalTransaction) error {
	if !ValidGoogleExternalID(t.ID) {
		return &PaymentError{Status: 400, Code: "bad_id", Message: "externalTransactionId must be 1-63 of [a-zA-Z0-9_-]", Final: true}
	}
	et := &androidpublisher.ExternalTransaction{
		OriginalPreTaxAmount: googlePrice(t.PreTaxMicros, t.Currency),
		OriginalTaxAmount:    googlePrice(t.TaxMicros, t.Currency),
		TransactionTime:      t.At.UTC().Format(time.RFC3339Nano),
		UserTaxAddress:       &androidpublisher.ExternalTransactionAddress{RegionCode: t.RegionCode, AdministrativeArea: t.AdministrativeArea},
	}
	if t.Recurring {
		r := &androidpublisher.RecurringExternalTransaction{ExternalSubscription: &androidpublisher.ExternalSubscription{SubscriptionType: "RECURRING"}}
		if t.InitialID != "" {
			r.InitialExternalTransactionId = t.InitialID
		} else {
			r.ExternalTransactionToken = t.Token
		}
		et.RecurringTransaction = r
	} else {
		et.OneTimeTransaction = &androidpublisher.OneTimeExternalTransaction{ExternalTransactionToken: t.Token}
	}
	_, err := g.svc.Externaltransactions.Createexternaltransaction("applications/"+g.pkg, et).ExternalTransactionId(t.ID).Context(ctx).Do()
	return googleExternalErr("create", err, false)
}

// Refund는 보고한 거래의 환불을 알린다
func (g *GoogleExternal) Refund(ctx context.Context, r GoogleExternalRefund) error {
	req := &androidpublisher.RefundExternalTransactionRequest{RefundTime: r.At.UTC().Format(time.RFC3339Nano)}
	if r.Full {
		req.FullRefund = &androidpublisher.FullRefund{}
	} else {
		if !ValidGoogleExternalID(r.RefundID) {
			return &PaymentError{Status: 400, Code: "bad_id", Message: "refundId must be 1-63 of [a-zA-Z0-9_-]", Final: true}
		}
		req.PartialRefund = &androidpublisher.PartialRefund{RefundId: r.RefundID, RefundPreTaxAmount: googlePrice(r.PreTaxMicros, r.Currency)}
	}
	_, err := g.svc.Externaltransactions.Refundexternaltransaction(g.name(r.TransactionID), req).Context(ctx).Do()
	return googleExternalErr("refund", err, false)
}

// Get은 거래의 지금 상태를 읽는다. 없으면 ErrGoogleExternalNotFound
func (g *GoogleExternal) Get(ctx context.Context, id string) (GoogleExternalState, error) {
	et, err := g.svc.Externaltransactions.Getexternaltransaction(g.name(id)).Context(ctx).Do()
	if err != nil {
		return GoogleExternalState{}, googleExternalErr("get", err, true)
	}
	st := GoogleExternalState{Canceled: et.TransactionState == "TRANSACTION_CANCELED", Test: et.TestPurchase != nil}
	if et.CurrentPreTaxAmount == nil {
		// 늘 채워지는 칸이다. 비면 환불이 닿았는지 셀 수 없으니 모름으로 둔다
		return st, fmt.Errorf("google 외부 거래 get: currentPreTaxAmount 없음: %w", ErrPaymentUnknown)
	}
	if st.CurrentPreTaxMicros, err = strconv.ParseInt(et.CurrentPreTaxAmount.PriceMicros, 10, 64); err != nil {
		return st, fmt.Errorf("google 외부 거래 get: currentPreTaxAmount %q: %w", et.CurrentPreTaxAmount.PriceMicros, ErrPaymentUnknown)
	}
	return st, nil
}

func (g *GoogleExternal) name(id string) string {
	return "applications/" + g.pkg + "/externalTransactions/" + url.PathEscape(id)
}

// googleExternalErr는 구글 오류를 키트 오류로 바꾼다. 400 · 403(국가 미지원, 권한 없는 프로그램 등)은 구글이 받지 않은 것,
// 404는 (조회면) 없음, 409는 이미 있음, 그 밖은 결과 모름이다(401 · 429 · 5xx · 연결 끊김)
func googleExternalErr(op string, err error, get bool) error {
	if err == nil {
		return nil
	}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		reason := ""
		if len(ge.Errors) > 0 {
			reason = ge.Errors[0].Reason
		}
		switch {
		case ge.Code == http.StatusForbidden && googleQuotaReasons[reason]:
			return fmt.Errorf("google 외부 거래 %s: HTTP 403 %s: %w", op, reason, ErrPaymentUnknown) // 할당량: 기다렸다 다시
		case ge.Code == http.StatusNotFound && get:
			return ErrGoogleExternalNotFound
		case ge.Code == http.StatusConflict:
			return ErrGoogleExternalExists
		case ge.Code == http.StatusBadRequest || ge.Code == http.StatusForbidden || (ge.Code == http.StatusNotFound && !get):
			msg := ge.Message
			if len(msg) > 500 {
				msg = msg[:500]
			}
			return &PaymentError{Status: ge.Code, Code: reason, Message: msg, Final: true}
		}
		return fmt.Errorf("google 외부 거래 %s: HTTP %d: %w", op, ge.Code, ErrPaymentUnknown)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // 주소를 오류에 싣지 않는다
	}
	return fmt.Errorf("google 외부 거래 %s: %v: %w", op, err, ErrPaymentUnknown)
}
