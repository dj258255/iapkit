package io.github.dj258255.iapkit.kafka;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.IapEventPublisher;
import io.github.dj258255.iapkit.IapEvents;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ExecutionException;
import java.util.concurrent.Future;
import org.apache.kafka.clients.producer.KafkaProducer;
import org.apache.kafka.clients.producer.Producer;
import org.apache.kafka.clients.producer.ProducerConfig;
import org.apache.kafka.clients.producer.ProducerRecord;
import org.apache.kafka.clients.producer.RecordMetadata;
import org.apache.kafka.common.serialization.ByteArraySerializer;

/**
 * 권한 변경 이벤트를 Kafka 토픽으로 내는 {@link IapEventPublisher}(docs/msa.md 4.3, Go판 kafka/kafka.go).
 * {@code IapPublisher} 빈에 넣으면 정기 작업이 부른다. 이름마다 서버 한 대만 낸다.
 *
 * <pre>{@code
 * @Bean IapKafkaPublisher kafkaOut() { return new IapKafkaPublisher(List.of("kafka:9092"), "iapkit.entitlements"); }
 * @Bean IapPublisher kafka(IapKafkaPublisher out) { return new IapPublisher("kafka", out); }
 * }</pre>
 *
 * <p>메시지(Go판과 같다)
 * <ul>
 *   <li>키: 사용자 번호(글자). 같은 사용자의 이벤트는 같은 파티션에 차례대로 들어간다</li>
 *   <li>값: 이벤트 JSON {@code {"id","type","userId","reason","at","cursor"}}(요청 ID가 있으면 requestId)</li>
 *   <li>헤더: event-id, event-type, 있으면 request-id(권한을 바꾼 요청의 X-Request-Id)</li>
 * </ul>
 * 최소 한 번이다. 내고 나서 커서를 적기 전에 죽으면 같은 이벤트가 다시 나간다. 소비자는 event-id로 거른다.
 */
public class IapKafkaPublisher implements IapEventPublisher, AutoCloseable {
    private final Producer<byte[], byte[]> producer;
    private final String topic;
    private final ObjectMapper json = new ObjectMapper();

    public IapKafkaPublisher(List<String> brokers, String topic) {
        this(brokers, topic, Map.of());
    }

    /**
     * config로 TLS·SASL 같은 생산자 설정({@link ProducerConfig})을 더한다.
     * 기본값: 멱등 생산자, 모든 복제본 확인(acks=all), linger.ms=0. 토픽은 미리 만들어 둔다(자동 생성에 기대지 않는다).
     * 멱등을 둔 채 acks를 낮추면 Kafka가 설정 오류를 낸다.
     */
    public IapKafkaPublisher(List<String> brokers, String topic, Map<String, Object> config) {
        this(new KafkaProducer<>(producerConfig(brokers, topic, config), new ByteArraySerializer(), new ByteArraySerializer()), topic);
    }

    IapKafkaPublisher(Producer<byte[], byte[]> producer, String topic) {
        this.producer = producer;
        this.topic = topic;
    }

    static Map<String, Object> producerConfig(List<String> brokers, String topic, Map<String, Object> config) {
        if (brokers == null || brokers.isEmpty() || topic == null || topic.isEmpty()) {
            throw new IllegalArgumentException("kafka: 브로커와 토픽이 있어야 한다");
        }
        Map<String, Object> c = new HashMap<>();
        c.put(ProducerConfig.ACKS_CONFIG, "all");
        c.put(ProducerConfig.ENABLE_IDEMPOTENCE_CONFIG, true);
        c.put(ProducerConfig.LINGER_MS_CONFIG, 0);
        c.putAll(config);
        c.put(ProducerConfig.BOOTSTRAP_SERVERS_CONFIG, String.join(",", brokers));
        return c;
    }

    /**
     * 묶음을 내고 브로커가 모두 받을 때까지 기다린다. 하나라도 실패하면 예외다(키트가 묶음 전체를 다시 낸다).
     * 스레드가 인터럽트되면 인터럽트 표시를 남기고 던진다(키트는 커서를 적지 않는다).
     */
    @Override
    public void publish(List<IapEvents.Event> events) throws Exception {
        List<Future<RecordMetadata>> sent = new ArrayList<>(events.size());
        for (IapEvents.Event ev : events) {
            Future<RecordMetadata> f = producer.send(record(ev));
            sent.add(f);
            // 토픽 정보를 못 받으면 send마다 max.block.ms(기본 60초)를 기다린다. 이미 실패했으면 남은 것은 내지 않는다
            if (f.isDone() && failed(f)) break;
        }
        Exception first = null;
        for (Future<RecordMetadata> f : sent) {
            try {
                f.get();
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw e;
            } catch (ExecutionException e) {
                if (first == null) first = e.getCause() instanceof Exception c ? c : e;
            }
        }
        if (first != null) throw first;
    }

    private static boolean failed(Future<?> done) throws InterruptedException {
        try {
            done.get();
            return false;
        } catch (ExecutionException e) {
            return true;
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw e;
        }
    }

    private ProducerRecord<byte[], byte[]> record(IapEvents.Event ev) throws JsonProcessingException {
        ProducerRecord<byte[], byte[]> r = new ProducerRecord<>(topic, utf8(ev.userId()), json.writeValueAsBytes(ev));
        r.headers().add("event-id", utf8(ev.id()));
        r.headers().add("event-type", utf8(ev.type()));
        if (ev.requestId() != null && !ev.requestId().isEmpty()) r.headers().add("request-id", utf8(ev.requestId()));
        return r;
    }

    private static byte[] utf8(String s) { return s.getBytes(StandardCharsets.UTF_8); }

    /** 남은 요청을 보내고 연결을 닫는다(빈으로 두면 Spring이 부른다) */
    @Override
    public void close() { producer.close(); }
}
