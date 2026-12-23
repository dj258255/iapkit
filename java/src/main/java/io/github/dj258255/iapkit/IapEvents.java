package io.github.dj258255.iapkit;

import com.fasterxml.jackson.annotation.JsonValue;
import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.time.Duration;
import java.time.Instant;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Consumer;
import javax.sql.DataSource;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.jdbc.core.JdbcTemplate;

/**
 * 권한 변경 이벤트(spec.md 14장, Go판 events.go). 넣는 일은 DB 트리거가 한다(migrations/015_events.sql).
 * 여기는 꺼내 가기({@link #events}), 계정 삭제 이벤트({@link #userDeleted}), 정기 대조가 부르는 만료·정리만 있다.
 *
 * <p>꺼내 가기의 순서와 커서: (tx_id, seq). 끝난 트랜잭션(tx_id &lt; 지금 스냅숏의 xmin)의 줄만 내준다.
 * seq는 받은 순서라 커밋 순서와 다르다. seq로만 이어 읽으면 늦게 커밋된 줄을 건너뛴다(spec.md 14.3).
 */
public class IapEvents {
    private static final Logger log = LoggerFactory.getLogger(IapEvents.class);

    static final String TYPE = "entitlements.changed";
    static final int PAGE_DEFAULT = 100;
    static final int PAGE_MAX = 500;
    static final Duration KEEP_DEFAULT = Duration.ofDays(30);
    static final Duration KEEP_MIN = Duration.ofDays(1);
    static final int PURGE_BATCH = 1000;

    private final JdbcTemplate jdbc;
    private final DataSource ds;
    private final IapUsers users;
    private final Duration keep;
    private volatile Consumer<IapAlertEvent> alerts = a -> { };
    private volatile boolean moduleOn;

    public IapEvents(JdbcTemplate jdbc, IapUsers users, Duration keep) {
        this.jdbc = jdbc;
        this.ds = jdbc.getDataSource();
        this.users = users;
        this.keep = keep;
    }

    /** 경보를 받을 곳(자동 설정이 Spring 이벤트로 잇는다). 로그에는 늘 남는다 */
    void onAlert(Consumer<IapAlertEvent> alerts) { this.alerts = alerts; }

    void alert(String key, String message) {
        log.error("iap alert: {}", message);
        try {
            alerts.accept(new IapAlertEvent(key, message));
        } catch (RuntimeException e) {
            log.warn("iap alert listener failed: {}", e.toString());
        }
    }

    // ---- 값 ----

    /** 이벤트 한 건. 권한 목록은 싣지 않는다. 받는 쪽은 지금 상태를 다시 읽는다(IapLedger.entitlements, GET /iap/me) */
    public record Event(String id, String type, String userId, String reason, Instant at, String cursor, String requestId) {
        /** JSON 모양은 Go판 Event와 같다: id, type, userId, reason, at(RFC 3339), cursor, 요청 ID가 있으면 requestId */
        @JsonValue
        public Map<String, Object> toJson() {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("id", id);
            m.put("type", type);
            m.put("userId", userId);
            m.put("reason", reason);
            m.put("at", rfc3339(at));
            m.put("cursor", cursor);
            if (requestId != null && !requestId.isEmpty()) m.put("requestId", requestId);
            return m;
        }
    }

    /** 한 번 꺼낸 결과. next는 다음 요청의 after다(꺼낸 것이 없으면 받은 after 그대로) */
    public record EventPage(List<Event> events, String next, boolean hasMore) {}

    /** 받은 커서의 자리가 보존 기간 정리로 사라졌다(HTTP로 내주면 410). 받는 쪽은 캐시를 모두 버리고 처음부터 다시 읽는다 */
    public static class ExpiredException extends RuntimeException {
        public ExpiredException() { super("iapkit: 이벤트 커서가 보존 기간을 지났다"); }
    }

    /** 커서 모양이 틀렸다(HTTP로 내주면 400) */
    public static class BadCursorException extends RuntimeException {
        public BadCursorException() { super("iapkit: 이벤트 커서 모양이 틀렸다"); }
    }

    /** 이벤트 모듈(015)이 깔리지 않았다 */
    public static class ModuleOffException extends IllegalStateException {
        public ModuleOffException() { super("iapkit: 이벤트 모듈이 꺼져 있다(iapkit.modules=events)"); }
    }

    record Cursor(long tx, long seq) {
        @Override public String toString() { return tx + "." + seq; }

        boolean less(Cursor o) { return tx < o.tx || (tx == o.tx && seq < o.seq); }

        static Cursor parse(String s) {
            if (s == null || s.isEmpty()) return new Cursor(0, 0);
            int i = s.indexOf('.');
            if (i < 0) throw new BadCursorException();
            try {
                long tx = Long.parseLong(s.substring(0, i));
                long seq = Long.parseLong(s.substring(i + 1));
                if (tx < 0 || seq < 0) throw new BadCursorException();
                return new Cursor(tx, seq);
            } catch (NumberFormatException e) {
                throw new BadCursorException();
            }
        }
    }

    static final DateTimeFormatter RFC3339 = DateTimeFormatter.ofPattern("yyyy-MM-dd'T'HH:mm:ss").withZone(ZoneOffset.UTC);

    /** Go의 time.RFC3339Nano와 같은 글자(소수 끝의 0은 뗀다) */
    static String rfc3339(Instant t) {
        String base = RFC3339.format(t);
        int nanos = t.getNano();
        if (nanos == 0) return base + "Z";
        String frac = String.format("%09d", nanos).replaceAll("0+$", "");
        return base + "." + frac + "Z";
    }

    // ---- 꺼내 가기 ----

    /** 이벤트 모듈이 깔렸는지. 깔린 것만 기억한다(모듈은 지우지 않는다). 깔리지 않았으면 매번 다시 묻는다 */
    boolean moduleOn() {
        if (moduleOn) return true;
        boolean on = Boolean.TRUE.equals(jdbc.queryForObject("SELECT to_regclass('iap_events') IS NOT NULL", Boolean.class));
        if (on) moduleOn = true;
        return on;
    }

    /**
     * after 다음의 이벤트를 limit개까지 준다. after가 비었으면 보관된 가장 앞부터다. limit이 0 이하면 100, 500보다 크면 500이다.
     * 같은 after로 두 번 읽으면 같은 결과다(그사이 끝난 트랜잭션의 이벤트가 뒤에 붙을 수는 있다).
     * 데이터베이스 어디선가 끝나지 않은 트랜잭션이 있으면 그 뒤의 이벤트는 그것이 끝날 때까지 나오지 않는다. 잃지는 않는다.
     *
     * @throws BadCursorException 커서 모양이 틀렸다
     * @throws ExpiredException 커서의 자리가 보존 기간 정리로 사라졌다
     * @throws ModuleOffException 이벤트 모듈이 없다
     */
    public EventPage events(String after, int limit) {
        if (!moduleOn()) throw new ModuleOffException();
        Cursor cur = Cursor.parse(after);
        if (limit <= 0) limit = PAGE_DEFAULT;
        if (limit > PAGE_MAX) limit = PAGE_MAX;
        boolean hasAfter = after != null && !after.isEmpty();
        List<Event> out = new ArrayList<>();
        String next = after == null ? "" : after;
        boolean more = false;
        // 정리 기준선과 줄을 같은 스냅숏에서 본다. 사이에 정리가 돌아 커서 뒤의 줄이 지워지는 것을 놓치지 않게
        try (Connection c = ds.getConnection()) {
            c.setAutoCommit(false);
            c.setTransactionIsolation(Connection.TRANSACTION_REPEATABLE_READ);
            c.setReadOnly(true);
            try {
                Cursor purged;
                try (PreparedStatement ps = c.prepareStatement("SELECT tx_id, seq FROM iap_event_marks WHERE name='purged'"); ResultSet rs = ps.executeQuery()) {
                    rs.next();
                    purged = new Cursor(rs.getLong(1), rs.getLong(2));
                }
                if (hasAfter && cur.less(purged)) throw new ExpiredException();
                try (PreparedStatement ps = c.prepareStatement("SELECT tx_id, seq, event_id::text, user_id, reason, created_at, COALESCE(request_id, '') FROM iap_events"
                        + " WHERE (tx_id, seq) > (?, ?) AND tx_id < txid_snapshot_xmin(txid_current_snapshot())"
                        + " ORDER BY tx_id, seq LIMIT ?")) {
                    ps.setLong(1, cur.tx());
                    ps.setLong(2, cur.seq());
                    ps.setInt(3, limit + 1);
                    try (ResultSet rs = ps.executeQuery()) {
                        while (rs.next()) {
                            if (out.size() == limit) {
                                more = true;
                                break;
                            }
                            String cs = new Cursor(rs.getLong(1), rs.getLong(2)).toString();
                            out.add(new Event(rs.getString(3), TYPE, rs.getString(4), rs.getString(5), rs.getObject(6, java.time.OffsetDateTime.class).toInstant(), cs, rs.getString(7)));
                            next = cs;
                        }
                    }
                }
            } finally {
                c.rollback();
                c.setReadOnly(false);
            }
        } catch (SQLException e) {
            throw new org.springframework.jdbc.UncategorizedSQLException("iap events", null, e);
        }
        return new EventPage(List.copyOf(out), next, more);
    }

    /** 지금 꺼내 갈 수 있는 마지막 이벤트의 커서(Go판 eventTail). 없으면 빈 값(처음부터). 아직 끝나지 않은 트랜잭션의 줄은 모두 이보다 뒤에 온다 */
    static String tail(Connection c) throws SQLException {
        try (PreparedStatement ps = c.prepareStatement("SELECT tx_id, seq FROM iap_events WHERE tx_id < txid_snapshot_xmin(txid_current_snapshot())"
                + " ORDER BY tx_id DESC, seq DESC LIMIT 1"); ResultSet rs = ps.executeQuery()) {
            return rs.next() ? new Cursor(rs.getLong(1), rs.getLong(2)).toString() : "";
        }
    }

    /**
     * 앱이 자기 사용자 줄을 지우는 트랜잭션에서 부른다(spec.md 15.4, Go판 UserDeleted). 이벤트 reason "delete"를 쓴다.
     * 다른 서비스가 그 사용자의 권한 캐시를 지우게 한다. 이벤트를 쓰지 않는 앱은 부를 필요가 없다.
     * user는 사용자 테이블의 ID 칸 종류에 맞춘다(lockUser와 같다). 앱의 트랜잭션에 그대로 참여한다.
     */
    public void userDeleted(Object user) {
        Object u = users.userOf(user);
        String text = String.valueOf(u).toLowerCase(java.util.Locale.ROOT);
        if (u instanceof Long l && l <= 0) throw new IllegalArgumentException("iapkit: 사용자 번호가 비었다");
        // 이벤트 모듈이 없으면 알릴 곳이 없다. 확인은 앱의 트랜잭션 안에서 한다(같은 스냅숏)
        if (!Boolean.TRUE.equals(jdbc.queryForObject("SELECT to_regclass('iap_events') IS NOT NULL", Boolean.class))) return;
        jdbc.query("SELECT iap_event(?, 'delete')", rs -> { }, text);
    }

    // ---- 정기 작업 ----

    /** 이벤트 보존 기간. 설정이 없으면 30일, 1일보다 짧으면 1일(Go판 eventKeep) */
    public Duration keep() {
        if (keep == null || keep.isZero()) return KEEP_DEFAULT;
        if (keep.compareTo(KEEP_MIN) < 0) return KEEP_MIN;
        return keep;
    }

    /** 정기 대조가 1분마다 부른다. 지난 기준선과 지금 사이에 끝난 구독·지급의 주인에게 expire를 쓴다 */
    int expire() {
        if (!moduleOn()) return 0;
        Integer n = jdbc.queryForObject("SELECT iap_events_expire()", Integer.class);
        return n == null ? 0 : n;
    }

    /** 보존 기간이 지난 이벤트를 앞에서부터 지운다(하루에 한 번, 보존 정리 안에서). 지운 줄 수 */
    long purge() {
        if (!moduleOn()) return 0;
        long total = 0;
        for (int i = 0; i < 100; i++) { // 한 번에 1000줄씩, 많아야 10만 줄
            Long n = jdbc.queryForObject("SELECT iap_events_purge(make_interval(secs => ?), ?)", Long.class, (double) keep().toSeconds(), PURGE_BATCH);
            long k = n == null ? 0 : n;
            total += k;
            if (k < PURGE_BATCH) break;
        }
        return total;
    }
}
