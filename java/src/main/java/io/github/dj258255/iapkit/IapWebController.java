package io.github.dj258255.iapkit;

import io.github.dj258255.iapkit.pay.PaymentProvider;
import jakarta.servlet.http.HttpServletRequest;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.springframework.http.HttpHeaders;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.DeleteMapping;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RestController;

/** 스토어 밖 결제의 HTTP 경로(spec.md 16.7). 공급자 빈이 없거나 web 모듈이 없으면 없는 경로다 */
@RestController
public class IapWebController {
    private static final int LIST_MAX = 100;
    private static final String ADMIN_COLS = "p.id, p.route, p.order_id, p.user_id::text AS user_id, p.product_id, p.target, p.units, p.env, p.amount, p.currency,"
            + " p.state, p.provider_state, p.provider_key, p.canceled_amount, p.purchase_id, p.expires_at, p.deposit_due, p.created_at, p.updated_at";

    private final IapService svc;
    private final IapWeb web;
    /** 본문 읽기(크기 제한)와 로그인 사용자 확인을 함께 쓴다 */
    private final IapController base;
    private final IapAdminCheck admin;
    private final IapAdminName names;

    IapWebController(IapService svc, IapWeb web, IapController base, IapAdminCheck admin, IapAdminName names) {
        this.svc = svc;
        this.web = web;
        this.base = base;
        this.admin = admin;
        this.names = names;
    }

    private IapApiException notFound() { return svc.keyed(404, "not_found", "not_found"); }

    private boolean isAdmin(HttpServletRequest req) { return IapAdminGate.allowed(admin, req); }

    private void on(HttpServletRequest req) {
        if (web.providers.isEmpty()) throw notFound();
        if (!web.moduleOn()) {
            if (!isAdmin(req)) throw notFound();
            throw IapService.api(404, "iap_module_off", "선택 모듈 web가 깔리지 않았다");
        }
    }

    private static ResponseEntity<Object> reply(IapReply r) {
        return ResponseEntity.status(r.status()).contentType(MediaType.APPLICATION_JSON).body(r.body());
    }

    @PostMapping("/iap/web/checkout")
    ResponseEntity<Object> checkout(HttpServletRequest req) {
        on(req);
        Object user = base.user(req);
        return reply(web.pay.checkout(user, base.decode(req, IapWebPay.CheckoutBody.class)));
    }

    @PostMapping("/iap/web/confirm")
    ResponseEntity<Object> confirm(HttpServletRequest req) {
        on(req);
        Object user = base.user(req);
        return reply(web.pay.confirm(user, base.decode(req, IapWebPay.ConfirmBody.class)));
    }

    @PostMapping("/iap/notifications/{route}")
    ResponseEntity<Object> webhook(@PathVariable("route") String route, HttpServletRequest req) {
        PaymentProvider prov = web.providers.get(route);
        // 스토어와 같은 경로 이름은 쓰지 않는다
        if (prov == null || svc.stores.containsKey(route)) return ResponseEntity.status(404).build();
        on(req);
        HttpHeaders headers = new HttpHeaders();
        for (String name : java.util.Collections.list(req.getHeaderNames())) {
            for (String v : java.util.Collections.list(req.getHeaders(name))) headers.add(name, v);
        }
        return web.pay.webhook(prov, headers, base.readBody(req));
    }

    // ---- 정기 결제(16.6) ----

    private Object signedIn(HttpServletRequest req) {
        on(req);
        return base.user(req);
    }

    @PostMapping("/iap/web/billing/start")
    ResponseEntity<Object> billingStart(HttpServletRequest req) {
        Object user = signedIn(req);
        return reply(web.billing.start(user, base.decode(req, IapWebBilling.StartBody.class)));
    }

    @PostMapping("/iap/web/billing/confirm")
    ResponseEntity<Object> billingConfirm(HttpServletRequest req) {
        Object user = signedIn(req);
        return reply(web.billing.confirm(user, base.decode(req, IapWebBilling.ConfirmBody.class)));
    }

    @GetMapping("/iap/web/billing")
    ResponseEntity<Object> billingList(HttpServletRequest req) {
        return reply(web.billing.list(signedIn(req)));
    }

    @PostMapping("/iap/web/billing/cancel")
    ResponseEntity<Object> billingCancel(HttpServletRequest req) {
        Object user = signedIn(req);
        return reply(web.billing.autoRenew(user, base.decode(req, IapWebBilling.OriginalBody.class), false));
    }

    @PostMapping("/iap/web/billing/resume")
    ResponseEntity<Object> billingResume(HttpServletRequest req) {
        Object user = signedIn(req);
        return reply(web.billing.autoRenew(user, base.decode(req, IapWebBilling.OriginalBody.class), true));
    }

    @DeleteMapping("/iap/web/billing/cards/{id}")
    ResponseEntity<Object> deleteCard(@PathVariable("id") String raw, HttpServletRequest req) {
        Object user = signedIn(req);
        web.billing.deleteCard(user, id(raw));
        return ResponseEntity.noContent().build();
    }

    @PostMapping("/iap/web/consents")
    ResponseEntity<Object> consent(HttpServletRequest req) {
        Object user = signedIn(req);
        return reply(web.billing.consent(user, base.decode(req, IapWebBilling.ConsentBody.class)));
    }

    // ---- 외부 구매 보고(16.20, 16.21). 켜지 않았으면 없는 경로다 ----

    private void onApple(HttpServletRequest req) {
        on(req);
        if (web.appleExternal == null) throw notFound();
    }

    private void onGoogle(HttpServletRequest req) {
        on(req);
        if (web.googleExternal == null) throw notFound();
    }

    private static String param(HttpServletRequest req, String name) {
        String v = req.getParameter(name);
        return v == null ? "" : v;
    }

    record TokenBody(String token) {}

    @PostMapping("/iap/web/apple/tokens")
    ResponseEntity<Object> externalToken(HttpServletRequest req) {
        onApple(req);
        Object user = base.user(req);
        return reply(web.apple.token(user, base.decode(req, TokenBody.class).token()));
    }

    record RequeueBody(Boolean rebuild) {}

    @GetMapping("/admin/iap/web/apple/reports")
    ResponseEntity<Object> appleReports(HttpServletRequest req) {
        onApple(req);
        if (!isAdmin(req)) throw notFound();
        return reply(web.apple.reports(param(req, "state")));
    }

    @PostMapping("/admin/iap/web/apple/reports/{id}/requeue")
    ResponseEntity<Object> appleRequeue(@PathVariable("id") String id, HttpServletRequest req) {
        onApple(req);
        if (!isAdmin(req)) throw notFound();
        return reply(web.apple.requeue(id, Boolean.TRUE.equals(base.decode(req, RequeueBody.class).rebuild())));
    }

    @GetMapping("/admin/iap/web/google/reports")
    ResponseEntity<Object> googleReports(HttpServletRequest req) {
        onGoogle(req);
        if (!isAdmin(req)) throw notFound();
        return reply(web.google.reports(param(req, "state")));
    }

    @PostMapping("/admin/iap/web/google/reports/{id}/requeue")
    ResponseEntity<Object> googleRequeue(@PathVariable("id") String id, HttpServletRequest req) {
        onGoogle(req);
        if (!isAdmin(req)) throw notFound();
        return reply(web.google.requeue(id, Boolean.TRUE.equals(base.decode(req, RequeueBody.class).rebuild())));
    }

    // ---- 운영자 ----

    private void requireAdmin(HttpServletRequest req) {
        on(req);
        if (!isAdmin(req)) throw notFound();
    }

    private long id(String raw) {
        try {
            return Long.parseLong(raw);
        } catch (NumberFormatException e) {
            throw svc.bad();
        }
    }

    @GetMapping("/admin/iap/web/payments")
    ResponseEntity<Object> payments(HttpServletRequest req) {
        requireAdmin(req);
        List<String> where = new ArrayList<>(List.of("true"));
        List<Object> args = new ArrayList<>();
        String user = req.getParameter("user");
        if (user != null && !user.isEmpty()) {
            Object u = svc.ledger.usersConfig().parseUser(user);
            if (u == null) throw svc.bad();
            where.add("p.user_id=?");
            args.add(u);
        }
        for (String[] f : new String[][] {{"state", "p.state"}, {"route", "p.route"}, {"order", "p.order_id"}}) {
            String v = req.getParameter(f[0]);
            if (v == null || v.isEmpty()) continue;
            if (v.length() > 64) throw svc.bad();
            where.add(f[1] + "=?");
            args.add(v);
        }
        String before = req.getParameter("before");
        if (before != null && !before.isEmpty()) {
            where.add("p.id<?");
            args.add(id(before));
        }
        List<Map<String, Object>> rows = IapAdminController.rows(svc.ledger.jdbc, "SELECT " + ADMIN_COLS + " FROM iap_payments p WHERE "
                + String.join(" AND ", where) + " ORDER BY p.id DESC LIMIT " + LIST_MAX, args.toArray());
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("payments", rows);
        out.put("next", rows.size() == LIST_MAX ? rows.get(rows.size() - 1).get("id") : null);
        return reply(IapReply.ok(out));
    }

    private Map<String, Object> view(long id) {
        List<Map<String, Object>> rows = IapAdminController.rows(svc.ledger.jdbc, "SELECT " + ADMIN_COLS + " FROM iap_payments p WHERE p.id=?", id);
        if (rows.isEmpty()) throw notFound();
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("payment", rows.get(0));
        out.put("cancels", IapAdminController.rows(svc.ledger.jdbc,
                "SELECT id, provider_cancel_key, amount, reason, requested_by, canceled_at FROM iap_payment_cancels WHERE payment_id=? ORDER BY canceled_at, id", id));
        return out;
    }

    @GetMapping("/admin/iap/web/payments/{id}")
    ResponseEntity<Object> payment(@PathVariable("id") String raw, HttpServletRequest req) {
        requireAdmin(req);
        return reply(IapReply.ok(view(id(raw))));
    }

    record CancelBody(Long amount, String reason) {}

    @PostMapping("/admin/iap/web/payments/{id}/cancel")
    ResponseEntity<Object> cancel(@PathVariable("id") String raw, HttpServletRequest req) {
        requireAdmin(req);
        long id = id(raw);
        CancelBody body = base.decode(req, CancelBody.class);
        String reason = body.reason() == null ? "" : body.reason().strip();
        if (reason.isEmpty() || reason.codePointCount(0, reason.length()) > IapWebPay.REASON_MAX || (body.amount() != null && body.amount() <= 0)) throw svc.bad();
        IapAdminName.Name who = IapAdminName.resolve(names, req);
        web.pay.adminCancel(id, body.amount(), reason, who.named() ? "admin:" + who.name() : "admin");
        return reply(IapReply.ok(view(id)));
    }
}
