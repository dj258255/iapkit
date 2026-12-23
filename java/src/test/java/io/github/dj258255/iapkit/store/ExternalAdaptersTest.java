package io.github.dj258255.iapkit.store;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.apple.itunes.storekit.model.Environment;
import com.apple.itunes.storekit.verification.SignedDataVerifier;
import com.google.api.client.http.javanet.NetHttpTransport;
import com.google.api.client.json.gson.GsonFactory;
import com.google.api.services.androidpublisher.AndroidPublisher;
import io.github.dj258255.iapkit.ExternalTestKeys;
import io.github.dj258255.iapkit.FakeHttp;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Base64;
import java.util.List;
import org.junit.jupiter.api.Test;

/** 외부 구매 보고 클라이언트와 토큰(Go판 iap/apple_external_test.go, iap/google_external_test.go의 사례). 로컬 가짜 서버만 쓴다 */
class ExternalAdaptersTest {
    private static String b64(String s) { return Base64.getUrlEncoder().withoutPadding().encodeToString(s.getBytes(StandardCharsets.UTF_8)); }

    @Test
    void decodeToken() {
        String raw = "{\"appAppleId\":1234567890,\"bundleId\":\"com.example\",\"tokenCreationDate\":1798700000000,\"externalPurchaseId\":\"SANDBOX_0001\","
                + "\"tokenType\":\"SERVICES\",\"tokenExpirationDate\":1798703600000}";
        byte[] bytes = raw.getBytes(StandardCharsets.UTF_8);
        for (Base64.Encoder enc : new Base64.Encoder[] {Base64.getUrlEncoder().withoutPadding(), Base64.getUrlEncoder(), Base64.getEncoder()}) {
            ExternalPurchaseToken t = ExternalPurchaseToken.decode(enc.encodeToString(bytes));
            assertEquals(new ExternalPurchaseToken("SANDBOX_0001", 1234567890, "com.example", "SERVICES", Instant.ofEpochMilli(1798700000000L),
                    Instant.ofEpochMilli(1798703600000L)), t);
            assertTrue(t.sandbox());
            assertEquals(Env.SANDBOX, t.env());
        }
        // 안내 시트 토큰: 종류 · 만료 없음
        ExternalPurchaseToken sheet = ExternalPurchaseToken.decode(b64("{\"bundleId\":\"com.example\",\"tokenCreationDate\":1,\"externalPurchaseId\":\"0001\"}"));
        assertEquals("", sheet.tokenType());
        assertNull(sheet.expiresAt());
        assertEquals(Env.PRODUCTION, sheet.env());
        for (String bad : new String[] {"", "!!!", b64("{\"bundleId\":\"x\"}"), b64("[]"),
                b64("{\"externalPurchaseId\":\"1\",\"tokenCreationDate\":\"1\"}"), b64("{\"externalPurchaseId\":\"1\",\"tokenCreationDate\":1}x")}) {
            assertThrows(StoreException.class, () -> ExternalPurchaseToken.decode(bad), bad);
        }
    }

    // EXTERNAL_PURCHASE_TOKEN 알림은 data가 없고 토큰에 번들 ID가 있다
    @Test
    void tokenNotice() throws Exception {
        SignedDataVerifier verifier = new SignedDataVerifier(ExternalTestKeys.roots(), "com.example.app", null, Environment.LOCAL_TESTING, false) {
            @Override protected void validateEnvironment(Environment e) {}
        };
        String payload = "{\"notificationType\":\"EXTERNAL_PURCHASE_TOKEN\",\"subtype\":\"UNREPORTED\",\"notificationUUID\":\"u-ext\",\"externalPurchaseToken\":"
                + "{\"externalPurchaseId\":\"SANDBOX_77\",\"tokenCreationDate\":1798700000000,\"appAppleId\":1,\"bundleId\":\"com.example.app\","
                + "\"tokenType\":\"ACQUISITION\",\"tokenExpirationDate\":1798703600000}}";
        byte[] body = ("{\"signedPayload\":\"eyJhbGciOiJFUzI1NiJ9." + b64(payload) + ".sig\"}").getBytes(StandardCharsets.UTF_8);
        Notice n = new AppleIapStore("com.example.app", new AppleIapStore.Side(null, verifier), null).parseNotice(body);
        assertEquals("SANDBOX_77", n.externalToken().externalPurchaseId());
        assertEquals("ACQUISITION", n.externalToken().tokenType());
        assertEquals(Instant.ofEpochMilli(1798703600000L), n.externalToken().expiresAt());
        assertEquals(Env.SANDBOX, n.env());
        assertNull(n.target());
        assertFalse(n.test());
        assertEquals("EXTERNAL_PURCHASE_TOKEN/UNREPORTED", n.type());
        StoreException other = assertThrows(StoreException.class,
                () -> new AppleIapStore("com.other", new AppleIapStore.Side(null, verifier), null).parseNotice(body));
        assertEquals(StoreException.Type.WRONG_APP, other.type());
    }

    @Test
    void appleClient() {
        List<String> hits = new ArrayList<>();
        int[] status = {200};
        java.util.function.Function<String, FakeHttp.Handler> handler = tag -> r -> {
            hits.add(tag + " " + r.method() + " " + r.path());
            assertTrue(r.auth().startsWith("Bearer "));
            if (r.method().equals("GET")) return new FakeHttp.Res(404, "");
            return status[0] == 400 ? new FakeHttp.Res(400, "{\"errorCode\":4000006,\"errorMessage\":\"Invalid request identifier.\"}") : new FakeHttp.Res(status[0], "");
        };
        try (FakeHttp prod = new FakeHttp(handler.apply("prod")); FakeHttp sbox = new FakeHttp(handler.apply("sbox"))) {
            AppleExternal a = new AppleExternal(ExternalTestKeys.p8(), "K", "I", "com.example", prod.url(), sbox.url() + "/");
            a.send(new AppleExternal.Report("r1", "0001", AppleExternal.NO_LINE_ITEM, null));
            a.send(new AppleExternal.Report("r2", "SANDBOX_1", AppleExternal.NO_LINE_ITEM, null));
            assertEquals(List.of("prod PUT /externalPurchase/v1/reports", "sbox PUT /externalPurchase/v1/reports"), hits);
            AppleExternal.Report r = new AppleExternal.Report("r3", "0001", AppleExternal.NO_LINE_ITEM, null);
            status[0] = 400;
            ExternalException rejected = assertThrows(ExternalException.class, () -> a.send(r));
            assertEquals(ExternalException.Type.REJECTED, rejected.type());
            assertEquals("4000006", rejected.code());
            assertFalse(rejected.getMessage().contains("Invalid request"), "응답 본문이 문구에 섞였다");
            for (int st : new int[] {401, 429, 500}) {
                status[0] = st;
                assertEquals(ExternalException.Type.UNKNOWN, assertThrows(ExternalException.class, () -> a.send(r)).type(), "상태 " + st);
            }
            assertEquals(ExternalException.Type.NOT_FOUND, assertThrows(ExternalException.class, () -> a.get("r9", true)).type());
            assertEquals("sbox GET /externalPurchase/v1/reports/r9", hits.get(hits.size() - 1));
        }
    }

    @Test
    void googleErrors() {
        int[] status = {0};
        String[] reason = {"r"};
        try (FakeHttp srv = new FakeHttp(r -> new FakeHttp.Res(status[0], "{\"error\":{\"code\":0,\"message\":\"m\",\"errors\":[{\"reason\":\"" + reason[0] + "\"}]}}"))) {
            GoogleExternal g = new GoogleExternal(new AndroidPublisher.Builder(new NetHttpTransport(), GsonFactory.getDefaultInstance(), r -> {})
                    .setRootUrl(srv.url() + "/").setApplicationName("iapkit-test").build(), "com.example.app");
            var tx = new GoogleExternal.Transaction("iapkit-p1", 0, 0, "KRW", Instant.now().toString(), "KR", "", "t", false, "");
            Object[][] cases = {{400, ExternalException.Type.REJECTED}, {403, ExternalException.Type.REJECTED}, {404, ExternalException.Type.REJECTED},
                    {409, ExternalException.Type.EXISTS}, {401, ExternalException.Type.UNKNOWN}, {429, ExternalException.Type.UNKNOWN},
                    {503, ExternalException.Type.UNKNOWN}};
            for (Object[] c : cases) {
                status[0] = (int) c[0];
                ExternalException e = assertThrows(ExternalException.class, () -> g.create(tx));
                assertEquals(c[1], e.type(), "상태 " + c[0]);
                if (status[0] == 400) assertEquals("r", e.code());
            }
            status[0] = 403;
            reason[0] = "quotaExceeded"; // 할당량은 기다리면 풀린다
            assertEquals(ExternalException.Type.UNKNOWN, assertThrows(ExternalException.class, () -> g.create(tx)).type());
            status[0] = 404;
            assertEquals(ExternalException.Type.NOT_FOUND, assertThrows(ExternalException.class, () -> g.get("iapkit-p1")).type());
            assertEquals("bad_id", assertThrows(ExternalException.class,
                    () -> g.refund(new GoogleExternal.Refund("iapkit-p1", false, "x y", 1, "KRW", Instant.now().toString()))).code());
            assertEquals("bad_id", assertThrows(ExternalException.class,
                    () -> g.create(new GoogleExternal.Transaction("has space", 0, 0, "KRW", "", "KR", "", "", false, ""))).code());
        }
        assertTrue(GoogleExternal.validId("iapkit-p123") && GoogleExternal.validId("a_b-C9"));
        for (String bad : new String[] {"", "a.b", "\0".repeat(64)}) assertFalse(GoogleExternal.validId(bad));
    }
}
