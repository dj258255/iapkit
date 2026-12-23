package io.github.dj258255.iapkit;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.fail;

import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.test.annotation.DirtiesContext;
import org.springframework.test.context.TestPropertySource;

/** 새 알림이 오면 1분 주기를 기다리지 않고 처리한다(Go판 iapWakeUp). 정기 작업을 켠 컨텍스트라 끝나면 닫는다 */
@TestPropertySource(properties = "iapkit.worker=true")
@DirtiesContext
class WakeTest extends IapTestBase {
    @Test
    void newNotificationWakesWorker() throws Exception {
        Thread.sleep(2000); // 켜자마자 도는 첫 바퀴가 끝난 뒤에 알림을 보낸다
        long end = System.nanoTime() + 20_000_000_000L;
        for (int i = 0; ; i++) {
            // 다른 시험(또는 같은 DB의 다른 서버)이 대조 잠금을 쥐고 있으면 그 바퀴는 건너뛰므로 새 알림을 다시 보낸다
            String id = "wake-" + i;
            var res = call("POST", "/iap/notifications/apple", null,
                    Map.of("id", id, "type", "DID_RENEW", "targetKind", "product", "targetId", "wake-none-" + i));
            assertEquals(200, res.status());
            for (int k = 0; k < 20; k++) {
                if (count("SELECT count(*) FROM iap_notifications WHERE notification_id=? AND result='processed'", id) == 1) return;
                Thread.sleep(100);
            }
            if (System.nanoTime() > end) fail("알림이 20초 안에 처리되지 않음");
        }
    }
}
