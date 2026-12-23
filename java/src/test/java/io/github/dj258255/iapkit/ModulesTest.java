package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.List;
import java.util.Map;
import java.util.Set;
import javax.sql.DataSource;
import org.junit.jupiter.api.Nested;
import org.junit.jupiter.api.Test;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.datasource.DataSourceTransactionManager;
import org.springframework.jdbc.datasource.DriverManagerDataSource;
import org.springframework.transaction.support.TransactionTemplate;

/** 선택 모듈(spec.md 6.1): Go판 migrate.go · modules_test.go와 같은 규칙 */
class ModulesTest {
    record Env(JdbcTemplate jdbc, TransactionTemplate tx) {}

    static Env env() throws Exception {
        TestDb.Schema s = TestDb.newSchema();
        DataSource ds = new DriverManagerDataSource(s.jdbcUrl(), s.user(), s.password());
        return new Env(new JdbcTemplate(ds), new TransactionTemplate(new DataSourceTransactionManager(ds)));
    }

    @Test
    void modulesFileIsTheSameAsGo() {
        assertEquals(Map.of(9, "ledger", 10, "ledger", 11, "ledger", 15, "events", 16, "events", 18, "events", 19, "web", 20, "web", 21, "web", 22, "web"), IapMigrator.moduleOf());
    }

    @Test
    void planIsTheSameAsGo() {
        // Go판 TestMigrationPlan과 같은 사례
        Map<Integer, String> mod = Map.of(2, "ledger", 4, "events", 5, "events");
        assertEquals(List.of(1, 3, 6), IapMigrator.plan(6, mod, Set.of(), Set.of()));
        assertEquals(List.of(1, 3, 4, 5, 6), IapMigrator.plan(6, mod, Set.of(), Set.of("events")));
        assertEquals(List.of(2), IapMigrator.plan(6, mod, Set.of(1, 3, 6), Set.of("ledger")));
        assertEquals(List.of(5, 6), IapMigrator.plan(6, mod, Set.of(1, 2, 3, 4), Set.of()));
        assertEquals(List.of(), IapMigrator.plan(6, mod, Set.of(1, 2, 3, 4, 5, 6), Set.of()));
    }

    @Test
    void unknownModuleIsRefused() {
        assertThrows(IllegalStateException.class, () -> new IapMigrator(null, null, IapUsers.defaults(), Set.of("ledgr")));
    }

    static int iapTables(JdbcTemplate j) {
        return j.queryForObject("SELECT count(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name LIKE 'iap\\_%'", Integer.class);
    }

    /** DB가 필요한 시험 */
    @Nested
    @RequiresDb
    class Db {
        @Test
        void coreOnlyThenLater() throws Exception {
            Env e = env();
            new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults()).migrate();
            assertEquals(14, iapTables(e.jdbc()), "핵심 테이블만");
            assertFalse(Boolean.TRUE.equals(e.jdbc().queryForObject("SELECT to_regclass('iap_events') IS NOT NULL", Boolean.class)));
            // 보관 정리가 이벤트 모듈 없이 돈다
            new IapRetention(e.jdbc()).purge(true);
            // 나중에 이벤트를 켜고, 다시 설정 없이 돌려도 이벤트는 남는다
            new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults(), Set.of("events")).migrate();
            new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults()).migrate();
            assertEquals(18, iapTables(e.jdbc()));
            new IapRetention(e.jdbc()).purge(true);
            assertEquals(List.of(1, 2, 3, 4, 5, 6, 7, 8, 12, 13, 14, 15, 16, 17, 18, 23),
                    e.jdbc().queryForList("SELECT version FROM iapkit_schema_history ORDER BY 1", Integer.class));
        }

        /** Go판이 핵심만 깐 DB에 Java판이 모듈을 켜도, 반대로 해도 기록이 같다(번호만 보고 판단한다) */
        @Test
        void laterModulesMatchAllAtOnce() throws Exception {
            Env later = env(), all = env();
            new IapMigrator(later.jdbc(), later.tx(), IapUsers.defaults()).migrate();
            new IapMigrator(later.jdbc(), later.tx(), IapUsers.defaults(), Set.of("web", "ledger")).migrate();
            new IapMigrator(later.jdbc(), later.tx(), IapUsers.defaults(), Set.of("events")).migrate();
            new IapMigrator(all.jdbc(), all.tx(), IapUsers.defaults(), IapMigrator.ALL_MODULES).migrate();
            String q = """
                    SELECT table_name, column_name, data_type, is_nullable, coalesce(column_default,'') AS dflt
                    FROM information_schema.columns WHERE table_schema=current_schema() AND table_name LIKE 'iap%' ORDER BY 1, 2""";
            assertEquals(all.jdbc().queryForList(q), later.jdbc().queryForList(q));
            String fn = "SELECT p.proname, md5(p.prosrc) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname=current_schema() ORDER BY 1";
            assertEquals(all.jdbc().queryForList(fn), later.jdbc().queryForList(fn));
            assertEquals(37, iapTables(later.jdbc()));
            assertTrue(later.jdbc().queryForObject("SELECT count(*) FROM iapkit_schema_history", Integer.class) == 23);
        }
    }
}
