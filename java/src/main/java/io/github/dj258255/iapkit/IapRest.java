package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.StoreException;
import java.time.Instant;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 스토어가 한도(429)를 알려 오면 그 경로를 쉬게 하는 기록(Go판 iap/limit.go의 limiter, 서버 한 대의 메모리).
 * 쉬는 동안 정기 대조는 그 스토어를 부르지 않고, 그 때문에 못 한 일은 시도 횟수를 쓰지 않는다. 한도 초과는 그 건의 잘못이 아니다.
 */
class IapRest {
    private static final Logger log = LoggerFactory.getLogger(IapRest.class);
    private final Map<String, Instant> until = new ConcurrentHashMap<>();

    /** 이 경로의 스토어가 쉬는 중인지 */
    boolean resting(String route) {
        Instant u = until.get(route);
        return u != null && Instant.now().isBefore(u);
    }

    /** 시험용: 쉬기를 푼다 */
    void clear(String route) { until.remove(route); }

    Instant restingUntil(String route) { return until.get(route); }

    /** 오류(또는 그 원인)가 한도 초과면 쉬는 시각을 적고 true. 이미 더 늦은 시각이 적혀 있으면 그것을 둔다 */
    boolean note(String route, Throwable e) {
        for (Throwable c = e; c != null; c = c.getCause()) {
            if (c instanceof StoreException s && s.type() == StoreException.Type.RATE_LIMITED) {
                Instant at = s.retryAt() == null ? Instant.now().plusSeconds(60) : s.retryAt();
                until.merge(route, at, (a, b) -> a.isAfter(b) ? a : b);
                log.warn("iap store rate limited: route={} resting until {}", route, until.get(route));
                return true;
            }
            if (c.getCause() == c) break;
        }
        return false;
    }

    static boolean isRateLimit(Throwable e) {
        for (Throwable c = e; c != null; c = c.getCause()) {
            if (c instanceof StoreException s && s.type() == StoreException.Type.RATE_LIMITED) return true;
            if (c.getCause() == c) break;
        }
        return false;
    }
}
