package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.IapLedger.Intent;
import io.github.dj258255.iapkit.IapLedger.Owner;
import io.github.dj258255.iapkit.IapLedger.ProductRow;
import io.github.dj258255.iapkit.IapLedger.ReserveResult;
import io.github.dj258255.iapkit.IapLedger.Sub;
import io.github.dj258255.iapkit.IapLedger.TargetResult;
import io.github.dj258255.iapkit.IapNotices.SubBefore;
import io.github.dj258255.iapkit.store.IapChecks;
import io.github.dj258255.iapkit.store.IapChecks.Verdict;
import io.github.dj258255.iapkit.store.IapRefunder;
import io.github.dj258255.iapkit.store.IapStore;
import io.github.dj258255.iapkit.store.Kind;
import io.github.dj258255.iapkit.store.Purchase;
import io.github.dj258255.iapkit.store.Ref;
import io.github.dj258255.iapkit.store.State;
import io.github.dj258255.iapkit.store.StoreException;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * 구매 제출·내 상태·결제 의도(Go판 purchase.go). HTTP와 떼어 놓았다.
 *
 * <p>원칙(Go판과 같다)
 * <ul>
 *   <li>앱이 보낸 값은 "무엇을 물어볼지"에만 쓴다. 지급 근거는 스토어에 다시 물어 받은 답이다.</li>
 *   <li>스토어 조회(네트워크)는 트랜잭션 밖. DB 변경은 짧은 트랜잭션. 스토어 확인(acknowledge/consume)은 커밋 뒤.</li>
 *   <li>같은 거래가 다시 와도 성공으로 답한다(앱이 거래를 끝내게). 유일 키 + ON CONFLICT DO NOTHING으로 한 번만 들어간다.</li>
 * </ul>
 */
public class IapService {
    private static final Logger log = LoggerFactory.getLogger(IapService.class);
    /** 한 유저가 1분에 낼 수 있는 구매 제출 횟수(서버 한 대의 메모리에서만 센다) */
    static final int SUBMIT_LIMIT = 30;
    static final int RETENTION_YEARS = 5;

    final IapLedger ledger;
    final IapNotices notices;
    final IapRules rules;
    final IapProperties props;
    final Map<String, IapStore> stores;
    private final TransactionTemplate tx;
    private final ObjectMapper json;
    IapSync sync;
    /** 스토어 밖 결제(16장). 자동 설정이 채운다 */
    volatile IapWeb web;
    /** 스토어가 한도(429)를 알려 와 쉬는 경로 */
    final IapRest rest = new IapRest();
    /** 스토어 호출 제한 시간(15초) */
    final IapStoreCalls calls = new IapStoreCalls();
    /** 켤 때 찾은 설정 문제. 경보와 운영자 통계에 나온다 */
    volatile List<String> configProblems = List.of();
    /** 알림 연결 시험이 실패한 경로와 이유({@link IapProbe}). 경보와 운영자 통계에 나온다. 서버 메모리에만 둔다 */
    final Map<String, String> probeProblems = new java.util.concurrent.ConcurrentHashMap<>();

    /** 운영 지표(이슈 #52). 자동 설정이 채운다. 없으면 아무 일도 하지 않는다 */
    volatile IapMetrics metrics = IapMetrics.NOOP;


    public IapService(IapLedger ledger, TransactionTemplate tx, IapRules rules, IapProperties props, Map<String, IapStore> stores, ObjectMapper json) {
        this.ledger = ledger;
        this.tx = tx;
        this.rules = rules;
        this.props = props;
        this.stores = stores;
        this.json = json;
        this.notices = new IapNotices(ledger, json);
    }

    public record SubmitRequest(String route, String productId, String proof, boolean restore, String target, String reservation) {}

    public record IntentRequest(String target, int units) {}

    // ---- 오류 ----

    ObjectMapper json() { return json; }

    IapApiException bad() { return keyed(400, "bad_request", "bad_request"); }

    IapApiException keyed(int status, String code, String key) { return new IapApiException(status, code, rules.message(key)); }

    static IapApiException api(int status, String code, String msg) { return new IapApiException(status, code, msg); }

    IapApiException unknownProduct() { return api(422, "iap_unknown_product", "판매하지 않는 상품이에요"); }

    IapApiException tooMany() { return api(429, "iap_too_many", "요청이 너무 많아요. 잠시 뒤 다시 시도해 주세요"); }

    // ---- 제한 ----

    // 이 유저의 이번 1분 창 횟수를 하나 올리고 올린 값을 본다(iap_rate, 017). DB에서 세므로 서버 수와 상관없다(spec.md 3장, #100).
    // SET 안의 r.*는 바꾸기 전 값이다. 번호는 글자로(BIGINT는 10진수, UUID는 소문자) Go판과 같은 키를 쓴다
    static final String RATE_SQL = """
            INSERT INTO iap_rate AS r (user_key, window_start, hits) VALUES (?, now(), 1)
            ON CONFLICT (user_key) DO UPDATE SET
                window_start = CASE WHEN r.window_start <= now() - interval '1 minute' THEN now() ELSE r.window_start END,
                hits         = CASE WHEN r.window_start <= now() - interval '1 minute' THEN 1 ELSE r.hits + 1 END
            RETURNING hits""";

    boolean allow(Object user) {
        Integer hits = ledger.jdbc.queryForObject(RATE_SQL, Integer.class, String.valueOf(user).toLowerCase(java.util.Locale.ROOT));
        return hits != null && hits <= SUBMIT_LIMIT;
    }

    // ---- 트랜잭션 ----

    /** 결제 트랜잭션: 제한 시간(lock 5s, statement 10s, idle-in-tx 30s)을 이 트랜잭션에만 건다 */
    <T> T inTx(java.util.function.Supplier<T> body) {
        return tx.execute(status -> {
            ledger.applyTimeouts();
            IapRequestId.tag(ledger.jdbc); // 이 트랜잭션이 바꾸는 권한의 이벤트에 요청 ID를 싣는다(018 트리거). 요청 밖(정기 작업)이면 하지 않는다
            return body.get();
        });
    }

    // ---- GET /iap/me ----

    public IapReply me(Object user) {
        String token = inTx(() -> ledger.accountToken(user));
        Map<String, Object> out = status(user);
        out.put("accountToken", token);
        out.put("unreadNotices", notices.unread(user, props.isAllowSandbox()));
        List<Map<String, Object>> products = new ArrayList<>();
        for (Map<String, Object> p : ledger.productList()) {
            if (stores.containsKey((String) p.get("route"))) products.add(p);
        }
        out.put("products", products);
        // 지금 유효한 운영자 지급(사유와 준 사람은 싣지 않는다)
        out.put("grants", ledger.userGrants(user));
        out.put("routes", stores.keySet().stream().sorted().toList());
        // 스토어 밖 결제(PG)로 파는 상품과 금액. 공급자가 켜져 있고 web 모듈이 깔렸을 때만
        List<Map<String, Object>> webPrices = web == null ? null : web.webPrices();
        if (webPrices != null) out.put("web", webPrices);
        // 새 구매를 받는지. false면 앱이 결제를 시작하지 않는다(가진 것과 복원은 그대로)
        out.put("sales", !props.isSalesPaused());
        // 사업자 정보(ADR-0003 L14). 설정돼 있을 때만 준다
        Map<String, String> seller = seller();
        if (seller != null) out.put("seller", seller);
        return IapReply.ok(out);
    }

    /** 앱에 보여 줄 사업자 정보의 칸(ADR-0003 L14): 상호, 대표자, 주소, 전화, 전자우편, 사업자등록번호, 통신판매업 신고번호, 호스팅서비스 제공자 */
    static final List<String> SELLER_KEYS = List.of("name", "owner", "address", "phone", "email", "bizNo", "saleNo", "host");

    /**
     * 사업자 정보를 설정 iapkit.seller-json(JSON 객체) 또는 환경 변수 IAP_SELLER_JSON에서 읽는다(Go판과 같은 이름).
     * 저장소가 공개라 값을 코드에 적지 않는다. 없거나 깨졌으면 null. 아는 칸의 글자 값만 내보낸다.
     */
    Map<String, String> seller() {
        String raw = props.getSellerJson();
        if (raw == null || raw.isEmpty()) raw = System.getenv("IAP_SELLER_JSON");
        if (raw == null || raw.isEmpty()) return null;
        com.fasterxml.jackson.databind.JsonNode in;
        try {
            in = json.readTree(raw);
        } catch (java.io.IOException e) {
            log.warn("iap seller info ignored: seller json is not a JSON object");
            return null;
        }
        if (in == null || !in.isObject()) {
            log.warn("iap seller info ignored: seller json is not a JSON object");
            return null;
        }
        Map<String, String> out = new LinkedHashMap<>();
        for (String k : SELLER_KEYS) {
            var v = in.get(k);
            if (v != null && v.isTextual() && !v.asText().isEmpty()) out.put(k, v.asText());
        }
        return out.isEmpty() ? null : out;
    }

    // ---- GET /iap/purchases ----

    /**
     * 내 구매 내역을 최신순으로 준다(ADR-0003 L17). 원장의 줄 그대로이고 환불된 줄도 보인다.
     * 한 번 사는 상품은 units(상품이 주는 수량)와 target(받은 대상)을 준다. 대상의 상한을 넘게 사서 주지 않은 거래는 "overCap":true다.
     * 일부만 환불됐으면 refundMilliPercent(40% = 40000)를, 한 번 사는 상품이면 남은 수량 unitsKept도 준다.
     * 금액은 스토어가 알려 준 거래에만 있다.
     */
    public IapReply purchases(Object user) {
        List<Map<String, Object>> out = ledger.jdbc.query("""
                SELECT b.route, b.product_id, b.kind, b.state, b.purchased_at, b.revoked_at, coalesce(p.units,0), coalesce(b.currency,''), b.price_milli, b.target, b.over_cap, b.refund_milli_percent
                FROM iap_purchases b LEFT JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id
                WHERE b.user_id=? AND (? OR b.env='production')
                ORDER BY b.purchased_at DESC, b.id DESC LIMIT 200""", (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("route", rs.getString(1));
            m.put("productId", rs.getString(2));
            String kind = rs.getString(3);
            m.put("kind", kind);
            m.put("state", rs.getString(4));
            m.put("purchasedAt", IapLedger.stamp(IapLedger.instant(rs, "purchased_at")));
            Instant revoked = IapLedger.instant(rs, "revoked_at");
            if (revoked != null) m.put("revokedAt", IapLedger.stamp(revoked));
            int partial = rs.getInt(12); // NULL이면 0(전액 환불이거나 환불이 아님)
            if (partial > 0) m.put("refundMilliPercent", partial);
            int units = rs.getInt(7);
            if (kind.equals(Kind.PRODUCT.value()) && units > 0) {
                m.put("units", units);
                if (partial > 0) m.put("unitsKept", (int) ((long) units * (100_000 - partial) / 100_000));
                String target = rs.getString(10);
                if (target != null) m.put("target", target);
                if (rs.getBoolean(11)) m.put("overCap", true);
            }
            String currency = rs.getString(8);
            long price = rs.getLong(9);
            if (!currency.isEmpty() && !rs.wasNull()) {
                m.put("currency", currency);
                m.put("priceMilli", price);
            }
            return m;
        }, user, props.isAllowSandbox());
        return IapReply.ok(Map.of("purchases", out));
    }

    /** 지금 가진 것을 테이블에서 계산한다. 따로 저장한 값이 없다 */
    Map<String, Object> status(Object user) {
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("entitlements", ledger.entitlements(user));
        out.put("unitsByTarget", ledger.unitsByTarget(user, rules.cap()));
        out.put("capPerTarget", rules.cap());
        out.put("subscription", ledger.currentSubscription(user));
        return out;
    }

    // ---- POST /iap/intent ----

    public IapReply intent(Object user, IntentRequest body) {
        int units = body.units() == 0 ? 1 : body.units();
        String target = rules.target(body.target());
        if (target == null || (rules.targetRequired() && target.isEmpty()) || units < 1 || (rules.cap() > 0 && units > rules.cap())) throw bad();
        if (props.isSalesPaused()) throw keyed(409, "iap_sales_paused", "iap_sales_paused");
        if (!allow(user)) throw tooMany();
        return inTx(() -> {
            ledger.lockUser(user);
            int paid = ledger.targetPaid(user, target);
            Map<String, Object> out = new LinkedHashMap<>();
            out.put("target", target);
            out.put("units", paid);
            if (rules.cap() > 0 && paid >= rules.cap()) throw keyed(409, "iap_cap_full", "iap_cap_full");
            if (rules.cap() > 0 && paid + units > rules.cap()) throw keyed(409, "iap_cap_full", "iap_cap_too_many");
            if (rules.cap() > 0 || !target.isEmpty()) {
                ReserveResult r = ledger.reserve(user, target, units, paid, rules.cap(), rules.hold(), rules.keep());
                if (r.reservation() == null) {
                    long secs = (long) Math.ceil(r.waitFor().toNanos() / 1e9);
                    Map<String, Object> err = new LinkedHashMap<>();
                    err.put("error", Map.of("code", "iap_target_busy", "message", rules.message("iap_target_busy")));
                    err.put("retryAfter", secs);
                    return new IapReply(409, err, Map.of("Retry-After", Long.toString(secs)));
                }
                out.put("reservation", r.reservation().id());
                out.put("expiresAt", IapLedger.stamp(r.reservation().expiresAt()));
            }
            out.put("token", ledger.accountToken(user));
            return IapReply.ok(out);
        });
    }

    // ---- POST /iap/intent/release ----

    public void release(Object user, String reservation) {
        ledger.releaseReservation(user, reservation);
    }

    // ---- POST /iap/purchases ----

    /** 제출 한 번의 결과를 트랜잭션 밖으로 꺼내는 칸 */
    private static final class Out {
        String status = "granted";
        Object grantee;
        String target = "";
        boolean known;
        boolean overCap;
        /** 결제한 계정이 탈퇴한 거래: 커밋 뒤 환불하고 409로 답한다. 값은 record 여부 */
        boolean ownerGone;
    }

    public IapReply submit(Object user, SubmitRequest body) {
        IapStore store = body.route() == null ? null : stores.get(body.route());
        String askedTarget0 = rules.target(body.target());
        if (store == null || body.productId() == null || body.productId().isEmpty() || body.proof() == null || body.proof().isEmpty()
                || body.proof().length() > 16384 || askedTarget0 == null) {
            throw bad();
        }
        final boolean targeted = rules.targetRequired();
        if (!allow(user)) throw tooMany();
        final String route = store.route();

        // 1. 우리 테이블로 상품 종류를 정한다
        Set<String> products = ledger.productSet(route);
        if (!products.contains(body.productId())) throw unknownProduct();
        ProductRow asked = ledger.findProduct(route, body.productId());
        List<String> tokens = ledger.userTokens(user);

        // 2. 증거를 확인하고(애플은 서명) 스토어에 다시 묻는다. 트랜잭션 밖이다
        Ref ref;
        try {
            ref = store.verify(asked.kind(), body.proof());
        } catch (StoreException e) {
            if (e.type() == StoreException.Type.WRONG_APP) throw api(422, "iap_purchase_rejected", "이 앱의 구매가 아니에요");
            throw api(422, "iap_bad_proof", "구매 정보를 확인할 수 없어요");
        }
        long lookupStart = System.nanoTime(); // 이 뒤에 알림 처리가 고친 구독 줄은 이 요청이 읽은 옛 상태로 덮어쓰지 않는다
        Purchase submitted;
        Purchase current;
        try {
            // 조회 둘이 제한 시간 하나를 나눠 쓴다(Go판 storeCtx)
            Purchase[] found = calls.call("lookup", () -> {
                Purchase p = store.lookup(ref);
                return new Purchase[] {p, asked.kind() == Kind.SUBSCRIPTION ? store.subscription(p.originalTransactionId) : p};
            });
            submitted = found[0];
            current = found[1];
        } catch (StoreException e) {
            throw storeError(route, e);
        }

        // 3. 이 요청에 지급해도 되는 거래인지 본다. 계정 문제는 주인을 확인한 뒤 트랜잭션 안에서 정한다
        IapChecks.Expect expect = new IapChecks.Expect(store.appId(), products, tokens, props.isAllowSandbox());
        boolean inactive = asked.kind() == Kind.SUBSCRIPTION && current.state == State.INACTIVE;
        Purchase checked = current.copy();
        if (inactive) checked.state = State.PAID; // 만료·보류된 구독도 기록은 한다. 상태만 빼고 나머지를 본다
        Verdict verdict = IapChecks.check(checked, expect);
        boolean wrongAccount = verdict == Verdict.WRONG_ACCOUNT;
        switch (verdict) {
            case OK, WRONG_ACCOUNT -> { }
            case SANDBOX -> throw api(422, "iap_sandbox_not_allowed", "시험 환경의 구매는 받지 않아요");
            case REVOKED -> {
                // 스토어가 환불이라고 답했다. 알림을 놓쳤을 수 있으니 알림 처리와 같은 길로 원장·구독 줄을 고친다. 실패해도 409는 그대로 준다
                sync.syncRevoked(store, asked.kind(), ref, checked.originalTransactionId);
                throw api(409, "iap_purchase_refunded", "환불된 구매예요");
            }
            case UNKNOWN_PRODUCT -> {
                log.warn("iap unknown product: route={} user={} product={}", route, user, checked.productId);
                throw unknownProduct();
            }
            case NOT_PAID -> {
                return IapReply.of(202, Map.of("status", "pending"));
            }
            default -> {
                log.warn("iap rejected: route={} user={} reason={}", route, user, verdict);
                throw api(422, "iap_purchase_rejected", "이 앱의 구매가 아니에요");
            }
        }
        // 스토어가 알려 준 상품이 물어본 상품과 종류가 다르면 받지 않는다
        ProductRow bought = asked;
        if (!current.productId.equals(body.productId())) bought = ledger.findProduct(route, current.productId);
        if (bought == null || bought.kind() != asked.kind()) throw api(422, "iap_purchase_rejected", "이 앱의 구매가 아니에요");
        // 수량 구매(2개 이상)는 1칸 값만 주지 않게 받지 않는다. 소비하지 않으므로 구글이 3일 뒤 환불한다
        if (submitted.quantity > 1) {
            log.warn("iap quantity purchase rejected: route={} product={} quantity={}", route, submitted.productId, submitted.quantity);
            throw api(422, "iap_purchase_rejected", "이 앱의 구매가 아니에요");
        }

        // 4. 짧은 트랜잭션: 주인 확인 → 원장 → 커밋
        final Purchase cur = current;
        final ProductRow boughtF = bought;
        final ProductRow askedF = asked;
        final Purchase sub = submitted;
        final boolean inactiveF = inactive;
        final String key = IapLedger.transactionKey(asked.kind(), submitted);
        final Out out = new Out();
        out.grantee = user;
        inTx(() -> {
            if (askedF.kind() == Kind.SUBSCRIPTION) {
                // 같은 구독 1건을 다루는 다른 제출·알림 처리와 순서를 맞춘다. 사용자 줄 잠금보다 먼저 잡는다(순서가 엇갈리면 교착)
                ledger.lockLine(route, cur.originalTransactionId);
            }
            ledger.lockUser(user);
            if (askedF.kind() == Kind.SUBSCRIPTION) {
                submitSubscription(user, body, store, route, cur, sub, wrongAccount, inactiveF, lookupStart, targeted, out);
            } else {
                submitProduct(user, body, store, route, key, sub, boughtF, wrongAccount, targeted, out);
            }
            return null;
        });

        if (out.ownerGone) {
            // 결제한 계정이 탈퇴했다. 주지 않고 환불한다. 소비(확인)는 하지 않는다: 환불이 실패해도 정기 대조가 2일 뒤 다시 하고 3일 자동 환불이 받친다
            log.info("iap owner gone: route={} submitter={}", route, user);
            if (!(store instanceof IapRefunder)) throw ownerGone("apple");
            if (refund(store, key, submitted.transactionId, false)) throw ownerGone("refunded");
            throw ownerGone("later");
        }

        // 대상을 모르는 거래는 소비하지 않는다. 앱이 대상을 붙여 다시 낼 수 있고, 끝내 못 내면 서버가 2일 뒤 환불한다
        boolean targetMissing = asked.kind() == Kind.PRODUCT && !out.known;

        // 5. 커밋 뒤 스토어 확인. 실패해도 지급은 유지한다. 확인 안 된 줄은 정기 처리가 다시 시도한다
        if (!targetMissing && !submitted.acknowledged && submitted.state == State.PAID) {
            boolean consume = asked.kind() == Kind.PRODUCT && bought.consume();
            try {
                confirm(store, ref, submitted.productId, consume);
                try {
                    IapStoreCalls.uninterrupted(() -> ledger.markConfirmed(route, key));
                } catch (RuntimeException e) {
                    log.warn("iap confirm not recorded: route={} err={}", route, e.toString());
                }
            } catch (RuntimeException e) {
                log.warn("iap confirm failed (will retry): route={} product={} err={}", route, submitted.productId, e.toString());
            }
        }

        // 6. 넘게 산 거래는 환불을 요청한다(구글만 된다). 소비한 뒤에 한다
        boolean autoRefund = false;
        if (out.overCap) autoRefund = refund(store, key, submitted.transactionId, true);

        if (!Objects.equals(out.grantee, user)) {
            // 대상을 몰라 소비하지 않았어도 결제한 계정의 원장에는 남았다
            throw api(409, "iap_other_account", rules.message("iap_granted_owner"));
        }
        if (targetMissing) {
            log.warn("iap target missing (not consumed): route={} user={} product={}", route, user, submitted.productId);
            throw api(422, "iap_target_missing", rules.message("iap_target_missing"));
        }
        Map<String, Object> reply = status(user);
        reply.put("status", out.status);
        if (out.known) {
            reply.put("target", out.target);
            if (out.overCap) {
                reply.put("overCap", true); // 이 대상의 상한을 넘게 샀다. 주지 않고 환불한다
                reply.put("autoRefund", autoRefund);
            }
        }
        return IapReply.ok(reply);
    }

    private void submitSubscription(Object user, SubmitRequest body, IapStore store, String route, Purchase current, Purchase submitted,
                                    boolean wrongAccount, boolean inactive, long lookupStart, boolean targeted, Out out) {
        Owner owner = ledger.subscriptionOwner(route, current.originalTransactionId);
        boolean mine = owner.found() && Objects.equals(owner.user(), user);
        boolean taken = owner.found() && owner.user() != null && !owner.user().equals(user);
        // 다른 계정의 구독은 "구매 복원"일 때만 이 계정으로 옮긴다. 한 번에 한 계정만 가진다
        if (!mine && (taken || wrongAccount) && !body.restore()) {
            throw api(409, "iap_other_account", "다른 계정에 연결된 구매예요. 구독은 구매 복원으로 이 계정에 옮길 수 있어요");
        }
        if (mine) out.status = "already";
        if (!mine && taken) log.info("iap subscription moved: route={} from={} to={}", route, owner.user(), user);
        SubBefore before = notices.subBefore(route, current.originalTransactionId);
        Sub s = new Sub();
        s.route = route;
        s.originalId = current.originalTransactionId;
        s.productId = current.productId;
        s.planId = current.planId;
        s.env = current.env;
        s.state = current.state;
        s.expiresAt = current.expiresAt;
        s.graceUntil = current.graceUntil;
        s.autoRenew = current.autoRenew;
        s.latestTxnId = current.transactionId;
        IapSync.copyEdge(s, current);
        s.readAgo = Duration.ofNanos(System.nanoTime() - lookupStart);
        ledger.upsertSubscription(user, s);
        notices.subscriptionChange(user, before, s, Instant.now());
        // 새로 지급한 구독이면 결제 완료를 알린다(T3). 전에 지급한 것, 구매 복원, 만료된 구독은 알리지 않는다
        if (!mine && !body.restore() && !inactive && current.state == State.PAID) {
            notices.purchaseDone(user, Kind.SUBSCRIPTION, current, 0, "");
        }
        // 구글: 이 구독이 옛 구독을 대신한 것이면 옛 줄기를 끝낸다
        ledger.endLinked(route, current.linkedId, current.originalTransactionId);
        // 제출된 거래 자체도 원장에 남긴다. 이미 있으면 그대로 둔다
        if (submitted.state == State.PAID) {
            boolean inserted = ledger.recordPurchase(user, Kind.SUBSCRIPTION, submitted, targeted);
            // 내 구독의 처음 보는 결제 거래(iOS는 갱신 거래를 앱에도 준다): 갱신 결제 완료를 알린다. 구매 복원은 알리지 않는다
            if (inserted && mine && !body.restore()) notices.purchaseDone(user, Kind.SUBSCRIPTION, submitted, 0, "");
        }
        if (inactive) out.status = "inactive";
    }

    private void submitProduct(Object user, SubmitRequest body, IapStore store, String route, String key, Purchase submitted, ProductRow bought,
                               boolean wrongAccount, boolean targeted, Out out) {
        Owner owner = ledger.purchaseOwner(route, key);
        boolean mine = owner.found() && Objects.equals(owner.user(), user);
        // 원장에 없으면 보관 테이블을 본다. 탈퇴한 계정의 거래는 5일 뒤 그쪽으로 옮겨지고(IapRetention.archive), 다른 계정이 다시 내도 주지 않는다.
        // 원장을 먼저 보고 보관 테이블을 나중에 봐야 옮기는 순간과 겹쳐도 둘 다 없다고 보지 않는다
        if (!owner.found() && ledger.archivedPurchase(route, key)) {
            log.warn("iap product of withdrawn account refused: route={} submitter={}", route, user);
            throw api(409, "iap_other_account", "다른 계정에 연결된 구매예요");
        }
        // 주인 없는 줄인데 대상도 없으면 한 번도 주지 않은 거래다(결제한 계정이 탈퇴). 다시 내도 같은 답과 환불이다
        if (owner.found() && owner.user() == null && ledger.purchaseTarget(route, key) == null) {
            out.ownerGone = true;
            return;
        }
        // 한 번 사는 상품은 다른 계정으로 옮기지 않는다
        if (!mine && owner.found()) throw api(409, "iap_other_account", "다른 계정에 연결된 구매예요");
        // 원장에 없는데 보관 기간보다 오래된 거래는 새로 주지 않는다(지운 거래가 다시 온 경우를 막는다)
        if (!owner.found() && pastRetention(submitted.purchasedAt, Instant.now())) {
            log.warn("iap product older than retention refused: route={} submitter={}", route, user);
            throw api(409, "iap_too_old", "오래된 구매라 다시 반영할 수 없어요");
        }
        Object grantee = user;
        if (!owner.found() && wrongAccount) {
            // 결제한 뒤 제출하기 전에 계정을 바꾼 경우다. 계정 연결 값으로 결제한 계정을 알면 그 계정에 넣는다
            grantee = ledger.tokenOwner(submitted.accountToken);
            if (grantee == null && !IapLedger.isUuid(submitted.accountToken)) {
                // UUID 모양이 아니면 우리가 발급한 값이 아니다. 탈퇴로 보지 않고 남의 값으로 거절한다
                throw api(409, "iap_other_account", "다른 계정에 연결된 구매예요");
            }
            if (grantee == null) {
                // 결제한 계정이 탈퇴했다. 주인 없이 원장에 남기고(거래 기록 보존) 커밋 뒤 환불한다
                ledger.recordPurchase(null, Kind.PRODUCT, submitted, targeted);
                out.ownerGone = true;
                return;
            }
            log.info("iap product for other account: route={} submitter={} owner={}", route, user, grantee);
        }
        out.grantee = grantee;
        boolean inserted = ledger.recordPurchase(grantee, Kind.PRODUCT, submitted, targeted);
        if (!inserted) {
            // 그사이 누가 넣었다. 같은 거래를 다른 계정이 동시에 냈으면 진 쪽은 여기서 멈춘다
            Owner again = ledger.purchaseOwner(route, key);
            if (!Objects.equals(again.user(), grantee)) throw api(409, "iap_other_account", "다른 계정에 연결된 구매예요");
            if (ledger.purchaseState(route, key).equals("revoked")) throw api(409, "iap_purchase_refunded", "환불된 구매예요");
            out.status = "already";
        }
        // 어느 대상의 구매인지: 결제 의도에서 찾고, 없으면 앱이 보낸 대상을 쓴다. 다른 계정에 넣는 거래는 그 계정의 의도만 본다
        String reservation = body.reservation();
        String askedTarget = rules.target(body.target());
        if (!Objects.equals(grantee, user)) {
            reservation = "";
            askedTarget = "";
        }
        Intent intent = ledger.intentTarget(grantee, reservation, bought.units(), submitted.purchasedAt);
        if (intent.known()) askedTarget = intent.target();
        TargetResult tr = ledger.setTarget(route, key, askedTarget);
        out.target = tr.target();
        out.known = tr.known();
        if (tr.known()) {
            // 예약을 지나쳐 상한을 넘었으면 이 거래는 주지 않고 환불한다
            out.overCap = ledger.settleCap(grantee, route, key, rules.cap());
            if (out.overCap) log.warn("iap over cap: route={} user={} target={}", route, user, tr.target());
            // 고지는 대상이 정해진 때 한 번: 새로 넣으면서 대상을 알았을 때, 또는 대상을 몰랐던 거래에 이번에 대상을 채웠을 때
            if ((inserted || tr.filled()) && !body.restore()) notices.productGrant(grantee, submitted, bought.units(), tr.target(), out.overCap);
        }
        // 쓴 결제 의도를 지운다: 앱이 붙인 번호와 맞은 의도는 늘, 수량으로 찾은 의도는 이번에 넣었거나 채웠을 때만
        boolean byNumber = intent.known() && reservation != null && !reservation.isEmpty() && intent.id().equalsIgnoreCase(reservation);
        if (intent.known() && (byNumber || inserted || tr.filled())) ledger.releaseReservation(grantee, intent.id());
    }

    private IapApiException ownerGone(String how) { return api(409, "iap_owner_gone", rules.message("iap_owner_" + how)); }

    private IapApiException storeError(String route, StoreException e) {
        if (e.type() == StoreException.Type.NOT_FOUND) return api(404, "iap_purchase_not_found", "스토어에서 이 구매를 찾을 수 없어요");
        rest.note(route, e);
        log.warn("iap store lookup failed: route={} err={}", route, e.toString());
        return api(503, "iap_store_unavailable", "스토어에서 구매를 확인하고 있어요. 잠시 뒤 다시 확인할게요");
    }

    static boolean pastRetention(Instant purchasedAt, Instant now) {
        if (purchasedAt == null) return true; // 시각이 없으면 오래된 것으로 본다
        return purchasedAt.isBefore(now.atZone(java.time.ZoneOffset.UTC).minusYears(RETENTION_YEARS).plusDays(1).toInstant());
    }

    // ---- 환불 요청(구글만) ----

    /** 서버가 24시간에 요청한 환불 수가 상한 안인지. 세지 못하면 막는다(나간 돈은 되돌릴 수 없다) */
    boolean refundAllowed() {
        int limit = props.getRefundDailyCap();
        if (limit <= 0) return false;
        try {
            Integer n = ledger.jdbc.queryForObject("SELECT count(*)::int FROM iap_purchases WHERE refund_requested_at > now() - interval '24 hours'", Integer.class);
            return n != null && n < limit;
        } catch (RuntimeException e) {
            log.warn("iap refund cap check failed: {}", e.toString());
            return false;
        }
    }

    /**
     * 커밋 뒤 스토어 확인. 실패해도 스토어가 이미 확인(소비)됐다고 하면 끝난 것으로 보고 정상 반환한다(Go의 iapConfirmAfter와 같다).
     * 앱 제출과 스토어 알림이 같은 거래를 거의 같이 처리하면 늦은 쪽의 소비를 구글이 400(productNotOwnedByUser)으로 거절한다.
     * 소비해야 하는 구글 상품은 소비까지 됐어야 끝난 것이다. 한도 초과(429)는 다시 묻지 않고 그대로 던진다
     */
    void confirm(IapStore store, Ref ref, String productId, boolean consume) {
        try {
            calls.detached("confirm", () -> store.confirm(ref, productId, consume));
        } catch (RuntimeException e) {
            if (IapRest.isRateLimit(e)) throw e;
            boolean done;
            try {
                Purchase cur = calls.detached("lookup", () -> store.lookup(ref));
                done = consume && store.route().equals("google") ? cur.consumed : cur.acknowledged;
            } catch (RuntimeException lookupFailed) {
                throw e;
            }
            if (!done) throw e;
        }
    }

    /**
     * 주지 않은 거래의 환불을 스토어에 요청한다. DB 커밋 뒤에 부른다. 구글만 된다. 이미 요청했으면 다시 부르지 않고 true.
     * overCap이면 넘김 거래(고지에 autoRefund를 적는다), 아니면 주지 않은 거래(탈퇴·대상 모름).
     */
    boolean refund(IapStore store, String key, String orderId, boolean overCap) {
        if (!(store instanceof IapRefunder rf)) return false;
        String route = store.route();
        try {
            List<Boolean> requested = ledger.jdbc.query("SELECT refund_requested_at IS NOT NULL FROM iap_purchases WHERE route=? AND transaction_id=?"
                    + (overCap ? " AND over_cap" : ""), (rs, i) -> rs.getBoolean(1), route, key);
            if (requested.isEmpty()) return false;
            if (requested.get(0)) return true;
            if (orderId == null || orderId.isEmpty()) {
                // 주문 ID가 없으면(프로모션 코드 구매 등) 환불을 요청할 수 없다. 시도 상한으로 올려 대조에서 빼고 운영자가 처리한다
                log.warn("iap refund needs manual handling: route={} (no order id)", route);
                ledger.giveUpRefund(route, key);
                return false;
            }
            if (!refundAllowed()) return false; // 하루 상한에 걸렸거나 세기만 하는 모드. 시도 횟수를 쓰지 않는다
            boolean ok = true;
            try {
                calls.detached("refund", () -> rf.refund(orderId));
            } catch (RuntimeException e) {
                if (rest.note(route, e)) return false; // 스토어 한도는 이 거래의 실패가 아니다. 시도 횟수를 쓰지 않는다
                ok = false;
                log.warn("iap refund failed (will retry): route={} err={}", route, e.toString());
            }
            final boolean done = ok;
            // 스토어는 환불했을 수 있다. 기록이 끊기면 다음 바퀴가 같은 주문을 또 환불하려 한다
            IapStoreCalls.uninterrupted(() -> {
                ledger.noteRefundAttempt(route, key, done, overCap);
                if (done && overCap) {
                    ledger.jdbc.update("UPDATE iap_notices SET params = jsonb_set(params, '{autoRefund}', 'true') WHERE kind=? AND dedupe_key=?",
                            IapNotices.PRODUCT_OVER_CAP, IapNotices.overCapDedupe(route, key));
                }
            });
            return ok;
        } catch (RuntimeException e) {
            log.warn("iap refund: route={} err={}", route, e.toString());
            return false;
        }
    }
}
