package io.github.dj258255.iapkit;

import java.sql.ResultSet;
import java.sql.SQLException;
import java.time.Instant;

/**
 * 결제 시도 한 줄(iap_payments). user는 주인이 없으면 null, providerKey · target · subscriptionId는 없으면 "".
 * expired는 읽은 순간 DB 시계로 expires_at이 지났는지다(서버 시계와 견주지 않는다).
 */
record IapPayRow(long id, String route, String orderId, Object user, String productId, String target, int units, String env, long amount,
                 String currency, String state, String providerKey, Long purchaseId, Instant depositDue, String subscriptionId,
                 long canceled, boolean expired) {

    static String cols(String t) {
        return t + "id, " + t + "route, " + t + "order_id, " + t + "user_id, " + t + "product_id, coalesce(" + t + "target,'') AS target, "
                + t + "units, " + t + "env, " + t + "amount, " + t + "currency, " + t + "state, coalesce(" + t + "provider_key,'') AS provider_key, "
                + t + "purchase_id, " + t + "deposit_due, coalesce(" + t + "subscription_id,'') AS subscription_id, " + t + "canceled_amount, "
                + "coalesce(" + t + "expires_at <= now(), false) AS expired";
    }

    static final String COLS = cols("");

    static IapPayRow map(ResultSet rs, int i) throws SQLException {
        long purchase = rs.getLong("purchase_id");
        Long purchaseId = rs.wasNull() ? null : purchase;
        return new IapPayRow(rs.getLong("id"), rs.getString("route"), rs.getString("order_id"), rs.getObject("user_id"),
                rs.getString("product_id"), rs.getString("target"), rs.getInt("units"), rs.getString("env"), rs.getLong("amount"),
                rs.getString("currency"), rs.getString("state"), rs.getString("provider_key"), purchaseId,
                IapLedger.instant(rs, "deposit_due"), rs.getString("subscription_id"), rs.getLong("canceled_amount"), rs.getBoolean("expired"));
    }

    IapPayRow with(String newState, String key) {
        return new IapPayRow(id, route, orderId, user, productId, target, units, env, amount, currency, newState, key, purchaseId,
                depositDue, subscriptionId, canceled, expired);
    }

    IapPayRow with(Long purchase, String key) {
        return new IapPayRow(id, route, orderId, user, productId, target, units, env, amount, currency, state, key, purchase,
                depositDue, subscriptionId, canceled, expired);
    }

    @Override public String toString() { return "IapPayRow[route=" + route + " order=" + orderId + " state=" + state + "]"; }
}
