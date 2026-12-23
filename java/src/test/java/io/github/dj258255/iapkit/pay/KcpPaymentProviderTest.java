package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertArrayEquals;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;
import static org.junit.jupiter.api.Assumptions.assumeTrue;

import io.github.dj258255.iapkit.store.Env;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.MessageDigest;
import java.security.PrivateKey;
import java.security.SecureRandom;
import java.security.Signature;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.HexFormat;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import javax.crypto.Cipher;
import javax.crypto.SecretKeyFactory;
import javax.crypto.spec.IvParameterSpec;
import javax.crypto.spec.PBEKeySpec;
import javax.crypto.spec.SecretKeySpec;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeAll;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;
import org.springframework.http.HttpHeaders;

/** NHN KCP 어댑터(Go판 iap/kcp_test.go의 사례). 키와 인증서는 시험에서 만든다(실제 KCP 값이 아니다) */
class KcpPaymentProviderTest {
    /** Go판 sha256("T0000^T1^STSC") */
    private static final String SIGN_SOURCE_DIGEST = "931632003bb78b50dfc83f15fd6fae058b326298235d9769dc4136de03bc6ea4";

    private static KeyPair pair;
    private static String cert, keyPem;

    private FakePgServer server;
    private FakePgServer.Res approve, cancel;

    @BeforeAll
    static void keys() throws Exception {
        KeyPairGenerator g = KeyPairGenerator.getInstance("RSA");
        g.initialize(2048);
        pair = g.generateKeyPair();
        // 인증서는 PEM 종류만 본다. 내용은 아무 바이트다
        cert = pem("CERTIFICATE", "test certificate".getBytes(StandardCharsets.UTF_8)).strip();
        keyPem = pem("PRIVATE KEY", pair.getPrivate().getEncoded());
    }

    private static String pem(String type, byte[] der) {
        return "-----BEGIN " + type + "-----\n" + Base64.getMimeEncoder(64, new byte[] {'\n'}).encodeToString(der) + "\n-----END " + type + "-----\n";
    }

    @AfterEach
    void stop() {
        if (server != null) server.close();
    }

    private static KcpPaymentProvider.Config config(String url, boolean mobile) {
        return new KcpPaymentProvider.Config("T0000", cert, keyPem, "", true, "https://app.example/kcp/return", mobile, url, url);
    }

    private KcpPaymentProvider kcp(boolean mobile) { return kcp(mobile, Duration.ofSeconds(10)); }

    private KcpPaymentProvider kcp(boolean mobile, Duration timeout) {
        approve = new FakePgServer.Res(200, "{\"res_cd\":\"0000\",\"res_msg\":\"정상처리\",\"tno\":\"25536002322422\",\"amount\":\"4900\","
                + "\"pay_method\":\"PACA\",\"card_no\":\"4673090000000032\",\"app_time\":\"20261219100000\"}");
        cancel = null;
        server = new FakePgServer(r -> switch (r.path()) {
            case "/gw/enc/v1/payment" -> approve;
            case "/gw/mod/v1/cancel" -> {
                if (cancel != null) yield cancel;
                var m = r.json();
                String extra = m.get("mod_type").asText().equals("STPC")
                        ? "\"mod_mny\":\"" + m.get("mod_mny").asText() + "\",\"rem_mny\":\"3900\",\"mod_pcan_seq_no\":\"24071031943029\"," : "";
                yield new FakePgServer.Res(200, "{\"res_cd\":\"0000\",\"res_msg\":\"정상처리\",\"tno\":\"" + m.get("tno").asText() + "\"," + extra
                        + "\"canc_time\":\"20261219110000\"}");
            }
            case "/trade/register.do" -> new FakePgServer.Res(200,
                    "{\"Code\":\"0000\",\"Message\":\"Success\",\"approvalKey\":\"AK\",\"PayUrl\":\"https://testsmpay.kcp.co.kr/pay/mobileGW.kcp\"}");
            default -> new FakePgServer.Res(404, "");
        });
        return new KcpPaymentProvider(config(server.url(), mobile), Clock.systemUTC(), timeout);
    }

    private static Map<String, String> params() {
        Map<String, String> m = new LinkedHashMap<>();
        m.put("enc_data", "ED");
        m.put("enc_info", "EI");
        m.put("tran_cd", "00100000");
        m.put("pay_type", "PACA");
        m.put("res_cd", "0000");
        return m;
    }

    private static ConfirmRequest confirm(String key, Map<String, String> params) {
        return new ConfirmRequest(key, "o_abc", 4900, "KRW", "i", params);
    }

    private static CheckoutRequest checkout(String currency, String method) {
        return new CheckoutRequest("o_abc", 4900, currency, "책갈피", "p", method, "", "", null);
    }

    @Test
    void 결제창_값() {
        KcpPaymentProvider k = kcp(false);
        Checkout c = k.prepare(checkout("KRW", CheckoutRequest.CARD));
        assertEquals("", c.providerKey());
        assertEquals("T0000", c.params().get("site_cd"));
        assertEquals("4900", c.params().get("good_mny"));
        assertEquals("100000000000", c.params().get("pay_method"));
        assertEquals("o_abc", c.params().get("ordr_idxx"));
        assertEquals("https://app.example/kcp/return", c.params().get("Ret_URL"));
        assertEquals(0, server.requests.size());
        assertThrows(IllegalArgumentException.class, () -> k.prepare(checkout("USD", "")));
        assertThrows(UnsupportedMethodException.class, () -> k.prepare(checkout("KRW", CheckoutRequest.VIRTUAL_ACCOUNT)));
        assertTrue(c.params().values().stream().noneMatch(v -> v.contains("PRIVATE")), "비밀 값이 창 값에 들어갔다");
        assertEquals(Env.SANDBOX, k.env());
    }

    @Test
    void 모바일_결제창은_거래등록을_부른다() {
        KcpPaymentProvider k = kcp(true);
        Checkout c = k.prepare(checkout("KRW", ""));
        assertEquals("AK", c.params().get("approval_key"));
        assertFalse(c.params().get("PayUrl").isEmpty());
        assertEquals("CARD", c.params().get("pay_method"));
        assertEquals(1, server.requests.size());
        assertEquals("/trade/register.do", server.last().path());
        assertEquals("4900", server.last().json().get("good_mny").asText());
        assertEquals("https://app.example/kcp/return", server.last().json().get("Ret_URL").asText());
        server.reply = r -> new FakePgServer.Res(200, "{\"Code\":\"S001\",\"Message\":\"실패\"}");
        assertThrows(PaymentUnknownException.class, () -> k.prepare(checkout("KRW", "")));
    }

    @Test
    void 승인() {
        KcpPaymentProvider k = kcp(false);
        Payment p = k.confirm(confirm("", params()));
        assertEquals(PayState.PAID, p.state);
        assertEquals("25536002322422", p.providerKey);
        assertEquals(4900, p.amount);
        assertEquals("o_abc", p.orderId);
        assertEquals("KRW", p.currency);
        assertEquals(Instant.parse("2026-12-19T01:00:00Z"), p.approvedAt);
        var b = server.requests.get(0).json();
        assertEquals(cert, b.get("kcp_cert_info").asText());
        Map.of("enc_data", "ED", "enc_info", "EI", "tran_cd", "00100000", "ordr_mony", "4900", "pay_type", "PACA", "ordr_no", "o_abc",
                "site_cd", "T0000").forEach((name, want) -> assertEquals(want, b.get(name).asText(), name));
        assertFalse(new String(p.raw, StandardCharsets.UTF_8).contains("4673090000000032"), "카드 번호가 raw에 남았다");
    }

    /** 앱이 보낸 결제 번호와 인증 데이터를 같이 받지 않는다(남의 결제 번호로 묶이는 길) */
    @Test
    void 앱이_보낸_결제_번호를_받지_않는다() {
        KcpPaymentProvider k = kcp(false);
        PaymentException e = assertThrows(PaymentException.class, () -> k.confirm(confirm("남의번호", params())));
        assertTrue(e.isFinal());
        assertEquals(0, server.requests.size());
    }

    @Test
    void 승인_거절() {
        KcpPaymentProvider k = kcp(false);
        approve = new FakePgServer.Res(200, "{\"res_cd\":\"S006\",\"res_msg\":\"거래금액 불일치 발생\"}");
        PaymentException e = assertThrows(PaymentException.class, () -> k.confirm(confirm("", params())));
        assertTrue(e.isFinal());
        assertEquals("S006", e.code());
        // 인증 실패 코드는 부르지 않고 닫는다
        int n = server.requests.size();
        Map<String, String> auth = params();
        auth.put("res_cd", "3001");
        assertEquals("AUTH_3001", assertThrows(PaymentException.class, () -> k.confirm(confirm("", auth))).code());
        Map<String, String> noType = params();
        noType.remove("pay_type");
        assertThrows(PaymentException.class, () -> k.confirm(confirm("", noType)));
        assertEquals(n, server.requests.size());
        // 승인 금액이 다르면 되돌리고 거절
        approve = new FakePgServer.Res(200, "{\"res_cd\":\"0000\",\"tno\":\"T1\",\"amount\":\"100\",\"pay_method\":\"PACA\",\"app_time\":\"20261219100000\"}");
        assertEquals("AMOUNT_MISMATCH", assertThrows(PaymentException.class, () -> k.confirm(confirm("", params()))).code());
        assertEquals("/gw/mod/v1/cancel", server.last().path());
        assertEquals("STSC", server.last().json().get("mod_type").asText());
        // 되돌리지 못했으면 거절로 닫지 않는다
        server.reply = r -> r.path().endsWith("/cancel") ? new FakePgServer.Res(200, "{\"res_cd\":\"8133\"}") : approve;
        assertThrows(PaymentUnknownException.class, () -> k.confirm(confirm("", params())));
    }

    @Test
    void 승인_결과_모름() {
        KcpPaymentProvider k = kcp(false, Duration.ofMillis(500));
        for (FakePgServer.Res res : List.of(
                new FakePgServer.Res(502, "bad gateway"), new FakePgServer.Res(429, "{\"res_cd\":\"0000\"}"), new FakePgServer.Res(200, "<html>"),
                new FakePgServer.Res(200, "{\"foo\":1}"), new FakePgServer.Res(401, "{\"message\":\"unauthorized\"}"),
                new FakePgServer.Res(302, ""), new FakePgServer.Res(200, "{\"res_cd\":\"0000\",\"amount\":\"4900\"}"),
                new FakePgServer.Res(200, "{\"res_cd\":\"0000\",\"tno\":\"T1\",\"amount\":4900}"))) {
            approve = res;
            int before = server.requests.size();
            assertThrows(PaymentUnknownException.class, () -> k.confirm(confirm("", params())), res.status() + " " + res.body());
            assertEquals(before + 1, server.requests.size());
        }
        // 시간 초과
        server.reply = r -> {
            FakePgServer.sleep(1500);
            return new FakePgServer.Res(200, "{}");
        };
        assertThrows(PaymentUnknownException.class, () -> k.confirm(confirm("", params())));
        // 대조가 params 없이 부르면 조회 수단이 없어 결과 모름
        assertThrows(PaymentUnknownException.class, () -> k.confirm(confirm("", null)));
        assertThrows(PaymentUnknownException.class, () -> k.confirm(confirm("T1", null)));
        PaymentUnknownException e = assertThrows(PaymentUnknownException.class, () -> k.get("tno_SECRET"));
        assertFalse(e.getMessage().contains("SECRET"), e.getMessage());
    }

    private static boolean verify(com.fasterxml.jackson.databind.JsonNode m, String tno) throws Exception {
        Signature s = Signature.getInstance("SHA256withRSA");
        s.initVerify(pair.getPublic());
        s.update((m.get("site_cd").asText() + "^" + tno + "^" + m.get("mod_type").asText()).getBytes(StandardCharsets.UTF_8));
        return s.verify(Base64.getDecoder().decode(m.get("kcp_sign_data").asText()));
    }

    private static Payment paid(long amount, PayCancel... prior) {
        Payment p = new Payment();
        p.orderId = "o_abc";
        p.providerKey = "T1";
        p.amount = amount;
        p.cancels = new ArrayList<>(List.of(prior));
        return p;
    }

    private static CancelRequest cancelRequest(long amount, String reason, Payment payment) {
        return new CancelRequest("T1", amount, "KRW", reason, "k", payment);
    }

    @Test
    void 서명_원문은_Go판과_같다() throws Exception {
        assertEquals(SIGN_SOURCE_DIGEST,
                HexFormat.of().formatHex(MessageDigest.getInstance("SHA-256").digest("T0000^T1^STSC".getBytes(StandardCharsets.UTF_8))));
        Signature s = Signature.getInstance("SHA256withRSA");
        s.initSign(pair.getPrivate());
        s.update("T0000^T1^STSC".getBytes(StandardCharsets.UTF_8));
        // PKCS#1 v1.5 서명은 같은 키와 원문이면 늘 같다
        assertEquals(Base64.getEncoder().encodeToString(s.sign()), kcp(false).signData("T1", "STSC"));
    }

    @Test
    void 서명한_취소() throws Exception {
        KcpPaymentProvider k = kcp(false);
        // 전액
        Payment got = k.cancel(cancelRequest(0, "단순변심", paid(5000)));
        var b = server.requests.get(0).json();
        assertEquals(PayState.CANCELED, got.state);
        assertEquals(5000, got.canceled());
        assertEquals(0, got.balance);
        assertEquals("T1:STSC", got.cancels.get(0).key());
        assertEquals(Instant.parse("2026-12-19T02:00:00Z"), got.cancels.get(0).at());
        assertEquals("STSC", b.get("mod_type").asText());
        assertEquals("T1", b.get("tno").asText());
        assertEquals(cert, b.get("kcp_cert_info").asText());
        assertNull(b.get("mod_mny"));
        assertTrue(verify(b, "T1"));
        // 부분: rem_mny는 승인 금액에서 이미 취소한 만큼을 뺀 값
        Payment prior = paid(5000, new PayCancel("p0", 100, "", null));
        got = k.cancel(cancelRequest(1000, "부분", prior));
        b = server.requests.get(1).json();
        assertEquals(PayState.PARTIAL_CANCELED, got.state);
        assertEquals(1100, got.canceled());
        assertEquals(3900, got.balance);
        assertEquals("STPC", b.get("mod_type").asText());
        assertEquals("1000", b.get("mod_mny").asText());
        assertEquals("4900", b.get("rem_mny").asText());
        assertTrue(verify(b, "T1"));
        assertEquals("24071031943029", got.cancels.get(1).key());
        assertEquals(1, prior.cancels.size(), "받은 결제는 바꾸지 않는다");
        // 서명은 tno가 바뀌면 맞지 않는다
        assertFalse(verify(b, "T2"));
        // 남은 전액을 부분 취소로 보내면 전액 취소다
        k.cancel(cancelRequest(5000, "", paid(5000)));
        assertEquals("STSC", server.requests.get(2).json().get("mod_type").asText());
        // 남은 금액 초과, 승인 금액 모르는 취소는 부르지 않고 거절
        int n = server.requests.size();
        assertThrows(PaymentException.class, () -> k.cancel(cancelRequest(6000, "", paid(5000))));
        assertThrows(PaymentException.class, () -> k.cancel(cancelRequest(10, "", null)));
        assertThrows(PaymentException.class, () -> k.cancel(cancelRequest(0, "", paid(0))));
        assertThrows(PaymentException.class, () -> k.cancel(cancelRequest(-1, "", paid(5000))));
        assertThrows(PaymentException.class, () -> k.cancel(new CancelRequest("", 0, "KRW", "", "", paid(5000))));
        assertEquals(n, server.requests.size());
    }

    @Test
    void 취소_오류() {
        KcpPaymentProvider k = kcp(false);
        cancel = new FakePgServer.Res(200, "{\"res_cd\":\"8112\",\"res_msg\":\"이미 취소된 거래\"}");
        assertTrue(assertThrows(PaymentException.class, () -> k.cancel(cancelRequest(0, "", paid(5000)))).isFinal());
        cancel = new FakePgServer.Res(503, "");
        assertThrows(PaymentUnknownException.class, () -> k.cancel(cancelRequest(0, "", paid(5000))));
    }

    @Test
    void 웹훅은_받지_않는다() {
        KcpPaymentProvider k = kcp(false);
        assertThrows(BadWebhookException.class, () -> k.parseWebhook(new HttpHeaders(), "tno=1".getBytes(StandardCharsets.UTF_8)));
        assertEquals("result=0000", k.webhookAck().body());
        assertFalse(k.webhookAck().contentType().isEmpty());
    }

    @Test
    void 설정_오류와_환경_변수() {
        record Case(String name, String site, String cert, String key) {}
        for (Case c : List.of(new Case("no site", "", cert, keyPem), new Case("no cert", "T0000", "", keyPem), new Case("bad cert", "T0000", "x", keyPem),
                new Case("bad key", "T0000", cert, "x"), new Case("cert as key", "T0000", cert, cert))) {
            assertThrows(IllegalArgumentException.class,
                    () -> new KcpPaymentProvider(new KcpPaymentProvider.Config(c.site(), c.cert(), c.key(), "", true, "", false, "", "")), c.name());
        }
        Map<String, String> env = Map.of("IAP_KCP_SITE_CODE", "T0000", "IAP_KCP_CERT", cert.replace("\n", "\\n"),
                "IAP_KCP_PRIVATE_KEY", keyPem.replace("\n", "\\n"), "IAP_KCP_SANDBOX", "true");
        assertEquals("https://stg-spl.kcp.co.kr", KcpPaymentProvider.configFromEnv(env::get).baseUrl());
        assertEquals("https://testsmpay.kcp.co.kr", KcpPaymentProvider.configFromEnv(env::get).registerUrl());
        KcpPaymentProvider k = KcpPaymentProvider.fromEnv(env::get);
        assertNotNull(k);
        assertEquals(Env.SANDBOX, k.env());
        assertNull(KcpPaymentProvider.fromEnv(name -> null));
        String shown = config("", false).toString();
        assertFalse(shown.contains("PRIVATE") || shown.contains("CERTIFICATE"), shown);
    }

    /** openssl의 옛 방식 암호화 PEM(AES-256-CBC, DEK-Info) */
    private static String legacy(byte[] der, String password) throws Exception {
        byte[] iv = new byte[16];
        new SecureRandom().nextBytes(iv);
        MessageDigest md5 = MessageDigest.getInstance("MD5");
        ByteArrayOutputStream key = new ByteArrayOutputStream();
        byte[] last = new byte[0];
        while (key.size() < 32) {
            md5.update(last);
            md5.update(password.getBytes(StandardCharsets.UTF_8));
            md5.update(iv, 0, 8);
            last = md5.digest();
            key.writeBytes(last);
        }
        Cipher c = Cipher.getInstance("AES/CBC/PKCS5Padding");
        c.init(Cipher.ENCRYPT_MODE, new SecretKeySpec(Arrays.copyOf(key.toByteArray(), 32), "AES"), new IvParameterSpec(iv));
        return "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-256-CBC," + HexFormat.of().withUpperCase().formatHex(iv) + "\n\n"
                + Base64.getMimeEncoder(64, new byte[] {'\n'}).encodeToString(c.doFinal(der)) + "\n-----END RSA PRIVATE KEY-----\n";
    }

    /** JDK의 PKCS#8에서 안에 든 PKCS#1을 꺼낸다(머리 26바이트) */
    private static byte[] pkcs1() { return Arrays.copyOfRange(pair.getPrivate().getEncoded(), 26, pair.getPrivate().getEncoded().length); }

    private static void assertSameKey(PrivateKey got) { assertArrayEquals(pair.getPrivate().getEncoded(), got.getEncoded()); }

    @Test
    void PKCS1과_옛_방식_암호화_키를_읽는다() throws Exception {
        assertSameKey(KcpKeys.privateKey(pem("RSA PRIVATE KEY", pkcs1()), ""));
        String locked = legacy(pkcs1(), "pw");
        assertSameKey(KcpKeys.privateKey(locked, "pw"));
        assertThrows(IllegalArgumentException.class, () -> KcpKeys.privateKey(locked, "bad"));
    }

    private static boolean openssl(List<String> args) {
        try {
            Process p = new ProcessBuilder(args).redirectErrorStream(true).start();
            p.getInputStream().readAllBytes();
            return p.waitFor() == 0;
        } catch (IOException e) {
            return false;
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            return false;
        }
    }

    private static byte[] tlv(int tag, byte[]... parts) {
        ByteArrayOutputStream body = new ByteArrayOutputStream();
        for (byte[] p : parts) body.writeBytes(p);
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        out.write(tag);
        int n = body.size();
        if (n >= 0x100) {
            out.write(0x82);
            out.write(n >>> 8);
        } else if (n >= 0x80) {
            out.write(0x81);
        }
        out.write(n);
        out.writeBytes(body.toByteArray());
        return out.toByteArray();
    }

    private static byte[] oid(String hex) { return tlv(0x06, HexFormat.of().parseHex(hex)); }

    /** openssl의 pkcs8 -topk8 -v2 모양(PBES2: PBKDF2 + AES-CBC). PRF가 비면 생략한다(HMAC-SHA1) */
    private static String pbes2(String mac, String prf, String cipher, int keyLen) throws Exception {
        byte[] salt = new byte[16], iv = new byte[16];
        new SecureRandom().nextBytes(salt);
        new SecureRandom().nextBytes(iv);
        byte[] key = SecretKeyFactory.getInstance(mac).generateSecret(new PBEKeySpec("pw".toCharArray(), salt, 2048, keyLen * 8)).getEncoded();
        Cipher c = Cipher.getInstance("AES/CBC/PKCS5Padding");
        c.init(Cipher.ENCRYPT_MODE, new SecretKeySpec(key, "AES"), new IvParameterSpec(iv));
        byte[] params = prf.isEmpty() ? new byte[0] : tlv(0x30, oid(prf), new byte[] {5, 0});
        byte[] kdf = tlv(0x30, oid("2a864886f70d01050c"), tlv(0x30, tlv(0x04, salt), new byte[] {2, 2, 8, 0}, params));
        byte[] alg = tlv(0x30, oid("2a864886f70d01050d"), tlv(0x30, kdf, tlv(0x30, oid(cipher), tlv(0x04, iv))));
        return pem("ENCRYPTED PRIVATE KEY", tlv(0x30, alg, tlv(0x04, c.doFinal(pair.getPrivate().getEncoded()))));
    }

    @Test
    void 암호화한_PKCS8_키를_읽는다() throws Exception {
        for (String locked : List.of(
                pbes2("PBKDF2WithHmacSHA1", "", "608648016503040102", 16),
                pbes2("PBKDF2WithHmacSHA256", "2a864886f70d0209", "608648016503040116", 24),
                pbes2("PBKDF2WithHmacSHA512", "2a864886f70d020b", "60864801650304012a", 32))) {
            assertSameKey(KcpKeys.privateKey(locked, "pw"));
            assertThrows(IllegalArgumentException.class, () -> KcpKeys.privateKey(locked, "bad"));
        }
    }

    @Test
    void openssl이_암호화한_PKCS8_키를_읽는다(@TempDir Path dir) throws Exception {
        Path in = dir.resolve("in.pem"), out = dir.resolve("out.pem");
        Files.writeString(in, keyPem);
        int read = 0;
        for (List<String> extra : List.of(List.of("-v2", "aes-256-cbc"), List.of("-v2", "aes-128-cbc", "-v2prf", "hmacWithSHA1"),
                List.of("-v2", "aes-192-cbc", "-v2prf", "hmacWithSHA256"))) {
            List<String> args = new ArrayList<>(List.of("openssl", "pkcs8", "-topk8", "-in", in.toString(), "-out", out.toString(), "-passout", "pass:pw"));
            args.addAll(extra);
            if (!openssl(args)) continue; // LibreSSL은 -v2prf를 모른다
            String locked = Files.readString(out);
            assertTrue(locked.contains("ENCRYPTED PRIVATE KEY"));
            assertSameKey(KcpKeys.privateKey(locked, "pw"));
            assertThrows(IllegalArgumentException.class, () -> KcpKeys.privateKey(locked, "bad"));
            read++;
        }
        assumeTrue(read > 0, "openssl 없음");
    }
}
