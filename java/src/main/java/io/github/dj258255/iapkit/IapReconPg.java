package io.github.dj258255.iapkit;

import java.time.Duration;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.util.ArrayList;
import java.util.Comparator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * PG 정산 대사(Go판 recon_pg.go). 앱의 {@link IapSettler}에서 그 달 내역을 받아 주문마다 맞추고, 스토어 대사와 같은 결과 테이블에
 * kind = "pg:경로"로 남긴다. 받은 내역은 보관하지 않는다. 맞은 결제에는 수수료·정산액·지급일을 iap_payments에 적는다.
 */
class IapReconPg {
    private static final Logger log = LoggerFactory.getLogger(IapReconPg.class);
    /** 이보다 최근의 원장 줄은 정산 내역에 아직 없을 수 있다 */
    static final Duration LAG = Duration.ofHours(72);

    private final IapBooks books;
    private final List<IapSettler> settlers;

    IapReconPg(IapBooks books, List<IapSettler> settlers) {
        this.books = books;
        this.settlers = settlers;
    }

    static String kind(String route) { return "pg:" + route; }

    /** 한 주문의 정산 내역 합 */
    private static final class Store {
        String order = "", ref = "", currency = "", netCurrency = "";
        boolean currencyMixed, dispute, hasPayment;
        long charge, cancel, fee, net, paymentFee, paymentNet; // payment*는 결제 줄만(iap_payments에 적는다)
        Instant payout;
    }

    /** 원장(iap_payments) 한 줄과 그 달의 몫 */
    private static final class Ledger {
        long amount, chargeIn, cancelIn;
        String order, key, product, currency, state;
        Long purchaseId;
        Instant lastAt = Instant.EPOCH; // 그 달 안의 마지막 일(승인·취소)
    }

    private static String first(String a, String b) { return a != null && !a.isEmpty() ? a : b != null ? b : ""; }

    Map<String, Integer> sync(String route, LocalDate p, ZoneId zone) {
        IapSettler settler = settlers.stream().filter(s -> s.route().equals(route)).findFirst()
                .orElseThrow(() -> IapService.api(422, "recon_pg_unsupported", "이 결제사는 정산 내역 API가 없어요"));
        String env = settler.env() == null || settler.env().isEmpty() ? "production" : settler.env();
        Instant from = p.atStartOfDay(zone).toInstant(), to = p.plusMonths(1).atStartOfDay(zone).toInstant(), now = books.now();
        if (!from.isBefore(now)) throw IapService.api(400, "recon_pg_future", "아직 시작하지 않은 달이에요");
        List<IapSettler.Line> lines;
        try {
            lines = settler.settlements(from, to);
        } catch (Exception e) {
            if (e instanceof InterruptedException) Thread.currentThread().interrupt();
            log.warn("iap recon pg: route={} period={} err={}", route, IapPeriods.MONTH.format(p), IapJournal.safeMessage(e));
            throw IapService.api(502, "recon_pg_unavailable", "결제사 정산 내역을 받지 못했어요. 잠시 뒤 다시 해 주세요");
        }
        Map<String, Integer> counts = books.inTx(() -> match(route, env, p, from, to, now, lines));
        log.info("iap recon pg: route={} period={} lines={} counts={}", route, IapPeriods.MONTH.format(p), lines.size(), counts);
        return counts;
    }

    private Map<String, Integer> match(String route, String env, LocalDate p, Instant from, Instant to, Instant now, List<IapSettler.Line> lines) {
        String kind = kind(route);
        IapRecon.lock(books, kind, p);
        // 결제 키만 있는 줄은 원장에서 주문 번호를 찾는다
        String[] keys = lines.stream().filter(l -> first(l.orderId(), "").isEmpty() && !first(l.providerKey(), "").isEmpty())
                .map(IapSettler.Line::providerKey).toArray(String[]::new);
        Map<String, String> orderOfKey = new java.util.HashMap<>();
        if (keys.length > 0) {
            books.sql.each("SELECT provider_key, order_id FROM iap_payments WHERE route=? AND provider_key = ANY(?)",
                    rs -> { orderOfKey.put(rs.getString(1), rs.getString(2)); }, route, keys);
        }
        Map<String, Store> store = new LinkedHashMap<>();
        for (IapSettler.Line l : lines) {
            String order = first(l.orderId(), orderOfKey.get(l.providerKey()));
            String key = !order.isEmpty() ? order : "?" + first(l.ref(), l.providerKey());
            Store st = store.computeIfAbsent(key, k -> {
                Store n = new Store();
                n.order = order;
                n.ref = first(l.ref(), l.providerKey());
                n.currency = l.currency();
                return n;
            });
            if (!l.currency().equals(st.currency)) st.currencyMixed = true;
            if (st.netCurrency.isEmpty()) st.netCurrency = first(l.netCurrency(), l.currency());
            switch (l.kind()) {
                case IapSettler.PAYMENT -> {
                    st.charge = Math.addExact(st.charge, l.amount());
                    st.paymentFee += l.fee();
                    st.paymentNet += l.net();
                    st.hasPayment = true;
                    if (l.payoutAt() != null) st.payout = l.payoutAt();
                }
                case IapSettler.CANCEL -> st.cancel = Math.addExact(st.cancel, l.amount());
                case IapSettler.DISPUTE -> st.dispute = true;
                default -> { }
            }
            st.fee = Math.addExact(st.fee, l.fee());
            st.net = Math.addExact(st.net, l.net());
        }
        // 원장: 정산 내역에 나온 주문 + 그 달에 승인됐거나 취소가 생긴 결제
        String[] orders = store.values().stream().map(s -> s.order).filter(o -> !o.isEmpty()).toArray(String[]::new);
        Map<String, Ledger> ledger = new LinkedHashMap<>();
        books.sql.each("SELECT p.order_id, coalesce(p.provider_key, ''), p.product_id, p.amount, p.currency, p.state, p.purchase_id, pu.purchased_at,"
                + " coalesce((SELECT sum(c.amount) FROM iap_payment_cancels c WHERE c.payment_id = p.id AND c.canceled_at >= ? AND c.canceled_at < ?), 0),"
                + " (SELECT max(c.canceled_at) FROM iap_payment_cancels c WHERE c.payment_id = p.id AND c.canceled_at >= ? AND c.canceled_at < ?)"
                + " FROM iap_payments p LEFT JOIN iap_purchases pu ON pu.id = p.purchase_id"
                + " WHERE p.route = ? AND p.env = ? AND (p.order_id = ANY(?) OR (pu.purchased_at >= ? AND pu.purchased_at < ?)"
                + " OR EXISTS (SELECT 1 FROM iap_payment_cancels c WHERE c.payment_id = p.id AND c.canceled_at >= ? AND c.canceled_at < ?))", rs -> {
            Ledger l = new Ledger();
            l.order = rs.getString(1);
            l.key = rs.getString(2);
            l.product = rs.getString(3);
            l.amount = rs.getLong(4);
            l.currency = rs.getString(5);
            l.state = rs.getString(6);
            long purchase = rs.getLong(7);
            l.purchaseId = rs.wasNull() ? null : purchase;
            Instant paidAt = IapSql.instant(rs, 8), lastCancel = IapSql.instant(rs, 10);
            l.cancelIn = rs.getLong(9);
            if (paidAt != null && !paidAt.isBefore(from) && paidAt.isBefore(to)) {
                l.chargeIn = l.amount;
                l.lastAt = paidAt;
            }
            if (lastCancel != null && lastCancel.isAfter(l.lastAt)) l.lastAt = lastCancel;
            ledger.put(l.order, l);
        }, from, to, from, to, route, env, orders, from, to, from, to);

        List<IapRecon.Item> items = new ArrayList<>();
        store.forEach((key, st) -> {
            long unit = IapLedgerConfig.currencyUnit(st.currency), netUnit = IapLedgerConfig.currencyUnit(st.netCurrency);
            IapRecon.Item it = new IapRecon.Item();
            it.key = key;
            it.route = route;
            it.currency = st.currency;
            it.txnId = st.ref;
            it.storeAmount = Math.multiplyExact(st.charge - st.cancel, unit);
            it.storeRefunded = st.cancel > 0;
            it.storeFee = Math.multiplyExact(st.fee, netUnit);
            it.storeNet = Math.multiplyExact(st.net, netUnit);
            it.storeNetCur = st.netCurrency;
            Ledger l = ledger.get(st.order);
            if (l == null || st.order.isEmpty()) {
                it.status = "only_store";
                items.add(it);
                return;
            }
            ledger.remove(st.order);
            it.productId = l.product;
            it.purchaseId = l.purchaseId;
            it.txnId = first(l.key, st.ref);
            it.ledgerAmount = Math.multiplyExact(l.chargeIn - l.cancelIn, IapLedgerConfig.currencyUnit(l.currency));
            it.ledgerRefunded = l.cancelIn > 0;
            if (st.currencyMixed || !st.currency.equals(l.currency)) {
                it.reasons.add("currency");
            } else {
                // period는 금액은 맞는데 승인 시각이 달 경계 너머인 것
                if (st.charge != l.chargeIn) it.reasons.add(st.charge == l.amount && l.chargeIn == 0 ? "period" : "amount");
                if (st.cancel != l.cancelIn) it.reasons.add("refund");
            }
            if (st.dispute && !l.state.equals("disputed")) it.reasons.add("dispute");
            it.judge();
            items.add(it);
        });
        for (Ledger l : ledger.values()) {
            if (l.chargeIn == 0 && l.cancelIn == 0) continue;
            IapRecon.Item it = new IapRecon.Item();
            it.key = l.order;
            it.route = route;
            it.currency = l.currency;
            it.productId = l.product;
            it.purchaseId = l.purchaseId;
            it.txnId = l.key;
            it.ledgerAmount = Math.multiplyExact(l.chargeIn - l.cancelIn, IapLedgerConfig.currencyUnit(l.currency));
            it.ledgerRefunded = l.cancelIn > 0;
            it.status = Duration.between(l.lastAt, now).compareTo(LAG) < 0 ? "pending" : "only_ledger";
            items.add(it);
        }
        items.sort(Comparator.comparing(i -> i.key));
        IapRecon.save(books, kind, p, items);
        // 맞은 결제에 수수료·정산액을 적는다(결제 줄이 이 달에 있는 것만)
        store.forEach((key, st) -> {
            if (!st.hasPayment || st.order.isEmpty()) return;
            books.sql.update("UPDATE iap_payments SET fee_amount=?, settled_amount=?, settled_currency=?, settled_at=?, updated_at=now()"
                    + " WHERE route=? AND order_id=? AND currency=?", st.paymentFee, st.paymentNet, st.netCurrency, st.payout, route, key, st.netCurrency);
        });
        return IapRecon.counts(books, kind, p);
    }
}
