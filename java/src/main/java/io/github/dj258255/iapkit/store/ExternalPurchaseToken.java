package io.github.dj258255.iapkit.store;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.DeserializationFeature;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.Base64;

/**
 * 애플 외부 구매 토큰을 푼 값(spec.md 16.20, Go판 iap.ExternalPurchaseToken). 토큰은 서명 없는 base64url JSON이라 우리 앱의 토큰인지(번들 ID)만 본다.
 * tokenType · expiresAt은 커스텀 링크 토큰만 있다(없으면 빈 값 · null)
 */
public record ExternalPurchaseToken(String externalPurchaseId, long appAppleId, String bundleId, String tokenType, Instant createdAt, Instant expiresAt) {
    private static final ObjectMapper JSON = new ObjectMapper().enable(DeserializationFeature.FAIL_ON_TRAILING_TOKENS);

    /** 샌드박스 토큰인지 */
    public boolean sandbox() { return externalPurchaseId.startsWith("SANDBOX"); }

    public Env env() { return sandbox() ? Env.SANDBOX : Env.PRODUCTION; }

    /** 앱이 보낸 토큰 글자를 푼다. base64url(패딩 있든 없든)과 표준 base64를 받는다. 못 읽으면 BAD_NOTICE */
    public static ExternalPurchaseToken decode(String s) {
        String t = s == null ? "" : s.strip();
        if (t.length() > 8192) throw bad();
        String clean = t.replace("\r", "").replace("\n", "");
        byte[] raw;
        try {
            raw = Base64.getUrlDecoder().decode(clean);
        } catch (IllegalArgumentException e) {
            try {
                raw = Base64.getDecoder().decode(clean);
            } catch (IllegalArgumentException e2) {
                throw bad();
            }
        }
        JsonNode n;
        try {
            n = JSON.readTree(new String(raw, StandardCharsets.UTF_8));
        } catch (JsonProcessingException e) {
            throw bad(); // 원인을 달지 않는다(Jackson 문구에 토큰 내용이 섞인다)
        }
        if (n == null || !n.isObject()) throw bad();
        return of(text(n, "externalPurchaseId"), number(n, "appAppleId"), text(n, "bundleId"), text(n, "tokenType"),
                number(n, "tokenCreationDate"), number(n, "tokenExpirationDate"));
    }

    /** 푼 칸으로 만든다. ID가 없거나 128바이트를 넘거나 만든 시각이 없으면 BAD_NOTICE */
    static ExternalPurchaseToken of(String id, long appAppleId, String bundleId, String tokenType, long createdMs, long expiresMs) {
        if (id == null || id.isEmpty() || id.getBytes(StandardCharsets.UTF_8).length > 128 || createdMs <= 0) throw bad();
        return new ExternalPurchaseToken(id, appAppleId, bundleId == null ? "" : bundleId, tokenType == null ? "" : tokenType,
                Instant.ofEpochMilli(createdMs), expiresMs > 0 ? Instant.ofEpochMilli(expiresMs) : null);
    }

    private static String text(JsonNode n, String key) {
        JsonNode v = n.get(key);
        if (v == null || v.isNull()) return "";
        if (!v.isTextual()) throw bad();
        return v.asText();
    }

    private static long number(JsonNode n, String key) {
        JsonNode v = n.get(key);
        if (v == null || v.isNull()) return 0;
        if (!v.isIntegralNumber() || !v.canConvertToLong()) throw bad();
        return v.asLong();
    }

    private static StoreException bad() { return new StoreException(StoreException.Type.BAD_NOTICE, "apple 외부 구매 토큰"); }

    /** 토큰 ID는 로그에 남기지 않는다 */
    @Override public String toString() { return "ExternalPurchaseToken[env=" + env().value() + " type=" + tokenType + "]"; }
}
