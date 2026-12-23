package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.IapExtender;
import io.github.dj258255.iapkit.store.IapStore;
import java.sql.Timestamp;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 구독 기간 무료 연장(서비스 장애 보상. Go판 extend.go). POST /admin/iap/extend?request=이름&amp;days=N[&amp;user=번호][&amp;dry=1]
 * <p>
 * 지금 유효한 구독의 기간을 스토어에서 N일 늘린다(애플: 갱신일 연장, 구글: 다음 결제일 미루기. {@link IapExtender}).
 * 권한 판정은 바꾸지 않는다. 스토어가 만료일을 늘리면 그 답으로 구독 줄을 맞출 뿐이다({@link IapSync#syncSubscription}).
 * <ul>
 *   <li>request: 보상 1건의 이름(예: outage-2027-01-15). 같은 이름으로 다시 불러도 끝난 구독은 건너뛴다.
 *       스토어 연장은 되돌릴 수 없고 구글은 두 번 보내면 두 번 늘어나서, 구독마다 iap_extensions에 한 줄을 먼저 쓰고 부른다</li>
 *   <li>days: 1~90. 애플은 한 사람에게 365일 동안 2번까지만 된다</li>
 *   <li>user: 한 사용자만. 없으면 지금 유효한 구독 전부(주인 없는 구독은 뺀다)</li>
 *   <li>dry=1: 스토어를 부르지 않고 대상 수만 센다</li>
 *   <li>한 번에 {@link #BATCH}건만 한다. 응답의 remaining이 0이 될 때까지 같은 요청을 다시 부른다</li>
 *   <li>대상은 "부르는 시점에 유효한 구독"이다. 장애가 끝난 뒤 가입한 사람이 섞이지 않게 장애 직후에 실행한다</li>
 *   <li>샌드박스 구독은 샌드박스 지급을 켠 서버(allow-sandbox)에서만 대상이다</li>
 * </ul>
 * 응답: {"request", "days", "targets": 이번에 본 구독 수, "extended", "already": 전에 끝난 것, "failed", "remaining"}.
 * 실패한 구독의 사유는 iap_extensions.error와 서버 로그에 남는다(무료 체험 중·결제 재시도 중인 구독은 애플이 거절한다). 5번 실패한 구독은 더 시도하지 않는다.
 */
class IapExtend {
    private static final Logger log = LoggerFactory.getLogger(IapExtend.class);
    static final int BATCH = 50;
    static final int MAX_ATTEMPTS = 5;
    static final int REQUEST_MAX = 64;
    static final String DONE = "extended";
    static final String ALREADY = "already";

    private final IapService svc;

    IapExtend(IapService svc) { this.svc = svc; }

    private record Target(String route, String original, Instant expires) {}

    /** 요청을 처리해 응답 본문을 만든다. 잘못된 입력은 400, 연장할 수 있는 스토어가 없으면 409 */
    Map<String, Object> run(String request, String daysRaw, String userRaw, boolean dry) {
        int days;
        try {
            days = Integer.parseInt(daysRaw == null ? "" : daysRaw);
        } catch (NumberFormatException e) {
            throw svc.bad();
        }
        if (days < 1 || days > IapExtender.MAX_DAYS || request == null || request.isEmpty() || request.length() > REQUEST_MAX || !IapAdminController.validOrder(request)) throw svc.bad();
        // 연장할 수 있는 스토어만
        List<String> routes = new ArrayList<>();
        for (Map.Entry<String, IapStore> e : svc.stores.entrySet()) {
            if (e.getValue() instanceof IapExtender) routes.add(e.getKey());
        }
        if (routes.isEmpty()) throw svc.keyed(409, "iap_store_off", "iap_store_off");
        List<Object> args = new ArrayList<>();
        args.add(request);
        args.add(svc.props.isAllowSandbox());
        args.addAll(routes);
        args.add(MAX_ATTEMPTS);
        StringBuilder where = new StringBuilder("""
                FROM iap_subscriptions s
                LEFT JOIN iap_extensions e ON e.request_id=? AND e.route=s.route AND e.original_id=s.original_id
                WHERE s.state='paid' AND coalesce(s.grace_until, s.expires_at) > now() AND s.user_id IS NOT NULL
                  AND (s.env='production' OR ?) AND s.route IN (""");
        where.append(String.join(",", routes.stream().map(r -> "?").toList()));
        where.append(") AND e.done_at IS NULL AND coalesce(e.attempts, 0) < ?");
        if (userRaw != null && !userRaw.isEmpty()) {
            Object user = svc.ledger.usersConfig().parseUser(userRaw);
            if (user == null) throw svc.bad();
            where.append(" AND s.user_id=?");
            args.add(user);
        }
        String from = where.toString();
        Object[] a = args.toArray();
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("request", request);
        out.put("days", days);
        if (dry) {
            out.put("targets", count(from, a));
            out.put("dry", true);
            return out;
        }
        List<Target> targets = svc.ledger.jdbc.query("SELECT s.route, s.original_id, s.expires_at " + from + " ORDER BY s.id LIMIT " + BATCH,
                (rs, i) -> new Target(rs.getString(1), rs.getString(2), rs.getTimestamp(3).toInstant()), a);
        int extended = 0, already = 0, failed = 0;
        for (Target t : targets) {
            try {
                String res = extendOne(request, t.route(), t.original(), days, t.expires());
                if (ALREADY.equals(res)) already++;
                else extended++;
            } catch (RuntimeException e) {
                failed++;
                svc.rest.note(t.route(), e);
                log.warn("iap extend failed: request={} route={} original={} err={}", request, t.route(), shortKey(t.original()), e.toString());
            }
        }
        int remaining = count(from, a);
        log.info("iap admin extend: request={} days={} targets={} extended={} already={} failed={} remaining={}", request, days, targets.size(), extended, already, failed, remaining);
        out.put("targets", targets.size());
        out.put("extended", extended);
        out.put("already", already);
        out.put("failed", failed);
        out.put("remaining", remaining);
        return out;
    }

    private int count(String from, Object[] args) {
        Integer n = svc.ledger.jdbc.queryForObject("SELECT count(*) " + from, Integer.class, args);
        return n == null ? 0 : n;
    }

    static String shortKey(String key) { return key.length() > 8 ? key.substring(0, 8) + "…" : key; }

    private record Row(long id, Instant before, int attempts, int days, boolean done) {}

    /**
     * 구독 1건을 한 번만 늘린다.
     * <ol>
     *   <li>기록 줄을 먼저 쓴다(요청 전 만료일과 함께). 이미 끝난 줄이면 아무것도 하지 않는다</li>
     *   <li>전에 시도한 적이 있으면 스토어에 만료일을 다시 묻는다. 요청 전 만료일보다 days일 가까이 늘어 있으면
     *       스토어는 이미 처리한 것이다(응답만 못 받음). 부르지 않고 끝난 것으로 적는다</li>
     *   <li>시도 횟수를 올리고 스토어를 부른다. 성공하면 구독 줄을 스토어의 답으로 맞추고 끝났다고 적는다</li>
     * </ol>
     */
    String extendOne(String request, String route, String originalId, int days, Instant expires) {
        IapStore store = svc.stores.get(route);
        if (store == null) throw new IllegalStateException("스토어가 꺼져 있음");
        if (!(store instanceof IapExtender ext)) throw new IllegalStateException("연장할 수 없는 스토어");
        var jdbc = svc.ledger.jdbc;
        jdbc.update("""
                INSERT INTO iap_extensions (request_id, route, original_id, days, expires_before) VALUES (?,?,?,?,?)
                ON CONFLICT (request_id, route, original_id) DO NOTHING""", request, route, originalId, days, Timestamp.from(expires));
        Row row = jdbc.queryForObject("SELECT id, expires_before, attempts, days, done_at FROM iap_extensions WHERE request_id=? AND route=? AND original_id=?",
                (rs, i) -> new Row(rs.getLong(1), rs.getTimestamp(2).toInstant(), rs.getInt(3), rs.getInt(4), rs.getTimestamp(5) != null), request, route, originalId);
        if (row.done()) return ALREADY;
        if (row.days() != days) throw new IllegalStateException("같은 요청 이름으로 다른 날수(" + row.days() + "일로 시작한 요청)");
        Instant want = row.before().plus(Duration.ofDays(days)).minus(Duration.ofHours(1));
        if (row.attempts() > 0) {
            try {
                svc.sync.syncSubscription(store, originalId);
            } catch (RuntimeException e) {
                throw new IllegalStateException("다시 묻기: " + e.getMessage(), e);
            }
            List<Timestamp> now = jdbc.queryForList("SELECT expires_at FROM iap_subscriptions WHERE route=? AND original_id=?", Timestamp.class, route, originalId);
            if (!now.isEmpty() && !now.get(0).toInstant().isBefore(want)) return finish(row.id());
        }
        // 스토어가 한도를 알려 쉬는 중이면 부르지 않는다. 그 건의 잘못이 아니라서 시도 횟수를 쓰지 않는다
        if (svc.rest.resting(route)) {
            throw io.github.dj258255.iapkit.store.StoreException.rateLimited("iap extend: " + route + " resting", svc.rest.restingUntil(route), null);
        }
        jdbc.update("UPDATE iap_extensions SET attempts=attempts+1 WHERE id=?", row.id());
        try {
            svc.calls.detached("extend", () -> ext.extend(originalId, days, request + "-" + row.id()));
        } catch (RuntimeException e) {
            try {
                IapStoreCalls.uninterrupted(() -> jdbc.update("UPDATE iap_extensions SET error=? WHERE id=?", String.valueOf(e.getMessage()), row.id()));
            } catch (RuntimeException ee) {
                log.warn("iap extend: error not recorded: {}", ee.toString());
            }
            throw e;
        }
        // 스토어는 늘렸다. 구독 줄을 맞추지 못해도 끝난 것으로 적는다(알림과 정기 대조가 맞춘다). 다시 부르면 두 번 늘어난다
        IapStoreCalls.uninterrupted(() -> {
            try {
                svc.sync.syncSubscription(store, originalId);
            } catch (RuntimeException e) {
                log.warn("iap extend: resync failed (store extended): route={} err={}", route, e.toString());
            }
            finish(row.id());
        });
        return DONE;
    }

    private String finish(long id) {
        svc.ledger.jdbc.update("""
                UPDATE iap_extensions e SET done_at=now(), error=NULL,
                    expires_after=(SELECT expires_at FROM iap_subscriptions WHERE route=e.route AND original_id=e.original_id)
                WHERE e.id=?""", id);
        return DONE;
    }
}
