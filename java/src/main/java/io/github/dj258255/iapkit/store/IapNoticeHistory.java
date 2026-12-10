package io.github.dj258255.iapkit.store;

import java.time.Instant;
import java.util.List;

/**
 * 보냈던 알림을 다시 내줄 수 있는 스토어(애플 Get Notification History). 알림은 빠질 수 있어서 주기적으로 받아 빈 곳을 메운다.
 * 모든 스토어가 가진 기능이 아니라서 {@link IapStore}에 넣지 않고 선택 인터페이스로 둔다(Go판 iap.NoticeHistory).
 */
public interface IapNoticeHistory {
    /** 스토어가 보낸 알림 한 건. payload는 알림 수신 경로가 받는 본문과 같은 모양이다 */
    record PastNotice(Notice notice, String payload) {}

    /** 이력 결과. skipped는 풀지 못해 건너뛴 건수 */
    record History(List<PastNotice> notices, int skipped) {}

    /** since부터 지금까지 스토어가 보낸 알림. 일부만 받고 실패하면 아무것도 주지 말고 예외를 던진다(받은 쪽만 넣으면 다음 조회의 시작 시각이 당겨진다) */
    History noticeHistory(Instant since);
}
