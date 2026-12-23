package io.github.dj258255.iapkit.pay;

import java.util.Locale;
import java.util.Map;
import java.util.regex.Pattern;

/** 통화의 최소 단위 자릿수(ISO 4217, Go판 currencyExp와 같은 표). 모르는 통화는 받지 않는다: 지수를 틀리면 금액이 100배 틀린다 */
public final class Currencies {
    private static final Map<String, Integer> EXP = Map.of("KRW", 0, "JPY", 0, "USD", 2, "EUR", 2, "GBP", 2, "KWD", 3, "BHD", 3);
    private static final Pattern DECIMAL = Pattern.compile("^([0-9]+)(?:\\.([0-9]+))?$");

    private Currencies() {}

    /** 모르는 통화면 null */
    public static Integer exp(String currency) { return currency == null ? null : EXP.get(currency.toUpperCase(Locale.ROOT)); }

    /** 최소 단위 정수를 공급자에 넘길 10진 글자로 바꾼다(1050 USD 센트 → "10.50") */
    public static String majorString(long minor, String currency) {
        Integer exp = require(currency);
        if (minor < 0) throw new IllegalArgumentException("iap: negative amount " + minor);
        if (exp == 0) return Long.toString(minor);
        String s = String.format(Locale.ROOT, "%0" + (exp + 1) + "d", minor);
        return s.substring(0, s.length() - exp) + "." + s.substring(s.length() - exp);
    }

    /** 공급자가 준 10진 글자를 최소 단위 정수로 바꾼다. 자릿수가 통화보다 많으면 오류다(반올림하지 않는다) */
    public static long minorFrom(String major, String currency) {
        int exp = require(currency);
        var m = DECIMAL.matcher(major == null ? "" : major.trim());
        if (!m.matches()) throw new IllegalArgumentException("iap: bad amount");
        String frac = m.group(2) == null ? "" : m.group(2).replaceAll("0+$", "");
        if (frac.length() > exp) throw new IllegalArgumentException("iap: amount has more digits than " + currency + " allows");
        long n = Long.parseLong(m.group(1) + frac + "0".repeat(exp - frac.length()));
        if (n > (1L << 62)) throw new IllegalArgumentException("iap: amount too large");
        return n;
    }

    private static int require(String currency) {
        Integer e = exp(currency);
        if (e == null) throw new IllegalArgumentException("iap: unsupported currency " + currency);
        return e;
    }
}
