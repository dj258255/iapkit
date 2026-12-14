package iapkit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 장부(journal.go, 마이그레이션 009) 시험. 시험들이 한 스키마를 같이 쓰므로 채우기는 다른 시험의 거래도 적는다.
// 그래서 확인은 이 시험이 넣은 거래의 분개(event_key)로만 하고, 달은 다른 시험과 겹치지 않는 먼 해를 쓴다.

// ledgerRow는 시험이 원장에 직접 넣는 거래다.
type ledgerRow struct {
	route, txn, kind, env, state, country, currency string
	price                                           any // nil이면 가격 없음
	at, revoked                                     string
	archived                                        bool // 탈퇴 보관 테이블에 넣는다
	created                                         string
}

func ledgerInsert(t *testing.T, ctx context.Context, db *pgxpool.Pool, user int64, r ledgerRow) {
	t.Helper()
	if r.route == "" {
		r.route = "apple"
	}
	if r.kind == "" {
		r.kind = "product"
	}
	if r.env == "" {
		r.env = "production"
	}
	if r.state == "" {
		r.state = "paid"
		if r.revoked != "" {
			r.state = "revoked"
		}
	}
	if r.currency == "" {
		r.currency = "KRW"
	}
	nullable := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	if r.created == "" {
		r.created = time.Now().UTC().Format(time.RFC3339Nano)
	}
	var err error
	if r.archived {
		_, err = db.Exec(ctx, `INSERT INTO iap_withdrawn_purchases(id, route, transaction_id, original_id, product_id, kind, env, state, purchased_at, revoked_at, currency, price_milli, country, created_at, updated_at)
			VALUES(nextval('iap_purchases_id_seq'), $1, $2, $2, 'ledger.item', $3, $4, $5, $6::timestamptz, $7::timestamptz, $8, $9, $10, $11::timestamptz, $11::timestamptz)`,
			r.route, r.txn, r.kind, r.env, r.state, r.at, nullable(r.revoked), r.currency, r.price, nullable(r.country), r.created)
	} else {
		_, err = db.Exec(ctx, `INSERT INTO iap_purchases(route, transaction_id, original_id, user_id, product_id, kind, env, state, purchased_at, revoked_at, currency, price_milli, country, created_at, updated_at)
			VALUES($1, $2, $2, $3, 'ledger.item', $4, $5, $6, $7::timestamptz, $8::timestamptz, $9, $10, $11, $12::timestamptz, $12::timestamptz)`,
			r.route, r.txn, user, r.kind, r.env, r.state, r.at, nullable(r.revoked), r.currency, r.price, nullable(r.country), r.created)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// ledgerJournal은 분개 하나를 읽은 것이다. lines는 계정마다 차변 − 대변이다.
type ledgerJournal struct {
	id, reverses         int64
	kind, period, origin string
	lines                map[string]int64
	debit, credit        int64
}

func ledgerGet(t *testing.T, ctx context.Context, db *pgxpool.Pool, key string) (ledgerJournal, bool) {
	t.Helper()
	var j ledgerJournal
	var origin *time.Time
	var period time.Time
	var reverses *int64
	err := db.QueryRow(ctx, `SELECT id, kind, period, origin_period, reverses_id FROM iap_journal WHERE event_key=$1`, key).Scan(&j.id, &j.kind, &period, &origin, &reverses)
	if errors.Is(err, pgx.ErrNoRows) {
		return j, false
	}
	if err != nil {
		t.Fatal(err)
	}
	j.period = period.Format("2006-01")
	if origin != nil {
		j.origin = origin.Format("2006-01")
	}
	if reverses != nil {
		j.reverses = *reverses
	}
	rows, err := db.Query(ctx, `SELECT account, debit_milli, credit_milli FROM iap_journal_lines WHERE journal_id=$1`, j.id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	j.lines = map[string]int64{}
	for rows.Next() {
		var a string
		var d, c int64
		if err = rows.Scan(&a, &d, &c); err != nil {
			t.Fatal(err)
		}
		j.lines[a] += d - c
		j.debit += d
		j.credit += c
	}
	return j, true
}

func ledgerCount(t *testing.T, ctx context.Context, db *pgxpool.Pool, like string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM iap_journal WHERE event_key LIKE $1`, like).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sameLines(got map[string]int64, want map[string]int64) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// 금액: 부가세(포함가에서 떼기, 통화 최소 단위로 내림), 수수료(소비자가 또는 부가세 뺀 금액, 반올림), 한 번 사는 상품과 구독
func TestLedgerEntryAmounts(t *testing.T) {
	krVAT := map[string]int{"KR": 1000}
	fee30 := func(FeeInput) int { return 3000 }
	cases := []struct {
		name string
		acc  Accounting
		row  iapLedgerRow
		want map[string]int64 // 구매 분개: 계정마다 차변 − 대변
		fee  int64            // 수수료 분개의 금액(0이면 없음)
	}{
		{"설정 없음, 상품", Accounting{}, iapLedgerRow{Kind: "product", Country: "KR", Currency: "KRW", Price: 4_900_000},
			map[string]int64{"store_receivable": 4_900_000, "revenue": -4_900_000}, 0},
		{"설정 없음, 구독은 선수수익", Accounting{}, iapLedgerRow{Kind: "subscription", Country: "KR", Currency: "KRW", Price: 9_900_000},
			map[string]int64{"store_receivable": 9_900_000, "deferred_revenue": -9_900_000}, 0},
		// 4900원의 10/110 = 445.45원 → 445원(내림)
		{"부가세, 상품", Accounting{VATRates: krVAT}, iapLedgerRow{Kind: "product", Country: "KR", Currency: "KRW", Price: 4_900_000},
			map[string]int64{"store_receivable": 4_900_000, "revenue": -4_455_000, "vat_payable": -445_000}, 0},
		{"부가세, 구독", Accounting{VATRates: krVAT}, iapLedgerRow{Kind: "subscription", Country: "KR", Currency: "KRW", Price: 11_000_000},
			map[string]int64{"store_receivable": 11_000_000, "deferred_revenue": -10_000_000, "vat_payable": -1_000_000}, 0},
		// 5000원의 10/110 = 454.54원 → 반올림이면 455원
		{"부가세 반올림", Accounting{VATRates: krVAT, VATRounding: RoundHalfUp}, iapLedgerRow{Kind: "product", Country: "KR", Currency: "KRW", Price: 5_000_000},
			map[string]int64{"store_receivable": 5_000_000, "revenue": -4_545_000, "vat_payable": -455_000}, 0},
		{"부가세 없는 나라", Accounting{VATRates: krVAT}, iapLedgerRow{Kind: "product", Country: "US", Currency: "USD", Price: 2_990},
			map[string]int64{"store_receivable": 2_990, "revenue": -2_990}, 0},
		{"나라 모름", Accounting{VATRates: krVAT}, iapLedgerRow{Kind: "product", Currency: "KRW", Price: 1_000_000},
			map[string]int64{"store_receivable": 1_000_000, "revenue": -1_000_000}, 0},
		{"수수료(소비자가)", Accounting{VATRates: krVAT, FeeRate: fee30}, iapLedgerRow{Kind: "product", Country: "KR", Currency: "KRW", Price: 4_900_000},
			map[string]int64{"store_receivable": 4_900_000, "revenue": -4_455_000, "vat_payable": -445_000}, 1_470_000},
		// (4900 − 445) × 30% = 1336.5원 → 1337원
		{"수수료(부가세 뺀 금액)", Accounting{VATRates: krVAT, FeeRate: fee30, FeeOnNet: true}, iapLedgerRow{Kind: "product", Country: "KR", Currency: "KRW", Price: 4_900_000},
			map[string]int64{"store_receivable": 4_900_000, "revenue": -4_455_000, "vat_payable": -445_000}, 1_337_000},
		// 2.99달러 × 30% = 0.897달러 → 0.90달러(센트 단위)
		{"수수료, 센트 통화", Accounting{FeeRate: fee30}, iapLedgerRow{Kind: "subscription", Country: "US", Currency: "USD", Price: 2_990},
			map[string]int64{"store_receivable": 2_990, "deferred_revenue": -2_990}, 900},
		{"수수료율 0", Accounting{FeeRate: func(FeeInput) int { return 0 }}, iapLedgerRow{Kind: "product", Currency: "KRW", Price: 1_000_000},
			map[string]int64{"store_receivable": 1_000_000, "revenue": -1_000_000}, 0},
		{"상품도 선수수익으로", Accounting{ProductRecognition: RecognizeDeferred}, iapLedgerRow{Kind: "product", Currency: "KRW", Price: 1_000_000},
			map[string]int64{"store_receivable": 1_000_000, "deferred_revenue": -1_000_000}, 0},
	}
	for _, c := range cases {
		cfg, err := buildLedgerConfig(c.acc)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		c.row.Route, c.row.TxnID, c.row.PurchasedAt = "apple", "t", time.Now()
		e, vat := cfg.purchaseEntry(c.row)
		got := map[string]int64{}
		var d, cr int64
		for _, l := range e.Lines {
			if l.Debit != 0 || l.Credit != 0 {
				got[l.Account] += l.Debit - l.Credit
			}
			d, cr = d+l.Debit, cr+l.Credit
		}
		if !sameLines(got, c.want) || d != cr {
			t.Errorf("%s: 구매 분개 %v (차 %d 대 %d), 기대 %v", c.name, got, d, cr, c.want)
		}
		if -got["vat_payable"] != vat {
			t.Errorf("%s: 부가세 %d, 줄 %d", c.name, vat, got["vat_payable"])
		}
		fe, ok := cfg.feeEntry(c.row, vat)
		if c.fee == 0 {
			if ok {
				t.Errorf("%s: 수수료 분개가 없어야 함: %+v", c.name, fe)
			}
			continue
		}
		if !ok || len(fe.Lines) != 2 || fe.Lines[0] != (iapJournalLine{Account: "store_fee", Debit: c.fee}) || fe.Lines[1] != (iapJournalLine{Account: "store_receivable", Credit: c.fee}) {
			t.Errorf("%s: 수수료 분개 %+v, 기대 %d", c.name, fe.Lines, c.fee)
		}
	}
	// 틀린 설정은 받지 않는다(장부를 적지 않는다)
	for _, bad := range []Accounting{{Timezone: "Mars/Base"}, {VATRates: map[string]int{"kr": 1000}}, {VATRates: map[string]int{"KR": -1}}, {ProductRecognition: "later"}, {VATRounding: 7}} {
		if _, err := buildLedgerConfig(bad); err == nil {
			t.Errorf("%+v: 받으면 안 된다", bad)
		}
	}
	k := iapTestKit(nil, WithAccounting(Accounting{Timezone: "Mars/Base"}))
	if _, err := k.ledgerConfig(); err == nil || len(k.iapConfigProblems) == 0 {
		t.Fatalf("틀린 시간대가 설정 문제로 남지 않음: %v %v", err, k.iapConfigProblems)
	}
	// 보관 기간: 기본 10년, 5년보다 짧게 줄 수 없음, 음수는 지우지 않음
	for in, want := range map[int]int{0: 10, 3: 5, 7: 7, -1: 0} {
		if c, _ := buildLedgerConfig(Accounting{JournalKeepYears: in}); c.keepYears != want {
			t.Errorf("보관 %d년 → %d, 기대 %d", in, c.keepYears, want)
		}
	}
	c10, _ := buildLedgerConfig(Accounting{Timezone: "Asia/Seoul"})
	if got := c10.purgeBefore(time.Date(2037, 1, 1, 0, 0, 0, 0, time.UTC)); got.Format("2006-01-02") != "2027-01-01" {
		t.Errorf("2037년의 지우는 경계: %s(2026년 분개는 남아야 한다)", got.Format("2006-01-02"))
	}
}

// 기간은 회계 시간대의 달이다. 서울 2월 28일 23:59:59는 2월, 3월 1일 0시는 3월
func TestLedgerPeriodTimezone(t *testing.T) {
	seoul, _ := buildLedgerConfig(Accounting{Timezone: "Asia/Seoul"})
	utc, _ := buildLedgerConfig(Accounting{})
	for _, c := range []struct{ at, seoul, utc string }{
		{"2026-02-28T14:59:59Z", "2026-02", "2026-02"},
		{"2026-02-28T15:00:00Z", "2026-03", "2026-02"},
		{"2026-01-31T15:30:00Z", "2026-02", "2026-01"},
		{"2028-02-29T10:00:00Z", "2028-02", "2028-02"},
		{"2026-12-31T15:00:00Z", "2027-01", "2026-12"},
	} {
		at, _ := time.Parse(time.RFC3339, c.at)
		if got := seoul.period(at).Format("2006-01"); got != c.seoul {
			t.Errorf("%s 서울: %s, 기대 %s", c.at, got, c.seoul)
		}
		if got := utc.period(at).Format("2006-01"); got != c.utc {
			t.Errorf("%s UTC: %s, 기대 %s", c.at, got, c.utc)
		}
	}
}

// 달을 더할 때 말일을 넘기지 않는다(1/31 + 1달 = 2/28). AddDate(0,1,0)은 3/3을 준다. 되풀이 더하지 않고 기준일에서 n달을 한 번에 더한다
func TestLedgerAddMonthsClamped(t *testing.T) {
	d := func(s string) time.Time { v, _ := time.Parse("2006-01-02", s); return v }
	for _, c := range []struct {
		base string
		n    int
		want string
	}{
		{"2026-01-31", 1, "2026-02-28"},
		{"2028-01-31", 1, "2028-02-29"}, // 윤년
		{"2026-01-31", 2, "2026-03-31"}, // 2월로 줄어든 날이 이어지지 않는다
		{"2026-03-31", 1, "2026-04-30"},
		{"2026-01-30", 1, "2026-02-28"},
		{"2026-02-28", 1, "2026-03-28"},
		{"2026-08-31", 6, "2027-02-28"},
		{"2026-12-31", 2, "2027-02-28"},
		{"2026-01-15", 12, "2027-01-15"},
		{"2024-02-29", 12, "2025-02-28"}, // 연 구독, 윤일
		{"2026-05-31", -1, "2026-04-30"},
	} {
		if got := iapAddMonthsClamped(d(c.base), c.n).Format("2006-01-02"); got != c.want {
			t.Errorf("%s + %d달 = %s, 기대 %s", c.base, c.n, got, c.want)
		}
	}
	if got := d("2026-01-31").AddDate(0, 1, 0).Format("2006-01-02"); got != "2026-03-03" {
		t.Fatalf("AddDate의 동작이 바뀜: %s", got)
	}
	// 시각과 시간대는 그대로
	seoul, _ := time.LoadLocation("Asia/Seoul")
	base := time.Date(2026, 1, 31, 23, 30, 0, 0, seoul)
	if got := iapAddMonthsClamped(base, 1); !got.Equal(time.Date(2026, 2, 28, 23, 30, 0, 0, seoul)) {
		t.Fatalf("시각 유지: %v", got)
	}
}

// 채우기: 구매·수수료·환불 분개, 멱등, 탈퇴 보관 거래, 샌드박스·가격 0·가격 없음 건너뜀, 환불 되돌림과 다시 환불
func TestLedgerFill(t *testing.T) {
	ctx, db := iapTestDB(t)
	user := iapTestUser(t, ctx, db)
	k := iapTestKit(db, WithAccounting(Accounting{
		Timezone: "Asia/Seoul",
		VATRates: map[string]int{"KR": 1000},
		FeeRate: func(in FeeInput) int {
			if in.Route == "apple" {
				return 3000
			}
			return 1500
		},
	}))
	id := func(name string) string { return iapTestID(t, name) }
	p1, s0, s1, free, noPrice, sandbox, r1, gone := id("p1"), id("s0"), id("s1"), id("free"), id("noprice"), id("sandbox"), id("r1"), id("gone")
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: p1, country: "KR", price: 4_900_000, at: "2041-03-10T00:00:00Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{route: "google", txn: s0, kind: "subscription", country: "KR", price: 11_000_000, at: "2041-02-28T14:59:59Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{route: "google", txn: s1, kind: "subscription", country: "KR", price: 11_000_000, at: "2041-02-28T15:00:00Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: free, kind: "subscription", country: "KR", price: 0, at: "2041-03-11T00:00:00Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{route: "google", txn: noPrice, country: "KR", price: nil, at: "2041-03-12T00:00:00Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: sandbox, env: "sandbox", country: "KR", price: 4_900_000, at: "2041-03-13T00:00:00Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: r1, country: "KR", price: 11_000_000, at: "2041-03-20T00:00:00Z", revoked: "2041-04-02T00:00:00Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{route: "google", txn: gone, country: "KR", price: 11_000_000, at: "2041-03-21T00:00:00Z", revoked: "2041-05-01T00:00:00Z", archived: true})

	res, err := k.iapLedgerFill(ctx)
	if err != nil {
		t.Fatalf("채우기: %v %+v", err, res)
	}
	want := func(key string, kind, period string, lines map[string]int64) ledgerJournal {
		t.Helper()
		j, ok := ledgerGet(t, ctx, db, key)
		if !ok {
			t.Fatalf("%s: 분개 없음", key)
		}
		if j.kind != kind || j.period != period || !sameLines(j.lines, lines) || j.debit != j.credit {
			t.Fatalf("%s: %+v, 기대 %s %s %v", key, j, kind, period, lines)
		}
		return j
	}
	none := func(key string) {
		t.Helper()
		if _, ok := ledgerGet(t, ctx, db, key); ok {
			t.Fatalf("%s: 분개가 없어야 함", key)
		}
	}
	// 한 번 사는 상품(애플, 수수료 30%)
	want("purchase:apple:"+p1, "purchase", "2041-03", map[string]int64{"store_receivable": 4_900_000, "revenue": -4_455_000, "vat_payable": -445_000})
	want("fee:apple:"+p1, "fee", "2041-03", map[string]int64{"store_fee": 1_470_000, "store_receivable": -1_470_000})
	// 구독(구글, 수수료 15%)은 선수수익. 서울 3월 1일 0시 1초 전은 2월, 0시는 3월
	sub := map[string]int64{"store_receivable": 11_000_000, "deferred_revenue": -10_000_000, "vat_payable": -1_000_000}
	want("purchase:google:"+s0, "purchase", "2041-02", sub)
	want("purchase:google:"+s1, "purchase", "2041-03", sub)
	want("fee:google:"+s1, "fee", "2041-03", map[string]int64{"store_fee": 1_650_000, "store_receivable": -1_650_000})
	// 무료 체험, 가격 없음, 샌드박스는 적지 않는다
	none("purchase:apple:" + sandbox)
	for _, txn := range []string{free, noPrice, sandbox} {
		if n := ledgerCount(t, ctx, db, "%"+txn+"%"); n != 0 {
			t.Fatalf("%s: 분개 %d개, 없어야 함", txn, n)
		}
	}
	// 환불: 산 달에 구매와 수수료, 환불된 달에 잔액을 모두 되돌림(인식한 매출은 refunds로, 수수료도 되돌림)
	want("purchase:apple:"+r1, "purchase", "2041-03", map[string]int64{"store_receivable": 11_000_000, "revenue": -10_000_000, "vat_payable": -1_000_000})
	refund := want("refund:apple:"+r1+":1", "refund", "2041-04", map[string]int64{"refunds": 10_000_000, "vat_payable": 1_000_000, "store_fee": -3_300_000, "store_receivable": -7_700_000})
	// 탈퇴 보관 테이블의 거래도 적는다
	want("purchase:google:"+gone, "purchase", "2041-03", map[string]int64{"store_receivable": 11_000_000, "revenue": -10_000_000, "vat_payable": -1_000_000})
	want("refund:google:"+gone+":1", "refund", "2041-05", map[string]int64{"refunds": 10_000_000, "vat_payable": 1_000_000, "store_fee": -1_650_000, "store_receivable": -9_350_000})

	// 멱등: 다시 돌려도 이 시험의 거래에는 새 분개가 없다
	before := ledgerCount(t, ctx, db, "%-TestLedgerFill-%")
	if res, err = k.iapLedgerFill(ctx); err != nil {
		t.Fatal(err)
	}
	if after := ledgerCount(t, ctx, db, "%-TestLedgerFill-%"); after != before || before != 12 {
		t.Fatalf("다시 돌린 뒤 분개 %d → %d(12개여야 함: 구매·수수료 각 5, 환불 2)", before, after)
	}

	// 가격이 나중에 채워지면 다음 바퀴에 적힌다(원장의 "한 번 채운 금액은 바꾸지 않는다"와 같은 흐름)
	if _, err = db.Exec(ctx, `UPDATE iap_purchases SET currency='KRW', price_milli=3300000 WHERE transaction_id=$1`, noPrice); err != nil {
		t.Fatal(err)
	}
	if _, err = k.iapLedgerFill(ctx); err != nil {
		t.Fatal(err)
	}
	want("purchase:google:"+noPrice, "purchase", "2041-03", map[string]int64{"store_receivable": 3_300_000, "revenue": -3_000_000, "vat_payable": -300_000})

	// 환불 되돌림(애플): 환불 분개를 뒤집는 반대 분개. 다시 환불되면 두 번째 환불 분개
	if _, err = db.Exec(ctx, `UPDATE iap_purchases SET state='paid', revoked_at=NULL WHERE transaction_id=$1`, r1); err != nil {
		t.Fatal(err)
	}
	if _, err = k.iapLedgerFill(ctx); err != nil {
		t.Fatal(err)
	}
	rev, ok := ledgerGet(t, ctx, db, fmt.Sprintf("reversal:%d", refund.id))
	if !ok || rev.kind != "reversal" || rev.reverses != refund.id {
		t.Fatalf("반대 분개: %+v %v", rev, ok)
	}
	for a, v := range refund.lines {
		if rev.lines[a] != -v {
			t.Fatalf("반대 분개가 환불을 뒤집지 않음: %v / %v", rev.lines, refund.lines)
		}
	}
	if _, err = db.Exec(ctx, `UPDATE iap_purchases SET state='revoked', revoked_at='2041-06-03T00:00:00Z' WHERE transaction_id=$1`, r1); err != nil {
		t.Fatal(err)
	}
	if _, err = k.iapLedgerFill(ctx); err != nil {
		t.Fatal(err)
	}
	want("refund:apple:"+r1+":2", "refund", "2041-06", refund.lines)
	if n := ledgerCount(t, ctx, db, "%"+r1+"%"); n != 4 {
		t.Fatalf("r1 분개 %d개(구매, 수수료, 환불 둘)", n)
	}
	// 거래 하나의 모든 분개를 더하면 0이다
	var sum int64
	if err = db.QueryRow(ctx, `SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0) FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id
		WHERE j.transaction_id LIKE '%-TestLedgerFill-%'`).Scan(&sum); err != nil || sum != 0 {
		t.Fatalf("차변 − 대변 = %d %v", sum, err)
	}
}

func TestLedgerFeeBackfillDoesNotStarveRefunds(t *testing.T) {
	ctx, db := iapSchemaDB(t, "fee_backfill")
	if _, err := db.Exec(ctx, `CREATE TABLE users (id BIGSERIAL PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	user := iapTestUser(t, ctx, db)
	const bought = "2046-01-10T00:00:00Z"
	const revoked = "2046-02-01T00:00:00Z"
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: "early", country: "KR", price: 1_000_000, at: bought})
	for i := 1; i < iapLedgerBatch; i++ {
		ledgerInsert(t, ctx, db, user, ledgerRow{txn: fmt.Sprintf("ignored-%d", i), price: 1_000_000, at: bought})
	}
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: "later", country: "JP", price: 1_000_000, at: bought})
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: "charged", country: "US", price: 1_000_000, at: bought, revoked: revoked, archived: true})
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: "uncharged", country: "CA", price: 1_000_000, at: bought, revoked: revoked})

	first, cancel := context.WithCancel(ctx)
	defer cancel()
	changed := false
	k := iapTestKit(db, WithAccounting(Accounting{FeeRate: func(in FeeInput) int {
		switch in.Country {
		case "JP":
			// 첫 바퀴에 수수료 탐색이 다음 쪽까지 가면 작업 시간이 소진된 상황을 재현한다.
			if !changed {
				cancel()
			}
			return 3000
		case "US":
			return 3000
		case "KR", "CA":
			if changed {
				return 1500
			}
		}
		return 0
	}}))
	fill := func(ctx context.Context) iapLedgerFillResult {
		t.Helper()
		res, err := k.iapLedgerFill(ctx)
		if err != nil {
			t.Fatalf("채우기: %+v, %v", res, err)
		}
		return res
	}
	if res := fill(first); res.Refunds != 2 || res.Fees != 1 {
		t.Fatalf("첫 바퀴에 환불 둘과 해당 수수료 하나를 기록해야 함: %+v", res)
	}
	refund, ok := ledgerGet(t, ctx, db, "refund:apple:charged:1")
	if !ok || !sameLines(refund.lines, map[string]int64{"refunds": 1_000_000, "store_fee": -300_000, "store_receivable": -700_000}) {
		t.Fatalf("보관 거래의 환불이 수수료를 되돌리지 않음: %+v", refund)
	}
	refund, ok = ledgerGet(t, ctx, db, "refund:apple:uncharged:1")
	if !ok || !sameLines(refund.lines, map[string]int64{"refunds": 1_000_000, "store_receivable": -1_000_000}) {
		t.Fatalf("수수료가 0인 거래의 환불 잔액: %+v", refund)
	}
	changed = true
	fill(ctx)
	if _, ok := ledgerGet(t, ctx, db, "fee:apple:later"); !ok {
		t.Fatal("다음 바퀴에 뒷쪽 거래의 수수료를 이어서 채워야 함")
	}
	fill(ctx)
	if fee, ok := ledgerGet(t, ctx, db, "fee:apple:early"); !ok || fee.lines["store_fee"] != 150_000 {
		t.Fatalf("탐색이 처음으로 돌아오면 새 수수료율을 적용해야 함: %+v", fee)
	}
	if _, ok := ledgerGet(t, ctx, db, "fee:apple:uncharged"); ok {
		t.Fatal("이미 환불된 거래에 뒤늦은 수수료가 남음")
	}
	if _, err := db.Exec(ctx, `UPDATE iap_purchases SET state='paid', revoked_at=NULL WHERE transaction_id='uncharged'`); err != nil {
		t.Fatal(err)
	}
	if res := fill(ctx); res.Reversals != 1 {
		t.Fatalf("환불 되돌림 누락: %+v", res)
	}
	fill(ctx)
	if fee, ok := ledgerGet(t, ctx, db, "fee:apple:uncharged"); !ok || fee.lines["store_fee"] != 150_000 {
		t.Fatalf("환불을 되돌린 거래의 수수료가 누락됨: %+v", fee)
	}
	if res := fill(ctx); res.posted() != 0 {
		t.Fatalf("재실행이 분개를 중복 기록함: %+v", res)
	}
}

// 합 0 트리거: 균형 분개는 커밋되고, 불균형·줄 없는 머리·줄 하나 지우기는 커밋에서 거부된다(INSERT가 아니라 Commit이 실패한다)
func TestLedgerBalanceTrigger(t *testing.T) {
	ctx, db := iapTestDB(t)
	if _, err := db.Exec(ctx, `INSERT INTO iap_periods(period) VALUES ('2042-01-01') ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	try := func(key string, lines [][2]int64) error {
		t.Helper()
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var id int64
		if err = tx.QueryRow(ctx, `INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis)
			VALUES ($1, 'adjustment', 'KRW', '2042-01-05', '2042-01-01', 'estimated') RETURNING id`, key).Scan(&id); err != nil {
			t.Fatalf("머리 넣기: %v", err)
		}
		for i, l := range lines {
			if _, err = tx.Exec(ctx, `INSERT INTO iap_journal_lines(journal_id, account, debit_milli, credit_milli) VALUES ($1, $2, $3, $4)`,
				id, []string{"store_receivable", "revenue", "vat_payable"}[i], l[0], l[1]); err != nil {
				t.Fatalf("줄 넣기는 커밋 전까지 받아야 함: %v", err)
			}
		}
		return tx.Commit(ctx)
	}
	ok := iapTestID(t, "balanced")
	if err := try(ok, [][2]int64{{11000, 0}, {0, 10000}, {0, 1000}}); err != nil {
		t.Fatalf("균형 분개: %v", err)
	}
	isCheck := func(err error, text string) bool {
		var pe *pgconn.PgError
		return errors.As(err, &pe) && pe.Code == "23514" && strings.Contains(pe.Message, text)
	}
	if err := try(iapTestID(t, "unbalanced"), [][2]int64{{11000, 0}, {0, 10000}}); !isCheck(err, "unbalanced journal") {
		t.Fatalf("불균형 분개가 커밋됨: %v", err)
	}
	if err := try(iapTestID(t, "empty"), nil); !isCheck(err, "has no lines") {
		t.Fatalf("줄 없는 머리가 커밋됨: %v", err)
	}
	if n := ledgerCount(t, ctx, db, "%-TestLedgerBalanceTrigger-%"); n != 1 {
		t.Fatalf("남은 분개 %d개(균형 분개 하나여야 함)", n)
	}
	// 넣는 함수도 불균형을 먼저 막는다
	k := iapTestKit(db)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = k.iapInsertJournal(ctx, tx, iapJournalEntry{Key: iapTestID(t, "go"), Kind: "adjustment", Currency: "KRW", OccurredAt: time.Date(2042, 1, 5, 0, 0, 0, 0, time.UTC),
		Lines: []iapJournalLine{{Account: "revenue", Debit: 5}, {Account: "refunds", Credit: 4}}})
	tx.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "unbalanced") {
		t.Fatalf("넣는 함수가 불균형을 받음: %v", err)
	}
}

// 고치기·지우기·비우기 금지(분개, 줄, 마감 기록). 보관 기간 삭제는 iap_ledger_purge로만
func TestLedgerAppendOnly(t *testing.T) {
	ctx, db := iapTestDB(t)
	k := iapTestKit(db)
	key := iapTestID(t, "keep")
	// 아주 오래된 달(다른 시험과 겹치지 않는 1980년대)에 분개와 그 반대 분개를 둔다
	occurred := time.Date(1981, 3, 5, 0, 0, 0, 0, time.UTC)
	var id int64
	if _, err := k.iapLedgerTx(ctx, "test", key, func(tx pgx.Tx) (bool, error) {
		var posted bool
		var err error
		id, posted, err = k.iapInsertJournal(ctx, tx, iapJournalEntry{Key: key, Kind: "adjustment", Currency: "KRW", OccurredAt: occurred,
			Lines: []iapJournalLine{{Account: "adjustment", Debit: 1000}, {Account: "revenue", Credit: 1000}}})
		if err != nil {
			return false, err
		}
		_, _, err = k.iapReverseJournal(ctx, tx, id, occurred.AddDate(0, 1, 0), "test", "tester")
		return posted, err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO iap_period_log(period, action, actor, reason) VALUES ('1981-03-01', 'review', 'tester', 'test')`); err != nil {
		t.Fatal(err)
	}
	denied := func(sql string, args ...any) {
		t.Helper()
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) // 막지 못했어도 되돌린다(다른 시험의 분개를 지우지 않게)
		_, err = tx.Exec(ctx, sql, args...)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "42501" {
			t.Fatalf("%s: 막혀야 함, %v", sql, err)
		}
	}
	denied(`UPDATE iap_journal SET memo='x' WHERE id=$1`, id)
	denied(`DELETE FROM iap_journal WHERE id=$1`, id)
	denied(`UPDATE iap_journal_lines SET debit_milli=debit_milli+1 WHERE journal_id=$1`, id)
	denied(`DELETE FROM iap_journal_lines WHERE journal_id=$1`, id)
	denied(`UPDATE iap_period_log SET reason='x' WHERE period='1981-03-01'`)
	denied(`DELETE FROM iap_period_log WHERE period='1981-03-01'`)
	denied(`TRUNCATE iap_journal_lines`)
	denied(`TRUNCATE iap_journal CASCADE`)
	denied(`TRUNCATE iap_period_log`)
	// 설정값만 켜도 고치기는 여전히 막힌다
	func() {
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err = tx.Exec(ctx, `SELECT set_config('iap.allow_purge', 'on', true)`); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `UPDATE iap_journal_lines SET debit_milli=debit_milli+1 WHERE journal_id=$1`, id)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "42501" {
			t.Fatalf("설정값을 켠 UPDATE가 막히지 않음: %v", err)
		}
	}()
	// 보관 기간 삭제는 닫힌 달만 지운다. 아직 열린 달이면 아무리 오래돼도 남는다
	var n int64
	if err := db.QueryRow(ctx, `SELECT iap_ledger_purge('1982-01-01', 1000)`).Scan(&n); err != nil {
		t.Fatalf("보관 기간 삭제(열린 달): %v", err)
	}
	var kept int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM iap_journal WHERE id=$1 OR reverses_id=$1`, id).Scan(&kept); err != nil || kept != 2 {
		t.Fatalf("열린 달의 분개가 지워짐: 남은 %d개(분개와 반대 분개 2개여야 함) %v", kept, err)
	}
	// 함수 안의 하한: 올해 1월 1일 − 5년보다 늦은 날짜를 주면 거부한다(부를 수 있는 쪽이 최근 분개를 지우지 못하게)
	for _, recent := range []string{time.Now().UTC().Format("2006-01-02"), time.Now().UTC().AddDate(-4, 0, 0).Format("2006-01-02")} {
		_, err := db.Exec(ctx, `SELECT iap_ledger_purge($1::date, 1000)`, recent)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "42501" || !strings.Contains(pe.Message, "minimum retention") {
			t.Fatalf("하한보다 최근(%s)인데 거부되지 않음: %v", recent, err)
		}
	}
	// 마감한 뒤에는 1982년 이전 달의 분개를 줄과 함께 지운다(반대 분개 짝도 함께)
	if _, err := db.Exec(ctx, `UPDATE iap_periods SET state='closed', closed_at=now(), closed_by='tester' WHERE period IN ('1981-03-01', '1981-04-01')`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `SELECT iap_ledger_purge('1982-01-01', 1000)`).Scan(&n); err != nil || n < 2 {
		t.Fatalf("보관 기간 삭제: %d %v", n, err)
	}
	if c := ledgerCount(t, ctx, db, "%"+key+"%"); c != 0 {
		t.Fatalf("지운 뒤에도 %d개", c)
	}
	var lines int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM iap_journal_lines WHERE journal_id=$1`, id).Scan(&lines); err != nil || lines != 0 {
		t.Fatalf("줄이 남음: %d %v", lines, err)
	}
	// 지운 뒤에는 설정값이 꺼져 있다(같은 연결에서 다시 지우려 해도 막힌다)
	denied(`DELETE FROM iap_journal WHERE id = (SELECT max(id) FROM iap_journal)`)
}

// 닫힌 달: 그 달에는 넣지 못하고, 늦게 온 사건은 가장 이른 열린 달에 origin_period와 함께 적힌다. 마감은 진행 중인 넣기를 기다린다
func TestLedgerClosedPeriod(t *testing.T) {
	ctx, db := iapTestDB(t)
	user := iapTestUser(t, ctx, db)
	k := iapTestKit(db)
	for _, p := range []string{"2043-05-01", "2043-06-01"} {
		if _, err := db.Exec(ctx, `INSERT INTO iap_periods(period, state, closed_at, closed_by) VALUES ($1, 'closed', now(), 'tester')
			ON CONFLICT (period) DO UPDATE SET state='closed'`, p); err != nil {
			t.Fatal(err)
		}
	}
	late := iapTestID(t, "late")
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: late, price: 1_000_000, at: "2043-05-20T00:00:00Z"})
	if _, err := k.iapLedgerFill(ctx); err != nil {
		t.Fatal(err)
	}
	j, ok := ledgerGet(t, ctx, db, "purchase:apple:"+late)
	if !ok || j.period != "2043-07" || j.origin != "2043-05" {
		t.Fatalf("늦은 사건: %+v %v (2043-07에 원래 달 2043-05로)", j, ok)
	}
	// 닫힌 달에 직접 넣으면 트리거가 막는다
	_, err := db.Exec(ctx, `INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES ($1, 'adjustment', 'KRW', '2043-05-02', '2043-05-01', 'estimated')`, iapTestID(t, "direct"))
	if err == nil || !strings.Contains(err.Error(), "is not open") {
		t.Fatalf("닫힌 달에 들어감: %v", err)
	}
	// 닫힌 달의 분개에 줄을 덧붙이는 것도 막는다(합이 0인 두 줄이어도)
	if _, err = db.Exec(ctx, `UPDATE iap_periods SET state='closed' WHERE period='2043-07-01'`); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, `INSERT INTO iap_journal_lines(journal_id, account, debit_milli, credit_milli) VALUES ($1, 'revenue', 5, 0), ($1, 'refunds', 0, 5)`, j.id)
	if err == nil || !strings.Contains(err.Error(), "is not open") {
		t.Fatalf("닫힌 달의 분개에 줄이 붙음: %v", err)
	}

	// 마감과 넣기가 겹치면: 넣기가 달 줄을 잡고 있는 동안 마감은 기다리고, 마감 뒤의 넣기는 다음 달로 간다
	// 마감하는 쪽(다음 단계의 마감 경로)은 달 줄이 없으면 INSERT … ON CONFLICT DO UPDATE로 닫는다. 그래야 넣기가 막 만든(커밋 전) 달 줄과도
	// 유일 키에서 차례로 선다. 여기서는 두 경우를 다 본다: 2044-01은 달 줄이 미리 있고, 2044-03은 넣기가 달 줄을 만든다
	period := time.Date(2044, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err = db.Exec(ctx, `INSERT INTO iap_periods(period) VALUES ($1) ON CONFLICT DO NOTHING`, period); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	first := iapTestID(t, "first")
	if _, _, err = k.iapInsertJournal(ctx, tx, iapJournalEntry{Key: first, Kind: "adjustment", Currency: "KRW", OccurredAt: period.Add(time.Hour),
		Lines: []iapJournalLine{{Account: "adjustment", Debit: 10}, {Account: "revenue", Credit: 10}}}); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() {
		_, e := db.Exec(ctx, `UPDATE iap_periods SET state='closed' WHERE period=$1`, period)
		closed <- e
	}()
	t.Cleanup(func() { <-closed })
	select {
	case e := <-closed:
		t.Fatalf("마감이 진행 중인 넣기를 기다리지 않음: %v", e)
	case <-time.After(300 * time.Millisecond):
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if e := <-closed; e != nil {
		t.Fatal(e)
	}
	closed <- nil
	if j, ok = ledgerGet(t, ctx, db, first); !ok || j.period != "2044-01" {
		t.Fatalf("마감 전에 넣은 분개: %+v %v", j, ok)
	}
	second := iapTestID(t, "second")
	if _, err = k.iapLedgerTx(ctx, "test", second, func(tx pgx.Tx) (bool, error) {
		_, posted, err := k.iapInsertJournal(ctx, tx, iapJournalEntry{Key: second, Kind: "adjustment", Currency: "KRW", OccurredAt: period.Add(time.Hour),
			Lines: []iapJournalLine{{Account: "adjustment", Debit: 10}, {Account: "revenue", Credit: 10}}})
		return posted, err
	}); err != nil {
		t.Fatal(err)
	}
	if j, ok = ledgerGet(t, ctx, db, second); !ok || j.period != "2044-02" || j.origin != "2044-01" {
		t.Fatalf("마감 뒤에 넣은 분개: %+v %v", j, ok)
	}

	// 달 줄이 없던 달: 넣기가 만든 줄이 커밋되기 전에 마감(INSERT … ON CONFLICT DO UPDATE)이 오면 넣기의 커밋을 기다린다
	march := time.Date(2044, 3, 1, 0, 0, 0, 0, time.UTC)
	tx2, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx2.Rollback(ctx)
	third := iapTestID(t, "third")
	if _, _, err = k.iapInsertJournal(ctx, tx2, iapJournalEntry{Key: third, Kind: "adjustment", Currency: "KRW", OccurredAt: march.Add(time.Hour),
		Lines: []iapJournalLine{{Account: "adjustment", Debit: 10}, {Account: "revenue", Credit: 10}}}); err != nil {
		t.Fatal(err)
	}
	closed2 := make(chan error, 1)
	go func() {
		_, e := db.Exec(ctx, `INSERT INTO iap_periods(period, state) VALUES ($1, 'closed') ON CONFLICT (period) DO UPDATE SET state='closed'`, march)
		closed2 <- e
	}()
	select {
	case e := <-closed2:
		t.Fatalf("마감이 막 만든 달 줄을 기다리지 않음: %v", e)
	case <-time.After(300 * time.Millisecond):
	}
	if err = tx2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if e := <-closed2; e != nil {
		t.Fatal(e)
	}
	var state string
	if err = db.QueryRow(ctx, `SELECT state FROM iap_periods WHERE period=$1`, march).Scan(&state); err != nil || state != "closed" {
		t.Fatalf("2044-03: %s %v", state, err)
	}
	if j, ok = ledgerGet(t, ctx, db, third); !ok || j.period != "2044-03" {
		t.Fatalf("마감 전에 넣은 분개: %+v %v", j, ok)
	}
}

// 채우기가 동시에 여러 곳에서 돌아도 분개는 사건마다 하나다
func TestLedgerConcurrentFill(t *testing.T) {
	ctx, db := iapTestDB(t)
	user := iapTestUser(t, ctx, db)
	k := iapTestKit(db, WithAccounting(Accounting{FeeRate: func(FeeInput) int { return 3000 }}))
	var txns []string
	for i := 0; i < 20; i++ {
		txn := iapTestID(t, fmt.Sprintf("c%02d", i))
		txns = append(txns, txn)
		r := ledgerRow{txn: txn, price: 1_000_000, at: "2045-02-10T00:00:00Z"}
		if i%4 == 0 {
			r.revoked = "2045-03-01T00:00:00Z"
		}
		ledgerInsert(t, ctx, db, user, r)
	}
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = k.iapLedgerFill(ctx)
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			t.Fatalf("동시 채우기: %v", e)
		}
	}
	for i, txn := range txns {
		want := 2 // 구매, 수수료
		if i%4 == 0 {
			want = 3 // 환불
		}
		if n := ledgerCount(t, ctx, db, "%:"+txn+"%"); n != want {
			t.Fatalf("%s: 분개 %d개, 기대 %d", txn, n, want)
		}
	}
}

// 완전성 점검: 빠진 구매·환불 분개를 찾고 경보를 고른다. 채운 뒤에는 빠진 것이 없다. 운영자 경로와 통계에 보인다
func TestLedgerHealth(t *testing.T) {
	e := newIAPEnv(t)
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	_, user := e.user()
	old := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	missing, refunded := iapTestID(t, "missing"), iapTestID(t, "refunded")
	ledgerInsert(e.t, e.ctx, e.db, user, ledgerRow{txn: missing, price: 1_000_000, at: "2046-01-10T00:00:00Z", created: old})
	ledgerInsert(e.t, e.ctx, e.db, user, ledgerRow{txn: refunded, price: 1_000_000, at: "2046-01-11T00:00:00Z", created: old})
	if _, err := e.srv.iapLedgerFill(e.ctx); err != nil {
		t.Fatal(err)
	}
	// 구매 분개가 생긴 뒤에 환불된 거래(환불 분개는 아직 없음)와, 아직 적지 않은 오래된 거래
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET state='revoked', revoked_at='2046-02-01T00:00:00Z', updated_at=now()-interval '2 hours' WHERE transaction_id=$1`, refunded); err != nil {
		t.Fatal(err)
	}
	later := iapTestID(t, "later")
	ledgerInsert(e.t, e.ctx, e.db, user, ledgerRow{txn: later, price: 1_000_000, at: "2046-01-12T00:00:00Z", created: old})
	h, err := e.srv.iapLedgerCheck(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.OK || h.MissingPurchasesStale < 1 || h.MissingRefundsStale < 1 || h.Unbalanced != 0 {
		t.Fatalf("빠진 것을 못 찾음: %+v", h)
	}
	alerts := iapLedgerAlerts(h)
	if len(alerts) == 0 || alerts[0].Key != "ledger:missing" {
		t.Fatalf("경보: %+v", alerts)
	}
	if _, err = e.srv.iapLedgerFill(e.ctx); err != nil {
		t.Fatal(err)
	}
	if h, err = e.srv.iapLedgerCheck(e.ctx); err != nil {
		t.Fatal(err)
	}
	if h.MissingPurchases != 0 || h.MissingRefunds != 0 || h.MissingReversals != 0 || h.Unbalanced != 0 {
		t.Fatalf("채운 뒤에도 빠짐: %+v", h)
	}
	for _, tot := range h.Totals {
		if tot.Debit != tot.Credit {
			t.Fatalf("통화 %s 차변 %d 대변 %d", tot.Currency, tot.Debit, tot.Credit)
		}
	}
	if len(iapLedgerAlerts(h)) != 0 {
		t.Fatalf("채운 뒤 경보: %+v", iapLedgerAlerts(h))
	}
	// 운영자 경로. 토큰이 없으면 없는 경로
	if code, _, _ := e.admin("GET", "/admin/iap/ledger/health", "wrong"); code != 404 {
		t.Fatalf("틀린 토큰: %d", code)
	}
	code, out, raw := e.admin("GET", "/admin/iap/ledger/health", "test-admin-token")
	if code != 200 || out["ok"] == nil || out["totals"] == nil || out["config"] == nil {
		t.Fatalf("장부 건강: %d %v", code, out)
	}
	if strings.Contains(raw, missing) {
		t.Fatal("응답에 거래 ID가 들어 있음")
	}
	// 통계에는 기존 칸과 함께 ledger가 붙는다
	code, out, _ = e.admin("GET", "/admin/iap/stats", "test-admin-token")
	ledger, _ := out["ledger"].(map[string]any)
	if code != 200 || ledger == nil || ledger["missingPurchases"] == nil || out["pendingNotifications"] == nil || out["notices30Days"] == nil {
		t.Fatalf("통계: %d %v", code, out)
	}
}

// 정기 처리의 장부 단계: 새 거래를 적고, 장부가 실패해도 대조는 오류 없이 끝나며 실패는 건강 점검과 경보로 보인다
func TestLedgerSweepStage(t *testing.T) {
	e := newIAPEnv(t)
	_, user := e.user()
	fine, boom := iapTestID(t, "fine"), iapTestID(t, "boom")
	ledgerInsert(e.t, e.ctx, e.db, user, ledgerRow{txn: fine, price: 1_000_000, at: "2047-01-10T00:00:00Z"})
	ledgerInsert(e.t, e.ctx, e.db, user, ledgerRow{txn: boom, price: 1_000_000, at: "2047-01-11T00:00:00Z"})
	// 이 거래의 분개만 DB가 거부하게 한다(시험용 트리거)
	if _, err := e.db.Exec(e.ctx, fmt.Sprintf(`CREATE FUNCTION ledger_test_boom() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.transaction_id = '%s' THEN RAISE EXCEPTION 'boom'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER ledger_test_boom BEFORE INSERT ON iap_journal FOR EACH ROW EXECUTE FUNCTION ledger_test_boom();`, boom)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.db.Exec(context.Background(), `DROP TRIGGER IF EXISTS ledger_test_boom ON iap_journal; DROP FUNCTION IF EXISTS ledger_test_boom()`)
	})
	var alerts []string
	var mu sync.Mutex
	e.srv.OnAlert = func(m string) { mu.Lock(); alerts = append(alerts, m); mu.Unlock() }
	res := e.sweep() // 대조가 오류를 돌려주면 여기서 실패한다
	if res.Journaled < 1 {
		t.Fatalf("장부 단계가 돌지 않음: %+v", res)
	}
	if _, ok := ledgerGet(t, e.ctx, e.db, "purchase:apple:"+fine); !ok {
		t.Fatal("정상 거래가 적히지 않음")
	}
	if _, ok := ledgerGet(t, e.ctx, e.db, "purchase:apple:"+boom); ok {
		t.Fatal("거부된 거래가 적힘")
	}
	h, err := e.srv.iapLedgerCheck(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.OK || !strings.Contains(h.LastError, "boom") || h.LastRunAt == nil {
		t.Fatalf("실패가 건강 점검에 안 보임: %+v", h)
	}
	mu.Lock()
	got := strings.Join(alerts, "\n")
	mu.Unlock()
	if !strings.Contains(got, "ledger step failed") {
		t.Fatalf("장부 경보가 없음: %q", got)
	}
	// 고친 뒤 다음 바퀴에 적힌다
	if _, err = e.db.Exec(e.ctx, `DROP TRIGGER ledger_test_boom ON iap_journal`); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	if _, ok := ledgerGet(t, e.ctx, e.db, "purchase:apple:"+boom); !ok {
		t.Fatal("다음 바퀴에 적히지 않음")
	}
	if h, _ = e.srv.iapLedgerCheck(e.ctx); h.LastError != "" {
		t.Fatalf("고친 뒤에도 오류: %q", h.LastError)
	}
	// 설정이 틀린 키트는 장부를 적지 않지만 대조는 돈다
	bad := iapTestKit(e.db, WithAccounting(Accounting{Timezone: "Mars/Base"}))
	bad.IAP = e.srv.IAP
	if _, err = bad.iapSweep(e.ctx); err != nil {
		t.Fatalf("설정이 틀린 장부 때문에 대조가 실패: %v", err)
	}
}
