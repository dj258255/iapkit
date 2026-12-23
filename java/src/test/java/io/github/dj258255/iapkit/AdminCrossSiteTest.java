package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;

import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.mock.web.MockHttpServletResponse;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/** 다른 사이트에서 보낸(Sec-Fetch-Site: cross-site) 바꾸기 요청은 운영자 확인이 참이어도 운영자가 아닐 때처럼 404다 */
class AdminCrossSiteTest extends LedgerTestBase {
    private MockHttpServletResponse from(String site, String method, String path, Object body) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), path).header("X-Admin", "1");
        if (site != null) req.header("Sec-Fetch-Site", site);
        if (body != null) req.contentType("application/json").content(json.writeValueAsBytes(body));
        return mvc.perform(req).andReturn().getResponse();
    }

    /** cross-site는 404, 같은 사이트와 헤더 없는 요청은 문을 지난다 */
    private void blocked(String path, Object body, int passes) throws Exception {
        assertEquals(404, from("cross-site", "POST", path, body).getStatus(), path);
        assertEquals(passes, from("same-origin", "POST", path, body).getStatus(), path);
    }

    @Test
    void grants() throws Exception {
        plan("ledger.monthly", "month"); // 권한 plus가 상품 목록에 있게 한다
        String path = "/admin/iap/users/" + user + "/grants";
        Map<String, Object> body = Map.of("entitlement", "plus", "reason", "x");
        assertEquals(404, from("cross-site", "POST", path, body).getStatus());
        assertEquals(0, count("SELECT count(*) FROM iap_grants WHERE user_id=?", user));
        var res = from(null, "POST", path, body);
        assertEquals(201, res.getStatus(), res.getContentAsString());
        long id = json.readTree(res.getContentAsString()).get("grant").get("id").asLong();
        blocked("/admin/iap/grants/" + id + "/revoke", null, 200);
        assertEquals(200, from("cross-site", "GET", "/admin/iap/grants", null).getStatus()); // 읽기는 막지 않는다
    }

    @Test
    void extend() throws Exception {
        blocked("/admin/iap/extend", null, 400);
    }

    @Test
    void resync() throws Exception {
        buy("cs-1", "2031-04-02 10:00").product().save();
        Long id = jdbc.queryForObject("SELECT id FROM iap_purchases WHERE transaction_id='cs-1'", Long.class);
        String path = "/admin/iap/purchases/" + id + "/resync";
        assertEquals(404, from("cross-site", "POST", path, null).getStatus());
        assertNotEquals(404, from("same-site", "POST", path, null).getStatus());
    }

    @Test
    void webhooks() throws Exception {
        Long id = jdbc.queryForObject("INSERT INTO iap_webhook_failed(name, event_id, payload, attempts) VALUES('gone', gen_random_uuid(), '{}', 1) RETURNING id", Long.class);
        // 받는 곳이 설정에 없어 문을 지나면 502다
        blocked("/admin/iap/webhooks/failed/" + id + "/resend", null, 502);
    }

    @Test
    void ledger() throws Exception {
        at("2031-06-15 12:00");
        blocked("/admin/iap/ledger/periods/2031-05/close", null, 200);
        blocked("/admin/iap/ledger/periods/2031-05/review", null, 200);
        blocked("/admin/iap/ledger/periods/2031-05/hold", Map.of("until", "2099-01-01", "reason", "x"), 200);
        blocked("/admin/iap/ledger/periods/2031-05/reopen", Map.of("reason", "x"), 200);
        assertEquals(200, from("cross-site", "GET", "/admin/iap/ledger/periods", null).getStatus());
    }
}
