package io.github.dj258255.iapkit.store;

import java.time.Instant;
import java.util.List;

/** 환불·취소된 구매 목록을 내줄 수 있는 스토어(구글 Voided Purchases API). 환불 알림이 빠졌을 때의 대비다(Go판 iap.VoidedLister). */
public interface IapVoidedLister {
    /** token은 구매 토큰, orderId는 주문 ID(없을 수 있다) */
    record VoidedPurchase(String token, String orderId, Instant voidedAt) {}

    List<VoidedPurchase> voided(Instant since);
}
