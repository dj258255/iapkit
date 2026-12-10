package example;

import io.github.dj258255.iapkit.store.FakeIapStore;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.Map;
import org.springframework.boot.autoconfigure.condition.ConditionalOnExpression;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestBody;
import org.springframework.web.bind.annotation.RestController;

/**
 * 가짜 스토어에 "스토어에 있는 거래"를 하나 넣는다. 진짜 스토어에서는 결제 창이 하는 일이다. 가짜 스토어를 켰을 때만 생긴다.
 * 요청: {"id":"t1", "productId":"com.example.pro", "accountToken":"<GET /iap/me의 값>", "days":30}
 * days가 있으면 구독(그만큼 뒤에 만료), 없으면 한 번 사는 상품이다. 이 id를 POST /iap/purchases의 proof로 낸다.
 */
@RestController
@ConditionalOnExpression(ExampleApp.FAKE)
class DevFakePurchase {
    private final FakeIapStore store;

    DevFakePurchase(FakeIapStore store) { this.store = store; }

    record Request(String id, String productId, String accountToken, int days) {}

    @PostMapping("/dev/fake-purchase")
    ResponseEntity<Object> add(@RequestBody Request in) {
        if (in.id() == null || in.id().isEmpty() || in.productId() == null || in.productId().isEmpty()) {
            return ResponseEntity.badRequest().body(Map.of("error", "id와 productId가 필요하다"));
        }
        Purchase p = new Purchase();
        p.route = "apple";
        p.transactionId = in.id();
        p.originalTransactionId = in.id();
        p.bundleId = ExampleApp.APP_ID;
        p.productId = in.productId();
        p.accountToken = in.accountToken() == null ? "" : in.accountToken();
        p.state = State.PAID;
        p.purchasedAt = Instant.now();
        p.acknowledged = true;
        if (in.days() > 0) {
            p.expiresAt = Instant.now().plus(in.days(), ChronoUnit.DAYS);
            p.autoRenew = true;
        }
        store.purchases.put(in.id(), p);
        return ResponseEntity.ok(Map.of("proof", in.id()));
    }
}
