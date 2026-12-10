package io.github.dj258255.iapkit;

import java.net.URI;
import java.sql.Connection;
import java.sql.DriverManager;
import java.sql.Statement;
import java.util.concurrent.atomic.AtomicInteger;

/**
 * 시험용 PostgreSQL. 환경 변수 TEST_DATABASE_URL(postgres://user@host:port/db?sslmode=disable 또는 jdbc:postgresql://...)을 쓰고,
 * 없으면 Testcontainers로 PostgreSQL 14를 띄운다. 그것도 안 되면 available()이 false라 시험을 건너뛴다.
 * 시험 클래스마다 스키마를 따로 만들어 서로 섞이지 않는다.
 */
final class TestDb {
    private static final AtomicInteger SEQ = new AtomicInteger();
    private static String baseUrl; // jdbc:postgresql://host:port/db?...
    private static String user;
    private static String password;
    private static boolean resolved;
    private static Object container; // Testcontainers (클래스를 직접 참조하지 않아 없어도 로드된다)

    private TestDb() {}

    static synchronized boolean available() {
        if (!resolved) {
            resolved = true;
            try {
                String env = System.getenv("TEST_DATABASE_URL");
                if (env != null && !env.isBlank()) {
                    parse(env.trim());
                } else {
                    var pg = new org.testcontainers.containers.PostgreSQLContainer<>("postgres:14-alpine");
                    pg.start();
                    container = pg;
                    baseUrl = pg.getJdbcUrl();
                    user = pg.getUsername();
                    password = pg.getPassword();
                }
                try (Connection c = DriverManager.getConnection(baseUrl, user, password)) {
                    c.createStatement().execute("SELECT 1");
                }
            } catch (Throwable t) {
                System.err.println("TestDb unavailable: " + t);
                baseUrl = null;
            }
        }
        return baseUrl != null;
    }

    /** postgres://user:pw@host:port/db?query 를 JDBC 형식으로 바꾼다 */
    static void parse(String url) {
        if (url.startsWith("jdbc:")) {
            baseUrl = url;
            user = System.getenv().getOrDefault("TEST_DATABASE_USER", "");
            password = System.getenv().getOrDefault("TEST_DATABASE_PASSWORD", "");
            return;
        }
        URI u = URI.create(url);
        String info = u.getUserInfo();
        if (info != null) {
            int i = info.indexOf(':');
            user = i < 0 ? info : info.substring(0, i);
            password = i < 0 ? "" : info.substring(i + 1);
        }
        StringBuilder sb = new StringBuilder("jdbc:postgresql://").append(u.getHost());
        if (u.getPort() > 0) sb.append(':').append(u.getPort());
        sb.append(u.getPath());
        String q = u.getQuery();
        if (q != null) {
            // sslmode=disable 같은 값은 JDBC도 같은 이름을 쓴다
            sb.append('?').append(q);
        }
        baseUrl = sb.toString();
    }

    record Schema(String name, String jdbcUrl, String user, String password) {}

    /** 새 스키마를 만들고 앱의 users 테이블을 하나 둔다(앱 마이그레이션 흉내) */
    static Schema newSchema() throws Exception { return newSchema(false); }

    /** uuid가 true면 users.id와 앱 테이블의 user_id가 UUID인 스키마 */
    static Schema newSchema(boolean uuid) throws Exception {
        if (!available()) throw new IllegalStateException("no test database");
        String name = "iapkit_java_" + ProcessHandle.current().pid() + "_" + SEQ.incrementAndGet() + "_" + (System.nanoTime() % 1_000_000);
        try (Connection c = DriverManager.getConnection(baseUrl, user, password); Statement s = c.createStatement()) {
            s.execute("CREATE SCHEMA " + name);
        }
        String url = baseUrl + (baseUrl.contains("?") ? "&" : "?") + "currentSchema=" + name;
        try (Connection c = DriverManager.getConnection(url, user, password); Statement s = c.createStatement()) {
            String t = uuid ? "UUID" : "BIGINT";
            s.execute("CREATE TABLE users (id " + t + " PRIMARY KEY)");
            // 앱이 자기 테이블에 쓴 양만 적는 잔액 시험용 테이블
            s.execute("CREATE TABLE app_wallet (user_id " + t + " PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE, spent INT NOT NULL DEFAULT 0)");
            s.execute("CREATE TABLE app_grant_log (id BIGSERIAL PRIMARY KEY, user_id " + t + ", note TEXT)");
        }
        return new Schema(name, url, user, password);
    }
}
