package iapkit

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// 정산 보고서 파서(plan.json design.ledger.recon). 실제 정산 파일로는 확인하지 못했다(출시 전이라 파일이 없다).
// 칸 이름과 형식은 스토어 공식 도움말(research-digest.md 5절, research-ledger-open.md 4절)을 따랐고, 시험은 그 칸 이름으로 지어낸 파일로 한다.
//
//   - google_earnings: 구글 Earnings(earnings_YYYYMM.zip 안의 CSV). 주문 하나에 Charge, Google fee, Tax, Charge refund 같은 줄이 여럿이다
//   - google_sales: 구글 Estimated sales(salesreport_YYYYMM.zip 안의 CSV). 구매자가 낸 금액이고 수수료·세금을 빼지 않은 분석용 값이다
//   - apple_financial: 애플 재무 보고서(GZIP 안의 탭 구분 .txt). 거래 번호가 없고 상품·나라·통화마다 수량과 금액이다
//   - apple_financial_detail: 애플 상세 재무 보고서. 위 칸에 Transaction Date, Settlement Date가 더 있다
//
// 공통 규칙
//   - 칸은 이름으로 읽는다(구글 문서가 칸 수에 기대지 말라고 한다). 대소문자와 띄어쓰기 차이는 무시하고, 모르는 칸은 읽지 않는다
//   - 꼭 필요한 칸이 없으면 무엇이 없는지 알려 주며 파일 전체를 거절한다. 줄 하나라도 금액·날짜를 읽지 못하면 그 줄 번호와 칸 이름을 알려 주며 거절한다
//   - 금액 문자열은 정수 1/1000 단위로 바꾼다(쉼표, 음수, 소수 셋째 자리까지). 그보다 작은 자리가 0이 아니면 거절한다(정확히 바꿀 수 없어서)
//   - zip(구글)과 gzip(애플)을 풀고, UTF-8 BOM과 UTF-16을 처리한다. 푼 크기와 줄 수에 상한이 있다(압축 폭탄 방지)
//
// 확인하지 못한 것(코드가 가정하지 않고 넓게 받는다)
//   - 구글 Tax, Google fee 줄의 부호: 부호를 믿지 않고 절댓값과 Transaction Type으로 판단한다(recon.go)
//   - 구글 Earnings의 날짜 시간대: 도움말끼리 태평양 시간과 UTC로 어긋난다. Transaction Time에 PDT, PST, UTC 같은 이름이 있으면 그것을 쓰고,
//     없으면 올릴 때 고른 시간대(기본 America/Los_Angeles)로 읽는다
//   - 애플 반품(Sale or Return = R) 줄의 수량·금액 부호: 문서가 둘 다 적는다. R이면 수량과 금액을 음수로 맞춘다(이미 음수면 그대로)
//   - 애플 꼬리 줄(합계 줄): 있는지 확인 못 했다. Start Date가 날짜가 아닌 줄은 건너뛰고 skipped로 센다
//   - zip 안의 파일 이름, 인코딩: 확인 못 했다. .csv가 하나면 그것을, 파일이 하나뿐이면 그것을 읽는다

// 크기 상한. 시험이 줄여 쓴다.
var (
	iapReconMaxBody  int64 = 32 << 20  // 올리는 파일(압축된 채)
	iapReconMaxPlain int64 = 256 << 20 // 푼 크기
	iapReconMaxLines       = 1_000_000 // 줄 수
)

// 한 줄의 칸 수 상한. 실제 보고서는 수십 칸이다. 없으면 빈 칸만 늘어놓은 작은 압축 파일이 메모리를 크게 쓴다
const iapReconMaxCols = 500

var errReconCols = apiError{413, "recon_too_large", fmt.Sprintf("칸이 너무 많아요(%d칸까지)", iapReconMaxCols)}

// 보고서 종류
const (
	reconGoogleEarnings = "google_earnings"
	reconGoogleSales    = "google_sales"
	reconAppleFinancial = "apple_financial"
	reconAppleDetail    = "apple_financial_detail"
)

var iapReconKinds = []string{reconGoogleEarnings, reconGoogleSales, reconAppleFinancial, reconAppleDetail}

func reconIsGoogle(kind string) bool { return kind == reconGoogleEarnings || kind == reconGoogleSales }

// reconDefaultTZ는 날짜만 있는 칸을 읽는 기본 시간대다. 구글 Earnings 도움말은 태평양 시간이라 하고(다른 도움말은 UTC),
// Estimated sales의 Order Charged Date는 UTC라고 적혀 있다. 애플 회계 달력의 시간대는 확인 못 해 태평양 시간으로 둔다.
func reconDefaultTZ(kind string) string {
	if kind == reconGoogleSales {
		return "UTC"
	}
	return "America/Los_Angeles"
}

// iapReconLine은 파싱한 줄 하나다(iap_recon_lines와 같다). 쓰지 않는 칸은 빈 값이다.
type iapReconLine struct {
	LineNo         int
	OrderID        string
	TxnType        string
	RefundType     string
	OccurredAt     time.Time
	StartDate      time.Time
	EndDate        time.Time
	ProductID      string
	Country        string
	Currency       string
	Amount         int64
	Quantity       int
	Tax            int64
	MerchantCur    string
	MerchantAmount int64
}

// iapReconParsed는 파일 하나를 읽은 결과다.
type iapReconParsed struct {
	Lines   []iapReconLine
	Skipped int
	// Raw는 보관할 원문(gzip)이다. Removed는 원문에서 지운 칸(구글의 구매자 위치·기기 칸)
	Raw     []byte
	Removed []string
}

// errReconFile은 파일을 읽을 수 없다는 뜻이다(400 recon_bad_file). 무엇이 문제인지 문구에 담는다.
func errReconFile(format string, args ...any) error {
	return apiError{400, "recon_bad_file", fmt.Sprintf(format, args...)}
}

var errReconTooLarge = apiError{413, "recon_too_large", "파일이 너무 커요"}

// reconPlain은 올린 바이트를 푼다. zip이면 안의 CSV 하나, gzip이면 푼 내용, 아니면 그대로다.
func reconPlain(body []byte) ([]byte, error) {
	limit := func(r io.Reader) ([]byte, error) {
		b, err := io.ReadAll(io.LimitReader(r, iapReconMaxPlain+1))
		if err != nil {
			return nil, errReconFile("압축을 풀 수 없어요: %v", err)
		}
		if int64(len(b)) > iapReconMaxPlain {
			return nil, errReconTooLarge
		}
		return b, nil
	}
	switch {
	case bytes.HasPrefix(body, []byte("PK\x03\x04")):
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			return nil, errReconFile("zip을 열 수 없어요: %v", err)
		}
		var files, csvs []*zip.File
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			files = append(files, f)
			if strings.HasSuffix(strings.ToLower(f.Name), ".csv") {
				csvs = append(csvs, f)
			}
		}
		pick := csvs
		if len(pick) == 0 {
			pick = files
		}
		if len(pick) != 1 {
			return nil, errReconFile("zip 안에서 읽을 파일 하나를 고를 수 없어요(.csv %d개, 파일 %d개)", len(csvs), len(files))
		}
		rc, err := pick[0].Open()
		if err != nil {
			return nil, errReconFile("zip 안의 파일을 열 수 없어요: %v", err)
		}
		defer rc.Close()
		return limit(rc)
	case bytes.HasPrefix(body, []byte{0x1f, 0x8b}):
		gr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, errReconFile("gzip을 열 수 없어요: %v", err)
		}
		defer gr.Close()
		return limit(gr)
	}
	if int64(len(body)) > iapReconMaxPlain {
		return nil, errReconTooLarge
	}
	return body, nil
}

// reconText는 바이트를 UTF-8 글로 바꾼다. UTF-8 BOM은 떼고, UTF-16(BOM이 있거나 둘째 바이트마다 0)은 풀어 쓴다.
func reconText(b []byte) (string, error) {
	switch {
	case bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}):
		b = b[3:]
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}):
		return reconUTF16(b[2:], false)
	case bytes.HasPrefix(b, []byte{0xFE, 0xFF}):
		return reconUTF16(b[2:], true)
	case len(b) >= 4 && b[0] != 0 && b[1] == 0 && b[2] != 0 && b[3] == 0:
		return reconUTF16(b, false)
	case len(b) >= 4 && b[0] == 0 && b[1] != 0 && b[2] == 0 && b[3] != 0:
		return reconUTF16(b, true)
	}
	if !utf8.Valid(b) {
		return "", errReconFile("글자 인코딩을 알 수 없어요(UTF-8이나 UTF-16이어야 해요)")
	}
	return string(b), nil
}

func reconUTF16(b []byte, big bool) (string, error) {
	if len(b)%2 != 0 {
		return "", errReconFile("UTF-16 파일의 길이가 홀수예요")
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		if big {
			u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
		} else {
			u[i] = uint16(b[2*i+1])<<8 | uint16(b[2*i])
		}
	}
	return string(utf16.Decode(u)), nil
}

// reconHeaderKey는 칸 이름을 비교하기 좋게 만든다(소문자, 띄어쓰기 하나, 앞뒤 공백 없음).
func reconHeaderKey(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimPrefix(s, "\ufeff"))), " ")
}

// reconColumns는 칸 이름 → 칸 번호다.
type reconColumns map[string]int

func reconHeader(row []string) reconColumns {
	c := reconColumns{}
	for i, h := range row {
		k := reconHeaderKey(h)
		if _, dup := c[k]; !dup && k != "" {
			c[k] = i
		}
	}
	return c
}

// need는 꼭 필요한 칸이 모두 있는지 본다. 없으면 없는 칸 이름을 모두 알려 준다.
func (c reconColumns) need(names ...string) error {
	var missing []string
	for _, n := range names {
		if _, ok := c[reconHeaderKey(n)]; !ok {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return apiError{400, "recon_missing_columns", "꼭 필요한 칸이 없어요: " + strings.Join(missing, ", ")}
	}
	return nil
}

// get은 줄에서 그 이름의 칸 값을 준다(칸이 없거나 줄이 짧으면 빈 값).
func (c reconColumns) get(row []string, name string) string {
	i, ok := c[reconHeaderKey(name)]
	if !ok || i >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[i])
}

// iapParseMilli는 금액 문자열을 1/1000 단위 정수로 정확히 바꾼다.
// 받는 모양: "4900", "4,900.00", "-1.23", "+3", "(1.23)"(괄호는 음수), "0.5", ".5". 소수 셋째 자리 아래가 0이 아니면 오류다.
func iapParseMilli(s string) (int64, error) {
	s = strings.TrimSpace(s)
	neg := false
	if strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")") {
		neg, s = true, strings.TrimSpace(s[1:len(s)-1])
	}
	switch {
	case strings.HasPrefix(s, "-"):
		neg, s = !neg, s[1:]
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	}
	s = strings.ReplaceAll(s, ",", "")
	if s == "" {
		return 0, errors.New("empty amount")
	}
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" && frac == "" {
		return 0, errors.New("empty amount")
	}
	for _, part := range []string{whole, frac} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return 0, fmt.Errorf("not a number: %q", s)
			}
		}
	}
	if len(frac) > 3 {
		if strings.Trim(frac[3:], "0") != "" {
			return 0, fmt.Errorf("more than 3 decimal places: %q", s)
		}
		frac = frac[:3]
	}
	frac += strings.Repeat("0", 3-len(frac))
	whole = strings.TrimLeft(whole, "0")
	if len(whole) > 15 { // 원장 가격 상한(iapMaxPrice = 1e15 milli)보다 넉넉하게, int64를 넘지 않게
		return 0, fmt.Errorf("amount too large: %q", s)
	}
	var w int64
	if whole != "" {
		var err error
		if w, err = strconv.ParseInt(whole, 10, 64); err != nil {
			return 0, err
		}
	}
	f, _ := strconv.ParseInt(frac, 10, 64)
	v := w*1000 + f
	if neg {
		v = -v
	}
	return v, nil
}

// reconInt는 수량을 읽는다(쉼표, 부호 허용, 소수는 .0만).
func reconInt(s string) (int, error) {
	m, err := iapParseMilli(s)
	if err != nil {
		return 0, err
	}
	if m%1000 != 0 || m/1000 > 1e9 || m/1000 < -1e9 {
		return 0, fmt.Errorf("not a whole quantity: %q", s)
	}
	return int(m / 1000), nil
}

// 구글 Earnings의 시각 칸: Transaction Date "Nov 3, 2026"(MMM DD, YYYY), Transaction Time "12:00:00 PM PDT"
var reconTZAbbr = map[string]int{"PDT": -7 * 3600, "PST": -8 * 3600, "UTC": 0, "GMT": 0, "Z": 0}

func reconGoogleTime(date, clock string, loc *time.Location) (time.Time, error) {
	var d time.Time
	var err error
	for _, layout := range []string{"Jan 2, 2006", "Jan 02, 2006", "2006-01-02", "January 2, 2006"} {
		if d, err = time.ParseInLocation(layout, date, time.UTC); err == nil {
			break
		}
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("date %q", date)
	}
	h, m, sec := 0, 0, 0
	zone := loc
	if clock != "" {
		f := strings.Fields(clock)
		if len(f) >= 2 {
			last := strings.ToUpper(f[len(f)-1])
			if off, ok := reconTZAbbr[last]; ok { // AM, PM은 표에 없다
				zone = time.FixedZone(last, off)
				f = f[:len(f)-1]
			}
		}
		t, err := time.Parse("3:04:05 PM", strings.Join(f, " "))
		if err != nil {
			if t, err = time.Parse("15:04:05", strings.Join(f, " ")); err != nil {
				return time.Time{}, fmt.Errorf("time %q", clock)
			}
		}
		h, m, sec = t.Hour(), t.Minute(), t.Second()
	}
	return time.Date(d.Year(), d.Month(), d.Day(), h, m, sec, 0, zone), nil
}

// 애플 날짜 칸: MM/DD/YYYY
func reconAppleDate(s string) (time.Time, bool) {
	for _, layout := range []string{"01/02/2006", "1/2/2006"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// 구글 보고서에서 보관하기 전에 지우는 칸: 구매자의 위치(주, 우편번호, 도시)와 기기.
// 장부·대사에 쓰지 않고, 원장이 모으지 않는 자료라 보관하면 새로 모으는 개인정보가 된다
var reconPersonalColumn = regexp.MustCompile(`(?i)(postcode|postal|zip|city|buyer state|state of buyer|device|hardware)`)

// reconGoogleRaw는 보관할 구글 원문이다. 개인정보 칸을 지운 CSV(UTF-8)를 gzip으로 묶는다.
func reconGoogleRaw(rows [][]string) ([]byte, []string, error) {
	if len(rows) == 0 {
		return reconGzip(nil)
	}
	keep := []int{}
	var removed []string
	for i, h := range rows[0] {
		if reconPersonalColumn.MatchString(h) {
			removed = append(removed, strings.TrimSpace(h))
			continue
		}
		keep = append(keep, i)
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	out := make([]string, len(keep))
	for _, row := range rows {
		for j, i := range keep {
			out[j] = ""
			if i < len(row) {
				out[j] = row[i]
			}
		}
		if err := w.Write(out); err != nil {
			return nil, nil, err
		}
	}
	w.Flush()
	raw, _, err := reconGzip(buf.Bytes())
	return raw, removed, err
}

func reconGzip(b []byte) ([]byte, []string, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(b); err != nil {
		return nil, nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), nil, nil
}

// iapParseReport는 올린 파일을 종류에 맞게 읽는다. loc은 날짜만 있는 칸을 읽는 시간대다.
func iapParseReport(kind string, body []byte, loc *time.Location) (iapReconParsed, error) {
	var out iapReconParsed
	plain, err := reconPlain(body)
	if err != nil {
		return out, err
	}
	text, err := reconText(plain)
	if err != nil {
		return out, err
	}
	var rows [][]string
	if reconIsGoogle(kind) {
		// 한 줄을 다 나누기 전에 거른다. 따옴표 안의 쉼표가 있을 수 있어 넉넉히 본다(정확한 칸 수는 아래에서)
		for l := range strings.Lines(text) {
			if strings.Count(l, ",") > 20*iapReconMaxCols {
				return out, errReconCols
			}
		}
		cr := csv.NewReader(strings.NewReader(text))
		cr.FieldsPerRecord = -1
		cr.LazyQuotes = true
		cr.ReuseRecord = false
		for {
			row, err := cr.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return out, errReconFile("CSV를 읽을 수 없어요: %v", err)
			}
			if len(row) > iapReconMaxCols {
				return out, errReconCols
			}
			rows = append(rows, row)
			if len(rows) > iapReconMaxLines+1 {
				return out, apiError{413, "recon_too_large", fmt.Sprintf("줄이 너무 많아요(%d줄까지)", iapReconMaxLines)}
			}
		}
	} else {
		// 애플은 탭 구분이고 따옴표를 쓰지 않는다(상품 이름에 따옴표가 들어가도 그대로 둔다)
		for l := range strings.SplitSeq(text, "\n") {
			l = strings.TrimRight(l, "\r")
			if strings.Count(l, "\t") >= iapReconMaxCols {
				return out, errReconCols
			}
			rows = append(rows, strings.Split(l, "\t"))
			if len(rows) > iapReconMaxLines+2 {
				return out, apiError{413, "recon_too_large", fmt.Sprintf("줄이 너무 많아요(%d줄까지)", iapReconMaxLines)}
			}
		}
	}
	// 빈 줄은 건너뛴다(끝의 빈 줄 포함)
	first := -1
	for i, r := range rows {
		if strings.TrimSpace(strings.Join(r, "")) != "" {
			first = i
			break
		}
	}
	if first < 0 {
		return out, errReconFile("빈 파일이에요")
	}
	cols := reconHeader(rows[first])
	switch kind {
	case reconGoogleEarnings:
		err = parseGoogleEarnings(&out, cols, rows, first, loc)
	case reconGoogleSales:
		err = parseGoogleSales(&out, cols, rows, first)
	case reconAppleFinancial, reconAppleDetail:
		err = parseAppleFinancial(&out, cols, rows, first, kind == reconAppleDetail)
	default:
		return out, bad
	}
	if err != nil {
		return out, err
	}
	if len(out.Lines) == 0 {
		return out, errReconFile("읽을 줄이 하나도 없어요")
	}
	if reconIsGoogle(kind) {
		out.Raw, out.Removed, err = reconGoogleRaw(rows[first:])
	} else if bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		out.Raw = body
	} else {
		out.Raw, _, err = reconGzip(plain)
	}
	return out, err
}

func reconBlank(row []string) bool { return strings.TrimSpace(strings.Join(row, "")) == "" }

// reconLineErr는 줄 하나를 읽지 못했다는 오류다(줄 번호는 머리 줄이 1인 파일의 줄).
func reconLineErr(line int, col string, err error) error {
	return errReconFile("%d번째 줄의 %s 칸을 읽을 수 없어요: %v", line, col, err)
}

func parseGoogleEarnings(out *iapReconParsed, c reconColumns, rows [][]string, first int, loc *time.Location) error {
	if err := c.need("Description", "Transaction Date", "Transaction Type", "Buyer Currency", "Amount (Buyer Currency)",
		"Merchant Currency", "Amount (Merchant Currency)"); err != nil {
		return err
	}
	for i := first + 1; i < len(rows); i++ {
		row := rows[i]
		if reconBlank(row) {
			continue
		}
		n := i - first + 1
		l := iapReconLine{LineNo: n, OrderID: c.get(row, "Description"), TxnType: c.get(row, "Transaction Type"),
			RefundType: c.get(row, "Refund Type"), ProductID: c.get(row, "SKU ID"), Country: strings.ToUpper(c.get(row, "Buyer Country")),
			Currency: strings.ToUpper(c.get(row, "Buyer Currency")), MerchantCur: strings.ToUpper(c.get(row, "Merchant Currency"))}
		if l.OrderID == "" || l.TxnType == "" {
			return reconLineErr(n, "Description/Transaction Type", errors.New("empty"))
		}
		t, err := reconGoogleTime(c.get(row, "Transaction Date"), c.get(row, "Transaction Time"), loc)
		if err != nil {
			return reconLineErr(n, "Transaction Date", err)
		}
		l.OccurredAt = t
		if l.Amount, err = iapParseMilli(c.get(row, "Amount (Buyer Currency)")); err != nil {
			return reconLineErr(n, "Amount (Buyer Currency)", err)
		}
		if l.MerchantAmount, err = iapParseMilli(c.get(row, "Amount (Merchant Currency)")); err != nil {
			return reconLineErr(n, "Amount (Merchant Currency)", err)
		}
		if !iapCurrencyCode.MatchString(l.Currency) || !iapCurrencyCode.MatchString(l.MerchantCur) {
			return reconLineErr(n, "Buyer Currency/Merchant Currency", errors.New("not an ISO 4217 code"))
		}
		out.Lines = append(out.Lines, l)
	}
	return nil
}

func parseGoogleSales(out *iapReconParsed, c reconColumns, rows [][]string, first int) error {
	if err := c.need("Order Number", "Order Charged Date", "Financial Status", "Currency of Sale", "Charged Amount"); err != nil {
		return err
	}
	for i := first + 1; i < len(rows); i++ {
		row := rows[i]
		if reconBlank(row) {
			continue
		}
		n := i - first + 1
		l := iapReconLine{LineNo: n, OrderID: c.get(row, "Order Number"), TxnType: strings.ToLower(c.get(row, "Financial Status")),
			ProductID: c.get(row, "SKU ID"), Country: strings.ToUpper(c.get(row, "Country of Buyer")), Currency: strings.ToUpper(c.get(row, "Currency of Sale"))}
		if l.OrderID == "" || l.TxnType == "" {
			return reconLineErr(n, "Order Number/Financial Status", errors.New("empty"))
		}
		// 시각: Order Charged Timestamp(유닉스 초)가 있으면 그것, 없으면 Order Charged Date(UTC, YYYY-MM-DD)
		if ts := c.get(row, "Order Charged Timestamp"); ts != "" {
			sec, err := strconv.ParseInt(ts, 10, 64)
			if err != nil || sec <= 0 {
				return reconLineErr(n, "Order Charged Timestamp", fmt.Errorf("%q", ts))
			}
			l.OccurredAt = time.Unix(sec, 0).UTC()
		} else {
			t, err := time.Parse("2006-01-02", c.get(row, "Order Charged Date"))
			if err != nil {
				return reconLineErr(n, "Order Charged Date", err)
			}
			l.OccurredAt = t
		}
		var err error
		if l.Amount, err = iapParseMilli(c.get(row, "Charged Amount")); err != nil {
			return reconLineErr(n, "Charged Amount", err)
		}
		if v := c.get(row, "Taxes Collected"); v != "" {
			if l.Tax, err = iapParseMilli(v); err != nil {
				return reconLineErr(n, "Taxes Collected", err)
			}
		}
		if !iapCurrencyCode.MatchString(l.Currency) {
			return reconLineErr(n, "Currency of Sale", errors.New("not an ISO 4217 code"))
		}
		out.Lines = append(out.Lines, l)
	}
	return nil
}

func parseAppleFinancial(out *iapReconParsed, c reconColumns, rows [][]string, first int, detail bool) error {
	if err := c.need("Start Date", "End Date", "Vendor Identifier", "Quantity", "Extended Partner Share", "Partner Share Currency",
		"Country Of Sale", "Customer Price", "Customer Currency"); err != nil {
		return err
	}
	_ = detail // 상세 보고서의 Transaction Date, Settlement Date는 읽지 않는다(대사는 Start Date, End Date의 기간으로 묶는다)
	for i := first + 1; i < len(rows); i++ {
		row := rows[i]
		if reconBlank(row) {
			continue
		}
		n := i - first + 1
		start, ok := reconAppleDate(c.get(row, "Start Date"))
		if !ok {
			out.Skipped++ // 꼬리 줄(합계 등)로 본다
			continue
		}
		end, ok := reconAppleDate(c.get(row, "End Date"))
		if !ok || end.Before(start) {
			return reconLineErr(n, "End Date", fmt.Errorf("%q", c.get(row, "End Date")))
		}
		l := iapReconLine{LineNo: n, StartDate: start, EndDate: end, ProductID: c.get(row, "Vendor Identifier"),
			TxnType: strings.ToUpper(c.get(row, "Sale or Return")), Country: strings.ToUpper(c.get(row, "Country Of Sale")),
			Currency: strings.ToUpper(c.get(row, "Customer Currency")), MerchantCur: strings.ToUpper(c.get(row, "Partner Share Currency"))}
		var err error
		if l.Quantity, err = reconInt(c.get(row, "Quantity")); err != nil {
			return reconLineErr(n, "Quantity", err)
		}
		if l.Amount, err = iapParseMilli(c.get(row, "Customer Price")); err != nil {
			return reconLineErr(n, "Customer Price", err)
		}
		if l.MerchantAmount, err = iapParseMilli(c.get(row, "Extended Partner Share")); err != nil {
			return reconLineErr(n, "Extended Partner Share", err)
		}
		if l.ProductID == "" {
			return reconLineErr(n, "Vendor Identifier", errors.New("empty"))
		}
		if !iapCurrencyCode.MatchString(l.Currency) || !iapCurrencyCode.MatchString(l.MerchantCur) {
			return reconLineErr(n, "Customer Currency/Partner Share Currency", errors.New("not an ISO 4217 code"))
		}
		if l.TxnType == "R" { // 반품: 부호가 어느 쪽으로 오든 음수로 맞춘다
			l.Quantity = -absInt(l.Quantity)
			l.MerchantAmount = -absMilli(l.MerchantAmount)
		}
		l.Amount = absMilli(l.Amount) // 한 개 값. 반품은 수량의 부호로 나타낸다
		out.Lines = append(out.Lines, l)
	}
	return nil
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func absMilli(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
