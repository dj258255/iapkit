package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertArrayEquals;
import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertNotEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;

import java.nio.charset.StandardCharsets;
import java.util.Arrays;
import java.util.Base64;
import java.util.HexFormat;
import org.junit.jupiter.api.Test;

/** 빌링키 암호화의 저장 형식이 Go판과 같은지. 벡터는 Go판 billSeal · billCustomerRef가 만든 값이다 */
class BillingCipherTest {
    private static String key(int b) {
        byte[] k = new byte[32];
        Arrays.fill(k, (byte) b);
        return Base64.getEncoder().encodeToString(k);
    }

    private static final String GO_SEALED =
            "1354e5c81e17f7254554aa17ffa4593325f8eb6b514511d2117dc9afabafc5d3d6b6a86ec12a2b1f8b1f7010aeb46a1138c7a35a3a";
    private static final String PLAIN = "bk_test_vector_1234567890";

    @Test
    void Go판이_잠근_벡터를_풀고_같은_바이트로_잠근다() {
        IapBillingCipher c = IapBillingCipher.parse("k1:" + key(7));
        byte[] go = HexFormat.of().parseHex(GO_SEALED);
        assertEquals(PLAIN, c.open("toss", "ck_vector", go, "k1"));
        // 같은 논스면 Java가 만든 값이 Go판 값과 바이트까지 같다(Go판이 Java의 값을 푼다)
        assertArrayEquals(go, c.seal("toss", "ck_vector", PLAIN, Arrays.copyOf(go, 12)).data());
        assertEquals("ck_jm3ZTxm-RvB9BlbEZ89VPMrAyMWgyS0iwbnxOqbEaFE", c.customerRef("toss", 42L));
    }

    @Test
    void 다른_줄이나_없는_키로는_풀리지_않는다() {
        IapBillingCipher old = IapBillingCipher.parse("old:" + key(1));
        IapBillingCipher.Sealed sealed = old.seal("toss", "ck_a", "bk_secret");
        assertEquals("old", sealed.keyId());
        assertFalse(new String(sealed.data(), StandardCharsets.ISO_8859_1).contains("bk_secret"));
        assertNotEquals(HexFormat.of().formatHex(sealed.data()), HexFormat.of().formatHex(old.seal("toss", "ck_a", "bk_secret").data()), "논스는 매번 다르다");
        IapBillingCipher rotated = IapBillingCipher.parse("new:" + key(2) + ", old:" + key(1));
        assertEquals("bk_secret", rotated.open("toss", "ck_a", sealed.data(), "old"));
        assertEquals("new", rotated.seal("toss", "ck_a", "x").keyId());
        assertThrows(IllegalStateException.class, () -> rotated.open("toss", "ck_b", sealed.data(), "old"));
        assertThrows(IllegalStateException.class, () -> rotated.open("kcp", "ck_a", sealed.data(), "old"));
        assertThrows(IllegalStateException.class, () -> rotated.open("toss", "ck_a", new byte[3], "old"));
        assertThrows(IllegalStateException.class, () -> IapBillingCipher.parse("new:" + key(2)).open("toss", "ck_a", sealed.data(), "old"));
    }

    @Test
    void 설정_형식() {
        assertNull(IapBillingCipher.parse(null));
        assertNull(IapBillingCipher.parse("  "));
        for (String bad : new String[] {"nocolon", ":" + key(1), "a:" + Base64.getEncoder().encodeToString("short".getBytes()), "a:!!!",
                "x".repeat(33) + ":" + key(1)}) {
            IllegalStateException e = assertThrows(IllegalStateException.class, () -> IapBillingCipher.parse(bad), bad);
            assertFalse(e.getMessage().contains(key(1)), "키를 문구에 싣지 않는다");
        }
    }
}
