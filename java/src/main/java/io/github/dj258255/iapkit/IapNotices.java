package io.github.dj258255.iapkit;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.IapLedger.Sub;
import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * 결제 고지(알림함 테이블 iap_notices) 쓰기. 고지는 "상태가 바뀐 순간"에 한 번 쓰고, 유일 키(user_id, dedupe_key)로 같은 일을 한 번만 남긴다.
 * 문구는 저장하지 않고 문구 번호와 채울 값만 남긴다. 상태를 바꾸는 같은 트랜잭션에서 부른다.
 */
class IapNotices {
    static final String PURCHASE_DONE = "purchase_done";
    static final String PAYMENT_FAILED = "payment_failed";
    static final String EXPIRED = "expired";
    static final String CANCEL_SCHEDULED = "cancel_scheduled";
    static final String SUB_REFUNDED = "subscription_refunded";
    static final String PRODUCT_OVER_CAP = "product_over_cap";
    /** 결제 재시도 중(권한 없음). 결제 수단을 확인해 달라는 안내(T16, 이슈 #14) */
    static final String BILLING_RETRY = "billing_retry";

    private static final Map<String, String> TEMPLATE = Map.of(
            PURCHASE_DONE, "T3", PAYMENT_FAILED, "T7", EXPIRED, "T8", CANCEL_SCHEDULED, "T10",
            SUB_REFUNDED, "T9", "product_refunded", "T9", PRODUCT_OVER_CAP, "T15", "renewal_upcoming", "T4", BILLING_RETRY, "T16");

    private final IapLedger ledger;
    private final ObjectMapper json;

    IapNotices(IapLedger ledger, ObjectMapper json) {
        this.ledger = ledger;
        this.json = json;
    }

    /** 고지 한 줄. 같은 일(dedupe)이 있으면 아무것도 하지 않는다. 주인이 없으면 쓰지 않는다 */
    void write(Object user, String kind, Env env, String dedupe, Map<String, Object> params) {
        if (user == null) return;
        String raw;
        try {
            raw = json.writeValueAsString(params);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException(e);
        }
        ledger.jdbc.update("INSERT INTO iap_notices (user_id, kind, template, params, env, dedupe_key) VALUES (?,?,?,?::jsonb,?,?) ON CONFLICT (user_id, dedupe_key) DO NOTHING",
                user, kind, TEMPLATE.get(kind), raw, (env == null ? Env.PRODUCTION : env).value(), dedupe);
    }

    /**
     * 결제 완료 고지에 적을 결제 시각. 고지를 쓴 시각은 서버가 거래를 확인한 때라 결제한 날과 다를 수 있다.
     * 구글 구독은 주문 조회가 실패하면 purchasedAt에 구독을 처음 시작한 시각이 남아, 갱신 결제에 쓰지 않게 null을 준다(앱은 createdAt을 쓴다)
     */
    static Instant paidAt(Kind kind, Purchase p) {
        if (kind == Kind.SUBSCRIPTION && "google".equals(p.route) && p.servicePeriodStart == null) return null;
        return p.purchasedAt;
    }

    /** 새로 지급한 구매를 알린다(T3). 한 번 사는 상품은 수량과 받은 대상을 함께 적는다 */
    void purchaseDone(Object user, Kind kind, Purchase p, int units, String target) {
        Map<String, Object> params = new LinkedHashMap<>();
        params.put("route", p.route);
        params.put("productId", p.productId);
        params.put("kind", kind.value());
        if (kind == Kind.SUBSCRIPTION) {
            params.put("expiresAt", IapLedger.stamp(p.expiresAt));
        } else {
            params.put("units", units);
            params.put("target", target);
        }
        Instant paid = paidAt(kind, p);
        if (paid != null) params.put("purchasedAt", IapLedger.stamp(paid));
        write(user, PURCHASE_DONE, p.env, "purchase_done:" + p.route + ":" + IapLedger.transactionKey(kind, p), params);
    }

    /** 대상이 정해진 구매를 알린다. 줬으면 결제 완료(T3), 상한을 넘었으면 넘김 고지(T15, 주지 않고 환불) */
    void productGrant(Object user, Purchase p, int units, String target, boolean overCap) {
        if (!overCap) {
            purchaseDone(user, Kind.PRODUCT, p, units, target);
            return;
        }
        String key = IapLedger.transactionKey(Kind.PRODUCT, p);
        Map<String, Object> params = new LinkedHashMap<>();
        params.put("route", p.route);
        params.put("productId", p.productId);
        params.put("target", target);
        params.put("units", units);
        params.put("autoRefund", false);
        write(user, PRODUCT_OVER_CAP, p.env, overCapDedupe(p.route, key), params);
    }

    static String overCapDedupe(String route, String key) { return PRODUCT_OVER_CAP + ":" + route + ":" + key; }

    /** 구독 줄을 고치기 전의 값. 고지는 이 값과 새 값이 달라진 순간에만 쓴다. billingRetry는 이 칸이 생기기 전의 줄(NULL)이면 false다 */
    record SubBefore(boolean found, Object user, State state, Instant grace, boolean autoRenew, boolean billingRetry) {}

    SubBefore subBefore(String route, String originalId) {
        List<SubBefore> l = ledger.jdbc.query("SELECT user_id, state, grace_until, auto_renew, coalesce(billing_retry, false) AS billing_retry FROM iap_subscriptions WHERE route=? AND original_id=? FOR UPDATE",
                (rs, i) -> {
                    return new SubBefore(true, rs.getObject(1), State.of(rs.getString(2)), IapLedger.instant(rs, "grace_until"), rs.getBoolean(4), rs.getBoolean(5));
                }, route, originalId);
        return l.isEmpty() ? new SubBefore(false, null, null, null, false, false) : l.get(0);
    }

    /**
     * 구독 줄이 before에서 s로 바뀌며 알릴 일이 생겼는지 보고 고지를 쓴다. 주인이 그대로인 줄에만 쓴다(Go판 iapNoteSubscriptionChange와 같다).
     * 결제 수단 확인(T16)은 결제 재시도 중이 새로 시작됐을 때 재시도 기간 하나에 한 번이다(키에 만료 시각). 이때는 만료(T8)를 쓰지 않는다.
     * 재시도가 끝나 구독이 정말 끝났을 때(재시도 중이던 줄이 재시도 없이 inactive) 만료를 쓴다. 재시도 끝에 결제가 되살아나면 갱신 결제로 T3이 나간다.
     */
    void subscriptionChange(Object user, SubBefore before, Sub s, Instant now) {
        if (!before.found() || before.user() == null || !before.user().equals(user)) return;
        String line = s.route + ":" + s.originalId;
        java.util.function.BiFunction<String, Object, Map<String, Object>> with = (k, v) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put(k, v);
            m.put("route", s.route);
            m.put("productId", s.productId);
            m.put("kind", "subscription");
            return m;
        };
        if (s.state == State.REVOKED && before.state() != State.REVOKED) {
            if (recentlyRefunded(user, line)) return;
            String txn = s.latestTxnId.isEmpty() ? IapLedger.stamp(s.expiresAt) : s.latestTxnId;
            write(user, SUB_REFUNDED, s.env, "subscription_refunded:" + line + ":" + txn, with.apply("revokedAt", IapLedger.stamp(now)));
            return;
        }
        if (s.state == State.INACTIVE && s.billingRetry) {
            if (before.billingRetry()) return; // 같은 재시도 기간이다. 이미 알렸다
            if (stillEntitled(user, s)) return;
            write(user, BILLING_RETRY, s.env, "billing_retry:" + line + ":" + IapLedger.stamp(s.expiresAt), with.apply("expiresAt", IapLedger.stamp(s.expiresAt)));
            return;
        }
        if (s.state == State.INACTIVE && (before.state() == State.PAID || before.billingRetry())) {
            if (recentlyRefunded(user, line)) return;
            if (stillEntitled(user, s)) return;
            write(user, EXPIRED, s.env, "expired:" + line + ":" + IapLedger.stamp(s.expiresAt), with.apply("expiresAt", IapLedger.stamp(s.expiresAt)));
            return;
        }
        if (s.state != State.PAID) return;
        if (s.graceUntil != null && s.graceUntil.isAfter(now) && !s.graceUntil.equals(before.grace())) {
            Map<String, Object> m = with.apply("graceUntil", IapLedger.stamp(s.graceUntil));
            m.put("expiresAt", IapLedger.stamp(s.expiresAt));
            write(user, PAYMENT_FAILED, s.env, "payment_failed:" + line + ":" + IapLedger.stamp(s.graceUntil), m);
        }
        if (before.state() == State.PAID && before.autoRenew() && !s.autoRenew && s.expiresAt.isAfter(now)) {
            write(user, CANCEL_SCHEDULED, s.env, "cancel_scheduled:" + line + ":" + IapLedger.stamp(s.expiresAt), with.apply("expiresAt", IapLedger.stamp(s.expiresAt)));
        }
    }

    boolean stillEntitled(Object user, Sub s) {
        Boolean b = ledger.jdbc.queryForObject("""
                SELECT EXISTS(SELECT 1 FROM iap_subscriptions o
                  JOIN iap_products p ON p.route=o.route AND p.product_id=o.product_id
                  WHERE o.user_id=? AND NOT (o.route=? AND o.original_id=?) AND o.state='paid' AND coalesce(o.grace_until, o.expires_at) > now()
                    AND p.entitlement = (SELECT entitlement FROM iap_products WHERE route=? AND product_id=?))""",
                Boolean.class, user, s.route, s.originalId, s.route, s.productId);
        return Boolean.TRUE.equals(b);
    }

    private boolean recentlyRefunded(Object user, String line) {
        Boolean b = ledger.jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iap_notices WHERE user_id=? AND starts_with(dedupe_key, ?) AND created_at > now() - interval '1 day')",
                Boolean.class, user, "subscription_refunded:" + line + ":");
        return Boolean.TRUE.equals(b);
    }

    int unread(Object user, boolean allowSandbox) {
        Integer n = ledger.jdbc.queryForObject("SELECT count(*)::int FROM iap_notices WHERE user_id=? AND read_at IS NULL AND (? OR env='production')", Integer.class, user, allowSandbox);
        return n == null ? 0 : n;
    }

    /**
     * 곧 갱신될 연 구독에 갱신 예정 고지(T4)를 쓴다. 쓴 줄 수를 돌려준다(Go판 iapNoteRenewals).
     * 대상: 주인이 있고, 이용 중(paid)이고, 자동 갱신이 켜져 있고, 유예 중이 아니고, 만료일(다음 결제일)이 앞으로 days일 안이고,
     * 요금제 주기가 연인 구독. 월 구독과 주기를 모르는 요금제(iap_plans에 줄이 없음)는 보내지 않는다.
     * 유일 키에 만료일이 들어 있어서 갱신될 때마다 한 번씩 쓰인다. 해지했다가 다시 켜도 같은 갱신이면 다시 쓰지 않는다.
     */
    int noteRenewals(Instant now, int days) {
        return ledger.jdbc.update("""
                INSERT INTO iap_notices (user_id, kind, template, params, env, dedupe_key)
                SELECT s.user_id, 'renewal_upcoming', 'T4',
                    jsonb_build_object('route', s.route, 'productId', s.product_id, 'period', 'year',
                        'expiresAt', to_char(s.expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')),
                    s.env,
                    'renewal_upcoming:' || s.route || ':' || s.original_id || ':' || to_char(s.expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
                FROM iap_subscriptions s
                JOIN iap_plans pl ON pl.route=s.route AND pl.product_id=s.product_id AND pl.plan_id=s.plan_id AND pl.period='year'
                WHERE s.user_id IS NOT NULL AND s.state='paid' AND s.auto_renew AND s.grace_until IS NULL
                  AND s.expires_at > ? AND s.expires_at <= ?::timestamptz + make_interval(days => ?)
                ON CONFLICT (user_id, dedupe_key) DO NOTHING""", IapLedger.ts(now), IapLedger.ts(now), days);
    }
}
