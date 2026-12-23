package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgHttp.child;
import static io.github.dj258255.iapkit.pay.PgHttp.integer;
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
import java.util.HexFormat;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.stream.Collectors;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.springframework.http.HttpHeaders;

/**
 * Stripe Checkout(Go판 iap/stripe.go).
 * <ul>
 * <li>결제창을 열 때 Checkout Session을 만든다({@link #prepare}). 결제 키는 세션 ID(cs_…)다</li>
 * <li>결제는 Stripe 결제창 안에서 끝난다. 서버의 승인은 세션 조회다(payment_status=paid면 결제됨)</li>
 * <li>환불은 PaymentIntent로 한다(Idempotency-Key)</li>
 * <li>웹훅 서명은 Stripe-Signature t=…,v1=…(HMAC-SHA256, "t.본문"). 상태는 조회로 확정한다</li>
 * <li>금액은 최소 단위 정수다. 3자리 통화(KWD, BHD)는 끝자리가 0이어야 한다(Stripe 규칙)</li>
 * </ul>
 */
public class StripePaymentProvider implements PaymentProvider, Preparer, SubscriptionProvider {
    public static final String ROUTE = "stripe";
    private static final int LIMIT = 2 << 20;
    /** Stripe 세션 기한은 만든 때부터 30분~24시간이다 */
    private static final Duration MIN_SESSION = Duration.ofMinutes(31);
    private static final String EXPAND = "?expand%5B%5D=payment_intent&expand%5B%5D=payment_intent.latest_charge"
            + "&expand%5B%5D=payment_intent.latest_charge.refunds";
    /** 저장할 원본에서 지울 칸(구매자 연락처 · 주소, 카드 정보, 클라이언트 시크릿) */
    private static final Set<String> SCRUB = Set.of("customer_details", "customer_email", "billing_details", "receipt_email",
            "shipping_details", "client_secret", "payment_method_details", "shipping");

    /**
     * @param secretKey      sk_test_… · sk_live_… 또는 제한 키 rk_…
     * @param successUrl     결제창이 돌아올 주소. {ORDER_ID}는 주문 번호로, {CHECKOUT_SESSION_ID}는 Stripe가 세션 ID로 바꾼다
     * @param cancelUrl      취소하고 돌아올 주소
     * @param webhookSecrets 엔드포인트 서명 시크릿(whsec_…). 바꾸는 동안 둘까지. 비면 서명을 보지 않는다(본문을 믿지 않고 조회한다)
     * @param apiVersion     Stripe-Version 헤더(비면 계정 기본)
     * @param baseUrl        비면 https://api.stripe.com. 시험이 가짜 서버로 바꾼다
     * @param clock          null이면 시스템 시계
     */
    public record Config(String secretKey, String successUrl, String cancelUrl, List<String> webhookSecrets, String apiVersion,
                         String baseUrl, Clock clock) {
        public Config {
            secretKey = PgHttp.clean(secretKey);
            successUrl = successUrl == null ? "" : successUrl;
            cancelUrl = cancelUrl == null ? "" : cancelUrl;
            webhookSecrets = webhookSecrets == null ? List.of() : webhookSecrets.stream().filter(s -> s != null && !s.isBlank())
                    .map(String::strip).collect(Collectors.toUnmodifiableList());
            apiVersion = apiVersion == null ? "" : apiVersion;
            baseUrl = PgHttp.baseUrl(baseUrl, "https://api.stripe.com");
            clock = clock == null ? Clock.systemUTC() : clock;
        }

        @Override public String toString() { return "StripePaymentProvider.Config[baseUrl=" + baseUrl + "]"; }
    }

    private final Config c;
    private final HttpClient http = PgHttp.client();

    public StripePaymentProvider(Config config) { this.c = config; }

    @Override public String route() { return ROUTE; }

    @Override public Env env() { return c.secretKey().contains("_test_") ? Env.SANDBOX : Env.PRODUCTION; }

    // ---- HTTP ----

    /** @param what 오류 문구에 쓸 이름. 키가 든 경로를 넣지 않는다 */
    byte[] call(String what, String method, String path, Map<String, String> form, String idempotencyKey) {
        what = "stripe " + method + " " + what;
        Map<String, String> headers = new LinkedHashMap<>();
        headers.put("Authorization", "Bearer " + c.secretKey());
        byte[] body = null;
        if (form != null) {
            headers.put("Content-Type", "application/x-www-form-urlencoded");
            body = form.entrySet().stream().map(e -> query(e.getKey()) + "=" + query(e.getValue())).collect(Collectors.joining("&"))
                    .getBytes(StandardCharsets.UTF_8);
        }
        if (!c.apiVersion().isEmpty()) headers.put("Stripe-Version", c.apiVersion());
        if (idempotencyKey != null && !idempotencyKey.isEmpty() && method.equals("POST")) {
            if (idempotencyKey.length() > 255) throw new IllegalArgumentException("iap: idempotency key longer than 255");
            headers.put("Idempotency-Key", idempotencyKey);
        }
        PgHttp.Reply res = PgHttp.send(http, what, method, c.baseUrl() + path, headers, body, LIMIT, PgHttp.TIMEOUT);
        if (res.ok()) return res.body();
        ObjectNode n = PgHttp.object(res.body());
        JsonNode error = n == null ? PgHttp.JSON.missingNode() : n.path("error");
        String errorCode = text(error, "code");
        String code = PgHttp.code(errorCode.isEmpty() ? text(error, "type") : errorCode);
        int status = res.status();
        if (status == 404 || errorCode.equals("resource_missing")) throw new PaymentNotFoundException("stripe " + code);
        if (res.redirect() || status >= 500 || status == 429 || status == 409 || status == 401 || status == 403
                || res.headers().firstValue("Stripe-Should-Retry").orElse("").equals("true")) {
            // 결과를 모른다(같은 멱등 키로 다시 부르거나 조회한다). 키 · 권한 오류는 우리 설정 실수라 실패로 닫지 않는다
            throw new PaymentUnknownException(what + " " + status + " " + code);
        }
        String decline = PgHttp.code(text(error, "decline_code"));
        throw PaymentException.rejected(status, decline.isEmpty() ? code : code + ":" + decline);
    }

    // ---- 결제 ----

    /** Checkout Session을 만든다. 같은 주문은 같은 멱등 키를 쓴다 */
    @Override public Checkout prepare(CheckoutRequest r) {
        if (c.successUrl().isEmpty() || c.cancelUrl().isEmpty()) throw new IllegalStateException("iap: stripe successUrl and cancelUrl required");
        Map<String, String> f = new LinkedHashMap<>();
        f.put("client_reference_id", r.orderId());
        f.put("metadata[order_id]", r.orderId());
        switch (r.period() == null ? "" : r.period()) {
            case "" -> {
                f.put("mode", "payment");
                f.put("payment_intent_data[metadata][order_id]", r.orderId());
            }
            case "month", "year" -> {
                // 구독: Stripe가 주기마다 청구한다. 구독에도 주문 번호를 남겨 웹훅 · 조회에서 우리 주문으로 잇는다
                String plan = r.planId() == null ? "" : r.planId();
                f.put("mode", "subscription");
                f.put("subscription_data[metadata][order_id]", r.orderId());
                f.put("metadata[plan_id]", plan);
                f.put("subscription_data[metadata][plan_id]", plan);
                f.put("line_items[0][price_data][recurring][interval]", r.period());
            }
            default -> throw new IllegalArgumentException("iap: stripe unknown period");
        }
        f.put("line_items[0][quantity]", "1");
        f.put("line_items[0][price_data][currency]", r.currency().toLowerCase(Locale.ROOT));
        f.put("line_items[0][price_data][unit_amount]", Long.toString(r.amount()));
        String name = r.orderName() == null || r.orderName().isEmpty() ? r.productId() : r.orderName();
        f.put("line_items[0][price_data][product_data][name]", name == null ? "" : name);
        f.put("success_url", c.successUrl().replace("{ORDER_ID}", query(r.orderId())));
        f.put("cancel_url", c.cancelUrl().replace("{ORDER_ID}", query(r.orderId())));
        if (r.method() != null && !r.method().isEmpty()) {
            if (!r.method().equals(CheckoutRequest.CARD)) throw new UnsupportedMethodException();
            f.put("payment_method_types[0]", "card");
        }
        Instant min = c.clock().instant().plus(MIN_SESSION);
        Instant expires = r.expiresAt() == null || r.expiresAt().isBefore(min) ? min : r.expiresAt();
        f.put("expires_at", Long.toString(expires.getEpochSecond()));
        byte[] data = call("/v1/checkout/sessions", "POST", "/v1/checkout/sessions", f, "checkout:" + r.orderId());
        ObjectNode out = PgHttp.body(data, "stripe session reply");
        String id = text(out, "id"), url = text(out, "url");
        if (id.isEmpty() || url.isEmpty()) throw new PaymentUnknownException("stripe session reply");
        long at = integer(out, "expires_at");
        return new Checkout(id, url, null, at > 0 ? Instant.ofEpochSecond(at) : null);
    }

    /** 세션을 조회한다(Stripe Checkout은 결제창이 결제를 끝낸다) */
    @Override public Payment confirm(ConfirmRequest r) {
        if (r.providerKey() == null || !r.providerKey().startsWith("cs_")) throw PaymentException.rejected(400, "INVALID_REQUEST");
        return get(r.providerKey());
    }

    /** 세션 ID(cs_…)로 조회한다. PaymentIntent ID(pi_…)를 주면 그 결제의 세션을 찾는다(웹훅의 charge · refund 이벤트) */
    @Override public Payment get(String providerKey) {
        if (providerKey == null || providerKey.isEmpty()) throw new PaymentNotFoundException("empty payment key");
        String key = providerKey;
        if (key.startsWith("pi_")) {
            byte[] data = call("/v1/checkout/sessions?payment_intent=", "GET", "/v1/checkout/sessions?limit=1&payment_intent=" + query(key), null, null);
            JsonNode first = PgHttp.body(data, "stripe session list").path("data").path(0);
            if (first.isMissingNode()) throw new PaymentNotFoundException("stripe no session for payment intent");
            key = text(first, "id");
            if (key.isEmpty()) throw new PaymentUnknownException("stripe session list body");
        }
        byte[] data = call("/v1/checkout/sessions/{id}", "GET", "/v1/checkout/sessions/" + segment(key) + EXPAND, null, null);
        Payment p = decode(data);
        // 펼친 환불 목록은 최근 10건뿐이다. 더 있으면 전부 읽어 다시 센다
        JsonNode charge = PgHttp.body(data, "stripe session").path("payment_intent").path("latest_charge");
        if (!p.cancels.isEmpty() && charge.path("refunds").path("has_more").asBoolean(false)) {
            p.cancels.clear();
            p.balance = p.amount;
            p.state = PayState.PAID;
            applyRefunds(p, refundsOf(text(charge, "id")));
        }
        return p;
    }

    /** PaymentIntent를 환불한다(금액 0이면 남은 전액). 사유는 metadata에 둔다(Stripe reason은 정해진 세 값뿐이다) */
    @Override public Payment cancel(CancelRequest r) {
        if (r.amount() < 0) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Payment cur = get(r.providerKey());
        ObjectNode session = PgHttp.object(cur.raw);
        String intent = session == null ? "" : text(session.path("payment_intent"), "id");
        if (intent.isEmpty()) throw PaymentException.rejected(400, "NOT_PAID");
        Map<String, String> f = new LinkedHashMap<>();
        f.put("payment_intent", intent);
        if (r.amount() > 0) f.put("amount", Long.toString(r.amount()));
        f.put("metadata[order_id]", cur.orderId);
        if (r.reason() != null && !r.reason().isEmpty()) f.put("metadata[reason]", r.reason());
        try {
            call("/v1/refunds", "POST", "/v1/refunds", f, r.idempotencyKey());
        } catch (PaymentException e) {
            if (!e.code().equals("charge_already_refunded")) throw e;
        }
        return get(r.providerKey());
    }

    Payment decode(byte[] data) {
        ObjectNode n = PgHttp.body(data, "stripe session");
        String status = text(n, "status"), paymentStatus = text(n, "payment_status");
        Payment p = new Payment();
        p.route = ROUTE;
        p.providerKey = text(n, "id");
        p.orderId = text(n, "client_reference_id");
        p.amount = integer(n, "amount_total");
        p.currency = text(n, "currency").toUpperCase(Locale.ROOT);
        p.providerState = status + "/" + paymentStatus;
        p.raw = PgHttp.scrub(n, SCRUB);
        if (text(n, "mode").equals("subscription")) {
            p.subscriptionId = refId(n.path("subscription"));
            p.invoiceId = refId(n.path("invoice"));
            p.planId = text(n.path("metadata"), "plan_id");
        }
        p.country = text(n.path("customer_details").path("address"), "country").toUpperCase(Locale.ROOT);
        if (status.equals("complete") && paymentStatus.equals("paid")) p.state = PayState.PAID;
        else if (status.equals("expired")) p.state = PayState.EXPIRED;
        else if (status.equals("open") || status.equals("complete")) p.state = PayState.PENDING; // complete + unpaid: 지연 결제 수단이 처리 중이다
        else throw new IllegalStateException("iap: stripe unknown session status");
        p.balance = p.amount;
        JsonNode intent = child(n, "payment_intent");
        if (intent == null) return p;
        p.method = intent.path("payment_method_types").path(0).asText("");
        p.failCode = text(intent.path("last_payment_error"), "code");
        JsonNode charge = child(intent, "latest_charge");
        if (charge == null || p.state != PayState.PAID) return p;
        p.approvedAt = Instant.ofEpochSecond(integer(charge, "created"));
        JsonNode refunds = child(charge, "refunds");
        applyRefunds(p, refunds == null ? List.of() : refunds.path("data"));
        return p;
    }

    /** charge의 환불 전부 */
    private List<JsonNode> refundsOf(String charge) {
        List<JsonNode> all = new ArrayList<>();
        while (true) {
            String after = all.isEmpty() ? "" : "&starting_after=" + query(text(all.get(all.size() - 1), "id"));
            ObjectNode page = PgHttp.body(call("/v1/refunds?charge=", "GET", "/v1/refunds?limit=100&charge=" + query(charge) + after, null, null), "stripe refunds");
            page.path("data").forEach(all::add);
            if (!page.path("has_more").asBoolean(false) || page.path("data").isEmpty()) return all;
        }
    }

    /** 끝난 환불을 취소 기록으로 얹고 남은 금액과 상태를 정한다 */
    private static void applyRefunds(Payment p, Iterable<JsonNode> refunds) {
        for (JsonNode r : refunds) {
            if (!text(r, "status").equals("succeeded")) continue; // 처리 중 · 실패한 환불은 세지 않는다
            long amount = integer(r, "amount");
            p.cancels.add(new PayCancel(text(r, "id"), amount, text(r.path("metadata"), "reason"), Instant.ofEpochSecond(integer(r, "created"))));
            p.balance -= amount;
        }
        if (p.balance <= 0) {
            p.balance = 0;
            p.state = PayState.CANCELED;
        } else if (p.balance < p.amount) {
            p.state = PayState.PARTIAL_CANCELED;
        }
    }

    /** ID 글자이거나 펼친 객체({"id": …})인 칸에서 ID를 꺼낸다 */
    static String refId(JsonNode n) { return n.isTextual() ? n.asText() : text(n, "id"); }

    // ---- 공급자 구독 ----

    /** 구독과 최근 인보이스를 읽는다. 2025-03-31(basil) 앞뒤 모양을 둘 다 읽는다 */
    @Override public ProviderSubscription getSubscription(String id) {
        requireSubscription(id);
        return decodeSubscription(call("/v1/subscriptions/{id}", "GET", "/v1/subscriptions/" + segment(id) + "?expand%5B%5D=latest_invoice", null, null));
    }

    /** 기간 끝 해지 예약을 걸거나 푼다(cancel_at_period_end). 바로 끊지 않는다 */
    @Override public ProviderSubscription setAutoRenew(String id, boolean on) {
        requireSubscription(id);
        Map<String, String> f = new LinkedHashMap<>();
        f.put("cancel_at_period_end", Boolean.toString(!on));
        f.put("expand[]", "latest_invoice");
        return decodeSubscription(call("/v1/subscriptions/{id}", "POST", "/v1/subscriptions/" + segment(id), f, null));
    }

    private static void requireSubscription(String id) {
        if (id == null || !id.startsWith("sub_")) throw new PaymentNotFoundException("stripe not a subscription id");
    }

    private static ProviderSubscription decodeSubscription(byte[] data) {
        ObjectNode n = PgHttp.body(data, "stripe subscription");
        ProviderSubscription s = new ProviderSubscription();
        s.id = text(n, "id");
        if (s.id.isEmpty()) throw new PaymentUnknownException("stripe subscription body");
        s.orderId = text(n.path("metadata"), "order_id");
        s.status = text(n, "status");
        // 기간 끝은 구독(옛 모양)이나 구독 항목(basil)에 있다
        long end = integer(n, "current_period_end");
        for (JsonNode item : n.path("items").path("data")) end = Math.max(end, integer(item, "current_period_end"));
        if (end > 0) s.periodEnd = Instant.ofEpochSecond(end);
        switch (s.status) {
            case "active", "trialing" -> s.access = true;
            case "past_due" -> s.retrying = true;
            case "canceled", "unpaid", "incomplete_expired" -> s.ended = true;
            case "incomplete", "paused" -> { } // 첫 결제 전이거나 멈춤. 이용하지 않고 끝나지도 않았다
            default -> throw new IllegalStateException("iap: stripe unknown subscription status");
        }
        // 기간 끝 해지 예약: cancel_at_period_end(옛 모양) 또는 cancel_at(2025-05-28부터 함께 쓰인다)
        s.autoRenew = !s.ended && !n.path("cancel_at_period_end").asBoolean(false) && !n.hasNonNull("cancel_at");
        JsonNode inv = n.path("latest_invoice");
        if (!text(inv, "id").isEmpty()) {
            long paidAt = integer(inv.path("status_transitions"), "paid_at");
            s.invoice = new ProviderInvoice(text(inv, "id"), text(inv, "status").equals("paid"), integer(inv, "amount_paid"),
                    text(inv, "currency").toUpperCase(Locale.ROOT), paidAt > 0 ? Instant.ofEpochSecond(paidAt) : null);
        }
        return s;
    }

    // ---- 웹훅 ----

    /** Stripe-Signature를 보고 이벤트가 가리키는 세션(또는 PaymentIntent, 구독)을 꺼낸다 */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) {
        if (!c.webhookSecrets().isEmpty()) checkSignature(headers.getFirst("Stripe-Signature"), body);
        ObjectNode ev = PgHttp.object(body);
        if (ev == null || text(ev, "id").isEmpty()) throw new BadWebhookException();
        JsonNode o = ev.path("data").path("object");
        String key = "", order = "", subscription = "";
        switch (text(o, "object")) {
            case "checkout.session" -> {
                key = text(o, "id");
                order = text(o, "client_reference_id");
            }
            case "subscription" -> subscription = text(o, "id");
            case "invoice" -> {
                subscription = refId(o.path("subscription")); // 옛 모양
                if (subscription.isEmpty()) subscription = refId(o.path("parent").path("subscription_details").path("subscription")); // basil
            }
            case "payment_intent" -> key = text(o, "id");
            case "charge", "refund", "dispute" -> key = text(o, "payment_intent");
            default -> { }
        }
        return new PaymentHint(key, order, text(ev, "id"), text(ev, "type"), "", subscription);
    }

    /** HMAC-SHA256("t.본문"), v1=hex를 여럿 받는다. 시각 차는 5분까지 */
    private void checkSignature(String header, byte[] body) {
        String ts = "";
        List<byte[]> sigs = new ArrayList<>();
        for (String part : (header == null ? "" : header).split(",")) {
            String[] kv = part.strip().split("=", 2);
            if (kv.length < 2) continue;
            if (kv[0].equals("t")) ts = kv[1];
            if (kv[0].equals("v1")) {
                try {
                    sigs.add(HexFormat.of().parseHex(kv[1]));
                } catch (IllegalArgumentException e) {
                    // 읽을 수 없는 서명은 건너뛴다
                }
            }
        }
        if (sigs.isEmpty()) throw new BadSignatureException();
        try {
            Instant sent = Instant.ofEpochSecond(Long.parseLong(ts));
            if (Duration.between(sent, c.clock().instant()).abs().compareTo(Duration.ofMinutes(5)) > 0) throw new BadSignatureException();
        } catch (NumberFormatException | DateTimeException | ArithmeticException e) {
            throw new BadSignatureException();
        }
        for (String secret : c.webhookSecrets()) {
            try {
                Mac mac = Mac.getInstance("HmacSHA256");
                mac.init(new SecretKeySpec(secret.getBytes(StandardCharsets.UTF_8), "HmacSHA256"));
                mac.update((ts + ".").getBytes(StandardCharsets.UTF_8));
                byte[] want = mac.doFinal(body);
                for (byte[] got : sigs) {
                    if (MessageDigest.isEqual(want, got)) return;
                }
            } catch (GeneralSecurityException e) {
                throw new BadSignatureException();
            }
        }
        throw new BadSignatureException();
    }
}
