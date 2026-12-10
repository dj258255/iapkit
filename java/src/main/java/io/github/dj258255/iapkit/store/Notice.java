package io.github.dj258255.iapkit.store;

import java.time.Instant;

/**
 * 스토어가 보낸 알림에서 꺼낸 것. 알림 내용으로 상태를 판단하지 않고, "이 거래를 다시 물어보라"는 신호로만 쓴다.
 * target이 null이면 다시 물어볼 거래가 없다.
 */
public record Notice(String route, String id, String type, Env env, Instant sentAt, boolean test, Ref target,
                     String originalId, String orderId, boolean voided) {}
