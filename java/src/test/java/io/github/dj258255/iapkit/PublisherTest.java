package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Duration;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import org.junit.jupiter.api.Test;

/** 출구(IapEventPublisher)로 내기: Go판 publish_test.go와 같은 사례 */
class PublisherTest extends EventsTestBase {
    /** 받은 이벤트를 모은다. failNext번 실패하고, crashAfter가 있으면 낸 뒤에 그것을 부른다(커서를 적기 전에 죽기) */
    static final class FakeOut implements IapEventPublisher {
        final List<IapEvents.Event> got = new ArrayList<>();
        int calls;
        int failNext;
        volatile Runnable crashAfter;

        @Override
        public void publish(List<IapEvents.Event> evs) throws Exception {
            Runnable crash;
            synchronized (this) {
                calls++;
                if (failNext > 0) {
                    failNext--;
                    throw new Exception("브로커 없음");
                }
                got.addAll(evs);
                crash = crashAfter;
            }
            if (crash != null) crash.run();
        }

        synchronized List<IapEvents.Event> of(long user) { return got.stream().filter(e -> e.userId().equals(Long.toString(user))).toList(); }

        synchronized int calls() { return calls; }
    }

    record Env(IapPublishers pubs, FakeOut out, IapPublisher p) {}

    Env env() throws Exception {
        FakeOut out = new FakeOut();
        IapPublisher p = new IapPublisher("p" + System.nanoTime(), out);
        IapEvents ev = ownEvents(new ArrayList<>());
        IapPublishers pubs = new IapPublishers(ev, new IapOutlet(ds, ev), List.of(p));
        pubs.poll = Duration.ofMillis(20);
        pubs.round(p); // 상태 줄(지금 끝에서 시작)
        return new Env(pubs, out, p);
    }

    // 묶음으로 차례대로 낸다. 실패하면 같은 묶음을 다시 내고, 기다리는 시각 전에는 내지 않는다
    @Test
    void retry() throws Exception {
        Env e = env();
        e.pubs().backoff = List.of(Duration.ZERO);
        e.out().failNext = 2;
        long user = newUser();
        grantEvents(user, 5);
        eventually("다섯 건", () -> {
            try {
                e.pubs().round(e.p());
            } catch (Exception ex) {
                throw new AssertionError(ex);
            }
            return e.out().of(user).size() == 5;
        });
        assertEquals(List.of("grant", "renew", "refund", "grant", "renew"), e.out().of(user).stream().map(IapEvents.Event::reason).toList());
        assertEquals(0, count("SELECT attempts FROM iap_webhook_state WHERE name=?", e.p().name()));
        assertTrue(count("SELECT delivered FROM iap_webhook_state WHERE name=?", e.p().name()) >= 5);
        e.pubs().backoff = List.of(Duration.ofHours(1));
        e.out().failNext = 1;
        grantEvents(user, 1);
        eventually("실패 한 번", () -> {
            try {
                e.pubs().round(e.p());
            } catch (Exception ex) {
                throw new AssertionError(ex);
            }
            return count("SELECT attempts FROM iap_webhook_state WHERE name=?", e.p().name()) == 1;
        });
        int calls = e.out().calls();
        for (int i = 0; i < 3; i++) e.pubs().round(e.p());
        assertEquals(calls, e.out().calls(), "기다리는 시각 전에 다시 냄");
    }

    // 내고 나서 커서를 적기 전에 죽어도(끄기) 빠지는 이벤트가 없다. 같은 묶음이 다시 나갈 뿐이다
    @Test
    void crashBeforeCursor() throws Exception {
        Env e = env();
        e.pubs().batch = 7; // 묶음 여럿
        long user = newUser();
        int n = 30;
        grantEvents(user, n);
        int[] cancels = {0};
        for (int round = 0; ; round++) {
            String cursor = jdbc.queryForObject("SELECT cursor FROM iap_webhook_state WHERE name=?", String.class, e.p().name());
            boolean left = events.events(cursor, IapEvents.PAGE_MAX).events().stream().anyMatch(ev -> ev.userId().equals(Long.toString(user)));
            Set<String> ids = new HashSet<>();
            e.out().of(user).forEach(ev -> ids.add(ev.id()));
            if (!left && ids.size() == n) break;
            assertTrue(round <= 300, "끝나지 않음: " + ids.size() + "/" + n);
            // 두 번에 한 번은 낸 직후, 커서를 적기 전에 죽인다(인터럽트)
            e.out().crashAfter = round % 2 == 0 ? () -> { cancels[0]++; Thread.currentThread().interrupt(); } : null;
            try {
                e.pubs().round(e.p());
            } finally {
                Thread.interrupted();
            }
        }
        assertTrue(cancels[0] > 0 && e.out().of(user).size() > n, "죽이기 " + cancels[0] + "번, 받은 것 " + e.out().of(user).size() + "건(다시 나간 것이 있어야 한다)");
    }

    // 서버 여러 대가 run을 돌려도 한 대만 낸다: 이벤트마다 정확히 한 번
    @Test
    void oneSender() throws Exception {
        Env e = env();
        long user = newUser();
        grantEvents(user, 250); // 묶음(100) 셋
        List<Thread> threads = new ArrayList<>();
        for (int i = 0; i < 5; i++) {
            Thread t = new Thread(() -> e.pubs().run(e.p()));
            threads.add(t);
            t.start();
        }
        eventually("250건", () -> e.out().of(user).size() >= 250);
        threads.forEach(Thread::interrupt);
        for (Thread t : threads) t.join(10_000);
        for (Thread t : threads) assertTrue(!t.isAlive(), "인터럽트로 끝나지 않음");
        var got = e.out().of(user);
        assertEquals(250, got.size());
        assertEquals(250, got.stream().map(IapEvents.Event::id).distinct().count());
        assertThrows(IllegalArgumentException.class, () -> e.pubs().run(new IapPublisher("Bad", null)), "틀린 이름이 통과");
    }

    // 이벤트 모듈이 없으면 run이 거절한다
    @Test
    void runNeedsEventsModule() throws Exception {
        var m = ModulesTest.env();
        new IapMigrator(m.jdbc(), m.tx(), IapUsers.defaults()).migrate();
        IapEvents ev = new IapEvents(m.jdbc(), IapUsers.defaults(), null);
        IapPublishers pubs = new IapPublishers(ev, new IapOutlet(m.jdbc().getDataSource(), ev), List.of());
        assertThrows(IapEvents.ModuleOffException.class, () -> pubs.run(new IapPublisher("x", evs -> { })));
    }
}
