package io.github.dj258255.iapkit.store;

/** 스토어에 물어볼 거래. id는 애플은 거래 ID, 구글은 구매 토큰. 앱이 보낸 값이라 조회에만 쓴다. */
public record Ref(Kind kind, String id) {}
