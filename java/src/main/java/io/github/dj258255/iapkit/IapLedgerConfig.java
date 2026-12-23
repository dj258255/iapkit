package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.IapAccounting.FeeInput;
import io.github.dj258255.iapkit.IapAccounting.Rounding;
import io.github.dj258255.iapkit.IapAccounting.StoreFee;
import java.math.BigInteger;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.time.ZonedDateTime;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.function.ToIntFunction;
import org.slf4j.LoggerFactory;

/** {@link IapAccounting}을 풀어 둔 것(Go판 iapLedgerConfig)과 DB를 보지 않는 금액·날짜 계산. 만든 뒤 바뀌지 않는다 */
final class IapLedgerConfig {
    static final int KEEP_YEARS = 10, KEEP_YEARS_MIN = 5;
    static final long MAX_PRICE = 1_000_000_000_000_000L;
    private static final Set<String> FEE_ROUTES = Set.of("apple", "google");

    /** 스토어 하나의 수수료 규칙 */
    record FeeRule(int rateBP, ToIntFunction<FeeInput> rate, boolean onNet, int vatBP) {
        int rateOf(FeeInput in) { return rate != null ? rate.applyAsInt(in) : rateBP; }
    }

    String tz = "UTC";
    ZoneId zone = ZoneOffset.UTC;
    final Map<String, Integer> vat = new TreeMap<>();
    Rounding vatRound = Rounding.DOWN;
    final Map<String, FeeRule> fees = new TreeMap<>();
    String feeSource = ""; // "stores"(fee), "legacy"(feeRate), ""(없음)
    boolean feeOnNetLegacy, feeLegacyIgnored;
    boolean productImmediate = true;
    int keepYears = KEEP_YEARS; // 0 이하면 지우지 않는다

    static IapLedgerConfig defaults() { return new IapLedgerConfig(); }

    /** 설정이 틀리면 IllegalArgumentException(장부를 적지 않는다) */
    static IapLedgerConfig of(IapAccounting a) {
        IapLedgerConfig c = new IapLedgerConfig();
        c.buildFees(a);
        c.tz = a.timezone.isEmpty() ? "UTC" : a.timezone;
        // 오프셋(+09:00)은 받지 않는다(Go의 LoadLocation과 같게 IANA 이름만)
        if (!c.tz.equals("UTC") && !ZoneId.getAvailableZoneIds().contains(c.tz)) {
            throw new IllegalArgumentException("iapkit accounting timezone \"" + a.timezone + "\": unknown time zone (ledger is off)");
        }
        c.zone = c.tz.equals("UTC") ? ZoneOffset.UTC : ZoneId.of(c.tz);
        for (Map.Entry<String, Integer> e : a.vatRates.entrySet()) {
            String country = e.getKey();
            Integer r = e.getValue();
            if (country == null || country.length() != 2 || !country.equals(country.toUpperCase(java.util.Locale.ROOT)) || r == null || r < 0 || r > 10000) {
                throw new IllegalArgumentException("iapkit accounting vat rate \"" + country + "\"=" + r + ": use upper-case alpha-2 country and 0..10000 basis points (ledger is off)");
            }
            c.vat.put(country, r);
        }
        if (a.vatRounding == null) throw new IllegalArgumentException("iapkit accounting vat rounding: unknown (ledger is off)");
        c.vatRound = a.vatRounding;
        switch (a.productRecognition) {
            case "", IapAccounting.RECOGNIZE_IMMEDIATE -> c.productImmediate = true;
            case IapAccounting.RECOGNIZE_DEFERRED -> c.productImmediate = false;
            default -> throw new IllegalArgumentException("iapkit accounting product recognition \"" + a.productRecognition + "\": use immediate or deferred (ledger is off)");
        }
        int k = a.journalKeepYears;
        if (k == 0) c.keepYears = KEEP_YEARS;
        else if (k < 0) c.keepYears = 0;
        else if (k < KEEP_YEARS_MIN) {
            LoggerFactory.getLogger(IapLedgerConfig.class).warn("iapkit accounting: journal keep years {} is below {}, using {}", k, KEEP_YEARS_MIN, KEEP_YEARS_MIN);
            c.keepYears = KEEP_YEARS_MIN;
        } else c.keepYears = k;
        return c;
    }

    /** fee가 하나라도 있으면 그것만 쓰고, 없으면 옛 feeRate·feeOnNet을 두 스토어에 같이 쓴다 */
    private void buildFees(IapAccounting a) {
        if (!a.fees.isEmpty()) {
            for (Map.Entry<String, StoreFee> e : a.fees.entrySet()) {
                String route = e.getKey();
                StoreFee f = e.getValue();
                if (!FEE_ROUTES.contains(route)) throw new IllegalArgumentException("iapkit accounting fees \"" + route + "\": use apple or google (ledger is off)");
                if (f.rateBP() < 0 || f.rateBP() > 10000 || f.vatOnFeeBP() < 0 || f.vatOnFeeBP() > 10000) {
                    throw new IllegalArgumentException("iapkit accounting fees \"" + route + "\": rate " + f.rateBP() + ", vat on fee " + f.vatOnFeeBP()
                            + ": use 0..10000 basis points (ledger is off)");
                }
                if (f.rate() == null && f.rateBP() == 0) continue; // 수수료 없음
                fees.put(route, new FeeRule(f.rateBP(), f.rate(), f.onNet(), f.vatOnFeeBP()));
            }
            feeSource = "stores";
            if (a.feeRate != null || a.feeOnNet) {
                feeLegacyIgnored = true;
                LoggerFactory.getLogger(IapLedgerConfig.class).warn("iapkit accounting: fees is set, so the deprecated feeRate and feeOnNet are ignored");
            }
            return;
        }
        if (a.feeRate != null) {
            for (String route : FEE_ROUTES) fees.put(route, new FeeRule(0, a.feeRate, a.feeOnNet, 0));
            feeSource = "legacy";
            feeOnNetLegacy = a.feeOnNet;
        }
    }

    /** 수수료 규칙이 있는 스토어의 SQL 목록(이름은 FEE_ROUTES로 걸렀다) */
    String feeRoutesSql() {
        List<String> out = new ArrayList<>();
        for (String r : fees.keySet()) out.add("'" + r + "'");
        return String.join(", ", out);
    }

    // ---- 날짜 ----

    /** 그 시각이 든 회계 달의 1일 */
    LocalDate period(Instant t) { return t.atZone(zone).toLocalDate().withDayOfMonth(1); }

    /** 달 m(1일)이 회계 시간대에서 끝나는 순간(다음 달 1일 0시) */
    Instant monthEnd(LocalDate m) { return m.plusMonths(1).withDayOfMonth(1).atStartOfDay(zone).toInstant(); }

    LocalDate civil(Instant t) { return t.atZone(zone).toLocalDate(); }

    /** 보관 기간이 지나 지울 수 있는 달의 경계(이보다 앞선 달을 지운다). 지우지 않으면 null */
    LocalDate purgeBefore(Instant now) {
        if (keepYears <= 0) return null;
        return LocalDate.of(now.atZone(zone).getYear() - keepYears, 1, 1);
    }

    /** 그 달에 같은 날이 없으면 말일로 줄여 n달을 한 번에 더한다(plusMonths의 규칙이 그렇다) */
    static ZonedDateTime addMonthsClamped(ZonedDateTime base, int n) { return base.plusMonths(n); }

    /** 요금제 주기로 계산한 서비스 기간의 끝(Go판 iapCalendarEnd). 애플만 첫 거래의 날로 돌아간다. first는 모르면 null */
    static ZonedDateTime calendarEnd(String route, ZonedDateTime start, ZonedDateTime first, int months) {
        ZonedDateTime end = addMonthsClamped(start, months);
        if (!route.equals("apple") || first == null) return end;
        int d = start.getDayOfMonth();
        int anchor = first.getDayOfMonth();
        if (d != start.toLocalDate().lengthOfMonth() || anchor <= d) return end;
        return end.withDayOfMonth(Math.min(anchor, end.toLocalDate().lengthOfMonth()));
    }

    // ---- 금액 ----

    /** 통화의 최소 단위를 원장 금액 단위(1/1000)로 준다(ISO 4217 소수 자리). 모르는 통화는 2자리 */
    static long currencyUnit(String currency) {
        return switch (currency) {
            case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "UYI", "VND", "VUV", "XAF", "XOF", "XPF" -> 1000;
            case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND" -> 1;
            default -> 10;
        };
    }

    /** num ÷ den을 unit의 배수로 맞춘다(num, den > 0) */
    static long roundUnits(long num, long den, long unit, Rounding mode) {
        long step = Math.multiplyExact(den, unit);
        long q = num / step, r = num % step;
        if (mode == Rounding.HALF_UP && 2 * r >= step) q++;
        return q * unit;
    }

    /** 부가세가 든 가격 p에서 부가세를 뗀다: p × r ÷ (10000 + r) */
    static long vatIncluded(long p, int rateBP, String currency, Rounding mode) {
        if (p <= 0 || rateBP <= 0) return 0;
        return roundUnits(Math.multiplyExact(p, (long) rateBP), 10000L + rateBP, currencyUnit(currency), mode);
    }

    /** 수수료: 기준 금액 × r ÷ 10000을 통화의 최소 단위로 반올림 */
    static long feeAmount(long base, int rateBP, String currency) {
        if (base <= 0 || rateBP <= 0) return 0;
        return roundUnits(Math.multiplyExact(base, (long) rateBP), 10000, currencyUnit(currency), Rounding.HALF_UP);
    }

    /** 누적 인식액 n × through ÷ days를 unit의 배수로 내린다. through가 days 이상이면 n */
    static long recognized(long n, int through, int days, long unit) {
        if (days <= 0 || through >= days) return n;
        if (through <= 0 || n <= 0) return 0;
        return BigInteger.valueOf(n).multiply(BigInteger.valueOf(through))
                .divide(BigInteger.valueOf(days).multiply(BigInteger.valueOf(unit))).longValueExact() * unit;
    }

    // ---- 분개 만들기 ----

    record Built(IapJournal.Entry entry, long vat) {}

    Built purchaseEntry(IapJournal.Row r) {
        long p = r.price();
        long v = 0;
        String memo = "";
        Integer rate = vat.get(r.country());
        if (rate != null && rate > 0 && !r.country().isEmpty()) {
            v = vatIncluded(p, rate, r.currency(), vatRound);
            memo = "vat " + rate + "bp";
        }
        String credit = r.kind().equals("product") && productImmediate ? "revenue" : "deferred_revenue";
        IapJournal.Entry e = new IapJournal.Entry(IapJournal.purchaseKey(r.route(), r.txn()), "purchase");
        e.of(r);
        e.occurredAt = r.purchasedAt();
        e.memo = memo;
        e.lines = List.of(IapJournal.Line.debit("store_receivable", p), IapJournal.Line.credit(credit, p - v), IapJournal.Line.credit("vat_payable", v));
        return new Built(e, v);
    }

    /** 수수료 분개. 그 스토어의 규칙이 없거나 수수료가 0이면 null */
    IapJournal.Entry feeEntry(IapJournal.Row r, long vatAmount) {
        FeeRule rule = fees.get(r.route());
        if (rule == null) return null;
        int rate = rule.rateOf(new FeeInput(r.route(), r.productId(), r.kind(), r.country(), r.currency(), r.price(), r.purchasedAt()));
        if (rate > 10000) rate = 0; // 100%를 넘는 요율은 설정 실수다
        long base = r.price();
        if (rule.onNet()) base -= vatAmount;
        long f = feeAmount(base, rate, r.currency());
        if (f <= 0) return null;
        long fv = feeAmount(f, rule.vatBP(), r.currency());
        String memo = "fee " + rate + "bp";
        if (rule.onNet()) memo += " on net";
        IapJournal.Entry e = new IapJournal.Entry(IapJournal.feeKey(r.route(), r.txn()), "fee");
        e.of(r);
        e.occurredAt = r.purchasedAt();
        e.lines = List.of(IapJournal.Line.debit("store_fee", f), IapJournal.Line.credit("store_receivable", f));
        if (fv > 0) {
            memo += ", vat on fee " + rule.vatBP() + "bp";
            e.lines = List.of(IapJournal.Line.debit("store_fee", f), IapJournal.Line.debit("input_vat", fv), IapJournal.Line.credit("store_receivable", f + fv));
        }
        e.memo = memo;
        return e;
    }

    // ---- 인식 일정(순수 계산) ----

    /** 인식 분개 하나(달 하나). amount가 음수면 차액을 되돌린다 */
    record RecogEntry(LocalDate month, long amount, int through) {}

    record Schedule(int days, List<RecogEntry> entries) {}

    /**
     * 인식할 달과 금액(Go판 iapRecognitionSchedule). n: 전체, posted: 이미 인식한 합, first: 이번에 볼 첫 달(null이면 시작 달),
     * limit: 이 순간까지 끝난 달만(null이면 끝까지)
     */
    Schedule schedule(Instant spanStart, Instant spanEnd, long n, long posted, String currency, LocalDate first, Instant limit) {
        LocalDate start = civil(spanStart), end = civil(spanEnd);
        int days = (int) ChronoUnit.DAYS.between(start, end);
        long unit = currencyUnit(currency);
        LocalDate m = period(spanStart);
        if (first != null && !first.isBefore(m)) m = first;
        long running = posted;
        List<RecogEntry> out = new ArrayList<>();
        for (int i = 0; i < 1200; i++, m = m.plusMonths(1)) {
            if (limit != null && monthEnd(m).isAfter(limit)) break;
            int through = (int) ChronoUnit.DAYS.between(start, m.plusMonths(1));
            long cum = recognized(n, through, days, unit);
            long amt = cum - running;
            if (amt != 0) {
                out.add(new RecogEntry(m, amt, Math.min(Math.max(through, 0), Math.max(days, 0))));
                running = cum;
            }
            if (cum == n) break;
        }
        return new Schedule(days, out);
    }

    /** 건강 점검에 보이는 수수료 설정 */
    Map<String, Object> feeView() {
        Map<String, Object> out = new LinkedHashMap<>();
        fees.forEach((route, f) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("rateBP", f.rate() == null ? f.rateBP() : 0);
            m.put("rateFunc", f.rate() != null);
            m.put("onNet", f.onNet());
            m.put("vatOnFeeBP", f.vatBP());
            out.put(route, m);
        });
        return out;
    }
}
