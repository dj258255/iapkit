package io.github.dj258255.iapkit;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ArrayNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import io.github.dj258255.iapkit.store.AppleExternal;
import io.github.dj258255.iapkit.store.Env;
import io.github.dj258255.iapkit.store.ExternalException;
import io.github.dj258255.iapkit.store.ExternalPurchaseToken;
import io.github.dj258255.iapkit.store.StoreException;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Objects;
import java.util.Set;
import java.util.UUID;
import java.util.function.BooleanSupplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 애플 외부 구매 보고(spec.md 16.20, Go판 external.go). 같은 DB를 Go판과 함께 써도 되게 줄의 값, 잠금 이름, 시도를 먼저 커밋하는 순서가 같다.
 * <ul>
 *   <li>토큰: POST /iap/web/apple/tokens → 사용자와 묶어 iap_external_tokens에. 애플 알림으로 처음 안 토큰은 주인 없이 넣는다</li>
 *   <li>거래 줄: 정기 처리가 원장 줄마다 BUY, 취소 기록마다 REFUND 줄을 만든다(iap_external_lines)</li>
 *   <li>보고: 줄을 토큰마다 묶어 먼저 적고 보낸다. 결과를 모르면 같은 requestIdentifier로 받았는지 먼저 묻고 다시 보낸다</li>
 * </ul>
 */
class IapAppleReports {
    private static final Logger log = LoggerFactory.getLogger(IapAppleReports.class);
    /** 앱의 ObjectMapper 설정(이름 규칙 등)이 DB와 애플에 보내는 칸 이름을 바꾸지 않게 따로 둔다 */
    private static final ObjectMapper JSON = new ObjectMapper();

    static final int BATCH = 50;
    /** 한 사용자가 결제 없이 쌓아 둘 수 있는 보고 전 토큰 */
    static final int IDLE_MAX = 20;
    /** 보고 한 건에 담는 줄 */
    static final int MAX_LINES = 100;
    /** 거래 없이 이만큼 지난 토큰은 NO_LINE_ITEM(애플은 10일 뒤 UNREPORTED 알림을 보낸다) */
    static final Duration NO_SALE = Duration.ofDays(7);
    /** 알림으로만 안 토큰을 앱이 보내 줄 때까지 기다리는 시간 */
    static final Duration UNKNOWN_AGE = Duration.ofHours(24);
    static final Duration MAX_BACKOFF = Duration.ofHours(6);

    /** 애플 보고 통화(reportingCurrency 허용 값) */
    private static final Set<String> CURRENCIES = Set.of(("CLP EUR QAR COP VND EGP THB HKD NOK BRL GBP AUD SEK INR BGN ZAR KZT NGN TWD MXN CHF PEN DKK AED ILS KRW "
            + "PHP TZS PKR HUF IDR CNY MYR RUB RON SGD TRY CZK SAR USD NZD PLN JPY CAD").split(" "));

    private final IapWeb web;

    IapAppleReports(IapWeb web) { this.web = web; }

    private IapService svc() { return web.svc; }

    private org.springframework.jdbc.core.JdbcTemplate jdbc() { return web.svc.ledger.jdbc; }

    static IapApiException off() { return IapService.api(404, "iap_external_off", "외부 구매 보고를 쓰지 않아요"); }

    private static IapApiException badToken() { return IapService.api(400, "iap_external_token", "외부 구매 토큰을 읽지 못했어요"); }

    private static IapApiException taken() { return IapService.api(409, "iap_external_token_taken", "다른 계정의 외부 구매 토큰이에요"); }

    /** 2^attempts 분, 6시간까지 */
    static double backoffSeconds(int attempts) {
        return Math.min(Duration.ofMinutes(1L << Math.min(attempts, 20)).toSeconds(), MAX_BACKOFF.toSeconds());
    }

    /** n바이트(UTF-8) 안으로 자른다. 글자 중간에서 자르지 않는다 */
    static String trim(String s, int n) {
        int bytes = 0, i = 0;
        while (i < s.length()) {
            int c = s.codePointAt(i);
            bytes += c < 0x80 ? 1 : c < 0x800 ? 2 : c < 0x10000 ? 3 : 4;
            if (bytes > n) break;
            i += Character.charCount(c);
        }
        return s.substring(0, i);
    }

    /** Go의 math.Round와 같이 반은 0에서 먼 쪽으로 */
    static long round(double v) { return v < 0 ? -Math.round(-v) : Math.round(v); }

    private static String write(Object v) {
        try {
            return JSON.writeValueAsString(v);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("iap external body", e);
        }
    }

    private static <T> T read(String body, Class<T> type) {
        try {
            return JSON.readValue(body, type);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("iap external: stored body unreadable"); // 본문을 문구에 싣지 않는다
        }
    }

    // ---- 토큰 ----

    /** POST /iap/web/apple/tokens {token} → {externalPurchaseId, tokenType, expiresAt?}. 같은 토큰을 다시 보내도 된다 */
    IapReply token(Object user, String raw) {
        ExternalPurchaseToken t;
        try {
            t = ExternalPurchaseToken.decode(raw);
        } catch (StoreException e) {
            throw badToken();
        }
        if (!t.bundleId().equals(web.appleExternal.bundleId()) || t.createdAt().isAfter(Instant.now().plus(Duration.ofHours(1)))) throw badToken();
        // 토큰은 서명이 없고 애플에 물어볼 길도 없다. 지어낸 토큰을 쏟아부어 거절 보고 · 경보를 넘치게 하지 못하게
        // 제출 속도와, 결제가 걸리지 않은 채 보고를 기다리는 토큰 수를 묶는다
        if (!svc().allow(user)) throw svc().tooMany();
        Object owner = svc().inTx(() -> {
            // 세기와 넣기를 사용자마다 한 줄로 세운다(동시 요청이 상한을 넘지 않게)
            jdbc().query("SELECT pg_advisory_xact_lock(hashtextextended('iapkit.external:' || ?, 0))", rs -> { }, String.valueOf(user));
            Integer idle = jdbc().queryForObject("""
                    SELECT count(*)::int FROM iap_external_tokens t WHERE t.user_id=? AND t.report_state='open' AND t.external_purchase_id<>?
                    AND NOT EXISTS (SELECT 1 FROM iap_payments p WHERE p.external_purchase_id=t.external_purchase_id)""",
                    Integer.class, user, t.externalPurchaseId());
            if (idle != null && idle >= IDLE_MAX) throw IapService.api(429, "iap_external_too_many", "외부 구매 토큰이 너무 많아요. 잠시 뒤 다시 해 주세요");
            // 알림으로 먼저 안 토큰을 앱이 가져가면 앱 토큰이다(거래가 없으면 NO_LINE_ITEM으로 보고한다)
            return jdbc().queryForObject("""
                    INSERT INTO iap_external_tokens(external_purchase_id, user_id, env, token_type, token_created_at, token_expires_at, source)
                    VALUES(?,?,?,nullif(?,''),?,?,'app')
                    ON CONFLICT (external_purchase_id) DO UPDATE SET user_id=coalesce(iap_external_tokens.user_id, EXCLUDED.user_id),
                        source=CASE WHEN iap_external_tokens.user_id IS NULL THEN 'app' ELSE iap_external_tokens.source END, updated_at=now()
                    RETURNING user_id""", (rs, i) -> rs.getObject(1), t.externalPurchaseId(), user, t.env().value(), t.tokenType(),
                    IapLedger.ts(t.createdAt()), IapLedger.ts(t.expiresAt()));
        });
        if (!Objects.equals(owner, user)) throw taken();
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("externalPurchaseId", t.externalPurchaseId());
        out.put("tokenType", t.tokenType());
        if (t.expiresAt() != null) out.put("expiresAt", IapLedger.stamp(t.expiresAt()));
        return IapReply.ok(out);
    }

    /** 결제창에 붙일 토큰이 이 사용자의 것이고 쓸 수 있는지 본다(결제창 트랜잭션 안에서) */
    void check(Object user, String id, Env env) {
        if (web.appleExternal == null) throw off();
        record Row(Object owner, String env, Instant expires, String reported) {}
        List<Row> rows = jdbc().query("SELECT user_id, env, token_expires_at, report_state FROM iap_external_tokens WHERE external_purchase_id=? FOR SHARE",
                (rs, i) -> new Row(rs.getObject(1), rs.getString(2), IapLedger.instant(rs, "token_expires_at"), rs.getString(4)), id);
        if (rows.isEmpty()) throw badToken(); // 앱이 토큰을 먼저 보내야 한다
        Row r = rows.get(0);
        if (!Objects.equals(r.owner(), user)) throw taken();
        if (!r.env().equals(env.value())) throw badToken(); // 샌드박스 토큰으로 운영 결제(또는 반대)
        if (r.expires() != null && !r.expires().isAfter(Instant.now())) {
            throw IapService.api(409, "iap_external_token_expired", "외부 구매 토큰이 만료됐어요. 앱에서 다시 받아 주세요");
        }
        // 거래 없음 · 모르는 토큰으로 이미 보고했다. 같은 토큰에 거래를 더 보고하지 않는다
        if (!r.reported().equals("open")) throw IapService.api(409, "iap_external_token_expired", "외부 구매 토큰을 다시 받아 주세요");
    }

    /** 애플 알림으로 받은 토큰을 넣는다. 이미 있으면 그대로 둔다. 처리하지 않은 까닭을 준다(처리했으면 빈 값) */
    String noticed(ExternalPurchaseToken t) {
        if (web.appleExternal == null) return "외부 구매 보고 꺼짐";
        if (!web.moduleOn()) return "web 모듈 없음";
        jdbc().update("""
                INSERT INTO iap_external_tokens(external_purchase_id, env, token_type, token_created_at, token_expires_at, source)
                VALUES(?,?,nullif(?,''),?,?,'notification') ON CONFLICT (external_purchase_id) DO NOTHING""",
                t.externalPurchaseId(), t.env().value(), t.tokenType(), IapLedger.ts(t.createdAt()), IapLedger.ts(t.expiresAt()));
        return "";
    }

    // ---- 정기 처리 ----

    /** 거래 줄을 만들고, 보고를 적고, 보낸다. 한 단계가 실패해도 다음 단계는 돈다 */
    int sweep(BooleanSupplier over) {
        if (web.appleExternal == null) return 0;
        int n = 0;
        if (web.externalTax != null) {
            try {
                n += buyLines(over);
            } catch (RuntimeException e) {
                log.warn("iap external buy lines failed: {}", IapWeb.brief(e));
            }
            try {
                n += refundLines(over);
            } catch (RuntimeException e) {
                log.warn("iap external refund lines failed: {}", IapWeb.brief(e));
            }
        }
        try {
            queue();
        } catch (RuntimeException e) {
            log.warn("iap external report queue failed: {}", IapWeb.brief(e));
        }
        return n + send(over);
    }

    private record Ledger(long id, String route, String originalId, String productId, String kind, long priceMilli, String currency, String country,
                          Instant at, Instant periodStart, Instant periodEnd, String token) {}

    /** 토큰으로 일어난 원장 줄마다 BUY 줄을 만든다 */
    private int buyLines(BooleanSupplier over) {
        if (web.providers.isEmpty()) return 0;
        int n = 0, failed = 0;
        long after = Long.MIN_VALUE;
        String first = "";
        // 계속 실패하는 줄(가격이나 세금을 모르는 줄)이 한 묶음을 채워도 뒤의 줄을 막지 않게, 만든 줄이 한 묶음이 될 때까지 넘겨 본다
        pages:
        while (n < BATCH) {
            List<Ledger> todo = web.svc.ledger.named.query("""
                    SELECT pu.id, pu.route, pu.original_id, pu.product_id, pu.kind, coalesce(pu.price_milli,0),
                        coalesce(pu.currency,''), coalesce(pu.country,''), pu.purchased_at, pu.service_period_start, pu.service_period_end, tok.external_purchase_id
                    FROM iap_purchases pu
                    JOIN LATERAL (SELECT p.external_purchase_id FROM iap_payments p
                        WHERE p.route=pu.route AND p.external_purchase_id IS NOT NULL AND (p.purchase_id=pu.id OR p.subscription_id=pu.original_id)
                        ORDER BY p.id LIMIT 1) tok ON true
                    WHERE pu.route IN (:routes) AND NOT EXISTS (SELECT 1 FROM iap_external_lines l WHERE l.purchase_id=pu.id)
                    AND pu.id > :after ORDER BY pu.id LIMIT :limit""",
                    IapWeb.routesParam(web.routes()).addValue("limit", BATCH).addValue("after", after),
                    (rs, i) -> new Ledger(rs.getLong(1), rs.getString(2), rs.getString(3), rs.getString(4), rs.getString(5), rs.getLong(6), rs.getString(7),
                            rs.getString(8), IapLedger.instant(rs, "purchased_at"), IapLedger.instant(rs, "service_period_start"),
                            IapLedger.instant(rs, "service_period_end"), rs.getString(12)));
            for (Ledger l : todo) {
                if (over.getAsBoolean()) break pages;
                after = l.id();
                try {
                    if (buyLine(l)) n++;
                } catch (Exception e) {
                    String why = IapWeb.brief(e);
                    log.warn("iap external buy line: purchase={} err={}", l.id(), why);
                    if (failed++ == 0) first = why;
                }
            }
            if (todo.size() < BATCH) break;
        }
        if (failed > 0) web.pay.alert("apple external purchase lines failed: " + failed + " (first: " + first + ")");
        return n;
    }

    private boolean buyLine(Ledger l) throws Exception {
        if (l.priceMilli() <= 0 || l.currency().isEmpty()) throw new IllegalStateException("purchase " + l.id() + " has no price");
        IapExternalTax.Tax tax = web.externalTax.tax(new IapExternalTax.Input("apple", l.productId(), l.country(), l.currency(), l.priceMilli(), l.at()));
        Amounts a = amounts(l.currency(), l.priceMilli(), tax);
        String id = UUID.randomUUID().toString();
        boolean subscription = l.kind().equals("subscription");
        return svc().inTx(() -> {
            String event = "", ref = null;
            long start = 0, end = 0;
            Integer days = null;
            if (subscription) {
                // 이 구독의 앞선 원장 줄이 줄을 아직 못 만들었으면 기다린다(구독 시작이 먼저 나가야 갱신이 가리킬 수 있다)
                Boolean waiting = jdbc().queryForObject("""
                        SELECT EXISTS(SELECT 1 FROM iap_purchases pu WHERE pu.route=? AND pu.original_id=? AND pu.id < ?
                        AND NOT EXISTS (SELECT 1 FROM iap_external_lines l WHERE l.purchase_id=pu.id))""", Boolean.class, l.route(), l.originalId(), l.id());
                if (Boolean.TRUE.equals(waiting)) return false;
                // 원장 줄을 JOIN하지 않는다: 탈퇴한 사용자의 구독 시작 원장 줄은 보관 정리로 옮겨졌을 수 있다(#146)
                List<Object[]> first = jdbc().query("""
                        SELECT line_item_id::text, (body->>'subscriptionStartDate')::bigint FROM iap_external_lines
                        WHERE route=? AND original_id=? AND event_type='BUY' ORDER BY purchase_id LIMIT 1""",
                        (rs, i) -> new Object[] {rs.getString(1), rs.getLong(2)}, l.route(), l.originalId());
                Instant from = l.at(), to = l.at();
                if (l.periodStart() != null && l.periodEnd() != null) {
                    from = l.periodStart();
                    to = l.periodEnd();
                }
                start = from.toEpochMilli();
                end = to.toEpochMilli();
                days = 0;
                if (first.isEmpty()) {
                    event = "SUBSCRIPTION_START";
                } else {
                    // 갱신: 구독 시작부터 이번 기간 시작까지 돈을 낸 날 수(무료 기간은 다루지 않는다)
                    event = "RENEWAL";
                    ref = (String) first.get(0)[0];
                    days = (int) round((start - (long) first.get(0)[1]) / (double) Duration.ofDays(1).toMillis());
                }
            }
            AppleExternal.LineItem item = new AppleExternal.LineItem(id, l.at().toEpochMilli(), "BUY", subscription ? "SUBSCRIPTION" : "ONE_TIME_BUY",
                    l.productId(), 1, a.inclusive(), a.inclusive() - a.tax(), a.tax(), a.inclusive() - a.tax(), a.taxCountry(), a.pricing(), a.reporting(),
                    a.rate(), ref, event, start, end, days);
            jdbc().update("""
                    INSERT INTO iap_external_lines(line_item_id, external_purchase_id, event_type, purchase_id, route, original_id, reference_line_id, body)
                    VALUES(?::uuid,?,'BUY',?,?,?,?::uuid,?::jsonb) ON CONFLICT DO NOTHING""",
                    id, l.token(), l.id(), l.route(), subscription ? l.originalId() : null, ref, write(item));
            return true;
        });
    }

    /** 보고 통화의 금액 칸 */
    record Amounts(long inclusive, long tax, double rate, String taxCountry, String pricing, String reporting) {}

    /** 애플 규칙: 포함 = 제외 + 세금. 결제 통화가 보고 통화 목록에 있으면 그 통화로, 없으면 EUR · USD와 환율 */
    static Amounts amounts(String currency, long inclMilli, IapExternalTax.Tax t) {
        if (t.taxCountry().length() != 3 || t.taxMilli() < 0 || t.taxMilli() > inclMilli) throw new IllegalArgumentException("external tax: bad tax " + t);
        String rc = t.reportingCurrency().toUpperCase(java.util.Locale.ROOT);
        if (rc.isEmpty()) rc = currency;
        if (rc.equals(currency)) {
            if (!CURRENCIES.contains(currency)) throw new IllegalArgumentException("external tax: " + currency + " is not an Apple reporting currency, use EUR or USD with a rate");
        } else if (CURRENCIES.contains(currency)) {
            throw new IllegalArgumentException("external tax: report " + currency + " in " + currency + " itself");
        } else if (!rc.equals("EUR") && !rc.equals("USD")) {
            throw new IllegalArgumentException("external tax: reporting currency " + rc + " must be EUR or USD");
        } else if (!(t.exchangeRate() > 0)) {
            throw new IllegalArgumentException("external tax: exchange rate required for " + currency + " → " + rc);
        }
        long incl = inclMilli, tax = t.taxMilli();
        double rate = 0;
        if (!rc.equals(currency)) {
            incl = round(inclMilli * t.exchangeRate());
            tax = round(t.taxMilli() * t.exchangeRate());
            rate = t.exchangeRate();
        }
        return new Amounts(incl, tax, rate, t.taxCountry().toUpperCase(java.util.Locale.ROOT), currency, rc);
    }

    /** BUY 줄이 있는 결제의 취소 기록마다 REFUND 줄을 만든다. 금액 · 세금은 원래 줄에서 비율로 나눈다 */
    private int refundLines(BooleanSupplier over) {
        record Cancel(long id, long amount, Instant at, long paid, String buyId, String token, String buy) {}
        List<Cancel> todo = jdbc().query("""
                SELECT c.id, c.amount, c.canceled_at, p.amount, b.line_item_id::text, b.external_purchase_id, b.body::text
                FROM iap_payment_cancels c JOIN iap_payments p ON p.id=c.payment_id
                JOIN iap_external_lines b ON b.purchase_id=p.purchase_id AND b.event_type='BUY'
                WHERE NOT EXISTS (SELECT 1 FROM iap_external_lines r WHERE r.cancel_id=c.id)
                ORDER BY c.id LIMIT ?""",
                (rs, i) -> new Cancel(rs.getLong(1), rs.getLong(2), IapLedger.instant(rs, "canceled_at"), rs.getLong(4), rs.getString(5), rs.getString(6),
                        rs.getString(7)), BATCH);
        int n = 0;
        for (Cancel c : todo) {
            if (over.getAsBoolean()) break;
            AppleExternal.LineItem b = read(c.buy(), AppleExternal.LineItem.class);
            long incl = round((double) b.amountTaxInclusive() * c.amount() / c.paid());
            long tax = round((double) b.taxAmount() * c.amount() / c.paid());
            long excl = incl - tax;
            String id = UUID.randomUUID().toString();
            svc().inTx(() -> {
                // 원래 구매에서 지금까지(이번 포함) 환불한 세금 제외 금액을 뺀 값
                Long refunded = jdbc().queryForObject("""
                        SELECT coalesce(sum((body->>'amountTaxExclusive')::bigint),0)::bigint FROM iap_external_lines
                        WHERE reference_line_id=?::uuid AND event_type='REFUND'""", Long.class, c.buyId());
                AppleExternal.LineItem item = new AppleExternal.LineItem(id, c.at().toEpochMilli(), "REFUND", "", "", 0, incl, excl, tax,
                        b.amountTaxExclusive() - (refunded == null ? 0 : refunded) - excl, b.taxCountry(), b.pricingCurrency(), b.reportingCurrency(),
                        b.exchangeRate(), c.buyId(), "", 0, 0, null);
                jdbc().update("""
                        INSERT INTO iap_external_lines(line_item_id, external_purchase_id, event_type, cancel_id, reference_line_id, body)
                        VALUES(?::uuid,?,'REFUND',?,?::uuid,?::jsonb) ON CONFLICT DO NOTHING""", id, c.token(), c.id(), c.buyId(), write(item));
                return null;
            });
            n++;
        }
        return n;
    }

    /** 보낼 보고를 적는다: 보내지 않은 줄(LINE_ITEM), 거래 없이 지난 토큰(NO_LINE_ITEM), 애플만 아는 토큰(UNRECOGNIZED_TOKEN) */
    private void queue() {
        svc().inTx(() -> {
            // 1. 줄 보고: 토큰마다 한 건, 줄은 오래된 것부터 MAX_LINES개까지
            List<String> tokens = jdbc().queryForList("SELECT DISTINCT external_purchase_id FROM iap_external_lines WHERE request_id IS NULL LIMIT ?", String.class, BATCH);
            for (String token : tokens) {
                String req = UUID.randomUUID().toString();
                jdbc().update("""
                        WITH picked AS (
                            SELECT line_item_id FROM iap_external_lines WHERE external_purchase_id=? AND request_id IS NULL
                            ORDER BY created_at, line_item_id LIMIT ? FOR UPDATE)
                        UPDATE iap_external_lines l SET request_id=?::uuid FROM picked WHERE l.line_item_id=picked.line_item_id""", token, MAX_LINES, req);
                List<String> items = jdbc().queryForList("SELECT body::text FROM iap_external_lines WHERE request_id=?::uuid ORDER BY created_at, line_item_id",
                        String.class, req);
                if (items.isEmpty()) continue;
                ObjectNode body = JSON.createObjectNode().put("requestIdentifier", req).put("externalPurchaseId", token).put("status", AppleExternal.LINE_ITEM);
                ArrayNode lines = body.putArray("lineItems");
                for (String item : items) lines.add(read(item, ObjectNode.class));
                insertReport(req, token, AppleExternal.LINE_ITEM, write(body));
            }
            // 2. 거래 없음: 앱이 보낸 토큰인데 결제가 끝나지 않았고(진행 중 · 끝난 결제 없음) 줄도 없이 기한(커스텀 링크는 만료, 그 밖은 7일)이 지났다
            queueStatus(AppleExternal.NO_LINE_ITEM, "no_line_item",
                    "t.source='app' AND coalesce(t.token_expires_at, t.token_created_at + make_interval(secs => ?)) <= now()", NO_SALE);
            // 3. 모르는 토큰: 애플 알림으로만 알았고 하루가 지나도 앱이 보내지 않았다
            queueStatus(AppleExternal.UNRECOGNIZED_TOKEN, "unrecognized",
                    "t.source='notification' AND t.user_id IS NULL AND t.created_at <= now() - make_interval(secs => ?)", UNKNOWN_AGE);
            return null;
        });
    }

    private void insertReport(String req, String token, String status, String body) {
        jdbc().update("INSERT INTO iap_external_reports(request_id, external_purchase_id, status, body) VALUES(?::uuid,?,?,?::jsonb)", req, token, status, body);
    }

    private void queueStatus(String status, String state, String where, Duration age) {
        List<String> ids = jdbc().queryForList("SELECT t.external_purchase_id FROM iap_external_tokens t WHERE t.report_state='open' AND " + where
                + " AND NOT EXISTS (SELECT 1 FROM iap_external_lines l WHERE l.external_purchase_id=t.external_purchase_id)"
                + " AND NOT EXISTS (SELECT 1 FROM iap_payments p WHERE p.external_purchase_id=t.external_purchase_id"
                + " AND p.state NOT IN ('failed','expired','conflicted'))"
                + " ORDER BY t.created_at LIMIT " + BATCH + " FOR UPDATE OF t SKIP LOCKED", String.class, (double) age.toSeconds());
        for (String id : ids) {
            String req = UUID.randomUUID().toString();
            insertReport(req, id, status, write(new AppleExternal.Report(req, id, status, null)));
            jdbc().update("UPDATE iap_external_tokens SET report_state=?, updated_at=now() WHERE external_purchase_id=?", state, id);
        }
    }

    /** 때가 된 보고를 보낸다. 한 번 시도한 보고는 받았는지 먼저 묻는다(같은 보고를 두 번 보내면 애플이 400을 준다) */
    private int send(BooleanSupplier over) {
        record Pending(String id, String token, String body, int attempts) {}
        List<Pending> todo = jdbc().query("""
                SELECT request_id::text, external_purchase_id, body::text, attempts FROM iap_external_reports
                WHERE state='pending' AND next_try_at <= now() ORDER BY created_at LIMIT ?""",
                (rs, i) -> new Pending(rs.getString(1), rs.getString(2), rs.getString(3), rs.getInt(4)), BATCH);
        AppleExternal client = web.appleExternal;
        int n = 0;
        for (Pending p : todo) {
            if (over.getAsBoolean()) break;
            AppleExternal.Report report = read(p.body(), AppleExternal.Report.class);
            boolean sandbox = p.token().startsWith("SANDBOX");
            // 보내기 전에 시도를 먼저 적는다. 보낸 뒤 적지 못하고 꺼져도 다음 바퀴가 조회부터 해서
            // 애플이 이미 받은 보고를 같은 요청 ID로 다시 보내지 않는다(중복은 400이라 거절로 잘못 닫힌다)
            int claimed = jdbc().update("""
                    UPDATE iap_external_reports SET attempts=attempts+1, next_try_at=now()+make_interval(secs => ?)
                    WHERE request_id=?::uuid AND state='pending' AND attempts=?""", backoffSeconds(p.attempts()), p.id(), p.attempts());
            if (claimed == 0) continue; // 다른 처리가 먼저 집었다
            RuntimeException failure = null;
            try {
                svc().calls.call("external report", () -> {
                    deliver(client, p.id(), report, sandbox, p.attempts());
                    return null;
                });
            } catch (RuntimeException e) {
                failure = e;
            }
            RuntimeException err = failure;
            boolean[] accepted = {false};
            // 결과는 정기 처리를 끄는 중이어도 적는다
            IapStoreCalls.uninterrupted(() -> accepted[0] = settle(p.id(), err));
            if (accepted[0]) n++;
        }
        return n;
    }

    private static void deliver(AppleExternal client, String id, AppleExternal.Report report, boolean sandbox, int attempts) {
        if (attempts > 0) {
            try {
                client.get(id, sandbox);
                return; // 앞선 시도가 닿았다
            } catch (ExternalException e) {
                if (e.type() != ExternalException.Type.NOT_FOUND) throw e;
            }
        }
        try {
            client.send(report);
        } catch (ExternalException e) {
            if (e.type() != ExternalException.Type.REJECTED) throw e;
            // 400은 하나도 받지 않았다는 뜻이지만, 앞서 받은 같은 요청 ID의 중복일 수도 있어 한 번 더 묻는다
            try {
                client.get(id, sandbox);
            } catch (ExternalException g) {
                if (g.type() == ExternalException.Type.NOT_FOUND) throw e;
                throw g; // 모름: 다음 바퀴가 다시 묻는다
            }
        }
    }

    private boolean settle(String id, RuntimeException err) {
        if (err == null) {
            jdbc().update("UPDATE iap_external_reports SET state='accepted', accepted_at=now(), last_error=NULL WHERE request_id=?::uuid", id);
            return true;
        }
        if (err instanceof ExternalException e && e.type() == ExternalException.Type.REJECTED) {
            // 애플이 보고를 하나도 받지 않았다. 운영자가 고쳐 다시 보낸다. 토큰과 애플의 사유 문장은 경보에 싣지 않는다(사유는 last_error)
            web.pay.alert("apple external purchase report rejected: request=" + id + " code=" + e.code());
            jdbc().update("UPDATE iap_external_reports SET state='rejected', last_error=? WHERE request_id=?::uuid", trim(e.code() + " " + e.detail(), 500), id);
            return false;
        }
        String why = IapWeb.brief(err);
        log.warn("iap external report: request={} err={}", id, why);
        jdbc().update("UPDATE iap_external_reports SET last_error=? WHERE request_id=?::uuid", trim(why, 500), id);
        return false;
    }

    // ---- 운영자 ----

    /** 보고 목록. state=pending|accepted|rejected|requeued, 최근 것부터 100건 */
    IapReply reports(String state) {
        return IapReply.ok(Map.of("reports", IapAdminController.rows(jdbc(), """
                SELECT request_id::text AS "requestId", external_purchase_id AS "externalPurchaseId", status, state, attempts,
                    coalesce(last_error,'') AS "lastError", created_at AS "createdAt", accepted_at AS "acceptedAt",
                    (SELECT count(*)::int FROM iap_external_lines l WHERE l.request_id=x.request_id) AS "lines"
                FROM iap_external_reports x WHERE ?='' OR state=? ORDER BY created_at DESC LIMIT 100""", state, state)));
    }

    /**
     * 애플이 거절한 보고를 다시 보낼 수 있게 푼다. 보고는 requeued로 닫고, 줄은 다음 정기 처리가 새 요청 ID로 다시 묶는다.
     * rebuild면 줄을 지워 지금의 세금으로 다시 만든다(다른 보고의 줄이 가리키는 줄이 있으면 409). 거래 없음 · 모르는 토큰 보고는 토큰을 열어 다시 판단하게 한다
     */
    IapReply requeue(String id, boolean rebuild) {
        svc().inTx(() -> {
            List<String[]> rows = jdbc().query("SELECT external_purchase_id, state, status FROM iap_external_reports WHERE request_id::text=? FOR UPDATE",
                    (rs, i) -> new String[] {rs.getString(1), rs.getString(2), rs.getString(3)}, id);
            if (rows.isEmpty()) throw svc().keyed(404, "not_found", "not_found");
            String[] r = rows.get(0);
            if (!r[1].equals("rejected")) throw IapService.api(409, "iap_external_not_rejected", "거절된 보고만 다시 보낼 수 있어요");
            if (rebuild) {
                Boolean used = jdbc().queryForObject("""
                        SELECT EXISTS (SELECT 1 FROM iap_external_lines o JOIN iap_external_lines l ON o.reference_line_id=l.line_item_id
                        WHERE l.request_id::text=? AND o.request_id IS DISTINCT FROM l.request_id)""", Boolean.class, id);
                if (Boolean.TRUE.equals(used)) {
                    throw IapService.api(409, "iap_external_line_referenced", "다른 보고의 줄이 이 보고의 줄을 가리켜 다시 만들 수 없어요");
                }
                jdbc().update("DELETE FROM iap_external_lines WHERE request_id::text=?", id);
            } else {
                jdbc().update("UPDATE iap_external_lines SET request_id=NULL WHERE request_id::text=?", id);
            }
            if (!r[2].equals(AppleExternal.LINE_ITEM)) {
                jdbc().update("UPDATE iap_external_tokens SET report_state='open', updated_at=now() WHERE external_purchase_id=?", r[0]);
            }
            jdbc().update("UPDATE iap_external_reports SET state='requeued' WHERE request_id::text=?", id);
            return null;
        });
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("requestId", id);
        out.put("state", "requeued");
        return IapReply.ok(out);
    }
}
