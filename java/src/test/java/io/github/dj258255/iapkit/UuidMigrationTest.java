package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.nio.charset.StandardCharsets;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.regex.Pattern;
import javax.sql.DataSource;
import org.junit.jupiter.api.Test;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.datasource.DataSourceTransactionManager;
import org.springframework.jdbc.datasource.DriverManagerDataSource;
import org.springframework.transaction.support.TransactionTemplate;

/** 사용자 번호 UUID 설정: 마이그레이션 SQL 바꾸기(DB 없이), Go판이 만든 모양과의 같음(DB), 번호 종류 검사 */
class UuidMigrationTest {
    static String read(IapMigrator.MigrationFile f) throws Exception {
        return new String(f.resource().getInputStream().readAllBytes(), StandardCharsets.UTF_8);
    }

    /** Go판 renderMigration과 같은 일을 시험 안에서 따로 쓴 것(migrate.go의 정규식과 같다). Java 구현과 독립으로 견주려고 복사했다 */
    static String goRender(String sql, String ref, boolean uuid) {
        sql = sql.replace("{{users}}", ref);
        if (uuid) sql = Pattern.compile("(?m)^(\\s+user_id\\s+)BIGINT\\b").matcher(sql).replaceAll("$1UUID");
        return sql;
    }

    @Test
    void defaultRenderOnlyFillsUsersPlaceholder() throws Exception {
        // 기본(BIGINT)이면 예전과 글자 단위로 같다
        for (var f : IapMigrator.files()) {
            String sql = read(f);
            assertEquals(sql.replace("{{users}}", "users(id)"), IapMigrator.render(sql, IapUsers.defaults()), f.name());
            assertEquals(sql.replace("{{users}}", "users(id)"), IapMigrator.render(sql, IapUsers.of(null, null, "bigint")), f.name());
        }
    }

    @Test
    void uuidRenderChangesOnlyUserIdColumnDefinitions() throws Exception {
        int changed = 0;
        for (var f : IapMigrator.files()) {
            String sql = read(f);
            String plain = IapMigrator.render(sql, IapUsers.defaults());
            String uuid = IapMigrator.render(sql, IapUsers.of(null, null, "UUID"));
            assertEquals(goRender(sql, "users(id)", true), uuid, f.name() + ": Go판 규칙과 같다");
            String[] a = plain.split("\n", -1), b = uuid.split("\n", -1);
            assertEquals(a.length, b.length);
            for (int i = 0; i < a.length; i++) {
                if (a[i].equals(b[i])) continue;
                changed++;
                assertTrue(a[i].matches("\\s+user_id\\s+BIGINT\\b.*") && b[i].equals(a[i].replaceFirst("BIGINT", "UUID")), "바뀐 줄이 user_id 칸이 아니다: " + a[i]);
            }
        }
        assertEquals(10, changed, "user_id 칸 10개(account_tokens, reservations, purchases, subscriptions, notices, grants, payments, billing_keys, consents, external_tokens)");
    }

    @Test
    void idTypeValidation() {
        assertTrue(IapUsers.of("users", "id", "uuid").isUuid());
        assertTrue(IapUsers.of("users", "id", " UUID ").isUuid());
        assertEquals(false, IapUsers.of("users", "id", "").isUuid());
        assertEquals(false, IapUsers.of("users", "id", null).isUuid());
        assertEquals(false, IapUsers.of("users", "id", "Bigint").isUuid());
        for (String bad : new String[] {"INT", "TEXT", "UUID;", "uuid4"}) {
            assertThrows(IllegalArgumentException.class, () -> IapUsers.of("users", "id", bad), bad);
        }
    }

    @Test
    void userOfKinds() {
        UUID id = UUID.randomUUID();
        IapUsers big = IapUsers.defaults(), uu = IapUsers.of(null, null, "UUID");
        assertEquals(7L, big.userOf(7L));
        assertEquals(7L, big.userOf(7));
        assertEquals(7L, big.userOf((short) 7));
        assertEquals(id, uu.userOf(id));
        assertEquals(id, uu.userOf(id.toString()));
        assertEquals(id, uu.userOf(id.toString().toUpperCase()));
        // 종류가 안 맞으면 변환하지 않고 거절
        for (Object v : new Object[] {id, id.toString(), "7", 7.0, null}) assertThrows(IllegalArgumentException.class, () -> big.userOf(v), String.valueOf(v));
        for (Object v : new Object[] {7L, 7, "7", id.toString().replace("-", ""), "{" + id + "}", 7.0, null}) assertThrows(IllegalArgumentException.class, () -> uu.userOf(v), String.valueOf(v));
    }

    @Test
    void parseUserFromAdminPath() {
        UUID id = UUID.randomUUID();
        IapUsers big = IapUsers.defaults(), uu = IapUsers.of(null, null, "UUID");
        assertEquals(7L, big.parseUser("7"));
        for (String bad : new String[] {"0", "-1", "abc", "", id.toString()}) assertNull(big.parseUser(bad), bad);
        assertEquals(id, uu.parseUser(id.toString()));
        for (String bad : new String[] {"7", "", id.toString().replace("-", ""), "{" + id + "}", "urn:uuid:" + id, id + " "}) assertNull(uu.parseUser(bad), bad);
    }
}
