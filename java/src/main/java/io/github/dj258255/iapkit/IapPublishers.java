package io.github.dj258255.iapkit;

import java.sql.SQLException;
import java.time.Duration;
import java.util.List;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 이벤트를 다른 시스템(Kafka 등)으로 내기(docs/msa.md 4.3, Go판 publish.go의 RunPublisher).
 * <ul>
 *   <li>출구마다 커서 하나(iap_webhook_state, 웹훅과 같은 테이블). 묶음(최대 {@value #BATCH}건)을 내고, 다 받아들여지면 커서를 넘긴다</li>
 *   <li>내다가 실패하면 같은 묶음을 다시 낸다. 포기하지 않는다(브로커가 돌아오면 이어서 낸다). 최소 한 번이다</li>
 *   <li>내고 나서 커서를 적기 전에 죽으면 같은 묶음이 다시 나간다. 받는 쪽은 이벤트 id로 거른다</li>
 * </ul>
 */
public class IapPublishers {
    private static final Logger log = LoggerFactory.getLogger(IapPublishers.class);

    static final int BATCH = 100;
    static final Duration POLL = Duration.ofSeconds(1);
    /** n번째 연속 실패 뒤 기다리는 시간이다. 마지막 값(5분)을 계속 쓴다 */
    static final List<Duration> BACKOFF = List.of(Duration.ofSeconds(1), Duration.ofSeconds(2), Duration.ofSeconds(5), Duration.ofSeconds(15),
            Duration.ofSeconds(30), Duration.ofMinutes(1), Duration.ofMinutes(2), Duration.ofMinutes(5));
    /** ALERT_EVERY번 연속 실패할 때마다 경보(처음은 약 4분 뒤) */
    static final int ALERT_EVERY = 8;

    private final IapEvents events;
    private final IapOutlet outlet;
    private final List<IapPublisher> publishers;

    // 시험이 바꾸는 값
    volatile int batch = BATCH;
    volatile List<Duration> backoff = BACKOFF;
    volatile Duration poll = POLL;

    IapPublishers(IapEvents events, IapOutlet outlet, List<IapPublisher> publishers) {
        this.events = events;
        this.outlet = outlet;
        this.publishers = List.copyOf(publishers);
    }

    /** 빈으로 등록된 출구 */
    public List<IapPublisher> publishers() { return publishers; }

    /**
     * 스레드가 인터럽트될 때까지 p로 이벤트를 낸다(Go판 RunPublisher). 서버가 여러 대여도 이름마다 한 대만 낸다.
     * 앱 서버 안에서는 {@link IapPublisher} 빈으로 두면 정기 작업이 부른다. 따로 띄우는 중계기는 이것을 직접 부른다.
     * 인터럽트로 끝나면 정상으로 돌아온다(인터럽트 표시는 남긴다).
     *
     * @throws IllegalArgumentException 이름이나 out이 틀렸다
     * @throws IllegalStateException 이벤트 모듈이 없다
     */
    public void run(IapPublisher p) {
        if (!p.valid()) throw new IllegalArgumentException("iapkit: IapPublisher \"" + p.name() + "\": 이름은 소문자·숫자·-·_ 63자까지, out이 있어야 한다");
        try {
            if (!events.moduleOn()) throw new IapEvents.ModuleOffException();
        } catch (org.springframework.dao.DataAccessException e) {
            // DB 오류면 그대로 돈다(바퀴마다 다시 시도한다)
        }
        while (!Thread.currentThread().isInterrupted()) {
            // 밀린 이벤트가 많으면 쉬지 않고 이어서 낸다
            while (true) {
                boolean more = false;
                boolean failed = false;
                try {
                    more = round(p);
                } catch (Exception e) {
                    failed = true;
                    if (!Thread.currentThread().isInterrupted()) log.warn("iap publish {}: {}", p.name(), e.toString());
                }
                if (!more || failed || Thread.currentThread().isInterrupted()) break;
            }
            try {
                Thread.sleep(poll.toMillis());
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                return;
            }
        }
    }

    /** 한 묶음을 낸다. 돌려주는 값은 꺼낸 것 뒤에 더 있는지다 */
    boolean round(IapPublisher p) throws SQLException {
        try (IapOutlet.Lease lease = outlet.begin("publisher", p.name(), batch)) {
            if (lease == null) return false;
            Exception perr = null;
            try {
                p.out().publish(lease.page.events());
            } catch (Exception e) {
                perr = e;
            }
            if (Thread.currentThread().isInterrupted()) {
                // 끄는 중: 커서를 적지 않는다. 다음에 켜면 같은 묶음을 다시 낸다
                return false;
            }
            if (perr == null) {
                lease.update("UPDATE iap_webhook_state SET cursor=?, attempts=0, next_at=now(), failing_since=NULL,"
                        + " last_status=NULL, last_error=NULL, delivered=delivered+?, updated_at=now() WHERE name=?",
                        lease.page.next(), lease.page.events().size(), p.name());
                return lease.page.hasMore();
            }
            int attempts = lease.state.attempts() + 1;
            Duration wait = backoff.get(Math.min(attempts, backoff.size()) - 1);
            if (attempts % ALERT_EVERY == 0) {
                events.alert("publisher:" + p.name(), "publisher " + p.name() + " failing for " + attempts + " attempts (" + perr + "): events are waiting");
            }
            lease.update("UPDATE iap_webhook_state SET attempts=?, next_at=now() + make_interval(secs => ?), failing_since=COALESCE(failing_since, now()),"
                    + " last_status=NULL, last_error=?, updated_at=now() WHERE name=?", attempts, wait.toMillis() / 1000.0, perr.toString(), p.name());
            return false;
        }
    }
}
