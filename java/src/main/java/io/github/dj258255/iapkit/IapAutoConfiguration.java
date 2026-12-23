package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.pay.PaymentProvider;
import io.github.dj258255.iapkit.store.AppleExternal;
import io.github.dj258255.iapkit.store.GoogleExternal;
import io.github.dj258255.iapkit.store.IapStore;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.concurrent.Executors;
import java.util.concurrent.ScheduledExecutorService;
import java.util.concurrent.TimeUnit;
import javax.sql.DataSource;
import org.slf4j.LoggerFactory;
import org.springframework.beans.factory.ObjectProvider;
import org.springframework.beans.factory.SmartInitializingSingleton;
import org.springframework.boot.autoconfigure.AutoConfiguration;
import org.springframework.boot.autoconfigure.condition.ConditionalOnBean;
import org.springframework.boot.autoconfigure.condition.ConditionalOnClass;
import org.springframework.boot.autoconfigure.condition.ConditionalOnMissingBean;
import org.springframework.boot.autoconfigure.condition.ConditionalOnProperty;
import org.springframework.boot.autoconfigure.condition.ConditionalOnWebApplication;
import org.springframework.boot.autoconfigure.jdbc.DataSourceAutoConfiguration;
import org.springframework.boot.autoconfigure.jdbc.JdbcTemplateAutoConfiguration;
import org.springframework.boot.autoconfigure.transaction.TransactionAutoConfiguration;
import org.springframework.boot.context.properties.EnableConfigurationProperties;
import org.springframework.context.SmartLifecycle;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Bean;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * iapkit.enabled=true일 때 빈을 등록한다. 앱의 DataSource와 트랜잭션 매니저를 그대로 쓴다.
 * 앱이 줘야 하는 것: IapUserResolver 또는 IapUserIdResolver(필수), IapStore 빈(0개 이상), IapRules·IapCatalog·IapAdminCheck(선택).
 */
@AutoConfiguration(afterName = {"org.springframework.boot.actuate.autoconfigure.metrics.CompositeMeterRegistryAutoConfiguration",
        "org.springframework.boot.actuate.autoconfigure.metrics.export.simple.SimpleMetricsExportAutoConfiguration"}, after = {DataSourceAutoConfiguration.class, JdbcTemplateAutoConfiguration.class, TransactionAutoConfiguration.class})
@EnableConfigurationProperties(IapProperties.class)
@ConditionalOnProperty(prefix = "iapkit", name = "enabled", havingValue = "true")
@ConditionalOnBean({JdbcTemplate.class, PlatformTransactionManager.class})
public class IapAutoConfiguration {

    @Bean
    @ConditionalOnMissingBean
    IapUsers iapUsers(IapProperties props) { return IapUsers.of(props.getUsers().getTable(), props.getUsers().getId(), props.getUsers().getIdType()); }

    @Bean
    @ConditionalOnMissingBean
    IapRules iapRules(IapProperties props) { return IapRules.builder().locale(props.getMessages().getLocale()).build(); }

    @Bean
    @ConditionalOnMissingBean
    IapLedger iapLedger(JdbcTemplate jdbc, IapUsers users, IapProperties props) { return new IapLedger(jdbc, users, props.isAllowSandbox()); }

    @Bean
    IapService iapService(IapLedger ledger, PlatformTransactionManager txm, IapRules rules, IapProperties props, ObjectProvider<IapStore> stores, ObjectMapper json,
                          ObjectProvider<IapPushAuth> pushAuth, ObjectProvider<IapMetrics> metrics) {
        Map<String, IapStore> byRoute = new LinkedHashMap<>();
        stores.orderedStream().forEach(s -> byRoute.put(s.route(), s));
        IapService svc = new IapService(ledger, new TransactionTemplate(txm), rules, props, byRoute, json);
        svc.sync = new IapSync(svc);
        svc.metrics = IapMetrics.guarded(metrics.getIfAvailable(() -> IapMetrics.NOOP));
        svc.configProblems = configProblems(props, byRoute, pushAuth.getIfAvailable() != null);
        for (String p : svc.configProblems) LoggerFactory.getLogger(IapAutoConfiguration.class).error("iap alert: {}", p);
        return svc;
    }

    /** 앱에 MeterRegistry 빈이 있을 때만 Micrometer로 지표를 낸다(Micrometer는 선택 의존성). 앱이 IapMetrics 빈을 직접 주면 그것을 쓴다 */
    @Configuration(proxyBeanMethods = false)
    @ConditionalOnClass(name = "io.micrometer.core.instrument.MeterRegistry")
    static class MicrometerConfig {
        @Bean
        @ConditionalOnBean(io.micrometer.core.instrument.MeterRegistry.class)
        @ConditionalOnMissingBean(IapMetrics.class)
        IapMetrics iapMetrics(io.micrometer.core.instrument.MeterRegistry registry) { return new IapMicrometerMetrics(registry); }
    }

    /** 켤 때 찾은 설정 문제(Go판의 iapConfigProblems). 경보와 운영자 통계에 나온다 */
    static java.util.List<String> configProblems(IapProperties props, Map<String, IapStore> stores, boolean hasPushAuth) {
        java.util.List<String> out = new java.util.ArrayList<>();
        IapProperties.Apple a = props.getApple();
        int apple = count(a.getKeyP8(), a.getKeyId(), a.getIssuerId(), a.getBundleId());
        if (apple > 0 && apple < 4) out.add("apple store settings incomplete (key-p8, key-id, issuer-id, bundle-id are all required): apple route is off");
        IapProperties.Google g = props.getGoogle();
        int google = count(g.getKeyJson(), g.getPackageName());
        if (google == 1) out.add("google store settings incomplete (key-json and package-name are both required): google route is off");
        if (stores.containsKey("google") && !hasPushAuth) {
            // 구글 알림 주소가 열리지 않는다. 환불·갱신은 6시간마다 도는 메우기와 구독 재조회로만 따라온다
            out.add("google push auth not configured (iapkit.google.push-audience, push-email): google notifications route is off");
        }
        return java.util.List.copyOf(out);
    }

    private static int count(String... v) {
        int n = 0;
        for (String s : v) if (s != null && !s.isBlank()) n++;
        return n;
    }

    @Bean
    IapNotifications iapNotifications(IapService svc) { return new IapNotifications(svc); }

    /** 스토어 밖 결제(16장). 앱이 PaymentProvider 빈을 주면 그 경로가 켜진다 */
    @Bean
    IapWeb iapWeb(IapService svc, IapNotifications notifications, ObjectProvider<PaymentProvider> providers,
                  org.springframework.context.ApplicationEventPublisher events, IapProperties props,
                  ObjectProvider<AppleExternal> appleExternal, ObjectProvider<GoogleExternal> googleExternal, ObjectProvider<IapExternalTax> externalTax) {
        Map<String, PaymentProvider> byRoute = new LinkedHashMap<>();
        // 앱의 빈이 자동 설정의 빈보다 먼저 온다. 같은 경로면 앱의 것을 쓴다
        providers.orderedStream().forEach(p -> byRoute.putIfAbsent(p.route(), p));
        for (String route : byRoute.keySet()) {
            if (svc.stores.containsKey(route)) {
                String problem = "payment provider route " + route + " is also a store route: its notifications route is off";
                LoggerFactory.getLogger(IapAutoConfiguration.class).error("iap alert: {}", problem);
                svc.configProblems = java.util.stream.Stream.concat(svc.configProblems.stream(), java.util.stream.Stream.of(problem)).toList();
            }
        }
        IapWeb web = new IapWeb(svc, byRoute);
        web.alerts = events::publishEvent;
        web.appleExternal = appleExternal.getIfAvailable();
        web.googleExternal = googleExternal.getIfAvailable();
        web.externalTax = externalTax.getIfAvailable();
        web.pay = new IapWebPay(web, notifications);
        // 빌링키를 잠그는 키. 설정이 없으면 환경 변수 IAP_BILLING_KEYS(Go판과 같은 이름). 형식이 틀리면 시작하지 않는다
        String keys = props.getBillingKeys();
        web.billing = new IapWebBilling(web, IapBillingCipher.parse(keys == null || keys.isBlank() ? System.getenv("IAP_BILLING_KEYS") : keys));
        web.pay.subs = web.billing;
        svc.web = web;
        return web;
    }

    /** 권한 변경 이벤트 꺼내 가기와 UserDeleted(spec.md 14장). 앱이 주입받아 쓴다 */
    @Bean
    @ConditionalOnMissingBean
    IapEvents iapEvents(JdbcTemplate jdbc, IapUsers users, IapProperties props, org.springframework.context.ApplicationEventPublisher events) {
        IapEvents e = new IapEvents(jdbc, users, props.getEvents().getKeep());
        e.onAlert(events::publishEvent);
        return e;
    }

    @Bean
    @ConditionalOnMissingBean
    IapWebhooks iapWebhooks(JdbcTemplate jdbc, IapEvents events, IapProperties props) {
        return new IapWebhooks(jdbc, events, new IapOutlet(jdbc.getDataSource(), events), props.getWebhooks());
    }

    /** 이벤트를 밖으로 내는 출구({@link IapPublisher} 빈). 없으면 아무것도 하지 않는다 */
    @Bean
    @ConditionalOnMissingBean
    IapPublishers iapPublishers(JdbcTemplate jdbc, IapEvents events, ObjectProvider<IapPublisher> publishers) {
        return new IapPublishers(events, new IapOutlet(jdbc.getDataSource(), events), publishers.orderedStream().toList());
    }

    /** 회계 장부와 정산 대사(Go판 journal.go 등). 테이블은 선택 모듈 ledger다. 설정은 앱의 {@link IapAccounting} 빈 */
    @Bean
    IapBooks iapBooks(IapService svc, JdbcTemplate jdbc, PlatformTransactionManager txm, ObjectProvider<IapAccounting> accounting) {
        IapBooks books = new IapBooks(svc, jdbc, txm, accounting.getIfAvailable());
        if (books.problem != null) {
            java.util.List<String> problems = new java.util.ArrayList<>(svc.configProblems);
            problems.add(books.problem);
            svc.configProblems = java.util.List.copyOf(problems);
        }
        return books;
    }

    /** 정기 대조의 장부 단계와 완전성 점검 */
    @Bean
    IapBooksJob iapBooksJob(IapBooks books, org.springframework.context.ApplicationEventPublisher events) {
        IapJournal journal = new IapJournal(books);
        IapRecognition recognition = new IapRecognition(books, journal);
        journal.recognition = recognition;
        return new IapBooksJob(books, journal, recognition, events::publishEvent);
    }

    @Bean
    IapWorker iapWorker(IapService svc, IapNotifications notifications, DataSource ds, org.springframework.context.ApplicationEventPublisher events,
                        IapEvents iapEvents, IapWebhooks webhooks, IapBooksJob books,
                        IapWeb web) { // web: 스토어 밖 결제 단계가 쓰는 svc.web이 먼저 만들어지게
        IapWorker w = new IapWorker(svc, notifications, ds, events::publishEvent, iapEvents, webhooks);
        w.books = books;
        return w;
    }

    /** 키트 경로(/iap/**, /admin/iap/**)의 요청 ID(spec.md 2.6) */
    @Bean
    @ConditionalOnWebApplication(type = ConditionalOnWebApplication.Type.SERVLET)
    org.springframework.boot.web.servlet.FilterRegistrationBean<IapRequestIdFilter> iapRequestIdFilter() {
        var reg = new org.springframework.boot.web.servlet.FilterRegistrationBean<>(new IapRequestIdFilter());
        reg.addUrlPatterns("/*");
        reg.setOrder(org.springframework.core.Ordered.HIGHEST_PRECEDENCE + 10);
        return reg;
    }

    /** 웹훅 운영자 경로(GET /admin/iap/webhooks, POST /admin/iap/webhooks/failed/{id}/resend) */
    @Bean
    @ConditionalOnWebApplication
    IapWebhookAdminController iapWebhookAdminController(IapService svc, IapEvents events, IapWebhooks webhooks, ObjectProvider<IapAdminCheck> admin) {
        return new IapWebhookAdminController(svc, events, webhooks, admin.getIfAvailable());
    }

    /** 앱이 제공한 IapUserResolver(BIGINT) 또는 IapUserIdResolver(UUID도 됨, 둘 다 있으면 이쪽). 없으면 모든 요청이 401이다 */
    @Bean
    @ConditionalOnWebApplication
    IapController iapController(IapService svc, IapNotifications notifications, ObjectProvider<IapUserResolver> users,
                                ObjectProvider<IapUserIdResolver> idUsers, ObjectProvider<IapPushAuth> pushAuth, ObjectMapper json) {
        return new IapController(svc, notifications, users.getIfAvailable(() -> req -> java.util.Optional.empty()), idUsers.getIfAvailable(),
                pushAuth.getIfAvailable(), json);
    }

    /** 운영자 경로. IapAdminCheck 빈이 없으면 모든 요청이 404다 */
    @Bean
    @ConditionalOnWebApplication
    IapAdminController iapAdminController(IapService svc, IapNotifications notifications, ObjectProvider<IapAdminCheck> admin,
                                         ObjectProvider<IapAdminName> names, IapBooks books, IapBooksJob job) {
        return new IapAdminController(svc, notifications, admin.getIfAvailable(), names.getIfAvailable(), books, job);
    }

    @Bean
    @ConditionalOnWebApplication
    IapLedgerAdminController iapLedgerAdminController(IapBooks books, IapBooksJob job, ObjectProvider<IapAdminCheck> admin,
                                                     ObjectProvider<IapAdminName> names, ObjectMapper json) {
        return new IapLedgerAdminController(books, job, admin.getIfAvailable(), names.getIfAvailable(), json);
    }

    @Bean
    @ConditionalOnWebApplication
    IapReconAdminController iapReconAdminController(IapBooks books, IapBooksJob job, ObjectProvider<IapAdminCheck> admin,
                                                    ObjectProvider<IapAdminName> names, ObjectProvider<IapSettler> settlers, ObjectMapper json) {
        return new IapReconAdminController(books, job, admin.getIfAvailable(), names.getIfAvailable(), settlers.orderedStream().toList(), json);
    }

    /** 운영 화면용 조회(거래 장부, 날짜별, 구독 현황, 알림 목록) */
    @Bean
    @ConditionalOnWebApplication
    IapAdminListsController iapAdminListsController(IapService svc, ObjectProvider<IapAdminCheck> admin) {
        return new IapAdminListsController(svc, admin.getIfAvailable());
    }

    /** 스토어 밖 결제 경로(/iap/web/**, /admin/iap/web/**). 공급자 빈이 없으면 없는 경로처럼 404다 */
    @Bean
    @ConditionalOnWebApplication
    IapWebController iapWebController(IapService svc, IapWeb web, IapController controller, ObjectProvider<IapAdminCheck> admin,
                                      ObjectProvider<IapAdminName> names) {
        return new IapWebController(svc, web, controller, admin.getIfAvailable(), names.getIfAvailable());
    }

    @Bean
    @ConditionalOnWebApplication
    IapController.Errors iapErrors(IapRules rules) { return new IapController.Errors(rules); }

    /** 모든 빈이 만들어진 뒤(앱의 마이그레이션이 끝난 뒤) 키트 마이그레이션과 상품 등록을 한다 */
    @Bean
    SmartInitializingSingleton iapInitializer(JdbcTemplate jdbc, PlatformTransactionManager txm, IapUsers users, IapProperties props, ObjectProvider<IapCatalog> catalog) {
        return () -> {
            TransactionTemplate tx = new TransactionTemplate(txm);
            if (props.isMigrate()) new IapMigrator(jdbc, tx, users, java.util.Set.copyOf(props.getModules())).migrate();
            IapCatalog c = catalog.getIfAvailable();
            if (c != null) new IapCatalogSeeder(jdbc, tx).seed(c);
        };
    }

    @Bean
    @ConditionalOnProperty(prefix = "iapkit", name = "worker", havingValue = "true", matchIfMissing = true)
    SmartLifecycle iapWorkerLifecycle(IapWorker worker, IapNotifications notifications, IapService svc) {
        return new SmartLifecycle() {
            private ScheduledExecutorService pool;
            private Thread probe;
            /** 깨우기가 이미 줄에 있는지. 여러 알림이 한 번의 처리로 모인다(Go판 iapWake, 버퍼 1) */
            private final java.util.concurrent.atomic.AtomicBoolean woken = new java.util.concurrent.atomic.AtomicBoolean();

            @Override public void start() {
                pool = Executors.newSingleThreadScheduledExecutor(r -> {
                    Thread t = new Thread(r, "iapkit-worker");
                    t.setDaemon(true);
                    return t;
                });
                // 켜자마자 한 번, 그 뒤 1분마다, 그리고 새 알림이 오면 바로 돈다(Go판 StartIAPWorker와 같다)
                pool.scheduleWithFixedDelay(worker::sweepOnce, 0, 60, TimeUnit.SECONDS);
                ScheduledExecutorService p = pool;
                woken.set(false);
                notifications.wake = () -> {
                    if (!woken.compareAndSet(false, true)) return;
                    try {
                        p.execute(() -> {
                            woken.set(false); // 돌기 시작한 뒤에 온 알림은 한 번 더 돌게 한다
                            worker.sweepOnce();
                        });
                    } catch (java.util.concurrent.RejectedExecutionException e) {
                        // 끄는 중이다. 알림은 DB에 있어 다음에 켠 서버가 처리한다
                    }
                };
                // 알림 연결 시험(애플 테스트 알림)
                if (svc.stores.values().stream().anyMatch(s -> s instanceof io.github.dj258255.iapkit.store.IapProber)) {
                    probe = new Thread(() -> worker.probe.loop(IapProbe.FIRST, IapProbe.EVERY, IapProbe.RETRY, IapProbe.WAIT), "iapkit-probe");
                    probe.setDaemon(true);
                    probe.start();
                }
            }

            @Override public void stop() {
                notifications.wake = () -> { };
                if (probe != null) probe.interrupt();
                if (pool != null) pool.shutdownNow();
            }

            @Override public boolean isRunning() { return pool != null && !pool.isShutdown(); }
        };
    }

    /**
     * 웹훅 보내기와 출구 내기. 받는 곳·출구마다 스레드 하나가 1초마다 돈다(Go판 StartWorker가 고루틴을 띄우는 것과 같다).
     * 1분마다 도는 정기 대조와 따로 도는 것은 첫 재시도가 5초라서다. 서버가 여러 대여도 이름마다 한 대만 보낸다(DB 잠금).
     */
    @Bean
    @ConditionalOnProperty(prefix = "iapkit", name = "worker", havingValue = "true", matchIfMissing = true)
    SmartLifecycle iapEventsLifecycle(IapEvents events, IapWebhooks webhooks, IapPublishers publishers) {
        return new SmartLifecycle() {
            private final java.util.List<Thread> threads = new java.util.ArrayList<>();
            private volatile boolean running;

            @Override public void start() {
                running = true;
                for (IapWebhook w : webhooks.usable()) {
                    spawn("iapkit-webhook-" + w.name(), () -> loop(() -> webhooks.roundAll(java.util.List.of(w)), IapWebhooks.POLL.toMillis()));
                }
                for (IapPublisher p : publishers.publishers()) {
                    spawn("iapkit-publisher-" + p.name(), () -> {
                        try {
                            publishers.run(p);
                        } catch (RuntimeException e) {
                            events.alert("publisher:" + p.name(), "publisher off: " + e.getMessage());
                        }
                    });
                }
            }

            private void spawn(String name, Runnable r) {
                Thread t = new Thread(r, name);
                t.setDaemon(true);
                threads.add(t);
                t.start();
            }

            private void loop(Runnable round, long pollMs) {
                while (!Thread.currentThread().isInterrupted()) {
                    round.run();
                    try {
                        Thread.sleep(pollMs);
                    } catch (InterruptedException e) {
                        return;
                    }
                }
            }

            @Override public void stop() {
                running = false;
                threads.forEach(Thread::interrupt);
                threads.clear();
            }

            @Override public boolean isRunning() { return running; }
        };
    }
}
