package io.github.dj258255.iapkit;

import java.time.Instant;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.function.ToIntFunction;

/**
 * 회계 장부 설정(Go판 Accounting, WithAccounting). 앱이 빈으로 준다. 없으면 시간대 UTC, 부가세·수수료 줄 없음, 한 번 사는 상품은 바로 매출이다.
 * <pre>
 * &#64;Bean IapAccounting accounting() {
 *     return IapAccounting.builder().timezone("Asia/Seoul").vatRate("KR", 1000)
 *             .fee("apple", new IapAccounting.StoreFee(3000, null, true, 1000)).build();
 * }
 * </pre>
 * 장부는 선택 모듈이다({@code iapkit.modules=ledger}). 틀린 설정이면 장부를 적지 않고 설정 문제로 알린다.
 */
public final class IapAccounting {
    /** 금액을 통화의 최소 단위(원, 센트)로 맞추는 방법. DOWN(기본) 내림, HALF_UP 반올림 */
    public enum Rounding { DOWN, HALF_UP }

    /** 한 번 사는 상품의 매출 인식 시점 */
    public static final String RECOGNIZE_IMMEDIATE = "immediate";
    public static final String RECOGNIZE_DEFERRED = "deferred";

    /** 수수료율을 정할 때 보는 거래의 값. country는 모르면 빈 값 */
    public record FeeInput(String route, String productId, String kind, String country, String currency, long priceMilli, Instant purchasedAt) {}

    /**
     * 스토어 하나의 수수료 설정. rateBP는 수수료율(만분율, 30% = 3000), rate가 있으면 rateBP 대신 쓴다(0이면 그 거래는 수수료 분개 없음.
     * 같은 거래에는 늘 같은 값을 줘야 한다). onNet이면 부가세를 뺀 금액에 매긴다. vatOnFeeBP는 수수료에 얹는 부가세율(input_vat).
     */
    public record StoreFee(int rateBP, ToIntFunction<FeeInput> rate, boolean onNet, int vatOnFeeBP) {
        public static StoreFee of(int rateBP) { return new StoreFee(rateBP, null, false, 0); }
    }

    final String timezone;
    final Map<String, Integer> vatRates;
    final Rounding vatRounding;
    final Map<String, StoreFee> fees;
    final ToIntFunction<FeeInput> feeRate;
    final boolean feeOnNet;
    final String productRecognition;
    final int journalKeepYears;

    private IapAccounting(Builder b) {
        this.timezone = b.timezone;
        this.vatRates = new LinkedHashMap<>(b.vatRates);
        this.vatRounding = b.vatRounding;
        this.fees = new LinkedHashMap<>(b.fees);
        this.feeRate = b.feeRate;
        this.feeOnNet = b.feeOnNet;
        this.productRecognition = b.productRecognition;
        this.journalKeepYears = b.journalKeepYears;
    }

    public static Builder builder() { return new Builder(); }

    public static final class Builder {
        private String timezone = "";
        private final Map<String, Integer> vatRates = new LinkedHashMap<>();
        private Rounding vatRounding = Rounding.DOWN;
        private final Map<String, StoreFee> fees = new LinkedHashMap<>();
        private ToIntFunction<FeeInput> feeRate;
        private boolean feeOnNet;
        private String productRecognition = "";
        private int journalKeepYears;

        /** 분개의 기간(달)을 정하는 시간대(IANA 이름). 비우면 UTC */
        public Builder timezone(String v) { timezone = v == null ? "" : v; return this; }

        /** 나라(ISO 3166-1 두 글자, 대문자)의 부가세율(만분율) */
        public Builder vatRate(String country, int bp) { vatRates.put(country, bp); return this; }

        public Builder vatRates(Map<String, Integer> v) { vatRates.putAll(v); return this; }

        public Builder vatRounding(Rounding v) { vatRounding = v; return this; }

        /** 스토어(apple, google)의 수수료 설정 */
        public Builder fee(String route, StoreFee f) { fees.put(route, f); return this; }

        /** Go판 Deprecated FeeRate: fee()가 하나도 없을 때만 두 스토어에 같이 쓴다 */
        public Builder feeRate(ToIntFunction<FeeInput> v) { feeRate = v; return this; }

        /** Go판 Deprecated FeeOnNet: feeRate와 함께일 때만 본다 */
        public Builder feeOnNet(boolean v) { feeOnNet = v; return this; }

        /** immediate(기본) 또는 deferred */
        public Builder productRecognition(String v) { productRecognition = v == null ? "" : v; return this; }

        /** 분개를 남기는 해 수. 0이면 10, 5보다 작으면 5, 음수면 지우지 않는다 */
        public Builder journalKeepYears(int v) { journalKeepYears = v; return this; }

        public IapAccounting build() { return new IapAccounting(this); }
    }
}
