package io.github.dj258255.iapkit;

import java.util.Map;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 운영 지표(이슈 #52). 이름과 뜻은 docs/spec.md 13장. Go판의 Kit.Metrics와 같은 이름·라벨을 낸다.
 * 앱에 Micrometer의 MeterRegistry 빈이 있을 때만 {@link IapMicrometerMetrics}가 붙는다(Micrometer는 선택 의존성이다).
 * 앱이 이 인터페이스의 빈을 직접 주면 그것을 쓴다. 없으면 아무 일도 하지 않는다.
 * 지급 판정의 트랜잭션과 잠금 밖에서만 불리고, 예외는 삼킨다. 지표가 틀려도 지급에는 영향이 없다.
 */
public interface IapMetrics {
    // Micrometer 이름. Prometheus 쪽 이름은 점을 밑줄로 바꾸고 세는 값에 _total, 시간에 _seconds가 붙는다(Go판과 같다)
    String VERIFY_REQUESTS = "iapkit.verify.requests";
    String VERIFY_FAILURES = "iapkit.verify.failures";
    String VERIFY_DURATION = "iapkit.verify.duration";
    String NOTIFY_RECEIVED = "iapkit.notifications.received";
    String NOTIFY_REJECTED = "iapkit.notifications.rejected";
    String NOTIFY_PROCESSED = "iapkit.notifications.processed";
    String NOTIFY_RETRIES = "iapkit.notification.retries";
    String NOTIFY_PENDING = "iapkit.notifications.pending";
    String NOTIFY_FAILED = "iapkit.notifications.failed";
    String UNCONFIRMED = "iapkit.purchases.unconfirmed";
    String OLDEST_PENDING = "iapkit.oldest.pending.notification.age";
    String OLDEST_UNCONFIRMED = "iapkit.oldest.unconfirmed.purchase.age";

    /** 세는 값을 1 올린다. tags는 이름, 값, 이름, 값 … 순서다 */
    void count(String name, String... tags);

    /** 걸린 시간을 기록한다 */
    void time(String name, long nanos, String... tags);

    /** 지금 값을 알린다 */
    void gauge(String name, double value, String... tags);

    IapMetrics NOOP = new IapMetrics() {
        @Override public void count(String name, String... tags) {}

        @Override public void time(String name, long nanos, String... tags) {}

        @Override public void gauge(String name, double value, String... tags) {}
    };

    /** 받는 쪽의 예외를 삼키는 껍데기. 지표 때문에 지급이나 대조가 멈추지 않게 한다 */
    static IapMetrics guarded(IapMetrics m) {
        if (m == null || m == NOOP) return NOOP;
        Logger log = LoggerFactory.getLogger(IapMetrics.class);
        return new IapMetrics() {
            @Override public void count(String name, String... tags) {
                try { m.count(name, tags); } catch (RuntimeException e) { log.warn("iap metrics failed: {}", e.toString()); }
            }

            @Override public void time(String name, long nanos, String... tags) {
                try { m.time(name, nanos, tags); } catch (RuntimeException e) { log.warn("iap metrics failed: {}", e.toString()); }
            }

            @Override public void gauge(String name, double value, String... tags) {
                try { m.gauge(name, value, tags); } catch (RuntimeException e) { log.warn("iap metrics failed: {}", e.toString()); }
            }
        };
    }

    /** 밀린 일의 숫자(IapNotifications.backlog)에서 gauge를 낸다 */
    static void backlog(IapMetrics m, Map<String, Object> b) {
        gauge(m, NOTIFY_PENDING, b.get("pendingNotifications"));
        gauge(m, NOTIFY_FAILED, b.get("failedNotifications"));
        gauge(m, UNCONFIRMED, b.get("unconfirmedPurchases"));
        gauge(m, OLDEST_PENDING, b.get("oldestPendingSeconds"));
        gauge(m, OLDEST_UNCONFIRMED, b.get("oldestUnconfirmedSeconds"));
    }

    private static void gauge(IapMetrics m, String name, Object v) {
        if (v instanceof Number n) m.gauge(name, n.doubleValue());
    }
}
