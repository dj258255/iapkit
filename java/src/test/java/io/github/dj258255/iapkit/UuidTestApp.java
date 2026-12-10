package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.FakeIapStore;
import jakarta.servlet.http.HttpServletRequest;
import java.util.List;
import java.util.Optional;
import java.util.UUID;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.autoconfigure.EnableAutoConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.jdbc.core.JdbcTemplate;

/** 사용자 번호가 UUID인 앱(users.id UUID)에 키트를 붙인 가장 작은 앱. X-User 헤더의 UUID 글자를 믿고 없으면 만든다 */
@Configuration
@EnableAutoConfiguration
public class UuidTestApp {
    public static final String APP_ID = "com.example.app";

    @Bean
    IapCatalog catalog() {
        return new IapCatalog(
                List.of(new IapCatalog.Subscription("apple", "com.example.pro", "pro")),
                List.of(new IapCatalog.OneTime("apple", "com.example.coins.100", 100), new IapCatalog.OneTime("google", "com.example.coins.100", 100)),
                List.of(new IapCatalog.Plan("apple", "com.example.pro", "", "month")));
    }

    @Bean
    FakeIapStore appleStore() { return new FakeIapStore("apple", APP_ID); }

    @Bean
    FakeIapStore.Refundable googleStore() { return new FakeIapStore.Refundable("google", APP_ID); }

    @Bean
    IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }

    @Bean
    IapUserIdResolver resolver(@Autowired JdbcTemplate jdbc) {
        return (HttpServletRequest r) -> {
            if ("1".equals(r.getHeader("X-Wrong-Kind"))) return Optional.of(5L); // UUID 테이블에 정수 번호를 주는 앱의 실수
            String h = r.getHeader("X-User");
            if (h == null) return Optional.empty();
            UUID id = UUID.fromString(h);
            jdbc.update("INSERT INTO users(id) VALUES (?) ON CONFLICT DO NOTHING", id);
            return Optional.of(id);
        };
    }
}
