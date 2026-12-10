package io.github.dj258255.iapkit;

import java.util.Map;

/** HTTP 오류 응답이 될 오류. 응답 모양은 {"error":{"code","message"}} (+ extra 칸) */
public class IapApiException extends RuntimeException {
    private final int status;
    private final String code;
    private final transient Map<String, Object> extra;

    public IapApiException(int status, String code, String message) { this(status, code, message, Map.of()); }

    public IapApiException(int status, String code, String message, Map<String, Object> extra) {
        super(message);
        this.status = status;
        this.code = code;
        this.extra = extra;
    }

    public int status() { return status; }

    public String code() { return code; }

    /** 응답 맨 위에 더 붙일 칸(예: retryAfter) */
    public Map<String, Object> extra() { return extra; }
}
