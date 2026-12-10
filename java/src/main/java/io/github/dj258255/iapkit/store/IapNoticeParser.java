package io.github.dj258255.iapkit.store;

/** 알림 본문을 확인하고 푸는 스토어. 서명 확인 실패는 UNAVAILABLE이 아닌 일반 예외로, 형식 오류는 BAD_NOTICE, 다른 앱은 WRONG_APP으로 던진다. */
public interface IapNoticeParser {
    Notice parseNotice(byte[] body);
}
