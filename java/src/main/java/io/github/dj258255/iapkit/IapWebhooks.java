package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.IapEvents.Event;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.sql.SQLException;
import java.time.Duration;
import java.util.ArrayList;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import javax.crypto.Mac;
import javax.crypto.spec.SecretKeySpec;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.jdbc.core.JdbcTemplate;

/**
 * 웹훅 전송(spec.md 14.7, Go판 webhook.go). 권한 변경 이벤트({@link IapEvents})를 받는 곳에 HTTP POST로 밀어 준다.
 * <ul>
 *   <li>받는 곳마다 꺼내 가기 커서 하나(iap_webhook_state). 이벤트를 차례로 하나씩 보내고, 성공하면 커서를 넘긴다</li>
 *   <li>실패하면 {@link #RETRY} 간격으로 같은 이벤트를 다시 보낸다(약 27시간). 끝까지 안 되면 iap_webhook_failed로 옮기고 넘긴다</li>
 *   <li>서명은 Standard Webhooks(webhook-id, webhook-timestamp, webhook-signature: v1,&lt;HMAC-SHA256 base64&gt;)</li>
 *   <li>받는 곳마다 한 서버만 보낸다: 연결 하나에서 세션 advisory lock을 잡고, 트랜잭션은 열지 않은 채 보낸다.
 *       트랜잭션을 연 채 HTTP를 기다리면 그 트랜잭션이 스냅숏 xmin을 붙잡아 모든 이벤트의 꺼내 가기를 멈춘다(spec.md 14.3)</li>
 * </ul>
 */
public class IapWebhooks {
    private static final Logger log = LoggerFactory.getLogger(IapWebhooks.class);

    /** RETRY[i]는 i+1번째 실패 뒤 기다리는 시간이다. 다 쓰면(8번 실패) 포기한다. Standard Webhooks(Svix)의 간격과 같다 */
    static final List<Duration> RETRY = List.of(Duration.ofSeconds(5), Duration.ofMinutes(5), Duration.ofMinutes(30), Duration.ofHours(2),
            Duration.ofHours(5), Duration.ofHours(10), Duration.ofHours(10));
    /** ALERT_AT번째 실패에서 경보를 한 번 남긴다(첫 실패부터 약 35분) */
    static final int ALERT_AT = 4;
    static final int BATCH = 100;
    static final Duration POLL = Duration.ofSeconds(1);
    static final int FAILED_KEEP_DAYS = 90;

    private final JdbcTemplate jdbc;
    private final IapEvents events;
    private final IapOutlet outlet;
    private final List<IapWebhook> hooks;
    private final ObjectMapper json = new ObjectMapper();
    private final HttpClient http = HttpClient.newBuilder().followRedirects(HttpClient.Redirect.NEVER).connectTimeout(Duration.ofSeconds(15)).build();

    // 시험이 바꾸는 값
    volatile List<Duration> retry = RETRY;
    volatile Duration timeout = Duration.ofSeconds(15);

    IapWebhooks(JdbcTemplate jdbc, IapEvents events, IapOutlet outlet, List<IapWebhook> hooks) {
        this.jdbc = jdbc;
        this.events = events;
        this.outlet = outlet;
        this.hooks = List.copyOf(hooks);
    }

    /** 설정된 받는 곳 */
    public List<IapWebhook> hooks() { return hooks; }

    /**
     * Standard Webhooks 서명이다: "v1," + base64(HMAC-SHA256(key, id + "." + timestamp + "." + body)).
     * 받는 쪽 시험과 다른 언어 구현의 대조용으로 공개한다(Go판 WebhookSign).
     */
    public static String sign(String secret, String id, long timestamp, byte[] body) {
        byte[] k = IapWebhook.key(secret);
        try {
            Mac m = Mac.getInstance("HmacSHA256");
            m.init(new SecretKeySpec(k, "HmacSHA256"));
            m.update((id + "." + timestamp + ".").getBytes(StandardCharsets.UTF_8));
            m.update(body);
            return "v1," + Base64.getEncoder().encodeToString(m.doFinal());
        } catch (java.security.GeneralSecurityException e) {
            throw new IllegalStateException(e);
        }
    }

    /** 틀린 받는 곳은 경보만 남기고 건너뛴 나머지(Go판 startWebhooks의 확인). 보낼 수 있는 받는 곳만 */
    List<IapWebhook> usable() {
        List<IapWebhook> ok = new ArrayList<>();
        if (hooks.isEmpty()) return ok;
        if (!events.moduleOn()) {
            events.alert("webhook", "webhook off: " + new IapEvents.ModuleOffException().getMessage());
            return ok;
        }
        for (IapWebhook w : hooks) {
            try {
                w.check();
                ok.add(w);
            } catch (IllegalArgumentException e) {
                events.alert("webhook:" + w.name(), "webhook off: " + e.getMessage());
            }
        }
        return ok;
    }

    /** 받는 곳마다 한 바퀴씩 돈다(정기 작업이 1초마다 부른다). 한 곳의 실패가 다른 곳을 막지 않는다 */
    void roundAll(List<IapWebhook> list) {
        for (IapWebhook w : list) {
            try {
                round(w);
            } catch (Exception e) {
                log.warn("iap webhook {}: {}", w.name(), e.toString());
            }
        }
    }

    private byte[] payload(Event ev) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("type", ev.type());
        m.put("timestamp", IapEvents.rfc3339(ev.at()));
        m.put("data", ev.toJson());
        try {
            return json.writeValueAsBytes(m);
        } catch (com.fasterxml.jackson.core.JsonProcessingException e) {
            throw new IllegalStateException(e);
        }
    }

    /** 한 바퀴다: 잠금을 잡고, 보낼 때가 되었으면 쌓인 이벤트를 차례로 보낸다. 실패하면 다음 시각을 적고 멈춘다 */
    void round(IapWebhook w) throws SQLException {
        try (IapOutlet.Lease lease = outlet.begin("webhook", w.name(), BATCH)) {
            if (lease == null) return;
            int attempts = lease.state.attempts();
            for (Event ev : lease.page.events()) {
                if (Thread.currentThread().isInterrupted()) return;
                byte[] body = payload(ev);
                int status = 0;
                String err = null;
                try {
                    status = post(w, ev.id(), body);
                } catch (SendException e) {
                    status = e.status;
                    err = e.getMessage();
                } catch (RuntimeException e) {
                    err = e.toString();
                }
                if (err == null) {
                    lease.update("UPDATE iap_webhook_state SET cursor=?, attempts=0, next_at=now(), failing_since=NULL,"
                            + " last_status=?, last_error=NULL, delivered=delivered+1, updated_at=now() WHERE name=?", ev.cursor(), status, w.name());
                    attempts = 0;
                    continue;
                }
                if (Thread.currentThread().isInterrupted()) return; // 끄는 중의 실패는 세지 않는다
                attempts++;
                Integer code = status == 0 ? null : status;
                if (attempts > retry.size()) {
                    // 포기: 본문째 옮기고 다음 이벤트로 간다. 운영자가 POST /admin/iap/webhooks/failed/{id}/resend로 다시 보낸다
                    lease.update("INSERT INTO iap_webhook_failed(name, event_id, payload, attempts, last_status, last_error)"
                            + " VALUES (?, CAST(? AS uuid), ?, ?, ?, ?) ON CONFLICT (name, event_id) DO NOTHING",
                            w.name(), ev.id(), new String(body, StandardCharsets.UTF_8), attempts, code, err);
                    lease.update("UPDATE iap_webhook_state SET cursor=?, attempts=0, next_at=now(), failing_since=NULL,"
                            + " last_status=?, last_error=?, updated_at=now() WHERE name=?", ev.cursor(), code, err, w.name());
                    events.alert("webhook:" + w.name(), "webhook " + w.name() + " gave up event " + ev.id() + " after " + attempts
                            + " attempts (" + err + "): resend from /admin/iap/webhooks");
                    attempts = 0;
                    continue;
                }
                if (attempts == ALERT_AT) {
                    events.alert("webhook:" + w.name(), "webhook " + w.name() + " failing for " + attempts + " attempts (" + err + "): events are waiting");
                }
                lease.update("UPDATE iap_webhook_state SET attempts=?, next_at=now() + make_interval(secs => ?), failing_since=COALESCE(failing_since, now()),"
                        + " last_status=?, last_error=?, updated_at=now() WHERE name=?", attempts, (double) retry.get(attempts - 1).toMillis() / 1000.0, code, err, w.name());
                return;
            }
        }
    }

    /** 보낸 응답이 2xx가 아니거나 보내지 못했다. status가 0이면 연결 실패 */
    public static class SendException extends RuntimeException {
        public final int status;

        SendException(int status, String message) {
            super(message);
            this.status = status;
        }
    }

    /** 한 번 보낸다. 2xx면 응답 코드를 돌려주고, 아니면 {@link SendException}. 넘겨주기(3xx)는 따라가지 않고 실패로 본다(주소를 고치라는 뜻) */
    int post(IapWebhook w, String id, byte[] body) {
        long ts = System.currentTimeMillis() / 1000;
        List<String> sigs = new ArrayList<>();
        for (String s : w.secrets()) sigs.add(sign(s, id, ts, body));
        HttpRequest req;
        try {
            req = HttpRequest.newBuilder(URI.create(w.url())).timeout(timeout).header("Content-Type", "application/json")
                    .header("User-Agent", "iapkit-webhook").header("webhook-id", id).header("webhook-timestamp", Long.toString(ts))
                    .header("webhook-signature", String.join(" ", sigs)).POST(HttpRequest.BodyPublishers.ofByteArray(body)).build();
        } catch (IllegalArgumentException e) {
            throw new SendException(0, e.getMessage());
        }
        // 본문은 쓰지 않는다. 헤더만 보내고 본문을 천천히 흘리는 받는 쪽에 매이지 않게, 교환 전체에 마감 시각 하나를 둔다
        java.util.concurrent.CompletableFuture<HttpResponse<Void>> fut = http.sendAsync(req, HttpResponse.BodyHandlers.discarding());
        HttpResponse<Void> resp;
        try {
            resp = fut.get(timeout.toMillis(), java.util.concurrent.TimeUnit.MILLISECONDS);
        } catch (java.util.concurrent.TimeoutException e) {
            fut.cancel(true);
            throw new SendException(0, "timeout");
        } catch (java.util.concurrent.ExecutionException e) {
            throw new SendException(0, String.valueOf(e.getCause()));
        } catch (InterruptedException e) {
            fut.cancel(true);
            Thread.currentThread().interrupt();
            throw new SendException(0, "interrupted");
        }
        if (resp.statusCode() < 200 || resp.statusCode() > 299) throw new SendException(resp.statusCode(), "HTTP " + resp.statusCode());
        return resp.statusCode();
    }

    /**
     * 포기한 이벤트 한 건을 지금 다시 보낸다(운영자, Go판 ResendWebhook). 성공하면 resent_at을 채우고 응답 코드를 돌려준다.
     * 같은 본문에 지금 시각으로 다시 서명한다. 받는 쪽은 webhook-id로 중복을 거른다.
     *
     * @throws org.springframework.dao.EmptyResultDataAccessException 그 번호의 포기 기록이 없다
     * @throws IllegalStateException 받는 곳이 설정에 없다
     * @throws SendException 받는 곳이 거절했다(status는 응답 코드, 연결 실패면 0)
     */
    public int resend(long id) {
        Map<String, Object> row = jdbc.queryForMap("SELECT name, event_id::text AS event_id, payload FROM iap_webhook_failed WHERE id=?", id);
        String name = (String) row.get("name");
        IapWebhook w = hooks.stream().filter(h -> h.name().equals(name)).findFirst().orElseThrow(() -> new IllegalStateException("받는 곳 " + name + "가 설정에 없다"));
        int status;
        try {
            status = post(w, (String) row.get("event_id"), ((String) row.get("payload")).getBytes(StandardCharsets.UTF_8));
        } catch (SendException e) {
            jdbc.update("UPDATE iap_webhook_failed SET last_status=?, last_error=? WHERE id=?", e.status == 0 ? null : e.status, e.getMessage(), id);
            throw e;
        }
        jdbc.update("UPDATE iap_webhook_failed SET resent_at=now(), last_status=?, last_error=NULL WHERE id=?", status, id);
        return status;
    }

    /** 90일이 지난 포기 기록을 지운다(보존 정리가 하루에 한 번 부른다) */
    long purgeFailed() {
        if (!events.moduleOn()) return 0;
        return jdbc.update("DELETE FROM iap_webhook_failed WHERE failed_at < now() - make_interval(days => ?)", FAILED_KEEP_DAYS);
    }
}
