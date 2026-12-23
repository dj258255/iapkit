package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicReference;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 웹훅 전송(spec.md 14.7): Go판 webhook_test.go와 같은 사례. 받는 쪽은 로컬 HTTP 서버다 */
class WebhookTest extends EventsTestBase {
    private final List<WebhookReceiver> receivers = new ArrayList<>();
    private int seq;

    @AfterEach
    void stop() { receivers.forEach(WebhookReceiver::stop); }

    // Standard Webhooks 저장소의 시험 값(다른 언어 구현과 같은 서명이 나와야 받는 쪽이 기존 라이브러리로 확인할 수 있다)
    @Test
    void signVector() {
        assertEquals("v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=",
                IapWebhooks.sign("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", 1614265330, "{\"test\": 2432232314}".getBytes()));
        String ok = WebhookReceiver.secret(1);
        for (IapWebhook bad : List.of(new IapWebhook("A", "https://x", List.of(ok)), new IapWebhook("a", "ftp://x", List.of(ok)),
                new IapWebhook("a", "https://x", List.of()), new IapWebhook("a", "https://x", List.of("whsec_c2hvcnQ=")), new IapWebhook("a", "not a url", List.of(ok)))) {
            assertThrows(IllegalArgumentException.class, bad::check, "통과하면 안 됨: " + bad);
        }
        new IapWebhook("a", "https://x.example/hook", List.of(ok)).check();
    }

    /** 설정(iapkit.webhooks[])이 묶인다 */
    @Test
    void configBinds() {
        assertEquals(1, beanWebhooks.hooks().size());
        IapWebhook w = beanWebhooks.hooks().get(0);
        assertEquals("main-hook", w.name());
        assertEquals(MAIN.url, w.url());
        assertEquals(List.of(WebhookReceiver.secret(1), WebhookReceiver.secret(2)), w.secrets());
        w.check();
    }

    record Env(IapEvents events, IapWebhooks hooks, WebhookReceiver rc, IapWebhook w, List<String> alerts) {}

    Env env(int fail) throws Exception { return envAfter(fail, null); }

    /** before를 먼저 돌린 뒤 받는 곳을 켠다(켜기 전 이벤트를 만들려고) */
    Env envAfter(int fail, Runnable before) throws Exception {
        if (before != null) before.run();
        WebhookReceiver rc = WebhookReceiver.start(WebhookReceiver.secret(2));
        receivers.add(rc);
        rc.failNext(fail);
        List<String> alerts = new ArrayList<>();
        IapEvents ev = ownEvents(alerts);
        // 시험마다 다른 이름(같은 스키마를 여러 시험이 함께 쓴다). 서명 키 둘: 받는 쪽은 둘째만 안다(키 바꾸는 중)
        IapWebhook w = new IapWebhook("t" + System.nanoTime() + (seq++), rc.url, List.of(WebhookReceiver.secret(1), WebhookReceiver.secret(2)));
        IapWebhooks hooks = webhooksOf(ev, w);
        hooks.round(w); // 상태 줄을 만든다(지금 끝에서 시작)
        return new Env(ev, hooks, rc, w, alerts);
    }

    private int stateInt(String col, String name) { return count("SELECT " + col + " FROM iap_webhook_state WHERE name=?", name); }

    // 차례대로 한 번씩 간다. 처음 켠 받는 곳은 켜기 전 이벤트를 보내지 않는다
    @Test
    void delivery() throws Exception {
        long before = newUser(), user = newUser();
        Env e = envAfter(0, () -> {
            String tail = eventTail();
            grantEvents(before, 1);
            eventually("켜기 전 이벤트가 보임", () -> !pullAll(tail, null).isEmpty());
        });
        grantEvents(user, 3);
        eventually("세 건 도착", () -> {
            try {
                e.hooks().round(e.w());
            } catch (Exception ex) {
                throw new AssertionError(ex);
            }
            return e.rc().of(user).size() >= 3;
        });
        assertEquals(0, e.rc().of(before).size(), "켜기 전 이벤트를 보냄");
        var got = e.rc().of(user);
        assertEquals(List.of("grant", "renew", "refund"), got.stream().map(WebhookReceiver.Got::reason).toList());
        assertTrue(stateInt("delivered", e.w().name()) >= 3);
        assertEquals(0, count("SELECT count(*) FROM iap_webhook_state WHERE name=? AND failing_since IS NOT NULL", e.w().name()));
        assertEquals(List.of(), e.rc().problems());
        // 본문 모양: type, timestamp, data{id,type,userId,reason,at,cursor}
        var body = json.readTree(got.get(0).body());
        assertEquals(List.of("type", "timestamp", "data"), List.copyOf(fieldNames(body)));
        assertEquals(List.of("id", "type", "userId", "reason", "at", "cursor"), List.copyOf(fieldNames(body.get("data"))));
        assertEquals(body.get("timestamp").asText(), body.get("data").get("at").asText());
    }

    private static List<String> fieldNames(com.fasterxml.jackson.databind.JsonNode n) {
        List<String> out = new ArrayList<>();
        n.fieldNames().forEachRemaining(out::add);
        return out;
    }

    // 실패하면 기다렸다가 같은 이벤트를 다시 보낸다. 성공하면 시도 수가 0으로 돌아간다
    @Test
    void retry() throws Exception {
        Env e = env(2);
        e.hooks().retry = List.of(Duration.ZERO, Duration.ZERO, Duration.ZERO);
        long user = newUser();
        grantEvents(user, 1);
        eventually("실패 두 번 뒤 도착", () -> {
            try {
                e.hooks().round(e.w());
            } catch (Exception ex) {
                throw new AssertionError(ex);
            }
            return e.rc().of(user).size() == 1;
        });
        assertEquals(0, stateInt("attempts", e.w().name()));
        assertEquals(0, count("SELECT count(*) FROM iap_webhook_failed WHERE name=?", e.w().name()));
    }

    // 기다리는 시각 전에는 보내지 않는다
    @Test
    void waitsBetweenTries() throws Exception {
        Env e = env(1);
        e.hooks().retry = List.of(Duration.ofHours(1));
        long user = newUser();
        grantEvents(user, 1);
        eventually("첫 실패", () -> {
            try {
                e.hooks().round(e.w());
            } catch (Exception ex) {
                throw new AssertionError(ex);
            }
            return stateInt("attempts", e.w().name()) == 1;
        });
        for (int i = 0; i < 3; i++) e.hooks().round(e.w());
        assertEquals(0, e.rc().of(user).size());
        assertEquals(1, stateInt("attempts", e.w().name()), "기다리는 시각 전에 다시 보냄");
    }

    // 끝까지 안 되면 포기 테이블로 옮기고 다음 이벤트로 간다. 운영자가 다시 보내면 같은 본문·같은 webhook-id로 간다
    @Test
    void giveUpAndResend() throws Exception {
        Env e = env(3); // 세 번 실패 = 포기
        e.hooks().retry = List.of(Duration.ZERO, Duration.ZERO);
        long user = newUser();
        grantEvents(user, 2);
        eventually("첫째 포기, 둘째 도착", () -> {
            try {
                e.hooks().round(e.w());
            } catch (Exception ex) {
                throw new AssertionError(ex);
            }
            return e.rc().of(user).size() == 1;
        });
        assertEquals("renew", e.rc().of(user).get(0).reason(), "둘째가 아님");
        Map<String, Object> failed = jdbc.queryForMap("SELECT id, event_id::text AS event_id FROM iap_webhook_failed WHERE name=?", e.w().name());
        long id = ((Number) failed.get("id")).longValue();
        String eventId = (String) failed.get("event_id");
        synchronized (e.alerts()) {
            assertTrue(e.alerts().stream().anyMatch(a -> a.contains("gave up event " + eventId)), "포기 경보 없음 " + e.alerts());
        }
        // 다시 보내기: 같은 본문·같은 webhook-id
        assertEquals(204, e.hooks().resend(id));
        var got = e.rc().of(user);
        assertEquals(2, got.size());
        assertEquals(eventId, got.get(1).id());
        assertEquals("grant", got.get(1).reason());
        assertEquals(1, count("SELECT count(*) FROM iap_webhook_failed WHERE id=? AND resent_at IS NOT NULL", id));
        assertThrows(org.springframework.dao.EmptyResultDataAccessException.class, () -> e.hooks().resend(999999999L));
        // 받는 쪽이 거절하면 오류와 응답 코드, 포기 기록의 마지막 상태
        jdbc.update("UPDATE iap_webhook_failed SET resent_at=NULL WHERE id=?", id);
        e.rc().failNext(1);
        var ex = assertThrows(IapWebhooks.SendException.class, () -> e.hooks().resend(id));
        assertEquals(500, ex.status);
        assertEquals(500, count("SELECT last_status FROM iap_webhook_failed WHERE id=?", id));
        assertEquals(1, count("SELECT count(*) FROM iap_webhook_failed WHERE id=? AND resent_at IS NULL", id));
    }

    // 넘겨주기(3xx)는 따라가지 않고 실패로 본다. 연결이 안 되면 상태 코드 없이 실패한다
    @Test
    void redirectAndConnectionFailure() throws Exception {
        Env e = env(0);
        e.rc().answer(302);
        var ex = assertThrows(IapWebhooks.SendException.class, () -> e.hooks().post(e.w(), "evt", "{}".getBytes()));
        assertEquals(302, ex.status);
        e.rc().stop();
        var down = assertThrows(IapWebhooks.SendException.class, () -> e.hooks().post(e.w(), "evt", "{}".getBytes()));
        assertEquals(0, down.status);
    }

    // 헤더만 보내고 본문을 멈추는 받는 쪽에 매이지 않는다: 마감 안에 실패로 끝나고 다음 시도가 잡힌다
    @Test
    void stalledBodyHitsDeadline() throws Exception {
        Env e = env(0);
        e.hooks().timeout = Duration.ofMillis(700);
        e.hooks().retry = List.of(Duration.ofHours(1));
        long user = newUser();
        grantEvents(user, 1);
        e.rc().answer(200);
        e.rc().stallBody(true);
        long t0 = System.nanoTime();
        eventually("첫 실패", () -> {
            try {
                e.hooks().round(e.w());
            } catch (Exception ex) {
                throw new AssertionError(ex);
            }
            return stateInt("attempts", e.w().name()) == 1;
        });
        assertTrue(Duration.ofNanos(System.nanoTime() - t0).toSeconds() < 15, "마감 없이 기다림");
        assertEquals("timeout", jdbc.queryForObject("SELECT last_error FROM iap_webhook_state WHERE name=?", String.class, e.w().name()));
        assertEquals(1, count("SELECT count(*) FROM iap_webhook_state WHERE name=? AND next_at > now() + interval '30 minutes'", e.w().name()));
        e.rc().stallBody(false);
    }

    // 서버 여러 대가 동시에 돌아도 받는 곳마다 한 대만 보낸다: 각 이벤트가 정확히 한 번 간다
    @Test
    void oneSender() throws Exception {
        Env e = env(0);
        long user = newUser();
        grantEvents(user, 20);
        List<Thread> threads = new ArrayList<>();
        AtomicReference<Throwable> err = new AtomicReference<>();
        for (int g = 0; g < 6; g++) {
            Thread t = new Thread(() -> {
                try {
                    for (long end = System.nanoTime() + 30_000_000_000L; System.nanoTime() < end && e.rc().of(user).size() < 20; ) e.hooks().round(e.w());
                } catch (Throwable ex) {
                    err.set(ex);
                }
            });
            threads.add(t);
            t.start();
        }
        for (Thread t : threads) t.join();
        assertEquals(null, err.get());
        Map<String, Integer> seen = new HashMap<>();
        for (var g : e.rc().of(user)) seen.merge(g.id(), 1, Integer::sum);
        assertEquals(20, seen.size(), "받은 이벤트 종류");
        seen.forEach((id, n) -> assertEquals(1, n, id + "를 " + n + "번 받음"));
    }

    // 보내지 못한 채 보존 기간이 지나면 지금 끝으로 넘기고 경보를 남긴다
    @Test
    void fellBehind() throws Exception {
        Env e = env(0);
        grantEvents(newUser(), 1);
        String tail = eventTail();
        eventually("끝 커서가 있음", () -> !tail.isEmpty());
        jdbc.update("UPDATE iap_webhook_state SET cursor='0.1' WHERE name=?", e.w().name());
        jdbc.update("UPDATE iap_event_marks SET tx_id=GREATEST(tx_id,1), seq=GREATEST(seq,1) WHERE name='purged'");
        e.hooks().round(e.w());
        synchronized (e.alerts()) {
            assertTrue(e.alerts().stream().anyMatch(a -> a.contains("fell behind")), "경보 " + e.alerts());
        }
        assertEquals(1, count("SELECT count(*) FROM iap_webhook_state WHERE name=? AND cursor <> '0.1'", e.w().name()));
    }

    // 틀린 받는 곳은 경보만 남기고 건너뛴다
    @Test
    void usableSkipsBadOnes() {
        List<String> alerts = new ArrayList<>();
        IapEvents ev = ownEvents(alerts);
        IapWebhooks hooks = webhooksOf(ev, new IapWebhook("good", "http://127.0.0.1:1/x", List.of(WebhookReceiver.secret(1))), new IapWebhook("Bad", "http://x", List.of()));
        assertEquals(List.of("good"), hooks.usable().stream().map(IapWebhook::name).toList());
        assertEquals(1, alerts.size());
        assertTrue(alerts.get(0).startsWith("webhook off: "), alerts.get(0));
        assertFalse(alerts.get(0).isBlank());
    }

    // 운영자 경로: 목록, 다시 보내기. 운영자가 아니면 404
    @Test
    void adminRoutes() throws Exception {
        long user = newUser();
        String eventId = java.util.UUID.randomUUID().toString();
        String payload = "{\"type\":\"entitlements.changed\",\"timestamp\":\"2026-12-18T00:00:00Z\",\"data\":{\"id\":\"" + eventId + "\",\"userId\":\"" + user + "\",\"reason\":\"grant\"}}";
        jdbc.update("INSERT INTO iap_webhook_failed(name, event_id, payload, attempts, last_status, last_error) VALUES ('main-hook', CAST(? AS uuid), ?, 8, 500, 'HTTP 500')", eventId, payload);
        long id = jdbc.queryForObject("SELECT id FROM iap_webhook_failed WHERE event_id=CAST(? AS uuid)", Long.class, eventId);
        // 운영자 목록
        var list = mvc.perform(MockMvcRequestBuilders.get("/admin/iap/webhooks").header("X-Admin", "1")).andReturn().getResponse();
        assertEquals(200, list.getStatus());
        var j = json.readTree(list.getContentAsString());
        assertTrue(j.get("failed").size() > 0 && j.get("endpoints").isArray(), list.getContentAsString());
        assertEquals(404, mvc.perform(MockMvcRequestBuilders.get("/admin/iap/webhooks")).andReturn().getResponse().getStatus());
        String path = "/admin/iap/webhooks/failed/" + id + "/resend";
        assertEquals(404, mvc.perform(MockMvcRequestBuilders.post(path)).andReturn().getResponse().getStatus(), "토큰 없이 다시 보내기");
        var ok = mvc.perform(MockMvcRequestBuilders.post(path).header("X-Admin", "1").contentType(MediaType.APPLICATION_JSON)).andReturn().getResponse();
        assertEquals(200, ok.getStatus());
        assertEquals(204, json.readTree(ok.getContentAsString()).get("status").asInt());
        assertEquals(1, MAIN.of(user).size());
        assertEquals(eventId, MAIN.of(user).get(0).id());
        assertEquals(404, mvc.perform(MockMvcRequestBuilders.post("/admin/iap/webhooks/failed/999999999/resend").header("X-Admin", "1")).andReturn().getResponse().getStatus());
        assertEquals(404, mvc.perform(MockMvcRequestBuilders.post("/admin/iap/webhooks/failed/abc/resend").header("X-Admin", "1")).andReturn().getResponse().getStatus());
        // 받는 쪽이 거절하면 502
        jdbc.update("UPDATE iap_webhook_failed SET resent_at=NULL WHERE id=?", id);
        MAIN.failNext(1);
        var bad = mvc.perform(MockMvcRequestBuilders.post(path).header("X-Admin", "1")).andReturn().getResponse();
        assertEquals(502, bad.getStatus());
        assertEquals(500, json.readTree(bad.getContentAsString()).get("status").asInt());
        // 설정에 없는 받는 곳이면 502
        jdbc.update("UPDATE iap_webhook_failed SET name='gone' WHERE id=?", id);
        assertEquals(502, mvc.perform(MockMvcRequestBuilders.post(path).header("X-Admin", "1")).andReturn().getResponse().getStatus());
        assertEquals(List.of(), MAIN.problems());
    }

    // 포기 기록은 90일 뒤에 지운다
    @Test
    void failedPurge() {
        String eventId = java.util.UUID.randomUUID().toString();
        jdbc.update("INSERT INTO iap_webhook_failed(name, event_id, payload, attempts, failed_at) VALUES ('old', CAST(? AS uuid), '{}', 8, now() - interval '91 days')", eventId);
        assertTrue(beanWebhooks.purgeFailed() >= 1);
        assertEquals(0, count("SELECT count(*) FROM iap_webhook_failed WHERE event_id=CAST(? AS uuid)", eventId));
    }
}
