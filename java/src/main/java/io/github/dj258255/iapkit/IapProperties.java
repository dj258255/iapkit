package io.github.dj258255.iapkit;

import org.springframework.boot.context.properties.ConfigurationProperties;

/** application.properties의 iapkit.* 설정 */
@ConfigurationProperties(prefix = "iapkit")
public class IapProperties {
    /** 결제 기능을 켠다(경로 등록). 기본 꺼짐 */
    private boolean enabled = false;
    /** 시작할 때 마이그레이션을 돌린다 */
    private boolean migrate = true;
    /** 샌드박스 거래에도 지급할지(IAP_ALLOW_SANDBOX). 켜 두면 실제로 결제하지 않은 사람이 권한을 받는다 */
    private boolean allowSandbox = false;
    /** 24시간에 서버가 스토어에 요청하는 환불의 상한. 0이면 환불하지 않고 세기만 한다. 기본 20 */
    private int refundDailyCap = 20;
    /** 1분마다 정기 대조(스토어 확인 재시도, 알림 처리, 환불 재요청)를 돌린다 */
    private boolean worker = true;
    private final Users users = new Users();

    public static class Users {
        /** 사용자 테이블. 스키마를 붙일 수 있다 */
        private String table = "users";
        /** 사용자 테이블의 BIGINT 키 칸 */
        private String id = "id";

        public String getTable() { return table; }
        public void setTable(String table) { this.table = table; }
        public String getId() { return id; }
        public void setId(String id) { this.id = id; }
    }

    public boolean isEnabled() { return enabled; }
    public void setEnabled(boolean enabled) { this.enabled = enabled; }
    public boolean isMigrate() { return migrate; }
    public void setMigrate(boolean migrate) { this.migrate = migrate; }
    public boolean isAllowSandbox() { return allowSandbox; }
    public void setAllowSandbox(boolean allowSandbox) { this.allowSandbox = allowSandbox; }
    public int getRefundDailyCap() { return refundDailyCap; }
    public void setRefundDailyCap(int refundDailyCap) { this.refundDailyCap = refundDailyCap; }
    public boolean isWorker() { return worker; }
    public void setWorker(boolean worker) { this.worker = worker; }
    public Users getUsers() { return users; }
}
