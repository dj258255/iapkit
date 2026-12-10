package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;

import org.junit.jupiter.api.Test;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;
import org.springframework.http.MediaType;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 요청 본문 한도(1MiB, Go판 MaxBytesReader와 같다)와 구글 알림의 인증 순서 */
@Import(BodyLimitTest.Auth.class)
class BodyLimitTest extends IapTestBase {
    @Configuration
    static class Auth {
        @Bean
        IapPushAuth pushAuth() {
            return h -> {
                if (!"Bearer ok".equals(h)) throw new SecurityException("bad token");
            };
        }
    }

    static final int LIMIT = 1 << 20;

    int post(String path, String user, String auth, byte[] body) throws Exception {
        var req = MockMvcRequestBuilders.post(path).contentType(MediaType.APPLICATION_JSON).content(body);
        if (user != null) req.header("X-User", user);
        if (auth != null) req.header("Authorization", auth);
        return mvc.perform(req).andReturn().getResponse().getStatus();
    }

    static byte[] big(int size) {
        byte[] b = new byte[size];
        java.util.Arrays.fill(b, (byte) ' ');
        b[0] = '{';
        b[size - 1] = '}';
        return b;
    }

    @Test
    void oversizedBodiesAreRejected() throws Exception {
        assertEquals(400, post("/iap/notifications/apple", null, null, big(LIMIT + 1)));
        assertEquals(400, post("/iap/purchases", "7", null, big(LIMIT + 1)));
        assertEquals(400, post("/iap/intent", "7", null, big(LIMIT + 1)));
        assertEquals(400, post("/iap/intent/release", "7", null, big(LIMIT + 1)));
        // 한도 안의 본문은 읽는다(형식이 틀려서 400이 아니라, 내용이 비어 있어 처리된다)
        assertEquals(400, post("/iap/purchases", "7", null, big(LIMIT))); // 빈 객체라 필수 값이 없어 400
        assertEquals(200, post("/iap/notifications/apple", null, null, "{\"id\":\"x\",\"test\":true}".getBytes()));
    }

    @Test
    void googleChecksAuthBeforeReadingBody() throws Exception {
        byte[] ok = "{\"id\":\"g1\",\"test\":true}".getBytes();
        assertEquals(401, post("/iap/notifications/google", null, null, ok));
        assertEquals(401, post("/iap/notifications/google", null, "Bearer wrong", ok));
        assertEquals(401, post("/iap/notifications/google", null, null, big(LIMIT + 1)), "인증이 없으면 본문 크기와 무관하게 401");
        assertEquals(401, post("/iap/notifications/google", null, null, big(10)));
        assertEquals(400, post("/iap/notifications/google", null, "Bearer ok", big(LIMIT + 1)));
        assertEquals(200, post("/iap/notifications/google", null, "Bearer ok", ok));
        assertEquals(1, count("SELECT count(*) FROM iap_notifications WHERE route='google'"));
    }
}
