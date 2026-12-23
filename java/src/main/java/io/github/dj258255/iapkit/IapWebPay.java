package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.pay.ApprovalKeyed;
import io.github.dj258255.iapkit.pay.BadSignatureException;
import io.github.dj258255.iapkit.pay.CancelRequest;
import io.github.dj258255.iapkit.pay.Checkout;
import io.github.dj258255.iapkit.pay.CheckoutRequest;
import io.github.dj258255.iapkit.pay.ConfirmRequest;
import io.github.dj258255.iapkit.pay.Currencies;
import io.github.dj258255.iapkit.pay.OrderLookup;
import io.github.dj258255.iapkit.pay.PayCancel;
import io.github.dj258255.iapkit.pay.PayState;
import io.github.dj258255.iapkit.pay.Payment;
import io.github.dj258255.iapkit.pay.PaymentException;
import io.github.dj258255.iapkit.pay.PaymentHint;
import io.github.dj258255.iapkit.pay.PaymentNotFoundException;
import io.github.dj258255.iapkit.pay.PaymentProvider;
import io.github.dj258255.iapkit.pay.PaymentUnknownException;
import io.github.dj258255.iapkit.pay.Preparer;
import io.github.dj258255.iapkit.pay.SubscriptionProvider;
import io.github.dj258255.iapkit.pay.UnsupportedMethodException;
import io.github.dj258255.iapkit.pay.WebhookAcker;
import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Notice;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.Ref;
import io.github.dj258255.iapkit.store.State;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import java.util.UUID;
import java.util.function.Supplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.dao.DuplicateKeyException;
import org.springframework.http.HttpHeaders;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;

/**
 * 스토어 밖 결제의 일반 결제(spec.md 16장, Go판 webpay.go).
 * <ul>
 *   <li>결제창 열기(checkout) → 앱이 공급자 결제창을 띄움 → 돌아와 승인(confirm)</li>
 *   <li>웹훅과 정기 대조도 같은 전이 함수({@link #apply})를 부른다. 누가 먼저 오든 원장 줄은 하나이고 지급은 한 번이다</li>
 *   <li>공급자 호출 중에는 트랜잭션을 열지 않는다. 결과를 반영하는 쓰기는 사용자 줄 잠금 안의 한 트랜잭션이다</li>
 * </ul>
 * 행의 상태, 멱등 키, 잠금 순서는 Go판과 같아 두 서버가 같은 DB를 써도 된다.
 */
class IapWebPay {
    private static final Logger log = LoggerFactory.getLogger(IapWebPay.class);
    static final int CHECKOUT_MINUTES = 30;
    static final int UNKNOWN_HOURS = 24;
    static final int MAX_PARAMS = 16;
    static final int MAX_PARAM_VALUE = 4096;
    static final int REASON_MAX = 200;
    static final String PENDING = "pending", UNKNOWN = "unknown", WAITING = "waiting_deposit", PAID = "paid", PARTIAL = "partial_canceled",
            CANCELED = "canceled", FAILED = "failed", EXPIRED = "expired", CONFLICTED = "conflicted";

    /** 지금 상태에서 갈 수 있는 상태(spec.md 16.4). 없는 전이는 순서가 바뀐 오래된 답이라 무시한다 */
    private static final Map<String, Set<String>> MOVES = Map.of(
            PENDING, Set.of(PENDING, WAITING, PAID, PARTIAL, CANCELED, FAILED, EXPIRED),
            // unknown → pending은 두지 않는다: 대조가 같은 멱등 키로 다시 부를 수 있게 unknown으로 둔다
            UNKNOWN, Set.of(WAITING, PAID, PARTIAL, CANCELED, FAILED, EXPIRED),
            WAITING, Set.of(WAITING, PAID, PARTIAL, CANCELED, FAILED, EXPIRED),
            PAID, Set.of(PARTIAL, CANCELED),
            PARTIAL, Set.of(PARTIAL, CANCELED),
            // 공급자가 늦게 결제를 끝냈으면 돈을 받았으니 준다(16.9)
            FAILED, Set.of(PAID, PARTIAL, CANCELED),
            EXPIRED, Set.of(PAID, PARTIAL, CANCELED));

    final IapWeb web;
    final IapService svc;
    private final IapNotifications notifications;
    /** 정기 결제(빌링키 · 공급자 갱신). 자동 설정이 채운다 */
    IapWebSubs subs;
    /** 입금 알림의 secret을 맞출 때의 조회(공급자가 기다리고 있어 짧게 잡는다) */
    private final IapStoreCalls depositCalls = new IapStoreCalls();

    IapWebPay(IapWeb web, IapNotifications notifications) {
        this.web = web;
        this.svc = web.svc;
        this.notifications = notifications;
        depositCalls.timeout = Duration.ofSeconds(5);
    }

    private IapLedger ledger() { return svc.ledger; }

    /** 전이 한 번의 결과 */
    static final class Outcome {
        String state;
        IapPayRow row;
        String target = "";
        boolean known;
        boolean overCap;
        /** 주지 않고 돌려줄 결제(상한 넘김, 결제 중 탈퇴) */
        boolean refund;
        /** 자동 취소를 요청해 받아들여졌다 */
        boolean refunded;
        Instant depositDue;

        Outcome(String state, IapPayRow row) {
            this.state = state;
            this.row = row;
        }
    }

    IapPayRow row(long id) { return ledger().jdbc.queryForObject("SELECT " + IapPayRow.COLS + " FROM iap_payments WHERE id=?", IapPayRow::map, id); }

    private IapPayRow find(String sql, Object... args) {
        List<IapPayRow> l = ledger().jdbc.query("SELECT " + IapPayRow.COLS + " FROM iap_payments " + sql, IapPayRow::map, args);
        return l.isEmpty() ? null : l.get(0);
    }

    static IapApiException amountMismatch() { return IapService.api(409, "iap_amount_mismatch", "결제 금액이 주문과 달라 결제를 진행하지 않았어요"); }

    static IapApiException inProgress() { return IapService.api(409, "iap_payment_in_progress", "이 상품의 결제를 확인하고 있어요. 잠시 뒤 다시 확인해 주세요"); }

    static IapApiException providerDown() { return IapService.api(502, "iap_provider_unavailable", "결제사에 연결하지 못했어요. 잠시 뒤 다시 시도해 주세요"); }

    // ---- POST /iap/web/checkout ----

    record CheckoutBody(String route, String productId, String target, String currency, String method, String planId,
                        String externalPurchaseId, String googleExternalToken) {}

    private static String str(String s) { return s == null ? "" : s; }

    /** 결제창에 넘길 주문의 값(가격표나 요금제에서 정한다) */
    private record Quote(long amount, String currency, int units, String target, String period, String planId) {}

    /** 금액은 서버의 웹 가격표에서 정한다. 응답 {orderId, amount, currency, orderName, expiresAt, checkout?} */
    IapReply checkout(Object user, CheckoutBody body) {
        PaymentProvider prov = body.route() == null ? null : web.providers.get(body.route());
        String productId = str(body.productId()), method = str(body.method());
        String asked = svc.rules.target(body.target());
        String external = str(body.externalPurchaseId()), google = str(body.googleExternalToken());
        if (prov == null || productId.isEmpty() || asked == null || method.length() > 32 || external.length() > 128
                || google.length() > 4096 || (!external.isEmpty() && !google.isEmpty())) {
            throw svc.bad();
        }
        Preparer prep = prov instanceof Preparer p ? p : null;
        if (!method.isEmpty() && prep == null) throw svc.bad(); // 수단을 바로 열 수 없는 공급자
        if (svc.props.isSalesPaused()) throw svc.keyed(409, "iap_sales_paused", "iap_sales_paused");
        if (!svc.allow(user)) throw svc.tooMany();
        String route = prov.route();
        IapLedger.ProductRow product = ledger().findProduct(route, productId);
        if (product == null || !product.active()) throw svc.unknownProduct();
        boolean subscription = product.kind() == Kind.SUBSCRIPTION;
        if (!subscription && svc.rules.targetRequired() && asked.isEmpty()) throw svc.bad(); // 대상은 한 번 사는 상품에만 쓴다
        Quote q;
        IapWebSubs.Plan plan = null;
        if (subscription) {
            // 구독은 공급자가 갱신하는 곳만 결제창으로 연다. 키트가 갱신하는 곳은 빌링키(/iap/web/billing)
            if (!(prov instanceof SubscriptionProvider) || prep == null || subs == null) throw svc.unknownProduct();
            plan = subs.plan(route, productId, str(body.planId()));
            subs.guard(user, plan);
            q = new Quote(plan.amount(), plan.currency(), 1, "", plan.period(), plan.planId());
        } else {
            String currency = str(body.currency());
            List<Object[]> prices = ledger().jdbc.query("""
                    SELECT count(*) OVER (), amount, currency FROM iap_web_prices
                    WHERE route=? AND product_id=? AND active AND (?='' OR currency=upper(?)) ORDER BY currency LIMIT 1""",
                    (rs, i) -> new Object[] {rs.getInt(1), rs.getLong(2), rs.getString(3)}, route, productId, currency, currency);
            if (prices.isEmpty()) throw svc.unknownProduct();
            if ((int) prices.get(0)[0] > 1) throw svc.bad(); // 통화가 여럿이면 앱이 고른다
            q = new Quote((long) prices.get(0)[1], (String) prices.get(0)[2], Math.max(product.units(), 1), asked, "", "");
        }
        if (Currencies.exp(q.currency()) == null) throw new IllegalStateException("iap web: unsupported currency " + q.currency() + " for " + route + "/" + productId);
        String orderId = "o_" + UUID.randomUUID().toString().replace("-", "");
        Instant expires = svc.inTx(() -> open(user, prov, productId, product, q, orderId, external, google));
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("orderId", orderId);
        out.put("amount", q.amount());
        out.put("currency", q.currency());
        out.put("orderName", productId);
        out.put("expiresAt", IapLedger.stamp(expires));
        if (prep != null) {
            out.put("checkout", prepare(prep, new CheckoutRequest(orderId, q.amount(), q.currency(), productId, productId, method,
                    q.period(), q.planId(), expires)));
        }
        return IapReply.ok(out);
    }

    /** 유저 줄을 잠그고 결제 줄을 연다. 열린 줄의 기한(DB 시각)을 준다 */
    private Instant open(Object user, PaymentProvider prov, String productId, IapLedger.ProductRow product, Quote q, String orderId,
                         String external, String google) {
        ledger().lockUser(user);
        // 외부 구매 토큰(16.20, 16.21). 보고를 켜지 않았으면 받지 않는다(토큰을 버리고 받으면 보고가 빠진다)
        if (!external.isEmpty()) web.apple.check(user, external, prov.env());
        if (!google.isEmpty() && web.googleExternal == null) throw IapAppleReports.off();
        if (!q.period().isEmpty()) {
            subs.guard(user, new IapWebSubs.Plan(productId, "", product.entitlement(), "", 0, "")); // 잠근 뒤 한 번 더
        } else if (svc.rules.cap() > 0) {
            int paid = ledger().targetPaid(user, q.target());
            if (paid >= svc.rules.cap()) throw svc.keyed(409, "iap_cap_full", "iap_cap_full");
            if (paid + q.units() > svc.rules.cap()) throw svc.keyed(409, "iap_cap_full", "iap_cap_too_many");
        }
        // 같은 상품 · 대상의 진행 중 결제. 승인을 불렀으면(unknown) 결과를 알 때까지 새로 열지 않는다(두 번 결제되지 않게).
        // 승인을 부르기 전이면 버려진 결제창으로 보고 닫는다. 결제 키가 있는 것은 결제창 안에서 끝날 수 있어 대조가 한 번 더 묻는다
        List<Object[]> open = ledger().jdbc.query("""
                SELECT id, state FROM iap_payments WHERE user_id=? AND product_id=? AND coalesce(target,'')=? AND state IN ('pending','unknown') FOR UPDATE""",
                (rs, i) -> new Object[] {rs.getLong(1), rs.getString(2)}, user, productId, q.target());
        if (!open.isEmpty()) {
            if (UNKNOWN.equals(open.get(0)[1])) throw inProgress();
            ledger().jdbc.update("""
                    UPDATE iap_payments SET state='expired', updated_at=now(),
                    check_after=CASE WHEN provider_key IS NULL THEN NULL ELSE greatest(expires_at, now()) + interval '5 minutes' END WHERE id=?""",
                    open.get(0)[0]);
        }
        return ledger().jdbc.queryForObject("""
                INSERT INTO iap_payments(route, order_id, user_id, product_id, target, units, env, amount, currency, state, check_after, expires_at,
                external_purchase_id, google_external_token)
                VALUES(?,?,?,?,nullif(?,''),?,?,?,?,'pending', now() + make_interval(mins => ?), now() + make_interval(mins => ?), nullif(?,''), nullif(?,''))
                RETURNING expires_at""", (rs, i) -> IapLedger.instant(rs, "expires_at"),
                prov.route(), orderId, user, productId, q.target(), q.units(), prov.env().value(), q.amount(), q.currency(),
                CHECKOUT_MINUTES, CHECKOUT_MINUTES, external, google);
    }

    /** 공급자에 결제창을 준비시킨다. 실패하면 방금 넣은 줄을 닫는다(결제 키가 없으니 돈이 나갈 길이 없다) */
    private Map<String, Object> prepare(Preparer prep, CheckoutRequest req) {
        Checkout c;
        try {
            c = web.provider("prepare", () -> prep.prepare(req));
        } catch (RuntimeException e) {
            IapStoreCalls.uninterrupted(() -> closeUnprepared(req.orderId()));
            if (e instanceof UnsupportedMethodException) throw svc.bad();
            if (e instanceof PaymentUnknownException) {
                log.warn("iap web prepare failed: order={} err={}", req.orderId(), e.getMessage());
                throw providerDown();
            }
            throw e;
        }
        Map<String, Object> out = new LinkedHashMap<>();
        String key = str(c.providerKey());
        if (!key.isEmpty()) {
            // 공급자 세션이 우리 기한보다 길면(Stripe는 최소 30분) 줄의 기한도 늘린다. 세션이 살아 있는 동안 닫지 않는다
            Instant session = c.expiresAt() == null ? req.expiresAt() : c.expiresAt();
            int[] n = {0};
            try {
                IapStoreCalls.uninterrupted(() -> n[0] = ledger().jdbc.update("""
                        UPDATE iap_payments SET provider_key=?, expires_at=greatest(expires_at, ?), check_after=greatest(expires_at, ?), updated_at=now()
                        WHERE order_id=? AND state='pending' AND provider_key IS NULL""", key, IapLedger.ts(session), IapLedger.ts(session), req.orderId()));
            } catch (RuntimeException e) {
                IapStoreCalls.uninterrupted(() -> closeUnprepared(req.orderId()));
                throw e;
            }
            if (n[0] == 0) throw new IllegalStateException("iap web: order " + req.orderId() + " closed while preparing");
            out.put("providerKey", key);
        }
        if (!str(c.url()).isEmpty()) out.put("url", c.url());
        if (c.params() != null && !c.params().isEmpty()) out.put("params", c.params());
        if (c.expiresAt() != null) out.put("expiresAt", IapLedger.stamp(c.expiresAt()));
        return out;
    }

    private void closeUnprepared(String orderId) {
        ledger().jdbc.update("UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now() WHERE order_id=? AND state='pending' AND provider_key IS NULL", orderId);
    }

    // ---- POST /iap/web/confirm ----

    record ConfirmBody(String route, String orderId, String providerKey, JsonNode amount, Map<String, String> params) {}

    IapReply confirm(Object user, ConfirmBody body) {
        PaymentProvider prov = body.route() == null ? null : web.providers.get(body.route());
        String orderId = str(body.orderId()), key = str(body.providerKey());
        Map<String, String> params = body.params() == null ? Map.of() : body.params();
        if (prov == null || orderId.isEmpty() || key.length() > 200 || orderId.length() > 64 || params.size() > MAX_PARAMS) throw svc.bad();
        for (var e : params.entrySet()) {
            if (e.getKey().length() > 64 || e.getValue() == null || e.getValue().length() > MAX_PARAM_VALUE) throw svc.bad();
        }
        String amount = amountText(body.amount());
        if (!svc.allow(user)) throw svc.tooMany();
        IapPayRow row = find("WHERE route=? AND order_id=?", prov.route(), orderId);
        if (row == null || !Objects.equals(row.user(), user)) throw svc.keyed(404, "not_found", "not_found"); // 남의 주문은 없는 주문처럼
        if (!row.state().equals(PENDING) && !row.state().equals(UNKNOWN)) return replyState(user, row);
        // 결제 키가 승인 응답에만 있는 공급자다. 앱이 보낸 키는 저장하지 않는다
        if (prov instanceof ApprovalKeyed && !key.isEmpty() && row.providerKey().isEmpty()) throw svc.bad();
        if (key.isEmpty()) key = row.providerKey();
        if (!row.providerKey().isEmpty() && !row.providerKey().equals(key)) throw svc.bad();
        if (!amount.isEmpty() && !sameAmount(amount, row)) {
            // 승인을 부르지 않는다. 공급자 쪽 결제는 승인 전이라 돈이 나가지 않는다
            ledger().jdbc.update("UPDATE iap_payments SET state='conflicted', provider_state='amount_mismatch', check_after=NULL, updated_at=now() WHERE id=? AND state='pending'", row.id());
            alert("web payment amount mismatch: route=" + row.route() + " order=" + row.orderId());
            throw amountMismatch();
        }
        return replyOutcome(user, confirmNow(prov, row, key, params));
    }

    private String amountText(JsonNode n) {
        if (n == null || n.isNull()) return "";
        if (n.isTextual()) return n.asText();
        if (n.isNumber()) return n.isIntegralNumber() ? n.asText() : n.decimalValue().toPlainString();
        throw svc.bad();
    }

    private static boolean sameAmount(String text, IapPayRow row) {
        try {
            return Currencies.minorFrom(text, row.currency()) == row.amount();
        } catch (IllegalArgumentException e) {
            return false;
        }
    }

    void alert(String msg) {
        log.error("iap alert: {}", msg);
        if (web.alerts != null) {
            try {
                web.alerts.accept(new IapAlertEvent("web_payment", msg));
            } catch (RuntimeException e) {
                log.warn("iap alert listener failed: {}", e.toString());
            }
        }
    }

    /** 결제를 "결과 모름"으로 적고 승인을 부른다. 부르기 전에 적어 두므로 호출 도중 서버가 죽어도 대조가 이어서 닫는다 */
    Outcome confirmNow(PaymentProvider prov, IapPayRow row, String key, Map<String, String> params) {
        String k = key.isEmpty() ? row.providerKey() : key;
        int n;
        try {
            n = ledger().jdbc.update("""
                    UPDATE iap_payments SET state='unknown', provider_key=coalesce(nullif(?,''), provider_key), check_after=now()+interval '1 minute',
                    expires_at=now() + make_interval(hours => ?), updated_at=now()
                    WHERE id=? AND state IN ('pending','unknown') AND (provider_key IS NULL OR provider_key=?)""", k, UNKNOWN_HOURS, row.id(), k);
        } catch (DuplicateKeyException e) {
            throw svc.bad(); // 다른 주문에 쓴 결제 키
        }
        if (n == 0) throw inProgress(); // 그사이 다른 요청이 상태를 바꿨다
        return confirmCall(prov, row.with(UNKNOWN, k), params == null ? Map.of() : params);
    }

    /** 조회한 결제를 반영한다. 결제자가 승인만 해 둔 대기 결제면 승인을 부른다(앱이 돌아오지 못했어도 돈을 받고 준다) */
    void applyGot(PaymentProvider prov, IapPayRow row, Payment p) {
        if (p.needsConfirm && p.state == PayState.PENDING && row.state().equals(PENDING) && p.orderId.equals(row.orderId())) {
            try {
                confirmNow(prov, row, p.providerKey, null);
            } catch (IapApiException e) {
                if (!e.code().equals("iap_payment_in_progress")) throw e;
            }
            return;
        }
        apply(row.id(), p);
    }

    /**
     * 승인을 부르고 결과를 반영한다. 확인 요청과 대조가 함께 쓴다(같은 멱등 키).
     * params가 null이면 대조가 다시 부른 것이다. 결제 키도 없으면 승인을 다시 부를 수 없으니 주문 번호로 묻는다
     */
    private Outcome confirmCall(PaymentProvider prov, IapPayRow row, Map<String, String> params) {
        Payment p;
        try {
            if (params == null && row.providerKey().isEmpty()) {
                if (!(prov instanceof OrderLookup lookup)) throw new PaymentUnknownException("no payment key");
                try {
                    p = web.provider("lookup", () -> lookup.getByOrder(row.orderId()));
                } catch (PaymentNotFoundException e) {
                    throw new PaymentUnknownException("not found yet"); // 기한(24시간)까지 다시 묻는다
                }
                if (p.state == PayState.PENDING) throw new PaymentUnknownException("still pending");
            } else {
                p = web.provider("confirm", () -> prov.confirm(new ConfirmRequest(row.providerKey(), row.orderId(), row.amount(),
                        row.currency(), "confirm:" + row.orderId(), params)));
            }
        } catch (PaymentUnknownException e) {
            log.warn("iap web confirm unknown (will check): route={} order={} err={}", row.route(), row.orderId(), e.getMessage());
            return new Outcome(UNKNOWN, row);
        } catch (PaymentException e) {
            if (!e.isFinal()) throw e; // 결과 모름으로 남아 대조가 닫는다
            return IapWeb.kept(() -> rejected(prov, row, e.code()));
        } catch (PaymentNotFoundException e) {
            return IapWeb.kept(() -> rejected(prov, row, ""));
        }
        Payment got = p;
        return IapWeb.kept(() -> apply(row.id(), got));
    }

    /** 거절이다. 그래도 공급자에 한 번 물어 확정한다(앞 호출이 승인됐는데 이번 답만 거절일 수 있다) */
    private Outcome rejected(PaymentProvider prov, IapPayRow row, String code) {
        Payment got = null;
        boolean notFound = false;
        try {
            if (!row.providerKey().isEmpty()) got = web.provider("lookup", () -> prov.get(row.providerKey()));
            else if (prov instanceof OrderLookup lookup) got = web.provider("lookup", () -> lookup.getByOrder(row.orderId()));
        } catch (PaymentNotFoundException e) {
            notFound = true;
        } catch (RuntimeException e) {
            log.warn("iap web rejection lookup failed: route={} order={} err={}", row.route(), row.orderId(), IapWeb.brief(e));
        }
        if (got != null && got.orderId.equals(row.orderId()) && got.state != PayState.PENDING) return apply(row.id(), got);
        // 앱이 보낸 결제 키가 공급자에 없거나 다른 주문의 것이면 비운다. 남겨 두면 유일 키 때문에 그 키의 진짜 주문을 확인할 수 없다
        boolean notOurs = notFound || (got != null && !got.orderId.equals(row.orderId()));
        ledger().jdbc.update("UPDATE iap_payments SET state='failed', provider_state=nullif(?,''), check_after=NULL, updated_at=now(), "
                + "provider_key=CASE WHEN ? THEN NULL ELSE provider_key END WHERE id=? AND state IN ('pending','unknown')", code, notOurs, row.id());
        return new Outcome(FAILED, row);
    }

    // ---- 전이 ----

    /**
     * 공급자에 다시 물어 받은 결제를 결제 시도 줄에 반영한다. 확인 · 웹훅 · 대조가 모두 이것을 부른다.
     * 사용자 줄을 잠그고 결제 줄을 다시 읽은 뒤 "지금 X일 때만 Y로" 바꾼다. 커밋 뒤에 자동 취소를 부른다
     */
    Outcome apply(long id, Payment p) {
        Outcome out = svc.inTx(() -> applyInTx(id, p));
        if (out.refund) out.refunded = autoCancel(out.row, "auto");
        return out;
    }

    private Outcome applyInTx(long id, Payment p) {
        List<Object> owner = ledger().jdbc.query("SELECT user_id FROM iap_payments WHERE id=?", (rs, i) -> rs.getObject(1), id);
        if (!owner.isEmpty() && owner.get(0) != null) ledger().lockUser(owner.get(0));
        IapPayRow row = ledger().jdbc.queryForObject("SELECT " + IapPayRow.COLS + " FROM iap_payments WHERE id=? FOR UPDATE", IapPayRow::map, id);
        Outcome out = new Outcome(row.state(), row);
        String next = p.state.value();

        // 공급자 값이 주문과 다르면(금액, 통화, 주문 번호, 시험 · 운영 환경) 주지 않는다. 이미 준 결제면 상태는 두고 경보만 낸다.
        // 주문 번호가 다르면 결제 키는 남의 것이다. 유일 키를 잡고 있으면 그 주문이 확인되지 않으므로 비운다
        boolean otherOrder = !p.orderId.isEmpty() && !p.orderId.equals(row.orderId());
        if ((p.env != null && !p.env.value().equals(row.env())) || otherOrder || p.amount != row.amount() || !p.currency.equalsIgnoreCase(row.currency())
                || (!row.providerKey().isEmpty() && !p.providerKey.equals(row.providerKey()))) {
            alert("web payment does not match order: route=" + row.route() + " order=" + row.orderId() + " state=" + row.state());
            if (row.state().equals(PENDING) || row.state().equals(UNKNOWN) || row.state().equals(WAITING)) {
                ledger().jdbc.update("UPDATE iap_payments SET state='conflicted', provider_state=?, check_after=NULL, updated_at=now(), "
                        + "provider_key=CASE WHEN ? THEN NULL ELSE provider_key END WHERE id=?", p.providerState, otherOrder, row.id());
                out.state = CONFLICTED;
            }
            return out;
        }
        if (!MOVES.getOrDefault(row.state(), Set.of()).contains(next)) {
            if (!row.state().equals(next)) log.info("iap web transition ignored: route={} order={} {} -> {}", row.route(), row.orderId(), row.state(), next);
            out.depositDue = p.depositDue;
            return out;
        }
        if (row.state().equals(FAILED) || row.state().equals(EXPIRED)) {
            alert("web payment finished late: route=" + row.route() + " order=" + row.orderId() + " " + row.state() + " -> " + next);
        }
        if (next.equals(PENDING) && row.expired()) next = EXPIRED; // 기한 안에 끝나지 않았다. 승인 전이라 돈이 나가지 않는다

        // 취소 기록. 공급자 취소 키로 한 번만 넣는다
        for (PayCancel c : p.cancels) {
            if (c.key() == null || c.key().isEmpty() || c.amount() <= 0) continue;
            String key = c.key();
            long amount = c.amount();
            if (c.cumulative()) {
                // 합계만 주는 공급자: 이미 적은 것을 뺀 만큼이 새 취소다. 키에 합계를 붙여 같은 응답을 다시 받아도 한 번만 넣는다
                Long known = ledger().jdbc.queryForObject("SELECT coalesce(sum(amount),0)::bigint FROM iap_payment_cancels WHERE payment_id=?", Long.class, row.id());
                amount -= known == null ? 0 : known;
                if (amount <= 0) continue;
                key = c.key() + ":" + c.amount();
            }
            String reason = c.reason() == null || c.reason().isEmpty() ? "-" : c.reason();
            if (reason.codePointCount(0, reason.length()) > REASON_MAX) reason = reason.substring(0, reason.offsetByCodePoints(0, REASON_MAX));
            ledger().jdbc.update("""
                    INSERT INTO iap_payment_cancels(payment_id, provider_cancel_key, amount, reason, requested_by, canceled_at)
                    VALUES(?,?,?,?,'provider',coalesce(?, now())) ON CONFLICT (payment_id, provider_cancel_key) DO NOTHING""",
                    row.id(), key, amount, reason, IapLedger.ts(c.at()));
        }

        Long purchaseId = row.purchaseId();
        boolean gives = next.equals(PAID) || next.equals(PARTIAL);
        if (gives && purchaseId == null) {
            if (!row.subscriptionId().isEmpty() && subs != null) purchaseId = subs.grantBilled(row, p);
            else if (!p.subscriptionId.isEmpty() && subs != null) purchaseId = subs.grantProvider(row, p);
            else purchaseId = grant(row, p, out);
        }
        if (next.equals(CANCELED) && row.purchaseId() != null) {
            Instant at = p.cancels.isEmpty() ? null : p.cancels.get(p.cancels.size() - 1).at();
            ledger().revokePurchase(row.route(), row.providerKey(), at == null ? Instant.now() : at, 0);
            if (!row.subscriptionId().isEmpty() && subs != null) subs.refunded(row);
        }

        String country = p.country == null ? "" : p.country.toUpperCase(java.util.Locale.ROOT);
        if (country.length() != 2) country = "";
        ledger().jdbc.update("""
                UPDATE iap_payments SET state=?, provider_key=coalesce(provider_key, nullif(?,'')), provider_state=nullif(?,''),
                method=coalesce(nullif(?,''), method), canceled_amount=least(?, amount), deposit_due=coalesce(?, deposit_due),
                check_after=CASE ?
                    WHEN 'pending' THEN least(now() + interval '5 minutes', coalesce(expires_at, now() + interval '5 minutes'))
                    WHEN 'waiting_deposit' THEN least(now() + interval '1 hour', coalesce(CAST(? AS timestamptz) + interval '5 minutes', now() + interval '1 hour'))
                END,
                purchase_id=coalesce(purchase_id, ?), customer_country=coalesce(nullif(?,''), customer_country), raw=coalesce(CAST(? AS jsonb), raw),
                updated_at=now() WHERE id=?""",
                next, p.providerKey, p.providerState, p.method, p.canceled(), IapLedger.ts(p.depositDue), next, IapLedger.ts(p.depositDue),
                purchaseId, country, json(p.raw), row.id());
        out.state = next;
        out.depositDue = p.depositDue;
        out.row = row.with(purchaseId, p.providerKey);
        return out;
    }

    private String json(byte[] raw) {
        if (raw == null || raw.length == 0) return null;
        try {
            return svc.json().readTree(raw) == null ? null : new String(raw, StandardCharsets.UTF_8);
        } catch (java.io.IOException e) {
            return null;
        }
    }

    /** 끝난 결제를 원장에 넣고 대상 · 상한 · 결제 완료 고지를 정한다. 원장 줄 번호를 준다. apply의 트랜잭션 안에서 부른다 */
    private Long grant(IapPayRow row, Payment p, Outcome out) {
        // 구독 상품을 한 번 사는 상품으로 넣지 않는다(기간 없는 권한이 된다)
        String kind = ledger().jdbc.queryForObject("SELECT kind FROM iap_products WHERE route=? AND product_id=?", String.class, row.route(), row.productId());
        if (Kind.SUBSCRIPTION.value().equals(kind)) {
            throw new IllegalStateException("iap web: subscription product " + row.productId() + " paid without a provider subscription (order " + row.orderId() + ")");
        }
        Purchase pur = purchase(row, p.providerKey, p.providerKey, p.approvedAt == null ? Instant.now() : p.approvedAt, p.country);
        boolean inserted = ledger().recordPurchase(row.user(), Kind.PRODUCT, pur, svc.rules.targetRequired());
        Long id = purchaseId(row, p.providerKey);
        if (row.user() == null) {
            // 결제 중에 계정이 지워졌다. 주인 없이 남기고 돌려준다(D8: 다른 계정에 주지 않는다)
            out.refund = true;
            return id;
        }
        IapLedger.TargetResult t = ledger().setTarget(row.route(), p.providerKey, row.target());
        out.target = t.target();
        out.known = t.known();
        if (t.known()) {
            out.overCap = ledger().settleCap(row.user(), row.route(), p.providerKey, svc.rules.cap());
            if (inserted || t.filled()) svc.notices.productGrant(row.user(), pur, row.units(), t.target(), out.overCap);
        }
        out.refund = out.overCap;
        return id;
    }

    /** 결제 한 건의 원장 거래. 금액은 우리가 정한 값(1000분의 1 단위) */
    static Purchase purchase(IapPayRow row, String txn, String original, Instant at, String country) {
        int exp = Objects.requireNonNull(Currencies.exp(row.currency()));
        long milli = row.amount() * 1000;
        for (int i = 0; i < exp; i++) milli /= 10;
        Purchase pur = new Purchase();
        pur.route = row.route();
        pur.transactionId = txn;
        pur.originalTransactionId = original;
        pur.productId = row.productId();
        pur.state = State.PAID;
        pur.env = Env.of(row.env());
        pur.purchasedAt = at;
        pur.currency = row.currency();
        pur.priceMilli = milli;
        String c = country == null ? "" : country.toUpperCase(java.util.Locale.ROOT);
        pur.country = c.length() == 2 ? c : "";
        pur.acknowledged = true;
        pur.quantity = 1;
        return pur;
    }

    Long purchaseId(IapPayRow row, String txn) {
        List<Long> l = ledger().jdbc.queryForList("SELECT id FROM iap_purchases WHERE route=? AND transaction_id=?", Long.class, row.route(), txn);
        if (l.isEmpty()) throw new IllegalStateException("iap web: ledger row missing for " + row.orderId());
        return l.get(0);
    }

    // ---- 자동 취소 · 운영자 취소 ----

    /** 취소 요청에 실을 결제의 지금 모습(결제 조회가 없는 공급자가 남은 금액을 구한다) */
    Payment cancelBase(IapPayRow row) {
        Payment p = new Payment();
        p.route = row.route();
        p.providerKey = row.providerKey();
        p.orderId = row.orderId();
        p.amount = row.amount();
        p.currency = row.currency();
        p.cancels = new ArrayList<>(ledger().jdbc.query("SELECT provider_cancel_key, amount FROM iap_payment_cancels WHERE payment_id=? ORDER BY canceled_at, id",
                (rs, i) -> new PayCancel(rs.getString(1), rs.getLong(2), "", null), row.id()));
        // 취소 합계의 기준은 결제 줄이다. 건별 기록이 모자라면(키 없는 취소) 채워, 이미 반영한 취소를 모르는 취소로 보지 않게 한다
        Long canceled = ledger().jdbc.queryForObject("SELECT canceled_amount FROM iap_payments WHERE id=?", Long.class, row.id());
        long left = (canceled == null ? 0 : canceled) - p.canceled();
        if (left > 0) p.cancels.add(new PayCancel("", left, "", null));
        return p;
    }

    /** 주지 않은 결제(상한 넘김, 결제 중 탈퇴)를 전액 취소한다. 하루 환불 상한을 따른다. 실패하면 대조가 다시 한다 */
    boolean autoCancel(IapPayRow row, String tag) {
        PaymentProvider prov = web.providers.get(row.route());
        if (prov == null || row.providerKey().isEmpty() || row.purchaseId() == null) return false;
        if (!svc.refundAllowed()) {
            log.warn("iap web auto cancel held by daily cap: route={} order={}", row.route(), row.orderId());
            return false;
        }
        Payment p = null;
        try {
            CancelRequest req = new CancelRequest(row.providerKey(), 0, row.currency(), "주지 않은 결제 자동 환불",
                    "cancel:" + row.id() + ":" + tag, cancelBase(row));
            p = web.provider("cancel", () -> prov.cancel(req));
        } catch (RuntimeException e) {
            log.warn("iap web auto cancel failed (will retry): route={} order={} err={}", row.route(), row.orderId(), IapWeb.brief(e));
        }
        Payment done = p;
        try {
            IapStoreCalls.uninterrupted(() -> ledger().jdbc.update("""
                    UPDATE iap_purchases SET refund_attempts=refund_attempts+1,
                    refund_requested_at=CASE WHEN ? THEN coalesce(refund_requested_at, now()) ELSE refund_requested_at END, updated_at=now()
                    WHERE id=?""", done != null, row.purchaseId()));
        } catch (RuntimeException e) {
            log.warn("iap web auto cancel not recorded: order={} err={}", row.orderId(), IapWeb.brief(e));
        }
        if (done == null) return false;
        try {
            IapStoreCalls.uninterrupted(() -> apply(row.id(), done));
        } catch (RuntimeException e) {
            log.warn("iap web auto cancel applied late: order={} err={}", row.orderId(), IapWeb.brief(e));
        }
        return true;
    }

    /** 운영자 취소 · 부분 취소(spec.md 16.7). amount가 null이면 남은 전액 */
    void adminCancel(long id, Long asked, String reason, String who) {
        IapPayRow row = find("WHERE id=?", id);
        if (row == null) throw svc.keyed(404, "not_found", "not_found");
        PaymentProvider prov = web.providers.get(row.route());
        if (prov == null || row.providerKey().isEmpty() || (!row.state().equals(PAID) && !row.state().equals(PARTIAL))) {
            throw IapService.api(409, "iap_not_cancelable", "취소할 수 있는 결제가 아니에요");
        }
        long balance = row.amount() - row.canceled();
        long amount = asked == null ? balance : asked;
        if (amount > balance || balance <= 0) throw IapService.api(400, "iap_cancel_over_balance", "남은 금액보다 많이 취소할 수 없어요");
        // 같은 단추를 두 번 눌러도 같은 키라 공급자가 한 번만 취소한다. 남은 전액이면 0으로 보낸다(부분 취소를 받지 않는 수단에서도 된다)
        CancelRequest req = new CancelRequest(row.providerKey(), amount < balance ? amount : 0, row.currency(), reason,
                "cancel:" + row.id() + ":" + row.canceled() + ":" + amount, cancelBase(row));
        List<String> before = ledger().jdbc.queryForList("SELECT provider_cancel_key FROM iap_payment_cancels WHERE payment_id=?", String.class, row.id());
        before = new ArrayList<>(before);
        before.add(""); // IN 목록이 비지 않게
        Payment p;
        try {
            p = web.provider("cancel", () -> prov.cancel(req));
        } catch (PaymentUnknownException e) {
            log.warn("iap admin web cancel unknown: id={} err={}", row.id(), e.getMessage());
            throw providerDown();
        } catch (PaymentException e) {
            throw IapService.api(422, "iap_cancel_rejected", "결제사가 취소를 받지 않았어요: " + e.code());
        }
        List<String> known = before;
        IapStoreCalls.uninterrupted(() -> {
            apply(row.id(), p);
            // 이번에 생긴 취소 기록에 운영자와 사유를 적는다(웹훅이 먼저 'provider'로 넣었어도 고친다)
            ledger().named.update("UPDATE iap_payment_cancels SET requested_by=:who, reason=:reason WHERE payment_id=:id AND provider_cancel_key NOT IN (:before)",
                    IapLedger.p().addValue("who", who).addValue("reason", reason).addValue("id", row.id()).addValue("before", known));
        });
    }

    // ---- 응답 ----

    /** 이미 처리된 주문을 다시 확인할 때의 답(승인을 다시 부르지 않는다) */
    private IapReply replyState(Object user, IapPayRow row) {
        Outcome out = new Outcome(row.state(), row);
        out.depositDue = row.depositDue();
        if (row.purchaseId() != null) {
            ledger().jdbc.query("SELECT target, over_cap FROM iap_purchases WHERE id=?", rs -> {
                String target = rs.getString(1);
                out.overCap = rs.getBoolean(2);
                if (target != null) {
                    out.target = target;
                    out.known = true;
                }
            }, row.purchaseId());
        }
        if (row.state().equals(PAID) || row.state().equals(PARTIAL)) return replyPaid(user, out, "already");
        return replyOutcome(user, out);
    }

    IapReply replyOutcome(Object user, Outcome out) {
        Map<String, Object> body = new LinkedHashMap<>();
        switch (out.state) {
            case PAID, PARTIAL -> {
                return replyPaid(user, out, "granted");
            }
            case WAITING -> {
                body.put("status", WAITING);
                body.put("orderId", out.row.orderId());
                if (out.depositDue != null) body.put("depositDue", IapLedger.stamp(out.depositDue));
                return IapReply.of(202, body);
            }
            case PENDING, UNKNOWN -> {
                body.put("status", "pending");
                body.put("orderId", out.row.orderId());
                return IapReply.of(202, body);
            }
            case FAILED -> throw IapService.api(402, "iap_payment_failed", "결제가 승인되지 않았어요");
            case CONFLICTED -> throw amountMismatch();
            default -> throw IapService.api(409, "iap_order_closed", "끝난 주문이에요. 처음부터 다시 결제해 주세요");
        }
    }

    private IapReply replyPaid(Object user, Outcome out, String status) {
        Map<String, Object> body = svc.status(user);
        body.put("grants", ledger().userGrants(user));
        body.put("status", status);
        body.put("orderId", out.row.orderId());
        if (out.known) {
            body.put("target", out.target);
            if (out.overCap) {
                body.put("overCap", true);
                body.put("autoRefund", out.refunded);
            }
        }
        return IapReply.ok(body);
    }

    // ---- 웹훅 ----

    private static ResponseEntity<Object> ack(PaymentProvider prov) {
        if (prov instanceof WebhookAcker a) {
            WebhookAcker.Ack ack = a.webhookAck();
            return ResponseEntity.ok().contentType(MediaType.parseMediaType(ack.contentType())).body((Object) ack.body().getBytes(StandardCharsets.UTF_8));
        }
        return ResponseEntity.ok().build();
    }

    /** 공급자 웹훅을 받는다. 본문은 "다시 조회하라"는 신호로만 쓴다(spec.md 16.14). 알림 테이블에 넣고 200, 처리는 정기 처리가 한다 */
    ResponseEntity<Object> webhook(PaymentProvider prov, HttpHeaders headers, byte[] body) {
        String route = prov.route();
        PaymentHint hint;
        try {
            hint = prov.parseWebhook(headers, body);
        } catch (BadSignatureException e) {
            notifications.countRejected(route, "unverified");
            log.warn("iap notification rejected: route={} reason=unverified", route);
            throw svc.keyed(401, "unauthorized", "unauthorized");
        } catch (RuntimeException e) {
            // 풀 수 없는 본문은 다시 받아도 못 푼다. 200을 줘 재시도를 멈춘다
            notifications.countRejected(route, "malformed");
            log.warn("iap notification rejected: route={} reason=malformed err={}", route, e.getClass().getSimpleName());
            return ack(prov);
        }
        String key = str(hint.providerKey()), order = str(hint.orderId()), subscription = str(hint.subscriptionId());
        if (key.isEmpty() && order.isEmpty() && subscription.isEmpty()) return ack(prov); // 결제와 상관없는 종류
        if (!str(hint.depositSecret()).isEmpty()) {
            // 가상 계좌 입금 알림은 결제 키가 없다. 주문 번호로 결제 키를 찾고, 공급자가 준 secret과 맞춰 본 뒤 넣는다
            IapPayRow row = find("WHERE route=? AND order_id=?", route, order);
            if (row == null || row.providerKey().isEmpty()) {
                notifications.countRejected(route, "unknownOrder");
                return ack(prov);
            }
            key = row.providerKey();
            String found = key;
            Payment p;
            try {
                p = depositCalls.call("lookup", () -> prov.get(found));
            } catch (RuntimeException e) {
                throw IapService.api(503, "iap_store_unavailable", "결제를 확인하지 못했어요"); // 공급자가 다시 보낸다
            }
            if (str(p.depositSecret).isEmpty() || !MessageDigest.isEqual(p.depositSecret.getBytes(StandardCharsets.UTF_8),
                    hint.depositSecret().getBytes(StandardCharsets.UTF_8))) {
                notifications.countRejected(route, "secret");
                log.warn("iap notification rejected: route={} reason=secret", route);
                throw svc.keyed(401, "unauthorized", "unauthorized");
            }
        }
        Ref target = !key.isEmpty() ? new Ref(Kind.PRODUCT, key)
                : !subscription.isEmpty() ? new Ref(Kind.SUBSCRIPTION, subscription) : null; // 공급자 구독의 갱신 · 해지
        String kind = str(hint.kind()).isEmpty() ? "payment" : hint.kind();
        boolean inserted = notifications.record(new Notice(route, str(hint.dedupId()), kind, null, null, false, target, "", order, false),
                noticePayload(hint, key));
        if (inserted) notifications.wake.run();
        svc.metrics.count(IapMetrics.NOTIFY_RECEIVED, "route", route, "result", inserted ? "accepted" : "duplicate");
        return ack(prov);
    }

    /**
     * iap_notifications.payload에 적을 값. 결제 공급자의 웹훅 원문에는 입금 secret, 가상 계좌 번호, 구매자 연락처가 있어 저장하지 않는다.
     * 처리는 공급자에 다시 물어서 하므로 어느 결제인지만 있으면 된다
     */
    private String noticePayload(PaymentHint hint, String key) {
        Map<String, String> out = new LinkedHashMap<>();
        for (String[] f : new String[][] {{"kind", hint.kind()}, {"providerKey", key}, {"orderId", hint.orderId()}, {"subscriptionId", hint.subscriptionId()}}) {
            if (!str(f[1]).isEmpty()) out.put(f[0], f[1]);
        }
        try {
            return svc.json().writeValueAsString(out);
        } catch (com.fasterxml.jackson.core.JsonProcessingException e) {
            throw new IllegalStateException(e);
        }
    }

    /** 받아 둔 공급자 알림 한 건을 처리한다: 결제를 찾고, 공급자에 다시 묻고, 전이한다. [결과, 메모] */
    String[] processNotice(PaymentProvider prov, IapNotifications.Row n) {
        try {
            return process(prov, n);
        } catch (RuntimeException e) {
            return new String[] {"failed", IapWeb.brief(e)};
        }
    }

    private IapPayRow findNotice(String route, String key, String order) {
        return find("WHERE route=? AND ((provider_key=? AND ?<>'') OR (order_id=? AND ?<>'')) ORDER BY (provider_key=?) DESC NULLS LAST LIMIT 1",
                route, key, key, order, order, key);
    }

    private String[] process(PaymentProvider prov, IapNotifications.Row n) {
        if (n.kind().equals(Kind.SUBSCRIPTION.value())) {
            if (subs == null) return new String[] {"failed", "구독 처리가 없음"};
            subs.sync(n.route(), n.targetId());
            return new String[] {"processed", ""};
        }
        IapPayRow row = findNotice(n.route(), n.targetId(), n.orderId());
        if (row == null && !n.targetId().isEmpty()) {
            // 알림이 우리 결제 키가 아닌 다른 번호를 가리킨다(Stripe 환불 · 분쟁 이벤트의 PaymentIntent). 공급자에 물어 주문을 찾는다
            Payment p;
            try {
                p = web.provider("lookup", () -> prov.get(n.targetId()));
            } catch (PaymentNotFoundException e) {
                return new String[] {"ignored", "우리가 연 결제가 아님"};
            }
            row = findNotice(n.route(), p.providerKey, p.orderId);
            if (row != null) {
                if (!p.orderId.equals(row.orderId())) return new String[] {"ignored", "주문 번호가 다른 결제"};
                applyGot(prov, row, p);
                return new String[] {"processed", ""};
            }
        }
        if (row == null) return new String[] {"ignored", "우리가 연 결제가 아님"};
        String key = row.providerKey().isEmpty() ? n.targetId() : row.providerKey();
        if (key.isEmpty()) return new String[] {"ignored", "결제 키가 없음"};
        Payment p;
        try {
            p = web.provider("lookup", () -> prov.get(key));
        } catch (PaymentNotFoundException e) {
            return new String[] {"ignored", "공급자에 없는 결제"};
        }
        if (!p.orderId.equals(row.orderId())) return new String[] {"ignored", "주문 번호가 다른 결제"};
        applyGot(prov, row, p);
        return new String[] {"processed", ""};
    }

    // ---- 정기 대조 ----

    /**
     * 정기 처리의 한 단계(spec.md 16.9): 결과 모름은 같은 멱등 키로 승인을 다시 부르고, 대기 · 입금 대기는 다시 묻고,
     * 실패한 자동 취소를 다시 한다. 다시 물어본 수를 준다. over가 true면 남은 것은 다음 바퀴에 한다
     */
    int reconcile(java.util.function.BooleanSupplier over) {
        if (!web.active()) return 0;
        String[] routes = web.routes();
        List<IapPayRow> due = ledger().named.query("SELECT " + IapPayRow.COLS + " FROM iap_payments "
                        + "WHERE (state IN ('pending','unknown','waiting_deposit') OR (state='expired' AND provider_key IS NOT NULL)) "
                        + "AND check_after <= now() AND route IN (:routes) ORDER BY id LIMIT 100",
                IapWeb.routesParam(routes), IapPayRow::map);
        int checked = 0;
        for (IapPayRow row : due) {
            if (over.getAsBoolean()) break;
            try {
                checkOne(row);
            } catch (RuntimeException e) {
                log.warn("iap web reconcile failed: route={} order={} err={}", row.route(), row.orderId(), IapWeb.brief(e));
            }
            checked++;
        }
        // 주지 않은 결제의 자동 취소 다시 하기(실패한 것만, 간격을 늘려 가며 20번까지)
        List<IapPayRow> refunds = ledger().named.query("SELECT " + IapPayRow.cols("p.") + " FROM iap_payments p JOIN iap_purchases b ON b.id=p.purchase_id "
                        + "WHERE p.state IN ('paid','partial_canceled') AND b.state='paid' AND (b.over_cap OR b.user_id IS NULL) "
                        + "AND b.refund_requested_at IS NULL AND b.refund_attempts < :max AND p.route IN (:routes) "
                        + "AND (b.refund_attempts = 0 OR b.updated_at < now() - least(interval '1 minute' * power(2, b.refund_attempts), interval '6 hours')) "
                        + "ORDER BY p.id LIMIT 50",
                IapWeb.routesParam(routes).addValue("max", IapLedger.REFUND_MAX_ATTEMPTS), IapPayRow::map);
        for (IapPayRow row : refunds) {
            if (over.getAsBoolean()) break;
            try {
                autoCancel(row, "auto");
            } catch (RuntimeException e) {
                log.warn("iap web refund failed: route={} order={} err={}", row.route(), row.orderId(), IapWeb.brief(e));
            }
        }
        return checked;
    }

    private void checkAfter(long id, String interval, String andState) {
        ledger().jdbc.update("UPDATE iap_payments SET check_after=now()+CAST(? AS interval) WHERE id=?" + andState, interval, id);
    }

    private void checkOne(IapPayRow row) {
        PaymentProvider prov = web.providers.get(row.route());
        if (row.state().equals(EXPIRED)) {
            // 버린 결제창(세션을 만든 것)을 세션 기한 뒤 한 번 더 본다. 끝나 있으면 늦은 결제로 준다
            try {
                Payment p = web.provider("lookup", () -> prov.get(row.providerKey()));
                IapStoreCalls.uninterrupted(() -> apply(row.id(), p));
            } catch (PaymentNotFoundException e) {
                // 없는 결제다. 더 묻지 않는다
            } catch (RuntimeException e) {
                checkAfter(row.id(), "30 minutes", " AND state='expired'");
                throw e;
            }
            ledger().jdbc.update("UPDATE iap_payments SET check_after=NULL WHERE id=? AND state='expired'", row.id());
            return;
        }
        if (row.providerKey().isEmpty() && row.state().equals(PENDING)) {
            if (!row.expired()) {
                ledger().jdbc.update("UPDATE iap_payments SET check_after=expires_at WHERE id=? AND provider_key IS NULL", row.id());
                return;
            }
            // 승인을 부른 적 없는 결제창. 돈은 나가지 않았다
            ledger().jdbc.update("UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now() WHERE id=? AND state='pending' AND provider_key IS NULL", row.id());
            return;
        }
        if (row.state().equals(UNKNOWN)) {
            Outcome out = confirmCall(prov, row, null);
            if (!out.state.equals(UNKNOWN)) return;
            if (row.expired()) {
                alert("web payment still unknown after " + UNKNOWN_HOURS + "h: route=" + row.route() + " order=" + row.orderId());
                ledger().jdbc.update("UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now() WHERE id=? AND state='unknown'", row.id());
                return;
            }
            // 간격을 늘린다: 처음 1분, 오래될수록 길게(최대 1시간)
            ledger().jdbc.update("""
                    UPDATE iap_payments SET check_after=now() + least(greatest((now() - created_at) / 4, interval '1 minute'), interval '1 hour')
                    WHERE id=? AND state='unknown'""", row.id());
            return;
        }
        Payment p;
        try {
            p = web.provider("lookup", () -> prov.get(row.providerKey()));
        } catch (PaymentNotFoundException e) {
            if (row.expired()) {
                ledger().jdbc.update("UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now() WHERE id=? AND state IN ('pending','waiting_deposit')", row.id());
                return;
            }
            checkAfter(row.id(), "5 minutes", "");
            throw e;
        } catch (RuntimeException e) {
            checkAfter(row.id(), "5 minutes", "");
            throw e;
        }
        IapStoreCalls.uninterrupted(() -> applyGot(prov, row, p));
    }
}
