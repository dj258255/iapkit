package example;

import io.github.dj258255.iapkit.IapLedger;
import io.github.dj258255.iapkit.IapUserResolver;
import jakarta.servlet.http.HttpServletRequest;
import java.util.LinkedHashMap;
import java.util.Map;
import org.springframework.http.ResponseEntity;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.stereotype.Service;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RestController;

/**
 * 코인 쓰기. 결제 원장과 앱 테이블을 한 트랜잭션에서 다루는 본보기다.
 * 잔액 = 원장의 산 수량({@link IapLedger#units}) - 쓴 양(coin_spent). 사용자 줄을 먼저 잠가서(lockUser)
 * 같은 사용자의 다른 쓰기, 키트의 지급·환불과 차례로 일어난다(동시에 두 번 써도 잔액을 넘지 않는다).
 * 잠금 순서는 사용자 줄이 늘 먼저다. 잠근 동안 외부 호출을 하지 않는다.
 */
@Service
class CoinWallet {
    private final JdbcTemplate jdbc;
    private final TransactionTemplate tx;
    private final IapLedger ledger;

    CoinWallet(JdbcTemplate jdbc, PlatformTransactionManager txm, IapLedger ledger) {
        this.jdbc = jdbc;
        this.tx = new TransactionTemplate(txm);
        this.ledger = ledger;
    }

    /** ok가 false면 코인이 모자라 쓰지 않았다. left는 그때의 잔액이거나 쓴 뒤의 잔액 */
    record Result(boolean ok, int left) {}

    Result spend(long user, int amount) {
        return tx.execute(status -> {
            ledger.lockUser(user); // 사용자 줄 잠금이 늘 먼저다
            int bought = ledger.units(user, "");
            int spent = jdbc.queryForObject(
                    "INSERT INTO coin_spent(user_id) VALUES (?) ON CONFLICT (user_id) DO UPDATE SET user_id = EXCLUDED.user_id RETURNING spent", Integer.class, user);
            // 환불로 산 수량이 줄면 잔액이 음수일 수 있다. 그때는 더 쓰지 못한다(이미 쓴 것을 어떻게 할지는 앱이 정한다)
            if (bought - spent < amount) return new Result(false, bought - spent);
            jdbc.update("UPDATE coin_spent SET spent = spent + ? WHERE user_id = ?", amount, user);
            return new Result(true, bought - spent - amount);
        });
    }

    @RestController
    static class Api {
        private final CoinWallet wallet;
        private final IapUserResolver users;

        Api(CoinWallet wallet, IapUserResolver users) {
            this.wallet = wallet;
            this.users = users;
        }

        record SpendRequest(int amount) {}

        /** POST /spend {"amount":60}. 응답 200 {"left":40}, 모자라면 409 {"error":"...", "left":n} */
        @PostMapping("/spend")
        ResponseEntity<Object> spend(HttpServletRequest req, @RequestBody SpendRequest body) {
            var user = users.resolve(req);
            if (user.isEmpty()) return ResponseEntity.status(401).body(Map.of("error", "X-User 헤더에 사용자 번호를 넣는다"));
            if (body.amount() <= 0) return ResponseEntity.badRequest().body(Map.of("error", "amount는 1 이상"));
            Result r = wallet.spend(user.get(), body.amount());
            if (r.ok()) return ResponseEntity.ok(Map.of("left", r.left()));
            Map<String, Object> out = new LinkedHashMap<>();
            out.put("error", "코인이 모자란다");
            out.put("left", r.left());
            return ResponseEntity.status(409).body(out);
        }
    }
}
