package io.github.dj258255.iapkit;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.jdbc.core.JdbcTemplate;

/**
 * 보관 기간이 지난 결제 기록 지우기(Go판 retention.go, ADR-0003 L13).
 *
 * <p>지우는 것: 계정과의 연결이 끊긴 기록(회원 탈퇴로 user_id가 NULL) 가운데 5년이 지난 것.
 * 거래(결제한 지 5년, 환불된 거래는 환불한 지도 5년), 구독(끝난 지 5년, 지금 유효한 구독은 지우지 않는다), 고지(쓴 지 5년),
 * 스토어 알림 원문(받은 지 5년, 처리가 끝난 것. 계정 번호가 없어 계정이 살아 있어도 지운다).
 * <p>지우지 않는 것: 계정이 살아 있는 사람의 거래·구독·고지. 거래 줄이 곧 "산 것"의 근거라서 쓰는 동안은 둔다.
 * 한 번에 지우는 줄 수를 묶고(1000), 남으면 다음 날 이어서 지운다.
 */
class IapRetention {
    private static final Logger log = LoggerFactory.getLogger(IapRetention.class);
    static final int KEEP_YEARS = 5;
    static final int BATCH = 1000;
    private static final long EVERY_MS = 24L * 3600 * 1000;

    private final JdbcTemplate jdbc;
    private long lastMs; // 서버 한 대의 메모리. 서버를 다시 켜면 바로 한 번 돈다
    private IapEvents events; // 있으면 이벤트 보존 기간을 설정(iapkit.events.keep)에서 읽고 웹훅 포기 기록도 지운다
    private IapWebhooks webhooks;

    IapRetention(JdbcTemplate jdbc) { this.jdbc = jdbc; }

    IapRetention(JdbcTemplate jdbc, IapEvents events, IapWebhooks webhooks) {
        this.jdbc = jdbc;
        this.events = events;
        this.webhooks = webhooks;
    }

    /** 시험용: 오늘 이미 돌았다는 기록을 지운다 */
    synchronized void reset() { lastMs = 0; }

    /**
     * 탈퇴한 계정의 기록 분리 보관(마이그레이션 007). Go판 retention.go의 iapArchiveDetached와 같다.
     * 법정 기간 때문에 남기는 기록은 이용 중인 회원의 기록과 따로 저장해야 해서(개인정보 보호법 제21조 제3항),
     * 계정이 지워져 주인이 없어진(user_id NULL) 줄을 하루에 한 번 iap_withdrawn_* 테이블로 옮긴다.
     * 거래는 넣은 지 SETTLE_DAYS일 뒤(그 안에는 환불·확인 재시도가 그 줄을 쓴다), 구독은 끝난 뒤(결제가 이어지는 구독은 그대로), 고지는 바로.
     * 옮긴 줄을 보는 곳은 넷뿐이다: 제출(다시 내면 주지 않는다), 환불 알림, 월별 집계·영수증 번호 조회, 5년 뒤 삭제.
     */
    static final int SETTLE_DAYS = 5;
    static final String PURCHASE_COLS = "id, route, transaction_id, original_id, account_token, target, over_cap, refund_requested_at, refund_attempts, product_id, kind, env, state, purchased_at, revoked_at, confirmed_at, currency, price_milli, country, created_at, updated_at, order_id, offer_kind, service_period_start, service_period_end, refund_milli_percent";
    static final String SUBSCRIPTION_COLS = "id, route, original_id, product_id, plan_id, env, state, expires_at, grace_until, auto_renew, latest_transaction_id, created_at, updated_at, billing_retry, offer_kind, price_change, price_change_deadline, next_product_id";
    static final String NOTICE_COLS = "id, kind, template, template_version, params, env, dedupe_key, created_at, read_at";

    /** 한 번에 옮긴 줄 수 */
    record Archived(int purchases, int subscriptions, int notices) {}

    /** 한 문장이 지우고 넣는다. 중간에 끊겨도 줄이 사라지지 않는다 */
    Archived archive() {
        StringBuilder set = new StringBuilder();
        for (String c : SUBSCRIPTION_COLS.split(", ")) set.append(c).append("=EXCLUDED.").append(c).append(", ");
        int s = jdbc.update("WITH moved AS (DELETE FROM iap_subscriptions WHERE id IN (SELECT id FROM iap_subscriptions"
                + " WHERE user_id IS NULL AND state <> 'paid' AND coalesce(grace_until, expires_at) < now() - make_interval(days => ?)"
                + " ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED) RETURNING " + SUBSCRIPTION_COLS + ")"
                + " INSERT INTO iap_withdrawn_subscriptions (" + SUBSCRIPTION_COLS + ") SELECT " + SUBSCRIPTION_COLS + " FROM moved"
                + " ON CONFLICT (route, original_id) DO UPDATE SET " + set + "archived_at=now()", SETTLE_DAYS, BATCH);
        int p = jdbc.update("WITH moved AS (DELETE FROM iap_purchases WHERE id IN (SELECT id FROM iap_purchases"
                + " WHERE user_id IS NULL AND created_at < now() - make_interval(days => ?)"
                // 환불을 아직 못 보낸 넘게 산 거래는 옮기지 않는다(옮기면 대조와 통계에서 사라진다)
                + " AND NOT (over_cap AND state='paid' AND refund_requested_at IS NULL)"
                + " ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED) RETURNING " + PURCHASE_COLS + ")"
                + " INSERT INTO iap_withdrawn_purchases (" + PURCHASE_COLS + ") SELECT " + PURCHASE_COLS + " FROM moved ON CONFLICT DO NOTHING", SETTLE_DAYS, BATCH);
        int n = jdbc.update("WITH moved AS (DELETE FROM iap_notices WHERE id IN (SELECT id FROM iap_notices"
                + " WHERE user_id IS NULL ORDER BY id LIMIT ? FOR UPDATE SKIP LOCKED) RETURNING " + NOTICE_COLS + ")"
                + " INSERT INTO iap_withdrawn_notices (" + NOTICE_COLS + ") SELECT " + NOTICE_COLS + " FROM moved ON CONFLICT DO NOTHING", BATCH);
        if (p + s + n > 0) log.info("iap archive: purchases={} subscriptions={} notices={} (detached from accounts, moved to iap_withdrawn_*)", p, s, n);
        return new Archived(p, s, n);
    }

    /** 한 번에 지운 줄 수 */
    record Purged(int purchases, int subscriptions, int notices, int notifications) {
        int total() { return purchases + subscriptions + notices + notifications; }
    }

    /** 하루에 한 번만 실제로 돈다(force면 바로). 아직이면 0 */
    Purged purge(boolean force) {
        synchronized (this) {
            long now = System.currentTimeMillis();
            if (!force && lastMs != 0 && now - lastMs < EVERY_MS) return new Purged(0, 0, 0, 0);
            lastMs = now;
        }
        archive(); // 먼저 옮기고 지운다
        jdbc.update("DELETE FROM iap_rate WHERE window_start < now() - interval '1 day'"); // 제출 횟수: 하루 넘게 안 쓴 줄
        int p = jdbc.update("""
                DELETE FROM iap_purchases WHERE id IN (SELECT id FROM iap_purchases
                    WHERE user_id IS NULL AND purchased_at < now() - make_interval(years => ?)
                      AND (revoked_at IS NULL OR revoked_at < now() - make_interval(years => ?))
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, KEEP_YEARS, BATCH);
        int s = jdbc.update("""
                DELETE FROM iap_subscriptions WHERE id IN (SELECT id FROM iap_subscriptions
                    WHERE user_id IS NULL AND state <> 'paid' AND expires_at < now() - make_interval(years => ?)
                      AND updated_at < now() - make_interval(years => ?)
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, KEEP_YEARS, BATCH);
        int n = jdbc.update("""
                DELETE FROM iap_notices WHERE id IN (SELECT id FROM iap_notices
                    WHERE user_id IS NULL AND created_at < now() - make_interval(years => ?)
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, BATCH);
        p += jdbc.update("""
                DELETE FROM iap_withdrawn_purchases WHERE id IN (SELECT id FROM iap_withdrawn_purchases
                    WHERE purchased_at < now() - make_interval(years => ?)
                      AND (revoked_at IS NULL OR revoked_at < now() - make_interval(years => ?))
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, KEEP_YEARS, BATCH);
        s += jdbc.update("""
                DELETE FROM iap_withdrawn_subscriptions WHERE id IN (SELECT id FROM iap_withdrawn_subscriptions
                    WHERE expires_at < now() - make_interval(years => ?) AND updated_at < now() - make_interval(years => ?)
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, KEEP_YEARS, BATCH);
        n += jdbc.update("""
                DELETE FROM iap_withdrawn_notices WHERE id IN (SELECT id FROM iap_withdrawn_notices
                    WHERE created_at < now() - make_interval(years => ?)
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, BATCH);
        int f = jdbc.update("""
                DELETE FROM iap_notifications WHERE id IN (SELECT id FROM iap_notifications
                    WHERE received_at < now() - make_interval(years => ?) AND result <> 'received'
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, BATCH);
        // 구독 기간 연장 기록(008): Go판과 같이 5년 뒤 지운다
        int x = jdbc.update("""
                DELETE FROM iap_extensions WHERE id IN (SELECT id FROM iap_extensions
                    WHERE created_at < now() - make_interval(years => ?)
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, BATCH);
        if (x > 0) log.info("iap purge: extensions={} (older than {} years)", x, KEEP_YEARS);
        // 권한 변경 이벤트(015): 기록 보존이 아니라 전달용이라 설정한 기간만 둔다(iapkit.events.keep, 기본 30일, Go판의 EventKeep과 같다)
        long ev = 0;
        if (events != null) {
            ev = events.purge();
            if (webhooks != null) webhooks.purgeFailed(); // 포기 기록은 90일
        } else {
            boolean on = Boolean.TRUE.equals(jdbc.queryForObject("SELECT to_regclass('iap_events') IS NOT NULL", Boolean.class)); // 이벤트 모듈(spec.md 6.1)
            for (int i = 0; on && i < 100; i++) {
                Integer k = jdbc.queryForObject("SELECT iap_events_purge(interval '30 days', ?)", Integer.class, BATCH);
                ev += k == null ? 0 : k;
                if (k == null || k < BATCH) break;
            }
        }
        if (ev > 0) log.info("iap purge: events={} (older than the keep period)", ev);
        Purged out = new Purged(p, s, n, f);
        if (out.total() > 0) {
            // 번호는 남기지 않는다. 몇 줄을 지웠는지만 적는다
            log.info("iap purge: purchases={} subscriptions={} notices={} notifications={} (older than {} years, detached from accounts)", p, s, n, f, KEEP_YEARS);
        }
        return out;
    }
}
