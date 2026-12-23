package io.github.dj258255.iapkit;

import java.time.Instant;
import java.time.LocalDateTime;
import java.time.OffsetDateTime;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.BeforeEach;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.TestConfiguration;
import org.springframework.context.annotation.Bean;
import org.springframework.context.annotation.Import;
import org.springframework.mock.web.MockHttpServletResponse;
import org.springframework.test.web.servlet.request.MockMvcRequestBuilders;

/**
 * 장부 시험의 바탕(Go판 newLedgerEnv): 서울 시간대, 한국 부가세 10%, 운영자는 X-Admin: 1, 운영자 이름은 X-Admin-Name 헤더.
 * 시험마다 장부·대사 테이블까지 비운다. 장부가 보는 지금 시각은 at()으로 정한다.
 */
@Import(LedgerTestBase.Books.class)
abstract class LedgerTestBase extends IapTestBase {
    static final ZoneId SEOUL = ZoneId.of("Asia/Seoul");

    @TestConfiguration
    static class Books {
        @Bean
        IapAccounting accounting() { return seoul().build(); }

        @Bean
        IapAdminCheck adminCheck() { return req -> "1".equals(req.getHeader("X-Admin")); }

        @Bean
        IapAdminName adminName() { return req -> req.getHeader("X-Admin-Name"); }
    }

    static IapAccounting.Builder seoul() { return IapAccounting.builder().timezone("Asia/Seoul").vatRate("KR", 1000); }

    @Autowired protected IapBooks books;
    @Autowired protected IapBooksJob job;

    protected IapJournal journal;
    protected IapRecognition recognition;
    protected IapSql sql;
    protected long user;

    private static final String BOOKS_TABLES = "iap_journal_lines, iap_journal, iap_periods, iap_period_log, iap_recon_items, iap_recon_lines, iap_recon_reports";

    @BeforeEach
    void cleanBooks() {
        journal = job.journal;
        recognition = job.recognition;
        sql = books.sql;
        // 장부는 덧붙이기만 되므로 시험에서만 트리거를 잠깐 끄고 비운다
        for (String t : BOOKS_TABLES.split(", ")) jdbc.execute("ALTER TABLE " + t + " DISABLE TRIGGER USER");
        jdbc.execute("TRUNCATE " + BOOKS_TABLES + " RESTART IDENTITY CASCADE");
        jdbc.execute("DELETE FROM iap_extensions");
        for (String t : BOOKS_TABLES.split(", ")) jdbc.execute("ALTER TABLE " + t + " ENABLE TRIGGER USER");
        books.config = IapLedgerConfig.of(seoul().build());
        books.clock = Instant::now;
        synchronized (job) {
            job.runAt = null;
            job.checkedAt = job.purgedAt = job.recogAt = job.feeAt = Instant.EPOCH;
            job.lastError = "";
            job.lastPosted = 0;
            job.recogCur = IapRecognition.Cursor.START;
            job.feeCur = 0;
            job.feeFull = false;
            job.feeRoundMax = 0;
        }
        user = 1;
        jdbc.update("INSERT INTO users(id) VALUES (?) ON CONFLICT DO NOTHING", user);
    }

    /** 서울 시각 "2031-06-15 12:00" */
    static Instant kst(String v) { return LocalDateTime.parse(v, DateTimeFormatter.ofPattern("yyyy-MM-dd HH:mm")).atZone(SEOUL).toInstant(); }

    static OffsetDateTime odt(Instant t) { return t == null ? null : OffsetDateTime.ofInstant(t, ZoneOffset.UTC); }

    /** 원장에 직접 넣는 거래(Go판 ledgerRow, lb). 빈 칸은 애플, 구독, ledger.monthly, KR, KRW, 11000원 */
    class Buy {
        String route = "apple", txn, original, kind = "subscription", product = "ledger.monthly", country = "KR", currency = "KRW", env = "production", state;
        Long price = 11_000_000L;
        Instant at, revoked, created;
        boolean archived;

        Buy(String txn, Instant at) {
            this.txn = txn;
            this.original = txn;
            this.at = at;
        }

        Buy route(String v) { route = v; return this; }
        Buy original(String v) { original = v; return this; }
        Buy kind(String v) { kind = v; return this; }
        Buy product() { kind = "product"; product = "ledger.item"; return this; }
        Buy productId(String v) { product = v; return this; }
        Buy country(String v) { country = v; return this; }
        Buy currency(String v) { currency = v; return this; }
        Buy env(String v) { env = v; return this; }
        Buy price(Long v) { price = v; return this; }
        Buy revoked(Instant v) { revoked = v; return this; }
        Buy created(Instant v) { created = v; return this; }
        Buy archived() { archived = true; return this; }

        void save() {
            String st = state != null ? state : revoked != null ? "revoked" : "paid";
            Instant c = created != null ? created : Instant.now();
            String table = archived ? "iap_withdrawn_purchases" : "iap_purchases";
            String idCol = archived ? "id, " : "user_id, ";
            String idVal = archived ? "nextval('iap_purchases_id_seq'), " : "?, ";
            var args = new java.util.ArrayList<Object>();
            if (!archived) args.add(user);
            args.addAll(java.util.Arrays.asList(route, txn, original, product, kind, env, st, odt(at), odt(revoked), currency, price,
                    country == null || country.isEmpty() ? null : country, odt(c), odt(c)));
            jdbc.update("INSERT INTO " + table + "(" + idCol + "route, transaction_id, original_id, product_id, kind, env, state, purchased_at, revoked_at, currency, price_milli, country, created_at, updated_at)"
                    + " VALUES(" + idVal + "?,?,?,?,?,?,?,?,?,?,?,?,?,?)", args.toArray());
        }
    }

    Buy buy(String txn, String atKst) { return new Buy(txn, kst(atKst)); }

    void revoke(String txn, String atKst) {
        jdbc.update("UPDATE iap_purchases SET state='revoked', revoked_at=?, updated_at=now() WHERE transaction_id=?", odt(kst(atKst)), txn);
    }

    void unrevoke(String txn) { jdbc.update("UPDATE iap_purchases SET state='paid', revoked_at=NULL, updated_at=now() WHERE transaction_id=?", txn); }

    /** 구독 줄을 넣거나 고친다(애플). grace가 있으면 유예 중이다 */
    void sub(String original, String product, String expires, String grace, String latest) {
        jdbc.update("""
                INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, plan_id, env, state, expires_at, grace_until, auto_renew, latest_transaction_id)
                VALUES('apple', ?, ?, ?, '', 'production', 'paid', ?, ?, true, nullif(?, ''))
                ON CONFLICT (route, original_id) DO UPDATE SET expires_at=EXCLUDED.expires_at, grace_until=EXCLUDED.grace_until, latest_transaction_id=EXCLUDED.latest_transaction_id""",
                original, user, product, odt(kst(expires)), odt(grace == null ? null : kst(grace)), latest);
    }

    /** 상품의 요금제 주기(month, year)를 등록한다 */
    void plan(String product, String period) {
        jdbc.update("INSERT INTO iap_products(route, product_id, kind, entitlement, units) VALUES('apple', ?, 'subscription', 'plus', NULL) ON CONFLICT DO NOTHING", product);
        jdbc.update("INSERT INTO iap_plans(route, product_id, plan_id, period) VALUES('apple', ?, '', ?) ON CONFLICT (route, product_id, plan_id) DO UPDATE SET period=EXCLUDED.period",
                product, period);
    }

    /** 거래의 인식 분개를 인식한 달(서울)마다 금액으로 */
    Map<String, Long> recog(String txn) {
        Map<String, Long> out = new LinkedHashMap<>();
        jdbc.query("SELECT to_char(j.occurred_at AT TIME ZONE 'Asia/Seoul', 'YYYY-MM'), sum(l.debit_milli - l.credit_milli)::bigint"
                        + " FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE j.transaction_id=? AND j.kind='recognition' AND l.account='deferred_revenue' GROUP BY 1",
                rs -> { out.put(rs.getString(1), rs.getLong(2)); }, txn);
        return out;
    }

    void at(String kst) {
        Instant t = kst(kst);
        books.clock = () -> t;
    }

    /** 장부를 채운다(Go판 e.fill): 분개와 끝난 달의 인식까지. 실패가 있으면 시험을 멈춘다 */
    IapJournal.Fill fill() {
        IapJournal.Fill f = journal.fill();
        if (f.error != null) throw f.error;
        IapRecognition.Result r = recognition.recognize();
        if (r.error != null) throw r.error;
        f.recognitions += r.posted;
        return f;
    }

    /** 분개 하나를 읽은 것. lines는 계정마다 차변 − 대변. 없으면 null */
    record Journal(long id, long reverses, String kind, String period, String origin, Map<String, Long> lines) {}

    Journal get(String key) {
        List<Journal> found = jdbc.query("SELECT id, coalesce(reverses_id, 0), kind, to_char(period, 'YYYY-MM'), coalesce(to_char(origin_period, 'YYYY-MM'), '') FROM iap_journal WHERE event_key=?",
                (rs, i) -> new Journal(rs.getLong(1), rs.getLong(2), rs.getString(3), rs.getString(4), rs.getString(5), new LinkedHashMap<>()), key);
        if (found.isEmpty()) return null;
        Journal j = found.get(0);
        jdbc.query("SELECT account, sum(debit_milli - credit_milli)::bigint FROM iap_journal_lines WHERE journal_id=? GROUP BY account",
                rs -> { j.lines().put(rs.getString(1), rs.getLong(2)); }, j.id());
        return j;
    }

    int journals(String like) { return count("SELECT count(*) FROM iap_journal WHERE event_key LIKE ?", like); }

    /** 거래 하나의 계정 잔액(차변 − 대변) */
    long balance(String txn, String account) {
        Long v = jdbc.queryForObject("SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE j.transaction_id=? AND l.account=?",
                Long.class, txn, account);
        return v == null ? 0 : v;
    }

    /** 운영자 요청. name이 비어 있지 않으면 X-Admin-Name */
    protected Resp admin(String method, String path, String name, Object body) throws Exception {
        MockHttpServletResponse res = send(method, path, name, body);
        String text = res.getContentAsString(java.nio.charset.StandardCharsets.UTF_8);
        @SuppressWarnings("unchecked")
        Map<String, Object> out = text.startsWith("{") ? json.readValue(text, Map.class) : Map.of();
        return new Resp(res.getStatus(), out, null);
    }

    protected MockHttpServletResponse send(String method, String path, String name, Object body) throws Exception {
        var req = MockMvcRequestBuilders.request(org.springframework.http.HttpMethod.valueOf(method), path).header("X-Admin", "1");
        if (name != null && !name.isEmpty()) req.header("X-Admin-Name", name);
        if (body != null) req.contentType("application/json").content(body instanceof String s ? s.getBytes(java.nio.charset.StandardCharsets.UTF_8) : json.writeValueAsBytes(body));
        return mvc.perform(req).andReturn().getResponse();
    }

    @SuppressWarnings("unchecked")
    static String errCode(Map<String, Object> body) {
        Object e = body.get("error");
        return e instanceof Map<?, ?> m ? (String) ((Map<String, Object>) m).get("code") : "";
    }
}
