package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;

import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.IapChecks;
import io.github.dj258255.iapkit.store.IapChecks.Verdict;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.util.List;
import java.util.Set;
import org.junit.jupiter.api.Test;

/** 거래가 이 앱·이 계정 것인지 보는 두 번째 방어선. DB 없이 돈다 */
class ChecksTest {
    static final String TOKEN = "11111111-1111-1111-1111-111111111111";

    Purchase ok() {
        Purchase p = new Purchase();
        p.route = "apple";
        p.bundleId = "com.example.app";
        p.productId = "com.example.pro";
        p.state = State.PAID;
        p.accountToken = TOKEN.toUpperCase();
        return p;
    }

    IapChecks.Expect want(boolean sandbox) {
        return new IapChecks.Expect("com.example.app", Set.of("com.example.pro"), List.of(TOKEN), sandbox);
    }

    @Test
    void order() {
        assertEquals(Verdict.OK, IapChecks.check(ok(), want(false)), "토큰은 대소문자를 가리지 않는다");
        Purchase p = ok();
        p.bundleId = "other";
        p.productId = "x";
        assertEquals(Verdict.WRONG_APP, IapChecks.check(p, want(false)), "다른 앱이 가장 먼저");
        p = ok();
        p.productId = "x";
        assertEquals(Verdict.UNKNOWN_PRODUCT, IapChecks.check(p, want(false)));
        p = ok();
        p.env = Env.SANDBOX;
        assertEquals(Verdict.SANDBOX, IapChecks.check(p, want(false)));
        assertEquals(Verdict.OK, IapChecks.check(p, want(true)));
        p = ok();
        p.state = State.REVOKED;
        assertEquals(Verdict.REVOKED, IapChecks.check(p, want(false)));
        p.state = State.PENDING;
        assertEquals(Verdict.NOT_PAID, IapChecks.check(p, want(false)));
        p = ok();
        p.accountToken = "22222222-2222-2222-2222-222222222222";
        assertEquals(Verdict.WRONG_ACCOUNT, IapChecks.check(p, want(false)));
        p.accountToken = "";
        assertEquals(Verdict.OK, IapChecks.check(p, want(false)), "연결 값이 없는 거래는 통과(앱을 거치지 않은 구매)");
        // 계정은 맨 뒤: 환불된 거래는 계정이 달라도 환불로 답한다
        p.accountToken = "22222222-2222-2222-2222-222222222222";
        p.state = State.REVOKED;
        assertEquals(Verdict.REVOKED, IapChecks.check(p, want(false)));
    }
}
