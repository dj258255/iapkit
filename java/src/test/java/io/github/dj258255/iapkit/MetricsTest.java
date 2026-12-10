package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.micrometer.core.instrument.MeterRegistry;
import io.micrometer.core.instrument.simple.SimpleMeterRegistry;
import java.util.Map;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;

/** 운영 지표(이슈 #52): MeterRegistry 빈이 있으면 Go판과 같은 이름·뜻으로 나간다 */
@Import(MetricsTest.Cfg.class)
class MetricsTest extends IapTestBase {
    @Configuration
    static class Cfg {
        @Bean
        MeterRegistry registry() { return new SimpleMeterRegistry(); }
    }

    @Autowired MeterRegistry registry;
    @Autowired IapWorker worker;

    @BeforeEach
    void resetMetrics() {
        registry.clear();
        service.rest.clear("apple");
        service.rest.clear("google");
        worker.resetTimers();
    }

    private double meter(String name, String... tags) {
        var c = registry.find(name).tags(tags).counter();
        return c == null ? 0 : c.count();
    }

    @Test
    void useMicrometerWhenRegistryExists() {
        assertTrue(service.metrics != IapMetrics.NOOP, "MeterRegistry가 있는데 지표가 꺼져 있음");
    }

    @Test
    void verifyRequestsFailuresAndDuration() throws Exception {
        String token = tokenOf("7");
        assertEquals(422, submit("7", "apple", "com.example.nothing", "x", null).status());
        assertEquals(404, call("POST", "/iap/purchases", "7", Map.of("route", "apple", "productId", "com.example.pro", "proof", "none")).status());
        appleStore.purchases.put("a-1", fakePurchase("apple", "a-1", "com.example.pro", token, 30));
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-1", null).status());
        // 인증 실패(경로를 읽기 전)와 모르는 경로 값은 route=unknown
        assertEquals(401, call("POST", "/iap/purchases", null, Map.of("route", "apple")).status());

        assertEquals(1, meter(IapMetrics.VERIFY_REQUESTS, "route", "apple", "result", "ok"));
        assertEquals(2, meter(IapMetrics.VERIFY_REQUESTS, "route", "apple", "result", "failed"));
        assertEquals(1, meter(IapMetrics.VERIFY_FAILURES, "route", "apple", "reason", "iap_unknown_product"));
        assertEquals(1, meter(IapMetrics.VERIFY_FAILURES, "route", "unknown", "reason", "unauthorized"));
        var timer = registry.find(IapMetrics.VERIFY_DURATION).tags("route", "apple", "result", "ok").timer();
        assertNotNull(timer, "걸린 시간이 안 나감");
        assertEquals(1, timer.count());
    }

    @Test
    void notificationsRetriesAndBacklog() throws Exception {
        String token = tokenOf("7");
        appleStore.purchases.put("a-1", fakePurchase("apple", "a-1", "com.example.pro", token, 30));
        assertEquals(200, submit("7", "apple", "com.example.pro", "a-1", null).status());
        Map<String, Object> n = Map.of("id", "n-m1", "type", "DID_RENEW", "targetKind", "subscription", "targetId", "a-1", "originalId", "a-1");
        assertEquals(200, call("POST", "/iap/notifications/apple", null, n).status());
        assertEquals(200, call("POST", "/iap/notifications/apple", null, n).status()); // 같은 알림
        assertEquals(200, call("POST", "/iap/notifications/apple", null, Map.of("id", "n-test", "test", true)).status());
        assertEquals(400, call("POST", "/iap/notifications/apple", null, Map.of("noId", true)).status());
        assertEquals(1, meter(IapMetrics.NOTIFY_RECEIVED, "route", "apple", "result", "accepted"));
        assertEquals(1, meter(IapMetrics.NOTIFY_RECEIVED, "route", "apple", "result", "duplicate"));
        assertEquals(1, meter(IapMetrics.NOTIFY_RECEIVED, "route", "apple", "result", "test"));
        assertEquals(1, meter(IapMetrics.NOTIFY_RECEIVED, "route", "apple", "result", "rejected"));
        assertEquals(1, meter(IapMetrics.NOTIFY_REJECTED, "route", "apple", "reason", "malformed"));

        // 처리 실패는 재시도로 남는다
        appleStore.lookupError = new IllegalStateException("timeout");
        worker.sweepOnce();
        assertEquals(1, meter(IapMetrics.NOTIFY_PROCESSED, "route", "apple", "result", "failed"));
        assertEquals(1, meter(IapMetrics.NOTIFY_RETRIES, "route", "apple"));
        // 처리 대기 수(gauge)는 한 바퀴마다 나간다. 실패해 다시 시도를 기다리는 알림이 1건이다
        var failed = registry.find(IapMetrics.NOTIFY_FAILED).gauge();
        assertNotNull(failed, "처리 대기 수가 안 나감");
        assertEquals(1, failed.value());
        assertNotNull(registry.find(IapMetrics.NOTIFY_PENDING).gauge());
        assertNotNull(registry.find(IapMetrics.UNCONFIRMED).gauge());
        assertEquals("seconds", registry.find(IapMetrics.OLDEST_PENDING).gauge().getId().getBaseUnit());

        appleStore.lookupError = null;
        jdbc.update("UPDATE iap_notifications SET processed_at = now() - interval '10 minutes' WHERE notification_id='n-m1'");
        worker.sweepOnce();
        assertEquals(1, meter(IapMetrics.NOTIFY_PROCESSED, "route", "apple", "result", "processed"));
        assertEquals(0, registry.find(IapMetrics.NOTIFY_FAILED).gauge().value());
    }

    /** 받는 쪽이 예외를 던져도 지급은 그대로다 */
    @Test
    void metricsFailureDoesNotAffectGrant() throws Exception {
        IapMetrics before = service.metrics;
        service.metrics = IapMetrics.guarded(new IapMetrics() {
            @Override public void count(String name, String... tags) { throw new IllegalStateException("boom"); }

            @Override public void time(String name, long nanos, String... tags) { throw new IllegalStateException("boom"); }

            @Override public void gauge(String name, double value, String... tags) { throw new IllegalStateException("boom"); }
        });
        try {
            String token = tokenOf("7");
            appleStore.purchases.put("a-9", fakePurchase("apple", "a-9", "com.example.pro", token, 30));
            assertEquals(200, submit("7", "apple", "com.example.pro", "a-9", null).status());
            assertEquals(200, call("POST", "/iap/notifications/apple", null, Map.of("id", "n-9", "test", true)).status());
            worker.sweepOnce();
            assertEquals(1, count("SELECT count(*) FROM iap_subscriptions WHERE original_id='a-9' AND state='paid'"));
        } finally {
            service.metrics = before;
        }
    }
}
