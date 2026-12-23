package io.github.dj258255.iapkit;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.springframework.jdbc.core.JdbcTemplate;

/**
 * 밀린 일의 숫자와 경보(Go판 history.go의 iapBacklog, iapAlerts). 계속 크면 알림이 안 오거나 스토어 조회가 실패하고 있다는 신호다.
 * 키 이름은 Go판 /admin/iap/stats의 JSON과 같다.
 */
final class IapBacklog {
    /** 확인 못 한 구글 구매는 3일(72시간)이 지나면 구글이 환불하므로 하루를 남기고 알린다 */
    static final long ALERT_UNCONFIRMED_SECS = 48 * 3600;
    /** 처리하지 않은 알림은 대조가 1분마다 처리하고 한도에 걸려도 1시간이면 풀리므로 2시간이면 막힌 것이다 */
    static final long ALERT_STUCK_SECS = 2 * 3600;

    private IapBacklog() {}

    /** DB에서 세는 값. 운영 환경만 센 것은 이름 뒤에 설명이 붙어 있다 */
    static Map<String, Object> now(JdbcTemplate jdbc) {
        Map<String, Object> row = jdbc.queryForMap("""
                SELECT
                  (SELECT count(*) FROM iap_notifications WHERE result='received')::int AS "pendingNotifications",
                  (SELECT count(*) FROM iap_notifications WHERE result='failed' AND received_at > now() - interval '30 days')::int AS "failedNotifications",
                  (SELECT count(*) FROM iap_purchases WHERE confirmed_at IS NULL AND state='paid' AND NOT (kind='product' AND target IS NULL))::int AS "unconfirmedPurchases",
                  coalesce((SELECT extract(epoch FROM now() - min(received_at)) FROM iap_notifications
                    WHERE result IN ('received','failed') AND received_at > now() - interval '30 days'), 0)::bigint AS "oldestPendingSeconds",
                  (SELECT count(*) FROM iap_subscriptions WHERE state='paid' AND env='production' AND coalesce(grace_until, expires_at) > now())::int AS "activeSubscriptions",
                  (SELECT count(*) FROM iap_purchases WHERE state='revoked' AND revoked_at > now() - interval '30 days')::int AS "revokedPurchases30Days",
                  (SELECT count(*) FROM iap_purchases WHERE over_cap AND state='paid' AND env='production' AND refund_requested_at IS NULL)::int AS "overCap",
                  (SELECT count(*) FROM iap_purchases WHERE over_cap AND env='production' AND refund_requested_at IS NOT NULL)::int AS "overCapRefunded",
                  (SELECT count(*) FROM iap_purchases WHERE over_cap AND state='paid' AND env='production' AND route='apple')::int AS "overCapApple",
                  (SELECT count(*) FROM iap_purchases WHERE kind='product' AND state='paid' AND env='production' AND target IS NULL AND refund_requested_at IS NULL)::int AS "noTarget",
                  coalesce((SELECT extract(epoch FROM now() - min(purchased_at)) FROM iap_purchases
                    WHERE route='google' AND confirmed_at IS NULL AND state='paid' AND NOT (kind='product' AND target IS NULL)), 0)::bigint AS "oldestUnconfirmedSeconds",
                  (SELECT count(*) FROM iap_purchases WHERE env='sandbox' AND purchased_at > now() - interval '30 days')::int AS "sandboxPurchases30Days",
                  (SELECT count(*) FROM iap_subscriptions s WHERE s.state='paid' AND s.env='production' AND coalesce(s.grace_until, s.expires_at) > now()
                    AND NOT EXISTS(SELECT 1 FROM iap_plans pl WHERE pl.route=s.route AND pl.product_id=s.product_id AND pl.plan_id=s.plan_id))::int AS "noPlan",
                  (SELECT count(*) FROM iap_subscriptions WHERE state='paid' AND env='production' AND coalesce(grace_until, expires_at) > now()
                    AND auto_renew AND price_change='pending')::int AS "priceIncreasePending",
                  (SELECT count(*) FROM iap_subscriptions WHERE env='production' AND billing_retry AND state='inactive')::int AS "billingRetrySubscriptions",
                  (SELECT count(*) FROM iap_purchases WHERE kind='product' AND state='paid' AND env='production' AND refund_requested_at IS NULL
                    AND refund_attempts >= 20 AND (over_cap OR target IS NULL OR user_id IS NULL))::int AS "refundsGaveUp",
                  (SELECT count(*) FROM iap_notifications n WHERE n.result='failed' AND n.received_at <= now() - interval '8 days' AND n.received_at > now() - interval '30 days'
                    AND NOT (n.kind LIKE 'voided/%' AND NOT EXISTS(SELECT 1 FROM iap_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id))
                      AND NOT EXISTS(SELECT 1 FROM iap_withdrawn_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id))))::int AS "notificationsGaveUp30Days",
                  coalesce((SELECT extract(epoch FROM now() - min(received_at)) FROM iap_notifications WHERE result='received'), 0)::bigint AS "oldestUnprocessedSeconds",
                  (SELECT count(*) FROM iap_notifications n WHERE n.result='failed' AND n.received_at <= now() - interval '30 days' AND n.received_at > now() - interval '90 days'
                    AND NOT (n.kind LIKE 'voided/%' AND NOT EXISTS(SELECT 1 FROM iap_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id))
                      AND NOT EXISTS(SELECT 1 FROM iap_withdrawn_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id))))::int AS "notificationsAbandoned90Days",
                  (SELECT count(*) FROM iap_purchases WHERE refund_requested_at > now() - interval '24 hours')::int AS "refundsRequested24Hours",
                  coalesce((SELECT string_agg(e.route, ',' ORDER BY e.route) FROM (
                        SELECT route, min(expires_at) AS ended FROM iap_subscriptions
                        WHERE env='production' AND expires_at < now() - interval '1 day' AND expires_at > now() - interval '8 days' GROUP BY route) e
                    WHERE NOT EXISTS(SELECT 1 FROM iap_notifications n WHERE n.route=e.route AND n.received_at > e.ended - interval '1 day')), '') AS "silent"
                """);
        Map<String, Object> out = new LinkedHashMap<>(row);
        String silent = (String) out.remove("silent");
        List<String> routes = silent == null || silent.isEmpty() ? List.of() : Arrays.asList(silent.split(","));
        if (!routes.isEmpty()) out.put("silentRoutes", routes);
        return out;
    }

    private static long num(Map<String, Object> b, String k) {
        Object v = b.get(k);
        return v instanceof Number n ? n.longValue() : 0;
    }

    /** 사람이 봐야 하는 밀린 일. 없으면 빈 목록이다. 로그 기반 경보를 "iap alert:" 문자열에 걸면 된다 */
    @SuppressWarnings("unchecked")
    static List<IapAlertEvent> alerts(Map<String, Object> b) {
        List<IapAlertEvent> out = new ArrayList<>();
        if (num(b, "oldestUnconfirmedSeconds") > ALERT_UNCONFIRMED_SECS) {
            out.add(new IapAlertEvent("unconfirmed", "google purchase unconfirmed for " + num(b, "oldestUnconfirmedSeconds") / 3600 + "h (auto refund at 72h)"));
        }
        if (num(b, "refundsGaveUp") > 0) out.add(new IapAlertEvent("refunds", num(b, "refundsGaveUp") + " refunds gave up (refund manually)"));
        if (num(b, "notificationsGaveUp30Days") > 0) {
            out.add(new IapAlertEvent("notices", num(b, "notificationsGaveUp30Days") + " notifications failing for over 8 days (fix the cause before day 30)"));
        }
        if (num(b, "notificationsAbandoned90Days") > 0) {
            out.add(new IapAlertEvent("abandoned", num(b, "notificationsAbandoned90Days") + " notifications abandoned after 30 days (check those purchases by hand)"));
        }
        long cap = num(b, "refundDailyCap");
        if (cap > 0 && num(b, "refundsRequested24Hours") >= cap) {
            out.add(new IapAlertEvent("refund cap", num(b, "refundsRequested24Hours") + " refunds requested in 24h, daily cap " + cap
                    + " reached: automatic refunds paused (look for a bug before raising iapkit.refund-daily-cap)"));
        }
        Object probes = b.get("notificationProbeProblems");
        if (probes instanceof Map<?, ?> m) {
            m.forEach((r, why) -> out.add(new IapAlertEvent("probe:" + r,
                    r + " test notification did not reach this server: " + why + " (check the notification URL in the store console)")));
        }
        Object silent = b.get("silentRoutes");
        if (silent instanceof List<?> l) {
            for (Object r : l) out.add(new IapAlertEvent("silent:" + r, "no " + r + " notifications since a subscription ended over a day ago (check the notification URL and its auth)"));
        }
        Object problems = b.get("configProblems");
        if (problems instanceof List<?> l) {
            for (Object p : l) out.add(new IapAlertEvent("config:" + p, String.valueOf(p)));
        }
        if (num(b, "oldestUnprocessedSeconds") > ALERT_STUCK_SECS) {
            out.add(new IapAlertEvent("stuck", "notification unprocessed for " + num(b, "oldestUnprocessedSeconds") / 3600 + "h (sweep stuck?)"));
        }
        return out;
    }
}
