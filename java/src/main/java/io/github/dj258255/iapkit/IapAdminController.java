package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.store.IapStore;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Ref;
import jakarta.servlet.http.HttpServletRequest;
import java.nio.charset.StandardCharsets;
import java.sql.Timestamp;
import java.time.LocalDate;
import java.time.OffsetDateTime;
import java.time.YearMonth;
import java.time.ZoneOffset;
import java.time.format.DateTimeParseException;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.regex.Pattern;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

/**
 * 문의 응대용 운영자 경로(Go판 admin.go, history.go의 iapAdminStats). 운영 DB를 직접 열지 않고 한 사용자의 결제 기록을 보고,
 * 거래 한 건을 스토어에 다시 물어 맞춘다. {@link IapAdminCheck} 빈이 없거나 false면 없는 경로처럼 404다.
 * <ul>
 *   <li>구매 토큰과 거래 ID는 내보내지 않는다. 구매 토큰은 그 자체가 구매 증거다. 줄은 번호(id)로 가리킨다.</li>
 *   <li>손으로 권한을 주거나 뺏는 길은 없다. 다시 묻기는 알림을 받았을 때와 같은 함수를 부르므로 결과는 스토어의 답이다.</li>
 * </ul>
 */
@RestController
public class IapAdminController {
    private static final Logger log = LoggerFactory.getLogger(IapAdminController.class);
    /** 주문 번호로 찾을 때 받는 입력의 최대 길이(구글 구매 토큰이 가장 길다) */
    static final int LOOKUP_MAX = 256;

    private final IapService svc;
    private final IapNotifications notifications;
    private final IapAdminCheck admin;
    private final IapAdminName names;
    private final IapBooks books;
    private final IapBooksJob job;

    IapAdminController(IapService svc, IapNotifications notifications, IapAdminCheck admin, IapAdminName names, IapBooks books, IapBooksJob job) {
        this.svc = svc;
        this.notifications = notifications;
        this.admin = admin;
        this.names = names;
        this.books = books;
        this.job = job;
    }

    private void require(HttpServletRequest req) {
        if (!IapAdminGate.allowed(admin, req)) throw svc.keyed(404, "not_found", "not_found");
    }

    private static ResponseEntity<Object> ok(Object body) {
        return ResponseEntity.ok().contentType(MediaType.APPLICATION_JSON).body(body);
    }

    /** 쿼리 결과를 칸 이름 그대로의 JSON으로 만든다. 줄이 없으면 빈 목록이다. 시각은 UTC 초 단위 문자열이다 */
    List<Map<String, Object>> rows(String sql, Object... args) { return rows(svc.ledger.jdbc, sql, args); }

    static List<Map<String, Object>> rows(org.springframework.jdbc.core.JdbcTemplate jdbc, String sql, Object... args) {
        return jdbc.query(sql, (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            var md = rs.getMetaData();
            for (int c = 1; c <= md.getColumnCount(); c++) {
                Object v = rs.getObject(c);
                if (v instanceof UUID u) v = u.toString();
                else if (v instanceof Timestamp t) v = IapLedger.stamp(t.toInstant());
                else if (v instanceof OffsetDateTime t) v = IapLedger.stamp(t.toInstant());
                m.put(md.getColumnLabel(c), v);
            }
            return m;
        }, args);
    }

    /** 밀린 일의 숫자(이슈 #39). 계속 크면 알림이 안 오거나 스토어 조회가 실패하고 있다는 신호다. GET /admin/iap/stats */
    @GetMapping("/admin/iap/stats")
    ResponseEntity<Object> stats(HttpServletRequest req) {
        require(req);
        Map<String, Object> out = new LinkedHashMap<>(notifications.backlog());
        // 최근 30일에 유저에게 알린 고지 수(종류별). 샌드박스는 뺀다
        Map<String, Object> counts = new LinkedHashMap<>();
        for (Map<String, Object> r : rows("SELECT kind, count(*)::int AS n FROM iap_notices WHERE env='production' AND created_at > now() - interval '30 days' GROUP BY kind ORDER BY kind")) {
            counts.put((String) r.get("kind"), r.get("n"));
        }
        out.put("notices30Days", counts);
        // 장부 건강(GET /admin/iap/ledger/health와 같다). 모듈이 없거나 점검이 실패해도 통계는 준다
        try {
            if (books.moduleOn()) out.put("ledger", job.check());
        } catch (RuntimeException e) {
            log.warn("iap ledger check failed: {}", IapJournal.safeMessage(e));
        }
        return ok(out);
    }

    /**
     * 한 사용자의 거래, 구독, 받은 알림, 보낸 고지를 준다. GET /admin/iap/users/{id}
     * 샌드박스 줄도 보인다(env로 구분). 알림은 최근 50건이다. 알림의 오류 문구는 내보내지 않고 오류가 있었는지(has_error)만 준다
     * (오류 문구에 애플 거래 ID가 들어 있다. 자세한 것은 서버 로그).
     */
    @GetMapping("/admin/iap/users/{id}")
    ResponseEntity<Object> user(HttpServletRequest req, @PathVariable("id") String id) {
        require(req);
        Object user = svc.ledger.usersConfig().parseUser(id);
        if (user == null) throw svc.bad();
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("userId", user instanceof UUID ? user.toString() : user);
        out.put("purchases", rows("""
                SELECT id, route, product_id, kind, env, state, target, over_cap, purchased_at, revoked_at, refund_milli_percent, confirmed_at,
                       refund_requested_at, refund_attempts, currency, price_milli
                FROM iap_purchases WHERE user_id=? ORDER BY purchased_at DESC, id DESC LIMIT 200""", user));
        out.put("subscriptions", rows("""
                SELECT id, route, product_id, plan_id, env, state, expires_at, grace_until, auto_renew, updated_at
                FROM iap_subscriptions WHERE user_id=? ORDER BY expires_at DESC""", user));
        out.put("notifications", rows("""
                SELECT n.id, n.route, n.kind, n.result, (coalesce(n.error,'') <> '') AS has_error, n.attempts, n.received_at, n.processed_at
                FROM iap_notifications n
                WHERE (n.route, n.original_id) IN (SELECT route, original_id FROM iap_subscriptions WHERE user_id=?)
                   OR (n.route, n.target_id) IN (SELECT route, transaction_id FROM iap_purchases WHERE user_id=?)
                ORDER BY n.received_at DESC LIMIT 50""", user, user));
        out.put("notices", rows("SELECT kind, template, env, created_at, read_at FROM iap_notices WHERE user_id=? ORDER BY created_at DESC LIMIT 100", user));
        // 그 사람의 운영자 지급 전부(닫힌 것 포함, 최근 100건)
        out.put("grants", rows("SELECT " + GRANT_COLS + ", (" + GRANT_ACTIVE + ") AS active FROM iap_grants g WHERE g.user_id=? ORDER BY g.created_at DESC, g.id DESC LIMIT 100", user));
        return ok(out);
    }

    private long parseId(String s) {
        try {
            long v = Long.parseLong(s);
            if (v > 0) return v;
        } catch (NumberFormatException ignored) {
            // 아래에서 400
        }
        throw svc.bad();
    }

    /**
     * 원장의 거래 한 줄을 스토어에 다시 묻고 그 답으로 맞춘다. POST /admin/iap/purchases/{id}/resync
     * 쓰는 때: 환불받았는데 권한이 남았다, 구독 상태가 스토어와 다르다는 문의. 구독의 거래면 그 구독 1건을, 한 번 사는 상품이면 그 거래를 묻는다.
     * 알림 처리와 같은 함수라서 스토어가 말한 것만 반영된다. 응답: {"result": 처리 메모, "purchase": 맞춘 뒤의 그 줄}. 스토어 조회가 실패하면 502다(바뀐 것 없음)
     */
    @PostMapping("/admin/iap/purchases/{id}/resync")
    ResponseEntity<Object> resync(HttpServletRequest req, @PathVariable("id") String id) {
        require(req);
        long pid = parseId(id);
        List<String[]> found = svc.ledger.jdbc.query("SELECT route, kind, transaction_id, coalesce(original_id,'') FROM iap_purchases WHERE id=?",
                (rs, i) -> new String[] {rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4)}, pid);
        if (found.isEmpty()) throw svc.keyed(404, "not_found", "not_found");
        String route = found.get(0)[0], kind = found.get(0)[1], key = found.get(0)[2], original = found.get(0)[3];
        IapStore store = svc.stores.get(route);
        if (store == null) throw svc.keyed(409, "iap_store_off", "iap_store_off");
        String note;
        try {
            note = kind.equals(Kind.SUBSCRIPTION.value()) ? svc.sync.syncSubscription(store, original) : svc.sync.syncPurchase(store, new Ref(Kind.PRODUCT, key));
            // 애플은 거래마다 환불 여부와 비율을 알려 준다. 구독 상태만 물으면 지난 회차의 환불(일부 환불의 비율 포함)은 고쳐지지 않는다
            if (kind.equals(Kind.SUBSCRIPTION.value()) && route.equals("apple"))
                note += ". 거래: " + svc.sync.syncPurchase(store, new Ref(Kind.SUBSCRIPTION, key));
        } catch (RuntimeException e) {
            svc.rest.note(route, e);
            // 언제 무엇을 다시 물었는지는 서버 로그에 남는다(운영자 확인이 하나라 누구인지는 문의 기록으로 맞춰 본다)
            log.warn("iap admin resync failed: purchase={} route={} kind={} err={}", pid, route, kind, e.toString());
            throw svc.keyed(502, "iap_store_unavailable", "iap_resync_failed");
        }
        log.info("iap admin resync: purchase={} route={} kind={} note={}", pid, route, kind, note);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("result", note);
        List<Map<String, Object>> row = rows("SELECT id, route, product_id, kind, env, state, target, over_cap, purchased_at, revoked_at, refund_milli_percent, confirmed_at FROM iap_purchases WHERE id=?", pid);
        if (row.size() == 1) out.put("purchase", row.get(0));
        return ok(out);
    }

    /**
     * 스토어 영수증의 주문 번호로 거래를 찾아 사용자 번호를 알려 준다. GET /admin/iap/lookup?order=번호
     * 정확히 일치하는 것만 찾는다(부분 일치·목록 훑기 없음). 거래 ID(애플 거래 ID, 구글 구독 주문 ID, 구글 한 번 사는 상품의 구매 토큰),
     * 애플 원 거래 ID, 구글 한 번 사는 상품의 주문 번호(GPA.…)를 지원한다. 응답에 거래 ID·토큰은 없다. 탈퇴로 계정 연결이 끊긴 거래는 linked=false.
     * 여러 줄이 맞을 수 있다(애플 원 거래 ID는 갱신 거래마다 같다). 최근 20건까지. 없으면 404. 읽기만 한다.
     */
    @GetMapping("/admin/iap/lookup")
    ResponseEntity<Object> lookup(HttpServletRequest req, @RequestParam(name = "order", required = false, defaultValue = "") String order) {
        require(req);
        if (order.isEmpty() || order.length() > LOOKUP_MAX || !validOrder(order)) throw svc.bad();
        List<Map<String, Object>> rows = rows("""
                SELECT * FROM (
                  SELECT id AS "purchaseId", user_id AS "userId", (user_id IS NOT NULL) AS linked, false AS archived,
                         route, product_id AS "productId", kind, env, state, purchased_at AS "purchasedAt"
                  FROM iap_purchases
                  WHERE transaction_id=? OR (route='apple' AND original_id=?) OR order_id=?
                  UNION ALL
                  SELECT id, NULL, false, true, route, product_id, kind, env, state, purchased_at
                  FROM iap_withdrawn_purchases
                  WHERE transaction_id=? OR (route='apple' AND original_id=?) OR order_id=?) m
                ORDER BY "purchasedAt" DESC, "purchaseId" DESC LIMIT 20""", order, order, order, order, order, order);
        if (rows.isEmpty()) throw svc.keyed(404, "not_found", "not_found");
        log.info("iap admin lookup: matches={}", rows.size()); // 번호는 로그에 남기지 않는다. 몇 건 맞았는지만 적는다
        return ok(Map.of("matches", rows));
    }

    /** 공백·제어 문자 없는 보이는 ASCII만 받는다 */
    static boolean validOrder(String v) {
        for (int i = 0; i < v.length(); i++) {
            char c = v.charAt(i);
            if (c <= ' ' || c >= 0x7f) return false;
        }
        return true;
    }

    /**
     * 한 달의 거래를 상품별로 센다. GET /admin/iap/monthly?month=2027-01[&env=sandbox]. 월별 대조에서 스토어 보고서와 건수를 견주려고 있다.
     * 달의 경계는 UTC다. env를 안 주면 운영 거래만 센다. 금액(consumer_total_milli)은 부가세가 든 소비자 가격의 합이고 수수료를 빼기 전이다.
     * no_price는 금액을 못 받은 거래 수다(건수에는 들어 있고 합계에는 빠져 있다).
     */
    @GetMapping("/admin/iap/monthly")
    ResponseEntity<Object> monthly(HttpServletRequest req, @RequestParam(name = "month", required = false, defaultValue = "") String month,
                                   @RequestParam(name = "env", required = false, defaultValue = "") String env) {
        require(req);
        YearMonth ym;
        try {
            ym = YearMonth.parse(month);
        } catch (DateTimeParseException e) {
            throw svc.bad();
        }
        if (env.isEmpty()) env = "production";
        if (!env.equals("production") && !env.equals("sandbox")) throw svc.bad();
        OffsetDateTime from = LocalDate.of(ym.getYear(), ym.getMonth(), 1).atStartOfDay().atOffset(ZoneOffset.UTC);
        OffsetDateTime to = from.plusMonths(1);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("month", ym.toString());
        out.put("env", env);
        out.put("from", IapLedger.stamp(from.toInstant()));
        out.put("to", IapLedger.stamp(to.toInstant()));
        out.put("bought", rows("""
                SELECT route, product_id, kind, currency, count(*)::int AS bought,
                       (count(*) FILTER (WHERE state = 'revoked'))::int AS refunded,
                       (count(*) FILTER (WHERE state = 'revoked' AND refund_milli_percent IS NOT NULL))::int AS partially_refunded,
                       (count(*) FILTER (WHERE price_milli IS NULL))::int AS no_price,
                       coalesce(sum(price_milli), 0)::bigint AS consumer_total_milli
                FROM (SELECT route, product_id, kind, currency, env, state, price_milli, purchased_at, revoked_at, refund_milli_percent FROM iap_purchases
                      UNION ALL SELECT route, product_id, kind, currency, env, state, price_milli, purchased_at, revoked_at, refund_milli_percent FROM iap_withdrawn_purchases) all_purchases WHERE env = ? AND purchased_at >= ? AND purchased_at < ?
                GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4""", env, from, to));
        out.put("refunded", rows("""
                SELECT route, product_id, kind, count(*)::int AS refunded,
                       (count(*) FILTER (WHERE refund_milli_percent IS NOT NULL))::int AS partially_refunded
                FROM (SELECT route, product_id, kind, currency, env, state, price_milli, purchased_at, revoked_at, refund_milli_percent FROM iap_purchases
                      UNION ALL SELECT route, product_id, kind, currency, env, state, price_milli, purchased_at, revoked_at, refund_milli_percent FROM iap_withdrawn_purchases) all_purchases WHERE env = ? AND revoked_at >= ? AND revoked_at < ?
                GROUP BY 1, 2, 3 ORDER BY 1, 2, 3""", env, from, to));
        return ok(out);
    }

    /**
     * 지금 유효한 구독의 기간을 스토어에서 늘린다(서비스 장애 보상, Go판 extend.go). POST /admin/iap/extend?request=이름&days=N[&user=번호][&dry=1]
     * 자세한 규칙은 {@link IapExtend}. 응답: {"request","days","targets","extended","already","failed","remaining"}, dry=1이면 {"request","days","targets","dry":true}
     */
    @PostMapping("/admin/iap/extend")
    ResponseEntity<Object> extend(HttpServletRequest req, @RequestParam(name = "request", required = false) String request,
                                  @RequestParam(name = "days", required = false) String days, @RequestParam(name = "user", required = false) String user,
                                  @RequestParam(name = "dry", required = false) String dry) {
        require(req);
        return ok(new IapExtend(svc).run(request, days, user, "1".equals(dry)));
    }

    // ---- 운영자 지급(Go판 grants.go, 014_grants) ----

    /** 지금 유효한 지급의 조건(별칭 g) */
    static final String GRANT_ACTIVE = "g.revoked_at IS NULL AND (g.expires_at IS NULL OR g.expires_at > now())";
    static final String GRANT_COLS = "g.id, g.user_id, g.entitlement, g.expires_at, g.reason, g.granted_by, g.created_at, g.revoked_at, g.revoked_by";
    static final int GRANT_REASON_MAX = 200;
    /** 기한은 10년 안. 더 길게 주려면 기한 없음(null)으로 준다 */
    static final int GRANT_MAX_YEARS = 10;
    static final int GRANT_LIST_MAX = 500;
    // Go의 time.RFC3339 모양만 받는다(자바 파서는 초를 빼도 받아서 먼저 모양을 본다)
    private static final Pattern RFC3339 = Pattern.compile("^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}(\\.\\d+)?(Z|[+-]\\d{2}:\\d{2})$");

    /** 문자 칸이거나 null이어야 한다(Go의 string, *string 디코딩과 같다. 숫자·객체는 400). 칸이 없거나 null이면 null */
    private String textField(JsonNode body, String name) {
        JsonNode v = body.get(name);
        if (v == null || v.isNull()) return null;
        if (!v.isTextual()) throw svc.bad();
        return v.asText();
    }

    /** 요청 본문(1 MiB까지)을 JSON 객체로 읽는다. 비었거나 객체가 아니면 400 */
    private JsonNode grantBody(HttpServletRequest req) {
        try {
            if (req.getContentLengthLong() > IapController.MAX_BODY) throw svc.bad();
            byte[] data = req.getInputStream().readNBytes(IapController.MAX_BODY + 1);
            if (data.length > IapController.MAX_BODY) throw svc.bad();
            JsonNode n = svc.json().readTree(data);
            if (n == null || n.isMissingNode() || !n.isObject()) throw svc.bad();
            return n;
        } catch (java.io.IOException e) {
            throw svc.bad();
        }
    }

    /**
     * 운영자 지급: 스토어 결제 없이 권한을 준다. POST /admin/iap/users/{id}/grants
     * 본문 {"entitlement", "expiresAt"(RFC 3339, 없거나 null이면 기한 없음), "reason"(1~200자)}. 응답 201 {"grant": {...}, "replaced": [닫은 지급 번호]}.
     * 상품 목록에 있는 권한만 받는다(422 iap_grant_unknown). 유저 줄을 잠그고(없으면 404) 같은 권한의 유효한 지급을 닫은 뒤 새 줄을 넣는다.
     */
    @PostMapping("/admin/iap/users/{id}/grants")
    ResponseEntity<Object> grant(HttpServletRequest req, @PathVariable("id") String id) {
        require(req);
        Object user = svc.ledger.usersConfig().parseUser(id);
        if (user == null) throw svc.bad();
        JsonNode body = grantBody(req);
        String entitlement = textField(body, "entitlement"), reason = textField(body, "reason"), expiresText = textField(body, "expiresAt");
        entitlement = entitlement == null ? "" : entitlement.strip();
        reason = reason == null ? "" : reason.strip();
        if (entitlement.isEmpty() || entitlement.getBytes(StandardCharsets.UTF_8).length > 64
                || reason.isEmpty() || reason.codePointCount(0, reason.length()) > GRANT_REASON_MAX) throw svc.bad();
        OffsetDateTime expires = null;
        if (expiresText != null && !expiresText.isEmpty()) {
            OffsetDateTime now = OffsetDateTime.now();
            try {
                if (!RFC3339.matcher(expiresText).matches()) throw svc.bad();
                expires = OffsetDateTime.parse(expiresText);
            } catch (DateTimeParseException e) {
                throw svc.bad();
            }
            if (!expires.toInstant().isAfter(now.toInstant()) || expires.toInstant().isAfter(now.plusYears(GRANT_MAX_YEARS).toInstant())) throw svc.bad();
        }
        final String ent = entitlement, why = reason;
        final OffsetDateTime until = expires;
        final String who = IapAdminName.resolve(names, req).name();
        long[] ids = new long[1];
        List<Long> replaced = new java.util.ArrayList<>();
        svc.inTx(() -> {
            // 상품 목록에 있는 권한만 준다(오타로 아무 효과 없는 지급이 생기지 않게)
            Boolean known = svc.ledger.jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iap_products WHERE entitlement=?)", Boolean.class, ent);
            if (!Boolean.TRUE.equals(known)) throw IapService.api(422, "iap_grant_unknown", "상품 목록에 없는 권한이에요");
            // 유저 줄을 잠근다: 같은 사람에게 두 운영자가 동시에 주어도 유효한 지급이 하나만 남는다. 없는 사용자면 404
            svc.ledger.lockUser(user);
            replaced.addAll(svc.ledger.jdbc.queryForList("UPDATE iap_grants g SET revoked_at=now(), revoked_by=? WHERE g.user_id=? AND g.entitlement=? AND "
                    + GRANT_ACTIVE + " RETURNING g.id", Long.class, who, user, ent));
            ids[0] = svc.ledger.jdbc.queryForObject("INSERT INTO iap_grants(user_id, entitlement, expires_at, reason, granted_by) VALUES(?,?,?,?,?) RETURNING id",
                    Long.class, user, ent, until, why, who);
            return null;
        });
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("grant", grantRow(ids[0]));
        out.put("replaced", replaced);
        return ResponseEntity.status(201).contentType(MediaType.APPLICATION_JSON).body(out);
    }

    /** 지급 회수. POST /admin/iap/grants/{id}/revoke. 이미 닫혔으면 "already": true, 없는 번호는 404 */
    @PostMapping("/admin/iap/grants/{id}/revoke")
    ResponseEntity<Object> revokeGrant(HttpServletRequest req, @PathVariable("id") String id) {
        require(req);
        long gid = parseId(id);
        String who = IapAdminName.resolve(names, req).name();
        Integer n = svc.inTx(() -> svc.ledger.jdbc.update("UPDATE iap_grants SET revoked_at=now(), revoked_by=? WHERE id=? AND revoked_at IS NULL", who, gid));
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("grant", grantRow(gid)); // 없는 번호면 404
        if (n == 0) out.put("already", true);
        return ok(out);
    }

    /** 지금 유효한 지급 목록(최근 것부터 500건). GET /admin/iap/grants */
    @GetMapping("/admin/iap/grants")
    ResponseEntity<Object> grants(HttpServletRequest req) {
        require(req);
        return ok(Map.of("grants", rows("SELECT " + GRANT_COLS + " FROM iap_grants g WHERE " + GRANT_ACTIVE
                + " ORDER BY g.created_at DESC, g.id DESC LIMIT " + GRANT_LIST_MAX)));
    }

    /** 지급 한 줄을 운영자 화면 모양으로 준다. 없으면 404 */
    private Map<String, Object> grantRow(long id) {
        List<Map<String, Object>> r = rows("SELECT " + GRANT_COLS + ", (" + GRANT_ACTIVE + ") AS active FROM iap_grants g WHERE g.id=?", id);
        if (r.isEmpty()) throw svc.keyed(404, "not_found", "not_found");
        return r.get(0);
    }
}
