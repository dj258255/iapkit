package io.github.dj258255.iapkit.pay;

import java.time.Instant;
import java.util.Map;

/** 앱이 결제창을 띄우는 데 쓸 값. providerKey는 서버가 미리 만든 결제 키(없으면 빈 값). params에 비밀 값을 넣지 않는다 */
public record Checkout(String providerKey, String url, Map<String, String> params, Instant expiresAt) {
    public static Checkout empty() { return new Checkout("", "", null, null); }

    @Override public String toString() { return "Checkout[expiresAt=" + expiresAt + "]"; }
}
