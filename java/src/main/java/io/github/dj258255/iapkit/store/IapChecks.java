package io.github.dj258255.iapkit.store;

import java.util.List;
import java.util.Locale;
import java.util.Set;

/** 스토어가 확인해 준 거래가 이 요청에 지급해도 되는 거래인지 보는 두 번째 방어선(Go의 iap.Check). */
public final class IapChecks {
    private IapChecks() {}

    /** "이 요청이라면 거래가 이래야 한다"는 우리 쪽 기준 */
    public record Expect(String bundleId, Set<String> products, List<String> accountTokens, boolean allowSandbox) {}

    public enum Verdict { OK, WRONG_APP, UNKNOWN_PRODUCT, SANDBOX, REVOKED, NOT_PAID, WRONG_ACCOUNT }

    /**
     * 순서: 다른 앱, 모르는 상품, 샌드박스, 환불, 결제 안 끝남, 다른 계정.
     * 계정을 맨 뒤에 두는 까닭: 구매 복원에서 구독을 넘겨받을 수 있는 경우라, 거래가 멀쩡한 것을 확인한 뒤에 판단한다.
     * 계정 연결 값이 빈 거래는 통과시킨다(앱을 거치지 않은 구매). 값이 있는데 다르면 거절한다.
     */
    public static Verdict check(Purchase p, Expect want) {
        if (!p.bundleId.equals(want.bundleId())) return Verdict.WRONG_APP;
        if (!want.products().contains(p.productId)) return Verdict.UNKNOWN_PRODUCT;
        if (p.env != Env.PRODUCTION && !want.allowSandbox()) return Verdict.SANDBOX;
        if (p.state == State.REVOKED) return Verdict.REVOKED;
        if (p.state != State.PAID) return Verdict.NOT_PAID;
        if (!p.accountToken.isEmpty() && !want.accountTokens().contains(p.accountToken.toLowerCase(Locale.ROOT))) {
            return Verdict.WRONG_ACCOUNT;
        }
        return Verdict.OK;
    }
}
