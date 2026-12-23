package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;
import java.util.UUID;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import org.springframework.jdbc.core.JdbcTemplate;

/**
 * 요청 ID(spec.md 2.6, Go판 requestid.go). 서비스를 넘나드는 요청 하나를 로그와 이벤트에서 같은 값으로 찾는다.
 * <ul>
 *   <li>헤더는 X-Request-Id. 들어온 값이 모양에 맞으면 그대로 쓰고, 없으면 W3C traceparent의 trace-id를, 그것도 없으면 새로 만든다</li>
 *   <li>응답에 같은 헤더로 돌려준다(필터 {@link IapRequestIdFilter})</li>
 *   <li>키트가 여는 트랜잭션에 심어(set_config('iapkit.request_id', …, true)) 트리거가 넣는 이벤트(iap_events.request_id)에 싣는다</li>
 *   <li>앱의 트랜잭션에서 키트 함수를 부르면(구성 A) {@link #tag(JdbcTemplate)}로 같은 값을 심는다</li>
 * </ul>
 */
public final class IapRequestId {
    private IapRequestId() {}

    /** 요청 ID를 주고받는 헤더 이름 */
    public static final String HEADER = "X-Request-Id";

    // 로그에 그대로 찍히므로 공백·줄바꿈·따옴표를 받지 않는다(로그 줄을 꾸며 넣지 못하게). 128자까지
    private static final Pattern SHAPE = Pattern.compile("^[A-Za-z0-9._:/+=@-]{1,128}$");
    // traceparent: 버전-trace_id(32 hex)-parent_id(16 hex)-flags. trace_id가 모두 0이면 무효
    private static final Pattern TRACEPARENT = Pattern.compile("^[0-9a-f]{2}-([0-9a-f]{32})-[0-9a-f]{16}-[0-9a-f]{2}$");
    private static final String ZERO_TRACE = "0".repeat(32);

    private static final ThreadLocal<String> CURRENT = new ThreadLocal<>();

    /** 모양이 맞는 값인지(공백·줄바꿈·따옴표 없이 128자까지) */
    public static boolean valid(String id) { return id != null && SHAPE.matcher(id).matches(); }

    /** 이 스레드가 다루는 요청의 ID. 없으면 null */
    public static String current() { return CURRENT.get(); }

    /**
     * 이 스레드의 요청 ID를 정한다(바깥 필터를 쓰는 앱용, Go판 WithRequestID). 모양이 틀린 값은 싣지 않는다.
     * try-with-resources로 쓰면 끝날 때 이전 값으로 돌린다.
     */
    public static Scope with(String id) {
        String prev = CURRENT.get();
        if (valid(id)) CURRENT.set(id);
        return () -> { if (prev == null) CURRENT.remove(); else CURRENT.set(prev); };
    }

    /** {@link #with}의 범위. 닫으면 이전 값으로 돌아간다 */
    @FunctionalInterface
    public interface Scope extends AutoCloseable {
        @Override void close();
    }

    /** 요청에서 쓸 ID를 고른다: 이미 정해져 있으면(바깥 필터) 그것, X-Request-Id, traceparent의 trace-id, 새 값 순 */
    public static String of(HttpServletRequest req) {
        String cur = CURRENT.get();
        if (cur != null) return cur;
        String h = req.getHeader(HEADER);
        if (h != null && valid(h.strip())) return h.strip();
        String tp = req.getHeader("traceparent");
        if (tp != null) {
            Matcher m = TRACEPARENT.matcher(tp.strip());
            if (m.matches() && !m.group(1).equals(ZERO_TRACE)) return m.group(1);
        }
        return UUID.randomUUID().toString();
    }

    /**
     * 이 스레드의 요청 ID를 지금 트랜잭션에 심는다. 이 트랜잭션에서 권한이 바뀌면 이벤트에 그 ID가 실린다(Go판 TagTx).
     * 키트가 여는 트랜잭션은 이미 심는다. 앱이 연 트랜잭션에서 키트 함수를 부를 때 쓴다. ID가 없으면 아무것도 하지 않는다.
     */
    public static void tag(JdbcTemplate jdbc) {
        String id = CURRENT.get();
        if (id == null) return;
        jdbc.query("SELECT set_config('iapkit.request_id', ?, true)", rs -> { }, id);
    }

    static void set(String id) { CURRENT.set(id); }

    static void clear() { CURRENT.remove(); }
}
