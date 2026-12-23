package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.util.List;
import java.util.Map;
import javax.sql.DataSource;
import org.junit.jupiter.api.Test;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.datasource.DataSourceTransactionManager;
import org.springframework.jdbc.datasource.DriverManagerDataSource;
import org.springframework.transaction.support.TransactionTemplate;

/** 사용자 번호 UUID 설정의 마이그레이션을 DB에서 본다. Go판이 만드는 모양은 Go판의 규칙(migrate.go)을 시험 안에서 따로 써서 손으로 만든다 */
@RequiresDb
class UuidMigrationDbTest {
    static String read(IapMigrator.MigrationFile f) throws Exception { return UuidMigrationTest.read(f); }

    static String goRender(String sql, String ref, boolean uuid) { return UuidMigrationTest.goRender(sql, ref, uuid); }

    // ---- DB ----

    record Env(JdbcTemplate jdbc, TransactionTemplate tx) {}

    Env env(boolean uuid) throws Exception {
        TestDb.Schema s = TestDb.newSchema(uuid);
        DataSource ds = new DriverManagerDataSource(s.jdbcUrl(), s.user(), s.password());
        return new Env(new JdbcTemplate(ds), new TransactionTemplate(new DataSourceTransactionManager(ds)));
    }

    /** 칸 모양 전체(표, 칸, 타입, NULL 허용, 기본값)와 제약 이름·종류를 뽑는다 */
    List<Map<String, Object>> shape(JdbcTemplate j) {
        return j.queryForList("""
                SELECT table_name, column_name, data_type, is_nullable, coalesce(column_default,'') AS dflt
                FROM information_schema.columns WHERE table_schema=current_schema() AND table_name LIKE 'iap%' ORDER BY 1, 2""");
    }

    List<Map<String, Object>> constraints(JdbcTemplate j) {
        return j.queryForList("""
                SELECT conrelid::regclass::text AS tbl, contype::text AS kind, regexp_replace(pg_get_constraintdef(oid), 'public\\.|"', '', 'g') AS def
                FROM pg_constraint WHERE connamespace = current_schema()::regnamespace AND conrelid::regclass::text LIKE 'iap%' ORDER BY 1, 2, 3""");
    }

    @Test
    void javaUuidMigrationMatchesWhatGoWouldCreate() throws Exception {
        Env java = env(true), go = env(true);
        new IapMigrator(java.jdbc(), java.tx(), IapUsers.of(null, null, "UUID"), IapMigrator.ALL_MODULES).migrate();
        // Go판은 {{users}}를 채우고 user_id 칸만 UUID로 바꾼 SQL을 실행하고 (번호, 파일 이름)을 기록한다. 같은 일을 손으로 한다
        go.jdbc().execute("CREATE TABLE iapkit_schema_history (version integer PRIMARY KEY, name text NOT NULL, installed_at timestamptz NOT NULL DEFAULT now())");
        for (var f : IapMigrator.files()) {
            go.jdbc().execute(goRender(read(f), "users(id)", true));
            go.jdbc().update("INSERT INTO iapkit_schema_history(version, name) VALUES (?,?)", f.version(), f.name());
        }
        assertEquals(shape(go.jdbc()), shape(java.jdbc()));
        assertEquals(constraints(go.jdbc()), constraints(java.jdbc()));
        assertEquals(go.jdbc().queryForList("SELECT version, name FROM iapkit_schema_history ORDER BY 1"),
                java.jdbc().queryForList("SELECT version, name FROM iapkit_schema_history ORDER BY 1"));
        assertEquals(10, java.jdbc().queryForObject("SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name LIKE 'iap\\_%' AND column_name='user_id' AND data_type='uuid'", Integer.class));
        // Go판이 만든 UUID DB에 Java판을 붙이면 아무것도 다시 돌리지 않고 지나간다
        new IapMigrator(go.jdbc(), go.tx(), IapUsers.of(null, null, "UUID"), IapMigrator.ALL_MODULES).migrate();
        assertEquals(23, go.jdbc().queryForObject("SELECT count(*) FROM iapkit_schema_history", Integer.class));
        // 반대로 Java판이 만든 DB에 Go판 방식으로 다시 와도 기록이 같아 건너뛴다(번호만 보고 판단한다)
        assertEquals(List.of(1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23), java.jdbc().queryForList("SELECT version FROM iapkit_schema_history ORDER BY 1", Integer.class));
    }

    @Test
    void defaultMigrationShapeUnchangedAndIdTypeDoesNotAlterExistingTables() throws Exception {
        Env bigint = env(false);
        new IapMigrator(bigint.jdbc(), bigint.tx(), IapUsers.defaults(), IapMigrator.ALL_MODULES).migrate();
        assertEquals(10, bigint.jdbc().queryForObject("SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name LIKE 'iap\\_%' AND column_name='user_id' AND data_type='bigint'", Integer.class));
        // 이미 BIGINT로 만든 DB에 설정만 UUID로 바꿔도 이미 적용한 번호는 다시 돌리지 않으므로 칸은 그대로다(Go판과 같다)
        new IapMigrator(bigint.jdbc(), bigint.tx(), IapUsers.of(null, null, "UUID"), IapMigrator.ALL_MODULES).migrate();
        assertEquals(10, bigint.jdbc().queryForObject("SELECT count(*) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name LIKE 'iap\\_%' AND column_name='user_id' AND data_type='bigint'", Integer.class));
        // BIGINT 사용자 테이블에 UUID 설정으로 처음 마이그레이션하면 FK 타입이 맞지 않아 실패한다(조용히 맞지 않는 DB를 만들지 않는다)
        Env mismatch = env(false);
        var ex = assertThrows(IllegalStateException.class, () -> new IapMigrator(mismatch.jdbc(), mismatch.tx(), IapUsers.of(null, null, "UUID"), IapMigrator.ALL_MODULES).migrate());
        assertTrue(ex.getMessage().contains("001_iap.sql"), ex.getMessage());
    }
}
