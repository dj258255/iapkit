package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.IapEvents.BadCursorException;
import io.github.dj258255.iapkit.IapEvents.EventPage;
import io.github.dj258255.iapkit.IapEvents.ExpiredException;
import java.sql.Connection;
import java.time.Duration;
import java.time.Instant;
import java.util.List;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/** 권한 변경 이벤트(spec.md 14장): Go판 events_test.go와 같은 사례. 넣는 일은 DB 트리거라서 Go판과 같은 SQL이 같은 줄을 만든다 */
class EventsTest extends EventsTestBase {
    @Autowired PlatformTransactionManager txm;
    @Autowired IapWorker worker;

    // 구독: 구매 → 같은 거래 다시 제출(바뀐 것 없음) → 갱신
    @Test
    void subscriptionEventsThroughHttp() throws Exception {
        String token = tokenOf("7");
        long id = 7;
        jdbc.update("DELETE FROM iap_events WHERE user_id=?", "7");
        var first = SubscriptionFlowTest.sub("apple", "ev-orig", "ev-txn1", token, Instant.now().plusSeconds(3600));
        appleStore.purchases.put(first.transactionId, first);
        assertEquals(200, submit("7", "apple", "com.example.pro", "ev-txn1", null).status());
        assertEquals(List.of("purchase"), reasonsOf(id), "구매");
        assertEquals(200, submit("7", "apple", "com.example.pro", "ev-txn1", null).status());
        assertEquals(List.of("purchase"), reasonsOf(id), "같은 거래를 다시 냄(바뀐 것 없음)");
        var second = SubscriptionFlowTest.sub("apple", "ev-orig", "ev-txn2", token, Instant.now().plusSeconds(48 * 3600));
        appleStore.purchases.put(second.transactionId, second);
        assertEquals(200, submit("7", "apple", "com.example.pro", "ev-txn2", null).status());
        assertEquals(List.of("purchase", "renew"), reasonsOf(id), "갱신");
    }

    // 꺼내 가기: 페이지, 같은 커서 두 번, 모양이 틀린 커서
    @Test
    void pull() {
        String tail = eventTail();
        long id = newUser();
        grantEvents(id, 5);
        eventually("다섯 건이 보임", () -> pullAll(tail, null).size() >= 5);
        EventPage p1 = events.events(tail, 3);
        assertEquals(3, p1.events().size());
        assertTrue(p1.hasMore());
        assertEquals(p1.events().get(2).cursor(), p1.next());
        EventPage again = events.events(tail, 3);
        for (int i = 0; i < again.events().size(); i++) assertEquals(p1.events().get(i).id(), again.events().get(i).id(), "같은 커서로 다른 결과");
        EventPage p2 = events.events(p1.next(), 3);
        assertEquals(2, p2.events().size());
        assertFalse(p2.hasMore());
        EventPage p3 = events.events(p2.next(), 3);
        assertEquals(0, p3.events().size());
        assertEquals(p2.next(), p3.next());
        IapEvents.Event ev = p1.events().get(0);
        assertEquals("entitlements.changed", ev.type());
        assertEquals(Long.toString(id), ev.userId());
        assertEquals("grant", ev.reason());
        assertEquals(36, ev.id().length());
        assertEquals('4', ev.id().charAt(14));
        for (String bad : new String[] {"x", "1", "1.", ".1", "-1.2", "1.2.3"}) {
            assertThrows(BadCursorException.class, () -> events.events(bad, 1), "커서 " + bad);
        }
        // limit이 0 이하면 100, 500보다 크면 500: 오류 없이 돈다
        events.events(tail, 0);
        events.events(tail, 100000);
    }

    // JSON 모양은 Go판 Event와 같다
    @Test
    void jsonShape() throws Exception {
        var ev = new IapEvents.Event("id-1", "entitlements.changed", "7", "renew", Instant.parse("2026-12-18T01:02:03.500Z"), "12.34", "");
        JsonNode j = json.readTree(json.writeValueAsString(ev));
        assertEquals(List.of("id", "type", "userId", "reason", "at", "cursor"), List.copyOf(iterate(j)), "요청 ID가 없으면 칸을 뺀다");
        assertEquals("2026-12-18T01:02:03.5Z", j.get("at").asText(), "Go의 RFC3339Nano와 같은 글자");
        assertEquals("2026-12-18T01:02:03Z", IapEvents.rfc3339(Instant.parse("2026-12-18T01:02:03Z")));
        var withRid = new IapEvents.Event("id-1", "entitlements.changed", "7", "renew", Instant.EPOCH, "1.2", "r1");
        assertEquals("r1", json.readTree(json.writeValueAsString(withRid)).get("requestId").asText());
        var page = new EventPage(List.of(ev), "12.34", true);
        JsonNode pj = json.readTree(json.writeValueAsString(page));
        assertEquals(List.of("events", "next", "hasMore"), List.copyOf(iterate(pj)));
        assertTrue(pj.get("hasMore").asBoolean());
    }

    private static List<String> iterate(JsonNode n) {
        List<String> out = new java.util.ArrayList<>();
        n.fieldNames().forEachRemaining(out::add);
        return out;
    }

    // 계정 삭제: userDeleted가 delete를 쓴다. 롤백하면 없다
    @Test
    void userDeleted() {
        long id = newUser();
        jdbc.update("INSERT INTO users(id) VALUES (?)", id);
        TransactionTemplate tx = new TransactionTemplate(txm);
        tx.executeWithoutResult(s -> {
            events.userDeleted(id);
            jdbc.update("DELETE FROM users WHERE id=?", id);
        });
        assertEquals(List.of("delete"), reasonsOf(id));
        long other = newUser();
        tx.executeWithoutResult(s -> {
            events.userDeleted(other);
            s.setRollbackOnly();
        });
        assertEquals(List.of(), reasonsOf(other), "롤백");
        assertThrows(IllegalArgumentException.class, () -> events.userDeleted(0L));
        assertThrows(IllegalArgumentException.class, () -> events.userDeleted("7"), "BIGINT 테이블에 글자 번호");
    }

    // 번호를 거꾸로 커밋해도 받는 쪽이 모든 이벤트를 받는다(spec.md 14.6)
    @Test
    void reverseCommit() throws Exception {
        String stamp = Long.toString(System.nanoTime(), 36);
        // 경우 1: T1이 번호를 먼저 받고 늦게 커밋한다. T2는 나중 번호로 먼저 커밋한다
        String[] cur = {eventTail()};
        try (Connection t1 = ds.getConnection(); Connection t2 = ds.getConnection()) {
            t1.setAutoCommit(false);
            t2.setAutoCommit(false);
            write(t1, "rc1-a-" + stamp);
            write(t2, "rc1-b-" + stamp);
            t2.commit();
            List<String> got = users(pullAll(cur[0], cur));
            assertFalse(got.contains("rc1-a-" + stamp), "커밋 전 이벤트가 보임");
            t1.commit();
            eventually("경우 1의 T1·T2가 보임", () -> {
                got.addAll(users(pullAll(cur[0], cur)));
                return got.contains("rc1-a-" + stamp) && got.contains("rc1-b-" + stamp);
            });
        }
        // 경우 2: T2가 트랜잭션 ID를 먼저 받는다(다른 쓰기). T1이 번호를 먼저 받고, T2가 나중 번호로 먼저 커밋한다.
        // 번호로만 이어 읽거나 "xmin 조건 + 번호"로 읽으면 T1을 놓친다
        cur[0] = eventTail();
        try (Connection t1 = ds.getConnection(); Connection t2 = ds.getConnection()) {
            t1.setAutoCommit(false);
            t2.setAutoCommit(false);
            t2.createStatement().execute("SELECT txid_current()");
            write(t1, "rc2-a-" + stamp);
            write(t2, "rc2-b-" + stamp);
            t2.commit();
            List<String> got = users(pullAll(cur[0], cur));
            t1.commit();
            eventually("경우 2의 T1·T2가 보임", () -> {
                got.addAll(users(pullAll(cur[0], cur)));
                return got.contains("rc2-a-" + stamp) && got.contains("rc2-b-" + stamp);
            });
        }
    }

    private static void write(Connection c, String user) throws Exception {
        try (var ps = c.prepareStatement("SELECT iap_event(?, 'grant')")) {
            ps.setString(1, user);
            ps.execute();
        }
    }

    private static List<String> users(List<IapEvents.Event> evs) {
        return new java.util.ArrayList<>(evs.stream().map(IapEvents.Event::userId).toList());
    }

    // 보존 기간 정리: 앞에서부터 지우고, 지운 자리보다 앞의 커서는 ExpiredException(410)
    @Test
    void purge() {
        long id = newUser();
        grantEvents(id, 1);
        eventually("한 건이 보임", () -> !pullAll("", null).isEmpty());
        String start = eventTail();
        grantEvents(id, 3);
        EventPage[] p = new EventPage[1];
        eventually("세 건이 보임", () -> { p[0] = events.events(start, 3); return p[0].events().size() == 3; });
        String middle = p[0].events().get(1).cursor();
        String[] c = middle.split("\\.");
        // 앞의 둘까지(다른 시험의 이벤트 포함) 오래된 것으로 만든다
        jdbc.update("UPDATE iap_events SET created_at = now() - interval '40 days' WHERE (tx_id, seq) <= (?, ?)", Long.parseLong(c[0]), Long.parseLong(c[1]));
        // 정리도 끝난 트랜잭션의 줄만 지우므로 다시 부른다
        eventually("지운 자리 앞의 커서가 410", () -> {
            events.purge();
            try {
                events.events(start, 10);
                return false;
            } catch (ExpiredException e) {
                return true;
            }
        });
        EventPage rest = events.events(middle, 10);
        assertFalse(rest.events().isEmpty());
        assertEquals(p[0].events().get(2).cursor(), rest.events().get(0).cursor());
        events.events("", 1); // 처음부터(빈 커서)는 늘 된다
        assertThrows(Exception.class, () -> jdbc.query("SELECT iap_events_purge(interval '1 hour', 10)", rs -> { }), "1시간 보존이 통과");
    }

    // 보존 기간 설정: 기본 30일, 1일보다 짧으면 1일. 설정한 기간으로 지운다
    @Test
    void keepSetting() {
        var users = ledger.usersConfig();
        assertEquals(Duration.ofDays(30), new IapEvents(jdbc, users, null).keep());
        assertEquals(Duration.ofDays(30), new IapEvents(jdbc, users, Duration.ZERO).keep());
        assertEquals(Duration.ofDays(1), new IapEvents(jdbc, users, Duration.ofHours(1)).keep());
        assertEquals(Duration.ofDays(5), new IapEvents(jdbc, users, Duration.ofDays(5)).keep());
        long id = newUser();
        grantEvents(id, 1);
        eventually("한 건이 보임", () -> pullAll("", null).stream().anyMatch(e -> e.userId().equals(Long.toString(id))));
        // 앞에서부터 지우므로 이 줄까지(다른 시험의 이벤트 포함) 3일 된 것으로 만든다
        String[] c = pullAll("", null).stream().filter(e -> e.userId().equals(Long.toString(id))).findFirst().get().cursor().split("\\.");
        jdbc.update("UPDATE iap_events SET created_at = now() - interval '3 days' WHERE (tx_id, seq) <= (?, ?)", Long.parseLong(c[0]), Long.parseLong(c[1]));
        events.purge(); // 기본 30일: 3일 된 줄은 남는다
        assertEquals(1, count("SELECT count(*) FROM iap_events WHERE user_id=?", Long.toString(id)));
        var shortKeep = new IapEvents(jdbc, users, Duration.ofDays(2));
        eventually("2일 보존이면 지워짐", () -> {
            shortKeep.purge();
            return count("SELECT count(*) FROM iap_events WHERE user_id=?", Long.toString(id)) == 0;
        });
    }

    // 시각이 지나서 끝난 구독은 정기 대조가 expire를 쓴다. 한 번만 쓴다
    @Test
    void expireByTime() throws Exception {
        long id = newUser();
        jdbc.update("INSERT INTO users(id) VALUES (?) ON CONFLICT DO NOTHING", id);
        jdbc.update("INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew)"
                + " VALUES ('apple', ?, ?, 'pro', 'production', 'paid', now() + interval '1 second', true)", "exp-" + id, id);
        assertEquals(List.of("purchase"), reasonsOf(id));
        events.expire(); // 기준선을 지금으로
        Thread.sleep(1100);
        events.expire();
        assertEquals(List.of("purchase", "expire"), reasonsOf(id), "시각이 지남");
        events.expire();
        assertEquals(List.of("purchase", "expire"), reasonsOf(id), "다음 바퀴");
        worker.sweepOnce(); // 정기 대조도 같은 함수를 부른다(오류 없이 돈다)
    }

    // 이벤트 모듈이 없는 DB: 꺼내 가기는 거절하고, 나머지는 아무 일도 하지 않는다
    @Test
    void moduleOff() throws Exception {
        var e = ModulesTest.env();
        new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults()).migrate();
        var ev = new IapEvents(e.jdbc(), IapUsers.defaults(), null);
        assertThrows(IapEvents.ModuleOffException.class, () -> ev.events("", 10));
        ev.userDeleted(5L);
        assertEquals(0, ev.expire());
        assertEquals(0, ev.purge());
        new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults(), java.util.Set.of("events")).migrate();
        assertNotNull(ev.events("", 10), "나중에 켜면 바로 쓴다");
    }
}
