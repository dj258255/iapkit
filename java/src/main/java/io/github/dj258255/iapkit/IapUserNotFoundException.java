package io.github.dj258255.iapkit;

/** 사용자 테이블에 그 사용자 줄이 없다(잠글 줄이 없음). HTTP에서는 404 not_found가 된다. */
public class IapUserNotFoundException extends RuntimeException {
    public IapUserNotFoundException(long userId, Throwable cause) {
        super("iapkit: user " + userId + " not found", cause);
    }
}
