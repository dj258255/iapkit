package io.github.dj258255.iapkit;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import jakarta.servlet.http.HttpServletRequest;
import java.io.IOException;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.time.LocalDate;
import java.time.ZoneId;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import org.springframework.http.MediaType;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RestController;

/** 정산 대사 운영자 경로. /admin/iap/recon/*. 문은 장부 경로와 같다(운영자가 아니면 404, 모듈이 없으면 404 iap_module_off) */
@RestController
class IapReconAdminController {
    private static final String REPORT_COLS = "r.id, r.kind, to_char(r.period, 'YYYY-MM') AS period, r.file_name AS \"fileName\", r.sha256,"
            + " r.size_bytes AS \"sizeBytes\", octet_length(r.raw) AS \"rawBytes\", r.raw_note AS \"rawNote\", r.timezone, r.line_count AS lines, r.skipped,"
            + " r.range_start AS \"rangeStart\", r.range_end AS \"rangeEnd\", r.superseded_by AS \"supersededBy\", r.uploaded_by AS \"uploadedBy\","
            + " r.uploaded_at AS \"uploadedAt\"";
    /** 대사 결과를 내보낼 때의 칸(거래 ID는 빼고 원장 줄 번호로 가리킨다) */
    private static final String ITEM_COLS = "i.id, i.kind, to_char(i.period, 'YYYY-MM') AS period, i.match_key AS key, i.status, i.reasons,"
            + " i.report_id AS \"reportId\", i.product_id AS \"productId\", i.country, i.currency, i.store_quantity AS \"storeQuantity\","
            + " i.store_amount_milli AS \"storeAmountMilli\", i.store_refunded AS \"storeRefunded\", i.store_fee_milli AS \"storeFeeMilli\","
            + " i.store_net_milli AS \"storeNetMilli\", i.store_net_currency AS \"storeNetCurrency\", i.ledger_quantity AS \"ledgerQuantity\","
            + " i.ledger_amount_milli AS \"ledgerAmountMilli\", i.ledger_refunded AS \"ledgerRefunded\", i.purchase_id AS \"purchaseId\","
            + " i.checked_at AS \"checkedAt\", i.resolved_at AS \"resolvedAt\", i.resolved_by AS \"resolvedBy\", i.resolution";
    private static final Pattern NAME_PERIOD = Pattern.compile("(?i)(?:earnings|salesreport)_(\\d{4})(\\d{2})");

    private final IapBooks books;
    private final IapRecon recon;
    private final IapReconPg pg;
    private final IapAdminCheck admin;
    private final IapAdminName names;
    private final ObjectMapper json;

    IapReconAdminController(IapBooks books, IapBooksJob job, IapAdminCheck admin, IapAdminName names, List<IapSettler> settlers, ObjectMapper json) {
        this.books = books;
        this.recon = new IapRecon(books, job.journal);
        this.pg = new IapReconPg(books, settlers);
        this.admin = admin;
        this.names = names;
        this.json = json;
    }

    private void require(HttpServletRequest req) { books.requireAdmin(admin, req); }

    private static ResponseEntity<Object> answer(int status, Object body) {
        return ResponseEntity.status(status).contentType(MediaType.APPLICATION_JSON).body(body);
    }

    private static IapApiException bad() { return IapAdminInput.bad(); }

    private IapApiException notFound() { return books.svc.keyed(404, "not_found", "not_found"); }

    /** 쿼리 문자열만 읽는다. getParameter를 쓰면 폼 Content-Type의 본문(올리는 파일)이 소비된다 */
    private static Map<String, String> query(HttpServletRequest req) {
        Map<String, String> out = new HashMap<>();
        String q = req.getQueryString();
        if (q == null) return out;
        for (String pair : q.split("&")) {
            int eq = pair.indexOf('=');
            try {
                out.putIfAbsent(URLDecoder.decode(eq < 0 ? pair : pair.substring(0, eq), StandardCharsets.UTF_8),
                        URLDecoder.decode(eq < 0 ? "" : pair.substring(eq + 1), StandardCharsets.UTF_8));
            } catch (IllegalArgumentException e) {
                // 잘못 인코딩된 칸은 버린다
            }
        }
        return out;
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

    private static int limit(Map<String, String> q) {
        String v = q.getOrDefault("limit", "");
        if (v.isEmpty()) return 100;
        long n = positive(v);
        if (n > 500) throw bad();
        return (int) n;
    }

    /** 파일 이름에서 경로를 떼고 보이는 글자만 200자까지 */
    static String fileName(String v) {
        v = v.replace('\\', '/');
        while (v.endsWith("/")) v = v.substring(0, v.length() - 1);
        v = v.substring(v.lastIndexOf('/') + 1);
        StringBuilder b = new StringBuilder();
        int count = 0;
        for (int c : v.codePoints().toArray()) {
            if (count >= 200) break;
            int type = Character.getType(c);
            boolean printable = c == ' ' || (type != Character.CONTROL && type != Character.FORMAT && type != Character.PRIVATE_USE
                    && type != Character.SURROGATE && type != Character.UNASSIGNED && !Character.isSpaceChar(c));
            if (printable) {
                b.appendCodePoint(c);
                count++;
            }
        }
        String s = b.toString();
        return s.equals(".") ? "" : s;
    }

    private Map<String, Object> report(long id) {
        List<Map<String, Object>> rows = books.sql.rows("SELECT " + REPORT_COLS + " FROM iap_recon_reports r WHERE r.id = ?", id);
        if (rows.isEmpty()) throw notFound();
        return rows.get(0);
    }

    private Map<String, Integer> counts(Map<String, Object> report) {
        return IapRecon.counts(books, (String) report.get("kind"), IapAdminInput.month((String) report.get("period")));
    }

    private ResponseEntity<Object> written(int status, long id, String extra, Object value) {
        Map<String, Object> rep = report(id);
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("report", rep);
        out.put("counts", counts(rep));
        out.put(extra, value);
        return answer(status, out);
    }

    /**
     * 보고서 올리기. POST /admin/iap/recon/reports?kind=&period=YYYY-MM&name=파일이름[&timezone=IANA]. 본문은 파일 그대로(32 MiB까지).
     * 201 {"report", "counts", "superseded"} 또는 같은 파일이면 200 {..., "duplicate": true}
     */
    @PostMapping("/admin/iap/recon/reports")
    ResponseEntity<Object> upload(HttpServletRequest req) {
        require(req);
        Map<String, String> q = query(req);
        String kind = q.getOrDefault("kind", ""), name = fileName(q.getOrDefault("name", ""));
        LocalDate p = IapAdminInput.month(q.get("period"));
        if (!IapReconParser.KINDS.contains(kind) || p == null || name.isEmpty()) throw bad();
        String tz = q.getOrDefault("timezone", "");
        if (tz.isEmpty()) tz = IapReconParser.defaultZone(kind);
        if (tz.length() > 64 || !(tz.equals("UTC") || ZoneId.getAvailableZoneIds().contains(tz))) throw bad();
        Matcher m = NAME_PERIOD.matcher(name);
        if (m.find() && IapReconParser.isGoogle(kind) && !(m.group(1) + "-" + m.group(2)).equals(IapPeriods.MONTH.format(p))) {
            throw IapService.api(400, "recon_period_mismatch", "파일 이름의 달과 고른 달이 달라요");
        }
        byte[] data;
        try {
            data = req.getInputStream().readNBytes(IapReconParser.maxBody + 1);
        } catch (IOException e) {
            throw bad();
        }
        if (data.length > IapReconParser.maxBody) throw IapReconParser.tooLarge();
        if (data.length == 0) throw IapReconParser.badFile("빈 파일이에요");
        IapRecon.Upload up = recon.upload(kind, p, name, tz, ZoneId.of(tz), data, IapAdminName.resolve(names, req).name());
        return up.duplicate() ? written(200, up.id(), "duplicate", true) : written(201, up.id(), "superseded", up.superseded());
    }

    /** 올린 보고서 목록. GET /admin/iap/recon/reports?[kind=&period=&before=&limit=] */
    @GetMapping("/admin/iap/recon/reports")
    ResponseEntity<Object> reports(HttpServletRequest req) {
        require(req);
        Map<String, String> q = query(req);
        List<String> where = new ArrayList<>(List.of("true"));
        List<Object> args = new ArrayList<>();
        String kind = q.getOrDefault("kind", ""), period = q.getOrDefault("period", ""), before = q.getOrDefault("before", "");
        if (!kind.isEmpty()) {
            if (!IapReconParser.KINDS.contains(kind)) throw bad();
            where.add("r.kind = ?");
            args.add(kind);
        }
        if (!period.isEmpty()) {
            LocalDate p = IapAdminInput.month(period);
            if (p == null) throw bad();
            where.add("r.period = ?");
            args.add(p);
        }
        int limit = limit(q);
        if (!before.isEmpty()) {
            where.add("r.id < ?");
            args.add(positive(before));
        }
        args.add(limit + 1);
        List<Map<String, Object>> items = books.sql.rows("SELECT " + REPORT_COLS + " FROM iap_recon_reports r WHERE " + String.join(" AND ", where)
                + " ORDER BY r.id DESC LIMIT ?", args.toArray());
        Object next = null;
        if (items.size() > limit) {
            items = items.subList(0, limit);
            next = items.get(limit - 1).get("id");
        }
        Map<String, Map<String, Integer>> cache = new HashMap<>();
        for (Map<String, Object> it : items) {
            it.put("counts", it.get("supersededBy") != null ? null : cache.computeIfAbsent(it.get("kind") + ":" + it.get("period"), k -> counts(it)));
        }
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("items", items);
        out.put("next", next);
        return answer(200, out);
    }

    /** 대사 결과 한 쪽. status=open이면 처리하지 않은 것만. 번호가 큰 순 */
    private Map<String, Object> items(Map<String, String> q, String kind, LocalDate p, String extraCols) {
        List<String> where = new ArrayList<>(List.of("i.kind = ?", "i.period = ?"));
        List<Object> args = new ArrayList<>(List.of(kind, p));
        String status = q.getOrDefault("status", ""), before = q.getOrDefault("before", "");
        if (status.equals("open")) {
            where.add("i.status <> 'matched' AND i.resolved_at IS NULL");
        } else if (!status.isEmpty()) {
            if (!IapRecon.STATUSES.contains(status)) throw bad();
            where.add("i.status = ?");
            args.add(status);
        }
        int limit = limit(q);
        if (!before.isEmpty()) {
            where.add("i.id < ?");
            args.add(positive(before));
        }
        args.add(limit + 1);
        List<Map<String, Object>> items = books.sql.rows("SELECT " + ITEM_COLS + extraCols + " FROM iap_recon_items i WHERE " + String.join(" AND ", where)
                + " ORDER BY i.id DESC LIMIT ?", args.toArray());
        Object next = null;
        if (items.size() > limit) {
            items = items.subList(0, limit);
            next = items.get(limit - 1).get("id");
        }
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("counts", IapRecon.counts(books, kind, p));
        out.put("items", items);
        out.put("next", next);
        return out;
    }

    /** 보고서 하나와 그 (종류, 달)의 대사 결과. GET /admin/iap/recon/reports/{id}?[status=&before=&limit=] */
    @GetMapping("/admin/iap/recon/reports/{id}")
    ResponseEntity<Object> one(HttpServletRequest req, @PathVariable("id") String id) {
        require(req);
        Map<String, Object> rep = report(positive(id));
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("report", rep);
        out.putAll(items(query(req), (String) rep.get("kind"), IapAdminInput.month((String) rep.get("period")), ""));
        return answer(200, out);
    }

    /** 보관한 원문(gzip). 구글 보고서는 구매자의 위치·기기 칸을 지운 CSV다 */
    @GetMapping("/admin/iap/recon/reports/{id}/raw")
    ResponseEntity<Object> raw(HttpServletRequest req, @PathVariable("id") String rawId) {
        require(req);
        long id = positive(rawId);
        Object[] row = books.sql.first("SELECT raw, file_name FROM iap_recon_reports WHERE id = ?", (rs, i) -> new Object[] {rs.getBytes(1), rs.getString(2)}, id);
        if (row == null) throw notFound();
        String name = ((String) row[1]).codePoints().map(c -> c == '"' || c == '\\' || c > 126 || c < 32 ? '_' : c)
                .collect(StringBuilder::new, StringBuilder::appendCodePoint, StringBuilder::append).toString();
        return ResponseEntity.ok()
                .header("Content-Type", "application/gzip")
                .header("Content-Disposition", "attachment; filename=\"report-" + id + "-" + name + ".gz\"")
                .body(row[0]);
    }

    private record Batch(String kind, LocalDate period, String currency) {}

    private Batch batch(HttpServletRequest req) {
        JsonNode body = IapAdminInput.body(req, json, false);
        String kind = IapAdminInput.text(body, "kind");
        LocalDate p = IapAdminInput.month(IapAdminInput.text(body, "period"));
        if (p == null || !IapReconParser.KINDS.contains(kind)) throw bad();
        return new Batch(kind, p, IapAdminInput.text(body, "currency"));
    }

    /** 다시 맞추기. POST /admin/iap/recon/reconcile {"kind", "period"}. 올린 보고서가 없으면 404 */
    @PostMapping("/admin/iap/recon/reconcile")
    ResponseEntity<Object> reconcile(HttpServletRequest req) {
        require(req);
        Batch b = batch(req);
        Map<String, Integer> counts = books.longTx(() -> {
            IapRecon.lock(books, b.kind(), b.period());
            if (books.sql.count("SELECT count(*) FROM iap_recon_reports WHERE kind = ? AND period = ?", b.kind(), b.period()) == 0) throw notFound();
            return recon.reconcile(b.kind(), b.period());
        });
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("kind", b.kind());
        out.put("period", IapPeriods.MONTH.format(b.period()));
        out.put("counts", counts);
        return answer(200, out);
    }

    /** 대사 결과 한 줄을 처리했다고 남긴다. POST /admin/iap/recon/items/{id}/resolve {"reason"} */
    @PostMapping("/admin/iap/recon/items/{id}/resolve")
    ResponseEntity<Object> resolve(HttpServletRequest req, @PathVariable("id") String rawId) {
        require(req);
        long id = positive(rawId);
        String reason = IapAdminInput.reason(IapAdminInput.text(IapAdminInput.body(req, json, true), "reason"));
        if (reason.isEmpty()) throw IapPeriods.reasonRequired();
        String actor = IapAdminName.resolve(names, req).name();
        Instant at = books.sql.first("UPDATE iap_recon_items SET resolved_at = now(), resolved_by = ?, resolution = ?"
                + " WHERE id = ? AND status <> 'matched' AND resolved_at IS NULL RETURNING resolved_at", (rs, i) -> IapSql.instant(rs, 1), actor, reason, id);
        if (at == null) {
            String status = books.sql.first("SELECT status FROM iap_recon_items WHERE id = ?", (rs, i) -> rs.getString(1), id);
            if (status == null) throw notFound();
            if (status.equals("matched")) throw IapService.api(409, "recon_nothing_to_resolve", "맞은 결과는 처리할 것이 없어요");
            throw IapService.api(409, "recon_already_resolved", "이미 처리한 결과예요");
        }
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("id", id);
        out.put("resolvedBy", actor);
        out.put("resolvedAt", IapLedger.stamp(at));
        return answer(200, out);
    }

    /** 수수료 차액 보기. GET /admin/iap/recon/confirm?kind=&period=YYYY-MM */
    @GetMapping("/admin/iap/recon/confirm")
    ResponseEntity<Object> confirmView(HttpServletRequest req) {
        require(req);
        Map<String, String> q = query(req);
        LocalDate p = IapAdminInput.month(q.get("period"));
        String kind = q.getOrDefault("kind", "");
        if (p == null || !IapReconParser.KINDS.contains(kind)) throw bad();
        return answer(200, recon.feeDiff(kind, p).view());
    }

    /** 한 통화의 수수료 차액을 조정 분개로 적는다. POST /admin/iap/recon/confirm {"kind", "period", "currency"} */
    @PostMapping("/admin/iap/recon/confirm")
    ResponseEntity<Object> confirm(HttpServletRequest req) {
        require(req);
        books.requireConfig();
        Batch b = batch(req);
        if (!IapAdminInput.CURRENCY.matcher(b.currency()).matches()) throw bad();
        IapRecon.Confirmed c = recon.confirm(b.kind(), b.period(), b.currency(), IapAdminName.resolve(names, req).name());
        return answer(c.status(), c.body());
    }

    // ---- PG 정산 대사 ----

    private void requirePg(HttpServletRequest req) {
        require(req);
        Boolean on = books.sql.jdbc.queryForObject("SELECT to_regclass('iap_payments') IS NOT NULL", Boolean.class);
        if (!Boolean.TRUE.equals(on)) throw IapService.api(404, "iap_module_off", "선택 모듈 web-payments가 깔리지 않았다");
    }

    /** 받아 와 맞춘다. POST /admin/iap/recon/pg/{route}/sync {"period", "timezone"}(기본 Asia/Seoul) */
    @PostMapping("/admin/iap/recon/pg/{route}/sync")
    ResponseEntity<Object> pgSync(HttpServletRequest req, @PathVariable("route") String route) {
        requirePg(req);
        JsonNode body = IapAdminInput.body(req, json, false);
        LocalDate p = IapAdminInput.month(IapAdminInput.text(body, "period"));
        String tz = IapAdminInput.text(body, "timezone");
        if (tz.isEmpty()) tz = "Asia/Seoul";
        if (p == null || !(tz.equals("UTC") || ZoneId.getAvailableZoneIds().contains(tz))) throw bad();
        Map<String, Integer> counts = pg.sync(route, p, ZoneId.of(tz));
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("kind", IapReconPg.kind(route));
        out.put("period", IapPeriods.MONTH.format(p));
        out.put("timezone", tz);
        out.put("counts", counts);
        return answer(200, out);
    }

    /** PG 대사 결과. GET /admin/iap/recon/pg/{route}?period=&status=[&limit=&before=] */
    @GetMapping("/admin/iap/recon/pg/{route}")
    ResponseEntity<Object> pgItems(HttpServletRequest req, @PathVariable("route") String route) {
        requirePg(req);
        Map<String, String> q = query(req);
        LocalDate p = IapAdminInput.month(q.get("period"));
        if (p == null) throw bad();
        Map<String, Object> out = new LinkedHashMap<>();
        out.put("kind", IapReconPg.kind(route));
        out.put("period", IapPeriods.MONTH.format(p));
        out.putAll(items(q, IapReconPg.kind(route), p, ", i.transaction_id AS \"providerKey\""));
        return answer(200, out);
    }
}
