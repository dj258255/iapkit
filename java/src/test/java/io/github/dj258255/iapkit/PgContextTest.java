package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;

import java.util.Arrays;
import java.util.Set;
import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;

/** 설정으로 켠 공급자와 외부 구매 보고가 실제 앱 컨텍스트의 IapWeb에 연결되는지 */
@RequiresDb
@SpringBootTest(classes = TestApp.class, webEnvironment = SpringBootTest.WebEnvironment.MOCK,
        properties = {"iapkit.enabled=true", "iapkit.worker=false", "iapkit.modules=web", "spring.main.banner-mode=off"})
class PgContextTest {
    @DynamicPropertySource
    static void settings(DynamicPropertyRegistry r) throws Exception {
        TestDb.Schema s = TestDb.newSchema();
        r.add("spring.datasource.url", s::jdbcUrl);
        r.add("spring.datasource.username", s::user);
        r.add("spring.datasource.password", s::password);
        r.add("spring.datasource.hikari.maximum-pool-size", () -> "3");
        for (String kv : PgConfigTest.ALL) r.add(kv.substring(0, kv.indexOf('=')), () -> kv.substring(kv.indexOf('=') + 1));
        for (String kv : Arrays.asList("IAP_APPLE_EXTERNAL_REPORTS=on", "IAP_APPLE_KEY_P8=-----BEGIN PRIVATE KEY-----\\nabc\\n-----END PRIVATE KEY-----",
                "IAP_APPLE_KEY_ID=K", "IAP_APPLE_ISSUER_ID=I", "IAP_APPLE_BUNDLE_ID=com.example.app")) {
            r.add(kv.substring(0, kv.indexOf('=')), () -> kv.substring(kv.indexOf('=') + 1));
        }
    }

    @Autowired IapWeb web;

    @Test
    void 켠_것이_모두_연결된다() {
        assertEquals(Set.of("inicis", "kcp", "nicepay", "paypal", "portone", "stripe", "toss"), web.providers.keySet());
        assertNotNull(web.appleExternal);
    }
}
