package io.github.dj258255.iapkit;

import io.micrometer.core.instrument.Gauge;
import io.micrometer.core.instrument.MeterRegistry;
import io.micrometer.core.instrument.Tags;
import io.micrometer.core.instrument.Timer;
import java.time.Duration;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicLong;

/** Micrometer로 낸다. 이 클래스는 MeterRegistry 빈이 있을 때만 읽힌다(IapAutoConfiguration.MicrometerConfig) */
final class IapMicrometerMetrics implements IapMetrics {
    private final MeterRegistry registry;
    private final ConcurrentHashMap<String, AtomicLong> gauges = new ConcurrentHashMap<>();

    IapMicrometerMetrics(MeterRegistry registry) { this.registry = registry; }

    @Override public void count(String name, String... tags) { registry.counter(name, Tags.of(tags)).increment(); }

    @Override public void time(String name, long nanos, String... tags) {
        Timer.builder(name).tags(Tags.of(tags)).register(registry).record(Duration.ofNanos(nanos));
    }

    @Override public void gauge(String name, double value, String... tags) {
        // Micrometer의 gauge는 읽을 때마다 값을 가져오는 방식이라 값을 담는 칸을 한 번만 등록하고 그 칸을 고친다(소수점 아래는 쓰지 않는다)
        AtomicLong cell = gauges.computeIfAbsent(name + String.join("|", tags), k -> {
            AtomicLong c = new AtomicLong();
            Gauge.Builder<AtomicLong> g = Gauge.builder(name, c, AtomicLong::get).tags(Tags.of(tags));
            if (name.endsWith(".age")) g.baseUnit("seconds");
            g.register(registry);
            return c;
        });
        cell.set((long) value);
    }
}
