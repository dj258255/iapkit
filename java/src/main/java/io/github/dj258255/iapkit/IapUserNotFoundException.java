package io.github.dj258255.iapkit;

/** 사용자 테이블에 그 사용자 줄이 없다(잠글 줄이 없음). HTTP에서는 404 not_found가 된다. */
public class IapUserNotFoundException extends RuntimeException {
    public IapUserNotFoundException(long userId, Throwable cause) {
        this((Object) userId, cause);
    }

    /** 사용자 번호는 Long 또는 UUID */
    public IapUserNotFoundException(Object userId, Throwable cause) {
        super("iapkit: user " + userId + " not found", cause);
    }
}
