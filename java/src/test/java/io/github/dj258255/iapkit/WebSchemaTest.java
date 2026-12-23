package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;

import java.sql.SQLException;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Test;
import org.springframework.dao.DataAccessException;

/** 스토어 밖 결제 테이블(019)의 제약이 규격 16장대로 막는지 SQL로 직접 넣어 본다(Go판 web_schema_test.go) */
class WebSchemaTest extends WebTestBase {
    private static final AtomicInteger SEQ = new AtomicInteger();

    private static String orderId() { return "ord_schema_" + SEQ.incrementAndGet(); }

    private String sqlState(Runnable r) {
        DataAccessException e = assertThrows(DataAccessException.class, r::run);
        return ((SQLException) e.getMostSpecificCause()).getSQLState();
    }

    private void pay(long user, String order, String state, String target) {
        jdbc.update("INSERT INTO iap_payments(route, order_id, user_id, product_id, target, env, amount, currency, state) VALUES ('toss',?,?,?,?,'sandbox',1000,'KRW',?)",
                order, user, ITEM, target, state);
    }

    private void set(String order, String assignment) { jdbc.update("UPDATE iap_payments SET " + assignment + " WHERE order_id=?", order); }

    @Test
    void 결제_테이블의_제약() throws Exception {
        long user = user();
        for (String bad : new String[] {"abc", "has space 123", "a@b.c-1234", "가나다라마바"}) {
            assertEquals("23514", sqlState(() -> pay(user, bad, "pending", "bad-" + bad)), bad);
        }

        // 진행 중 결제는 대상마다 하나. 결과 모름도 막는다
        String a = orderId(), b = orderId();
        pay(user, a, "pending", "t1");
        assertEquals("23505", sqlState(() -> pay(user, b, "pending", "t1")));
        set(a, "state='unknown'");
        assertEquals("23505", sqlState(() -> pay(user, b, "pending", "t1")));
        set(a, "state='expired'");
        pay(user, b, "pending", "t1");
        pay(user, orderId(), "pending", "t2");
        // 대상 없는 상품(NULL)끼리도 하나로 센다
        pay(user, orderId(), "pending", null);
        assertEquals("23505", sqlState(() -> pay(user, orderId(), "pending", null)));

        // 끝난 결제는 원장 줄이 있다
        for (String st : new String[] {"paid", "partial_canceled", "disputed"}) {
            assertEquals("23514", sqlState(() -> pay(user, orderId(), st, "done-" + st)), st);
        }
        pay(user, orderId(), "canceled", "va");

        // 취소 합계는 결제 금액을 넘지 않는다
        String c = orderId();
        pay(user, c, "failed", "c");
        assertEquals("23514", sqlState(() -> set(c, "canceled_amount=1001")));
        set(c, "canceled_amount=1000");

        // 공급자 결제 키 하나에 결제 하나
        String d = orderId(), e = orderId();
        pay(user, d, "failed", "k");
        pay(user, e, "failed", "k");
        set(d, "provider_key='pk_schema'");
        assertEquals("23505", sqlState(() -> set(e, "provider_key='pk_schema'")));

        // 가격표는 있는 상품만, 통화는 대문자
        String price = "INSERT INTO iap_web_prices(route, product_id, currency, amount) VALUES ('toss', ?, ?, 4900)";
        assertEquals("23503", sqlState(() -> jdbc.update(price, "nope", "KRW")));
        assertEquals("23514", sqlState(() -> jdbc.update(price, ITEM, "krw")));
    }

    /** 계정을 지우면 결제 시도와 증적은 주인 없이 남고, 빌링키는 지워지며, 갱신 일정은 빌링키를 잃어 멈춘다 */
    @Test
    void 계정을_지울_때() throws Exception {
        long user = user();
        String orig = "ws_schema_" + SEQ.incrementAndGet(), order = orderId();
        jdbc.update("INSERT INTO iap_products(route, product_id, kind, entitlement) VALUES ('toss','web.schema.sub','subscription','plus')");
        jdbc.update("INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew) "
                + "VALUES ('toss',?,?,'web.schema.sub','sandbox','paid',now() + interval '30 days',true)", orig, user);
        jdbc.update("INSERT INTO iap_billing_keys(user_id, route, customer_ref, key_cipher, key_id, card_last4) VALUES (?,'toss','c_schema','\\x00'::bytea,'k1','1234')", user);
        jdbc.update("INSERT INTO iap_web_subscriptions(route, original_id, billing_key_id, period, next_charge_at) "
                + "SELECT 'toss', ?, id, interval '1 month', now() + interval '29 days' FROM iap_billing_keys WHERE user_id=?", orig, user);
        jdbc.update("INSERT INTO iap_payments(route, order_id, user_id, product_id, env, amount, currency, state, subscription_id) "
                + "VALUES ('toss',?,?,'web.schema.sub','sandbox',4900,'KRW','failed',?)", order, user, orig);
        jdbc.update("INSERT INTO iap_consents(user_id, kind, version, channel) VALUES (?,'recurring_notice','v_schema','app')", user);

        jdbc.update("DELETE FROM users WHERE id=?", user);
        assertEquals(0, count("iap_billing_keys WHERE customer_ref='c_schema'"));
        assertEquals(1, count("iap_consents WHERE user_id IS NULL AND version='v_schema'"));
        assertEquals(1, count("iap_payments WHERE order_id=? AND user_id IS NULL", order));
        assertEquals(1, count("iap_web_subscriptions WHERE original_id=? AND billing_key_id IS NULL", orig));
        // 구독 줄이 지워지면 갱신 일정도 함께 지워진다
        jdbc.update("DELETE FROM iap_subscriptions WHERE route='toss' AND original_id=?", orig);
        assertEquals(0, count("iap_web_subscriptions WHERE original_id=?", orig));
    }
}
