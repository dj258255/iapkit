package example;

import io.github.dj258255.iapkit.IapCatalog;
import io.github.dj258255.iapkit.IapUserResolver;
import io.github.dj258255.iapkit.store.FakeIapStore;
import io.github.dj258255.iapkit.store.IapStore;
import jakarta.servlet.http.HttpServletRequest;
import java.util.List;
import java.util.Map;
import java.util.Optional;
import org.springframework.beans.factory.ObjectProvider;
import org.springframework.boot.SpringApplication;
import org.springframework.boot.autoconfigure.SpringBootApplication;
import org.springframework.boot.autoconfigure.condition.ConditionalOnExpression;
import org.springframework.context.annotation.Bean;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RestController;

/**
 * iapkit을 붙인 가장 작은 서버(Go판 example/과 같은 일을 한다). 읽는 순서: 이 파일(조립) → CoinWallet(코인 쓰기) → ExampleAppTest(구매 제출부터 권한 조회까지).
 * 로그인과 가짜 구매 등록(/dev/*)은 보여 주기용이다. 실제 앱에서는 자기 인증으로 바꾸고 /dev 경로는 두지 않는다.
 *
 * <p>조립은 거의 설정이다: 앱이 주는 빈은 IapUserResolver(필수)와 IapCatalog뿐이다. 마이그레이션, 상품 등록, 경로, 정기 대조는 키트가 한다.
 */
@SpringBootApplication
public class ExampleApp {
    /** 스토어에서 이 앱을 가리키는 값(애플 번들 ID, 구글 패키지 이름) */
    public static final String APP_ID = "com.example.app";
    /** EXAMPLE_FAKE=1(또는 true)이면 키 없이 가짜 스토어로 켠다 */
    static final String FAKE = "'${example.fake:0}' == '1' or '${example.fake:0}' == 'true'";

    public static void main(String[] args) {
        SpringApplication.run(ExampleApp.class, args);
    }

    /** 이 앱이 파는 것이다. 키트는 상품 이름의 뜻을 모르고 이 목록만 본다 */
    @Bean
    IapCatalog catalog() {
        return new IapCatalog(
                List.of(new IapCatalog.Subscription("apple", "com.example.pro", "pro"), new IapCatalog.Subscription("google", "com.example.pro", "pro")),
                List.of(new IapCatalog.OneTime("apple", "com.example.coins.100", 100), new IapCatalog.OneTime("google", "com.example.coins.100", 100)),
                List.of(new IapCatalog.Plan("apple", "com.example.pro", "", "month")));
    }

    /**
     * X-User 헤더의 숫자를 사용자 번호로 믿고, 없는 사용자면 만든다. 보여 주기용이다.
     * 실제 앱에서는 세션이나 토큰을 확인하는 자기 인증을 여기에 넣는다. 로그인이 안 됐으면 빈 값을 돌려주고, 키트가 401로 답한다.
     */
    @Bean
    IapUserResolver userResolver(JdbcTemplate jdbc) {
        return (HttpServletRequest req) -> {
            String header = req.getHeader("X-User");
            if (header == null) return Optional.empty();
            try {
                long id = Long.parseLong(header.trim());
                if (id <= 0) return Optional.empty();
                jdbc.update("INSERT INTO users(id) VALUES (?) ON CONFLICT DO NOTHING", id);
                return Optional.of(id);
            } catch (NumberFormatException e) {
                return Optional.empty();
            }
        };
    }

    /** 스토어 키 없이 흐름을 따라가 보려고 쓰는 가짜 스토어(EXAMPLE_FAKE=1). 진짜 결제는 되지 않는다 */
    @Bean
    @ConditionalOnExpression(FAKE)
    FakeIapStore fakeAppleStore() { return new FakeIapStore("apple", APP_ID); }

    @RestController
    static class Health {
        private final ObjectProvider<IapStore> stores;

        Health(ObjectProvider<IapStore> stores) { this.stores = stores; }

        /** iap가 false면 켜진 스토어가 하나도 없다(설정이 없거나 틀림) */
        @GetMapping("/healthz")
        Map<String, Object> healthz() { return Map.of("ok", true, "iap", stores.iterator().hasNext()); }
    }
}
