package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.pay.Currencies;
import io.github.dj258255.iapkit.pay.Payment;
import io.github.dj258255.iapkit.pay.PaymentException;
import io.github.dj258255.iapkit.pay.PaymentNotFoundException;
import io.github.dj258255.iapkit.pay.ProviderInvoice;
import io.github.dj258255.iapkit.pay.ProviderSubscription;
import io.github.dj258255.iapkit.pay.SubscriptionProvider;
import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.State;
import java.time.Instant;
import java.time.ZoneOffset;
import java.time.temporal.ChronoUnit;
import java.util.List;
import java.util.Map;
import java.util.function.BooleanSupplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 공급자가 갱신하는 구독(spec.md 16.6.1, Go판 provider_sub.go). Stripe Billing처럼 결제창에서 구독을 만들면 공급자가 주기마다 청구한다.
 * 키트는 구독을 다시 읽어(웹훅, 정기 처리) iap_subscriptions 한 줄과 원장을 맞춘다. 갱신 일정(iap_web_subscriptions)은 두지 않는다.
 */
class IapWebProviderSubs {
    private static final Logger log = LoggerFactory.getLogger(IapWebProviderSubs.class);
    static final int BATCH = 50;

    private final IapWeb web;
    private final IapService svc;

    IapWebProviderSubs(IapWeb web) {
        this.web = web;
        this.svc = web.svc;
    }

    private IapLedger ledger() { return svc.ledger; }

    private static Instant plusPeriod(Instant at, String period, int n) {
        var t = at.atOffset(ZoneOffset.UTC);
        return (period.equals("year") ? t.plusYears(n) : t.plusMonths(n)).toInstant();
    }

    /**
     * 구독 결제창의 첫 결제를 지급한다(전이 트랜잭션 안). 기간 끝은 요금제 주기로 어림하고, 알림 · 정기 처리가 다시 읽어 맞춘다
     * (트랜잭션 안에서 공급자를 부르지 않는다)
     */
    Long grant(IapPayRow row, Payment p) {
        // 원장 키를 인보이스로 맞춰야 갱신 반영이 같은 인보이스를 두 번 넣지 않는다
        if (p.invoiceId == null || p.invoiceId.isEmpty()) {
            throw new IllegalStateException("iap web: provider subscription paid without an invoice (order " + row.orderId() + ")");
        }
        Instant at = p.approvedAt == null ? Instant.now() : p.approvedAt;
        // 결제창을 열 때 고른 요금제(공급자가 돌려준 값). 요금제가 여럿인데 모르면 멈춘다(주기를 잘못 어림하지 않게)
        String chosen = p.planId == null ? "" : p.planId;
        List<Object[]> plans = ledger().jdbc.query("""
                SELECT count(*) OVER (), plan_id, period FROM iap_plans WHERE route=? AND product_id=? AND (?='' OR plan_id=?)
                ORDER BY plan_id LIMIT 1""", (rs, i) -> new Object[] {rs.getInt(1), rs.getString(2), rs.getString(3)},
                row.route(), row.productId(), chosen, chosen);
        if (plans.isEmpty() || (int) plans.get(0)[0] > 1) {
            throw new IllegalStateException("iap web: plan not known for " + row.route() + "/" + row.productId() + " (order " + row.orderId() + ")");
        }
        Instant end = plusPeriod(at, (String) plans.get(0)[2], 1);
        Recorded rec = record(row.user(), row.route(), row.env(), p.subscriptionId, row.productId(), p.invoiceId, row.amount(), row.currency(), at, at, end);
        if (!rec.inserted()) return rec.id();
        IapLedger.Sub sub = new IapLedger.Sub();
        sub.route = row.route();
        sub.originalId = p.subscriptionId;
        sub.productId = row.productId();
        sub.planId = (String) plans.get(0)[1];
        sub.env = Env.of(row.env());
        sub.state = State.PAID;
        sub.expiresAt = end;
        sub.autoRenew = true;
        sub.latestTxnId = p.invoiceId;
        // 같은 권한을 이미 다른 구독으로 쓰고 있으면(결제창을 둘 열어 둘 다 결제) 알린다. 운영자가 공급자 화면에서 하나를 해지 · 환불한다
        if (row.user() != null && svc.notices.stillEntitled(row.user(), sub)) {
            web.pay.alert("duplicate web subscription paid: route=" + row.route() + " sub=" + p.subscriptionId + " order=" + row.orderId());
        }
        // 결제 중에 계정이 지워졌어도 줄을 만든다(주인 없음, 자동 갱신 켜짐). 정기 처리가 공급자에 해지를 건다.
        // 줄이 있으면 알림이 먼저 와서 만들었다(공급자 값이 더 정확하다)
        if (!svc.notices.subBefore(row.route(), p.subscriptionId).found()) ledger().upsertSubscription(row.user(), sub);
        ledger().jdbc.update("UPDATE iap_payments SET subscription_id=? WHERE id=?", p.subscriptionId, row.id());
        return rec.id();
    }

    private record Recorded(Long id, boolean inserted) {}

    /** 구독 청구 한 번을 원장에 넣고 결제 완료 고지를 쓴다. 이미 있으면 그 줄 번호만 준다 */
    private Recorded record(Object user, String route, String env, String subId, String productId, String txn, long amount, String currency,
                            Instant at, Instant start, Instant end) {
        Integer exp = Currencies.exp(currency);
        long milli = amount * 1000;
        for (int i = 0; exp != null && i < exp; i++) milli /= 10;
        Purchase pur = new Purchase();
        pur.route = route;
        pur.transactionId = txn;
        pur.originalTransactionId = subId;
        pur.productId = productId;
        pur.state = State.PAID;
        pur.env = Env.of(env);
        pur.purchasedAt = at;
        pur.currency = currency;
        pur.priceMilli = milli;
        pur.acknowledged = true;
        // DB는 마이크로초까지 둔다. 자른 뒤에도 시작 < 끝일 때만 적는다(iap_purchase_service_period)
        if (start != null && end != null) {
            Instant s = start.truncatedTo(ChronoUnit.MICROS), e = end.truncatedTo(ChronoUnit.MICROS);
            if (e.isAfter(s)) {
                pur.servicePeriodStart = s;
                pur.servicePeriodEnd = e;
            }
        }
        pur.expiresAt = end == null ? at : end; // 결제 완료 고지의 만료일
        boolean inserted = ledger().recordPurchase(user, Kind.SUBSCRIPTION, pur, false);
        Long id = ledger().jdbc.queryForObject("SELECT id FROM iap_purchases WHERE route=? AND transaction_id=?", Long.class, route, txn);
        if (inserted && user != null) svc.notices.purchaseDone(user, Kind.SUBSCRIPTION, pur, 0, "");
        return new Recorded(id, inserted);
    }

    /** 공급자 구독을 다시 읽어 구독 줄과 원장을 맞춘다. 우리 줄이 아직 없으면(첫 결제를 지급하기 전) 아무것도 하지 않는다 */
    void sync(String route, String subId) {
        if (!(web.providers.get(route) instanceof SubscriptionProvider sp) || subId == null || subId.isEmpty()) return;
        ProviderSubscription ps;
        try {
            ps = web.provider("lookup subscription", () -> sp.getSubscription(subId));
        } catch (PaymentNotFoundException e) {
            return;
        }
        apply(route, ps);
    }

    private void apply(String route, ProviderSubscription ps) {
        IapStoreCalls.uninterrupted(() -> svc.inTx(() -> {
            applyInTx(route, ps);
            return null;
        }));
    }

    private void applyInTx(String route, ProviderSubscription ps) {
        IapWebBilling.lockOwner(ledger(), route, ps.id);
        IapNotices.SubBefore before = svc.notices.subBefore(route, ps.id);
        if (!before.found()) return;
        IapWebBilling.Line l = IapWebBilling.line(ledger(), route, ps.id);
        String latest = l.latest();
        ProviderInvoice inv = ps.invoice;
        if (inv != null && inv.paid() && inv.id() != null && !inv.id().isEmpty() && inv.amount() > 0) {
            Instant at = inv.paidAt() == null ? Instant.now() : inv.paidAt();
            // 이 인보이스가 산 기간: 공급자 기간 끝에서 한 주기 전부터 기간 끝까지
            List<String> period = ledger().jdbc.queryForList("SELECT period FROM iap_plans WHERE route=? AND product_id=? AND plan_id=?",
                    String.class, route, l.productId(), l.planId());
            Instant start = ps.periodEnd == null ? null : plusPeriod(ps.periodEnd, period.isEmpty() ? "month" : period.get(0), -1);
            Recorded rec = record(before.user(), route, l.env(), ps.id, l.productId(), inv.id(), inv.amount(), inv.currency(), at, start, ps.periodEnd);
            if (rec.inserted()) latest = inv.id();
        }
        IapLedger.Sub sub = l.sub(route, ps.id);
        sub.graceUntil = null;
        sub.autoRenew = ps.autoRenew;
        sub.latestTxnId = latest;
        Instant now = Instant.now();
        if (ps.access) {
            sub.state = State.PAID;
            if (ps.periodEnd != null && ps.periodEnd.isAfter(l.expires())) sub.expiresAt = ps.periodEnd;
        } else if (ps.retrying) {
            // 공급자가 갱신 결제를 다시 시도하는 중. 결제된 기간 끝 + 3일까지 권한을 둔다
            sub.state = State.PAID;
            sub.graceUntil = l.grace() != null ? l.grace() : l.expires().plus(IapWebBilling.GRACE);
            sub.billingRetry = true;
        } else {
            // 끝났거나(해지 · 재시도 끝) 첫 결제 전 · 멈춤. 남은 기간을 지금에서 끊는다
            sub.state = State.INACTIVE;
            sub.autoRenew = false;
            if (sub.expiresAt.isAfter(now)) sub.expiresAt = now;
        }
        if (before.state() == State.REVOKED) sub.state = State.REVOKED; // 환불로 회수한 구독은 되살리지 않는다
        ledger().upsertSubscription(before.user(), sub);
        svc.notices.subscriptionChange(before.user(), before, sub, now);
    }

    /** 해지(on=false) · 해지 취소. 공급자에 걸고 돌아온 구독으로 맞춘다 */
    ProviderSubscription autoRenew(Object user, String route, String orig, boolean on) {
        SubscriptionProvider sp = (SubscriptionProvider) web.providers.get(route);
        // 끝난 구독은 공급자를 부르지 않는다(회수한 구독의 갱신을 다시 켜지 않게)
        Boolean live = ledger().jdbc.queryForObject("""
                SELECT state='paid' AND greatest(expires_at, coalesce(grace_until, expires_at)) > now()
                FROM iap_subscriptions WHERE route=? AND original_id=?""", Boolean.class, route, orig);
        if (!Boolean.TRUE.equals(live)) throw IapWebBilling.subscriptionEnded();
        ProviderSubscription ps;
        try {
            ps = web.provider("set auto renew", () -> sp.setAutoRenew(orig, on));
        } catch (PaymentException | PaymentNotFoundException e) {
            // 공급자가 확정으로 거절했다(Stripe: 끝난 구독은 고칠 수 없다). 다시 읽어 맞추고 끝난 구독으로 답한다
            try {
                sync(route, orig);
            } catch (RuntimeException again) {
                log.warn("iap provider subscription sync after rejection: route={} sub={} err={}", route, orig, IapWeb.brief(again));
            }
            throw IapWebBilling.subscriptionEnded();
        } catch (RuntimeException e) {
            log.warn("iap provider subscription auto-renew: route={} sub={} on={} err={}", route, orig, on, IapWeb.brief(e));
            throw IapWebPay.providerDown();
        }
        apply(route, ps);
        if (!on) {
            IapStoreCalls.uninterrupted(() -> ledger().jdbc.update(
                    "INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES(?,'cancel','auto_renew_off','web',?)", user, route + ":" + orig));
        }
        return ps;
    }

    private void touch(String route, String orig) {
        ledger().jdbc.update("UPDATE iap_subscriptions SET updated_at=now() WHERE route=? AND original_id=?", route, orig);
    }

    /** 기간 끝이 지났거나 유예 중인 공급자 구독을 다시 읽는다(알림을 놓쳐도 맞춘다). 같은 구독을 30분 안에 다시 묻지 않는다 */
    int sweep(BooleanSupplier over) {
        List<String> routes = web.providers.entrySet().stream().filter(e -> e.getValue() instanceof SubscriptionProvider).map(Map.Entry::getKey).toList();
        if (routes.isEmpty()) return 0;
        var params = IapWeb.routesParam(routes.toArray(String[]::new)).addValue("batch", BATCH);
        // 1. 계정을 지운 구독(user_id가 NULL)은 공급자에 해지를 건다. 공급자가 갱신하니 두면 계속 청구된다(spec.md 15.2)
        int n = orphans(params, over);
        // 2. 기간 끝이 지났거나 유예 중인 구독을 다시 읽는다
        List<String[]> due = ledger().named.query("""
                SELECT s.route, s.original_id FROM iap_subscriptions s
                WHERE s.route IN (:routes) AND s.state='paid' AND s.expires_at <= now() + interval '1 hour'
                  AND coalesce(s.grace_until, s.expires_at) > now() - interval '30 days'
                  AND s.updated_at < now() - interval '30 minutes'
                  AND NOT EXISTS (SELECT 1 FROM iap_web_subscriptions ws WHERE ws.route=s.route AND ws.original_id=s.original_id)
                ORDER BY s.expires_at LIMIT :batch""", params, (rs, i) -> new String[] {rs.getString(1), rs.getString(2)});
        for (String[] d : due) {
            if (over.getAsBoolean()) break;
            try {
                sync(d[0], d[1]);
            } catch (RuntimeException e) {
                log.warn("iap provider subscription sync: route={} sub={} err={}", d[0], d[1], IapWeb.brief(e));
            }
            // 바뀐 게 없거나 실패해도 시각을 남겨 같은 구독을 30분 안에 다시 묻지 않는다. 다음 바퀴에 다른 구독이 차례를 얻는다
            touch(d[0], d[1]);
            n++;
        }
        return n;
    }

    /** 주인 없는 공급자 구독의 자동 갱신을 공급자에서 끈다. 실패하면 다음 바퀴에 다시 한다 */
    private int orphans(org.springframework.jdbc.core.namedparam.MapSqlParameterSource params, BooleanSupplier over) {
        List<String[]> orphans = ledger().named.query("""
                SELECT s.route, s.original_id FROM iap_subscriptions s
                WHERE s.route IN (:routes) AND s.user_id IS NULL AND s.auto_renew AND s.state <> 'revoked'
                  AND NOT EXISTS (SELECT 1 FROM iap_web_subscriptions ws WHERE ws.route=s.route AND ws.original_id=s.original_id)
                ORDER BY s.updated_at LIMIT :batch""", params, (rs, i) -> new String[] {rs.getString(1), rs.getString(2)});
        int n = 0;
        for (String[] d : orphans) {
            if (over.getAsBoolean()) break;
            SubscriptionProvider sp = (SubscriptionProvider) web.providers.get(d[0]);
            try {
                web.provider("set auto renew", () -> sp.setAutoRenew(d[1], false));
            } catch (PaymentException | PaymentNotFoundException e) {
                // 확정 거절은 이미 끝난 구독이다
            } catch (RuntimeException e) {
                log.warn("iap provider subscription orphan cancel: route={} sub={} err={}", d[0], d[1], IapWeb.brief(e));
                web.pay.alert("deleted account's web subscription still renews: route=" + d[0] + " sub=" + d[1]);
                touch(d[0], d[1]);
                continue;
            }
            ledger().jdbc.update("UPDATE iap_subscriptions SET auto_renew=false, updated_at=now() WHERE route=? AND original_id=? AND user_id IS NULL", d[0], d[1]);
            n++;
        }
        return n;
    }
}
