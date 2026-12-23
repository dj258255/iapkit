package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgHttp.query;
import static io.github.dj258255.iapkit.pay.PgHttp.segment;
import static io.github.dj258255.iapkit.pay.PgHttp.text;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import io.github.dj258255.iapkit.store.Env;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.net.http.HttpClient;
import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.util.Base64;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import org.springframework.http.HttpHeaders;

/**
 * PayPal Orders v2(Go판 iap/paypal.go).
 * <ul>
 * <li>결제창을 열 때 주문을 만든다({@link #prepare}). 결제 키는 PayPal 주문 ID다. 앱은 승인 주소(payer-action)로 보낸다</li>
 * <li>결제자가 승인하면 우리가 capture해야 돈이 나간다. 앱이 돌아오지 못해도 웹훅 · 대조가 needsConfirm을 보고 capture한다</li>
 * <li>capture · 환불에는 PayPal-Request-Id(멱등)를 단다</li>
 * <li>웹훅은 PayPal 검증 API(verify-webhook-signature)로 확인한다. 상태는 조회로 확정한다</li>
 * <li>금액은 10진 글자다. KRW는 PayPal이 받지 않는다</li>
 * </ul>
 */
public class PayPalPaymentProvider implements PaymentProvider, Preparer {
    public static final String ROUTE = "paypal";
    private static final int LIMIT = 2 << 20;
    private static final Duration VERIFY_TIMEOUT = Duration.ofSeconds(8);
    /** PayPal이 결제 통화로 받는 것 가운데 우리 통화 표({@link Currencies})와 겹치는 것 */
    private static final Set<String> CURRENCIES = Set.of("USD", "EUR", "GBP", "JPY");
    /** 저장할 원본에서 지울 칸(결제자 이름 · 이메일 · 주소, 결제 수단 상세) */
    private static final Set<String> SCRUB = Set.of("payer", "payment_source", "shipping", "email_address", "phone");

    /**
     * @param sandbox   true면 샌드박스
     * @param returnUrl 승인 화면이 돌아올 주소. {ORDER_ID}는 우리 주문 번호로 바꾼다
     * @param cancelUrl 취소하고 돌아올 주소
     * @param brandName 승인 화면에 보일 이름(선택)
     * @param webhookId 개발자 화면에 등록한 웹훅 ID. 비면 웹훅을 검증하지 않는다(본문을 믿지 않고 조회한다)
     * @param baseUrl   비면 sandbox에 따라 PayPal 주소. 시험이 가짜 서버로 바꾼다
     * @param clock     null이면 시스템 시계
     */
    public record Config(String clientId, String clientSecret, boolean sandbox, String returnUrl, String cancelUrl, String brandName,
                         String webhookId, String baseUrl, Clock clock) {
        public Config {
            clientId = PgHttp.clean(clientId);
            clientSecret = PgHttp.clean(clientSecret);
            returnUrl = returnUrl == null ? "" : returnUrl;
            cancelUrl = cancelUrl == null ? "" : cancelUrl;
            brandName = brandName == null ? "" : brandName;
            webhookId = webhookId == null ? "" : webhookId;
            baseUrl = PgHttp.baseUrl(baseUrl, sandbox ? "https://api-m.sandbox.paypal.com" : "https://api-m.paypal.com");
            clock = clock == null ? Clock.systemUTC() : clock;
        }

        @Override public String toString() { return "PayPalPaymentProvider.Config[baseUrl=" + baseUrl + " sandbox=" + sandbox + "]"; }
    }

    private final Config c;
    private final HttpClient http = PgHttp.client();
    private String token = "";
    private Instant until = Instant.EPOCH;

    public PayPalPaymentProvider(Config config) { this.c = config; }

    @Override public String route() { return ROUTE; }

    @Override public Env env() { return c.sandbox() ? Env.SANDBOX : Env.PRODUCTION; }

    // ---- HTTP ----

    private static Duration within(Instant deadline) {
        if (deadline == null) return PgHttp.TIMEOUT;
        Duration left = Duration.between(Instant.now(), deadline);
        return left.compareTo(PgHttp.TIMEOUT) < 0 ? left : PgHttp.TIMEOUT;
    }

    /** access token. 만료 1분 전에 새로 받는다 */
    private synchronized String auth(boolean force, Instant deadline) {
        if (!force && !token.isEmpty() && c.clock().instant().isBefore(until)) return token;
        Map<String, String> headers = new LinkedHashMap<>();
        headers.put("Authorization", "Basic " + Base64.getEncoder()
                .encodeToString((c.clientId() + ":" + c.clientSecret()).getBytes(StandardCharsets.UTF_8)));
        headers.put("Content-Type", "application/x-www-form-urlencoded");
        PgHttp.Reply res = PgHttp.send(http, "paypal token", "POST", c.baseUrl() + "/v1/oauth2/token", headers,
                "grant_type=client_credentials".getBytes(StandardCharsets.UTF_8), 1 << 16, within(deadline));
        ObjectNode n = res.status() == 200 ? PgHttp.object(res.body()) : null;
        // 키가 틀렸어도 결과 모름으로 둔다(우리 설정 실수라 고칠 때까지 같은 답이다. 실패로 닫지 않는다)
        if (n == null || text(n, "access_token").isEmpty()) throw new PaymentUnknownException("paypal token status " + res.status());
        token = text(n, "access_token");
        until = c.clock().instant().plusSeconds(n.path("expires_in").asLong(0)).minus(Duration.ofMinutes(1));
        return token;
    }

    byte[] call(String what, String method, String path, byte[] body, String requestId) {
        return call(what, method, path, body, requestId, null);
    }

    /** @param deadline 토큰 받기까지 합친 마감. null이면 요청마다 기본 제한만 */
    private byte[] call(String what, String method, String path, byte[] body, String requestId, Instant deadline) {
        what = "paypal " + method + " " + what;
        for (int attempt = 0; ; attempt++) {
            Map<String, String> headers = new LinkedHashMap<>();
            headers.put("Authorization", "Bearer " + auth(attempt > 0, deadline));
            if (body != null) {
                headers.put("Content-Type", "application/json");
                headers.put("Prefer", "return=representation");
            }
            if (requestId != null && !requestId.isEmpty() && method.equals("POST")) headers.put("PayPal-Request-Id", requestId);
            PgHttp.Reply res = PgHttp.send(http, what, method, c.baseUrl() + path, headers, body, LIMIT, within(deadline));
            int status = res.status();
            if (status == 401 && attempt == 0) continue; // 토큰이 끝났다: 새로 받아 한 번 더(401은 처리 전에 거절된 것이다)
            if (res.ok()) return res.body();
            ObjectNode n = PgHttp.object(res.body());
            String code = "";
            if (n != null) {
                String issue = text(n.path("details").path(0), "issue");
                code = PgHttp.code(issue.isEmpty() ? text(n, "name") : issue);
            }
            if (status == 404) throw new PaymentNotFoundException("paypal " + code);
            if (res.redirect() || status >= 500 || status == 429 || status == 409 || status == 401 || status == 403) {
                // 5xx · 시간 초과면 capture가 일어났을 수 있다(PayPal 문서). 같은 Request-Id로 다시 부르거나 조회한다
                throw new PaymentUnknownException(what + " " + status + " " + code);
            }
            throw PaymentException.rejected(status, code);
        }
    }

    // ---- 결제 ----

    @Override public Checkout prepare(CheckoutRequest r) {
        if (c.returnUrl().isEmpty() || c.cancelUrl().isEmpty()) throw new IllegalStateException("iap: paypal returnUrl and cancelUrl required");
        String currency = r.currency().toUpperCase(Locale.ROOT);
        if (!CURRENCIES.contains(currency)) throw new IllegalArgumentException("iap: paypal does not take this currency");
        String value = Currencies.majorString(r.amount(), currency);
        Map<String, Object> exp = new LinkedHashMap<>();
        exp.put("user_action", "PAY_NOW");
        exp.put("shipping_preference", "NO_SHIPPING");
        exp.put("return_url", c.returnUrl().replace("{ORDER_ID}", query(r.orderId())));
        exp.put("cancel_url", c.cancelUrl().replace("{ORDER_ID}", query(r.orderId())));
        if (!c.brandName().isEmpty()) exp.put("brand_name", c.brandName());
        if (r.method() != null && !r.method().isEmpty()) {
            if (!r.method().equals(CheckoutRequest.CARD)) throw new UnsupportedMethodException();
            exp.put("landing_page", "GUEST_CHECKOUT"); // PayPal 계정 없이 카드로
        }
        String name = r.orderName() == null || r.orderName().isEmpty() ? r.productId() : r.orderName();
        Map<String, Object> unit = new LinkedHashMap<>();
        unit.put("reference_id", r.orderId());
        unit.put("custom_id", r.orderId());
        unit.put("description", truncate(name == null ? "" : name, 127));
        unit.put("amount", Map.of("currency_code", currency, "value", value));
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("intent", "CAPTURE");
        body.put("purchase_units", List.of(unit));
        body.put("payment_source", Map.of("paypal", Map.of("experience_context", exp)));
        byte[] data = call("/v2/checkout/orders", "POST", "/v2/checkout/orders", PgHttp.json(body), "checkout:" + r.orderId());
        ObjectNode out = PgHttp.body(data, "paypal order reply");
        String id = text(out, "id");
        if (id.isEmpty()) throw new PaymentUnknownException("paypal order reply");
        String url = "";
        for (JsonNode l : out.path("links")) {
            String rel = text(l, "rel");
            if (rel.equals("payer-action") || (rel.equals("approve") && url.isEmpty())) url = text(l, "href");
        }
        if (url.isEmpty()) throw new PaymentUnknownException("paypal order without approve link");
        return new Checkout(id, url, null, null);
    }

    /** UTF-8 max바이트까지 자른다(Go판과 같은 길이). 글자 중간은 자르지 않는다 */
    private static String truncate(String s, int max) {
        int bytes = 0, i = 0;
        while (i < s.length()) {
            int cp = s.codePointAt(i);
            bytes += cp < 0x80 ? 1 : cp < 0x800 ? 2 : cp < 0x10000 ? 3 : 4;
            if (bytes > max) break;
            i += Character.charCount(cp);
        }
        return s.substring(0, i);
    }

    /** 결제자가 승인한 주문을 capture한다. 승인 전이면 capture하지 않고 지금 상태(대기)를 준다 */
    @Override public Payment confirm(ConfirmRequest r) {
        if (r.providerKey() == null || r.providerKey().isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Payment cur = get(r.providerKey());
        if (!cur.providerState.equals("APPROVED")) return cur;
        byte[] data;
        try {
            data = call("/v2/checkout/orders/{id}/capture", "POST", "/v2/checkout/orders/" + segment(r.providerKey()) + "/capture",
                    PgHttp.json(Map.of()), r.idempotencyKey());
        } catch (PaymentException e) {
            if (e.code().equals("ORDER_ALREADY_CAPTURED")) return get(r.providerKey());
            throw e;
        }
        return decode(data);
    }

    /** PayPal 주문 ID로 조회한다. "capture:&lt;ID&gt;"를 주면 그 capture의 주문을 찾아 조회한다(환불 · 분쟁 웹훅) */
    @Override public Payment get(String providerKey) {
        if (providerKey == null || providerKey.isEmpty()) throw new PaymentNotFoundException("empty payment key");
        String key = providerKey;
        if (key.startsWith("capture:")) {
            byte[] data = call("/v2/payments/captures/{id}", "GET", "/v2/payments/captures/" + segment(key.substring("capture:".length())), null, null);
            ObjectNode n = PgHttp.object(data);
            key = n == null ? "" : text(n.path("supplementary_data").path("related_ids"), "order_id");
            if (key.isEmpty()) throw new PaymentNotFoundException("paypal capture without order");
        }
        return decode(call("/v2/checkout/orders/{id}", "GET", "/v2/checkout/orders/" + segment(key), null, null));
    }

    /** capture를 환불한다(금액 0이면 남은 전액) */
    @Override public Payment cancel(CancelRequest r) {
        if (r.amount() < 0) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Payment cur = get(r.providerKey());
        ObjectNode order = PgHttp.object(cur.raw);
        String capture = order == null ? "" : text(order.path("purchase_units").path(0).path("payments").path("captures").path(0), "id");
        if (capture.isEmpty()) throw PaymentException.rejected(400, "NOT_CAPTURED");
        Map<String, Object> body = new LinkedHashMap<>();
        if (r.amount() > 0) body.put("amount", Map.of("currency_code", cur.currency, "value", Currencies.majorString(r.amount(), cur.currency)));
        if (r.reason() != null && !r.reason().isEmpty()) body.put("note_to_payer", truncate(r.reason(), 255));
        try {
            call("/v2/payments/captures/{id}/refund", "POST", "/v2/payments/captures/" + segment(capture) + "/refund", PgHttp.json(body),
                    r.idempotencyKey());
        } catch (PaymentException e) {
            if (!e.code().equals("CAPTURE_FULLY_REFUNDED")) throw e;
        }
        return get(r.providerKey());
    }

    Payment decode(byte[] data) {
        ObjectNode n = PgHttp.body(data, "paypal order");
        JsonNode units = n.path("purchase_units");
        if (units.size() != 1) throw new IllegalStateException("iap: paypal order does not have one purchase unit");
        JsonNode unit = units.get(0);
        String status = text(n, "status");
        Payment p = new Payment();
        p.route = ROUTE;
        p.providerKey = text(n, "id");
        p.orderId = text(unit, "custom_id").isEmpty() ? text(unit, "reference_id") : text(unit, "custom_id");
        p.providerState = status;
        p.currency = text(unit.path("amount"), "currency_code").toUpperCase(Locale.ROOT);
        p.raw = PgHttp.scrub(n, SCRUB);
        p.amount = Currencies.minorFrom(text(unit.path("amount"), "value"), p.currency);
        p.balance = p.amount;
        p.country = text(n.path("payer").path("address"), "country_code").toUpperCase(Locale.ROOT);
        for (Iterator<String> it = n.path("payment_source").fieldNames(); it.hasNext(); ) p.method = it.next(); // paypal, card, venmo…
        switch (status) {
            case "CREATED", "SAVED", "PAYER_ACTION_REQUIRED" -> p.state = PayState.PENDING;
            case "APPROVED" -> {
                p.state = PayState.PENDING;
                p.needsConfirm = true;
            }
            case "VOIDED" -> p.state = PayState.EXPIRED;
            case "COMPLETED" -> {
                JsonNode capture = unit.path("payments").path("captures").path(0);
                if (capture.isMissingNode()) throw new IllegalStateException("iap: paypal completed order without capture");
                String captured = text(capture, "status");
                p.providerState = "COMPLETED/" + captured;
                switch (captured) {
                    case "COMPLETED", "PARTIALLY_REFUNDED", "REFUNDED" -> p.state = PayState.PAID;
                    case "PENDING" -> p.state = PayState.PENDING; // 입금 전(eCheck, 검토). capture는 끝났으니 다시 부르지 않는다
                    case "DECLINED", "FAILED" -> {
                        p.state = PayState.FAILED;
                        p.failCode = text(capture.path("status_details"), "reason");
                    }
                    default -> throw new IllegalStateException("iap: paypal unknown capture status");
                }
                p.approvedAt = PgHttp.instant(text(capture, "create_time"));
            }
            default -> throw new IllegalStateException("iap: paypal unknown order status");
        }
        if (p.state != PayState.PAID) return p;
        for (JsonNode r : unit.path("payments").path("refunds")) {
            if (!text(r, "status").equals("COMPLETED")) continue;
            long amount = Currencies.minorFrom(text(r.path("amount"), "value"), p.currency);
            p.cancels.add(new PayCancel(text(r, "id"), amount, text(r, "note_to_payer"), PgHttp.instant(text(r, "create_time"))));
            p.balance -= amount;
        }
        if (p.balance <= 0) {
            p.balance = 0;
            p.state = PayState.CANCELED;
        } else if (p.balance < p.amount) {
            p.state = PayState.PARTIAL_CANCELED;
        }
        return p;
    }

    // ---- 웹훅 ----

    /** PayPal 검증 API로 서명을 확인하고(webhookId가 있을 때) 이벤트가 가리키는 주문을 꺼낸다 */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) {
        if (!c.webhookId().isEmpty()) verify(headers, body);
        ObjectNode ev = PgHttp.object(body);
        if (ev == null || text(ev, "id").isEmpty()) throw new BadWebhookException();
        JsonNode res = ev.path("resource");
        String type = text(ev, "resource_type"), key = "", order = "";
        String disputed = text(res.path("disputed_transactions").path(0), "seller_transaction_id");
        if (type.equals("checkout-order")) {
            key = text(res, "id");
        } else if (type.equals("capture")) {
            key = text(res.path("supplementary_data").path("related_ids"), "order_id");
            order = text(res, "custom_id");
            if (key.isEmpty()) key = "capture:" + text(res, "id");
        } else if (type.equals("refund")) {
            for (JsonNode l : res.path("links")) {
                if (!text(l, "rel").equals("up")) continue;
                String href = text(l, "href");
                int i = href.lastIndexOf("/captures/");
                if (i >= 0) key = "capture:" + href.substring(i + "/captures/".length());
            }
        } else if (!disputed.isEmpty()) {
            key = "capture:" + disputed;
        }
        return new PaymentHint(key, order, text(ev, "id"), text(ev, "event_type"), "", "");
    }

    private void verify(HttpHeaders headers, byte[] body) {
        Map<String, String> req = new LinkedHashMap<>();
        req.put("auth_algo", header(headers, "PAYPAL-AUTH-ALGO"));
        req.put("cert_url", header(headers, "PAYPAL-CERT-URL"));
        req.put("transmission_id", header(headers, "PAYPAL-TRANSMISSION-ID"));
        req.put("transmission_sig", header(headers, "PAYPAL-TRANSMISSION-SIG"));
        req.put("transmission_time", header(headers, "PAYPAL-TRANSMISSION-TIME"));
        req.put("webhook_id", c.webhookId());
        if (req.get("transmission_id").isEmpty() || req.get("transmission_sig").isEmpty() || !valid(body)) throw new BadSignatureException();
        // 본문은 트리로 풀었다 다시 쓰지 않고 글자를 옮긴다
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        byte[] head = PgHttp.json(req);
        out.write(head, 0, head.length - 1);
        out.writeBytes(",\"webhook_event\":".getBytes(StandardCharsets.UTF_8));
        out.writeBytes(compact(body));
        out.write('}');
        ObjectNode reply;
        try {
            reply = PgHttp.object(call("/v1/notifications/verify-webhook-signature", "POST", "/v1/notifications/verify-webhook-signature",
                    out.toByteArray(), null, Instant.now().plus(VERIFY_TIMEOUT)));
        } catch (RuntimeException e) {
            // 확인하지 못했다: 401로 답해 PayPal이 다시 보내게 한다
            throw new BadSignatureException();
        }
        if (reply == null || !text(reply, "verification_status").equals("SUCCESS")) throw new BadSignatureException();
    }

    private static String header(HttpHeaders headers, String name) {
        String v = headers.getFirst(name);
        return v == null ? "" : v;
    }

    private static boolean valid(byte[] body) {
        try {
            return !PgHttp.JSON.readTree(body).isMissingNode();
        } catch (IOException e) {
            return false;
        }
    }

    /**
     * Go판 json.Marshal이 json.RawMessage를 쓸 때와 같은 바이트: 글자 밖의 공백을 지우고 &lt; &gt; &amp; U+2028 U+2029를 \\u로 바꾼다.
     * body는 올바른 JSON이어야 한다
     */
    static byte[] compact(byte[] body) {
        ByteArrayOutputStream out = new ByteArrayOutputStream(body.length);
        boolean inString = false, escaped = false;
        for (int i = 0; i < body.length; i++) {
            byte b = body[i];
            if (b == '<' || b == '>' || b == '&') {
                out.writeBytes(String.format(Locale.ROOT, "\\u%04x", (int) b).getBytes(StandardCharsets.UTF_8));
                escaped = false;
                continue;
            }
            if (b == (byte) 0xE2 && i + 2 < body.length && body[i + 1] == (byte) 0x80 && (body[i + 2] & 0xFE) == 0xA8) {
                out.writeBytes(((body[i + 2] & 1) == 0 ? "\\u2028" : "\\u2029").getBytes(StandardCharsets.UTF_8));
                i += 2;
                escaped = false;
                continue;
            }
            if (inString) {
                if (escaped) escaped = false;
                else if (b == '\\') escaped = true;
                else if (b == '"') inString = false;
            } else if (b == '"') {
                inString = true;
            } else if (b == ' ' || b == '\t' || b == '\r' || b == '\n') {
                continue;
            }
            out.write(b);
        }
        return out.toByteArray();
    }
}
