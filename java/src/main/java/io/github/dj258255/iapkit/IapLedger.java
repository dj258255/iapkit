package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.sql.ResultSet;
import java.sql.SQLException;
import java.sql.Timestamp;
import java.time.Duration;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.UUID;
import java.util.regex.Pattern;
import org.springframework.dao.EmptyResultDataAccessException;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.jdbc.core.namedparam.MapSqlParameterSource;
import org.springframework.jdbc.core.namedparam.NamedParameterJdbcTemplate;
import org.springframework.transaction.support.TransactionSynchronizationManager;

/**
 * 결제 테이블(iap_*)을 읽고 쓰는 함수들(Go판 store.go). 지급 판단은 여기서 하지 않는다.
 *
 * <p>앱이 공개로 쓰는 것은 세 가지다: {@link #lockUser}, {@link #units}, {@link #entitlements}.
 * 이 클래스는 JdbcTemplate을 쓰므로 호출한 쪽의 {@code @Transactional}/TransactionTemplate 트랜잭션에 그대로 참여한다.
 * 앱이 "쓰면 줄어드는 잔액"을 만들 때: 쓴 양(spent)만 자기 테이블에 적고, 잔액은 {@code units - spent}로 계산한다.
 * 쓸 때는 한 트랜잭션에서 {@code lockUser} → {@code units} 읽기 → spent 갱신 순서로 한다.
 * 사용자 줄 잠금을 항상 먼저 잡고 그다음 앱의 다른 줄을 잡는다(키트도 같은 순서라 교착이 나지 않는다).
 */
public class IapLedger {
    private static final Pattern UUID_RE = Pattern.compile("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$");
    /** SQL 쪽 시각 표기(UTC, 초 단위). 자바 쪽 {@link #stamp}와 같아야 같은 일이 한 줄로 모인다 */
    static final String STAMP_SQL = "'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"'";
    static final int REFUND_MAX_ATTEMPTS = 20;
    /** 실패한 환불을 다시 시도할 때가 됐는지: 2분, 4분, 8분 … 6시간에서 멈춘다 */
    static final String REFUND_DUE_SQL = "(refund_attempts = 0 OR updated_at < now() - least(interval '1 minute' * power(2, refund_attempts), interval '6 hours'))";

    final JdbcTemplate jdbc;
    final NamedParameterJdbcTemplate named;
    private final IapUsers users;
    private final boolean allowSandbox;

    public IapLedger(JdbcTemplate jdbc, IapUsers users, boolean allowSandbox) {
        this.jdbc = jdbc;
        this.named = new NamedParameterJdbcTemplate(jdbc);
        this.users = users;
        this.allowSandbox = allowSandbox;
    }

    // ---- 앱이 쓰는 공개 함수 ----

    /**
     * 키트가 지급·환불 때 잡는 것과 같은 사용자 줄 잠금(SELECT … FOR NO KEY UPDATE, users 설정 반영).
     * 트랜잭션 안에서만 부를 수 있다. 잠금은 트랜잭션이 끝나면 풀린다.
     * FOR UPDATE가 아니라서 사용자 줄을 FK로 가리키는 다른 테이블의 INSERT는 기다리지 않는다.
     */
    public void lockUser(long userId) { lockUser((Object) userId); }

    /**
     * 사용자 번호가 UUID인 앱(iapkit.users.id-type=UUID)은 {@link UUID}나 UUID 글자를, BIGINT인 앱은 Long을 넘긴다.
     * 설정과 종류가 다르면 {@link IllegalArgumentException}이다(변환하지 않는다).
     */
    public void lockUser(Object userId) {
        Object user = users.userOf(userId);
        if (!TransactionSynchronizationManager.isActualTransactionActive()) {
            throw new IllegalStateException("IapLedger.lockUser must be called inside a transaction");
        }
        try {
            jdbc.queryForObject(users.lockSql(), Object.class, user);
        } catch (EmptyResultDataAccessException e) {
            // 사용자 줄이 없으면 잠글 것이 없다. Go판은 pgx.ErrNoRows 오류가 되어 요청이 404로 끝난다
            throw new IapUserNotFoundException(user, e);
        }
    }

    /** 사용자에게 지금 유효한 운영자 지급(GET /iap/me의 grants). 칸: entitlement, expiresAt(null이면 기한 없음), grantedAt. 사유와 준 사람은 운영자 메모라 싣지 않는다 */
    List<Map<String, Object>> userGrants(Object user) {
        return jdbc.query("""
                SELECT g.entitlement, g.expires_at, g.created_at FROM iap_grants g
                WHERE g.user_id=? AND g.revoked_at IS NULL AND (g.expires_at IS NULL OR g.expires_at > now())
                ORDER BY g.entitlement, g.created_at DESC""", (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("entitlement", rs.getString(1));
            Timestamp expires = rs.getTimestamp(2);
            m.put("expiresAt", expires == null ? null : stamp(expires.toInstant()));
            m.put("grantedAt", stamp(rs.getTimestamp(3).toInstant()));
            return m;
        }, user);
    }

    /**
     * 원장 줄 b(상품 p)가 지금 인정받는 수량과, 셀 줄의 조건(Go의 iapUnitsKept, iapUnitsCount와 같은 SQL).
     * 일부만 환불된 거래는 돌려주지 않은 비율의 수량을 내려서 인정한다(3칸의 40% 환불 = 1칸, 1칸짜리는 0)
     */
    private static final String UNITS_KEPT = "(CASE WHEN b.state='paid' THEN p.units ELSE p.units::bigint*(100000-b.refund_milli_percent)/100000 END)::int";
    private static final String UNITS_COUNT = "(b.state='paid' OR (b.state='revoked' AND b.refund_milli_percent IS NOT NULL))";

    /** 이 키트가 쓰는 사용자 테이블 설정 */
    IapUsers usersConfig() { return users; }

    /**
     * 그 대상에서 환불되지 않고 상한을 넘지 않은 거래가 준 수량의 합(Go의 iapTargetPaid와 같은 SQL).
     * 샌드박스 거래는 iapkit.allow-sandbox가 켜진 때만 센다. 대상이 없는 앱은 target을 ""로 준다.
     */
    public int units(long userId, String target) { return units((Object) userId, target); }

    /** 사용자 번호의 종류는 {@link #lockUser(Object)}와 같다 */
    public int units(Object userId, String target) {
        Object user = users.userOf(userId);
        Integer n = jdbc.queryForObject("""
                SELECT coalesce(sum(@kept),0)::int
                FROM iap_purchases b JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id
                WHERE b.user_id=? AND b.kind='product' AND @count AND b.target=? AND NOT b.over_cap
                  AND (? OR b.env='production')""".replace("@kept", UNITS_KEPT).replace("@count", UNITS_COUNT), Integer.class, user, target, allowSandbox);
        return n == null ? 0 : n;
    }

    /** 지금 유효한 구독과 운영자 지급(iap_grants)이 주는 권한 이름(이름순, 중복 없음). 구독의 유효 = 결제됨 + 만료 전이거나 유예 안,
     *  지급의 유효 = 회수되지 않음 + 기한 없음이거나 기한 전(Go iapEntitlements의 앞 절반) */
    public List<String> entitlements(long userId) { return entitlements((Object) userId); }

    /** 사용자 번호의 종류는 {@link #lockUser(Object)}와 같다 */
    public List<String> entitlements(Object userId) {
        Object user = users.userOf(userId);
        return jdbc.queryForList("""
                SELECT p.entitlement FROM iap_subscriptions s JOIN iap_products p ON p.route=s.route AND p.product_id=s.product_id
                WHERE s.user_id=? AND s.state='paid' AND p.entitlement IS NOT NULL AND (? OR s.env='production')
                  AND (s.expires_at > now() OR s.grace_until > now())
                UNION
                SELECT g.entitlement FROM iap_grants g WHERE g.user_id=? AND g.revoked_at IS NULL AND (g.expires_at IS NULL OR g.expires_at > now())
                ORDER BY 1""", String.class, user, allowSandbox, user);
    }

    // ---- 키트 내부 ----

    static OffsetDateTime ts(Instant t) { return t == null ? null : t.atOffset(ZoneOffset.UTC); }

    static Instant instant(ResultSet rs, String col) throws SQLException {
        OffsetDateTime o = rs.getObject(col, OffsetDateTime.class);
        return o == null ? null : o.toInstant();
    }

    static String stamp(Instant t) {
        return java.time.format.DateTimeFormatter.ofPattern("yyyy-MM-dd'T'HH:mm:ss'Z'").withZone(ZoneOffset.UTC).format(t);
    }

    static boolean isUuid(String s) { return s != null && UUID_RE.matcher(s).matches(); }

    static MapSqlParameterSource p() { return new MapSqlParameterSource(); }

    /** 트랜잭션 제한 시간. SET LOCAL과 같은 set_config(..., true)라 이 트랜잭션에만 걸리고 연결이 풀로 돌아갈 때 남지 않는다 */
    void applyTimeouts() {
        jdbc.query("SELECT set_config('lock_timeout', ?, true), set_config('statement_timeout', ?, true), set_config('idle_in_transaction_session_timeout', ?, true)",
                rs -> { }, "5s", "10s", "30s");
    }

    /** 구독 1건을 다루는 동안 같은 줄기를 다른 요청이 다루지 못하게 한다(제출 쪽 잠금). 사용자 줄 잠금보다 먼저 잡는다 */
    void lockLine(String route, String originalId) {
        jdbc.query("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", rs -> { }, "iap:" + route + ":" + originalId);
    }

    /** 구독 줄을 고치는 쪽 잠금(줄이 아직 없을 때도 잠긴다) */
    void lockSubscription(String route, String originalId) {
        jdbc.query("SELECT pg_advisory_xact_lock(hashtextextended(? || '/' || ?, 0))", rs -> { }, route, originalId);
    }

    /** 유저의 계정 연결 값. 없으면 만든다. 유저 줄을 잠가 동시에 두 개가 생기지 않게 한다 */
    String accountToken(Object user) {
        lockUser(user);
        List<String> found = jdbc.queryForList("SELECT token::text FROM iap_account_tokens WHERE user_id=? ORDER BY created_at, token LIMIT 1", String.class, user);
        if (!found.isEmpty()) return found.get(0);
        return jdbc.queryForObject("INSERT INTO iap_account_tokens(token, user_id) VALUES(?::uuid,?) RETURNING token::text", String.class, UUID.randomUUID().toString(), user);
    }

    List<String> userTokens(Object user) {
        return jdbc.queryForList("SELECT token::text FROM iap_account_tokens WHERE user_id=?", String.class, user);
    }

    /** 계정 연결 값의 주인. 모르면 null */
    Object tokenOwner(String token) {
        if (!isUuid(token)) return null;
        List<Object> l = jdbc.queryForList("SELECT user_id FROM iap_account_tokens WHERE token=?::uuid", Object.class, token);
        return l.isEmpty() ? null : l.get(0);
    }

    record ProductRow(Kind kind, String entitlement, int units, boolean consume, boolean active) {}

    ProductRow findProduct(String route, String productId) {
        List<ProductRow> l = jdbc.query("SELECT kind, coalesce(entitlement,''), coalesce(units,0), consume, active FROM iap_products WHERE route=? AND product_id=?",
                (rs, i) -> new ProductRow(Kind.of(rs.getString(1)), rs.getString(2), rs.getInt(3), rs.getBoolean(4), rs.getBoolean(5)), route, productId);
        return l.isEmpty() ? null : l.get(0);
    }

    java.util.Set<String> productSet(String route) {
        return new java.util.HashSet<>(jdbc.queryForList("SELECT product_id FROM iap_products WHERE route=?", String.class, route));
    }

    List<Map<String, Object>> productList() {
        return jdbc.query("SELECT route, product_id, kind, coalesce(entitlement,''), coalesce(units,0) FROM iap_products WHERE active ORDER BY route, kind, product_id", (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("route", rs.getString(1));
            m.put("productId", rs.getString(2));
            String kind = rs.getString(3);
            m.put("kind", kind);
            if (kind.equals("subscription")) m.put("entitlement", rs.getString(4));
            else m.put("units", rs.getInt(5));
            return m;
        });
    }

    /** 원장의 유일 키에 쓸 값. 애플: 거래 ID. 구글 한 번 사는 상품: 구매 토큰. 구글 구독: 주문 ID(없으면 구매 토큰) */
    static String transactionKey(Kind kind, Purchase p) {
        if (p.route.equals("google") && kind == Kind.PRODUCT) return p.originalTransactionId;
        if (!p.transactionId.isEmpty()) return p.transactionId;
        return p.originalTransactionId;
    }

    /** 영수증 주문 번호가 거래 ID와 다를 때 그 번호(찾는 데만 쓴다, 005). 지금은 구글 한 번 사는 상품뿐 */
    static String orderId(Kind kind, Purchase p) {
        if (p.route.equals("google") && kind == Kind.PRODUCT && !p.transactionId.equals(p.originalTransactionId)) return p.transactionId;
        return "";
    }

    /**
     * 거래를 원장에 넣는다. 처음 들어갔으면 true. "먼저 조회하고 없으면 넣기"가 아니라 유일 키에 맡긴다(ON CONFLICT DO NOTHING).
     * user가 null이면 주인 없이 넣는다(결제한 계정이 탈퇴한 거래). 한 번 사는 상품의 대상: targeted면 NULL(모름), 아니면 ''.
     */
    boolean recordPurchase(Object user, Kind kind, Purchase p, boolean targeted) {
        if (p.state != State.PAID) throw new IllegalStateException("iap: 결제가 끝나지 않은 거래는 원장에 넣지 않는다");
        String account = isUuid(p.accountToken) ? p.accountToken : "";
        String key = transactionKey(kind, p);
        String order = orderId(kind, p);
        // 스토어가 준 서비스 기간은 구독 거래만, 두 시각이 모두 있고 끝이 시작보다 늦을 때만 쓴다
        boolean hasPeriod = kind == Kind.SUBSCRIPTION && p.servicePeriodStart != null && p.servicePeriodEnd != null && p.servicePeriodEnd.isAfter(p.servicePeriodStart);
        Instant periodStart = hasPeriod ? p.servicePeriodStart : null, periodEnd = hasPeriod ? p.servicePeriodEnd : null;
        int n = named.update("""
                INSERT INTO iap_purchases
                (route,transaction_id,original_id,user_id,account_token,product_id,kind,env,state,purchased_at,currency,price_milli,country,confirmed_at,target,order_id,offer_kind,
                 service_period_start,service_period_end)
                VALUES(:route,:key,:orig,%USER%,nullif(:account,'')::uuid,:product,:kind,:env,'paid',:at,nullif(:currency,''),nullif(CAST(:price AS bigint),0),nullif(:country,''),
                  CASE WHEN :acked THEN now() END,
                  CASE WHEN :kind='product' AND (%NOUSER% OR :targeted) THEN NULL
                       WHEN :kind='product' THEN '' END,
                  nullif(:order,''), nullif(CAST(:offer AS text),''), :pstart, :pend)
                ON CONFLICT (route,transaction_id) DO NOTHING""".replace("%USER%", users.insertUserSql()).replace("%NOUSER%", users.noUserSql()),
                p().addValue("route", p.route).addValue("key", key).addValue("orig", p.originalTransactionId).addValue("user", users.bindUser(user))
                        .addValue("account", account).addValue("product", p.productId).addValue("kind", kind.value()).addValue("env", p.env.value())
                        .addValue("at", ts(p.purchasedAt)).addValue("currency", p.currency).addValue("price", p.priceMilli).addValue("country", p.country)
                        .addValue("acked", p.acknowledged).addValue("targeted", targeted).addValue("order", order).addValue("offer", p.offerKind)
                        .addValue("pstart", ts(periodStart)).addValue("pend", ts(periodEnd)));
        if (n == 0 && !order.isEmpty()) {
            jdbc.update("UPDATE iap_purchases SET order_id=? WHERE route=? AND transaction_id=? AND order_id IS NULL", order, p.route, key);
        }
        if (n == 1) {
            // 탈퇴한 계정의 거래로 보관 테이블에 이미 있으면 방금 넣은 줄을 물린다(같은 거래가 원장에 두 번 잡히지 않게).
            // 넣은 뒤에 본다: 옮기는 일이 겹쳤으면 넣기가 그 커밋을 기다렸다가 들어가므로 이 조회에는 옮겨진 줄이 보인다
            if (!archivedPurchase(p.route, key)) return true;
            jdbc.update("DELETE FROM iap_purchases WHERE route=? AND transaction_id=?", p.route, key);
            return false;
        }
        // 이미 있던 거래. 처음 넣을 때 금액을 못 받았으면 지금 받은 값으로 채운다. 한 번 채운 금액은 바꾸지 않는다
        if (p.priceMilli > 0 && !p.currency.isEmpty()) {
            jdbc.update("UPDATE iap_purchases SET currency=?, price_milli=?, updated_at=now() WHERE route=? AND transaction_id=? AND price_milli IS NULL",
                    p.currency, p.priceMilli, p.route, key);
        }
        // 기간이 없던 거래를 스토어에서 다시 확인하면 한 번 채운다. 이미 기록한 기간은 보존한다
        if (hasPeriod) {
            jdbc.update("UPDATE iap_purchases SET service_period_start=?, service_period_end=? WHERE route=? AND transaction_id=? AND kind='subscription' AND service_period_start IS NULL",
                    ts(periodStart), ts(periodEnd), p.route, key);
        }
        return false;
    }

    record TargetResult(String target, boolean known, boolean filled) {}

    /** 한 번 사는 상품 거래의 대상을 정한다. 이미 정한 대상은 그대로 두고, 없을 때만 asked(빈 값이면 모름)로 채운다 */
    TargetResult setTarget(String route, String key, String asked) {
        List<TargetResult> l = named.query("""
                WITH old AS (
                  SELECT id, target FROM iap_purchases WHERE route=:route AND transaction_id=:key AND kind='product' FOR UPDATE
                )
                UPDATE iap_purchases b SET target=coalesce(old.target, nullif(CAST(:asked AS text),'')),
                  updated_at=CASE WHEN old.target IS NULL AND CAST(:asked AS text)<>'' THEN now() ELSE b.updated_at END
                FROM old WHERE b.id=old.id
                RETURNING b.target, (old.target IS NULL AND CAST(:asked AS text)<>'') AS filled""",
                p().addValue("route", route).addValue("key", key).addValue("asked", asked),
                (rs, i) -> new TargetResult(rs.getString(1), rs.getString(1) != null, rs.getBoolean(2)));
        if (l.isEmpty() || !l.get(0).known()) return new TargetResult("", false, false);
        return l.get(0);
    }

    /** 대상이 정해진 거래가 그 대상의 상한을 넘는지 정하고 over_cap을 돌려준다. 한 번 true가 되면 false로 돌리지 않는다. 유저 줄을 잠그고 센다 */
    boolean settleCap(Object user, String route, String key, int cap) {
        if (cap <= 0) return false;
        lockUser(user);
        List<Boolean> l = named.query("""
                WITH me AS (
                  SELECT b.id, b.target, b.over_cap, p.units FROM iap_purchases b
                  JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id
                  WHERE b.route=:route AND b.transaction_id=:key AND b.kind='product' AND b.target IS NOT NULL AND b.user_id=:user
                ), others AS (
                  SELECT coalesce(sum(@kept),0) AS n FROM iap_purchases b
                  JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id, me
                  WHERE b.user_id=:user AND b.kind='product' AND @count AND b.target=me.target AND NOT b.over_cap
                    AND b.id<>me.id AND (:sandbox OR b.env='production')
                )
                UPDATE iap_purchases b SET over_cap = me.over_cap OR others.n + me.units > :cap,
                  updated_at = CASE WHEN NOT me.over_cap AND others.n + me.units > :cap THEN now() ELSE b.updated_at END
                FROM me, others WHERE b.id=me.id RETURNING b.over_cap""".replace("@kept", UNITS_KEPT).replace("@count", UNITS_COUNT),
                p().addValue("route", route).addValue("key", key).addValue("user", user).addValue("sandbox", allowSandbox).addValue("cap", cap),
                (rs, i) -> rs.getBoolean(1));
        return !l.isEmpty() && l.get(0);
    }

    /** 그 대상의 상한 안에서 산 수량 + 이미 잡힌 예약 수량이 상한을 넘는지(결제 전 예약) */
    int targetPaid(Object user, String target) { return units(user, target); }

    /** user가 null이면 줄은 있지만 주인이 없다(탈퇴) */
    record Owner(boolean found, Object user) {}

    /** 그 거래가 보관 테이블에 있는지(탈퇴한 계정의 거래, IapRetention.archive). 원장을 본 뒤에 부른다 */
    boolean archivedPurchase(String route, String key) {
        return Boolean.TRUE.equals(jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iap_withdrawn_purchases WHERE route=? AND transaction_id=?)", Boolean.class, route, key));
    }

    /** 보관 테이블의 거래에 환불(또는 환불 되돌림)을 남긴다. 바뀐 줄이 있으면 true */
    boolean applyArchivedState(String route, String key, String state, Instant revokedAt, int milliPercent) {
        return jdbc.update("UPDATE iap_withdrawn_purchases SET state=?, revoked_at=CASE WHEN ?='revoked' THEN ?::timestamptz END,"
                + " refund_milli_percent=CASE WHEN ?='revoked' THEN nullif(?::int,0) END, updated_at=now()"
                + " WHERE route=? AND transaction_id=? AND (state<>? OR (route='apple' AND ?='revoked' AND refund_milli_percent IS DISTINCT FROM nullif(?::int,0)))",
                state, state, ts(revokedAt == null ? Instant.now() : revokedAt), state, milliPercent, route, key, state, state, milliPercent) > 0;
    }

    Owner purchaseOwner(String route, String key) {
        List<Object> l = jdbc.query("SELECT user_id FROM iap_purchases WHERE route=? AND transaction_id=?", (rs, i) -> rs.getObject(1), route, key);
        return ownerOf(l);
    }

    Owner subscriptionOwner(String route, String originalId) {
        lockSubscription(route, originalId);
        List<Object> l = jdbc.query("SELECT user_id FROM iap_subscriptions WHERE route=? AND original_id=? FOR UPDATE", (rs, i) -> rs.getObject(1), route, originalId);
        return ownerOf(l);
    }

    private static Owner ownerOf(List<Object> l) {
        if (l.isEmpty()) return new Owner(false, null);
        return new Owner(true, l.get(0));
    }

    /** 거래의 대상 칸. 줄이 없거나 NULL이면 null */
    String purchaseTarget(String route, String key) {
        List<String> l = jdbc.query("SELECT target FROM iap_purchases WHERE route=? AND transaction_id=?", (rs, i) -> rs.getString(1), route, key);
        return l.isEmpty() ? null : l.get(0);
    }

    String purchaseState(String route, String key) {
        return jdbc.queryForObject("SELECT state FROM iap_purchases WHERE route=? AND transaction_id=?", String.class, route, key);
    }

    void markConfirmed(String route, String key) {
        jdbc.update("UPDATE iap_purchases SET confirmed_at=now(), updated_at=now() WHERE route=? AND transaction_id=? AND confirmed_at IS NULL", route, key);
    }

    // ---- 구독 ----

    /** 구독 한 줄기의 지금 상태 */
    public static class Sub {
        public String route, originalId, productId, planId = "", latestTxnId = "";
        public Env env = Env.PRODUCTION;
        public State state = State.PAID;
        public Instant expiresAt, graceUntil;
        public boolean autoRenew;
        /** 구독 예외 상황(이슈 #12~#14, #49). 기록과 고지용이고 권한 판정은 state와 만료 시각만 본다 */
        public boolean billingRetry;
        /** 이 회차의 혜택(Purchase.OFFER_FREE_TRIAL 등). 없으면 빈 값 */
        public String offerKind = "";
        /** 가격 변경 동의 상태(Purchase.PRICE_CHANGE_PENDING 등). 없으면 빈 값 */
        public String priceChange = "";
        /** 동의 기한 또는 새 가격 적용 예정 시각. 모르면 null */
        public Instant priceDeadline;
        /** 다음 갱신 때 바뀔 상품(애플 요금제 변경 예약). 없으면 빈 값 */
        public String nextProductId = "";
        /** 0이 아니면 이만큼 전에 스토어에서 읽은 상태다. 그 뒤에 알림 처리가 고친 줄은 상태를 덮어쓰지 않고 주인만 바꾼다 */
        public Duration readAgo = Duration.ZERO;
    }

    /** 구독 상태를 넣거나 고친다. user가 다르면 소유자가 바뀐다(구매 복원). 이전 소유자(없거나 같으면 null)를 돌려준다 */
    Object upsertSubscription(Object user, Sub s) {
        lockSubscription(s.route, s.originalId);
        List<Object> prev = jdbc.query("SELECT user_id FROM iap_subscriptions WHERE route=? AND original_id=? FOR UPDATE", (rs, i) -> rs.getObject(1), s.route, s.originalId);
        Double readAgo = s.readAgo != null && !s.readAgo.isZero() && !s.readAgo.isNegative() ? s.readAgo.toNanos() / 1e9 : null;
        String fresh = "(CAST(:readAgo AS float8) IS NULL OR iap_subscriptions.updated_at <= clock_timestamp() - make_interval(secs => CAST(:readAgo AS float8)))";
        List<String> set = new ArrayList<>(List.of("user_id=EXCLUDED.user_id"));
        for (String col : List.of("product_id", "plan_id", "env", "state", "expires_at", "grace_until", "auto_renew", "latest_transaction_id",
                "billing_retry", "offer_kind", "price_change", "price_change_deadline", "next_product_id")) {
            set.add(col + "=CASE WHEN " + fresh + " THEN EXCLUDED." + col + " ELSE iap_subscriptions." + col + " END");
        }
        named.update("""
                INSERT INTO iap_subscriptions
                (route,original_id,user_id,product_id,plan_id,env,state,expires_at,grace_until,auto_renew,latest_transaction_id,
                 billing_retry,offer_kind,price_change,price_change_deadline,next_product_id)
                VALUES(:route,:orig,:user,:product,:plan,:env,:state,:exp,:grace,:auto,nullif(:latest,''),
                  :retry,nullif(CAST(:offer AS text),''),nullif(CAST(:pchange AS text),''),:pdeadline,nullif(CAST(:next AS text),''))
                ON CONFLICT (route,original_id) DO UPDATE SET\s""" + String.join(", ", set) + ", updated_at=now()",
                p().addValue("route", s.route).addValue("orig", s.originalId).addValue("user", user).addValue("product", s.productId)
                        .addValue("plan", s.planId).addValue("env", s.env.value()).addValue("state", s.state.value())
                        .addValue("exp", ts(s.expiresAt)).addValue("grace", ts(s.graceUntil)).addValue("auto", s.autoRenew)
                        .addValue("latest", s.latestTxnId).addValue("readAgo", readAgo)
                        .addValue("retry", s.billingRetry).addValue("offer", s.offerKind).addValue("pchange", s.priceChange).addValue("pdeadline", ts(s.priceDeadline))
                        .addValue("next", s.nextProductId));
        if (!prev.isEmpty() && prev.get(0) != null && !prev.get(0).equals(user)) return prev.get(0);
        return null;
    }

    /** 새 구독이 대신한 옛 줄기를 끝낸다(구글 요금제 변경·만료 전 재가입) */
    void endLinked(String route, String linkedId, String newId) {
        if (linkedId == null || linkedId.isEmpty() || linkedId.equals(newId)) return;
        jdbc.update("UPDATE iap_subscriptions SET state='inactive', auto_renew=false, updated_at=now() WHERE route=? AND original_id=? AND state='paid'", route, linkedId);
    }

    /** 구독 관리 화면에 보일 구독 하나. 지금 유효한 것이 먼저, 그다음 만료가 늦은 것. 없으면 null */
    Map<String, Object> currentSubscription(Object user) {
        List<Map<String, Object>> l = jdbc.query("""
                SELECT s.route, s.product_id, s.plan_id, s.state, s.expires_at, s.grace_until, s.auto_renew,
                  coalesce(s.state='paid' AND (s.expires_at > now() OR s.grace_until > now()), false) AS active,
                  coalesce(pl.period, '') AS period, coalesce(s.billing_retry, false) AS billing_retry,
                  coalesce(s.next_product_id, '') AS next_product_id
                FROM iap_subscriptions s
                LEFT JOIN iap_plans pl ON pl.route=s.route AND pl.product_id=s.product_id AND pl.plan_id=s.plan_id
                WHERE s.user_id=? AND (? OR s.env='production') ORDER BY active DESC, s.expires_at DESC LIMIT 1""", (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("route", rs.getString("route"));
            m.put("productId", rs.getString("product_id"));
            m.put("planId", rs.getString("plan_id"));
            m.put("state", rs.getString("state"));
            m.put("active", rs.getBoolean("active"));
            m.put("expiresAt", stamp(instant(rs, "expires_at")));
            m.put("autoRenew", rs.getBoolean("auto_renew"));
            Instant g = instant(rs, "grace_until");
            if (g != null) m.put("graceUntil", stamp(g));
            String period = rs.getString("period");
            if (!period.isEmpty()) m.put("period", period);
            // 결제 재시도 중(권한 없음). 구독은 살아 있어 앱이 해지 길을 보여야 한다
            if (rs.getBoolean("billing_retry") && !rs.getBoolean("active")) m.put("billingRetry", true);
            // 요금제 변경 예약(애플): 다음 결제일부터 이 상품으로 바뀐다. 자동 갱신이 켜진 동안만 의미가 있다
            String next = rs.getString("next_product_id");
            if (!next.isEmpty() && rs.getBoolean("auto_renew")) m.put("nextProductId", next);
            return m;
        }, user, allowSandbox);
        return l.isEmpty() ? null : l.get(0);
    }

    /** 대상마다 산 수량(상한에서 한 번 더 자른다). 산 것이 없는 대상은 없다 */
    Map<String, Integer> unitsByTarget(Object user, int cap) {
        Map<String, Integer> out = new LinkedHashMap<>();
        jdbc.query("""
                SELECT b.target, CASE WHEN ? > 0 THEN least(sum(@kept), ?) ELSE sum(@kept) END::int
                FROM iap_purchases b JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id
                WHERE b.user_id=? AND b.kind='product' AND @count AND (? OR b.env='production') AND b.target IS NOT NULL AND NOT b.over_cap
                GROUP BY b.target HAVING sum(@kept) > 0""".replace("@kept", UNITS_KEPT).replace("@count", UNITS_COUNT), rs -> { out.put(rs.getString(1), rs.getInt(2)); }, cap, cap, user, allowSandbox);
        return out;
    }

    // ---- 환불·회수 ----

    /**
     * 환불·취소를 원장에 남긴다. 줄을 지우지 않는다. 바뀐 줄이 있으면 true.
     * milliPercent는 일부만 환불됐을 때의 비율이다(0이면 전액). 고지의 units는 잠긴 수량이라 부분 환불이면 상품의 수량보다 적다.
     * 같은 SQL 문에서 환불 고지(T9)도 쓴다(주인이 있는 줄만, 상한을 넘게 사서 주지 않은 거래는 알리지 않는다).
     */
    boolean revokePurchase(String route, String transactionId, Instant at, int milliPercent) {
        if (route.equals("apple")) {
            // 이미 환불로 적힌 거래의 비율이 달라졌으면 되돌렸다가 다시 적는다. 그래야 수량이 바뀐 것이 권한 변경 이벤트로도 나간다
            jdbc.update("UPDATE iap_purchases SET state='paid', revoked_at=NULL, refund_milli_percent=NULL WHERE route=? AND transaction_id=? AND state='revoked'"
                    + " AND refund_milli_percent IS DISTINCT FROM nullif(?::int,0)", route, transactionId, milliPercent);
        }
        Integer changed = named.queryForObject("""
                WITH r AS (
                  UPDATE iap_purchases SET state='revoked', revoked_at=:at, refund_milli_percent=nullif(CAST(:percent AS int),0), updated_at=now()
                  WHERE route=:route AND transaction_id=:txn AND state='paid'
                  RETURNING user_id, kind, product_id, original_id, transaction_id, env, revoked_at, target, over_cap, refund_milli_percent
                ), n AS (
                  INSERT INTO iap_notices (user_id, kind, template, params, env, dedupe_key)
                  SELECT r.user_id,
                    CASE WHEN r.kind='product' THEN 'product_refunded' ELSE 'subscription_refunded' END, 'T9',
                    jsonb_strip_nulls(jsonb_build_object('route', CAST(:route AS text), 'productId', r.product_id, 'kind', r.kind,
                      'units', CASE WHEN r.kind='product' THEN p.units - (p.units::bigint*(100000-coalesce(r.refund_milli_percent,100000))/100000)::int END,
                      'refundMilliPercent', r.refund_milli_percent,
                      'target', r.target,
                      'opened', CASE WHEN r.kind='product' AND r.target IS NULL THEN false END,
                      'revokedAt', to_char(r.revoked_at AT TIME ZONE 'UTC', """ + STAMP_SQL + """
                    ))),
                    r.env,
                    CASE WHEN r.kind='product' THEN 'product_refunded:' || CAST(:route AS text) || ':' || r.transaction_id
                      ELSE 'subscription_refunded:' || CAST(:route AS text) || ':' || r.original_id || ':' || r.transaction_id END
                  FROM r LEFT JOIN iap_products p ON p.route=:route AND p.product_id=r.product_id
                  WHERE r.user_id IS NOT NULL AND NOT (r.kind='product' AND r.over_cap)
                    AND NOT (r.kind='subscription' AND EXISTS(SELECT 1 FROM iap_notices x WHERE x.user_id=r.user_id
                      AND starts_with(x.dedupe_key, 'subscription_refunded:' || CAST(:route AS text) || ':' || r.original_id || ':')
                      AND x.created_at > now() - interval '1 day'))
                  ON CONFLICT (user_id, dedupe_key) DO NOTHING
                ) SELECT count(*)::int FROM r""",
                p().addValue("route", route).addValue("txn", transactionId).addValue("at", ts(at)).addValue("percent", milliPercent), Integer.class);
        return changed != null && changed == 1;
    }

    /** 환불을 되돌린다(애플만 적용: 거래마다 환불 여부를 알려 준다). 바뀐 줄이 있으면 true */
    boolean unrevokePurchase(String route, String key) {
        if (!route.equals("apple")) return false;
        return jdbc.update("UPDATE iap_purchases SET state='paid', revoked_at=NULL, refund_milli_percent=NULL, updated_at=now() WHERE route=? AND transaction_id=? AND state='revoked'", route, key) == 1;
    }

    record RefundRow(String route, String key) {}

    List<RefundRow> overCapToRefund(List<String> routes, int limit) {
        return named.query("SELECT route, transaction_id FROM iap_purchases WHERE over_cap AND refund_requested_at IS NULL AND state='paid' AND refund_attempts < 20 AND route IN (:routes) AND "
                        + REFUND_DUE_SQL + " ORDER BY created_at LIMIT :limit",
                p().addValue("routes", routes).addValue("limit", limit), (rs, i) -> new RefundRow(rs.getString(1), rs.getString(2)));
    }

    /** 서버가 환불할, 주지 않은 거래: 대상을 모르고 2일 지난 것, 또는 주인 없는 것. 3일이 지나면 구글이 이미 자동 환불했으니 뺀다 */
    List<RefundRow> ungrantedToRefund(List<String> routes, int limit) {
        return named.query("""
                SELECT route, transaction_id FROM iap_purchases
                WHERE kind='product' AND target IS NULL AND NOT over_cap AND confirmed_at IS NULL AND state='paid'
                  AND refund_requested_at IS NULL AND refund_attempts < 20 AND route IN (:routes) AND\s""" + REFUND_DUE_SQL + """
                  AND (created_at < now() - interval '2 days' OR user_id IS NULL) AND created_at > now() - interval '3 days'
                ORDER BY created_at LIMIT :limit""",
                p().addValue("routes", routes).addValue("limit", limit), (rs, i) -> new RefundRow(rs.getString(1), rs.getString(2)));
    }

    /** 환불 요청을 시도했다고 남긴다(넘게 산 거래용). ok면 요청한 시각도 적는다 */
    void noteRefundAttempt(String route, String key, boolean ok, boolean overCapOnly) {
        jdbc.update("UPDATE iap_purchases SET refund_attempts=refund_attempts+1, refund_requested_at=CASE WHEN ? THEN coalesce(refund_requested_at, now()) ELSE refund_requested_at END, updated_at=now() WHERE route=? AND transaction_id=?"
                + (overCapOnly ? " AND over_cap" : ""), ok, route, key);
    }

    /** 다시 해도 소용없는 환불(주문 ID 없음)을 시도 상한으로 올려 대조가 다시 뽑지 않게 한다 */
    void giveUpRefund(String route, String key) {
        jdbc.update("UPDATE iap_purchases SET refund_attempts=greatest(refund_attempts, ?), updated_at=now() WHERE route=? AND transaction_id=? AND refund_requested_at IS NULL", REFUND_MAX_ATTEMPTS, route, key);
    }

    /** 지급했는데 스토어 확인을 마치지 못한 거래(정기 대조 1단계). 대상을 모르는 거래는 뺀다(일부러 소비하지 않은 것) */
    record Unconfirmed(String route, String key, String originalId, String productId, Kind kind) {}

    List<Unconfirmed> unconfirmedPurchases(int limit) {
        return jdbc.query("""
                SELECT route, transaction_id, original_id, product_id, kind FROM iap_purchases
                WHERE confirmed_at IS NULL AND state='paid' AND created_at < now() - interval '1 minute' AND created_at > now() - interval '4 days'
                  AND NOT (kind = 'product' AND target IS NULL)
                ORDER BY created_at LIMIT ?""",
                (rs, i) -> new Unconfirmed(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4), Kind.of(rs.getString(5))), limit);
    }

    // ---- 결제 의도·예약 ----

    record Reservation(String id, Instant expiresAt) {}

    /** 지난 의도를 지운다 */
    void purgeReservations(Object user) {
        jdbc.update("DELETE FROM iap_reservations WHERE user_id=? AND keep_until <= now()", user);
    }

    /** 그 대상의 (산 수량 + 살아 있는 예약 수량 + units)가 cap을 넘으면 가장 먼저 끝나는 예약까지 남은 시간(1초 이상)을, 아니면 Duration.ZERO */
    Duration checkHold(Object user, String target, int units, int paid, int cap) {
        double[] r = jdbc.queryForObject("""
                SELECT coalesce(sum(units),0)::int, coalesce(extract(epoch FROM min(expires_at) - now()),0)::float8
                FROM iap_reservations WHERE user_id=? AND target=? AND expires_at > now()""",
                (rs, i) -> new double[] {rs.getInt(1), rs.getDouble(2)}, user, target);
        if (paid + (int) r[0] + units > cap) {
            Duration w = Duration.ofNanos((long) (r[1] * 1e9));
            return w.compareTo(Duration.ofSeconds(1)) < 0 ? Duration.ofSeconds(1) : w;
        }
        return Duration.ZERO;
    }

    /** 결제 의도를 남긴다. 상한에 막히면 reservation이 null이고 wait이 남은 시간. 유저 줄을 잠근 트랜잭션 안에서 부른다 */
    record ReserveResult(Reservation reservation, Duration waitFor) {}

    ReserveResult reserve(Object user, String target, int units, int paid, int cap, Duration hold, Duration keep) {
        purgeReservations(user);
        if (cap <= 0) {
            hold = Duration.ZERO;
        } else {
            Duration wait = checkHold(user, target, units, paid, cap);
            if (!wait.isZero()) return new ReserveResult(null, wait);
        }
        Reservation r = named.queryForObject("""
                INSERT INTO iap_reservations(id, user_id, target, units, expires_at, keep_until)
                VALUES(CAST(:id AS uuid),:user,:target,:units, now() + make_interval(secs => CAST(:hold AS float8)), now() + make_interval(secs => CAST(:keep AS float8)))
                RETURNING id::text, expires_at""",
                p().addValue("id", UUID.randomUUID().toString()).addValue("user", user).addValue("target", target).addValue("units", units)
                        .addValue("hold", hold.toNanos() / 1e9).addValue("keep", keep.toNanos() / 1e9),
                (rs, i) -> new Reservation(rs.getString(1), instant(rs, "expires_at")));
        return new ReserveResult(r, Duration.ZERO);
    }

    void releaseReservation(Object user, String id) {
        jdbc.update("DELETE FROM iap_reservations WHERE user_id=? AND id::text=lower(?)", user, id == null ? "" : id);
    }

    /** 결제 의도를 보고 거래의 대상을 찾는 시간 폭(보호자 승인 24시간, 구글 현금 결제 48시간을 덮는다) */
    static final Duration INTENT_LEAD = Duration.ofHours(72);

    record Intent(String id, String target, boolean known) {}

    /** 이 거래를 위해 남긴 결제 의도를 찾는다(Go의 iapIntentTarget과 같은 순서). 지우지는 않는다 */
    Intent intentTarget(Object user, String reservation, int units, Instant purchasedAt) {
        OffsetDateTime at = ts(purchasedAt);
        if (reservation != null && !reservation.isEmpty()) {
            List<Intent> l = named.query("""
                    SELECT id::text, target FROM iap_reservations WHERE user_id=:user AND id::text=lower(:res)
                      AND (CAST(:at AS timestamptz) IS NULL OR created_at <= CAST(:at AS timestamptz) + interval '1 minute')""",
                    p().addValue("user", user).addValue("res", reservation).addValue("at", at), (rs, i) -> new Intent(rs.getString(1), rs.getString(2), true));
            if (!l.isEmpty()) return l.get(0);
        }
        record Cand(String id, String target, boolean same) {}
        List<Cand> found = named.query("""
                SELECT id::text, target, units = :units FROM iap_reservations
                WHERE user_id=:user AND keep_until > now()
                  AND (CAST(:at AS timestamptz) IS NULL OR created_at BETWEEN CAST(:at AS timestamptz) - make_interval(secs => CAST(:lead AS float8)) AND CAST(:at AS timestamptz) + interval '1 minute')
                ORDER BY units = :units DESC, created_at DESC, id DESC LIMIT 20""",
                p().addValue("user", user).addValue("units", units).addValue("at", at).addValue("lead", INTENT_LEAD.toSeconds()),
                (rs, i) -> new Cand(rs.getString(1), rs.getString(2), rs.getBoolean(3)));
        if (found.isEmpty()) return new Intent("", "", false);
        // 같은 수량이 있으면 그 묶음만(앞에 모여 있다), 없으면 전부. 묶음 안의 대상이 하나여야 쓴다
        for (Cand c : found) {
            if (c.same() != found.get(0).same()) break;
            if (!c.target().equals(found.get(0).target())) return new Intent("", "", false);
        }
        return new Intent(found.get(0).id(), found.get(0).target(), true);
    }

    static String lower(String s) { return s == null ? "" : s.toLowerCase(Locale.ROOT); }
}
