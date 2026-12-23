package io.github.dj258255.iapkit.pay;

/** 알림 서명이 맞지 않는다 */
public class BadSignatureException extends RuntimeException {
    public BadSignatureException() { super("iap: webhook signature mismatch"); }
}
