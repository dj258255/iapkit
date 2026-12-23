package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import jakarta.servlet.http.HttpServletRequest;
import java.nio.charset.StandardCharsets;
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
    private final IapBooks books;
    private final IapBooksJob job;
    private final IapAdminCheck admin;
    private final IapAdminName names;
    private final ObjectMapper json;
    private final IapPeriods periods;

    IapLedgerAdminController(IapBooks books, IapBooksJob job, IapAdminCheck admin, IapAdminName names, ObjectMapper json) {
        this.books = books;
        this.job = job;
        this.admin = admin;
        this.names = names;
        this.json = json;
        this.periods = new IapPeriods(books, job.journal, job.recognition);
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
}
