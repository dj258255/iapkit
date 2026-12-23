package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgHttp.query;
import static io.github.dj258255.iapkit.pay.PgHttp.segment;
import static io.github.dj258255.iapkit.pay.PgHttp.text;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import io.github.dj258255.iapkit.store.Env;
import java.net.http.HttpClient;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.MessageDigest;
import java.time.Clock;
import java.time.DateTimeException;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.springframework.http.HttpHeaders;

/**
 * PortOne V2(Go판 iap/portone.go).
 * <ul>
 * <li>결제 번호(paymentId)를 가맹점이 정한다: 우리 주문 번호를 그대로 쓴다. 그래서 결제 키 = 주문 번호다</li>
 * <li>결제창이 닫히면 승인이 끝난다. 서버는 조회로 확인만 한다. 채널에서 수동 승인을 켰으면 paymentToken으로 confirm을 부른다</li>
 * <li>멱등 키 헤더가 없다. 승인은 같은 paymentId로 한 번만 성공하고, 취소에는 currentCancellableAmount를 함께 보낸다</li>
 * <li>웹훅은 Standard Webhooks 서명이다. 받으면 조회한다</li>
 * </ul>
 */
public class PortOnePaymentProvider implements PaymentProvider, Preparer, OrderLookup {
    public static final String ROUTE = "portone";
    private static final int LIMIT = 1 << 20;
    /** 결제창 SDK의 payMethod 값 */
    private static final Map<String, String> METHODS = Map.of(CheckoutRequest.CARD, "CARD", CheckoutRequest.TRANSFER, "TRANSFER",
            CheckoutRequest.VIRTUAL_ACCOUNT, "VIRTUAL_ACCOUNT", CheckoutRequest.EASY_PAY, "EASY_PAY", CheckoutRequest.MOBILE, "MOBILE");
    private static final Map<String, PayState> STATES = Map.of("READY", PayState.PENDING, "PENDING", PayState.PENDING,
            "PAY_PENDING", PayState.PENDING, "VIRTUAL_ACCOUNT_ISSUED", PayState.WAITING_DEPOSIT, "PAID", PayState.PAID,
            "FAILED", PayState.FAILED, "PARTIAL_CANCELLED", PayState.PARTIAL_CANCELED, "CANCELLED", PayState.CANCELED);
    /** 저장할 원본에서 지울 칸(구매자 연락처, 계좌 · 카드 번호, 환불 계좌) */
    private static final Set<String> SCRUB = Set.of("customer", "accountNumber", "number", "refundAccount", "phoneNumber", "email", "cashReceipt");

    /**
     * @param apiSecret      V2 API Secret(채널의 PG 시크릿이 아니다)
     * @param storeId        결제창 SDK에 넘길 상점 ID
     * @param channelKey     결제창 SDK에 넘길 채널 키
     * @param test           테스트 채널(시크릿으로는 구분되지 않는다)
     * @param webhookSecrets 웹훅 시크릿(whsec_…). 바꾸는 동안 둘까지. 비면 서명을 보지 않는다(본문을 믿지 않고 조회한다)
     * @param baseUrl        비면 https://api.portone.io. 시험이 가짜 서버로 바꾼다
     * @param clock          null이면 시스템 시계
     */
    public record Config(String apiSecret, String storeId, String channelKey, boolean test, List<String> webhookSecrets,
                         String baseUrl, Clock clock) {
        public Config {
            apiSecret = PgHttp.clean(apiSecret);
            storeId = storeId == null ? "" : storeId;
            channelKey = channelKey == null ? "" : channelKey;
            webhookSecrets = webhookSecrets == null ? List.of() : webhookSecrets.stream().filter(s -> s != null && !s.isBlank()).toList();
            baseUrl = PgHttp.baseUrl(baseUrl, "https://api.portone.io");
            clock = clock == null ? Clock.systemUTC() : clock;
        }

        @Override public String toString() { return "PortOnePaymentProvider.Config[baseUrl=" + baseUrl + " test=" + test + "]"; }
    }

    private final Config c;
    private final List<byte[]> keys = new ArrayList<>();
    private final HttpClient http = PgHttp.client();

    public PortOnePaymentProvider(Config config) {
        this.c = config;
        for (String s : c.webhookSecrets()) {
            String v = s.strip();
            if (v.startsWith("whsec_")) v = v.substring("whsec_".length());
            try {
                byte[] key = Base64.getDecoder().decode(v);
                if (key.length > 0) keys.add(key);
            } catch (IllegalArgumentException e) {
                // 풀 수 없는 시크릿은 쓰지 않는다. 쓸 수 있는 것이 하나도 없으면 웹훅을 모두 거절한다(parseWebhook)
            }
        }
    }

    @Override public String route() { return ROUTE; }

    @Override public Env env() { return c.test() ? Env.SANDBOX : Env.PRODUCTION; }

    // ---- HTTP ----

    private byte[] call(String what, String method, String path, Map<String, Object> body) {
        what = "portone " + method + " " + what;
        Map<String, String> headers = new LinkedHashMap<>();
        headers.put("Authorization", "PortOne " + c.apiSecret());
        if (body != null) headers.put("Content-Type", "application/json");
        PgHttp.Reply res = PgHttp.send(http, what, method, c.baseUrl() + path, headers, body == null ? null : PgHttp.json(body), LIMIT, PgHttp.TIMEOUT);
        if (res.ok()) return res.body();
        ObjectNode n = PgHttp.object(res.body());
        String type = n == null ? "" : PgHttp.code(text(n, "type"));
        int status = res.status();
        if (type.equals("PAYMENT_NOT_FOUND")) throw new PaymentNotFoundException("portone " + type);
        // 키 · 권한 오류는 우리 설정 실수라 실패로 닫지 않는다
        if (res.redirect() || status >= 500 || status == 429 || type.isEmpty() || type.equals("UNAUTHORIZED") || type.equals("FORBIDDEN")) {
            throw new PaymentUnknownException(what + " " + status + " " + type);
        }
        throw PaymentException.rejected(status, type);
    }

    // ---- 결제 ----

    /** PortOne을 부르지 않는다. 결제 번호를 주문 번호로 정하고 결제창 SDK에 넘길 값을 준다 */
    @Override public Checkout prepare(CheckoutRequest r) {
        Map<String, String> params = new LinkedHashMap<>();
        params.put("storeId", c.storeId());
        params.put("channelKey", c.channelKey());
        params.put("paymentId", r.orderId());
        params.put("orderName", r.orderName());
        params.put("totalAmount", Long.toString(r.amount()));
        params.put("currency", r.currency());
        if (r.method() != null && !r.method().isEmpty()) {
            String m = METHODS.get(r.method());
            if (m == null) throw new UnsupportedMethodException();
            params.put("payMethod", m);
        }
        return new Checkout(r.orderId(), "", params, null);
    }

    /** 수동 승인 채널이면 paymentToken으로 승인을 부르고, 아니면 조회만 한다(결제창이 이미 승인했다) */
    @Override public Payment confirm(ConfirmRequest r) {
        String id = r.providerKey() == null || r.providerKey().isEmpty() ? r.orderId() : r.providerKey();
        if (!id.equals(r.orderId())) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Map<String, String> params = r.params() == null ? Map.of() : r.params();
        String token = params.getOrDefault("paymentToken", "");
        if (!token.isEmpty()) {
            Map<String, Object> body = new LinkedHashMap<>();
            body.put("paymentToken", token);
            body.put("totalAmount", r.amount());
            body.put("currency", r.currency());
            body.put("isTest", c.test());
            if (!c.storeId().isEmpty()) body.put("storeId", c.storeId());
            String txId = params.getOrDefault("txId", "");
            if (!txId.isEmpty()) body.put("txId", txId);
            try {
                call("/payments/{paymentId}/confirm", "POST", "/payments/" + segment(id) + "/confirm", body);
            } catch (PaymentException e) {
                if (!e.code().equals("ALREADY_PAID")) throw e;
            }
        }
        return get(id);
    }

    @Override public Payment get(String providerKey) {
        if (providerKey == null || providerKey.isEmpty()) throw new PaymentNotFoundException("empty payment key");
        String q = c.storeId().isEmpty() ? "" : "?storeId=" + query(c.storeId());
        return decode(call("/payments/{paymentId}", "GET", "/payments/" + segment(providerKey) + q, null));
    }

    /** 결제 번호 = 주문 번호 */
    @Override public Payment getByOrder(String orderId) { return get(orderId); }

    /**
     * 지금 남은 금액을 currentCancellableAmount로 함께 보낸다(그사이 바뀌었으면 PortOne이 거절한다).
     * 멱등 키가 없어서, 키트가 모르는 취소가 이미 있으면 부분 취소를 보내지 않고 지금 상태를 준다
     */
    @Override public Payment cancel(CancelRequest r) {
        if (r.amount() < 0) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Payment cur = get(r.providerKey());
        if (cur.balance == 0 || cur.state == PayState.CANCELED) return cur; // 이미 다 취소됐다(다시 부른 취소)
        if (r.alreadyApplied(cur)) return cur;
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("reason", r.reason() == null || r.reason().isEmpty() ? "취소" : r.reason());
        body.put("currentCancellableAmount", cur.balance);
        if (r.amount() > 0) body.put("amount", r.amount());
        if (!c.storeId().isEmpty()) body.put("storeId", c.storeId());
        try {
            call("/payments/{paymentId}/cancel", "POST", "/payments/" + segment(r.providerKey()) + "/cancel", body);
        } catch (PaymentException e) {
            // 그사이 다른 취소가 있었다: 지금 상태를 준다
            if (!e.code().equals("CANCELLABLE_AMOUNT_CONSISTENCY_BROKEN") && !e.code().equals("PAYMENT_ALREADY_CANCELLED")) throw e;
        }
        return get(r.providerKey());
    }

    private static long amount(JsonNode n, String field) {
        if (!n.hasNonNull(field)) throw new IllegalStateException("iap: portone " + field + " missing");
        return PgHttp.integer(n, field);
    }

    private static Instant requireInstant(String s) {
        Instant at = PgHttp.instant(s);
        if (at == null) throw new IllegalStateException("iap: portone paidAt");
        return at;
    }

    Payment decode(byte[] data) {
        ObjectNode n = PgHttp.body(data, "portone payment");
        String status = text(n, "status");
        // 모르는 상태는 조용히 지급하지 않는다
        PayState state = STATES.get(status);
        if (state == null) throw new IllegalStateException("iap: portone unknown status");
        Payment p = new Payment();
        p.route = ROUTE;
        p.providerKey = text(n, "id");
        p.orderId = p.providerKey;
        p.state = state;
        p.providerState = status;
        p.currency = text(n, "currency").toUpperCase(Locale.ROOT);
        p.country = text(n, "country").toUpperCase(Locale.ROOT);
        p.raw = PgHttp.scrub(n, SCRUB);
        // 결제창은 앱에서 열려서 채널 키를 테스트 채널로 바꿔 부를 수 있다. API Secret은 두 채널을 모두 조회한다
        if (n.hasNonNull("channel")) {
            p.env = switch (text(n.path("channel"), "type")) {
                case "LIVE" -> Env.PRODUCTION;
                case "TEST" -> Env.SANDBOX;
                default -> throw new IllegalStateException("iap: portone unknown channel type");
            };
        }
        // 결제가 끝났는데 채널을 모르면 시험 결제인지 알 수 없다(명세에서 channel은 필수 칸이다)
        if (p.env == null && (state == PayState.PAID || state == PayState.PARTIAL_CANCELED || state == PayState.WAITING_DEPOSIT)) {
            throw new IllegalStateException("iap: portone payment without channel type");
        }
        p.amount = amount(n.path("amount"), "total");
        p.balance = p.amount - PgHttp.integer(n.path("amount"), "cancelled");
        p.method = text(n.path("method"), "type");
        if (state == PayState.WAITING_DEPOSIT) p.depositDue = PgHttp.instant(text(n.path("method"), "expiredAt"));
        String paidAt = text(n, "paidAt");
        if (!paidAt.isEmpty()) p.approvedAt = requireInstant(paidAt);
        for (JsonNode cancel : n.path("cancellations")) {
            if (!text(cancel, "status").equals("SUCCEEDED")) continue; // 요청됨 · 실패한 취소는 세지 않는다
            p.cancels.add(new PayCancel(text(cancel, "id"), amount(cancel, "totalAmount"), text(cancel, "reason"),
                    PgHttp.instant(text(cancel, "cancelledAt"))));
        }
        p.failCode = text(n.path("failure"), "pgCode");
        return p;
    }

    // ---- 웹훅 ----

    /**
     * Standard Webhooks 서명(webhook-id, webhook-timestamp, webhook-signature)을 보고 결제 번호를 꺼낸다.
     * 구버전(2024-01-01) 본문 {payment_id, status}도 받는다
     */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) {
        String id = headers.getFirst("webhook-id");
        if (!c.webhookSecrets().isEmpty()) checkSignature(id, headers.getFirst("webhook-timestamp"), headers.getFirst("webhook-signature"), body);
        ObjectNode n = PgHttp.object(body);
        if (n == null) throw new BadWebhookException();
        String dedup = id;
        if (dedup == null || dedup.isEmpty()) {
            try {
                dedup = "sha256:" + Base64.getUrlEncoder().withoutPadding().encodeToString(MessageDigest.getInstance("SHA-256").digest(body));
            } catch (GeneralSecurityException e) {
                throw new BadWebhookException();
            }
        }
        String paymentId = text(n.path("data"), "paymentId"), kind = text(n, "type");
        if (paymentId.isEmpty() && !text(n, "payment_id").isEmpty()) {
            paymentId = text(n, "payment_id");
            kind = "legacy:" + text(n, "status");
        }
        return new PaymentHint(paymentId, paymentId, dedup, kind, "", "");
    }

    /** HMAC-SHA256("id.timestamp.본문"), 값은 "v1,base64"를 공백으로 여럿. 시각 차는 5분까지 */
    private void checkSignature(String id, String ts, String sigs, byte[] body) {
        if (id == null || id.isEmpty() || ts == null || sigs == null) throw new BadSignatureException();
        try {
            Instant sent = Instant.ofEpochSecond(Long.parseLong(ts));
            if (Duration.between(sent, c.clock().instant()).abs().compareTo(Duration.ofMinutes(5)) > 0) throw new BadSignatureException();
        } catch (NumberFormatException | DateTimeException | ArithmeticException e) {
            throw new BadSignatureException();
        }
        for (String part : sigs.strip().split("\\s+")) {
            if (!part.startsWith("v1,")) continue;
            byte[] got;
            try {
                got = Base64.getDecoder().decode(part.substring(3));
            } catch (IllegalArgumentException e) {
                continue;
            }
            for (byte[] key : keys) {
                try {
                    Mac mac = Mac.getInstance("HmacSHA256");
                    mac.init(new SecretKeySpec(key, "HmacSHA256"));
                    mac.update((id + "." + ts + ".").getBytes(StandardCharsets.UTF_8));
                    if (MessageDigest.isEqual(mac.doFinal(body), got)) return;
                } catch (GeneralSecurityException e) {
                    throw new BadSignatureException();
                }
            }
        }
        throw new BadSignatureException();
    }
}
