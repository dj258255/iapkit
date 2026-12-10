package io.github.dj258255.iapkit.store;

/** 거래가 생긴 환경. 샌드박스 거래도 받되 기록해 둔다. */
public enum Env {
    PRODUCTION("production"), SANDBOX("sandbox");

    private final String value;

    Env(String value) { this.value = value; }

    public String value() { return value; }

    public static Env of(String v) {
        for (Env e : values()) if (e.value.equals(v)) return e;
        throw new IllegalArgumentException("unknown env: " + v);
    }
}
