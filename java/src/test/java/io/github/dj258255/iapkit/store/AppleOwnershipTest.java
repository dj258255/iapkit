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

    /** 부분 환불의 비율. 전액, 가족 공유 해제, 범위 밖 값, 환불이 아닌 거래는 0이다(Go판 TestAppleProratedRefund) */
    @Test
    void proratedRefundPercentage() {
        Object[][] cases = {{"REFUND_PRORATED", 40_000, true, 40_000}, {"REFUND_PRORATED", 100_000, true, 0}, {"REFUND_PRORATED", 0, true, 0}, {"REFUND_PRORATED", -1, true, 0},
                {"REFUND_PRORATED", null, true, 0}, {"REFUND_FULL", 50_000, true, 0}, {"FAMILY_REVOKE", 50_000, true, 0}, {null, null, true, 0}, {"REFUND_PRORATED", 40_000, false, 0}};
        for (Object[] c : cases) {
            JWSTransactionDecodedPayload t = txn("Consumable", "PURCHASED");
            if ((boolean) c[2]) t.setRevocationDate(1_700_000_000_000L);
            t.setRawRevocationType((String) c[0]);
            t.setRevocationPercentage((Integer) c[1]);
            Purchase p = AppleIapStore.fromApple(t);
            assertEquals(c[3], p.refundMilliPercent, java.util.Arrays.toString(c));
            assertEquals(c[3], p.copy().refundMilliPercent);
        }
    }

    @Test
    void subscriptionStatusDoesNotOverrideOwnership() {
        // 구독 상태 조회(Status)가 활성이어도 가족 공유로 받은 구독은 권한이 없다
        for (com.apple.itunes.storekit.model.Status st : new com.apple.itunes.storekit.model.Status[] {
                com.apple.itunes.storekit.model.Status.ACTIVE, com.apple.itunes.storekit.model.Status.BILLING_GRACE_PERIOD}) {
            Purchase own = AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "PURCHASED"));
            AppleIapStore.applyStatus(own, st, "PURCHASED");
            assertEquals(State.PAID, own.state);

            Purchase shared = AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "FAMILY_SHARED"));
            AppleIapStore.applyStatus(shared, st, "FAMILY_SHARED");
            assertEquals(State.INACTIVE, shared.state, "가족 공유 구독은 상태가 " + st + "여도 지급하지 않는다");

            Purchase assigned = AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "ASSIGNED"));
            AppleIapStore.applyStatus(assigned, st, "ASSIGNED");
            assertEquals(State.INACTIVE, assigned.state);
        }
        // 활성이 아니면 소유와 상관없이 권한 없음, 환불은 환불
        Purchase retry = AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "PURCHASED"));
        AppleIapStore.applyStatus(retry, com.apple.itunes.storekit.model.Status.BILLING_RETRY, "PURCHASED");
        assertEquals(State.INACTIVE, retry.state);
        Purchase refunded = AppleIapStore.fromApple(txn("Auto-Renewable Subscription", "FAMILY_SHARED"));
        AppleIapStore.applyStatus(refunded, com.apple.itunes.storekit.model.Status.REVOKED, "FAMILY_SHARED");
        assertEquals(State.REVOKED, refunded.state);
    }
}
