package io.github.dj258255.iapkit;

import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.SQLException;
import java.sql.Types;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.List;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.core.PreparedStatementCreator;
import org.springframework.jdbc.core.RowCallbackHandler;
import org.springframework.jdbc.core.RowMapper;

/** 장부와 대사가 쓰는 얇은 JDBC 도우미: 배열, 시각(Instant), null을 그대로 넘긴다 */
final class IapSql {
    final JdbcTemplate jdbc;

    IapSql(JdbcTemplate jdbc) { this.jdbc = jdbc; }

    private static PreparedStatementCreator stmt(String sql, Object[] args) {
        return con -> {
            PreparedStatement ps = con.prepareStatement(sql);
            for (int i = 0; i < args.length; i++) set(con, ps, i + 1, args[i]);
            return ps;
        };
    }

    private static void set(Connection con, PreparedStatement ps, int i, Object v) throws SQLException {
        if (v == null) ps.setNull(i, Types.OTHER);
        else if (v instanceof Instant t) ps.setObject(i, OffsetDateTime.ofInstant(t, ZoneOffset.UTC));
        else if (v instanceof String[] a) ps.setArray(i, con.createArrayOf("text", a));
        else if (v instanceof Long[] a) ps.setArray(i, con.createArrayOf("bigint", a));
        else if (v instanceof Integer[] a) ps.setArray(i, con.createArrayOf("integer", a));
        else if (v instanceof Boolean[] a) ps.setArray(i, con.createArrayOf("boolean", a));
        else ps.setObject(i, v);
    }

    <T> List<T> query(String sql, RowMapper<T> mapper, Object... args) { return jdbc.query(stmt(sql, args), mapper); }

    /** 첫 줄. 줄이 없으면 null */
    <T> T first(String sql, RowMapper<T> mapper, Object... args) {
        List<T> r = query(sql, mapper, args);
        return r.isEmpty() ? null : r.get(0);
    }

    void each(String sql, RowCallbackHandler h, Object... args) { jdbc.query(stmt(sql, args), h); }

    int update(String sql, Object... args) { return jdbc.update(stmt(sql, args)); }

    /** 같은 문장을 줄마다 묶어 보낸다(1000줄씩) */
    void batch(String sql, List<Object[]> rows) {
        jdbc.execute((org.springframework.jdbc.core.ConnectionCallback<Void>) con -> {
            try (PreparedStatement ps = con.prepareStatement(sql)) {
                int n = 0;
                for (Object[] args : rows) {
                    for (int i = 0; i < args.length; i++) set(con, ps, i + 1, args[i]);
                    ps.addBatch();
                    if (++n % 1000 == 0) ps.executeBatch();
                }
                if (n % 1000 != 0) ps.executeBatch();
            }
            return null;
        });
    }

    long count(String sql, Object... args) {
        Long n = first(sql, (rs, i) -> rs.getLong(1), args);
        return n == null ? 0 : n;
    }

    /** 쿼리 결과를 칸 이름 그대로의 맵으로. 줄이 없으면 빈 목록이다. 시각은 UTC 초 단위 문자열이다 */
    List<java.util.Map<String, Object>> rows(String sql, Object... args) {
        return query(sql, (rs, i) -> {
            java.util.Map<String, Object> m = new java.util.LinkedHashMap<>();
            var md = rs.getMetaData();
            for (int c = 1; c <= md.getColumnCount(); c++) {
                Object v = rs.getObject(c);
                if (v instanceof java.sql.Timestamp t) v = IapLedger.stamp(t.toInstant());
                else if (v instanceof OffsetDateTime t) v = IapLedger.stamp(t.toInstant());
                else if (v instanceof java.sql.Array a) v = java.util.Arrays.asList((Object[]) a.getArray());
                m.put(md.getColumnLabel(c), v);
            }
            return m;
        }, args);
    }

    static Instant instant(java.sql.ResultSet rs, int col) throws SQLException {
        OffsetDateTime t = rs.getObject(col, OffsetDateTime.class);
        return t == null ? null : t.toInstant();
    }
}
