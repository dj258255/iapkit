package io.github.dj258255.iapkit;

import java.net.URI;
import java.util.Base64;
import java.util.List;
import java.util.regex.Pattern;

/**
 * 이벤트를 받는 곳 하나(Go판 Webhook). {@code iapkit.webhooks[]}로 설정한다.
 *
 * @param name 상태 줄의 키. 소문자·숫자·-·_ 63자까지. 바꾸면 처음 켠 것으로 본다
 * @param url https:// (시험·로컬은 http://)
 * @param secrets 서명 키. Standard Webhooks 모양 "whsec_&lt;base64&gt;"(24바이트 이상). 여러 개면 모두로 서명해 webhook-signature에 나란히 싣는다
 *     (키를 바꾸는 동안 받는 쪽이 옛 키와 새 키 중 하나로 확인할 수 있다)
 */
public record IapWebhook(String name, String url, List<String> secrets) {
    static final Pattern NAME = Pattern.compile("^[a-z0-9][a-z0-9_-]{0,62}$");

    public IapWebhook {
        secrets = secrets == null ? List.of() : List.copyOf(secrets);
    }

    /** 설정이 쓸 수 있는지 본다(Go판 Webhook.Check). 틀리면 이유를 담은 IllegalArgumentException */
    public void check() {
        if (name == null || !NAME.matcher(name).matches()) throw new IllegalArgumentException("이름 \"" + name + "\": 소문자·숫자·-·_ 63자까지");
        URI u;
        try {
            u = url == null ? null : URI.create(url);
        } catch (IllegalArgumentException e) {
            u = null;
        }
        if (u == null || u.getScheme() == null || !(u.getScheme().equals("https") || u.getScheme().equals("http")) || u.getHost() == null) {
            throw new IllegalArgumentException(name + ": 주소가 http(s)://가 아니다");
        }
        if (secrets.isEmpty()) throw new IllegalArgumentException(name + ": 서명 키가 없다");
        for (String s : secrets) {
            try {
                key(s);
            } catch (IllegalArgumentException e) {
                throw new IllegalArgumentException(name + ": " + e.getMessage());
            }
        }
    }

    static byte[] key(String secret) {
        byte[] k;
        try {
            k = Base64.getDecoder().decode(secret.startsWith("whsec_") ? secret.substring(6) : secret);
        } catch (IllegalArgumentException e) {
            k = null;
        }
        if (k == null || k.length < 24) throw new IllegalArgumentException("서명 키는 whsec_ 뒤에 24바이트 이상을 base64로");
        return k;
    }
}
