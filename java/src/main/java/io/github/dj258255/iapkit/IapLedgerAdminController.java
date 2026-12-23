package io.github.dj258255.iapkit;

import jakarta.servlet.http.HttpServletRequest;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.RestController;

/**
 * 회계 장부의 운영자 경로(Go판 admin_journal.go). 운영자가 아니면 404, 운영자인데 ledger 모듈이 없으면 404 iap_module_off.
 */
@RestController
public class IapLedgerAdminController {
    private final IapBooks books;
    private final IapBooksJob job;
    private final IapAdminCheck admin;

    IapLedgerAdminController(IapBooks books, IapBooksJob job, IapAdminCheck admin) {
        this.books = books;
        this.job = job;
        this.admin = admin;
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
}
