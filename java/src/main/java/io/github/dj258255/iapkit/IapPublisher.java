package io.github.dj258255.iapkit;

import java.util.regex.Pattern;

/**
 * 이름 붙은 출구(Go판 Publisher). name은 커서 줄(iap_webhook_state)의 키이고 웹훅 이름과 겹치면 안 된다(소문자·숫자·-·_ 63자까지).
 * 이 빈이 있으면 정기 작업이 {@link IapEvents}로 이벤트를 낸다. 서버가 여러 대여도 이름마다 한 대만 낸다.
 */
public record IapPublisher(String name, IapEventPublisher out) {
    static final Pattern NAME = Pattern.compile("^[a-z0-9][a-z0-9_-]{0,62}$");

    /** 이름과 out이 쓸 수 있는지 */
    public boolean valid() { return name != null && NAME.matcher(name).matches() && out != null; }
}
