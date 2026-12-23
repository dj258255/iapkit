package io.github.dj258255.iapkit.pay;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.DeserializationFeature;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.ByteBuffer;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.format.DateTimeParseException;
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

/**
 * Stripe · PayPal · PortOne 어댑터가 함께 쓰는 HTTP 호출과 JSON 다루기.
 * 예외 문구에는 부르는 쪽이 준 이름(what)만 싣는다. 주소에 결제 키가, 원인 예외에 헤더 값이 들어갈 수 있어 원인도 잇지 않는다.
 */
final class PgHttp {
    /** 연결부터 본문을 다 읽기까지의 제한(Go판 http.Client Timeout) */
    static final Duration TIMEOUT = Duration.ofSeconds(20);
    static final ObjectMapper JSON = new ObjectMapper()
            .enable(DeserializationFeature.USE_BIG_DECIMAL_FOR_FLOATS, DeserializationFeature.FAIL_ON_TRAILING_TOKENS);
    private static final Pattern CODE = Pattern.compile("^[A-Za-z0-9_]{1,64}$");

    record Reply(int status, java.net.http.HttpHeaders headers, byte[] body) {
        boolean ok() { return status / 100 == 2; }

        /** 리다이렉트는 따르지 않는다. 처리 여부를 알 수 없으니 거절로 닫지 않는다 */
        boolean redirect() { return status / 100 == 3; }

        @Override public String toString() { return "Reply[status=" + status + "]"; }
    }

    private PgHttp() {}

    static HttpClient client() {
        return HttpClient.newBuilder().followRedirects(HttpClient.Redirect.NEVER).connectTimeout(Duration.ofSeconds(15)).build();
    }

    /** 한 번만 보낸다. 보냈는지 모르게 되면(연결 끊김, 시간 초과) {@link PaymentUnknownException} */
    static Reply send(HttpClient http, String what, String method, String url, Map<String, String> headers, byte[] body,
                      int limit, Duration timeout) {
        if (timeout.isNegative() || timeout.isZero()) throw new PaymentUnknownException(what + ": timeout");
        HttpRequest request;
        try {
            HttpRequest.Builder req = HttpRequest.newBuilder(URI.create(url))
                    .method(method, body == null ? HttpRequest.BodyPublishers.noBody() : HttpRequest.BodyPublishers.ofByteArray(body));
            headers.forEach(req::header);
            request = req.build();
        } catch (IllegalArgumentException e) {
            // 키에 줄바꿈이 섞인 것 같은 설정 실수. 예외 문구에 헤더 값이 있어 버린다
            throw new PaymentUnknownException(what + ": bad request");
        }
        CompletableFuture<HttpResponse<byte[]>> sent = http.sendAsync(request, info -> new Capped(limit));
        try {
            HttpResponse<byte[]> res = sent.get(timeout.toNanos(), TimeUnit.NANOSECONDS);
            return new Reply(res.statusCode(), res.headers(), res.body());
        } catch (TimeoutException e) {
            sent.cancel(true);
            throw new PaymentUnknownException(what + ": timeout");
        } catch (ExecutionException e) {
            Throwable cause = e.getCause() == null ? e : e.getCause();
            throw new PaymentUnknownException(what + ": " + cause.getClass().getSimpleName());
        } catch (InterruptedException e) {
            sent.cancel(true);
            Thread.currentThread().interrupt();
            throw new PaymentUnknownException(what + ": interrupted");
        }
    }

    /** 본문을 limit바이트까지만 받고 나머지는 버린다 */
    private static final class Capped implements HttpResponse.BodySubscriber<byte[]> {
        private final int limit;
        private final ByteArrayOutputStream out = new ByteArrayOutputStream();
        private final CompletableFuture<byte[]> result = new CompletableFuture<>();
        private Flow.Subscription subscription;

        Capped(int limit) { this.limit = limit; }

        @Override public CompletionStage<byte[]> getBody() { return result; }

        @Override public void onSubscribe(Flow.Subscription s) {
            subscription = s;
            s.request(Long.MAX_VALUE);
        }

        @Override public void onNext(List<ByteBuffer> buffers) {
            if (result.isDone()) return;
            for (ByteBuffer b : buffers) {
                byte[] chunk = new byte[Math.min(b.remaining(), limit - out.size())];
                b.get(chunk);
                out.writeBytes(chunk);
                if (out.size() >= limit) {
                    result.complete(out.toByteArray());
                    subscription.cancel();
                    return;
                }
            }
        }

        @Override public void onError(Throwable t) { result.completeExceptionally(t); }

        @Override public void onComplete() { result.complete(out.toByteArray()); }
    }

    /** 경로 한 칸. 빗금까지 인코딩한다 */
    static String segment(String s) { return query(s).replace("+", "%20"); }

    /** 질의 값(Go판 url.QueryEscape) */
    static String query(String s) { return URLEncoder.encode(s, StandardCharsets.UTF_8); }

    /** BOM과 앞뒤 공백을 지운다. null이면 "" */
    static String clean(String s) {
        if (s == null) return "";
        return (s.startsWith("\ufeff") ? s.substring(1) : s).strip();
    }

    static String baseUrl(String url, String fallback) {
        return (url == null || url.isBlank() ? fallback : url).replaceAll("/+$", "");
    }

    /** 오류 코드 자리에 온 글자만 문구에 싣는다 */
    static String code(String s) { return s.isEmpty() || CODE.matcher(s).matches() ? s : "UNRECOGNIZED_CODE"; }

    /** 객체 하나가 아니면 null */
    static ObjectNode object(byte[] data) {
        try {
            return JSON.readTree(data) instanceof ObjectNode o ? o : null;
        } catch (IOException e) {
            return null;
        }
    }

    /** 2xx 답의 본문. 읽을 수 없으면 결과 모름이다 */
    static ObjectNode body(byte[] data, String what) {
        ObjectNode n = object(data);
        if (n == null) throw new PaymentUnknownException(what + " body");
        return n;
    }

    static String text(JsonNode n, String field) {
        JsonNode v = n.path(field);
        return v.isTextual() ? v.asText() : "";
    }

    /** 최소 단위 정수 · 시각 칸. 없으면 0, 정수가 아니면 오류다(금액을 조용히 0으로 읽지 않는다) */
    static long integer(JsonNode n, String field) {
        JsonNode v = n.path(field);
        if (v.isMissingNode() || v.isNull()) return 0;
        if (!v.isIntegralNumber() || !v.canConvertToLong()) throw new IllegalStateException("iap: " + field + " is not an integer");
        return v.asLong();
    }

    /** 펼쳐서 받아야 하는 객체 칸. 없으면 null, 객체가 아니면 오류다(펼치지 않은 글자를 "없음"으로 읽지 않는다) */
    static JsonNode child(JsonNode n, String field) {
        JsonNode v = n.path(field);
        if (v.isMissingNode() || v.isNull()) return null;
        if (!v.isObject()) throw new IllegalStateException("iap: " + field + " is not an object");
        return v;
    }

    /** 읽을 수 없으면 null */
    static Instant instant(String s) {
        try {
            return OffsetDateTime.parse(s).toInstant();
        } catch (DateTimeParseException e) {
            return null;
        }
    }

    static byte[] json(Object v) {
        try {
            return JSON.writeValueAsBytes(v);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("iap: request body");
        }
    }

    /** 이름이 keys에 있는 칸을 어느 깊이에 있든 지운 JSON. 원본은 바꾸지 않는다 */
    static byte[] scrub(JsonNode n, Set<String> keys) {
        JsonNode copy = n.deepCopy();
        remove(copy, keys);
        return json(copy);
    }

    private static void remove(JsonNode n, Set<String> keys) {
        if (n instanceof ObjectNode o) o.remove(keys);
        for (JsonNode sub : n) remove(sub, keys);
    }
}
