package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;
import java.util.Optional;

/** 요청의 로그인한 사용자 번호를 준다. 앱의 인증을 그대로 쓴다. 비어 있으면 키트가 401을 쓴다. */
@FunctionalInterface
public interface IapUserResolver {
    Optional<Long> resolve(HttpServletRequest request);
}
