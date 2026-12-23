package io.github.dj258255.iapkit.store;

/**
 * 외부 구매 보고(16.20, 16.21) 호출의 실패. 문구에는 상태와 오류 코드만 담고 스토어 응답 본문은 담지 않는다.
 * 스토어가 보낸 사유 문장은 {@link #detail()}로만 꺼낸다(DB의 last_error에 적는다. 로그·예외 문구에 넣지 않는다)
 */
public class ExternalException extends RuntimeException {
    public enum Type {
        /** 스토어가 받지 않았다. 다시 해도 같다 */
        REJECTED,
        /** 결과를 모른다(401 · 429 · 5xx · 연결 끊김) */
        UNKNOWN,
        /** 조회한 보고 · 거래가 없다 */
        NOT_FOUND,
        /** 같은 ID의 거래가 이미 있다(구글) */
        EXISTS
    }

    private final Type type;
    private final int status;
    private final String code;
    private final String detail;

    public ExternalException(Type type, int status, String code, String detail, String message) {
        super(message);
        this.type = type;
        this.status = status;
        this.code = code == null ? "" : code;
        this.detail = detail == null ? "" : detail;
    }

    static ExternalException unknown(String message) { return new ExternalException(Type.UNKNOWN, 0, "", "", message + ": 결과 모름"); }

    public Type type() { return type; }

    public int status() { return status; }

    public String code() { return code; }

    public String detail() { return detail; }
}
