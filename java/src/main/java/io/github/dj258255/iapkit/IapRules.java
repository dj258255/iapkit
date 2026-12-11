package io.github.dj258255.iapkit;

import java.time.Duration;
import java.util.Map;
import java.util.function.Predicate;

/**
 * 앱마다 다른 결제 규칙. 키트는 앱이 쓰는 대상의 뜻(연도, 폴더 같은 것)을 모르고 이 값만 본다.
 * 한 번 사는 상품은 "대상(target)"에 "수량(units)"을 더한다. 대상은 문자열이고 뜻은 앱이 정한다.
 */
public final class IapRules {
    static final Duration HOLD_DEFAULT = Duration.ofMinutes(5);
    static final Duration KEEP_DEFAULT = Duration.ofDays(8);
    static final int TARGET_MAX = 64;

    private final boolean targetRequired;
    private final Predicate<String> validTarget;
    private final int cap;
    private final Duration hold;
    private final Duration keep;
    private final Map<String, String> messages;
    private final Map<String, String> defaults;

    private IapRules(Builder b) {
        this.targetRequired = b.targetRequired;
        this.validTarget = b.validTarget;
        this.cap = b.cap;
        this.hold = b.hold;
        this.keep = b.keep;
        this.messages = Map.copyOf(b.messages);
        this.defaults = "en".equalsIgnoreCase(b.locale == null ? "" : b.locale.trim()) ? DEFAULT_MESSAGES_EN : DEFAULT_MESSAGES;
    }

    public static Builder builder() { return new Builder(); }

    /** 대상이 없는 앱(계정 전체에 붙는 상품)의 기본 규칙 */
    public static IapRules none() { return builder().build(); }

    public boolean targetRequired() { return targetRequired; }

    public int cap() { return cap; }

    /** 결제 중 예약 시간. 0 이하면 5분 */
    public Duration hold() { return hold == null || hold.isNegative() || hold.isZero() ? HOLD_DEFAULT : hold; }

    /** 결제 의도 보관 시간. 0 이하면 8일이고, hold보다 짧으면 hold */
    public Duration keep() {
        Duration k = keep == null || keep.isNegative() || keep.isZero() ? KEEP_DEFAULT : keep;
        return k.compareTo(hold()) < 0 ? hold() : k;
    }

    /** 앱이 보낸 대상을 확인한다. 빈 값은 "보내지 않음"이라 통과한다. 통과하지 못하면 null */
    String target(String raw) {
        if (raw == null || raw.isEmpty()) return "";
        if (!targetRequired || raw.length() > TARGET_MAX || validTarget == null || !validTarget.test(raw)) return null;
        return raw;
    }

    /** 오류 문구 키의 사용자 문구. 앱이 준 값이 없으면 locale이 고른 기본 문구 */
    public String message(String key) {
        String m = messages.get(key);
        return m != null ? m : defaults.getOrDefault(key, "");
    }

    /** 앱이 문구를 주지 않은 오류의 기본 문구(Go판 DefaultMessages와 같은 글) */
    public static final Map<String, String> DEFAULT_MESSAGES = Map.ofEntries(
            Map.entry("iap_cap_full", "더 살 수 없어요"),
            Map.entry("iap_cap_too_many", "남은 수량보다 많아요"),
            Map.entry("iap_target_busy", "다른 기기에서 결제하고 있어요. 잠시 뒤 다시 시도해 주세요"),
            Map.entry("iap_target_missing", "어디에 쓸 구매인지 알 수 없어요. 문의해 주시면 확인해 드릴게요"),
            Map.entry("iap_sales_paused", "지금은 구매할 수 없어요. 이미 구매한 것은 그대로 쓸 수 있어요"),
            Map.entry("iap_granted_owner", "결제한 다른 계정에 넣었어요. 그 계정으로 로그인하면 보여요"),
            Map.entry("iap_owner_refunded", "결제한 계정이 탈퇴해 받을 수 없어요. 결제는 환불돼요"),
            Map.entry("iap_owner_later", "결제한 계정이 탈퇴해 받을 수 없어요. 결제는 며칠 안에 환불돼요"),
            Map.entry("iap_owner_apple", "결제한 계정이 탈퇴해 받을 수 없어요. App Store에서 환불을 요청해 주세요"),
            Map.entry("bad_request", "요청 형식이 올바르지 않아요"),
            Map.entry("unauthorized", "로그인이 필요해요"),
            Map.entry("not_found", "찾을 수 없어요"),
            Map.entry("iap_busy", "잠시 뒤 다시 시도해 주세요"),
            Map.entry("internal_error", "서버 오류가 발생했어요"),
            Map.entry("iap_store_off", "이 스토어는 지금 꺼져 있어요"),
            Map.entry("iap_resync_failed", "스토어에 다시 묻지 못했어요. 잠시 뒤 다시 해 주세요"));

    /** 기본 문구의 영어 묶음(Go판 DefaultMessagesEN과 같은 글). 키는 DEFAULT_MESSAGES와 같다 */
    public static final Map<String, String> DEFAULT_MESSAGES_EN = Map.ofEntries(
            Map.entry("iap_cap_full", "You can't buy any more"),
            Map.entry("iap_cap_too_many", "That is more than the remaining amount"),
            Map.entry("iap_target_busy", "Another device is paying right now. Please try again in a moment"),
            Map.entry("iap_target_missing", "We can't tell what this purchase is for. Contact support and we'll check"),
            Map.entry("iap_sales_paused", "Purchases are paused right now. What you already bought still works"),
            Map.entry("iap_granted_owner", "We applied it to the account that paid. Sign in to that account to see it"),
            Map.entry("iap_owner_refunded", "The account that paid was deleted, so you can't receive it. The payment will be refunded"),
            Map.entry("iap_owner_later", "The account that paid was deleted, so you can't receive it. The payment will be refunded within a few days"),
            Map.entry("iap_owner_apple", "The account that paid was deleted, so you can't receive it. Please request a refund in the App Store"),
            Map.entry("bad_request", "The request format is invalid"),
            Map.entry("unauthorized", "Sign-in required"),
            Map.entry("not_found", "Not found"),
            Map.entry("iap_busy", "Please try again in a moment"),
            Map.entry("internal_error", "A server error occurred"),
            Map.entry("iap_store_off", "This store is turned off right now"),
            Map.entry("iap_resync_failed", "Couldn't ask the store again. Please try again in a moment"));

    public static final class Builder {
        private String locale;
        private boolean targetRequired;
        private Predicate<String> validTarget;
        private int cap;
        private Duration hold = Duration.ZERO;
        private Duration keep = Duration.ZERO;
        private final java.util.HashMap<String, String> messages = new java.util.HashMap<>();

        /** 한 번 사는 상품은 대상이 정해져야 지급한다 */
        public Builder targetRequired(boolean v) { targetRequired = v; return this; }

        /** 앱이 보낸 대상 값이 맞는지. targetRequired일 때만 부른다. 64자를 넘으면 부르기 전에 거절한다 */
        public Builder validTarget(Predicate<String> v) { validTarget = v; return this; }

        /** 대상 하나에서 살 수 있는 수량의 최대. 0이면 상한 없음 */
        public Builder cap(int v) { cap = v; return this; }

        public Builder hold(Duration v) { hold = v; return this; }

        public Builder keep(Duration v) { keep = v; return this; }

        /** 기본 문구의 언어. null·"ko"는 한국어, "en"은 영어. 모르는 값은 한국어 */
        public Builder locale(String v) { locale = v; return this; }

        public Builder messages(Map<String, String> v) { messages.putAll(v); return this; }

        public IapRules build() { return new IapRules(this); }
    }
}
