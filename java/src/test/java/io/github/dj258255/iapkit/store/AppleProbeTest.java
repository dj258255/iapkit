package io.github.dj258255.iapkit.store;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.apple.itunes.storekit.client.AppStoreServerAPIClient;
import com.apple.itunes.storekit.model.Environment;
import java.io.Reader;
import java.io.StringReader;
import java.security.KeyPairGenerator;
import java.security.spec.ECGenParameterSpec;
import java.util.ArrayList;
import java.util.Base64;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

/** 애플 테스트 알림 요청·결과 묻기(Go판 iap/apple_probe_test.go의 사례). HTTP 응답만 바꿔 끼운다 */
class AppleProbeTest {
    static class Client extends AppStoreServerAPIClient {
        int code = 200;
        String body = "{}";
        final List<String> paths = new ArrayList<>();

        Client() throws Exception { super(key(), "kid", "iss", "com.example.app", Environment.SANDBOX); }

        /** 시험마다 새로 만든 키(어디에도 쓰지 않는다) */
        private static String key() throws Exception {
            KeyPairGenerator g = KeyPairGenerator.getInstance("EC");
            g.initialize(new ECGenParameterSpec("secp256r1"));
            return "-----BEGIN PRIVATE KEY-----\n" + Base64.getMimeEncoder().encodeToString(g.generateKeyPair().getPrivate().getEncoded()) + "\n-----END PRIVATE KEY-----\n";
        }

        @Override
        protected HttpResponseInterface makeRequest(String path, String method, Map<String, List<String>> query, Map<String, String> headers, String contentType, byte[] sent) {
            paths.add(path);
            int status = code;
            String reply = body;
            return new HttpResponseInterface() {
                @Override public int statusCode() { return status; }

                @Override public Reader body() { return new StringReader(reply); }

                @Override public void close() {}
            };
        }

        Client answer(int code, String body) {
            this.code = code;
            this.body = body;
            return this;
        }
    }

    private static AppleIapStore store(Client prod, Client sand) {
        return new AppleIapStore("com.example.app", new AppleIapStore.Side(prod, null), sand == null ? null : new AppleIapStore.Side(sand, null));
    }

    @Test
    void probe() throws Exception {
        assertEquals("abc", store(new Client().answer(200, "{\"testNotificationToken\":\"abc\"}"), null).probe());
        for (Client bad : new Client[] {new Client().answer(404, "{\"errorCode\":4040009}"), new Client().answer(200, "{}"), new Client().answer(500, "{}")}) {
            assertThrows(StoreException.class, () -> store(bad, null).probe());
        }
        // 샌드박스가 없는 출시 전
        assertThrows(IapProber.NotReadyException.class, () -> store(new Client().answer(401, ""), null).probe());
    }

    @Test
    void probeResult() throws Exception {
        String[][] cases = {
                {"{\"sendAttempts\":[{\"attemptDate\":10,\"sendAttemptResult\":\"SUCCESS\"}]}", "SUCCESS", "true", "true"},
                {"{\"sendAttempts\":[{\"attemptDate\":10,\"sendAttemptResult\":\"UNSUCCESSFUL_HTTP_RESPONSE_CODE\"}]}", "UNSUCCESSFUL_HTTP_RESPONSE_CODE", "false", "true"},
                {"{\"sendAttempts\":[]}", "", "false", "false"},
                {"{}", "", "false", "false"},
                {"{\"sendAttempts\":[{\"attemptDate\":20,\"sendAttemptResult\":\"SUCCESS\"},{\"attemptDate\":10,\"sendAttemptResult\":\"TIMED_OUT\"}]}", "SUCCESS", "true", "true"},
                {"{\"sendAttempts\":[{\"attemptDate\":10,\"sendAttemptResult\":\"SUCCESS\"},{\"attemptDate\":20,\"sendAttemptResult\":\"TLS_ISSUE\"}]}", "TLS_ISSUE", "false", "true"},
        };
        for (String[] c : cases) {
            var got = store(new Client().answer(200, c[0]), null).probeResult("abc");
            assertEquals(new IapProber.ProbeResult(c[1], Boolean.parseBoolean(c[2]), Boolean.parseBoolean(c[3])), got, c[0]);
        }
        assertEquals(IapProber.ProbeResult.NONE, store(new Client().answer(404, "{\"errorCode\":4040008}"), null).probeResult("abc"), "404는 아직 결과 없음");
        assertThrows(StoreException.class, () -> store(new Client().answer(500, "{\"errorCode\":5000001}"), null).probeResult("abc"));
    }

    // 출시 전(운영 401)에는 샌드박스에 요청하고 결과도 샌드박스에 묻는다
    @Test
    void sandboxBeforeRelease() throws Exception {
        Client prod = new Client().answer(401, "");
        Client sand = new Client().answer(200, "{\"testNotificationToken\":\"abc\"}");
        AppleIapStore s = store(prod, sand);
        assertEquals("sandbox:abc", s.probe());
        sand.answer(200, "{\"sendAttempts\":[{\"attemptDate\":10,\"sendAttemptResult\":\"SUCCESS\"}]}");
        prod.paths.clear();
        assertTrue(s.probeResult("sandbox:abc").ok());
        assertTrue(prod.paths.isEmpty() && sand.paths.get(sand.paths.size() - 1).endsWith("/abc"), sand.paths.toString());
        // 샌드박스 요청의 실패는 실패로, 401은 아직 시험할 수 없는 것으로
        assertThrows(StoreException.class, () -> store(prod, new Client().answer(404, "{\"errorCode\":4040009}")).probe());
        assertThrows(IapProber.NotReadyException.class, () -> store(prod, new Client().answer(401, "")).probe());
    }
}
