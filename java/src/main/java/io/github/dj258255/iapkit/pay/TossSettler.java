package io.github.dj258255.iapkit.pay;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.IapSettler;
import java.io.IOException;
import java.time.Instant;
import java.time.LocalDate;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;

/**
 * 토스 정산 내역(Go판 iap/settle.go의 Toss.Settlements). GET /v1/settlements를 정산 매출일(soldDate)로 묻는다.
 * 호출 제한 시간(65초)과 응답 크기 제한은 {@link TossPaymentProvider}의 HTTP 호출을 그대로 쓴다.
 * 취소 건 금액의 부호는 확인하지 못해 절댓값으로 받고 종류로 방향을 정한다.
 */
public class TossSettler implements IapSettler {
    /** 한 번에 받는 정산 줄의 상한(넘으면 오류. 기간을 줄여 다시 부른다) */
    static final int MAX_LINES = 200_000;
    private static final int PAGE = 5000;
    private static final ZoneOffset KST = ZoneOffset.ofHours(9);

    private final TossPaymentProvider toss;

    public TossSettler(TossPaymentProvider toss) { this.toss = toss; }

    @Override public String route() { return TossPaymentProvider.ROUTE; }

    @Override public String env() { return toss.env().value(); }

    /** 날짜는 한국 시간이다: [from, to)를 날짜로 바꿔 끝 날짜까지 받는다 */
    @Override public List<Line> settlements(Instant from, Instant to) throws IOException {
        LocalDate start = LocalDate.ofInstant(from, KST), end = LocalDate.ofInstant(to.minusNanos(1), KST);
        List<Line> out = new ArrayList<>();
        for (int page = 1; ; page++) {
            byte[] data = toss.call("GET", "/v1/settlements?dateType=soldDate&endDate=" + end + "&page=" + page + "&size=" + PAGE + "&startDate=" + start,
                    null, null);
            JsonNode rows = PgSupport.JSON.readTree(data);
            if (rows == null || !rows.isArray() && !rows.isNull()) throw new IOException("iap: toss settlements: not a list");
            try {
                for (JsonNode r : rows) out.add(line(r));
            } catch (PgSupport.Mismatch e) {
                throw new IOException("iap: toss settlements: " + e.getMessage());
            }
            if (out.size() > MAX_LINES) throw new IOException("iap: toss settlements: more than " + MAX_LINES + " lines, use a shorter range");
            if (rows.size() < PAGE) return out;
        }
    }

    /** 그 통화의 최소 단위로 바꾼 금액. 부호는 그대로 둔다 */
    private static long minor(JsonNode n, String name, String currency) {
        JsonNode v = PgSupport.field(n, name);
        if (v == null) return 0;
        if (!v.isNumber()) throw new PgSupport.Mismatch(name);
        try {
            long m = Currencies.minorFrom(v.decimalValue().abs().toPlainString(), currency);
            return v.decimalValue().signum() < 0 ? -m : m;
        } catch (IllegalArgumentException e) {
            throw new PgSupport.Mismatch(name);
        }
    }

    private static Line line(JsonNode r) {
        if (!r.isObject()) throw new PgSupport.Mismatch("row");
        String currency = PgSupport.str(r, "currency");
        currency = currency.isEmpty() ? "KRW" : currency.toUpperCase(Locale.ROOT);
        long amount = Math.abs(minor(r, "amount", currency));
        long net = Math.abs(minor(r, "payOutAmount", currency));
        long fee = minor(r, "supplyAmount", currency) + minor(r, "vat", currency) + minor(r, "interestFee", currency);
        String kind = PAYMENT, at = PgSupport.str(r, "approvedAt");
        JsonNode cancel = PgSupport.field(r, "cancel");
        if (cancel != null) {
            if (!cancel.isObject()) throw new PgSupport.Mismatch("cancel");
            kind = CANCEL;
            at = PgSupport.str(cancel, "canceledAt");
            net = -net;
        }
        return new Line(kind, PgSupport.str(r, "orderId"), PgSupport.str(r, "paymentKey"), PgSupport.str(r, "transactionKey"), amount, fee, net,
                currency, "", instant(at), payout(PgSupport.str(r, "paidOutDate")));
    }

    private static Instant instant(String s) {
        try {
            return OffsetDateTime.parse(s).toInstant();
        } catch (DateTimeParseException e) {
            return null;
        }
    }

    private static Instant payout(String s) {
        try {
            return LocalDate.parse(s).atStartOfDay().toInstant(KST);
        } catch (DateTimeParseException e) {
            return null;
        }
    }
}
