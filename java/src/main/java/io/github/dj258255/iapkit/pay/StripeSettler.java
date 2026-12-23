package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgHttp.integer;
import static io.github.dj258255.iapkit.pay.PgHttp.query;
import static io.github.dj258255.iapkit.pay.PgHttp.text;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import io.github.dj258255.iapkit.IapSettler;
import java.time.Instant;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * Stripe 잔액 거래(balance transaction)로 보는 정산 내역(Go판 iap/settle.go). 결제(charge, payment), 환불(refund, payment_refund),
 * 분쟁(adjustment 중 dispute에서 온 것)만 준다. 주문 번호는 원 객체의 metadata.order_id에서,
 * 없으면 PaymentIntent로 Checkout Session을 찾아 읽는다
 */
public class StripeSettler implements IapSettler {
    /** 한 번에 받는 정산 줄의 상한 */
    private static final int MAX_LINES = 200_000;

    private final StripePaymentProvider stripe;

    public StripeSettler(StripePaymentProvider stripe) { this.stripe = stripe; }

    @Override public String route() { return stripe.route(); }

    @Override public String env() { return stripe.env().value(); }

    @Override public List<Line> settlements(Instant from, Instant to) {
        List<Line> out = new ArrayList<>();
        Map<String, String> orders = new HashMap<>(); // PaymentIntent → 주문 번호
        String after = "";
        while (true) {
            String path = "/v1/balance_transactions?created%5Bgte%5D=" + from.getEpochSecond() + "&created%5Blt%5D=" + to.getEpochSecond()
                    + "&limit=100&expand%5B%5D=data.source" + (after.isEmpty() ? "" : "&starting_after=" + query(after));
            ObjectNode page = PgHttp.body(stripe.call("/v1/balance_transactions", "GET", path, null, null), "stripe balance transactions");
            JsonNode data = page.path("data");
            for (JsonNode b : data) {
                after = text(b, "id");
                JsonNode source = b.path("source");
                if (source.isTextual()) throw new IllegalStateException("iap: stripe balance transaction source not expanded");
                String kind;
                switch (text(b, "type")) {
                    case "charge", "payment" -> kind = PAYMENT;
                    case "refund", "payment_refund" -> kind = CANCEL;
                    case "adjustment" -> {
                        if (!text(source, "object").equals("dispute")) continue;
                        kind = DISPUTE;
                    }
                    default -> {
                        continue; // payout, stripe_fee 같은 계정 줄
                    }
                }
                String intent = StripePaymentProvider.refId(source.path("payment_intent"));
                String order = text(source.path("metadata"), "order_id");
                if (order.isEmpty() && !intent.isEmpty()) order = orderOfIntent(intent, orders);
                String ref = !intent.isEmpty() ? intent : !text(source, "id").isEmpty() ? text(source, "id") : after;
                long available = integer(b, "available_on");
                // 잔액 거래의 금액은 정산 통화다. 다른 통화로 받은 결제는 원 객체의 금액과 통화가 우리 주문의 것이다
                String netCurrency = text(b, "currency").toUpperCase(Locale.ROOT), currency = netCurrency;
                long amount = Math.abs(integer(b, "amount")), charged = integer(source, "amount");
                if (charged != 0 && !text(source, "currency").isEmpty()) {
                    amount = Math.abs(charged);
                    currency = text(source, "currency").toUpperCase(Locale.ROOT);
                }
                out.add(new Line(kind, order, "", ref, amount, integer(b, "fee"), integer(b, "net"), currency, netCurrency,
                        Instant.ofEpochSecond(integer(b, "created")),
                        available > 0 ? Instant.ofEpochSecond(available) : null));
            }
            if (out.size() > MAX_LINES) throw new IllegalStateException("iap: stripe settlements: too many lines, use a shorter range");
            if (!page.path("has_more").asBoolean(false) || data.isEmpty()) return out;
        }
    }

    /** PaymentIntent를 만든 Checkout Session의 주문 번호 */
    private String orderOfIntent(String intent, Map<String, String> cache) {
        String cached = cache.get(intent);
        if (cached != null) return cached;
        byte[] data = stripe.call("/v1/checkout/sessions?payment_intent=", "GET", "/v1/checkout/sessions?limit=1&payment_intent=" + query(intent), null, null);
        JsonNode session = PgHttp.body(data, "stripe sessions").path("data").path(0);
        String order = text(session.path("metadata"), "order_id");
        if (order.isEmpty()) order = text(session, "client_reference_id");
        cache.put(intent, order);
        return order;
    }
}
