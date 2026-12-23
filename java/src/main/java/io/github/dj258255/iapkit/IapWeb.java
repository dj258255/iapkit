package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.pay.PaymentException;
import io.github.dj258255.iapkit.pay.PaymentNotFoundException;
import io.github.dj258255.iapkit.pay.PaymentProvider;
import io.github.dj258255.iapkit.pay.PaymentUnknownException;
import io.github.dj258255.iapkit.pay.UnsupportedMethodException;
import io.github.dj258255.iapkit.store.AppleExternal;
import io.github.dj258255.iapkit.store.GoogleExternal;
import io.github.dj258255.iapkit.store.StoreException;
import java.sql.SQLException;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Supplier;
import org.springframework.dao.DataAccessException;

/**
 * 스토어 밖 결제(spec.md 16장)의 공통 부분: 켜진 공급자, web 모듈, 웹 가격, 공급자 호출.
 * 공급자 호출은 트랜잭션 밖에서 {@link IapStoreCalls#detached}로 한다(부른 쪽이 끊겨도 끝까지 하고 결과를 적는다).
 */
class IapWeb {
    private static final org.slf4j.Logger log = org.slf4j.LoggerFactory.getLogger(IapWeb.class);
    final IapService svc;
    /** 경로 → 공급자. 비어 있으면 스토어 밖 결제 경로가 없는 것과 같다 */
    final Map<String, PaymentProvider> providers;
    private volatile boolean moduleSeen;
    /** 사람이 봐야 하는 일을 이벤트로도 알린다. 자동 설정이 채운다 */
    java.util.function.Consumer<IapAlertEvent> alerts;
    /** 일반 결제와 운영자 취소. 자동 설정이 채운다 */
    IapWebPay pay;
    /** 정기 결제(빌링키 · 공급자 갱신). 자동 설정이 채운다 */
    IapWebBilling billing;

    /** 애플 외부 구매 보고(16.20)와 구글 외부 거래 보고(16.21)의 클라이언트. 켜지 않았으면 null. 자동 설정이 채운다 */
    AppleExternal appleExternal;
    GoogleExternal googleExternal;
    /** 보고할 거래의 세금(앱의 빈). 없으면 거래 줄을 만들지 않는다 */
    IapExternalTax externalTax;
    final IapAppleReports apple = new IapAppleReports(this);
    final IapGoogleReports google = new IapGoogleReports(this);

    /** 정기 처리의 스토어 밖 결제 단계(16.9, 16.6, 16.20, 16.21): 대조, 회차 결제, 공급자 구독, 외부 구매 보고. 다룬 수를 준다 */
    int sweep(java.util.function.BooleanSupplier over) {
        int n = 0;
        try {
            n += pay.reconcile(over);
            if (active()) n += billing.sweep(over) + billing.provider.sweep(over);
        } finally {
            // 외부 구매 보고는 앞 단계가 실패해도 돈다(구글은 구매 뒤 24시간 기한). 공급자가 없어도 거래 없음 · 모르는 토큰 보고는 있다
            if ((appleExternal != null || googleExternal != null) && moduleOn()) {
                try {
                    n += apple.sweep(over);
                } catch (RuntimeException e) {
                    log.warn("iap sweep apple external report failed: {}", brief(e));
                }
                try {
                    n += google.sweep(over);
                } catch (RuntimeException e) {
                    log.warn("iap sweep google external report failed: {}", brief(e));
                }
            }
        }
        return n;
    }

    IapWeb(IapService svc, Map<String, PaymentProvider> providers) {
        this.svc = svc;
        this.providers = Collections.unmodifiableMap(new LinkedHashMap<>(providers));
    }

    /** web 모듈(019)이 깔렸는지. 깔린 것만 기억한다 */
    boolean moduleOn() {
        if (moduleSeen) return true;
        boolean on = Boolean.TRUE.equals(svc.ledger.jdbc.queryForObject("SELECT to_regclass('iap_payments') IS NOT NULL", Boolean.class));
        if (on) moduleSeen = true;
        return on;
    }

    boolean active() { return !providers.isEmpty() && moduleOn(); }

    String[] routes() { return providers.keySet().toArray(String[]::new); }

    /** 공급자 경로 목록을 IN 절에 넣는다 */
    static org.springframework.jdbc.core.namedparam.MapSqlParameterSource routesParam(String[] routes) {
        return IapLedger.p().addValue("routes", List.of(routes));
    }

    /** /iap/me의 web 칸: [{route, productId, currency, amount}]. 공급자나 모듈이 없으면 null */
    List<Map<String, Object>> webPrices() {
        if (!active()) return null;
        return svc.ledger.named.query("""
                SELECT w.route, w.product_id, w.currency, w.amount FROM iap_web_prices w
                JOIN iap_products p ON p.route=w.route AND p.product_id=w.product_id
                WHERE w.active AND p.active AND p.kind='product' AND w.route IN (:routes) ORDER BY w.route, w.product_id, w.currency""",
                routesParam(routes()), (rs, i) -> {
                    Map<String, Object> m = new LinkedHashMap<>();
                    m.put("route", rs.getString(1));
                    m.put("productId", rs.getString(2));
                    m.put("currency", rs.getString(3));
                    m.put("amount", rs.getLong(4));
                    return m;
                });
    }

    /**
     * 공급자를 한 번 부른다. 제한 시간을 넘기면 실패가 아니라 "결과 모름"이다.
     * 여기서 예외를 새로 만들어 올린다: 공급자 문구 · 응답 본문 · 결제 키가 로그와 알림 처리 기록에 남지 않게 한다.
     */
    <T> T provider(String what, Supplier<T> body) {
        try {
            return svc.calls.detached(what, body);
        } catch (PaymentException e) {
            throw new PaymentException(e.status(), e.code(), "", e.isFinal(), e.permanent());
        } catch (PaymentUnknownException e) {
            throw new PaymentUnknownException(what);
        } catch (PaymentNotFoundException e) {
            throw new PaymentNotFoundException(what);
        } catch (UnsupportedMethodException e) {
            throw e;
        } catch (StoreException e) {
            if (e.type() == StoreException.Type.UNAVAILABLE) throw new PaymentUnknownException(what + " timed out");
            throw new IllegalStateException("iap provider " + what + " failed: " + e.type());
        } catch (RuntimeException e) {
            throw new IllegalStateException("iap provider " + what + " failed: " + e.getClass().getSimpleName());
        }
    }

    /** 공급자가 이미 처리한 결과를 적는 동안 인터럽트 표시를 내렸다가 되돌린다({@link IapStoreCalls#uninterrupted}) */
    static <T> T kept(Supplier<T> record) {
        java.util.concurrent.atomic.AtomicReference<T> out = new java.util.concurrent.atomic.AtomicReference<>();
        IapStoreCalls.uninterrupted(() -> out.set(record.get()));
        return out.get();
    }

    /** 로그와 처리 기록에 남길 짧은 설명. DB 오류 문구에는 값(결제 키)이 섞일 수 있어 SQLSTATE만 적는다 */
    static String brief(Throwable e) {
        if (e instanceof DataAccessException) {
            for (Throwable c = e; c != null; c = c.getCause()) {
                if (c instanceof SQLException s) return "database error " + s.getSQLState();
            }
            return "database error";
        }
        return e.getMessage() == null ? e.getClass().getSimpleName() : e.getMessage();
    }
}
