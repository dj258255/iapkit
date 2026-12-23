package io.github.dj258255.iapkit.kafka;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.junit.jupiter.api.Assertions.fail;

import io.github.dj258255.iapkit.IapEventPublisher;
import io.github.dj258255.iapkit.IapEvents;
import io.github.dj258255.iapkit.IapPublisher;
import io.github.dj258255.iapkit.IapPublishers;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.sql.Connection;
import java.sql.DriverManager;
import java.sql.Statement;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.atomic.AtomicInteger;
import org.apache.kafka.clients.admin.Admin;
import org.apache.kafka.clients.admin.NewTopic;
import org.apache.kafka.clients.consumer.ConsumerRecord;
import org.apache.kafka.clients.consumer.KafkaConsumer;
import org.apache.kafka.common.TopicPartition;
import org.apache.kafka.common.serialization.ByteArrayDeserializer;
import org.junit.jupiter.api.AfterAll;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.condition.EnabledIfEnvironmentVariable;
import org.springframework.boot.WebApplicationType;
import org.springframework.boot.autoconfigure.EnableAutoConfiguration;
import org.springframework.boot.builder.SpringApplicationBuilder;
import org.springframework.context.ConfigurableApplicationContext;
import org.springframework.context.annotation.Configuration;
import org.springframework.jdbc.core.JdbcTemplate;

/** 진짜 PostgreSQL과 Kafka가 있어야 한다(Go판 kafka_test.go와 같은 사례). CI의 kafka 작업이 둘 다 띄운다 */
@EnabledIfEnvironmentVariable(named = "TEST_DATABASE_URL", matches = ".+")
@EnabledIfEnvironmentVariable(named = "TEST_KAFKA_BROKERS", matches = ".+")
class IapKafkaRelayTest {
    @Configuration(proxyBeanMethods = false)
    @EnableAutoConfiguration
    static class App {}

    private static final List<String> BROKERS = List.of(System.getenv().getOrDefault("TEST_KAFKA_BROKERS", "").split(","));
    private static final String SCHEMA = "iapkit_kafka_" + ProcessHandle.current().pid() + "_" + (System.nanoTime() % 1_000_000);

    private static ConfigurableApplicationContext app;
    private static JdbcTemplate jdbc;
    private static IapPublishers publishers;
    private static String dbUrl, dbUser, dbPassword;

    /** postgres://user:pw@host:port/db?query 를 JDBC 형식으로 바꾼다 */
    private static void parseDb(String env) {
        if (env.startsWith("jdbc:")) {
            dbUrl = env;
            dbUser = System.getenv().getOrDefault("TEST_DATABASE_USER", "");
            dbPassword = System.getenv().getOrDefault("TEST_DATABASE_PASSWORD", "");
            return;
        }
        URI u = URI.create(env);
        String[] info = u.getUserInfo() == null ? new String[] {""} : u.getUserInfo().split(":", 2);
        dbUser = info[0];
        dbPassword = info.length > 1 ? info[1] : "";
        dbUrl = "jdbc:postgresql://" + u.getHost() + (u.getPort() > 0 ? ":" + u.getPort() : "") + u.getPath() + (u.getQuery() == null ? "" : "?" + u.getQuery());
    }

    private static void sql(String statement) throws Exception {
        try (Connection c = DriverManager.getConnection(dbUrl, dbUser, dbPassword); Statement s = c.createStatement()) {
            s.execute(statement);
        }
    }

    @BeforeAll
    static void start() throws Exception {
        parseDb(System.getenv("TEST_DATABASE_URL").trim());
        sql("CREATE SCHEMA " + SCHEMA);
        sql("CREATE TABLE " + SCHEMA + ".users (id BIGINT PRIMARY KEY)");
        app = new SpringApplicationBuilder(App.class).web(WebApplicationType.NONE).run(
                "--spring.datasource.url=" + dbUrl + (dbUrl.contains("?") ? "&" : "?") + "currentSchema=" + SCHEMA,
                "--spring.datasource.username=" + dbUser, "--spring.datasource.password=" + dbPassword,
                "--spring.datasource.hikari.maximum-pool-size=12", "--spring.main.banner-mode=off",
                "--iapkit.enabled=true", "--iapkit.worker=false", "--iapkit.modules=events");
        jdbc = app.getBean(JdbcTemplate.class);
        publishers = app.getBean(IapPublishers.class);
    }

    @AfterAll
    static void stop() throws Exception {
        if (app != null) app.close();
        if (dbUrl != null) sql("DROP SCHEMA IF EXISTS " + SCHEMA + " CASCADE");
    }

    private static String newTopic() throws Exception {
        String topic = "iapkit-test-" + System.nanoTime();
        try (Admin admin = Admin.create(Map.<String, Object>of("bootstrap.servers", String.join(",", BROKERS)))) {
            admin.createTopics(List.of(new NewTopic(topic, 3, (short) 1))).all().get();
        }
        return topic;
    }

    private static void event(int user) {
        jdbc.query("SELECT iap_event(?, 'grant')", rs -> { }, Integer.toString(user));
    }

    /** 처음 켠 출구는 그때 보이는 끝에서 시작한다(spec.md 14.7). 커서 줄을 먼저 만들고 이벤트를 넣는다 */
    private static void createCursor(IapPublisher p) throws Exception {
        Thread t = new Thread(() -> publishers.run(p));
        t.start();
        long end = System.nanoTime() + 30_000_000_000L;
        while (state(p, "count(*)") == 0) {
            if (System.nanoTime() > end) fail("커서 줄이 생기지 않음");
            Thread.sleep(10);
        }
        stop(List.of(t));
    }

    private static long state(IapPublisher p, String column) {
        List<Long> v = jdbc.queryForList("SELECT " + column + " FROM iap_webhook_state WHERE name=?", Long.class, p.name());
        return v.isEmpty() ? 0 : v.get(0);
    }

    private static void stop(List<Thread> threads) throws InterruptedException {
        threads.forEach(Thread::interrupt);
        for (Thread t : threads) {
            t.join(15_000);
            assertFalse(t.isAlive(), "인터럽트로 끝나지 않음");
        }
    }

    /** 토픽을 처음부터 끝까지 읽는다 */
    private static List<ConsumerRecord<byte[], byte[]>> readAll(String topic) {
        List<ConsumerRecord<byte[], byte[]>> out = new ArrayList<>();
        try (var c = new KafkaConsumer<>(Map.<String, Object>of("bootstrap.servers", String.join(",", BROKERS)), new ByteArrayDeserializer(), new ByteArrayDeserializer())) {
            List<TopicPartition> parts = c.partitionsFor(topic).stream().map(i -> new TopicPartition(topic, i.partition())).toList();
            c.assign(parts);
            c.seekToBeginning(parts);
            Map<TopicPartition, Long> ends = c.endOffsets(parts);
            long deadline = System.nanoTime() + 30_000_000_000L;
            while (parts.stream().anyMatch(p -> c.position(p) < ends.get(p))) {
                if (System.nanoTime() > deadline) fail("토픽을 30초 안에 다 읽지 못함");
                c.poll(Duration.ofMillis(500)).forEach(out::add);
            }
        }
        return out;
    }

    private static String eventId(ConsumerRecord<byte[], byte[]> r) {
        return new String(r.headers().lastHeader("event-id").value(), StandardCharsets.UTF_8);
    }

    // 이벤트를 넣는 동안 중계기를 계속 죽였다 살려도 모든 이벤트가 토픽에 있다.
    // 같은 사용자의 이벤트는 처음 나타난 차례가 커서 차례와 같다(같은 키 → 같은 파티션)
    @Test
    void relaySurvivesRestarts() throws Exception {
        String topic = newTopic();
        try (var kafka = new IapKafkaPublisher(BROKERS, topic)) {
            jdbc.execute("TRUNCATE iap_events, iap_webhook_state");
            createCursor(new IapPublisher("kafka", kafka));
            // 진짜 출구를 감싸 세 번에 한 번, 낸 직후 중계기를 끊는다(커서를 적기 전에 죽기)
            AtomicInteger calls = new AtomicInteger();
            List<Thread> relays = new CopyOnWriteArrayList<>();
            IapEventPublisher crashing = events -> {
                kafka.publish(events);
                if (calls.incrementAndGet() % 3 == 0) {
                    relays.forEach(Thread::interrupt);
                    Thread.currentThread().interrupt();
                }
            };
            IapPublisher p = new IapPublisher("kafka", crashing);

            // 이벤트를 넣는 쪽: 사용자 7명에게 300건
            int users = 7, total = 300;
            Throwable[] writeError = new Throwable[1];
            Thread writer = new Thread(() -> {
                try {
                    for (int i = 0; i < total; i++) {
                        event(1 + i % users);
                        if (i % 25 == 0) Thread.sleep(20);
                    }
                } catch (Throwable t) {
                    writeError[0] = t;
                }
            });
            writer.start();

            // 중계기: 켜고, 잠깐 돌리고, 죽이기를 되풀이한다. 둘을 함께 돌려 한 대만 내는지도 본다
            int restarts = 0;
            long deadline = System.nanoTime() + 90_000_000_000L;
            while (true) {
                relays.clear();
                for (int i = 0; i < 2; i++) relays.add(new Thread(() -> publishers.run(p)));
                relays.forEach(Thread::start);
                Thread.sleep(50 + restarts % 4 * 40);
                stop(relays);
                restarts++;
                long delivered = state(p, "delivered");
                if (restarts >= 10 && delivered >= total) break;
                if (System.nanoTime() > deadline) fail("90초 안에 다 내지 못함: " + delivered + "/" + total + ", 다시 켜기 " + restarts + "번, 시도 " + state(p, "attempts"));
            }
            writer.join(30_000);
            assertEquals(null, writeError[0]);
            assertTrue(calls.get() >= 3, "낸 직후 죽인 적이 없음");

            var got = readAll(topic);
            Set<String> seen = new HashSet<>();
            Map<String, long[]> last = new HashMap<>();
            Map<String, Integer> partitionOf = new HashMap<>();
            for (var r : got) {
                String user = new String(r.key(), StandardCharsets.UTF_8);
                Integer part = partitionOf.putIfAbsent(user, r.partition());
                assertTrue(part == null || part == r.partition(), "사용자 " + user + "가 두 파티션에 있음");
                if (!seen.add(eventId(r))) continue;
                String value = new String(r.value(), StandardCharsets.UTF_8);
                assertTrue(value.contains("\"userId\":\"" + user + "\""), value);
                String cursor = value.split("\"cursor\":\"", 2)[1].split("\"", 2)[0];
                long[] c = {Long.parseLong(cursor.split("\\.")[0]), Long.parseLong(cursor.split("\\.")[1])};
                long[] prev = last.put(user, c);
                assertTrue(prev == null || c[0] > prev[0] || (c[0] == prev[0] && c[1] > prev[1]), "사용자 " + user + "의 차례가 뒤집힘: " + cursor);
            }
            assertEquals(total, jdbc.queryForObject("SELECT count(*) FROM iap_events", Integer.class));
            assertEquals(total, seen.size(), "토픽의 서로 다른 이벤트");
            assertEquals(7, last.size());
            System.out.println("다시 켜기 " + restarts + "번, 낸 직후 죽이기 " + calls.get() / 3 + "번, 토픽 메시지 " + got.size() + "건(서로 다른 것 " + seen.size() + "건)");
        }
    }

    // 서버 여러 대가 run을 돌려도 한 대만 낸다: 이벤트마다 정확히 한 번
    @Test
    void oneSender() throws Exception {
        String topic = newTopic();
        try (var kafka = new IapKafkaPublisher(BROKERS, topic)) {
            IapPublisher p = new IapPublisher("one-sender", kafka);
            createCursor(p);
            long before = state(p, "delivered");
            for (int i = 0; i < 250; i++) event(100 + i % 5); // 묶음(100) 셋
            List<Thread> threads = new ArrayList<>();
            for (int i = 0; i < 5; i++) threads.add(new Thread(() -> publishers.run(p)));
            threads.forEach(Thread::start);
            long deadline = System.nanoTime() + 30_000_000_000L;
            while (state(p, "delivered") - before < 250) {
                if (System.nanoTime() > deadline) fail("30초 안에 250건을 내지 못함");
                Thread.sleep(50);
            }
            Thread.sleep(1500); // 한 바퀴(1초) 더 돌아도 다시 내지 않는다
            stop(threads);
            var got = readAll(topic);
            assertEquals(250, got.size());
            assertEquals(250, got.stream().map(IapKafkaRelayTest::eventId).distinct().count());
        }
    }
}
