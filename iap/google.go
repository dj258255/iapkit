package iap

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/awa/go-iap/playstore"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/androidpublisher/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// googleAPI는 go-iap의 구글 클라이언트에서 우리가 쓰는 메서드만 고른 것이다.
type googleAPI interface {
	VerifySubscriptionV2(ctx context.Context, packageName, token string) (*androidpublisher.SubscriptionPurchaseV2, error)
	VerifyProductV2(ctx context.Context, packageName, token string) (*androidpublisher.ProductPurchaseV2, error)
	AcknowledgeSubscription(ctx context.Context, packageName, subscriptionID, token string, req *androidpublisher.SubscriptionPurchasesAcknowledgeRequest) error
	AcknowledgeProduct(ctx context.Context, packageName, productID, token, developerPayload string) error
	ConsumeProduct(ctx context.Context, packageName, productID, token string) error
	VoidedPurchases(ctx context.Context, packageName string, startTime, endTime, maxResult int64, token string, startIndex int64, productType playstore.VoidedPurchaseType) (*androidpublisher.VoidedPurchasesListResponse, error)
	Refund(ctx context.Context, packageName, orderID string) error
	GetOrder(ctx context.Context, packageName, orderID string) (*androidpublisher.Order, error)
	// DeferSubscription은 purchases.subscriptionsv2.defer다. go-iap에 없어 같은 키로 만든 서비스로 직접 부른다(googleClient)
	DeferSubscription(ctx context.Context, packageName, token, etag, duration string) error
}

// googleOrderTimeout은 금액을 받으려는 주문 조회(orders.get)의 제한 시간이다. 금액은 없어도 되므로 구매 조회보다 짧게 둔다
const googleOrderTimeout = 3 * time.Second

type Google struct {
	api         googleAPI
	packageName string
	lim         limiter // 한도(429)에 걸리면 Retry-After까지 부르지 않는다. 구매 조회·확인·환불용
	listLim     limiter // 무효 구매 목록용. 따로 센다(ListRester)
}

// RestingUntil은 한도에 걸려 언제까지 쉬는지 준다(Rester).
func (g *Google) RestingUntil() time.Time { return g.lim.restingUntil() }

// ListRestingUntil은 무효 구매 목록 조회가 언제까지 쉬는지 준다(ListRester).
func (g *Google) ListRestingUntil() time.Time { return g.listLim.restingUntil() }

// fail은 스토어 오류를 한도 초과면 RateLimitError로, 아니면 googleErr로 바꾼다.
func (g *Google) fail(err error) error {
	if rl := g.lim.note(RouteGoogle, err); isRateLimit(rl) {
		return rl
	}
	return googleErr(err)
}

// NewGoogle은 서비스 계정 키(JSON)로 클라이언트를 만든다.
// 만드는 순간 구글에서 접근 토큰을 한 번 받아 오므로, 키가 틀리거나 통신이 안 되면 여기서 실패한다.
func NewGoogle(serviceAccountJSON []byte, packageName string) (*Google, error) {
	c, err := playstore.New(serviceAccountJSON)
	if err != nil {
		return nil, fmt.Errorf("google 클라이언트: %w", err)
	}
	// go-iap의 Refund는 revoke를 넘기지 않아 환불만은 같은 키로 만든 서비스로 직접 부른다(googleClient.Refund).
	// go-iap와 같은 방법(10초 HTTP 제한)으로 만든다
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: 10 * time.Second})
	conf, err := google.JWTConfigFromJSON(serviceAccountJSON, androidpublisher.AndroidpublisherScope)
	if err != nil {
		return nil, fmt.Errorf("google 클라이언트: %w", err)
	}
	svc, err := androidpublisher.NewService(ctx, option.WithHTTPClient(conf.Client(ctx)))
	if err != nil {
		return nil, fmt.Errorf("google 클라이언트: %w", err)
	}
	return &Google{api: googleClient{Client: c, svc: svc}, packageName: packageName}, nil
}

// googleClient는 go-iap 클라이언트에 환불만 바꿔 끼운 것이다.
type googleClient struct {
	*playstore.Client
	svc *androidpublisher.Service
}

// Refund는 orders.refund를 revoke=true로 부른다. 우리가 환불하는 한 번 사는 상품 거래는 둘로 나뉜다
//   - 상한 넘김: 이미 소비했다. revoke는 할 일이 없다(소비한 상품은 개발자가 처리한다는 것이 구글 설명)
//   - 대상 모름, 주인 없음: 소비하지 않았다. revoke 없이 환불만 하면 구매가 사용자 소유로 남아 같은 상품을 다시 살 수 없다
//     (ADR-0002 표 "받지 않은 구글 구매 (#27)"의 사고 사례)
func (c googleClient) Refund(ctx context.Context, packageName, orderID string) error {
	return c.svc.Orders.Refund(packageName, orderID).Revoke(true).Context(ctx).Do()
}

// DeferSubscription은 구독의 다음 결제일을 duration("86400s" 모양)만큼 미룬다. etag가 구독의 지금 상태와 다르면 구글이 거절한다.
func (c googleClient) DeferSubscription(ctx context.Context, packageName, token, etag, duration string) error {
	_, err := c.svc.Purchases.Subscriptionsv2.Defer(packageName, token, &androidpublisher.DeferSubscriptionPurchaseRequest{
		DeferralContext: &androidpublisher.DeferralContext{Etag: etag, DeferDuration: duration},
	}).Context(ctx).Do()
	return err
}

// Extend는 구독의 다음 결제일을 days일 미룬다(Extender). originalID는 구매 토큰이다.
// 구독을 먼저 조회해 etag를 받는다. 그사이 구독이 바뀌면 구글이 거절하므로, 옛 상태를 보고 미루는 일이 없다.
// 같은 요청을 두 번 보내면 두 번 미뤄진다(구글은 요청을 가리는 값이 없다). 부르는 쪽이 한 번만 부른다. requestID는 쓰지 않는다
func (g *Google) Extend(ctx context.Context, originalID string, days int, _ string) error {
	if days < 1 || days > ExtendMaxDays {
		return fmt.Errorf("google 연장: 날수는 1~%d", ExtendMaxDays)
	}
	if err := g.lim.check(RouteGoogle); err != nil {
		return err
	}
	sub, err := g.api.VerifySubscriptionV2(ctx, g.packageName, originalID)
	if err != nil {
		return g.fail(err)
	}
	if sub.Etag == "" {
		return errors.New("google 연장: 구독에 etag가 없다(연장할 수 없는 구독)")
	}
	if err = g.api.DeferSubscription(ctx, g.packageName, originalID, sub.Etag, fmt.Sprintf("%ds", days*24*60*60)); err != nil {
		if rl := g.lim.note(RouteGoogle, err); isRateLimit(rl) {
			return rl
		}
		return fmt.Errorf("google 연장: %w", err)
	}
	return nil
}

func (g *Google) Route() Route  { return RouteGoogle }
func (g *Google) AppID() string { return g.packageName }

// Refund는 주문을 환불하고 구매를 거둔다(orders.refund, revoke=true. googleClient.Refund).
// 우리 서버가 주지 않은 거래만 환불하므로 거둘 것은 없다. revoke는 소비하지 않은 구매의 소유를 풀려는 것이다.
func (g *Google) Refund(ctx context.Context, orderID string) error {
	if orderID == "" {
		return errors.New("google: 주문 ID가 없는 구매는 환불할 수 없다")
	}
	if err := g.lim.check(RouteGoogle); err != nil {
		return err
	}
	if err := g.api.Refund(ctx, g.packageName, orderID); err != nil {
		if rl := g.lim.note(RouteGoogle, err); isRateLimit(rl) {
			return rl
		}
		return fmt.Errorf("google 환불 %s: %w", orderID, err)
	}
	return nil
}

const googleAcknowledged = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"

// Verify는 구매 토큰을 그대로 조회 대상으로 쓴다. 토큰이 비밀 값이라 따로 확인할 서명이 없다.
func (g *Google) Verify(kind Kind, proof string) (Ref, error) {
	if proof == "" {
		return Ref{}, fmt.Errorf("google: %w", ErrBadProof)
	}
	return Ref{Kind: kind, ID: proof}, nil
}

// Lookup은 구매 토큰으로 묻는다. 구독과 한 번 사는 상품은 조회 주소가 달라 ref.Kind로 가른다.
func (g *Google) Lookup(ctx context.Context, ref Ref) (Purchase, error) {
	if err := g.lim.check(RouteGoogle); err != nil {
		return Purchase{}, err
	}
	switch ref.Kind {
	case KindSubscription:
		s, err := g.api.VerifySubscriptionV2(ctx, g.packageName, ref.ID)
		if err != nil {
			return Purchase{}, g.fail(err)
		}
		p, err := g.fromSubscription(ref.ID, s)
		if err == nil {
			g.fillOrder(ctx, &p, true)
		}
		return p, err
	case KindProduct:
		r, err := g.api.VerifyProductV2(ctx, g.packageName, ref.ID)
		if err != nil {
			return Purchase{}, g.fail(err)
		}
		p, err := g.fromProduct(ref.ID, r)
		if err == nil {
			g.fillOrder(ctx, &p, false)
		}
		return p, err
	}
	return Purchase{}, fmt.Errorf("google: 모르는 상품 종류 %q", ref.Kind)
}

// fillOrder는 주문 조회(orders.get, 2025-05 출시)로 실제 결제 금액을 채운다(2026-11-26 결정, ADR-0003 L17).
// 구독이면 구매일도 그 주문(이번 회차 결제)의 시각으로 바꾼다. 구독 조회(subscriptionsv2)에는 회차의 결제 시각이 없고
// startTime(처음 구독한 날)만 있어서, 그대로 두면 갱신 거래마다 구매일이 같은 날이 된다(구매 내역이 계약 서면, ADR-0003 L17·L20).
// 주문 조회에 실패하면 시작일이 남는다(금액과 같이 비는 쪽으로)
// 구매 조회(purchases.*v2)에는 금액이 없다. total은 세금과 할인을 반영해 구매자가 낸 금액이다.
// 지급 판단에는 쓰지 않으므로 실패해도 구매는 그대로 돌려준다. 결제가 끝난 거래만, 주문 ID가 있을 때만 묻는다(프로모션 코드 구매는 주문 ID가 없다).
// 서비스 계정에 "재무 데이터 보기" 권한이 없으면 403이 온다. 금액이 계속 비면 이 로그를 본다
func (g *Google) fillOrder(ctx context.Context, p *Purchase, subscription bool) {
	if p.State != StatePaid || p.TransactionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, googleOrderTimeout)
	defer cancel()
	o, err := g.api.GetOrder(ctx, g.packageName, p.TransactionID)
	if err != nil {
		// 한도(429)여도 쉬기를 적지 않는다. 금액은 없어도 되는 값이고, 주문 API의 한도로 구매 확인까지 멈추면 안 된다
		log.Printf("google order price unavailable: product=%s err=%v", p.ProductID, err)
		return
	}
	if o == nil {
		return
	}
	if t, err := rfcTime(o.CreateTime); subscription && err == nil && !t.IsZero() {
		p.PurchasedAt = t
	}
	if subscription {
		p.ServicePeriodStart, p.ServicePeriodEnd = googleOrderServicePeriod(o, p.ProductID, p.PlanID)
	}
	if o.Total == nil || o.Total.CurrencyCode == "" {
		return
	}
	p.Currency = o.Total.CurrencyCode
	p.PriceMilli = o.Total.Units*1000 + o.Total.Nanos/1_000_000
}

// 현재 구독 만료는 subscriptionsv2의 값이다. 주문의 기간은 이 주문이 결제한 기간만 나타낸다.
func googleOrderServicePeriod(order *androidpublisher.Order, productID, planID string) (time.Time, time.Time) {
	var match *androidpublisher.SubscriptionDetails
	for _, item := range order.LineItems {
		if item == nil || item.ProductId != productID || item.SubscriptionDetails == nil {
			continue
		}
		sub := item.SubscriptionDetails
		if planID != "" && sub.BasePlanId != "" && sub.BasePlanId != planID {
			continue
		}
		if match != nil {
			return time.Time{}, time.Time{}
		}
		match = sub
	}
	if match == nil {
		return time.Time{}, time.Time{}
	}
	start, errStart := rfcTime(match.ServicePeriodStartTime)
	end, errEnd := rfcTime(match.ServicePeriodEndTime)
	if errStart != nil || errEnd != nil || start.IsZero() || !end.After(start) {
		return time.Time{}, time.Time{}
	}
	return start, end
}

// googleErr는 "그런 구매 없음"(404, 410)을 ErrNotFound로 바꾼다. 나머지는 통신·권한 문제로 둔다.
func googleErr(err error) error {
	var ge *googleapi.Error
	if errors.As(err, &ge) && (ge.Code == http.StatusNotFound || ge.Code == http.StatusGone) {
		return fmt.Errorf("google: %w", ErrNotFound)
	}
	return fmt.Errorf("google 구매 조회: %w", scrubURL(err))
}

// scrubURL은 통신 오류에서 요청 주소를 뺀다. 구글 API 주소에는 구매 토큰이 들어 있고,
// 구매 토큰은 그 자체가 구매 증거라 로그나 DB에 남으면 안 된다(남의 구독을 복원으로 가져갈 수 있다).
func scrubURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s 요청 실패: %w", ue.Op, ue.Err)
	}
	return err
}

func (g *Google) fromSubscription(token string, s *androidpublisher.SubscriptionPurchaseV2) (Purchase, error) {
	// 보통 항목은 1개다. 요금제 변경을 다음 결제일로 미루면(DEFERRED) 옛 요금제(자동 갱신 꺼짐)와 새 요금제가 함께 온다.
	// 만료가 가장 늦은 항목을 지금 구독으로 본다. 둘 다 같은 plus라 권한은 같고, 만료·요금제·자동 갱신 표시만 새 것을 따른다
	if len(s.LineItems) == 0 {
		return Purchase{}, errors.New("google 구독: 항목이 없음")
	}
	item, latest := s.LineItems[0], time.Time{}
	for _, it := range s.LineItems {
		if t, err := rfcTime(it.ExpiryTime); err == nil && t.After(latest) {
			item, latest = it, t
		}
	}
	started, err := rfcTime(s.StartTime)
	if err != nil {
		return Purchase{}, fmt.Errorf("google 구독 시작 시각: %w", err)
	}
	expires, err := rfcTime(item.ExpiryTime)
	if err != nil {
		return Purchase{}, fmt.Errorf("google 구독 만료 시각: %w", err)
	}
	// 미뤄진 새 요금제 항목은 아직 결제 전이라 주문 ID(latestSuccessfulOrderId)가 없다(구글 문서). 비면 주문 ID가 있는 항목의 것을 쓴다.
	// 빈 값이면 원장 키가 구매 토큰으로 바뀌어 구매 내역에 같은 기간 줄이 하나 더 생긴다(코드 리뷰 #43-2)
	order := item.LatestSuccessfulOrderId
	for _, it := range s.LineItems {
		if order != "" {
			break
		}
		order = it.LatestSuccessfulOrderId
	}
	p := Purchase{
		Route:                 RouteGoogle,
		TransactionID:         order,
		OriginalTransactionID: token,
		BundleID:              g.packageName, // 응답에 패키지 이름이 없다. 우리 패키지로 물어서 받은 답이다
		ProductID:             item.ProductId,
		State:                 subscriptionState(s.SubscriptionState),
		Acknowledged:          s.AcknowledgementState == googleAcknowledged,
		LinkedID:              s.LinkedPurchaseToken,
		Env:                   EnvProduction,
		PurchasedAt:           started,
		ExpiresAt:             expires,
		Country:               Country(s.RegionCode),
	}
	if item.OfferDetails != nil {
		p.PlanID = item.OfferDetails.BasePlanId
	}
	if item.AutoRenewingPlan != nil {
		p.AutoRenew = item.AutoRenewingPlan.AutoRenewEnabled
		p.PriceChange, p.PriceChangeDeadline = googlePriceChange(item.AutoRenewingPlan)
	}
	p.OfferKind = googleOfferKind(item)
	// 계정 보류(ON_HOLD)는 결제가 계속 실패해 구독이 멈춘 상태다. 권한이 없고 사용자가 결제 수단을 고치면 되살아난다(알림 RECOVERED)
	p.BillingRetry = s.SubscriptionState == "SUBSCRIPTION_STATE_ON_HOLD"
	// 구글은 유예 중에 만료 시각을 유예가 끝나는 때까지 늘려 준다. 그 값이 곧 유예의 끝이다.
	if s.SubscriptionState == "SUBSCRIPTION_STATE_IN_GRACE_PERIOD" {
		p.GraceUntil = expires
	}
	if s.ExternalAccountIdentifiers != nil {
		p.AccountToken = s.ExternalAccountIdentifiers.ObfuscatedExternalAccountId
	}
	if s.TestPurchase != nil {
		p.Env = EnvSandbox
	}
	return p, nil
}

// googleOfferKind는 구독 항목의 지금 혜택을 우리 값으로 줄인다. 혜택이 없으면 빈 값이다.
//   - offerPhase(지금 단계): freeTrial은 무료 체험, introductoryPrice는 첫 구독 할인
//   - signupPromotion(가입 때 적용한 프로모션 코드)이 있으면 프로모션이다. 단계가 기본 가격이어도 그 가입의 혜택으로 본다
//   - 단계가 기본 가격(basePrice)이면 혜택 중이 아니다. offerDetails.offerId가 있어도 체험·할인 단계가 끝났으면 비운다
//
// 확인 필요: offerPhase 필드는 라이브러리 타입과 문서로 확인했고 실제 구글 응답으로는 보지 못했다.
// 프로모션 코드 가입이 offerPhase를 어떻게 채우는지(체험이면 freeTrial로 올 것으로 보고 먼저 본다)도 확인하지 못했다
func googleOfferKind(item *androidpublisher.SubscriptionPurchaseLineItem) string {
	if ph := item.OfferPhase; ph != nil {
		switch {
		case ph.FreeTrial != nil:
			return OfferFreeTrial
		case ph.IntroductoryPrice != nil:
			return OfferIntroPrice
		}
	}
	if item.SignupPromotion != nil {
		return OfferPromotion
	}
	return ""
}

// googlePriceChange는 자동 갱신 요금제의 가격 변경 정보를 우리 값과 기한으로 줄인다.
// 구글에는 두 군데가 있다. priceStepUpConsentDetails(가격 인상에 동의가 필요한 경우의 동의 상태)를 먼저 보고,
// 없으면 priceChangeDetails(마지막 가격 변경)를 본다.
//   - step-up: PENDING은 동의 대기(기한은 consentDeadlineTime), CONFIRMED는 동의함(새 가격 적용 전). COMPLETED는 적용이 끝나 기록하지 않는다
//   - priceChange: 모드가 PRICE_INCREASE(동의 필요)인 OUTSTANDING은 동의 대기, CONFIRMED는 동의함. OPT_OUT_PRICE_INCREASE(동의 없이 알림만)의 OUTSTANDING·CONFIRMED는 알림만 간 인상이다.
//     PRICE_DECREASE, APPLIED, CANCELED는 기록하지 않는다. 기한은 expectedNewPriceChargeTime(새 가격이 적용될 예정 시각)이다
//
// 확인 필요: 값 이름은 라이브러리 타입의 주석으로 확인했고 실제 응답으로는 보지 못했다.
// 두 필드가 한 인상에 모두 채워지는지, 동의를 안 했을 때 구독이 언제 끝나는지는 확인하지 못했다.
// expectedNewPriceChargeTime을 동의 기한으로 읽는 것은 추정이다
func googlePriceChange(plan *androidpublisher.AutoRenewingPlan) (string, time.Time) {
	if sc := plan.PriceStepUpConsentDetails; sc != nil {
		switch sc.State {
		case "PENDING":
			t, _ := rfcTime(sc.ConsentDeadlineTime)
			return PriceChangePending, t
		case "CONFIRMED":
			t, _ := rfcTime(sc.ConsentDeadlineTime)
			return PriceChangeAgreed, t
		}
	}
	pc := plan.PriceChangeDetails
	if pc == nil {
		return "", time.Time{}
	}
	at, _ := rfcTime(pc.ExpectedNewPriceChargeTime)
	switch {
	case pc.PriceChangeMode == "PRICE_INCREASE" && pc.PriceChangeState == "OUTSTANDING":
		return PriceChangePending, at
	case pc.PriceChangeMode == "PRICE_INCREASE" && pc.PriceChangeState == "CONFIRMED":
		return PriceChangeAgreed, at
	case pc.PriceChangeMode == "OPT_OUT_PRICE_INCREASE" && (pc.PriceChangeState == "OUTSTANDING" || pc.PriceChangeState == "CONFIRMED"):
		return PriceChangeNotified, at
	}
	return "", time.Time{}
}

func (g *Google) fromProduct(token string, r *androidpublisher.ProductPurchaseV2) (Purchase, error) {
	if len(r.ProductLineItem) != 1 {
		return Purchase{}, fmt.Errorf("google 상품: 항목이 %d개", len(r.ProductLineItem))
	}
	bought, err := rfcTime(r.PurchaseCompletionTime)
	if err != nil {
		return Purchase{}, fmt.Errorf("google 구매 시각: %w", err)
	}
	state := StateInactive
	if r.PurchaseStateContext != nil {
		switch r.PurchaseStateContext.PurchaseState {
		case "PURCHASED":
			state = StatePaid
		case "PENDING":
			state = StatePending
		case "CANCELLED":
			state = StateRevoked
		}
	}
	p := Purchase{
		Route:                 RouteGoogle,
		TransactionID:         r.OrderId,
		OriginalTransactionID: token,
		BundleID:              g.packageName,
		ProductID:             r.ProductLineItem[0].ProductId,
		AccountToken:          r.ObfuscatedExternalAccountId,
		State:                 state,
		Acknowledged:          r.AcknowledgementState == googleAcknowledged,
		Env:                   EnvProduction,
		PurchasedAt:           bought,
		Country:               Country(r.RegionCode),
	}
	if d := r.ProductLineItem[0].ProductOfferDetails; d != nil {
		p.Quantity = int(d.Quantity)
		// 소비한 구매는 확인을 마친 것이다(소비가 확인을 겸한다). 이미 소비한 구매에 확인·소비를 다시 요청하면
		// 구글이 400 invalidPurchaseState로 거절하므로, 부르는 쪽이 다시 부르지 않게 확인됨으로 본다
		if d.ConsumptionState == "CONSUMPTION_STATE_CONSUMED" {
			p.Acknowledged, p.Consumed = true, true
		}
	}
	if r.TestPurchaseContext != nil {
		p.Env = EnvSandbox
	}
	return p, nil
}

// subscriptionState는 구글의 구독 상태를 지급 판단용 상태로 줄인다.
// 해지했지만 기간이 남은 구독(CANCELED)은 만료일까지 유효하다(ADR-0002 D12).
// 유예 기간은 유지한다(D11). 모르는 값은 권한 없음으로 둔다.
func subscriptionState(s string) State {
	switch s {
	case "SUBSCRIPTION_STATE_ACTIVE", "SUBSCRIPTION_STATE_IN_GRACE_PERIOD", "SUBSCRIPTION_STATE_CANCELED":
		return StatePaid
	case "SUBSCRIPTION_STATE_PENDING":
		return StatePending
	}
	return StateInactive
}

// rfcTime은 구글의 RFC 3339 시각 문자열을 UTC로 바꾼다. 빈 문자열은 "없음"이다.
func rfcTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// Subscription은 구매 토큰으로 구독의 지금 상태를 묻는다. 구글은 Lookup과 같은 조회다.
func (g *Google) Subscription(ctx context.Context, originalID string) (Purchase, error) {
	return g.Lookup(ctx, Ref{Kind: KindSubscription, ID: originalID})
}

// Confirm은 구글에 지급을 마쳤다고 알린다. 3일 안에 하지 않으면 구글이 자동으로 환불한다.
// 이미 확인한 구매에 다시 불러도 되도록 부르는 쪽이 재시도한다. 결제 대기 구매에는 부르지 않는다.
func (g *Google) Confirm(ctx context.Context, ref Ref, productID string, consume bool) error {
	if err := g.lim.check(RouteGoogle); err != nil {
		return err
	}
	var err error
	switch {
	case ref.Kind == KindSubscription && !consume:
		err = g.api.AcknowledgeSubscription(ctx, g.packageName, productID, ref.ID, &androidpublisher.SubscriptionPurchasesAcknowledgeRequest{})
	case ref.Kind == KindProduct && consume:
		err = g.api.ConsumeProduct(ctx, g.packageName, productID, ref.ID)
	case ref.Kind == KindProduct:
		err = g.api.AcknowledgeProduct(ctx, g.packageName, productID, ref.ID, "")
	default:
		return fmt.Errorf("google 확인: 종류 %q, 소비 %v는 맞지 않는 조합", ref.Kind, consume)
	}
	if err != nil {
		if rl := g.lim.note(RouteGoogle, err); isRateLimit(rl) {
			return rl
		}
		return fmt.Errorf("google 확인 %s: %w", productID, scrubURL(err))
	}
	return nil
}

// ParseNotice는 구글 실시간 알림(Pub/Sub 푸시)의 본문을 푼다.
// 보낸 쪽이 구글인지(푸시 요청의 인증 토큰)는 요청을 받는 쪽에서 먼저 확인한다. 여기서는 우리 앱의 알림인지만 본다.
// 구글 알림에는 상태가 없고 구매 토큰만 있다.
func (g *Google) ParseNotice(body []byte) (Notice, error) {
	var push struct {
		Message struct {
			Data      string `json:"data"`
			MessageID string `json:"messageId"`
		} `json:"message"`
	}
	if err := json.Unmarshal(body, &push); err != nil || push.Message.MessageID == "" {
		return Notice{}, fmt.Errorf("google 알림 본문: %w", ErrBadNotice)
	}
	raw, err := base64.StdEncoding.DecodeString(push.Message.Data)
	if err != nil {
		return Notice{}, fmt.Errorf("google 알림 data: %w", ErrBadNotice)
	}
	var d playstore.DeveloperNotificationV2
	if err = json.Unmarshal(raw, &d); err != nil {
		return Notice{}, fmt.Errorf("google 알림 내용: %w", ErrBadNotice)
	}
	n := Notice{Route: RouteGoogle, ID: push.Message.MessageID}
	if ms, e := strconv.ParseInt(d.EventTimeMillis, 10, 64); e == nil {
		n.SentAt = msTime(ms)
	}
	if d.TestNotification != nil {
		n.Type, n.Test = "test", true
		return n, nil
	}
	if d.PackageName != g.packageName {
		return Notice{}, fmt.Errorf("google 알림 %s: %w", n.ID, ErrWrongApp)
	}
	switch {
	case d.SubscriptionNotification != nil:
		s := d.SubscriptionNotification
		n.Type = "subscription/" + strconv.Itoa(int(s.NotificationType))
		n.Target = &Ref{Kind: KindSubscription, ID: s.PurchaseToken}
		n.OriginalID = s.PurchaseToken
	case d.OneTimeProductNotification != nil:
		o := d.OneTimeProductNotification
		n.Type = "product/" + strconv.Itoa(int(o.NotificationType))
		n.Target = &Ref{Kind: KindProduct, ID: o.PurchaseToken}
	case d.VoidedPurchaseNotification != nil:
		v := d.VoidedPurchaseNotification
		n.Type, n.Voided, n.OrderID = "voided/"+strconv.Itoa(int(v.ProductType)), true, v.OrderID
		kind := KindProduct
		if v.ProductType == playstore.VoidedPurchaseProductTypeSubscription {
			kind, n.OriginalID = KindSubscription, v.PurchaseToken
		}
		n.Target = &Ref{Kind: kind, ID: v.PurchaseToken}
	case d.PendingRefundReviewNotification != nil:
		n.Type, n.OrderID = "refund-review", d.PendingRefundReviewNotification.OrderID
	default:
		n.Type = "unknown" // 모르는 종류도 버리지 않는다. 받는 쪽이 원문을 저장한다
	}
	return n, nil
}
