package io.github.dj258255.iapkit;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.ObjectMapper;
import io.github.dj258255.iapkit.store.ExternalException;
import io.github.dj258255.iapkit.store.GoogleExternal;
import java.time.Instant;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.UUID;
import java.util.function.BooleanSupplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 구글 Play 대체 결제 · 외부 혜택 거래 보고(spec.md 16.21, Go판 google_external.go).
 * 정기 처리가 토큰으로 일어난 원장 줄마다 거래 하나, 취소 기록마다 환불 하나를 만들어 보낸다.
 * <ul>
 *   <li>거래 ID는 우리가 정한다(무작위 iapkit-t…, 환불은 iapkit-r…). 결과를 모르면 조회로 확인한 뒤 다시 보낸다</li>
 *   <li>같은 거래의 환불은 차례대로 보낸다. 남은 것을 다 돌려주는 마지막 환불은 전액 환불로 보낸다</li>
 * </ul>
 */
class IapGoogleReports {
    private static final Logger log = LoggerFactory.getLogger(IapGoogleReports.class);
    private static final ObjectMapper JSON = new ObjectMapper();
    static final int BATCH = 50;
    /** 결과 모름이 이만큼 이어지면 경보(구매 뒤 24시간 기한) */
    static final int ALERT_TRY = 5;

    private final IapWeb web;

    IapGoogleReports(IapWeb web) { this.web = web; }

    private IapService svc() { return web.svc; }

    private org.springframework.jdbc.core.JdbcTemplate jdbc() { return web.svc.ledger.jdbc; }

    // 거래 · 환불 ID는 무작위다. DB 일련번호로 지으면 개발 · 운영 DB가 같은 패키지에 보고할 때 겹친다
    private static String txnId() { return "iapkit-t" + UUID.randomUUID().toString().replace("-", ""); }

    private static String refundId() { return "iapkit-r" + UUID.randomUUID().toString().replace("-", ""); }

    private static String write(Object v) {
        try {
            return JSON.writeValueAsString(v);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("iap google external body", e);
        }
    }

    private static <T> T read(String body, Class<T> type) {
        try {
            return JSON.readValue(body, type);
        } catch (JsonProcessingException e) {
            throw new IllegalStateException("iap google external: stored body unreadable"); // 본문(토큰)을 문구에 싣지 않는다
        }
    }

    int sweep(BooleanSupplier over) {
        if (web.googleExternal == null) return 0;
        int n = 0;
        if (web.externalTax != null) {
            n += stage("transactions", () -> txns(over));
            n += stage("refunds", () -> refunds(over));
        }
        n += stage("send transactions", () -> sendTxns(over));
        n += stage("send refunds", () -> sendRefunds(over));
        return n;
    }

    /** 한 단계가 실패해도 다음 단계는 돈다 */
    private static int stage(String what, java.util.function.IntSupplier body) {
        try {
            return body.getAsInt();
        } catch (RuntimeException e) {
            log.warn("iap google external {} failed: {}", what, IapWeb.brief(e));
            return 0;
        }
    }

    private record Ledger(long id, String route, String originalId, String productId, String kind, long priceMilli, String currency, String country,
                          Instant at, String token) {}

    /** 구글 토큰으로 일어난 원장 줄에서 보낼 거래를 만든다 */
    private int txns(BooleanSupplier over) {
        if (web.providers.isEmpty()) return 0;
        int n = 0, failed = 0;
        long after = Long.MIN_VALUE;
        String first = "";
        // 계속 실패하는 줄(가격이나 세금을 모르는 줄)이 한 묶음을 채워도 뒤의 줄을 막지 않게, 만든 줄이 한 묶음이 될 때까지 넘겨 본다
        pages:
        while (n < BATCH) {
            List<Ledger> todo = web.svc.ledger.named.query("""
                    SELECT pu.id, pu.route, pu.original_id, pu.product_id, pu.kind, coalesce(pu.price_milli,0),
                        coalesce(pu.currency,''), coalesce(pu.country,''), pu.purchased_at, tok.google_external_token
                    FROM iap_purchases pu
                    JOIN LATERAL (SELECT p.google_external_token FROM iap_payments p
                        WHERE p.route=pu.route AND p.google_external_token IS NOT NULL AND (p.purchase_id=pu.id OR p.subscription_id=pu.original_id)
                        ORDER BY p.id LIMIT 1) tok ON true
                    WHERE pu.route IN (:routes) AND NOT EXISTS (SELECT 1 FROM iap_google_external_txns t WHERE t.purchase_id=pu.id)
                    AND pu.id > :after ORDER BY pu.id LIMIT :limit""",
                    IapWeb.routesParam(web.routes()).addValue("limit", BATCH).addValue("after", after),
                    (rs, i) -> new Ledger(rs.getLong(1), rs.getString(2), rs.getString(3), rs.getString(4), rs.getString(5), rs.getLong(6), rs.getString(7),
                            rs.getString(8), IapLedger.instant(rs, "purchased_at"), rs.getString(10)));
            for (Ledger l : todo) {
                if (over.getAsBoolean()) break pages;
                after = l.id();
                try {
                    if (txn(l)) n++;
                } catch (Exception e) {
                    String why = IapWeb.brief(e);
                    log.warn("iap google external txn: purchase={} err={}", l.id(), why);
                    if (failed++ == 0) first = why;
                }
            }
            if (todo.size() < BATCH) break;
        }
        if (failed > 0) web.pay.alert("google external transactions failed: " + failed + " (first: " + first + ")");
        return n;
    }

    private boolean txn(Ledger l) throws Exception {
        if (l.priceMilli() <= 0 || l.currency().isEmpty()) throw new IllegalStateException("purchase " + l.id() + " has no price");
        IapExternalTax.Tax tax = web.externalTax.tax(new IapExternalTax.Input("google", l.productId(), l.country(), l.currency(), l.priceMilli(), l.at()));
        Amounts a = amounts(l.currency(), l.priceMilli(), tax);
        String id = txnId();
        boolean recurring = l.kind().equals("subscription");
        return svc().inTx(() -> {
            String token = l.token(), initial = null;
            if (recurring) {
                // 앞선 원장 줄이 거래를 아직 못 만들었으면 기다린다(첫 거래가 먼저 있어야 갱신이 가리킨다)
                Boolean waiting = jdbc().queryForObject("""
                        SELECT EXISTS(SELECT 1 FROM iap_purchases pu WHERE pu.route=? AND pu.original_id=? AND pu.id < ?
                        AND NOT EXISTS (SELECT 1 FROM iap_google_external_txns t WHERE t.purchase_id=pu.id))""", Boolean.class, l.route(), l.originalId(), l.id());
                if (Boolean.TRUE.equals(waiting)) return false;
                List<String> first = jdbc().queryForList("""
                        SELECT external_transaction_id FROM iap_google_external_txns
                        WHERE route=? AND original_id=? AND initial_id IS NULL ORDER BY purchase_id LIMIT 1""", String.class, l.route(), l.originalId());
                if (!first.isEmpty()) {
                    initial = first.get(0);
                    token = "";
                }
            }
            var t = new GoogleExternal.Transaction(id, a.preTaxMicros(), a.taxMicros(), l.currency(), l.at().toString(), a.regionCode(), a.administrativeArea(),
                    token, recurring, initial == null ? "" : initial);
            jdbc().update("""
                    INSERT INTO iap_google_external_txns(external_transaction_id, purchase_id, route, original_id, initial_id, pre_tax_micros, currency, body)
                    VALUES(?,?,?,?,?,?,?,?::jsonb) ON CONFLICT DO NOTHING""",
                    id, l.id(), l.route(), recurring ? l.originalId() : null, initial, t.preTaxMicros(), t.currency(), write(t));
            return true;
        });
    }

    record Amounts(long preTaxMicros, long taxMicros, String regionCode, String administrativeArea) {}

    /** 세금 포함 금액(milli)과 앱이 정한 세금으로 구글 거래 금액(micros)을 만든다. 구글은 거래 통화 그대로 받는다 */
    static Amounts amounts(String currency, long inclMilli, IapExternalTax.Tax t) {
        String region = t.taxCountry().toUpperCase(java.util.Locale.ROOT);
        if (region.length() != 2) throw new IllegalArgumentException("external tax: google needs a two-letter region, got \"" + t.taxCountry() + "\"");
        if (t.taxMilli() < 0 || t.taxMilli() > inclMilli) throw new IllegalArgumentException("external tax: bad tax " + t.taxMilli() + " of " + inclMilli);
        if (!t.reportingCurrency().isEmpty() && !t.reportingCurrency().equalsIgnoreCase(currency) || t.exchangeRate() != 0) {
            throw new IllegalArgumentException("external tax: google is reported in the transaction currency " + currency);
        }
        if (region.equals("IN") && t.administrativeArea().isEmpty()) {
            throw new IllegalArgumentException("external tax: google needs the state (AdministrativeArea) for India");
        }
        return new Amounts((inclMilli - t.taxMilli()) * 1000, t.taxMilli() * 1000, region, t.administrativeArea().toUpperCase(java.util.Locale.ROOT));
    }

    /** 보낼 거래가 있는 결제의 취소 기록에서 환불을 만든다 */
    private int refunds(BooleanSupplier over) {
        record Cancel(long id, long amount, Instant at, long paid, String txn, long txnPreTax, String currency, long canceledSoFar) {}
        List<Cancel> todo = jdbc().query("""
                SELECT c.id, c.amount, c.canceled_at, p.amount, t.external_transaction_id, t.pre_tax_micros, t.currency,
                    (SELECT coalesce(sum(c2.amount),0) FROM iap_payment_cancels c2 WHERE c2.payment_id=c.payment_id AND c2.id <= c.id)
                FROM iap_payment_cancels c JOIN iap_payments p ON p.id=c.payment_id
                JOIN iap_google_external_txns t ON t.purchase_id=p.purchase_id
                WHERE NOT EXISTS (SELECT 1 FROM iap_google_external_refunds r WHERE r.cancel_id=c.id)
                ORDER BY c.id LIMIT ?""",
                (rs, i) -> new Cancel(rs.getLong(1), rs.getLong(2), IapLedger.instant(rs, "canceled_at"), rs.getLong(4), rs.getString(5), rs.getLong(6),
                        rs.getString(7), rs.getLong(8)), BATCH);
        int n = 0;
        for (Cancel c : todo) {
            if (over.getAsBoolean()) break;
            svc().inTx(() -> {
                Long before = jdbc().queryForObject("SELECT coalesce(sum(pre_tax_micros),0)::bigint FROM iap_google_external_refunds WHERE external_transaction_id=?",
                        Long.class, c.txn());
                long left = c.txnPreTax() - (before == null ? 0 : before);
                long micros = IapAppleReports.round((double) c.txnPreTax() * c.amount() / c.paid());
                boolean full = c.canceledSoFar() >= c.paid() || micros >= left; // 남은 것을 다 돌려준다
                if (full) micros = left;
                String refund = refundId(); // 전액 환불이면 구글에 보내지 않고 줄의 키로만 쓴다
                var g = new GoogleExternal.Refund(c.txn(), full, refund, full ? 0 : micros, c.currency(), c.at().toString());
                jdbc().update("""
                        INSERT INTO iap_google_external_refunds(refund_id, external_transaction_id, cancel_id, full_refund, pre_tax_micros, body)
                        VALUES(?,?,?,?,?,?::jsonb) ON CONFLICT DO NOTHING""", refund, c.txn(), c.id(), full, micros, write(g));
                return null;
            });
            n++;
        }
        return n;
    }

    /** txnLeft는 환불에서만: 이 환불 뒤에 남아야 할 거래 세전 금액 */
    private record Pending(String id, String body, int attempts, long txnLeft, boolean full, String txn) {}

    private List<Pending> due(String sql) {
        return jdbc().query(sql, (rs, i) -> new Pending(rs.getString(1), rs.getString(2), rs.getInt(3), rs.getLong(4), rs.getBoolean(5), rs.getString(6)), BATCH);
    }

    /** 보내기 전에 시도를 커밋한다. 다른 처리가 먼저 집었으면 false */
    private boolean claim(String table, String key, Pending p) {
        return jdbc().update("UPDATE " + table + " SET attempts=attempts+1, next_try_at=now()+make_interval(secs => ?) WHERE " + key
                + "=? AND state='pending' AND attempts=?", IapAppleReports.backoffSeconds(p.attempts()), p.id(), p.attempts()) == 1;
    }

    /** 스토어를 부르고 결과를 적는다. 정기 처리를 끄는 중이어도 적는다 */
    private boolean callAndSettle(String table, String key, String what, Pending p, Runnable call) {
        RuntimeException failure = null;
        try {
            svc().calls.call("external " + what, () -> {
                call.run();
                return null;
            });
        } catch (RuntimeException e) {
            failure = e;
        }
        RuntimeException err = failure;
        boolean[] reported = {false};
        IapStoreCalls.uninterrupted(() -> reported[0] = settle(table, key, what, p, err));
        return reported[0];
    }

    private boolean settle(String table, String key, String what, Pending p, RuntimeException err) {
        if (err == null) {
            jdbc().update("UPDATE " + table + " SET state='reported', reported_at=now(), last_error=NULL WHERE " + key + "=?", p.id());
            return true;
        }
        if (err instanceof ExternalException e && e.type() == ExternalException.Type.REJECTED) {
            // 구글의 사유 문장은 경보에 싣지 않는다(last_error에 있다)
            web.pay.alert("google external " + what + " rejected: id=" + p.id() + " status=" + e.status() + " code=" + e.code());
            jdbc().update("UPDATE " + table + " SET state='rejected', last_error=? WHERE " + key + "=?",
                    IapAppleReports.trim(e.status() + " " + e.code() + " " + e.detail(), 500), p.id());
            return false;
        }
        String why = IapWeb.brief(err);
        log.warn("iap google external {}: id={} err={}", what, p.id(), why);
        if (p.attempts() + 1 == ALERT_TRY) web.pay.alert("google external " + what + " still unknown after " + ALERT_TRY + " tries: id=" + p.id() + " " + why);
        jdbc().update("UPDATE " + table + " SET last_error=? WHERE " + key + "=?", IapAppleReports.trim(why, 500), p.id());
        return false;
    }

    private int sendTxns(BooleanSupplier over) {
        List<Pending> todo = due("""
                SELECT external_transaction_id, body::text, attempts, 0, false, '' FROM iap_google_external_txns t
                WHERE state='pending' AND next_try_at <= now()
                AND (initial_id IS NULL OR EXISTS (SELECT 1 FROM iap_google_external_txns f WHERE f.external_transaction_id=t.initial_id AND f.state='reported'))
                ORDER BY created_at LIMIT ?""");
        GoogleExternal client = web.googleExternal;
        int n = 0;
        for (Pending p : todo) {
            if (over.getAsBoolean()) break;
            GoogleExternal.Transaction t = read(p.body(), GoogleExternal.Transaction.class);
            if (!claim("iap_google_external_txns", "external_transaction_id", p)) continue;
            if (callAndSettle("iap_google_external_txns", "external_transaction_id", "transaction", p, () -> deliver(client, p, t))) n++;
        }
        return n;
    }

    private static boolean is(ExternalException e, ExternalException.Type type) { return e.type() == type; }

    private static void deliver(GoogleExternal client, Pending p, GoogleExternal.Transaction t) {
        if (p.attempts() > 0) {
            try {
                client.get(p.id()); // 앞선 시도가 닿았는지
                return;
            } catch (ExternalException e) {
                if (!is(e, ExternalException.Type.NOT_FOUND)) throw e;
            }
        }
        try {
            client.create(t);
        } catch (ExternalException e) {
            if (!is(e, ExternalException.Type.EXISTS) && !is(e, ExternalException.Type.REJECTED)) throw e;
            try {
                client.get(p.id());
            } catch (ExternalException g) {
                if (is(g, ExternalException.Type.NOT_FOUND)) throw e;
                throw g;
            }
        }
    }

    private int sendRefunds(BooleanSupplier over) {
        // 거래가 보고됐고, 같은 거래의 앞선 환불이 다 보고된 것만 보낸다
        List<Pending> todo = due("""
                SELECT r.refund_id, r.body::text, r.attempts,
                    t.pre_tax_micros - (SELECT coalesce(sum(r2.pre_tax_micros),0) FROM iap_google_external_refunds r2
                        WHERE r2.external_transaction_id=r.external_transaction_id AND (r2.created_at, r2.refund_id) <= (r.created_at, r.refund_id)),
                    r.full_refund, r.external_transaction_id
                FROM iap_google_external_refunds r JOIN iap_google_external_txns t ON t.external_transaction_id=r.external_transaction_id
                WHERE r.state='pending' AND r.next_try_at <= now() AND t.state='reported'
                AND NOT EXISTS (SELECT 1 FROM iap_google_external_refunds r2 WHERE r2.external_transaction_id=r.external_transaction_id
                    AND (r2.created_at, r2.refund_id) < (r.created_at, r.refund_id) AND r2.state <> 'reported')
                ORDER BY r.created_at LIMIT ?""");
        GoogleExternal client = web.googleExternal;
        int n = 0;
        for (Pending p : todo) {
            if (over.getAsBoolean()) break;
            GoogleExternal.Refund g = read(p.body(), GoogleExternal.Refund.class);
            if (!claim("iap_google_external_refunds", "refund_id", p)) continue;
            if (callAndSettle("iap_google_external_refunds", "refund_id", "refund", p, () -> deliver(client, p, g))) n++;
        }
        return n;
    }

    /** 환불은 ID로 조회할 수 없어 거래의 남은 금액으로 닿았는지 본다(같은 거래의 환불은 하나씩 보내므로 셀 수 있다) */
    private static boolean applied(GoogleExternal client, Pending p) {
        GoogleExternal.Status st = client.get(p.txn());
        return p.full() ? st.canceled() : st.currentPreTaxMicros() <= p.txnLeft();
    }

    private static void deliver(GoogleExternal client, Pending p, GoogleExternal.Refund g) {
        if (p.attempts() > 0 && applied(client, p)) return;
        try {
            client.refund(g);
        } catch (ExternalException e) {
            if (!is(e, ExternalException.Type.REJECTED)) throw e;
            // 같은 refundId를 다시 보내면 실패한다. 앞선 시도가 닿은 것인지 확인한다
            if (!applied(client, p)) throw e;
        }
    }

    // ---- 운영자 ----

    /** 거래 · 환불 목록. state=pending|reported|rejected, 최근 것부터 100건 */
    IapReply reports(String state) {
        return IapReply.ok(Map.of("reports", IapAdminController.rows(jdbc(), """
                SELECT kind, id, txn AS "externalTransactionId", state, attempts, last_error AS "lastError", created_at AS "createdAt", reported_at AS "reportedAt" FROM (
                    SELECT 'transaction' AS kind, external_transaction_id AS id, external_transaction_id AS txn, state, attempts, coalesce(last_error,'') AS last_error,
                        created_at, reported_at FROM iap_google_external_txns
                    UNION ALL
                    SELECT 'refund', refund_id, external_transaction_id, state, attempts, coalesce(last_error,''), created_at, reported_at FROM iap_google_external_refunds
                ) x WHERE ?='' OR state=? ORDER BY created_at DESC LIMIT 100""", state, state)));
    }

    /** 구글이 받지 않은 거래 · 환불을 다시 보낸다. rebuild면 지워서 지금의 세금으로 다시 만든다(갱신 거래나 환불이 가리키는 거래는 409) */
    IapReply requeue(String id, boolean rebuild) {
        svc().inTx(() -> {
            String table = "iap_google_external_txns", key = "external_transaction_id";
            List<String> state = jdbc().queryForList("SELECT state FROM iap_google_external_txns WHERE external_transaction_id=? FOR UPDATE", String.class, id);
            if (state.isEmpty()) {
                table = "iap_google_external_refunds";
                key = "refund_id";
                state = jdbc().queryForList("SELECT state FROM iap_google_external_refunds WHERE refund_id=? FOR UPDATE", String.class, id);
            }
            if (state.isEmpty()) throw svc().keyed(404, "not_found", "not_found");
            if (!state.get(0).equals("rejected")) throw IapService.api(409, "iap_external_not_rejected", "구글이 받지 않은 것만 다시 보낼 수 있어요");
            if (rebuild) {
                if (table.equals("iap_google_external_txns")) {
                    Boolean used = jdbc().queryForObject("""
                            SELECT EXISTS (SELECT 1 FROM iap_google_external_txns WHERE initial_id=?)
                            OR EXISTS (SELECT 1 FROM iap_google_external_refunds WHERE external_transaction_id=?)""", Boolean.class, id, id);
                    if (Boolean.TRUE.equals(used)) throw IapService.api(409, "iap_external_line_referenced", "갱신 거래나 환불이 가리키는 거래는 다시 만들 수 없어요");
                }
                jdbc().update("DELETE FROM " + table + " WHERE " + key + "=?", id);
            } else {
                jdbc().update("UPDATE " + table + " SET state='pending', next_try_at=now(), last_error=NULL WHERE " + key + "=?", id);
            }
            return null;
        });
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("id", id);
        out.put("rebuilt", rebuild);
        return IapReply.ok(out);
    }
}
