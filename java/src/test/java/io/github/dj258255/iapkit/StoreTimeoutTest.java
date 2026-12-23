package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;

import java.time.Duration;
import java.util.Map;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;

/** 느린 스토어: 제출은 제한 시간 뒤 503(Go판 iapStoreError)이고 아무것도 지급하지 않는다 */
class StoreTimeoutTest extends IapTestBase {
    @AfterEach
    void restore() { service.calls.timeout = IapStoreCalls.TIMEOUT; }

    @Test
    void slowStore() throws Exception {
        String token = tokenOf("7");
        var p = SubscriptionFlowTest.sub("apple", "slow-orig", "slow-txn", token, java.time.Instant.now().plusSeconds(3600));
        appleStore.purchases.put(p.transactionId, p);
        appleStore.delay = Duration.ofSeconds(3);
        service.calls.timeout = Duration.ofMillis(200);
        long start = System.nanoTime();
        Resp r = submit("7", "apple", "com.example.pro", "slow-txn", Map.of());
        assertEquals(503, r.status());
        assertEquals("iap_store_unavailable", ((Map<?, ?>) r.body().get("error")).get("code"));
        org.junit.jupiter.api.Assertions.assertTrue((System.nanoTime() - start) < 2_500_000_000L);
        assertEquals(0, count("SELECT count(*) FROM iap_purchases"));
    }
}
