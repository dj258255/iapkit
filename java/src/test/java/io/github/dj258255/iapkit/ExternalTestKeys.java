package io.github.dj258255.iapkit;

import java.security.KeyPairGenerator;
import java.security.spec.ECGenParameterSpec;
import java.util.Base64;

/** 시험마다 새로 만드는 키. 어디에도 쓰지 않는다 */
public final class ExternalTestKeys {
    private ExternalTestKeys() {}

    /** 서명 확인기를 만들 때 필요한 루트 인증서 자리(시험용 자체 서명, 개인 키는 버렸다). 이것으로 서명을 확인하지 않는다 */
    public static java.util.Set<java.io.InputStream> roots() {
        return java.util.Set.of(new java.io.ByteArrayInputStream(Base64.getDecoder().decode("MIICtDCCAZwCCQDKLJvNVxGmDTANBgkqhkiG9w0BAQsFADAbMRkwFwYDVQQDDBBpYXBraXQgdGVzdCByb290MCAXDTI2MTIyMzAzMjE0OVoYDzIxMjYxMTI5MDMyMTQ5WjAbMRkwFwYDVQQDDBBpYXBraXQgdGVzdCByb290MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA4FpJUWGexusMPv+Eif3gOs33fhzZwwTH9XxZVDwj33LfpR/S0T3tNUvSkQg6nHBLg/gwvO/cL5nAJzxqn9ULlFQWMgBwji+2VM2dyrkd/vXsfT9GaOJBwDYXxSOt7aVLH4kJFX5gJAarX7h+H5kbmVsOCHu3XQuEl10+sfItMzk0BFbWkoacoRjdpnH6hP4fIM83tZZpUH6eICQg8/8wd+I00hG5+DQJgBzCNrgoB5O2eRVOSUOx282pmHEOBCtVkZLWNvN87pLzuVgVfm28nkPSrE3tuaDH50aVQ5g7MuUnoP7aieRyt9GQK4zeDWtwK8Agdifgto7C4QCf/pDfswIDAQABMA0GCSqGSIb3DQEBCwUAA4IBAQCdUje4GahUQOkWcP0Vkmi83vjbbkmpC245FTOBo+o8AVBnY2IwNtTRofgvxyAencug4OTBwRrdBrUvaqFR0cjy4c73f2jwkB4jf8V0fgSJWuKtMyotIVfF1uUioUoc+NqRAIeDxp6yEkMSot7kqBzImPUxQvEMtfhNpoo0o1SCFHVqJVT18bZAJwQxlYjwTHlJcuJQAJ4u5J4L3yrqbkUZxIPQbh0mmlgDOvP+btssxnqanm0UJfT/KWBr7xdKHwRGMAU661GJNwlmzD+arjvWRGgOlHOoG9WIcUnpBSvMkIZpMmjdr5TZedyAB9C9HuhMQM+P5u0QnSO0TViuEiyp")));
    }

    public static String p8() {
        try {
            KeyPairGenerator g = KeyPairGenerator.getInstance("EC");
            g.initialize(new ECGenParameterSpec("secp256r1"));
            return pem(g.generateKeyPair().getPrivate().getEncoded());
        } catch (java.security.GeneralSecurityException e) {
            throw new IllegalStateException(e);
        }
    }

    public static String rsaPem() {
        try {
            KeyPairGenerator g = KeyPairGenerator.getInstance("RSA");
            g.initialize(2048);
            return pem(g.generateKeyPair().getPrivate().getEncoded());
        } catch (java.security.GeneralSecurityException e) {
            throw new IllegalStateException(e);
        }
    }

    private static String pem(byte[] der) {
        return "-----BEGIN PRIVATE KEY-----\n" + Base64.getMimeEncoder().encodeToString(der) + "\n-----END PRIVATE KEY-----\n";
    }
}
