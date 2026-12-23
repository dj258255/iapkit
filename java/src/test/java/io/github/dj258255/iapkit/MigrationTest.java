package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.nio.charset.StandardCharsets;
import java.sql.Connection;
import java.sql.DriverManager;
import java.util.List;
import javax.sql.DataSource;
import org.junit.jupiter.api.Test;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.datasource.DriverManagerDataSource;
import org.springframework.jdbc.datasource.DataSourceTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/** 마이그레이션 실행기: Go판과 같은 규칙(번호만 기록, {{users}}, 한 번만 적용, 새 번호가 있으면 거부) */
@RequiresDb
class MigrationTest {
    record Env(JdbcTemplate jdbc, TransactionTemplate tx) {}

    Env env() throws Exception {
        TestDb.Schema s = TestDb.newSchema();
        DataSource ds = new DriverManagerDataSource(s.jdbcUrl(), s.user(), s.password());
        return new Env(new JdbcTemplate(ds), new TransactionTemplate(new DataSourceTransactionManager(ds)));
    }

    @Test
    void appliesAllFilesOnceAndRecordsVersionsLikeGo() throws Exception {
        Env e = env();
        IapMigrator m = new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults(), IapMigrator.ALL_MODULES);
        m.migrate();
        m.migrate(); // 두 번 불러도 같다
        List<String> names = e.jdbc().queryForList("SELECT name FROM iapkit_schema_history ORDER BY version", String.class);
        assertEquals(List.of("001_iap.sql", "002_notices.sql", "003_plans.sql", "004_intents.sql", "005_order_id.sql", "006_subscription_edge_cases.sql", "007_withdrawn_archive.sql", "008_extensions.sql", "009_ledger.sql", "010_recon.sql", "011_ledger_fees.sql", "012_next_product.sql", "013_service_period.sql", "014_grants.sql", "015_events.sql", "016_webhooks.sql", "017_rate.sql", "018_event_request_id.sql", "019_web_payments.sql", "020_apple_external.sql", "021_google_external.sql", "022_apple_external_lines.sql", "023_partial_refund.sql"), names);
        // 009가 장부 테이블 넷(iap_periods, iap_period_log, iap_journal, iap_journal_lines)을, 010이 대사 테이블 셋(iap_recon_reports, iap_recon_lines, iap_recon_items)을 더했다. 011은 칸과 제약만 바꾼다
        assertEquals(37, e.jdbc().queryForObject("SELECT count(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name LIKE 'iap\\_%'", Integer.class)); // 015가 iap_events, iap_event_marks를, 016이 iap_webhook_state, iap_webhook_failed를, 017이 iap_rate를, 019가 웹 결제 테이블 7개를, 020이 외부 구매 보고 테이블 3개를, 021이 구글 외부 거래 테이블 2개를 더함
        // 최종 열 모양: 004가 대상용 계정 연결 값 열을 지웠고 005가 order_id를 더했다
        assertEquals(0, e.jdbc().queryForObject("SELECT count(*) FROM information_schema.columns WHERE table_name='iap_account_tokens' AND column_name='target' AND table_schema=current_schema()", Integer.class));
        assertEquals(1, e.jdbc().queryForObject("SELECT count(*) FROM information_schema.columns WHERE table_name='iap_purchases' AND column_name='order_id' AND table_schema=current_schema()", Integer.class));
        // 006이 구독 예외 상황 칸(결제 재시도, 혜택, 가격 인상)을 더했다. 채우는 쪽은 EdgeCasesTest가 본다
        assertEquals(4, e.jdbc().queryForObject("SELECT count(*) FROM information_schema.columns WHERE table_name='iap_subscriptions' AND column_name IN ('billing_retry','offer_kind','price_change','price_change_deadline') AND table_schema=current_schema()", Integer.class));
    }

    @Test
    void javaAppliedDbLooksLikeGoAppliedDb() throws Exception {
        // Go판은 {{users}}를 users(id)로 바꿔 같은 파일을 한 문서로 실행하고 (번호, 파일 이름)을 기록한다. 같은 일을 손으로 하고 Java 실행기를 붙인다
        Env e = env();
        e.jdbc().execute("CREATE TABLE iapkit_schema_history (version integer PRIMARY KEY, name text NOT NULL, installed_at timestamptz NOT NULL DEFAULT now())");
        var files = IapMigrator.files();
        for (var f : files) {
            String sql = new String(f.resource().getInputStream().readAllBytes(), StandardCharsets.UTF_8).replace("{{users}}", "users(id)");
            e.jdbc().execute(sql);
            e.jdbc().update("INSERT INTO iapkit_schema_history(version, name) VALUES (?,?)", f.version(), f.name());
        }
        new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults(), IapMigrator.ALL_MODULES).migrate(); // 이미 적용한 것은 건너뛴다(오류 없음)
        assertEquals(23, e.jdbc().queryForObject("SELECT count(*) FROM iapkit_schema_history", Integer.class));
    }

    @Test
    void refusesWhenDbHasNewerMigrations() throws Exception {
        Env e = env();
        IapMigrator m = new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults(), IapMigrator.ALL_MODULES);
        m.migrate();
        e.jdbc().update("INSERT INTO iapkit_schema_history(version, name) VALUES (99, '099_future.sql')");
        var ex = assertThrows(IllegalStateException.class, m::migrate);
        assertTrue(ex.getMessage().contains("newer migrations"));
    }

    @Test
    void usesConfiguredUsersTable() throws Exception {
        Env e = env();
        e.jdbc().execute("CREATE TABLE members (member_id BIGINT PRIMARY KEY)");
        new IapMigrator(e.jdbc(), e.tx(), IapUsers.of("members", "member_id"), IapMigrator.ALL_MODULES).migrate();
        e.jdbc().update("INSERT INTO members(member_id) VALUES (1)");
        e.jdbc().update("INSERT INTO iap_account_tokens(token, user_id) VALUES (gen_random_uuid_stub(), 1)".replace("gen_random_uuid_stub()", "'11111111-1111-1111-1111-111111111111'::uuid"));
        e.jdbc().update("DELETE FROM members WHERE member_id=1");
        assertEquals(0, e.jdbc().queryForObject("SELECT count(*) FROM iap_account_tokens", Integer.class), "FK가 members를 가리켜 CASCADE로 지워진다");
    }

    @Test
    void concurrentMigrateAppliesOnce() throws Exception {
        Env e = env();
        var pool = java.util.concurrent.Executors.newFixedThreadPool(4);
        List<java.util.concurrent.Future<?>> fs = new java.util.ArrayList<>();
        for (int i = 0; i < 4; i++) fs.add(pool.submit(() -> new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults(), IapMigrator.ALL_MODULES).migrate()));
        for (var f : fs) f.get();
        pool.shutdown();
        assertEquals(23, e.jdbc().queryForObject("SELECT count(*) FROM iapkit_schema_history", Integer.class));
    }

    @Test
    void seedIsInsertOnly() throws Exception {
        Env e = env();
        new IapMigrator(e.jdbc(), e.tx(), IapUsers.defaults(), IapMigrator.ALL_MODULES).migrate();
        var seeder = new IapCatalogSeeder(e.jdbc(), e.tx());
        var cat = new IapCatalog(List.of(new IapCatalog.Subscription("apple", "pro", "plus")), List.of(new IapCatalog.OneTime("apple", "coins", 100)),
                List.of(new IapCatalog.Plan("apple", "pro", "", "year")));
        seeder.seed(cat);
        e.jdbc().update("UPDATE iap_products SET active=false WHERE product_id='coins'");
        seeder.seed(cat); // 켤 때마다 불러도 된다. 꺼 둔 상품을 다시 켜지 않는다
        assertEquals(2, e.jdbc().queryForObject("SELECT count(*) FROM iap_products", Integer.class));
        assertEquals(false, e.jdbc().queryForObject("SELECT active FROM iap_products WHERE product_id='coins'", Boolean.class));
        assertEquals(1, e.jdbc().queryForObject("SELECT count(*) FROM iap_plans", Integer.class));
        // 구독은 consume=false, 한 번 사는 상품은 true(Go와 같다)
        assertEquals(false, e.jdbc().queryForObject("SELECT consume FROM iap_products WHERE product_id='pro'", Boolean.class));
        assertEquals(true, e.jdbc().queryForObject("SELECT consume FROM iap_products WHERE product_id='coins'", Boolean.class));
    }

    @Test
    void usersConfigValidation() {
        IapUsers.of("members", "member_id");
        IapUsers.of("app.members", "id");
        for (String bad : new String[] {"Members", "a-b", "a;drop", "a.b.c", "'x'", "1a", "users "}) {
            assertThrows(IllegalArgumentException.class, () -> IapUsers.of(bad, "id"), bad);
        }
        assertThrows(IllegalArgumentException.class, () -> IapUsers.of("users", "Id"));
        assertEquals("users(id)", IapUsers.defaults().ref());
        assertEquals("SELECT member_id FROM app.members WHERE member_id=? FOR NO KEY UPDATE", IapUsers.of("app.members", "member_id").lockSql());
    }
}
