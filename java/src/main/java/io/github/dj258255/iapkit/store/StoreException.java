package io.github.dj258255.iapkit.store;

/** 스토어 호출 실패의 종류. 통신 실패와 "그런 거래 없음", 증거 불량을 가른다. */
public class StoreException extends RuntimeException {
    public enum Type { NOT_FOUND, BAD_PROOF, WRONG_APP, BAD_NOTICE, UNAVAILABLE, RATE_LIMITED }

    private final Type type;
    private java.time.Instant retryAt;

    public StoreException(Type type, String message) {
        super(message);
        this.type = type;
    }

    public StoreException(Type type, String message, Throwable cause) {
        super(message, cause);
        this.type = type;
    }

    public Type type() { return type; }

    /** 스토어가 한도(429)를 알려 왔다. until 전에는 그 스토어를 다시 부르지 않는다. 그 건의 잘못이 아니라서 시도 횟수를 쓰지 않는다 */
    public static StoreException rateLimited(String message, java.time.Instant until, Throwable cause) {
        StoreException e = new StoreException(Type.RATE_LIMITED, message, cause);
        e.retryAt = until;
        return e;
    }

    /** RATE_LIMITED일 때 다시 불러도 되는 시각. 아니면 null */
    public java.time.Instant retryAt() { return retryAt; }

    /**
     * Retry-After 값을 시각으로 바꾼다(Go판 retryAt과 같은 규칙).
     * 10^12보다 크면 밀리초 시각, 10^9보다 크면 초 시각, 그보다 작으면 몇 초 뒤. 0이나 음수는 모름(1분). 1시간 넘게는 1시간으로 줄인다.
     */
    public static java.time.Instant restUntil(long v, java.time.Instant now) {
        java.time.Instant at;
        if (v > 1_000_000_000_000L) at = java.time.Instant.ofEpochMilli(v);
        else if (v > 1_000_000_000L) at = java.time.Instant.ofEpochSecond(v);
        else if (v > 0) at = now.plusSeconds(v);
        else at = now.plusSeconds(60);
        if (!at.isAfter(now)) at = now.plusSeconds(1);
        if (java.time.Duration.between(now, at).compareTo(java.time.Duration.ofHours(1)) > 0) at = now.plusSeconds(3600);
        return at;
    }
}
