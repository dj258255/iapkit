package io.github.dj258255.iapkit.pay;

/** 알림 본문의 형식이 틀렸다 */
public class BadWebhookException extends RuntimeException {
    public BadWebhookException() { super("iap: bad webhook"); }
}
