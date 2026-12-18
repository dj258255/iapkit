package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.sql.Connection;
import java.sql.ResultSet;
import java.util.List;
import javax.sql.DataSource;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;

/**
 * Go판 서버와 Java판 서버가 같은 DB를 쓸 때 맞아야 하는 것 중 SQL로 따라 할 수 있는 것.
 * 두 서버를 실제로 섞어 돌리는 확인은 example/cross-check.sh가 한다(Go 프로그램이 필요하다).
 * 여기서는 Go판이 쓰는 advisory lock 이름과 마이그레이션 기록 모양을 SQL로 흉내 낸다.
 */
class SharedDbTest extends IapTestBase {
    @Autowired IapWorker worker;
    @Autowired DataSource ds;

    /** Go판 notify.go의 iapSweepLock과 같은 문자열이다. 이 잠금을 쥔 서버(Go든 Java든)만 정기 대조를 돈다 */
    static final String GO_SWEEP_LOCK = "iapkit.sweep";

    @Test
    void sweepSkipsWhileAnotherServerHoldsGoSweepLock() throws Exception {
        try (Connection go = ds.getConnection()) {
            // Go 서버가 대조를 도는 중이라고 흉내 낸다: 같은 이름의 세션 advisory lock
            try (var st = go.prepareStatement("SELECT pg_try_advisory_lock(hashtextextended(?, 0))")) {
                st.setString(1, GO_SWEEP_LOCK);
                try (ResultSet rs = st.executeQuery()) {
                    assertTrue(rs.next() && rs.getBoolean(1));
                }
            }
            String skipped = worker.sweepOnce();
            assertTrue(skipped.startsWith("skipped"), "Go가 잠금을 쥐고 있는데 Java가 돌았다: " + skipped);
            try (var st = go.prepareStatement("SELECT pg_advisory_unlock(hashtextextended(?, 0))")) {
                st.setString(1, GO_SWEEP_LOCK);
                st.executeQuery().close();
            }
        }
        assertFalse(worker.sweepOnce().startsWith("skipped"), "잠금을 놓았는데도 Java가 계속 건너뜀");
        // Java가 끝난 뒤 잠금을 남기지 않는다(Go 서버가 바로 이어서 돌 수 있다)
        try (Connection other = ds.getConnection(); var st = other.prepareStatement("SELECT pg_try_advisory_lock(hashtextextended(?, 0))")) {
            st.setString(1, GO_SWEEP_LOCK);
            try (ResultSet rs = st.executeQuery()) {
                assertTrue(rs.next() && rs.getBoolean(1), "Java가 대조 잠금을 놓지 않았다");
            }
            try (var un = other.prepareStatement("SELECT pg_advisory_unlock(hashtextextended(?, 0))")) {
                un.setString(1, GO_SWEEP_LOCK);
                un.executeQuery().close();
            }
        }
    }

    @Test
    void migrationRecordShapeIsTheOneGoWrites() {
        // Go판 migrate.go: CREATE TABLE iapkit_schema_history (version integer PRIMARY KEY, name text NOT NULL, installed_at timestamptz NOT NULL DEFAULT now())
        // 번호가 1부터 빈틈없이 적혀 있어야 서로 이미 한 일을 건너뛰고, 모르는 새 번호가 있으면 시작을 거부한다
        List<String> cols = jdbc.queryForList(
                "SELECT column_name || ':' || data_type FROM information_schema.columns WHERE table_name='iapkit_schema_history' AND table_schema=current_schema() ORDER BY ordinal_position", String.class);
        assertEquals(List.of("version:integer", "name:text", "installed_at:timestamp with time zone"), cols);
        List<Integer> versions = jdbc.queryForList("SELECT version FROM iapkit_schema_history ORDER BY version", Integer.class);
        assertFalse(versions.isEmpty());
        for (int i = 0; i < versions.size(); i++) assertEquals(i + 1, versions.get(i));
    }

    /** 제출 횟수는 DB(iap_rate) 한 곳에서 센다(#100). Go 서버가 이번 1분에 이미 30번 받았으면 Java 서버도 막는다 */
    @Test
    void submitLimitIsSharedWithGo() {
        long user = 900_000_000L + (System.nanoTime() % 1_000_000);
        long other = user + 1;
        // Go판 purchase.go의 iapRateSQL이 30번 센 뒤 남기는 줄과 같다(키는 10진수 글자)
        jdbc.update("INSERT INTO iap_rate(user_key, window_start, hits) VALUES (?, now(), ?) ON CONFLICT (user_key) DO UPDATE SET window_start = now(), hits = EXCLUDED.hits",
                Long.toString(user), IapService.SUBMIT_LIMIT);
        assertFalse(service.allow(user), "Go가 한도를 다 쓴 사용자를 Java가 받았다");
        assertTrue(service.allow(other), "다른 사용자까지 막았다");
        // 창이 지나면 다시 1부터
        jdbc.update("UPDATE iap_rate SET window_start = now() - interval '2 minutes' WHERE user_key = ?", Long.toString(user));
        assertTrue(service.allow(user), "1분이 지났는데 막았다");
        assertEquals(1, jdbc.queryForObject("SELECT hits FROM iap_rate WHERE user_key = ?", Integer.class, Long.toString(user)));
    }
}
