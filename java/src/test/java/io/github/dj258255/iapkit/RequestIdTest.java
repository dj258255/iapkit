package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.sql.Connection;
import java.time.Instant;
import java.util.HashMap;
import java.util.Map;
import java.util.UUID;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.extension.ExtendWith;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.system.CapturedOutput;
import org.springframework.boot.test.system.OutputCaptureExtension;
import org.springframework.mock.web.MockHttpServletRequest;
import org.springframework.transaction.PlatformTransactionManager;
import org.springframework.transaction.support.TransactionTemplate;

/** 요청 ID(spec.md 2.6): Go판 requestid_test.go와 같은 사례 */
class RequestIdTest extends EventsTestBase {
    @Autowired PlatformTransactionManager txm;

    private static MockHttpServletRequest req(String rid, String traceparent) {
        MockHttpServletRequest r = new MockHttpServletRequest("GET", "/");
        if (rid != null) r.addHeader(IapRequestId.HEADER, rid);
        if (traceparent != null) r.addHeader("traceparent", traceparent);
        return r;
    }

    @Test
    void pickOrder() {
        String trace = "4bf92f3577b34da6a3ce929d0e0e4736";
        String tp = "00-" + trace + "-00f067aa0ba902b7-01";
        assertEquals("order-svc:42", IapRequestId.of(req("order-svc:42", null)), "들어온 값");
        assertEquals("abc", IapRequestId.of(req("  abc  ", null)), "앞뒤 공백");
        assertEquals("abc", IapRequestId.of(req("abc", tp)), "X-Request-Id가 traceparent보다 먼저");
        assertEquals(trace, IapRequestId.of(req(null, tp)), "traceparent의 trace-id");
        assertEquals(trace, IapRequestId.of(req("a b", tp)), "모양이 틀린 값은 traceparent로");
        // 받지 않는 값: 새로 만든다(UUID)
        for (String bad : new String[] {"a\nb", "a b", "a\"b", "x".repeat(129), "한글"}) {
            String got = IapRequestId.of(req(bad, "00-00000000000000000000000000000000-00f067aa0ba902b7-01")); // 모두 0인 trace-id는 무효
            UUID.fromString(got);
            assertNotEquals(bad, got);
        }
        assertTrue(IapRequestId.valid("x".repeat(128)));
        // with: 모양이 틀린 값은 싣지 않고, 닫으면 이전 값으로 돌아간다
        try (var s = IapRequestId.with("a\nb")) {
            assertNull(IapRequestId.current());
        }
        try (var s = IapRequestId.with("outer")) {
            assertEquals("outer", IapRequestId.of(req("other", null)), "바깥이 정한 값이 먼저");
            try (var s2 = IapRequestId.with("inner")) {
                assertEquals("inner", IapRequestId.current());
            }
            assertEquals("outer", IapRequestId.current());
        }
        assertNull(IapRequestId.current());
    }

    // 키트 경로로 권한을 바꾸면 이벤트에 그 요청의 ID가 실리고 응답 헤더로도 돌아온다. 요청 없이 바뀐 것은 비어 있다.
    // 같은 연결에서 앞 트랜잭션이 심은 값이 남지 않는다
    @Test
    void requestIdInEvents() throws Exception {
        String tail = eventTail();
        String token = tokenOf("7");
        var p = SubscriptionFlowTest.sub("apple", "rid-orig", "rid-txn", token, Instant.now().plusSeconds(3600));
        appleStore.purchases.put(p.transactionId, p);
        var res = mvc.perform(org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post("/iap/purchases").header("X-User", "7")
                .header(IapRequestId.HEADER, "order-svc:42").contentType("application/json")
                .content(json.writeValueAsBytes(Map.of("route", "apple", "productId", "com.example.pro", "proof", "rid-txn")))).andReturn().getResponse();
        assertEquals(200, res.getStatus());
        assertEquals("order-svc:42", res.getHeader(IapRequestId.HEADER));
        // 오류 응답에도 ID가 있다(모양이 틀린 값은 새로 만든다)
        var bad = mvc.perform(org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get("/iap/me").header(IapRequestId.HEADER, "a b")).andReturn().getResponse();
        assertEquals(401, bad.getStatus());
        String got = bad.getHeader(IapRequestId.HEADER);
        assertTrue(got != null && !got.isEmpty() && !got.equals("a b"), "오류 응답의 요청 ID " + got);
        // 운영자 경로에도 붙는다
        var adm = mvc.perform(org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get("/admin/iap/stats").header("X-Admin", "1").header("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")).andReturn().getResponse();
        assertEquals("4bf92f3577b34da6a3ce929d0e0e4736", adm.getHeader(IapRequestId.HEADER));
        // 키트 밖의 경로는 건드리지 않는다
        var other = mvc.perform(org.springframework.test.web.servlet.request.MockMvcRequestBuilders.get("/not-kit")).andReturn().getResponse();
        assertNull(other.getHeader(IapRequestId.HEADER));

        // 같은 연결에서: 앞 트랜잭션이 심은 값은 끝나면 남지 않는다
        try (Connection c = ds.getConnection()) {
            c.setAutoCommit(false);
            c.createStatement().execute("SELECT set_config('iapkit.request_id', 'earlier', true)");
            c.commit();
            c.setAutoCommit(true);
            c.createStatement().execute("SELECT iap_event('9001', 'grant')");
        }
        Map<String, String> byReason = new HashMap<>();
        eventually("이벤트 두 건", () -> {
            byReason.clear();
            for (var ev : pullAll(tail, null)) {
                if (ev.userId().equals("7") || ev.userId().equals("9001")) byReason.put(ev.reason(), ev.requestId());
            }
            return byReason.size() == 2;
        });
        assertEquals("order-svc:42", byReason.get("purchase"));
        assertEquals("", byReason.get("grant"));
    }

    // 앱이 연 트랜잭션에서는 tag로 같은 값을 심는다. 요청 밖(ID 없음)이면 아무것도 하지 않는다
    @Test
    void tagInAppTransaction() {
        String tail = eventTail();
        long tagged = newUser(), plain = newUser();
        TransactionTemplate tx = new TransactionTemplate(txm);
        try (var s = IapRequestId.with("app-tx-1")) {
            tx.executeWithoutResult(st -> {
                IapRequestId.tag(jdbc);
                events.userDeleted(tagged);
            });
        }
        tx.executeWithoutResult(st -> {
            IapRequestId.tag(jdbc);
            events.userDeleted(plain);
        });
        Map<String, String> got = new HashMap<>();
        eventually("이벤트 두 건", () -> {
            got.clear();
            for (var ev : pullAll(tail, null)) {
                if (ev.userId().equals(Long.toString(tagged)) || ev.userId().equals(Long.toString(plain))) got.put(ev.userId(), ev.requestId());
            }
            return got.size() == 2;
        });
        assertEquals("app-tx-1", got.get(Long.toString(tagged)));
        assertEquals("", got.get(Long.toString(plain)));
    }

    // 운영자 지급과 회수도 요청 ID를 싣는다(Go판 TestRequestIDOnGrantAndRevoke)
    @Test
    void requestIdOnGrantAndRevoke() throws Exception {
        String tail = eventTail();
        tokenOf("7"); // 사용자 줄을 만든다
        var g = mvc.perform(org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post("/admin/iap/users/7/grants").header("X-Admin", "1")
                .header(IapRequestId.HEADER, "ops-grant").contentType("application/json")
                .content(json.writeValueAsBytes(Map.of("entitlement", "pro", "reason", "시험")))).andReturn().getResponse();
        assertEquals(201, g.getStatus(), g.getContentAsString());
        long gid = ((Number) ((Map<?, ?>) json.readValue(g.getContentAsString(), Map.class).get("grant")).get("id")).longValue();
        var r = mvc.perform(org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post("/admin/iap/grants/" + gid + "/revoke").header("X-Admin", "1")
                .header(IapRequestId.HEADER, "ops-revoke")).andReturn().getResponse();
        assertEquals(200, r.getStatus());
        Map<String, String> got = new HashMap<>();
        eventually("지급·회수 이벤트", () -> {
            got.clear();
            for (var ev : pullAll(tail, null)) if (ev.userId().equals("7")) got.put(ev.reason(), ev.requestId());
            return got.containsKey("grant") && got.containsKey("grant_revoke");
        });
        assertEquals("ops-grant", got.get("grant"));
        assertEquals("ops-revoke", got.get("grant_revoke"));
    }

    // 키트가 남기는 오류 로그 끝에 req=<ID>가 붙는다(Go판 failReq)
    @Test
    @ExtendWith(OutputCaptureExtension.class)
    void requestIdInErrorLog(CapturedOutput out) throws Exception {
        appleStore.lookupError = new IllegalStateException("boom");
        var res = mvc.perform(org.springframework.test.web.servlet.request.MockMvcRequestBuilders.post("/iap/purchases").header("X-User", "7")
                .header(IapRequestId.HEADER, "log-req-1").contentType("application/json")
                .content(json.writeValueAsBytes(Map.of("route", "apple", "productId", "com.example.pro", "proof", "x")))).andReturn().getResponse();
        assertEquals(500, res.getStatus());
        assertTrue(out.getAll().lines().anyMatch(l -> l.contains("iap request failed: java.lang.IllegalStateException: boom req=log-req-1") && l.endsWith("req=log-req-1")), out.getAll());
    }
}
