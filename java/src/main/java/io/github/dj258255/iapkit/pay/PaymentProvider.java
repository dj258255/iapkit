package io.github.dj258255.iapkit.pay;

import io.github.dj258255.iapkit.store.Env;
import org.springframework.http.HttpHeaders;

/**
 * PG 하나(spec.md 16장). 빈으로 등록하면 그 경로의 결제가 켜진다. 모든 메서드는 공급자에 다시 물은 결과만 돌려준다.
 * 구현은 오류 문구에 결제 키, 비밀 값, 응답 본문을 넣지 않는다(키트가 로그와 알림 처리 기록에 남긴다).
 */
public interface PaymentProvider {
    String route();

    /** 이 공급자 설정이 시험용인지(토스: test_ 키면 샌드박스). 결제 시도와 원장 줄에 그대로 적는다 */
    Env env();

    /** 결제를 승인한다. 거절이면 {@link PaymentException}, 결과를 모르면 {@link PaymentUnknownException} */
    Payment confirm(ConfirmRequest req);

    /** 결제 키로 지금 상태를 묻는다. 없으면 {@link PaymentNotFoundException} */
    Payment get(String providerKey);

    /** 전액 또는 일부를 취소한다. 응답은 취소가 반영된 결제다 */
    Payment cancel(CancelRequest req);

    /** 알림 본문을 확인하고(서명 키를 줬으면 서명도) 다시 볼 결제를 꺼낸다. {@link BadWebhookException}, {@link BadSignatureException} */
    PaymentHint parseWebhook(HttpHeaders headers, byte[] body);
}
