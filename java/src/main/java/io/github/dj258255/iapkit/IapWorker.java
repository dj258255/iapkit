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
 * 옮기지 않은 것: 스토어 목록으로 빠진 알림·환불 메우기, 갱신 예정 고지, 보관 기간 삭제, 단계 마감 시각, 한도 초과(429) 쉬기, 경보.
 */
public class IapWorker {
    private static final Logger log = LoggerFactory.getLogger(IapWorker.class);
    private final IapService svc;
    private final IapNotifications notifications;
    private final DataSource dataSource;

    IapWorker(IapService svc, IapNotifications notifications, DataSource dataSource) {
        this.svc = svc;
        this.notifications = notifications;
        this.dataSource = dataSource;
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

    String sweep() {
        int confirmed = 0, notices = 0, noticesFailed = 0, refunds = 0, refreshed = 0;
        IapLedger ledger = svc.ledger;
        // 1. 스토어 확인을 못 마친 거래
        try {
            for (Unconfirmed u : ledger.unconfirmedPurchases(100)) {
                IapStore store = svc.stores.get(u.route());
                if (store == null) continue;
                if (confirmOne(store, u)) confirmed++;
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep confirm stage failed: {}", e.toString());
        }
        // 2. 밀린 알림
        try {
            for (IapNotifications.Row n : notifications.pending(100)) {
                String[] r = notifications.process(n);
                if (r[0].equals("failed")) noticesFailed++;
                else notices++;
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep notices stage failed: {}", e.toString());
        }
        // 3. 주지 않은 거래의 환불(구글만)
        try {
            List<String> routes = svc.stores.values().stream().filter(s -> s instanceof IapRefunder).map(IapStore::route).toList();
            if (!routes.isEmpty()) {
                List<RefundRow> overCap = ledger.overCapToRefund(routes, 50);
                List<RefundRow> ungranted = ledger.ungrantedToRefund(routes, 50);
                if (!overCap.isEmpty() || !ungranted.isEmpty()) {
                    if (!svc.refundAllowed()) {
                        // 하루 상한에 걸렸거나 세기만 하는 모드. 거래마다 스토어에 묻지 않고 이번 바퀴는 넘긴다
                        overCap = List.of();
                        ungranted = List.of();
                    }
                }
                for (RefundRow r : overCap) {
                    if (!svc.refundAllowed()) break; // 바퀴 도중에 상한에 닿았다. 남은 건은 스토어에 묻지 않고 시도 횟수도 쓰지 않는다
                    if (refundRow(r, true)) refunds++;
                }
                for (RefundRow r : ungranted) {
                    if (!svc.refundAllowed()) break;
                    if (refundRow(r, false)) refunds++;
                }
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep refund stage failed: {}", e.toString());
        }
        // 4. 스토어에 다시 물어볼 구독
        try {
            List<String[]> due = ledger.jdbc.query("""
                    SELECT route, original_id FROM iap_subscriptions
                    WHERE (state='paid' AND coalesce(grace_until, expires_at) < now() + interval '5 minutes' AND updated_at < now() - interval '10 minutes')
                       OR (state='inactive' AND expires_at > now() - interval '60 days' AND updated_at < now() - interval '24 hours')
                       OR (state IN ('paid','revoked') AND coalesce(grace_until, expires_at) > now() AND updated_at < now() - interval '24 hours')
                    ORDER BY updated_at LIMIT 100""", (rs, i) -> new String[] {rs.getString(1), rs.getString(2)});
            for (String[] d : due) {
                IapStore store = svc.stores.get(d[0]);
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
                    // 실패한 줄이 다음 바퀴에도 맨 앞에 뽑히지 않게 뒤로 보낸다(계속 실패하는 100건이 나머지를 막는다)
                    bump(d[0], d[1]);
                }
            }
        } catch (RuntimeException e) {
            log.warn("iap sweep subscription stage failed: {}", e.toString());
        }
        String summary = "confirmed=" + confirmed + " notices=" + notices + " noticesFailed=" + noticesFailed + " refunds=" + refunds + " refreshed=" + refreshed;
        log.debug("iap sweep: {}", summary);
        return summary;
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
            Purchase cur = store.lookup(ref);
            boolean done = consume && store.route().equals("google") ? cur.consumed : cur.acknowledged;
            if (!done) store.confirm(ref, u.productId(), consume);
            svc.ledger.markConfirmed(u.route(), u.key());
            return true;
        } catch (RuntimeException e) {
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
            p = store.lookup(new Ref(Kind.PRODUCT, r.key()));
        } catch (RuntimeException e) {
            log.warn("iap refund retry: lookup failed route={} err={}", r.route(), e.toString());
            // 넘게 산 거래는 실패도 시도 횟수에 센다(간격을 늘려 다시 한다). 주지 않은 거래는 세지 않는다(Go판과 같다)
            if (overCap) svc.ledger.noteRefundAttempt(r.route(), r.key(), false, true);
            return false;
        }
        return svc.refund(store, r.key(), p.transactionId, overCap);
    }

}
