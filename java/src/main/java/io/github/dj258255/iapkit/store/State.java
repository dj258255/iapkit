package io.github.dj258255.iapkit.store;

/** 지급 판단에 쓰는 거래 상태. 구독 만료는 여기 없고 expiresAt과 DB 시계로 따로 본다. */
public enum State {
    PAID("paid"), PENDING("pending"), INACTIVE("inactive"), REVOKED("revoked");

    private final String value;

    State(String value) { this.value = value; }

    public String value() { return value; }

    public static State of(String v) {
        for (State s : values()) if (s.value.equals(v)) return s;
        throw new IllegalArgumentException("unknown state: " + v);
    }
}
