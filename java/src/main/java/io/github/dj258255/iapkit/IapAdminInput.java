package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import jakarta.servlet.http.HttpServletRequest;
import java.io.IOException;
import java.time.LocalDate;
import java.time.YearMonth;
import java.util.regex.Pattern;

/** 장부·대사 운영자 경로의 입력 읽기. 틀리면 400 bad_request */
final class IapAdminInput {
    static final Pattern CURRENCY = Pattern.compile("[A-Z]{3}");
    private static final Pattern MONTH = Pattern.compile("\\d{4}-\\d{2}");
    private static final int BODY_MAX = 1 << 20;

    private IapAdminInput() {}

    static IapApiException bad() { return IapService.api(400, "bad_request", "잘못된 요청이에요"); }

    /** YYYY-MM을 그 달의 1일로. 틀리면 null */
    static LocalDate month(String v) {
        if (v == null || !MONTH.matcher(v).matches()) return null;
        int y = Integer.parseInt(v.substring(0, 4)), m = Integer.parseInt(v.substring(5));
        return y >= 1970 && m >= 1 && m <= 12 ? YearMonth.of(y, m).atDay(1) : null;
    }

    /** JSON 본문(객체). 본문이 없으면 optional일 때만 빈 객체다. Content-Type은 보지 않는다 */
    static JsonNode body(HttpServletRequest req, ObjectMapper json, boolean optional) {
        try {
            byte[] raw = req.getInputStream().readNBytes(BODY_MAX + 1);
            if (raw.length > BODY_MAX) throw bad();
            if (raw.length == 0) {
                if (optional) return json.createObjectNode();
                throw bad();
            }
            JsonNode n;
            try (var parser = json.getFactory().createParser(raw)) {
                n = json.readTree(parser);
            }
            if (n == null || n.isMissingNode()) {
                if (optional) return json.createObjectNode();
                throw bad();
            }
            if (n.isNull()) return json.createObjectNode();
            if (!n.isObject()) throw bad();
            return n;
        } catch (IOException e) {
            throw bad();
        }
    }

    /** 문자열 칸. 없거나 null이면 빈 값 */
    static String text(JsonNode body, String field) {
        JsonNode n = body.get(field);
        if (n == null || n.isNull()) return "";
        if (!n.isTextual()) throw bad();
        return n.textValue();
    }

    /** 정수 칸. 없거나 null이면 0 */
    static long number(JsonNode body, String field) {
        JsonNode n = body.get(field);
        if (n == null || n.isNull()) return 0;
        if (!n.isIntegralNumber() || !n.canConvertToLong()) throw bad();
        return n.longValue();
    }

    /** 앞뒤 공백을 뗀 사유. 500자를 넘으면 400 */
    static String reason(String v) {
        String r = v.strip();
        if (r.codePointCount(0, r.length()) > 500) throw bad();
        return r;
    }
}
