package io.github.dj258255.iapkit.pay;

/** 웹훅을 받았다는 답에 정해진 본문을 요구하는 공급자(나이스 "OK" 등). 없으면 빈 200이다 */
public interface WebhookAcker {
    Ack webhookAck();

    record Ack(String contentType, String body) {}
}
