package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertThrows;

import io.github.dj258255.iapkit.IapSettler;
import java.time.Clock;
import java.time.Instant;
import java.util.List;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;

/** 토스 정산 조회(Go판 iap/settle_test.go의 토스) */
class TossSettlerTest {
    private static final Instant FROM = Instant.parse("2026-11-30T15:00:00Z"), TO = Instant.parse("2026-12-31T15:00:00Z"); // 12월(KST)

    private FakePgServer server;

    @AfterEach
    void stop() {
        if (server != null) server.close();
    }

    private TossSettler settler(String body) {
        server = new FakePgServer(r -> new FakePgServer.Res(200, body));
        return new TossSettler(new TossPaymentProvider("test_sk_x", List.of(), server.url(), Clock.systemUTC()));
    }

    @Test
    void 정산_내역() throws Exception {
        TossSettler s = settler("""
                [{"paymentKey":"pk1","orderId":"o1","transactionKey":"tx1","currency":"KRW","amount":4900,"payOutAmount":4740,"supplyAmount":146,"vat":14,
                  "interestFee":0,"approvedAt":"2026-12-03T10:00:00+09:00","paidOutDate":"2026-12-06","cancel":null},
                 {"paymentKey":"pk1","orderId":"o1","transactionKey":"tx2","currency":"KRW","amount":-1000,"payOutAmount":-970,"supplyAmount":-27,"vat":-3,
                  "approvedAt":"2026-12-03T10:00:00+09:00","cancel":{"canceledAt":"2026-12-04T09:00:00+09:00"}}]""");
        assertEquals("toss", s.route());
        assertEquals("sandbox", s.env());
        List<IapSettler.Line> lines = s.settlements(FROM, TO);
        assertEquals(1, server.requests.size());
        assertEquals("/v1/settlements", server.last().path());
        assertEquals("dateType=soldDate&endDate=2026-12-31&page=1&size=5000&startDate=2026-12-01", server.last().query());
        assertEquals(2, lines.size());
        IapSettler.Line p = lines.get(0), c = lines.get(1);
        assertEquals(IapSettler.PAYMENT, p.kind());
        assertEquals("o1", p.orderId());
        assertEquals("pk1", p.providerKey());
        assertEquals("tx1", p.ref());
        assertEquals(4900, p.amount());
        assertEquals(160, p.fee());
        assertEquals(4740, p.net());
        assertNotNull(p.payoutAt());
        // 취소: 부호가 음수로 와도 양수로 와도 금액은 절댓값, 정산액은 −
        assertEquals(IapSettler.CANCEL, c.kind());
        assertEquals(1000, c.amount());
        assertEquals(-970, c.net());
        assertEquals(Instant.parse("2026-12-04T00:00:00Z"), c.at());
    }

    @Test
    void 외화와_큰_응답() throws Exception {
        TossSettler s = settler("""
                [{"paymentKey":"pk2","orderId":"o2","transactionKey":"tx3","currency":"USD","amount":10.50,"payOutAmount":10.08,"supplyAmount":0.38,"vat":0.04,
                  "approvedAt":"2026-12-05T10:00:00+09:00","cancel":null}]""" + " ".repeat(2 << 20));
        IapSettler.Line l = s.settlements(FROM, TO).get(0);
        assertEquals(List.of(1050L, 42L, 1008L), List.of(l.amount(), l.fee(), l.net()));
        assertEquals("USD", l.currency());
    }

    @Test
    void 오류_문구의_경로에_조회_값이_없다() {
        assertEquals("/v1/settlements", TossPaymentProvider.logPath("/v1/settlements?page=1"));
        TossSettler s = settler("{}");
        Exception e = assertThrows(Exception.class, () -> s.settlements(FROM, TO));
        assertFalse(e.getMessage().contains("startDate"), e.getMessage());
    }
}
