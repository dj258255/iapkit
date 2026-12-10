package io.github.dj258255.iapkit.store;

/** 스토어 호출 실패의 종류. 통신 실패와 "그런 거래 없음", 증거 불량을 가른다. */
public class StoreException extends RuntimeException {
    public enum Type { NOT_FOUND, BAD_PROOF, WRONG_APP, BAD_NOTICE, UNAVAILABLE }

    private final Type type;

    public StoreException(Type type, String message) {
        super(message);
        this.type = type;
    }

    public StoreException(Type type, String message, Throwable cause) {
        super(message, cause);
        this.type = type;
    }

    public Type type() { return type; }
}
