package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.IapNoticeParser;
import io.github.dj258255.iapkit.store.IapStore;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Notice;
import io.github.dj258255.iapkit.store.Ref;
import io.github.dj258255.iapkit.store.StoreException;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/** 스토어 알림 저장과 처리(Go판 notify.go). 받은 알림 원문을 먼저 남기고, 처리는 뒤에서 한다. */
class IapNotifications {
    private static final Logger log = LoggerFactory.getLogger(IapNotifications.class);
    private final IapService svc;
    /** 서버를 켠 뒤 거절한 알림 요청 수("경로/이유") */
    final Map<String, Integer> rejected = new ConcurrentHashMap<>();
    /** 새 알림이 오면 정기 처리를 깨운다(Go판 iapWakeUp). 정기 작업이 꺼져 있으면 아무것도 하지 않는다 */
    volatile Runnable wake = () -> { };

    IapNotifications(IapService svc) { this.svc = svc; }

    private IapLedger ledger() { return svc.ledger; }

    /** 받은 알림을 남긴다. 처음 받은 알림이면 true, 이미 받은 알림이면 false (route, notification_id 유일) */
    boolean record(Notice n, String payload) {
        int rows = ledger().jdbc.update("""
                INSERT INTO iap_notifications(route,notification_id,kind,payload,target_kind,target_id,original_id,order_id)
                VALUES(?,?,?,?,?,?,nullif(?,''),nullif(?,'')) ON CONFLICT (route,notification_id) DO NOTHING""",
                n.route(), n.id(), n.type(), payload, n.target() == null ? null : n.target().kind().value(),
                n.target() == null ? null : n.target().id(), n.originalId() == null ? "" : n.originalId(), n.orderId() == null ? "" : n.orderId());
        return rows == 1;
    }

    void finish(String route, String id, String result, String err) {
        ledger().jdbc.update("UPDATE iap_notifications SET result=?, error=nullif(?,''), processed_at=now(), attempts=attempts+1 WHERE route=? AND notification_id=?",
                result, err, route, id);
    }

    void countRejected(String route, String reason) {
        rejected.merge(route + "/" + reason, 1, Integer::sum);
        svc.metrics.count(IapMetrics.NOTIFY_REJECTED, "route", route, "reason", reason);
        svc.metrics.count(IapMetrics.NOTIFY_RECEIVED, "route", route, "result", "rejected");
    }

    /**
     * 알림 요청 한 건을 받는다. 응답 상태를 돌려준다(Go판과 같다).
     * 다른 앱 알림은 200으로 버리고, 형식 오류는 애플 400/구글 200(Pub/Sub 재전송 방지), 서명 확인 실패는 500(스토어가 다시 보내게).
     */
    int receive(IapStore store, byte[] body) {
        String route = store.route();
        Notice n;
        try {
            n = ((IapNoticeParser) store).parseNotice(body);
        } catch (StoreException e) {
            if (e.type() == StoreException.Type.WRONG_APP) {
                countRejected(route, "otherApp");
                return 200;
            }
            if (e.type() == StoreException.Type.BAD_NOTICE) {
                countRejected(route, "malformed");
                return route.equals("google") ? 200 : 400;
            }
            countRejected(route, "unverified");
            return 500;
        } catch (RuntimeException e) {
            countRejected(route, "unverified");
            log.warn("iap notification rejected: route={} reason=unverified err={}", route, e.toString());
            return 500;
        }
        boolean inserted = record(n, new String(body, java.nio.charset.StandardCharsets.UTF_8));
        svc.metrics.count(IapMetrics.NOTIFY_RECEIVED, "route", route, "result", !inserted ? "duplicate" : n.test() ? "test" : "accepted");
        if (inserted && n.test()) finish(route, n.id(), "ignored", "연결 확인용 알림");
        // 외부 구매 토큰 알림(16.20). 이미 받은 알림이어도 한다(앞서 알림만 적고 토큰을 못 적었을 수 있다). 적지 못하면 5xx로 답한다
        if (n.externalToken() != null) externalNotice(route, n);
        if (inserted && !n.test() && n.externalToken() == null) wake.run();
        return 200; // 이미 받은 알림에도 200(5xx를 주면 애플이 재시도를 처음부터 다시 한다)
    }

    /** 외부 구매 토큰 알림의 토큰을 적고 알림을 닫는다. 적어 두면 정기 처리가 보고한다. 여러 번 불러도 된다 */
    void externalNotice(String route, Notice n) {
        String note = svc.web == null ? "외부 구매 보고 꺼짐" : svc.web.apple.noticed(n.externalToken());
        finish(route, n.id(), note.isEmpty() ? "processed" : "ignored", note);
    }

    record Row(String route, String id, String kind, String targetId, String originalId, String orderId, String type) {}

    /** 아직 처리하지 못한 알림을 오래된 것부터 고른다. 실패한 것은 시도할수록 간격을 늘리고(1분, 2분, 4분 … 최대 약 17시간) 30일이 지나면 그만둔다 */
    List<Row> pending(int limit) {
        return ledger().jdbc.query("""
                SELECT route, notification_id, coalesce(target_kind,''), coalesce(target_id,''), coalesce(original_id,''), coalesce(order_id,''), kind
                FROM iap_notifications
                WHERE result IN ('received','failed') AND received_at > now() - interval '30 days'
                  AND (processed_at IS NULL OR processed_at < now() - interval '1 minute' * power(2, least(attempts, 10)))
                ORDER BY received_at LIMIT ?""",
                (rs, i) -> new Row(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4), rs.getString(5), rs.getString(6), rs.getString(7)), limit);
    }

    /** 받은 알림 하나를 처리하고 결과를 남긴다. 한 건의 예외가 다른 처리를 막지 않는다 */
    String[] process(Row n) {
        String[] r;
        try {
            r = processInner(n);
        } catch (RuntimeException e) {
            if (svc.rest.note(n.route(), e)) {
                // 스토어가 한도에 걸렸다. 이 알림의 실패가 아니니 결과도 시도 횟수도 남기지 않고 쉬기가 끝난 뒤 다시 한다
                return new String[] {"rested", "스토어 한도 초과로 쉬는 중"};
            }
            log.warn("iap notification failed: route={} id={} err={}", n.route(), n.id(), e.toString());
            r = new String[] {"failed", String.valueOf(e.getMessage())};
        }
        finish(n.route(), n.id(), r[0], r[1]);
        return r;
    }

    private String[] processInner(Row n) {
        IapStore store = svc.stores.get(n.route());
        IapWeb web = svc.web;
        if (store == null && web != null && web.pay != null && web.providers.containsKey(n.route())) return web.pay.processNotice(web.providers.get(n.route()), n);
        if (store == null) return new String[] {"failed", "그 경로의 스토어가 꺼져 있음"};
        if (n.targetId().isEmpty()) return new String[] {"ignored", "다시 물어볼 거래가 없는 알림"};
        Kind kind = n.kind().isEmpty() ? null : Kind.of(n.kind());
        List<String> notes = new ArrayList<>();
        // 구글의 환불·취소 알림: 인증을 통과한 구글의 알림이 곧 환불의 근거다. 조회 결과로 판단하지 않는다
        if (n.type().startsWith("voided/") && n.route().equals("google")) {
            List<String> keys = new ArrayList<>();
            for (String key : new String[] {n.targetId(), n.orderId()}) {
                if (key.isEmpty()) continue;
                keys.add(key);
                svc.sync.applyPurchaseState(n.route(), key, io.github.dj258255.iapkit.store.State.REVOKED, java.time.Instant.now());
            }
            if (kind != Kind.SUBSCRIPTION) {
                Integer known = ledger().named.queryForObject("SELECT count(*) FROM iap_purchases WHERE route=:route AND transaction_id IN (:keys)",
                        IapLedger.p().addValue("route", n.route()).addValue("keys", keys), Integer.class);
                if (known == null || known == 0) {
                    known = ledger().named.queryForObject("SELECT count(*) FROM iap_withdrawn_purchases WHERE route=:route AND transaction_id IN (:keys)",
                            IapLedger.p().addValue("route", n.route()).addValue("keys", keys), Integer.class);
                }
                if (known == null || known == 0) return new String[] {"failed", "원장에 아직 없는 거래의 환불(제출 전 환불). 제출되면 다음 재시도에서 회수"};
            }
            notes.add("환불 알림 반영");
            if (kind != Kind.SUBSCRIPTION || n.originalId().isEmpty()) return new String[] {"processed", String.join("; ", notes)};
            notes.add(svc.sync.syncSubscription(store, n.originalId()));
            return new String[] {"processed", String.join("; ", notes)};
        }
        if (kind == Kind.SUBSCRIPTION && !n.originalId().isEmpty()) notes.add(svc.sync.syncSubscription(store, n.originalId()));
        notes.add(svc.sync.syncPurchase(store, new Ref(kind, n.targetId())));
        return new String[] {"processed", String.join("; ", notes)};
    }

    /** 밀린 일의 숫자(Go판 iapBacklog). DB에서 세는 값에 서버가 들고 있는 값(설정 문제, 환불 상한, 거절한 알림 수)을 더한다 */
    Map<String, Object> backlog() {
        Map<String, Object> b = IapBacklog.now(ledger().jdbc);
        if (!svc.configProblems.isEmpty()) b.put("configProblems", svc.configProblems);
        b.put("refundDailyCap", svc.props.getRefundDailyCap());
        b.put("salesPaused", svc.props.isSalesPaused());
        Map<String, String> probes = svc.probeProblems;
        if (!probes.isEmpty()) b.put("notificationProbeProblems", new java.util.TreeMap<>(probes));
        if (!rejected.isEmpty()) b.put("rejectedNotificationsSinceStart", new java.util.TreeMap<>(rejected));
        return b;
    }
}
