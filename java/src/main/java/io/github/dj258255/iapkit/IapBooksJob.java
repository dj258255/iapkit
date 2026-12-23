package io.github.dj258255.iapkit;

import java.time.Duration;
import java.time.Instant;
import java.time.LocalDate;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.Consumer;
import java.util.function.BooleanSupplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 정기 처리의 장부 단계(Go판 iapLedgerStage)와 완전성 점검·경보·보관 기간 삭제.
 * 빠진 분개 채우기, 10분마다 수익 인식과 점검, 하루에 한 번 삭제. 앞 단계가 남긴 시간 안에서 최대 {@link #stageMax}만 쓴다.
 * 실패해도 대조를 실패로 만들지 않고 로그와 경보로 알린다.
 */
public class IapBooksJob {
    private static final Logger log = LoggerFactory.getLogger(IapBooksJob.class);
    static final Duration CHECK_EVERY = Duration.ofMinutes(10);
    static final Duration RECOG_EVERY = Duration.ofMinutes(10);
    static final Duration FEE_RESCAN_EVERY = Duration.ofMinutes(10);
    static final Duration STALE_AFTER = Duration.ofHours(1);
    static final int PURGE_BATCH = 1000;

    private final IapBooks books;
    final IapJournal journal;
    final IapRecognition recognition;
    private final Consumer<IapAlertEvent> alerts;

    /** 시험용: 한 바퀴의 장부 단계 최대 시간, 수수료 단계의 후보 상한(0이면 없음) */
    volatile Duration stageMax = Duration.ofSeconds(30);
    volatile int feeRoundMax = 0;

    // 서버 한 대의 메모리. 서버를 다시 켜면 처음부터 본다
    Instant runAt, checkedAt = Instant.EPOCH, purgedAt = Instant.EPOCH, recogAt = Instant.EPOCH, feeAt = Instant.EPOCH;
    int lastPosted;
    String lastError = "";
    IapRecognition.Cursor recogCur = IapRecognition.Cursor.START;
    long feeCur;
    boolean feeFull;
    private final Map<String, Instant> alertedAt = new HashMap<>();
    private boolean offLogged;

    IapBooksJob(IapBooks books, IapJournal journal, IapRecognition recognition, Consumer<IapAlertEvent> alerts) {
        this.books = books;
        this.journal = journal;
        this.recognition = recognition;
        this.alerts = alerts;
    }

    /** 장부 단계 한 번. left는 정기 처리 한 바퀴에서 남은 시간이다. 새로 적은 분개 수를 준다. 예외를 던지지 않는다 */
    synchronized int stage(Duration left) {
        try {
            if (books.problem != null) {
                alert(new IapAlertEvent("ledger:config", books.problem), Instant.now());
                return 0; // 틀린 설정(시간대)으로 적지 않는다
            }
            if (!books.moduleOn()) {
                if (books.configured && !offLogged) {
                    offLogged = true;
                    log.info("iap module ledger not installed: ledger stage skipped (iapkit.modules=ledger)");
                }
                return 0;
            }
        } catch (RuntimeException e) {
            log.warn("iap ledger stage skipped: {}", IapJournal.safeMessage(e)); // DB 오류는 다음 바퀴에 다시
            return 0;
        }
        if (left.isNegative() || left.isZero()) return 0;
        Duration budget = left.compareTo(stageMax) < 0 ? left : stageMax;
        long deadline = System.nanoTime() + budget.toNanos();
        BooleanSupplier stop = () -> System.nanoTime() >= deadline;
        Instant now = Instant.now();
        // 수수료 단계는 앞 바퀴가 멈춘 자리에서 이어 간다. FEE_RESCAN_EVERY마다 처음부터 다시 본다. 첫 바퀴는 처음부터
        if (!feeFull && Duration.between(feeAt, now).compareTo(FEE_RESCAN_EVERY) >= 0) {
            feeCur = 0;
            feeFull = true;
        }
        IapJournal.Fill fill = new IapJournal.Fill();
        String errText = "";
        int recognized = 0;
        books.deadline.set(deadline);
        try {
            try {
                fill = journal.fill(feeCur, feeRoundMax, stop);
                feeCur = fill.feeNext;
                if (fill.feeDone && feeFull) {
                    feeFull = false;
                    feeAt = now;
                }
                if (fill.error != null && !(stop.getAsBoolean() && fill.failed == 0)) {
                    errText = fill.failed + " failed, first: " + fill.error.getMessage();
                }
            } catch (RuntimeException e) {
                errText = "ledger fill: " + IapJournal.safeMessage(e);
            }
            // 수익 인식(끝난 달만이라 10분마다). 한 바퀴에 다 못 하면 본 자리에서 다음 바퀴에 이어 간다
            if ((!recogCur.isStart() || Duration.between(recogAt, now).compareTo(RECOG_EVERY) >= 0) && !stop.getAsBoolean()) {
                IapRecognition.Result r = recognition.recognize(recogCur, 0, stop);
                recognized = r.posted;
                if (r.done) {
                    recogCur = IapRecognition.Cursor.START;
                    recogAt = now;
                } else {
                    recogCur = r.next;
                }
                if (r.error != null && !stop.getAsBoolean()) errText += (errText.isEmpty() ? "" : "; ") + r.error.getMessage();
            }
        } finally {
            books.deadline.remove();
        }
        if (!errText.isEmpty() && !errText.equals(lastError)) log.warn("iap ledger fill: {}", errText);
        runAt = now;
        lastPosted = fill.posted() + recognized;
        lastError = errText;
        if (Duration.between(checkedAt, now).compareTo(CHECK_EVERY) >= 0 && !stop.getAsBoolean()) {
            checkedAt = now;
            try {
                for (IapAlertEvent a : alertsOf(check())) alert(a, now);
            } catch (RuntimeException e) {
                log.warn("iap ledger check failed: {}", IapJournal.safeMessage(e));
            }
        }
        if (Duration.between(purgedAt, now).compareTo(Duration.ofHours(24)) >= 0 && !stop.getAsBoolean()) {
            purgedAt = now;
            try {
                purge(now);
                IapRecon.purge(books, now);
            } catch (RuntimeException e) {
                log.warn("iap ledger purge failed: {}", IapJournal.safeMessage(e));
            }
        }
        return lastPosted;
    }

    /** 경보 하나를 종류마다 한 시간에 한 번만 남긴다 */
    private void alert(IapAlertEvent a, Instant now) {
        synchronized (alertedAt) {
            Instant at = alertedAt.get(a.key());
            if (at != null && Duration.between(at, now).compareTo(Duration.ofHours(1)) < 0) return;
            alertedAt.put(a.key(), now);
        }
        log.error("iap alert: {}", a.message());
        if (alerts != null) {
            try {
                alerts.accept(a);
            } catch (RuntimeException e) {
                log.warn("iap alert listener failed: {}", IapJournal.safeMessage(e));
            }
        }
    }

    /** 보관 기간이 지난 분개를 지운다(iap_ledger_purge 함수로만). 지운 분개 수 */
    long purge(Instant now) {
        LocalDate before = books.requireConfig().purgeBefore(now);
        if (before == null) return 0;
        long n = books.sql.count("SELECT iap_ledger_purge(?, ?)", before, PURGE_BATCH);
        if (n > 0) log.info("iap ledger purge: journals={} (periods before {})", n, before.toString().substring(0, 7));
        return n;
    }

    /**
     * 완전성 점검(GET /admin/iap/ledger/health, /admin/iap/stats의 ledger). JSON 모양은 Go판 iapLedgerHealth와 같다.
     */
    Map<String, Object> check() {
        IapLedgerConfig cfg = books.config;
        Map<String, Object> config = new LinkedHashMap<>();
        config.put("timezone", cfg.tz);
        config.put("vatRates", cfg.vat);
        config.put("fee", !cfg.fees.isEmpty());
        config.put("feeOnNet", cfg.feeOnNetLegacy);
        config.put("fees", cfg.feeView());
        config.put("feeSource", cfg.feeSource);
        if (cfg.feeLegacyIgnored) config.put("feeLegacyIgnored", true);
        config.put("productRecognition", cfg.productImmediate ? IapAccounting.RECOGNIZE_IMMEDIATE : IapAccounting.RECOGNIZE_DEFERRED);
        config.put("keepYears", cfg.keepYears);
        if (books.problem != null) config.put("problem", books.problem);
        String[] countries = cfg.vat.entrySet().stream().filter(e -> e.getValue() > 0).map(Map.Entry::getKey).toArray(String[]::new);
        Instant stale = Instant.now().minus(STALE_AFTER);
        String postable = IapJournal.POSTABLE, has = IapJournal.HAS_PURCHASE, open = IapJournal.OPEN_REFUND;
        long[] c = books.sql.first("SELECT (SELECT count(*) FROM iap_journal),"
                + " count(*) FILTER (WHERE " + postable + " AND NOT " + has + "),"
                + " count(*) FILTER (WHERE " + postable + " AND NOT " + has + " AND src.created_at < ?),"
                + " count(*) FILTER (WHERE " + postable + " AND src.state = 'revoked' AND " + has + " AND NOT " + open + "),"
                + " count(*) FILTER (WHERE " + postable + " AND src.state = 'revoked' AND " + has + " AND NOT " + open + " AND src.updated_at < ?),"
                + " count(*) FILTER (WHERE " + postable + " AND src.state = 'paid' AND " + open + "),"
                + " count(*) FILTER (WHERE src.env = 'production' AND src.price_milli = 0),"
                + " count(*) FILTER (WHERE src.env = 'production' AND (src.price_milli IS NULL OR (src.price_milli > 0 AND src.currency IS NULL))),"
                + " (SELECT count(*) FROM (SELECT l.journal_id FROM iap_journal_lines l GROUP BY l.journal_id HAVING sum(l.debit_milli) <> sum(l.credit_milli)) u),"
                + " (SELECT count(*) FROM iap_journal j WHERE j.kind = 'purchase' AND j.country IS NULL AND cardinality(?::text[]) > 0)"
                + " FROM " + IapJournal.SOURCE + " src", (rs, i) -> {
            long[] v = new long[10];
            for (int k = 0; k < v.length; k++) v[k] = rs.getLong(k + 1);
            return v;
        }, stale, stale, countries);
        boolean[] balanced = {true};
        int[] unbalancedTotals = {0};
        List<Map<String, Object>> totals = books.sql.query("SELECT j.currency, coalesce(sum(l.debit_milli), 0)::bigint, coalesce(sum(l.credit_milli), 0)::bigint"
                + " FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id GROUP BY j.currency ORDER BY j.currency", (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("currency", rs.getString(1));
            m.put("debitMilli", rs.getLong(2));
            m.put("creditMilli", rs.getLong(3));
            if (rs.getLong(2) != rs.getLong(3)) {
                balanced[0] = false;
                unbalancedTotals[0]++;
            }
            return m;
        });
        IapRecognition.Status recog = new IapRecognition.Status();
        if (books.problem == null) {
            Instant now = books.now();
            recog = recognition.status(cfg, now, now.minus(STALE_AFTER));
        }
        Map<String, Object> out = new LinkedHashMap<>();
        Instant at;
        int posted;
        String error;
        synchronized (this) {
            at = runAt;
            posted = lastPosted;
            error = lastError;
        }
        out.put("ok", balanced[0] && books.problem == null && c[2] == 0 && c[4] == 0 && c[5] == 0 && c[8] == 0 && error.isEmpty() && recog.dueStale == 0);
        String[] names = {"journals", "missingPurchases", "missingPurchasesStale", "missingRefunds", "missingRefundsStale", "missingReversals"};
        for (int i = 0; i < names.length; i++) out.put(names[i], c[i]);
        out.put("unbalanced", c[8]);
        out.put("totals", totals);
        out.put("skippedFree", c[6]);
        out.put("skippedNoPrice", c[7]);
        out.put("noCountry", c[9]);
        out.put("recognitionDue", recog.due);
        out.put("recognitionDueStale", recog.dueStale);
        out.put("recognitionUnknown", recog.unknown);
        if (at != null) out.put("lastRunAt", IapLedger.stamp(at));
        out.put("lastPosted", posted);
        if (!error.isEmpty()) out.put("lastError", error);
        out.put("config", config);
        return out;
    }

    /** 점검 결과에서 사람이 봐야 하는 것을 고른다 */
    @SuppressWarnings("unchecked")
    static List<IapAlertEvent> alertsOf(Map<String, Object> h) {
        List<IapAlertEvent> out = new ArrayList<>();
        Map<String, Object> config = (Map<String, Object>) h.get("config");
        if (config.get("problem") != null) out.add(new IapAlertEvent("ledger:config", (String) config.get("problem")));
        long purchases = num(h, "missingPurchasesStale"), refunds = num(h, "missingRefundsStale"), reversals = num(h, "missingReversals"),
                recognitions = num(h, "recognitionDueStale");
        long n = purchases + refunds + reversals + recognitions;
        if (n > 0) {
            out.add(new IapAlertEvent("ledger:missing", "ledger is missing " + n + " journals for over 1h (purchases=" + purchases + " refunds=" + refunds
                    + " reversals=" + reversals + " recognitions=" + recognitions + ", see /admin/iap/ledger/health)"));
        }
        long currencies = ((List<Map<String, Object>>) h.get("totals")).stream().filter(t -> !t.get("debitMilli").equals(t.get("creditMilli"))).count();
        if (num(h, "unbalanced") > 0 || currencies > 0) {
            out.add(new IapAlertEvent("ledger:unbalanced", "ledger is unbalanced: " + num(h, "unbalanced") + " journals, " + currencies + " currencies (debit != credit)"));
        }
        if (h.get("lastError") != null) out.add(new IapAlertEvent("ledger:error", "ledger step failed: " + h.get("lastError")));
        return out;
    }

    private static long num(Map<String, Object> h, String key) { return ((Number) h.get(key)).longValue(); }
}
