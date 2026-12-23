package io.github.dj258255.iapkit.pay;

import java.time.Instant;

/**
 * 취소 한 건. key는 공급자 취소 거래 키(토스 transactionKey)이고 결제 안에서 유일하다.
 * cumulative면 amount가 건별 금액이 아니라 지금까지의 취소 합계다(건별 취소를 주지 않는 공급자, 이니시스). 키트는 늘어난 만큼을 새 취소로 적는다
 */
public record PayCancel(String key, long amount, String reason, Instant at, boolean cumulative) {
    public PayCancel(String key, long amount, String reason, Instant at) { this(key, amount, reason, at, false); }

    @Override public String toString() { return "PayCancel[amount=" + amount + "]"; }
}
