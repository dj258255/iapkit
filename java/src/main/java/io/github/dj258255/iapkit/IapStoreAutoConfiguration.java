package io.github.dj258255.iapkit;

import com.apple.itunes.storekit.client.AppStoreServerAPIClient;
import com.apple.itunes.storekit.model.Environment;
import com.apple.itunes.storekit.verification.SignedDataVerifier;
import com.google.api.client.googleapis.auth.oauth2.GoogleIdToken;
import com.google.api.client.googleapis.auth.oauth2.GoogleIdTokenVerifier;
import com.google.api.client.googleapis.javanet.GoogleNetHttpTransport;
import com.google.api.client.json.gson.GsonFactory;
import com.google.api.services.androidpublisher.AndroidPublisher;
import com.google.api.services.androidpublisher.AndroidPublisherScopes;
import com.google.auth.http.HttpCredentialsAdapter;
import com.google.auth.oauth2.GoogleCredentials;
import io.github.dj258255.iapkit.pay.TossPaymentProvider;
import io.github.dj258255.iapkit.store.AppleExternal;
import io.github.dj258255.iapkit.store.AppleIapStore;
import io.github.dj258255.iapkit.store.GoogleExternal;
import io.github.dj258255.iapkit.store.GoogleIapStore;
import java.io.ByteArrayInputStream;
import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.util.Base64;
import java.util.HashSet;
import java.util.List;
import java.util.Set;
import org.springframework.boot.autoconfigure.AutoConfiguration;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Condition;
import org.springframework.context.annotation.ConditionContext;
import org.springframework.context.annotation.Conditional;
import org.springframework.core.io.DefaultResourceLoader;
import org.springframework.core.type.AnnotatedTypeMetadata;

/**
 * 스토어 설정(iapkit.apple.*, iapkit.google.*)이 있으면 실제 스토어 어댑터 빈을 만든다.
 * 앱이 같은 경로의 IapStore 빈을 직접 주면(시험용 FakeIapStore 등) 그것을 쓰도록 키가 없으면 만들지 않는다.
 * 실제 스토어로는 시험하지 못했다(README의 "확인 안 된 것").
 */
@AutoConfiguration(before = IapAutoConfiguration.class)
@EnableConfigurationProperties(IapProperties.class)
@ConditionalOnProperty(prefix = "iapkit", name = "enabled", havingValue = "true")
public class IapStoreAutoConfiguration {

    /** 값이 .p8/JSON 본문이거나 그 base64일 수 있다 */
    static String decode(String v, String prefix) {
        v = v.trim();
        if (v.startsWith(prefix)) return v.replace("\\n", "\n");
        String raw = new String(Base64.getDecoder().decode(v), StandardCharsets.UTF_8);
        if (!raw.trim().startsWith(prefix)) throw new IllegalArgumentException("키 형식을 알 수 없음 (\"" + prefix + "\"로 시작하는 내용이나 그 base64여야 함)");
        return raw;
    }

    @Bean
    @ConditionalOnMissingBean(name = "appleIapStore")
    @ConditionalOnProperty(prefix = "iapkit.apple", name = {"key-p8", "key-id", "issuer-id", "bundle-id"})
    AppleIapStore appleIapStore(IapProperties props) throws Exception {
        IapProperties.Apple a = props.getApple();
        String key = decode(a.getKeyP8(), "-----BEGIN");
        DefaultResourceLoader loader = new DefaultResourceLoader();
        // 확인 필요: SignedDataVerifier 생성자의 인자 순서(루트 인증서, 번들 ID, 앱 Apple ID, 환경, 온라인 확인)와 XCODE/LOCAL_TESTING 환경 처리
        AppleIapStore.Side prod = new AppleIapStore.Side(
                new AppStoreServerAPIClient(key, a.getKeyId(), a.getIssuerId(), a.getBundleId(), Environment.PRODUCTION),
                verifier(a, loader, Environment.PRODUCTION));
        AppleIapStore.Side sandbox = new AppleIapStore.Side(
                new AppStoreServerAPIClient(key, a.getKeyId(), a.getIssuerId(), a.getBundleId(), Environment.SANDBOX),
                verifier(a, loader, Environment.SANDBOX));
        return new AppleIapStore(a.getBundleId(), prod, sandbox);
    }

    /**
     * 애플 외부 구매 보고(16.20). iapkit.apple.external-reports=on이나 환경 변수 IAP_APPLE_EXTERNAL_REPORTS=on이면 만든다.
     * 키는 애플 스토어 키(iapkit.apple.*, 없으면 Go판과 같은 이름의 IAP_APPLE_*)를 그대로 쓴다. 켰는데 키가 모자라면 시작하지 않는다
     */
    @Bean
    @ConditionalOnMissingBean
    @Conditional(AppleExternalOn.class)
    AppleExternal appleExternal(IapProperties props, org.springframework.core.env.Environment env) {
        IapProperties.Apple a = props.getApple();
        String key = or(env, a.getKeyP8(), "IAP_APPLE_KEY_P8"), keyId = or(env, a.getKeyId(), "IAP_APPLE_KEY_ID"),
                issuer = or(env, a.getIssuerId(), "IAP_APPLE_ISSUER_ID"), bundle = or(env, a.getBundleId(), "IAP_APPLE_BUNDLE_ID");
        if (key.isEmpty() || keyId.isEmpty() || issuer.isEmpty() || bundle.isEmpty()) {
            throw new IllegalStateException("IAP_APPLE_EXTERNAL_REPORTS=on인데 애플 키(key-p8, key-id, issuer-id, bundle-id)가 모두 있지 않다");
        }
        return new AppleExternal(decode(key, "-----BEGIN"), keyId, issuer, bundle);
    }

    /** 구글 대체 결제 · 외부 혜택 거래 보고(16.21). 키는 구글 스토어 키(없으면 IAP_GOOGLE_KEY_JSON, IAP_GOOGLE_PACKAGE)를 그대로 쓴다 */
    @Bean
    @ConditionalOnMissingBean
    @Conditional(GoogleExternalOn.class)
    GoogleExternal googleExternal(IapProperties props, org.springframework.core.env.Environment env) throws Exception {
        IapProperties.Google g = props.getGoogle();
        String key = or(env, g.getKeyJson(), "IAP_GOOGLE_KEY_JSON"), pkg = or(env, g.getPackageName(), "IAP_GOOGLE_PACKAGE");
        if (key.isEmpty() || pkg.isEmpty()) {
            throw new IllegalStateException("IAP_GOOGLE_EXTERNAL_REPORTS=on인데 구글 키(key-json, package-name)가 모두 있지 않다");
        }
        return new GoogleExternal(publisher(decode(key, "{")), pkg);
    }

    private static String or(org.springframework.core.env.Environment env, String v, String name) {
        if (v != null && !v.isBlank()) return v;
        return env.getProperty(name, "");
    }

    /**
     * 보고 켜기 값. 설정이 비면 환경 변수를 본다. 환경 변수는 Go판처럼 on · off · 빈 값만 받고,
     * 설정은 YAML이 on · off를 true · false로 읽어서 그 둘도 받는다. 다른 값은 시작 오류다(보고 의무가 있는 앱이 보고 없이 돌지 않게)
     */
    static boolean reportsOn(org.springframework.core.env.Environment env, String property, String variable) {
        String v = env.getProperty(property, "").trim();
        String name = property;
        if (v.equals("true")) v = "on";
        else if (v.equals("false")) v = "off";
        if (v.isEmpty()) {
            v = env.getProperty(variable, "").trim();
            name = variable;
        }
        return switch (v) {
            case "", "off" -> false;
            case "on" -> true;
            default -> throw new IllegalStateException(name + ": on 또는 off");
        };
    }

    static class AppleExternalOn implements Condition {
        @Override public boolean matches(ConditionContext context, AnnotatedTypeMetadata metadata) {
            return reportsOn(context.getEnvironment(), "iapkit.apple.external-reports", "IAP_APPLE_EXTERNAL_REPORTS");
        }
    }

    static class GoogleExternalOn implements Condition {
        @Override public boolean matches(ConditionContext context, AnnotatedTypeMetadata metadata) {
            return reportsOn(context.getEnvironment(), "iapkit.google.external-reports", "IAP_GOOGLE_EXTERNAL_REPORTS");
        }
    }

    private static SignedDataVerifier verifier(IapProperties.Apple a, DefaultResourceLoader loader, Environment env) throws Exception {
        Set<InputStream> roots = new HashSet<>();
        for (String loc : a.getRootCerts()) roots.add(loader.getResource(loc).getInputStream());
        if (roots.isEmpty()) throw new IllegalStateException("iapkit.apple.root-certs: 애플 루트 인증서(.cer) 위치를 하나 이상 적어야 한다");
        return new SignedDataVerifier(roots, a.getBundleId(), a.getAppAppleId(), env, a.isOnlineChecks());
    }

    @Bean
    @ConditionalOnMissingBean(name = "googleIapStore")
    @ConditionalOnProperty(prefix = "iapkit.google", name = {"key-json", "package-name"})
    GoogleIapStore googleIapStore(IapProperties props) throws Exception {
        IapProperties.Google g = props.getGoogle();
        return new GoogleIapStore(publisher(decode(g.getKeyJson(), "{")), g.getPackageName());
    }

    private static AndroidPublisher publisher(String keyJson) throws Exception {
        GoogleCredentials cred = GoogleCredentials.fromStream(new ByteArrayInputStream(keyJson.getBytes(StandardCharsets.UTF_8)))
                .createScoped(AndroidPublisherScopes.ANDROIDPUBLISHER);
        var adapter = new HttpCredentialsAdapter(cred);
        // 연결·읽기 제한 시간 10초(Go판의 http.Client Timeout 10초와 같게)
        return new AndroidPublisher.Builder(GoogleNetHttpTransport.newTrustedTransport(), GsonFactory.getDefaultInstance(), request -> {
            adapter.initialize(request);
            request.setConnectTimeout(10_000);
            request.setReadTimeout(10_000);
        }).setApplicationName("iapkit").build();
    }

    /**
     * 토스페이먼츠(스토어 밖 결제, spec.md 16장). 시크릿 키가 iapkit.toss.secret-key나 환경 변수 IAP_TOSS_SECRET_KEY(Go판과 같은 이름)에 있으면 만든다.
     * 웹 모듈(iapkit.modules=web)과 웹 가격(iap_web_prices)이 있어야 결제할 수 있다
     */
    @Bean
    @ConditionalOnMissingBean(name = "tossPaymentProvider")
    @Conditional(TossConfigured.class)
    TossPaymentProvider tossPaymentProvider(IapProperties props) {
        IapProperties.Toss t = props.getToss();
        String key = or(t.getSecretKey(), "IAP_TOSS_SECRET_KEY");
        List<String> hooks = java.util.Arrays.asList(or(t.getWebhookKeys(), "IAP_TOSS_WEBHOOK_KEYS").split(","));
        return new TossPaymentProvider(key, hooks, t.getBaseUrl(), java.time.Clock.systemUTC());
    }

    private static String or(String v, String env) {
        if (v != null && !v.isBlank()) return v;
        String e = System.getenv(env);
        return e == null ? "" : e;
    }

    static class TossConfigured implements Condition {
        @Override public boolean matches(ConditionContext context, AnnotatedTypeMetadata metadata) {
            var env = context.getEnvironment();
            return !env.getProperty("iapkit.toss.secret-key", "").isBlank() || !env.getProperty("IAP_TOSS_SECRET_KEY", "").isBlank();
        }
    }

    /**
     * 구글 Pub/Sub 푸시 요청의 OIDC 토큰 확인: audience와 서비스 계정 이메일이 맞고 이메일이 확인된 토큰만 받는다.
     * 확인 필요: Go판의 iapGooglePushAuth(notify.go)와 같은 검사인지(발급자, 만료, 이메일 확인 여부)
     */
    @Bean
    @ConditionalOnMissingBean
    @ConditionalOnProperty(prefix = "iapkit.google", name = {"push-audience", "push-email"})
    IapPushAuth iapPushAuth(IapProperties props) throws Exception {
        IapProperties.Google g = props.getGoogle();
        GoogleIdTokenVerifier verifier = new GoogleIdTokenVerifier.Builder(GoogleNetHttpTransport.newTrustedTransport(), GsonFactory.getDefaultInstance())
                .setAudience(java.util.List.of(g.getPushAudience())).build();
        return header -> {
            if (header == null || !header.regionMatches(true, 0, "Bearer ", 0, 7)) throw new SecurityException("no bearer token");
            GoogleIdToken token = verifier.verify(header.substring(7).trim());
            if (token == null) throw new SecurityException("invalid token");
            GoogleIdToken.Payload p = token.getPayload();
            if (!Boolean.TRUE.equals(p.getEmailVerified()) || !g.getPushEmail().equalsIgnoreCase(p.getEmail())) throw new SecurityException("wrong service account");
        };
    }
}
