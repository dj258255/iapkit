package io.github.dj258255.iapkit;

import org.springframework.boot.context.properties.ConfigurationProperties;

/** application.properties의 iapkit.* 설정 */
@ConfigurationProperties(prefix = "iapkit")
public class IapProperties {
    /** 결제 기능을 켠다(경로 등록). 기본 꺼짐 */
    private boolean enabled = false;
    /** 시작할 때 마이그레이션을 돌린다 */
    private boolean migrate = true;
    /** 만들 선택 모듈(ledger, events, web). 핵심 테이블은 늘 만든다. 이미 깔린 모듈은 적지 않아도 따라간다(spec.md 6.1) */
    private java.util.List<String> modules = new java.util.ArrayList<>();
    /** 샌드박스 거래에도 지급할지(IAP_ALLOW_SANDBOX). 켜 두면 실제로 결제하지 않은 사람이 권한을 받는다 */
    private boolean allowSandbox = false;
    /** 24시간에 서버가 스토어에 요청하는 환불의 상한. 0이면 환불하지 않고 세기만 한다. 기본 20 */
    private int refundDailyCap = 20;
    /** 새 판매만 막는다(Go판 IAP_SALES_PAUSED). GET /iap/me가 sales:false를 주고 결제 의도를 409 iap_sales_paused로 거절한다. 이미 결제한 거래의 제출·알림·대조는 그대로다 */
    private boolean salesPaused = false;
    /** 1분마다 정기 대조(스토어 확인 재시도, 알림 처리, 환불 재요청)를 돌린다 */
    private boolean worker = true;
    /** 앱에 보여 줄 사업자 정보(JSON 객체: name, owner, address, phone, email, bizNo, saleNo, host). 없으면 환경 변수 IAP_SELLER_JSON. 저장소에 적지 않는다 */
    private String sellerJson;
    /** 정기 결제의 빌링키를 잠그는 키 "키ID:base64(32바이트),…"(앞이 지금 잠그는 키). 없으면 환경 변수 IAP_BILLING_KEYS. 둘 다 없으면 정기 결제가 꺼진다. 저장소에 적지 않는다 */
    private String billingKeys;
    /** 갱신일 며칠 전부터 연 구독에 갱신 예정 고지(T4)를 쓸지. 2~60, 기본 14(한국). 벗어나면 14 */
    private int renewalNoticeDays = 14;
    /** 이벤트를 밀어 줄 받는 곳(spec.md 14.7). iapkit.webhooks[0].name/url/secrets[0]. 이벤트 모듈(iapkit.modules=events)이 있어야 한다 */
    private java.util.List<IapWebhook> webhooks = new java.util.ArrayList<>();
    private final Events events = new Events();
    private final Messages messages = new Messages();
    private final Users users = new Users();
    private final Apple apple = new Apple();
    private final Toss toss = new Toss();
    private final Google google = new Google();

    public Messages getMessages() { return messages; }

    public Toss getToss() { return toss; }

    public java.util.List<IapWebhook> getWebhooks() { return webhooks; }
    public void setWebhooks(java.util.List<IapWebhook> v) { webhooks = v == null ? new java.util.ArrayList<>() : v; }
    public Events getEvents() { return events; }

    /** 권한 변경 이벤트 설정(iapkit.events.*) */
    public static class Events {
        /** 이벤트 보존 기간. 기본 30일, 1일보다 짧게 적으면 1일(Go판 Kit.EventKeep) */
        private java.time.Duration keep = java.time.Duration.ofDays(30);
        public java.time.Duration getKeep() { return keep; }
        public void setKeep(java.time.Duration v) { keep = v; }
    }

    /** 오류 문구 설정(iapkit.messages.*) */
    public static class Messages {
        /** 기본 오류 문구의 언어. ko(기본) 또는 en. 서버 하나가 한 언어를 쓴다. 앱이 IapRules 빈을 직접 만들면 Builder.locale로 정한다 */
        private String locale = "ko";
        public String getLocale() { return locale; }
        public void setLocale(String v) { locale = v; }
    }

    /** 토스페이먼츠(스토어 밖 결제). 시크릿 키가 있어야 toss 경로가 생긴다. 저장소에 적지 않는다 */
    public static class Toss {
        /** 시크릿 키(test_sk…면 샌드박스). 없으면 환경 변수 IAP_TOSS_SECRET_KEY */
        private String secretKey;
        /** 웹훅 서명 키(쉼표로 둘까지). 비면 서명을 보지 않고 조회로만 확인한다. 없으면 환경 변수 IAP_TOSS_WEBHOOK_KEYS */
        private String webhookKeys;
        /** 비면 https://api.tosspayments.com. 시험용 */
        private String baseUrl;
        public String getSecretKey() { return secretKey; }
        public void setSecretKey(String v) { secretKey = v; }
        public String getWebhookKeys() { return webhookKeys; }
        public void setWebhookKeys(String v) { webhookKeys = v; }
        public String getBaseUrl() { return baseUrl; }
        public void setBaseUrl(String v) { baseUrl = v; }
    }

    /** 애플 App Store Server API. 키·번들 ID가 모두 있어야 애플 경로가 생긴다 */
    public static class Apple {
        /** .p8 키 내용(그대로 또는 base64). 저장소에 적지 않는다 */
        private String keyP8;
        private String keyId;
        private String issuerId;
        private String bundleId;
        /** 운영 서명 확인에 필요한 앱의 Apple ID(App Store Connect). 운영 확인기에 필요 */
        private Long appAppleId;
        /** 애플 루트 인증서(.cer) 위치 목록(classpath: 또는 file:). 애플이 공개한 루트 CA를 앱이 직접 넣는다 */
        private java.util.List<String> rootCerts = new java.util.ArrayList<>();
        /** 인증서 해지 여부를 온라인으로 확인한다 */
        private boolean onlineChecks = true;
        /** 외부 구매 보고(16.20): on 또는 off. 비면 환경 변수 IAP_APPLE_EXTERNAL_REPORTS. 켜면 key-p8 · key-id · issuer-id · bundle-id가 모두 있어야 한다 */
        private String externalReports;
        public String getExternalReports() { return externalReports; }
        public void setExternalReports(String v) { externalReports = v; }
        public String getKeyP8() { return keyP8; }
        public void setKeyP8(String v) { keyP8 = v; }
        public String getKeyId() { return keyId; }
        public void setKeyId(String v) { keyId = v; }
        public String getIssuerId() { return issuerId; }
        public void setIssuerId(String v) { issuerId = v; }
        public String getBundleId() { return bundleId; }
        public void setBundleId(String v) { bundleId = v; }
        public Long getAppAppleId() { return appAppleId; }
        public void setAppAppleId(Long v) { appAppleId = v; }
        public java.util.List<String> getRootCerts() { return rootCerts; }
        public void setRootCerts(java.util.List<String> v) { rootCerts = v; }
        public boolean isOnlineChecks() { return onlineChecks; }
        public void setOnlineChecks(boolean v) { onlineChecks = v; }
    }

    /** 구글 Play Developer API와 알림(Pub/Sub 푸시) 인증 */
    public static class Google {
        /** 서비스 계정 키 JSON(그대로 또는 base64) */
        private String keyJson;
        /** 패키지 이름 */
        private String packageName;
        /** Pub/Sub 푸시 OIDC 토큰의 audience와 서비스 계정 이메일. 둘 다 있어야 구글 알림 경로가 열린다 */
        private String pushAudience;
        private String pushEmail;
        /** 외부 거래 보고(16.21): on 또는 off. 비면 환경 변수 IAP_GOOGLE_EXTERNAL_REPORTS. 켜면 key-json · package-name이 있어야 한다 */
        private String externalReports;
        public String getExternalReports() { return externalReports; }
        public void setExternalReports(String v) { externalReports = v; }
        public String getKeyJson() { return keyJson; }
        public void setKeyJson(String v) { keyJson = v; }
        public String getPackageName() { return packageName; }
        public void setPackageName(String v) { packageName = v; }
        public String getPushAudience() { return pushAudience; }
        public void setPushAudience(String v) { pushAudience = v; }
        public String getPushEmail() { return pushEmail; }
        public void setPushEmail(String v) { pushEmail = v; }
    }

    public static class Users {
        /** 사용자 테이블. 스키마를 붙일 수 있다 */
        private String table = "users";
        /** 사용자 테이블의 키 칸 */
        private String id = "id";
        /** 키 칸의 타입: BIGINT(기본) 또는 UUID(대소문자 무관). 키트 테이블의 user_id 칸이 이 타입으로 만들어진다. 이미 만든 테이블의 타입은 바뀌지 않는다 */
        private String idType = "BIGINT";

        public String getTable() { return table; }
        public void setTable(String table) { this.table = table; }
        public String getId() { return id; }
        public void setId(String id) { this.id = id; }
        public String getIdType() { return idType; }
        public void setIdType(String idType) { this.idType = idType; }
    }

    public boolean isEnabled() { return enabled; }
    public void setEnabled(boolean enabled) { this.enabled = enabled; }
    public java.util.List<String> getModules() { return modules; }
    public void setModules(java.util.List<String> modules) { this.modules = modules; }
    public boolean isMigrate() { return migrate; }
    public void setMigrate(boolean migrate) { this.migrate = migrate; }
    public boolean isAllowSandbox() { return allowSandbox; }
    public void setAllowSandbox(boolean allowSandbox) { this.allowSandbox = allowSandbox; }
    public boolean isSalesPaused() { return salesPaused; }
    public void setSalesPaused(boolean salesPaused) { this.salesPaused = salesPaused; }
    public int getRefundDailyCap() { return refundDailyCap; }
    public void setRefundDailyCap(int refundDailyCap) { this.refundDailyCap = refundDailyCap; }
    public boolean isWorker() { return worker; }
    public void setWorker(boolean worker) { this.worker = worker; }
    public String getBillingKeys() { return billingKeys; }
    public void setBillingKeys(String v) { billingKeys = v; }
    public String getSellerJson() { return sellerJson; }
    public void setSellerJson(String sellerJson) { this.sellerJson = sellerJson; }
    public int getRenewalNoticeDays() { return renewalNoticeDays; }
    public void setRenewalNoticeDays(int v) { this.renewalNoticeDays = v; }
    public Apple getApple() { return apple; }
    public Google getGoogle() { return google; }
    public Users getUsers() { return users; }
}
