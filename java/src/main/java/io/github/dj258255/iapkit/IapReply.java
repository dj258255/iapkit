package io.github.dj258255.iapkit;

import java.util.Map;

/** 서비스가 컨트롤러에 넘기는 성공 응답(상태 코드, 본문, 추가 헤더) */
public record IapReply(int status, Object body, Map<String, String> headers) {
    public static IapReply ok(Object body) { return new IapReply(200, body, Map.of()); }

    public static IapReply of(int status, Object body) { return new IapReply(status, body, Map.of()); }
}
