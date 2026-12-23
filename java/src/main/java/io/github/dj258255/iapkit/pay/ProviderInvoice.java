package io.github.dj258255.iapkit.pay;

import java.time.Instant;

/** 구독 청구 한 번. amount는 최소 단위 정수, paidAt은 결제되지 않았으면 null */
public record ProviderInvoice(String id, boolean paid, long amount, String currency, Instant paidAt) {
}
