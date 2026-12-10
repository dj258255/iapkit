package iap

import (
	"context"
	"testing"
	"time"

	"github.com/awa/go-iap/appstore"
	"github.com/awa/go-iap/appstore/api"
	"google.golang.org/api/androidpublisher/v3"
)

// 구독 예외 상황(이슈 #12 체험·할인, #13 가격 인상, #14 결제 재시도)을 스토어 응답에서 읽는 시험.
// 가짜 응답은 라이브러리 타입(go-iap v1.59.1, androidpublisher v3)의 필드 이름과 값으로 만들었다. 실제 스토어 응답이 아니다

func i32(v int32) *int32 { return &v }
func yes() *bool         { b := true; return &b }

func TestAppleBillingRetry(t *testing.T) {
	ctx := context.Background()
	tx := &api.JWSTransaction{TransactionID: "300", OriginalTransactionId: "100", ProductID: "plus.monthly", ExpiresDate: 1_800_000_000_000, Environment: api.Production}
	ask := func(status api.AutoRenewSubscriptionStatus, renewal *api.JWSRenewalInfoDecodedPayload) Purchase {
		t.Helper()
		p, err := appleWith(fakeAppleAPI{tx: tx, status: appleStatusResponse("100", status), renewal: renewal}).Subscription(ctx, "100")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// 재시도 중(상태 3): 권한은 없고(inactive) 재시도 표시가 켜진다
	p := ask(api.SubscriptionRetryPeriod, &api.JWSRenewalInfoDecodedPayload{AutoRenewStatus: api.AutoRenewStatusOn, IsInBillingRetryPeriod: yes(), ExpirationIntent: 2})
	if p.State != StateInactive || !p.BillingRetry {
		t.Fatalf("재시도 중: %+v", p)
	}
	// 유예(상태 4)에도 애플은 결제를 다시 시도하지만 권한이 있으므로 재시도로 보지 않는다
	p = ask(api.SubscriptionGracePeriod, &api.JWSRenewalInfoDecodedPayload{AutoRenewStatus: api.AutoRenewStatusOn, IsInBillingRetryPeriod: yes()})
	if p.State != StatePaid || p.BillingRetry {
		t.Fatalf("유예: %+v", p)
	}
	// 되살아남(상태 1)과 만료(상태 2)
	for _, s := range []api.AutoRenewSubscriptionStatus{api.SubscriptionActive, api.SubscriptionExpired} {
		if p = ask(s, &api.JWSRenewalInfoDecodedPayload{}); p.BillingRetry {
			t.Fatalf("상태 %d인데 재시도: %+v", s, p)
		}
	}
}

func TestAppleOffers(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		offer    int32
		discount api.OfferDiscountType
		want     string
	}{
		{"혜택 없음", 0, "", ""},
		{"무료 체험", 1, api.OfferDiscountTypeFreeTrial, OfferFreeTrial},
		{"첫 구독 할인(매번 결제)", 1, api.OfferDiscountTypePayAsYouGo, OfferIntroPrice},
		{"첫 구독 할인(선결제)", 1, api.OfferDiscountTypePayUpFront, OfferIntroPrice},
		{"프로모션 오퍼의 무료 체험", 2, api.OfferDiscountTypeFreeTrial, OfferFreeTrial},
		{"프로모션 오퍼", 2, api.OfferDiscountTypePayAsYouGo, OfferPromotion},
		{"오퍼 코드", 3, "", OfferPromotion},
		{"종류만 있고 할인 유형이 없는 첫 구독 혜택", 1, "", OfferIntroPrice},
		{"새 오퍼 종류", 4, "", OfferPromotion},
	} {
		tx := &api.JWSTransaction{TransactionID: "300", OriginalTransactionId: "100", ProductID: "plus.monthly", ExpiresDate: 1_800_000_000_000,
			Environment: api.Production, OfferType: c.offer, OfferDiscountType: c.discount}
		// 거래 조회와 구독 상태 조회가 같은 값을 준다. 체험은 권한이 있다(상태는 그대로 paid)
		a := appleWith(fakeAppleAPI{tx: tx, status: appleStatusResponse("100", api.SubscriptionActive), renewal: &api.JWSRenewalInfoDecodedPayload{AutoRenewStatus: api.AutoRenewStatusOn}})
		p, err := a.Subscription(ctx, "100")
		if err != nil || p.OfferKind != c.want || p.State != StatePaid {
			t.Errorf("%s: %+v %v", c.name, p, err)
		}
		if l, err := a.Lookup(ctx, Ref{Kind: KindSubscription, ID: "300"}); err != nil || l.OfferKind != c.want {
			t.Errorf("%s 거래 조회: %+v %v", c.name, l, err)
		}
	}
}

func TestApplePriceIncrease(t *testing.T) {
	ctx := context.Background()
	tx := &api.JWSTransaction{TransactionID: "300", OriginalTransactionId: "100", ProductID: "plus.monthly", ExpiresDate: 1_800_000_000_000, Environment: api.Production}
	for _, c := range []struct {
		name   string
		status *int32
		want   string
	}{
		{"인상 없음", nil, ""},
		{"동의 안 함", i32(0), PriceChangePending},
		{"동의함", i32(1), PriceChangeAgreed},
		{"모르는 값", i32(9), ""},
	} {
		a := appleWith(fakeAppleAPI{tx: tx, status: appleStatusResponse("100", api.SubscriptionActive),
			renewal: &api.JWSRenewalInfoDecodedPayload{AutoRenewStatus: api.AutoRenewStatusOn, PriceIncreaseStatus: c.status}})
		p, err := a.Subscription(ctx, "100")
		if err != nil || p.PriceChange != c.want || p.State != StatePaid {
			t.Errorf("%s: %+v %v", c.name, p, err)
		}
	}
}

// PRICE_INCREASE 알림은 다른 알림처럼 "다시 물어볼 거래"만 꺼낸다. 상태는 알림 내용이 아니라 다시 물은 답으로 정한다
func TestApplePriceIncreaseNotice(t *testing.T) {
	a := &Apple{bundleID: "com.example.app", api: fakeAppleAPI{tx: &api.JWSTransaction{TransactionID: "300", OriginalTransactionId: "100", Type: api.AutoRenewable}},
		verifyNotice: func(_ string, into *appstore.SubscriptionNotificationV2DecodedPayload) error {
			*into = appstore.SubscriptionNotificationV2DecodedPayload{NotificationType: "PRICE_INCREASE", Subtype: "PENDING", NotificationUUID: "u-1",
				Data: appstore.SubscriptionNotificationV2Data{BundleID: "com.example.app", Environment: "Production", SignedTransactionInfo: "signed"}}
			return nil
		}}
	n, err := a.ParseNotice([]byte(`{"signedPayload":"aaa.bbb.ccc"}`))
	if err != nil || n.Type != "PRICE_INCREASE/PENDING" || n.Target == nil || *n.Target != (Ref{Kind: KindSubscription, ID: "300"}) || n.OriginalID != "100" {
		t.Fatalf("가격 인상 알림: %+v %v", n, err)
	}
}

func googleSub(state string, item *androidpublisher.SubscriptionPurchaseLineItem) *androidpublisher.SubscriptionPurchaseV2 {
	if item.ProductId == "" {
		item.ProductId = "plus"
	}
	if item.ExpiryTime == "" {
		item.ExpiryTime = "2030-01-01T00:00:00Z"
	}
	return &androidpublisher.SubscriptionPurchaseV2{SubscriptionState: state, StartTime: "2026-11-18T03:00:00Z", LineItems: []*androidpublisher.SubscriptionPurchaseLineItem{item}}
}

func googleAsk(t *testing.T, s *androidpublisher.SubscriptionPurchaseV2) Purchase {
	t.Helper()
	g := &Google{packageName: "com.example.app", api: fakeGoogleAPI{sub: s}}
	p, err := g.Lookup(context.Background(), Ref{Kind: KindSubscription, ID: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGoogleOnHold(t *testing.T) {
	p := googleAsk(t, googleSub("SUBSCRIPTION_STATE_ON_HOLD", &androidpublisher.SubscriptionPurchaseLineItem{}))
	if p.State != StateInactive || !p.BillingRetry {
		t.Fatalf("계정 보류: %+v", p)
	}
	// 유예는 권한이 있고 재시도 표시가 없다. 일시정지도 재시도가 아니다
	if p = googleAsk(t, googleSub("SUBSCRIPTION_STATE_IN_GRACE_PERIOD", &androidpublisher.SubscriptionPurchaseLineItem{})); p.State != StatePaid || p.BillingRetry {
		t.Fatalf("유예: %+v", p)
	}
	if p = googleAsk(t, googleSub("SUBSCRIPTION_STATE_PAUSED", &androidpublisher.SubscriptionPurchaseLineItem{})); p.State != StateInactive || p.BillingRetry {
		t.Fatalf("일시정지: %+v", p)
	}
	// 되살아남
	if p = googleAsk(t, googleSub("SUBSCRIPTION_STATE_ACTIVE", &androidpublisher.SubscriptionPurchaseLineItem{})); p.State != StatePaid || p.BillingRetry {
		t.Fatalf("되살아남: %+v", p)
	}
}

func TestGoogleOffers(t *testing.T) {
	for _, c := range []struct {
		name string
		item androidpublisher.SubscriptionPurchaseLineItem
		want string
	}{
		{"혜택 없음", androidpublisher.SubscriptionPurchaseLineItem{OfferPhase: &androidpublisher.OfferPhase{BasePrice: &androidpublisher.BasePriceOfferPhase{}}}, ""},
		{"단계 정보 없음", androidpublisher.SubscriptionPurchaseLineItem{}, ""},
		{"무료 체험", androidpublisher.SubscriptionPurchaseLineItem{OfferPhase: &androidpublisher.OfferPhase{FreeTrial: &androidpublisher.FreeTrialOfferPhase{}},
			OfferDetails: &androidpublisher.OfferDetails{BasePlanId: "monthly", OfferId: "trial"}}, OfferFreeTrial},
		{"첫 구독 할인", androidpublisher.SubscriptionPurchaseLineItem{OfferPhase: &androidpublisher.OfferPhase{IntroductoryPrice: &androidpublisher.IntroductoryPriceOfferPhase{}}}, OfferIntroPrice},
		{"프로모션 코드", androidpublisher.SubscriptionPurchaseLineItem{OfferPhase: &androidpublisher.OfferPhase{BasePrice: &androidpublisher.BasePriceOfferPhase{}},
			SignupPromotion: &androidpublisher.SignupPromotion{}}, OfferPromotion},
	} {
		item := c.item
		// 체험 중에도 권한이 있다(상태는 그대로 paid)
		if p := googleAsk(t, googleSub("SUBSCRIPTION_STATE_ACTIVE", &item)); p.OfferKind != c.want || p.State != StatePaid {
			t.Errorf("%s: %+v", c.name, p)
		}
	}
}

func TestGooglePriceChange(t *testing.T) {
	deadline := "2026-12-31T00:00:00Z"
	want, _ := time.Parse(time.RFC3339, deadline)
	plan := func(a androidpublisher.AutoRenewingPlan) *androidpublisher.SubscriptionPurchaseLineItem {
		a.AutoRenewEnabled = true
		return &androidpublisher.SubscriptionPurchaseLineItem{AutoRenewingPlan: &a}
	}
	change := func(mode, state string) *androidpublisher.SubscriptionItemPriceChangeDetails {
		return &androidpublisher.SubscriptionItemPriceChangeDetails{PriceChangeMode: mode, PriceChangeState: state, ExpectedNewPriceChargeTime: deadline}
	}
	for _, c := range []struct {
		name     string
		plan     androidpublisher.AutoRenewingPlan
		want     string
		deadline bool
	}{
		{"변경 없음", androidpublisher.AutoRenewingPlan{}, "", false},
		{"동의 대기(step-up)", androidpublisher.AutoRenewingPlan{PriceStepUpConsentDetails: &androidpublisher.PriceStepUpConsentDetails{State: "PENDING", ConsentDeadlineTime: deadline}}, PriceChangePending, true},
		{"동의함(step-up)", androidpublisher.AutoRenewingPlan{PriceStepUpConsentDetails: &androidpublisher.PriceStepUpConsentDetails{State: "CONFIRMED", ConsentDeadlineTime: deadline}}, PriceChangeAgreed, true},
		{"적용 끝(step-up)", androidpublisher.AutoRenewingPlan{PriceStepUpConsentDetails: &androidpublisher.PriceStepUpConsentDetails{State: "COMPLETED"}}, "", false},
		{"동의 대기(가격 변경)", androidpublisher.AutoRenewingPlan{PriceChangeDetails: change("PRICE_INCREASE", "OUTSTANDING")}, PriceChangePending, true},
		{"동의함(가격 변경)", androidpublisher.AutoRenewingPlan{PriceChangeDetails: change("PRICE_INCREASE", "CONFIRMED")}, PriceChangeAgreed, true},
		{"동의 필요 없는 인상", androidpublisher.AutoRenewingPlan{PriceChangeDetails: change("OPT_OUT_PRICE_INCREASE", "OUTSTANDING")}, PriceChangeNotified, true},
		{"적용됨", androidpublisher.AutoRenewingPlan{PriceChangeDetails: change("PRICE_INCREASE", "APPLIED")}, "", false},
		{"취소됨", androidpublisher.AutoRenewingPlan{PriceChangeDetails: change("PRICE_INCREASE", "CANCELED")}, "", false},
		{"인하", androidpublisher.AutoRenewingPlan{PriceChangeDetails: change("PRICE_DECREASE", "OUTSTANDING")}, "", false},
	} {
		p := googleAsk(t, googleSub("SUBSCRIPTION_STATE_ACTIVE", plan(c.plan)))
		if p.PriceChange != c.want || p.State != StatePaid || (c.deadline && !p.PriceChangeDeadline.Equal(want)) || (!c.deadline && !p.PriceChangeDeadline.IsZero()) {
			t.Errorf("%s: %+v", c.name, p)
		}
	}
}
