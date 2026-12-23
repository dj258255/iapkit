package io.github.dj258255.iapkit.store;

import com.fasterxml.jackson.annotation.JsonIgnoreProperties;
import com.fasterxml.jackson.annotation.JsonProperty;
import com.google.api.client.googleapis.json.GoogleJsonError;
import com.google.api.client.googleapis.json.GoogleJsonResponseException;
import com.google.api.services.androidpublisher.AndroidPublisher;
import com.google.api.services.androidpublisher.model.ExternalSubscription;
import com.google.api.services.androidpublisher.model.ExternalTransaction;
import com.google.api.services.androidpublisher.model.ExternalTransactionAddress;
import com.google.api.services.androidpublisher.model.FullRefund;
import com.google.api.services.androidpublisher.model.OneTimeExternalTransaction;
import com.google.api.services.androidpublisher.model.PartialRefund;
import com.google.api.services.androidpublisher.model.Price;
import com.google.api.services.androidpublisher.model.RecurringExternalTransaction;
import com.google.api.services.androidpublisher.model.RefundExternalTransactionRequest;
import java.io.IOException;
import java.time.OffsetDateTime;
import java.util.Set;
import java.util.regex.Pattern;

/**
 * 구글 대체 결제 · 외부 혜택 거래 보고 클라이언트(Play Developer API externaltransactions, Go판 iap/google_external.go).
 * 거래 ID는 우리가 정한다. 실패는 {@link ExternalException}이다: 400 · 403 · (조회가 아닌) 404는 REJECTED, 조회 404는 NOT_FOUND,
 * 409는 EXISTS, 그 밖(할당량 사유의 403, 401, 429, 5xx, 연결 끊김)은 UNKNOWN. 실제 구글로는 시험하지 못했다.
 */
public class GoogleExternal {
    /** 보고할 거래 하나. 금액은 거래 통화의 micros. DB의 body 칸 이름이 Go판(iap.GoogleExternalTransaction)과 같다 */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Transaction(
            @JsonProperty("ID") String id, @JsonProperty("PreTaxMicros") long preTaxMicros, @JsonProperty("TaxMicros") long taxMicros,
            @JsonProperty("Currency") String currency, @JsonProperty("At") String at, @JsonProperty("RegionCode") String regionCode,
            @JsonProperty("AdministrativeArea") String administrativeArea, @JsonProperty("Token") String token,
            @JsonProperty("Recurring") boolean recurring, @JsonProperty("InitialID") String initialId) {
        @Override public String toString() { return "Transaction[id=" + id + "]"; }
    }

    /** 보고한 거래의 환불 하나. 부분 환불이면 refundId와 preTaxMicros, 남은 전부면 full */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Refund(
            @JsonProperty("TransactionID") String transactionId, @JsonProperty("Full") boolean full, @JsonProperty("RefundID") String refundId,
            @JsonProperty("PreTaxMicros") long preTaxMicros, @JsonProperty("Currency") String currency, @JsonProperty("At") String at) {}

    /** 구글에 적힌 거래의 지금 상태. canceled는 전액 환불됨, currentPreTaxMicros는 환불을 뺀 세전 금액, test는 라이선스 테스터 거래 */
    public record Status(boolean canceled, long currentPreTaxMicros, boolean test) {}

    private static final Set<String> QUOTA_REASONS = Set.of("rateLimitExceeded", "userRateLimitExceeded", "quotaExceeded", "dailyLimitExceeded");
    private static final Pattern ID = Pattern.compile("^[a-zA-Z0-9_-]{1,63}$");

    private final AndroidPublisher api;
    private final String packageName;

    /** api에는 연결 · 읽기 제한 시간이 걸려 있어야 한다 */
    public GoogleExternal(AndroidPublisher api, String packageName) {
        if (packageName == null || packageName.isEmpty()) throw new IllegalArgumentException("google 외부 거래: 패키지 이름이 없다");
        this.api = api;
        this.packageName = packageName;
    }

    public String packageName() { return packageName; }

    /** 거래 · 환불 ID가 구글 규칙에 맞는지 */
    public static boolean validId(String id) { return id != null && ID.matcher(id).matches(); }

    public void create(Transaction t) {
        if (!validId(t.id())) throw badId("externalTransactionId must be 1-63 of [a-zA-Z0-9_-]");
        ExternalTransaction et = new ExternalTransaction()
                .setOriginalPreTaxAmount(price(t.preTaxMicros(), t.currency()))
                .setOriginalTaxAmount(price(t.taxMicros(), t.currency()))
                .setTransactionTime(utc(t.at()));
        ExternalTransactionAddress address = new ExternalTransactionAddress().setRegionCode(t.regionCode());
        if (notEmpty(t.administrativeArea())) address.setAdministrativeArea(t.administrativeArea());
        et.setUserTaxAddress(address);
        if (t.recurring()) {
            RecurringExternalTransaction r = new RecurringExternalTransaction()
                    .setExternalSubscription(new ExternalSubscription().setSubscriptionType("RECURRING"));
            if (notEmpty(t.initialId())) r.setInitialExternalTransactionId(t.initialId());
            else r.setExternalTransactionToken(t.token());
            et.setRecurringTransaction(r);
        } else {
            et.setOneTimeTransaction(new OneTimeExternalTransaction().setExternalTransactionToken(t.token()));
        }
        run("create", false, () -> api.externaltransactions().createexternaltransaction("applications/" + packageName, et)
                .setExternalTransactionId(t.id()).setDisableGZipContent(true).execute());
    }

    /** 보고한 거래의 환불을 알린다 */
    public void refund(Refund r) {
        RefundExternalTransactionRequest req = new RefundExternalTransactionRequest().setRefundTime(utc(r.at()));
        if (r.full()) {
            req.setFullRefund(new FullRefund());
        } else {
            if (!validId(r.refundId())) throw badId("refundId must be 1-63 of [a-zA-Z0-9_-]");
            req.setPartialRefund(new PartialRefund().setRefundId(r.refundId()).setRefundPreTaxAmount(price(r.preTaxMicros(), r.currency())));
        }
        run("refund", false, () -> api.externaltransactions().refundexternaltransaction(name(r.transactionId()), req).setDisableGZipContent(true).execute());
    }

    /** 거래의 지금 상태. 없으면 NOT_FOUND */
    public Status get(String id) {
        ExternalTransaction et = run("get", true, () -> api.externaltransactions().getexternaltransaction(name(id)).execute());
        // 늘 채워지는 칸이다. 비면 환불이 닿았는지 셀 수 없으니 모름으로 둔다
        if (et.getCurrentPreTaxAmount() == null) throw ExternalException.unknown("google 외부 거래 get: currentPreTaxAmount 없음");
        long micros;
        try {
            micros = Long.parseLong(et.getCurrentPreTaxAmount().getPriceMicros());
        } catch (NumberFormatException e) {
            throw ExternalException.unknown("google 외부 거래 get: currentPreTaxAmount를 읽지 못함");
        }
        return new Status("TRANSACTION_CANCELED".equals(et.getTransactionState()), micros, et.getTestPurchase() != null);
    }

    private String name(String id) { return "applications/" + packageName + "/externalTransactions/" + id; }

    private static boolean notEmpty(String s) { return s != null && !s.isEmpty(); }

    private static Price price(long micros, String currency) { return new Price().setCurrency(currency).setPriceMicros(Long.toString(micros)); }

    private static String utc(String at) { return OffsetDateTime.parse(at).toInstant().toString(); }

    private static ExternalException badId(String message) {
        return new ExternalException(ExternalException.Type.REJECTED, 400, "bad_id", message, "google 외부 거래: 틀린 ID");
    }

    private interface Request<T> {
        T execute() throws IOException;
    }

    private static <T> T run(String op, boolean get, Request<T> request) {
        String what = "google 외부 거래 " + op;
        try {
            return request.execute();
        } catch (GoogleJsonResponseException e) {
            int status = e.getStatusCode();
            GoogleJsonError d = e.getDetails();
            String reason = "", message = "";
            if (d != null) {
                if (d.getErrors() != null && !d.getErrors().isEmpty() && d.getErrors().get(0).getReason() != null) reason = d.getErrors().get(0).getReason();
                if (d.getMessage() != null) message = d.getMessage();
            }
            String line = what + ": HTTP " + status + (reason.isEmpty() ? "" : " " + reason);
            ExternalException.Type type;
            if (status == 403 && QUOTA_REASONS.contains(reason)) type = ExternalException.Type.UNKNOWN; // 할당량: 기다렸다 다시
            else if (status == 404 && get) type = ExternalException.Type.NOT_FOUND;
            else if (status == 409) type = ExternalException.Type.EXISTS;
            else if (status == 400 || status == 403 || status == 404) type = ExternalException.Type.REJECTED;
            else type = ExternalException.Type.UNKNOWN;
            throw new ExternalException(type, status, reason, message, line);
        } catch (IOException | RuntimeException e) {
            throw ExternalException.unknown(what + ": " + e.getClass().getSimpleName()); // 주소와 본문을 오류에 싣지 않는다
        }
    }
}
