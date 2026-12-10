package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.FakeIapStore;
import io.github.dj258255.iapkit.store.IapStore;
import jakarta.servlet.http.HttpServletRequest;
import java.util.List;
import java.util.Optional;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.autoconfigure.EnableAutoConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.jdbc.core.JdbcTemplate;

/** 키트를 붙인 가장 작은 앱(예제 흐름과 같다). X-User 헤더의 숫자를 사용자 번호로 믿고 없으면 만든다 */
@Configuration
@EnableAutoConfiguration
public class TestApp {
    public static final String APP_ID = "com.example.app";

    @Bean
    IapCatalog catalog() {
        return new IapCatalog(
                List.of(new IapCatalog.Subscription("apple", "com.example.pro", "pro"), new IapCatalog.Subscription("google", "com.example.pro", "pro")),
                List.of(new IapCatalog.OneTime("apple", "com.example.coins.100", 100), new IapCatalog.OneTime("google", "com.example.coins.100", 100),
                        new IapCatalog.OneTime("apple", "com.example.shelf.1", 1), new IapCatalog.OneTime("google", "com.example.shelf.1", 1),
                        new IapCatalog.OneTime("apple", "com.example.shelf.3", 3), new IapCatalog.OneTime("google", "com.example.shelf.3", 3)),
                List.of(new IapCatalog.Plan("apple", "com.example.pro", "", "month")));
    }

    @Bean
    FakeIapStore appleStore() { return new FakeIapStore("apple", APP_ID); }

    @Bean
    FakeIapStore.Refundable googleStore() { return new FakeIapStore.Refundable("google", APP_ID); }

    @Bean
    IapUserResolver resolver(@Autowired JdbcTemplate jdbc) {
        return (HttpServletRequest r) -> {
            String h = r.getHeader("X-User");
            if (h == null) return Optional.empty();
            try {
                long id = Long.parseLong(h);
                if (id <= 0) return Optional.empty();
                jdbc.update("INSERT INTO users(id) VALUES (?) ON CONFLICT DO NOTHING", id);
                return Optional.of(id);
            } catch (NumberFormatException e) {
                return Optional.empty();
            }
        };
    }

    // IapStore 타입으로 모이도록 상위 타입 확인용(자동 설정이 ObjectProvider<IapStore>로 받는다)
    @SuppressWarnings("unused")
    private static void typeCheck(IapStore s) {}
}
