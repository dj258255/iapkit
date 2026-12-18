package io.github.dj258255.iapkit.store;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.apple.itunes.storekit.model.JWSRenewalInfoDecodedPayload;
import com.apple.itunes.storekit.model.JWSTransactionDecodedPayload;
import com.google.api.services.androidpublisher.model.AutoRenewingPlan;
import com.google.api.services.androidpublisher.model.BasePriceOfferPhase;
import com.google.api.services.androidpublisher.model.FreeTrialOfferPhase;
import com.google.api.services.androidpublisher.model.IntroductoryPriceOfferPhase;
import com.google.api.services.androidpublisher.model.OfferDetails;
import com.google.api.services.androidpublisher.model.OfferPhase;
import com.google.api.services.androidpublisher.model.PriceStepUpConsentDetails;
import com.google.api.services.androidpublisher.model.SignupPromotion;
import com.google.api.services.androidpublisher.model.SubscriptionItemPriceChangeDetails;
import com.google.api.services.androidpublisher.model.SubscriptionPurchaseLineItem;
import com.google.api.services.androidpublisher.model.SubscriptionPurchaseV2;
import java.time.Instant;
import java.util.List;
import org.junit.jupiter.api.Test;

/**
 * 구독 예외 상황(결제 재시도, 혜택, 가격 인상)을 스토어 응답에서 읽는 규칙(이슈 #49). Go판 iap/edge_test.go의 사례를 옮겼다.
 * 가짜 응답은 라이브러리 타입의 필드 이름과 값으로 만들었다. 실제 스토어 응답이 아니다.
 */
class EdgeAdaptersTest {
    // ---- 애플 ----

    private static Purchase applyApple(Integer rawStatus, JWSRenewalInfoDecodedPayload r) {
        Purchase p = new Purchase();
        p.state = State.PAID;
        AppleIapStore.applyRenewal(p, rawStatus, r);
        return p;
    }

    @Test
    void appleNextProductOnlyWhenChangedAndRenewing() {
        // 요금제 변경 예약: 갱신 정보의 다음 상품이 지금 상품과 다르고 자동 갱신이 켜져 있을 때만
        JWSRenewalInfoDecodedPayload r = new JWSRenewalInfoDecodedPayload();
        r.setAutoRenewStatus(com.apple.itunes.storekit.model.AutoRenewStatus.ON);
        r.setAutoRenewProductId("year");
        Purchase p = new Purchase();
        p.state = State.PAID;
        p.productId = "month";
        AppleIapStore.applyRenewal(p, 1, r);
        assertEquals("year", p.nextProductId);
        r.setAutoRenewProductId("month");
        AppleIapStore.applyRenewal(p, 1, r);
        assertEquals("", p.nextProductId);
        r.setAutoRenewProductId("year");
        r.setAutoRenewStatus(com.apple.itunes.storekit.model.AutoRenewStatus.OFF);
        AppleIapStore.applyRenewal(p, 1, r);
        assertEquals("", p.nextProductId);
    }

    @Test
    void appleBillingRetryOnlyForStatus3() {
        JWSRenewalInfoDecodedPayload r = new JWSRenewalInfoDecodedPayload();
        // 재시도 중(3)만 true. 유예(4)에도 애플은 결제를 다시 시도하지만 권한이 있어 재시도로 보지 않는다
        assertTrue(applyApple(3, r).billingRetry);
        assertFalse(applyApple(4, r).billingRetry);
        assertFalse(applyApple(1, r).billingRetry);
        assertFalse(applyApple(2, r).billingRetry);
        assertFalse(applyApple(null, r).billingRetry);
        // 상태 3은 권한이 없다
        assertEquals(State.INACTIVE, AppleIapStore.appleStatus(com.apple.itunes.storekit.model.Status.BILLING_RETRY, State.PAID));
        assertEquals(State.PAID, AppleIapStore.appleStatus(com.apple.itunes.storekit.model.Status.BILLING_GRACE_PERIOD, State.PAID));
    }

    private static String offer(Integer type, String discount) {
        JWSTransactionDecodedPayload t = new JWSTransactionDecodedPayload();
        t.setRawType("Auto-Renewable Subscription");
        t.setTransactionId("300");
        t.setOriginalTransactionId("100");
        t.setRawOfferType(type);
        t.setRawOfferDiscountType(discount);
        return AppleIapStore.fromApple(t).offerKind;
    }

    @Test
    void appleOffers() {
        assertEquals("", offer(null, null));
        assertEquals("", offer(0, null));
        assertEquals(Purchase.OFFER_FREE_TRIAL, offer(1, "FREE_TRIAL"));
        assertEquals(Purchase.OFFER_INTRO_PRICE, offer(1, "PAY_AS_YOU_GO"));
        assertEquals(Purchase.OFFER_INTRO_PRICE, offer(1, "PAY_UP_FRONT"));
        assertEquals(Purchase.OFFER_FREE_TRIAL, offer(2, "FREE_TRIAL"), "프로모션 오퍼의 무료 체험도 체험");
        assertEquals(Purchase.OFFER_PROMOTION, offer(2, "PAY_AS_YOU_GO"));
        assertEquals(Purchase.OFFER_PROMOTION, offer(3, null), "오퍼 코드");
        assertEquals(Purchase.OFFER_INTRO_PRICE, offer(1, null), "종류만 있고 할인 유형이 없는 첫 구독 혜택");
        assertEquals(Purchase.OFFER_PROMOTION, offer(4, null), "새 오퍼 종류");
    }

    @Test
    void applePriceIncrease() {
        for (Object[] c : new Object[][] {{null, ""}, {0, Purchase.PRICE_CHANGE_PENDING}, {1, Purchase.PRICE_CHANGE_AGREED}, {9, ""}}) {
            JWSRenewalInfoDecodedPayload r = new JWSRenewalInfoDecodedPayload();
            r.setRawPriceIncreaseStatus((Integer) c[0]);
            assertEquals(c[1], applyApple(1, r).priceChange, "상태 " + c[0]);
        }
    }

    // ---- 구글 ----

    private final GoogleIapStore google = new GoogleIapStore(null, "com.example.app");

    private Purchase ask(String state, SubscriptionPurchaseLineItem item) {
        if (item.getProductId() == null) item.setProductId("plus");
        if (item.getExpiryTime() == null) item.setExpiryTime("2030-01-01T00:00:00Z");
        SubscriptionPurchaseV2 s = new SubscriptionPurchaseV2().setSubscriptionState(state).setStartTime("2026-11-18T03:00:00Z").setLineItems(List.of(item));
        return google.fromSubscription("tok", s);
    }

    @Test
    void googleOnHoldIsBillingRetry() {
        Purchase p = ask("SUBSCRIPTION_STATE_ON_HOLD", new SubscriptionPurchaseLineItem());
        assertEquals(State.INACTIVE, p.state);
        assertTrue(p.billingRetry, "계정 보류");
        // 유예는 권한이 있고 재시도 표시가 없다. 일시정지도 재시도가 아니다
        p = ask("SUBSCRIPTION_STATE_IN_GRACE_PERIOD", new SubscriptionPurchaseLineItem());
        assertEquals(State.PAID, p.state);
        assertFalse(p.billingRetry, "유예");
        p = ask("SUBSCRIPTION_STATE_PAUSED", new SubscriptionPurchaseLineItem());
        assertEquals(State.INACTIVE, p.state);
        assertFalse(p.billingRetry, "일시정지");
        p = ask("SUBSCRIPTION_STATE_ACTIVE", new SubscriptionPurchaseLineItem());
        assertEquals(State.PAID, p.state);
        assertFalse(p.billingRetry, "되살아남");
    }

    @Test
    void googleOffers() {
        record C(String name, SubscriptionPurchaseLineItem item, String want) {}
        List<C> cases = List.of(
                new C("혜택 없음", new SubscriptionPurchaseLineItem().setOfferPhase(new OfferPhase().setBasePrice(new BasePriceOfferPhase())), ""),
                new C("단계 정보 없음", new SubscriptionPurchaseLineItem(), ""),
                new C("무료 체험", new SubscriptionPurchaseLineItem().setOfferPhase(new OfferPhase().setFreeTrial(new FreeTrialOfferPhase()))
                        .setOfferDetails(new OfferDetails().setBasePlanId("monthly").setOfferId("trial")), Purchase.OFFER_FREE_TRIAL),
                new C("첫 구독 할인", new SubscriptionPurchaseLineItem().setOfferPhase(new OfferPhase().setIntroductoryPrice(new IntroductoryPriceOfferPhase())), Purchase.OFFER_INTRO_PRICE),
                new C("프로모션 코드", new SubscriptionPurchaseLineItem().setOfferPhase(new OfferPhase().setBasePrice(new BasePriceOfferPhase()))
                        .setSignupPromotion(new SignupPromotion()), Purchase.OFFER_PROMOTION));
        for (C c : cases) {
            // 체험 중에도 권한이 있다(상태는 그대로 paid)
            Purchase p = ask("SUBSCRIPTION_STATE_ACTIVE", c.item());
            assertEquals(c.want(), p.offerKind, c.name());
            assertEquals(State.PAID, p.state, c.name());
        }
    }

    @Test
    void googlePriceChange() {
        String deadline = "2026-12-31T00:00:00Z";
        Instant want = Instant.parse(deadline);
        record C(String name, AutoRenewingPlan plan, String want, boolean deadline) {}
        java.util.function.BiFunction<String, String, SubscriptionItemPriceChangeDetails> change = (mode, state) ->
                new SubscriptionItemPriceChangeDetails().setPriceChangeMode(mode).setPriceChangeState(state).setExpectedNewPriceChargeTime(deadline);
        List<C> cases = List.of(
                new C("변경 없음", new AutoRenewingPlan(), "", false),
                new C("동의 대기(step-up)", new AutoRenewingPlan().setPriceStepUpConsentDetails(new PriceStepUpConsentDetails().setState("PENDING").setConsentDeadlineTime(deadline)), Purchase.PRICE_CHANGE_PENDING, true),
                new C("동의함(step-up)", new AutoRenewingPlan().setPriceStepUpConsentDetails(new PriceStepUpConsentDetails().setState("CONFIRMED").setConsentDeadlineTime(deadline)), Purchase.PRICE_CHANGE_AGREED, true),
                new C("적용 끝(step-up)", new AutoRenewingPlan().setPriceStepUpConsentDetails(new PriceStepUpConsentDetails().setState("COMPLETED")), "", false),
                new C("동의 대기(가격 변경)", new AutoRenewingPlan().setPriceChangeDetails(change.apply("PRICE_INCREASE", "OUTSTANDING")), Purchase.PRICE_CHANGE_PENDING, true),
                new C("동의함(가격 변경)", new AutoRenewingPlan().setPriceChangeDetails(change.apply("PRICE_INCREASE", "CONFIRMED")), Purchase.PRICE_CHANGE_AGREED, true),
                new C("동의 필요 없는 인상", new AutoRenewingPlan().setPriceChangeDetails(change.apply("OPT_OUT_PRICE_INCREASE", "OUTSTANDING")), Purchase.PRICE_CHANGE_NOTIFIED, true),
                new C("적용됨", new AutoRenewingPlan().setPriceChangeDetails(change.apply("PRICE_INCREASE", "APPLIED")), "", false),
                new C("취소됨", new AutoRenewingPlan().setPriceChangeDetails(change.apply("PRICE_INCREASE", "CANCELED")), "", false),
                new C("인하", new AutoRenewingPlan().setPriceChangeDetails(change.apply("PRICE_DECREASE", "OUTSTANDING")), "", false));
        for (C c : cases) {
            c.plan().setAutoRenewEnabled(true);
            Purchase p = ask("SUBSCRIPTION_STATE_ACTIVE", new SubscriptionPurchaseLineItem().setAutoRenewingPlan(c.plan()));
            assertEquals(c.want(), p.priceChange, c.name());
            assertEquals(State.PAID, p.state, c.name());
            if (c.deadline()) assertEquals(want, p.priceChangeDeadline, c.name());
            else assertNull(p.priceChangeDeadline, c.name());
        }
    }

    @Test
    void appleServicePeriod() {
        Instant start = Instant.parse("2031-01-01T03:00:00Z"), end = Instant.parse("2031-02-01T03:00:00Z");
        JWSTransactionDecodedPayload t = new JWSTransactionDecodedPayload();
        t.setRawType("Auto-Renewable Subscription");
        t.setTransactionId("300");
        t.setOriginalTransactionId("100");
        t.setPurchaseDate(start.toEpochMilli());
        t.setExpiresDate(end.toEpochMilli());
        Purchase p = AppleIapStore.fromApple(t);
        assertEquals(start, p.servicePeriodStart);
        assertEquals(end, p.servicePeriodEnd);
        assertEquals(end, p.expiresAt);
        // 구매 시각이 없으면 불완전한 기간을 채우지 않고 현재 만료는 그대로 둔다
        t.setPurchaseDate(null);
        p = AppleIapStore.fromApple(t);
        assertNull(p.servicePeriodStart);
        assertNull(p.servicePeriodEnd);
        assertEquals(end, p.expiresAt);
    }

    @Test
    void googleOrderServicePeriod() {
        var line = (java.util.function.BiFunction<String, String[], com.google.api.services.androidpublisher.model.LineItem>) (plan, times) ->
                new com.google.api.services.androidpublisher.model.LineItem().setProductId("com.example.plus").setSubscriptionDetails(
                        new com.google.api.services.androidpublisher.model.SubscriptionDetails().setBasePlanId(plan)
                                .setServicePeriodStartTime(times[0]).setServicePeriodEndTime(times[1]));
        String[] month = {"2031-01-01T03:00:00Z", "2031-02-01T03:00:00Z"};
        var order = new com.google.api.services.androidpublisher.model.Order().setLineItems(List.of(
                line.apply("year", new String[]{"2031-01-01T00:00:00Z", "2032-01-01T00:00:00Z"}), line.apply("month", month)));
        Instant[] got = GoogleIapStore.orderServicePeriod(order, "com.example.plus", "month");
        assertEquals(Instant.parse(month[0]), got[0]);
        assertEquals(Instant.parse(month[1]), got[1]);
        // 상품과 요금제가 같은 줄이 여럿이면 고르지 않는다
        order.setLineItems(List.of(line.apply("month", month), line.apply("month", month)));
        assertNull(GoogleIapStore.orderServicePeriod(order, "com.example.plus", "month")[0]);
        // 시작일이 잘못되면 비운다
        order.setLineItems(List.of(line.apply("month", new String[]{"invalid", month[1]})));
        assertNull(GoogleIapStore.orderServicePeriod(order, "com.example.plus", "month")[0]);
    }
}
