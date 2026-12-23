package io.github.dj258255.iapkit;

import com.fasterxml.jackson.core.JsonProcessingException;
import java.time.Instant;
import java.time.LocalDate;
import java.time.format.DateTimeFormatter;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.function.BooleanSupplier;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;

/**
 * 달 마감, 다시 열기, 검토, 보관 삭제 보류와 시산표(Go판 period.go).
 *
 * <ul>
 *   <li>마감: 그 달이 끝났고, 앞 달이 모두 닫혀 있고, 그 달까지의 분개가 다 적혔을 때만. 그때의 시산표를 남긴다</li>
 *   <li>다시 열기: 사유 필수. 그 달과 뒤의 닫힌 달이 함께 열린다</li>
 *   <li>검토: 닫힌 달만, 한 번. 운영자 이름이 있으면 마감한 사람과 다른 사람</li>
 *   <li>상태를 바꾸는 일은 advisory lock 하나로 차례로 서고, 모두 iap_period_log에 남는다</li>
 * </ul>
 */
class IapPeriods {
    private static final Logger log = LoggerFactory.getLogger(IapPeriods.class);
    static final DateTimeFormatter MONTH = DateTimeFormatter.ofPattern("yyyy-MM");

    private final IapBooks books;
    private final IapJournal journal;
    private final IapRecognition recognition;

    IapPeriods(IapBooks books, IapJournal journal, IapRecognition recognition) {
        this.books = books;
        this.journal = journal;
        this.recognition = recognition;
    }

    static IapApiException notClosed() { return IapService.api(409, "ledger_period_open", "닫힌 달이 아니에요"); }

    static IapApiException reasonRequired() { return IapService.api(400, "ledger_reason_required", "사유를 적어 주세요"); }

    // ---- 시산표 ----

    /** 달 p(1일)의 시산표(적힌 달 기준). JSON 모양은 Go판 iapTrialBalance와 같다 */
    Map<String, Object> trialBalance(LocalDate p) {
        List<Map<String, Object>> rows = new ArrayList<>();
        Map<String, long[]> totals = new LinkedHashMap<>(); // debit, credit, opening, closing
        books.sql.each("""
                SELECT j.currency, l.account,
                    coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE j.period < ?), 0)::bigint,
                    coalesce(sum(l.debit_milli) FILTER (WHERE j.period = ?), 0)::bigint,
                    coalesce(sum(l.credit_milli) FILTER (WHERE j.period = ?), 0)::bigint
                FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
                WHERE j.period <= ? GROUP BY 1, 2 ORDER BY 1, 2""", rs -> {
            long opening = rs.getLong(3), debit = rs.getLong(4), credit = rs.getLong(5), closing = opening + debit - credit;
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("currency", rs.getString(1));
            m.put("account", rs.getString(2));
            m.put("openingMilli", opening);
            m.put("debitMilli", debit);
            m.put("creditMilli", credit);
            m.put("closingMilli", closing);
            rows.add(m);
            long[] t = totals.computeIfAbsent(rs.getString(1), k -> new long[4]);
            t[0] += debit;
            t[1] += credit;
            t[2] += opening;
            t[3] += closing;
        }, p, p, p, p);
        boolean[] balanced = {true};
        List<Map<String, Object>> out = new ArrayList<>();
        totals.forEach((currency, t) -> {
            boolean ok = t[0] == t[1] && t[2] == 0 && t[3] == 0;
            balanced[0] &= ok;
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("currency", currency);
            m.put("debitMilli", t[0]);
            m.put("creditMilli", t[1]);
            m.put("openingMilli", t[2]);
            m.put("closingMilli", t[3]);
            m.put("balanced", ok);
            out.add(m);
        });
        Map<String, Object> tb = new LinkedHashMap<>();
        tb.put("period", MONTH.format(p));
        tb.put("rows", rows);
        tb.put("totals", out);
        tb.put("balanced", balanced[0]);
        tb.put("journals", books.sql.count("SELECT count(*) FROM iap_journal WHERE period = ?", p));
        return tb;
    }

    /** 마감할 때 남긴 시산표(JSON 글 그대로). 없으면 null */
    String snapshot(LocalDate p) {
        return books.sql.first("SELECT snapshot::text FROM iap_periods WHERE period = ? AND snapshot IS NOT NULL", (rs, i) -> rs.getString(1), p);
    }

    // ---- 마감 ----

    /** 상태를 바꾸는 일을 차례로 세운다 */
    private void lock() {
        books.sql.query("SELECT pg_advisory_xact_lock(hashtextextended('iapkit.ledger.periods', 0))", (rs, i) -> 0);
    }

    /** 달 p 끝까지 일어난 일 가운데 적히지 않은 분개의 수 */
    Map<String, Object> closeCheck(IapLedgerConfig cfg, LocalDate p) {
        Instant end = cfg.monthEnd(p);
        String has = IapJournal.HAS_PURCHASE, open = IapJournal.OPEN_REFUND;
        Map<String, Object> out = books.sql.first("SELECT count(*) FILTER (WHERE NOT " + has + " AND src.purchased_at < ?),"
                + " count(*) FILTER (WHERE src.state = 'revoked' AND src.revoked_at < ? AND " + has + " AND NOT " + open + "),"
                + " count(*) FILTER (WHERE src.state = 'paid' AND " + open + ")"
                + " FROM " + IapJournal.SOURCE + " src WHERE " + IapJournal.POSTABLE, (rs, i) -> {
            Map<String, Object> m = new LinkedHashMap<>();
            m.put("purchases", rs.getInt(1));
            m.put("refunds", rs.getInt(2));
            m.put("reversals", rs.getInt(3));
            return m;
        }, end, end);
        out.put("recognitions", recognition.status(cfg, end, end).due);
        return out;
    }

    /**
     * 달 p를 닫고 닫은 순간의 시산표를 준다. 먼저 빠진 분개를 채우고, 잠금을 잡은 뒤 다시 세어 0일 때만 닫는다.
     * 빠진 것이 있으면 409 ledger_not_ready와 missing
     */
    Map<String, Object> close(LocalDate p, String actor, String reason) {
        IapLedgerConfig cfg = books.requireConfig();
        if (books.now().isBefore(cfg.monthEnd(p))) throw IapService.api(409, "ledger_period_not_ended", "아직 끝나지 않은 달은 마감할 수 없어요");
        catchUp(); // 정기 처리를 기다리지 않고 지금 채운다(실패는 아래 확인이 센다)
        Map<String, Object> tb = books.longTx(() -> {
            lock();
            if (books.sql.count("SELECT count(*) FROM iap_periods WHERE period < ? AND state <> 'closed'", p) > 0) {
                throw IapService.api(409, "ledger_previous_open", "앞 달이 모두 닫혀 있어야 이 달을 마감할 수 있어요");
            }
            // INSERT … ON CONFLICT DO UPDATE라 넣기가 막 만든(커밋 전) 달 줄과도 차례로 선다
            String closed = books.sql.first("""
                    INSERT INTO iap_periods (period, state, closed_at, closed_by) VALUES (?, 'closed', now(), ?)
                    ON CONFLICT (period) DO UPDATE SET state = 'closed', closed_at = now(), closed_by = ?, reviewed_at = NULL, reviewed_by = NULL
                    WHERE iap_periods.state = 'open' RETURNING period""", (rs, i) -> rs.getString(1), p, actor, actor);
            if (closed == null) throw IapService.api(409, "ledger_period_closed", "이미 닫힌 달이에요");
            // 진행 중이던 넣기가 다 커밋된 뒤 다시 센다(READ COMMITTED라 새 문장에 보인다)
            Map<String, Object> missing = closeCheck(cfg, p);
            if (missing.values().stream().mapToLong(v -> ((Number) v).longValue()).sum() > 0) {
                throw new IapApiException(409, "ledger_not_ready", "아직 적히지 않은 분개가 있어 마감할 수 없어요. 잠시 뒤 다시 시도하거나 장부 건강을 확인해 주세요",
                        Map.of("missing", missing));
            }
            Map<String, Object> t = trialBalance(p);
            String snap;
            try {
                snap = books.svc.json().writeValueAsString(t);
            } catch (JsonProcessingException e) {
                throw new IllegalStateException(e);
            }
            books.sql.update("UPDATE iap_periods SET snapshot = ?::jsonb WHERE period = ?", snap, p);
            books.sql.update("INSERT INTO iap_period_log (period, action, actor, reason, snapshot) VALUES (?, 'close', ?, nullif(?, ''), ?::jsonb)",
                    p, actor, reason, snap);
            return t;
        });
        log.info("iap ledger period closed: period={} actor={} journals={}", tb.get("period"), actor, tb.get("journals"));
        return tb;
    }

    private void catchUp() {
        long deadline = System.nanoTime() + 20_000_000_000L;
        BooleanSupplier stop = () -> System.nanoTime() >= deadline;
        books.deadline.set(deadline);
        try {
            IapJournal.Fill f = journal.fill(0, 0, stop);
            if (f.error != null) log.warn("iap ledger close: fill before close: {}", f.error.getMessage());
            IapRecognition.Result r = recognition.recognize(IapRecognition.Cursor.START, 0, stop);
            if (r.error != null) log.warn("iap ledger close: recognition before close: {}", r.error.getMessage());
        } catch (RuntimeException e) {
            log.warn("iap ledger close: fill before close: {}", IapJournal.safeMessage(e));
        } finally {
            books.deadline.remove();
        }
    }

    /** 달 p와 그 뒤의 닫힌 달을 모두 연다. 연 달들을 준다 */
    List<String> reopen(LocalDate p, String actor, String reason) {
        if (reason.isEmpty()) throw reasonRequired();
        List<String> out = books.longTx(() -> {
            lock();
            String state = books.sql.first("SELECT state FROM iap_periods WHERE period = ?", (rs, i) -> rs.getString(1), p);
            if (!"closed".equals(state)) throw notClosed();
            List<LocalDate> periods = books.sql.query("""
                    UPDATE iap_periods SET state = 'open', closed_at = NULL, closed_by = NULL, reviewed_at = NULL, reviewed_by = NULL, snapshot = NULL
                    WHERE period >= ? AND state = 'closed' RETURNING period""", (rs, i) -> rs.getObject(1, LocalDate.class), p);
            periods.sort(null);
            List<String> months = new ArrayList<>();
            for (LocalDate m : periods) {
                books.sql.update("INSERT INTO iap_period_log (period, action, actor, reason) VALUES (?, 'reopen', ?, ?)", m, actor, reason);
                months.add(MONTH.format(m));
            }
            return months;
        });
        log.info("iap ledger period reopened: periods={} actor={}", out, actor);
        return out;
    }

    /**
     * 닫힌 달을 검토했다고 남긴다. named면 마감한 사람과 같은 이름을 거절한다. "마감한 사람과 다른 사람"을 확인했는지 준다:
     * 검토자에게 이름이 있고 마감한 사람이 예약된 "admin"(이름 없음)이 아닐 때만 참이다
     */
    boolean review(LocalDate p, String actor, boolean named, String note) {
        return books.longTx(() -> {
            lock();
            String[] row = books.sql.first("SELECT state, closed_by, reviewed_at::text FROM iap_periods WHERE period = ?",
                    (rs, i) -> new String[] {rs.getString(1), rs.getString(2), rs.getString(3)}, p);
            if (row == null || !row[0].equals("closed")) throw notClosed();
            if (row[2] != null) throw IapService.api(409, "ledger_already_reviewed", "이미 검토한 달이에요");
            if (named && actor.equals(row[1])) throw IapService.api(409, "ledger_same_reviewer", "마감한 사람과 다른 사람이 검토해야 해요");
            books.sql.update("UPDATE iap_periods SET reviewed_at = now(), reviewed_by = ? WHERE period = ?", actor, p);
            books.sql.update("INSERT INTO iap_period_log (period, action, actor, reason) VALUES (?, 'review', ?, nullif(?, ''))", p, actor, note);
            return named && !"admin".equalsIgnoreCase(row[1]);
        });
    }

    /** 보관 삭제 보류를 걸거나(until) 푼다(null). 달 줄이 없으면 404 */
    void hold(LocalDate p, LocalDate until, String actor, String reason) {
        books.longTx(() -> {
            lock();
            if (books.sql.update("UPDATE iap_periods SET purge_hold_until = ?::date WHERE period = ?", until, p) == 0) {
                throw books.svc.keyed(404, "not_found", "not_found");
            }
            books.sql.update("INSERT INTO iap_period_log (period, action, actor, reason, hold_until) VALUES (?, 'hold', ?, ?, ?::date)", p, actor, reason, until);
            return null;
        });
        log.info("iap ledger period purge hold: period={} until={} actor={}", MONTH.format(p), until, actor);
    }

    /** 달 목록과 기록, 다음에 닫을 달의 마감 점검 */
    Map<String, Object> list() {
        IapLedgerConfig cfg = books.requireConfig();
        List<Map<String, Object>> items = books.sql.rows("""
                SELECT to_char(p.period, 'YYYY-MM') AS period, p.state, p.closed_at AS "closedAt", p.closed_by AS "closedBy",
                    p.reviewed_at AS "reviewedAt", p.reviewed_by AS "reviewedBy", (p.snapshot IS NOT NULL) AS "hasSnapshot",
                    (SELECT count(*) FROM iap_journal j WHERE j.period = p.period) AS journals,
                    to_char(p.purge_hold_until, 'YYYY-MM-DD') AS "holdUntil"
                FROM iap_periods p ORDER BY p.period DESC""");
        List<Map<String, Object>> history = books.sql.rows("""
                SELECT id, to_char(period, 'YYYY-MM') AS period, action, actor, reason, to_char(hold_until, 'YYYY-MM-DD') AS "holdUntil", at
                FROM iap_period_log ORDER BY id DESC LIMIT 200""");
        LocalDate[] range = books.sql.first("SELECT min(period) FILTER (WHERE state = 'open'), max(period) FILTER (WHERE state = 'closed') FROM iap_periods",
                (rs, i) -> new LocalDate[] {rs.getObject(1, LocalDate.class), rs.getObject(2, LocalDate.class)});
        LocalDate next = range[0] != null ? range[0] : range[1] != null ? range[1].plusMonths(1) : null;
        Map<String, Object> check = null;
        if (next != null) {
            boolean ended = !books.now().isBefore(cfg.monthEnd(next));
            check = new LinkedHashMap<>();
            check.put("period", MONTH.format(next));
            check.put("ended", ended);
            check.put("missing", ended ? closeCheck(cfg, next) : null);
        }
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("timezone", cfg.tz);
        out.put("current", MONTH.format(cfg.period(books.now())));
        out.put("firstOpen", range[0] == null ? null : MONTH.format(range[0]));
        out.put("items", items);
        out.put("log", history);
        out.put("closeCheck", check);
        return out;
    }
}
