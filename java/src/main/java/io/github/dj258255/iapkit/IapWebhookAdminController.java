package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;
import java.sql.Timestamp;
import java.time.OffsetDateTime;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import org.springframework.dao.EmptyResultDataAccessException;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RestController;

/**
 * 웹훅 운영자 경로(Go판 webhook.go의 routeWebhooks). {@link IapAdminCheck} 빈이 없거나 false이거나 이벤트 모듈이 없으면 없는 경로처럼 404다.
 */
@RestController
public class IapWebhookAdminController {
    private final IapService svc;
    private final IapEvents events;
    private final IapWebhooks webhooks;
    private final IapAdminCheck admin;

    IapWebhookAdminController(IapService svc, IapEvents events, IapWebhooks webhooks, IapAdminCheck admin) {
        this.svc = svc;
        this.events = events;
        this.webhooks = webhooks;
        this.admin = admin;
    }

    private void require(HttpServletRequest req) {
        if (admin == null || !admin.isAdmin(req) || !events.moduleOn()) throw svc.keyed(404, "not_found", "not_found");
    }

    private List<Map<String, Object>> rows(String sql) {
        return svc.ledger.jdbc.query(sql, (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            var md = rs.getMetaData();
            for (int c = 1; c <= md.getColumnCount(); c++) {
                Object v = rs.getObject(c);
                if (v instanceof UUID u) v = u.toString();
                else if (v instanceof Timestamp t) v = IapLedger.stamp(t.toInstant());
                else if (v instanceof OffsetDateTime t) v = IapLedger.stamp(t.toInstant());
                m.put(md.getColumnLabel(c), v);
            }
            return m;
        });
    }

    private static ResponseEntity<Object> json(int status, Object body) {
        return ResponseEntity.status(status).contentType(MediaType.APPLICATION_JSON).body(body);
    }

    /** 받는 곳마다 상태, 아직 다시 보내지 않은 포기 건(최근 500건) */
    @GetMapping("/admin/iap/webhooks")
    ResponseEntity<Object> list(HttpServletRequest req) {
        require(req);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("endpoints", rows("SELECT name, cursor, attempts, next_at, failing_since, last_status, last_error, delivered, updated_at FROM iap_webhook_state ORDER BY name"));
        out.put("failed", rows("SELECT id, name, event_id::text AS event_id, attempts, last_status, last_error, failed_at"
                + " FROM iap_webhook_failed WHERE resent_at IS NULL ORDER BY failed_at DESC, id DESC LIMIT 500"));
        return json(200, out);
    }

    /** 200 {"status":204} 또는 502 {"error":..., "status":500}. 없는 번호는 404 */
    @PostMapping("/admin/iap/webhooks/failed/{id}/resend")
    ResponseEntity<Object> resend(HttpServletRequest req, @PathVariable("id") String rawId) {
        require(req);
        long id;
        try {
            id = Long.parseLong(rawId);
        } catch (NumberFormatException e) {
            throw svc.keyed(404, "not_found", "not_found");
        }
        if (id <= 0) throw svc.keyed(404, "not_found", "not_found");
        try {
            int status = webhooks.resend(id);
            return json(200, Map.of("status", status));
        } catch (EmptyResultDataAccessException e) {
            throw svc.keyed(404, "not_found", "not_found");
        } catch (IapWebhooks.SendException e) {
            Map<String, Object> b = new LinkedHashMap<>();
            b.put("error", e.getMessage());
            b.put("status", e.status);
            return json(502, b);
        } catch (IllegalStateException e) {
            Map<String, Object> b = new LinkedHashMap<>();
            b.put("error", e.getMessage());
            b.put("status", 0);
            return json(502, b);
        }
    }
}
