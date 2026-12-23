package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.IapEvents.EventPage;
import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Timestamp;
import java.time.Instant;
import javax.sql.DataSource;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 이벤트 출구(웹훅, {@link IapEventPublisher})가 함께 쓰는 부분(Go판 outlet.go): 받는 곳마다 한 서버만 돌게 잠그고,
 * 커서를 읽고, 다음 묶음을 꺼낸다. 출구의 커서는 모두 iap_webhook_state에 있다(이름은 웹훅과 출구를 통틀어 겹치면 안 된다).
 */
final class IapOutlet {
    private static final Logger log = LoggerFactory.getLogger(IapOutlet.class);
    private static final String LOCK = "hashtextextended('iapkit.webhook:' || current_schema() || ':' || ?, 0)";

    private final DataSource ds;
    private final IapEvents events;

    IapOutlet(DataSource ds, IapEvents events) {
        this.ds = ds;
        this.events = events;
    }

    /** 상태 줄 */
    record State(String cursor, int attempts, Instant nextAt) {}

    /**
     * 한 바퀴의 앞부분이 잡은 것. 닫으면 잠금을 풀고 연결을 돌려준다.
     * 트랜잭션은 열지 않는다(자동 커밋 연결). 열린 트랜잭션은 스냅숏 xmin을 붙잡아 모든 출구의 꺼내 가기를 늦춘다(spec.md 14.3).
     */
    static final class Lease implements AutoCloseable {
        final Connection conn;
        final String name;
        State state;
        EventPage page;

        Lease(Connection conn, String name) {
            this.conn = conn;
            this.name = name;
        }

        @Override
        public void close() {
            try {
                try (PreparedStatement ps = conn.prepareStatement("SELECT pg_advisory_unlock(" + LOCK + ")")) {
                    ps.setString(1, name);
                    ps.execute();
                }
            } catch (SQLException e) {
                log.debug("iap outlet unlock {}: {}", name, e.toString()); // 연결이 끊겼으면 DB가 이미 풀었다
            } finally {
                try {
                    conn.close();
                } catch (SQLException e) {
                    log.debug("iap outlet close {}: {}", name, e.toString());
                }
            }
        }

        int update(String sql, Object... args) throws SQLException {
            try (PreparedStatement ps = conn.prepareStatement(sql)) {
                for (int i = 0; i < args.length; i++) ps.setObject(i + 1, args[i]);
                return ps.executeUpdate();
            }
        }
    }

    /**
     * 한 바퀴의 앞부분이다.
     * <ul>
     *   <li>연결 하나에서 세션 advisory lock을 pg_try로 잡는다. 못 잡으면(다른 서버가 도는 중) null</li>
     *   <li>다시 보낼 시각 전이거나 보낼 것이 없으면 null</li>
     *   <li>보존 기간을 넘겨 뒤처졌으면 지금 끝으로 넘기고 경보를 남긴다(null)</li>
     * </ul>
     * null이 아니면 호출한 쪽이 닫아야 한다.
     */
    Lease begin(String kind, String name, int batch) throws SQLException {
        Connection c = ds.getConnection();
        Lease lease = null;
        try {
            boolean got;
            try (PreparedStatement ps = c.prepareStatement("SELECT pg_try_advisory_lock(" + LOCK + ")")) {
                ps.setString(1, name);
                try (ResultSet rs = ps.executeQuery()) {
                    got = rs.next() && rs.getBoolean(1);
                }
            }
            if (!got) {
                c.close();
                return null;
            }
            lease = new Lease(c, name);
            lease.state = load(c, name);
            if (Instant.now().isBefore(lease.state.nextAt())) {
                lease.close();
                return null;
            }
            try {
                lease.page = events.events(lease.state.cursor(), batch);
            } catch (IapEvents.ExpiredException e) {
                String tail = IapEvents.tail(c);
                events.alert(kind + ":" + name, kind + " " + name + " fell behind event retention: skipped to now, receivers must reload all users");
                lease.update("UPDATE iap_webhook_state SET cursor=?, attempts=0, next_at=now(), failing_since=NULL, updated_at=now() WHERE name=?", tail, name);
                lease.close();
                return null;
            }
            if (lease.page.events().isEmpty()) {
                lease.close();
                return null;
            }
            return lease;
        } catch (SQLException | RuntimeException e) {
            if (lease != null) lease.close();
            else c.close();
            throw e;
        }
    }

    /** 상태 줄을 읽는다. 처음 켠 출구는 지금 끝에서 시작한다(지난 30일을 한꺼번에 보내지 않는다). 받는 쪽은 처음 붙을 때 권한을 한 번 모두 읽어 둔다 */
    static State load(Connection c, String name) throws SQLException {
        try (PreparedStatement ps = c.prepareStatement("SELECT cursor, attempts, next_at FROM iap_webhook_state WHERE name=?")) {
            ps.setString(1, name);
            try (ResultSet rs = ps.executeQuery()) {
                if (rs.next()) return new State(rs.getString(1), rs.getInt(2), rs.getTimestamp(3).toInstant());
            }
        }
        String tail = IapEvents.tail(c);
        try (PreparedStatement ps = c.prepareStatement("INSERT INTO iap_webhook_state(name, cursor) VALUES (?,?)"
                + " ON CONFLICT (name) DO UPDATE SET name=EXCLUDED.name RETURNING cursor, attempts, next_at")) {
            ps.setString(1, name);
            ps.setString(2, tail);
            try (ResultSet rs = ps.executeQuery()) {
                rs.next();
                Timestamp t = rs.getTimestamp(3);
                return new State(rs.getString(1), rs.getInt(2), t.toInstant());
            }
        }
    }
}
