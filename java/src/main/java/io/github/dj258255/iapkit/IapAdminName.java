package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;

/**
 * 운영자 요청을 보낸 사람의 이름을 준다(Go판 Kit.AdminName, 선택). 장부의 마감·다시 열기·검토·조정 분개와 직접 지급에 누가 했는지 남긴다.
 * 빈이 없거나 빈 값이면 "admin"으로 적는다. 이름이 없으면 검토의 "마감한 사람과 다른 사람" 조건을 볼 수 없어 보지 않는다.
 * "admin"(대소문자 무시)은 예약된 이름이라 앱이 그 이름을 줘도 이름이 없는 것으로 본다.
 */
public interface IapAdminName {
    String adminName(HttpServletRequest request);

    /** 적을 이름과, 앱이 이름을 줬는지 */
    record Name(String name, boolean named) {}

    /** 보이는 글자만 64바이트 남짓까지. 없으면 "admin" */
    static Name resolve(IapAdminName source, HttpServletRequest request) {
        Name none = new Name("admin", false);
        if (source == null) return none;
        String raw = source.adminName(request);
        if (raw == null) return none;
        StringBuilder b = new StringBuilder();
        int bytes = 0;
        for (int c : raw.strip().codePoints().toArray()) {
            if (bytes >= 64) break;
            if (!printable(c)) continue;
            b.appendCodePoint(c);
            bytes += c < 0x80 ? 1 : c < 0x800 ? 2 : c < 0x10000 ? 3 : 4;
        }
        if (b.length() == 0 || b.toString().equalsIgnoreCase("admin")) return none;
        return new Name(b.toString(), true);
    }

    private static boolean printable(int c) {
        if (c == ' ') return true;
        return switch (Character.getType(c)) {
            case Character.CONTROL, Character.FORMAT, Character.PRIVATE_USE, Character.SURROGATE, Character.UNASSIGNED,
                    Character.SPACE_SEPARATOR, Character.LINE_SEPARATOR, Character.PARAGRAPH_SEPARATOR -> false;
            default -> true;
        };
    }
}
