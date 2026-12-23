package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.fasterxml.jackson.databind.JsonNode;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.TreeSet;
import org.junit.jupiter.api.Test;
import org.springframework.mock.web.MockHttpServletResponse;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 운영 화면용 조회 넷(Go판 TestIAPAdminLedger). 읽기만 하고, 구매 토큰과 거래 ID는 응답에 없다 */
class AdminListsTest extends LedgerTestBase {
    private MockHttpServletResponse get(String path, boolean admin) throws Exception {
        var req = MockMvcRequestBuilders.get(java.net.URI.create(path));
        if (admin) req.header("X-Admin", "1");
        return mvc.perform(req).andReturn().getResponse();
    }

    private JsonNode ok(String path) throws Exception {
        var res = get(path, true);
        assertEquals(200, res.getStatus(), () -> path + " " + new String(res.getContentAsByteArray()));
        assertFalse(res.getContentAsString().contains("secret"), path);
        return json.readTree(res.getContentAsString());
    }

    private void bad(String path) throws Exception { assertEquals(400, get(path, true).getStatus(), path); }

    private void add(String txn, String env, String at, String revoked, Long price) {
        new Buy("secret-" + txn, Instant.parse(at)).product().env(env).revoked(revoked == null ? null : Instant.parse(revoked)).price(price).save();
    }

    private void ledgerRows() {
        add("1", "production", "2033-03-01T10:00:00Z", null, 1_000_000L);
        add("2", "production", "2033-03-01T20:00:00Z", "2033-03-05T00:00:00Z", 1_000_000L); // 한국 날짜로는 3월 2일
        add("3", "production", "2033-03-03T00:00:00Z", null, null);
        add("4", "sandbox", "2033-03-02T00:00:00Z", null, 1_000_000L);
    }

    @Test
    void 운영자가_아니면_없는_경로다() throws Exception {
        for (String p : new String[] {"purchases", "daily", "subscriptions", "notifications"}) assertEquals(404, get("/admin/iap/" + p, false).getStatus(), p);
    }

    @Test
    void 거래_장부() throws Exception {
        ledgerRows();
        String q = "/admin/iap/purchases?product=ledger.item";
        JsonNode out = ok(q);
        assertEquals(3, out.get("items").size());
        assertEquals(3, out.get("total").asInt());
        assertTrue(out.get("next").isNull());
        JsonNode first = out.get("items").get(0);
        assertEquals("2033-03-03T00:00:00Z", first.get("purchasedAt").asText());
        assertTrue(first.get("priceMilli").isNull());
        assertFalse(first.get("archived").asBoolean());
        assertFalse(first.has("cursor_at"));
        assertEquals(json.readTree("{\"currency\":\"KRW\",\"count\":3,\"refunded\":1,\"consumer_total_milli\":2000000}"), out.get("sums").get(0));
        for (var e : Map.of("&state=revoked", 1, "&env=sandbox", 1, "&env=all", 4, "&issue=no_price", 1, "&issue=unconfirmed", 2,
                "&from=2033-03-02T00:00:00Z", 1, "&to=2033-03-01T15:00:00Z", 1, "&route=apple", 3, "&route=google", 0).entrySet()) {
            assertEquals(e.getValue(), ok(q + e.getKey()).get("total").asInt(), e.getKey());
        }
        for (String p : new String[] {"&env=prod", "&state=x", "&kind=x", "&issue=x", "&from=2033-03-02", "&limit=0", "&limit=501", "&limit=x", "&beforeAt=x",
                "&beforeAt=2033-03-02T00:00:00Z", "&archived=2", "&product=%20"}) {
            bad(p.startsWith("&product") ? "/admin/iap/purchases?" + p.substring(1) : q + p);
        }
        // 탈퇴로 옮긴 거래는 archived=1일 때만
        new Buy("secret-5", Instant.parse("2033-03-04T00:00:00Z")).product().archived().save();
        assertEquals(3, ok(q).get("total").asInt());
        JsonNode old = ok(q + "&archived=1");
        assertEquals(4, old.get("total").asInt());
        assertTrue(old.get("items").get(0).get("archived").asBoolean() && old.get("items").get(0).get("userId").isNull());
    }

    /** 같은 초에 산 거래도 쪽 사이에서 빠지거나 두 번 나오지 않는다 */
    @Test
    void 쪽_넘김() throws Exception {
        for (int i = 1; i <= 5; i++) add("p" + i, "production", "2033-03-01T10:00:00." + (i <= 3 ? i : 3) + "00001Z", null, 1L);
        List<Long> seen = new ArrayList<>();
        String next = "";
        for (int i = 0; i < 10; i++) {
            JsonNode out = ok("/admin/iap/purchases?limit=1" + next);
            assertEquals(5, out.get("total").asInt(), "합계는 쪽과 관계없다");
            out.get("items").forEach(x -> seen.add(x.get("id").asLong()));
            JsonNode n = out.get("next");
            if (n.isNull()) break;
            next = "&beforeAt=" + n.get("at").asText() + "&beforeId=" + n.get("id").asLong();
        }
        assertEquals(5, seen.size(), seen::toString);
        assertEquals(5, new TreeSet<>(seen).size(), seen::toString);
    }

    @Test
    void 날짜별() throws Exception {
        ledgerRows();
        String range = "from=2033-03-01T00:00:00Z&to=2033-03-10T00:00:00Z";
        JsonNode kr = ok("/admin/iap/daily?tz=Asia/Seoul&" + range);
        assertEquals("production", kr.get("env").asText());
        assertEquals(json.readTree("{\"date\":\"2033-03-02\",\"currency\":\"KRW\",\"count\":1,\"subscriptions\":0,\"products\":1,\"consumer_total_milli\":1000000}"),
                kr.get("bought").get(1));
        assertEquals(json.readTree("[{\"date\":\"2033-03-05\",\"count\":1}]"), kr.get("refunded"));
        JsonNode utc = ok("/admin/iap/daily?" + range);
        assertEquals("UTC", utc.get("tz").asText());
        assertEquals(2, utc.get("bought").get(0).get("count").asInt());
        bad("/admin/iap/daily?tz=Nowhere/City");
        bad("/admin/iap/daily?tz=%2B09:00");
    }

    private void sub(int n, String state, String expires, boolean renew, String grace) {
        jdbc.update("INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew, grace_until) "
                + "VALUES('apple', ?, ?, 'ledger.monthly', 'sandbox', ?, now() + ?::interval, ?, now() + ?::interval)", "secret-s" + n, user, state, expires, renew, grace);
    }

    @Test
    void 구독_현황() throws Exception {
        sub(1, "paid", "20 days", true, null);
        sub(2, "paid", "3 days", false, null); // 해지 예약, 7일 안에 끝남
        sub(3, "paid", "-1 days", true, "2 days"); // 유예 중
        sub(4, "inactive", "-5 days", false, null); // 끝남
        sub(5, "revoked", "10 days", false, null); // 환불로 회수
        JsonNode out = ok("/admin/iap/subscriptions?env=sandbox");
        for (var e : Map.of("total", 5, "active", 3, "autoRenewOff", 1, "inGrace", 1, "expiring7Days", 1, "ended", 1, "revoked", 1, "billingRetry", 0, "trial", 0).entrySet()) {
            assertEquals(e.getValue(), out.get("summary").get(e.getKey()).asInt(), e.getKey());
        }
        assertEquals(1, out.get("byProduct").size());
        assertEquals(5, out.get("monthly").get(0).get("started").asInt());
        assertEquals(2, out.get("monthly").get(0).get("ended").asInt());
        for (var e : Map.of("active", 3, "cancelling", 1, "grace", 1, "ended", 1, "revoked", 1, "retry", 0).entrySet()) {
            assertEquals(e.getValue(), ok("/admin/iap/subscriptions?env=sandbox&show=" + e.getKey()).get("items").size(), e.getKey());
        }
        JsonNode page = ok("/admin/iap/subscriptions?env=sandbox&limit=3");
        assertEquals(3, page.get("items").size());
        JsonNode rest = ok("/admin/iap/subscriptions?env=sandbox&limit=3&before=" + page.get("next").asLong());
        assertEquals(2, rest.get("items").size());
        assertTrue(rest.get("next").isNull());
        assertEquals(0, ok("/admin/iap/subscriptions").get("items").size(), "기본은 운영 거래만");
        bad("/admin/iap/subscriptions?show=x");
        bad("/admin/iap/subscriptions?before=0");
    }

    @Test
    void 알림_목록() throws Exception {
        jdbc.update("INSERT INTO iap_notifications(route, notification_id, kind, payload, result, error, received_at) "
                + "VALUES('google', 'secret-n', 'TEST_KIND', 'secret-payload', 'failed', 'bad secret', '2033-03-04T00:00:00Z'), "
                + "('google', 'secret-m', 'TEST_KIND', 'secret-payload', 'processed', NULL, '2033-03-05T00:00:00Z')");
        String range = "from=2033-03-01T00:00:00Z&to=2033-03-10T00:00:00Z";
        JsonNode out = ok("/admin/iap/notifications?result=failed&" + range);
        assertEquals(1, out.get("items").size());
        assertTrue(out.get("items").get(0).get("hasError").asBoolean());
        assertEquals(json.readTree("[{\"result\":\"failed\",\"count\":1},{\"result\":\"processed\",\"count\":1}]"), out.get("counts"));
        bad("/admin/iap/notifications?result=x");
    }
}
