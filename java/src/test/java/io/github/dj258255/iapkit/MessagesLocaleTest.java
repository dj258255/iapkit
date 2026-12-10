package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotEquals;

import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.boot.context.properties.bind.Binder;
import org.springframework.boot.context.properties.source.MapConfigurationPropertySource;

/** 기본 오류 문구의 언어 설정(이슈 #11). DB 없이 돈다 */
class MessagesLocaleTest {
    @Test
    void bundlesHaveSameKeys() {
        assertEquals(IapRules.DEFAULT_MESSAGES.keySet(), IapRules.DEFAULT_MESSAGES_EN.keySet());
        IapRules.DEFAULT_MESSAGES_EN.values().forEach(v -> assertFalse(v.isBlank()));
    }

    @Test
    void defaultStaysKorean() {
        for (String k : IapRules.DEFAULT_MESSAGES.keySet()) {
            assertEquals(IapRules.DEFAULT_MESSAGES.get(k), IapRules.none().message(k));
            assertEquals(IapRules.DEFAULT_MESSAGES.get(k), IapRules.builder().locale("ko").build().message(k));
            assertEquals(IapRules.DEFAULT_MESSAGES.get(k), IapRules.builder().locale("fr").build().message(k), "모르는 값은 한국어");
        }
    }

    @Test
    void englishAndOverride() {
        IapRules en = IapRules.builder().locale("EN").messages(Map.of("unauthorized", "x")).build();
        assertEquals("x", en.message("unauthorized"), "앱이 준 문구가 먼저");
        assertEquals(IapRules.DEFAULT_MESSAGES_EN.get("not_found"), en.message("not_found"));
        assertNotEquals(IapRules.DEFAULT_MESSAGES.get("not_found"), en.message("not_found"));
    }

    @Test
    void propertyPicksLocale() {
        IapProperties dflt = new Binder(new MapConfigurationPropertySource(Map.of())).bindOrCreate("iapkit", IapProperties.class);
        assertEquals(IapRules.DEFAULT_MESSAGES.get("iap_busy"), new IapAutoConfiguration().iapRules(dflt).message("iap_busy"));
        IapProperties en = new Binder(new MapConfigurationPropertySource(Map.of("iapkit.messages.locale", "en")))
                .bindOrCreate("iapkit", IapProperties.class);
        assertEquals(IapRules.DEFAULT_MESSAGES_EN.get("iap_busy"), new IapAutoConfiguration().iapRules(en).message("iap_busy"));
    }
}
