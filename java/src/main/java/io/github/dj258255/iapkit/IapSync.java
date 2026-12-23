package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.IapLedger.Owner;
import io.github.dj258255.iapkit.IapLedger.ProductRow;
import io.github.dj258255.iapkit.IapLedger.Sub;
import io.github.dj258255.iapkit.IapNotices.SubBefore;
import io.github.dj258255.iapkit.store.IapChecks;
import io.github.dj258255.iapkit.store.IapChecks.Verdict;
import io.github.dj258255.iapkit.store.IapStore;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.Ref;
import io.github.dj258255.iapkit.store.State;
import io.github.dj258255.iapkit.store.StoreException;
import java.time.Instant;
import java.util.List;
import java.util.Set;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 스토어에 다시 물어 우리 테이블을 그 답으로 맞춘다(Go판 notify.go의 iapSync*, iapApplyPurchaseState).
 * 알림 처리, 정기 대조, 제출 중 환불 확인이 같은 길을 쓴다. 스토어 조회는 트랜잭션 밖에서 하고 DB 변경만 짧은 트랜잭션에 둔다.
 */
class IapSync {
    private static final Logger log = LoggerFactory.getLogger(IapSync.class);
    private final IapService svc;

    IapSync(IapService svc) { this.svc = svc; }

    private IapLedger ledger() { return svc.ledger; }

    /** 알림·대조로 알게 된 거래가 우리 앱의 아는 상품인지, 받아도 되는 환경인지 본다. 계정과 상태는 보지 않는다 */
    Verdict basics(IapStore store, Purchase p) {
        Set<String> products = ledger().productSet(store.route());
        Purchase q = p.copy();
        q.state = State.PAID;
        return IapChecks.check(q, new IapChecks.Expect(store.appId(), products, List.of(IapLedger.lower(p.accountToken)), svc.props.isAllowSandbox()));
    }

    private static boolean notAccepted(Verdict v) {
        return v == Verdict.WRONG_APP || v == Verdict.UNKNOWN_PRODUCT || v == Verdict.SANDBOX;
    }

    /** 제출에서 스토어가 환불이라고 답한 거래를 알림 처리와 같은 길로 반영한다. 실패해도 던지지 않는다(정기 대조가 다시 본다) */
    void syncRevoked(IapStore store, Kind kind, Ref ref, String originalId) {
        try {
            String note = kind == Kind.SUBSCRIPTION ? syncSubscription(store, originalId) : syncPurchase(store, ref);
            log.info("iap revoked on submit: route={} {}", store.route(), note);
        } catch (RuntimeException e) {
            log.warn("iap revoked on submit not synced (sweep will retry): route={} err={}", store.route(), e.toString());
        }
    }

    /**
     * 구독 1건을 스토어에 다시 묻고 우리 테이블을 맞춘다. 줄이 있으면 상태만 고치고 주인은 그대로다.
     * 줄이 없으면(앱이 제출하기 전에 알림이 먼저 옴) 계정 연결 값으로 주인을 찾아 만들고, 못 찾으면 만들지 않는다.
     */
    String syncSubscription(IapStore store, String originalId) {
        String route = store.route();
        Purchase cur;
        try {
            cur = svc.calls.call("subscription", () -> store.subscription(originalId));
        } catch (StoreException e) {
            if (e.type() == StoreException.Type.NOT_FOUND) {
                touchSubscription(route, originalId);
                return "스토어에 없는 구독";
            }
            throw new IllegalStateException("구독 조회: " + e.getMessage(), e);
        }
        Verdict v = basics(store, cur);
        if (v != Verdict.OK) {
            if (notAccepted(v)) {
                // 받지 않는 거래도 "확인했다"고 남긴다. 안 그러면 대조 작업이 이 줄만 되풀이한다
                ledger().jdbc.update("UPDATE iap_subscriptions SET updated_at=now() WHERE route=? AND original_id=?", route, originalId);
                return "받지 않는 거래: " + v;
            }
            throw new IllegalStateException("거래 확인: " + v);
        }
        if (cur.state == State.PENDING) {
            ledger().jdbc.update("UPDATE iap_subscriptions SET updated_at=now() WHERE route=? AND original_id=?", route, originalId);
            return "결제 대기";
        }
        Sub sub = new Sub();
        sub.route = route;
        sub.originalId = cur.originalTransactionId;
        sub.productId = cur.productId;
        sub.planId = cur.planId;
        sub.env = cur.env;
        sub.state = cur.state;
        sub.expiresAt = cur.expiresAt;
        sub.graceUntil = cur.graceUntil;
        sub.autoRenew = cur.autoRenew;
        sub.latestTxnId = cur.transactionId;
        copyEdge(sub, cur);

        final boolean[] granted = {false};
        final String[] note = {"상태 갱신"};
        final String key = IapLedger.transactionKey(Kind.SUBSCRIPTION, cur);
        svc.inTx(() -> {
            // 같은 줄기를 다루는 제출과 순서를 맞춘다(줄이 없을 때 둘이 동시에 "없음"을 보고 덮어쓰는 것을 막는다)
            ledger().lockLine(route, sub.originalId);
            Owner owner = ledger().subscriptionOwner(route, sub.originalId);
            Object user = owner.user();
            if (owner.found()) {
                SubBefore before = svc.notices.subBefore(route, sub.originalId);
                refreshSubscription(sub);
                svc.notices.subscriptionChange(user, before, sub, Instant.now());
            } else {
                user = ledger().tokenOwner(cur.accountToken);
                if (user == null && !cur.linkedId.isEmpty()) user = ledger().subscriptionOwner(route, cur.linkedId).user();
                if (user == null) {
                    note[0] = "주인을 모르는 구독. 앱이 제출하면 연결됨";
                    return null;
                }
                ledger().upsertSubscription(user, sub);
                // 알림만으로 새로 지급한 구독도 결제 완료를 알린다(T3). 뒤에 앱이 같은 거래를 제출해도 한 줄이다
                if (cur.state == State.PAID) svc.notices.purchaseDone(user, Kind.SUBSCRIPTION, cur, 0, "");
                note[0] = "알림으로 새 구독 연결";
                granted[0] = true;
            }
            ledger().endLinked(route, cur.linkedId, sub.originalId);
            // 가장 최근 거래를 원장에 남긴다(갱신 거래). 주인을 아는 경우에만(구독 줄의 주인이 탈퇴해 없으면 남기지 않는다)
            if (user != null && cur.state == State.PAID) {
                boolean inserted = ledger().recordPurchase(user, Kind.SUBSCRIPTION, cur, svc.rules.targetRequired());
                // 주인이 있던 구독에 처음 보는 결제 거래: 갱신(또는 요금제 변경) 결제다
                if (inserted && owner.found()) svc.notices.purchaseDone(user, Kind.SUBSCRIPTION, cur, 0, "");
            }
            return null;
        });
        // 알림만으로 지급한 새 구독은 여기서 스토어 확인을 한다(앱이 꺼져 있어도 3일 기한을 지키게)
        if (granted[0] && cur.state == State.PAID && !cur.acknowledged) {
            try {
                svc.confirm(store, new Ref(Kind.SUBSCRIPTION, sub.originalId), cur.productId, false);
                IapStoreCalls.uninterrupted(() -> ledger().markConfirmed(route, key));
            } catch (RuntimeException e) {
                log.warn("iap confirm failed (will retry): route={} err={}", route, e.toString());
            }
        }
        return note[0];
    }

    private void refreshSubscription(Sub s) {
        ledger().named.update("""
                UPDATE iap_subscriptions SET product_id=:product, plan_id=:plan, env=:env, state=:state, expires_at=:exp, grace_until=:grace,
                  auto_renew=:auto, latest_transaction_id=nullif(:latest,''), billing_retry=:retry, offer_kind=nullif(CAST(:offer AS text),''),
                  price_change=nullif(CAST(:pchange AS text),''), price_change_deadline=:pdeadline,
                  next_product_id=nullif(CAST(:next AS text),''), updated_at=now()
                WHERE route=:route AND original_id=:orig""",
                IapLedger.p().addValue("product", s.productId).addValue("plan", s.planId).addValue("env", s.env.value()).addValue("state", s.state.value())
                        .addValue("exp", IapLedger.ts(s.expiresAt)).addValue("grace", IapLedger.ts(s.graceUntil)).addValue("auto", s.autoRenew)
                        .addValue("latest", s.latestTxnId).addValue("route", s.route).addValue("orig", s.originalId)
                        .addValue("retry", s.billingRetry).addValue("offer", s.offerKind).addValue("pchange", s.priceChange)
                        .addValue("pdeadline", IapLedger.ts(s.priceDeadline)).addValue("next", s.nextProductId));
    }

    /** 스토어가 준 구독 예외 상황 값(결제 재시도, 혜택, 가격 인상)을 구독 줄 값에 옮긴다 */
    static void copyEdge(Sub sub, Purchase cur) {
        sub.billingRetry = cur.billingRetry;
        sub.offerKind = cur.offerKind;
        sub.priceChange = cur.priceChange;
        sub.priceDeadline = cur.priceChangeDeadline;
        sub.nextProductId = cur.nextProductId == null ? "" : cur.nextProductId;
    }

    /** 스토어가 그 구독을 더 알려 주지 않을 때(구글은 만료 60일 뒤) 권한 없음으로 확정한다. paid였던 줄이면 만료 고지(T8)도 쓴다 */
    private void touchSubscription(String route, String originalId) {
        ledger().named.update("""
                WITH old AS (
                  SELECT user_id, state, product_id, env, expires_at FROM iap_subscriptions WHERE route=:route AND original_id=:orig FOR UPDATE
                ), u AS (
                  UPDATE iap_subscriptions SET state=CASE WHEN state='paid' THEN 'inactive' ELSE state END, updated_at=now() WHERE route=:route AND original_id=:orig
                )
                INSERT INTO iap_notices (user_id, kind, template, params, env, dedupe_key)
                SELECT old.user_id, 'expired', 'T8',
                  jsonb_build_object('route', CAST(:route AS text), 'productId', old.product_id, 'kind', 'subscription',
                    'expiresAt', to_char(old.expires_at AT TIME ZONE 'UTC', """ + IapLedger.STAMP_SQL + """
                  )),
                  old.env, 'expired:' || CAST(:route AS text) || ':' || CAST(:orig AS text) || ':' || to_char(old.expires_at AT TIME ZONE 'UTC', """ + IapLedger.STAMP_SQL + """
                  )
                FROM old WHERE old.state='paid' AND old.user_id IS NOT NULL
                ON CONFLICT (user_id, dedupe_key) DO NOTHING""",
                IapLedger.p().addValue("route", route).addValue("orig", originalId));
    }

    record Applied(boolean changed, boolean overCap) {}

    /**
     * 스토어가 알려 준 거래 상태(환불, 애플의 환불 되돌림)를 원장에 반영한다. 사용자 줄 잠금을 잡은 트랜잭션 안에서 한다
     * (상한 개수를 바꾸는 쓰기라서, 잠금 없이 하면 동시에 도는 제출이 바뀌기 전 개수를 세서 판정한다).
     * 되돌림(revoked→paid)이면 상한을 다시 판정하고 넘으면 넘김 고지를 쓴다.
     */
    Applied applyPurchaseState(String route, String key, State state, Instant revokedAt) { return applyPurchaseState(route, key, state, revokedAt, 0); }

    /** milliPercent는 일부만 환불됐을 때의 비율이다(0이면 전액) */
    Applied applyPurchaseState(String route, String key, State state, Instant revokedAt, int milliPercent) {
        return svc.inTx(() -> {
            List<Object[]> row = ledger().jdbc.query("SELECT user_id, kind FROM iap_purchases WHERE route=? AND transaction_id=?",
                    (rs, i) -> new Object[] {rs.getObject(1), rs.getString(2)}, route, key);
            if (row.isEmpty()) {
                // 탈퇴한 계정의 거래로 보관 테이블에 있으면 거기에 남긴다. 주인이 없어 상한도 고지도 없다. 없으면 원장에 없는 거래(다른 환경, 지급 전 환불)
                return new Applied(ledger().applyArchivedState(route, key, state.value(), revokedAt, milliPercent), false);
            }
            Object user = row.get(0)[0];
            String kind = (String) row.get(0)[1];
            if (user != null) ledger().lockUser(user);
            boolean changed = false;
            if (state == State.REVOKED) {
                changed = ledger().revokePurchase(route, key, revokedAt == null ? Instant.now() : revokedAt, milliPercent);
            } else if (state == State.PAID) {
                changed = ledger().unrevokePurchase(route, key);
            }
            boolean overCap = false;
            if (changed && state == State.PAID && kind.equals("product") && user != null) {
                overCap = ledger().settleCap(user, route, key, svc.rules.cap());
                if (overCap) noteOverCapRow(user, route, key);
            }
            return new Applied(changed, overCap);
        });
    }

    private void noteOverCapRow(Object user, String route, String key) {
        ledger().jdbc.query("""
                SELECT b.product_id, b.env, b.target, p.units FROM iap_purchases b
                JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id WHERE b.route=? AND b.transaction_id=?""", rs -> {
            java.util.Map<String, Object> params = new java.util.LinkedHashMap<>();
            params.put("route", route);
            params.put("productId", rs.getString(1));
            params.put("autoRefund", false);
            if (rs.getString(3) != null) params.put("target", rs.getString(3));
            params.put("units", rs.getInt(4));
            svc.notices.write(user, IapNotices.PRODUCT_OVER_CAP, io.github.dj258255.iapkit.store.Env.of(rs.getString(2)), IapNotices.overCapDedupe(route, key), params);
        }, route, key);
    }

    /** 거래 하나를 스토어에 다시 묻고 원장의 환불 상태를 맞춘다. 한 번 사는 상품이 원장에 없으면(알림이 먼저 옴) 계정 연결 값으로 주인을 찾아 지급한다 */
    String syncPurchase(IapStore store, Ref ref) {
        String route = store.route();
        Purchase p;
        try {
            p = svc.calls.call("lookup", () -> store.lookup(ref));
        } catch (StoreException e) {
            if (e.type() == StoreException.Type.NOT_FOUND) return "스토어에 없는 거래";
            throw new IllegalStateException("거래 조회: " + e.getMessage(), e);
        }
        String key = IapLedger.transactionKey(ref.kind(), p);
        Applied a = applyPurchaseState(route, key, p.state, p.revokedAt, p.refundMilliPercent);
        if (a.changed()) {
            if (p.state == State.REVOKED) return "환불 반영";
            if (a.overCap()) return "환불 되돌림 반영(그사이 같은 대상을 또 사서 상한 넘음: 되돌린 거래는 주지 않음)";
            return "환불 되돌림 반영";
        }
        if (ref.kind() != Kind.PRODUCT || p.state != State.PAID) return "거래 상태 변화 없음";
        if (ledger().purchaseOwner(route, key).found()) return "이미 원장에 있음";
        Verdict v = basics(store, p);
        if (v != Verdict.OK) {
            if (notAccepted(v)) return "받지 않는 거래: " + v;
            throw new IllegalStateException("거래 확인: " + v);
        }
        if (p.quantity > 1) {
            log.warn("iap quantity purchase rejected: route={} product={} quantity={}", route, p.productId, p.quantity);
            return "받지 않는 거래: 수량 구매";
        }
        Object user = ledger().tokenOwner(p.accountToken);
        if (user == null) return "주인을 모르는 구매. 앱이 제출하면 연결됨";
        ProductRow product = ledger().findProduct(route, p.productId);
        final boolean[] r = new boolean[3]; // inserted, known, overCap
        final String[] target = {""};
        svc.inTx(() -> {
            ledger().lockUser(user);
            boolean inserted = ledger().recordPurchase(user, Kind.PRODUCT, p, svc.rules.targetRequired());
            IapLedger.Intent intent = ledger().intentTarget(user, "", product.units(), p.purchasedAt);
            IapLedger.TargetResult tr = ledger().setTarget(route, key, intent.known() ? intent.target() : "");
            if (intent.known() && (inserted || tr.filled())) ledger().releaseReservation(user, intent.id());
            boolean overCap = false;
            if (inserted && tr.known()) {
                overCap = ledger().settleCap(user, route, key, svc.rules.cap());
                svc.notices.productGrant(user, p, product.units(), tr.target(), overCap);
            }
            r[0] = inserted;
            r[1] = tr.known();
            r[2] = overCap;
            target[0] = tr.target();
            return null;
        });
        if (r[0] && r[1] && !p.acknowledged) {
            try {
                svc.confirm(store, ref, p.productId, product.consume());
                IapStoreCalls.uninterrupted(() -> ledger().markConfirmed(route, key));
            } catch (RuntimeException e) {
                log.warn("iap confirm failed (will retry): route={} err={}", route, e.toString());
            }
        }
        if (!r[1]) return "대상을 모르는 구매 기록. 앱이 대상과 함께 제출하면 그 대상에 줌";
        if (r[2]) {
            log.warn("iap over cap: route={} user={} target={}", route, user, target[0]);
            if (svc.refund(store, key, p.transactionId, true)) return "알림으로 새 구매 기록(대상 \"" + target[0] + "\", 상한 넘음: 주지 않고 환불 요청)";
            return "알림으로 새 구매 기록(대상 \"" + target[0] + "\", 상한 넘음: 주지 않음, 환불은 사용자 요청 또는 다시 시도)";
        }
        return "알림으로 새 구매 지급(대상 \"" + target[0] + "\")";
    }
}
