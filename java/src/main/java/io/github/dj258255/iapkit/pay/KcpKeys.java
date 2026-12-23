package io.github.dj258255.iapkit.pay;

import java.io.ByteArrayOutputStream;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyFactory;
import java.security.MessageDigest;
import java.security.PrivateKey;
import java.security.spec.PKCS8EncodedKeySpec;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.HexFormat;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import javax.crypto.Cipher;
import javax.crypto.SecretKeyFactory;
import javax.crypto.spec.IvParameterSpec;
import javax.crypto.spec.PBEKeySpec;
import javax.crypto.spec.SecretKeySpec;

/** KCP 서비스 인증서 · 개인키 PEM 읽기(Go판 iap/kcp.go의 "개인키 읽기"). 키 내용과 비밀번호는 예외 문구에 싣지 않는다 */
final class KcpKeys {
    private static final Pattern BLOCK = Pattern.compile("-----BEGIN ([^\\r\\n-]+)-----[ \\t]*\\r?\\n(.*?)-----END \\1-----", Pattern.DOTALL);

    private static final String OID_RSA = "2a864886f70d010101", OID_PBES2 = "2a864886f70d01050d", OID_PBKDF2 = "2a864886f70d01050c",
            OID_HMAC_SHA1 = "2a864886f70d0207", OID_HMAC_SHA256 = "2a864886f70d0209", OID_HMAC_SHA512 = "2a864886f70d020b",
            OID_AES128_CBC = "608648016503040102", OID_AES192_CBC = "608648016503040116", OID_AES256_CBC = "60864801650304012a";

    private KcpKeys() {}

    record Pem(String type, Map<String, String> headers, byte[] der) {
        @Override public String toString() { return "Pem[" + type + "]"; }
    }

    /** 첫 PEM 블록. 없거나 base64가 틀리면 null */
    static Pem pem(String text) {
        Matcher m = BLOCK.matcher(text == null ? "" : text);
        if (!m.find()) return null;
        Map<String, String> headers = new LinkedHashMap<>();
        StringBuilder body = new StringBuilder();
        for (String line : m.group(2).split("\\R")) {
            int colon = line.indexOf(':');
            if (colon >= 0) headers.put(line.substring(0, colon).strip(), line.substring(colon + 1).strip());
            else body.append(line.strip());
        }
        try {
            return new Pem(m.group(1), headers, Base64.getDecoder().decode(body.toString()));
        } catch (IllegalArgumentException e) {
            return null;
        }
    }

    /** PKCS#8(암호화 여부 무관), PKCS#1, 옛 방식(DEK-Info) 암호화 PEM의 RSA 개인키 */
    static PrivateKey privateKey(String pemText, String password) {
        Pem block = pem(pemText == null ? "" : pemText.strip());
        if (block == null) throw new IllegalArgumentException("iap: kcp private key is not PEM");
        byte[] der = block.der();
        if (block.type().equals("ENCRYPTED PRIVATE KEY")) {
            der = decryptPkcs8(password, der);
        } else if (block.headers().containsKey("DEK-Info")) {
            der = decryptLegacy(password, block);
        }
        // PKCS#8이 아니면 PKCS#1로 보고 PKCS#8 모양으로 감싼다
        byte[] wrapped = tlv(0x30, concat(new byte[] {2, 1, 0}, tlv(0x30, concat(tlv(0x06, HexFormat.of().parseHex(OID_RSA)), new byte[] {5, 0})),
                tlv(0x04, der)));
        for (byte[] candidate : new byte[][] {der, wrapped}) {
            try {
                return KeyFactory.getInstance("RSA").generatePrivate(new PKCS8EncodedKeySpec(candidate));
            } catch (GeneralSecurityException | RuntimeException ignored) {
                // 다음 모양
            }
        }
        throw new IllegalArgumentException("iap: kcp private key cannot be parsed (not RSA or wrong password?)");
    }

    // ---- 옛 방식 암호화 PEM ----

    private static byte[] decryptLegacy(String password, Pem block) {
        String[] dek = block.headers().get("DEK-Info").split(",", 2);
        int keyLen;
        String transform, algorithm;
        switch (dek[0]) {
            case "DES-CBC" -> { keyLen = 8; transform = "DES/CBC/NoPadding"; algorithm = "DES"; }
            case "DES-EDE3-CBC" -> { keyLen = 24; transform = "DESede/CBC/NoPadding"; algorithm = "DESede"; }
            case "AES-128-CBC" -> { keyLen = 16; transform = "AES/CBC/NoPadding"; algorithm = "AES"; }
            case "AES-192-CBC" -> { keyLen = 24; transform = "AES/CBC/NoPadding"; algorithm = "AES"; }
            case "AES-256-CBC" -> { keyLen = 32; transform = "AES/CBC/NoPadding"; algorithm = "AES"; }
            default -> throw new IllegalArgumentException("iap: kcp private key: unsupported cipher");
        }
        try {
            byte[] iv = HexFormat.of().parseHex(dek.length < 2 ? "" : dek[1]);
            // OpenSSL EVP_BytesToKey(MD5, 반복 1, 소금은 IV 앞 8바이트)
            MessageDigest md5 = MessageDigest.getInstance("MD5");
            ByteArrayOutputStream key = new ByteArrayOutputStream();
            byte[] last = new byte[0];
            while (key.size() < keyLen) {
                md5.update(last);
                md5.update(password.getBytes(StandardCharsets.UTF_8));
                md5.update(iv, 0, 8);
                last = md5.digest();
                key.writeBytes(last);
            }
            Cipher c = Cipher.getInstance(transform);
            c.init(Cipher.DECRYPT_MODE, new SecretKeySpec(Arrays.copyOf(key.toByteArray(), keyLen), algorithm), new IvParameterSpec(iv));
            return unpad(c.doFinal(block.der()), c.getBlockSize());
        } catch (GeneralSecurityException | RuntimeException e) {
            throw new IllegalArgumentException("iap: kcp private key password");
        }
    }

    private static byte[] unpad(byte[] plain, int blockSize) {
        int pad = plain.length == 0 ? 0 : plain[plain.length - 1] & 0xff;
        if (pad == 0 || pad > blockSize || pad > plain.length) throw new IllegalArgumentException("iap: kcp private key: wrong password");
        return Arrays.copyOf(plain, plain.length - pad);
    }

    // ---- 암호화된 PKCS#8 (PBES2: PBKDF2 + AES-CBC, openssl 기본) ----

    private static byte[] decryptPkcs8(String password, byte[] der) {
        List<Der> info, alg, params, kdf, enc, kdfParams;
        byte[] data;
        try {
            Der whole = only(der);
            info = whole.children();
            alg = info.get(0).children();
            data = info.get(1).value(0x04);
            if (!alg.get(0).oid().equals(OID_PBES2)) throw new IllegalArgumentException();
            params = alg.get(1).children();
            kdf = params.get(0).children();
            enc = params.get(1).children();
        } catch (RuntimeException e) {
            throw new IllegalArgumentException("iap: kcp private key: unsupported encryption (only PBES2)");
        }
        byte[] salt;
        int iterations;
        String prf = OID_HMAC_SHA1;
        try {
            if (!kdf.get(0).oid().equals(OID_PBKDF2)) throw new IllegalArgumentException();
            kdfParams = kdf.get(1).children();
            salt = kdfParams.get(0).value(0x04);
            iterations = new java.math.BigInteger(kdfParams.get(1).value(0x02)).intValueExact();
            for (Der d : kdfParams.subList(2, kdfParams.size())) {
                if (d.tag() == 0x30) prf = d.children().get(0).oid();
            }
            if (iterations <= 0) throw new IllegalArgumentException();
        } catch (RuntimeException e) {
            throw new IllegalArgumentException("iap: kcp private key: bad PBKDF2 parameters");
        }
        String mac = switch (prf) {
            case OID_HMAC_SHA1 -> "PBKDF2WithHmacSHA1";
            case OID_HMAC_SHA256 -> "PBKDF2WithHmacSHA256";
            case OID_HMAC_SHA512 -> "PBKDF2WithHmacSHA512";
            default -> throw new IllegalArgumentException("iap: kcp private key: unsupported PRF");
        };
        int keyLen;
        byte[] iv;
        try {
            keyLen = switch (enc.get(0).oid()) {
                case OID_AES128_CBC -> 16;
                case OID_AES192_CBC -> 24;
                case OID_AES256_CBC -> 32;
                default -> throw new IllegalArgumentException();
            };
            iv = enc.get(1).value(0x04);
        } catch (RuntimeException e) {
            throw new IllegalArgumentException("iap: kcp private key: unsupported cipher");
        }
        if (iv.length != 16 || data.length == 0 || data.length % 16 != 0) throw new IllegalArgumentException("iap: kcp private key: bad ciphertext");
        try {
            byte[] key = SecretKeyFactory.getInstance(mac).generateSecret(new PBEKeySpec(password.toCharArray(), salt, iterations, keyLen * 8)).getEncoded();
            Cipher c = Cipher.getInstance("AES/CBC/NoPadding");
            c.init(Cipher.DECRYPT_MODE, new SecretKeySpec(key, "AES"), new IvParameterSpec(iv));
            return unpad(c.doFinal(data), 16);
        } catch (GeneralSecurityException e) {
            throw new IllegalArgumentException("iap: kcp private key: bad ciphertext");
        }
    }

    // ---- 필요한 만큼의 DER ----

    record Der(int tag, byte[] body) {
        List<Der> children() {
            if (tag != 0x30) throw new IllegalArgumentException("iap: der");
            return read(body);
        }

        byte[] value(int want) {
            if (tag != want) throw new IllegalArgumentException("iap: der");
            return body;
        }

        String oid() { return HexFormat.of().formatHex(value(0x06)); }

        @Override public String toString() { return "Der[" + tag + "]"; }
    }

    private static Der only(byte[] data) {
        List<Der> all = read(data);
        if (all.size() != 1) throw new IllegalArgumentException("iap: der");
        return all.get(0);
    }

    private static List<Der> read(byte[] data) {
        List<Der> out = new ArrayList<>();
        int i = 0;
        while (i < data.length) {
            int tag = data[i++] & 0xff;
            int len = data[i++] & 0xff;
            if (len > 0x80) {
                int n = len & 0x7f;
                if (n > 3) throw new IllegalArgumentException("iap: der");
                len = 0;
                while (n-- > 0) len = len << 8 | data[i++] & 0xff;
            } else if (len == 0x80) {
                throw new IllegalArgumentException("iap: der");
            }
            if (len > data.length - i) throw new IllegalArgumentException("iap: der");
            out.add(new Der(tag, Arrays.copyOfRange(data, i, i + len)));
            i += len;
        }
        return out;
    }

    private static byte[] tlv(int tag, byte[] body) {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        out.write(tag);
        if (body.length < 0x80) {
            out.write(body.length);
        } else {
            int n = body.length > 0xffff ? 3 : body.length > 0xff ? 2 : 1;
            out.write(0x80 | n);
            while (n-- > 0) out.write(body.length >>> (8 * n));
        }
        out.writeBytes(body);
        return out.toByteArray();
    }

    private static byte[] concat(byte[]... parts) {
        ByteArrayOutputStream out = new ByteArrayOutputStream();
        for (byte[] p : parts) out.writeBytes(p);
        return out.toByteArray();
    }
}
