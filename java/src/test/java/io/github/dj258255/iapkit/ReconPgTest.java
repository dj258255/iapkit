package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotNull;

import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Import;

/**
 * PG 정산 대사(Go판 recon_pg_test.go): 맞음·부분 취소·금액 다름·원장에만(최근이라 보류)·보고서에만, 맞은 결제에 수수료·정산액.
 * Java판에는 결제 흐름이 없어 iap_payments에 직접 넣는다
 */
@SuppressWarnings("unchecked")
@Import(ReconPgTest.Settlers.class)
class ReconPgTest extends LedgerTestBase {
    static final List<IapSettler.Line> SETTLED = new ArrayList<>();

    @TestConfiguration
    static class Settlers {
        @Bean
        IapSettler toss() {
            return new IapSettler() {
                @Override public String route() { return "toss"; }
                @Override public List<Line> settlements(Instant from, Instant to) {
                    return SETTLED.stream().filter(l -> !l.at().isBefore(from) && l.at().isBefore(to)).toList();
                }
            };
        }
    }

    /** 승인된 결제 4900원 한 건과 그 원장 줄. 줄 번호를 준다 */
    private long paid(String order, String key, Instant at) {
        buy(order, "2031-04-01 00:00").route("toss").save();
        jdbc.update("UPDATE iap_purchases SET purchased_at=? WHERE transaction_id=?", odt(at), order);
        return jdbc.queryForObject("INSERT INTO iap_payments(route, order_id, user_id, product_id, env, amount, currency, state, provider_key, purchase_id)"
                + " SELECT 'toss', ?, ?, 'year', 'production', 4900, 'KRW', 'paid', ?, id FROM iap_purchases WHERE transaction_id=? RETURNING id",
                Long.class, order, user, key, order);
    }

    @Test
    void matchesSettlements() throws Exception {
        jdbc.execute("TRUNCATE iap_payments, iap_payment_cancels RESTART IDENTITY CASCADE");
        at("2031-04-15 12:00");
        Instant now = kst("2031-04-15 12:00").minus(1, ChronoUnit.HOURS);
        paid("order_ok_1", "key-ok", now);
        long cut = paid("order_cut_1", "key-cut", now);
        paid("order_bad_1", "key-bad", now);
        paid("order_new_1", "key-new", now);
        jdbc.update("INSERT INTO iap_payment_cancels(payment_id, provider_cancel_key, amount, reason, requested_by, canceled_at) VALUES(?, 'c1', 1000, '부분 환불', 'admin', ?)",
                cut, odt(now));
        SETTLED.clear();
        SETTLED.add(new IapSettler.Line("payment", "", "key-ok", "", 4900, 160, 4740, "KRW", "", now, now.plus(3, ChronoUnit.DAYS)));
        SETTLED.add(new IapSettler.Line("payment", "order_cut_1", "", "key-cut", 4900, 160, 4740, "KRW", "", now, null));
        SETTLED.add(new IapSettler.Line("cancel", "order_cut_1", "", "key-cut", 1000, -30, -970, "KRW", "", now, null));
        SETTLED.add(new IapSettler.Line("payment", "order_bad_1", "", "key-bad", 4000, 130, 3870, "KRW", "", now, null));
        SETTLED.add(new IapSettler.Line("payment", "", "", "tx_stranger", 700, 20, 680, "KRW", "", now, null));
        Map<String, Object> body = Map.of("period", "2031-04");
        assertEquals(404, call("POST", "/admin/iap/recon/pg/toss/sync", null, body).status());
        Resp r = admin("POST", "/admin/iap/recon/pg/nope/sync", "", body);
        assertEquals("422 recon_pg_unsupported", r.status() + " " + errCode(r.body()));
        r = admin("POST", "/admin/iap/recon/pg/toss/sync", "", Map.of("period", "2999-01"));
        assertEquals("400 recon_pg_future", r.status() + " " + errCode(r.body()));
        r = admin("POST", "/admin/iap/recon/pg/toss/sync", "", body);
        assertEquals(200, r.status(), String.valueOf(r.body()));
        assertEquals("pg:toss", r.body().get("kind"));
        assertEquals("Asia/Seoul", r.body().get("timezone"));
        r = admin("GET", "/admin/iap/recon/pg/toss?limit=500&period=2031-04", "", null);
        assertEquals(200, r.status(), String.valueOf(r.body()));
        Map<String, Map<String, Object>> by = new HashMap<>();
        for (var it : (List<Map<String, Object>>) r.body().get("items")) by.put((String) it.get("key"), it);
        Map.of("order_ok_1", "matched", "order_cut_1", "matched", "order_bad_1", "mismatch", "order_new_1", "pending", "?tx_stranger", "only_store")
                .forEach((k, want) -> assertEquals(want, by.get(k).get("status"), k + " " + by.get(k)));
        assertEquals(List.of("amount"), by.get("order_bad_1").get("reasons"));
        assertEquals(3_900_000, ((Number) by.get("order_cut_1").get("storeAmountMilli")).intValue());
        assertEquals("160 4740", jdbc.queryForObject("SELECT fee_amount || ' ' || settled_amount FROM iap_payments WHERE order_id='order_ok_1'", String.class));
        assertEquals(1, count("SELECT count(*) FROM iap_payments WHERE order_id='order_ok_1' AND settled_at IS NOT NULL"));
        // 처리 표시는 스토어 대사와 같은 경로. 다시 받아도 결과가 같으면 남는다
        Object id = by.get("order_bad_1").get("id");
        assertEquals(200, admin("POST", "/admin/iap/recon/items/" + id + "/resolve", "", Map.of("reason", "결제사 문의함")).status());
        assertEquals(200, admin("POST", "/admin/iap/recon/pg/toss/sync", "", body).status());
        assertNotNull(jdbc.queryForObject("SELECT resolved_at FROM iap_recon_items WHERE id=?", java.sql.Timestamp.class, ((Number) id).longValue()));
        jdbc.execute("TRUNCATE iap_payments, iap_payment_cancels RESTART IDENTITY CASCADE");
    }
}
