package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;
import java.util.Optional;

/**
 * 요청의 로그인한 사용자 번호를 준다. {@link IapUserResolver}의 번호 종류를 가리지 않는 판(Go판의 AuthID).
 * 사용자 번호가 UUID인 앱(iapkit.users.id-type=UUID)은 이 빈을 쓴다. 번호는 {@link java.util.UUID}나 UUID 글자다.
 * BIGINT인 앱도 {@link Long}을 줄 수 있다.
 *
 * <p>번호 종류가 사용자 테이블 설정과 다르면 그 요청은 500이다(조용히 변환하지 않는다. 엉뚱한 사용자에게 지급하지 않게).
 * {@link IapUserResolver}와 이 빈이 둘 다 있으면 이쪽을 쓴다.
 */
@FunctionalInterface
public interface IapUserIdResolver {
    Optional<?> resolve(HttpServletRequest request);
}
