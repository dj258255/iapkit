package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.IapLedger.RefundRow;
import io.github.dj258255.iapkit.IapLedger.Unconfirmed;
import io.github.dj258255.iapkit.store.IapRefunder;
import io.github.dj258255.iapkit.store.IapStore;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.Ref;
import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.util.List;
import javax.sql.DataSource;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 정기 대조(Go판 StartWorker의 일부). 한 번 돌 때 하는 일:
 * 1) 스토어 확인(acknowledge·consume)을 못 마친 거래 다시 확인(구글은 3일 안에 확인하지 않으면 환불한다)
 * 2) 밀린 알림 처리  3) 상한 넘김·대상 모름·주인 없는 거래의 환불 재요청  4) 만료가 다가온 구독 재확인
 * 서버가 여러 대면 DB advisory lock(iapkit.sweep)을 잡은 한 대만 돈다.
 * 5) 스토어 목록으로 빠진 알림·환불 메우기(6시간에 한 번)  6) 갱신 예정 고지  7) 보관 기간 지난 기록 삭제(하루에 한 번)와 경보.
 * 단계마다 마감 시각이 있고(항목 사이에서 확인), 스토어가 한도(429)를 알려 오면 그 경로를 쉰다.
 */
public class IapWorker {
    private static final Logger log = LoggerFactory.getLogger(IapWorker.class);
    private final IapService svc;
    private final IapNotifications notifications;
    private final DataSource dataSource;
    private final java.util.function.Consumer<IapAlertEvent> alerts;
    final IapCatchUp catchUp;
    final IapRetention retention;
    final IapProbe probe;

    private final IapEvents events;
    /** 장부 단계(Go판 7단계). 자동 설정이 채운다 */
    IapBooksJob books;

    IapWorker(IapService svc, IapNotifications notifications, DataSource dataSource, java.util.function.Consumer<IapAlertEvent> alerts) {
        this(svc, notifications, dataSource, alerts, null, null);
    }

    IapWorker(IapService svc, IapNotifications notifications, DataSource dataSource, java.util.function.Consumer<IapAlertEvent> alerts, IapEvents events, IapWebhooks webhooks) {
        this.events = events;
        this.svc = svc;
        this.notifications = notifications;
        this.dataSource = dataSource;
        this.alerts = alerts;
        this.catchUp = new IapCatchUp(svc, notifications);
        this.probe = new IapProbe(svc);
        this.retention = events == null ? new IapRetention(svc.ledger.jdbc) : new IapRetention(svc.ledger.jdbc, events, webhooks);
    }

    /** 한 번 돈다. 다른 서버가 돌고 있으면 건너뛴다. 단계 하나가 실패해도 다음 단계는 돈다. 돈 일의 요약을 돌려준다. */
    public String sweepOnce() {
        try (Connection c = dataSource.getConnection()) {
            if (!tryLock(c)) return "skipped (another server is sweeping)";
            try {
                return sweep();
            } finally {
                unlock(c);
            }
        } catch (Exception e) {
            log.warn("iap sweep failed: {}", e.toString());
            return "failed: " + e;
        }
    }

    private boolean tryLock(Connection c) throws Exception {
        try (PreparedStatement ps = c.prepareStatement("SELECT pg_try_advisory_lock(hashtextextended('iapkit.sweep', 0))"); ResultSet rs = ps.executeQuery()) {
            return rs.next() && rs.getBoolean(1);
        }
    }

    private void unlock(Connection c) {
        try (PreparedStatement ps = c.prepareStatement("SELECT pg_advisory_unlock(hashtextextended('iapkit.sweep', 0))")) {
            ps.execute();
        } catch (Exception e) {
            log.warn("iap sweep unlock failed: {}", e.toString());
        }
    }

    /** 대조 한 바퀴(2분) 안에서 단계마다 끝나야 하는 시각(시작부터, 초). 앞 단계가 느린 스토어에 묶여도 뒤 단계가 돌 시간을 남긴다(Go판 iapSweepStages) */
    static final int STAGE_CONFIRM = 30, STAGE_CATCH_UP = 60, STAGE_NOTICES = 80, STAGE_PAYMENTS = 88, STAGE_REFUNDS = 95, STAGE_SUBSCRIPTIONS = 115;
    /** 시험용: 단계 마감 시각에 곱한다(0이면 모든 단계가 시작하자마자 마감). 진행 중인 스토어 호출은 끊지 못하고 항목 사이에서만 확인한다 */
    volatile double stageScale = 1.0;

    private static final long RENEWAL_EVERY_MS = 6L * 3600 * 1000;
    private long renewalAtMs;
    private final java.util.Map<String, Long> alertedAt = new java.util.HashMap<>();

    /** 시험용: 시간으로 거르는 기록(갱신 고지 간격, 경보 간격, 메우기·삭제 간격)을 비운다 */
    void resetTimers() {
        synchronized (this) { renewalAtMs = 0; }
        synchronized (alertedAt) { alertedAt.clear(); }
        catchUp.reset();
        retention.reset();
    }

    private boolean over(long startNanos, int stageSeconds) {
        return System.nanoTime() - startNanos > (long) (stageSeconds * stageScale * 1e9);
    }

    String sweep() {
        int confirmed = 0, notices = 0, noticesFailed = 0, refunds = 0, refreshed = 0, heldRefunds = 0, resting = 0, cut = 0, renewals = 0;
        IapLedger ledger = svc.ledger;
        long start = System.nanoTime();
        // 1. 스토어 확인을 못 마친 거래
        try {
            for (Unconfirmed u : ledger.unconfirmedPurchases(100)) {
                if (over(start, STAGE_CONFIRM)) { cut++; break; }
                IapStore store = svc.stores.get(u.route());
                if (store == null) continue;
                if (svc.rest.resting(u.route())) { resting++; continue; }
                if (confirmOne(store, u)) confirmed++;
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep confirm stage failed: {}", e.toString());
        }
        // 2. 스토어의 목록으로 빠진 알림과 환불을 메운다(6시간에 한 번). 넣은 알림은 바로 아래에서 처리된다
        int backfilled = 0, voided = 0;
        try {
            if (over(start, STAGE_CATCH_UP)) {
                cut++;
            } else {
                IapCatchUp.Result r = catchUp.run(() -> over(start, STAGE_CATCH_UP));
                backfilled = r.backfilled;
                voided = r.voided;
                resting += r.resting;
                cut += r.cut;
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep catch-up stage failed: {}", e.toString());
        }
        // 3. 밀린 알림
        try {
            for (IapNotifications.Row n : notifications.pending(100)) {
                if (over(start, STAGE_NOTICES)) { cut++; break; }
                if (svc.rest.resting(n.route())) { resting++; continue; }
                String[] r = notifications.process(n);
                if (r[0].equals("rested")) { resting++; continue; }
                svc.metrics.count(IapMetrics.NOTIFY_PROCESSED, "route", n.route(), "result", r[0]);
                if (r[0].equals("failed")) {
                    svc.metrics.count(IapMetrics.NOTIFY_RETRIES, "route", n.route());
                    noticesFailed++;
                } else notices++;
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep notices stage failed: {}", e.toString());
        }
        // 3-1. 스토어 밖 결제(16.9): 결과 모름 · 대기를 다시 묻는다
        int payments = 0;
        IapWeb web = svc.web;
        if (web != null && web.pay != null) {
            try {
                if (over(start, STAGE_PAYMENTS)) cut++;
                else payments += web.sweep(() -> over(start, STAGE_PAYMENTS));
            } catch (RuntimeException e) {
                log.warn("iap sweep web payment stage failed: {}", IapWeb.brief(e));
            }
        }
        // 4. 주지 않은 거래의 환불(구글만)
        try {
            List<String> routes = svc.stores.values().stream().filter(s -> s instanceof IapRefunder && !svc.rest.resting(s.route())).map(IapStore::route).toList();
            if (!routes.isEmpty() && !over(start, STAGE_REFUNDS)) {
                List<RefundRow> overCap = ledger.overCapToRefund(routes, 50);
                List<RefundRow> ungranted = ledger.ungrantedToRefund(routes, 50);
                if (!overCap.isEmpty() || !ungranted.isEmpty()) {
                    if (!svc.refundAllowed()) {
                        // 하루 상한에 걸렸거나 세기만 하는 모드. 거래마다 스토어에 묻지 않고 이번 바퀴는 넘긴다
                        heldRefunds = overCap.size() + ungranted.size();
                        overCap = List.of();
                        ungranted = List.of();
                    }
                }
                for (int pass = 0; pass < 2; pass++) {
                    for (RefundRow r : pass == 0 ? overCap : ungranted) {
                        if (over(start, STAGE_REFUNDS)) { cut++; break; }
                        if (svc.rest.resting(r.route())) { resting++; continue; } // 앞 건에서 한도에 걸렸다. 시도 횟수를 쓰지 않고 다음에 한다
                        if (!svc.refundAllowed()) { heldRefunds++; continue; } // 바퀴 도중에 상한에 닿았다. 남은 건은 스토어에 묻지 않고 시도 횟수도 쓰지 않는다
                        if (refundRow(r, pass == 0)) refunds++;
                    }
                }
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep refund stage failed: {}", e.toString());
        }
        // 5. 스토어에 다시 물어볼 구독
        try {
            List<String[]> due = ledger.jdbc.query("""
                    SELECT route, original_id FROM iap_subscriptions
                    WHERE (state='paid' AND coalesce(grace_until, expires_at) < now() + interval '5 minutes' AND updated_at < now() - interval '10 minutes')
                       OR (state='inactive' AND expires_at > now() - interval '60 days' AND updated_at < now() - interval '24 hours')
                       OR (state IN ('paid','revoked') AND coalesce(grace_until, expires_at) > now() AND updated_at < now() - interval '24 hours')
                    ORDER BY updated_at LIMIT 200""", (rs, i) -> new String[] {rs.getString(1), rs.getString(2)});
            for (String[] d : due) {
                if (over(start, STAGE_SUBSCRIPTIONS)) { cut++; break; }
                IapStore store = svc.stores.get(d[0]);
                // 공급자 구독(16.6.1)은 3-1 단계가 읽는다. 여기서 updated_at을 건드리면 그 단계의 차례가 밀린다
                if (store == null && web != null && web.providers.containsKey(d[0])) continue;
                if (store != null && svc.rest.resting(d[0])) { resting++; continue; } // 미루지 않는다. 쉬는 동안 순서를 흐트러뜨릴 이유가 없다
                if (store == null) {
                    // 꺼진 경로의 줄이 매번 맨 앞에 뽑혀 다른 구독의 차례를 막지 않게 한다
                    bump(d[0], d[1]);
                    continue;
                }
                try {
                    svc.sync.syncSubscription(store, d[1]);
                    refreshed++;
                } catch (RuntimeException e) {
                    log.warn("iap sweep subscription failed: route={} err={}", d[0], e.toString());
                    if (svc.rest.note(d[0], e)) continue; // 한도는 이 줄의 실패가 아니다
                    // 실패한 줄이 다음 바퀴에도 맨 앞에 뽑히지 않게 뒤로 보낸다(계속 실패하는 줄이 나머지를 막는다)
                    bump(d[0], d[1]);
                }
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep subscription stage failed: {}", e.toString());
        }
        // 5b. 시각이 지나 끝난 구독·지급의 만료 이벤트(spec.md 14.4, DB 함수 iap_events_expire). 넣는 일은 트리거가 하므로 Java도 이벤트를 쓴다
        try {
            // 이벤트 모듈이 없는 DB(핵심만 깐 DB)는 건너뛴다(spec.md 6.1)
            if (events != null) events.expire();
            else if (Boolean.TRUE.equals(svc.ledger.jdbc.queryForObject("SELECT to_regclass('iap_events') IS NOT NULL", Boolean.class)))
                svc.ledger.jdbc.queryForObject("SELECT iap_events_expire()", Integer.class);
        } catch (RuntimeException e) {
            log.warn("iap sweep expire events failed: {}", e.toString());
        }
        // 6. 곧 갱신될 연 구독에 갱신 예정 고지(T4). 5에서 만료일을 새로 받은 뒤에 본다. 6시간에 한 번. DB만 쓴다
        try {
            long now = System.currentTimeMillis();
            boolean dueRenewal;
            synchronized (this) {
                dueRenewal = renewalAtMs == 0 || now - renewalAtMs >= RENEWAL_EVERY_MS;
                if (dueRenewal) renewalAtMs = now;
            }
            if (dueRenewal) renewals = svc.notices.noteRenewals(java.time.Instant.now(), renewalNoticeDays());
        } catch (RuntimeException e) {
            log.warn("iap sweep renewal notices failed: {}", e.toString());
        }
        // 7. 보관 기간이 지난 기록(하루에 한 번)과 경보
        try {
            retention.purge(false);
        } catch (RuntimeException e) {
            log.warn("iap retention purge failed: {}", e.toString());
        }
        raiseAlerts();
        // 8. 장부: 원장을 읽어 빠진 분개를 채운다. 지급과 떨어진 일이라 맨 뒤에 두고, 대조 2분 가운데 남은 시간 안에서 돈다
        int journaled = books == null ? 0 : books.stage(java.time.Duration.ofSeconds(120).minusNanos(System.nanoTime() - start));
        String summary = "confirmed=" + confirmed + " notices=" + notices + " noticesFailed=" + noticesFailed + " refunds=" + refunds + " refreshed=" + refreshed
                + " backfilled=" + backfilled + " voided=" + voided + " renewals=" + renewals + " refundsHeld=" + heldRefunds + " resting=" + resting + " cut=" + cut + " payments=" + payments
                + " journaled=" + journaled;
        log.debug("iap sweep: {}", summary);
        return summary;
    }

    int renewalNoticeDays() {
        int n = svc.props.getRenewalNoticeDays();
        // 최소 2일: T4 문구가 "갱신일 하루 전까지 해지"라서 1일 전에 알리면 스토어의 해지 마감(24시간 전)이 이미 지났을 수 있다
        return n >= 2 && n <= 60 ? n : 14;
    }

    /** 사람이 봐야 하는 밀린 일을 로그("iap alert:")와 이벤트로 알린다. 조건이 이어지는 동안 종류마다 한 시간에 한 번 */
    void raiseAlerts() {
        try {
            java.util.Map<String, Object> backlog = notifications.backlog();
            IapMetrics.backlog(svc.metrics, backlog);
            for (IapAlertEvent a : IapBacklog.alerts(backlog)) {
                long now = System.currentTimeMillis();
                boolean fire;
                synchronized (alertedAt) {
                    Long last = alertedAt.get(a.key());
                    fire = last == null || now - last >= 3_600_000L;
                    if (fire) alertedAt.put(a.key(), now);
                }
                if (!fire) continue;
                log.error("iap alert: {}", a.message());
                if (alerts != null) {
                    try {
                        alerts.accept(a);
                    } catch (RuntimeException e) {
                        log.warn("iap alert listener failed: {}", e.toString()); // 받는 쪽의 실패가 대조를 막지 않게
                    }
                }
            }
        } catch (RuntimeException e) {
            log.warn("iap backlog query failed: {}", e.toString());
        }
    }

    /** 이미 확인됐으면 기록만, 아니면 확인하고 기록한다. 소비해야 하는 구글 상품은 소비까지 됐어야 끝난 것이다 */
    private boolean confirmOne(IapStore store, Unconfirmed u) {
        Kind kind = u.kind();
        boolean consume = false;
        if (kind == Kind.PRODUCT) {
            IapLedger.ProductRow p = svc.ledger.findProduct(u.route(), u.productId());
            consume = p != null && p.consume();
        }
        Ref ref = new Ref(kind, u.originalId());
        try {
            Purchase cur = svc.calls.call("lookup", () -> store.lookup(ref));
            boolean done = consume && store.route().equals("google") ? cur.consumed : cur.acknowledged;
            if (!done) svc.confirm(store, ref, u.productId(), consume);
            IapStoreCalls.uninterrupted(() -> svc.ledger.markConfirmed(u.route(), u.key()));
            return true;
        } catch (RuntimeException e) {
            svc.rest.note(u.route(), e);
            log.warn("iap sweep confirm failed (will retry): route={} err={}", u.route(), e.toString());
            return false;
        }
    }

    /** 처리하지 않기로 한 줄(꺼진 경로, 조회 실패)을 "방금 확인했다"고만 남긴다 */
    private void bump(String route, String originalId) {
        try {
            svc.ledger.jdbc.update("UPDATE iap_subscriptions SET updated_at=now() WHERE route=? AND original_id=?", route, originalId);
        } catch (RuntimeException e) {
            log.warn("iap sweep bump failed: route={} err={}", route, e.toString());
        }
    }

    /**
     * 주지 않은 거래의 환불을 다시 요청한다. 주문 ID는 원장의 칸이 아니라 구매 토큰으로 스토어에 다시 물어 받는다(Go판과 같다).
     * 칸 값이나 거래 키로 대신하면 주문 ID가 없는 구매(프로모션 코드)에 구매 토큰을 주문 ID처럼 환불 API에 보내게 된다.
     */
    private boolean refundRow(RefundRow r, boolean overCap) {
        IapStore store = svc.stores.get(r.route());
        if (!(store instanceof IapRefunder)) return false;
        Purchase p;
        try {
            p = svc.calls.call("lookup", () -> store.lookup(new Ref(Kind.PRODUCT, r.key())));
        } catch (RuntimeException e) {
            log.warn("iap refund retry: lookup failed route={} err={}", r.route(), e.toString());
            if (svc.rest.note(r.route(), e)) return false; // 한도는 이 거래의 실패가 아니다
            // 넘게 산 거래는 실패도 시도 횟수에 센다(간격을 늘려 다시 한다). 주지 않은 거래는 세지 않는다(Go판과 같다)
            if (overCap) svc.ledger.noteRefundAttempt(r.route(), r.key(), false, true);
            return false;
        }
        return svc.refund(store, r.key(), p.transactionId, overCap);
    }

}
