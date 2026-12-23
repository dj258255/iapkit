package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertSame;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.StoreException;
import java.time.Duration;
import org.junit.jupiter.api.Test;

/** 스토어 호출 제한 시간(spec.md 11장 6번) */
class StoreCallsTest {
    private static IapStoreCalls calls(int ms) {
        IapStoreCalls c = new IapStoreCalls();
        c.timeout = Duration.ofMillis(ms);
        return c;
    }

    private static String sleep(int ms, String out) {
        try {
            Thread.sleep(ms);
        } catch (InterruptedException e) {
            throw new IllegalStateException(e);
        }
        return out;
    }

    @Test
    void timeLimitAndErrors() {
        assertEquals(Duration.ofSeconds(15), new IapStoreCalls().timeout);
        assertEquals("ok", calls(5000).call("x", () -> "ok"));
        StoreException e = assertThrows(StoreException.class, () -> calls(50).call("x", () -> sleep(5000, "late")));
        assertEquals(StoreException.Type.UNAVAILABLE, e.type());
        // 목록 조회는 두 배
        assertEquals("ok", calls(400).callList("x", () -> sleep(600, "ok")));
        // 어댑터가 던진 예외는 그대로 올라온다
        RuntimeException boom = new StoreException(StoreException.Type.NOT_FOUND, "none");
        assertSame(boom, assertThrows(StoreException.class, () -> calls(5000).call("x", () -> { throw boom; })));
    }

    // 조회는 인터럽트되면 그만두고, 확인·환불은 끝까지 한다. 둘 다 표시는 남긴다
    @Test
    void interrupt() {
        try {
            Thread.currentThread().interrupt();
            assertThrows(StoreException.class, () -> calls(5000).call("x", () -> sleep(500, "a")));
            assertTrue(Thread.currentThread().isInterrupted());
            assertEquals("done", calls(5000).detached("x", () -> sleep(200, "done")));
            assertTrue(Thread.currentThread().isInterrupted());
            IapStoreCalls.uninterrupted(() -> assertTrue(!Thread.currentThread().isInterrupted()));
            assertTrue(Thread.currentThread().isInterrupted());
        } finally {
            Thread.interrupted();
        }
    }
}
