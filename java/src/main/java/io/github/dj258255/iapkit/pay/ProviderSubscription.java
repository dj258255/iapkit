package io.github.dj258255.iapkit.pay;

import java.time.Instant;

/** 공급자에 다시 물어 받은 구독 하나 */
public class ProviderSubscription {
    public String id = "";
    /** 구독을 연 결제창의 주문 번호 */
    public String orderId = "";
    /** 공급자 글자 그대로. 판단에 쓰지 않는다 */
    public String status = "";
    /** 공급자가 지금 이용 중으로 본다 */
    public boolean access;
    /** 갱신 결제가 실패해 공급자가 다시 시도하는 중. 키트는 유예로 다룬다 */
    public boolean retrying;
    /** 끝났다. 다시 살아나지 않는다 */
    public boolean ended;
    public Instant periodEnd;
    public boolean autoRenew;
    /** 가장 최근 청구. 결제됐으면 원장 줄 하나가 된다. 없으면 null */
    public ProviderInvoice invoice;

    public ProviderSubscription copy() {
        ProviderSubscription s = new ProviderSubscription();
        s.id = id; s.orderId = orderId; s.status = status; s.access = access; s.retrying = retrying; s.ended = ended;
        s.periodEnd = periodEnd; s.autoRenew = autoRenew; s.invoice = invoice;
        return s;
    }
}
