package iap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/awa/go-iap/appstore"
	"github.com/awa/go-iap/appstore/api"
	"github.com/golang-jwt/jwt/v5"
)

// appleAPI는 go-iap 클라이언트에서 우리가 쓰는 메서드만 고른 것이다.
// 시험에서는 이것만 가진 가짜를 끼운다.
type appleAPI interface {
	GetTransactionInfo(ctx context.Context, transactionID string) (*api.TransactionInfoResponse, error)
	ParseSignedTransaction(signed string) (*api.JWSTransaction, error)
	GetALLSubscriptionStatuses(ctx context.Context, originalTransactionID string, query *url.Values) (*api.StatusResponse, error)
	GetAllNotificationHistory(ctx context.Context, body api.NotificationHistoryRequest, duration time.Duration) ([]api.NotificationHistoryResponseItem, error)
}

// appleExtendAPI는 구독 갱신일을 미루는 클라이언트다. 라이브러리가 응답 본문을 버리고 상태 코드만 준다
type appleExtendAPI interface {
	ExtendSubscriptionRenewalDate(ctx context.Context, originalTransactionId string, body api.ExtendRenewalDateRequest) (int, error)
}

// AppleConfig는 App Store Server API 키다. 값은 환경변수에서 읽고 저장소에 적지 않는다.
// appleHistoryAPI는 알림 이력만 묻는 클라이언트다(샌드박스용).
type appleHistoryAPI interface {
	GetAllNotificationHistory(ctx context.Context, body api.NotificationHistoryRequest, duration time.Duration) ([]api.NotificationHistoryResponseItem, error)
}

// appleProbeAPI는 테스트 알림을 요청하고 전달 결과를 묻는 클라이언트다. 라이브러리가 응답을 풀지 않고 상태 코드와 본문을 준다
type appleProbeAPI interface {
	SendRequestTestNotification(ctx context.Context) (int, []byte, error)
	GetTestNotificationStatus(ctx context.Context, testNotificationToken string) (int, []byte, error)
}

type AppleConfig struct {
	KeyP8    []byte // .p8 파일 내용
	KeyID    string
	IssuerID string
	BundleID string
}

type Apple struct {
	api      appleAPI
	bundleID string
	// parseRenewal은 서명된 갱신 정보의 서명과 인증서 사슬을 확인하고 내용을 푼다. 시험에서는 가짜로 바꾼다.
	parseRenewal func(signed string) (*api.JWSRenewalInfoDecodedPayload, error)
	// verifyNotice는 알림의 서명과 인증서 사슬을 확인하고 내용을 푼다. 시험에서는 가짜로 바꾼다.
	verifyNotice func(signed string, into *appstore.SubscriptionNotificationV2DecodedPayload) error
	// sandboxHistory는 샌드박스 환경의 알림 이력을 묻는다. 라이브러리의 대체 클라이언트는 이력을 운영에만 물어서 따로 둔다. nil이면 묻지 않는다
	sandboxHistory appleHistoryAPI
	// extend는 운영 환경, sandboxExtend는 샌드박스 환경의 구독 갱신일을 미룬다. 운영에 없는 구독(404)이면 샌드박스에 묻는다. nil이면 Extend가 오류다(시험)
	extend, sandboxExtend appleExtendAPI
	// probe는 테스트 알림을 요청한다. 운영 주소로만 부르므로 애플은 운영 알림 주소로 보낸다. nil이면 Probe가 오류다(시험)
	probe appleProbeAPI
	// sandboxProbe는 출시 전(운영 API가 401)에 샌드박스로 테스트 알림을 요청한다. 애플은 샌드박스 알림 주소로 보낸다. nil이면 출시 전에는 시험을 건너뛴다
	sandboxProbe appleProbeAPI
	// prodHistoryOK는 이 프로세스에서 운영 이력 조회가 한 번이라도 성공했는지다. 성공한 뒤의 운영 401은 출시 전이 아니라 고장이다
	prodHistoryOK atomic.Bool
	lim           limiter // 한도(429)에 걸리면 Retry-After까지 부르지 않는다. 거래 조회용
	listLim       limiter // 알림 이력 조회용. 따로 센다(ListRester)
}

// RestingUntil은 한도에 걸려 언제까지 쉬는지 준다(Rester).
func (a *Apple) RestingUntil() time.Time { return a.lim.restingUntil() }

// ListRestingUntil은 알림 이력 조회가 언제까지 쉬는지 준다(ListRester).
func (a *Apple) ListRestingUntil() time.Time { return a.listLim.restingUntil() }

// NewApple은 운영에 먼저 묻고, 없으면 샌드박스에 묻는 클라이언트를 만든다.
// 심사와 TestFlight 구매가 샌드박스 거래라서 필요하다(ADR-0002 D15).
func NewApple(c AppleConfig) *Apple {
	verifier := appstore.New()
	client := api.NewStoreClientWithSandboxFallback(&api.StoreConfig{
		KeyContent: c.KeyP8,
		KeyID:      c.KeyID,
		Issuer:     c.IssuerID,
		BundleID:   c.BundleID,
	})
	sandbox := api.NewStoreClient(&api.StoreConfig{
		KeyContent: c.KeyP8,
		KeyID:      c.KeyID,
		Issuer:     c.IssuerID,
		BundleID:   c.BundleID,
		Sandbox:    true,
	})
	return &Apple{
		api:            client,
		probe:          client,
		extend:         client,
		sandboxExtend:  sandbox,
		sandboxHistory: sandbox,
		sandboxProbe:   sandbox,
		bundleID:       c.BundleID,
		parseRenewal:   parseAppleRenewal,
		verifyNotice: func(signed string, into *appstore.SubscriptionNotificationV2DecodedPayload) error {
			return verifier.ParseNotificationV2WithClaim(signed, into)
		},
	}
}

func (a *Apple) Route() Route  { return RouteApple }
func (a *Apple) AppID() string { return a.bundleID }

// Verify는 앱이 낸 서명된 거래(JWS)의 서명과 인증서 사슬을 확인하고 거래 ID를 꺼낸다.
// 여기서 꺼낸 값으로 지급하지 않는다. 지급 근거는 이 ID로 스토어에 다시 물어 받은 답이다.
func (a *Apple) Verify(kind Kind, proof string) (Ref, error) {
	t, err := a.api.ParseSignedTransaction(proof)
	if err != nil || t == nil || t.TransactionID == "" {
		return Ref{}, fmt.Errorf("apple: %w", ErrBadProof)
	}
	if t.BundleID != a.bundleID {
		return Ref{}, fmt.Errorf("apple: %w", ErrWrongApp)
	}
	return Ref{Kind: kind, ID: t.TransactionID}, nil
}

// Lookup은 거래 ID로 묻는다. 애플은 종류와 상관없이 같은 주소라 ref.Kind는 쓰지 않는다.
func (a *Apple) Lookup(ctx context.Context, ref Ref) (Purchase, error) {
	transactionID := ref.ID
	if err := a.lim.check(RouteApple); err != nil {
		return Purchase{}, err
	}
	rsp, err := a.api.GetTransactionInfo(ctx, transactionID)
	if err != nil {
		if rl := a.lim.note(RouteApple, err); isRateLimit(rl) {
			return Purchase{}, rl
		}
		if errors.Is(err, api.TransactionIdNotFoundError) {
			return Purchase{}, fmt.Errorf("apple %s: %w", transactionID, ErrNotFound)
		}
		return Purchase{}, fmt.Errorf("apple 거래 조회 %s: %w", transactionID, err)
	}
	// 응답 본문도 애플이 서명한 문자열이다. 서명·인증서 검증은 라이브러리가 한다(ADR-0001 결정 9).
	t, err := a.api.ParseSignedTransaction(rsp.SignedTransactionInfo)
	if err != nil {
		return Purchase{}, fmt.Errorf("apple 서명 확인 %s: %w", transactionID, err)
	}
	return fromApple(t), nil
}

func fromApple(t *api.JWSTransaction) Purchase {
	env := EnvProduction
	if t.Environment != api.Production {
		env = EnvSandbox // 모르는 값은 매출에서 빠지는 쪽으로 둔다
	}
	state := StatePaid
	// 소모성 상품은 가족 공유가 되지 않는다(애플이 막는다). 소유 유형을 보지 않는다:
	// 모르는 값이 와도 돈을 낸 사람이 못 받고 재전송만 되풀이되는 일이 없게 한다(애플 거래는 서버가 환불할 수 없다)
	if t.Type != api.Consumable && !appleOwned(t.InAppOwnershipType) {
		state = StateInactive
	}
	if t.RevocationDate != 0 {
		state = StateRevoked
	}
	// 부분 환불의 비율. 범위를 벗어난 값이나 비율 없는 부분 환불은 전액 환불로 둔다(더 준 것으로 남지 않는 쪽)
	partial := 0
	if state == StateRevoked && t.RevocationType == api.REFUND_PRORATED && t.RevocationPercentage > 0 && t.RevocationPercentage < 100000 {
		partial = int(t.RevocationPercentage)
	}
	p := Purchase{
		Route:                 RouteApple,
		RefundMilliPercent:    partial,
		State:                 state,
		Acknowledged:          true,
		TransactionID:         t.TransactionID,
		OriginalTransactionID: t.OriginalTransactionId,
		BundleID:              t.BundleID,
		ProductID:             t.ProductID,
		AccountToken:          t.AppAccountToken,
		Env:                   env,
		PurchasedAt:           msTime(t.PurchaseDate),
		ExpiresAt:             msTime(t.ExpiresDate),
		RevokedAt:             msTime(t.RevocationDate),
		Currency:              t.Currency,
		PriceMilli:            t.Price, // 애플은 이미 x1000 값으로 준다
		Country:               Country(t.Storefront),
		OfferKind:             appleOfferKind(t.OfferType, t.OfferDiscountType),
	}
	if t.Type == api.AutoRenewable && !p.PurchasedAt.IsZero() && p.ExpiresAt.After(p.PurchasedAt) {
		p.ServicePeriodStart, p.ServicePeriodEnd = p.PurchasedAt, p.ExpiresAt
	}
	return p
}

// appleOfferKind는 거래의 혜택 값(offerType, offerDiscountType)을 우리 값으로 줄인다. 혜택이 없으면 빈 값이다.
//   - offerDiscountType이 FREE_TRIAL이면 무료 체험이다. offerType과 상관없다(프로모션 오퍼의 무료 체험도 체험이다)
//   - offerType 1은 첫 구독 할인(introductory offer), 2는 프로모션 오퍼, 3은 오퍼 코드다. 4(윈백 오퍼)를 포함해 그 밖의 값은 모두 "프로모션"으로 둔다
//
// 확인 필요: offerDiscountType은 거래 정보에 나중에 더해진 값이라 이 값이 없는 거래가 있을 수 있다. 그런 무료 체험은 offerType 1이라
// 여기서는 "첫 구독 할인"으로 보인다. 라이브러리 타입과 문서로 필드 이름과 값을 확인했고 실제 샌드박스 응답으로는 보지 못했다
func appleOfferKind(offerType int32, discount api.OfferDiscountType) string {
	if discount == api.OfferDiscountTypeFreeTrial {
		return OfferFreeTrial
	}
	switch offerType {
	case 0:
		return ""
	case 1:
		return OfferIntroPrice
	}
	return OfferPromotion
}

// appleOwned는 이 거래를 산 사람 본인의 것으로 볼지다(이슈 #36, #42).
//   - PURCHASED: 본인이 샀다.
//   - FAMILY_SHARED: 가족이 산 것을 나눠 받았다. 가족 공유를 켜지 않기로 했으니 지급하지 않는다(App Store Connect에서 켜도 서버가 막는다).
//   - ASSIGNED(2026-10부터): 멀티시트 구독에서 조직·그룹이 산 자리를 배정받았다. 멀티시트를 쓰지 않으니 지급하지 않는다(아래 '그 밖의 값'으로 기록된다).
//   - 그 밖의 값: 애플이 새로 만든 유형이다. 뜻을 모르니 지급하지 않고 기록한다.
//   - 빈 값: 본인 것으로 본다. 애플은 모든 거래에 이 값을 넣는다. 빠진 경우까지 막으면 돈을 낸 사람이 못 받는다.
func appleOwned(ownership string) bool {
	switch ownership {
	case "", "PURCHASED":
		return true
	case "FAMILY_SHARED":
		return false
	}
	log.Printf("iap apple: unknown inAppOwnershipType=%q (not granted)", ownership)
	return false
}

// msTime은 애플의 밀리초 시각을 UTC로 바꾼다. 0은 "없음"이다.
func msTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// Subscription은 원 거래 ID로 구독의 지금 상태를 묻는다.
// 애플의 답에는 그 구독 그룹의 줄기들이 들어 있다. 물어본 원 거래 ID의 줄기를 고른다.
func (a *Apple) Subscription(ctx context.Context, originalID string) (Purchase, error) {
	if err := a.lim.check(RouteApple); err != nil {
		return Purchase{}, err
	}
	rsp, err := a.api.GetALLSubscriptionStatuses(ctx, originalID, nil)
	if err != nil {
		if rl := a.lim.note(RouteApple, err); isRateLimit(rl) {
			return Purchase{}, rl
		}
		if errors.Is(err, api.TransactionIdNotFoundError) || errors.Is(err, api.OriginalTransactionIdNotFoundError) {
			return Purchase{}, fmt.Errorf("apple 구독 %s: %w", originalID, ErrNotFound)
		}
		return Purchase{}, fmt.Errorf("apple 구독 상태 조회 %s: %w", originalID, err)
	}
	for _, group := range rsp.Data {
		for _, item := range group.LastTransactions {
			if item.OriginalTransactionId != originalID {
				continue
			}
			t, err := a.api.ParseSignedTransaction(item.SignedTransactionInfo)
			if err != nil {
				return Purchase{}, fmt.Errorf("apple 서명 확인 %s: %w", originalID, err)
			}
			p := fromApple(t)
			p.State = appleStatus(item.Status, p.State)
			if p.State == StatePaid && !appleOwned(t.InAppOwnershipType) {
				p.State = StateInactive // 구독 상태가 유효해도 본인이 산 것이 아니면 권한을 주지 않는다
			}
			r, err := a.parseRenewal(item.SignedRenewalInfo)
			if err != nil {
				return Purchase{}, fmt.Errorf("apple 갱신 정보 서명 확인 %s: %w", originalID, err)
			}
			p.AutoRenew = r.AutoRenewStatus == api.AutoRenewStatusOn
			p.GraceUntil = msTime(r.GracePeriodExpiresDate)
			// 결제 재시도(상태 3)는 권한이 없다. 유예(상태 4)에도 애플은 결제를 재시도하지만 그때는 권한이 있어 여기에 넣지 않는다
			p.BillingRetry = item.Status == api.SubscriptionRetryPeriod
			p.PriceChange = applePriceChange(r.PriceIncreaseStatus)
			p.NextProductID = appleNextProduct(p.ProductID, p.AutoRenew, r.AutoRenewProductId)
			return p, nil
		}
	}
	return Purchase{}, fmt.Errorf("apple 구독 %s: 답에 그 줄기가 없음: %w", originalID, ErrNotFound)
}

// appleNextProduct는 다음 갱신 때 바뀔 상품이다. 같은 그룹 안에서 요금제를 바꾸면(예: 월간을 쓰다 연간을 사면) 애플은
// 지금 구독을 그대로 두고 다음 갱신부터 새 상품으로 바꾸는 예약을 한다. 그동안 거래와 상품 ID는 옛 것이라 앱이 이 값으로 예약을 알린다
func appleNextProduct(current string, autoRenew bool, next string) string {
	if !autoRenew || next == "" || next == current {
		return ""
	}
	return next
}

// applePriceChange는 갱신 정보의 가격 인상 동의 상태(priceIncreaseStatus)를 우리 값으로 줄인다.
// 값이 없으면(nil) 가격 인상이 없다. 0은 사용자가 아직 동의하지 않음, 1은 동의함이다.
//
// 확인 필요: 동의가 필요 없는 인상(사용자에게 알리기만 하는 인상)일 때 이 값이 1로 오는지 비어 있는지는 문서로 확인하지 못했다.
// 알림 PRICE_INCREASE의 부가 종류는 PENDING(동의 안 함)과 ACCEPTED(동의했거나 동의가 필요 없음)다.
// 그래서 1은 "동의함"으로 적되, 동의가 필요 없던 인상도 여기에 섞일 수 있다
func applePriceChange(status *int32) string {
	if status == nil {
		return ""
	}
	switch *status {
	case 0:
		return PriceChangePending
	case 1:
		return PriceChangeAgreed
	}
	return "" // 모르는 값은 기록하지 않는다
}

// parseAppleRenewal은 서명된 갱신 정보(JWS)를 확인하고 푼다.
// 라이브러리의 ParseJWSEncodeString을 쓰지 않는 이유: 본문에 특정 글자가 있는지로 종류를 추측하고,
// 점(.)이 없는 문자열에서는 패닉한다. 여기서는 형식을 먼저 보고, 거래와 같은 인증서 사슬 확인을 거친다.
func parseAppleRenewal(signed string) (*api.JWSRenewalInfoDecodedPayload, error) {
	if strings.Count(signed, ".") != 2 {
		return nil, errors.New("서명된 값의 형식이 다름")
	}
	key, err := (&appstore.Cert{}).ExtractPublicKeyFromToken(signed)
	if err != nil {
		return nil, err
	}
	var r api.JWSRenewalInfoDecodedPayload
	if _, err = jwt.ParseWithClaims(signed, &r, func(*jwt.Token) (interface{}, error) { return key, nil }); err != nil {
		return nil, err
	}
	return &r, nil
}

// appleStatus는 애플의 구독 상태 값을 지급 판단용 상태로 줄인다. 1 활성과 4 유예만 권한이 있다.
// 3 결제 재시도와 2 만료는 권한이 없고, 5는 환불·취소다. 모르는 값은 권한 없음으로 둔다.
func appleStatus(status api.AutoRenewSubscriptionStatus, fromTransaction State) State {
	if fromTransaction == StateRevoked {
		return StateRevoked
	}
	switch status {
	case api.SubscriptionActive, api.SubscriptionGracePeriod:
		return StatePaid
	case api.SubscriptionRevoked:
		return StateRevoked
	}
	return StateInactive
}

// Confirm은 애플에서는 할 일이 없다. 앱이 지급 응답을 받은 뒤 거래를 끝낸다(ADR-0002 D10).
func (a *Apple) Confirm(context.Context, Ref, string, bool) error { return nil }

// appleExtendServiceIssue는 연장 사유 코드 3(서비스 장애나 중단)이다.
const appleExtendServiceIssue = 3

// Extend는 구독 갱신일을 days일 미룬다(Extender). 운영에 없는 구독이면 샌드박스에 다시 요청한다(심사·TestFlight 구독).
// 200이 아니면 모두 실패다. 403은 대상이 아닌 구독이다(무료 체험 중, 결제 재시도 중, 365일에 2번을 넘김, 가족 공유로 받은 구독).
func (a *Apple) Extend(ctx context.Context, originalID string, days int, requestID string) error {
	if a.extend == nil {
		return errors.New("apple: 연장 클라이언트가 없다")
	}
	if days < 1 || days > ExtendMaxDays {
		return fmt.Errorf("apple 연장: 날수는 1~%d", ExtendMaxDays)
	}
	if err := a.lim.check(RouteApple); err != nil {
		return err
	}
	body := api.ExtendRenewalDateRequest{ExtendByDays: int32(days), ExtendReasonCode: appleExtendServiceIssue, RequestIdentifier: requestID}
	status, err := a.extend.ExtendSubscriptionRenewalDate(ctx, originalID, body)
	if (status == http.StatusNotFound || status == http.StatusUnauthorized) && a.sandboxExtend != nil {
		status, err = a.sandboxExtend.ExtendSubscriptionRenewalDate(ctx, originalID, body)
	}
	if err != nil {
		if rl := a.lim.note(RouteApple, err); isRateLimit(rl) {
			return rl
		}
		return fmt.Errorf("apple 연장(%d): %w", status, err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("apple 연장: 상태 %d", status)
	}
	return nil
}

// ParseNotice는 애플 서버 알림(V2)의 본문을 확인하고 푼다.
// 서명·인증서 확인은 라이브러리가 한다. 우리 앱의 알림인지(번들 ID)는 여기서 본다.
func (a *Apple) ParseNotice(body []byte) (Notice, error) {
	var envelope struct {
		SignedPayload string `json:"signedPayload"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.SignedPayload == "" {
		return Notice{}, fmt.Errorf("apple 알림 본문: %w", ErrBadNotice)
	}
	var payload appstore.SubscriptionNotificationV2DecodedPayload
	if err := a.verifyNotice(envelope.SignedPayload, &payload); err != nil {
		return Notice{}, fmt.Errorf("apple 알림 서명 확인: %w", err)
	}
	if payload.NotificationUUID == "" {
		return Notice{}, fmt.Errorf("apple 알림 ID 없음: %w", ErrBadNotice)
	}
	kind := string(payload.NotificationType)
	if payload.Subtype != "" {
		kind += "/" + string(payload.Subtype)
	}
	n := Notice{Route: RouteApple, ID: payload.NotificationUUID, Type: kind, SentAt: msTime(payload.SignedDate), Test: payload.NotificationType == "TEST"}
	bundle, environment := payload.Data.BundleID, payload.Data.Environment
	if bundle == "" { // 묶음 알림(갱신일 일괄 연장 등)은 data 대신 summary에 있다
		bundle, environment = payload.Summary.BundleID, payload.Summary.Environment
	}
	if payload.NotificationType == appstore.NotificationTypeV2ExternalPurchaseToken {
		// data가 없고 토큰에 번들 ID가 있다. 환경은 토큰 ID 머리(SANDBOX)로 안다
		// go-iap의 페이로드에는 externalPurchaseToken 칸이 없다. 서명을 확인한 같은 JWS의 본문을 다시 풀어 꺼낸다
		var ext struct {
			ExternalPurchaseToken json.RawMessage `json:"externalPurchaseToken"`
		}
		if err := jwsBody(envelope.SignedPayload, &ext); err != nil {
			return Notice{}, fmt.Errorf("apple 알림 %s 외부 구매 토큰: %w", n.ID, err)
		}
		t, err := decodeExternalToken(ext.ExternalPurchaseToken)
		if err != nil {
			return Notice{}, fmt.Errorf("apple 알림 %s: %w", n.ID, err)
		}
		if t.BundleID != a.bundleID {
			return Notice{}, fmt.Errorf("apple 알림 %s: %w", n.ID, ErrWrongApp)
		}
		n.ExternalToken, n.Env = &t, t.Env()
		return n, nil
	}
	if bundle != a.bundleID {
		return Notice{}, fmt.Errorf("apple 알림 %s: %w", n.ID, ErrWrongApp)
	}
	n.Env = EnvSandbox
	if strings.EqualFold(environment, string(api.Production)) {
		n.Env = EnvProduction
	}
	if signed := string(payload.Data.SignedTransactionInfo); signed != "" {
		t, err := a.api.ParseSignedTransaction(signed)
		if err != nil {
			return Notice{}, fmt.Errorf("apple 알림 %s 거래 서명 확인: %w", n.ID, err)
		}
		ref := Ref{Kind: KindProduct, ID: t.TransactionID}
		if t.Type == api.AutoRenewable {
			ref.Kind = KindSubscription
			n.OriginalID = t.OriginalTransactionId
		}
		n.Target = &ref
	}
	return n, nil
}

// Probe는 애플에 테스트 알림을 요청한다(POST /inApps/v1/notifications/test).
// 운영 주소로 부르면 애플은 App Store Connect에 적은 운영 알림 주소로 TEST 알림을 보낸다.
// 알림 주소를 적지 않았으면 여기서 오류가 난다. 그것도 "알림이 오지 않는다"는 답이다
//
// 출시 전 앱은 운영 API가 401을 준다(이력 조회와 같다). 그때는 샌드박스에 요청한다. 애플은 샌드박스 알림 주소로 보낸다.
// 심사와 TestFlight 구매의 알림이 그 주소로 오므로 출시 전에 확인해야 하는 길이 바로 이쪽이다.
// 샌드박스로 받은 표에는 appleSandboxProbe를 앞에 붙여 ProbeResult가 같은 환경에 묻게 한다
func (a *Apple) Probe(ctx context.Context) (string, error) {
	if a.probe == nil {
		return "", errors.New("apple: probe not configured")
	}
	code, body, err := a.probe.SendRequestTestNotification(ctx)
	prefix := ""
	// 운영 조회가 한 번이라도 됐으면 그 뒤의 401은 출시 전이 아니라 고장이다
	if code == http.StatusUnauthorized && !a.prodHistoryOK.Load() {
		if a.sandboxProbe == nil {
			return "", fmt.Errorf("apple: test notification request: status 401: %w", ErrProbeNotReady)
		}
		code, body, err = a.sandboxProbe.SendRequestTestNotification(ctx)
		if code == http.StatusUnauthorized {
			// 샌드박스도 401이면 키가 아직 이 앱에 통하지 않는다. 시험할 수 없는 상태로 본다
			return "", fmt.Errorf("apple: sandbox test notification request: status 401: %w", ErrProbeNotReady)
		}
		prefix = appleSandboxProbe
	}
	if err != nil {
		return "", fmt.Errorf("apple: test notification request: status %d: %w", code, err)
	}
	var out struct {
		Token string `json:"testNotificationToken"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Token == "" {
		return "", fmt.Errorf("apple: test notification request: status %d", code)
	}
	return prefix + out.Token, nil
}

// appleSandboxProbe는 샌드박스에 요청한 테스트 알림의 표 앞에 붙는다. 애플의 표에는 ':'가 없다(base64url과 '_')
const appleSandboxProbe = "sandbox:"

// ProbeResult는 테스트 알림의 전달 결과를 묻는다(GET /inApps/v1/notifications/test/{token}).
// 애플은 전달 시도마다 결과를 적는다(처음 한 번과 다시 보내기). 마지막 시도의 결과를 돌려준다. SUCCESS가 아니면 우리 서버가 받지 못한 것이다
// (TIMED_OUT, TLS_ISSUE, UNSUCCESSFUL_HTTP_RESPONSE_CODE 등). 아직 시도가 없으면 sent가 false다
func (a *Apple) ProbeResult(ctx context.Context, token string) (result string, ok, sent bool, err error) {
	if a.probe == nil {
		return "", false, false, errors.New("apple: probe not configured")
	}
	asked := a.probe
	if rest, sandbox := strings.CutPrefix(token, appleSandboxProbe); sandbox {
		if a.sandboxProbe == nil {
			return "", false, false, errors.New("apple: sandbox probe not configured")
		}
		asked, token = a.sandboxProbe, rest
	}
	code, body, err := asked.GetTestNotificationStatus(ctx, token)
	// 404는 "그 알림의 결과가 아직 없다"로 본다. 방금 요청한 표라서 틀린 표일 수는 없다. 끝까지 404면 부른 쪽이 "시도 기록 없음"으로 알린다
	if code == http.StatusNotFound {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("apple: test notification status: status %d: %w", code, err)
	}
	var out struct {
		Attempts []struct {
			At     int64  `json:"attemptDate"`
			Result string `json:"sendAttemptResult"`
		} `json:"sendAttempts"`
	}
	if code != http.StatusOK || json.Unmarshal(body, &out) != nil {
		return "", false, false, fmt.Errorf("apple: test notification status: status %d", code)
	}
	if len(out.Attempts) == 0 {
		return "", false, false, nil
	}
	last := out.Attempts[0]
	for _, at := range out.Attempts[1:] {
		if at.At > last.At {
			last = at
		}
	}
	return last.Result, last.Result == "SUCCESS", true, nil
}
