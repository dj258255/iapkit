package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgHttp.text;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import io.github.dj258255.iapkit.IapSettler;
import java.time.Duration;
import java.time.Instant;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;

/**
 * PayPal 거래 검색으로 보는 정산 내역(Go판 iap/settle.go). 한 번에 31일까지라 나눠 부른다. 주문 번호는 custom_field(우리가 custom_id로
 * 넣었다)에서 읽고, 없으면(환불 줄) 같은 응답의 원 거래(paypal_reference_id)에서 이어받는다. 이벤트 코드로
 * 결제 · 환불 · 분쟁만 고른다({@link #kind})
 */
public class PayPalSettler implements IapSettler {
    private static final int MAX_LINES = 200_000;
    private static final DateTimeFormatter SECONDS = DateTimeFormatter.ofPattern("yyyy-MM-dd'T'HH:mm:ss'Z'", Locale.ROOT).withZone(ZoneOffset.UTC);

    private final PayPalPaymentProvider paypal;

    public PayPalSettler(PayPalPaymentProvider paypal) { this.paypal = paypal; }

    @Override public String route() { return paypal.route(); }

    @Override public String env() { return paypal.env().value(); }

    /** 부호 있는 금액. 빈 값이면 0 */
    private record Money(long minor, boolean negative) {
        static Money of(JsonNode n) {
            String v = text(n, "value").strip();
            if (v.isEmpty()) return new Money(0, false);
            boolean negative = v.startsWith("-");
            return new Money(Currencies.minorFrom(negative ? v.substring(1) : v, text(n, "currency_code")), negative);
        }
    }

    @Override public List<Line> settlements(Instant from, Instant to) {
        List<Line> out = new ArrayList<>();
        Map<String, String> orderOf = new HashMap<>(); // 거래 번호 → 주문 번호
        for (Instant start = from; start.isBefore(to); ) {
            Instant end = start.plus(Duration.ofDays(31));
            if (end.isAfter(to)) end = to;
            for (int page = 1; ; page++) {
                String path = "/v1/reporting/transactions?start_date=" + PgHttp.query(SECONDS.format(start))
                        + "&end_date=" + PgHttp.query(SECONDS.format(end.minusSeconds(1))) + "&fields=transaction_info&page_size=500&page=" + page;
                ObjectNode res = PgHttp.body(paypal.call("/v1/reporting/transactions", "GET", path, null, null), "paypal transactions");
                for (JsonNode d : res.path("transaction_details")) {
                    Line line = line(d.path("transaction_info"), orderOf);
                    if (line != null) out.add(line);
                }
                if (out.size() > MAX_LINES) throw new IllegalStateException("iap: paypal settlements: too many lines, use a shorter range");
                if (page >= res.path("total_pages").asInt(0)) break;
            }
            start = end;
        }
        return out;
    }

    /**
     * 거래 이벤트 코드의 종류. 출금(T04) · 환전(T02) · 계정 보류(T15) · 조정처럼 주문과 상관없는 줄은 null이다.
     * 코드표(2026-12-23 확인): developer.paypal.com/docs/transaction-search/transaction-event-codes
     */
    private static String kind(String code, Money amount) {
        return switch (code) {
            case "T1106", "T1107", "T1120" -> amount.negative() ? CANCEL : null; // 결제 되돌림, 환불, 승인 거래의 환불
            case "T1201", "T1202", "T1205" -> DISPUTE; // 차지백, 차지백 되돌림, 차지백 보전
            // 받은 결제. 음수는 우리가 보낸 결제다
            default -> code.startsWith("T00") && !amount.negative() && amount.minor() > 0 ? PAYMENT : null;
        };
    }

    private static Line line(JsonNode i, Map<String, String> orderOf) {
        Money amount = Money.of(i.path("transaction_amount"));
        Money charged = Money.of(i.path("fee_amount"));
        // PayPal은 뗀 수수료를 음수로 적는다(우리는 +). 양수면 돌려받은 수수료다(우리는 −)
        long fee = charged.negative() ? charged.minor() : -charged.minor();
        String code = text(i, "transaction_event_code");
        String kind = kind(code, amount);
        if (kind == null) return null;
        String id = text(i, "transaction_id"), ref = text(i, "paypal_reference_id");
        String order = text(i, "custom_field");
        if (order.isEmpty()) order = text(i, "invoice_id");
        if (order.isEmpty()) order = orderOf.getOrDefault(ref, "");
        if (!order.isEmpty()) orderOf.put(id, order);
        long net = (amount.negative() ? -amount.minor() : amount.minor()) - fee; // 잔액이 바뀐 만큼
        return new Line(kind, order, "", ref.isEmpty() ? id : ref, amount.minor(), fee, net,
                text(i.path("transaction_amount"), "currency_code"), "", PgHttp.instant(text(i, "transaction_initiation_date")), null);
    }
}
