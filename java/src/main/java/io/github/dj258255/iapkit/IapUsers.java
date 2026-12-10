package io.github.dj258255.iapkit;

import java.util.Locale;
import java.util.UUID;
import java.util.regex.Pattern;

/**
 * 앱의 사용자 테이블 설정. 키트 테이블이 이 테이블을 FK로 가리키고, 사용자 단위 잠금도 이 테이블의 줄에 건다.
 * 이름은 SQL에 그대로 들어가므로 소문자·숫자·_ 만 받는다(users.go와 같은 규칙). 테이블에는 스키마를 붙일 수 있다("app.members").
 *
 * <p>ID 칸의 종류는 BIGINT(기본) 또는 UUID다(Go판 Users.IDType과 같다). 키트 안에서 사용자 번호는 {@link Long} 또는 {@link UUID}이고,
 * "주인 없음"은 0이 아니라 {@code null}이다. DB에서도 NULL이다.
 */
public final class IapUsers {
    private static final Pattern IDENT = Pattern.compile("^[a-z_][a-z0-9_]*$");
    private static final Pattern TABLE_IDENT = Pattern.compile("^[a-z_][a-z0-9_]*(\\.[a-z_][a-z0-9_]*)?$");

    private final String ref;
    private final String lockSql;
    private final boolean uuid;

    private IapUsers(String ref, String lockSql, boolean uuid) {
        this.ref = ref;
        this.lockSql = lockSql;
        this.uuid = uuid;
    }

    /** 빈 값(null 포함)은 기본값이다: table "users", id "id", ID 칸은 BIGINT. */
    public static IapUsers of(String table, String id) { return of(table, id, null); }

    /** idType은 "BIGINT"(기본, 빈 값 포함) 또는 "UUID"(대소문자 무관). 다른 값은 거절한다. */
    public static IapUsers of(String table, String id, String idType) {
        boolean uuid;
        String t = idType == null ? "" : idType.trim().toUpperCase(Locale.ROOT);
        switch (t) {
            case "", "BIGINT" -> uuid = false;
            case "UUID" -> uuid = true;
            default -> throw new IllegalArgumentException("iapkit users id type \"" + idType + "\": use BIGINT or UUID");
        }
        if (table == null || table.isEmpty()) table = "users";
        if (id == null || id.isEmpty()) id = "id";
        if (!TABLE_IDENT.matcher(table).matches() || !IDENT.matcher(id).matches()) {
            throw new IllegalArgumentException("iapkit users table \"" + table + "\"(\"" + id
                    + "\"): use lower-case letters, digits and _ only");
        }
        return new IapUsers(table + "(" + id + ")",
                "SELECT " + id + " FROM " + table + " WHERE " + id + "=? FOR NO KEY UPDATE", uuid);
    }

    public static IapUsers defaults() { return of(null, null); }

    /** 마이그레이션의 FK 대상: users(id) */
    public String ref() { return ref; }

    /** 사용자 줄 잠금 문장. 파라미터는 사용자 번호 하나 */
    public String lockSql() { return lockSql; }

    /** ID 칸이 UUID인가 */
    public boolean isUuid() { return uuid; }

    /**
     * 거래 줄에 user_id를 넣는 식과 "주인 없음" 판정식. BIGINT(기본)는 예전 글자 그대로다(주인 없음을 0으로 넘기고 SQL이 NULL로 바꾼다).
     * UUID에는 0이 없으므로 NULL을 그대로 넘긴다.
     */
    String insertUserSql() { return uuid ? "CAST(:user AS uuid)" : "nullif(CAST(:user AS bigint),0)"; }

    String noUserSql() { return uuid ? "CAST(:user AS uuid) IS NULL" : "CAST(:user AS bigint) = 0"; }

    /** insertUserSql의 :user에 넣을 값. BIGINT는 주인 없음(null)을 0으로 바꾼다 */
    Object bindUser(Object user) { return uuid || user != null ? user : (Object) 0L; }

    /**
     * 앱이 넘긴 사용자 번호(lockUser, units, entitlements의 인자, 로그인한 사용자)를 키트 안의 값({@link Long} 또는 {@link UUID})으로 바꾼다.
     * 이 설정의 ID 칸 종류와 맞아야 한다. BIGINT이면 Long·Integer·Short, UUID이면 {@link UUID}나 UUID 글자.
     * 종류가 안 맞으면 {@link IllegalArgumentException}이다(조용히 변환하지 않는다. 엉뚱한 사용자에게 지급하지 않게).
     */
    public Object userOf(Object v) {
        if (uuid) {
            if (v instanceof UUID u) return u;
            if (v instanceof String s) {
                if (IapLedger.isUuid(s)) return UUID.fromString(s);
                throw new IllegalArgumentException("iapkit: user number \"" + s + "\" is not a UUID");
            }
            throw new IllegalArgumentException("iapkit: user number of type " + typeName(v) + " used with a UUID users table (use UUID or String)");
        }
        if (v instanceof Long || v instanceof Integer || v instanceof Short) return ((Number) v).longValue();
        throw new IllegalArgumentException("iapkit: user number of type " + typeName(v) + " used with a BIGINT users table (use long)");
    }

    private static String typeName(Object v) { return v == null ? "null" : v.getClass().getName(); }

    /** 운영자 주소의 사용자 번호 글자를 읽는다. 정수는 양수만, UUID는 8-4-4-4-12 모양만 받는다. 못 읽으면 null */
    Object parseUser(String raw) {
        if (uuid) {
            return IapLedger.isUuid(raw) ? UUID.fromString(raw) : null;
        }
        try {
            long v = Long.parseLong(raw);
            return v > 0 ? (Object) v : null;
        } catch (NumberFormatException e) {
            return null;
        }
    }
}
