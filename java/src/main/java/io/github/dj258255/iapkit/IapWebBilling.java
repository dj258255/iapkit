package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.pay.Biller;
import io.github.dj258255.iapkit.pay.BillingChargeRequest;
import io.github.dj258255.iapkit.pay.BillingKey;
import io.github.dj258255.iapkit.pay.Payment;
import io.github.dj258255.iapkit.pay.PaymentException;
import io.github.dj258255.iapkit.pay.PaymentProvider;
import io.github.dj258255.iapkit.pay.SubscriptionProvider;
import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.function.BooleanSupplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 정기 결제(빌링키, spec.md 16.6, Go판 billing.go). 구독 상태는 스토어 구독과 같은 iap_subscriptions 한 줄이다
 * (route = 공급자, original_id = 서버가 만든 구독 번호). 회차마다 iap_payments 한 줄과 원장 줄 하나가 생기고,
 * 회차 결제는 한 번 결제와 같은 전이 함수({@link IapWebPay#apply})를 탄다. 공급자가 갱신하는 구독은 {@link IapWebProviderSubs}가 맡는다.
 */
class IapWebBilling implements IapWebSubs {
    private static final Logger log = LoggerFactory.getLogger(IapWebBilling.class);
    /** 만료보다 이만큼 먼저 건다 */
    static final Duration LEAD = Duration.ofHours(24);
    /** 갱신이 거절되면 만료 뒤 이만큼 권한을 둔다 */
    static final Duration GRACE = Duration.ofHours(72);
    /** 거절 뒤 다시 거는 간격(시도마다). 다 쓰면 유예가 끝날 때 끝난다 */
    static final List<Duration> RETRY = List.of(Duration.ofHours(24), Duration.ofHours(24));
    static final int BATCH = 50;

    private final IapWeb web;
    private final IapService svc;
    /** 빌링키를 잠그는 키. 설정이 없으면 null이고 정기 결제가 꺼진다 */
    IapBillingCipher cipher;
    final IapWebProviderSubs provider;

    IapWebBilling(IapWeb web, IapBillingCipher cipher) {
        this.web = web;
        this.svc = web.svc;
        this.cipher = cipher;
        this.provider = new IapWebProviderSubs(web);
    }

    private IapLedger ledger() { return svc.ledger; }

    private Instant dbNow() {
        return ledger().jdbc.queryForObject("SELECT now()", java.sql.Timestamp.class).toInstant();
    }

    static IapApiException billingOff() { return IapService.api(404, "iap_billing_off", "정기 결제를 쓸 수 없어요"); }

    static IapApiException alreadyEntitled() {
        return IapService.api(409, "iap_already_entitled", "이미 이용 중이에요. 같은 것을 두 번 결제하지 않도록 결제하지 않았어요");
    }

    static IapApiException subscriptionEnded() { return IapService.api(409, "iap_subscription_ended", "끝난 구독이에요. 새로 구독해 주세요"); }

    private IapApiException notFound() { return svc.keyed(404, "not_found", "not_found"); }

    private record Route(PaymentProvider prov, Biller biller) {}

    private Route biller(String route) {
        PaymentProvider prov = route == null ? null : web.providers.get(route);
        if (!(prov instanceof Biller b) || cipher == null) throw billingOff();
        return new Route(prov, b);
    }

    // ---- 요금제 · 검사 ----

    @Override public Plan plan(String route, String productId, String planId) {
        IapLedger.ProductRow product = ledger().findProduct(route, productId);
        if (product == null || !product.active() || product.kind() != Kind.SUBSCRIPTION) throw svc.unknownProduct();
        List<Object[]> plans = ledger().jdbc.query("""
                SELECT count(*) OVER (), plan_id, period FROM iap_plans WHERE route=? AND product_id=? AND (?='' OR plan_id=?)
                ORDER BY plan_id LIMIT 1""", (rs, i) -> new Object[] {rs.getInt(1), rs.getString(2), rs.getString(3)},
                route, productId, planId, planId);
        // 주기를 모르거나 요금제가 여럿인데 고르지 않았다
        if (plans.isEmpty() || (int) plans.get(0)[0] > 1) throw svc.unknownProduct();
        List<Object[]> prices = ledger().jdbc.query("""
                SELECT count(*) OVER (), amount, currency FROM iap_web_prices WHERE route=? AND product_id=? AND active ORDER BY currency LIMIT 1""",
                (rs, i) -> new Object[] {rs.getInt(1), rs.getLong(2), rs.getString(3)}, route, productId);
        if (prices.isEmpty() || (int) prices.get(0)[0] > 1) throw svc.unknownProduct();
        return new Plan(productId, (String) plans.get(0)[1], product.entitlement(), (String) plans.get(0)[2],
                (long) prices.get(0)[1], (String) prices.get(0)[2]);
    }

    /** 새 구독을 열어도 되는지: 판매 중, 같은 권한이 이미 유효하지 않음(어느 경로든. 앱 안 결제와 웹 결제로 두 번 사지 않게) */
    @Override public void guard(Object user, Plan plan) {
        if (svc.props.isSalesPaused()) throw svc.keyed(409, "iap_sales_paused", "iap_sales_paused");
        // 첫 회차를 아직 모르는 웹 구독(자동 갱신 켜짐, 이용 전)이 있으면 새로 열지 않는다. 결제가 끝나기 전에는 권한이 없어 아래 검사를 지나간다
        Boolean opening = ledger().jdbc.queryForObject("""
                SELECT EXISTS(SELECT 1 FROM iap_subscriptions s
                JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
                JOIN iap_products p ON p.route=s.route AND p.product_id=s.product_id
                WHERE s.user_id=? AND s.auto_renew AND s.state='inactive' AND ws.cycle=1
                  AND (s.product_id=? OR (p.entitlement IS NOT NULL AND p.entitlement=nullif(?,''))))""",
                Boolean.class, user, plan.productId(), plan.entitlement());
        if (Boolean.TRUE.equals(opening)) throw IapWebPay.inProgress();
        if (!plan.entitlement().isEmpty() && ledger().entitlements(user).contains(plan.entitlement())) throw alreadyEntitled();
    }

    // ---- POST /iap/web/billing/start ----

    record StartBody(String route, String productId, String planId) {}

    private static String str(String s) { return s == null ? "" : s; }

    IapReply start(Object user, StartBody body) {
        Route r = biller(body.route());
        String route = r.prov().route();
        Plan plan = plan(route, str(body.productId()), str(body.planId()));
        guard(user, plan);
        String ref = cipher.customerRef(route, user);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("customerRef", ref);
        out.put("params", r.biller().billingParams(ref));
        out.put("productId", plan.productId());
        out.put("planId", plan.planId());
        out.put("period", plan.period());
        out.put("amount", plan.amount());
        out.put("currency", plan.currency());
        return IapReply.ok(out);
    }

    // ---- POST /iap/web/billing/confirm ----

    record ConfirmBody(String route, String productId, String planId, String customerRef, Map<String, String> params, Long billingKeyId,
                       String termsVersion) {
        @Override public String toString() { return "ConfirmBody[route=" + route + " product=" + productId + "]"; }
    }

    IapReply confirm(Object user, ConfirmBody body) {
        String terms = str(body.termsVersion());
        Map<String, String> params = body.params() == null ? Map.of() : body.params();
        if (terms.isEmpty() || terms.length() > 64 || params.size() > IapWebPay.MAX_PARAMS) throw svc.bad();
        for (var e : params.entrySet()) {
            if (e.getKey().length() > 64 || e.getValue() == null || e.getValue().length() > IapWebPay.MAX_PARAM_VALUE) throw svc.bad();
        }
        Route r = biller(body.route());
        String route = r.prov().route();
        if (!svc.allow(user)) throw svc.tooMany();
        Plan plan = plan(route, str(body.productId()), str(body.planId()));
        guard(user, plan);

        // 카드: 새로 등록하거나 등록한 카드를 쓴다
        long cardId = body.billingKeyId() == null ? 0 : body.billingKeyId();
        if (cardId == 0) {
            String ref = str(body.customerRef());
            if (!ref.equals(cipher.customerRef(route, user))) {
                // 남의 고객 참조로 등록한 카드를 이 계정에 붙이지 않는다
                throw IapService.api(400, "iap_billing_customer", "카드 등록 정보가 맞지 않아요. 처음부터 다시 등록해 주세요");
            }
            BillingKey key;
            try {
                key = web.provider("issue billing key", () -> r.biller().issueBillingKey(ref, params));
            } catch (PaymentException e) {
                if (e.isFinal()) {
                    log.info("iap billing issue rejected: route={} code={}", route, e.code());
                    throw IapService.api(422, "iap_billing_rejected", "카드를 등록하지 못했어요. 다른 카드로 다시 시도해 주세요");
                }
                log.warn("iap billing issue failed: route={} status={}", route, e.status());
                throw IapWebPay.providerDown();
            } catch (RuntimeException e) {
                log.warn("iap billing issue failed: route={} err={}", route, IapWeb.brief(e));
                throw IapWebPay.providerDown();
            }
            IapBillingCipher.Sealed sealed = cipher.seal(route, key.customerRef(), key.key());
            cardId = IapWeb.kept(() -> ledger().jdbc.queryForObject("""
                    INSERT INTO iap_billing_keys(user_id, route, customer_ref, key_cipher, key_id, card_last4, card_issuer)
                    VALUES(?,?,?,?,?,nullif(?,''),nullif(?,'')) RETURNING id""", Long.class,
                    user, route, key.customerRef(), sealed.data(), sealed.keyId(), str(key.cardLast4()), str(key.cardIssuer())));
        }

        // 구독 줄을 만들고 첫 회차를 건다. 구독은 첫 결제가 될 때까지 inactive다
        String orig = "ws_" + UUID.randomUUID().toString().replace("-", "");
        long card = cardId;
        svc.inTx(() -> {
            ledger().lockUser(user);
            guard(user, plan); // 잠근 뒤 한 번 더(두 창에서 동시에 연 경우)
            Boolean owned = ledger().jdbc.queryForObject("SELECT EXISTS(SELECT 1 FROM iap_billing_keys WHERE id=? AND user_id=? AND route=? AND deleted_at IS NULL)",
                    Boolean.class, card, user, route);
            if (!Boolean.TRUE.equals(owned)) throw notFound();
            IapLedger.Sub sub = new IapLedger.Sub();
            sub.route = route;
            sub.originalId = orig;
            sub.productId = plan.productId();
            sub.planId = plan.planId();
            sub.env = r.prov().env() == null ? Env.PRODUCTION : r.prov().env();
            sub.state = State.INACTIVE;
            sub.expiresAt = dbNow();
            sub.autoRenew = true;
            ledger().upsertSubscription(user, sub);
            ledger().jdbc.update("INSERT INTO iap_web_subscriptions(route, original_id, billing_key_id, period, next_charge_at) VALUES(?,?,?,CAST(? AS interval),now())",
                    route, orig, card, plan.period().equals("year") ? "1 year" : "1 month");
            ledger().jdbc.update("INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES(?,'terms',?,'web',?)", user, terms, route + ":" + orig);
            return null;
        });
        IapWebPay.Outcome out = charge(route, orig);
        if (out.state.equals(IapWebPay.FAILED)) {
            // 첫 회차가 거절됐다: 구독을 열지 않는다(다시 걸지 않는다). 카드는 남는다
            IapStoreCalls.uninterrupted(() -> {
                ledger().jdbc.update("UPDATE iap_subscriptions SET auto_renew=false, updated_at=now() WHERE route=? AND original_id=?", route, orig);
                ledger().jdbc.update("UPDATE iap_web_subscriptions SET next_charge_at=NULL, updated_at=now() WHERE route=? AND original_id=?", route, orig);
            });
        }
        return web.pay.replyOutcome(user, out);
    }

    // ---- 회차 결제 ----

    /** 트랜잭션에서 정한 것: 이미 있는 결과(done)거나, 가격이 없거나(noPrice), 이제 걸 회차 */
    private record Prepared(IapWebPay.Outcome done, IapPayRow row, String idempotencyKey, String customerRef, byte[] sealed,
                            String keyId, int attempt, String noPrice) {
        static Prepared done(IapWebPay.Outcome out) { return new Prepared(out, null, null, null, null, null, 0, null); }
    }

    private static IapWebPay.Outcome nothing() { return new IapWebPay.Outcome("", null); }

    private IapPayRow lastPay(String route, String orig, String andState) {
        List<IapPayRow> l = ledger().jdbc.query("SELECT " + IapPayRow.COLS + " FROM iap_payments WHERE route=? AND subscription_id=? "
                + andState + " ORDER BY id DESC LIMIT 1", IapPayRow::map, route, orig);
        return l.isEmpty() ? null : l.get(0);
    }

    private static IapWebPay.Outcome of(IapPayRow row) { return new IapWebPay.Outcome(row.state(), row); }

    /**
     * 구독 한 회차를 건다. 결제 줄을 unknown으로 먼저 적고(커밋), 공급자를 부르고, 결과를 전이 함수에 넣는다.
     * 진행 중인 회차 결제가 있으면 새로 걸지 않고 그 줄을 돌려준다
     */
    IapWebPay.Outcome charge(String route, String orig) {
        Route r = biller(route);
        List<Object> owner = ledger().jdbc.query("SELECT user_id FROM iap_subscriptions WHERE route=? AND original_id=?", (rs, i) -> rs.getObject(1), route, orig);
        if (owner.isEmpty() || owner.get(0) == null) return nothing(); // 탈퇴한 계정. 걸지 않는다
        Object user = owner.get(0);
        Prepared p = svc.inTx(() -> prepare(user, route, orig));
        if (p.noPrice() != null) {
            web.pay.alert("web subscription has no price: route=" + route + " product=" + p.noPrice());
            return nothing();
        }
        if (p.done() != null) return p.done();
        IapPayRow row = p.row();
        String key;
        try {
            key = cipher.open(route, p.customerRef(), p.sealed(), p.keyId());
        } catch (IllegalStateException e) {
            web.pay.alert("web subscription billing key unreadable: route=" + route + " sub=" + orig + " key_id=" + p.keyId());
            ledger().jdbc.update("UPDATE iap_payments SET state='failed', provider_state='key_unreadable', check_after=NULL, updated_at=now() WHERE id=?", row.id());
            return new IapWebPay.Outcome(IapWebPay.FAILED, row);
        }
        BillingChargeRequest req = new BillingChargeRequest(key, p.customerRef(), row.orderId(), row.productId(), row.amount(), row.currency(), p.idempotencyKey());
        Payment got;
        try {
            got = web.provider("charge billing key", () -> r.biller().chargeBillingKey(req));
        } catch (PaymentException e) {
            if (!e.isFinal()) return unknown(route, orig, row, "status " + e.status());
            String state = e.permanent() ? "permanent:" + e.code() : e.code();
            log.info("iap billing declined: route={} sub={} attempt={} code={}", route, orig, p.attempt(), e.code());
            IapStoreCalls.uninterrupted(() -> ledger().jdbc.update(
                    "UPDATE iap_payments SET state='failed', provider_state=?, check_after=NULL, updated_at=now() WHERE id=? AND state='unknown'", state, row.id()));
            return new IapWebPay.Outcome(IapWebPay.FAILED, row);
        } catch (RuntimeException e) {
            return unknown(route, orig, row, IapWeb.brief(e));
        }
        return IapWeb.kept(() -> web.pay.apply(row.id(), got));
    }

    private IapWebPay.Outcome unknown(String route, String orig, IapPayRow row, String why) {
        log.warn("iap billing unknown (will check): route={} sub={} order={} err={}", route, orig, row.orderId(), why);
        return new IapWebPay.Outcome(IapWebPay.UNKNOWN, row);
    }

    private Prepared prepare(Object user, String route, String orig) {
        ledger().lockUser(user);
        IapPayRow open = lastPay(route, orig, "AND state IN ('pending','unknown')");
        if (open != null) return Prepared.done(of(open));
        List<Object[]> due = ledger().jdbc.query("""
                SELECT s.product_id, s.env, ws.cycle, ws.retry_count, k.customer_ref, k.key_cipher, k.key_id
                FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
                JOIN iap_billing_keys k ON k.id=ws.billing_key_id AND k.deleted_at IS NULL
                WHERE s.route=? AND s.original_id=? AND s.auto_renew AND ws.next_charge_at <= now()
                FOR UPDATE OF ws""", (rs, i) -> new Object[] {rs.getString(1), rs.getString(2), rs.getInt(3), rs.getInt(4), rs.getString(5),
                rs.getBytes(6), rs.getString(7)}, route, orig);
        if (due.isEmpty()) {
            // 걸 때가 아니다(다른 곳이 방금 걸었다, 해지했다, 카드가 지워졌다). 마지막 회차 결제가 있으면 그 결과를 준다
            IapPayRow last = lastPay(route, orig, "");
            return Prepared.done(last == null ? nothing() : of(last));
        }
        Object[] d = due.get(0);
        String productId = (String) d[0], env = (String) d[1];
        int cycle = (int) d[2], attempt = (int) d[3] + 1;
        List<Object[]> prices = ledger().jdbc.query("SELECT amount, currency FROM iap_web_prices WHERE route=? AND product_id=? AND active ORDER BY currency LIMIT 1",
                (rs, i) -> new Object[] {rs.getLong(1), rs.getString(2)}, route, productId);
        if (prices.isEmpty()) {
            log.warn("iap billing: no web price, renewal skipped: route={} sub={}", route, orig);
            ledger().jdbc.update("UPDATE iap_web_subscriptions SET next_charge_at=now()+interval '1 hour', updated_at=now() WHERE route=? AND original_id=?", route, orig);
            return new Prepared(null, null, null, null, null, null, 0, productId);
        }
        long amount = (long) prices.get(0)[0];
        String currency = (String) prices.get(0)[1];
        String orderId = "b_" + UUID.randomUUID().toString().replace("-", "");
        Long id = ledger().jdbc.queryForObject("""
                INSERT INTO iap_payments(route, order_id, user_id, product_id, units, env, amount, currency, state, subscription_id, attempt,
                  check_after, expires_at)
                VALUES(?,?,?,?,1,?,?,?,'unknown',?,?, now()+interval '5 minutes', now()+make_interval(hours => ?)) RETURNING id""",
                Long.class, route, orderId, user, productId, env, amount, currency, orig, attempt, IapWebPay.UNKNOWN_HOURS);
        IapPayRow row = new IapPayRow(id, route, orderId, user, productId, "", 1, env, amount, currency, IapWebPay.UNKNOWN, "", null, null, orig, 0, false);
        return new Prepared(null, row, "renew:" + orig + ":" + cycle + ":" + attempt, (String) d[4], (byte[]) d[5], (String) d[6], attempt, null);
    }

    // ---- 전이 함수가 부르는 지급 ----

    /** 회차 결제를 지급한다: 원장 줄, 구독 기간 연장, 다음 회차 일정 */
    @Override public Long grantBilled(IapPayRow row, Payment p) {
        Instant at = p.approvedAt == null ? Instant.now() : p.approvedAt;
        List<Object[]> l = ledger().jdbc.query("""
                SELECT greatest(s.expires_at, ?) AS started, greatest(s.expires_at, ?) + ws.period AS ended, s.plan_id, s.auto_renew
                FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
                WHERE s.route=? AND s.original_id=?""",
                (rs, i) -> new Object[] {IapLedger.instant(rs, "started"), IapLedger.instant(rs, "ended"), rs.getString(3), rs.getBoolean(4)},
                IapLedger.ts(at), IapLedger.ts(at), row.route(), row.subscriptionId());
        if (l.isEmpty()) throw new IllegalStateException("iap billing: subscription missing for " + row.orderId());
        Instant start = (Instant) l.get(0)[0], end = (Instant) l.get(0)[1];
        boolean autoRenew = (boolean) l.get(0)[3];
        Purchase pur = IapWebPay.purchase(row, p.providerKey, row.subscriptionId(), at, "");
        pur.servicePeriodStart = start;
        pur.servicePeriodEnd = end;
        pur.expiresAt = end; // 결제 완료 고지의 만료일
        boolean inserted = ledger().recordPurchase(row.user(), Kind.SUBSCRIPTION, pur, false);
        Long id = ledger().jdbc.queryForObject("SELECT id FROM iap_purchases WHERE route=? AND transaction_id=?", Long.class, row.route(), p.providerKey);
        if (!inserted || row.user() == null) return id;
        IapNotices.SubBefore before = svc.notices.subBefore(row.route(), row.subscriptionId());
        IapLedger.Sub sub = new IapLedger.Sub();
        sub.route = row.route();
        sub.originalId = row.subscriptionId();
        sub.productId = row.productId();
        sub.planId = (String) l.get(0)[2];
        sub.env = Env.of(row.env());
        sub.state = State.PAID;
        sub.expiresAt = end;
        sub.autoRenew = autoRenew;
        sub.latestTxnId = p.providerKey;
        ledger().upsertSubscription(row.user(), sub);
        svc.notices.subscriptionChange(row.user(), before, sub, Instant.now());
        svc.notices.purchaseDone(row.user(), Kind.SUBSCRIPTION, pur, 0, "");
        ledger().jdbc.update("""
                UPDATE iap_web_subscriptions SET cycle=cycle+1, retry_count=0,
                next_charge_at=CASE WHEN ? THEN CAST(? AS timestamptz) END, updated_at=now() WHERE route=? AND original_id=?""",
                autoRenew, IapLedger.ts(end.minus(LEAD)), row.route(), row.subscriptionId());
        return id;
    }

    @Override public Long grantProvider(IapPayRow row, Payment p) { return provider.grant(row, p); }

    @Override public void sync(String route, String subscriptionId) { provider.sync(route, subscriptionId); }

    /** 구독 줄의 지금 값 */
    record Line(String productId, String planId, String env, String latest, Instant expires, Instant grace, State state) {
        IapLedger.Sub sub(String route, String orig) {
            IapLedger.Sub s = new IapLedger.Sub();
            s.route = route;
            s.originalId = orig;
            s.productId = productId;
            s.planId = planId;
            s.env = Env.of(env);
            s.latestTxnId = latest;
            s.expiresAt = expires;
            s.graceUntil = grace;
            s.state = state;
            return s;
        }
    }

    static Line line(IapLedger ledger, String route, String orig) {
        return ledger.jdbc.queryForObject("""
                SELECT product_id, plan_id, env, coalesce(latest_transaction_id,'') AS latest, expires_at, grace_until, state
                FROM iap_subscriptions WHERE route=? AND original_id=?""",
                (rs, i) -> new Line(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4), IapLedger.instant(rs, "expires_at"),
                        IapLedger.instant(rs, "grace_until"), State.of(rs.getString("state"))), route, orig);
    }

    /** 지금 회차의 결제가 전액 취소되면 구독을 끝낸다(revoked, 자동 갱신 끔) */
    @Override public void refunded(IapPayRow row) {
        IapNotices.SubBefore before = svc.notices.subBefore(row.route(), row.subscriptionId());
        if (!before.found()) return;
        Line l = line(ledger(), row.route(), row.subscriptionId());
        if (!l.latest().equals(row.providerKey())) return; // 지난 회차의 환불. 지금 기간은 그대로
        IapLedger.Sub sub = l.sub(row.route(), row.subscriptionId());
        sub.state = State.REVOKED;
        sub.graceUntil = null;
        sub.autoRenew = false;
        ledger().upsertSubscription(before.user(), sub);
        ledger().jdbc.update("UPDATE iap_web_subscriptions SET next_charge_at=NULL, updated_at=now() WHERE route=? AND original_id=?",
                row.route(), row.subscriptionId());
        svc.notices.subscriptionChange(before.user(), before, sub, Instant.now());
    }

    // ---- 정기 처리 ----

    private record Failed(String route, String orig, String state, String providerState, int attempt) {}

    /** 거절을 세고 다음 시도를 정하고, 때가 된 회차를 걸고, 유예가 끝난 구독을 끝낸다 */
    int sweep(BooleanSupplier over) {
        List<String> routes = web.providers.entrySet().stream().filter(e -> e.getValue() instanceof Biller).map(Map.Entry::getKey).toList();
        if (routes.isEmpty() || cipher == null) return 0;
        var params = IapWeb.routesParam(routes.toArray(String[]::new)).addValue("batch", BATCH);
        int n = 0;
        // 1. 끝난 회차 결제(거절 · 기한 지남)를 센다. 진행 중인 결제가 없고, 마지막 결제의 시도가 센 수보다 크면 아직 안 센 것이다
        List<Failed> fails = ledger().named.query("""
                SELECT ws.route, ws.original_id, p.state, coalesce(p.provider_state,''), p.attempt
                FROM iap_web_subscriptions ws
                JOIN LATERAL (SELECT state, provider_state, attempt FROM iap_payments x WHERE x.route=ws.route AND x.subscription_id=ws.original_id
                    ORDER BY x.id DESC LIMIT 1) p ON true
                WHERE ws.route IN (:routes) AND p.state IN ('failed','expired','conflicted') AND p.attempt > ws.retry_count
                LIMIT :batch""", params,
                (rs, i) -> new Failed(rs.getString(1), rs.getString(2), rs.getString(3), rs.getString(4), rs.getInt(5)));
        for (Failed f : fails) {
            if (over.getAsBoolean()) return n;
            // 결과를 끝내 모른 회차(expired)는 다시 걸지 않는다: 첫 결제가 사실은 됐을 수 있다(사람이 본다)
            boolean stop = !f.state().equals(IapWebPay.FAILED) || f.providerState().startsWith("permanent:")
                    || f.providerState().equals("key_unreadable") || f.attempt() > RETRY.size();
            if (!f.state().equals(IapWebPay.FAILED)) {
                web.pay.alert("web subscription renewal result unknown, not retried: route=" + f.route() + " sub=" + f.orig());
            }
            svc.inTx(() -> {
                failed(f.route(), f.orig(), f.attempt(), stop);
                return null;
            });
            n++;
        }

        // 2. 때가 된 회차를 건다
        List<String[]> due = ledger().named.query("""
                SELECT ws.route, ws.original_id FROM iap_web_subscriptions ws
                JOIN iap_subscriptions s ON s.route=ws.route AND s.original_id=ws.original_id
                WHERE ws.route IN (:routes) AND ws.next_charge_at <= now() AND s.auto_renew AND s.user_id IS NOT NULL AND s.state IN ('paid','inactive')
                  AND ws.billing_key_id IS NOT NULL
                  AND NOT EXISTS (SELECT 1 FROM iap_payments x WHERE x.route=ws.route AND x.subscription_id=ws.original_id AND x.state IN ('pending','unknown'))
                ORDER BY ws.next_charge_at LIMIT :batch""", params, (rs, i) -> new String[] {rs.getString(1), rs.getString(2)});
        for (String[] d : due) {
            if (over.getAsBoolean()) return n;
            try {
                charge(d[0], d[1]);
            } catch (RuntimeException e) {
                log.warn("iap billing charge error: route={} sub={} err={}", d[0], d[1], IapWeb.brief(e));
            }
            n++;
        }

        // 3. 유예가 끝났는데 결제되지 않은 구독을 끝낸다(inactive, 만료 고지)
        List<String[]> ended = ledger().named.query("""
                SELECT s.route, s.original_id FROM iap_subscriptions s
                JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
                WHERE s.route IN (:routes) AND s.state='paid' AND s.grace_until IS NOT NULL AND s.grace_until <= now()
                  AND NOT EXISTS (SELECT 1 FROM iap_payments x WHERE x.route=s.route AND x.subscription_id=s.original_id AND x.state IN ('pending','unknown'))
                LIMIT :batch""", params, (rs, i) -> new String[] {rs.getString(1), rs.getString(2)});
        for (String[] e : ended) {
            svc.inTx(() -> {
                end(e[0], e[1]);
                return null;
            });
            n++;
        }

        // 4. 웹 구독의 갱신 예정 고지(T4)를 증적에도 남긴다
        ledger().named.update("""
                INSERT INTO iap_consents(user_id, kind, version, channel, ref)
                SELECT n.user_id, 'recurring_notice', n.template || ':' || n.template_version, 'server', n.dedupe_key FROM iap_notices n
                WHERE n.kind='renewal_upcoming' AND n.params->>'route' IN (:routes) AND n.created_at > now() - interval '30 days'
                  AND NOT EXISTS (SELECT 1 FROM iap_consents c WHERE c.user_id=n.user_id AND c.kind='recurring_notice' AND c.ref=n.dedupe_key)""",
                params);
        return n;
    }

    /** 구독 주인의 잠금을 잡는다. 결제 전이와 같은 순서(사용자 → 구독)로 잠가 교착을 피한다 */
    static void lockOwner(IapLedger ledger, String route, String orig) {
        List<Object> owner = ledger.jdbc.query("SELECT user_id FROM iap_subscriptions WHERE route=? AND original_id=?", (rs, i) -> rs.getObject(1), route, orig);
        if (!owner.isEmpty() && owner.get(0) != null) ledger.lockUser(owner.get(0));
    }

    /** 거절된 회차를 센다. 갱신(이미 이용 중)이면 유예를 열고 다음 시도를 정한다. 첫 회차면 구독을 열지 않는다 */
    private void failed(String route, String orig, int attempt, boolean stop) {
        lockOwner(ledger(), route, orig);
        IapNotices.SubBefore before = svc.notices.subBefore(route, orig);
        if (!before.found()) return;
        Line l = line(ledger(), route, orig);
        List<Object[]> ws = ledger().jdbc.query("SELECT cycle, retry_count FROM iap_web_subscriptions WHERE route=? AND original_id=? FOR UPDATE",
                (rs, i) -> new Object[] {rs.getInt(1), rs.getInt(2)}, route, orig);
        // 다른 서버가 먼저 셌으면 끝낸다
        if (ws.isEmpty() || (int) ws.get(0)[1] >= attempt) return;
        Instant next = null;
        if ((int) ws.get(0)[0] == 1 || before.state() != State.PAID) {
            // 첫 회차(아직 이용한 적 없음)나 이미 끝난 구독: 다시 걸지 않는다
            ledger().jdbc.update("UPDATE iap_subscriptions SET auto_renew=false, updated_at=now() WHERE route=? AND original_id=?", route, orig);
        } else {
            Instant grace = l.grace() != null ? l.grace() : l.expires().plus(GRACE);
            if (!stop && before.autoRenew()) {
                Instant t = dbNow().plus(RETRY.get(attempt - 1));
                if (t.isBefore(grace)) next = t;
            }
            IapLedger.Sub sub = l.sub(route, orig);
            sub.state = State.PAID;
            sub.graceUntil = grace;
            sub.autoRenew = before.autoRenew();
            ledger().upsertSubscription(before.user(), sub);
            svc.notices.subscriptionChange(before.user(), before, sub, Instant.now());
        }
        ledger().jdbc.update("UPDATE iap_web_subscriptions SET retry_count=?, next_charge_at=?, updated_at=now() WHERE route=? AND original_id=?",
                attempt, IapLedger.ts(next), route, orig);
    }

    /** 유예가 끝난 구독을 끝낸다 */
    private void end(String route, String orig) {
        lockOwner(ledger(), route, orig);
        IapNotices.SubBefore before = svc.notices.subBefore(route, orig);
        if (!before.found()) return;
        IapLedger.Sub sub = line(ledger(), route, orig).sub(route, orig);
        sub.state = State.INACTIVE;
        sub.graceUntil = null;
        sub.autoRenew = false;
        ledger().upsertSubscription(before.user(), sub);
        svc.notices.subscriptionChange(before.user(), before, sub, Instant.now());
        ledger().jdbc.update("UPDATE iap_web_subscriptions SET next_charge_at=NULL, updated_at=now() WHERE route=? AND original_id=?", route, orig);
    }

    // ---- 카드와 구독 ----

    IapReply list(Object user) {
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("cards", IapAdminController.rows(ledger().jdbc, """
                SELECT k.id, k.route, k.card_last4 AS "cardLast4", k.card_issuer AS "cardIssuer", k.created_at AS "createdAt",
                  EXISTS(SELECT 1 FROM iap_web_subscriptions ws JOIN iap_subscriptions s ON s.route=ws.route AND s.original_id=ws.original_id
                    WHERE ws.billing_key_id=k.id AND s.auto_renew) AS "inUse"
                FROM iap_billing_keys k WHERE k.user_id=? AND k.deleted_at IS NULL ORDER BY k.id DESC""", user));
        // 웹 구독: 키트가 갱신하는 것(빌링키)과 공급자가 갱신하는 것(Stripe Billing). renewedBy로 나눈다
        String marks = String.join(",", Collections.nCopies(web.providers.size(), "?"));
        List<Object> args = new ArrayList<>(List.of(user));
        args.addAll(web.providers.keySet());
        out.put("subscriptions", IapAdminController.rows(ledger().jdbc, """
                SELECT s.route, s.original_id AS "originalId", s.product_id AS "productId", s.state, s.expires_at AS "expiresAt",
                  s.grace_until AS "graceUntil", s.auto_renew AS "autoRenew", ws.next_charge_at AS "nextChargeAt", ws.billing_key_id AS "cardId",
                  ws.retry_count AS "retries", CASE WHEN ws.original_id IS NULL THEN 'provider' ELSE 'kit' END AS "renewedBy"
                FROM iap_subscriptions s LEFT JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
                WHERE s.user_id=? AND (s.state='paid' OR s.auto_renew) AND s.route IN (""" + marks + ") ORDER BY s.created_at DESC", args.toArray()));
        return IapReply.ok(out);
    }

    record OriginalBody(String originalId) {}

    private static IapReply renewalReply(String orig, boolean on, Instant expires) {
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("originalId", orig);
        out.put("autoRenew", on);
        out.put("expiresAt", IapLedger.stamp(expires));
        return IapReply.ok(out);
    }

    /** 해지(on=false)와 해지 취소(on=true) */
    IapReply autoRenew(Object user, OriginalBody body, boolean on) {
        String orig = str(body.originalId());
        // 공급자가 갱신하는 구독(갱신 일정 줄이 없음)이면 공급자에 해지를 건다
        List<Object[]> found = ledger().jdbc.query("""
                SELECT s.route, EXISTS(SELECT 1 FROM iap_web_subscriptions ws WHERE ws.route=s.route AND ws.original_id=s.original_id)
                FROM iap_subscriptions s WHERE s.original_id=? AND s.user_id=?""", (rs, i) -> new Object[] {rs.getString(1), rs.getBoolean(2)}, orig, user);
        if (found.isEmpty()) throw notFound();
        String route = (String) found.get(0)[0];
        if (!(boolean) found.get(0)[1]) {
            if (!(web.providers.get(route) instanceof SubscriptionProvider)) throw notFound(); // 스토어 구독은 스토어에서 해지한다
            var ps = provider.autoRenew(user, route, orig, on);
            if (on && !ps.autoRenew) throw subscriptionEnded();
            return renewalReply(orig, ps.autoRenew, line(ledger(), route, orig).expires());
        }
        return svc.inTx(() -> {
            ledger().lockUser(user);
            List<Object[]> l = ledger().jdbc.query("""
                    SELECT s.route, s.expires_at > now() FROM iap_subscriptions s
                    JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
                    WHERE s.original_id=? AND s.user_id=?""", (rs, i) -> new Object[] {rs.getString(1), rs.getBoolean(2)}, orig, user);
            if (l.isEmpty()) throw notFound();
            String kitRoute = (String) l.get(0)[0];
            IapNotices.SubBefore before = svc.notices.subBefore(kitRoute, orig);
            Line line = line(ledger(), kitRoute, orig);
            if (on && (line.state() != State.PAID || !(boolean) l.get(0)[1])) throw subscriptionEnded();
            if (before.autoRenew() != on) {
                IapLedger.Sub sub = line.sub(kitRoute, orig);
                sub.autoRenew = on;
                ledger().upsertSubscription(user, sub);
                svc.notices.subscriptionChange(user, before, sub, Instant.now());
                ledger().jdbc.update("UPDATE iap_web_subscriptions SET next_charge_at=?, updated_at=now() WHERE route=? AND original_id=?",
                        IapLedger.ts(on ? line.expires().minus(LEAD) : null), kitRoute, orig);
                if (!on) {
                    ledger().jdbc.update("INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES(?,'cancel','auto_renew_off','web',?)",
                            user, kitRoute + ":" + orig);
                }
            }
            return renewalReply(orig, on, line.expires());
        });
    }

    private record Card(String route, String customerRef, byte[] sealed, String keyId, boolean inUse) {}

    void deleteCard(Object user, long id) {
        List<Card> l = ledger().jdbc.query("""
                SELECT k.route, k.customer_ref, k.key_cipher, k.key_id,
                  EXISTS(SELECT 1 FROM iap_web_subscriptions ws JOIN iap_subscriptions s ON s.route=ws.route AND s.original_id=ws.original_id
                    WHERE ws.billing_key_id=k.id AND s.auto_renew)
                FROM iap_billing_keys k WHERE k.id=? AND k.user_id=? AND k.deleted_at IS NULL""",
                (rs, i) -> new Card(rs.getString(1), rs.getString(2), rs.getBytes(3), rs.getString(4), rs.getBoolean(5)), id, user);
        if (l.isEmpty()) throw notFound();
        Card card = l.get(0);
        if (card.inUse()) throw IapService.api(409, "iap_billing_in_use", "자동 갱신 중인 구독이 쓰는 카드예요. 구독을 해지한 뒤 지워 주세요");
        if (web.providers.get(card.route()) instanceof Biller b && cipher != null) {
            String key = null;
            try {
                key = cipher.open(card.route(), card.customerRef(), card.sealed(), card.keyId());
            } catch (IllegalStateException e) {
                // 풀 수 없으면 공급자 쪽은 지우지 못한다. 암호문만 비운다
                log.warn("iap billing key unreadable on delete: route={} card={} key_id={}", card.route(), id, card.keyId());
            }
            if (key != null) {
                String plain = key;
                try {
                    web.provider("delete billing key", () -> {
                        b.deleteBillingKey(plain, card.customerRef());
                        return Boolean.TRUE;
                    });
                } catch (RuntimeException e) {
                    log.warn("iap billing key delete failed: route={} card={} err={}", card.route(), id, IapWeb.brief(e));
                    throw IapWebPay.providerDown();
                }
            }
        }
        // 암호문은 지운다(빈 값). 줄은 남긴다(지난 회차 결제가 가리킨다)
        IapStoreCalls.uninterrupted(() -> ledger().jdbc.update(
                "UPDATE iap_billing_keys SET deleted_at=now(), key_cipher=''::bytea WHERE id=? AND deleted_at IS NULL", id));
    }

    record ConsentBody(String kind, String version, String ref, String channel) {}

    /** 앱이 보인 동의 · 고지를 남긴다(spec.md 16.15). 줄을 고치거나 지우지 않는다 */
    IapReply consent(Object user, ConsentBody body) {
        String kind = str(body.kind()), version = str(body.version()), ref = str(body.ref());
        String channel = str(body.channel()).isEmpty() ? "app" : body.channel();
        if (!List.of("terms", "recurring_notice", "cancel", "withdrawal").contains(kind) || (!channel.equals("app") && !channel.equals("web"))
                || version.isEmpty() || version.length() > 64 || ref.codePointCount(0, ref.length()) > 200) {
            throw svc.bad();
        }
        Long id = ledger().jdbc.queryForObject("INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES(?,?,?,?,nullif(?,'')) RETURNING id",
                Long.class, user, kind, version, channel, ref);
        return IapReply.of(201, new LinkedHashMap<>(Map.of("id", id)));
    }
}
