package io.github.dj258255.iapkit;

/** 구글 알림(Pub/Sub 푸시) 요청의 인증 확인. 빈이 없으면 구글 알림 경로는 열리지 않는다(404). 실패하면 예외를 던진다. */
@FunctionalInterface
public interface IapPushAuth {
    void verify(String authorizationHeader) throws Exception;
}
