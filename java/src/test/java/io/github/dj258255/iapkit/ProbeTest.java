package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.FakeIapStore;
import io.github.dj258255.iapkit.store.IapProber;
import io.github.dj258255.iapkit.store.IapStore;
import java.time.Duration;
import java.util.ArrayDeque;
import java.util.Arrays;
import java.util.Deque;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Test;

/** 알림 연결 시험: Go판 probe_test.go와 같은 사례 */
class ProbeTest {
    private static final Duration WAIT = Duration.ofMillis(1);

    /** results는 probeResult를 부를 때마다 앞에서 하나씩 준다. ""는 아직 보내 보지 않음 */
    static class ProbeStore extends FakeIapStore implements IapProber {
        final Deque<RuntimeException> requestErrors = new ArrayDeque<>();
        final Deque<RuntimeException> statusErrors = new ArrayDeque<>();
        final Deque<String> results = new ArrayDeque<>();
        boolean panics;
        final AtomicInteger requests = new AtomicInteger();
        int statuses;

        ProbeStore(String... r) {
            super("apple", "app");
            results.addAll(Arrays.asList(r));
        }

        @Override
        public String probe() {
            requests.incrementAndGet();
            if (panics) throw new AssertionError("boom");
            RuntimeException e = requestErrors.poll();
            if (e != null) throw e;
            return "tok";
        }

        @Override
        public ProbeResult probeResult(String token) {
            statuses++;
            RuntimeException e = statusErrors.poll();
            if (e != null) throw e;
            String r = token.equals("tok") ? results.poll() : null;
            return r == null || r.isEmpty() ? ProbeResult.NONE : new ProbeResult(r, r.equals("SUCCESS"), true);
        }
    }

    private static IapService service(IapStore... stores) {
        Map<String, IapStore> m = new LinkedHashMap<>();
        for (IapStore s : stores) m.put(s.route(), s);
        return new IapService(null, null, IapRules.builder().build(), new IapProperties(), m, null);
    }

    private static final RuntimeException DOWN = new RuntimeException("secret detail 4040009");

    private static void check(String name, ProbeStore store, String want, boolean skipped, int requests, int statuses) {
        var got = new IapProbe(service(store)).probe(store, WAIT);
        assertTrue(want.isEmpty() ? got.problem().isEmpty() : got.problem().startsWith(want), name + ": " + got);
        assertEquals(skipped, got.skipped(), name);
        assertEquals(requests, store.requests.get(), name + " requests");
        assertEquals(statuses, store.statuses, name + " statuses");
        assertFalse(got.problem().contains("secret") || got.problem().contains("<"), name + ": 스토어 원문이 샘 " + got);
    }

    @Test
    void cases() {
        check("delivered", new ProbeStore("SUCCESS"), "", false, 1, 1);
        check("delivered on 3rd look", new ProbeStore("", "", "SUCCESS"), "", false, 1, 3);
        check("our server refused", new ProbeStore("UNSUCCESSFUL_HTTP_RESPONSE_CODE"), "delivery UNSUCCESSFUL_HTTP_RESPONSE_CODE", false, 1, 1);
        check("odd result value", new ProbeStore("oops <b>secret</b>\n"), "delivery UNKNOWN", false, 1, 1);
        check("never attempted", new ProbeStore(), "no delivery attempt recorded", false, 1, 3);
        // 통신이 한 번 끊긴 것은 문제가 아니다
        ProbeStore s = new ProbeStore("SUCCESS");
        s.requestErrors.add(DOWN);
        check("request blip", s, "", false, 2, 1);
        s = new ProbeStore();
        s.requestErrors.addAll(List.of(DOWN, DOWN));
        check("request refused", s, "request failed", false, 2, 0);
        s = new ProbeStore("SUCCESS");
        s.statusErrors.add(DOWN);
        check("status blip", s, "", false, 1, 2);
        s = new ProbeStore();
        s.statusErrors.addAll(List.of(DOWN, DOWN, DOWN));
        check("status unavailable", s, "status check failed", false, 1, 3);
        s = new ProbeStore();
        s.requestErrors.add(new IapProber.NotReadyException("401", null));
        check("not released yet", s, "", true, 1, 0);
    }

    // 실패하면 경보에 나오고 다음 시험이 성공하면 사라진다. 시험할 수 없는 스토어는 건너뛴다. 패닉(Error)도 문제로 남는다
    @Test
    void once() {
        ProbeStore apple = new ProbeStore("TIMED_OUT", "SUCCESS");
        IapService svc = service(apple, new FakeIapStore("google", "app"));
        IapProbe probe = new IapProbe(svc);
        assertFalse(probe.once(WAIT));
        assertEquals(Map.of("apple", "delivery TIMED_OUT"), svc.probeProblems);
        var alerts = IapBacklog.alerts(Map.of("notificationProbeProblems", svc.probeProblems));
        assertEquals(1, alerts.size());
        assertEquals("probe:apple", alerts.get(0).key());
        assertTrue(alerts.get(0).message().contains("TIMED_OUT"));
        assertTrue(probe.once(WAIT));
        assertTrue(svc.probeProblems.isEmpty());
        apple.panics = true;
        assertFalse(probe.once(WAIT));
        assertEquals("probe panicked", svc.probeProblems.get("apple"));
        // 서버가 내려가는 중이면 결과를 바꾸지 않는다
        apple.panics = false;
        Thread.currentThread().interrupt();
        try {
            assertFalse(probe.once(Duration.ofHours(1)));
        } finally {
            Thread.interrupted();
        }
        assertEquals("probe panicked", svc.probeProblems.get("apple"));
    }

    // 실패한 뒤에는 짧은 간격으로, 성공한 뒤에는 긴 간격으로 다시 시험한다
    @Test
    void loop() throws Exception {
        ProbeStore apple = new ProbeStore("NO_RESPONSE", "SUCCESS");
        IapService svc = service(apple);
        Thread t = new Thread(() -> new IapProbe(svc).loop(WAIT, Duration.ofHours(1), Duration.ofMillis(5), WAIT));
        t.start();
        long end = System.nanoTime() + 5_000_000_000L;
        while (!(apple.requests.get() >= 2 && svc.probeProblems.isEmpty())) {
            assertTrue(System.nanoTime() < end, "실패 뒤 다시 시험하지 않음");
            Thread.sleep(2);
        }
        Thread.sleep(50);
        t.interrupt();
        t.join(1000);
        assertFalse(t.isAlive());
        assertEquals(2, apple.requests.get());
    }
}
