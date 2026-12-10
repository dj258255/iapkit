package io.github.dj258255.iapkit;

import java.util.regex.Pattern;

/**
 * 앱의 사용자 테이블 설정. 키트 테이블이 이 테이블을 FK로 가리키고, 사용자 단위 잠금도 이 테이블의 줄에 건다.
 * 이름은 SQL에 그대로 들어가므로 소문자·숫자·_ 만 받는다(users.go와 같은 규칙). 테이블에는 스키마를 붙일 수 있다("app.members").
 */
public final class IapUsers {
    private static final Pattern IDENT = Pattern.compile("^[a-z_][a-z0-9_]*$");
    private static final Pattern TABLE_IDENT = Pattern.compile("^[a-z_][a-z0-9_]*(\\.[a-z_][a-z0-9_]*)?$");

    private final String ref;
    private final String lockSql;

    private IapUsers(String ref, String lockSql) {
        this.ref = ref;
        this.lockSql = lockSql;
    }

    /** 빈 값(null 포함)은 기본값이다: table "users", id "id". */
    public static IapUsers of(String table, String id) {
        if (table == null || table.isEmpty()) table = "users";
        if (id == null || id.isEmpty()) id = "id";
        if (!TABLE_IDENT.matcher(table).matches() || !IDENT.matcher(id).matches()) {
            throw new IllegalArgumentException("iapkit users table \"" + table + "\"(\"" + id
                    + "\"): use lower-case letters, digits and _ only");
        }
        return new IapUsers(table + "(" + id + ")",
                "SELECT " + id + " FROM " + table + " WHERE " + id + "=? FOR NO KEY UPDATE");
    }

    public static IapUsers defaults() { return of(null, null); }

    /** 마이그레이션의 FK 대상: users(id) */
    public String ref() { return ref; }

    /** 사용자 줄 잠금 문장. 파라미터는 사용자 번호 하나 */
    public String lockSql() { return lockSql; }
}
