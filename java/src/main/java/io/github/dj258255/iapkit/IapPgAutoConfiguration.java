package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.pay.InicisPaymentProvider;
import io.github.dj258255.iapkit.pay.KcpPaymentProvider;
import io.github.dj258255.iapkit.pay.NicePayPaymentProvider;
import io.github.dj258255.iapkit.pay.PayPalPaymentProvider;
import io.github.dj258255.iapkit.pay.PayPalSettler;
import io.github.dj258255.iapkit.pay.PortOnePaymentProvider;
import io.github.dj258255.iapkit.pay.StripePaymentProvider;
import io.github.dj258255.iapkit.pay.StripeSettler;
import io.github.dj258255.iapkit.pay.TossPaymentProvider;
import io.github.dj258255.iapkit.pay.TossSettler;
import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;
import java.lang.annotation.Target;
import java.time.Clock;
import java.util.Arrays;
import java.util.List;
import java.util.Locale;
import org.slf4j.LoggerFactory;
import org.springframework.boot.autoconfigure.AutoConfiguration;
import org.springframework.boot.autoconfigure.condition.ConditionalOnBean;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.context.properties.bind.Binder;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Condition;
import org.springframework.context.annotation.ConditionContext;
import org.springframework.context.annotation.Conditional;
import org.springframework.core.env.Environment;
import org.springframework.core.type.AnnotatedTypeMetadata;

/**
 * 토스 밖의 결제 공급자(스토어 밖 결제, spec.md 16장)와 정산 조회. 첫 설정 값이 있는 공급자만 빈을 만든다(Go판 PaymentsFromEnv).
 * 설정 이름은 iapkit.{공급자}.{이름}이고, 비면 Go판과 같은 환경 변수 IAP_{공급자}_{이름}을 본다. 예: iapkit.stripe.secret-key = IAP_STRIPE_SECRET_KEY.
 * 앱이 같은 경로의 PaymentProvider나 IapSettler 빈을 직접 주면 앱의 것을 쓴다. 실제 PG 계정으로는 확인하지 못했다(README의 "확인 안 된 것")
 */
@AutoConfiguration(after = IapStoreAutoConfiguration.class, before = IapAutoConfiguration.class)
@ConditionalOnProperty(prefix = "iapkit", name = "enabled", havingValue = "true")
public class IapPgAutoConfiguration {

    /** 공급자 하나의 설정 읽기 */
    record Settings(Environment env, String pg) {
        private String[] names(String name) {
            return new String[] {"iapkit." + pg + "." + name, "IAP_" + (pg + "_" + name).toUpperCase(Locale.ROOT).replace('-', '_')};
        }

        String get(String name) {
            for (String n : names(name)) {
                String v = env.getProperty(n, "").strip();
                if (!v.isEmpty()) return v;
            }
            return "";
        }

        /** 정확히 true일 때만 켠다(Go판과 같다) */
        boolean on(String name) { return get(name).equals("true"); }

        /** 쉼표로 나눈 값이나 YAML 목록. 빈 것은 뺀다 */
        List<String> list(String name) {
            String[] n = names(name);
            List<String> v = clean(Binder.get(env).bind(n[0], String[].class).orElse(new String[0]));
            return v.isEmpty() ? clean(env.getProperty(n[1], "").split(",")) : v;
        }

        private static List<String> clean(String[] v) { return Arrays.stream(v).map(String::strip).filter(s -> !s.isEmpty()).toList(); }
    }

    /** 이 설정 값이 있을 때만 */
    @Target(ElementType.METHOD)
    @Retention(RetentionPolicy.RUNTIME)
    @Conditional(Configured.class)
    @interface OnPg {
        String pg();

        String key();
    }

    static class Configured implements Condition {
        @Override public boolean matches(ConditionContext context, AnnotatedTypeMetadata metadata) {
            var a = metadata.getAnnotationAttributes(OnPg.class.getName());
            return !new Settings(context.getEnvironment(), (String) a.get("pg")).get((String) a.get("key")).isEmpty();
        }
    }

    @Bean
    @ConditionalOnMissingBean
    @OnPg(pg = "portone", key = "api-secret")
    PortOnePaymentProvider portOnePaymentProvider(Environment env) {
        Settings s = new Settings(env, "portone");
        return new PortOnePaymentProvider(new PortOnePaymentProvider.Config(s.get("api-secret"), s.get("store-id"), s.get("channel-key"), s.on("test"),
                s.list("webhook-secrets"), "", Clock.systemUTC()));
    }

    @Bean
    @ConditionalOnMissingBean
    @OnPg(pg = "stripe", key = "secret-key")
    StripePaymentProvider stripePaymentProvider(Environment env) {
        Settings s = new Settings(env, "stripe");
        return new StripePaymentProvider(new StripePaymentProvider.Config(s.get("secret-key"), s.get("success-url"), s.get("cancel-url"),
                s.list("webhook-secrets"), s.get("api-version"), "", Clock.systemUTC()));
    }

    @Bean
    @ConditionalOnMissingBean
    @OnPg(pg = "paypal", key = "client-id")
    PayPalPaymentProvider payPalPaymentProvider(Environment env) {
        Settings s = new Settings(env, "paypal");
        return new PayPalPaymentProvider(new PayPalPaymentProvider.Config(s.get("client-id"), s.get("client-secret"), s.on("sandbox"), s.get("return-url"),
                s.get("cancel-url"), s.get("brand"), s.get("webhook-id"), "", Clock.systemUTC()));
    }

    @Bean
    @ConditionalOnMissingBean
    @OnPg(pg = "nicepay", key = "client-key")
    NicePayPaymentProvider nicePayPaymentProvider(Environment env) {
        Settings s = new Settings(env, "nicepay");
        return new NicePayPaymentProvider(new NicePayPaymentProvider.Config(s.get("client-key"), s.get("secret-key"), s.on("sandbox"), s.get("return-url"), ""));
    }

    @Bean
    @ConditionalOnMissingBean
    @OnPg(pg = "inicis", key = "mid")
    InicisPaymentProvider inicisPaymentProvider(Environment env) {
        Settings s = new Settings(env, "inicis");
        return new InicisPaymentProvider(new InicisPaymentProvider.Config(s.get("mid"), s.get("sign-key"), s.get("api-key"), s.get("client-ip"),
                s.on("sandbox"), s.get("return-url"), s.get("close-url"), ""));
    }

    /** 인증서나 개인키가 틀리면 KCP만 켜지 않는다(null 빈은 공급자 목록에 들지 않는다) */
    @Bean
    @ConditionalOnMissingBean
    @OnPg(pg = "kcp", key = "site-code")
    KcpPaymentProvider kcpPaymentProvider(Environment env) {
        Settings s = new Settings(env, "kcp");
        try {
            return KcpPaymentProvider.fromEnv(n -> s.get(n.substring("IAP_KCP_".length()).toLowerCase(Locale.ROOT).replace('_', '-')));
        } catch (IllegalArgumentException e) {
            LoggerFactory.getLogger(IapPgAutoConfiguration.class).error("iap alert: kcp config ignored: {}", e.getMessage());
            return null;
        }
    }

    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnBean(TossPaymentProvider.class)
    TossSettler tossSettler(TossPaymentProvider toss) { return new TossSettler(toss); }

    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnBean(StripePaymentProvider.class)
    StripeSettler stripeSettler(StripePaymentProvider stripe) { return new StripeSettler(stripe); }

    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnBean(PayPalPaymentProvider.class)
    PayPalSettler payPalSettler(PayPalPaymentProvider paypal) { return new PayPalSettler(paypal); }
}
