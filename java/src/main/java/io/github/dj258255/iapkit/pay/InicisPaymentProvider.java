package io.github.dj258255.iapkit.pay;

import static io.github.dj258255.iapkit.pay.PgSupport.orEmpty;

import com.fasterxml.jackson.databind.JsonNode;
import io.github.dj258255.iapkit.store.Env;
import java.net.URI;
import java.net.URISyntaxException;
import java.net.URLDecoder;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.nio.charset.StandardCharsets;
import java.time.Clock;
import java.time.Duration;
import java.time.Instant;
import java.time.LocalDateTime;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.time.format.DateTimeParseException;
import java.time.format.ResolverStyle;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import java.util.TreeMap;
import java.util.function.BiPredicate;
import java.util.regex.Pattern;
import java.util.stream.Collectors;
import org.springframework.http.HttpHeaders;

import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * KG이니시스 표준결제(INIStdPay) 서버 승인 모델 + INIAPI v2(취소·조회). Go판 iap/inicis.go.
 * <ul>
 *   <li>결제창에 줄 값을 서버가 서명한다(prepare). 이니시스를 부르지 않는다</li>
 *   <li>결제창이 인증을 마치면 resultCode·authToken·authUrl·netCancelUrl·idc_name이 온다. 앱은 이 값을 params로 넘기고 providerKey는 비운다
 *       (tid는 승인 뒤에 생긴다). 서버가 authUrl로 승인한다</li>
 *   <li>authUrl·netCancelUrl은 앱이 보낸 값이라 믿지 않는다: https, {fc,ks,stg}stdpay.inicis.com, idc_name과 같은 센터만 받는다</li>
 *   <li>성공은 resultCode "0000"이다(INIAPI 취소는 "00", 조회는 "SUCCESS")</li>
 *   <li>승인 결과를 모르거나 주문과 다르면 망취소를 건다. 망취소가 성공하면 실패로 닫고, 망취소도 모르면 결과 모름이다</li>
 *   <li>멱등 키가 없다. 취소는 먼저 조회해 두고, 결과를 모르면 다시 조회해 남은 금액이 줄었는지로 판단한다</li>
 *   <li>가상 계좌 입금 통보(NOTI)는 서명이 없어 본문을 믿지 않고 조회로 확인한다</li>
 *   <li>원화만 받는다</li>
 * </ul>
 * Sign Key, INIAPI 키, authToken, 결제 키(tid), 응답 본문은 예외 문구에 싣지 않는다.
 */
public class InicisPaymentProvider implements PaymentProvider, Preparer, OrderLookup, WebhookAcker, ApprovalKeyed {
    public static final String ROUTE = "inicis";

    /**
     * @param mid        상점 아이디
     * @param signKey    웹결제 Sign Key. 결제창 서명과 승인 서명에 쓴다
     * @param apiKey     INIAPI 키(취소·조회). 비면 cancel·get·getByOrder는 쓸 수 없다
     * @param clientIp   INIAPI 요청을 보내는 서버 IP. INIAPI를 쓰면 필수
     * @param sandbox    true면 스테이징 결제 센터(stg)만 받는다. 아니면 운영 센터(fc, ks)만
     * @param returnUrl  결제창 인증 결과가 POST될 주소
     * @param closeUrl   결제창 닫기 주소(선택)
     * @param apiBaseUrl 비면 https://iniapi.inicis.com. 시험이 가짜 서버로 바꾼다
     */
    public record Config(String mid, String signKey, String apiKey, String clientIp, boolean sandbox, String returnUrl, String closeUrl,
                         String apiBaseUrl) {
        public Config {
            mid = orEmpty(mid).strip();
            signKey = orEmpty(signKey).strip();
            apiKey = orEmpty(apiKey).strip();
            clientIp = orEmpty(clientIp);
            returnUrl = orEmpty(returnUrl);
            closeUrl = orEmpty(closeUrl);
            apiBaseUrl = PgSupport.base(orEmpty(apiBaseUrl), "https://iniapi.inicis.com");
        }

        @Override public String toString() { return "Config[sandbox=" + sandbox + "]"; }
    }

    private static final Duration NET_CANCEL_TIMEOUT = Duration.ofSeconds(10);
    private static final Map<String, String> METHODS = Map.of(CheckoutRequest.CARD, "Card", CheckoutRequest.TRANSFER, "DirectBank",
            CheckoutRequest.VIRTUAL_ACCOUNT, "VBank", CheckoutRequest.MOBILE, "HPP");
    private static final Map<String, PayState> STATES = Map.of("APPROVAL", PayState.PAID, "CANCEL", PayState.CANCELED,
            "PART_CANCEL", PayState.PARTIAL_CANCELED, "DEPOSIT_COMPLETED", PayState.PAID, "NON_DEPOSIT", PayState.WAITING_DEPOSIT,
            "DEPOSIT_CANCELED", PayState.CANCELED, "WAITING_FOR_REFUND", PayState.CANCELED, "REFUND_COMPLETED", PayState.CANCELED);
    private static final Set<String> SECRET_KEYS = Set.of("buyerName", "buyerTel", "buyerEmail", "custEmail", "CARD_Num", "VACT_Num",
            "VACT_Name", "VACT_InputName", "HPP_Num", "ACCT_Name", "CSHR_ResultCode", "cardInfo", "acctInfo", "vacctInfo", "cashReceiptInfo",
            "goodsName", "goodName");
    private static final ZoneOffset KST = ZoneOffset.ofHours(9);
    private static final DateTimeFormatter TIME = DateTimeFormatter.ofPattern("uuuuMMddHHmmss", Locale.ROOT).withResolverStyle(ResolverStyle.STRICT);
    private static final Pattern BAD_ESCAPE = Pattern.compile("%(?![0-9A-Fa-f]{2})");

    private final Config config;
    private final Clock clock;
    private final Duration timeout;
    /** 승인·망취소 주소를 받을지 정한다. 기본은 이니시스 결제 센터 도메인만. 시험에서만 바꾼다 */
    private static final Logger log = LoggerFactory.getLogger(InicisPaymentProvider.class);
    private static final String APPROVE_PATH = "/api/payAuth", NET_CANCEL_PATH = "/api/netCancel";

    private final BiPredicate<URI, String> allowUrl;
    private final HttpClient http = PgSupport.client();

    public InicisPaymentProvider(Config config) { this(config, Clock.systemUTC()); }

    public InicisPaymentProvider(Config config, Clock clock) { this(config, clock, PgSupport.TIMEOUT, null); }

    InicisPaymentProvider(Config config, Clock clock, Duration timeout, BiPredicate<URI, String> allowUrl) {
        this.config = config;
        this.clock = clock;
        this.timeout = timeout;
        this.allowUrl = allowUrl == null ? this::inicisHost : allowUrl;
    }

    @Override public String route() { return ROUTE; }

    @Override public Env env() { return config.sandbox() ? Env.SANDBOX : Env.PRODUCTION; }

    @Override public Ack webhookAck() { return new Ack("text/plain;charset=utf-8", "OK"); }

    /** 결제 센터 도메인. 공식 문서(PC 표준결제): 스테이징 stgstdpay, 운영 fcstdpay · ksstdpay (*.inicis.com) */
    private boolean inicisHost(URI u, String idc) {
        Map<String, String> hosts = config.sandbox() ? Map.of("stg", "stgstdpay.inicis.com")
                : Map.of("fc", "fcstdpay.inicis.com", "ks", "ksstdpay.inicis.com");
        if (!"https".equalsIgnoreCase(u.getScheme()) || u.getRawUserInfo() != null || u.getPort() != -1 && u.getPort() != 443) return false;
        String host = u.getHost();
        if (host == null) return false;
        if (!idc.isEmpty()) return host.equals(hosts.get(idc));
        return hosts.containsValue(host);
    }

    /** 앱이 준 주소가 이니시스 도메인이면 그 주소, 아니면 null */
    URI checkUrl(String raw, String idc, String path) {
        URI u;
        try {
            u = new URI(raw);
        } catch (URISyntaxException e) {
            return null;
        }
        // 경로와 쿼리를 앱이 고를 수 있으면, 엉뚱한 답을 받게 해 이미 지급한 결제의 authToken으로 망취소를 걸게 하거나
        // (물건은 받고 돈은 돌려받는다) 요청에 값을 끼워 넣을 수 있다
        if (!path.equals(u.getRawPath()) || u.getRawQuery() != null || u.getRawFragment() != null) return null;
        return u.getRawAuthority() != null && allowUrl.test(u, idc) ? u : null;
    }

    // 결제창 서명 값. 공식 샘플은 "key=값"을 &로 잇고 키 이름은 사전순이다

    private Map<String, String> windowSigns(String oid, String price, String ts) {
        Map<String, String> m = new LinkedHashMap<>();
        m.put("signature", PgSupport.sha256Hex("oid=" + oid + "&price=" + price + "&timestamp=" + ts));
        m.put("verification", PgSupport.sha256Hex("oid=" + oid + "&price=" + price + "&signKey=" + config.signKey() + "&timestamp=" + ts));
        m.put("mKey", PgSupport.sha256Hex(config.signKey()));
        return m;
    }

    /** 승인·망취소 폼(이름순). 서명 값은 결제창과 같은 식이다 */
    private Map<String, String> authForm(String token) {
        String ts = Long.toString(clock.millis());
        Map<String, String> form = new TreeMap<>();
        form.put("mid", config.mid());
        form.put("authToken", token);
        form.put("timestamp", ts);
        form.put("signature", PgSupport.sha256Hex("authToken=" + token + "&timestamp=" + ts));
        form.put("verification", PgSupport.sha256Hex("authToken=" + token + "&signKey=" + config.signKey() + "&timestamp=" + ts));
        form.put("charset", "UTF-8");
        form.put("format", "JSON");
        return form;
    }

    /**
     * 이니시스를 부르지 않는다. 결제창(INIStdPay.pay)에 넘길 값을 서명해 준다.
     * 구매자 이름·연락처는 앱이 폼에 더한다. stdjsUrl은 폼 칸이 아니라 불러올 스크립트 주소다
     */
    @Override public Checkout prepare(CheckoutRequest r) {
        if (!r.currency().equalsIgnoreCase("KRW")) throw new IllegalArgumentException("iap: inicis takes KRW only");
        if (r.amount() <= 0 || r.orderId().isEmpty()) throw new IllegalArgumentException("iap: inicis needs an order id and a positive amount");
        String ts = Long.toString(clock.millis()), price = Long.toString(r.amount());
        Map<String, String> params = new LinkedHashMap<>();
        params.put("version", "1.0");
        params.put("mid", config.mid());
        params.put("oid", r.orderId());
        params.put("price", price);
        params.put("timestamp", ts);
        params.put("use_chkfake", "Y");
        params.putAll(windowSigns(r.orderId(), price, ts));
        params.put("currency", "WON");
        params.put("goodname", r.orderName());
        params.put("returnUrl", config.returnUrl());
        params.put("acceptmethod", "centerCd(Y)");
        params.put("stdjsUrl", config.sandbox() ? "https://stgstdpay.inicis.com/stdjs/INIStdPay.js" : "https://stdpay.inicis.com/stdjs/INIStdPay.js");
        if (!config.closeUrl().isEmpty()) params.put("closeUrl", config.closeUrl());
        if (!r.method().isEmpty()) {
            String m = METHODS.get(r.method());
            if (m == null) throw new UnsupportedMethodException();
            params.put("gopaymethod", m);
        }
        return new Checkout("", "", params, null);
    }

    /** 인증 결과를 확인하고 승인한다. params에 authToken이 없으면(대조가 다시 부름) 승인을 다시 걸지 않고 조회만 한다 */
    @Override public Payment confirm(ConfirmRequest r) {
        Map<String, String> params = r.params() == null ? Map.of() : r.params();
        String token = params.getOrDefault("authToken", "");
        if (token.isEmpty()) return r.providerKey().isEmpty() ? getByOrder(r.orderId()) : get(r.providerKey());
        if (r.amount() <= 0 || !r.currency().equalsIgnoreCase("KRW") && !r.currency().isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
        String code = params.getOrDefault("resultCode", "");
        if (!code.equals("0000")) throw PaymentException.rejected(400, PgSupport.code("AUTH_" + code));
        String mid = params.getOrDefault("mid", "");
        if (!mid.isEmpty() && !mid.equals(config.mid())) throw PaymentException.rejected(400, "BAD_MID");
        String order = params.getOrDefault("orderNumber", "");
        if (!order.isEmpty() && !order.equals(r.orderId())) throw PaymentException.rejected(400, "BAD_ORDER");
        // tid는 승인 응답으로만 안다
        if (!r.providerKey().isEmpty()) throw PaymentException.rejected(400, "INVALID_REQUEST");
        String idc = params.getOrDefault("idc_name", "");
        URI authUrl = checkUrl(params.getOrDefault("authUrl", ""), idc, APPROVE_PATH);
        if (authUrl == null) throw PaymentException.rejected(400, "BAD_AUTH_URL");
        // 없거나 틀리면 망취소를 걸지 못한다(아래에서 결과 모름으로 둔다)
        URI netCancelUrl = checkUrl(params.getOrDefault("netCancelUrl", ""), idc, NET_CANCEL_PATH);

        Map<String, String> form = authForm(token);
        form.put("price", Long.toString(r.amount()));
        byte[] data;
        String result;
        try {
            data = postForm(authUrl, form, timeout, false, "inicis approval");
            result = resultCode(data);
            if (result.isEmpty()) throw new PaymentUnknownException("inicis approval reply without resultCode");
        } catch (RuntimeException e) {
            // 결과를 모른다: 승인됐을 수도 있으니 망취소로 되돌린다
            RuntimeException cause = e instanceof PaymentUnknownException ? e : new PaymentUnknownException("inicis approval failed");
            throw netCancel(netCancelUrl, token, cause);
        }
        if (!result.equals("0000")) throw PaymentException.rejected(200, PgSupport.code(result));
        Payment p;
        try {
            p = decodeApproval(data);
        } catch (RuntimeException e) {
            throw netCancel(netCancelUrl, token, new PaymentUnknownException("inicis approval reply unreadable"));
        }
        if (!p.orderId.equals(r.orderId())) {
            // 다른 주문의 승인이다. 이미 지급한 결제의 authToken을 다시 보냈을 수 있어 망취소하지 않는다
            log.error("iap alert: inicis approval belongs to another order: asked={} approved={}", r.orderId(), p.orderId);
            throw PaymentException.rejected(400, "BAD_ORDER");
        }
        // 승인은 됐다. 금액이 다르면 되돌린다
        if (p.amount != r.amount()) throw netCancel(netCancelUrl, token, PaymentException.rejected(200, "MISMATCH"));
        return p;
    }

    /** JSON의 resultCode. 읽을 수 없으면 빈 값 */
    private static String resultCode(byte[] data) {
        JsonNode n = PgSupport.object(data);
        if (n == null) return "";
        try {
            PgSupport.str(n, "resultMsg");
            return PgSupport.str(n, "resultCode");
        } catch (PgSupport.Mismatch e) {
            return "";
        }
    }

    /**
     * 승인 결과가 불확실하거나 우리 확인이 틀렸을 때 망취소를 건다. 던질 예외를 준다.
     * 되돌렸으면 cause가 {@link PaymentException}이면 그대로, 아니면 "망취소됨" 실패다. 되돌리지 못했으면 결과 모름이다
     */
    private RuntimeException netCancel(URI url, String token, RuntimeException cause) {
        if (url == null) return new PaymentUnknownException("inicis approval unknown and no valid netCancelUrl");
        String result;
        try {
            // 승인이 시간 초과나 인터럽트로 끝났어도 되돌리는 호출은 새 마감으로 끝까지 보낸다
            result = resultCode(postForm(url, authForm(token), NET_CANCEL_TIMEOUT, true, "inicis net cancel"));
        } catch (RuntimeException e) {
            result = "";
        }
        if (!result.equals("0000")) return new PaymentUnknownException("inicis net cancel did not confirm " + PgSupport.code(result));
        return cause instanceof PaymentException ? cause : PaymentException.rejected(200, "NET_CANCELED");
    }

    /** 승인·망취소 주소로 폼을 보낸다. 전송 실패, 5xx, 429는 결과 모름이다 */
    private byte[] postForm(URI target, Map<String, String> form, Duration limit, boolean uninterruptible, String what) {
        String body = form.entrySet().stream()
                .map(e -> URLEncoder.encode(e.getKey(), StandardCharsets.UTF_8) + "=" + URLEncoder.encode(e.getValue(), StandardCharsets.UTF_8))
                .collect(Collectors.joining("&"));
        HttpRequest req = HttpRequest.newBuilder(target).header("Content-Type", "application/x-www-form-urlencoded;charset=utf-8")
                .header("Accept", "application/json").POST(HttpRequest.BodyPublishers.ofString(body)).build();
        PgSupport.Reply res = PgSupport.send(http, req, limit, uninterruptible, what);
        if (res.status() >= 500 || res.status() == 429) throw new PaymentUnknownException(what + ": http " + res.status());
        return res.body();
    }

    /** 문자열("4900")이나 숫자로 오는 금액. 없거나 빈 값이면 0, 칸이 없거나 null이면 null */
    private static Long amount(JsonNode n, String name) {
        JsonNode v = PgSupport.field(n, name);
        if (v == null) return null;
        String s = v.isTextual() ? v.asText() : v.toString();
        if (s.isEmpty() || s.equals("null")) return 0L;
        try {
            return Long.parseLong(s);
        } catch (NumberFormatException e) {
            throw new PgSupport.Mismatch(name);
        }
    }

    private static long orZero(Long v) { return v == null ? 0 : v; }

    /** applDate "20261219" + applTime "103001"(KST). 날짜가 틀리면 null */
    private static Instant time(String date, String time) {
        if (date.length() != 8) return null;
        try {
            return LocalDateTime.parse(date + (time.length() == 6 ? time : "000000"), TIME).toInstant(KST);
        } catch (DateTimeParseException e) {
            return null;
        }
    }

    private Payment decodeApproval(byte[] raw) {
        JsonNode n = PgSupport.object(raw);
        String tid = PgSupport.str(n, "tid"), oid = PgSupport.str(n, "MOID");
        long total = orZero(amount(n, "TotPrice"));
        if (tid.isEmpty() || oid.isEmpty() || total <= 0) throw new IllegalStateException("iap: inicis approval without tid, MOID or TotPrice");
        Payment p = new Payment();
        p.route = ROUTE;
        p.providerKey = tid;
        p.orderId = oid;
        p.state = PayState.PAID;
        p.providerState = PgSupport.str(n, "resultCode");
        p.method = PgSupport.str(n, "payMethod");
        p.amount = total;
        p.balance = total;
        p.currency = "KRW";
        p.approvedAt = time(PgSupport.str(n, "applDate"), PgSupport.str(n, "applTime"));
        String vactDate = PgSupport.str(n, "VACT_Date"), vactTime = PgSupport.str(n, "VACT_Time");
        if (p.method.equalsIgnoreCase("VBank") || p.method.equalsIgnoreCase("Vacct")) {
            p.state = PayState.WAITING_DEPOSIT; // 승인은 계좌 발급이다
            p.depositDue = time(vactDate, vactTime);
        }
        p.raw = PgSupport.scrub(raw, SECRET_KEYS);
        return p;
    }

    // ---- INIAPI v2 (취소, 조회) ----

    private record ApiReply(String resultCode, byte[] raw) {
        boolean ok() { return resultCode.equals("00") || resultCode.equals("SUCCESS"); }

        @Override public String toString() { return "ApiReply[" + resultCode + "]"; }
    }

    /** Go판 encoding/json(HTML 이스케이프를 끈 것)과 같은 글자의 JSON 문자열 */
    private static void quote(StringBuilder out, String s) {
        out.append('"');
        s.codePoints().forEach(c -> {
            switch (c) {
                case '"' -> out.append("\\\"");
                case '\\' -> out.append("\\\\");
                case '\b' -> out.append("\\b");
                case '\f' -> out.append("\\f");
                case '\n' -> out.append("\\n");
                case '\r' -> out.append("\\r");
                case '\t' -> out.append("\\t");
                case 0x2028 -> out.append("\\u2028");
                case 0x2029 -> out.append("\\u2029");
                default -> {
                    if (c < 0x20) out.append(String.format(Locale.ROOT, "\\u%04x", c));
                    else if (c >= 0xD800 && c <= 0xDFFF) out.append('\ufffd');
                    else out.appendCodePoint(c);
                }
            }
        });
        out.append('"');
    }

    /** 준 순서대로 JSON 객체를 만든다. 빈 값은 뺀다. 순서는 INIAPI 문서의 tid, oid, msg, price, confirmPrice, currency */
    private static String data(List<String> pairs) {
        StringBuilder out = new StringBuilder("{");
        for (int i = 0; i < pairs.size(); i += 2) {
            if (pairs.get(i + 1).isEmpty()) continue;
            if (out.length() > 1) out.append(',');
            quote(out, pairs.get(i));
            out.append(':');
            quote(out, pairs.get(i + 1));
        }
        return out.append('}').toString();
    }

    /** hashData = sha512(INIAPIKey + mid + type + timestamp + data). data는 요청에 실린 그 JSON 글자다 */
    private ApiReply api(String path, String type, String data) {
        if (config.apiKey().isEmpty() || config.clientIp().isEmpty()) throw new IllegalStateException("iap: inicis INIAPI needs apiKey and clientIp");
        String ts = TIME.format(LocalDateTime.ofInstant(clock.instant(), KST));
        String hash = PgSupport.hex("SHA-512", (config.apiKey() + config.mid() + type + ts + data).getBytes(StandardCharsets.UTF_8));
        StringBuilder body = new StringBuilder("{\"clientIp\":");
        quote(body, config.clientIp());
        body.append(",\"data\":").append(data).append(",\"hashData\":\"").append(hash).append("\",\"mid\":");
        quote(body, config.mid());
        body.append(",\"timestamp\":\"").append(ts).append("\",\"type\":");
        quote(body, type);
        body.append('}');
        String what = "inicis " + path;
        HttpRequest req = HttpRequest.newBuilder(URI.create(config.apiBaseUrl() + path)).header("Content-Type", "application/json")
                .POST(HttpRequest.BodyPublishers.ofString(body.toString())).build();
        PgSupport.Reply res = PgSupport.send(http, req, timeout, false, what);
        int status = res.status();
        if (status >= 500 || status == 429 || status == 401 || status == 403) throw new PaymentUnknownException(what + ": http " + status);
        String result = resultCode(res.body());
        if (result.isEmpty()) throw new PaymentUnknownException(what + ": reply without resultCode (http " + status + ")");
        return new ApiReply(result, res.body());
    }

    private Payment inquire(String data) {
        ApiReply h = api("/v2/pg/inquiry", "inquiry", data);
        // 없는 거래인지 계약이 없는지 가를 수 없다. 실패로 닫지 않고 결과 모름으로 둔다
        if (!h.ok()) throw new PaymentUnknownException("inicis inquiry " + PgSupport.code(h.resultCode()));
        JsonNode n = PgSupport.object(h.raw());
        try {
            String status = PgSupport.str(n, "transactionStatus");
            PayState state = STATES.get(status);
            // 모르는 상태는 조용히 지급하지 않는다
            if (state == null) throw new IllegalStateException("iap: inicis unknown transactionStatus");
            Payment p = new Payment();
            p.route = ROUTE;
            p.providerKey = PgSupport.str(n, "tid");
            p.orderId = PgSupport.str(n, "oid");
            p.state = state;
            p.providerState = status;
            p.method = PgSupport.str(n, "paymethod");
            p.amount = orZero(amount(n, "price"));
            p.balance = p.amount;
            p.currency = "KRW";
            p.approvedAt = time(PgSupport.str(n, "approvedDate"), PgSupport.str(n, "approvedTime"));
            Long available = amount(n, "availablePartCancelPrice");
            if (available != null) p.balance = available;
            if (state == PayState.CANCELED) p.balance = 0;
            // 조회는 취소 내역을 한 건씩 주지 않는다: 지금까지 취소한 합을 한 줄로 둔다(키 하나, 금액은 늘어날 수 있다)
            long canceled = p.amount - p.balance;
            if (canceled > 0 && (state == PayState.CANCELED || state == PayState.PARTIAL_CANCELED)) {
                p.cancels.add(new PayCancel(p.providerKey + ":cancels", canceled, "",
                        time(PgSupport.str(n, "cancelDate"), PgSupport.str(n, "cancelTime")), true));
            }
            p.raw = PgSupport.scrub(h.raw(), SECRET_KEYS);
            return p;
        } catch (PgSupport.Mismatch e) {
            throw new IllegalStateException("iap: inicis inquiry");
        }
    }

    /** 승인 거래 번호(tid)로 조회한다 */
    @Override public Payment get(String providerKey) { return inquire(data(List.of("tid", orEmpty(providerKey)))); }

    /** 주문 번호로 조회한다. 이니시스의 "주문번호 중복방지" 계약이 있어야 되고, 가상 계좌는 주문 번호로 못 찾는다 */
    @Override public Payment getByOrder(String orderId) { return inquire(data(List.of("oid", orEmpty(orderId)))); }

    /**
     * 전액 또는 일부를 취소한다(INIAPI v2 refund · partialRefund). 멱등 키가 없어서 먼저 조회해 남은 금액을 알아 두고,
     * 결과를 모르면 다시 조회해 남은 금액이 줄었는지로 판단한다. 가상 계좌 환불(환불 계좌 필요)은 다루지 않는다
     */
    @Override public Payment cancel(CancelRequest r) {
        if (r.amount() < 0) throw PaymentException.rejected(400, "INVALID_REQUEST");
        Payment before = get(r.providerKey());
        if (before.state == PayState.CANCELED) return before;
        if (before.state == PayState.WAITING_DEPOSIT || before.method.equalsIgnoreCase("VBank") || before.method.equalsIgnoreCase("Vacct")) {
            throw PaymentException.rejected(400, "VBANK_REFUND_UNSUPPORTED");
        }
        if (r.alreadyApplied(before)) return before;
        if (r.amount() > before.balance) throw PaymentException.rejected(400, "INVALID_REQUEST");
        String msg = r.reason() == null || r.reason().isEmpty() ? "취소" : r.reason();
        // 80바이트 한도. 글자 중간을 자르지 않는다
        while (msg.getBytes(StandardCharsets.UTF_8).length > 80) msg = msg.substring(0, msg.offsetByCodePoints(msg.length(), -1));
        ApiReply h;
        try {
            if (r.amount() == 0 || r.amount() == before.balance) {
                h = api("/v2/pg/refund", "refund", data(List.of("tid", r.providerKey(), "msg", msg)));
            } else {
                h = api("/v2/pg/partialRefund", "partialRefund", data(List.of("tid", r.providerKey(), "msg", msg,
                        "price", Long.toString(r.amount()), "confirmPrice", Long.toString(before.balance - r.amount()), "currency", "WON")));
            }
        } catch (RuntimeException e) {
            try {
                Payment now = get(r.providerKey());
                if (now.state == PayState.CANCELED || now.balance < before.balance) return now; // 요청은 처리됐고 답만 놓쳤다
            } catch (RuntimeException ignored) {
                // 처음 오류를 올린다
            }
            throw e;
        }
        if (!h.ok()) throw PaymentException.rejected(200, PgSupport.code(h.resultCode()));
        return get(r.providerKey());
    }

    // ---- 웹훅 ----

    /** application/x-www-form-urlencoded 본문. 같은 이름은 첫 값. 모양이 틀리면 {@link BadWebhookException} */
    private static Map<String, String> parseForm(byte[] body) {
        Map<String, String> out = new LinkedHashMap<>();
        for (String pair : new String(body, StandardCharsets.UTF_8).split("&")) {
            if (pair.isEmpty()) continue;
            if (pair.indexOf(';') >= 0 || BAD_ESCAPE.matcher(pair).find()) throw new BadWebhookException();
            int eq = pair.indexOf('=');
            out.putIfAbsent(URLDecoder.decode(eq < 0 ? pair : pair.substring(0, eq), StandardCharsets.UTF_8),
                    eq < 0 ? "" : URLDecoder.decode(pair.substring(eq + 1), StandardCharsets.UTF_8));
        }
        return out;
    }

    /**
     * 가상 계좌 입금 통보(NOTI)를 읽는다. 통보에는 서명이 없다(이니시스는 보낸 IP 확인을 권한다: 203.238.37.15, 183.109.71.153.
     * 앞단에서 막는다). 본문을 믿지 않고 키트가 조회로 확인하므로 어느 결제를 볼지만 꺼낸다.
     * 모바일·PRO형은 P_TID·P_OID, PC형은 no_oid를 쓴다(입금 거래 no_tid는 발급 tid와 달라 쓰지 않는다)
     */
    @Override public PaymentHint parseWebhook(HttpHeaders headers, byte[] body) {
        Map<String, String> v = parseForm(body);
        String dedup = PgSupport.bodyDedup(body);
        String order = v.getOrDefault("P_OID", "");
        if (!order.isEmpty()) {
            String mid = v.getOrDefault("P_MID", "");
            if (!mid.isEmpty() && !mid.equals(config.mid())) throw new BadWebhookException();
            return new PaymentHint(v.getOrDefault("P_TID", ""), order, dedup, "P_STATUS_" + v.getOrDefault("P_STATUS", ""), "", "");
        }
        order = v.getOrDefault("no_oid", "");
        if (order.isEmpty()) throw new BadWebhookException();
        String mid = v.getOrDefault("id_merchant", "");
        if (!mid.isEmpty() && !mid.equals(config.mid())) throw new BadWebhookException();
        return new PaymentHint("", order, dedup, "deposit", "", "");
    }
}
