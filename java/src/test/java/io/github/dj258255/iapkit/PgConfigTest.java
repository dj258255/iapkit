package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertSame;

import io.github.dj258255.iapkit.pay.FakePaymentProvider;
import io.github.dj258255.iapkit.pay.PaymentProvider;
import io.github.dj258255.iapkit.store.Env;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import org.junit.jupiter.api.Test;
import org.springframework.boot.autoconfigure.AutoConfigurations;
import org.springframework.boot.test.context.runner.ApplicationContextRunner;
import org.springframework.context.ApplicationContext;
import org.springframework.mock.env.MockEnvironment;

/** 결제 공급자를 설정으로 켜기(Go판 PaymentsFromEnv). DB 없이 자동 설정만 본다 */
class PgConfigTest {
    private final ApplicationContextRunner runner = new ApplicationContextRunner()
            .withConfiguration(AutoConfigurations.of(IapStoreAutoConfiguration.class, IapPgAutoConfiguration.class))
            .withPropertyValues("iapkit.enabled=true");

    static final String[] ALL = {"IAP_TOSS_SECRET_KEY=test_sk_x", "IAP_PORTONE_API_SECRET=x", "IAP_PORTONE_TEST=true", "IAP_STRIPE_SECRET_KEY=sk_test_x",
            "IAP_PAYPAL_CLIENT_ID=x", "IAP_PAYPAL_SANDBOX=true", "IAP_NICEPAY_CLIENT_KEY=x", "IAP_NICEPAY_SANDBOX=true", "IAP_INICIS_MID=INIpayTest",
            "IAP_INICIS_SANDBOX=true", "IAP_KCP_SITE_CODE=T0000", "IAP_KCP_SANDBOX=true", "IAP_KCP_CERT=-----BEGIN CERTIFICATE-----\\nabc\\n-----END CERTIFICATE-----",
            "IAP_KCP_PRIVATE_KEY=" + ExternalTestKeys.rsaPem().replace("\r", "").replace("\n", "\\n")};

    private static Map<String, Env> routes(ApplicationContext c) {
        Map<String, Env> out = new TreeMap<>();
        c.getBeanProvider(PaymentProvider.class).orderedStream().forEach(p -> out.putIfAbsent(p.route(), p.env()));
        return out;
    }

    private static List<String> settlers(ApplicationContext c) {
        return c.getBeanProvider(IapSettler.class).orderedStream().map(IapSettler::route).sorted().toList();
    }

    @Test
    void 설정이_없으면_없다() {
        runner.withPropertyValues("IAP_STRIPE_SECRET_KEY= ", "iapkit.inicis.sign-key=x").run(c -> {
            assertNull(c.getStartupFailure());
            assertEquals(Map.of(), routes(c));
            assertEquals(List.of(), settlers(c));
        });
    }

    @Test
    void Go판_환경_변수_이름으로_일곱을_켠다() {
        runner.withPropertyValues(ALL).run(c -> {
            assertNull(c.getStartupFailure());
            assertEquals(List.of("inicis", "kcp", "nicepay", "paypal", "portone", "stripe", "toss"), List.copyOf(routes(c).keySet()));
            assertEquals(java.util.Set.of(Env.SANDBOX), java.util.Set.copyOf(routes(c).values()));
            assertEquals(List.of("paypal", "stripe", "toss"), settlers(c));
        });
    }

    @Test
    void 설정_이름과_샌드박스_기본값() {
        runner.withPropertyValues("iapkit.paypal.client-id=x", "iapkit.nicepay.client-key=x", "iapkit.nicepay.sandbox=yes", "iapkit.stripe.secret-key=sk_live_x")
                .run(c -> assertEquals(Map.of("nicepay", Env.PRODUCTION, "paypal", Env.PRODUCTION, "stripe", Env.PRODUCTION), routes(c)));
    }

    @Test
    void 목록은_쉼표와_YAML_목록을_받는다() {
        var env = new MockEnvironment().withProperty("iapkit.stripe.webhook-secrets", " a, ,b ");
        assertEquals(List.of("a", "b"), new IapPgAutoConfiguration.Settings(env, "stripe").list("webhook-secrets"));
        env = new MockEnvironment().withProperty("iapkit.stripe.webhook-secrets[0]", "a").withProperty("iapkit.stripe.webhook-secrets[1]", "b");
        assertEquals(List.of("a", "b"), new IapPgAutoConfiguration.Settings(env, "stripe").list("webhook-secrets"));
        env = new MockEnvironment().withProperty("IAP_STRIPE_WEBHOOK_SECRETS", "c,d");
        assertEquals(List.of("c", "d"), new IapPgAutoConfiguration.Settings(env, "stripe").list("webhook-secrets"));
    }

    @Test
    void KCP_키가_틀리면_KCP만_꺼진다() {
        runner.withPropertyValues("IAP_KCP_SITE_CODE=T0000", "IAP_KCP_CERT=x", "IAP_KCP_PRIVATE_KEY=not-a-key", "IAP_NICEPAY_CLIENT_KEY=x").run(c -> {
            assertNull(c.getStartupFailure());
            assertEquals(java.util.Set.of("nicepay"), routes(c).keySet());
        });
    }

    @Test
    void 앱이_같은_경로를_주면_앱의_것이_먼저다() {
        var mine = new FakePaymentProvider("stripe");
        runner.withBean("mine", PaymentProvider.class, () -> mine).withPropertyValues("IAP_STRIPE_SECRET_KEY=sk_test_x")
                .run(c -> assertSame(mine, c.getBeanProvider(PaymentProvider.class).orderedStream().filter(p -> p.route().equals("stripe")).findFirst().orElseThrow()));
    }
}
