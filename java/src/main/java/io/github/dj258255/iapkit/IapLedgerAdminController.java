package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import jakarta.servlet.http.HttpServletRequest;
import java.nio.charset.StandardCharsets;
import java.security.SecureRandom;
import java.time.Instant;
import java.time.OffsetDateTime;
import java.util.ArrayList;
import java.util.HexFormat;
import java.util.List;
import java.util.regex.Pattern;
import java.time.LocalDate;
import java.time.ZoneOffset;
import java.time.format.DateTimeParseException;
import java.util.LinkedHashMap;
import java.util.Map;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

/**
 * 회계 장부의 운영자 경로(Go판 admin_journal.go). 운영자가 아니면 404, 운영자인데 ledger 모듈이 없으면 404 iap_module_off.
 */
@RestController
public class IapLedgerAdminController {
    private static final SecureRandom RANDOM = new SecureRandom();

    private final IapBooks books;
    private final IapBooksJob job;
    private final IapAdminCheck admin;
    private final IapAdminName names;
    private final ObjectMapper json;
    private final IapPeriods periods;
    private final IapReports reports;

    IapLedgerAdminController(IapBooks books, IapBooksJob job, IapAdminCheck admin, IapAdminName names, ObjectMapper json) {
        this.books = books;
        this.job = job;
        this.admin = admin;
        this.names = names;
        this.json = json;
        this.periods = new IapPeriods(books, job.journal, job.recognition);
        this.reports = new IapReports(books, job.recognition);
    }

    private void require(HttpServletRequest req) {
        books.requireAdmin(admin, req);
    }

    private static ResponseEntity<Object> ok(Object body) {
        return ResponseEntity.ok().contentType(MediaType.APPLICATION_JSON).body(body);
    }

    /** 장부의 완전성 점검. GET /admin/iap/ledger/health */
    @GetMapping("/admin/iap/ledger/health")
    ResponseEntity<Object> health(HttpServletRequest req) {
        require(req);
        return ok(job.check());
    }

    /** 달 목록과 마감 기록. GET /admin/iap/ledger/periods */
    @GetMapping("/admin/iap/ledger/periods")
    ResponseEntity<Object> periods(HttpServletRequest req) {
        require(req);
        return ok(periods.list());
    }

    /**
     * 마감, 다시 열기, 검토. POST /admin/iap/ledger/periods/{period}/close, /reopen, /review. 본문 {"reason"}(reopen만 필수).
     * 검토 응답의 separationChecked는 "마감한 사람과 다른 사람" 조건을 확인했는지다(검토자나 마감한 사람의 이름이 없으면 false).
     */
    @PostMapping("/admin/iap/ledger/periods/{period}/{action}")
    ResponseEntity<Object> periodAction(HttpServletRequest req, @PathVariable("period") String period, @PathVariable("action") String action) {
        if (!action.equals("close") && !action.equals("reopen") && !action.equals("review") && !action.equals("hold")) {
            throw books.svc.keyed(404, "not_found", "not_found");
        }
        require(req);
        LocalDate p = IapAdminInput.month(period);
        if (p == null) throw IapAdminInput.bad();
        if (action.equals("hold")) return hold(req, p);
        String reason = IapAdminInput.reason(IapAdminInput.text(IapAdminInput.body(req, json, true), "reason"));
        IapAdminName.Name actor = IapAdminName.resolve(names, req);
        Map<String, Object> out = new LinkedHashMap<>();
        switch (action) {
            case "close" -> {
                Map<String, Object> tb = periods.close(p, actor.name(), reason);
                out.put("period", tb.get("period"));
                out.put("state", "closed");
                out.put("closedBy", actor.name());
                out.put("trialBalance", tb);
            }
            case "reopen" -> out.put("reopened", periods.reopen(p, actor.name(), reason));
            default -> {
                boolean separated = periods.review(p, actor.name(), actor.named(), reason);
                out.put("period", IapPeriods.MONTH.format(p));
                out.put("reviewedBy", actor.name());
                out.put("separationChecked", separated);
            }
        }
        return ok(out);
    }

    /**
     * 보관 삭제 보류를 걸거나 푼다. 본문 {"until": "YYYY-MM-DD" | null, "reason"}. 사유 필수, until은 오늘(UTC)보다 늦어야 한다.
     */
    private ResponseEntity<Object> hold(HttpServletRequest req, LocalDate p) {
        JsonNode body = IapAdminInput.body(req, json, false);
        String reason = IapAdminInput.reason(IapAdminInput.text(body, "reason"));
        if (reason.isEmpty()) throw IapPeriods.reasonRequired();
        LocalDate until = null;
        JsonNode u = body.get("until");
        if (u != null && !u.isNull()) {
            if (!u.isTextual() || !u.textValue().matches("\\d{4}-\\d{2}-\\d{2}")) throw IapAdminInput.bad();
            try {
                until = LocalDate.parse(u.textValue());
            } catch (DateTimeParseException e) {
                throw IapAdminInput.bad();
            }
            if (!until.isAfter(LocalDate.now(ZoneOffset.UTC))) throw IapAdminInput.bad();
        }
        periods.hold(p, until, IapAdminName.resolve(names, req).name(), reason);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("period", IapPeriods.MONTH.format(p));
        out.put("holdUntil", until == null ? null : until.toString());
        return ok(out);
    }

    /** 한 달의 시산표. GET /admin/iap/ledger/trial-balance?period=YYYY-MM[&snapshot=1](snapshot은 마감할 때 남긴 것) */
    @GetMapping("/admin/iap/ledger/trial-balance")
    ResponseEntity<Object> trialBalance(HttpServletRequest req, @RequestParam(name = "period", required = false) String period,
                                        @RequestParam(name = "snapshot", required = false, defaultValue = "") String snapshot) {
        require(req);
        LocalDate p = IapAdminInput.month(period);
        if (p == null || !(snapshot.isEmpty() || snapshot.equals("1"))) throw IapAdminInput.bad();
        if (snapshot.isEmpty()) return ok(periods.trialBalance(p));
        String saved = periods.snapshot(p);
        if (saved == null) throw books.svc.keyed(404, "not_found", "not_found");
        return ok(saved.getBytes(StandardCharsets.UTF_8));
    }

    private static IapApiException bad() { return IapAdminInput.bad(); }

    private static final Pattern RFC3339 = Pattern.compile("\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}(\\.\\d+)?(Z|[+-]\\d{2}:\\d{2})");

    /** 분개 목록. GET /admin/iap/ledger/journal. 번호가 큰 순, next를 before로 주면 다음 쪽, limit 1~500(기본 100) */
    @GetMapping("/admin/iap/ledger/journal")
    ResponseEntity<Object> journal(HttpServletRequest req, @RequestParam Map<String, String> q) {
        require(req);
        List<String> where = new ArrayList<>();
        List<Object> args = new ArrayList<>();
        String v = q.getOrDefault("period", "");
        if (!v.isEmpty()) {
            LocalDate p = IapAdminInput.month(v);
            if (p == null) throw bad();
            where.add("j.period = ?");
            args.add(p);
        }
        oneOf(q, where, args, "kind", "j.kind", IapReports.KINDS);
        oneOf(q, where, args, "route", "j.route", List.of("apple", "google"));
        oneOf(q, where, args, "basis", "j.basis", List.of("estimated", "confirmed"));
        for (String[] range : new String[][] {{"from", " >= ?"}, {"to", " < ?"}}) {
            String t = q.getOrDefault(range[0], "");
            if (t.isEmpty()) continue;
            if (!RFC3339.matcher(t).matches()) throw bad();
            try {
                args.add(OffsetDateTime.parse(t).toInstant());
            } catch (DateTimeParseException e) {
                throw bad();
            }
            where.add("j.occurred_at" + range[1]);
        }
        String account = q.getOrDefault("account", "");
        if (!account.isEmpty()) {
            if (!IapJournal.ACCOUNTS.contains(account)) throw bad();
            where.add("EXISTS (SELECT 1 FROM iap_journal_lines l WHERE l.journal_id = j.id AND l.account = ?)");
            args.add(account);
        }
        String product = q.getOrDefault("product", "");
        if (!product.isEmpty()) {
            if (product.length() > 200 || !IapAdminController.validOrder(product)) throw bad();
            where.add("j.product_id = ?");
            args.add(product);
        }
        String purchase = q.getOrDefault("purchase", "");
        if (!purchase.isEmpty()) {
            String[] txn = reports.transaction(positive(purchase));
            if (txn == null) {
                Map<String, Object> none = new LinkedHashMap<>();
                none.put("items", List.of());
                none.put("next", null);
                return ok(none);
            }
            where.add("j.route = ?");
            args.add(txn[0]);
            where.add("j.transaction_id = ?");
            args.add(txn[1]);
        }
        int limit = limit(q.getOrDefault("limit", ""), 100);
        String before = q.getOrDefault("before", "");
        if (!before.isEmpty()) {
            where.add("j.id < ?");
            args.add(positive(before));
        }
        return ok(reports.journal(where, args, limit));
    }

    private static void oneOf(Map<String, String> q, List<String> where, List<Object> args, String name, String column, List<String> allowed) {
        String v = q.getOrDefault(name, "");
        if (v.isEmpty()) return;
        if (!allowed.contains(v)) throw bad();
        where.add(column + " = ?");
        args.add(v);
    }

    private static long positive(String v) {
        try {
            long n = Long.parseLong(v);
            if (n > 0) return n;
        } catch (NumberFormatException e) {
            // 아래에서 400
        }
        throw bad();
    }

    private static int limit(String v, int fallback) {
        if (v.isEmpty()) return fallback;
        long n = positive(v);
        if (n > 500) throw bad();
        return (int) n;
    }

    /** 분개 하나. GET /admin/iap/ledger/journal/{id} */
    @GetMapping("/admin/iap/ledger/journal/{id}")
    ResponseEntity<Object> journalOne(HttpServletRequest req, @PathVariable("id") String id) {
        require(req);
        Map<String, Object> out = reports.journalOne(positive(id));
        if (out == null) throw books.svc.keyed(404, "not_found", "not_found");
        return ok(out);
    }

    /** 계정별 원장. GET /admin/iap/ledger/accounts/{account}?period=YYYY-MM&currency=XXX[&limit=&after=] */
    @GetMapping("/admin/iap/ledger/accounts/{account}")
    ResponseEntity<Object> account(HttpServletRequest req, @PathVariable("account") String account, @RequestParam Map<String, String> q) {
        require(req);
        LocalDate p = IapAdminInput.month(q.get("period"));
        String currency = q.getOrDefault("currency", "");
        if (p == null || !IapJournal.ACCOUNTS.contains(account) || !IapAdminInput.CURRENCY.matcher(currency).matches()) throw bad();
        int limit = limit(q.getOrDefault("limit", ""), 200);
        String v = q.getOrDefault("after", "");
        long after = v.isEmpty() ? 0 : positive(v);
        return ok(books.snapshot(() -> reports.accountLedger(account, p, currency, after, limit).view()));
    }

    /** 총계정원장(계정 × 달). GET /admin/iap/ledger/general?year=YYYY&currency=XXX */
    @GetMapping("/admin/iap/ledger/general")
    ResponseEntity<Object> general(HttpServletRequest req, @RequestParam Map<String, String> q) {
        require(req);
        String year = q.getOrDefault("year", ""), currency = q.getOrDefault("currency", "");
        if (!year.matches("\\d{4}") || Integer.parseInt(year) < 1970 || !IapAdminInput.CURRENCY.matcher(currency).matches()) throw bad();
        return ok(books.snapshot(() -> reports.generalLedger(Integer.parseInt(year), currency)));
    }

    /** 월 요약. GET /admin/iap/ledger/summary?[from=YYYY-MM&to=YYYY-MM](기본 지금 달까지 12달, 최대 120달) */
    @GetMapping("/admin/iap/ledger/summary")
    ResponseEntity<Object> summary(HttpServletRequest req, @RequestParam Map<String, String> q) {
        require(req);
        IapLedgerConfig cfg = books.requireConfig();
        String t = q.getOrDefault("to", ""), f = q.getOrDefault("from", "");
        LocalDate to = t.isEmpty() ? cfg.period(books.now()) : IapAdminInput.month(t);
        if (to == null) throw bad();
        LocalDate from = f.isEmpty() ? to.minusMonths(11) : IapAdminInput.month(f);
        if (from == null || from.isAfter(to) || from.plusMonths(120).isBefore(to)) throw bad();
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("timezone", cfg.tz);
        out.put("from", IapPeriods.MONTH.format(from));
        out.put("to", IapPeriods.MONTH.format(to));
        out.put("items", reports.summary(from, to));
        return ok(out);
    }

    /** 이연수익 표. GET /admin/iap/ledger/deferred */
    @GetMapping("/admin/iap/ledger/deferred")
    ResponseEntity<Object> deferred(HttpServletRequest req) {
        require(req);
        return ok(reports.deferred());
    }

    /** 한 달의 장부 CSV(UTF-8 BOM). GET /admin/iap/ledger/export?period=YYYY-MM&kind=totals|lines|account[&account=&currency=] */
    @GetMapping("/admin/iap/ledger/export")
    ResponseEntity<Object> export(HttpServletRequest req, @RequestParam Map<String, String> q) {
        require(req);
        IapLedgerConfig cfg = books.requireConfig();
        LocalDate p = IapAdminInput.month(q.get("period"));
        String kind = q.getOrDefault("kind", "");
        if (kind.isEmpty()) kind = "totals";
        if (p == null || !(kind.equals("totals") || kind.equals("lines") || kind.equals("account"))) throw bad();
        String name = kind, account = q.getOrDefault("account", ""), currency = q.getOrDefault("currency", "");
        List<String[]> records;
        switch (kind) {
            case "account" -> {
                if (!IapJournal.ACCOUNTS.contains(account) || !IapAdminInput.CURRENCY.matcher(currency).matches()) throw bad();
                name = "account-" + account + "-" + currency;
                records = reports.accountCsv(cfg, books.snapshot(() -> reports.accountLedger(account, p, currency, 0, 0)));
            }
            case "totals" -> records = reports.totalsCsv(periods.trialBalance(p));
            default -> records = reports.linesCsv(cfg, p);
        }
        return ResponseEntity.ok()
                .header("Content-Type", "text/csv; charset=utf-8")
                .header("Content-Disposition", "attachment; filename=\"iap-ledger-" + IapPeriods.MONTH.format(p) + "-" + name + ".csv\"")
                .body(("\uFEFF" + IapReports.csv(records)).getBytes(StandardCharsets.UTF_8));
    }

    /**
     * 사람이 적는 조정 분개. POST /admin/iap/ledger/adjustments
     * 본문 {"period", "currency", "reason", "basis", "requestId", "lines": [{"account", "debitMilli", "creditMilli"}]}.
     * 열린 달에만 적고 거래에 묶지 않는다. 같은 requestId로 이미 적혔으면 200 posted=false
     */
    @PostMapping("/admin/iap/ledger/adjustments")
    ResponseEntity<Object> adjustment(HttpServletRequest req) {
        require(req);
        IapLedgerConfig cfg = books.requireConfig();
        JsonNode body = IapAdminInput.body(req, json, false);
        String month = IapAdminInput.text(body, "period"), currency = IapAdminInput.text(body, "currency"),
                basis = IapAdminInput.text(body, "basis"), requestId = IapAdminInput.text(body, "requestId");
        String reason = IapAdminInput.text(body, "reason").strip();
        if (reason.isEmpty()) throw IapPeriods.reasonRequired();
        JsonNode lines = body.path("lines");
        if (reason.codePointCount(0, reason.length()) > 500 || !IapAdminInput.CURRENCY.matcher(currency).matches() || !lines.isArray()
                || lines.size() < 2 || lines.size() > 50 || requestId.getBytes(StandardCharsets.UTF_8).length > 64
                || (!requestId.isEmpty() && !IapAdminController.validOrder(requestId))) {
            throw bad();
        }
        if (basis.isEmpty()) basis = "estimated";
        if (!basis.equals("estimated") && !basis.equals("confirmed")) throw bad();
        Instant now = books.now();
        LocalDate current = cfg.period(now), p = IapAdminInput.month(month);
        if (p == null || p.isAfter(current)) throw bad();
        long unit = IapLedgerConfig.currencyUnit(currency), debit = 0, credit = 0;
        boolean odd = false;
        List<IapJournal.Line> out = new ArrayList<>();
        for (JsonNode l : lines) {
            if (!l.isObject()) throw bad();
            String account = IapAdminInput.text(l, "account");
            long d = IapAdminInput.number(l, "debitMilli"), c = IapAdminInput.number(l, "creditMilli");
            if (!IapJournal.ACCOUNTS.contains(account) || d < 0 || c < 0 || (d > 0) == (c > 0) || d > IapLedgerConfig.MAX_PRICE || c > IapLedgerConfig.MAX_PRICE) {
                throw bad();
            }
            odd |= d % unit != 0 || c % unit != 0;
            debit += d;
            credit += c;
            out.add(new IapJournal.Line(account, d, c));
        }
        if (odd) throw IapService.api(400, "ledger_amount_unit", "금액은 그 통화의 최소 단위(원, 센트 등)로 적어 주세요");
        if (debit != credit) throw IapService.api(400, "ledger_unbalanced", "차변 합과 대변 합이 같아야 해요");
        if (requestId.isEmpty()) {
            byte[] b = new byte[16];
            RANDOM.nextBytes(b);
            requestId = HexFormat.of().formatHex(b);
        }
        IapJournal.Entry e = new IapJournal.Entry("adjustment:" + requestId, "adjustment");
        e.currency = currency;
        e.occurredAt = p.isBefore(current) ? cfg.monthEnd(p).minusSeconds(1) : now;
        e.basis = basis;
        e.memo = reason;
        e.actor = IapAdminName.resolve(names, req).name();
        e.lines = out;
        e.strict = true;
        Map<String, Object> result = new LinkedHashMap<>();
        int status = books.inTx(() -> {
            Long id = job.journal.insert(e);
            if (id != null) {
                result.put("id", id);
                result.put("period", IapPeriods.MONTH.format(p));
                result.put("posted", true);
                return 201;
            }
            books.sql.each("SELECT id, period FROM iap_journal WHERE event_key = ?", rs -> {
                result.put("id", rs.getLong(1));
                result.put("period", IapPeriods.MONTH.format(rs.getObject(2, LocalDate.class)));
            }, e.key);
            result.put("posted", false);
            return 200;
        });
        return ResponseEntity.status(status).contentType(MediaType.APPLICATION_JSON).body(result);
    }
}
