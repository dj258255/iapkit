package iapkit

import (
	"bytes"
	"fmt"
	"math/rand"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// 독립 검토(K4)에서 찾은 문제의 재현과, 회계 불변식·달 길이·시간대·경합을 한꺼번에 보는 시험.

// 달 줄이 없는 달(빈 달): 뒤의 달이 닫힌 뒤 그 앞의 빈 달에 속할 사건이 늦게 오면, 빈 달을 새로 열어 거기 적으면 안 된다.
// 닫힌 달의 시작·끝 잔액이 바뀌기 때문이다. 가장 늦은 닫힌 달 뒤의 열린 달에 origin_period와 함께 적어야 한다
func TestLedgerGapMonthAfterClose(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{txn: "p-mar", kind: "product", product: "ledger.item", at: "2031-03-10 10:00"})
	e.fill()
	snap, err := e.k.iapClosePeriod(e.ctx, ledgerMonth("2031-03"), "ops-a", "")
	if err != nil {
		t.Fatal(err)
	}
	// 1월(달 줄 없음)에 산 거래가 늦게 적힌다(구글 주문 조회가 늦게 성공해 가격이 채워진 경우 등)
	e.buy(lb{txn: "p-jan", kind: "product", product: "ledger.item", at: "2031-01-20 10:00"})
	e.fill()
	j, ok := ledgerGet(t, e.ctx, e.db, "purchase:apple:p-jan")
	if !ok || j.period != "2031-04" || j.origin != "2031-01" {
		t.Fatalf("빈 달의 늦은 사건: %+v %v (2031-04에 원래 달 2031-01로)", j, ok)
	}
	if now := e.trialBalance("2031-03"); !sameTB(now, snap) {
		t.Fatalf("닫힌 3월의 시산표가 바뀜: %+v / 마감 때 %+v", now, snap)
	}
	var open int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_periods WHERE state='open' AND period < '2031-03-01'`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("닫힌 달 앞에 열린 달 %d개 %v", open, err)
	}
	// 사람이 고른 달(Strict)이 닫힌 달 앞의 빈 달이면 409
	code, out, _ := e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", map[string]any{"period": "2031-02", "currency": "KRW", "reason": "빈 달 시험",
		"lines": []map[string]any{{"account": "adjustment", "debitMilli": 1000}, {"account": "revenue", "creditMilli": 1000}}})
	if code != 409 || errCode(out) != "ledger_period_closed" {
		t.Fatalf("빈 달에 조정: %d %v", code, out)
	}
	// 트리거도 막는다: 닫힌 달 앞의 달에는 직접 넣어도 들어가지 않는다
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_periods(period) VALUES ('2031-02-01') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	_, err = e.db.Exec(e.ctx, `INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES ('direct-gap', 'adjustment', 'KRW', '2031-02-02', '2031-02-01', 'estimated')`)
	if err == nil || !strings.Contains(err.Error(), "is not open") {
		t.Fatalf("닫힌 달 앞의 달에 들어감: %v", err)
	}
}

// 애플 재무 보고서와 상세 재무 보고서는 같은 판매를 담는다. 둘 다 올려 둘 다 확정하면 수수료 차액이 두 번 적히면 안 된다
func TestReconAppleFeeConfirmOnce(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{txn: "a-1", product: "plus.monthly", at: "2031-04-05 10:00"})
	head := "Start Date\tEnd Date\tVendor Identifier\tQuantity\tPartner Share\tExtended Partner Share\tPartner Share Currency\tSale or Return\tCountry Of Sale\tCustomer Price\tCustomer Currency"
	body := strings.Join([]string{head, strings.Join([]string{"04/01/2031", "04/30/2031", "plus.monthly", "1", "7700.00", "7700.00", "KRW", "S", "KR", "11000.00", "KRW"}, "\t"), ""}, "\n")
	for _, kind := range []string{reconAppleFinancial, reconAppleDetail} {
		code, _, raw := e.upload(kind, "2031-04", kind+".txt", []byte(body+strings.Repeat("\n", len(kind)%3+1)))
		if code != 201 {
			t.Fatalf("%s 올리기: %d %s", kind, code, raw)
		}
	}
	code, out, raw := e.do("POST", "/admin/iap/recon/confirm", "ops-a", map[string]any{"kind": reconAppleFinancial, "period": "2031-04", "currency": "KRW"})
	if code != 201 || out["diffMilli"].(float64) != 3_300_000 {
		t.Fatalf("첫 확정: %d %s", code, raw)
	}
	// 상세 보고서로 다시 보면 이미 확정한 것이 보여 차액이 0이다
	code, out, raw = e.do("GET", "/admin/iap/recon/confirm?kind=apple_financial_detail&period=2031-04", "", nil)
	if code != 200 {
		t.Fatalf("상세 차액: %d %s", code, raw)
	}
	cur := out["currencies"].([]any)[0].(map[string]any)
	if cur["confirmedMilli"].(float64) != 3_300_000 || cur["diffMilli"].(float64) != 0 {
		t.Fatalf("상세 보고서가 앞 확정을 못 봄: %v", cur)
	}
	code, out, raw = e.do("POST", "/admin/iap/recon/confirm", "ops-a", map[string]any{"kind": reconAppleDetail, "period": "2031-04", "currency": "KRW"})
	if code != 200 || out["posted"] != false {
		t.Fatalf("두 번째 확정: %d %s", code, raw)
	}
	var fee int64
	if err := e.db.QueryRow(e.ctx, `SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id
		WHERE j.basis='confirmed' AND l.account='store_fee'`).Scan(&fee); err != nil || fee != 3_300_000 {
		t.Fatalf("확정 수수료 %d %v", fee, err)
	}
}

// 같은 파일을 동시에 올리면 하나만 만들어지고 나머지는 처음 것을 준다
func TestReconUploadSameConcurrent(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	cols := []string{"Order Number", "Order Charged Date", "Financial Status", "Currency of Sale", "Charged Amount"}
	file := reconCSV(cols, []map[string]string{{"Order Number": "GPA.3000-0000-0000-00009..0", "Order Charged Date": "2031-04-03",
		"Financial Status": "Charged", "Currency of Sale": "KRW", "Charged Amount": "11000"}})
	codes := make([]int, 6)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			q := url.Values{"kind": {reconGoogleSales}, "period": {"2031-04"}, "name": {"salesreport_203104.csv"}}
			req := httptest.NewRequest("POST", "/admin/iap/recon/reports?"+q.Encode(), bytes.NewReader(file))
			req.Header.Set("X-Admin-Token", "ledger-admin")
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			codes[i] = rec.Code
		}()
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		switch c {
		case 201:
			created++
		case 200:
		default:
			t.Fatalf("동시 올리기 응답: %v", codes)
		}
	}
	var n int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_recon_reports`).Scan(&n); err != nil || created != 1 || n != 1 {
		t.Fatalf("만든 보고서 %d(응답 %v) %v", n, codes, err)
	}
}

// 장부 단계가 잠금에 걸려 느려도 정해진 시간 안에 빠져나오고 대조는 오류 없이 끝난다. 잠금이 풀리면 다음 바퀴에 적힌다
func TestLedgerStageSlowLock(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	old := iapLedgerStageMax
	iapLedgerStageMax = 1500 * time.Millisecond
	defer func() { iapLedgerStageMax = old }()
	e.buy(lb{txn: "slow-1", kind: "product", product: "ledger.item", at: "2031-06-10 10:00"})
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_periods(period) VALUES ('2031-06-01') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	// 다른 연결이 마감 중인 것처럼 달 줄과 마감 잠금을 쥐고 놓지 않는다
	hold, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = hold.Exec(e.ctx, `SELECT pg_advisory_xact_lock(hashtextextended('iapkit.ledger.periods', 0))`); err != nil {
		t.Fatal(err)
	}
	if _, err = hold.Exec(e.ctx, `SELECT 1 FROM iap_periods WHERE period='2031-06-01' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := e.k.iapSweep(e.ctx)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("장부가 막혀 대조가 실패: %v", err)
	}
	if took > iapLedgerStageMax+5*time.Second || res.Journaled != 0 {
		t.Fatalf("막힌 장부 단계: %v %+v", took, res)
	}
	if _, ok := ledgerGet(t, e.ctx, e.db, "purchase:apple:slow-1"); ok {
		t.Fatal("잠금 중에 적힘")
	}
	if err = hold.Rollback(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = e.k.iapSweep(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := ledgerGet(t, e.ctx, e.db, "purchase:apple:slow-1"); !ok {
		t.Fatal("잠금이 풀린 뒤에도 적히지 않음")
	}
}

// 수익 인식은 정기 처리 한 바퀴에 다 못 하면 다음 바퀴에 이어서 한다(처음부터 다시 하면 뒤쪽 거래가 영영 인식되지 않는다)
func TestLedgerRecognitionResumes(t *testing.T) {
	e := newLedgerEnv(t, "2031-05-15 12:00")
	e.plan("ledger.monthly", "month")
	for i := 0; i < 7; i++ {
		txn := fmt.Sprintf("res-%d", i)
		e.buy(lb{txn: txn, at: "2031-03-10 10:00"})
		e.sub(txn, "ledger.monthly", "2031-04-10 10:00", "", txn)
	}
	if _, err := e.k.iapLedgerFill(e.ctx); err != nil {
		t.Fatal(err)
	}
	var cur iapRecogCursor
	calls := 0
	for {
		calls++
		_, next, done, err := e.k.iapLedgerRecognizeFrom(e.ctx, cur, 3)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
		if next == cur || calls > 10 {
			t.Fatalf("이어서 하지 못함: %+v", next)
		}
		cur = next
	}
	if calls != 3 {
		t.Fatalf("3개씩 7개면 세 번: %d", calls)
	}
	for i := 0; i < 7; i++ {
		if b := e.balance(fmt.Sprintf("res-%d", i), "deferred_revenue"); b != 0 {
			t.Fatalf("res-%d 남은 선수수익 %d", i, b)
		}
	}
}

// 원장 줄이 보관 기간(계정이 없어진 뒤 5년)이 지나 지워져도 분개는 남고, 건강 점검은 거짓 경보를 내지 않는다
func TestLedgerPurgedSource(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.plan("ledger.monthly", "month")
	e.buy(lb{txn: "gone-1", at: "2031-03-10 10:00"})
	e.sub("gone-1", "ledger.monthly", "2031-04-10 10:00", "", "gone-1")
	e.buy(lb{txn: "gone-2", kind: "product", product: "ledger.item", at: "2031-03-11 10:00", revoked: "2031-03-12 10:00"})
	e.fill()
	before := ledgerCount(t, e.ctx, e.db, "%")
	// 탈퇴 보관으로 옮겼다가 5년 뒤 지운 것과 같은 상태
	if _, err := e.db.Exec(e.ctx, `DELETE FROM iap_subscriptions; DELETE FROM iap_purchases`); err != nil {
		t.Fatal(err)
	}
	e.fill()
	if after := ledgerCount(t, e.ctx, e.db, "%"); after != before {
		t.Fatalf("원장이 지워진 뒤 분개 수 %d → %d", before, after)
	}
	h, err := e.k.iapLedgerCheck(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !h.OK || h.MissingPurchases+h.MissingRefunds+h.MissingReversals+h.RecognitionDue+h.RecognitionUnknown != 0 {
		t.Fatalf("지워진 거래 때문에 경보: %+v", h)
	}
	for _, m := range []string{"2031-03", "2031-04", "2031-05"} {
		if _, err := e.k.iapClosePeriod(e.ctx, ledgerMonth(m), "ops-a", ""); err != nil {
			t.Fatalf("%s 마감: %v", m, err)
		}
	}
}

// 서버 시간대(time.Local)와 DB 세션 시간대가 달라도 장부가 같다. 시각을 문자열로 비교하거나 세션 시간대에 기대는 곳이 없어야 한다
func TestLedgerSessionTimezone(t *testing.T) {
	scenario := func(e *ledgerEnv) string {
		e.k.ledger.setFeeRate(func(FeeInput) int { return 1500 })
		e.plan("ledger.monthly", "month")
		e.plan("ledger.yearly", "year")
		// 회계 시간대(서울) 자정 앞뒤, 1월 29·30·31일, 윤년 2월 29일, 연 구독
		buys := []lb{
			{txn: "z-1", original: "z1", at: "2032-01-31 23:59"}, {txn: "z-2", original: "z1", at: "2032-02-29 23:59"},
			{txn: "z-3", original: "z3", at: "2032-02-01 00:00"},
			{txn: "z-4", original: "z4", at: "2031-01-29 09:00"}, {txn: "z-5", original: "z4", at: "2031-02-28 09:00"}, {txn: "z-6", original: "z4", at: "2031-03-29 09:00"},
			{txn: "z-7", original: "z7", at: "2031-01-30 00:30"}, {txn: "z-8", original: "z7", at: "2031-02-28 00:30"},
			{txn: "z-9", original: "z9", product: "ledger.yearly", at: "2032-02-29 12:00"},
			{txn: "z-10", original: "z10", at: "2031-12-31 23:59", revoked: "2032-01-01 00:00"},
			{txn: "z-11", original: "z11", currency: "USD", country: "US", price: 9_990, at: "2031-07-31 23:59"},
			{txn: "z-12", kind: "product", product: "ledger.item", at: "2031-08-31 23:59"},
		}
		for _, b := range buys {
			e.buy(b)
		}
		e.sub("z1", "ledger.monthly", "2032-03-31 23:59", "", "z-2")
		e.sub("z3", "ledger.monthly", "2032-03-01 00:00", "", "z-3")
		e.sub("z4", "ledger.monthly", "2031-04-29 09:00", "", "z-6")
		e.sub("z7", "ledger.monthly", "2031-03-30 00:30", "", "z-8")
		e.sub("z11", "ledger.monthly", "2031-08-31 23:59", "", "z-11")
		e.fill()
		for _, m := range []string{"2031-01", "2031-02", "2031-03"} {
			if _, err := e.k.iapClosePeriod(e.ctx, ledgerMonth(m), "ops-a", ""); err != nil {
				e.t.Fatalf("%s 마감: %v", m, err)
			}
		}
		e.revoke("z-6", "2031-03-31 23:59") // 닫힌 3월의 늦은 환불
		e.now = kst("2034-01-01 00:00")
		e.fill()
		rows, err := e.db.Query(e.ctx, `SELECT j.event_key, to_char(j.period, 'YYYY-MM'), coalesce(to_char(j.origin_period, 'YYYY-MM'), ''),
				extract(epoch FROM j.occurred_at)::bigint, l.account, l.debit_milli, l.credit_milli
			FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id ORDER BY j.event_key, l.account`)
		if err != nil {
			e.t.Fatal(err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var key, period, origin, account string
			var at, d, c int64
			if err := rows.Scan(&key, &period, &origin, &at, &account, &d, &c); err != nil {
				e.t.Fatal(err)
			}
			fmt.Fprintf(&b, "%s %s %s %d %s %d %d\n", key, period, origin, at, account, d, c)
		}
		code, _, csv := e.do("GET", "/admin/iap/ledger/export?period=2032-02&kind=lines", "", nil)
		if code != 200 {
			e.t.Fatalf("내보내기 %d", code)
		}
		for _, line := range strings.Split(csv, "\n") { // posted_at(적은 때)은 빼고 비교한다
			if i := strings.LastIndex(line, ","); i > 0 {
				b.WriteString(line[:i] + "\n")
			}
		}
		code, sum, _ := e.do("GET", "/admin/iap/ledger/summary?from=2031-01&to=2033-12", "", nil)
		if code != 200 {
			e.t.Fatalf("요약 %d", code)
		}
		fmt.Fprintf(&b, "%v\n", sum["items"])
		return b.String()
	}
	base := scenario(newLedgerEnv(t, "2032-04-15 12:00"))
	oldLocal := time.Local
	far, err := time.LoadLocation("America/Anchorage")
	if err != nil {
		t.Fatal(err)
	}
	time.Local = far
	defer func() { time.Local = oldLocal }()
	t.Setenv("PGTZ", "Pacific/Kiritimati") // DB 세션 시간대 UTC+14
	e := newLedgerEnv(t, "2032-04-15 12:00")
	var tz string
	if err := e.db.QueryRow(e.ctx, "SHOW TimeZone").Scan(&tz); err != nil || tz != "Pacific/Kiritimati" {
		t.Fatalf("세션 시간대가 바뀌지 않음: %q %v", tz, err)
	}
	if other := scenario(e); other != base {
		a, b := strings.Split(base, "\n"), strings.Split(other, "\n")
		for i := 0; i < len(a) && i < len(b); i++ {
			if a[i] != b[i] {
				t.Fatalf("시간대에 따라 장부가 다름(%d번째 줄):\n%s\n%s", i, a[i], b[i])
			}
		}
		t.Fatalf("시간대에 따라 장부 줄 수가 다름: %d / %d", len(a), len(b))
	}
}

// 회계 불변식 속성 시험: 여러 시작일(28~31일, 윤년), 월·연 구독과 갱신 사슬, 한 번 사는 상품, 세 통화, 늦게 아는 환불·환불 되돌림·다시 환불,
// 달마다 마감을 섞어 몇 해를 흘려 보낸 뒤
//   - 분개마다, 통화마다 차변 합 = 대변 합
//   - 환불로 끝난 거래는 store_receivable, deferred_revenue, vat_payable, store_fee가 0이고 revenue + refunds = 0
//   - 살아 있는 거래는 선수수익이 0이고 매출 = P − V(인식 합이 정확히 N), 받을 돈 = P − F
//   - 한 분개 안에 통화가 하나(머리에 하나뿐이라 줄의 통화는 머리의 통화)이고, 거래의 모든 분개가 거래 통화다
//   - 닫힌 달의 시산표는 마감 때 남긴 스냅샷과 같다(늦은 사건이 닫힌 달을 바꾸지 않는다)
func TestLedgerInvariantProperty(t *testing.T) {
	for _, seed := range []int64{1, 2, 3, 4, 5, 6, 7, 8} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { ledgerInvariantRun(t, seed) })
	}
}

func ledgerInvariantRun(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	e := newLedgerEnv(t, "2030-12-01 00:00")
	e.k.ledger.setFeeRate(func(in FeeInput) int {
		if in.Kind == "product" {
			return 3000
		}
		return 1500
	})
	e.plan("ledger.monthly", "month")
	e.plan("ledger.yearly", "year")
	type ev struct {
		at  time.Time // 장부가 알게 되는 때
		run func()
	}
	var events []ev
	type txnInfo struct {
		route, txn, currency string
		price                int64
	}
	var txns []txnInfo
	curOf := []struct {
		cur, country string
		price        int64
	}{{"KRW", "KR", 11_000_000}, {"USD", "US", 9_990}, {"BHD", "BH", 3_995}}
	fmtT := func(t time.Time) string { return t.In(ledgerSeoul).Format("2006-01-02 15:04") }
	for i := 0; i < 36; i++ {
		c := curOf[rng.Intn(len(curOf))]
		day := []int{1, 15, 28, 29, 30, 31}[rng.Intn(6)]
		y, m := 2031+rng.Intn(2), time.Month(1+rng.Intn(12))
		last := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
		if day > last {
			day = last
		}
		start := time.Date(y, m, day, rng.Intn(24), rng.Intn(60), 0, 0, ledgerSeoul)
		original := fmt.Sprintf("o%d", i)
		switch rng.Intn(5) {
		case 0: // 한 번 사는 상품
			txn := fmt.Sprintf("p%d", i)
			b := lb{txn: txn, kind: "product", product: "ledger.item", currency: c.cur, country: c.country, price: c.price, at: fmtT(start)}
			txns = append(txns, txnInfo{"apple", txn, c.cur, c.price})
			events = append(events, ev{start, func() { e.buy(b) }})
			if rng.Intn(2) == 0 {
				rt := start.Add(time.Duration(1+rng.Intn(60*24)) * time.Hour)
				known := rt.Add(time.Duration(rng.Intn(80*24)) * time.Hour)
				events = append(events, ev{known, func() { e.revoke(txn, fmtT(rt)) }})
			}
			continue
		case 1: // 연 구독
			txn := fmt.Sprintf("y%d", i)
			b := lb{txn: txn, original: original, product: "ledger.yearly", currency: c.cur, country: c.country, price: c.price, at: fmtT(start)}
			txns = append(txns, txnInfo{"apple", txn, c.cur, c.price})
			exp := iapAddMonthsClamped(start, 12)
			events = append(events, ev{start, func() { e.buy(b); e.sub(original, "ledger.yearly", fmtT(exp), "", txn) }})
			if rng.Intn(3) == 0 {
				rt := start.Add(time.Duration(rng.Intn(300*24)) * time.Hour)
				events = append(events, ev{rt.Add(48 * time.Hour), func() { e.revoke(txn, fmtT(rt)) }})
			}
			continue
		}
		// 월 구독 사슬: 애플처럼 첫 날에서 k달(말일로 줄임). 1/31 → 2/28 → 3/31
		n := 1 + rng.Intn(4)
		for k := 0; k < n; k++ {
			txn := fmt.Sprintf("m%d-%d", i, k)
			at := iapAddMonthsClamped(start, k)
			exp := iapAddMonthsClamped(start, k+1)
			b := lb{txn: txn, original: original, currency: c.cur, country: c.country, price: c.price, at: fmtT(at)}
			txns = append(txns, txnInfo{"apple", txn, c.cur, c.price})
			events = append(events, ev{at, func() { e.buy(b); e.sub(original, "ledger.monthly", fmtT(exp), "", txn) }})
			switch rng.Intn(6) {
			case 0: // 환불(늦게 앎)
				rt := at.Add(time.Duration(rng.Intn(40*24)) * time.Hour)
				events = append(events, ev{rt.Add(time.Duration(rng.Intn(50*24)) * time.Hour), func() { e.revoke(txn, fmtT(rt)) }})
			case 1: // 환불 → 되돌림 → 다시 환불
				rt := at.Add(time.Duration(rng.Intn(20*24)) * time.Hour)
				back := rt.Add(time.Duration(1+rng.Intn(40*24)) * time.Hour)
				again := back.Add(time.Duration(1+rng.Intn(40*24)) * time.Hour)
				events = append(events, ev{rt, func() { e.revoke(txn, fmtT(rt)) }})
				events = append(events, ev{back, func() {
					if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET state='paid', revoked_at=NULL WHERE transaction_id=$1`, txn); err != nil {
						t.Fatal(err)
					}
				}})
				if rng.Intn(2) == 0 {
					events = append(events, ev{again, func() { e.revoke(txn, fmtT(again)) }})
				}
			}
		}
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].at.Before(events[j].at) })
	snaps := map[string]iapTrialBalance{}
	nextClose := ledgerMonth("2031-01")
	now := kst("2031-01-01 00:00")
	end := kst("2034-03-01 00:00")
	for now.Before(end) {
		now = now.Add(time.Duration(5+rng.Intn(35)) * 24 * time.Hour)
		e.now = now
		for len(events) > 0 && !events[0].at.After(now) {
			events[0].run()
			events = events[1:]
		}
		e.fill()
		cfg, _ := e.k.ledgerConfig()
		// 끝난 달을 차례로 닫는다. 가끔 건너뛰어 여러 달이 밀려 있다가 한꺼번에 닫히게 한다
		for rng.Intn(4) != 0 && !cfg.monthEnd(nextClose).After(now) {
			tb, err := e.k.iapClosePeriod(e.ctx, nextClose, "ops-a", "")
			if err != nil {
				t.Fatalf("%s 마감(지금 %v): %v", nextClose.Format("2006-01"), now, err)
			}
			snaps[nextClose.Format("2006-01")] = tb
			nextClose = nextClose.AddDate(0, 1, 0)
		}
	}
	if len(events) != 0 {
		t.Fatalf("남은 사건 %d", len(events))
	}
	e.now = kst("2036-01-01 00:00")
	e.fill()
	// 거래마다
	for _, x := range txns {
		var state string
		var revoked *time.Time
		if err := e.db.QueryRow(e.ctx, `SELECT state, revoked_at FROM iap_purchases WHERE transaction_id=$1`, x.txn).Scan(&state, &revoked); err != nil {
			t.Fatal(err)
		}
		bal := map[string]int64{}
		rows, err := e.db.Query(e.ctx, `SELECT l.account, sum(l.debit_milli - l.credit_milli)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id
			WHERE j.transaction_id=$1 GROUP BY 1`, x.txn)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var a string
			var v int64
			if err := rows.Scan(&a, &v); err != nil {
				t.Fatal(err)
			}
			bal[a] = v
		}
		rows.Close()
		var other int
		if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_journal WHERE transaction_id=$1 AND currency <> $2`, x.txn, x.currency).Scan(&other); err != nil || other != 0 {
			t.Fatalf("%s: 다른 통화 분개 %d %v", x.txn, other, err)
		}
		if state == "revoked" {
			for _, a := range []string{"store_receivable", "deferred_revenue", "vat_payable", "store_fee"} {
				if bal[a] != 0 {
					t.Fatalf("%s(환불): %s 잔액 %d, 전체 %v", x.txn, a, bal[a], bal)
				}
			}
			if bal["revenue"]+bal["refunds"] != 0 {
				t.Fatalf("%s(환불): 매출 %d + 환불 %d", x.txn, bal["revenue"], bal["refunds"])
			}
			continue
		}
		v := int64(0)
		if x.currency == "KRW" {
			v = iapVATIncluded(x.price, 1000, "KRW", RoundDown)
		}
		feeRate := 1500
		if strings.HasPrefix(x.txn, "p") {
			feeRate = 3000
		}
		f := iapFeeAmount(x.price, feeRate, x.currency)
		if bal["deferred_revenue"] != 0 || bal["revenue"] != -(x.price-v) || bal["vat_payable"] != -v || bal["store_receivable"] != x.price-f || bal["store_fee"] != f {
			t.Fatalf("%s(%s %d): 잔액 %v (기대 매출 %d, 부가세 %d, 수수료 %d)", x.txn, x.currency, x.price, bal, -(x.price - v), -v, f)
		}
		if bal["refunds"] != 0 {
			t.Fatalf("%s: 되돌린 환불이 남음 %v", x.txn, bal)
		}
	}
	// 통화마다, 분개마다 합 0
	h, err := e.k.iapLedgerCheck(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.Unbalanced != 0 || len(h.Totals) == 0 || h.MissingPurchases+h.MissingRefunds+h.MissingReversals != 0 || h.RecognitionDue != 0 {
		t.Fatalf("건강 점검: %+v", h)
	}
	for _, tot := range h.Totals {
		if tot.Debit != tot.Credit {
			t.Fatalf("통화 %s 차변 %d 대변 %d", tot.Currency, tot.Debit, tot.Credit)
		}
	}
	// 닫힌 달은 그대로
	if len(snaps) < 20 {
		t.Fatalf("닫은 달이 너무 적다: %d", len(snaps))
	}
	for m, s := range snaps {
		if got := e.trialBalance(m); !sameTB(got, s) {
			t.Fatalf("닫힌 %s의 시산표가 바뀜", m)
		}
	}
	// 늦은 사건은 원래 달보다 뒤의 달에만
	var bad int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_journal WHERE origin_period IS NOT NULL AND origin_period >= period`).Scan(&bad); err != nil || bad != 0 {
		t.Fatalf("원래 달 표시가 틀림 %d %v", bad, err)
	}
}

// 운영자 경로는 운영자 토큰이 없으면(또는 Kit.Admin이 없으면) 없는 경로(404)다. 응답과 내보내기에 구매 토큰, 거래 ID, 사용자 번호가 없다
func TestLedgerAdminHiddenAndNoLeak(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	routes := [][2]string{
		{"GET", "/admin/iap/ledger/health"}, {"GET", "/admin/iap/ledger/journal"}, {"GET", "/admin/iap/ledger/journal/1"},
		{"GET", "/admin/iap/ledger/trial-balance?period=2031-04"}, {"GET", "/admin/iap/ledger/summary"}, {"GET", "/admin/iap/ledger/deferred"},
		{"GET", "/admin/iap/ledger/periods"}, {"POST", "/admin/iap/ledger/periods/2031-04/close"}, {"POST", "/admin/iap/ledger/periods/2031-04/reopen"},
		{"POST", "/admin/iap/ledger/periods/2031-04/review"}, {"POST", "/admin/iap/ledger/periods/2031-04/hold"},
		{"GET", "/admin/iap/ledger/export?period=2031-04"}, {"POST", "/admin/iap/ledger/adjustments"},
		{"POST", "/admin/iap/recon/reports?kind=google_sales&period=2031-04&name=a.csv"}, {"GET", "/admin/iap/recon/reports"},
		{"GET", "/admin/iap/recon/reports/1"}, {"GET", "/admin/iap/recon/reports/1/raw"}, {"POST", "/admin/iap/recon/reconcile"},
		{"POST", "/admin/iap/recon/items/1/resolve"}, {"GET", "/admin/iap/recon/confirm?kind=google_earnings&period=2031-04"}, {"POST", "/admin/iap/recon/confirm"},
	}
	for _, admin := range []bool{true, false} {
		if !admin {
			e.k.Admin = nil
		}
		for _, r := range routes {
			req := httptest.NewRequest(r[0], r[1], strings.NewReader(`{"reason":"x"}`))
			req.Header.Set("X-Admin-Token", "wrong-token")
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			if rec.Code != 404 {
				t.Fatalf("%s %s(Admin 있음 %v): %d", r[0], r[1], admin, rec.Code)
			}
		}
	}
	e.k.Admin = iapTestKit(e.db).Admin
	// 구글 한 번 사는 상품: 원장의 transaction_id는 구매 토큰이다
	token := "purchase-token-must-not-leak-123456"
	e.buy(lb{route: "google", txn: token, kind: "product", product: "ledger.item", at: "2031-04-10 10:00"})
	e.googleOrder(token, "GPA.3000-0000-0000-00077")
	e.fill()
	cols := []string{"Order Number", "Order Charged Date", "Financial Status", "Currency of Sale", "Charged Amount"}
	file := reconCSV(cols, []map[string]string{{"Order Number": "GPA.3000-0000-0000-00077", "Order Charged Date": "2031-04-10",
		"Financial Status": "Charged", "Currency of Sale": "KRW", "Charged Amount": "11000"}})
	code, out, raw := e.upload(reconGoogleSales, "2031-04", "salesreport_203104.csv", file)
	if code != 201 {
		t.Fatalf("올리기: %d %s", code, raw)
	}
	report := out["report"].(map[string]any)["id"].(float64)
	userID := fmt.Sprintf(`"%d"`, e.user)
	for _, p := range []string{"/admin/iap/ledger/journal", "/admin/iap/ledger/export?period=2031-04&kind=lines", "/admin/iap/ledger/health",
		fmt.Sprintf("/admin/iap/recon/reports/%.0f", report), "/admin/iap/recon/reports", "/admin/iap/ledger/deferred", "/admin/iap/ledger/summary"} {
		code, _, body := e.do("GET", p, "", nil)
		if code != 200 || strings.Contains(body, token) || strings.Contains(body, userID) || strings.Contains(body, `"userId"`) {
			t.Fatalf("%s: %d 거래 ID나 사용자 번호가 들어 있음: %s", p, code, body)
		}
	}
}

// 수익 인식이 두 서버에서 동시에 돌아도 달마다 한 번만 적히고 거래 하나의 인식 합은 정확히 N이다
func TestLedgerConcurrentRecognition(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.plan("ledger.monthly", "month")
	for i := 0; i < 12; i++ {
		txn := fmt.Sprintf("cr-%d", i)
		e.buy(lb{txn: txn, at: fmt.Sprintf("2031-01-%02d 10:00", 20+i)})
		e.sub(txn, "ledger.monthly", fmt.Sprintf("2031-02-%02d 10:00", 17+i%12), "", txn)
	}
	if _, err := e.k.iapLedgerFill(e.ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.k.iapLedgerRecognize(e.ctx)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var dup int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM (SELECT transaction_id, period FROM iap_journal WHERE kind='recognition'
		GROUP BY 1, 2 HAVING count(*) > 1) d`).Scan(&dup); err != nil || dup != 0 {
		t.Fatalf("같은 달에 두 번 %d %v", dup, err)
	}
	for i := 0; i < 12; i++ {
		txn := fmt.Sprintf("cr-%d", i)
		if b := e.balance(txn, "deferred_revenue"); b != 0 {
			t.Fatalf("%s 남은 선수수익 %d", txn, b)
		}
	}
}

// 구글 Play의 말일 규칙(공식 문서 "Subscription lifecycle"): 29·30·31일에 갱신하는 구독은 평년 2월에 28일로 옮겨지고 그 뒤로 28일에 갱신된다
// (애플은 1/30 → 2/28 → 3/30으로 되돌아간다). 키트는 다음 거래 시각을 쓰므로 두 방식 모두 실제 기간대로 나뉘고, 거래 하나의 합은 N이다
func TestLedgerGoogleMonthEndChain(t *testing.T) {
	e := newLedgerEnv(t, "2031-07-15 12:00")
	e.plan("ledger.monthly", "month")
	ats := []string{"2031-01-31 10:00", "2031-02-28 10:00", "2031-03-28 10:00", "2031-04-28 10:00"}
	for i, at := range ats {
		e.buy(lb{txn: fmt.Sprintf("g31-%d", i), original: "g31", at: at})
	}
	e.sub("g31", "ledger.monthly", "2031-05-28 10:00", "", "g31-3")
	// 3월 31일 시작: 4/30, 5/30
	e.buy(lb{txn: "g331-0", original: "g331", at: "2031-03-31 10:00"})
	e.buy(lb{txn: "g331-1", original: "g331", at: "2031-04-30 10:00"})
	e.sub("g331", "ledger.monthly", "2031-05-30 10:00", "", "g331-1")
	day := func(t time.Time) string { return iapCivilDate(t, ledgerSeoul).Format("2006-01-02") }
	for _, c := range []struct {
		txn, end, source string
		days             int
	}{
		{"g31-0", "2031-02-28", "next", 28}, {"g31-1", "2031-03-28", "next", 28}, {"g31-2", "2031-04-28", "next", 31},
		{"g31-3", "2031-05-28", "store", 30}, {"g331-0", "2031-04-30", "next", 30}, {"g331-1", "2031-05-30", "store", 30},
	} {
		sp, err := e.k.iapServicePeriod(e.ctx, e.db, "apple", c.txn)
		if err != nil {
			t.Fatal(err)
		}
		if d := iapDaysBetween(iapCivilDate(sp.Start, ledgerSeoul), iapCivilDate(sp.End, ledgerSeoul)); day(sp.End) != c.end || sp.Source != c.source || d != c.days {
			t.Fatalf("%s: 끝 %s(%s, %d일), 기대 %s(%s, %d일)", c.txn, day(sp.End), sp.Source, d, c.end, c.source, c.days)
		}
	}
	e.fill()
	// 2월(28일 중 28일)과 3월: g31-1은 2/28~3/28(28일)이라 2월 1일분, 3월 27일분
	if got := e.recog("g31-1"); !sameMonths(got, map[string]int64{"2031-02": 357_000, "2031-03": 9_643_000}) {
		t.Fatalf("g31-1: %v", got)
	}
	for _, txn := range []string{"g31-0", "g31-1", "g31-2", "g31-3", "g331-0", "g331-1"} {
		if b := e.balance(txn, "deferred_revenue"); b != 0 {
			t.Fatalf("%s 남은 선수수익 %d", txn, b)
		}
	}
}
