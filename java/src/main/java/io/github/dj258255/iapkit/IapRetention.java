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

    IapRetention(JdbcTemplate jdbc) { this.jdbc = jdbc; }

    /** 시험용: 오늘 이미 돌았다는 기록을 지운다 */
    synchronized void reset() { lastMs = 0; }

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
        int f = jdbc.update("""
                DELETE FROM iap_notifications WHERE id IN (SELECT id FROM iap_notifications
                    WHERE received_at < now() - make_interval(years => ?) AND result <> 'received'
                    ORDER BY id LIMIT ?)""", KEEP_YEARS, BATCH);
        Purged out = new Purged(p, s, n, f);
        if (out.total() > 0) {
            // 번호는 남기지 않는다. 몇 줄을 지웠는지만 적는다
            log.info("iap purge: purchases={} subscriptions={} notices={} notifications={} (older than {} years, detached from accounts)", p, s, n, f, KEEP_YEARS);
        }
        return out;
    }
}
