package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.store.IapNoticeParser;
import io.github.dj258255.iapkit.store.IapStore;
import jakarta.servlet.http.HttpServletRequest;
import java.io.IOException;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.dao.DataAccessException;
import org.springframework.http.HttpHeaders;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.http.converter.HttpMessageNotReadableException;
import org.springframework.web.bind.annotation.ExceptionHandler;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RestController;
import org.springframework.web.bind.annotation.RestControllerAdvice;

/**
 * HTTP 경로. 경로, 요청·응답 JSON, 상태 코드, 오류 코드는 Go판과 같다(docs/server.md).
 * 오류 응답 모양은 {"error":{"code","message"}}.
 */
@RestController
public class IapController {
    private static final Logger log = LoggerFactory.getLogger(IapController.class);
    private final IapService service;
    private final IapNotifications notifications;
    private final IapUserResolver users;
    private final IapUserIdResolver idUsers;
    private final IapPushAuth pushAuth;
    private final ObjectMapper json;

    IapController(IapService service, IapNotifications notifications, IapUserResolver users, IapUserIdResolver idUsers, IapPushAuth pushAuth, ObjectMapper json) {
        this.service = service;
        this.notifications = notifications;
        this.users = users;
        this.idUsers = idUsers;
        this.pushAuth = pushAuth;
        this.json = json;
    }

    /** 본문 한도(Go판 http.MaxBytesReader 1<<20과 같다). 넘으면 400 bad_request */
    static final int MAX_BODY = 1 << 20;

    /** Content-Length가 한도를 넘으면 읽지 않고 거절하고, 읽을 때도 한도+1바이트까지만 읽는다 */
    byte[] readBody(HttpServletRequest req) {
        if (req.getContentLengthLong() > MAX_BODY) throw service.bad();
        try {
            byte[] data = req.getInputStream().readNBytes(MAX_BODY + 1);
            if (data.length > MAX_BODY) throw service.bad();
            return data;
        } catch (IOException e) {
            throw service.bad();
        }
    }

    <T> T decode(HttpServletRequest req, Class<T> type) {
        try {
            T v = json.readValue(readBody(req), type);
            if (v == null) throw service.bad();
            return v;
        } catch (IOException e) {
            throw service.bad();
        }
    }

    /** 로그인한 사용자 번호(Long 또는 UUID). 종류가 사용자 테이블 설정과 다르면 IllegalArgumentException(500) */
    Object user(HttpServletRequest req) {
        Optional<?> found = idUsers != null ? idUsers.resolve(req) : users.resolve(req);
        Object v = found.orElseThrow(() -> service.keyed(401, "unauthorized", "unauthorized"));
        return service.ledger.usersConfig().userOf(v);
    }

    private static ResponseEntity<Object> reply(IapReply r) {
        ResponseEntity.BodyBuilder b = ResponseEntity.status(r.status()).contentType(MediaType.APPLICATION_JSON);
        r.headers().forEach(b::header);
        return b.body(r.body());
    }

    @GetMapping("/iap/me")
    ResponseEntity<Object> me(HttpServletRequest req) { return reply(service.me(user(req))); }

    @GetMapping("/iap/purchases")
    ResponseEntity<Object> history(HttpServletRequest req) { return reply(service.purchases(user(req))); }

    @PostMapping("/iap/purchases")
    ResponseEntity<Object> submit(HttpServletRequest req) {
        long start = System.nanoTime();
        String route = "unknown"; // 경로를 읽기 전에 거절됨(인증 실패, 본문 오류). 모르는 경로 값도 여기다(라벨이 무한히 늘지 않게)
        try {
            Object user = user(req);
            IapService.SubmitRequest body = decode(req, IapService.SubmitRequest.class);
            if (body.route() != null && service.stores.containsKey(body.route())) route = body.route();
            IapReply r = service.submit(user, body);
            // 지표는 지급 판정(트랜잭션)이 끝난 뒤에만 낸다
            meterSubmit(route, r.status() == 202 ? "pending" : "ok", null, start);
            return reply(r);
        } catch (RuntimeException e) {
            meterSubmit(route, "failed", failureReason(e), start);
            throw e;
        }
    }

    private void meterSubmit(String route, String result, String reason, long start) {
        IapMetrics m = service.metrics;
        m.count(IapMetrics.VERIFY_REQUESTS, "route", route, "result", result);
        m.time(IapMetrics.VERIFY_DURATION, System.nanoTime() - start, "route", route, "result", result);
        if (reason != null) m.count(IapMetrics.VERIFY_FAILURES, "route", route, "reason", reason);
    }

    /** 제출 실패의 사유. 응답의 오류 코드와 같은 값이다 */
    static String failureReason(RuntimeException e) {
        if (e instanceof IapApiException a) return a.code();
        if (e instanceof IapUserNotFoundException) return "not_found";
        if (e instanceof org.springframework.dao.DataAccessException) {
            String state = Errors.sqlState(e);
            if (state != null && (state.startsWith("23") || state.startsWith("22"))) return "bad_request";
            if ("55P03".equals(state) || "57014".equals(state) || "40P01".equals(state)) return "iap_busy";
        }
        return "internal_error";
    }

    @PostMapping("/iap/intent")
    ResponseEntity<Object> intent(HttpServletRequest req) {
        Object user = user(req);
        return reply(service.intent(user, decode(req, IapService.IntentRequest.class)));
    }

    public record ReleaseRequest(String reservation) {}

    @PostMapping("/iap/intent/release")
    ResponseEntity<Void> release(HttpServletRequest req) {
        Object user = user(req);
        service.release(user, decode(req, ReleaseRequest.class).reservation());
        return ResponseEntity.noContent().build();
    }

    @GetMapping("/iap/notices")
    ResponseEntity<Object> notices(HttpServletRequest req) {
        Object user = user(req);
        List<Map<String, Object>> list = service.ledger.jdbc.query("""
                SELECT id, kind, template, template_version, params::text, created_at, read_at FROM iap_notices
                WHERE user_id=? AND (? OR env='production') ORDER BY created_at DESC, id DESC LIMIT 100""", (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("id", rs.getLong(1));
            m.put("kind", rs.getString(2));
            m.put("template", rs.getString(3));
            m.put("templateVersion", rs.getInt(4));
            m.put("createdAt", IapLedger.stamp(IapLedger.instant(rs, "created_at")));
            try {
                m.put("params", json.readValue(rs.getString(5), Map.class));
            } catch (IOException e) {
                m.put("params", Map.of());
            }
            var read = IapLedger.instant(rs, "read_at");
            if (read != null) m.put("readAt", IapLedger.stamp(read));
            return m;
        }, user, service.props.isAllowSandbox());
        return reply(IapReply.ok(Map.of("notices", list)));
    }

    public record ReadRequest(List<Long> ids, boolean all) {}

    @PostMapping("/iap/notices/read")
    ResponseEntity<Object> noticesRead(HttpServletRequest req) {
        Object user = user(req);
        ReadRequest body = decode(req, ReadRequest.class);
        if (body.ids() != null && body.ids().size() > 500) throw service.bad();
        if (body.all()) {
            service.ledger.jdbc.update("UPDATE iap_notices SET read_at=now() WHERE user_id=? AND read_at IS NULL", user);
        } else if (body.ids() != null && !body.ids().isEmpty()) {
            service.ledger.named.update("UPDATE iap_notices SET read_at=now() WHERE user_id=:user AND read_at IS NULL AND id IN (:ids)",
                    IapLedger.p().addValue("user", user).addValue("ids", body.ids()));
        }
        return reply(IapReply.ok(Map.of("unread", service.notices.unread(user, service.props.isAllowSandbox()))));
    }

    @PostMapping("/iap/notifications/apple")
    ResponseEntity<Object> notifyApple(HttpServletRequest req) { return notify("apple", req); }

    @PostMapping("/iap/notifications/google")
    ResponseEntity<Object> notifyGoogle(HttpServletRequest req) {
        return notify("google", req);
    }

    private ResponseEntity<Object> notify(String route, HttpServletRequest req) {
        IapStore store = service.stores.get(route);
        if (store == null || !(store instanceof IapNoticeParser)) return ResponseEntity.status(404).build();
        if (route.equals("google")) {
            if (pushAuth == null) return ResponseEntity.status(404).build(); // 인증 설정이 없으면 구글 알림 경로를 열지 않는다
            try {
                pushAuth.verify(req.getHeader(HttpHeaders.AUTHORIZATION)); // 본문을 읽기 전에 인증을 먼저 한다(Go판과 같은 순서)
            } catch (Exception e) {
                notifications.countRejected(route, "auth");
                throw service.keyed(401, "unauthorized", "unauthorized");
            }
        }
        byte[] body = readBody(req);
        int status = notifications.receive(store, body);
        if (status == 400) throw service.bad();
        if (status == 500) throw new IapApiException(500, "iap_notification_unverified", "알림을 확인하지 못했어요");
        return ResponseEntity.status(status).build();
    }

    /** 이 컨트롤러의 오류를 Go판 오류 모양으로 바꾼다 */
    @RestControllerAdvice(assignableTypes = {IapController.class, IapAdminController.class, IapWebhookAdminController.class, IapLedgerAdminController.class,
            IapReconAdminController.class, IapWebController.class, IapAdminListsController.class})
    static class Errors {
        private final IapRules rules;

        Errors(IapRules rules) { this.rules = rules; }

        private ResponseEntity<Object> body(int status, String code, String message, Map<String, Object> extra) {
            Map<String, Object> out = new LinkedHashMap<>();
            out.put("error", Map.of("code", code, "message", message));
            out.putAll(extra);
            return ResponseEntity.status(status).contentType(MediaType.APPLICATION_JSON).body(out);
        }

        @ExceptionHandler(IapApiException.class)
        ResponseEntity<Object> api(IapApiException e) { return body(e.status(), e.code(), e.getMessage(), e.extra()); }

        @ExceptionHandler(HttpMessageNotReadableException.class)
        ResponseEntity<Object> unreadable(HttpMessageNotReadableException e) { return body(400, "bad_request", rules.message("bad_request"), Map.of()); }

        @ExceptionHandler(IapUserNotFoundException.class)
        ResponseEntity<Object> noUser(IapUserNotFoundException e) { return body(404, "not_found", rules.message("not_found"), Map.of()); }

        @ExceptionHandler(DataAccessException.class)
        ResponseEntity<Object> db(DataAccessException e) {
            String state = sqlState(e);
            if (state != null && (state.startsWith("23") || state.startsWith("22"))) return body(400, "bad_request", rules.message("bad_request"), Map.of());
            // 잠금을 기다리다 끊김(55P03), 문장 제한 시간(57014), 교착(40P01). 5xx라 앱은 거래를 끝내지 않고 다시 낸다
            if ("55P03".equals(state) || "57014".equals(state) || "40P01".equals(state)) {
                log.warn("iap request busy: {}{}", e.toString(), req());
                return body(503, "iap_busy", rules.message("iap_busy"), Map.of());
            }
            log.error("iap request failed: {}{}", e.toString(), req(), e);
            return body(500, "internal_error", rules.message("internal_error"), Map.of());
        }

        @ExceptionHandler(Exception.class)
        ResponseEntity<Object> other(Exception e) {
            log.error("iap request failed: {}{}", e.toString(), req(), e);
            return body(500, "internal_error", rules.message("internal_error"), Map.of());
        }

        /** 오류 로그 끝에 붙이는 요청 ID(spec.md 2.6, Go판 failReq). 다른 서비스 로그와 맞춰 본다 */
        private static String req() {
            String id = IapRequestId.current();
            return id == null ? "" : " req=" + id;
        }

        static String sqlState(Throwable t) {
            for (Throwable c = t; c != null; c = c.getCause()) {
                if (c instanceof java.sql.SQLException s && s.getSQLState() != null) return s.getSQLState();
            }
            return null;
        }
    }
}
