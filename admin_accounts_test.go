package iapkit

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// 계정별 원장과 총계정원장: 구매·수수료·환불·수익 인식·조정(늦게 와서 다른 달에 적힌 것 포함)이 섞인 석 달, 두 통화.
//   - 계정별 원장의 시작·차변·대변·끝 = 시산표의 같은 (통화, 계정) 줄(모든 계정, 모든 달). 다음 달 시작 = 앞 달 끝
//   - 마지막 줄의 잔액 = 끝 잔액, 쪽을 나눠 읽어도(limit=2) 잔액이 이어진다
//   - 총계정원장의 달마다 끝 잔액 = 계정별 원장의 끝 잔액, 닫힌 달 표시, 통화가 섞이지 않는다
//   - 인증 없이 404, 틀린 account·period·currency·limit·after·year는 400, CSV 내보내기(계정별 원장)
func TestLedgerAccountLedger(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.k.ledger.setFeeRate(func(FeeInput) int { return 3000 })
	e.plan("ledger.monthly", "month")
	e.buy(lb{txn: "acc-s-1", at: "2031-03-10 10:00"})
	e.sub("acc-s-1", "ledger.monthly", "2031-04-10 10:00", "", "acc-s-1")
	e.buy(lb{txn: "acc-p-2", kind: "product", product: "ledger.item", at: "2031-03-20 10:00"})
	e.buy(lb{txn: "acc-p-1", kind: "product", product: "ledger.item", at: "2031-04-02 10:00", revoked: "2031-05-03 10:00"})
	e.buy(lb{txn: "acc-s-2", at: "2031-04-05 10:00", revoked: "2031-05-02 10:00"})
	e.sub("acc-s-2", "ledger.monthly", "2031-05-05 10:00", "", "acc-s-2")
	e.buy(lb{txn: "acc-u-1", kind: "product", product: "ledger.item", country: "US", currency: "USD", price: 2_990, at: "2031-04-20 10:00"})
	e.buy(lb{txn: "acc-u-2", kind: "product", product: "ledger.item", country: "US", currency: "USD", price: 4_990, at: "2031-05-11 10:00", revoked: "2031-05-20 10:00"})
	e.fill()
	// 3월을 닫고, 3월에 속할 조정을 늦게 적는다(4월에 적히고 originPeriod가 3월)
	if code, out, _ := e.do("POST", "/admin/iap/ledger/periods/2031-03/close", "ops-a", nil); code != 200 {
		t.Fatalf("3월 마감: %d %v", code, out)
	}
	lateID, err := e.adjust("acc-late", kst("2031-03-25 10:00"), 123_000)
	if err != nil {
		t.Fatal(err)
	}
	if code, out, _ := e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", map[string]any{"currency": "USD", "reason": "=SUM(A1) 입금 확인", "period": "2031-05",
		"lines": []map[string]any{{"account": "cash", "debitMilli": 1_000}, {"account": "store_receivable", "creditMilli": 1_000}}}); code != 201 {
		t.Fatalf("USD 조정: %d %v", code, out)
	}
	var kinds []string
	if err = e.db.QueryRow(e.ctx, `SELECT array_agg(DISTINCT kind ORDER BY kind) FROM iap_journal`).Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	if strings.Join(kinds, ",") != "adjustment,fee,purchase,recognition,refund" {
		t.Fatalf("분개 종류가 고루 섞이지 않음: %v", kinds)
	}

	type ledger struct {
		Account, Period, Currency, Normal                   string
		OpeningMilli, DebitMilli, CreditMilli, ClosingMilli int64
		Lines                                               []struct {
			JournalID    int64    `json:"journalId"`
			LineID       int64    `json:"lineId"`
			Kind         string   `json:"kind"`
			OriginPeriod *string  `json:"originPeriod"`
			PurchaseID   *int64   `json:"purchaseId"`
			Counter      []string `json:"counter"`
			DebitMilli   int64    `json:"debitMilli"`
			CreditMilli  int64    `json:"creditMilli"`
			BalanceMilli int64    `json:"balanceMilli"`
		}
		Next *int64
	}
	secrets := []string{"acc-s-1", "acc-s-2", "acc-p-1", "acc-p-2", "acc-u-1", "acc-u-2", "purchase:", "refund:"}
	get := func(path string) (int, ledger, string) {
		t.Helper()
		code, _, raw := e.do("GET", path, "", nil)
		var l ledger
		if code == 200 {
			if err := json.Unmarshal([]byte(raw), &l); err != nil {
				t.Fatalf("%s: %v %s", path, err, raw)
			}
			for _, s := range secrets {
				if strings.Contains(raw, s) {
					t.Fatalf("%s: 응답에 %q", path, s)
				}
			}
		}
		return code, l, raw
	}
	accounts := make([]string, 0, len(iapLedgerAccounts))
	for a := range iapLedgerAccounts {
		accounts = append(accounts, a)
		if n := iapLedgerNormal[a]; n != "debit" && n != "credit" {
			t.Fatalf("%s의 성격이 없음: %q", a, n)
		}
	}
	sort.Strings(accounts)
	months := []string{"2031-02", "2031-03", "2031-04", "2031-05", "2031-06"}
	closingOf := map[string]int64{} // 통화/계정/달 → 끝 잔액
	linesSeen := 0
	for _, cur := range []string{"KRW", "USD"} {
		for _, a := range accounts {
			prev := int64(0)
			for _, m := range months {
				tb := e.trialBalance(m)
				var row iapTBRow
				for _, r := range tb.Rows {
					if r.Currency == cur && r.Account == a {
						row = r
					}
				}
				code, l, raw := get(fmt.Sprintf("/admin/iap/ledger/accounts/%s?period=%s&currency=%s&limit=500", a, m, cur))
				if code != 200 || l.Next != nil {
					t.Fatalf("%s %s %s: %d %s", cur, a, m, code, raw)
				}
				if l.Account != a || l.Period != m || l.Currency != cur || l.Normal != iapLedgerNormal[a] {
					t.Fatalf("%s %s %s 머리: %+v", cur, a, m, l)
				}
				if l.OpeningMilli != row.Opening || l.DebitMilli != row.Debit || l.CreditMilli != row.Credit || l.ClosingMilli != row.Closing {
					t.Fatalf("%s %s %s: 원장 %d/%d/%d/%d, 시산표 %+v", cur, a, m, l.OpeningMilli, l.DebitMilli, l.CreditMilli, l.ClosingMilli, row)
				}
				if l.OpeningMilli != prev {
					t.Fatalf("%s %s %s: 시작 %d ≠ 앞 달 끝 %d", cur, a, m, l.OpeningMilli, prev)
				}
				// 줄: 잔액이 시작부터 이어지고, 마지막 줄 = 끝 잔액, 순서는 (분개, 줄) 오름차순, 줄의 합 = 달의 합
				bal, d, c := l.OpeningMilli, int64(0), int64(0)
				for i, ln := range l.Lines {
					bal += ln.DebitMilli - ln.CreditMilli
					d, c = d+ln.DebitMilli, c+ln.CreditMilli
					if ln.BalanceMilli != bal {
						t.Fatalf("%s %s %s 줄 %d: 잔액 %d, 기대 %d", cur, a, m, i, ln.BalanceMilli, bal)
					}
					if i > 0 && (ln.JournalID < l.Lines[i-1].JournalID || (ln.JournalID == l.Lines[i-1].JournalID && ln.LineID <= l.Lines[i-1].LineID)) {
						t.Fatalf("%s %s %s: 순서가 틀림 %+v", cur, a, m, l.Lines)
					}
					if len(ln.Counter) == 0 {
						t.Fatalf("%s %s %s: 상대 계정이 없음 %+v", cur, a, m, ln)
					}
					var jcur string
					if err := e.db.QueryRow(e.ctx, `SELECT j.currency FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id
						WHERE l.id=$1 AND l.account=$2 AND to_char(j.period, 'YYYY-MM')=$3`, ln.LineID, a, m).Scan(&jcur); err != nil || jcur != cur {
						t.Fatalf("%s %s %s: 다른 통화·계정·달의 줄 %d (%s %v)", cur, a, m, ln.LineID, jcur, err)
					}
				}
				if d != l.DebitMilli || c != l.CreditMilli || bal != l.ClosingMilli {
					t.Fatalf("%s %s %s: 줄 합 %d/%d 끝 %d, 머리 %+v", cur, a, m, d, c, bal, l)
				}
				linesSeen += len(l.Lines)
				closingOf[cur+"/"+a+"/"+m] = l.ClosingMilli
				prev = l.ClosingMilli
			}
		}
	}
	var totalLines int
	if err = e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_journal_lines`).Scan(&totalLines); err != nil || linesSeen != totalLines {
		t.Fatalf("계정별 원장에 나온 줄 %d, 장부의 줄 %d %v", linesSeen, totalLines, err)
	}
	// 통화가 섞이지 않는다: USD 받을 돈 = 2.99 + 4.99 − 4.99(환불) − 수수료 − 1(입금 조정)
	if usd := closingOf["USD/store_receivable/2031-05"]; usd != 2_990-900-1_000 {
		t.Fatalf("USD 받을 돈 %d", usd)
	}

	// 상대 계정: 구매 분개의 받을 돈(차변) 줄은 대변 쪽 계정을 가리킨다
	_, l, _ := get("/admin/iap/ledger/accounts/store_receivable?period=2031-04&currency=KRW")
	var found bool
	for _, ln := range l.Lines {
		if ln.Kind == "purchase" && ln.DebitMilli > 0 {
			found = true
			if strings.Join(ln.Counter, ",") != "deferred_revenue,vat_payable" && strings.Join(ln.Counter, ",") != "revenue,vat_payable" {
				t.Fatalf("구매 줄의 상대 계정: %v", ln.Counter)
			}
			if ln.PurchaseID == nil {
				t.Fatalf("구매 줄에 purchaseId가 없음: %+v", ln)
			}
		}
	}
	if !found {
		t.Fatal("4월 KRW 받을 돈에 구매 줄이 없음")
	}
	// 늦게 온 조정은 4월에 적히고 originPeriod가 3월이다
	_, l, _ = get("/admin/iap/ledger/accounts/adjustment?period=2031-04&currency=KRW")
	if len(l.Lines) != 1 || l.Lines[0].JournalID != lateID || l.Lines[0].OriginPeriod == nil || *l.Lines[0].OriginPeriod != "2031-03" ||
		strings.Join(l.Lines[0].Counter, ",") != "revenue" {
		t.Fatalf("늦은 조정: %+v", l.Lines)
	}

	// 쪽 나눠 읽기(limit=2): 줄과 잔액이 한 번에 읽은 것과 같다
	for _, c := range [][3]string{{"store_receivable", "2031-04", "KRW"}, {"deferred_revenue", "2031-04", "KRW"}, {"revenue", "2031-04", "KRW"}, {"store_receivable", "2031-05", "USD"}} {
		_, whole, _ := get(fmt.Sprintf("/admin/iap/ledger/accounts/%s?period=%s&currency=%s", c[0], c[1], c[2]))
		if len(whole.Lines) < 3 {
			t.Fatalf("%v: 쪽을 나눌 만큼 줄이 없음(%d)", c, len(whole.Lines))
		}
		var paged []int64
		var after int64
		pages := 0
		for {
			path := fmt.Sprintf("/admin/iap/ledger/accounts/%s?period=%s&currency=%s&limit=2", c[0], c[1], c[2])
			if after > 0 {
				path += fmt.Sprintf("&after=%d", after)
			}
			code, pg, raw := get(path)
			if code != 200 || len(pg.Lines) > 2 || pg.ClosingMilli != whole.ClosingMilli || pg.OpeningMilli != whole.OpeningMilli {
				t.Fatalf("%v 쪽 %d: %d %s", c, pages, code, raw)
			}
			for _, ln := range pg.Lines {
				i := len(paged)
				if i >= len(whole.Lines) || whole.Lines[i].LineID != ln.LineID || whole.Lines[i].BalanceMilli != ln.BalanceMilli {
					t.Fatalf("%v 쪽 %d: 줄 %d가 한 번에 읽은 것과 다름 %+v", c, pages, i, ln)
				}
				paged = append(paged, ln.LineID)
			}
			pages++
			if pg.Next == nil {
				break
			}
			after = *pg.Next
		}
		if len(paged) != len(whole.Lines) || pages != (len(whole.Lines)+1)/2 {
			t.Fatalf("%v: 쪽 %d개에 줄 %d, 한 번에 %d", c, pages, len(paged), len(whole.Lines))
		}
	}

	// 총계정원장: 달마다 끝 잔액 = 계정별 원장 끝 잔액, 1~12월, 줄 없는 계정은 빠진다, 닫힌 달
	type glDoc struct {
		Year, Currency string
		Accounts       []struct {
			Account, Normal string
			OpeningMilli    int64
			Months          []struct {
				Period                                string
				DebitMilli, CreditMilli, ClosingMilli int64
				Closed                                bool
			}
		}
	}
	gl := func(path string) (int, glDoc) {
		t.Helper()
		code, _, raw := e.do("GET", path, "", nil)
		var g glDoc
		if code == 200 {
			if err := json.Unmarshal([]byte(raw), &g); err != nil {
				t.Fatal(err)
			}
		}
		return code, g
	}
	for _, cur := range []string{"KRW", "USD"} {
		code, g := gl("/admin/iap/ledger/general?year=2031&currency=" + cur)
		if code != 200 || g.Year != "2031" || g.Currency != cur || len(g.Accounts) == 0 {
			t.Fatalf("총계정원장 %s: %d %+v", cur, code, g)
		}
		var names []string
		for _, a := range g.Accounts {
			names = append(names, a.Account)
			if len(a.Months) != 12 || a.OpeningMilli != 0 || a.Normal != iapLedgerNormal[a.Account] {
				t.Fatalf("%s %s: %+v", cur, a.Account, a)
			}
			var moved bool
			for i, mo := range a.Months {
				if mo.Period != fmt.Sprintf("2031-%02d", i+1) {
					t.Fatalf("%s %s: 달 %d = %s", cur, a.Account, i, mo.Period)
				}
				if mo.DebitMilli != 0 || mo.CreditMilli != 0 {
					moved = true
				}
				if want, ok := closingOf[cur+"/"+a.Account+"/"+mo.Period]; ok && mo.ClosingMilli != want {
					t.Fatalf("%s %s %s: 총계정원장 끝 %d, 계정별 원장 %d", cur, a.Account, mo.Period, mo.ClosingMilli, want)
				}
				if mo.Closed != (mo.Period <= "2031-03") {
					t.Fatalf("%s %s: 닫힘 %v", cur, mo.Period, mo.Closed)
				}
			}
			if !moved {
				t.Fatalf("%s %s: 줄 없는 계정이 들어 있음", cur, a.Account)
			}
			if dec := a.Months[11].ClosingMilli; dec != closingOf[cur+"/"+a.Account+"/2031-06"] {
				t.Fatalf("%s %s: 12월 끝 %d", cur, a.Account, dec)
			}
		}
		want := map[string]string{
			"KRW": "adjustment,deferred_revenue,refunds,revenue,store_fee,store_receivable,vat_payable",
			"USD": "cash,refunds,revenue,store_fee,store_receivable",
		}[cur]
		if strings.Join(names, ",") != want {
			t.Fatalf("%s 계정: %v", cur, names)
		}
	}
	// 다음 해의 시작 잔액 = 그 해 12월 끝 잔액. 앞 해는 계정이 없다
	_, g := gl("/admin/iap/ledger/general?year=2032&currency=KRW")
	for _, a := range g.Accounts {
		if a.OpeningMilli != closingOf["KRW/"+a.Account+"/2031-06"] || a.Months[0].ClosingMilli != a.OpeningMilli || a.Months[0].Closed {
			t.Fatalf("2032 %s: %+v", a.Account, a)
		}
	}
	if _, g = gl("/admin/iap/ledger/general?year=2030&currency=KRW"); len(g.Accounts) != 0 {
		t.Fatalf("2030: %+v", g)
	}
	// 2월은 달 줄이 없는 빈 달이지만 3월이 닫혀 있어 닫힌 것으로 본다(위 검사의 Period <= 2031-03)

	// 인증 없이는 없는 경로, 틀린 값은 400
	for _, path := range []string{"/admin/iap/ledger/accounts/revenue?period=2031-04&currency=KRW", "/admin/iap/ledger/general?year=2031&currency=KRW",
		"/admin/iap/ledger/export?period=2031-04&kind=account&account=revenue&currency=KRW"} {
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 404 {
			t.Fatalf("인증 없이 %s: %d", path, rec.Code)
		}
	}
	for _, q := range []string{
		"accounts/nope?period=2031-04&currency=KRW", "accounts/revenue?currency=KRW", "accounts/revenue?period=2031-13&currency=KRW",
		"accounts/revenue?period=2031-04", "accounts/revenue?period=2031-04&currency=krw", "accounts/revenue?period=2031-04&currency=KRWX",
		"accounts/revenue?period=2031-04&currency=KRW&limit=0", "accounts/revenue?period=2031-04&currency=KRW&limit=501",
		"accounts/revenue?period=2031-04&currency=KRW&after=-1", "accounts/revenue?period=2031-04&currency=KRW&after=x",
		"accounts/revenue?period=2031-04&currency=KRW&after=999999999",
		"general?currency=KRW", "general?year=31&currency=KRW", "general?year=20311&currency=KRW", "general?year=2031", "general?year=2031&currency=usd",
		"export?period=2031-04&kind=account&currency=KRW", "export?period=2031-04&kind=account&account=revenue", "export?period=2031-04&kind=account&account=x&currency=KRW",
	} {
		if code, _, raw := e.do("GET", "/admin/iap/ledger/"+q, "", nil); code != 400 {
			t.Fatalf("%s: %d %s", q, code, raw)
		}
	}

	// CSV: 시작 행, 줄, 끝 행. 끝 행의 잔액 = 끝 잔액. 메모의 수식은 막는다
	req := httptest.NewRequest("GET", "/admin/iap/ledger/export?period=2031-05&kind=account&account=cash&currency=USD", nil)
	req.Header.Set("X-Admin-Token", "ledger-admin")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(body, "\xEF\xBB\xBF") || !strings.Contains(rec.Header().Get("Content-Disposition"), "iap-ledger-2031-05-account-cash-USD.csv") {
		t.Fatalf("계정 내보내기: %d %v %q", rec.Code, rec.Header(), body)
	}
	recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xEF\xBB\xBF"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(recs[0], ",") != "period,currency,account,journal_no,line_no,journal_date,kind,basis,route,product_id,purchase_id,origin_period,counter,debit,credit,balance,memo" ||
		len(recs) != 4 || recs[1][6] != "opening" || recs[1][15] != "0" || recs[2][6] != "adjustment" || recs[2][13] != "1" || recs[2][12] != "store_receivable" ||
		recs[2][16] != "'=SUM(A1) 입금 확인" || recs[3][6] != "closing" || recs[3][15] != "1" {
		t.Fatalf("계정 CSV: %v", recs)
	}
	req = httptest.NewRequest("GET", "/admin/iap/ledger/export?period=2031-04&kind=account&account=store_receivable&currency=KRW", nil)
	req.Header.Set("X-Admin-Token", "ledger-admin")
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	for _, s := range secrets {
		if strings.Contains(rec.Body.String(), s) {
			t.Fatalf("CSV에 %q", s)
		}
	}
	recs, _ = csv.NewReader(strings.NewReader(strings.TrimPrefix(rec.Body.String(), "\xEF\xBB\xBF"))).ReadAll()
	if last := recs[len(recs)-1]; last[6] != "closing" || last[15] != iapFormatMilli(closingOf["KRW/store_receivable/2031-04"]) ||
		recs[len(recs)-2][15] != last[15] || recs[1][15] != iapFormatMilli(closingOf["KRW/store_receivable/2031-03"]) {
		t.Fatalf("받을 돈 CSV 끝: %v", recs)
	}

	// 두 분개가 같이 적혀 번호가 큰 분개의 줄이 먼저 들어가도(줄 번호 순 ≠ 분개 순) 순서는 (분개, 줄)이고 커서가 그 순서를 따른다
	tx, err := e.db.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx)
	if _, err = tx.Exec(e.ctx, `INSERT INTO iap_periods(period) VALUES('2031-06-01') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var ja, jb int64
	ins := `INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES($1, 'adjustment', 'EUR', $2, '2031-06-01', 'estimated') RETURNING id`
	if err = tx.QueryRow(e.ctx, ins, "test:a", kst("2031-06-10 10:00")).Scan(&ja); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(e.ctx, ins, "test:b", kst("2031-06-11 10:00")).Scan(&jb); err != nil {
		t.Fatal(err)
	}
	for _, j := range []struct {
		id, amount int64
	}{{jb, 7_000}, {ja, 5_000}, {jb, 1_000}} {
		if _, err = tx.Exec(e.ctx, `INSERT INTO iap_journal_lines(journal_id, account, debit_milli) VALUES($1, 'cash', $2)`, j.id, j.amount); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(e.ctx, `INSERT INTO iap_journal_lines(journal_id, account, credit_milli) VALUES($1, 'revenue', $2)`, j.id, j.amount); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	var got []string
	var after int64
	for {
		path := "/admin/iap/ledger/accounts/cash?period=2031-06&currency=EUR&limit=1"
		if after > 0 {
			path += fmt.Sprintf("&after=%d", after)
		}
		_, pg, raw := get(path)
		if len(pg.Lines) != 1 {
			t.Fatalf("EUR 쪽: %s", raw)
		}
		got = append(got, fmt.Sprintf("%d:%d:%d", pg.Lines[0].JournalID, pg.Lines[0].DebitMilli, pg.Lines[0].BalanceMilli))
		if pg.Next == nil {
			break
		}
		after = *pg.Next
	}
	if want := fmt.Sprintf("%d:5000:5000 %d:7000:12000 %d:1000:13000", ja, jb, jb); strings.Join(got, " ") != want {
		t.Fatalf("분개 순서: %v, 기대 %s", got, want)
	}
}
