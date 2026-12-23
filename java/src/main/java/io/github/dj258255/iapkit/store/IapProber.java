package io.github.dj258255.iapkit.store;

/**
 * 알림 연결 시험을 할 수 있는 스토어(Go판 iap.Prober, 지금은 애플). 스토어에 "연결 확인용 알림을 보내 달라"고 하고, 전달됐는지 되묻는다.
 * 받은 알림 기록만 보면 "알림이 끊겼다"와 "일이 없었다"가 똑같아서 필요하다.
 */
public interface IapProber {
    /** 테스트 알림을 요청하고 결과를 물을 표를 돌려준다. 아직 시험할 수 없으면(출시 전) {@link NotReadyException} */
    String probe();

    ProbeResult probeResult(String token);

    /** result: 스토어가 준 결과 값, ok: 우리 서버가 받았는지, sent: 보내 본 적이 있는지 */
    record ProbeResult(String result, boolean ok, boolean sent) {
        /** 아직 보내 보지 않았다 */
        public static final ProbeResult NONE = new ProbeResult("", false, false);
    }

    /** 아직 시험할 수 없는 상태. 문제로 적지 않는다 */
    class NotReadyException extends RuntimeException {
        public NotReadyException(String message, Throwable cause) { super(message, cause); }
    }
}
