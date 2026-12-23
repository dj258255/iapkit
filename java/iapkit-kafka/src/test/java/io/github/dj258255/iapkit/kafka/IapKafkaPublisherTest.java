package io.github.dj258255.iapkit.kafka;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertSame;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.IapEvents;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.apache.kafka.clients.producer.MockProducer;
import org.apache.kafka.clients.producer.ProducerRecord;
import org.apache.kafka.common.header.Header;
import org.apache.kafka.common.serialization.ByteArraySerializer;
import org.junit.jupiter.api.Test;

/** 브로커 없이 보는 것: 메시지 모양, 실패, 인터럽트, 설정 */
class IapKafkaPublisherTest {
    private static IapEvents.Event event(String id, String user, String requestId) {
        return new IapEvents.Event(id, "entitlements.changed", user, "grant", Instant.parse("2026-01-02T03:04:05.120Z"), "10.1", requestId);
    }

    private static MockProducer<byte[], byte[]> mock(boolean autoComplete) {
        return new MockProducer<>(autoComplete, new ByteArraySerializer(), new ByteArraySerializer());
    }

    private static Map<String, String> headers(ProducerRecord<byte[], byte[]> r) {
        Map<String, String> out = new LinkedHashMap<>();
        for (Header h : r.headers()) out.put(h.key(), new String(h.value(), StandardCharsets.UTF_8));
        return out;
    }

    @Test
    void messageShape() throws Exception {
        var producer = mock(true);
        try (var pub = new IapKafkaPublisher(producer, "t")) {
            pub.publish(List.of(event("e1", "7", "req-1"), event("e2", "8", "")));
        }
        var sent = producer.history();
        assertEquals(2, sent.size());
        assertEquals("t", sent.get(0).topic());
        assertEquals("7", new String(sent.get(0).key(), StandardCharsets.UTF_8));
        assertEquals("{\"id\":\"e1\",\"type\":\"entitlements.changed\",\"userId\":\"7\",\"reason\":\"grant\",\"at\":\"2026-01-02T03:04:05.12Z\",\"cursor\":\"10.1\",\"requestId\":\"req-1\"}",
                new String(sent.get(0).value(), StandardCharsets.UTF_8));
        assertEquals(Map.of("event-id", "e1", "event-type", "entitlements.changed", "request-id", "req-1"), headers(sent.get(0)));
        assertEquals(Map.of("event-id", "e2", "event-type", "entitlements.changed"), headers(sent.get(1)));
    }

    // 하나라도 실패하면 publish가 그 오류를 던진다
    @Test
    void failureIsThrown() throws Exception {
        var producer = mock(false);
        var boom = new RuntimeException("브로커 없음");
        var pub = new IapKafkaPublisher(producer, "t");
        Throwable[] got = new Throwable[1];
        Thread t = new Thread(() -> {
            try {
                pub.publish(List.of(event("e1", "7", ""), event("e2", "7", "")));
            } catch (Exception e) {
                got[0] = e;
            }
        });
        t.start();
        while (producer.history().size() < 2) Thread.sleep(5);
        producer.completeNext();
        producer.errorNext(boom);
        t.join(5_000);
        assertSame(boom, got[0]);
    }

    // 기다리다 인터럽트되면 표시를 남기고 던진다(키트가 커서를 적지 않는다)
    @Test
    void interruptKeepsFlag() throws Exception {
        var pub = new IapKafkaPublisher(mock(false), "t");
        Thread.currentThread().interrupt();
        try {
            assertThrows(InterruptedException.class, () -> pub.publish(List.of(event("e1", "7", ""))));
            assertTrue(Thread.currentThread().isInterrupted());
        } finally {
            Thread.interrupted();
        }
    }

    @Test
    void configChecks() {
        assertThrows(IllegalArgumentException.class, () -> new IapKafkaPublisher(List.of(), "t"));
        assertThrows(IllegalArgumentException.class, () -> new IapKafkaPublisher(List.of("localhost:9092"), ""));
        Map<String, Object> c = IapKafkaPublisher.producerConfig(List.of("a:1", "b:2"), "t", Map.of("client.id", "x"));
        assertEquals("all", c.get("acks"));
        assertEquals(true, c.get("enable.idempotence"));
        assertEquals("a:1,b:2", c.get("bootstrap.servers"));
        assertEquals("x", c.get("client.id"));
    }

    // 브로커에 닿지 않으면 한 번만 기다리고 실패한다(이벤트 수만큼 기다리지 않는다)
    @Test
    void unreachableBrokerFailsOnce() {
        try (var pub = new IapKafkaPublisher(List.of("127.0.0.1:1"), "t", Map.of("max.block.ms", 1000))) {
            long start = System.nanoTime();
            assertThrows(Exception.class, () -> pub.publish(List.of(event("1", "7", ""), event("2", "7", ""), event("3", "7", ""), event("4", "7", ""), event("5", "7", ""))));
            long ms = (System.nanoTime() - start) / 1_000_000;
            assertTrue(ms < 3000, "걸린 시간 " + ms + "ms");
        }
    }
}
