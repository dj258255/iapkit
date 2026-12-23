package io.github.dj258255.iapkit.pay;

import java.time.Instant;

/** 취소 한 건. key는 공급자 취소 거래 키(토스 transactionKey)이고 결제 안에서 유일하다 */
public record PayCancel(String key, long amount, String reason, Instant at) {
    @Override public String toString() { return "PayCancel[amount=" + amount + "]"; }
}
