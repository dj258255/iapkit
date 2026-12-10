package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;

import java.sql.SQLException;
import org.junit.jupiter.api.Test;
import org.springframework.dao.DataAccessException;
import org.springframework.jdbc.UncategorizedSQLException;

/** 지표 사유(failureReason)가 응답의 오류 코드 표(Errors)와 같은 분류를 따르는지. DB 없이 돈다 */
class FailureReasonTest {
    private static DataAccessException db(String sqlState) {
        return new UncategorizedSQLException("t", "select 1", new SQLException("x", sqlState));
    }

    @Test
    void sqlStateMapsToResponseCode() {
        assertEquals("bad_request", IapController.failureReason(db("22021"))); // NUL 문자
        assertEquals("bad_request", IapController.failureReason(db("22P02")));
        assertEquals("bad_request", IapController.failureReason(db("23505")));
        assertEquals("bad_request", IapController.failureReason(db("23503")));
        assertEquals("iap_busy", IapController.failureReason(db("55P03")));
        assertEquals("iap_busy", IapController.failureReason(db("57014")));
        assertEquals("iap_busy", IapController.failureReason(db("40P01")));
        assertEquals("internal_error", IapController.failureReason(db("42P01")));
        assertEquals("not_found", IapController.failureReason(new IapUserNotFoundException((Object) "u1", null)));
        assertEquals("unknown_product", IapController.failureReason(new IapApiException(422, "unknown_product", "x")));
        assertEquals("internal_error", IapController.failureReason(new IllegalStateException("boom")));
    }
}
