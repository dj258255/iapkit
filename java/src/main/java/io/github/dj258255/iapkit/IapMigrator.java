package io.github.dj258255.iapkit;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.List;
import java.util.regex.Pattern;
import org.springframework.core.io.Resource;
import org.springframework.core.io.support.PathMatchingResourcePatternResolver;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * 키트 테이블(iap_*)을 만들거나 고친다. Go판 Migrate와 같은 규칙이다.
 * 파일은 저장소 맨 위 migrations/ 한 벌(빌드가 리소스로 넣는다). 적용한 번호만 iapkit_schema_history에 남기고,
 * {{users}}를 사용자 테이블로 바꾸고(UUID 설정이면 user_id 칸 타입도 바꾼다), 트랜잭션 advisory lock으로 여러 서버가 동시에 불러도 한 번만 적용한다.
 * 그래서 Go판이 이미 적용한 DB에 Java판을 붙여도, 그 반대도 된다.
 */
public class IapMigrator {
    private final JdbcTemplate jdbc;
    private final TransactionTemplate tx;
    private final IapUsers users;

    public IapMigrator(JdbcTemplate jdbc, TransactionTemplate tx, IapUsers users) {
        this.jdbc = jdbc;
        this.tx = tx;
        this.users = users;
    }

    record MigrationFile(int version, String name, Resource resource) {}

    /** migrations/<번호>_<설명>.sql을 번호 순으로. 번호는 1부터 빈틈없이 이어져야 한다. */
    static List<MigrationFile> files() {
        try {
            Resource[] found = new PathMatchingResourcePatternResolver().getResources("classpath*:iapkit/migrations/*.sql");
            List<MigrationFile> out = new ArrayList<>();
            for (Resource r : found) {
                String name = r.getFilename();
                int cut = name == null ? -1 : name.indexOf('_');
                int version;
                try {
                    version = Integer.parseInt(name.substring(0, cut));
                } catch (RuntimeException e) {
                    throw new IllegalStateException("iapkit migration " + name + ": name must be <version>_<description>.sql");
                }
                if (!name.endsWith(".sql")) throw new IllegalStateException("iapkit migration " + name + ": name must end with .sql");
                out.add(new MigrationFile(version, name, r));
            }
            out.sort(Comparator.comparingInt(MigrationFile::version));
            for (int i = 0; i < out.size(); i++) {
                if (out.get(i).version() != i + 1) {
                    throw new IllegalStateException("iapkit migration " + out.get(i).name() + ": versions must be 1..n without gaps");
                }
            }
            return out;
        } catch (IOException e) {
            throw new IllegalStateException("iapkit migrations not readable", e);
        }
    }

    /** user_id 칸 정의의 BIGINT. 파일에는 BIGINT로 적어 두고(Go판과 한 벌), UUID 설정일 때만 이 칸의 타입을 바꾼다(Go판 userIDColumn과 같은 규칙) */
    private static final Pattern USER_ID_COLUMN = Pattern.compile("(?m)^(\\s+user_id\\s+)BIGINT\\b");

    /** 파일 안의 {{users}}를 앱의 사용자 테이블로 채우고, UUID 설정이면 user_id 칸의 타입을 UUID로 바꾼다. 기본(BIGINT)은 {{users}}만 채운다 */
    static String render(String sql, IapUsers users) {
        sql = sql.replace("{{users}}", users.ref());
        if (users.isUuid()) sql = USER_ID_COLUMN.matcher(sql).replaceAll("$1UUID");
        return sql;
    }

    public void migrate() {
        List<MigrationFile> files = files();
        tx.executeWithoutResult(status -> {
            jdbc.query("SELECT pg_advisory_xact_lock(hashtextextended('iapkit.migrate', 0))", rs -> { });
            jdbc.execute("CREATE TABLE IF NOT EXISTS iapkit_schema_history (version integer PRIMARY KEY, name text NOT NULL, installed_at timestamptz NOT NULL DEFAULT now())");
            Boolean newer = jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iapkit_schema_history WHERE version>?)", Boolean.class, files.size());
            if (Boolean.TRUE.equals(newer)) {
                throw new IllegalStateException("iapkit schema has newer migrations; review before starting this server");
            }
            for (MigrationFile f : files) {
                Boolean done = jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iapkit_schema_history WHERE version=?)", Boolean.class, f.version());
                if (Boolean.TRUE.equals(done)) continue;
                String sql;
                try {
                    sql = new String(f.resource().getInputStream().readAllBytes(), StandardCharsets.UTF_8);
                } catch (IOException e) {
                    throw new IllegalStateException("iapkit migration " + f.name(), e);
                }
                try {
                    jdbc.execute(render(sql, users));
                } catch (RuntimeException e) {
                    throw new IllegalStateException("iapkit migration " + f.name() + ": " + e.getMessage(), e);
                }
                jdbc.update("INSERT INTO iapkit_schema_history(version, name) VALUES (?,?)", f.version(), f.name());
            }
        });
    }
}
