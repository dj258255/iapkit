package io.github.dj258255.iapkit;

import java.time.Instant;
import java.util.function.Supplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * 회계 장부와 정산 대사의 공통 자리: 설정, DB, 트랜잭션, 모듈이 깔렸는지, 장부가 보는 시각.
 * 지급 판정과는 떨어져 있다. 제출·알림·권한 코드는 장부를 부르지 않는다.
 */
public class IapBooks {
    private static final Logger log = LoggerFactory.getLogger(IapBooks.class);
    final IapService svc;
    final IapSql sql;
    private final TransactionTemplate tx;
    private final TransactionTemplate readOnly;
    /** 장부 설정. 설정이 틀렸으면 기본값이고 {@link #problem}이 있다 */
    volatile IapLedgerConfig config;
    /** 틀린 설정의 이유. 있으면 장부를 적지 않는다(틀린 시간대로 적지 않게) */
    final String problem;
    /** 앱이 설정을 줬는지(테이블이 없으면 설정 실수로 한 번 알린다) */
    final boolean configured;
    private volatile boolean moduleOn;
    /** 정기 처리의 장부 단계가 이 스레드에 건 마감 시각(System.nanoTime). 잠금 대기가 단계 시간을 넘지 않게 한다 */
    final ThreadLocal<Long> deadline = new ThreadLocal<>();
    /** 시험용: 장부가 보는 지금 시각 */
    volatile Supplier<Instant> clock = Instant::now;

    IapBooks(IapService svc, JdbcTemplate jdbc, PlatformTransactionManager txm, IapAccounting accounting) {
        this.svc = svc;
        this.sql = new IapSql(jdbc);
        this.tx = new TransactionTemplate(txm);
        this.readOnly = new TransactionTemplate(txm);
        readOnly.setReadOnly(true);
        readOnly.setIsolationLevel(org.springframework.transaction.TransactionDefinition.ISOLATION_REPEATABLE_READ);
        IapLedgerConfig c = IapLedgerConfig.defaults();
        String p = null;
        if (accounting != null) {
            try {
                c = IapLedgerConfig.of(accounting);
            } catch (IllegalArgumentException e) {
                p = e.getMessage();
                log.error("iap alert: {}", p);
            }
        }
        this.config = c;
        this.problem = p;
        this.configured = accounting != null;
    }

    IapLedgerConfig requireConfig() {
        if (problem != null) throw new IllegalStateException(problem);
        return config;
    }

    Instant now() { return clock.get(); }

    /** 장부·대사 경로의 문: 운영자가 아니면 모듈이 있는지도 알리지 않는다 */
    void requireAdmin(IapAdminCheck admin, jakarta.servlet.http.HttpServletRequest req) {
        if (admin == null || !admin.isAdmin(req)) throw svc.keyed(404, "not_found", "not_found");
        if (!moduleOn()) throw IapService.api(404, "iap_module_off", "선택 모듈 ledger가 깔리지 않았다");
    }

    /** 장부 모듈(009~011)이 깔렸는지. 깔린 것만 기억한다 */
    boolean moduleOn() {
        if (moduleOn) return true;
        boolean on = Boolean.TRUE.equals(sql.jdbc.queryForObject("SELECT to_regclass('iap_journal') IS NOT NULL", Boolean.class));
        if (on) moduleOn = true;
        return on;
    }

    /** 결제 트랜잭션의 짧은 제한(lock 5s, statement 10s)을 건 트랜잭션 */
    <T> T inTx(Supplier<T> body) {
        return tx.execute(s -> {
            svc.ledger.applyTimeouts();
            return body.get();
        });
    }

    /** 마감·대사처럼 오래 걸릴 수 있는 트랜잭션(짧은 제한을 걸지 않는다) */
    <T> T longTx(Supplier<T> body) { return tx.execute(s -> body.get()); }

    /** 합계와 줄이 같은 스냅샷을 보게 하는 읽기 전용 REPEATABLE READ 트랜잭션 */
    <T> T snapshot(Supplier<T> body) { return readOnly.execute(s -> body.get()); }

    /**
     * 거래 하나의 분개를 적는 트랜잭션: 그 거래의 장부 잠금을 먼저 잡는다. body가 false면 되돌린다.
     * 합 0 검사는 커밋 때 돈다(불균형이면 커밋이 실패하고 아무것도 남지 않는다).
     */
    boolean journalTx(String route, String txn, Supplier<Boolean> body) {
        return Boolean.TRUE.equals(tx.execute(s -> {
            svc.ledger.applyTimeouts();
            Long d = deadline.get();
            if (d != null) {
                long left = Math.max(1, (d - System.nanoTime()) / 1_000_000);
                sql.query("SELECT set_config('lock_timeout', ?, true), set_config('statement_timeout', ?, true)", (rs, i) -> 0,
                        Math.min(left, 5000) + "ms", Math.min(left, 10000) + "ms");
            }
            sql.query("SELECT pg_advisory_xact_lock(hashtextextended('iapkit.ledger:' || ? || ':' || ?, 0))", (rs, i) -> 0, route, txn);
            boolean posted = body.get();
            if (!posted) s.setRollbackOnly();
            return posted;
        }));
    }
}
