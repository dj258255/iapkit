package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgSupport.orEmpty;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.store.Env;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Instant;
import java.time.LocalDate;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.time.format.DateTimeFormatterBuilder;
import java.time.format.DateTimeParseException;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import org.springframework.http.HttpHeaders;

/**
 * 나이스페이먼츠 Start API(v1 REST) 서버 승인 모델(Go판 iap/nicepay.go).
 * <ul>
 *   <li>결제창(AUTHNICE.requestPay)이 인증을 마치면 tid·authToken·signature가 온다. 앱은 tid를 providerKey로, authToken·signature를
 *       params로 넘긴다. 서버가 서명을 확인하고 POST /v1/payments/{tid}로 승인한다</li>
 *   <li>성공은 HTTP 상태가 아니라 resultCode "0000"으로 본다</li>
 *   <li>멱등 키가 없다. 결과를 모르면 tid(또는 주문 번호)로 조회한다. 취소는 요청마다 고유한 orderId를 붙인다</li>
 *   <li>웹훅 본문의 signature를 확인한다. 답은 200 text/html "OK"여야 한다</li>
 *   <li>원화만 받는다</li>
 * </ul>
 * 비밀 키, 결제 키(tid), 응답 본문은 예외 문구에 싣지 않는다.
 */
public class NicePayPaymentProvider implements PaymentProvider, Preparer, OrderLookup, WebhookAcker {
    public static final String ROUTE = "nicepay";

    /**
     * @param clientKey 클라이언트 키(결제창 clientId)
     * @param returnUrl 결제창 인증 결과가 POST될 주소
     * @param baseUrl   비면 sandbox면 https://sandbox-api.nicepay.co.kr, 아니면 https://api.nicepay.co.kr. 시험이 가짜 서버로 바꾼다
     */
    public record Config(String clientKey, String secretKey, boolean sandbox, String returnUrl, String baseUrl) {
        public Config {
            clientKey = orEmpty(clientKey).strip();
            secretKey = orEmpty(secretKey).strip();
            returnUrl = orEmpty(returnUrl);
            baseUrl = PgSupport.base(orEmpty(baseUrl), sandbox ? "https://sandbox-api.nicepay.co.kr" : "https://api.nicepay.co.kr");
        }

        @Override public String toString() { return "Config[sandbox=" + sandbox + "]"; }
    }

    private static final Map<String, String> METHODS = Map.of(CheckoutRequest.CARD, "card", CheckoutRequest.TRANSFER, "bank",
            CheckoutRequest.VIRTUAL_ACCOUNT, "vbank", CheckoutRequest.MOBILE, "cellphone");
    private static final Map<String, PayState> STATES = Map.of("paid", PayState.PAID, "failed", PayState.FAILED, "cancelled", PayState.CANCELED,
            "partialCancelled", PayState.PARTIAL_CANCELED, "expired", PayState.EXPIRED);
    private static final Set<String> SECRET_KEYS = Set.of("buyerName", "buyerTel", "buyerEmail", "cardNum", "vbankNumber", "vbankHolder",
            "mallUserId", "signature");
    private static final ZoneOffset KST = ZoneOffset.ofHours(9);
    private static final DateTimeFormatter EDI_DATE = DateTimeFormatter.ofPattern("yyyy-MM-dd'T'HH:mm:ssXXX", Locale.ROOT);
    /** "2021-03-15T15:43:16.000+0900"(쌍점 없는 시간대) */
    private static final DateTimeFormatter NICE_TIME = new DateTimeFormatterBuilder().append(DateTimeFormatter.ISO_LOCAL_DATE_TIME)
            .appendOffset("+HHMM", "+0000").toFormatter(Locale.ROOT);

    private final Config config;
    private final String authorization;
    private final Clock clock;
    private final HttpClient http = PgSupport.client();

    public NicePayPaymentProvider(Config config) { this(config, Clock.systemDefaultZone()); }

    /** @param clock ediDate는 이 시계의 시간대로 쓴다 */
    public NicePayPaymentProvider(Config config, Clock clock) {
        this.config = config;
        this.clock = clock;
        this.authorization = "Basic " + Base64.getEncoder().encodeToString(
                (config.clientKey() + ":" + config.secretKey()).getBytes(StandardCharsets.UTF_8));
    }

    @Override public String route() { return ROUTE; }

    @Override public Env env() { return config.sandbox() ? Env.SANDBOX : Env.PRODUCTION; }

    @Override public Ack webhookAck() { return new Ack("text/html;charset=utf-8", "OK"); }

    /** 나이스를 부르지 않는다. 결제창 SDK에 넘길 값을 준다(결제 키 tid는 인증 뒤에 생긴다) */
    @Override public Checkout prepare(CheckoutRequest r) {
        if (!r.currency().equalsIgnoreCase("KRW")) throw new IllegalArgumentException("iap: nicepay takes KRW only");
        Map<String, String> params = new LinkedHashMap<>();
        params.put("clientId", config.clientKey());
        params.put("orderId", r.orderId());
        params.put("amount", Long.toString(r.amount()));
        params.put("goodsName", r.orderName());
        params.put("returnUrl", config.returnUrl());
        if (!r.method().isEmpty()) {
            String m = METHODS.get(r.method());
            if (m == null) throw new UnsupportedMethodException();
            params.put("method", m);
        }
        return new Checkout("", "", params, null);
    }

    /** sha256(부분들을 이어 붙인 것)의 16진수 */
    static String hash(String... parts) { return PgSupport.sha256Hex(String.join("", parts)); }

    private String ediDate() { return OffsetDateTime.now(clock).format(EDI_DATE); }

    /** 인증 결과를 확인하고 승인한다. params에 authToken이 없으면(대조가 다시 부름) 승인을 다시 걸지 않고 조회만 한다 */
    @Override public Payment confirm(ConfirmRequest r) {
        String tid = r.providerKey();
        if (tid.isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Map<String, String> params = r.params() == null ? Map.of() : r.params();
        String token = params.getOrDefault("authToken", "");
        if (token.isEmpty()) return get(tid);
        String code = params.getOrDefault("authResultCode", "");
        if (!code.isEmpty() && !code.equals("0000")) throw PaymentException.rejected(400, PgSupport.code("AUTH_" + code));
        // 결제창이 준 서명: sha256(authToken + clientId + amount + SecretKey). 금액은 우리 주문 금액으로 계산한다(바뀐 금액이면 틀린다)
        String amount = Long.toString(r.amount());
        String want = hash(token, config.clientKey(), amount, config.secretKey());
        if (!PgSupport.same(want, params.getOrDefault("signature", "").toLowerCase(Locale.ROOT))) {
            throw PaymentException.rejected(400, "BAD_AUTH_SIGNATURE");
        }
        String edi = ediDate();
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("amount", r.amount());
        body.put("ediDate", edi);
        body.put("signData", hash(tid, amount, edi, config.secretKey()));
        return decode(call("POST", "/v1/payments/" + PgSupport.segment(tid), "/v1/payments/{tid}", body));
    }

    @Override public Payment get(String providerKey) {
        return decode(call("GET", "/v1/payments/" + PgSupport.segment(providerKey), "/v1/payments/{tid}", null));
    }

    /** 주문 번호로 찾는다. 나이스는 주문 날짜(KST)가 필요해 오늘과 어제를 본다(대조는 24시간 안에 끝난다) */
    @Override public Payment getByOrder(String orderId) {
        LocalDate today = LocalDate.ofInstant(clock.instant(), KST);
        String last = "";
        for (LocalDate d : new LocalDate[] {today, today.minusDays(1)}) {
            try {
                return decode(call("GET", "/v1/payments/find/" + PgSupport.segment(orderId) + "?orderDate=" + d.format(DateTimeFormatter.BASIC_ISO_DATE),
                        "/v1/payments/find/{orderId}", null));
            } catch (PaymentException e) {
                if (!e.isFinal()) throw e;
                last = " " + e.code();
            } catch (PaymentNotFoundException e) {
                // 다음 날짜를 본다
            }
        }
        throw new PaymentNotFoundException("nicepay order" + last);
    }

    /** 취소 요청마다 고유한 orderId(멱등 키에서 만든다)를 붙인다. 같은 취소를 다시 보내면 나이스가 받지 않아 지금 상태를 준다 */
    @Override public Payment cancel(CancelRequest r) {
        if (r.amount() < 0) throw PaymentException.rejected(400, "INVALID_REQUEST");
        String reason = r.reason() == null || r.reason().isEmpty() ? "취소" : r.reason();
        // 100바이트 한도. 글자 중간을 자르지 않는다
        while (reason.getBytes(StandardCharsets.UTF_8).length > 100) reason = reason.substring(0, reason.offsetByCodePoints(reason.length(), -1));
        String edi = ediDate();
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("reason", reason);
        body.put("orderId", "c" + hash(orEmpty(r.idempotencyKey())).substring(0, 40));
        body.put("ediDate", edi);
        body.put("signData", hash(r.providerKey(), edi, config.secretKey()));
        if (r.amount() > 0) body.put("cancelAmt", r.amount());
        byte[] data;
        try {
            data = call("POST", "/v1/payments/" + PgSupport.segment(r.providerKey()) + "/cancel", "/v1/payments/{tid}/cancel", body);
        } catch (PaymentException e) {
            if (e.isFinal()) {
                // 이미 처리한 취소(같은 orderId)일 수 있다: 다 취소됐거나 키트가 모르는 취소가 있으면 지금 상태를 준다.
                // 전에 반영한 부분 취소만 있으면 이번 취소는 거절된 것이다
                try {
                    Payment now = get(r.providerKey());
                    if (now.state == PayState.CANCELED || r.alreadyApplied(now)) return now;
                } catch (RuntimeException ignored) {
                    // 처음 거절을 올린다
                }
            }
            throw e;
        }
        return decode(data);
    }

    private byte[] call(String method, String path, String logPath, Map<String, Object> body) {
        String what = "nicepay " + method + " " + logPath;
        HttpRequest.Builder req = HttpRequest.newBuilder(URI.create(config.baseUrl() + path)).header("Authorization", authorization);
        if (body == null) {
            req.method(method, HttpRequest.BodyPublishers.noBody());
        } else {
            req.header("Content-Type", "application/json;charset=utf-8").method(method, HttpRequest.BodyPublishers.ofByteArray(PgSupport.json(body)));
        }
        PgSupport.Reply res = PgSupport.send(http, req.build(), PgSupport.TIMEOUT, false, what);
        int status = res.status();
        if (status >= 500 || status == 429 || status == 401 || status == 403) throw new PaymentUnknownException(what + " " + status);
        JsonNode head = PgSupport.object(res.body());
        String code = head == null ? "" : head.path("resultCode").asText("");
        if (code.isEmpty()) throw new PaymentUnknownException(what + ": reply without resultCode (http " + status + ")");
        if (!code.equals("0000")) {
            if (status == 404) throw new PaymentNotFoundException("nicepay " + PgSupport.code(code));
            throw PaymentException.rejected(status, PgSupport.code(code));
        }
        return res.body();
    }

    private static Instant time(String s) {
        if (s.isEmpty() || s.equals("0")) return null;
        for (DateTimeFormatter f : new DateTimeFormatter[] {NICE_TIME, DateTimeFormatter.ISO_OFFSET_DATE_TIME}) {
            try {
                return OffsetDateTime.parse(s, f).toInstant();
            } catch (DateTimeParseException ignored) {
                // 다음 모양
            }
        }
        return null;
    }

    Payment decode(byte[] raw) {
        JsonNode n = PgSupport.object(raw);
        if (n == null) throw new IllegalStateException("iap: nicepay payment");
        try {
            String status = PgSupport.str(n, "status"), method = PgSupport.str(n, "payMethod");
            PayState state = STATES.get(status);
            if (status.equals("ready")) state = method.equals("vbank") ? PayState.WAITING_DEPOSIT : PayState.PENDING;
            // 모르는 상태는 조용히 지급하지 않는다
            if (state == null) throw new IllegalStateException("iap: nicepay unknown status");
            Payment p = new Payment();
            p.route = ROUTE;
            p.providerKey = PgSupport.str(n, "tid");
            p.orderId = PgSupport.str(n, "orderId");
            p.state = state;
            p.providerState = status;
            p.method = method;
            Long amount = PgSupport.integer(n, "amount"), balance = PgSupport.integer(n, "balanceAmt");
            p.amount = amount == null ? 0 : amount;
            p.balance = balance == null ? p.amount : balance;
            String currency = PgSupport.str(n, "currency").toUpperCase(Locale.ROOT);
            p.currency = currency.isEmpty() ? "KRW" : currency;
            p.approvedAt = time(PgSupport.str(n, "paidAt"));
            JsonNode vbank = PgSupport.field(n, "vbank");
            if (vbank != null) p.depositDue = time(PgSupport.str(vbank, "vbankExpDate"));
            JsonNode cancels = PgSupport.field(n, "cancels");
            if (cancels != null) {
                if (!cancels.isArray()) throw new PgSupport.Mismatch("cancels");
                for (JsonNode c : cancels) {
                    Long a = PgSupport.integer(c, "amount");
                    p.cancels.add(new PayCancel(PgSupport.str(c, "tid"), a == null ? 0 : a, PgSupport.str(c, "reason"), time(PgSupport.str(c, "cancelledAt"))));
                }
            }
            if (state == PayState.FAILED) p.failCode = PgSupport.str(n, "resultCode");
            p.raw = PgSupport.scrub(raw, SECRET_KEYS);
            return p;
        } catch (PgSupport.Mismatch e) {
            throw new IllegalStateException("iap: nicepay payment");
        }
    }

    /** 본문의 signature(sha256(tid + amount + ediDate + SecretKey))를 확인한다. 나이스는 이벤트 ID가 없어 본문 해시로 거른다 */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) {
        JsonNode n = PgSupport.object(body);
        if (n == null) throw new BadWebhookException();
        String tid, order, status, signature, edi;
        long amount;
        try {
            tid = PgSupport.str(n, "tid");
            order = PgSupport.str(n, "orderId");
            status = PgSupport.str(n, "status");
            signature = PgSupport.str(n, "signature");
            edi = PgSupport.str(n, "ediDate");
            Long a = PgSupport.integer(n, "amount");
            amount = a == null ? 0 : a;
        } catch (PgSupport.Mismatch e) {
            throw new BadWebhookException();
        }
        if (tid.isEmpty()) throw new BadWebhookException();
        String want = hash(tid, Long.toString(amount), edi, config.secretKey());
        if (!PgSupport.same(want, signature.toLowerCase(Locale.ROOT))) throw new BadSignatureException();
        return new PaymentHint(tid, order, PgSupport.bodyDedup(body), status, "", "");
    }
}
