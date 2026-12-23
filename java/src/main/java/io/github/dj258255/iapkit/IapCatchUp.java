package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.IapSync.Applied;
import io.github.dj258255.iapkit.store.IapNoticeHistory;
import io.github.dj258255.iapkit.store.IapStore;
import io.github.dj258255.iapkit.store.IapVoidedLister;
import io.github.dj258255.iapkit.store.State;
import java.time.Duration;
import java.time.Instant;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.function.BooleanSupplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 스토어의 목록으로 빠진 알림과 환불을 메운다(Go판 history.go의 iapCatchUp). 알림은 빠질 수 있다.
 * <ul>
 *   <li>알림 이력(애플): 우리가 못 받은 알림을 알림 테이블에 넣는다. 처리는 이어지는 알림 처리 단계가 한다. 이미 받은 것은 유일 키가 거른다.</li>
 *   <li>무효 구매 목록(구글): 환불을 원장에 반영한다. 환불 알림이 빠졌을 때의 대비다.</li>
 * </ul>
 * 6시간에 한 번(서버 한 대의 메모리로 센다. 서버를 다시 켜면 바로 한 번 돈다. 여러 대면 각자 돌지만 같은 것을 다시 넣어도 결과가 같다).
 * 실패하면 15분 뒤에 다시 한다(6시간을 기다리면 그사이 빠진 환불을 못 되찾는다).
 */
class IapCatchUp {
    private static final Logger log = LoggerFactory.getLogger(IapCatchUp.class);
    static final Duration EVERY = Duration.ofHours(6);
    static final Duration RETRY = Duration.ofMinutes(15);
    /** 구글 무효 구매 목록을 얼마나 거슬러 받을지. 구글이 주는 한도(30일)를 다 받는다 */
    static final Duration VOIDED_WINDOW = Duration.ofDays(30);

    private final IapService svc;
    private final IapNotifications notifications;
    private final Map<String, Instant> at = new HashMap<>();

    IapCatchUp(IapService svc, IapNotifications notifications) {
        this.svc = svc;
        this.notifications = notifications;
    }

    /** 목록 조회의 한도는 거래 조회와 따로 센다(Go판 ListRester). 목록이 한도에 걸려도 기한이 있는 구글 확인은 쉬지 않는다 */
    static String listKey(String route) { return route + ":list"; }

    /** 한 번 돈 결과 */
    static final class Result {
        int backfilled, voided, resting, cut;
    }

    /** 시험용: 모든 경로를 다시 돌 차례로 만든다 */
    synchronized void reset() { at.clear(); }

    private synchronized boolean wouldRun(String route, Instant now) {
        Instant last = at.get(route);
        return last == null || Duration.between(last, now).compareTo(EVERY) >= 0;
    }

    /** 차례면 돌린 것으로 적고 true */
    private synchronized boolean due(String route, Instant now) {
        if (!wouldRun(route, now)) return false;
        at.put(route, now);
        return true;
    }

    /** 이번 메우기가 실패했다고 적는다. RETRY 뒤에 다시 차례가 온다 */
    private synchronized void failed(String route, Instant now) { at.put(route, now.plus(RETRY).minus(EVERY)); }

    /**
     * 어디서부터 다시 받을지. 기본은 7일 전(애플의 재시도가 약 6.5일에 걸쳐 있어 그 안에 못 받은 것은 이력으로만 되찾는다).
     * 마지막으로 알림을 받은 지 오래됐으면(서버가 오래 죽어 있었으면) 그 하루 전부터. 30일보다 멀리 가지 않는다.
     */
    Instant since(String route, Instant now) {
        Instant since = now.minus(Duration.ofDays(7));
        java.sql.Timestamp last = svc.ledger.jdbc.queryForObject("SELECT max(received_at) FROM iap_notifications WHERE route=?", java.sql.Timestamp.class, route);
        if (last != null) {
            Instant t = last.toInstant().minus(Duration.ofDays(1));
            if (t.isBefore(since)) since = t;
        }
        Instant floor = now.minus(Duration.ofDays(30));
        return since.isBefore(floor) ? floor : since;
    }

    /** stop은 단계 마감이 지났는지 알려 준다. 지났으면 이번 차례를 쓰지 않은 것으로 하고 곧 다시 한다 */
    Result run(BooleanSupplier stop) {
        Result res = new Result();
        Instant now = Instant.now();
        for (Map.Entry<String, IapStore> e : svc.stores.entrySet()) {
            String route = e.getKey();
            IapStore store = e.getValue();
            IapNoticeHistory history = store instanceof IapNoticeHistory h ? h : null;
            IapVoidedLister voided = store instanceof IapVoidedLister v ? v : null;
            if ((history == null && voided == null) || !wouldRun(route, now)) continue;
            if (svc.rest.resting(listKey(route))) {
                // 목록 조회가 한도에 걸려 쉬는 중. 차례를 쓰지 않았으니 쉬기가 끝난 다음 바퀴에 바로 돈다
                res.resting++;
                continue;
            }
            if (!due(route, now)) continue;
            if (history != null) {
                try {
                    Instant since = since(route, now);
                    IapNoticeHistory.History past = svc.calls.callList("notification history", () -> history.noticeHistory(since));
                    if (past.skipped() > 0) log.warn("iap notification history: route={} unreadable={}", route, past.skipped());
                    for (IapNoticeHistory.PastNotice p : past.notices()) {
                        boolean inserted;
                        try {
                            inserted = notifications.record(p.notice(), p.payload());
                            if (p.notice().externalToken() != null) notifications.externalNotice(route, p.notice()); // 이미 받은 알림이어도 토큰은 못 적었을 수 있다
                        } catch (RuntimeException ex) {
                            log.warn("iap notification history save failed: route={} err={}", route, ex.toString());
                            failed(route, now); // 받은 목록을 다 넣지 못했다. 6시간을 기다리지 않고 곧 다시
                            break;
                        }
                        if (!inserted) continue;
                        res.backfilled++;
                        if (p.notice().test()) notifications.finish(route, p.notice().id(), "ignored", "연결 확인용 알림");
                    }
                } catch (RuntimeException ex) {
                    // 일부만 받고 실패하면 받은 것이 없다. 곧 다시 해 본다
                    log.warn("iap notification history failed: route={} err={}", route, ex.toString());
                    svc.rest.note(listKey(route), ex);
                    failed(route, now);
                }
            }
            if (voided != null) {
                List<IapVoidedLister.VoidedPurchase> list = List.of();
                try {
                    list = svc.calls.callList("voided list", () -> voided.voided(now.minus(VOIDED_WINDOW)));
                } catch (RuntimeException ex) {
                    log.warn("iap voided list failed: route={} err={}", route, ex.toString());
                    svc.rest.note(listKey(route), ex);
                    failed(route, now);
                }
                for (IapVoidedLister.VoidedPurchase v : list) {
                    if (stop.getAsBoolean()) break;
                    try {
                        if (applyVoided(store, v, now)) res.voided++;
                    } catch (RuntimeException ex) {
                        log.warn("iap voided apply failed: route={} err={}", route, ex.toString()); // 한 건의 실패가 뒤의 환불 반영을 막지 않게
                    }
                }
            }
            if (stop.getAsBoolean()) {
                // 단계 마감에 끊겼다. 받은 목록을 다 반영했는지 모르니 이번 차례를 쓰지 않은 것으로 하고 곧 다시 한다
                failed(route, now);
                res.cut++;
                break;
            }
        }
        if (res.backfilled > 0 || res.voided > 0) log.info("iap catch-up: backfilled_notifications={} voided_purchases={}", res.backfilled, res.voided);
        return res;
    }

    /**
     * 스토어가 환불했다고 알려 준 구매 한 건을 원장에 반영한다. 새로 바뀐 줄이 있으면 true.
     * 목록에는 구독인지 한 번 사는 상품인지가 없다. 한 번 사는 상품은 구매 토큰이, 구독의 갱신 거래는 주문 ID가 원장의 키라서 둘 다 찾는다.
     * 우리 원장에 없는 구매(다른 서버 환경, 지급 전에 환불)는 바뀌는 줄이 없어 그냥 지나간다.
     */
    boolean applyVoided(IapStore store, IapVoidedLister.VoidedPurchase v, Instant now) {
        Instant when = v.voidedAt() == null ? now : v.voidedAt();
        boolean changed = false;
        for (String key : new String[] {v.token(), v.orderId()}) {
            if (key == null || key.isEmpty()) continue;
            Applied a = svc.sync.applyPurchaseState(store.route(), key, State.REVOKED, when);
            changed = changed || a.changed();
        }
        if (!changed) return false;
        // 구독의 거래였으면 구독 상태도 스토어의 답으로 맞춘다
        Boolean isSub = svc.ledger.jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iap_subscriptions WHERE route=? AND original_id=?)", Boolean.class, store.route(), v.token());
        if (Boolean.TRUE.equals(isSub)) {
            try {
                svc.sync.syncSubscription(store, v.token());
            } catch (RuntimeException ex) {
                log.warn("iap voided subscription refresh failed: route={} err={}", store.route(), ex.toString());
            }
        }
        return true;
    }
}
