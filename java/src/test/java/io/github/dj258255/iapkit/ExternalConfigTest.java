package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import io.github.dj258255.iapkit.store.AppleExternal;
import io.github.dj258255.iapkit.store.GoogleExternal;
import org.junit.jupiter.api.Test;
import org.springframework.boot.autoconfigure.AutoConfigurations;
import org.springframework.boot.test.context.runner.ApplicationContextRunner;

/** 외부 구매 보고 켜기(Go판 TestAppleExternalFromEnv, TestGoogleExternalFromEnv). DB 없이 자동 설정만 본다 */
class ExternalConfigTest {
    private final ApplicationContextRunner runner = new ApplicationContextRunner()
            .withConfiguration(AutoConfigurations.of(IapStoreAutoConfiguration.class))
            .withPropertyValues("iapkit.enabled=true");

    private static final String[] APPLE_ENV = {"IAP_APPLE_KEY_P8=-----BEGIN PRIVATE KEY-----\\nabc\\n-----END PRIVATE KEY-----", "IAP_APPLE_KEY_ID=K",
            "IAP_APPLE_ISSUER_ID=I", "IAP_APPLE_BUNDLE_ID=com.example.app"};

    private static void off(org.springframework.boot.test.context.assertj.AssertableApplicationContext c) {
        assertEquals(null, c.getStartupFailure());
        assertEquals(0, c.getBeanNamesForType(AppleExternal.class).length);
        assertEquals(0, c.getBeanNamesForType(GoogleExternal.class).length);
    }

    private void fails(String message, String... properties) {
        runner.withPropertyValues(properties).run(c -> {
            assertNotNull(c.getStartupFailure(), message);
            Throwable t = c.getStartupFailure();
            while (t.getCause() != null) t = t.getCause();
            assertTrue(t.getMessage().contains("on"), t.getMessage());
        });
    }

    @Test
    void offByDefault() {
        runner.run(ExternalConfigTest::off);
        runner.withPropertyValues("IAP_APPLE_EXTERNAL_REPORTS=off", "IAP_GOOGLE_EXTERNAL_REPORTS=").run(ExternalConfigTest::off);
        runner.withPropertyValues("iapkit.apple.external-reports=off", "iapkit.google.external-reports=false").run(ExternalConfigTest::off);
    }

    @Test
    void onWithoutKeysOrBadValueFails() {
        fails("키 없이 켜짐", "IAP_APPLE_EXTERNAL_REPORTS=on");
        fails("모르는 값", "IAP_APPLE_EXTERNAL_REPORTS=yes");
        fails("키 없이 켜짐", "iapkit.google.external-reports=on");
        fails("모르는 값", "IAP_GOOGLE_EXTERNAL_REPORTS=1");
    }

    @Test
    void appleWithGoEnvironmentNames() {
        runner.withPropertyValues("IAP_APPLE_EXTERNAL_REPORTS=on").withPropertyValues(APPLE_ENV)
                .run(c -> assertEquals("com.example.app", c.getBean(AppleExternal.class).bundleId()));
    }

    @Test
    void googleWithProperties() {
        String key = "{\"type\":\"service_account\",\"project_id\":\"p\",\"private_key_id\":\"k\",\"private_key\":\""
                + ExternalTestKeys.rsaPem().replace("\r", "").replace("\n", "\\n") + "\",\"client_email\":\"a@p.iam.gserviceaccount.com\",\"client_id\":\"1\"}";
        String encoded = java.util.Base64.getEncoder().encodeToString(key.getBytes(java.nio.charset.StandardCharsets.UTF_8));
        runner.withPropertyValues("IAP_GOOGLE_EXTERNAL_REPORTS=on", "IAP_GOOGLE_KEY_JSON=" + encoded, "IAP_GOOGLE_PACKAGE=com.example.app")
                .run(c -> assertEquals("com.example.app", c.getBean(GoogleExternal.class).packageName()));
    }
}
