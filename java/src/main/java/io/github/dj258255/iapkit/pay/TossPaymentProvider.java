package io.github.dj258255.iapkit.pay;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.DeserializationFeature;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import io.github.dj258255.iapkit.store.Env;
import java.io.IOException;
import java.math.BigDecimal;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.MessageDigest;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.LocalDateTime;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.Base64;
import java.util.HexFormat;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.regex.Pattern;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.springframework.http.HttpHeaders;

/**
 * 토스페이먼츠 결제 API(Go판 iap/toss.go, iap/billing.go의 토스). 일반 결제(승인, 조회, 취소, 웹훅)와 자동결제(빌링키).
 * 시크릿 키, 결제 키, 빌링키, 응답 본문은 예외 문구에 싣지 않는다(주소에 키가 들어가서 원인 예외도 잇지 않는다).
 */
public class TossPaymentProvider implements PaymentProvider, Preparer, OrderLookup, Biller {
    public static final String ROUTE = "toss";
    private static final ZoneOffset KST = ZoneOffset.ofHours(9);
    private static final ObjectMapper JSON = new ObjectMapper()
            .enable(DeserializationFeature.USE_BIG_DECIMAL_FOR_FLOATS, DeserializationFeature.FAIL_ON_TRAILING_TOKENS);
    private static final Pattern CUSTOMER_KEY = Pattern.compile("^[A-Za-z0-9\\-_=.@]{22,255}$");
    private static final Pattern CODE = Pattern.compile("^[A-Za-z0-9_]{1,64}$");

    private static final Map<String, PayState> STATES = Map.of(
            "READY", PayState.PENDING, "IN_PROGRESS", PayState.PENDING, "WAITING_FOR_DEPOSIT", PayState.WAITING_DEPOSIT, "DONE", PayState.PAID,
            "PARTIAL_CANCELED", PayState.PARTIAL_CANCELED, "CANCELED", PayState.CANCELED, "ABORTED", PayState.FAILED, "EXPIRED", PayState.EXPIRED);

    /** "다시 부르거나 조회로 확인"할 오류 코드. 나머지 4xx는 다시 해도 같은 거절이다 */
    private static final Set<String> UNKNOWN_CODES = Set.of(
            "IDEMPOTENT_REQUEST_PROCESSING", "ALREADY_PROCESSED_PAYMENT", "ALREADY_PROCESSING_REQUEST", "PROVIDER_ERROR",
            // 우리 설정 실수(키). 결제는 일어나지 않았지만 고칠 때까지 같은 답이다. 실패로 닫지 않는다
            "INVALID_API_KEY", "UNAUTHORIZED_KEY", "INCORRECT_BASIC_AUTH_FORMAT");

    /** 다시 걸어도 소용없는 자동결제 거절 */
    private static final Set<String> PERMANENT_CODES = Set.of(
            "INVALID_STOPPED_CARD", "INVALID_CARD_LOST_OR_STOLEN", "INVALID_CARD_EXPIRATION", "INVALID_CARD_NUMBER", "NOT_SUPPORTED_CARD_TYPE",
            "NOT_REGISTERED_CARD_COMPANY", "NOT_MATCHES_CUSTOMER_KEY", "INVALID_REJECT_CARD", "KYC_BLOCKED", "INVALID_BILL_KEY_REQUEST",
            "NOT_SUPPORTED_METHOD");

    /** 결제창(SDK v2 requestPayment)의 method 값 */
    private static final Map<String, String> METHODS = Map.of(CheckoutRequest.CARD, "CARD", CheckoutRequest.TRANSFER, "TRANSFER",
            CheckoutRequest.VIRTUAL_ACCOUNT, "VIRTUAL_ACCOUNT", CheckoutRequest.MOBILE, "MOBILE_PHONE");

    private final String base;
    private final String authorization;
    private final Env env;
    private final List<byte[]> webhookKeys;
    private final Clock clock;
    /** 자동결제 승인은 60초까지 걸릴 수 있다(토스 문서). 끊기면 결과 모름으로 두고 멱등 키 · 조회로 닫는다 */
    private final HttpClient http = HttpClient.newBuilder().followRedirects(HttpClient.Redirect.NEVER).connectTimeout(Duration.ofSeconds(15)).build();

    public TossPaymentProvider(String secretKey, List<String> webhookKeys) {
        this(secretKey, webhookKeys, null, Clock.systemUTC());
    }

    /**
     * @param webhookKeys 웹훅 서명(tosspayments-webhook-signature)을 확인할 키. 바꾸는 동안 둘을 준다. 비면 서명을 보지 않는다:
     *                    키트는 알림 본문을 믿지 않고 조회 API로 다시 읽으므로 서명이 없어도 위조 본문으로 지급할 수 없다
     * @param baseUrl     비면 https://api.tosspayments.com. 시험이 가짜 서버로 바꾼다
     */
    public TossPaymentProvider(String secretKey, List<String> webhookKeys, String baseUrl, Clock clock) {
        // 키 앞의 BOM · 공백은 지운다
        String key = (secretKey.startsWith("\ufeff") ? secretKey.substring(1) : secretKey).strip();
        this.env = key.startsWith("test_") ? Env.SANDBOX : Env.PRODUCTION;
        this.authorization = "Basic " + Base64.getEncoder().encodeToString((key + ":").getBytes(StandardCharsets.UTF_8));
        String url = baseUrl == null || baseUrl.isBlank() ? "https://api.tosspayments.com" : baseUrl;
        this.base = url.replaceAll("/+$", "");
        this.webhookKeys = webhookKeys == null ? List.of() : webhookKeys.stream().filter(k -> !k.isBlank())
                .map(k -> k.strip().getBytes(StandardCharsets.UTF_8)).toList();
        this.clock = clock;
    }

    @Override public String route() { return ROUTE; }

    @Override public Env env() { return env; }

    // ---- HTTP ----

    /** 로그 · 오류 문구에 쓸 경로. 결제 키 · 빌링키 · 주문 번호가 든 자리를 지운다 */
    static String logPath(String path) {
        if (path.startsWith("/v1/billing/authorizations/") || path.equals("/v1/payments/confirm")) return path;
        if (path.startsWith("/v1/billing/")) return "/v1/billing/{billingKey}";
        if (path.startsWith("/v1/settlements?")) return "/v1/settlements";
        if (path.startsWith("/v1/payments/orders/")) return "/v1/payments/orders/{orderId}";
        return path.endsWith("/cancel") ? "/v1/payments/{paymentKey}/cancel" : "/v1/payments/{paymentKey}";
    }

    private static String segment(String s) { return URLEncoder.encode(s, StandardCharsets.UTF_8).replace("+", "%20"); }

    byte[] call(String method, String path, Map<String, Object> body, String idempotencyKey) {
        String what = "toss " + method + " " + logPath(path);
        HttpRequest.Builder req = HttpRequest.newBuilder(URI.create(base + path)).timeout(Duration.ofSeconds(65)).header("Authorization", authorization);
        if (body != null) {
            try {
                req.header("Content-Type", "application/json").method(method, HttpRequest.BodyPublishers.ofByteArray(JSON.writeValueAsBytes(body)));
            } catch (JsonProcessingException e) {
                throw new IllegalStateException("iap: toss request body");
            }
        } else {
            req.method(method, HttpRequest.BodyPublishers.noBody());
        }
        if (idempotencyKey != null && !idempotencyKey.isEmpty()) {
            if (idempotencyKey.length() > 300) throw new IllegalArgumentException("iap: idempotency key longer than 300");
            req.header("Idempotency-Key", idempotencyKey);
        }
        HttpResponse<byte[]> res;
        try {
            res = http.send(req.build(), info -> HttpResponse.BodySubscribers.mapping(HttpResponse.BodySubscribers.ofInputStream(), in -> {
                try (in) {
                    return in.readNBytes(path.startsWith("/v1/settlements?") ? 32 << 20 : 1 << 20); // 정산은 한 쪽에 5000건까지 온다
                } catch (IOException e) {
                    return null;
                }
            }));
        } catch (IOException e) {
            // 보냈는지 모른다(연결 끊김, 시간 초과)
            throw new PaymentUnknownException(what + ": " + e.getClass().getSimpleName());
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new PaymentUnknownException(what + ": interrupted");
        }
        byte[] data;
        try {
            data = res.body();
        } catch (RuntimeException e) {
            data = null;
        }
        if (data == null) throw new PaymentUnknownException(what + ": read failed");
        int status = res.statusCode();
        if (status / 100 == 2) return data;
        String code = "";
        try {
            code = JSON.readTree(data).path("code").asText("");
        } catch (IOException e) {
            // 코드 없는 답은 아래에서 결과 모름이 된다
        }
        if (!code.isEmpty() && !CODE.matcher(code).matches()) code = "UNRECOGNIZED_CODE";
        if (status == 404 && (code.equals("NOT_FOUND_PAYMENT") || code.equals("NOT_FOUND"))) throw new PaymentNotFoundException("toss " + code);
        if (status >= 500 || status == 429 || code.isEmpty() || UNKNOWN_CODES.contains(code)) {
            throw new PaymentUnknownException(what + " " + status + " " + code);
        }
        throw PaymentException.rejected(status, code);
    }

    // ---- 결제 객체 ----

    private static String text(JsonNode n, String field) { return n.path(field).isTextual() ? n.path(field).asText() : ""; }

    private static long minor(JsonNode n, String currency) {
        if (!n.isNumber() && !n.isTextual()) throw new IllegalStateException("iap: toss amount missing");
        return Currencies.minorFrom(n.isNumber() && !n.isIntegralNumber() ? n.decimalValue().toPlainString() : n.asText(), currency);
    }

    private static Instant instant(String s) {
        try {
            return OffsetDateTime.parse(s).toInstant();
        } catch (DateTimeParseException e) {
            return null;
        }
    }

    Payment decode(byte[] data) {
        JsonNode n;
        try {
            n = JSON.readTree(data);
        } catch (IOException e) {
            throw new PaymentUnknownException("toss payment body");
        }
        if (n == null || !n.isObject()) throw new PaymentUnknownException("toss payment body");
        // 모르는 상태는 조용히 지급하지 않는다
        PayState state = STATES.get(text(n, "status"));
        if (state == null) throw new IllegalStateException("iap: toss unknown status");
        Payment p = new Payment();
        p.route = ROUTE;
        p.providerKey = text(n, "paymentKey");
        p.orderId = text(n, "orderId");
        p.state = state;
        p.providerState = text(n, "status");
        p.currency = text(n, "currency").isEmpty() ? "KRW" : text(n, "currency");
        p.country = text(n, "country").toUpperCase(Locale.ROOT);
        p.method = text(n, "method");
        p.amount = minor(n.path("totalAmount"), p.currency);
        if (n.path("balanceAmount").isNumber()) p.balance = minor(n.path("balanceAmount"), p.currency);
        String approved = text(n, "approvedAt");
        if (!approved.isEmpty()) {
            p.approvedAt = instant(approved);
            if (p.approvedAt == null) throw new IllegalStateException("iap: toss approvedAt");
        }
        p.depositSecret = text(n, "secret");
        // 가상 계좌 입금 기한은 시간대 없이 온다. 토스는 한국 시간이다
        String due = text(n.path("virtualAccount"), "dueDate");
        if (!due.isEmpty()) {
            try {
                p.depositDue = LocalDateTime.parse(due).toInstant(KST);
            } catch (DateTimeParseException e) {
                p.depositDue = instant(due);
                if (p.depositDue == null) throw new IllegalStateException("iap: toss dueDate");
            }
        }
        for (JsonNode c : n.path("cancels")) {
            String status = text(c, "cancelStatus");
            if (!status.isEmpty() && !status.equals("DONE")) continue; // 끝나지 않은 취소(해외 간편결제의 비동기 취소)는 세지 않는다
            p.cancels.add(new PayCancel(text(c, "transactionKey"), minor(c.path("cancelAmount"), p.currency), text(c, "cancelReason"),
                    instant(text(c, "canceledAt"))));
        }
        p.failCode = text(n.path("failure"), "code");
        p.raw = scrub((ObjectNode) n);
        return p;
    }

    /** 저장할 원본에서 비밀 값과 결제 수단 식별자를 지운다 */
    private static byte[] scrub(ObjectNode n) {
        ObjectNode copy = n.deepCopy();
        copy.remove("secret");
        copy.remove("refundReceiveAccount");
        for (String k : new String[] {"virtualAccount", "card", "transfer", "mobilePhone"}) {
            if (copy.get(k) instanceof ObjectNode sub) {
                sub.remove(List.of("accountNumber", "number", "customerMobilePhone", "refundReceiveAccount"));
            }
        }
        try {
            return JSON.writeValueAsBytes(copy);
        } catch (JsonProcessingException e) {
            return null;
        }
    }

    // ---- 일반 결제 ----

    @Override public Payment confirm(ConfirmRequest r) {
        if (r.providerKey().isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("paymentKey", r.providerKey());
        body.put("orderId", r.orderId());
        body.put("amount", new BigDecimal(Currencies.majorString(r.amount(), r.currency())));
        return decode(call("POST", "/v1/payments/confirm", body, r.idempotencyKey()));
    }

    @Override public Payment get(String providerKey) {
        if (providerKey == null || providerKey.isEmpty()) throw new PaymentNotFoundException("empty payment key");
        return decode(call("GET", "/v1/payments/" + segment(providerKey), null, null));
    }

    /** 결제창형 키(test_gsk, live_gsk)로는 토스가 이 조회를 받지 않는다 */
    @Override public Payment getByOrder(String orderId) { return decode(call("GET", "/v1/payments/orders/" + segment(orderId), null, null)); }

    /** 토스를 부르지 않는다. 결제창은 앱이 SDK로 주문 번호 · 금액을 넘겨 연다. 수단을 지정했으면 SDK에 넘길 method 값만 준다 */
    @Override public Checkout prepare(CheckoutRequest r) {
        if (r.method().isEmpty()) return Checkout.empty();
        String m = METHODS.get(r.method());
        if (m == null) throw new UnsupportedMethodException();
        return new Checkout("", "", Map.of("method", m), null);
    }

    @Override public Payment cancel(CancelRequest r) {
        // 0만 "남은 금액 전부"다. 음수를 0처럼 다루면 일부 취소가 전액 취소가 된다
        if (r.amount() < 0) throw new IllegalArgumentException("iap: negative cancel amount");
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("cancelReason", r.reason());
        if (r.amount() > 0) body.put("cancelAmount", new BigDecimal(Currencies.majorString(r.amount(), r.currency())));
        return decode(call("POST", "/v1/payments/" + segment(r.providerKey()) + "/cancel", body, r.idempotencyKey()));
    }

    // ---- 웹훅 ----

    /**
     * PAYMENT_STATUS_CHANGED(본문 data가 결제 객체)와 DEPOSIT_CALLBACK(가상 계좌 입금)을 읽는다. 다른 종류는 kind만 채운다.
     * 이 알림에는 이벤트 ID가 없고 transmission-id는 보낼 때마다 바뀌어, 중복은 본문 해시로 거른다
     */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) {
        if (!webhookKeys.isEmpty()) checkSignature(headers, body);
        JsonNode n;
        String dedup;
        try {
            n = JSON.readTree(body);
            dedup = "sha256:" + HexFormat.of().formatHex(MessageDigest.getInstance("SHA-256").digest(body));
        } catch (IOException | GeneralSecurityException e) {
            throw new BadWebhookException();
        }
        if (n == null || !n.isObject()) throw new BadWebhookException();
        String type = text(n, "eventType"), secret = text(n, "secret"), order = text(n, "orderId");
        if (type.equals("PAYMENT_STATUS_CHANGED")) {
            String key = text(n.path("data"), "paymentKey");
            if (key.isEmpty()) throw new BadWebhookException();
            return new PaymentHint(key, text(n.path("data"), "orderId"), dedup, type, "", "");
        }
        if (type.isEmpty()) {
            if (secret.isEmpty() || order.isEmpty()) throw new BadWebhookException();
            return new PaymentHint("", order, dedup, "DEPOSIT_CALLBACK", secret, "");
        }
        return new PaymentHint("", "", dedup, type, "", "");
    }

    /** HMAC-SHA256(본문 + ":" + transmission-time), 값은 "v1:base64"를 쉼표로 여럿. 시각 차는 5분까지 */
    private void checkSignature(HttpHeaders headers, byte[] body) {
        String sig = headers.getFirst("tosspayments-webhook-signature"), at = headers.getFirst("tosspayments-webhook-transmission-time");
        if (sig == null || at == null) throw new BadSignatureException();
        Instant sent = instant(at);
        if (sent == null) {
            try {
                sent = LocalDateTime.parse(at).toInstant(KST); // 시간대가 없으면 한국 시간
            } catch (DateTimeParseException e) {
                throw new BadSignatureException();
            }
        }
        if (Duration.between(sent, clock.instant()).abs().compareTo(Duration.ofMinutes(5)) > 0) throw new BadSignatureException();
        for (String part : sig.split(",")) {
            String v = part.strip();
            if (!v.startsWith("v1:")) continue;
            byte[] got;
            try {
                got = Base64.getDecoder().decode(v.substring(3));
            } catch (IllegalArgumentException e) {
                continue;
            }
            for (byte[] k : webhookKeys) {
                try {
                    Mac mac = Mac.getInstance("HmacSHA256");
                    mac.init(new SecretKeySpec(k, "HmacSHA256"));
                    mac.update(body);
                    mac.update((":" + at).getBytes(StandardCharsets.UTF_8));
                    if (MessageDigest.isEqual(mac.doFinal(), got)) return;
                } catch (GeneralSecurityException e) {
                    throw new BadSignatureException();
                }
            }
        }
        throw new BadSignatureException();
    }

    // ---- 자동결제(빌링키) ----

    @Override public Map<String, String> billingParams(String customerRef) {
        Map<String, String> m = new LinkedHashMap<>();
        m.put("customerKey", customerRef);
        m.put("method", "CARD");
        return m;
    }

    @Override public BillingKey issueBillingKey(String customerRef, Map<String, String> params) {
        String auth = params.getOrDefault("authKey", "");
        if (!CUSTOMER_KEY.matcher(customerRef).matches() || auth.isEmpty() || auth.length() > 300) throw PaymentException.rejected(400, "INVALID_REQUEST");
        String returned = params.getOrDefault("customerKey", "");
        if (!returned.isEmpty() && !returned.equals(customerRef)) throw PaymentException.rejected(400, "NOT_MATCHES_CUSTOMER_KEY");
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("authKey", auth);
        body.put("customerKey", customerRef);
        byte[] data = call("POST", "/v1/billing/authorizations/issue", body, null);
        JsonNode n;
        try {
            n = JSON.readTree(data);
        } catch (IOException e) {
            throw new PaymentUnknownException("toss billing issue: bad reply");
        }
        String key = n == null ? "" : text(n, "billingKey");
        if (key.isEmpty()) throw new PaymentUnknownException("toss billing issue: bad reply");
        return new BillingKey(key, customerRef, last4(text(n.path("card"), "number")), text(n.path("card"), "issuerCode"));
    }

    /** 마스킹 뒤에 오는 숫자 4자리. 모자라면 "" */
    static String last4(String masked) {
        int i = masked.length();
        while (i > 0 && masked.charAt(i - 1) >= '0' && masked.charAt(i - 1) <= '9') i--;
        String digits = masked.substring(i);
        return digits.length() < 4 ? "" : digits.substring(digits.length() - 4);
    }

    /** 자동결제 승인은 웹훅이 오지 않는다: 결과를 모르면 주문 번호 조회({@link #getByOrder})로 닫는다 */
    @Override public Payment chargeBillingKey(BillingChargeRequest r) {
        if (!r.currency().isEmpty() && !r.currency().equals("KRW")) throw PaymentException.rejected(400, "INVALID_CURRENCY");
        if (r.idempotencyKey().isEmpty()) throw new IllegalArgumentException("iap: billing charge needs an idempotency key");
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("customerKey", r.customerRef());
        body.put("amount", r.amount());
        body.put("orderId", r.orderId());
        body.put("orderName", r.orderName());
        try {
            return decode(call("POST", "/v1/billing/" + segment(r.key()), body, r.idempotencyKey()));
        } catch (PaymentException e) {
            if (PERMANENT_CODES.contains(e.code())) throw new PaymentException(e.status(), e.code(), "", true, true);
            throw e;
        }
    }

    @Override public void deleteBillingKey(String key, String customerRef) {
        try {
            call("DELETE", "/v1/billing/" + segment(key), null, null);
        } catch (PaymentNotFoundException e) {
            // 이미 없다
        } catch (PaymentException e) {
            if (e.status() != 404) throw e; // 코드 이름이 문서마다 달라 상태로 본다
        }
    }
}
