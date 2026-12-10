package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * 앱이 원장에서 합계를 읽어 "쓰면 줄어드는 잔액"을 만드는 방법을 고정한다.
 * 앱은 자기 테이블(app_wallet)에 쓴 양(spent)만 적고, 잔액 = IapLedger.units - spent.
 * 쓸 때는 한 트랜잭션에서 lockUser → units 읽기 → spent 갱신.
 */
class LedgerWalletTest extends IapTestBase {
    @Autowired PlatformTransactionManager txm;
    @Autowired IapWorker worker;

    /** 앱 쪽 코드: 코인 amount를 쓴다. 잔액이 모자라면 false */
    boolean spend(long user, int amount) {
        TransactionTemplate tx = new TransactionTemplate(txm);
        return Boolean.TRUE.equals(tx.execute(st -> {
            ledger.lockUser(user); // 사용자 줄 잠금을 항상 먼저
            int bought = ledger.units(user, "");
            jdbc.update("INSERT INTO app_wallet(user_id, spent) VALUES (?, 0) ON CONFLICT DO NOTHING", user);
            int spent = jdbc.queryForObject("SELECT spent FROM app_wallet WHERE user_id=?", Integer.class, user);
            if (bought - spent < amount) return false;
            jdbc.update("UPDATE app_wallet SET spent = spent + ? WHERE user_id=?", amount, user);
            return true;
        }));
    }

    int balance(long user) {
        Integer spent = jdbc.query("SELECT spent FROM app_wallet WHERE user_id=?", rs -> rs.next() ? rs.getInt(1) : 0, user);
        return ledger.units(user, "") - spent;
    }

    void buyCoins(String user, String id) throws Exception {
        String token = tokenOf(user);
        appleStore.purchases.put(id, fakePurchase("apple", id, "com.example.coins.100", token, 0));
        assertEquals(200, submit(user, "apple", "com.example.coins.100", id, null).status());
    }

    @Test
    void spendOnceThenRejected() throws Exception {
        buyCoins("7", "c-1");
        assertEquals(100, ledger.units(7, ""));
        assertTrue(spend(7, 60));
        assertEquals(40, balance(7));
        assertEquals(false, spend(7, 60), "잔액이 모자라면 거절");
        assertEquals(40, balance(7));
    }

    @Test
    void concurrentSpendSucceedsOnce() throws Exception {
        buyCoins("7", "c-2");
        int n = 10;
        ExecutorService pool = Executors.newFixedThreadPool(n);
        CountDownLatch go = new CountDownLatch(1);
        AtomicInteger ok = new AtomicInteger();
        List<Future<?>> fs = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            fs.add(pool.submit(() -> {
                go.await();
                if (spend(7, 60)) ok.incrementAndGet();
                return null;
            }));
        }
        go.countDown();
        for (Future<?> f : fs) f.get();
        pool.shutdown();
        assertEquals(1, ok.get(), "여러 스레드가 동시에 60씩 써도 한 번만 성공");
        assertEquals(40, balance(7));
    }

    @Test
    void refundIsVisibleToAppTransaction() throws Exception {
        buyCoins("7", "c-3");
        assertTrue(spend(7, 60));
        // 스토어가 환불했고 알림이 처리된다
        appleStore.purchases.get("c-3").state = State.REVOKED;
        appleStore.purchases.get("c-3").revokedAt = Instant.now();
        call("POST", "/iap/notifications/apple", null, Map.of("id", "n-c3", "type", "REFUND", "targetKind", "product", "targetId", "c-3"));
        worker.sweepOnce();
        TransactionTemplate tx = new TransactionTemplate(txm);
        int seen = tx.execute(st -> {
            ledger.lockUser(7);
            return ledger.units(7, "");
        });
        assertEquals(0, seen, "환불 처리 뒤 units가 줄어든 것이 앱 트랜잭션에서 보인다");
        assertEquals(false, spend(7, 10), "환불된 코인은 더 쓸 수 없다");
    }

    @Test
    void refundAndSpendRunInOrderUnderRace() throws Exception {
        // 환불 처리(키트가 사용자 줄을 잠그고 원장을 바꿈)와 앱의 쓰기가 동시에 와도 잔액이 음수가 되지 않는다
        buyCoins("7", "c-4");
        appleStore.purchases.get("c-4").state = State.REVOKED;
        appleStore.purchases.get("c-4").revokedAt = Instant.now();
        call("POST", "/iap/notifications/apple", null, Map.of("id", "n-c4", "type", "REFUND", "targetKind", "product", "targetId", "c-4"));
        ExecutorService pool = Executors.newFixedThreadPool(2);
        CountDownLatch go = new CountDownLatch(1);
        Future<?> a = pool.submit(() -> { go.await(); worker.sweepOnce(); return null; });
        Future<Boolean> b = pool.submit(() -> { go.await(); return spend(7, 100); });
        go.countDown();
        a.get();
        boolean spent = b.get();
        pool.shutdown();
        int spentTotal = jdbc.query("SELECT spent FROM app_wallet WHERE user_id=7", rs -> rs.next() ? rs.getInt(1) : 0);
        int unitsNow = ledger.units(7, "");
        assertTrue(spentTotal <= 100);
        assertEquals(0, unitsNow);
        // 쓰기가 먼저였으면 spent=100(환불은 그 뒤), 환불이 먼저였으면 spent=0. 어느 쪽이든 원장과 모순이 없다
        assertEquals(spent ? 100 : 0, spentTotal);
    }

    @Test
    void lockUserOutsideTransactionThrows() {
        assertThrows(IllegalStateException.class, () -> ledger.lockUser(7));
    }

    @Test
    void entitlementsReadsActiveSubscriptions() throws Exception {
        String token = tokenOf("7");
        assertEquals(List.of(), ledger.entitlements(7));
        appleStore.purchases.put("s-1", fakePurchase("apple", "s-1", "com.example.pro", token, 30));
        assertEquals(200, submit("7", "apple", "com.example.pro", "s-1", null).status());
        assertEquals(List.of("pro"), ledger.entitlements(7));
        jdbc.update("UPDATE iap_subscriptions SET expires_at = now() - interval '1 day'");
        assertEquals(List.of(), ledger.entitlements(7), "만료된 구독은 권한이 없다");
    }
}
