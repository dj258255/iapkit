package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;
import java.time.OffsetDateTime;
import java.time.ZoneId;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.regex.Pattern;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RestController;

/**
 * 운영 화면용 조회 경로(Go판 admin_ledger.go). 읽기만 한다. 지급 판정과 원장은 건드리지 않는다.
 * <ul>
 *   <li>GET /admin/iap/purchases: 전체 거래 장부(조건, 다음 쪽, 조건 전체의 건수와 통화별 합계)</li>
 *   <li>GET /admin/iap/daily: 날짜별 구매·환불 수와 소비자가 합계</li>
 *   <li>GET /admin/iap/subscriptions: 구독 현황과 구독 목록</li>
 *   <li>GET /admin/iap/notifications: 받은 스토어 알림 목록</li>
 * </ul>
 * 구매 토큰, 거래 ID, 알림 원문, 오류 문구는 내보내지 않는다. 줄은 번호(id)로 가리킨다.
 */
@RestController
public class IapAdminListsController {
    static final int PAGE = 100, PAGE_MAX = 500;
    private static final Pattern RFC3339 = Pattern.compile("^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}(\\.\\d+)?(Z|[+-]\\d{2}:\\d{2})$");
    /** 탈퇴로 옮긴 보관분까지 더한 거래(그날의 매출이다) */
    private static final String ALL_PURCHASES = "(SELECT kind, currency, env, price_milli, purchased_at, revoked_at FROM iap_purchases "
            + "UNION ALL SELECT kind, currency, env, price_milli, purchased_at, revoked_at FROM iap_withdrawn_purchases) all_purchases";
    /** 지금 권한이 있는 구독(유예 중 포함) */
    private static final String ACTIVE = "state = 'paid' AND coalesce(grace_until, expires_at) > now()";

    private final IapService svc;
    private final IapAdminCheck admin;

    IapAdminListsController(IapService svc, IapAdminCheck admin) {
        this.svc = svc;
        this.admin = admin;
    }

    private void require(HttpServletRequest req) {
        if (!IapAdminGate.allowed(admin, req)) throw svc.keyed(404, "not_found", "not_found");
    }

    private static ResponseEntity<Object> ok(Object body) { return ResponseEntity.ok().contentType(MediaType.APPLICATION_JSON).body(body); }

    private List<Map<String, Object>> rows(String sql, List<Object> args) { return IapAdminController.rows(svc.ledger.jdbc, sql, args.toArray()); }

    private static String q(HttpServletRequest req, String name) {
        String v = req.getParameter(name);
        return v == null ? "" : v;
    }

    /** 쿼리 조건. 값은 모두 자리 표시(?)로 넘긴다 */
    private final class Filter {
        final List<String> where = new ArrayList<>();
        final List<Object> args = new ArrayList<>();

        Filter add(String cond, Object v) {
            where.add(cond);
            args.add(v);
            return this;
        }

        String sql() { return where.isEmpty() ? "true" : String.join(" AND ", where); }

        /** 없으면 운영 거래만, all이면 둘 다 */
        String env(HttpServletRequest req) {
            String env = q(req, "env");
            if (env.isEmpty()) env = "production";
            if (env.equals("all")) return env;
            if (!env.equals("production") && !env.equals("sandbox")) throw svc.bad();
            add("env = ?", env);
            return env;
        }

        /** 정해진 값 중 하나일 때만 조건을 붙인다. 빈 값은 조건 없음 */
        Filter oneOf(HttpServletRequest req, String name, String... allowed) {
            String v = q(req, name);
            if (v.isEmpty()) return this;
            if (!List.of(allowed).contains(v)) throw svc.bad();
            return add(name + " = ?", v);
        }

        /** from(이상)과 to(미만). 둘 다 없어도 된다(전체 기간) */
        Filter range(HttpServletRequest req, String col) {
            if (!q(req, "from").isEmpty()) add(col + " >= ?", time(q(req, "from")));
            if (!q(req, "to").isEmpty()) add(col + " < ?", time(q(req, "to")));
            return this;
        }

        Filter before(HttpServletRequest req) {
            String v = q(req, "before");
            if (v.isEmpty()) return this;
            long id = number(v);
            if (id <= 0) throw svc.bad();
            return add("id < ?", id);
        }
    }

    private OffsetDateTime time(String v) {
        if (!RFC3339.matcher(v).matches()) throw svc.bad();
        try {
            return OffsetDateTime.parse(v);
        } catch (DateTimeParseException e) {
            throw svc.bad();
        }
    }

    private long number(String v) {
        try {
            return Long.parseLong(v);
        } catch (NumberFormatException e) {
            throw svc.bad();
        }
    }

    private int limit(HttpServletRequest req) {
        String v = q(req, "limit");
        if (v.isEmpty()) return PAGE;
        long n = number(v);
        if (n < 1 || n > PAGE_MAX) throw svc.bad();
        return (int) n;
    }

    private static List<Object> with(List<Object> args, Object last) {
        List<Object> out = new ArrayList<>(args);
        out.add(last);
        return out;
    }

    /**
     * 전체 거래 장부. 조건: env(production 기본 | sandbox | all), route, state, kind, product, from·to(산 때),
     * issue(unconfirmed | over_cap | no_price | refund_wait), archived(1이면 탈퇴 보관분도). 산 때가 늦은 순.
     * 응답의 next를 beforeAt·beforeId로 다시 주면 다음 쪽이다. 금액은 소비자 가격의 합이고 수수료를 빼기 전이다
     */
    @GetMapping("/admin/iap/purchases")
    ResponseEntity<Object> purchases(HttpServletRequest req) {
        require(req);
        Filter f = new Filter();
        f.env(req);
        f.oneOf(req, "route", "apple", "google").oneOf(req, "state", "paid", "revoked").oneOf(req, "kind", "subscription", "product").range(req, "purchased_at");
        String product = q(req, "product");
        if (!product.isEmpty()) {
            if (product.length() > 200 || !IapAdminController.validOrder(product)) throw svc.bad();
            f.add("product_id = ?", product);
        }
        switch (q(req, "issue")) {
            case "" -> { }
            case "unconfirmed" -> f.where.add("confirmed_at IS NULL AND state = 'paid'");
            case "over_cap" -> f.where.add("over_cap");
            case "no_price" -> f.where.add("price_milli IS NULL");
            case "refund_wait" -> f.where.add("over_cap AND state = 'paid' AND refund_requested_at IS NULL");
            default -> throw svc.bad();
        }
        int limit = limit(req);
        String cols = "id, route, product_id, kind, env, state, over_cap, offer_kind, currency, price_milli, country, "
                + "purchased_at, revoked_at, refund_milli_percent, confirmed_at, refund_requested_at, refund_attempts";
        String src = "(SELECT " + cols + ", user_id AS uid, false AS archived FROM iap_purchases" + switch (q(req, "archived")) {
            case "" -> ") p";
            case "1" -> " UNION ALL SELECT " + cols + ", NULL, true FROM iap_withdrawn_purchases) p";
            default -> throw svc.bad();
        };
        String beforeAt = q(req, "beforeAt");
        OffsetDateTime at = beforeAt.isEmpty() ? null : time(beforeAt);
        long beforeId = at == null ? 0 : number(q(req, "beforeId"));
        // 합계는 쪽과 관계없이 조건 전체를 센다
        List<Map<String, Object>> sums = rows("SELECT currency, count(*) AS count, count(*) FILTER (WHERE state = 'revoked') AS refunded, "
                + "coalesce(sum(price_milli), 0)::bigint AS consumer_total_milli FROM " + src + " WHERE " + f.sql() + " GROUP BY 1 ORDER BY 2 DESC", f.args);
        long total = 0;
        for (Map<String, Object> r : sums) total += ((Number) r.get("count")).longValue();
        if (at != null) {
            f.add("(purchased_at, id) < (?, ?)", at);
            f.args.add(beforeId);
        }
        List<Map<String, Object>> items = rows("""
                SELECT id, uid AS "userId", archived, route, product_id AS "productId", kind, env, state,
                  over_cap AS "overCap", offer_kind AS "offerKind", currency, price_milli AS "priceMilli", country,
                  purchased_at AS "purchasedAt", revoked_at AS "revokedAt", refund_milli_percent AS "refundMilliPercent", confirmed_at AS "confirmedAt",
                  refund_requested_at AS "refundRequestedAt", refund_attempts AS "refundAttempts",
                  to_char(purchased_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS cursor_at
                FROM\s""" + src + " WHERE " + f.sql() + " ORDER BY purchased_at DESC, id DESC LIMIT ?", with(f.args, limit + 1));
        Map<String, Object> next = null;
        if (items.size() > limit) {
            items = new ArrayList<>(items.subList(0, limit));
            Map<String, Object> last = items.get(limit - 1);
            // 줄의 시각은 초까지만 낸다. 쪽은 저장된 값 그대로(마이크로초) 끊어야 같은 초의 거래가 빠지거나 두 번 나오지 않는다
            next = new LinkedHashMap<>();
            next.put("at", last.get("cursor_at"));
            next.put("id", last.get("id"));
        }
        for (Map<String, Object> r : items) r.remove("cursor_at");
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("items", items);
        out.put("next", next);
        out.put("total", total);
        out.put("sums", sums);
        return ok(out);
    }

    /**
     * 날짜별 구매·환불. from·to가 없으면 전체 기간이다. 날짜는 tz(IANA 이름, 기본 UTC)로 끊는다.
     * bought는 그날 산 거래(통화별), refunded는 그날 환불된 거래다(산 날과 다를 수 있다). 거래가 없는 날은 줄이 없다
     */
    @GetMapping("/admin/iap/daily")
    ResponseEntity<Object> daily(HttpServletRequest req) {
        require(req);
        String tz = q(req, "tz").isEmpty() ? "UTC" : q(req, "tz");
        // "+09:00" 같은 값은 받지 않는다. PostgreSQL은 부호를 거꾸로 읽는다
        if (!ZoneId.getAvailableZoneIds().contains(tz)) throw svc.bad();
        Filter bought = new Filter(), refunded = new Filter();
        bought.args.add(tz);
        refunded.args.add(tz);
        String env = bought.env(req);
        bought.range(req, "purchased_at");
        refunded.env(req);
        refunded.range(req, "revoked_at").where.add("revoked_at IS NOT NULL");
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("env", env);
        out.put("tz", tz);
        out.put("bought", rows("SELECT to_char(purchased_at AT TIME ZONE ?, 'YYYY-MM-DD') AS date, currency, count(*) AS count, "
                + "count(*) FILTER (WHERE kind = 'subscription') AS subscriptions, count(*) FILTER (WHERE kind = 'product') AS products, "
                + "coalesce(sum(price_milli), 0)::bigint AS consumer_total_milli FROM " + ALL_PURCHASES + " WHERE " + bought.sql()
                + " GROUP BY 1, 2 ORDER BY 1, 2", bought.args));
        out.put("refunded", rows("SELECT to_char(revoked_at AT TIME ZONE ?, 'YYYY-MM-DD') AS date, count(*) AS count FROM " + ALL_PURCHASES
                + " WHERE " + refunded.sql() + " GROUP BY 1 ORDER BY 1", refunded.args));
        return ok(out);
    }

    /**
     * 구독 현황과 목록. summary는 지금 상태를 센 것, byProduct는 상품·요금제별, monthly는 달마다(UTC) 시작·끝(최근 24달)이다.
     * monthly의 ended는 줄이 마지막으로 바뀐 때로 세는 근사다. 끝난 뒤 다른 이유로 줄이 고쳐지면 그 달로 옮겨진다.
     * items는 show(active | cancelling | grace | retry | ended | revoked, 없으면 전부)에 맞는 구독이고 번호가 큰 순이다
     */
    @GetMapping("/admin/iap/subscriptions")
    ResponseEntity<Object> subscriptions(HttpServletRequest req) {
        require(req);
        Filter base = new Filter(), list = new Filter();
        String env = base.env(req);
        list.env(req);
        list.oneOf(req, "route", "apple", "google");
        switch (q(req, "show")) {
            case "" -> { }
            case "active" -> list.where.add(ACTIVE);
            case "cancelling" -> list.where.add(ACTIVE + " AND NOT auto_renew");
            case "grace" -> list.where.add(ACTIVE + " AND grace_until IS NOT NULL AND expires_at <= now()");
            case "retry" -> list.where.add("billing_retry AND NOT (" + ACTIVE + ")");
            case "ended" -> list.where.add("state <> 'revoked' AND NOT (" + ACTIVE + ")");
            case "revoked" -> list.where.add("state = 'revoked'");
            default -> throw svc.bad();
        }
        int limit = limit(req);
        list.before(req);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("env", env);
        out.put("summary", rows("SELECT count(*) AS total, count(*) FILTER (WHERE " + ACTIVE + ") AS active, "
                + "count(*) FILTER (WHERE " + ACTIVE + " AND NOT auto_renew) AS \"autoRenewOff\", "
                + "count(*) FILTER (WHERE " + ACTIVE + " AND grace_until IS NOT NULL AND expires_at <= now()) AS \"inGrace\", "
                + "count(*) FILTER (WHERE billing_retry AND NOT (" + ACTIVE + ")) AS \"billingRetry\", "
                + "count(*) FILTER (WHERE price_change = 'pending') AS \"priceChangePending\", "
                + "count(*) FILTER (WHERE " + ACTIVE + " AND NOT auto_renew AND expires_at < now() + interval '7 days') AS \"expiring7Days\", "
                + "count(*) FILTER (WHERE state = 'revoked') AS revoked, "
                + "count(*) FILTER (WHERE state <> 'revoked' AND NOT (" + ACTIVE + ")) AS ended, "
                + "count(*) FILTER (WHERE " + ACTIVE + " AND offer_kind = 'free_trial') AS trial "
                + "FROM iap_subscriptions WHERE " + base.sql(), base.args).get(0));
        out.put("byProduct", rows("SELECT route, product_id AS \"productId\", plan_id AS \"planId\", count(*) FILTER (WHERE " + ACTIVE + ") AS active, "
                + "count(*) FILTER (WHERE " + ACTIVE + " AND NOT auto_renew) AS \"autoRenewOff\", count(*) AS total "
                + "FROM iap_subscriptions WHERE " + base.sql() + " GROUP BY 1, 2, 3 ORDER BY 4 DESC, 1, 2, 3", base.args));
        List<Object> twice = new ArrayList<>(base.args);
        twice.addAll(base.args);
        out.put("monthly", rows("SELECT month, sum(started)::bigint AS started, sum(ended)::bigint AS ended FROM ("
                + "SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM') AS month, 1 AS started, 0 AS ended FROM iap_subscriptions WHERE " + base.sql()
                + " UNION ALL SELECT to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM'), 0, 1 FROM iap_subscriptions WHERE " + base.sql()
                + " AND NOT (" + ACTIVE + ")) m GROUP BY 1 ORDER BY 1 DESC LIMIT 24", twice));
        page(out, rows("SELECT id, user_id AS \"userId\", route, product_id AS \"productId\", plan_id AS \"planId\", env, state, (" + ACTIVE + ") AS active, "
                + "expires_at AS \"expiresAt\", grace_until AS \"graceUntil\", auto_renew AS \"autoRenew\", billing_retry AS \"billingRetry\", "
                + "offer_kind AS \"offerKind\", price_change AS \"priceChange\", created_at AS \"createdAt\", updated_at AS \"updatedAt\" "
                + "FROM iap_subscriptions WHERE " + list.sql() + " ORDER BY id DESC LIMIT ?", with(list.args, limit + 1)), limit);
        return ok(out);
    }

    /**
     * 받은 스토어 알림 목록. result: received(처리 전) | processed | ignored | failed. 번호가 큰(늦게 받은) 순.
     * 오류 문구에는 거래 ID가 들어 있어 오류가 있었는지(hasError)만 준다. counts는 기간·스토어 안에서 결과별 건수다(result 조건은 빼고 센다)
     */
    @GetMapping("/admin/iap/notifications")
    ResponseEntity<Object> notifications(HttpServletRequest req) {
        require(req);
        Filter f = new Filter();
        f.oneOf(req, "route", "apple", "google").range(req, "received_at");
        String countSql = f.sql();
        List<Object> countArgs = new ArrayList<>(f.args);
        f.oneOf(req, "result", "received", "processed", "ignored", "failed").before(req);
        int limit = limit(req);
        Map<String, Object> out = new LinkedHashMap<>();
        page(out, rows("SELECT id, route, kind, target_kind AS \"targetKind\", result, (coalesce(error,'') <> '') AS \"hasError\", attempts, "
                + "received_at AS \"receivedAt\", processed_at AS \"processedAt\" FROM iap_notifications WHERE " + f.sql()
                + " ORDER BY id DESC LIMIT ?", with(f.args, limit + 1)), limit);
        out.put("counts", rows("SELECT result, count(*) AS count FROM iap_notifications WHERE " + countSql + " GROUP BY 1 ORDER BY 1", countArgs));
        return ok(out);
    }

    /** 한 줄 더 읽은 결과를 쪽으로 자른다. next를 before로 주면 다음 쪽이다 */
    private static void page(Map<String, Object> out, List<Map<String, Object>> items, int limit) {
        boolean more = items.size() > limit;
        out.put("items", more ? items.subList(0, limit) : items);
        out.put("next", more ? items.get(limit - 1).get("id") : null);
    }
}
