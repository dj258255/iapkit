package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgSupport.orEmpty;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.store.Env;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.PrivateKey;
import java.security.Signature;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.LocalDateTime;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.time.format.DateTimeParseException;
import java.time.format.ResolverStyle;
import java.util.ArrayList;
import java.util.Base64;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.function.Function;
import org.springframework.http.HttpHeaders;

/**
 * NHN KCP 표준결제(REST) 서버 승인 모델(Go판 iap/kcp.go).
 * <ul>
 *   <li>결제창이 인증을 마치면 res_cd·enc_data·enc_info·tran_cd가 온다. 앱은 enc_data·enc_info·tran_cd·pay_type을 params로 넘기고
 *       서버가 POST /gw/enc/v1/payment로 승인한다. 결제 키(tno)는 승인 응답에 처음 나오므로 providerKey는 빈 값이다</li>
 *   <li>모든 서버 호출에 서비스 인증서(kcp_cert_info)를 싣는다. 취소는 site_cd^tno^mod_type을 개인키로 SHA256withRSA 서명해 보낸다</li>
 *   <li>성공은 res_cd "0000"이다</li>
 *   <li>거래 조회 API가 없다. {@link #get}은 결과 모름이고 주문 번호 조회도 없다</li>
 *   <li>취소·부분 취소에 멱등 키가 없다. 부분 취소의 남은 금액(rem_mny)은 {@link CancelRequest#payment}에서 구한다</li>
 *   <li>웹훅은 가상계좌·에스크로 전용이고 서명이 없어 쓰지 않는다</li>
 *   <li>원화만 받는다</li>
 * </ul>
 * 인증서, 개인키, 결제 키(tno), 응답 본문은 예외 문구에 싣지 않는다.
 */
public class KcpPaymentProvider implements PaymentProvider, Preparer, WebhookAcker, ApprovalKeyed {
    public static final String ROUTE = "kcp";

    /**
     * @param siteCode      사이트 코드(테스트 T0000)
     * @param certPem       서비스 인증서 파일(…_CERT.pem) 본문
     * @param privateKeyPem 개인키 파일(…_PRIKEY.pem) 본문. 취소 서명에만 쓴다
     * @param returnUrl     결제창 인증 결과가 돌아올 https 주소(모바일 Ret_URL)
     * @param mobile        true면 prepare가 거래등록을 불러 approval_key·PayUrl을 준다
     * @param baseUrl       비면 sandbox면 https://stg-spl.kcp.co.kr, 아니면 https://spl.kcp.co.kr
     * @param registerUrl   거래등록. 비면 sandbox면 https://testsmpay.kcp.co.kr, 아니면 https://smpay.kcp.co.kr
     */
    public record Config(String siteCode, String certPem, String privateKeyPem, String privateKeyPassword, boolean sandbox, String returnUrl,
                         boolean mobile, String baseUrl, String registerUrl) {
        public Config {
            siteCode = orEmpty(siteCode).strip();
            certPem = orEmpty(certPem).strip();
            privateKeyPem = orEmpty(privateKeyPem);
            privateKeyPassword = orEmpty(privateKeyPassword);
            returnUrl = orEmpty(returnUrl);
            baseUrl = PgSupport.base(orEmpty(baseUrl), sandbox ? "https://stg-spl.kcp.co.kr" : "https://spl.kcp.co.kr");
            registerUrl = PgSupport.base(orEmpty(registerUrl), sandbox ? "https://testsmpay.kcp.co.kr" : "https://smpay.kcp.co.kr");
        }

        @Override public String toString() { return "Config[sandbox=" + sandbox + " mobile=" + mobile + "]"; }
    }

    /** 결제창에 열 수단: PC pay_method 12바이트, 모바일 pay_method 4글자, 승인 pay_type */
    private record Method(String pc, String mobile, String payType) {}

    private static final Map<String, Method> METHODS = Map.of(
            CheckoutRequest.CARD, new Method("100000000000", "CARD", "PACA"),
            CheckoutRequest.TRANSFER, new Method("010000000000", "BANK", "PABK"),
            CheckoutRequest.MOBILE, new Method("000010000000", "MOBX", "PAMC"));
    private static final Set<String> PAY_TYPES = Set.of("PACA", "PABK", "PAMC", "PAPT", "PATK");
    private static final Set<String> SECRET_KEYS = Set.of("card_no", "mobile_no", "cash_authno", "cash_no", "account", "bank_code", "app_no",
            "pnt_app_no", "tk_app_no", "app_cash_receipt_no");
    private static final ZoneOffset KST = ZoneOffset.ofHours(9);
    private static final DateTimeFormatter TIME = DateTimeFormatter.ofPattern("uuuuMMddHHmmss", Locale.ROOT).withResolverStyle(ResolverStyle.STRICT);

    private final Config config;
    private final PrivateKey key;
    private final Clock clock;
    private final Duration timeout;
    private final HttpClient http = PgSupport.client();

    public KcpPaymentProvider(Config config) { this(config, Clock.systemUTC()); }

    public KcpPaymentProvider(Config config, Clock clock) { this(config, clock, PgSupport.TIMEOUT); }

    /** 개인키를 읽어 둔다. 사이트 코드·인증서·개인키가 틀리면 {@link IllegalArgumentException}이다(켤 때 알아야 한다) */
    KcpPaymentProvider(Config config, Clock clock, Duration timeout) {
        if (config.siteCode().isEmpty() || config.certPem().isEmpty()) throw new IllegalArgumentException("iap: kcp needs siteCode and certPem");
        KcpKeys.Pem cert = KcpKeys.pem(config.certPem());
        if (cert == null || !cert.type().equals("CERTIFICATE")) throw new IllegalArgumentException("iap: kcp certPem is not a PEM certificate");
        this.key = KcpKeys.privateKey(config.privateKeyPem(), config.privateKeyPassword());
        this.config = config;
        this.clock = clock;
        this.timeout = timeout;
    }

    /**
     * IAP_KCP_* 값으로 만든다. IAP_KCP_SITE_CODE가 없으면 null이다. 값이 틀리면 {@link IllegalArgumentException}이다.
     * 인증서·개인키 본문은 줄바꿈 대신 글자 그대로의 \n으로 적어도 된다(환경 변수 한 줄)
     */
    public static KcpPaymentProvider fromEnv(Function<String, String> env) {
        Config c = configFromEnv(env);
        return c == null ? null : new KcpPaymentProvider(c);
    }

    static Config configFromEnv(Function<String, String> env) {
        Function<String, String> get = k -> orEmpty(env.apply(k)).strip();
        String site = get.apply("IAP_KCP_SITE_CODE");
        if (site.isEmpty()) return null;
        return new Config(site, get.apply("IAP_KCP_CERT").replace("\\n", "\n"), get.apply("IAP_KCP_PRIVATE_KEY").replace("\\n", "\n"),
                get.apply("IAP_KCP_PRIVATE_KEY_PASSWORD"), get.apply("IAP_KCP_SANDBOX").equals("true"), get.apply("IAP_KCP_RETURN_URL"),
                get.apply("IAP_KCP_MOBILE").equals("true"), "", "");
    }

    @Override public String route() { return ROUTE; }

    @Override public Env env() { return config.sandbox() ? Env.SANDBOX : Env.PRODUCTION; }

    /** KCP가 요구하는 답(result=0000이 아니면 10번까지 다시 보낸다) */
    @Override public Ack webhookAck() { return new Ack("text/plain;charset=utf-8", "result=0000"); }

    /** 결제창에 넘길 값을 준다. mobile 설정이면 거래등록을 불러 approval_key·PayUrl도 준다 */
    @Override public Checkout prepare(CheckoutRequest r) {
        if (!r.currency().equalsIgnoreCase("KRW")) throw new IllegalArgumentException("iap: kcp takes KRW only");
        Method m = METHODS.get(r.method().isEmpty() ? CheckoutRequest.CARD : r.method());
        if (m == null) throw new UnsupportedMethodException();
        String amount = Long.toString(r.amount());
        Map<String, String> params = new LinkedHashMap<>();
        params.put("site_cd", config.siteCode());
        params.put("ordr_idxx", r.orderId());
        params.put("good_mny", amount);
        params.put("good_name", r.orderName());
        params.put("currency", "410");
        params.put("pay_method", m.pc());
        params.put("pay_type", m.payType());
        if (!config.returnUrl().isEmpty()) params.put("Ret_URL", config.returnUrl());
        if (!config.mobile()) return new Checkout("", "", params, null);
        params.put("pay_method", m.mobile());
        Map<String, String> body = new LinkedHashMap<>();
        body.put("site_cd", config.siteCode());
        body.put("ordr_idxx", r.orderId());
        body.put("good_mny", amount);
        body.put("good_name", r.orderName());
        body.put("pay_method", m.mobile());
        body.put("Ret_URL", config.returnUrl());
        Reply reg = post(config.registerUrl(), "/trade/register.do", body, "Code", "Message", "approvalKey", "PayUrl");
        if (!reg.get("Code").equals("0000") || reg.get("approvalKey").isEmpty() || reg.get("PayUrl").isEmpty()) {
            throw new PaymentUnknownException("kcp register " + PgSupport.code(reg.get("Code")));
        }
        params.put("approval_key", reg.get("approvalKey"));
        params.put("PayUrl", reg.get("PayUrl"));
        return new Checkout("", "", params, null);
    }

    /**
     * 인증 결과(enc_data·enc_info·tran_cd)로 승인한다. 승인 응답에서 tno가 나온다.
     * params에 enc_data가 없으면(대조가 다시 부름) 조회할 방법이 없어 결과 모름이다
     */
    @Override public Payment confirm(ConfirmRequest r) {
        Map<String, String> params = r.params() == null ? Map.of() : r.params();
        String encData = params.getOrDefault("enc_data", ""), encInfo = params.getOrDefault("enc_info", ""), tran = params.getOrDefault("tran_cd", "");
        if (!r.providerKey().isEmpty()) {
            // 거래번호(tno)는 승인 응답으로만 안다. 앱이 보낸 번호와 인증 데이터를 같이 받으면 남의 결제 번호로 묶일 수 있어 받지 않는다
            if (!encData.isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
            return get(r.providerKey());
        }
        if (encData.isEmpty()) throw new PaymentUnknownException("kcp has no inquiry API; order " + r.orderId());
        String auth = params.getOrDefault("res_cd", "");
        if (!auth.isEmpty() && !auth.equals("0000")) throw PaymentException.rejected(400, PgSupport.code("AUTH_" + auth));
        String payType = params.getOrDefault("pay_type", "");
        if (encInfo.isEmpty() || tran.isEmpty() || r.orderId().isEmpty() || !PAY_TYPES.contains(payType)) {
            throw PaymentException.rejected(400, "INVALID_REQUEST");
        }
        // ordr_mony·pay_type·ordr_no를 같이 보내면 KCP가 결제창에 넘긴 값과 맞춰 본다(금액 변조 S006, 수단·주문 8350)
        Map<String, String> body = new LinkedHashMap<>();
        body.put("site_cd", config.siteCode());
        body.put("kcp_cert_info", config.certPem());
        body.put("enc_data", encData);
        body.put("enc_info", encInfo);
        body.put("tran_cd", tran);
        body.put("ordr_mony", Long.toString(r.amount()));
        body.put("pay_type", payType);
        body.put("ordr_no", r.orderId());
        body.put("ordr_idxx", r.orderId());
        Reply res = post(config.baseUrl(), "/gw/enc/v1/payment", body, "res_cd", "res_msg", "tno", "amount", "pay_method", "app_time");
        if (!res.get("res_cd").equals("0000")) throw PaymentException.rejected(200, PgSupport.code(res.get("res_cd")));
        String tno = res.get("tno");
        if (tno.isEmpty()) throw new PaymentUnknownException("kcp approval without tno");
        long paid;
        try {
            paid = Currencies.minorFrom(res.get("amount"), "KRW");
        } catch (IllegalArgumentException e) {
            throw new PaymentUnknownException("kcp approval amount");
        }
        if (paid != r.amount()) {
            // 승인됐는데 금액이 다르다. 돈이 나갔으니 되돌리고 거절로 닫는다
            try {
                cancelCall(tno, "STSC", 0, 0, "금액 불일치 자동 취소");
            } catch (RuntimeException ignored) {
                // 되돌리지 못했다. 거절로 닫으면 받은 돈이 묻힌다. 결과 모름으로 두면 기한 뒤 키트가 운영자에게 경보한다
                throw new PaymentUnknownException("kcp approved a different amount and the cancel failed");
            }
            throw PaymentException.rejected(200, "AMOUNT_MISMATCH");
        }
        Payment p = new Payment();
        p.route = ROUTE;
        p.providerKey = tno;
        p.orderId = r.orderId();
        p.state = PayState.PAID;
        p.providerState = res.get("res_cd");
        p.method = res.get("pay_method");
        p.amount = paid;
        p.balance = paid;
        p.currency = "KRW";
        p.approvedAt = time(res.get("app_time"));
        p.raw = PgSupport.scrub(res.raw(), SECRET_KEYS);
        return p;
    }

    /** KCP 시각 "20260101235959"(KST). 없거나 틀리면 null */
    private static Instant time(String s) {
        if (s.length() != 14) return null;
        try {
            return LocalDateTime.parse(s, TIME).toInstant(KST);
        } catch (DateTimeParseException e) {
            return null;
        }
    }

    /** 항상 결과 모름이다: KCP 문서에 거래 조회 API가 없다 */
    @Override public Payment get(String providerKey) { throw new PaymentUnknownException("kcp has no inquiry API"); }

    /**
     * 전액(STSC) 또는 일부(STPC)를 취소한다. 남은 금액은 payment의 승인 금액에서 이미 반영된 취소를 뺀 값이다.
     * 응답은 그 위에 이번 취소를 얹은 결제다
     */
    @Override public Payment cancel(CancelRequest r) {
        if (r.amount() < 0 || r.providerKey().isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Payment base = r.payment();
        // 전액 취소도 승인 금액이 있어야 한다. 없으면 얼마를 돌려줬는지 0으로 적힌다
        if (base == null || base.amount <= 0) throw PaymentException.rejected(400, "INVALID_REQUEST");
        long balance = base.amount - base.canceled();
        if (balance <= 0 || r.amount() > balance) throw PaymentException.rejected(400, "INVALID_REQUEST");
        boolean partial = r.amount() > 0 && r.amount() < balance;
        String modType = partial ? "STPC" : "STSC";
        String reason = r.reason() == null || r.reason().isEmpty() ? "취소" : r.reason();
        if (reason.codePointCount(0, reason.length()) > 80) reason = reason.substring(0, reason.offsetByCodePoints(0, 80));
        Reply res = cancelCall(r.providerKey(), modType, r.amount(), balance, reason);
        Payment out = base.copy();
        out.route = ROUTE;
        out.providerKey = r.providerKey();
        out.currency = "KRW";
        Instant at = time(res.get("canc_time"));
        if (at == null) at = clock.instant();
        PayCancel cancel;
        if (partial) {
            String id = res.get("mod_pcan_seq_no");
            cancel = new PayCancel(id.isEmpty() ? r.providerKey() + ":" + res.get("canc_time") : id, r.amount(), reason, at);
            out.state = PayState.PARTIAL_CANCELED;
        } else {
            cancel = new PayCancel(r.providerKey() + ":STSC", balance, reason, at);
            out.state = PayState.CANCELED;
        }
        out.providerState = modType;
        List<PayCancel> cancels = new ArrayList<>(base.cancels);
        cancels.add(cancel);
        out.cancels = cancels;
        out.balance = out.amount - out.canceled();
        return out;
    }

    /** site_cd^tno^mod_type을 개인키로 SHA256withRSA(PKCS#1 v1.5) 서명해 Base64로 준다 */
    String signData(String tno, String modType) {
        try {
            Signature s = Signature.getInstance("SHA256withRSA");
            s.initSign(key);
            s.update((config.siteCode() + "^" + tno + "^" + modType).getBytes(StandardCharsets.UTF_8));
            return Base64.getEncoder().encodeToString(s.sign());
        } catch (GeneralSecurityException e) {
            throw new IllegalStateException("iap: kcp signature failed");
        }
    }

    private Reply cancelCall(String tno, String modType, long mod, long remaining, String reason) {
        Map<String, String> body = new LinkedHashMap<>();
        body.put("site_cd", config.siteCode());
        body.put("tno", tno);
        body.put("kcp_cert_info", config.certPem());
        body.put("kcp_sign_data", signData(tno, modType));
        body.put("mod_type", modType);
        body.put("mod_desc", reason);
        body.put("mod_ip", "0.0.0.1");
        if (modType.equals("STPC")) {
            body.put("mod_mny", Long.toString(mod));
            body.put("rem_mny", Long.toString(remaining));
        }
        Reply res = post(config.baseUrl(), "/gw/mod/v1/cancel", body, "res_cd", "res_msg", "tno", "canc_time", "mod_pcan_seq_no");
        if (!res.get("res_cd").equals("0000")) throw PaymentException.rejected(200, PgSupport.code(res.get("res_cd")));
        return res;
    }

    private record Reply(Map<String, String> fields, byte[] raw) {
        String get(String name) { return fields.get(name); }

        @Override public String toString() { return "Reply"; }
    }

    /** JSON을 보내고 답의 글자 칸을 읽는다. 시간 초과·5xx·읽을 수 없는 답·결과 코드 없는 답(인증서·서명 설정 실수 포함)은 결과 모름이다 */
    private Reply post(String base, String path, Map<String, String> body, String... names) {
        String what = "kcp " + path;
        HttpRequest req = HttpRequest.newBuilder(URI.create(base + path)).header("Content-Type", "application/json; charset=utf-8")
                .header("Accept-Charset", "UTF-8").POST(HttpRequest.BodyPublishers.ofByteArray(PgSupport.json(body))).build();
        PgSupport.Reply res = PgSupport.send(http, req, timeout, false, what);
        if (res.status() >= 500 || res.status() == 429) throw new PaymentUnknownException(what + ": http " + res.status());
        JsonNode n = PgSupport.object(res.body());
        if (n == null) throw new PaymentUnknownException(what + ": reply is not JSON (http " + res.status() + ")");
        Map<String, String> fields = new LinkedHashMap<>();
        try {
            for (String name : names) fields.put(name, PgSupport.str(n, name));
            if (PgSupport.str(n, "res_cd").isEmpty() && PgSupport.str(n, "Code").isEmpty()) {
                throw new PaymentUnknownException(what + ": reply without result code (http " + res.status() + ")");
            }
        } catch (PgSupport.Mismatch e) {
            throw new PaymentUnknownException(what + ": unexpected reply (http " + res.status() + ")");
        }
        return new Reply(fields, res.body());
    }

    /** KCP 알림은 가상계좌·에스크로 전용이라 쓰지 않는다(서명도 없다) */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) { throw new BadWebhookException(); }
}
