package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.IapAccounting.StoreFee;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.time.ZonedDateTime;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

/** DB 없는 장부 계산(Go판 journal_test.go의 금액·시간대·날짜, ledger_fees_test.go의 스토어별 수수료) */
class LedgerMathTest {
    private static IapAccounting.Builder acc() { return IapAccounting.builder(); }

    private static IapAccounting.Builder kr() { return acc().vatRate("KR", 1000); }

    private static IapJournal.Row row(String route, String kind, String country, String currency, long price) {
        return new IapJournal.Row(1, route, "t", "ledger.item", kind, "paid", country, currency, price, Instant.now(), null);
    }

    private static Map<String, Long> lines(IapJournal.Entry e) {
        Map<String, Long> out = new LinkedHashMap<>();
        long d = 0, c = 0;
        for (IapJournal.Line l : e.lines) {
            if (l.debit() != 0 || l.credit() != 0) out.merge(l.account(), l.debit() - l.credit(), Long::sum);
            d += l.debit();
            c += l.credit();
        }
        assertEquals(d, c);
        return out;
    }

    private record Case(String name, IapAccounting.Builder acc, IapJournal.Row row, Map<String, Long> want, long fee) {}

    @Test
    void entryAmounts() {
        List<Case> cases = List.of(
                new Case("설정 없음, 상품", acc(), row("apple", "product", "KR", "KRW", 4_900_000),
                        Map.of("store_receivable", 4_900_000L, "revenue", -4_900_000L), 0),
                new Case("설정 없음, 구독은 선수수익", acc(), row("apple", "subscription", "KR", "KRW", 9_900_000),
                        Map.of("store_receivable", 9_900_000L, "deferred_revenue", -9_900_000L), 0),
                new Case("부가세, 상품", kr(), row("apple", "product", "KR", "KRW", 4_900_000),
                        Map.of("store_receivable", 4_900_000L, "revenue", -4_455_000L, "vat_payable", -445_000L), 0),
                new Case("부가세, 구독", kr(), row("apple", "subscription", "KR", "KRW", 11_000_000),
                        Map.of("store_receivable", 11_000_000L, "deferred_revenue", -10_000_000L, "vat_payable", -1_000_000L), 0),
                new Case("부가세 반올림", kr().vatRounding(IapAccounting.Rounding.HALF_UP), row("apple", "product", "KR", "KRW", 5_000_000),
                        Map.of("store_receivable", 5_000_000L, "revenue", -4_545_000L, "vat_payable", -455_000L), 0),
                new Case("부가세 없는 나라", kr(), row("apple", "product", "US", "USD", 2_990),
                        Map.of("store_receivable", 2_990L, "revenue", -2_990L), 0),
                new Case("나라 모름", kr(), row("apple", "product", "", "KRW", 1_000_000),
                        Map.of("store_receivable", 1_000_000L, "revenue", -1_000_000L), 0),
                new Case("수수료(소비자가)", kr().feeRate(in -> 3000), row("apple", "product", "KR", "KRW", 4_900_000),
                        Map.of("store_receivable", 4_900_000L, "revenue", -4_455_000L, "vat_payable", -445_000L), 1_470_000),
                new Case("수수료(부가세 뺀 금액)", kr().feeRate(in -> 3000).feeOnNet(true), row("apple", "product", "KR", "KRW", 4_900_000),
                        Map.of("store_receivable", 4_900_000L, "revenue", -4_455_000L, "vat_payable", -445_000L), 1_337_000),
                new Case("수수료, 센트 통화", acc().feeRate(in -> 3000), row("apple", "subscription", "US", "USD", 2_990),
                        Map.of("store_receivable", 2_990L, "deferred_revenue", -2_990L), 900),
                new Case("수수료율 0", acc().feeRate(in -> 0), row("apple", "product", "", "KRW", 1_000_000),
                        Map.of("store_receivable", 1_000_000L, "revenue", -1_000_000L), 0),
                new Case("상품도 선수수익으로", acc().productRecognition(IapAccounting.RECOGNIZE_DEFERRED), row("apple", "product", "", "KRW", 1_000_000),
                        Map.of("store_receivable", 1_000_000L, "deferred_revenue", -1_000_000L), 0));
        for (Case c : cases) {
            IapLedgerConfig cfg = IapLedgerConfig.of(c.acc().build());
            IapLedgerConfig.Built b = cfg.purchaseEntry(c.row());
            Map<String, Long> got = lines(b.entry());
            assertEquals(c.want(), got, c.name());
            assertEquals(b.vat(), -got.getOrDefault("vat_payable", 0L), c.name());
            IapJournal.Entry fee = cfg.feeEntry(c.row(), b.vat());
            if (c.fee() == 0) assertNull(fee, c.name());
            else assertEquals(Map.of("store_fee", c.fee(), "store_receivable", -c.fee()), lines(fee), c.name());
        }
    }

    @Test
    void storeFees() {
        record Fee(String name, IapAccounting.Builder acc, IapJournal.Row row, Map<String, Long> want) {}
        var apple = row("apple", "product", "KR", "KRW", 11_000_000);
        var google = row("google", "product", "KR", "KRW", 11_000_000);
        var apple10 = row("apple", "product", "KR", "KRW", 10_000_000);
        List<Fee> cases = List.of(
                new Fee("애플: 부가세 뺀 금액, 수수료 부가세", kr().fee("apple", new StoreFee(3000, null, true, 1000)), apple,
                        Map.of("store_fee", 3_000_000L, "input_vat", 300_000L, "store_receivable", -3_300_000L)),
                new Fee("구글: 부가세 뺀 금액", kr().fee("google", new StoreFee(1500, null, true, 0)), google,
                        Map.of("store_fee", 1_500_000L, "store_receivable", -1_500_000L)),
                new Fee("설정 없는 스토어", kr().fee("google", StoreFee.of(1500)), apple, null),
                new Fee("소비자가 전체에", kr().fee("apple", new StoreFee(3000, null, false, 1000)), apple,
                        Map.of("store_fee", 3_300_000L, "input_vat", 330_000L, "store_receivable", -3_630_000L)),
                new Fee("수수료 부가세 반올림", acc().fee("apple", new StoreFee(3000, null, false, 1000)), row("apple", "product", "KR", "KRW", 3_350_000),
                        Map.of("store_fee", 1_005_000L, "input_vat", 101_000L, "store_receivable", -1_106_000L)),
                new Fee("센트 통화", acc().fee("apple", new StoreFee(3000, null, false, 1000)), row("apple", "product", "KR", "USD", 2_990),
                        Map.of("store_fee", 900L, "input_vat", 90L, "store_receivable", -990L)),
                new Fee("rate 함수가 rateBP보다 먼저", acc().fee("apple", new StoreFee(3000, in -> 1500, false, 0)), apple10,
                        Map.of("store_fee", 1_500_000L, "store_receivable", -1_500_000L)),
                new Fee("rate 함수가 0", acc().fee("apple", new StoreFee(3000, in -> 0, false, 0)), apple10, null),
                new Fee("요율 0", acc().fee("apple", new StoreFee(0, null, false, 1000)), apple10, null),
                new Fee("옛 설정(애플)", kr().feeRate(in -> 3000).feeOnNet(true), apple,
                        Map.of("store_fee", 3_000_000L, "store_receivable", -3_000_000L)),
                new Fee("옛 설정(구글)", kr().feeRate(in -> 3000), google, Map.of("store_fee", 3_300_000L, "store_receivable", -3_300_000L)),
                new Fee("둘 다(애플은 새 설정)", kr().feeRate(in -> 5000).fee("apple", new StoreFee(3000, null, true, 1000)), apple,
                        Map.of("store_fee", 3_000_000L, "input_vat", 300_000L, "store_receivable", -3_300_000L)),
                new Fee("둘 다(구글은 옛 설정을 보지 않음)", kr().feeRate(in -> 5000).fee("apple", StoreFee.of(3000)), google, null));
        for (Fee c : cases) {
            IapLedgerConfig cfg = IapLedgerConfig.of(c.acc().build());
            IapJournal.Entry fee = cfg.feeEntry(c.row(), cfg.purchaseEntry(c.row()).vat());
            if (c.want() == null) assertNull(fee, c.name());
            else assertEquals(c.want(), lines(fee), c.name());
        }
        IapLedgerConfig both = IapLedgerConfig.of(acc().feeRate(in -> 1).fee("apple", StoreFee.of(1)).build());
        assertTrue(both.feeLegacyIgnored);
        assertEquals("stores", both.feeSource);
        IapLedgerConfig legacy = IapLedgerConfig.of(acc().feeRate(in -> 1).feeOnNet(true).build());
        assertEquals("legacy", legacy.feeSource);
        assertEquals(2, legacy.fees.size());
        assertTrue(!legacy.feeLegacyIgnored && legacy.feeOnNetLegacy);
        for (IapAccounting.Builder bad : List.of(acc().fee("amazon", StoreFee.of(3000)), acc().fee("Apple", StoreFee.of(3000)),
                acc().fee("apple", StoreFee.of(-1)), acc().fee("apple", StoreFee.of(10001)), acc().fee("google", new StoreFee(1500, null, false, 20000)))) {
            assertThrows(IllegalArgumentException.class, () -> IapLedgerConfig.of(bad.build()));
        }
    }

    @Test
    void periodTimezone() {
        record At(String tz, String at, String want) {}
        for (At c : List.of(new At("Asia/Seoul", "2041-02-28T14:59:59Z", "2041-02-01"), new At("Asia/Seoul", "2041-02-28T15:00:00Z", "2041-03-01"),
                new At("", "2041-02-28T23:59:59Z", "2041-02-01"), new At("UTC", "2041-03-01T00:00:00Z", "2041-03-01"),
                new At("America/Los_Angeles", "2041-03-01T07:59:00Z", "2041-02-01"))) {
            IapLedgerConfig cfg = IapLedgerConfig.of(acc().timezone(c.tz()).build());
            assertEquals(LocalDate.parse(c.want()), cfg.period(Instant.parse(c.at())), c.tz() + " " + c.at());
        }
        for (IapAccounting.Builder bad : List.of(acc().timezone("Korea/Seoul"), acc().timezone("+09:00"), acc().vatRate("kr", 1000),
                acc().vatRate("KOR", 1000), acc().vatRate("KR", -1), acc().vatRate("KR", 10001), acc().productRecognition("monthly"))) {
            assertThrows(IllegalArgumentException.class, () -> IapLedgerConfig.of(bad.build()));
        }
    }

    private static ZonedDateTime d(int y, int m, int day) { return ZonedDateTime.of(y, m, day, 10, 0, 0, 0, ZoneOffset.UTC); }

    @Test
    void addMonthsClamped() {
        record Add(ZonedDateTime base, int n, ZonedDateTime want) {}
        for (Add c : List.of(new Add(d(2027, 1, 31), 1, d(2027, 2, 28)), new Add(d(2027, 1, 31), 2, d(2027, 3, 31)),
                new Add(d(2027, 1, 31), 3, d(2027, 4, 30)), new Add(d(2028, 1, 31), 1, d(2028, 2, 29)), new Add(d(2028, 2, 29), 12, d(2029, 2, 28)),
                new Add(d(2027, 3, 15), 1, d(2027, 4, 15)), new Add(d(2027, 11, 30), 3, d(2028, 2, 29)), new Add(d(2027, 12, 1), 1, d(2028, 1, 1)))) {
            assertEquals(c.want(), IapLedgerConfig.addMonthsClamped(c.base(), c.n()), c.base() + " +" + c.n());
        }
    }

    @Test
    void overflowIsAFailureNotAWrongNumber() {
        // 곱셈이 long을 넘으면 틀린 금액을 적지 않고 실패로 센다(상한 1e15 x 10000bp)
        IapLedgerConfig cfg = IapLedgerConfig.of(acc().vatRate("KR", 10000).build());
        assertThrows(ArithmeticException.class, () -> cfg.purchaseEntry(row("apple", "product", "KR", "KRW", IapLedgerConfig.MAX_PRICE)));
    }

    @Test
    void zoneIsNotFixedOffset() {
        assertEquals(ZoneId.of("Asia/Seoul"), IapLedgerConfig.of(acc().timezone("Asia/Seoul").build()).zone);
    }
}
