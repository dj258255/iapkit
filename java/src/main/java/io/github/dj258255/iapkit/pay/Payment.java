package io.github.dj258255.iapkit.pay;

import io.github.dj258255.iapkit.store.Env;
import java.time.Instant;
import java.util.ArrayList;
import java.util.List;

/**
 * 공급자에 다시 물어 받은 결제 한 건. 앱이나 웹훅 본문이 보낸 값은 담지 않는다. 금액은 모두 그 통화의 최소 단위 정수다.
 * 시각 칸은 null이면 "없음"이다. 결제 키와 비밀 값이 들어 있어 통째로 로그에 남기지 않는다({@link #toString}은 주문 번호와 상태만 낸다).
 */
public class Payment {
    public String route = "";
    /** 공급자 결제 키(토스 paymentKey). 원장의 transaction_id가 된다 */
    public String providerKey = "";
    public String orderId = "";
    public PayState state;
    public String providerState = "";
    public String method = "";
    public long amount;
    /** 취소하고 남은 금액 */
    public long balance;
    public String currency = "";
    public String country = "";
    public Instant approvedAt;
    public Instant depositDue;
    /** 가상 계좌 입금 알림을 대조하는 값(토스 secret) */
    public String depositSecret = "";
    public List<PayCancel> cancels = new ArrayList<>();
    public String failCode = "";
    /** 결제자가 결제창에서 승인했고 우리 승인(capture)을 기다린다(state는 PENDING) */
    public boolean needsConfirm;
    /** 결제창이 공급자 구독을 만들었을 때 그 구독 ID */
    public String subscriptionId = "";
    /** 이 결제가 갚은 첫 인보이스. 원장의 transaction_id가 된다 */
    public String invoiceId = "";
    public String planId = "";
    /** 조회 응답 원본에서 결제 수단 식별자와 비밀 값을 지운 JSON. 키트는 그대로 저장한다 */
    public byte[] raw;
    /**
     * 이 결제가 실제로 시험 결제인지. 키 하나로 시험 · 실연동 결제를 모두 조회하는 공급자(PortOne)가 채운다.
     * null이면 공급자 설정({@link PaymentProvider#env})과 같다고 본다. 주문의 환경과 다르면 지급하지 않는다
     */
    public Env env;

    public long canceled() { return cancels.stream().mapToLong(PayCancel::amount).sum(); }

    public Payment copy() {
        Payment p = new Payment();
        p.route = route; p.providerKey = providerKey; p.orderId = orderId; p.state = state; p.providerState = providerState;
        p.method = method; p.amount = amount; p.balance = balance; p.currency = currency; p.country = country;
        p.approvedAt = approvedAt; p.depositDue = depositDue; p.depositSecret = depositSecret; p.cancels = new ArrayList<>(cancels);
        p.failCode = failCode; p.needsConfirm = needsConfirm; p.subscriptionId = subscriptionId; p.invoiceId = invoiceId;
        p.planId = planId; p.raw = raw == null ? null : raw.clone(); p.env = env;
        return p;
    }

    @Override public String toString() { return "Payment[route=" + route + " order=" + orderId + " state=" + state + "]"; }
}
