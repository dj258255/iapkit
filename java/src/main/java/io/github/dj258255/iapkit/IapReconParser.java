package io.github.dj258255.iapkit;

import java.io.ByteArrayInputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.UncheckedIOException;
import java.nio.ByteBuffer;
import java.nio.charset.CharacterCodingException;
import java.nio.charset.CodingErrorAction;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Instant;
import java.time.LocalDate;
import java.time.LocalDateTime;
import java.time.LocalTime;
import java.time.ZoneId;
import java.time.ZoneOffset;
import java.time.format.DateTimeFormatter;
import java.time.format.DateTimeFormatterBuilder;
import java.time.format.DateTimeParseException;
import java.time.format.ResolverStyle;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.regex.Pattern;
import java.util.zip.GZIPInputStream;
import java.util.zip.GZIPOutputStream;
import java.util.zip.ZipEntry;
import java.util.zip.ZipFile;

/**
 * 정산 보고서 파서(Go판 recon_parse.go). 실제 정산 파일로는 확인하지 못했다(칸 이름과 형식은 스토어 공식 도움말을 따랐다).
 * 칸은 이름으로 읽고(대소문자·띄어쓰기 차이는 무시), 꼭 필요한 칸이 없거나 금액·날짜를 읽지 못하면 파일 전체를 거절한다.
 * 금액은 1/1000 단위 정수로 바꾼다. zip(구글)과 gzip(애플)을 풀고 UTF-8 BOM과 UTF-16을 처리한다. 푼 크기, 줄 수, 한 줄의 칸 수에 상한이 있다.
 */
final class IapReconParser {
    static final String GOOGLE_EARNINGS = "google_earnings", GOOGLE_SALES = "google_sales",
            APPLE_FINANCIAL = "apple_financial", APPLE_DETAIL = "apple_financial_detail";
    static final List<String> KINDS = List.of(GOOGLE_EARNINGS, GOOGLE_SALES, APPLE_FINANCIAL, APPLE_DETAIL);

    // 크기 상한. 시험이 줄여 쓴다
    static int maxBody = 32 << 20;          // 올리는 파일(압축된 채)
    static long maxPlain = 256L << 20;      // 푼 크기
    static int maxLines = 1_000_000;        // 줄 수
    static final int MAX_COLUMNS = 500;     // 한 줄의 칸 수(머리 줄 포함)

    private IapReconParser() {}

    static boolean isGoogle(String kind) { return kind.equals(GOOGLE_EARNINGS) || kind.equals(GOOGLE_SALES); }

    /** 날짜만 있는 칸을 읽는 기본 시간대 */
    static String defaultZone(String kind) { return kind.equals(GOOGLE_SALES) ? "UTC" : "America/Los_Angeles"; }

    /** 파싱한 줄 하나(iap_recon_lines와 같다). 쓰지 않는 칸은 빈 값이다 */
    static final class Line {
        int lineNo, quantity;
        String orderId = "", txnType = "", refundType = "", productId = "", country = "", currency = "", merchantCur = "";
        Instant occurredAt;
        LocalDate startDate, endDate;
        long amount, tax, merchantAmount;
    }

    /** 파일 하나를 읽은 결과. raw는 보관할 원문(gzip), removed는 원문에서 지운 칸 */
    static final class Parsed {
        final List<Line> lines = new ArrayList<>();
        int skipped;
        byte[] raw;
        List<String> removed = List.of();
    }

    static IapApiException badFile(String message) { return IapService.api(400, "recon_bad_file", message); }

    static IapApiException tooLarge() { return IapService.api(413, "recon_too_large", "파일이 너무 커요"); }

    /** 칸 값을 읽지 못한 까닭 */
    static final class Unreadable extends RuntimeException {
        Unreadable(String message) { super(message, null, false, false); }
    }

    private static String quote(String s) { return "\"" + s.replace("\\", "\\\\").replace("\"", "\\\"") + "\""; }

    // ---- 압축, 글자 ----

    private static byte[] limited(InputStream in) throws IOException {
        byte[] b = in.readNBytes((int) Math.min(maxPlain + 1, Integer.MAX_VALUE - 8));
        if (b.length > maxPlain) throw tooLarge();
        return b;
    }

    private static boolean startsWith(byte[] b, int... head) {
        if (b.length < head.length) return false;
        for (int i = 0; i < head.length; i++) if ((b[i] & 0xff) != head[i]) return false;
        return true;
    }

    /** zip이면 안의 CSV 하나, gzip이면 푼 내용, 아니면 그대로 */
    static byte[] plain(byte[] body) {
        if (startsWith(body, 'P', 'K', 3, 4)) return unzip(body);
        if (startsWith(body, 0x1f, 0x8b)) {
            try (var in = new GZIPInputStream(new ByteArrayInputStream(body))) {
                return limited(in);
            } catch (IOException e) {
                throw badFile("압축을 풀 수 없어요: " + e.getMessage());
            }
        }
        if (body.length > maxPlain) throw tooLarge();
        return body;
    }

    /** 가운데 목록(central directory)을 읽으려고 잠깐 임시 파일에 쓴다 */
    private static byte[] unzip(byte[] body) {
        Path tmp = null;
        try {
            tmp = Files.createTempFile("iap-recon", ".zip");
            Files.write(tmp, body);
            try (ZipFile zip = new ZipFile(tmp.toFile())) {
                List<ZipEntry> files = new ArrayList<>(), csvs = new ArrayList<>();
                for (ZipEntry e : Collections.list(zip.entries())) {
                    if (e.isDirectory()) continue;
                    files.add(e);
                    if (e.getName().toLowerCase(Locale.ROOT).endsWith(".csv")) csvs.add(e);
                }
                List<ZipEntry> pick = csvs.isEmpty() ? files : csvs;
                if (pick.size() != 1) {
                    throw badFile("zip 안에서 읽을 파일 하나를 고를 수 없어요(.csv " + csvs.size() + "개, 파일 " + files.size() + "개)");
                }
                try (var in = zip.getInputStream(pick.get(0))) {
                    return limited(in);
                }
            }
        } catch (IOException e) {
            throw badFile("zip을 열 수 없어요: " + e.getMessage());
        } finally {
            if (tmp != null) {
                try {
                    Files.deleteIfExists(tmp);
                } catch (IOException e) {
                    tmp.toFile().deleteOnExit();
                }
            }
        }
    }

    /** UTF-8 BOM은 떼고, UTF-16(BOM이 있거나 둘째 바이트마다 0)은 풀어 쓴다 */
    static String text(byte[] b) {
        if (startsWith(b, 0xEF, 0xBB, 0xBF)) return utf8(Arrays.copyOfRange(b, 3, b.length));
        if (startsWith(b, 0xFF, 0xFE)) return utf16(Arrays.copyOfRange(b, 2, b.length), false);
        if (startsWith(b, 0xFE, 0xFF)) return utf16(Arrays.copyOfRange(b, 2, b.length), true);
        if (b.length >= 4 && b[0] != 0 && b[1] == 0 && b[2] != 0 && b[3] == 0) return utf16(b, false);
        if (b.length >= 4 && b[0] == 0 && b[1] != 0 && b[2] == 0 && b[3] != 0) return utf16(b, true);
        return utf8(b);
    }

    private static String utf8(byte[] b) {
        try {
            return StandardCharsets.UTF_8.newDecoder().onMalformedInput(CodingErrorAction.REPORT)
                    .onUnmappableCharacter(CodingErrorAction.REPORT).decode(ByteBuffer.wrap(b)).toString();
        } catch (CharacterCodingException e) {
            throw badFile("글자 인코딩을 알 수 없어요(UTF-8이나 UTF-16이어야 해요)");
        }
    }

    private static String utf16(byte[] b, boolean big) {
        if (b.length % 2 != 0) throw badFile("UTF-16 파일의 길이가 홀수예요");
        return new String(b, big ? StandardCharsets.UTF_16BE : StandardCharsets.UTF_16LE);
    }

    static byte[] gzip(byte[] b) {
        var out = new ByteArrayOutputStream();
        try (var gz = new GZIPOutputStream(out)) {
            gz.write(b);
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        return out.toByteArray();
    }

    // ---- 금액, 시각 ----

    private static final Pattern DIGITS = Pattern.compile("[0-9]*");

    /** "4900", "4,900.00", "-1.23", "+3", "(1.23)", ".5"를 1/1000 단위 정수로. 소수 셋째 자리 아래가 0이 아니면 오류 */
    static long parseMilli(String raw) {
        String s = raw.strip();
        boolean neg = false;
        if (s.length() >= 2 && s.startsWith("(") && s.endsWith(")")) {
            neg = true;
            s = s.substring(1, s.length() - 1).strip();
        }
        if (s.startsWith("-")) {
            neg = !neg;
            s = s.substring(1);
        } else if (s.startsWith("+")) {
            s = s.substring(1);
        }
        s = s.replace(",", "");
        if (s.isEmpty()) throw new Unreadable("empty amount");
        int dot = s.indexOf('.');
        String whole = dot < 0 ? s : s.substring(0, dot), frac = dot < 0 ? "" : s.substring(dot + 1);
        if (whole.isEmpty() && frac.isEmpty()) throw new Unreadable("empty amount");
        if (!DIGITS.matcher(whole).matches() || !DIGITS.matcher(frac).matches()) throw new Unreadable("not a number: " + quote(s));
        if (frac.length() > 3) {
            if (!frac.substring(3).replace("0", "").isEmpty()) throw new Unreadable("more than 3 decimal places: " + quote(s));
            frac = frac.substring(0, 3);
        }
        frac = frac + "0".repeat(3 - frac.length());
        int lead = 0;
        while (lead < whole.length() && whole.charAt(lead) == '0') lead++;
        whole = whole.substring(lead);
        if (whole.length() > 15) throw new Unreadable("amount too large: " + quote(s));
        long v = (whole.isEmpty() ? 0 : Long.parseLong(whole)) * 1000 + Long.parseLong(frac);
        return neg ? -v : v;
    }

    /** 수량(쉼표, 부호 허용, 소수는 .0만) */
    static int parseQuantity(String s) {
        long m = parseMilli(s);
        if (m % 1000 != 0 || m / 1000 > 1_000_000_000L || m / 1000 < -1_000_000_000L) throw new Unreadable("not a whole quantity: " + quote(s));
        return (int) (m / 1000);
    }

    private static DateTimeFormatter format(String pattern) {
        return new DateTimeFormatterBuilder().parseCaseInsensitive().appendPattern(pattern).toFormatter(Locale.US).withResolverStyle(ResolverStyle.STRICT);
    }

    private static final List<DateTimeFormatter> GOOGLE_DATES = List.of(format("MMM d, uuuu"), format("uuuu-MM-dd"), format("MMMM d, uuuu"));
    private static final DateTimeFormatter CLOCK_12 = format("h:mm:ss a"), CLOCK_24 = format("H:mm:ss"), APPLE_DATE = format("M/d/uuuu");
    private static final Map<String, Integer> ZONE_ABBR = Map.of("PDT", -7, "PST", -8, "UTC", 0, "GMT", 0, "Z", 0);

    /** 구글 Earnings의 Transaction Date "Nov 3, 2026"과 Transaction Time "12:00:00 PM PDT" */
    static Instant googleTime(String date, String clock, ZoneId zone) {
        LocalDate d = null;
        for (DateTimeFormatter f : GOOGLE_DATES) {
            try {
                d = LocalDate.parse(date, f);
                break;
            } catch (DateTimeParseException e) {
                // 다음 모양
            }
        }
        if (d == null) throw new Unreadable("date " + quote(date));
        LocalTime t = LocalTime.MIDNIGHT;
        if (!clock.isEmpty()) {
            List<String> f = new ArrayList<>(Arrays.asList(clock.strip().split("\\s+")));
            if (f.size() >= 2) {
                Integer off = ZONE_ABBR.get(f.get(f.size() - 1).toUpperCase(Locale.ROOT));
                if (off != null) {
                    zone = ZoneOffset.ofHours(off);
                    f.remove(f.size() - 1);
                }
            }
            String v = String.join(" ", f);
            try {
                t = LocalTime.parse(v, CLOCK_12);
            } catch (DateTimeParseException e) {
                try {
                    t = LocalTime.parse(v, CLOCK_24);
                } catch (DateTimeParseException e2) {
                    throw new Unreadable("time " + quote(clock));
                }
            }
        }
        return LocalDateTime.of(d, t).atZone(zone).toInstant();
    }

    private static LocalDate appleDate(String s) {
        try {
            return LocalDate.parse(s, APPLE_DATE);
        } catch (DateTimeParseException e) {
            return null;
        }
    }

    // ---- 표 ----

    /** 칸 이름 → 칸 번호 */
    static final class Columns {
        private final Map<String, Integer> at = new LinkedHashMap<>();

        private static String key(String s) {
            if (s.startsWith("\uFEFF")) s = s.substring(1);
            return String.join(" ", s.toLowerCase(Locale.ROOT).strip().split("\\s+"));
        }

        Columns(String[] header) {
            for (int i = 0; i < header.length; i++) {
                String k = key(header[i]);
                if (!k.isEmpty()) at.putIfAbsent(k, i);
            }
        }

        void need(String... names) {
            List<String> missing = new ArrayList<>();
            for (String n : names) if (!at.containsKey(key(n))) missing.add(n);
            if (!missing.isEmpty()) throw IapService.api(400, "recon_missing_columns", "꼭 필요한 칸이 없어요: " + String.join(", ", missing));
        }

        String get(String[] row, String name) {
            Integer i = at.get(key(name));
            return i == null || i >= row.length ? "" : row[i].strip();
        }
    }

    /** Go의 encoding/csv(LazyQuotes, 칸 수 자유)와 같이 읽는다: 따옴표 칸은 줄을 넘고, 빈 줄은 건너뛴다 */
    static List<String[]> csv(String text) {
        List<String[]> rows = new ArrayList<>();
        int[] pos = {0};
        String line;
        while ((line = readLine(text, pos)) != null) {
            if (line.equals("\n")) continue;
            List<String> row = new ArrayList<>();
            int at = 0;
            while (true) {
                if (at >= line.length() || line.charAt(at) != '"') {
                    int comma = line.indexOf(',', at);
                    if (comma >= 0) {
                        addColumn(row, line.substring(at, comma));
                        at = comma + 1;
                        continue;
                    }
                    addColumn(row, line.substring(at, line.endsWith("\n") ? line.length() - 1 : line.length()));
                    break;
                }
                at++;
                StringBuilder field = new StringBuilder();
                boolean more = false;
                while (true) {
                    int q = line.indexOf('"', at);
                    if (q >= 0) {
                        field.append(line, at, q);
                        at = q + 1;
                        if (at < line.length() && line.charAt(at) == '"') {
                            field.append('"');
                            at++;
                        } else if (at < line.length() && line.charAt(at) == ',') {
                            at++;
                            more = true;
                            break;
                        } else if (at >= line.length() || (at == line.length() - 1 && line.charAt(at) == '\n')) {
                            break;
                        } else {
                            field.append('"');
                        }
                    } else if (at < line.length()) {
                        field.append(line, at, line.length());
                        String next = readLine(text, pos);
                        line = next == null ? "" : next;
                        at = 0;
                    } else {
                        break;
                    }
                }
                addColumn(row, field.toString());
                if (!more) break;
            }
            if (rows.size() > maxLines) throw tooManyLines();
            rows.add(row.toArray(String[]::new));
        }
        return rows;
    }

    private static void addColumn(List<String> row, String field) {
        if (row.size() >= MAX_COLUMNS) throw tooManyColumns();
        row.add(field);
    }

    /** 탭 구분 표. 한 줄씩 읽고, 담기 전에 줄 수와 칸 수를 본다 */
    private static List<String[]> tsv(String text) {
        List<String[]> rows = new ArrayList<>();
        int from = 0;
        while (from <= text.length()) {
            int nl = text.indexOf('\n', from);
            int next = nl < 0 ? text.length() + 1 : nl + 1;
            int end = nl < 0 ? text.length() : nl;
            while (end > from && text.charAt(end - 1) == '\r') end--;
            if (rows.size() > maxLines + 1) throw tooManyLines();
            int columns = 1;
            for (int i = from; i < end; i++) {
                if (text.charAt(i) == '\t' && ++columns > MAX_COLUMNS) throw tooManyColumns();
            }
            rows.add(text.substring(from, end).split("\t", -1));
            from = next;
        }
        return rows;
    }

    private static IapApiException tooManyColumns() {
        return IapService.api(413, "recon_too_large", "칸이 너무 많아요(" + MAX_COLUMNS + "칸까지)");
    }

    /** 다음 줄(\n 포함, \r\n은 \n으로). 끝이면 null */
    private static String readLine(String text, int[] pos) {
        if (pos[0] >= text.length()) return null;
        int nl = text.indexOf('\n', pos[0]);
        String line = text.substring(pos[0], nl < 0 ? text.length() : nl + 1);
        pos[0] += line.length();
        if (line.endsWith("\r\n")) return line.substring(0, line.length() - 2) + "\n";
        if (nl < 0 && line.endsWith("\r")) return line.substring(0, line.length() - 1);
        return line;
    }

    private static IapApiException tooManyLines() {
        return IapService.api(413, "recon_too_large", "줄이 너무 많아요(" + maxLines + "줄까지)");
    }

    private static boolean blank(String[] row) { return String.join("", row).isBlank(); }

    /** 구글 보고서에서 보관하기 전에 지우는 칸: 구매자의 위치와 기기 */
    private static final Pattern PERSONAL = Pattern.compile("(?i)(postcode|postal|zip|city|buyer state|state of buyer|device|hardware)");

    private static void googleRaw(Parsed out, List<String[]> rows) {
        List<Integer> keep = new ArrayList<>();
        List<String> removed = new ArrayList<>();
        String[] header = rows.get(0);
        for (int i = 0; i < header.length; i++) {
            if (PERSONAL.matcher(header[i]).find()) removed.add(header[i].strip());
            else keep.add(i);
        }
        // 지운 칸을 뺀 표를 통째로 만들지 않고 한 줄씩 압축에 흘려 넣는다
        var raw = new ByteArrayOutputStream();
        try (var gz = new GZIPOutputStream(raw)) {
            for (String[] row : rows) {
                String[] r = new String[keep.size()];
                for (int j = 0; j < r.length; j++) r[j] = keep.get(j) < row.length ? row[keep.get(j)] : "";
                gz.write(IapReports.csv(Collections.singletonList(r)).getBytes(StandardCharsets.UTF_8));
            }
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
        out.raw = raw.toByteArray();
        out.removed = removed;
    }

    /** 올린 파일을 종류에 맞게 읽는다. zone은 날짜만 있는 칸을 읽는 시간대 */
    static Parsed parse(String kind, byte[] body, ZoneId zone) {
        byte[] plain = plain(body);
        String text = text(plain);
        // 애플은 탭 구분이고 따옴표를 쓰지 않는다
        List<String[]> rows = isGoogle(kind) ? csv(text) : tsv(text);
        int first = -1;
        for (int i = 0; i < rows.size(); i++) {
            if (!blank(rows.get(i))) {
                first = i;
                break;
            }
        }
        if (first < 0) throw badFile("빈 파일이에요");
        Columns cols = new Columns(rows.get(first));
        Parsed out = new Parsed();
        switch (kind) {
            case GOOGLE_EARNINGS -> googleEarnings(out, cols, rows, first, zone);
            case GOOGLE_SALES -> googleSales(out, cols, rows, first);
            default -> appleFinancial(out, cols, rows, first);
        }
        if (out.lines.isEmpty()) throw badFile("읽을 줄이 하나도 없어요");
        if (isGoogle(kind)) googleRaw(out, rows.subList(first, rows.size()));
        else out.raw = startsWith(body, 0x1f, 0x8b) ? body : gzip(plain);
        return out;
    }

    private static IapApiException lineError(int line, String column, String why) {
        return badFile(line + "번째 줄의 " + column + " 칸을 읽을 수 없어요: " + why);
    }

    private static long amount(Columns c, String[] row, int line, String column) {
        try {
            return parseMilli(c.get(row, column));
        } catch (Unreadable e) {
            throw lineError(line, column, e.getMessage());
        }
    }

    private static boolean isCurrency(String v) { return IapAdminInput.CURRENCY.matcher(v).matches(); }

    private static String upper(String v) { return v.toUpperCase(Locale.ROOT); }

    private static void googleEarnings(Parsed out, Columns c, List<String[]> rows, int first, ZoneId zone) {
        c.need("Description", "Transaction Date", "Transaction Type", "Buyer Currency", "Amount (Buyer Currency)",
                "Merchant Currency", "Amount (Merchant Currency)");
        for (int i = first + 1; i < rows.size(); i++) {
            String[] row = rows.get(i);
            if (blank(row)) continue;
            Line l = new Line();
            l.lineNo = i - first + 1;
            l.orderId = c.get(row, "Description");
            l.txnType = c.get(row, "Transaction Type");
            l.refundType = c.get(row, "Refund Type");
            l.productId = c.get(row, "SKU ID");
            l.country = upper(c.get(row, "Buyer Country"));
            l.currency = upper(c.get(row, "Buyer Currency"));
            l.merchantCur = upper(c.get(row, "Merchant Currency"));
            if (l.orderId.isEmpty() || l.txnType.isEmpty()) throw lineError(l.lineNo, "Description/Transaction Type", "empty");
            try {
                l.occurredAt = googleTime(c.get(row, "Transaction Date"), c.get(row, "Transaction Time"), zone);
            } catch (Unreadable e) {
                throw lineError(l.lineNo, "Transaction Date", e.getMessage());
            }
            l.amount = amount(c, row, l.lineNo, "Amount (Buyer Currency)");
            l.merchantAmount = amount(c, row, l.lineNo, "Amount (Merchant Currency)");
            if (!isCurrency(l.currency) || !isCurrency(l.merchantCur)) throw lineError(l.lineNo, "Buyer Currency/Merchant Currency", "not an ISO 4217 code");
            out.lines.add(l);
        }
    }

    private static void googleSales(Parsed out, Columns c, List<String[]> rows, int first) {
        c.need("Order Number", "Order Charged Date", "Financial Status", "Currency of Sale", "Charged Amount");
        for (int i = first + 1; i < rows.size(); i++) {
            String[] row = rows.get(i);
            if (blank(row)) continue;
            Line l = new Line();
            l.lineNo = i - first + 1;
            l.orderId = c.get(row, "Order Number");
            l.txnType = c.get(row, "Financial Status").toLowerCase(Locale.ROOT);
            l.productId = c.get(row, "SKU ID");
            l.country = upper(c.get(row, "Country of Buyer"));
            l.currency = upper(c.get(row, "Currency of Sale"));
            if (l.orderId.isEmpty() || l.txnType.isEmpty()) throw lineError(l.lineNo, "Order Number/Financial Status", "empty");
            // Order Charged Timestamp(유닉스 초)가 있으면 그것, 없으면 Order Charged Date(UTC, YYYY-MM-DD)
            String ts = c.get(row, "Order Charged Timestamp");
            if (!ts.isEmpty()) {
                long sec;
                try {
                    sec = Long.parseLong(ts);
                } catch (NumberFormatException e) {
                    sec = 0;
                }
                if (sec <= 0 || sec > 253_402_300_799L) throw lineError(l.lineNo, "Order Charged Timestamp", quote(ts));
                l.occurredAt = Instant.ofEpochSecond(sec);
            } else {
                String date = c.get(row, "Order Charged Date");
                try {
                    l.occurredAt = LocalDate.parse(date, GOOGLE_DATES.get(1)).atStartOfDay(ZoneOffset.UTC).toInstant();
                } catch (DateTimeParseException e) {
                    throw lineError(l.lineNo, "Order Charged Date", "date " + quote(date));
                }
            }
            l.amount = amount(c, row, l.lineNo, "Charged Amount");
            if (!c.get(row, "Taxes Collected").isEmpty()) l.tax = amount(c, row, l.lineNo, "Taxes Collected");
            if (!isCurrency(l.currency)) throw lineError(l.lineNo, "Currency of Sale", "not an ISO 4217 code");
            out.lines.add(l);
        }
    }

    private static void appleFinancial(Parsed out, Columns c, List<String[]> rows, int first) {
        c.need("Start Date", "End Date", "Vendor Identifier", "Quantity", "Extended Partner Share", "Partner Share Currency",
                "Country Of Sale", "Customer Price", "Customer Currency");
        for (int i = first + 1; i < rows.size(); i++) {
            String[] row = rows.get(i);
            if (blank(row)) continue;
            Line l = new Line();
            l.lineNo = i - first + 1;
            l.startDate = appleDate(c.get(row, "Start Date"));
            if (l.startDate == null) {
                out.skipped++; // 꼬리 줄(합계 등)로 본다
                continue;
            }
            l.endDate = appleDate(c.get(row, "End Date"));
            if (l.endDate == null || l.endDate.isBefore(l.startDate)) throw lineError(l.lineNo, "End Date", quote(c.get(row, "End Date")));
            l.productId = c.get(row, "Vendor Identifier");
            l.txnType = upper(c.get(row, "Sale or Return"));
            l.country = upper(c.get(row, "Country Of Sale"));
            l.currency = upper(c.get(row, "Customer Currency"));
            l.merchantCur = upper(c.get(row, "Partner Share Currency"));
            try {
                l.quantity = parseQuantity(c.get(row, "Quantity"));
            } catch (Unreadable e) {
                throw lineError(l.lineNo, "Quantity", e.getMessage());
            }
            l.amount = amount(c, row, l.lineNo, "Customer Price");
            l.merchantAmount = amount(c, row, l.lineNo, "Extended Partner Share");
            if (l.productId.isEmpty()) throw lineError(l.lineNo, "Vendor Identifier", "empty");
            if (!isCurrency(l.currency) || !isCurrency(l.merchantCur)) throw lineError(l.lineNo, "Customer Currency/Partner Share Currency", "not an ISO 4217 code");
            if (l.txnType.equals("R")) { // 반품: 부호가 어느 쪽으로 오든 음수로 맞춘다
                l.quantity = -Math.abs(l.quantity);
                l.merchantAmount = -Math.abs(l.merchantAmount);
            }
            l.amount = Math.abs(l.amount); // 한 개 값. 반품은 수량의 부호로 나타낸다
            out.lines.add(l);
        }
    }
}
