package io.github.dj258255.iapkit.pay;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertNull;
import static org.junit.jupiter.api.Assertions.assertThrows;

import org.junit.jupiter.api.Test;

class CurrenciesTest {
    @Test
    void 최소_단위와_글자() {
        assertEquals("10.50", Currencies.majorString(1050, "USD"));
        assertEquals("0.05", Currencies.majorString(5, "usd"));
        assertEquals("4900", Currencies.majorString(4900, "KRW"));
        assertEquals("1.234", Currencies.majorString(1234, "KWD"));
        assertEquals(1050, Currencies.minorFrom("10.5", "USD"));
        assertEquals(4900, Currencies.minorFrom("4900", "KRW"));
        assertEquals(4900, Currencies.minorFrom("4900.0", "KRW"));
        assertNull(Currencies.exp("XXX"));
    }

    @Test
    void 반올림하지_않고_거절한다() {
        for (String bad : new String[] {"10.505", "-1", "+1", "1.", ".5", "", "1e3", "１"}) {
            assertThrows(IllegalArgumentException.class, () -> Currencies.minorFrom(bad, "USD"), bad);
        }
        assertThrows(IllegalArgumentException.class, () -> Currencies.minorFrom("1", "XXX"));
        assertThrows(IllegalArgumentException.class, () -> Currencies.minorFrom("99999999999999999999", "KRW"));
    }
}
