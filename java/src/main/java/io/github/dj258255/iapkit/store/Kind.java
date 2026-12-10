package io.github.dj258255.iapkit.store;

/** 상품 종류. DB의 kind 칸 값과 같다. */
public enum Kind {
    SUBSCRIPTION("subscription"), PRODUCT("product");

    private final String value;

    Kind(String value) { this.value = value; }

    public String value() { return value; }

    public static Kind of(String v) {
        for (Kind k : values()) if (k.value.equals(v)) return k;
        throw new IllegalArgumentException("unknown kind: " + v);
    }
}
