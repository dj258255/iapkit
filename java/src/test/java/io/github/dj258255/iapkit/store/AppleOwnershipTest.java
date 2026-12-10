package io.github.dj258255.iapkit.store;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.apple.itunes.storekit.model.JWSTransactionDecodedPayload;
import org.junit.jupiter.api.Test;

/** 가족 공유로 나눠 받은 거래는 지급하지 않는다(Go판 iap/apple.go의 appleOwned와 같은 판단). */
class AppleOwnershipTest {
    private static JWSTransactionDecodedPayload txn(String type, String ownership) {
        JWSTransactionDecodedPayload t = new JWSTransactionDecodedPayload();
        t.setRawType(type);
        t.setRawInAppOwnershipType(ownership);
        t.setTransactionId("t1");
        t.setOriginalTransactionId("o1");
        t.setBundleId("com.example.app");
        t.setProductId("com.example.pro");
        return t;
    }

    @Test
    void ownedValues() {
        assertTrue(AppleIapStore.owned("PURCHASED"));
        assertTrue(AppleIapStore.owned(""));
        assertTrue(AppleIapStore.owned(null));
        assertFalse(AppleIapStore.owned("FAMILY_SHARED"));
        assertFalse(AppleIapStore.owned("ASSIGNED"));
        assertFalse(AppleIapStore.owned("SOMETHING_NEW"));
    }

    @Test
    void familySharedSubscriptionIsNotGranted() {
        assertEquals(State.PAID, AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "PURCHASED")).state);
        assertEquals(State.INACTIVE, AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "FAMILY_SHARED")).state);
        assertEquals(State.INACTIVE, AppleIapStore.fromApple(txn("Non-Consumable", "FAMILY_SHARED")).state);
        // 라이브러리가 모르는 새 유형도 막는다
        assertEquals(State.INACTIVE, AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "ASSIGNED")).state);
    }

    @Test
    void consumableIgnoresOwnership() {
        // 소모성은 가족 공유가 되지 않는다. 모르는 값이 와도 돈을 낸 사람이 받는다
        assertEquals(State.PAID, AppleIapStore.fromApple(txn("Consumable", "SOMETHING_NEW")).state);
    }

    @Test
    void revokedWinsOverOwnership() {
        JWSTransactionDecodedPayload t = txn("Auto-Renewable Subscription", "FAMILY_SHARED");
        t.setRevocationDate(1_700_000_000_000L);
        assertEquals(State.REVOKED, AppleIapStore.fromApple(t).state);
    }
}
