package iapkit

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// 정산 보고서 대사 시험. 실제 정산 파일이 없어(출시 전) 스토어 공식 도움말의 칸 이름으로 지어낸 파일을 쓴다. 금액은 지어낸 값이다.

// 구글 Earnings의 칸(도움말 순서). 시험은 순서를 섞고 모르는 칸을 더해 "이름으로 읽는다"를 본다
var reconEarningsCols = []string{"Description", "Transaction Date", "Transaction Time", "Tax Type", "Transaction Type", "Refund Type", "Product Title",
	"Package ID", "Product Type", "SKU ID", "Hardware", "Buyer Country", "Buyer State", "Buyer Postcode", "Buyer Currency", "Amount (Buyer Currency)",
	"Currency Conversion Rate", "Merchant Currency", "Amount (Merchant Currency)", "Base Plan or Purchase Option ID", "Offer ID", "Group ID",
	"First USD 1M Eligible", "Service Fee %", "Fee Description", "Promotion ID", "Sales Channel"}

// reconCSV는 칸 이름 목록과 줄(칸 이름 → 값)로 CSV를 만든다. 줄에 없는 칸은 빈 값이다.
func reconCSV(cols []string, rows []map[string]string) []byte {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	_ = w.Write(cols)
	for _, r := range rows {
		out := make([]string, len(cols))
		for i, c := range cols {
			out[i] = r[c]
		}
		_ = w.Write(out)
	}
	w.Flush()
	return buf.Bytes()
}

// reconEarning은 Earnings 줄 하나다. 금액은 구매자 통화와 판매자 통화가 같다(KRW).
func reconEarning(order, date, clock, typ, sku, amount string) map[string]string {
	return map[string]string{"Description": order, "Transaction Date": date, "Transaction Time": clock, "Transaction Type": typ, "SKU ID": sku,
		"Buyer Country": "KR", "Buyer State": "Seoul", "Buyer Postcode": "99887", "Hardware": "phone-model-x", "Buyer Currency": "KRW",
		"Amount (Buyer Currency)": amount, "Currency Conversion Rate": "1.000000", "Merchant Currency": "KRW", "Amount (Merchant Currency)": amount,
		"Package ID": "com.example.app", "Product Title": "지어낸 상품"}
}

func reconZip(name string, data []byte) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, _ := zw.Create(name)
	_, _ = f.Write(data)
	_ = zw.Close()
	return buf.Bytes()
}

func reconGz(data []byte) []byte {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, _ = gw.Write(data)
	_ = gw.Close()
	return buf.Bytes()
}

// upload는 보고서를 올린다.
func (e *ledgerEnv) upload(kind, period, name string, body []byte) (int, map[string]any, string) {
	e.t.Helper()
	q := url.Values{"kind": {kind}, "period": {period}, "name": {name}}
	req := httptest.NewRequest("POST", "/admin/iap/recon/reports?"+q.Encode(), bytes.NewReader(body))
	req.Header.Set("X-Admin-Token", "ledger-admin")
	req.Header.Set("X-Admin-Name", "ops-a")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

// googleOrder는 구글 한 번 사는 상품 거래에 주문 번호를 넣는다(원장의 transaction_id는 구매 토큰).
func (e *ledgerEnv) googleOrder(token, order string) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET order_id=$2 WHERE transaction_id=$1`, token, order); err != nil {
		e.t.Fatal(err)
	}
}

func reconCounts(out map[string]any) map[string]int {
	c := map[string]int{}
	m, _ := out["counts"].(map[string]any)
	for k, v := range m {
		c[k] = int(v.(float64))
	}
	return c
}

// reconItems는 보고서 상세의 대사 결과를 키마다 준다.
func (e *ledgerEnv) reconItems(report float64) map[string]map[string]any {
	e.t.Helper()
	code, out, _ := e.do("GET", fmt.Sprintf("/admin/iap/recon/reports/%.0f?limit=500", report), "", nil)
	if code != 200 {
		e.t.Fatalf("보고서 상세: %d %v", code, out)
	}
	items := map[string]map[string]any{}
	for _, it := range out["items"].([]any) {
		m := it.(map[string]any)
		items[m["key"].(string)] = m
	}
	return items
}

func reasonsOf(it map[string]any) string {
	var rs []string
	for _, r := range it["reasons"].([]any) {
		rs = append(rs, r.(string))
	}
	return strings.Join(rs, ",")
}

// 금액 문자열 → 1/1000 단위 정수(정확히)
func TestReconParseMilli(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int64
		ok   bool
	}{
		{"4900", 4_900_000, true}, {"4,900.00", 4_900_000, true}, {"12,345.67", 12_345_670, true}, {"-1.23", -1_230, true}, {"+3", 3_000, true},
		{"(1.5)", -1_500, true}, {"0.005", 5, true}, {".5", 500, true}, {"-0.495", -495, true}, {"1.2300", 1_230, true}, {" 7 ", 7_000, true},
		{"1.2345", 0, false}, {"", 0, false}, {"abc", 0, false}, {"1.2.3", 0, false}, {"-", 0, false}, {"1e3", 0, false},
		{"9999999999999999", 0, false},
	} {
		got, err := iapParseMilli(c.in)
		if (err == nil) != c.ok || (c.ok && got != c.want) {
			t.Errorf("iapParseMilli(%q) = %d, %v; 기대 %d ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

// 파서: 칸 이름으로 읽기(순서가 달라도, 모르는 칸이 있어도), 없는 칸 알려 주기, zip·gzip·UTF-16, 애플 반품 부호와 꼬리 줄, 크기 상한
func TestReconParse(t *testing.T) {
	pt, _ := time.LoadLocation("America/Los_Angeles")
	// 구글 Earnings: 칸 순서를 거꾸로, 모르는 칸 하나 더
	cols := append([]string{"Future Column"}, reconEarningsCols...)
	for i, j := 0, len(cols)-1; i < j; i, j = i+1, j-1 {
		cols[i], cols[j] = cols[j], cols[i]
	}
	rows := []map[string]string{
		reconEarning("GPA.1111-1111-1111-11111..0", "Apr 4, 2031", "6:00:00 PM PDT", "Charge", "plus.monthly", "11,000"),
		reconEarning("GPA.1111-1111-1111-11111..0", "Apr 4, 2031", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,650"),
		reconEarning("GPA.1111-1111-1111-11112", "Dec 4, 2031", "6:00:00 AM PST", "Charge refund", "item", "-3,300"),
	}
	rows[2]["Refund Type"] = "Full"
	csvData := reconCSV(cols, rows)
	p, err := iapParseReport(reconGoogleEarnings, reconZip("earnings_203104.csv", csvData), pt)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Lines) != 3 || p.Lines[0].Amount != 11_000_000 || p.Lines[1].MerchantAmount != -1_650_000 || p.Lines[2].RefundType != "Full" ||
		p.Lines[0].ProductID != "plus.monthly" || p.Lines[0].Currency != "KRW" || p.Lines[0].LineNo != 2 {
		t.Fatalf("구글 줄: %+v", p.Lines)
	}
	if want := time.Date(2031, 4, 5, 1, 0, 0, 0, time.UTC); !p.Lines[0].OccurredAt.Equal(want) {
		t.Fatalf("PDT 시각: %v, 기대 %v", p.Lines[0].OccurredAt.UTC(), want)
	}
	if want := time.Date(2031, 12, 4, 14, 0, 0, 0, time.UTC); !p.Lines[2].OccurredAt.Equal(want) {
		t.Fatalf("PST 시각: %v, 기대 %v", p.Lines[2].OccurredAt.UTC(), want)
	}
	// 보관 원문에서 구매자 위치·기기 칸이 빠진다
	raw, _ := gzip.NewReader(bytes.NewReader(p.Raw))
	kept, _ := io.ReadAll(raw)
	for _, s := range []string{"Buyer Postcode", "Buyer State", "Hardware", "99887", "Seoul", "phone-model-x"} {
		if bytes.Contains(kept, []byte(s)) {
			t.Fatalf("보관 원문에 %q가 남음", s)
		}
	}
	if !bytes.Contains(kept, []byte("GPA.1111-1111-1111-11111..0")) || !bytes.Contains(kept, []byte("Future Column")) || len(p.Removed) != 3 {
		t.Fatalf("보관 원문: removed=%v", p.Removed)
	}
	// UTF-16(BOM)과 UTF-8 BOM도 읽는다
	u16 := utf16.Encode([]rune(string(csvData)))
	le := []byte{0xFF, 0xFE}
	for _, c := range u16 {
		le = append(le, byte(c), byte(c>>8))
	}
	for name, body := range map[string][]byte{"utf16": le, "bom": append([]byte{0xEF, 0xBB, 0xBF}, csvData...)} {
		if p, err := iapParseReport(reconGoogleEarnings, body, pt); err != nil || len(p.Lines) != 3 {
			t.Fatalf("%s: %v %d", name, err, len(p.Lines))
		}
	}
	// 없는 칸은 모두 이름으로 알려 준다
	_, err = iapParseReport(reconGoogleEarnings, reconCSV([]string{"Transaction Date", "Transaction Type", "Buyer Currency", "Amount (Buyer Currency)", "Amount (Merchant Currency)"},
		nil), pt)
	if ae, ok := err.(apiError); !ok || ae.code != "recon_missing_columns" || !strings.Contains(ae.message, "Description") || !strings.Contains(ae.message, "Merchant Currency") {
		t.Fatalf("없는 칸: %v", err)
	}
	// 금액을 정확히 못 바꾸는 줄: 줄 번호와 칸 이름
	bad := reconEarning("GPA.1", "Apr 4, 2031", "", "Charge", "x", "1.2345")
	_, err = iapParseReport(reconGoogleEarnings, reconCSV(reconEarningsCols, []map[string]string{bad}), pt)
	if ae, ok := err.(apiError); !ok || ae.code != "recon_bad_file" || !strings.Contains(ae.message, "2번째 줄") || !strings.Contains(ae.message, "Amount (Buyer Currency)") {
		t.Fatalf("틀린 금액: %v", err)
	}
	// zip 안에 csv가 둘이면 고를 수 없다
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	for _, n := range []string{"a.csv", "b.csv"} {
		f, _ := zw.Create(n)
		_, _ = f.Write(csvData)
	}
	_ = zw.Close()
	if _, err = iapParseReport(reconGoogleEarnings, zb.Bytes(), pt); err == nil || !strings.Contains(err.Error(), "zip") {
		t.Fatalf("csv 둘: %v", err)
	}
	// 빈 파일, 깨진 gzip
	if _, err = iapParseReport(reconGoogleEarnings, []byte("\n\n"), pt); err == nil {
		t.Fatal("빈 파일이 통과")
	}
	if _, err = iapParseReport(reconAppleFinancial, []byte{0x1f, 0x8b, 1, 2, 3}, pt); err == nil {
		t.Fatal("깨진 gzip이 통과")
	}
	// 애플: 탭 구분, 반품(R) 수량이 양수로 와도 음수로 맞춘다, 꼬리 줄은 건너뛴다, 상품 이름의 따옴표는 그대로
	apple := strings.Join([]string{
		"Start Date\tEnd Date\tUPC\tISRC/ISBN\tVendor Identifier\tQuantity\tPartner Share\tExtended Partner Share\tPartner Share Currency\tSale or Return\tApple Identifier\tArtist/Show/Developer/Author\tTitle\tLabel/Studio/Network/Developer/Publisher\tGrid\tProduct Type Identifier\tISAN/Other Identifier\tCountry Of Sale\tPre-order Flag\tPromo Code\tCustomer Price\tCustomer Currency",
		"04/01/2031\t04/30/2031\t\t\tplus.monthly\t2\t7700.00\t15400.00\tKRW\tS\t1\tdev\t\"Plus\" 월간\t\t\tIAY\t\tKR\t\t\t11000.00\tKRW",
		"04/01/2031\t04/30/2031\t\t\tplus.monthly\t1\t7700.00\t7700.00\tKRW\tR\t1\tdev\tPlus\t\t\tIAY\t\tKR\t\t\t11000.00\tKRW",
		"04/01/2031\t04/30/2031\t\t\tplus.monthly\t-1\t7700.00\t-7700.00\tKRW\tR\t1\tdev\tPlus\t\t\tIAY\t\tKR\t\t\t-11000.00\tKRW",
		"Total_Rows\t3",
		"",
	}, "\n")
	p, err = iapParseReport(reconAppleFinancial, reconGz([]byte(apple)), pt)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Lines) != 3 || p.Skipped != 1 || p.Lines[0].Quantity != 2 || p.Lines[1].Quantity != -1 || p.Lines[2].Quantity != -1 ||
		p.Lines[1].MerchantAmount != -7_700_000 || p.Lines[2].MerchantAmount != -7_700_000 || p.Lines[2].Amount != 11_000_000 {
		t.Fatalf("애플 줄: %+v skipped=%d", p.Lines, p.Skipped)
	}
	if len(p.Raw) == 0 || p.Removed != nil {
		t.Fatal("애플 원문")
	}
	// 압축을 푼 크기 상한(압축 폭탄)
	old := iapReconMaxPlain
	iapReconMaxPlain = 1 << 10
	defer func() { iapReconMaxPlain = old }()
	if _, err = iapParseReport(reconAppleFinancial, reconGz(bytes.Repeat([]byte("0"), 1<<12)), pt); err != errReconTooLarge {
		t.Fatalf("푼 크기 상한: %v", err)
	}
}

// 구글 Earnings 대사: 상태 다섯 가지, 같은 파일 다시 올리기, 처리(사유), 다시 맞추기, 수수료 차액과 확정 조정 분개, 앞 보고서 대체
func TestReconGoogleEarnings(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.k.ledger.setFeeRate(func(FeeInput) int { return 1500 })
	g := func(txn, kind, product string, price int64, at, revoked string) {
		e.buy(lb{route: "google", txn: txn, kind: kind, product: product, price: price, at: at, revoked: revoked})
	}
	g("GPA.1000-0000-0000-00001..0", "subscription", "plus.monthly", 11_000_000, "2031-04-05 10:00", "") // A 맞음
	g("GPA.1000-0000-0000-00002..0", "subscription", "plus.monthly", 11_000_000, "2031-04-06 10:00", "") // B 금액 다름
	g("tok-secret-C", "product", "item.small", 3_300_000, "2031-04-07 10:00", "")                        // C 보고서는 환불, 원장은 아님
	e.googleOrder("tok-secret-C", "GPA.1000-0000-0000-00003")
	g("GPA.1000-0000-0000-00005..0", "subscription", "plus.monthly", 11_000_000, "2031-04-10 10:00", "") // E 원장에만
	g("GPA.1000-0000-0000-00006..0", "subscription", "plus.monthly", 11_000_000, "2031-04-28 10:00", "") // F 보고서가 다룬 때 뒤(pending)
	g("tok-secret-G", "product", "item.big", 11_000_000, "2031-04-08 10:00", "")                         // G Charge + Tax = 원장 가격
	e.googleOrder("tok-secret-G", "GPA.1000-0000-0000-00007")
	g("tok-secret-H", "product", "item.small", 3_300_000, "2031-04-09 10:00", "2031-04-12 10:00") // H 원장은 환불, 보고서는 아님
	e.googleOrder("tok-secret-H", "GPA.1000-0000-0000-00008")
	g("GPA.1000-0000-0000-00010..0", "subscription", "plus.monthly", 11_000_000, "2031-05-02 10:00", "") // 다른 달: 결과에 없어야 한다
	if res, err := e.k.iapLedgerFill(e.ctx); err != nil {
		t.Fatalf("채우기: %v %+v", err, res)
	}
	rows := []map[string]string{
		reconEarning("GPA.1000-0000-0000-00001..0", "Apr 4, 2031", "6:00:00 PM PDT", "Charge", "plus.monthly", "11,000"),
		reconEarning("GPA.1000-0000-0000-00001..0", "Apr 4, 2031", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,650"),
		reconEarning("GPA.1000-0000-0000-00002..0", "Apr 5, 2031", "6:00:00 PM PDT", "Charge", "plus.monthly", "9,900"),
		reconEarning("GPA.1000-0000-0000-00002..0", "Apr 5, 2031", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,485"),
		reconEarning("GPA.1000-0000-0000-00003", "Apr 6, 2031", "6:00:00 PM PDT", "Charge", "item.small", "3,300"),
		reconEarning("GPA.1000-0000-0000-00003", "Apr 6, 2031", "6:00:00 PM PDT", "Google fee", "item.small", "-495"),
		reconEarning("GPA.1000-0000-0000-00003", "Apr 15, 2031", "9:00:00 AM PDT", "Charge refund", "item.small", "-3,300"),
		reconEarning("GPA.1000-0000-0000-00003", "Apr 15, 2031", "9:00:00 AM PDT", "Google fee refund", "item.small", "495"),
		reconEarning("GPA.1000-0000-0000-00007", "Apr 7, 2031", "6:00:00 PM PDT", "Charge", "item.big", "10,000"),
		reconEarning("GPA.1000-0000-0000-00007", "Apr 7, 2031", "6:00:00 PM PDT", "Tax", "item.big", "1,000"),
		reconEarning("GPA.1000-0000-0000-00007", "Apr 7, 2031", "6:00:00 PM PDT", "Google fee", "item.big", "-1,500"),
		reconEarning("GPA.1000-0000-0000-00008", "Apr 8, 2031", "6:00:00 PM PDT", "Charge", "item.small", "3,300"),
		reconEarning("GPA.1000-0000-0000-00008", "Apr 8, 2031", "6:00:00 PM PDT", "Google fee", "item.small", "-495"),
		reconEarning("GPA.1000-0000-0000-00009", "Apr 20, 2031", "12:00:00 PM PDT", "Charge", "item.other", "4,900"), // D 보고서에만
		reconEarning("GPA.1000-0000-0000-00009", "Apr 20, 2031", "12:00:00 PM PDT", "Google fee", "item.other", "-735"),
	}
	rows[6]["Refund Type"] = "Full"
	file := reconZip("earnings_203104.csv", reconCSV(reconEarningsCols, rows))
	// 토큰이 없으면 없는 경로
	t.Setenv("ADMIN_TOKEN", "other")
	if code, _, _ := e.upload(reconGoogleEarnings, "2031-04", "earnings_203104.zip", file); code != 404 {
		t.Fatalf("토큰 없이 올리기: %d", code)
	}
	t.Setenv("ADMIN_TOKEN", "ledger-admin")
	// 파일 이름의 달과 고른 달이 다르면 거절
	if code, out, _ := e.upload(reconGoogleEarnings, "2031-03", "earnings_203104.zip", file); code != 400 || errCode(out) != "recon_period_mismatch" {
		t.Fatalf("달 다름: %d %v", code, out)
	}
	code, out, raw := e.upload(reconGoogleEarnings, "2031-04", "earnings_203104.zip", file)
	if code != 201 {
		t.Fatalf("올리기: %d %s", code, raw)
	}
	for _, s := range []string{"tok-secret", "transaction"} {
		if strings.Contains(raw, s) {
			t.Fatalf("응답에 %q", s)
		}
	}
	want := map[string]int{"matched": 2, "mismatch": 3, "only_store": 1, "only_ledger": 1, "pending": 1, "unresolved": 6}
	if c := reconCounts(out); fmt.Sprint(c) != fmt.Sprint(want) {
		t.Fatalf("상태별 수 %v, 기대 %v", c, want)
	}
	rep := out["report"].(map[string]any)
	reportID := rep["id"].(float64)
	if rep["lines"].(float64) != 15 || rep["uploadedBy"] != "ops-a" || !strings.Contains(fmt.Sprint(rep["rawNote"]), "Buyer Postcode") ||
		rep["timezone"] != "America/Los_Angeles" {
		t.Fatalf("보고서: %v", rep)
	}
	items := e.reconItems(reportID)
	check := func(key, status, reasons string) map[string]any {
		t.Helper()
		it := items[key]
		if it == nil || it["status"] != status || reasonsOf(it) != reasons {
			t.Fatalf("%s: %v (기대 %s %s)", key, it, status, reasons)
		}
		return it
	}
	a := check("GPA.1000-0000-0000-00001..0", "matched", "")
	if a["storeFeeMilli"].(float64) != 1_650_000 || a["storeNetMilli"].(float64) != 9_350_000 || a["purchaseId"] == nil || a["ledgerAmountMilli"].(float64) != 11_000_000 {
		t.Fatalf("A 금액: %v", a)
	}
	check("GPA.1000-0000-0000-00002..0", "mismatch", "amount")
	c := check("GPA.1000-0000-0000-00003", "mismatch", "refund")
	if c["storeRefunded"] != true || c["ledgerRefunded"] != false || c["storeFeeMilli"].(float64) != 0 {
		t.Fatalf("C: %v", c)
	}
	check("GPA.1000-0000-0000-00007", "matched", "")
	check("GPA.1000-0000-0000-00008", "mismatch", "refund")
	check("GPA.1000-0000-0000-00009", "only_store", "")
	check("GPA.1000-0000-0000-00005..0", "only_ledger", "")
	check("GPA.1000-0000-0000-00006..0", "pending", "")
	if len(items) != 8 {
		t.Fatalf("결과 %d줄(다른 달 거래가 섞임?)", len(items))
	}
	// 같은 파일을 다시 올리면 처음 것을 준다. 결과가 늘지 않는다
	code, out, _ = e.upload(reconGoogleEarnings, "2031-04", "다시.zip", file)
	if code != 200 || out["duplicate"] != true || out["report"].(map[string]any)["id"].(float64) != reportID {
		t.Fatalf("같은 파일: %d %v", code, out)
	}
	var n int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_recon_items`).Scan(&n); err != nil || n != 8 {
		t.Fatalf("결과 줄 %d %v", n, err)
	}
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_recon_reports`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("보고서 %d %v", n, err)
	}
	// 처리: 사유 필수, 맞은 줄은 처리할 것 없음, 두 번 처리 안 됨
	idOf := func(key string) float64 { return items[key]["id"].(float64) }
	resolve := func(key, reason string) (int, map[string]any) {
		var body any
		if reason != "" {
			body = map[string]any{"reason": reason}
		}
		code, out, _ := e.do("POST", fmt.Sprintf("/admin/iap/recon/items/%.0f/resolve", idOf(key)), "ops-b", body)
		return code, out
	}
	if code, out = resolve("GPA.1000-0000-0000-00002..0", ""); code != 400 || errCode(out) != "ledger_reason_required" {
		t.Fatalf("사유 없이: %d %v", code, out)
	}
	if code, out = resolve("GPA.1000-0000-0000-00002..0", "할인 쿠폰 금액, 스토어 기준이 맞음"); code != 200 || out["resolvedBy"] != "ops-b" {
		t.Fatalf("처리: %d %v", code, out)
	}
	if code, out = resolve("GPA.1000-0000-0000-00002..0", "또"); code != 409 || errCode(out) != "recon_already_resolved" {
		t.Fatalf("두 번 처리: %d %v", code, out)
	}
	if code, out = resolve("GPA.1000-0000-0000-00001..0", "맞음"); code != 409 || errCode(out) != "recon_nothing_to_resolve" {
		t.Fatalf("맞은 줄 처리: %d %v", code, out)
	}
	if code, out = resolve("GPA.1000-0000-0000-00008", "확인함"); code != 200 {
		t.Fatalf("H 처리: %d %v", code, out)
	}
	// 수수료 차액: 같은 통화(KRW)이고 원장과 짝이 있는 것만. 보고서 1650+1485+0+1500+495, 장부 1650+1650+495+1650+(H: 환불로 0)
	code, out, _ = e.do("GET", "/admin/iap/recon/confirm?kind=google_earnings&period=2031-04", "", nil)
	if code != 200 {
		t.Fatalf("차액: %d %v", code, out)
	}
	curs := out["currencies"].([]any)
	krw := curs[0].(map[string]any)
	if len(curs) != 1 || krw["currency"] != "KRW" || krw["reportFeeMilli"].(float64) != 5_130_000 || krw["ledgerFeeMilli"].(float64) != 5_445_000 ||
		krw["diffMilli"].(float64) != -315_000 || krw["items"].(float64) != 5 {
		t.Fatalf("차액: %v", krw)
	}
	if out["skipped"].(map[string]any)["noLedger"].(float64) != 1 {
		t.Fatalf("원장 없는 줄: %v", out["skipped"])
	}
	// 처리하지 않은 결과가 있으면 적지 않는다
	confirm := func() (int, map[string]any) {
		code, out, _ := e.do("POST", "/admin/iap/recon/confirm", "ops-b", map[string]any{"kind": "google_earnings", "period": "2031-04", "currency": "KRW"})
		return code, out
	}
	if code, out = confirm(); code != 409 || errCode(out) != "recon_unresolved" {
		t.Fatalf("미처리 중 확정: %d %v", code, out)
	}
	// 다시 맞춰도 결과가 그대로면 처리 표시가 남는다. 원장이 바뀌면(H의 가격) 지워진다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET price_milli=3000000 WHERE transaction_id='tok-secret-H'`); err != nil {
		t.Fatal(err)
	}
	code, out, _ = e.do("POST", "/admin/iap/recon/reconcile", "", map[string]any{"kind": "google_earnings", "period": "2031-04"})
	if code != 200 {
		t.Fatalf("다시 맞추기: %d %v", code, out)
	}
	items = e.reconItems(reportID)
	if items["GPA.1000-0000-0000-00002..0"]["resolvedBy"] != "ops-b" {
		t.Fatalf("그대로인 결과의 처리 표시가 지워짐: %v", items["GPA.1000-0000-0000-00002..0"])
	}
	h := check("GPA.1000-0000-0000-00008", "mismatch", "amount,refund")
	if h["resolvedAt"] != nil {
		t.Fatalf("바뀐 결과의 처리 표시가 남음: %v", h)
	}
	if len(items) != 8 {
		t.Fatalf("다시 맞춘 뒤 결과 %d줄", len(items))
	}
	// 남은 것을 모두 처리하고 확정
	_, open, _ := e.do("GET", fmt.Sprintf("/admin/iap/recon/reports/%.0f?status=open", reportID), "", nil)
	for _, it := range open["items"].([]any) {
		id := it.(map[string]any)["id"].(float64)
		if code, _, _ := e.do("POST", fmt.Sprintf("/admin/iap/recon/items/%.0f/resolve", id), "ops-b", map[string]any{"reason": "원본 확인"}); code != 200 {
			t.Fatalf("처리 %v: %d", id, code)
		}
	}
	code, out = confirm()
	if code != 201 || out["posted"] != true || out["diffMilli"].(float64) != -315_000 || out["period"] != "2031-04" {
		t.Fatalf("확정: %d %v", code, out)
	}
	jid := int64(out["id"].(float64))
	var basis, kind, memo, actor string
	if err := e.db.QueryRow(e.ctx, `SELECT basis, kind, memo, actor FROM iap_journal WHERE id=$1`, jid).Scan(&basis, &kind, &memo, &actor); err != nil ||
		basis != "confirmed" || kind != "adjustment" || actor != "ops-b" || !strings.Contains(memo, "google_earnings 2031-04 KRW") {
		t.Fatalf("확정 분개: %s %s %s %s %v", basis, kind, memo, actor, err)
	}
	var d, cr int64
	if err := e.db.QueryRow(e.ctx, `SELECT sum(debit_milli) FILTER (WHERE account='store_receivable'), sum(credit_milli) FILTER (WHERE account='store_fee')
		FROM iap_journal_lines WHERE journal_id=$1`, jid).Scan(&d, &cr); err != nil || d != 315_000 || cr != 315_000 {
		t.Fatalf("확정 분개 줄: %d %d %v", d, cr, err)
	}
	// 두 번 눌러도 한 번만, 차액은 0이 된다
	if code, out = confirm(); code != 200 || out["posted"] != false {
		t.Fatalf("두 번 확정: %d %v", code, out)
	}
	_, out, _ = e.do("GET", "/admin/iap/recon/confirm?kind=google_earnings&period=2031-04", "", nil)
	krw = out["currencies"].([]any)[0].(map[string]any)
	if krw["diffMilli"].(float64) != 0 || krw["confirmedMilli"].(float64) != -315_000 {
		t.Fatalf("확정 뒤 차액: %v", krw)
	}
	// Estimated sales에는 수수료가 없다
	if code, out, _ = e.do("GET", "/admin/iap/recon/confirm?kind=google_sales&period=2031-04", "", nil); code != 400 || errCode(out) != "recon_no_fee" {
		t.Fatalf("sales 차액: %d %v", code, out)
	}
	// 같은 달의 새 파일(D가 빠짐)은 앞 파일을 대체한다. 결과가 두 벌이 되지 않는다
	file2 := reconZip("earnings_203104.csv", reconCSV(reconEarningsCols, rows[:13]))
	code, out, _ = e.upload(reconGoogleEarnings, "2031-04", "earnings_203104.zip", file2)
	if code != 201 || fmt.Sprint(out["superseded"]) != fmt.Sprintf("[%.0f]", reportID) {
		t.Fatalf("대체: %d %v", code, out)
	}
	if c := reconCounts(out); c["only_store"] != 0 || c["matched"]+c["mismatch"]+c["only_ledger"]+c["pending"] != 7 {
		t.Fatalf("대체 뒤 수: %v", c)
	}
	_, list, _ := e.do("GET", "/admin/iap/recon/reports?kind=google_earnings", "", nil)
	ls := list["items"].([]any)
	if len(ls) != 2 || ls[1].(map[string]any)["supersededBy"] == nil || ls[1].(map[string]any)["counts"] != nil || ls[0].(map[string]any)["counts"] == nil {
		t.Fatalf("목록: %v", list)
	}
	// 보관한 원문 내려받기(구매자 위치 칸 없음)
	req := httptest.NewRequest("GET", fmt.Sprintf("/admin/iap/recon/reports/%.0f/raw", reportID), nil)
	req.Header.Set("X-Admin-Token", "ledger-admin")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	zr, err := gzip.NewReader(rec.Body)
	if rec.Code != 200 || err != nil {
		t.Fatalf("원문: %d %v", rec.Code, err)
	}
	body, _ := io.ReadAll(zr)
	if bytes.Contains(body, []byte("Buyer Postcode")) || !bytes.Contains(body, []byte("GPA.1000-0000-0000-00009")) {
		t.Fatalf("원문 내용: %s", body)
	}
	// 보관 기간: 장부와 같다(기본 10년, 달이 든 해의 다음 해부터). 2041년 말에는 남고 2042년에는 지운다
	if n, err := e.k.iapReconPurge(e.ctx, time.Date(2041, 12, 31, 0, 0, 0, 0, time.UTC)); err != nil || n != 0 {
		t.Fatalf("이른 보관 삭제: %d %v", n, err)
	}
	if n, err := e.k.iapReconPurge(e.ctx, time.Date(2042, 1, 2, 0, 0, 0, 0, time.UTC)); err != nil || n != 2 {
		t.Fatalf("보관 삭제: %d %v", n, err)
	}
	for _, tbl := range []string{"iap_recon_reports", "iap_recon_lines", "iap_recon_items"} {
		if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM `+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s %d줄 남음 %v", tbl, n, err)
		}
	}
}

// 구글 Estimated sales: Charged Amount(세금 포함)나 Item Price로 맞춘다, 환불 줄, 부분 환불
func TestReconGoogleSales(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{route: "google", txn: "GPA.2000-0000-0000-00001..0", product: "plus.monthly", price: 11_000_000, at: "2031-04-05 10:00"})
	e.buy(lb{route: "google", txn: "GPA.2000-0000-0000-00002..0", product: "plus.monthly", price: 11_000_000, at: "2031-04-06 10:00", revoked: "2031-04-08 10:00"})
	e.buy(lb{route: "google", txn: "GPA.2000-0000-0000-00003..0", product: "plus.monthly", price: 11_000_000, at: "2031-04-07 10:00"})
	cols := []string{"Order Number", "Order Charged Date", "Order Charged Timestamp", "Financial Status", "Device Model", "Product Title", "Package ID",
		"Product Type", "SKU ID", "Currency of Sale", "Item Price", "Taxes Collected", "Charged Amount", "City of Buyer", "State of Buyer",
		"Postal Code of Buyer", "Country of Buyer"}
	ts := func(s string) string { return fmt.Sprint(kst(s).Unix()) }
	row := func(order, at, status, price, tax, charged string) map[string]string {
		return map[string]string{"Order Number": order, "Order Charged Date": kst(at).UTC().Format("2006-01-02"), "Order Charged Timestamp": ts(at),
			"Financial Status": status, "SKU ID": "plus.monthly", "Currency of Sale": "KRW", "Item Price": price, "Taxes Collected": tax,
			"Charged Amount": charged, "Country of Buyer": "KR", "City of Buyer": "Seoul", "Device Model": "phone-model-x"}
	}
	file := reconCSV(cols, []map[string]string{
		row("GPA.2000-0000-0000-00001..0", "2031-04-05 10:00", "Charged", "10,000", "1,000", "11,000"),
		row("GPA.2000-0000-0000-00002..0", "2031-04-06 10:00", "Charged", "10,000", "1,000", "11,000"),
		row("GPA.2000-0000-0000-00002..0", "2031-04-08 10:00", "Refund", "-10,000", "-1,000", "-11,000"),
		row("GPA.2000-0000-0000-00003..0", "2031-04-20 10:00", "Charged", "10,000", "1,000", "11,000"),
		row("GPA.2000-0000-0000-00003..0", "2031-04-21 10:00", "Partial refund", "-5,000", "-500", "-5,500"),
	})
	code, out, raw := e.upload(reconGoogleSales, "2031-04", "salesreport_203104.csv", file)
	if code != 201 {
		t.Fatalf("올리기: %d %s", code, raw)
	}
	rep := out["report"].(map[string]any)
	if rep["timezone"] != "UTC" || !strings.Contains(fmt.Sprint(rep["rawNote"]), "Device Model") {
		t.Fatalf("보고서: %v", rep)
	}
	items := e.reconItems(rep["id"].(float64))
	if it := items["GPA.2000-0000-0000-00001..0"]; it["status"] != "matched" {
		t.Fatalf("1: %v", it)
	}
	if it := items["GPA.2000-0000-0000-00002..0"]; it["status"] != "matched" || it["storeRefunded"] != true {
		t.Fatalf("2(환불 맞음): %v", it)
	}
	if it := items["GPA.2000-0000-0000-00003..0"]; it["status"] != "mismatch" || reasonsOf(it) != "partial_refund,refund" {
		t.Fatalf("3(부분 환불): %v", it)
	}
}

// 애플 재무 보고서: (상품, 나라, 통화) 묶음의 수량과 금액, 반품 줄, 보고서에만·원장에만, 지역 파일 대체, 수수료 차액
func TestReconApple(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{txn: "a-1", product: "plus.monthly", at: "2031-04-05 10:00"})
	e.buy(lb{txn: "a-2", product: "plus.monthly", at: "2031-04-06 10:00"})
	e.buy(lb{txn: "a-3", product: "plus.monthly", at: "2031-03-20 10:00", revoked: "2031-04-10 10:00"}) // 3월에 사서 4월에 환불
	e.buy(lb{txn: "a-4", kind: "product", product: "item.small", price: 3_300_000, at: "2031-04-07 10:00"})
	e.buy(lb{txn: "a-5", kind: "product", product: "item.two", price: 3_300_000, at: "2031-04-08 10:00", revoked: "2031-04-09 10:00"})
	e.buy(lb{txn: "a-6", product: "plus.yearly", country: "US", currency: "USD", price: 29_990, at: "2031-04-11 10:00"})
	e.buy(lb{txn: "a-7", product: "plus.monthly", at: "2031-05-02 10:00"}) // 보고서 기간 밖
	head := "Start Date\tEnd Date\tUPC\tISRC/ISBN\tVendor Identifier\tQuantity\tPartner Share\tExtended Partner Share\tPartner Share Currency\tSale or Return\tApple Identifier\tArtist/Show/Developer/Author\tTitle\tLabel/Studio/Network/Developer/Publisher\tGrid\tProduct Type Identifier\tISAN/Other Identifier\tCountry Of Sale\tPre-order Flag\tPromo Code\tCustomer Price\tCustomer Currency"
	line := func(product, qty, share, ext, sr, country, price, cur string) string {
		return strings.Join([]string{"04/01/2031", "04/30/2031", "", "", product, qty, share, ext, cur, sr, "1", "dev", product, "", "", "IAY", "", country, "", "", price, cur}, "\t")
	}
	kr := strings.Join([]string{head,
		line("plus.monthly", "2", "7700.00", "15400.00", "S", "KR", "11000.00", "KRW"),
		line("plus.monthly", "1", "7700.00", "7700.00", "R", "KR", "11000.00", "KRW"), // 반품: 수량이 양수로 와도 음수로
		line("item.small", "2", "2310.00", "4620.00", "S", "KR", "3300.00", "KRW"),
		line("item.two", "1", "2310.00", "2310.00", "S", "KR", "3300.00", "KRW"),
		line("item.two", "-1", "2310.00", "-2310.00", "R", "KR", "-3300.00", "KRW"),
		line("app.paid", "1", "700.00", "700.00", "S", "KR", "1000.00", "KRW"), // 키트 밖 상품(보고서에만)
		""}, "\n")
	code, out, raw := e.upload(reconAppleFinancial, "2031-04", "kr.txt.gz", reconGz([]byte(kr)))
	if code != 201 {
		t.Fatalf("올리기: %d %s", code, raw)
	}
	rep := out["report"].(map[string]any)
	reportID := rep["id"].(float64)
	items := e.reconItems(reportID)
	check := func(key, status, reasons string) map[string]any {
		t.Helper()
		it := items[key]
		if it == nil || it["status"] != status || reasonsOf(it) != reasons {
			t.Fatalf("%s: %v (기대 %s %s)", key, it, status, reasons)
		}
		return it
	}
	m := check("plus.monthly|KR|KRW", "matched", "")
	if m["storeQuantity"].(float64) != 1 || m["storeAmountMilli"].(float64) != 11_000_000 || m["storeFeeMilli"].(float64) != 3_300_000 || m["ledgerQuantity"].(float64) != 1 {
		t.Fatalf("월 구독 묶음: %v", m)
	}
	check("item.small|KR|KRW", "mismatch", "quantity,amount")
	check("item.two|KR|KRW", "matched", "")
	check("app.paid|KR|KRW", "only_store", "")
	check("plus.yearly|US|USD", "only_ledger", "")
	if len(items) != 5 {
		t.Fatalf("결과 %d줄", len(items))
	}
	// 미국 지역 파일을 더 올리면 KR 파일은 그대로(나라·통화가 겹치지 않음), 원장에만 있던 USD 묶음이 맞음이 된다
	us := strings.Join([]string{head, line("plus.yearly", "1", "20.99", "20.99", "S", "US", "29.99", "USD"), ""}, "\n")
	code, out, raw = e.upload(reconAppleFinancial, "2031-04", "us.txt", []byte(us))
	if code != 201 || fmt.Sprint(out["superseded"]) != "[]" {
		t.Fatalf("미국 파일: %d %s", code, raw)
	}
	items = e.reconItems(reportID)
	check("plus.yearly|US|USD", "matched", "")
	check("plus.monthly|KR|KRW", "matched", "")
	// 수수료 차액: 같은 통화 묶음. 장부에 수수료 설정이 없으니 장부 추정은 0, 차액 = 보고서 값
	code, out, _ = e.do("GET", "/admin/iap/recon/confirm?kind=apple_financial&period=2031-04", "", nil)
	if code != 200 {
		t.Fatalf("차액: %d %v", code, out)
	}
	byCur := map[string]map[string]any{}
	for _, c := range out["currencies"].([]any) {
		byCur[c.(map[string]any)["currency"].(string)] = c.(map[string]any)
	}
	// KRW: 월 구독 11000 − 7700 = 3300, item.small 6600 − 4620 = 1980, item.two 0 (app.paid는 원장에 없어 빠진다)
	if k := byCur["KRW"]; k == nil || k["reportFeeMilli"].(float64) != 5_280_000 || k["ledgerFeeMilli"].(float64) != 0 || k["diffMilli"].(float64) != 5_280_000 {
		t.Fatalf("KRW 차액: %v", out)
	}
	if u := byCur["USD"]; u == nil || u["reportFeeMilli"].(float64) != 9_000 {
		t.Fatalf("USD 차액: %v", out)
	}
	// 전 지역 한 파일은 지역 파일을 모두 대체한다
	all := strings.Join([]string{head, line("plus.monthly", "1", "7700.00", "7700.00", "S", "KR", "11000.00", "KRW"),
		line("plus.yearly", "1", "20.99", "20.99", "S", "US", "29.99", "USD"), ""}, "\n")
	code, out, _ = e.upload(reconAppleFinancial, "2031-04", "all.txt", []byte(all))
	if code != 201 || len(out["superseded"].([]any)) != 2 {
		t.Fatalf("전 지역 파일: %d %v", code, out)
	}
	var n int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_recon_items WHERE kind='apple_financial'`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("대체 뒤 결과 %d줄 %v", n, err) // plus.monthly, plus.yearly(맞음), item.small·item.two(원장에만)
	}
	// 없는 칸
	code, out, _ = e.upload(reconAppleDetail, "2031-04", "detail.txt", []byte("Start Date\tEnd Date\tQuantity\n04/01/2031\t04/30/2031\t1\n"))
	if code != 400 || errCode(out) != "recon_missing_columns" || !strings.Contains(fmt.Sprint(out), "Vendor Identifier") {
		t.Fatalf("없는 칸: %d %v", code, out)
	}
}

// 올리기 막이: 본문 크기 상한, 빈 파일, 틀린 종류·달·이름, 원장 시간이 남은 달(pending)
func TestReconUploadLimits(t *testing.T) {
	e := newLedgerEnv(t, "2031-04-25 12:00")
	old := iapReconMaxBody
	iapReconMaxBody = 1 << 10
	defer func() { iapReconMaxBody = old }()
	big := bytes.Repeat([]byte("x"), 2<<10)
	if code, out, _ := e.upload(reconGoogleSales, "2031-04", "salesreport_203104.csv", big); code != 413 || errCode(out) != "recon_too_large" {
		t.Fatalf("큰 파일: %d %v", code, out)
	}
	iapReconMaxBody = old
	if code, out, _ := e.upload(reconGoogleSales, "2031-04", "s.csv", nil); code != 400 || errCode(out) != "recon_bad_file" {
		t.Fatalf("빈 파일: %d %v", code, out)
	}
	for _, c := range [][3]string{{"other_kind", "2031-04", "a.csv"}, {reconGoogleSales, "2031-4", "a.csv"}, {reconGoogleSales, "2031-04", ""}} {
		if code, _, _ := e.upload(c[0], c[1], c[2], []byte("a")); code != 400 {
			t.Fatalf("%v: %d", c, code)
		}
	}
	if code, out, _ := e.upload(reconGoogleSales, "2031-04", "s.csv", []byte("not,a,report\n1,2,3\n")); code != 400 || errCode(out) != "recon_missing_columns" {
		t.Fatalf("다른 파일: %d %v", code, out)
	}
	// 아직 끝나지 않은 달: 원장에만 있는 거래는 pending
	e.buy(lb{route: "google", txn: "GPA.3000-0000-0000-00001..0", at: "2031-04-03 10:00"})
	e.buy(lb{route: "google", txn: "GPA.3000-0000-0000-00002..0", at: "2031-04-02 10:00"})
	cols := []string{"Order Number", "Order Charged Date", "Financial Status", "Currency of Sale", "Charged Amount"}
	file := reconCSV(cols, []map[string]string{{"Order Number": "GPA.3000-0000-0000-00001..0", "Order Charged Date": "2031-04-03",
		"Financial Status": "Charged", "Currency of Sale": "KRW", "Charged Amount": "11000"}})
	code, out, raw := e.upload(reconGoogleSales, "2031-04", "salesreport_203104.csv", file)
	if code != 201 {
		t.Fatalf("올리기: %d %s", code, raw)
	}
	if c := reconCounts(out); c["matched"] != 1 || c["pending"] != 1 || c["only_ledger"] != 0 {
		t.Fatalf("끝나지 않은 달: %v", c)
	}
}
