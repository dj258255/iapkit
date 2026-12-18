package io.github.dj258255.iapkit;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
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
    private final Set<String> modules;

    /** 선택 모듈. 이름과 번호는 migrations/modules.txt에 있고 Go판 Module 상수와 같다(spec.md 6.1) */
    public static final Set<String> ALL_MODULES = Set.of("ledger", "events", "web");

    /** 핵심 테이블만(이미 깔린 모듈은 따라간다) */
    public IapMigrator(JdbcTemplate jdbc, TransactionTemplate tx, IapUsers users) {
        this(jdbc, tx, users, Set.of());
    }

    public IapMigrator(JdbcTemplate jdbc, TransactionTemplate tx, IapUsers users, Set<String> modules) {
        for (String m : modules) {
            if (!ALL_MODULES.contains(m)) throw new IllegalStateException("iapkit: unknown module " + m + " (ledger, events, web)");
        }
        this.jdbc = jdbc;
        this.tx = tx;
        this.users = users;
        this.modules = Set.copyOf(modules);
    }

    /** modules.txt를 읽어 번호 → 모듈. 없는 번호는 핵심이다(Go판 migrationModules와 같은 규칙) */
    static Map<Integer, String> moduleOf() {
        try {
            Resource[] found = new PathMatchingResourcePatternResolver().getResources("classpath*:iapkit/migrations/modules.txt");
            if (found.length != 1) throw new IllegalStateException("iapkit migrations/modules.txt not found");
            Map<Integer, String> out = new HashMap<>();
            for (String line : new String(found[0].getInputStream().readAllBytes(), StandardCharsets.UTF_8).split("\n")) {
                String[] f = line.trim().split("\\s+");
                if (f.length == 0 || f[0].isEmpty() || f[0].startsWith("#")) continue;
                if (!ALL_MODULES.contains(f[0]) || f.length < 2) throw new IllegalStateException("iapkit modules.txt: bad line " + line);
                for (int i = 1; i < f.length; i++) {
                    int v = Integer.parseInt(f[i]);
                    if (v < 1 || out.put(v, f[0]) != null) throw new IllegalStateException("iapkit modules.txt: bad version " + f[i]);
                }
            }
            return out;
        } catch (IOException | NumberFormatException e) {
            throw new IllegalStateException("iapkit modules.txt not readable", e);
        }
    }

    /**
     * 이번에 적용할 번호: 아직 적용하지 않은 핵심 파일과, 켠 모듈 · 이미 깔린 모듈의 파일(Go판 migrationPlan과 같은 규칙).
     * 파일 하나라도 적용된 모듈은 깔린 것으로 보고 계속 따라간다
     */
    static List<Integer> plan(int n, Map<Integer, String> moduleOf, Set<Integer> done, Set<String> want) {
        Set<String> on = new HashSet<>(want);
        for (int v : done) {
            String m = moduleOf.get(v);
            if (m != null) on.add(m);
        }
        List<Integer> out = new ArrayList<>();
        for (int v = 1; v <= n; v++) {
            if (done.contains(v)) continue;
            String m = moduleOf.get(v);
            if (m != null && !on.contains(m)) continue; // 켜지 않은 모듈. 나중에 켜면 그때 적용한다
            out.add(v);
        }
        return out;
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
        Map<Integer, String> moduleOf = moduleOf();
        for (int v : moduleOf.keySet()) {
            if (v > files.size()) throw new IllegalStateException("iapkit modules.txt: version " + v + " has no file");
        }
        tx.executeWithoutResult(status -> {
            jdbc.query("SELECT pg_advisory_xact_lock(hashtextextended('iapkit.migrate', 0))", rs -> { });
            jdbc.execute("CREATE TABLE IF NOT EXISTS iapkit_schema_history (version integer PRIMARY KEY, name text NOT NULL, installed_at timestamptz NOT NULL DEFAULT now())");
            Boolean newer = jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iapkit_schema_history WHERE version>?)", Boolean.class, files.size());
            if (Boolean.TRUE.equals(newer)) {
                throw new IllegalStateException("iapkit schema has newer migrations; review before starting this server");
            }
            Set<Integer> done = new HashSet<>(jdbc.queryForList("SELECT version FROM iapkit_schema_history", Integer.class));
            for (int v : plan(files.size(), moduleOf, done, modules)) {
                MigrationFile f = files.get(v - 1);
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
