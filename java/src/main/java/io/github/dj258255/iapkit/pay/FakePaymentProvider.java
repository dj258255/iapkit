package io.github.dj258255.iapkit.pay;

import io.github.dj258255.iapkit.store.Env;
import java.io.IOException;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.springframework.http.HttpHeaders;

/**
 * 시험용 결제 공급자(Go판 iap.FakePG). 결제창에서 결제를 마친 것은 {@link #authorize}로 만든다.
 * 승인 · 취소는 멱등 키마다 첫 결과를 기억한다(토스와 같다).
 */
public class FakePaymentProvider implements PaymentProvider, Preparer, OrderLookup {
    final String route;
    public volatile Env env = Env.PRODUCTION;
    final Map<String, Payment> pays = new HashMap<>();
    final Map<String, Payment> idem = new HashMap<>();
    int seq;
    private final Map<String, Integer> calls = new HashMap<>();
    private final List<RuntimeException> nextConfirm = new ArrayList<>();
    private final List<RuntimeException> nextCancel = new ArrayList<>();
    /** true면 승인은 하되 결과를 모른다고 답한다(응답을 잃은 경우) */
    public volatile boolean confirmLost;
    public volatile boolean cancelLost;
    /** true면 prepare가 결제 키를 미리 만든다(Stripe · PayPal처럼). 결제를 마치면 {@link #payPrepared} */
    public volatile boolean keyAtPrepare;
    /** true면 결제창에서는 승인만 되고 돈은 confirm에서 나간다(PayPal) */
    public volatile boolean captureByUs;
    public final List<CheckoutRequest> prepared = new ArrayList<>();
    /** 있으면 prepare가 그만큼 긴 세션 기한을 준다 */
    public volatile Duration sessionTtl;
    /** 다른 번호 → 결제 키. get이 다른 번호로도 찾는다 */
    public final Map<String, String> alias = new HashMap<>();
    /** 다음 조회가 던질 오류. 한 번 지우지 않고 계속 쓴다 */
    public volatile RuntimeException getError;
    /** confirm이 답하기 전에 쉬는 시간 */
    public volatile Duration delay = Duration.ZERO;

    public FakePaymentProvider(String route) { this.route = route; }

    @Override public String route() { return route; }

    @Override public Env env() { return env; }

    /** 시험 사이에 결제 장부와 주입한 동작을 비운다 */
    public synchronized void reset() {
        pays.clear();
        idem.clear();
        calls.clear();
        nextConfirm.clear();
        nextCancel.clear();
        prepared.clear();
        alias.clear();
        confirmLost = false;
        cancelLost = false;
        keyAtPrepare = false;
        captureByUs = false;
        sessionTtl = null;
        getError = null;
        delay = Duration.ZERO;
        env = Env.PRODUCTION;
    }

    synchronized void count(String method) { calls.merge(method, 1, Integer::sum); }

    public synchronized int calls(String method) { return calls.getOrDefault(method, 0); }

    @Override public synchronized Checkout prepare(CheckoutRequest r) {
        count("prepare");
        if (!r.method().isEmpty() && !r.method().equals(CheckoutRequest.CARD)) throw new UnsupportedMethodException();
        prepared.add(r);
        Map<String, String> params = r.method().isEmpty() ? null : Map.of("method", r.method());
        if (!keyAtPrepare) return new Checkout("", "", params, null);
        String key = "fps_" + r.orderId();
        pays.put(key, make(key, r.orderId(), "CREATED", r.amount(), r.currency()));
        return new Checkout(key, "https://pg.example/checkout/" + key, params, sessionTtl == null ? null : Instant.now().plus(sessionTtl));
    }

    private Payment make(String key, String orderId, String providerState, long amount, String currency) {
        Payment p = new Payment();
        p.route = route; p.providerKey = key; p.orderId = orderId; p.state = PayState.PENDING; p.providerState = providerState;
        p.amount = amount; p.balance = amount; p.currency = currency; p.method = "카드";
        return p;
    }

    /** prepare로 만든 결제를 사용자가 결제창에서 마친 것으로 만든다 */
    public synchronized String payPrepared(String orderId) {
        String key = "fps_" + orderId;
        Payment p = pays.get(key);
        if (p != null) {
            if (captureByUs) {
                p.providerState = "APPROVED";
                p.needsConfirm = true;
            } else {
                p.state = PayState.PAID;
                p.providerState = "COMPLETE";
                p.approvedAt = Instant.now();
            }
        }
        return key;
    }

    /** 사용자가 결제창에서 결제를 마쳐 승인을 기다리는 결제를 만들고 결제 키를 준다 */
    public synchronized String authorize(String orderId, long amount, String currency) {
        String key = "fpk_" + orderId + "_" + (++seq);
        pays.put(key, make(key, orderId, "IN_PROGRESS", amount, currency));
        return key;
    }

    /** 공급자 쪽에서 상태가 바뀐 것을 흉내 낸다(입금, 공급자 화면에서 취소 등) */
    public synchronized void setState(String key, PayState st) {
        Payment p = pays.get(key);
        if (p == null) return;
        p.state = st;
        p.providerState = st.value();
        if (st == PayState.PAID && p.approvedAt == null) p.approvedAt = Instant.now();
    }

    /** 다음 승인이 가상 계좌 발급(입금 대기)으로 끝나게 한다 */
    public synchronized void asVirtualAccount(String key, String secret, Instant due) {
        Payment p = pays.get(key);
        if (p == null) return;
        p.method = "가상계좌";
        p.depositSecret = secret;
        p.depositDue = due;
    }

    /** 시험이 공급자 쪽 값을 직접 바꾼다 */
    public synchronized void edit(String key, java.util.function.Consumer<Payment> change) { change.accept(pays.get(key)); }

    /** 다음 confirm 하나가 e를 던진다(승인하지 않는다) */
    public synchronized void failNextConfirm(RuntimeException e) { nextConfirm.add(e); }

    public synchronized void failNextCancel(RuntimeException e) { nextCancel.add(e); }

    @Override public Payment confirm(ConfirmRequest r) {
        pause();
        synchronized (this) {
            count("confirm");
            if (!nextConfirm.isEmpty()) throw nextConfirm.remove(0);
            Payment prev = idem.get(r.idempotencyKey());
            if (prev != null) return prev.copy();
            Payment p = pays.get(r.providerKey());
            if (p == null || !p.orderId.equals(r.orderId())) throw PaymentException.rejected(404, "NOT_FOUND_PAYMENT");
            if (p.amount != r.amount() || !p.currency.equals(r.currency())) throw PaymentException.rejected(400, "INVALID_REQUEST");
            if (p.state == PayState.PENDING && !p.providerState.equals("CREATED")) {
                p.needsConfirm = false;
                if (p.method.equals("가상계좌")) {
                    p.state = PayState.WAITING_DEPOSIT;
                    p.providerState = "WAITING_FOR_DEPOSIT";
                } else {
                    p.state = PayState.PAID;
                    p.providerState = "DONE";
                    p.approvedAt = Instant.now();
                }
            }
            Payment out = p.copy();
            if (!r.idempotencyKey().isEmpty() && !p.providerState.equals("CREATED")) idem.put(r.idempotencyKey(), out.copy());
            if (confirmLost) throw new PaymentUnknownException("fake response lost");
            return out;
        }
    }

    private void pause() {
        if (delay.isZero()) return;
        try {
            Thread.sleep(delay.toMillis());
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    @Override public synchronized Payment get(String key) {
        count("get");
        if (getError != null) throw getError;
        Payment p = pays.get(alias.getOrDefault(key, key));
        if (p == null) throw new PaymentNotFoundException("fake");
        return p.copy();
    }

    @Override public synchronized Payment getByOrder(String orderId) {
        count("getByOrder");
        if (getError != null) throw getError;
        return pays.values().stream().filter(p -> p.orderId.equals(orderId)).findFirst().map(Payment::copy)
                .orElseThrow(() -> new PaymentNotFoundException("fake order " + orderId));
    }

    @Override public synchronized Payment cancel(CancelRequest r) {
        count("cancel");
        if (r.amount() < 0) throw new IllegalArgumentException("iap: negative cancel amount");
        if (!nextCancel.isEmpty()) throw nextCancel.remove(0);
        Payment prev = idem.get(r.idempotencyKey());
        if (prev != null) return prev.copy();
        Payment p = pays.get(r.providerKey());
        if (p == null) throw new PaymentNotFoundException("fake");
        if (p.state != PayState.PAID && p.state != PayState.PARTIAL_CANCELED) throw PaymentException.rejected(403, "NOT_CANCELABLE_PAYMENT");
        long amount = r.amount() == 0 ? p.balance : r.amount();
        if (amount > p.balance) throw PaymentException.rejected(403, "NOT_CANCELABLE_AMOUNT");
        p.balance -= amount;
        p.cancels.add(new PayCancel("ftk_" + (p.cancels.size() + 1), amount, r.reason(), Instant.now()));
        p.state = p.balance == 0 ? PayState.CANCELED : PayState.PARTIAL_CANCELED;
        p.providerState = p.balance == 0 ? "CANCELED" : "PARTIAL_CANCELED";
        Payment out = p.copy();
        if (!r.idempotencyKey().isEmpty()) idem.put(r.idempotencyKey(), out.copy());
        if (cancelLost) throw new PaymentUnknownException("fake response lost");
        return out;
    }

    /** 가짜 알림 본문은 {"paymentKey": …}, {"orderId": …, "secret": …}(입금), {"subscription": …} */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) {
        com.fasterxml.jackson.databind.JsonNode m;
        try {
            m = new com.fasterxml.jackson.databind.ObjectMapper().readTree(body);
        } catch (IOException e) {
            throw new BadWebhookException();
        }
        if (m == null || (m.path("paymentKey").asText("").isEmpty() && m.path("orderId").asText("").isEmpty() && m.path("subscription").asText("").isEmpty())) {
            throw new BadWebhookException();
        }
        String id = m.path("id").asText("");
        return new PaymentHint(m.path("paymentKey").asText(""), m.path("orderId").asText(""),
                id.isEmpty() ? new String(body, java.nio.charset.StandardCharsets.UTF_8) : id, "fake", m.path("secret").asText(""),
                m.path("subscription").asText(""));
    }
}
