package io.github.dj258255.iapkit.pay;

/**
 * 결제 키가 승인 응답에서만 나오는 공급자(KCP tno)가 구현한다. 키트는 앱이 보낸 결제 키를 저장하기 전에 거절한다.
 * 받아 두면 남의 결제 번호를 먼저 차지해 진짜 승인이 키 중복으로 막힐 수 있다
 */
public interface ApprovalKeyed {
}
