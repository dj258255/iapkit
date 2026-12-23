package io.github.dj258255.iapkit.store;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.google.api.client.googleapis.json.GoogleJsonResponseException;
import com.google.api.services.androidpublisher.AndroidPublisher;
import com.google.api.services.androidpublisher.model.Order;
import com.google.api.services.androidpublisher.model.ProductPurchaseV2;
import com.google.api.services.androidpublisher.model.ProductPurchasesAcknowledgeRequest;
import com.google.api.services.androidpublisher.model.SubscriptionPurchaseLineItem;
import com.google.api.services.androidpublisher.model.SubscriptionPurchaseV2;
import com.google.api.services.androidpublisher.model.SubscriptionPurchasesAcknowledgeRequest;
import java.io.IOException;
import java.time.Instant;
import java.util.Base64;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 구글 Play Developer API 어댑터(google-api-services-androidpublisher). Go판 iap/google.go와 같은 판단을 한다.
 * 구독은 subscriptionsv2, 한 번 사는 상품은 productsv2(getproductpurchasev2)로 조회한다.
 *
 * <p>실제 구글 서버로 시험하지 못했다. 문서로 확정하지 못한 호출은 "확인 필요" 주석으로 표시했다.
 * 한도(429, 또는 403의 한도 사유)는 {@link StoreException.Type#RATE_LIMITED}로 올린다.
 */
public class GoogleIapStore implements IapStore, IapNoticeParser, IapRefunder, IapVoidedLister, IapExtender {
    private static final Logger log = LoggerFactory.getLogger(GoogleIapStore.class);
    private static final String ACKNOWLEDGED = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED";

    private final AndroidPublisher api;
    private final String packageName;
    private final ObjectMapper json = new ObjectMapper();

    public GoogleIapStore(AndroidPublisher api, String packageName) {
        this.api = api;
        this.packageName = packageName;
    }

    @Override public String route() { return "google"; }

    @Override public String appId() { return packageName; }

    /** 구글 구매 토큰은 추측할 수 없는 비밀 값이라 그대로 조회 대상이다 */
    @Override
    public Ref verify(Kind kind, String proof) {
        if (proof == null || proof.isEmpty()) throw new StoreException(StoreException.Type.BAD_PROOF, "google: empty proof");
        return new Ref(kind, proof);
    }

    private static final java.util.Set<String> LIMIT_REASONS = java.util.Set.of("rateLimitExceeded", "userRateLimitExceeded", "quotaExceeded");

    /** 한도 초과면 쉴 시각을 담은 예외를, 아니면 null. 일부 API는 429 대신 403에 한도 사유를 쓴다 */
    static StoreException rateLimit(String what, IOException e) {
        if (!(e instanceof GoogleJsonResponseException g)) return null;
        boolean limited = g.getStatusCode() == 429;
        if (!limited && g.getStatusCode() == 403 && g.getDetails() != null && g.getDetails().getErrors() != null) {
            limited = g.getDetails().getErrors().stream().anyMatch(it -> LIMIT_REASONS.contains(it.getReason()));
        }
        if (!limited) return null;
        long after = 0;
        try {
            Object h = g.getHeaders() == null ? null : g.getHeaders().getRetryAfter();
            if (h != null) after = Long.parseLong(h.toString().trim());
        } catch (RuntimeException ignored) {
            // 날짜 형식 등 읽을 수 없으면 모름(1분)
        }
        return StoreException.rateLimited("google " + what + ": rate limited", StoreException.restUntil(after, Instant.now()), e);
    }

    private StoreException fail(String what, IOException e) {
        StoreException limited = rateLimit(what, e);
        if (limited != null) return limited;
        if (e instanceof GoogleJsonResponseException g && (g.getStatusCode() == 404 || g.getStatusCode() == 410)) {
            return new StoreException(StoreException.Type.NOT_FOUND, "google " + what + ": not found", e);
        }
        // URL에 구매 토큰이 들어 있을 수 있어 메시지에 원문을 싣지 않는다
        return new StoreException(StoreException.Type.UNAVAILABLE, "google " + what + " failed: " + e.getClass().getSimpleName(), e);
    }

    @Override
    public Purchase lookup(Ref ref) {
        try {
            if (ref.kind() == Kind.SUBSCRIPTION) {
                SubscriptionPurchaseV2 s = api.purchases().subscriptionsv2().get(packageName, ref.id()).execute();
                Purchase p = fromSubscription(ref.id(), s);
                fillOrder(p, true);
                return p;
            }
            // 확인 필요: 메서드 이름 getproductpurchasev2와 응답 모델 ProductPurchaseV2(공식 문서의 purchases.productsv2.getproductpurchasev2)
            ProductPurchaseV2 r = api.purchases().productsv2().getproductpurchasev2(packageName, ref.id()).execute();
            Purchase p = fromProduct(ref.id(), r);
            fillOrder(p, false);
            return p;
        } catch (IOException e) {
            throw fail("lookup", e);
        }
    }

    @Override
    public Purchase subscription(String originalId) { return lookup(new Ref(Kind.SUBSCRIPTION, originalId)); }

    /** 주문 조회로 금액을 채운다. 실패해도 지급 판단과 무관하다(금액 없음) */
    private void fillOrder(Purchase p, boolean subscription) {
        if (p.state != State.PAID || p.transactionId.isEmpty()) return;
        try {
            Order o = api.orders().get(packageName, p.transactionId).execute();
            if (o == null) return;
            if (subscription) {
                Instant t = time(o.getCreateTime());
                if (t != null) p.purchasedAt = t;
                Instant[] period = orderServicePeriod(o, p.productId, p.planId);
                p.servicePeriodStart = period[0];
                p.servicePeriodEnd = period[1];
            }
            if (o.getTotal() == null || o.getTotal().getCurrencyCode() == null || o.getTotal().getCurrencyCode().isEmpty()) return;
            long units = o.getTotal().getUnits() == null ? 0 : o.getTotal().getUnits();
            int nanos = o.getTotal().getNanos() == null ? 0 : o.getTotal().getNanos();
            p.currency = o.getTotal().getCurrencyCode();
            p.priceMilli = units * 1000 + nanos / 1_000_000; // 확인 필요: 주문 조회(orders.get)의 total 필드와 권한
        } catch (IOException | RuntimeException e) {
            log.warn("google order price unavailable: product={} err={}", p.productId, e.getClass().getSimpleName());
        }
    }

    /**
     * 주문에서 이 구독의 서비스 기간을 고른다(Go판 googleOrderServicePeriod와 같다). 현재 만료는 subscriptionsv2의 값이고
     * 주문의 기간은 이 주문이 결제한 기간뿐이다. 상품과 요금제가 같은 줄이 여럿이거나 시각이 잘못됐으면 {null, null}.
     */
    static Instant[] orderServicePeriod(Order order, String productId, String planId) {
        Instant[] none = {null, null};
        if (order == null || order.getLineItems() == null) return none;
        var match = (com.google.api.services.androidpublisher.model.SubscriptionDetails) null;
        for (var item : order.getLineItems()) {
            if (item == null || !productId.equals(item.getProductId()) || item.getSubscriptionDetails() == null) continue;
            var sub = item.getSubscriptionDetails();
            if (!planId.isEmpty() && sub.getBasePlanId() != null && !sub.getBasePlanId().isEmpty() && !sub.getBasePlanId().equals(planId)) continue;
            if (match != null) return none;
            match = sub;
        }
        if (match == null) return none;
        try {
            Instant start = time(match.getServicePeriodStartTime());
            Instant end = time(match.getServicePeriodEndTime());
            if (start == null || end == null || !end.isAfter(start)) return none;
            return new Instant[]{start, end};
        } catch (java.time.format.DateTimeParseException e) {
            return none;
        }
    }

    static Instant time(String s) {
        if (s == null || s.isEmpty()) return null;
        return Instant.parse(s);
    }

    Purchase fromSubscription(String token, SubscriptionPurchaseV2 s) {
        if (s.getLineItems() == null || s.getLineItems().isEmpty()) throw new IllegalStateException("google 구독: 항목이 없음");
        SubscriptionPurchaseLineItem item = s.getLineItems().get(0);
        Instant latest = null;
        for (SubscriptionPurchaseLineItem it : s.getLineItems()) {
            Instant t = time(it.getExpiryTime());
            if (t != null && (latest == null || t.isAfter(latest))) {
                item = it;
                latest = t;
            }
        }
        Instant started = time(s.getStartTime());
        Instant expires = time(item.getExpiryTime());
        String order = item.getLatestSuccessfulOrderId();
        for (SubscriptionPurchaseLineItem it : s.getLineItems()) {
            if (order != null && !order.isEmpty()) break;
            order = it.getLatestSuccessfulOrderId();
        }
        Purchase p = new Purchase();
        p.route = "google";
        p.transactionId = order == null ? "" : order;
        p.originalTransactionId = token;
        p.bundleId = packageName; // 응답에 패키지 이름이 없다. 우리 패키지로 물어서 받은 답이다
        p.productId = item.getProductId() == null ? "" : item.getProductId();
        p.state = subscriptionState(s.getSubscriptionState());
        p.acknowledged = ACKNOWLEDGED.equals(s.getAcknowledgementState());
        p.linkedId = s.getLinkedPurchaseToken() == null ? "" : s.getLinkedPurchaseToken();
        p.env = Env.PRODUCTION;
        p.purchasedAt = started;
        p.expiresAt = expires;
        p.country = IapCountry.of(s.getRegionCode());
        if (item.getOfferDetails() != null && item.getOfferDetails().getBasePlanId() != null) p.planId = item.getOfferDetails().getBasePlanId();
        if (item.getAutoRenewingPlan() != null && item.getAutoRenewingPlan().getAutoRenewEnabled() != null) p.autoRenew = item.getAutoRenewingPlan().getAutoRenewEnabled();
        if (item.getAutoRenewingPlan() != null) priceChange(p, item.getAutoRenewingPlan());
        p.offerKind = offerKind(item);
        // 계정 보류(ON_HOLD)는 결제가 계속 실패해 구독이 멈춘 상태다. 권한이 없고 사용자가 결제 수단을 고치면 되살아난다(알림 RECOVERED)
        p.billingRetry = "SUBSCRIPTION_STATE_ON_HOLD".equals(s.getSubscriptionState());
        if ("SUBSCRIPTION_STATE_IN_GRACE_PERIOD".equals(s.getSubscriptionState())) p.graceUntil = expires;
        if (s.getExternalAccountIdentifiers() != null && s.getExternalAccountIdentifiers().getObfuscatedExternalAccountId() != null) {
            p.accountToken = s.getExternalAccountIdentifiers().getObfuscatedExternalAccountId();
        }
        if (s.getTestPurchase() != null) p.env = Env.SANDBOX;
        return p;
    }

    /**
     * 구독 항목의 지금 혜택을 우리 값으로 줄인다(Go판 googleOfferKind와 같다). 혜택이 없으면 빈 값.
     * offerPhase(지금 단계)가 freeTrial이면 무료 체험, introductoryPrice면 첫 구독 할인. 그 밖에 signupPromotion이 있으면 프로모션. 기본 가격 단계면 혜택 중이 아니다.
     * 확인 필요: offerPhase 필드는 라이브러리 타입으로 확인했고 실제 구글 응답으로는 보지 못했다. 프로모션 코드 가입이 offerPhase를 어떻게 채우는지도 확인하지 못했다.
     */
    static String offerKind(SubscriptionPurchaseLineItem item) {
        var ph = item.getOfferPhase();
        if (ph != null) {
            if (ph.getFreeTrial() != null) return Purchase.OFFER_FREE_TRIAL;
            if (ph.getIntroductoryPrice() != null) return Purchase.OFFER_INTRO_PRICE;
        }
        return item.getSignupPromotion() != null ? Purchase.OFFER_PROMOTION : "";
    }

    /**
     * 자동 갱신 요금제의 가격 변경 정보를 p에 적는다(Go판 googlePriceChange와 같다). priceStepUpConsentDetails를 먼저 보고, 없으면 priceChangeDetails를 본다.
     * step-up: PENDING은 동의 대기, CONFIRMED는 동의함(기한은 consentDeadlineTime). COMPLETED는 기록하지 않는다.
     * priceChange: 모드 PRICE_INCREASE의 OUTSTANDING은 동의 대기, CONFIRMED는 동의함. OPT_OUT_PRICE_INCREASE의 OUTSTANDING·CONFIRMED는 알림만 간 인상.
     * PRICE_DECREASE, APPLIED, CANCELED는 기록하지 않는다. 기한은 expectedNewPriceChargeTime이다.
     * 확인 필요: 값 이름은 라이브러리 타입으로 확인했고 실제 응답으로는 보지 못했다. 두 필드가 한 인상에 모두 채워지는지, expectedNewPriceChargeTime을 동의 기한으로 읽어도 되는지는 추정이다.
     */
    static void priceChange(Purchase p, com.google.api.services.androidpublisher.model.AutoRenewingPlan plan) {
        var sc = plan.getPriceStepUpConsentDetails();
        if (sc != null) {
            if ("PENDING".equals(sc.getState())) {
                p.priceChange = Purchase.PRICE_CHANGE_PENDING;
                p.priceChangeDeadline = timeOrNull(sc.getConsentDeadlineTime());
                return;
            }
            if ("CONFIRMED".equals(sc.getState())) {
                p.priceChange = Purchase.PRICE_CHANGE_AGREED;
                p.priceChangeDeadline = timeOrNull(sc.getConsentDeadlineTime());
                return;
            }
        }
        var pc = plan.getPriceChangeDetails();
        if (pc == null) return;
        String mode = pc.getPriceChangeMode(), state = pc.getPriceChangeState();
        String kind = "";
        if ("PRICE_INCREASE".equals(mode) && "OUTSTANDING".equals(state)) kind = Purchase.PRICE_CHANGE_PENDING;
        else if ("PRICE_INCREASE".equals(mode) && "CONFIRMED".equals(state)) kind = Purchase.PRICE_CHANGE_AGREED;
        else if ("OPT_OUT_PRICE_INCREASE".equals(mode) && ("OUTSTANDING".equals(state) || "CONFIRMED".equals(state))) kind = Purchase.PRICE_CHANGE_NOTIFIED;
        if (kind.isEmpty()) return;
        p.priceChange = kind;
        p.priceChangeDeadline = timeOrNull(pc.getExpectedNewPriceChargeTime());
    }

    /** 읽을 수 없는 시각은 "모름"(null)이다. Go판은 읽기 실패를 zero로 둔다 */
    private static Instant timeOrNull(String s) {
        try {
            return time(s);
        } catch (java.time.format.DateTimeParseException e) {
            return null;
        }
    }

    Purchase fromProduct(String token, ProductPurchaseV2 r) {
        if (r.getProductLineItem() == null || r.getProductLineItem().size() != 1) {
            throw new IllegalStateException("google 상품: 항목이 " + (r.getProductLineItem() == null ? 0 : r.getProductLineItem().size()) + "개");
        }
        State state = State.INACTIVE;
        if (r.getPurchaseStateContext() != null && r.getPurchaseStateContext().getPurchaseState() != null) {
            switch (r.getPurchaseStateContext().getPurchaseState()) {
                case "PURCHASED" -> state = State.PAID;
                case "PENDING" -> state = State.PENDING;
                case "CANCELLED" -> state = State.REVOKED;
                default -> { }
            }
        }
        var line = r.getProductLineItem().get(0);
        Purchase p = new Purchase();
        p.route = "google";
        p.transactionId = r.getOrderId() == null ? "" : r.getOrderId();
        p.originalTransactionId = token;
        p.bundleId = packageName;
        p.productId = line.getProductId() == null ? "" : line.getProductId();
        p.accountToken = r.getObfuscatedExternalAccountId() == null ? "" : r.getObfuscatedExternalAccountId();
        p.state = state;
        p.acknowledged = ACKNOWLEDGED.equals(r.getAcknowledgementState());
        p.env = Env.PRODUCTION;
        p.purchasedAt = time(r.getPurchaseCompletionTime());
        p.country = IapCountry.of(r.getRegionCode());
        if (line.getProductOfferDetails() != null) {
            if (line.getProductOfferDetails().getQuantity() != null) p.quantity = line.getProductOfferDetails().getQuantity();
            if ("CONSUMPTION_STATE_CONSUMED".equals(line.getProductOfferDetails().getConsumptionState())) {
                p.acknowledged = true;
                p.consumed = true;
            }
        }
        if (r.getTestPurchaseContext() != null) p.env = Env.SANDBOX;
        return p;
    }

    static State subscriptionState(String s) {
        if (s == null) return State.INACTIVE;
        return switch (s) {
            case "SUBSCRIPTION_STATE_ACTIVE", "SUBSCRIPTION_STATE_IN_GRACE_PERIOD", "SUBSCRIPTION_STATE_CANCELED" -> State.PAID;
            case "SUBSCRIPTION_STATE_PENDING" -> State.PENDING;
            default -> State.INACTIVE;
        };
    }

    /** 구독은 acknowledge, 한 번 사는 상품은 consume(또는 acknowledge). 3일 안에 하지 않으면 구글이 환불한다 */
    @Override
    public void confirm(Ref ref, String productId, boolean consume) {
        try {
            if (ref.kind() == Kind.SUBSCRIPTION && !consume) {
                // 확인 필요: 구독 acknowledge는 v1 purchases.subscriptions.acknowledge(상품 ID 필요). v2에는 별도 acknowledge가 없다는 점
                api.purchases().subscriptions().acknowledge(packageName, productId, ref.id(), new SubscriptionPurchasesAcknowledgeRequest()).execute();
            } else if (ref.kind() == Kind.PRODUCT && consume) {
                api.purchases().products().consume(packageName, productId, ref.id()).execute();
            } else if (ref.kind() == Kind.PRODUCT) {
                api.purchases().products().acknowledge(packageName, productId, ref.id(), new ProductPurchasesAcknowledgeRequest()).execute();
            } else {
                throw new IllegalArgumentException("google 확인: 종류 " + ref.kind() + ", 소비 " + consume + "는 맞지 않는 조합");
            }
        } catch (IOException e) {
            StoreException limited = rateLimit("confirm", e);
            if (limited != null) throw limited;
            throw new StoreException(StoreException.Type.UNAVAILABLE, "google confirm " + productId + " failed: " + e.getClass().getSimpleName(), e);
        }
    }

    @Override
    public void refund(String orderId) {
        if (orderId == null || orderId.isEmpty()) throw new IllegalArgumentException("google: 주문 ID가 없는 구매는 환불할 수 없다");
        try {
            api.orders().refund(packageName, orderId).setRevoke(true).execute(); // 확인 필요: revoke=true가 소비한 상품의 권한 회수까지 뜻하는지
        } catch (IOException e) {
            StoreException limited = rateLimit("refund", e);
            if (limited != null) throw limited;
            throw new StoreException(StoreException.Type.UNAVAILABLE, "google refund " + orderId + " failed: " + e.getClass().getSimpleName(), e);
        }
    }

    /**
     * 구독의 다음 결제일을 days일 미룬다(Go판 Google.Extend, subscriptionsv2.defer). originalId는 구매 토큰이다.
     * 구독을 먼저 조회해 etag를 받는다. 그사이 구독이 바뀌면 구글이 거절하므로, 옛 상태를 보고 미루는 일이 없다.
     * 같은 요청을 두 번 보내면 두 번 미뤄진다(구글은 요청을 가리는 값이 없다). 부르는 쪽이 한 번만 부른다. requestId는 쓰지 않는다.
     * 확인 필요: 라이선스 테스터 구독에 defer가 되는지는 실제 호출로 보지 못했다.
     */
    @Override
    public void extend(String originalId, int days, String requestId) {
        if (days < 1 || days > MAX_DAYS) throw new IllegalArgumentException("google extend: days must be 1~" + MAX_DAYS);
        try {
            SubscriptionPurchaseV2 sub = api.purchases().subscriptionsv2().get(packageName, originalId).execute();
            if (sub.getEtag() == null || sub.getEtag().isEmpty()) {
                throw new StoreException(StoreException.Type.UNAVAILABLE, "google extend: 구독에 etag가 없다(연장할 수 없는 구독)");
            }
            var req = new com.google.api.services.androidpublisher.model.DeferSubscriptionPurchaseRequest().setDeferralContext(
                    new com.google.api.services.androidpublisher.model.DeferralContext().setEtag(sub.getEtag()).setDeferDuration(days * 24L * 60 * 60 + "s"));
            api.purchases().subscriptionsv2().defer(packageName, originalId, req).execute();
        } catch (IOException e) {
            throw fail("extend", e);
        }
    }

    /** 한 번에 넘길 쪽 수의 상한(한 쪽에 최대 1000건). 넘은 쪽은 이번에 받지 않는다 */
    static final int VOIDED_PAGES = 20;

    /**
     * 구글이 since 이후에 환불·취소한 구매(구독 포함). 구글이 주는 목록은 최근 30일까지다.
     * 확인 필요: voidedpurchases.list의 type=1(구독 포함)과 시간 인자(밀리초)의 의미는 문서로만 확인했고 실제 호출은 하지 못했다.
     */
    @Override
    public java.util.List<VoidedPurchase> voided(Instant since) {
        Instant now = Instant.now();
        Instant limit = now.minus(java.time.Duration.ofDays(30)).plus(java.time.Duration.ofHours(1));
        if (since.isBefore(limit)) since = limit;
        java.util.List<VoidedPurchase> out = new java.util.ArrayList<>();
        String token = null;
        try {
            for (int page = 0; page < VOIDED_PAGES; page++) {
                var req = api.purchases().voidedpurchases().list(packageName)
                        .setStartTime(since.toEpochMilli()).setEndTime(now.toEpochMilli()).setMaxResults(1000L).setType(1);
                if (token != null) req.setToken(token);
                var rsp = req.execute();
                if (rsp.getVoidedPurchases() != null) {
                    for (var v : rsp.getVoidedPurchases()) {
                        if (v == null || v.getPurchaseToken() == null || v.getPurchaseToken().isEmpty()) continue;
                        out.add(new VoidedPurchase(v.getPurchaseToken(), v.getOrderId() == null ? "" : v.getOrderId(),
                                v.getVoidedTimeMillis() == null ? null : Instant.ofEpochMilli(v.getVoidedTimeMillis())));
                    }
                }
                if (rsp.getTokenPagination() == null || rsp.getTokenPagination().getNextPageToken() == null
                        || rsp.getTokenPagination().getNextPageToken().isEmpty()) break;
                token = rsp.getTokenPagination().getNextPageToken();
            }
        } catch (IOException e) {
            throw fail("voided list", e);
        }
        return out;
    }

    /** Pub/Sub 푸시 본문({message:{data(base64), messageId}})을 푼다. 인증은 컨트롤러가 먼저 한다(IapPushAuth) */
    @Override
    public Notice parseNotice(byte[] body) {
        JsonNode push;
        try {
            push = json.readTree(body);
        } catch (IOException e) {
            throw new StoreException(StoreException.Type.BAD_NOTICE, "google notice body");
        }
        String messageId = push == null ? "" : push.path("message").path("messageId").asText("");
        if (messageId.isEmpty()) throw new StoreException(StoreException.Type.BAD_NOTICE, "google notice body");
        JsonNode d;
        try {
            d = json.readTree(Base64.getDecoder().decode(push.path("message").path("data").asText("")));
        } catch (IOException | IllegalArgumentException e) {
            throw new StoreException(StoreException.Type.BAD_NOTICE, "google notice data");
        }
        Instant sent = null;
        try {
            sent = Instant.ofEpochMilli(Long.parseLong(d.path("eventTimeMillis").asText("")));
        } catch (NumberFormatException ignored) {
            // 시각을 모르면 비워 둔다
        }
        if (d.has("testNotification")) return new Notice("google", messageId, "test", null, sent, true, null, "", "", false);
        if (!packageName.equals(d.path("packageName").asText(""))) throw new StoreException(StoreException.Type.WRONG_APP, "google notice: other app");
        String type = "unknown", original = "", order = "";
        Ref target = null;
        boolean voided = false;
        if (d.has("subscriptionNotification")) {
            JsonNode s = d.get("subscriptionNotification");
            type = "subscription/" + s.path("notificationType").asInt();
            target = new Ref(Kind.SUBSCRIPTION, s.path("purchaseToken").asText(""));
            original = target.id();
        } else if (d.has("oneTimeProductNotification")) {
            JsonNode o = d.get("oneTimeProductNotification");
            type = "product/" + o.path("notificationType").asInt();
            target = new Ref(Kind.PRODUCT, o.path("purchaseToken").asText(""));
        } else if (d.has("voidedPurchaseNotification")) {
            JsonNode v = d.get("voidedPurchaseNotification");
            int productType = v.path("productType").asInt();
            type = "voided/" + productType;
            voided = true;
            order = v.path("orderId").asText("");
            // 확인 필요: productType 1이 구독, 2가 한 번 사는 상품이라는 값(Go판의 playstore.VoidedPurchaseProductTypeSubscription과 같은 값인지)
            boolean sub = productType == 1;
            target = new Ref(sub ? Kind.SUBSCRIPTION : Kind.PRODUCT, v.path("purchaseToken").asText(""));
            if (sub) original = target.id();
        } else if (d.has("pendingRefundReviewNotification")) {
            type = "refund-review";
            order = d.get("pendingRefundReviewNotification").path("orderId").asText("");
        }
        if (target != null && target.id().isEmpty()) target = null;
        return new Notice("google", messageId, type, null, sent, false, target, original, order, voided);
    }
}
