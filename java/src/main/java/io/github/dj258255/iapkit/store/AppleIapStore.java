package io.github.dj258255.iapkit.store;

import com.apple.itunes.storekit.client.APIError;
import com.apple.itunes.storekit.client.APIException;
import com.apple.itunes.storekit.client.AppStoreServerAPIClient;
import com.apple.itunes.storekit.model.AutoRenewStatus;
import com.apple.itunes.storekit.model.JWSRenewalInfoDecodedPayload;
import com.apple.itunes.storekit.model.JWSTransactionDecodedPayload;
import com.apple.itunes.storekit.model.LastTransactionsItem;
import com.apple.itunes.storekit.model.ResponseBodyV2DecodedPayload;
import com.apple.itunes.storekit.model.Status;
import com.apple.itunes.storekit.model.StatusResponse;
import com.apple.itunes.storekit.model.SubscriptionGroupIdentifierItem;
import com.apple.itunes.storekit.model.TransactionInfoResponse;
import com.apple.itunes.storekit.model.Type;
import com.apple.itunes.storekit.verification.SignedDataVerifier;
import com.apple.itunes.storekit.verification.VerificationException;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import java.io.IOException;
import java.time.Instant;
import java.util.Locale;
import java.util.function.Function;

/**
 * 애플 App Store Server API 어댑터(애플 공식 app-store-server-library). Go판 iap/apple.go와 같은 판단을 한다.
 * 운영에 먼저 묻고 거래가 없으면 샌드박스에 묻는다(심사·TestFlight 결제가 샌드박스 거래라서).
 *
 * <p>이 클래스는 실제 애플 서버로 시험하지 못했다(키·루트 인증서·계정이 필요하다). 라이브러리 호출 중 문서로 확정하지 못한 곳은
 * "확인 필요" 주석으로 표시했다.
 * 한도(429)는 {@link StoreException.Type#RATE_LIMITED}로 올린다.
 */
public class AppleIapStore implements IapStore, IapNoticeParser, IapNoticeHistory, IapExtender, IapProber {
    private static final org.slf4j.Logger log = org.slf4j.LoggerFactory.getLogger(AppleIapStore.class);
    /** 운영·샌드박스 클라이언트와 서명 확인기 한 쌍 */
    public record Side(AppStoreServerAPIClient client, SignedDataVerifier verifier) {}

    private final String bundleId;
    private final Side production;
    private final Side sandbox; // 없을 수 있다
    private final ObjectMapper json = new ObjectMapper();
    /** 이 프로세스에서 운영 이력 조회가 한 번이라도 성공했는지. 성공한 뒤의 운영 401은 출시 전이 아니라 고장이다(Go판 prodHistoryOK) */
    private volatile boolean productionHistoryOk;
    /** 샌드박스에 요청한 테스트 알림의 표 앞에 붙는다. 애플의 표에는 ':'가 없다 */
    private static final String SANDBOX_PROBE = "sandbox:";

    public AppleIapStore(String bundleId, Side production, Side sandbox) {
        this.bundleId = bundleId;
        this.production = production;
        this.sandbox = sandbox;
    }

    @Override public String route() { return "apple"; }

    @Override public String appId() { return bundleId; }

    /** 서명된 JWS를 운영 확인기로, 안 되면 샌드박스 확인기로 푼다 */
    private JWSTransactionDecodedPayload decodeTransaction(String jws) throws VerificationException {
        try {
            return production.verifier().verifyAndDecodeTransaction(jws);
        } catch (VerificationException e) {
            if (sandbox == null) throw e;
            return sandbox.verifier().verifyAndDecodeTransaction(jws); // 확인 필요: 환경이 달라 실패한 것과 서명이 틀린 것을 상태 코드로 가르면 더 정확하다
        }
    }

    @Override
    public Ref verify(Kind kind, String proof) {
        JWSTransactionDecodedPayload t;
        try {
            t = decodeTransaction(proof);
        } catch (VerificationException | RuntimeException e) {
            throw new StoreException(StoreException.Type.BAD_PROOF, "apple: bad proof", e);
        }
        if (t == null || t.getTransactionId() == null || t.getTransactionId().isEmpty()) {
            throw new StoreException(StoreException.Type.BAD_PROOF, "apple: no transaction id");
        }
        if (!bundleId.equals(t.getBundleId())) throw new StoreException(StoreException.Type.WRONG_APP, "apple: other app");
        return new Ref(kind, t.getTransactionId());
    }

    private <T> T onSides(Function<Side, T> call) throws APIException, IOException {
        try {
            return callChecked(production, call);
        } catch (APIException e) {
            // 확인 필요: 운영에 없는 거래가 샌드박스 거래일 때 TRANSACTION_ID_NOT_FOUND(404)로 오는지(공식 문서의 권장 순서)
            if (sandbox != null && notFound(e)) return callChecked(sandbox, call);
            throw e;
        }
    }

    private <T> T callChecked(Side s, Function<Side, T> call) throws APIException, IOException {
        try {
            return call.apply(s);
        } catch (WrappedApi w) {
            if (w.getCause() instanceof APIException a) throw a;
            throw (IOException) w.getCause();
        }
    }

    private static final class WrappedApi extends RuntimeException {
        WrappedApi(Exception cause) { super(cause); }
    }

    private static boolean notFound(APIException e) {
        APIError err = e.getApiError();
        return e.getHttpStatusCode() == 404 || err == APIError.TRANSACTION_ID_NOT_FOUND || err == APIError.ORIGINAL_TRANSACTION_ID_NOT_FOUND;
    }

    private StoreException fail(String what, Exception e) {
        if (e instanceof APIException a && (a.getHttpStatusCode() == 429 || a.getApiError() == APIError.RATE_LIMIT_EXCEEDED)) {
            // 이 라이브러리의 오류에는 Retry-After 값이 없어 기본(1분)만 쉰다(Go판은 값이 있으면 따른다)
            return StoreException.rateLimited("apple " + what + ": rate limited", StoreException.restUntil(0, Instant.now()), e);
        }
        if (e instanceof APIException a && notFound(a)) return new StoreException(StoreException.Type.NOT_FOUND, "apple " + what + ": not found", e);
        return new StoreException(StoreException.Type.UNAVAILABLE, "apple " + what + " failed: " + e.getMessage(), e);
    }

    /**
     * 구독 갱신일을 days일 미룬다(Go판 Apple.Extend). 사유 코드는 서비스 장애(SERVICE_ISSUE_OR_OUTAGE).
     * 운영에 없는 구독(404)이나 출시 전 앱(401)이면 샌드박스에 다시 요청한다(심사·TestFlight 구독). 라이브러리는 200이 아니면 APIException을 던진다.
     * 403은 대상이 아닌 구독이다(무료 체험 중, 결제 재시도 중, 365일에 2번을 넘김, 가족 공유로 받은 구독). 샌드박스로 넘기지 않고 실패다.
     */
    @Override
    public void extend(String originalId, int days, String requestId) {
        if (days < 1 || days > MAX_DAYS) throw new IllegalArgumentException("apple extend: days must be 1~" + MAX_DAYS);
        var body = new com.apple.itunes.storekit.model.ExtendRenewalDateRequest()
                .extendByDays(days)
                .extendReasonCode(com.apple.itunes.storekit.model.ExtendReasonCode.SERVICE_ISSUE_OR_OUTAGE)
                .requestIdentifier(requestId);
        try {
            com.apple.itunes.storekit.model.ExtendRenewalDateResponse r;
            try {
                r = production.client().extendSubscriptionRenewalDate(originalId, body);
            } catch (APIException e) {
                if (sandbox == null || !(e.getHttpStatusCode() == 404 || e.getHttpStatusCode() == 401 || notFound(e))) throw e;
                r = sandbox.client().extendSubscriptionRenewalDate(originalId, body);
            }
            if (!Boolean.TRUE.equals(r.getSuccess())) throw new StoreException(StoreException.Type.UNAVAILABLE, "apple extend: success=false");
        } catch (APIException | IOException e) {
            throw fail("extend", e);
        }
    }

    @Override
    public Purchase lookup(Ref ref) {
        try {
            TransactionInfoResponse rsp = onSides(s -> {
                try {
                    return s.client().getTransactionInfo(ref.id());
                } catch (APIException | IOException e) {
                    throw new WrappedApi(e);
                }
            });
            return fromApple(decodeTransaction(rsp.getSignedTransactionInfo()));
        } catch (APIException | IOException e) {
            throw fail("lookup", e);
        } catch (VerificationException e) {
            throw new StoreException(StoreException.Type.UNAVAILABLE, "apple signature check failed", e);
        }
    }

    static Instant ms(Long v) { return v == null || v == 0 ? null : Instant.ofEpochMilli(v); }

    /**
     * 이 거래를 산 사람 본인의 것으로 볼지다(Go판 appleOwned와 같은 판단).
     * PURCHASED와 빈 값은 본인 것. FAMILY_SHARED(가족이 산 것을 나눠 받음)와 모르는 값은 지급하지 않는다.
     * 빈 값까지 막으면 돈을 낸 사람이 못 받으므로 본인 것으로 본다.
     */
    static boolean owned(String ownership) {
        if (ownership == null || ownership.isEmpty() || "PURCHASED".equals(ownership)) return true;
        if (!"FAMILY_SHARED".equals(ownership)) log.warn("iap apple: unknown inAppOwnershipType={} (not granted)", ownership);
        return false;
    }

    static Purchase fromApple(JWSTransactionDecodedPayload t) {
        Purchase p = new Purchase();
        p.route = "apple";
        p.env = com.apple.itunes.storekit.model.Environment.PRODUCTION.equals(t.getEnvironment()) ? Env.PRODUCTION : Env.SANDBOX; // 모르는 값은 매출에서 빠지는 쪽
        p.state = State.PAID;
        // 소모성 상품은 가족 공유가 되지 않아 소유 유형을 보지 않는다(모르는 값 때문에 돈을 낸 사람이 못 받는 일이 없게).
        // 그 밖의 상품(구독 등)은 본인이 산 것이 아니면 지급하지 않는다. 원문 문자열로 본다(라이브러리가 모르는 새 값도 막히게)
        if (!"Consumable".equals(t.getRawType()) && !owned(t.getRawInAppOwnershipType())) p.state = State.INACTIVE;
        if (t.getRevocationDate() != null && t.getRevocationDate() != 0) p.state = State.REVOKED;
        // 부분 환불의 비율. 범위를 벗어난 값이나 비율 없는 부분 환불은 전액 환불로 둔다(Go판과 같다)
        Integer percent = t.getRevocationPercentage();
        if (p.state == State.REVOKED && "REFUND_PRORATED".equals(t.getRawRevocationType()) && percent != null && percent > 0 && percent < 100_000)
            p.refundMilliPercent = percent;
        p.acknowledged = true;
        p.transactionId = nz(t.getTransactionId());
        p.originalTransactionId = nz(t.getOriginalTransactionId());
        p.bundleId = nz(t.getBundleId());
        p.productId = nz(t.getProductId());
        p.accountToken = t.getAppAccountToken() == null ? "" : t.getAppAccountToken().toString().toLowerCase(Locale.ROOT);
        p.purchasedAt = ms(t.getPurchaseDate());
        p.expiresAt = ms(t.getExpiresDate());
        p.revokedAt = ms(t.getRevocationDate());
        p.currency = nz(t.getCurrency());
        p.priceMilli = t.getPrice() == null ? 0 : t.getPrice(); // 애플은 이미 x1000 값으로 준다(확인 필요: 라이브러리 5.x의 단위)
        p.country = IapCountry.of(t.getStorefront());
        p.offerKind = offerKind(t.getRawOfferType(), t.getRawOfferDiscountType());
        // 구독 거래의 구매~만료가 이 거래가 결제한 기간이다(Go판 fromApple과 같다). 둘 중 하나라도 없으면 비운다
        if (t.getType() == Type.AUTO_RENEWABLE_SUBSCRIPTION && p.purchasedAt != null && p.expiresAt != null && p.expiresAt.isAfter(p.purchasedAt)) {
            p.servicePeriodStart = p.purchasedAt;
            p.servicePeriodEnd = p.expiresAt;
        }
        return p;
    }

    /**
     * 거래의 혜택 값(offerType, offerDiscountType)을 우리 값으로 줄인다(Go판 appleOfferKind와 같다). 혜택이 없으면 빈 값.
     * offerDiscountType이 FREE_TRIAL이면 무료 체험이다(프로모션 오퍼의 무료 체험도 체험). offerType 1은 첫 구독 할인, 그 밖의 0이 아닌 값은 모두 프로모션이다.
     * 확인 필요: offerDiscountType이 없는 거래의 무료 체험은 offerType 1이라 "첫 구독 할인"으로 보인다. 라이브러리 타입으로 확인했고 실제 응답으로는 보지 못했다.
     */
    static String offerKind(Integer offerType, String discountType) {
        if ("FREE_TRIAL".equals(discountType)) return Purchase.OFFER_FREE_TRIAL;
        int t = offerType == null ? 0 : offerType;
        if (t == 0) return "";
        if (t == 1) return Purchase.OFFER_INTRO_PRICE;
        return Purchase.OFFER_PROMOTION;
    }

    /**
     * 갱신 정보의 가격 인상 동의 상태(priceIncreaseStatus)를 우리 값으로 줄인다(Go판 applePriceChange와 같다). 없으면 빈 값, 0은 pending, 1은 agreed, 모르는 값은 기록하지 않는다.
     * 확인 필요: 동의가 필요 없는 인상일 때 이 값이 1로 오는지 비어 있는지는 문서로 확인하지 못했다. 그런 인상이 agreed에 섞일 수 있다.
     */
    static String priceChange(Integer status) {
        if (status == null) return "";
        return switch (status) {
            case 0 -> Purchase.PRICE_CHANGE_PENDING;
            case 1 -> Purchase.PRICE_CHANGE_AGREED;
            default -> "";
        };
    }

    private static String nz(String s) { return s == null ? "" : s; }

    /** 1 활성과 4 유예만 권한이 있다. 5는 환불. 모르는 값은 권한 없음 */
    static State appleStatus(Status status, State fromTransaction) {
        if (fromTransaction == State.REVOKED) return State.REVOKED;
        if (status == Status.ACTIVE || status == Status.BILLING_GRACE_PERIOD) return State.PAID;
        if (status == Status.REVOKED) return State.REVOKED;
        return State.INACTIVE;
    }

    /**
     * 구독 상태(Status)를 지급 판단용 상태로 바꿔 p에 적는다. 구독 상태가 유효해도 본인이 산 것이 아니면(가족 공유 등) 권한을 주지 않는다.
     * fromApple이 이미 INACTIVE로 만들었어도 appleStatus가 ACTIVE를 PAID로 덮어쓰므로 소유 유형을 한 번 더 본다(Go판 Subscription과 같다).
     */
    static void applyStatus(Purchase p, Status status, String ownership) {
        p.state = appleStatus(status, p.state);
        if (p.state == State.PAID && !owned(ownership)) p.state = State.INACTIVE;
    }

    @Override
    public Purchase subscription(String originalId) {
        try {
            StatusResponse rsp = onSides(s -> {
                try {
                    return s.client().getAllSubscriptionStatuses(originalId, null);
                } catch (APIException | IOException e) {
                    throw new WrappedApi(e);
                }
            });
            if (rsp.getData() != null) {
                for (SubscriptionGroupIdentifierItem group : rsp.getData()) {
                    if (group.getLastTransactions() == null) continue;
                    for (LastTransactionsItem item : group.getLastTransactions()) {
                        if (!originalId.equals(item.getOriginalTransactionId())) continue;
                        JWSTransactionDecodedPayload t = decodeTransaction(item.getSignedTransactionInfo());
                        Purchase p = fromApple(t);
                        applyStatus(p, item.getStatus(), t.getRawInAppOwnershipType());
                        JWSRenewalInfoDecodedPayload r = decodeRenewal(item.getSignedRenewalInfo());
                        applyRenewal(p, item.getRawStatus(), r);
                        return p;
                    }
                }
            }
            throw new StoreException(StoreException.Type.NOT_FOUND, "apple subscription " + originalId + ": not in answer");
        } catch (APIException | IOException e) {
            throw fail("subscription", e);
        } catch (VerificationException e) {
            throw new StoreException(StoreException.Type.UNAVAILABLE, "apple signature check failed", e);
        }
    }

    /**
     * 갱신 정보와 구독 상태 값(raw)을 p에 적는다. 결제 재시도(상태 3)는 권한이 없다.
     * 유예(상태 4)에도 애플은 결제를 재시도하지만 그때는 권한이 있어 재시도로 두지 않는다.
     */
    static void applyRenewal(Purchase p, Integer rawStatus, JWSRenewalInfoDecodedPayload r) {
        p.autoRenew = r.getAutoRenewStatus() == AutoRenewStatus.ON;
        p.graceUntil = ms(r.getGracePeriodExpiresDate());
        p.billingRetry = rawStatus != null && rawStatus == 3;
        p.priceChange = priceChange(r.getRawPriceIncreaseStatus());
        p.nextProductId = nextProduct(p.productId, p.autoRenew, r.getAutoRenewProductId());
    }

    /** 다음 갱신 때 바뀔 상품. 같은 그룹에서 요금제를 바꾸면 애플은 지금 구독을 두고 다음 갱신부터 새 상품으로 바꾼다 */
    static String nextProduct(String current, boolean autoRenew, String next) {
        if (!autoRenew || next == null || next.isEmpty() || next.equals(current)) return "";
        return next;
    }

    private JWSRenewalInfoDecodedPayload decodeRenewal(String jws) throws VerificationException {
        try {
            return production.verifier().verifyAndDecodeRenewalInfo(jws);
        } catch (VerificationException e) {
            if (sandbox == null) throw e;
            return sandbox.verifier().verifyAndDecodeRenewalInfo(jws);
        }
    }

    /**
     * 애플이 since 이후에 보낸 알림(우리가 받았든 못 받았든 전부). 운영과 샌드박스 두 환경을 모두 묻는다
     * (심사·TestFlight 결제는 전부 샌드박스인데 애플은 샌드박스 알림을 다시 보내 주지 않는다). 이력은 최근 180일까지다.
     * 한쪽이라도 실패하면 아무것도 돌려주지 않는다. 운영이 401이면(앱이 아직 출시 전) 샌드박스 이력만 쓴다.
     * 확인 필요: getNotificationHistory의 인자 모양과 쪽 나누기, 401 판정은 라이브러리 문서로만 확인했고 실제 호출은 하지 못했다.
     */
    @Override
    public History noticeHistory(Instant since) {
        Instant now = Instant.now();
        Instant limit = now.minus(java.time.Duration.ofDays(180));
        if (since.isBefore(limit)) since = limit;
        java.util.List<String> signed = new java.util.ArrayList<>();
        boolean unreleased = false;
        try {
            signed.addAll(historyOf(production, since, now));
            productionHistoryOk = true;
        } catch (APIException e) {
            if (sandbox == null || productionHistoryOk || e.getHttpStatusCode() != 401) throw fail("notification history", e);
            unreleased = true;
        } catch (IOException e) {
            throw fail("notification history", e);
        }
        if (sandbox != null) {
            try {
                signed.addAll(historyOf(sandbox, since, now));
            } catch (APIException | IOException e) {
                throw fail(unreleased ? "notification history (production 401, sandbox failed: check key)" : "sandbox notification history", e);
            }
        }
        java.util.List<PastNotice> out = new java.util.ArrayList<>();
        int skipped = 0;
        for (String jws : signed) {
            try {
                String body = json.writeValueAsString(java.util.Map.of("signedPayload", jws));
                out.add(new PastNotice(parseNotice(body.getBytes(java.nio.charset.StandardCharsets.UTF_8)), body));
            } catch (StoreException e) {
                if (e.type() != StoreException.Type.WRONG_APP) skipped++;
            } catch (IOException | RuntimeException e) {
                skipped++;
            }
        }
        return new History(out, skipped);
    }

    private java.util.List<String> historyOf(Side side, Instant since, Instant now) throws APIException, IOException {
        com.apple.itunes.storekit.model.NotificationHistoryRequest req = new com.apple.itunes.storekit.model.NotificationHistoryRequest()
                .startDate(since.toEpochMilli()).endDate(now.toEpochMilli());
        java.util.List<String> out = new java.util.ArrayList<>();
        String page = null;
        for (int i = 0; i < 50; i++) {
            var rsp = side.client().getNotificationHistory(page, req);
            if (rsp.getNotificationHistory() != null) {
                for (var item : rsp.getNotificationHistory()) {
                    if (item != null && item.getSignedPayload() != null) out.add(item.getSignedPayload());
                }
            }
            if (!Boolean.TRUE.equals(rsp.getHasMore())) break;
            page = rsp.getPaginationToken();
            try {
                Thread.sleep(100); // 애플 한도: 엔드포인트당 초당 50회
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw new IOException("interrupted", e);
            }
        }
        return out;
    }

    /**
     * 애플에 테스트 알림을 요청한다(POST /inApps/v1/notifications/test). 운영에 요청하면 애플은 운영 알림 주소로 보낸다.
     * 출시 전(운영이 401이고 운영 조회가 된 적 없음)에는 샌드박스에 요청하고, 표 앞에 표시를 붙여 결과도 샌드박스에 묻는다.
     * 확인 필요: 라이브러리 타입으로만 확인했고 실제 호출은 하지 못했다.
     */
    @Override
    public String probe() {
        Side side = production;
        String prefix = "";
        try {
            com.apple.itunes.storekit.model.SendTestNotificationResponse r;
            try {
                r = side.client().requestTestNotification();
            } catch (APIException e) {
                if (e.getHttpStatusCode() != 401 || productionHistoryOk) throw e;
                if (sandbox == null) throw new NotReadyException("apple test notification: status 401", e);
                prefix = SANDBOX_PROBE;
                try {
                    r = sandbox.client().requestTestNotification();
                } catch (APIException s) {
                    // 샌드박스도 401이면 키가 아직 이 앱에 통하지 않는다. 시험할 수 없는 상태로 본다
                    if (s.getHttpStatusCode() == 401) throw new NotReadyException("apple sandbox test notification: status 401", s);
                    throw s;
                }
            }
            if (r == null || r.getTestNotificationToken() == null || r.getTestNotificationToken().isEmpty()) {
                throw new StoreException(StoreException.Type.UNAVAILABLE, "apple test notification: no token");
            }
            return prefix + r.getTestNotificationToken();
        } catch (APIException | IOException e) {
            throw fail("test notification", e);
        }
    }

    /** 테스트 알림의 전달 결과를 묻는다. 전달 시도 중 마지막 것의 결과다. 404는 아직 결과가 없는 것으로 본다 */
    @Override
    public ProbeResult probeResult(String token) {
        Side side = production;
        if (token.startsWith(SANDBOX_PROBE)) {
            if (sandbox == null) throw new IllegalStateException("apple: sandbox probe not configured");
            side = sandbox;
            token = token.substring(SANDBOX_PROBE.length());
        }
        try {
            var r = side.client().getTestNotificationStatus(token);
            com.apple.itunes.storekit.model.SendAttemptItem last = null;
            if (r.getSendAttempts() != null) {
                for (var a : r.getSendAttempts()) {
                    if (last == null || nz(a.getAttemptDate()) > nz(last.getAttemptDate())) last = a;
                }
            }
            if (last == null) return ProbeResult.NONE;
            String result = nz(last.getRawSendAttemptResult());
            return new ProbeResult(result, result.equals("SUCCESS"), true);
        } catch (APIException e) {
            if (e.getHttpStatusCode() == 404) return ProbeResult.NONE;
            throw fail("test notification status", e);
        } catch (IOException e) {
            throw fail("test notification status", e);
        }
    }

    private static long nz(Long v) { return v == null ? 0 : v; }

    /** 애플은 개발자가 확인(acknowledge)하지 않는다. 앱이 거래를 끝낸다 */
    @Override
    public void confirm(Ref ref, String productId, boolean consume) {}

    /** App Store Server Notifications V2 본문({"signedPayload": ...})을 확인하고 푼다 */
    @Override
    public Notice parseNotice(byte[] body) {
        String signed;
        try {
            JsonNode n = json.readTree(body);
            signed = n == null ? "" : n.path("signedPayload").asText("");
        } catch (IOException e) {
            throw new StoreException(StoreException.Type.BAD_NOTICE, "apple notice body");
        }
        if (signed.isEmpty()) throw new StoreException(StoreException.Type.BAD_NOTICE, "apple notice body");
        ResponseBodyV2DecodedPayload payload;
        try {
            try {
                payload = production.verifier().verifyAndDecodeNotification(signed);
            } catch (VerificationException e) {
                if (sandbox == null) throw e;
                payload = sandbox.verifier().verifyAndDecodeNotification(signed);
            }
        } catch (VerificationException e) {
            throw new IllegalStateException("apple notice signature check failed", e); // 서명 확인 실패: 5xx로 스토어가 다시 보내게
        }
        if (payload.getNotificationUUID() == null || payload.getNotificationUUID().isEmpty()) {
            throw new StoreException(StoreException.Type.BAD_NOTICE, "apple notice id missing");
        }
        String type = payload.getRawNotificationType() == null ? "" : payload.getRawNotificationType();
        if (payload.getRawSubtype() != null && !payload.getRawSubtype().isEmpty()) type += "/" + payload.getRawSubtype();
        boolean test = "TEST".equals(payload.getRawNotificationType());
        if ("EXTERNAL_PURCHASE_TOKEN".equals(payload.getRawNotificationType())) return externalNotice(payload, type);
        String bundle = payload.getData() == null ? null : payload.getData().getBundleId();
        String envName = payload.getData() == null ? null : payload.getData().getRawEnvironment();
        if (bundle == null || bundle.isEmpty()) { // 묶음 알림(갱신일 일괄 연장 등)은 data 대신 summary에 있다
            if (payload.getSummary() != null) {
                bundle = payload.getSummary().getBundleId();
                envName = payload.getSummary().getRawEnvironment();
            }
        }
        if (!bundleId.equals(bundle)) throw new StoreException(StoreException.Type.WRONG_APP, "apple notice: other app");
        Env env = "Production".equalsIgnoreCase(envName) ? Env.PRODUCTION : Env.SANDBOX;
        Ref target = null;
        String original = "";
        String signedTxn = payload.getData() == null ? null : payload.getData().getSignedTransactionInfo();
        if (signedTxn != null && !signedTxn.isEmpty()) {
            try {
                JWSTransactionDecodedPayload t = decodeTransaction(signedTxn);
                if (t.getType() == Type.AUTO_RENEWABLE_SUBSCRIPTION) {
                    target = new Ref(Kind.SUBSCRIPTION, t.getTransactionId());
                    original = nz(t.getOriginalTransactionId());
                } else {
                    target = new Ref(Kind.PRODUCT, t.getTransactionId());
                }
            } catch (VerificationException e) {
                throw new IllegalStateException("apple notice transaction signature check failed", e);
            }
        }
        return new Notice("apple", payload.getNotificationUUID(), type, env, ms(payload.getSignedDate()), test, target, original, "", false);
    }

    /** EXTERNAL_PURCHASE_TOKEN 알림은 data가 없고 토큰에 번들 ID가 있다. 환경은 토큰 ID 머리(SANDBOX)로 안다(16.20) */
    private Notice externalNotice(ResponseBodyV2DecodedPayload payload, String type) {
        var t = payload.getExternalPurchaseToken();
        if (t == null) throw new StoreException(StoreException.Type.BAD_NOTICE, "apple notice: external purchase token missing");
        // 커스텀 링크 토큰의 종류와 만료는 라이브러리(5.2.0) 타입에 없어 모르는 칸에서 읽는다
        java.util.Map<String, Object> more = t.getUnknownFields() == null ? java.util.Map.of() : t.getUnknownFields();
        ExternalPurchaseToken token = ExternalPurchaseToken.of(t.getExternalPurchaseId(), t.getAppAppleId() == null ? 0 : t.getAppAppleId(), t.getBundleId(),
                more.get("tokenType") instanceof String s ? s : "", t.getTokenCreationDate() == null ? 0 : t.getTokenCreationDate(),
                more.get("tokenExpirationDate") instanceof Number n ? n.longValue() : 0);
        if (!bundleId.equals(token.bundleId())) throw new StoreException(StoreException.Type.WRONG_APP, "apple notice: other app");
        return new Notice("apple", payload.getNotificationUUID(), type, token.env(), ms(payload.getSignedDate()), false, null, "", "", false, token);
    }
}
