package io.github.dj258255.iapkit.pay;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.DeserializationFeature;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ArrayNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.time.Duration;
import java.util.Base64;
import java.util.HexFormat;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.CompletionStage;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Flow;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.TimeoutException;
import java.util.regex.Pattern;

/** 국내 PG 어댑터(나이스페이먼츠, NHN KCP, KG이니시스)가 함께 쓰는 HTTP 호출과 JSON 읽기 */
final class PgSupport {
    /** Go판 http.Client의 Timeout과 같다. 연결부터 본문을 다 읽을 때까지의 시간이다 */
    static final Duration TIMEOUT = Duration.ofSeconds(35);

    /** 응답 본문 상한. 넘는 부분은 버린다(Go판 io.LimitReader) */
    static final int MAX_BODY = 1 << 20;

    static final ObjectMapper JSON = new ObjectMapper()
            .enable(DeserializationFeature.USE_BIG_DECIMAL_FOR_FLOATS, DeserializationFeature.FAIL_ON_TRAILING_TOKENS);

    private static final Pattern CODE = Pattern.compile("^[A-Za-z0-9_.\\-]{0,64}$");

    private PgSupport() {}

    static HttpClient client() {
        return HttpClient.newBuilder().followRedirects(HttpClient.Redirect.NEVER).connectTimeout(TIMEOUT).build();
    }

    record Reply(int status, byte[] body) {
        @Override public String toString() { return "Reply[" + status + "]"; }
    }

    /**
     * 요청을 보내고 답을 받는다. 보냈는지 알 수 없는 실패(연결 끊김, 시간 초과, 인터럽트)는 {@link PaymentUnknownException}이다.
     * 원인 예외는 잇지 않는다(주소에 결제 키가 들어갈 수 있다). 리다이렉트(3xx)도 따라가지 않고 결과 모름으로 둔다.
     *
     * @param what            오류 문구에 쓸 말. 결제 키를 넣지 않는다
     * @param uninterruptible 인터럽트를 받아도 제한 시간까지 기다린다(망취소)
     */
    static Reply send(HttpClient http, HttpRequest request, Duration timeout, boolean uninterruptible, String what) {
        boolean interrupted = uninterruptible && Thread.interrupted();
        long end = System.nanoTime() + timeout.toNanos();
        try {
            CompletableFuture<HttpResponse<byte[]>> f = http.sendAsync(request, info -> new Capped());
            while (true) {
                try {
                    HttpResponse<byte[]> res = f.get(end - System.nanoTime(), TimeUnit.NANOSECONDS);
                    if (res.statusCode() / 100 == 3) throw new PaymentUnknownException(what + ": http " + res.statusCode());
                    return new Reply(res.statusCode(), res.body());
                } catch (InterruptedException e) {
                    interrupted = true;
                    if (!uninterruptible) {
                        f.cancel(true);
                        throw new PaymentUnknownException(what + ": interrupted");
                    }
                } catch (TimeoutException e) {
                    f.cancel(true);
                    throw new PaymentUnknownException(what + ": timeout");
                } catch (ExecutionException e) {
                    throw new PaymentUnknownException(what + ": " + e.getCause().getClass().getSimpleName());
                }
            }
        } finally {
            if (interrupted) Thread.currentThread().interrupt();
        }
    }

    /** 상한까지만 모으고 나머지는 받지 않는다 */
    private static final class Capped implements HttpResponse.BodySubscriber<byte[]> {
        private final CompletableFuture<byte[]> done = new CompletableFuture<>();
        private final ByteArrayOutputStream out = new ByteArrayOutputStream();
        private Flow.Subscription subscription;

        @Override public CompletionStage<byte[]> getBody() { return done; }

        @Override public void onSubscribe(Flow.Subscription s) {
            subscription = s;
            s.request(Long.MAX_VALUE);
        }

        @Override public void onNext(List<ByteBuffer> buffers) {
            if (done.isDone()) return;
            for (ByteBuffer b : buffers) {
                byte[] chunk = new byte[Math.min(b.remaining(), MAX_BODY - out.size())];
                b.get(chunk);
                out.write(chunk, 0, chunk.length);
            }
            if (out.size() >= MAX_BODY) {
                subscription.cancel();
                done.complete(out.toByteArray());
            }
        }

        @Override public void onError(Throwable t) { done.completeExceptionally(t); }

        @Override public void onComplete() { done.complete(out.toByteArray()); }
    }

    static byte[] json(Object value) {
        try {
            return JSON.writeValueAsBytes(value);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("iap: request body");
        }
    }

    /** JSON 객체가 아니면(null 리터럴 포함) null */
    static JsonNode object(byte[] data) {
        try {
            JsonNode n = JSON.readTree(data);
            return n != null && n.isObject() ? n : null;
        } catch (IOException e) {
            return null;
        }
    }

    /** 칸의 타입이 다르다(Go판 json.Unmarshal 오류). 부르는 쪽이 그 자리에 맞는 오류로 바꾼다 */
    static final class Mismatch extends RuntimeException {
        Mismatch(String field) { super("iap: unexpected type: " + field); }
    }

    /** Go판 encoding/json처럼 이름이 같은 칸을 먼저 보고, 없으면 대소문자를 가리지 않고 찾는다. 없거나 null이면 null */
    static JsonNode field(JsonNode n, String name) {
        JsonNode v = n.get(name);
        if (v == null) {
            for (Map.Entry<String, JsonNode> e : n.properties()) {
                if (e.getKey().equalsIgnoreCase(name)) {
                    v = e.getValue();
                    break;
                }
            }
        }
        return v == null || v.isNull() ? null : v;
    }

    static String str(JsonNode n, String name) {
        JsonNode v = field(n, name);
        if (v == null) return "";
        if (!v.isTextual()) throw new Mismatch(name);
        return v.asText();
    }

    /** 정수 칸. 없으면 null */
    static Long integer(JsonNode n, String name) {
        JsonNode v = field(n, name);
        if (v == null) return null;
        if (!v.isIntegralNumber() || !v.canConvertToLong()) throw new Mismatch(name);
        return v.longValue();
    }

    /** 이름이 keys에 있는 칸을 어느 깊이에 있든 지운다. 풀 수 없으면 원본을 버린다(저장하지 않는 쪽이 안전하다) */
    static byte[] scrub(byte[] raw, Set<String> keys) {
        try {
            JsonNode v = JSON.readTree(raw);
            if (v == null || v.isMissingNode()) return null;
            walk(v, keys);
            return JSON.writeValueAsBytes(v);
        } catch (IOException e) {
            return null;
        }
    }

    private static void walk(JsonNode n, Set<String> keys) {
        if (n instanceof ObjectNode o) o.remove(keys);
        if (n instanceof ObjectNode || n instanceof ArrayNode) n.forEach(sub -> walk(sub, keys));
    }

    /** 공급자 · 앱이 준 오류 코드. 코드 모양이 아니면 싣지 않는다(DB와 로그에 남는다) */
    static String code(String c) { return CODE.matcher(c).matches() ? c : "UNRECOGNIZED_CODE"; }

    static String segment(String s) { return URLEncoder.encode(s, StandardCharsets.UTF_8).replace("+", "%20"); }

    static String hex(String algorithm, byte[] data) {
        try {
            return HexFormat.of().formatHex(MessageDigest.getInstance(algorithm).digest(data));
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }

    static String sha256Hex(String s) { return hex("SHA-256", s.getBytes(StandardCharsets.UTF_8)); }

    /** 알림 본문 해시로 만든 중복 거름 값(Go판과 같이 패딩 없는 URL base64) */
    static String bodyDedup(byte[] body) {
        try {
            return "sha256:" + Base64.getUrlEncoder().withoutPadding().encodeToString(MessageDigest.getInstance("SHA-256").digest(body));
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException(e);
        }
    }

    static boolean same(String a, String b) {
        return MessageDigest.isEqual(a.getBytes(StandardCharsets.UTF_8), b.getBytes(StandardCharsets.UTF_8));
    }

    static String orEmpty(String s) { return s == null ? "" : s; }

    /** 끝의 /를 뗀다. 비었으면 기본값 */
    static String base(String url, String fallback) { return (url.isEmpty() ? fallback : url).replaceAll("/+$", ""); }
}
