package io.github.dj258255.iapkit;

/**
 * 사람이 봐야 하는 밀린 일이 있을 때 한 시간에 한 번(종류마다) 발행하는 Spring 이벤트(Go판 Kit.OnAlert의 Spring식).
 * 앱이 {@code @EventListener}로 받아 메신저로 보내는 등에 쓴다. 로그에도 "iap alert:"로 남는다.
 *
 * @param key 경보 종류(예: unconfirmed, refunds, stuck)
 * @param message 사람이 읽을 글(영어, 로그와 같다)
 */
public record IapAlertEvent(String key, String message) {}
