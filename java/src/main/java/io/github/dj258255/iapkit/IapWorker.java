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
                for (RefundRow r : ledger.overCapToRefund(routes, 50)) {
                    if (refundRow(r, true)) refunds++;
                }
                for (RefundRow r : ledger.ungrantedToRefund(routes, 50)) {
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
                if (store == null) continue;
                try {
                    svc.sync.syncSubscription(store, d[1]);
                    refreshed++;
                } catch (RuntimeException e) {
                    log.warn("iap sweep subscription failed: route={} err={}", d[0], e.toString());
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

    private boolean refundRow(RefundRow r, boolean overCap) {
        IapStore store = svc.stores.get(r.route());
        if (store == null) return false;
        String orderId = svc.ledger.jdbc.query("SELECT coalesce(order_id, transaction_id) FROM iap_purchases WHERE route=? AND transaction_id=?",
                (rs, i) -> rs.getString(1), r.route(), r.key()).stream().findFirst().orElse("");
        return svc.refund(store, r.key(), orderId, overCap);
    }

}
