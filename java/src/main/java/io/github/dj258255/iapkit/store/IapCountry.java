package io.github.dj258255.iapkit.store;

import java.util.Locale;

/** 스토어가 준 나라 코드를 ISO 3166-1 두 글자로 맞춘다(애플 storefront는 세 글자 KOR, 구글은 두 글자 KR). 모르면 빈 값 */
final class IapCountry {
    private IapCountry() {}

    static String of(String code) {
        if (code == null) return "";
        code = code.trim().toUpperCase(Locale.ROOT);
        if (code.equals("XKS")) return "XK"; // 애플의 코소보. ISO에 없는 코드
        if (code.equals("XK")) return "XK";
        try {
            if (code.length() == 2) {
                for (String c : Locale.getISOCountries()) if (c.equals(code)) return code;
                return "";
            }
            if (code.length() == 3) {
                for (String c : Locale.getISOCountries()) {
                    if (new Locale.Builder().setRegion(c).build().getISO3Country().equals(code)) return c;
                }
            }
        } catch (RuntimeException e) {
            return "";
        }
        return "";
    }
}
