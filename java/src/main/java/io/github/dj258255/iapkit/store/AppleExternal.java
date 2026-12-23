package io.github.dj258255.iapkit.store;

import com.fasterxml.jackson.annotation.JsonIgnoreProperties;
import com.fasterxml.jackson.annotation.JsonInclude;
import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import java.io.IOException;
import java.io.InputStream;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyFactory;
import java.security.PrivateKey;
import java.security.Signature;
import java.security.spec.PKCS8EncodedKeySpec;
import java.time.Duration;
import java.time.Instant;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;

/**
 * 애플 외부 구매 보고 클라이언트(External Purchase Server API, Go판 iap/apple_external.go).
 * <ul>
 *   <li>보고는 PUT /externalPurchase/v1/reports, 확인은 GET /externalPurchase/v1/reports/{requestIdentifier}. 인증은 App Store Server API와 같은 JWT</li>
 *   <li>샌드박스 토큰(externalPurchaseId가 SANDBOX로 시작)은 샌드박스 주소로만 보낸다</li>
 * </ul>
 * 실패는 {@link ExternalException}이다. 400은 REJECTED(애플은 그 보고를 하나도 받지 않았다), 401 · 429 · 5xx · 연결 끊김은 UNKNOWN.
 * 근거: developer.apple.com/documentation/externalpurchaseserverapi. 실제 애플로는 시험하지 못했다.
 */
public class AppleExternal {
    public static final String LINE_ITEM = "LINE_ITEM", NO_LINE_ITEM = "NO_LINE_ITEM", UNRECOGNIZED_TOKEN = "UNRECOGNIZED_TOKEN",
            DUPLICATE_TOKEN = "DUPLICATE_TOKEN";

    /** 보고 한 건(ExternalPurchaseReport). requestIdentifier는 같은 보고를 다시 보낼 때 같은 값 */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record Report(String requestIdentifier, String externalPurchaseId, String status,
                         @JsonInclude(JsonInclude.Include.NON_EMPTY) List<LineItem> lineItems) {}

    /** 거래 한 건(OneTimeBuyLineItem, SubscriptionBuyLineItem, RefundLineItem). 금액은 보고 통화의 milli-units. 칸 이름과 생략 규칙이 Go판의 body와 같다 */
    @JsonIgnoreProperties(ignoreUnknown = true)
    public record LineItem(
            String lineItemId, long creationDate, String eventType,
            @JsonInclude(JsonInclude.Include.NON_EMPTY) String productType,
            @JsonInclude(JsonInclude.Include.NON_EMPTY) String productIdentifier,
            @JsonInclude(JsonInclude.Include.NON_DEFAULT) long quantity,
            long amountTaxInclusive, long amountTaxExclusive, long taxAmount, long netAmountTaxExclusive,
            String taxCountry, String pricingCurrency, String reportingCurrency,
            @JsonInclude(JsonInclude.Include.NON_DEFAULT) double exchangeRate,
            @JsonInclude(JsonInclude.Include.NON_EMPTY) String referenceLineItemId,
            @JsonInclude(JsonInclude.Include.NON_EMPTY) String subscriptionEvent,
            @JsonInclude(JsonInclude.Include.NON_DEFAULT) long subscriptionStartDate,
            @JsonInclude(JsonInclude.Include.NON_DEFAULT) long subscriptionEndDate,
            @JsonInclude(JsonInclude.Include.NON_NULL) Integer subscriptionDaysOfPaidService) {}

    private static final ObjectMapper JSON = new ObjectMapper();
    private static final int MAX_BODY = 1 << 20;

    private final String keyP8, keyId, issuerId, bundleId, baseUrl, sandboxUrl;
    private final HttpClient http = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(20)).build();
    private final Token production = new Token(), sandbox = new Token();

    private static final class Token {
        String bearer;
        long expires;
    }

    /** keyP8은 .p8 내용(PEM). App Store Server API 키를 그대로 쓴다 */
    public AppleExternal(String keyP8, String keyId, String issuerId, String bundleId) { this(keyP8, keyId, issuerId, bundleId, null, null); }

    /** 주소는 시험용. 비면 https://api.storekit.apple.com, https://api.storekit-sandbox.apple.com */
    public AppleExternal(String keyP8, String keyId, String issuerId, String bundleId, String baseUrl, String sandboxUrl) {
        this.keyP8 = keyP8;
        this.keyId = keyId;
        this.issuerId = issuerId;
        this.bundleId = bundleId;
        this.baseUrl = url(baseUrl, "https://api.storekit.apple.com");
        this.sandboxUrl = url(sandboxUrl, "https://api.storekit-sandbox.apple.com");
    }

    private static String url(String v, String def) {
        String u = v == null || v.isEmpty() ? def : v;
        while (u.endsWith("/")) u = u.substring(0, u.length() - 1);
        return u;
    }

    /** 보고하는 앱. 토큰의 bundleId와 같아야 받는다 */
    public String bundleId() { return bundleId; }

    public void send(Report r) {
        byte[] body;
        try {
            body = JSON.writeValueAsBytes(r);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("apple 외부 구매 보고 본문", e);
        }
        call("PUT", r.externalPurchaseId().startsWith("SANDBOX"), "/externalPurchase/v1/reports", body);
    }

    /** 보낸 보고를 확인한다. 받지 않았으면 NOT_FOUND */
    public void get(String requestId, boolean sandboxEnv) {
        call("GET", sandboxEnv, "/externalPurchase/v1/reports/" + URLEncoder.encode(requestId, StandardCharsets.UTF_8), null);
    }

    private void call(String method, boolean sandboxEnv, String path, byte[] body) {
        String what = "apple 외부 구매 보고 " + method;
        String jwt = bearer(sandboxEnv ? sandbox : production);
        HttpRequest.Builder req = HttpRequest.newBuilder(URI.create((sandboxEnv ? sandboxUrl : baseUrl) + path))
                .timeout(Duration.ofSeconds(20)).header("Authorization", "Bearer " + jwt)
                .method(method, body == null ? HttpRequest.BodyPublishers.noBody() : HttpRequest.BodyPublishers.ofByteArray(body));
        if (body != null) req.header("Content-Type", "application/json");
        int status;
        byte[] out;
        try {
            HttpResponse<InputStream> res = http.send(req.build(), HttpResponse.BodyHandlers.ofInputStream());
            status = res.statusCode();
            try (InputStream in = res.body()) {
                out = in.readNBytes(MAX_BODY);
            }
        } catch (IOException e) {
            throw ExternalException.unknown(what + ": " + e.getClass().getSimpleName()); // 주소를 오류에 싣지 않는다
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw ExternalException.unknown(what + ": interrupted");
        }
        if (status == 200) return;
        if (status == 404 && method.equals("GET")) throw new ExternalException(ExternalException.Type.NOT_FOUND, 404, "", "", what + ": 보고 없음");
        if (status == 400) {
            String code = "0", message = "";
            try {
                JsonNode n = JSON.readTree(out);
                if (n != null) {
                    code = Long.toString(n.path("errorCode").asLong(0));
                    message = n.path("errorMessage").asText("");
                }
            } catch (IOException e) {
                // 본문을 읽지 못해도 거절은 거절이다
            }
            throw new ExternalException(ExternalException.Type.REJECTED, 400, code, message, what + ": 거절 code=" + code);
        }
        throw new ExternalException(ExternalException.Type.UNKNOWN, status, "", "", what + ": 상태 " + status + ": 결과 모름");
    }

    /** ES256 JWT. 만료(1시간)까지 다시 쓴다 */
    private String bearer(Token t) {
        synchronized (t) {
            long now = Instant.now().getEpochSecond();
            if (t.bearer != null && now < t.expires) return t.bearer;
            try {
                Map<String, Object> header = new LinkedHashMap<>();
                header.put("alg", "ES256");
                header.put("kid", keyId);
                header.put("typ", "JWT");
                Map<String, Object> claims = new LinkedHashMap<>();
                claims.put("iss", issuerId);
                claims.put("iat", now);
                claims.put("exp", now + 3600);
                claims.put("aud", "appstoreconnect-v1");
                claims.put("nonce", UUID.randomUUID().toString());
                claims.put("bid", bundleId);
                Base64.Encoder b64 = Base64.getUrlEncoder().withoutPadding();
                String signing = b64.encodeToString(JSON.writeValueAsBytes(header)) + "." + b64.encodeToString(JSON.writeValueAsBytes(claims));
                Signature s = Signature.getInstance("SHA256withECDSAinP1363Format");
                s.initSign(key());
                s.update(signing.getBytes(StandardCharsets.US_ASCII));
                t.bearer = signing + "." + b64.encodeToString(s.sign());
                t.expires = now + 3600;
                return t.bearer;
            } catch (GeneralSecurityException | JsonProcessingException | IllegalArgumentException e) {
                throw ExternalException.unknown("apple 외부 구매 보고 JWT: " + e.getClass().getSimpleName()); // 키 내용을 싣지 않는다
            }
        }
    }

    private PrivateKey key() throws GeneralSecurityException {
        String der = keyP8.replaceAll("-----[A-Z ]+-----", "").replaceAll("\\s", "");
        return KeyFactory.getInstance("EC").generatePrivate(new PKCS8EncodedKeySpec(Base64.getDecoder().decode(der)));
    }
}
