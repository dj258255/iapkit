package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.fail;

import java.util.ArrayList;
import java.util.List;
import java.util.function.BooleanSupplier;
import javax.sql.DataSource;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Configuration;
import org.springframework.context.annotation.Import;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;

/** 이벤트 출구 시험의 공통 부분(Go판 events_test.go의 헬퍼). 설정으로 웹훅 하나(main-hook)를 켜 둔다 */
@Import(EventsTestBase.Cfg.class)
abstract class EventsTestBase extends IapTestBase {
    @Configuration
    static class Cfg {
        @Bean
        IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }
    }

    /** 설정(iapkit.webhooks[0])이 가리키는 받는 쪽. 서명 키 둘 중 둘째만 안다(키를 바꾸는 중) */
    static final WebhookReceiver MAIN = WebhookReceiver.start(WebhookReceiver.secret(2));

    @DynamicPropertySource
    static void webhook(DynamicPropertyRegistry r) {
        r.add("iapkit.webhooks[0].name", () -> "main-hook");
        r.add("iapkit.webhooks[0].url", () -> MAIN.url);
        r.add("iapkit.webhooks[0].secrets[0]", () -> WebhookReceiver.secret(1));
        r.add("iapkit.webhooks[0].secrets[1]", () -> WebhookReceiver.secret(2));
    }

    @Autowired protected IapEvents events;
    @Autowired protected IapWebhooks beanWebhooks;
    @Autowired protected DataSource ds;

    private static long userSeq = System.nanoTime() / 1000;

    /** 시험마다 다른 사용자 번호(같은 스키마를 여러 시험이 함께 쓴다) */
    protected static synchronized long newUser() { return ++userSeq; }

    /** 이 이벤트 서비스와 같은 DB를 보는 새 것(경보를 받아 보려고) */
    protected IapEvents ownEvents(List<String> alerts) {
        IapEvents e = new IapEvents(jdbc, ledger.usersConfig(), null);
        e.onAlert(a -> { synchronized (alerts) { alerts.add(a.message()); } });
        return e;
    }

    protected IapWebhooks webhooksOf(IapEvents e, IapWebhook... w) {
        return new IapWebhooks(jdbc, e, new IapOutlet(ds, e), List.of(w));
    }

    protected void grantEvents(long user, int n) {
        String[] reasons = {"grant", "renew", "refund"};
        for (int i = 0; i < n; i++) jdbc.query("SELECT iap_event(?, ?)", rs -> { }, Long.toString(user), reasons[i % 3]);
    }

    /** cond가 참이 될 때까지 30초 동안 다시 본다. 꺼내 가기는 끝난 트랜잭션보다 오래된 트랜잭션이 열려 있으면 그 뒤 줄을 아직 내주지 않는다(spec.md 14.3) */
    protected static void eventually(String what, BooleanSupplier cond) {
        long end = System.nanoTime() + 30_000_000_000L;
        while (true) {
            if (cond.getAsBoolean()) return;
            if (System.nanoTime() > end) fail("30초 안에 되지 않음: " + what);
            try {
                Thread.sleep(50);
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                fail("interrupted");
            }
        }
    }

    /** 지금 보이는 마지막 커서(다른 시험이 남긴 이벤트를 건너뛰려고). 먼저 지금보다 앞서 시작한 트랜잭션이 끝나기를 기다린다 */
    protected String eventTail() {
        Long now = jdbc.queryForObject("SELECT txid_current()", Long.class);
        eventually("앞선 트랜잭션이 끝남", () -> jdbc.queryForObject("SELECT txid_snapshot_xmin(txid_current_snapshot())", Long.class) > now);
        String after = "";
        while (true) {
            IapEvents.EventPage p = events.events(after, IapEvents.PAGE_MAX);
            after = p.next();
            if (!p.hasMore()) return after;
        }
    }

    /** after부터 지금 보이는 끝까지 읽은 이벤트 */
    protected List<IapEvents.Event> pullAll(String after, String[] next) {
        List<IapEvents.Event> out = new ArrayList<>();
        while (true) {
            IapEvents.EventPage p = events.events(after, IapEvents.PAGE_MAX);
            out.addAll(p.events());
            after = p.next();
            if (!p.hasMore()) {
                if (next != null) next[0] = after;
                return out;
            }
        }
    }

    /** 그 사용자의 이벤트 이유를 커서 순서대로(DB를 바로 읽는다) */
    protected List<String> reasonsOf(Object user) {
        return jdbc.queryForList("SELECT reason FROM iap_events WHERE user_id=? ORDER BY tx_id, seq", String.class, String.valueOf(user));
    }
}
