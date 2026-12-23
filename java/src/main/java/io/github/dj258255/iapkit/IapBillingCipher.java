package io.github.dj258255.iapkit;

import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.SecureRandom;
import java.util.Arrays;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.Map;
import javax.crypto.Cipher;
import javax.crypto.Mac;
import javax.crypto.spec.GCMParameterSpec;
import javax.crypto.spec.SecretKeySpec;

/**
 * 빌링키를 잠그는 AES-256-GCM(spec.md 16.6). 저장 형식은 Go판과 바이트까지 같다:
 * 12바이트 논스 뒤에 암호문과 16바이트 태그, 덧붙인 데이터는 "iapkit.billing|경로|고객 참조".
 * 키와 평문은 예외 문구와 로그에 싣지 않는다.
 */
class IapBillingCipher {
    private static final int NONCE = 12, KEY = 32, TAG_BITS = 128;

    private final Map<String, byte[]> keys;
    /** 지금 잠그는 키(설정의 앞) */
    private final String current;
    private final SecureRandom random = new SecureRandom();

    private IapBillingCipher(Map<String, byte[]> keys, String current) {
        this.keys = keys;
        this.current = current;
    }

    /** "키ID:base64키,키ID:base64키"(앞이 지금 잠그는 키). 비어 있으면 null */
    static IapBillingCipher parse(String raw) {
        if (raw == null || raw.strip().isEmpty()) return null;
        Map<String, byte[]> keys = new LinkedHashMap<>();
        String current = null;
        for (String part : raw.strip().split(",", -1)) {
            String p = part.strip();
            int colon = p.indexOf(':');
            String id = colon < 0 ? "" : p.substring(0, colon);
            if (id.isEmpty() || id.getBytes(StandardCharsets.UTF_8).length > 32) {
                throw new IllegalStateException("iap: IAP_BILLING_KEYS: want id:base64key");
            }
            byte[] key;
            try {
                key = Base64.getDecoder().decode(p.substring(colon + 1).strip());
            } catch (IllegalArgumentException e) {
                key = new byte[0];
            }
            if (key.length != KEY) throw new IllegalStateException("iap: IAP_BILLING_KEYS: key " + id + " must be 32 bytes base64");
            if (current == null) current = id;
            keys.put(id, key);
        }
        return new IapBillingCipher(keys, current);
    }

    record Sealed(byte[] data, String keyId) {
        @Override public String toString() { return "Sealed[keyId=" + keyId + "]"; }
    }

    Sealed seal(String route, String customerRef, String plain) {
        byte[] nonce = new byte[NONCE];
        random.nextBytes(nonce);
        return seal(route, customerRef, plain, nonce);
    }

    /** 논스를 정해 잠근다. 고정 벡터 시험이 쓴다. 같은 키로 같은 논스를 두 번 쓰면 안 된다 */
    Sealed seal(String route, String customerRef, String plain, byte[] nonce) {
        try {
            byte[] body = gcm(Cipher.ENCRYPT_MODE, keys.get(current), nonce, route, customerRef).doFinal(plain.getBytes(StandardCharsets.UTF_8));
            byte[] out = Arrays.copyOf(nonce, NONCE + body.length);
            System.arraycopy(body, 0, out, NONCE, body.length);
            return new Sealed(out, current);
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException("iap: billing key seal failed");
        }
    }

    String open(String route, String customerRef, byte[] sealed, String keyId) {
        byte[] key = keys.get(keyId);
        if (key == null) throw new IllegalStateException("iap: billing key " + keyId + " not configured");
        if (sealed.length < NONCE) throw new IllegalStateException("iap: billing key cipher too short");
        try {
            Cipher c = gcm(Cipher.DECRYPT_MODE, key, Arrays.copyOf(sealed, NONCE), route, customerRef);
            return new String(c.doFinal(sealed, NONCE, sealed.length - NONCE), StandardCharsets.UTF_8);
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException("iap: billing key open failed");
        }
    }

    private static Cipher gcm(int mode, byte[] key, byte[] nonce, String route, String customerRef) throws GeneralSecurityException {
        Cipher c = Cipher.getInstance("AES/GCM/NoPadding");
        c.init(mode, new SecretKeySpec(key, "AES"), new GCMParameterSpec(TAG_BITS, nonce));
        c.updateAAD(("iapkit.billing|" + route + "|" + customerRef).getBytes(StandardCharsets.UTF_8));
        return c;
    }

    /** 사용자의 고객 참조. 사용자 번호를 그대로 쓰지 않고 지금 키로 HMAC한다 */
    String customerRef(String route, Object user) {
        try {
            Mac mac = Mac.getInstance("HmacSHA256");
            mac.init(new SecretKeySpec(keys.get(current), "HmacSHA256"));
            byte[] sum = mac.doFinal(("customer|" + route + "|" + user).getBytes(StandardCharsets.UTF_8));
            return "ck_" + Base64.getUrlEncoder().withoutPadding().encodeToString(sum);
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException("iap: customer ref failed");
        }
    }
}
