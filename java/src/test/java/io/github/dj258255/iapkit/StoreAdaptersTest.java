package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.apple.itunes.storekit.model.Status;
import com.google.api.services.androidpublisher.model.ProductLineItem;
import com.google.api.services.androidpublisher.model.ProductOfferDetails;
import com.google.api.services.androidpublisher.model.ProductPurchaseV2;
import com.google.api.services.androidpublisher.model.PurchaseStateContext;
import io.github.dj258255.iapkit.store.AppleIapStore;
import io.github.dj258255.iapkit.store.GoogleIapStore;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Notice;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import io.github.dj258255.iapkit.store.StoreException;
import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.List;
import org.junit.jupiter.api.Test;

/** 실제 스토어를 부르지 않고 확인할 수 있는 어댑터의 변환 규칙. 스토어 호출 자체는 시험하지 못했다 */
class StoreAdaptersTest {
    final GoogleIapStore google = new GoogleIapStore(null, "com.example.app");

    static byte[] push(String messageId, String dataJson) {
        String data = Base64.getEncoder().encodeToString(dataJson.getBytes(StandardCharsets.UTF_8));
        return ("{\"message\":{\"messageId\":\"" + messageId + "\",\"data\":\"" + data + "\"}}").getBytes(StandardCharsets.UTF_8);
    }

    @Test
    void googleNotices() {
        Notice sub = google.parseNotice(push("m1", "{\"packageName\":\"com.example.app\",\"eventTimeMillis\":\"1700000000000\",\"subscriptionNotification\":{\"notificationType\":2,\"purchaseToken\":\"tok\"}}"));
        assertEquals("subscription/2", sub.type());
        assertEquals(Kind.SUBSCRIPTION, sub.target().kind());
        assertEquals("tok", sub.originalId());
        Notice one = google.parseNotice(push("m2", "{\"packageName\":\"com.example.app\",\"oneTimeProductNotification\":{\"notificationType\":1,\"purchaseToken\":\"t2\"}}"));
        assertEquals(Kind.PRODUCT, one.target().kind());
        Notice voided = google.parseNotice(push("m3", "{\"packageName\":\"com.example.app\",\"voidedPurchaseNotification\":{\"purchaseToken\":\"t3\",\"orderId\":\"GPA.1\",\"productType\":2}}"));
        assertTrue(voided.voided());
        assertEquals("voided/2", voided.type());
        assertEquals("GPA.1", voided.orderId());
        assertEquals(Kind.PRODUCT, voided.target().kind());
        Notice test = google.parseNotice(push("m4", "{\"packageName\":\"x\",\"testNotification\":{\"version\":\"1.0\"}}"));
        assertTrue(test.test());
        Notice unknown = google.parseNotice(push("m5", "{\"packageName\":\"com.example.app\"}"));
        assertEquals("unknown", unknown.type());
        assertNull(unknown.target());
        assertEquals(StoreException.Type.WRONG_APP, assertThrows(StoreException.class, () -> google.parseNotice(push("m6", "{\"packageName\":\"other\",\"subscriptionNotification\":{}}"))).type());
        assertEquals(StoreException.Type.BAD_NOTICE, assertThrows(StoreException.class, () -> google.parseNotice("{}".getBytes())).type());
        assertEquals(StoreException.Type.BAD_NOTICE, assertThrows(StoreException.class, () -> google.parseNotice("not json".getBytes())).type());
    }

    @Test
    void googleProductMapping() throws Exception {
        ProductPurchaseV2 r = new ProductPurchaseV2()
                .setOrderId("GPA.7").setPurchaseCompletionTime("2026-12-01T00:00:00Z").setAcknowledgementState("ACKNOWLEDGEMENT_STATE_PENDING")
                .setPurchaseStateContext(new PurchaseStateContext().setPurchaseState("PURCHASED")).setRegionCode("KR")
                .setObfuscatedExternalAccountId("11111111-1111-1111-1111-111111111111")
                .setProductLineItem(List.of(new ProductLineItem().setProductId("coins").setProductOfferDetails(new ProductOfferDetails().setQuantity(1).setConsumptionState("CONSUMPTION_STATE_CONSUMED"))));
        var m = GoogleIapStore.class.getDeclaredMethod("fromProduct", String.class, ProductPurchaseV2.class);
        m.setAccessible(true);
        Purchase p = (Purchase) m.invoke(google, "tok", r);
        assertEquals(State.PAID, p.state);
        assertEquals("tok", p.originalTransactionId);
        assertEquals("GPA.7", p.transactionId);
        assertTrue(p.consumed && p.acknowledged);
        assertEquals("KR", p.country);
        assertEquals("com.example.app", p.bundleId);
        r.getPurchaseStateContext().setPurchaseState("PENDING");
        assertEquals(State.PENDING, ((Purchase) m.invoke(google, "tok", r)).state);
        r.getPurchaseStateContext().setPurchaseState("CANCELLED");
        assertEquals(State.REVOKED, ((Purchase) m.invoke(google, "tok", r)).state);
    }

    @Test
    void stateMapping() throws Exception {
        var m = GoogleIapStore.class.getDeclaredMethod("subscriptionState", String.class);
        m.setAccessible(true);
        assertEquals(State.PAID, m.invoke(null, "SUBSCRIPTION_STATE_ACTIVE"));
        assertEquals(State.PAID, m.invoke(null, "SUBSCRIPTION_STATE_CANCELED"));
        assertEquals(State.PENDING, m.invoke(null, "SUBSCRIPTION_STATE_PENDING"));
        assertEquals(State.INACTIVE, m.invoke(null, "SUBSCRIPTION_STATE_EXPIRED"));
        var a = AppleIapStore.class.getDeclaredMethod("appleStatus", Status.class, State.class);
        a.setAccessible(true);
        assertEquals(State.PAID, a.invoke(null, Status.ACTIVE, State.PAID));
        assertEquals(State.PAID, a.invoke(null, Status.BILLING_GRACE_PERIOD, State.PAID));
        assertEquals(State.INACTIVE, a.invoke(null, Status.BILLING_RETRY, State.PAID));
        assertEquals(State.INACTIVE, a.invoke(null, Status.EXPIRED, State.PAID));
        assertEquals(State.REVOKED, a.invoke(null, Status.REVOKED, State.PAID));
        assertEquals(State.REVOKED, a.invoke(null, Status.ACTIVE, State.REVOKED), "거래가 환불이면 구독 상태가 활성이어도 환불");
    }

    @Test
    void googleVerifyAndRefundGuards() {
        assertThrows(StoreException.class, () -> google.verify(Kind.PRODUCT, ""));
        assertEquals("tok", google.verify(Kind.PRODUCT, "tok").id());
        assertThrows(IllegalArgumentException.class, () -> google.refund(""));
    }
}
