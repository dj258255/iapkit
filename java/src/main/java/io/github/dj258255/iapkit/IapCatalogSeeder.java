package io.github.dj258255.iapkit;

import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.transaction.support.TransactionTemplate;

/**
 * 목록에서 DB에 없는 줄만 넣는다(Go판 Seed). 서버를 켤 때마다 불러도 된다.
 * 이미 있는 줄은 건드리지 않고(운영자가 꺼 둔 active=false를 다시 켜지 않는다), 목록에서 뺀 상품의 줄도 지우지 않는다.
 */
public class IapCatalogSeeder {
    private final JdbcTemplate jdbc;
    private final TransactionTemplate tx;

    public IapCatalogSeeder(JdbcTemplate jdbc, TransactionTemplate tx) {
        this.jdbc = jdbc;
        this.tx = tx;
    }

    public void seed(IapCatalog c) {
        final String add = "INSERT INTO iap_products(route, product_id, kind, entitlement, units, consume) VALUES(?,?,?,?,?,?) ON CONFLICT (route, product_id) DO NOTHING";
        tx.executeWithoutResult(status -> {
            for (IapCatalog.Subscription p : c.subscriptions()) {
                try {
                    jdbc.update(add, p.route(), p.productId(), "subscription", p.entitlement(), null, false);
                } catch (RuntimeException e) {
                    throw new IllegalStateException("iap catalog " + p.route() + "/" + p.productId() + ": " + e.getMessage(), e);
                }
            }
            for (IapCatalog.OneTime p : c.oneTimes()) {
                try {
                    jdbc.update(add, p.route(), p.productId(), "product", null, p.units(), true);
                } catch (RuntimeException e) {
                    throw new IllegalStateException("iap catalog " + p.route() + "/" + p.productId() + ": " + e.getMessage(), e);
                }
            }
            for (IapCatalog.Plan p : c.plans()) {
                try {
                    jdbc.update("INSERT INTO iap_plans(route, product_id, plan_id, period) VALUES(?,?,?,?) ON CONFLICT (route, product_id, plan_id) DO NOTHING",
                            p.route(), p.productId(), p.planId() == null ? "" : p.planId(), p.period());
                } catch (RuntimeException e) {
                    throw new IllegalStateException("iap catalog plan " + p.route() + "/" + p.productId() + "/" + p.planId() + ": " + e.getMessage(), e);
                }
            }
        });
    }
}
