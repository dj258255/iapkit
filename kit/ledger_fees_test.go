package iapkit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dj258255/iapkit/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// v0.9.0 장부 보강 시험: 스토어별 수수료 설정, 수수료 부가세(input_vat), 수수료 단계 이어 하기, 조정 분개의 서버 검증,
// 보관 삭제 보류, 월 요약의 basis, 마감 점검, 애플·구글의 달력 계산, 마이그레이션 011.

// setFeeRate는 시험이 옛 FeeRate 설정(두 스토어에 같은 함수)을 키트에 바로 넣는다.
func (c *iapLedgerConfig) setFeeRate(f func(FeeInput) int) {
	c.fees = map[string]iapFeeRule{"apple": {rate: f}, "google": {rate: f}}
	c.feeSource = "legacy"
}

// useFees는 시험 키트의 장부 설정을 서울·한국 부가세 10%에 스토어별 수수료 설정을 더한 것으로 바꾼다.
func (e *ledgerEnv) useFees(fees map[string]StoreFee) {
	e.t.Helper()
	cfg, err := buildLedgerConfig(Accounting{Timezone: "Asia/Seoul", VATRates: map[string]int{"KR": 1000}, Fees: fees})
	if err != nil {
		e.t.Fatal(err)
	}
	e.k.ledger = cfg
}

// 스토어별 수수료 설정: 금액(지어낸 11,000원), 수수료 부가세, 반올림, 옛 설정과의 관계, 틀린 설정
func TestLedgerStoreFees(t *testing.T) {
	kr := map[string]int{"KR": 1000}
	row := func(route string, price int64, cur string) iapLedgerRow {
		return iapLedgerRow{Route: route, TxnID: "t", Kind: "product", Country: "KR", Currency: cur, Price: price, PurchasedAt: time.Now()}
	}
	lines := func(e iapJournalEntry) map[string]int64 {
		out := map[string]int64{}
		var d, c int64
		for _, l := range e.Lines {
			out[l.Account] += l.Debit - l.Credit
			d, c = d+l.Debit, c+l.Credit
		}
		if d != c {
			t.Fatalf("불균형 %+v", e.Lines)
		}
		return out
	}
	cases := []struct {
		name string
		acc  Accounting
		row  iapLedgerRow
		want map[string]int64 // 수수료 분개(nil이면 없음)
	}{
		{"애플: 부가세 뺀 금액에 수수료, 수수료 부가세", Accounting{VATRates: kr, Fees: map[string]StoreFee{"apple": {RateBP: 3000, OnNet: true, VATOnFeeBP: 1000}}},
			row("apple", 11_000_000, "KRW"), map[string]int64{"store_fee": 3_000_000, "input_vat": 300_000, "store_receivable": -3_300_000}},
		{"구글: 부가세 뺀 금액에 수수료, 수수료 부가세 없음", Accounting{VATRates: kr, Fees: map[string]StoreFee{"google": {RateBP: 1500, OnNet: true}}},
			row("google", 11_000_000, "KRW"), map[string]int64{"store_fee": 1_500_000, "store_receivable": -1_500_000}},
		{"설정 없는 스토어", Accounting{VATRates: kr, Fees: map[string]StoreFee{"google": {RateBP: 1500}}}, row("apple", 11_000_000, "KRW"), nil},
		{"소비자가 전체에", Accounting{VATRates: kr, Fees: map[string]StoreFee{"apple": {RateBP: 3000, VATOnFeeBP: 1000}}},
			row("apple", 11_000_000, "KRW"), map[string]int64{"store_fee": 3_300_000, "input_vat": 330_000, "store_receivable": -3_630_000}},
		// 3,350원 × 30% = 1,005원, 수수료 부가세 100.5원 → 101원(반올림)
		{"수수료 부가세 반올림", Accounting{Fees: map[string]StoreFee{"apple": {RateBP: 3000, VATOnFeeBP: 1000}}},
			row("apple", 3_350_000, "KRW"), map[string]int64{"store_fee": 1_005_000, "input_vat": 101_000, "store_receivable": -1_106_000}},
		// 2.99달러 × 30% = 0.90달러, 부가세 10% = 0.09달러(센트)
		{"센트 통화", Accounting{Fees: map[string]StoreFee{"apple": {RateBP: 3000, VATOnFeeBP: 1000}}},
			row("apple", 2_990, "USD"), map[string]int64{"store_fee": 900, "input_vat": 90, "store_receivable": -990}},
		{"Rate 함수가 RateBP보다 먼저", Accounting{Fees: map[string]StoreFee{"apple": {RateBP: 3000, Rate: func(FeeInput) int { return 1500 }}}},
			row("apple", 10_000_000, "KRW"), map[string]int64{"store_fee": 1_500_000, "store_receivable": -1_500_000}},
		{"Rate 함수가 0", Accounting{Fees: map[string]StoreFee{"apple": {RateBP: 3000, Rate: func(FeeInput) int { return 0 }}}}, row("apple", 10_000_000, "KRW"), nil},
		{"요율 0", Accounting{Fees: map[string]StoreFee{"apple": {VATOnFeeBP: 1000}}}, row("apple", 10_000_000, "KRW"), nil},
		// 옛 설정만: 두 스토어에 같이, 수수료 부가세 없음(지금까지와 같다)
		{"옛 설정(애플)", Accounting{VATRates: kr, FeeRate: func(FeeInput) int { return 3000 }, FeeOnNet: true},
			row("apple", 11_000_000, "KRW"), map[string]int64{"store_fee": 3_000_000, "store_receivable": -3_000_000}},
		{"옛 설정(구글)", Accounting{VATRates: kr, FeeRate: func(FeeInput) int { return 3000 }},
			row("google", 11_000_000, "KRW"), map[string]int64{"store_fee": 3_300_000, "store_receivable": -3_300_000}},
		// 둘 다 주면 새 설정만 쓴다: 구글은 Fees에 없어 수수료가 없고, 애플은 Fees의 값
		{"둘 다(애플은 새 설정)", Accounting{VATRates: kr, FeeRate: func(FeeInput) int { return 5000 }, FeeOnNet: false,
			Fees: map[string]StoreFee{"apple": {RateBP: 3000, OnNet: true, VATOnFeeBP: 1000}}},
			row("apple", 11_000_000, "KRW"), map[string]int64{"store_fee": 3_000_000, "input_vat": 300_000, "store_receivable": -3_300_000}},
		{"둘 다(구글은 옛 설정을 보지 않음)", Accounting{VATRates: kr, FeeRate: func(FeeInput) int { return 5000 }, Fees: map[string]StoreFee{"apple": {RateBP: 3000}}},
			row("google", 11_000_000, "KRW"), nil},
	}
	for _, c := range cases {
		cfg, err := buildLedgerConfig(c.acc)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, vat := cfg.purchaseEntry(c.row)
		fe, ok := cfg.feeEntry(c.row, vat)
		if c.want == nil {
			if ok {
				t.Errorf("%s: 수수료 분개가 없어야 함 %+v", c.name, fe.Lines)
			}
			continue
		}
		if !ok || !sameLines(lines(fe), c.want) {
			t.Errorf("%s: %v %v, 기대 %v", c.name, ok, fe.Lines, c.want)
		}
	}
	both, _ := buildLedgerConfig(Accounting{FeeRate: func(FeeInput) int { return 1 }, Fees: map[string]StoreFee{"apple": {RateBP: 1}}})
	if !both.feeLegacyIgnored || both.feeSource != "stores" {
		t.Fatalf("둘 다 준 설정: %+v", both)
	}
	legacy, _ := buildLedgerConfig(Accounting{FeeRate: func(FeeInput) int { return 1 }, FeeOnNet: true})
	if legacy.feeLegacyIgnored || legacy.feeSource != "legacy" || len(legacy.fees) != 2 || !legacy.feeOnNetLegacy {
		t.Fatalf("옛 설정: %+v", legacy)
	}
	for _, bad := range []Accounting{
		{Fees: map[string]StoreFee{"amazon": {RateBP: 3000}}},
		{Fees: map[string]StoreFee{"Apple": {RateBP: 3000}}},
		{Fees: map[string]StoreFee{"apple": {RateBP: -1}}},
		{Fees: map[string]StoreFee{"apple": {RateBP: 10001}}},
		{Fees: map[string]StoreFee{"google": {RateBP: 1500, VATOnFeeBP: 20000}}},
	} {
		if _, err := buildLedgerConfig(bad); err == nil {
			t.Errorf("%+v: 받으면 안 된다", bad.Fees)
		}
	}
}

// 수수료 부가세(input_vat): 수수료 분개, 환불이 함께 되돌림, 환불 되돌림, 시산표·계정별 원장·총계정원장·CSV·건강 점검·월 요약
func TestLedgerInputVAT(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.useFees(map[string]StoreFee{"apple": {RateBP: 3000, OnNet: true, VATOnFeeBP: 1000}, "google": {RateBP: 1500, OnNet: true}})
	e.buy(lb{txn: "iv-1", kind: "product", product: "ledger.item", at: "2031-04-05 10:00"})
	e.buy(lb{route: "google", txn: "iv-g", kind: "product", product: "ledger.item", at: "2031-04-06 10:00"})
	e.fill()
	fee, ok := ledgerGet(t, e.ctx, e.db, "fee:apple:iv-1")
	if !ok || !sameLines(fee.lines, map[string]int64{"store_fee": 3_000_000, "input_vat": 300_000, "store_receivable": -3_300_000}) {
		t.Fatalf("애플 수수료 분개: %+v %v", fee, ok)
	}
	if g, ok := ledgerGet(t, e.ctx, e.db, "fee:google:iv-g"); !ok || !sameLines(g.lines, map[string]int64{"store_fee": 1_500_000, "store_receivable": -1_500_000}) {
		t.Fatalf("구글 수수료 분개: %+v %v", g, ok)
	}
	if b := e.balance("iv-1", "store_receivable"); b != 7_700_000 {
		t.Fatalf("받을 돈 %d, 7,700원이어야 한다", b)
	}
	// 환불: 그 거래의 잔액을 0으로 되돌리므로 input_vat도 함께 대변으로 되돌린다
	e.revoke("iv-1", "2031-05-03 10:00")
	e.fill()
	refund, ok := ledgerGet(t, e.ctx, e.db, "refund:apple:iv-1:1")
	if !ok || !sameLines(refund.lines, map[string]int64{"refunds": 10_000_000, "vat_payable": 1_000_000, "store_fee": -3_000_000, "input_vat": -300_000, "store_receivable": -7_700_000}) {
		t.Fatalf("환불 분개: %+v %v", refund, ok)
	}
	for _, a := range []string{"input_vat", "store_fee", "store_receivable", "vat_payable"} {
		if b := e.balance("iv-1", a); b != 0 {
			t.Fatalf("환불 뒤 %s 잔액 %d", a, b)
		}
	}
	// 환불이 되돌려지면 반대 분개가 input_vat도 되살린다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET state='paid', revoked_at=NULL WHERE transaction_id='iv-1'`); err != nil {
		t.Fatal(err)
	}
	e.fill()
	if b := e.balance("iv-1", "input_vat"); b != 300_000 {
		t.Fatalf("환불 되돌림 뒤 input_vat %d", b)
	}
	// 시산표
	tb := e.trialBalance("2031-04")
	var found bool
	for _, r := range tb.Rows {
		if r.Account == "input_vat" && r.Currency == "KRW" {
			found = r.Debit == 300_000 && r.Closing == 300_000
		}
	}
	if !found || !tb.Balanced {
		t.Fatalf("시산표에 input_vat: %+v", tb)
	}
	// 계정별 원장(성격 debit), 총계정원장, CSV
	code, out, _ := e.do("GET", "/admin/iap/ledger/accounts/input_vat?period=2031-04&currency=KRW", "", nil)
	if code != 200 || out["normal"] != "debit" || out["closingMilli"].(float64) != 300_000 {
		t.Fatalf("계정별 원장: %d %v", code, out)
	}
	code, out, _ = e.do("GET", "/admin/iap/ledger/general?year=2031&currency=KRW", "", nil)
	var gl map[string]any
	for _, a := range out["accounts"].([]any) {
		if m := a.(map[string]any); m["account"] == "input_vat" {
			gl = m
		}
	}
	if code != 200 || gl == nil || gl["normal"] != "debit" {
		t.Fatalf("총계정원장: %d %v", code, out)
	}
	// 4월 수수료 300원, 5월 환불로 0, 6월 환불 되돌림(지금 시각에 적힌다)으로 다시 300원
	months := gl["months"].([]any)
	for i, want := range map[int]float64{3: 300_000, 4: 0, 5: 300_000} {
		if got := months[i].(map[string]any)["closingMilli"].(float64); got != want {
			t.Fatalf("총계정원장 %d월 끝 잔액 %v, 기대 %v", i+1, got, want)
		}
	}
	code, _, raw := e.do("GET", "/admin/iap/ledger/export?period=2031-04&kind=account&account=input_vat&currency=KRW", "", nil)
	if code != 200 || !strings.Contains(raw, "input_vat") || !strings.Contains(raw, "closing") {
		t.Fatalf("CSV: %d %s", code, raw)
	}
	if code, _, raw = e.do("GET", "/admin/iap/ledger/export?period=2031-04&kind=totals", "", nil); code != 200 || !strings.Contains(raw, "KRW,input_vat,0,300,0,300") {
		t.Fatalf("합계 CSV: %d %s", code, raw)
	}
	// 분개 목록의 계정 거르기
	if code, out, _ = e.do("GET", "/admin/iap/ledger/journal?account=input_vat", "", nil); code != 200 || len(out["items"].([]any)) != 3 {
		t.Fatalf("input_vat 분개(수수료, 환불, 반대): %d %v", code, out)
	}
	// 건강 점검과 설정
	code, out, _ = e.do("GET", "/admin/iap/ledger/health", "", nil)
	cfg := out["config"].(map[string]any)
	fees := cfg["fees"].(map[string]any)
	apple := fees["apple"].(map[string]any)
	if code != 200 || out["ok"] != true || cfg["feeSource"] != "stores" || apple["vatOnFeeBP"].(float64) != 1000 || apple["rateBP"].(float64) != 3000 || apple["onNet"] != true {
		t.Fatalf("건강 점검: %d %v", code, out)
	}
	// 월 요약: 수수료 부가세는 수수료 비용에 넣지 않는다. basis별로 나눈다
	code, out, _ = e.do("GET", "/admin/iap/ledger/summary?from=2031-04&to=2031-04", "", nil)
	item := out["items"].([]any)[0].(map[string]any)
	basis := item["basis"].(map[string]any)
	est, conf := basis["estimated"].(map[string]any), basis["confirmed"].(map[string]any)
	if code != 200 || item["inputVatMilli"].(float64) != 300_000 || item["feeMilli"].(float64) != 4_500_000 ||
		est["inputVatMilli"].(float64) != 300_000 || est["feeMilli"].(float64) != 4_500_000 || conf["feeMilli"].(float64) != 0 {
		t.Fatalf("월 요약: %d %v", code, item)
	}
	// confirmed 조정을 적으면 confirmed 칸에 들어가고 합은 그대로 맞는다
	if code, out, _ = e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", map[string]any{"period": "2031-04", "currency": "KRW", "reason": "보고서 확인", "basis": "confirmed",
		"lines": []map[string]any{{"account": "store_fee", "debitMilli": 50_000}, {"account": "store_receivable", "creditMilli": 50_000}}}); code != 201 {
		t.Fatalf("확정 조정: %d %v", code, out)
	}
	_, out, _ = e.do("GET", "/admin/iap/ledger/summary?from=2031-04&to=2031-04", "", nil)
	item = out["items"].([]any)[0].(map[string]any)
	basis = item["basis"].(map[string]any)
	est, conf = basis["estimated"].(map[string]any), basis["confirmed"].(map[string]any)
	if item["feeMilli"].(float64) != 4_550_000 || est["feeMilli"].(float64) != 4_500_000 || conf["feeMilli"].(float64) != 50_000 {
		t.Fatalf("basis별 요약: %v", item)
	}
}

// 정산 대사의 수수료 확정: 장부의 수수료 부가세(input_vat)도 차액에서 뺀다. 차액은 store_fee에만 적는다
func TestReconFeeConfirmWithInputVAT(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.useFees(map[string]StoreFee{"google": {RateBP: 1500, OnNet: true, VATOnFeeBP: 1000}})
	e.buy(lb{route: "google", txn: "GPA.2000-0000-0000-00001..0", product: "plus.monthly", at: "2031-04-05 10:00"})
	if _, err := e.k.iapLedgerFill(e.ctx); err != nil {
		t.Fatal(err)
	}
	// 장부: 수수료 1,500 + 수수료 부가세 150. 보고서의 Google fee는 1,700(지어낸 값)이라 차액 50원
	rows := []map[string]string{
		reconEarning("GPA.2000-0000-0000-00001..0", "Apr 4, 2031", "6:00:00 PM PDT", "Charge", "plus.monthly", "11,000"),
		reconEarning("GPA.2000-0000-0000-00001..0", "Apr 4, 2031", "6:00:00 PM PDT", "Google fee", "plus.monthly", "-1,700"),
	}
	if code, out, raw := e.upload(reconGoogleEarnings, "2031-04", "earnings_203104.zip", reconZip("earnings_203104.csv", reconCSV(reconEarningsCols, rows))); code != 201 {
		t.Fatalf("올리기: %d %v %s", code, out, raw)
	}
	code, out, _ := e.do("GET", "/admin/iap/recon/confirm?kind=google_earnings&period=2031-04", "", nil)
	if code != 200 {
		t.Fatalf("차액: %d %v", code, out)
	}
	krw := out["currencies"].([]any)[0].(map[string]any)
	if krw["reportFeeMilli"].(float64) != 1_700_000 || krw["ledgerFeeMilli"].(float64) != 1_500_000 || krw["ledgerFeeVatMilli"].(float64) != 150_000 ||
		krw["diffMilli"].(float64) != 50_000 {
		t.Fatalf("차액(부가세 포함): %v", krw)
	}
	code, out, _ = e.do("POST", "/admin/iap/recon/confirm", "ops-b", map[string]any{"kind": "google_earnings", "period": "2031-04", "currency": "KRW"})
	if code != 201 || out["diffMilli"].(float64) != 50_000 {
		t.Fatalf("확정: %d %v", code, out)
	}
	var feeConfirmed, vatConfirmed int64
	if err := e.db.QueryRow(e.ctx, `SELECT coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account='store_fee'), 0)::bigint,
			coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account='input_vat'), 0)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE j.event_key ^@ 'recon:fee:'`).Scan(&feeConfirmed, &vatConfirmed); err != nil {
		t.Fatal(err)
	}
	if feeConfirmed != 50_000 || vatConfirmed != 0 {
		t.Fatalf("확정 분개: store_fee %d, input_vat %d", feeConfirmed, vatConfirmed)
	}
	// 확정한 뒤 차액은 0이다(같은 차액을 두 번 적지 않는다)
	_, out, _ = e.do("GET", "/admin/iap/recon/confirm?kind=google_earnings&period=2031-04", "", nil)
	if d := out["currencies"].([]any)[0].(map[string]any)["diffMilli"].(float64); d != 0 {
		t.Fatalf("확정 뒤 차액 %v", d)
	}
}

// 수수료 단계는 매 바퀴 처음부터 훑지 않고 앞 바퀴가 멈춘 자리에서 이어 간다. 한 바퀴의 상한(시험은 3건) 안에서도 뒤쪽 거래에 닿는다
func TestLedgerFeeCursor(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	rates := map[int64]int{2_000_000: 1500} // 1,000원짜리는 요율 0(적지 않는 거래)
	e.useFees(map[string]StoreFee{"google": {Rate: func(in FeeInput) int { return rates[in.PriceMilli] }}})
	old := iapLedgerFeeRoundMax
	iapLedgerFeeRoundMax = 3
	t.Cleanup(func() { iapLedgerFeeRoundMax = old })
	for i := 0; i < 10; i++ {
		e.buy(lb{route: "google", txn: fmt.Sprintf("skip-%02d", i), kind: "product", product: "ledger.item", price: 1_000_000, at: "2031-04-05 10:00"})
	}
	e.buy(lb{route: "google", txn: "tail", kind: "product", product: "ledger.item", price: 2_000_000, at: "2031-04-06 10:00"})
	// 처음부터 3건만 보면(앞의 동작: 매 바퀴 처음부터) 몇 번을 돌아도 뒤쪽 거래에 닿지 않는다
	for i := 0; i < 3; i++ {
		res, next, done, err := e.k.iapLedgerFillFrom(e.ctx, 0, 3)
		if err != nil || done || next == 0 || res.Purchases+res.Fees > 11 {
			t.Fatalf("처음 3건: %+v next=%d done=%v %v", res, next, done, err)
		}
	}
	if _, ok := ledgerGet(t, e.ctx, e.db, "fee:google:tail"); ok {
		t.Fatal("3건 상한인데 뒤쪽 거래까지 감")
	}
	// 정기 처리: 바퀴마다 3건씩 이어 가서 tail(후보 11번째)에 4바퀴째 닿는다
	var res2 iapSweepResult
	rounds := 0
	for rounds < 6 {
		rounds++
		e.k.iapLedgerStage(e.ctx, &res2)
		if _, ok := ledgerGet(t, e.ctx, e.db, "fee:google:tail"); ok {
			break
		}
	}
	if rounds != 4 {
		t.Fatalf("tail의 수수료가 %d바퀴 만에 적힘(4바퀴여야 함)", rounds)
	}
	e.k.iapMu.Lock()
	full, cur := e.k.ledgerFeeFull, e.k.ledgerFeeCur
	e.k.iapMu.Unlock()
	if full || cur == 0 {
		t.Fatalf("한 번 끝까지 본 뒤: full=%v cur=%d", full, cur)
	}
	// 끝까지 본 뒤에는 그 자리 뒤의 새 거래만 본다: 새 거래는 다음 바퀴에 바로 적힌다
	e.buy(lb{route: "google", txn: "fresh", kind: "product", product: "ledger.item", price: 2_000_000, at: "2031-04-09 10:00"})
	e.k.iapLedgerStage(e.ctx, &res2)
	if _, ok := ledgerGet(t, e.ctx, e.db, "fee:google:fresh"); !ok {
		t.Fatal("새 거래의 수수료가 다음 바퀴에 적히지 않음")
	}
	// 앞쪽에서 이제 적을 수 있게 된 거래(요율이 생김)는 10분마다의 전체 훑기에서 적힌다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET price_milli = 2000000 WHERE transaction_id = 'skip-00'`); err != nil {
		t.Fatal(err)
	}
	e.k.iapLedgerStage(e.ctx, &res2)
	if _, ok := ledgerGet(t, e.ctx, e.db, "fee:google:skip-00"); ok {
		t.Fatal("전체 훑기 전에 앞쪽 거래를 다시 봄")
	}
	e.k.iapMu.Lock()
	e.k.ledgerFeeAt = time.Now().Add(-iapLedgerFeeRescanEvery - time.Minute)
	e.k.iapMu.Unlock()
	e.k.iapLedgerStage(e.ctx, &res2)
	if _, ok := ledgerGet(t, e.ctx, e.db, "fee:google:skip-00"); !ok {
		t.Fatal("전체 훑기에서 앞쪽 거래의 수수료가 적히지 않음")
	}
}

// 수수료 설정을 나중에 켜면 지난 거래의 수수료도 적힌다(서버를 켠 뒤 첫 바퀴는 처음부터). 닫힌 달의 거래는 열린 달에 원래 달과 함께
func TestLedgerFeeEnabledLater(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{txn: "late-fee", kind: "product", product: "ledger.item", at: "2031-03-10 10:00"})
	e.fill()
	if code, out, _ := e.do("POST", "/admin/iap/ledger/periods/2031-03/close", "ops-a", nil); code != 200 {
		t.Fatalf("마감: %d %v", code, out)
	}
	if _, ok := ledgerGet(t, e.ctx, e.db, "fee:apple:late-fee"); ok {
		t.Fatal("설정 전에 수수료가 적힘")
	}
	// 새 설정으로 다시 켠 서버(수수료 단계의 자리는 처음부터)
	e.useFees(map[string]StoreFee{"apple": {RateBP: 3000, OnNet: true, VATOnFeeBP: 1000}})
	var res iapSweepResult
	e.k.iapLedgerStage(e.ctx, &res)
	j, ok := ledgerGet(t, e.ctx, e.db, "fee:apple:late-fee")
	if !ok || j.period != "2031-04" || j.origin != "2031-03" || j.lines["input_vat"] != 300_000 {
		t.Fatalf("나중에 켠 수수료: %+v %v", j, ok)
	}
}

// 조정 분개의 서버 검증: 통화의 최소 단위가 아닌 금액, 빈 달·틀린 달
func TestLedgerAdjustmentValidation(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	adj := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		code, out, _ := e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", body)
		return code, out
	}
	ln := func(d int64) []map[string]any {
		return []map[string]any{{"account": "cash", "debitMilli": d}, {"account": "store_receivable", "creditMilli": d}}
	}
	for name, c := range map[string]struct {
		body map[string]any
		code string
	}{
		"KRW 0.5원":  {map[string]any{"period": "2031-06", "currency": "KRW", "reason": "x", "lines": ln(1_000_500)}, "ledger_amount_unit"},
		"USD 0.005": {map[string]any{"period": "2031-06", "currency": "USD", "reason": "x", "lines": ln(1_005)}, "ledger_amount_unit"},
		"JPY 1.5엔":  {map[string]any{"period": "2031-06", "currency": "JPY", "reason": "x", "lines": ln(1_500)}, "ledger_amount_unit"},
		"달 없음":      {map[string]any{"currency": "KRW", "reason": "x", "lines": ln(1_000)}, "bad_request"},
		"빈 달":       {map[string]any{"period": "", "currency": "KRW", "reason": "x", "lines": ln(1_000)}, "bad_request"},
		"13월":       {map[string]any{"period": "2031-13", "currency": "KRW", "reason": "x", "lines": ln(1_000)}, "bad_request"},
		"날짜 모양":     {map[string]any{"period": "2031-06-01", "currency": "KRW", "reason": "x", "lines": ln(1_000)}, "bad_request"},
	} {
		if code, out := adj(c.body); code != 400 || errCode(out) != c.code {
			t.Errorf("%s: %d %v, 기대 400 %s", name, code, out, c.code)
		}
	}
	for name, b := range map[string]map[string]any{
		"KRW 1원":     {"period": "2031-06", "currency": "KRW", "reason": "x", "lines": ln(1_000)},
		"USD 0.01":   {"period": "2031-06", "currency": "USD", "reason": "x", "lines": ln(10)},
		"BHD 0.001":  {"period": "2031-06", "currency": "BHD", "reason": "x", "lines": ln(1)},
		"모르는 통화는 센트": {"period": "2031-05", "currency": "XYZ", "reason": "x", "lines": ln(20)},
	} {
		if code, out := adj(b); code != 201 {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
}

// 보관 삭제 보류: 운영자 경로, 기록, 목록, 보류 중인 달을 지우지 않음(반대 분개 짝 포함), 정산 보고서도 남김, 함수의 안전 장치
func TestLedgerPurgeHold(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	put := func(key string, at time.Time) int64 {
		t.Helper()
		var id int64
		if _, err := e.k.iapLedgerTx(e.ctx, "test", key, func(tx pgx.Tx) (bool, error) {
			var posted bool
			var err error
			id, posted, err = e.k.iapInsertJournal(e.ctx, tx, iapJournalEntry{Key: key, Kind: "adjustment", Currency: "KRW", OccurredAt: at,
				Lines: []iapJournalLine{{Account: "adjustment", Debit: 1000}, {Account: "revenue", Credit: 1000}}})
			return posted, err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	d := func(y, m, day int) time.Time { return time.Date(y, time.Month(m), day, 3, 0, 0, 0, ledgerSeoul) }
	put("h-mar", d(1983, 3, 5))
	put("h-apr", d(1983, 4, 5))
	orig := put("h-may", d(1983, 5, 5))
	if _, err := e.k.iapLedgerTx(e.ctx, "test", "h-rev", func(tx pgx.Tx) (bool, error) {
		_, posted, err := e.k.iapReverseJournal(e.ctx, tx, orig, d(1983, 6, 5), "test", "tester")
		return posted, err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_periods SET state='closed', closed_at=now(), closed_by='tester' WHERE period < '1984-01-01'`); err != nil {
		t.Fatal(err)
	}
	hold := func(period string, body map[string]any) (int, map[string]any) {
		t.Helper()
		code, out, _ := e.do("POST", "/admin/iap/ledger/periods/"+period+"/hold", "ops-a", body)
		return code, out
	}
	future := time.Now().UTC().AddDate(15, 0, 0).Format("2006-01-02")
	if code, out := hold("1983-03", map[string]any{"until": future}); code != 400 || errCode(out) != "ledger_reason_required" {
		t.Fatalf("사유 없음: %d %v", code, out)
	}
	if code, out := hold("1983-03", map[string]any{"until": time.Now().UTC().Format("2006-01-02"), "reason": "x"}); code != 400 {
		t.Fatalf("오늘까지 보류: %d %v", code, out)
	}
	if code, out := hold("1983-03", map[string]any{"until": "2040-02-30", "reason": "x"}); code != 400 {
		t.Fatalf("없는 날짜: %d %v", code, out)
	}
	if code, out := hold("1979-01", map[string]any{"until": future, "reason": "x"}); code != 404 {
		t.Fatalf("달 줄이 없는 달: %d %v", code, out)
	}
	for _, p := range []string{"1983-03", "1983-06"} {
		if code, out := hold(p, map[string]any{"until": future, "reason": "1983년 결손금 이월공제"}); code != 200 || out["holdUntil"] != future {
			t.Fatalf("보류 %s: %d %v", p, code, out)
		}
	}
	// 목록과 기록
	_, out, _ := e.do("GET", "/admin/iap/ledger/periods", "", nil)
	holds := map[string]any{}
	for _, it := range out["items"].([]any) {
		m := it.(map[string]any)
		holds[m["period"].(string)] = m["holdUntil"]
	}
	if holds["1983-03"] != future || holds["1983-04"] != nil {
		t.Fatalf("목록의 holdUntil: %v", holds)
	}
	lg := out["log"].([]any)[0].(map[string]any)
	if lg["action"] != "hold" || lg["holdUntil"] != future || lg["reason"] != "1983년 결손금 이월공제" || lg["actor"] != "ops-a" {
		t.Fatalf("보류 기록: %v", lg)
	}
	// 정산 대사 결과도 보류 중인 달은 남는다
	for _, p := range []string{"1983-03-01", "1983-04-01"} {
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_recon_items(kind, period, match_key, status, fingerprint) VALUES ('google_earnings', $1, 'k', 'matched', 'f')`, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.k.iapReconPurge(e.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	var reconLeft []string
	if err := e.db.QueryRow(e.ctx, `SELECT coalesce(array_agg(to_char(period, 'YYYY-MM') ORDER BY period), '{}') FROM iap_recon_items`).Scan(&reconLeft); err != nil {
		t.Fatal(err)
	}
	if strings.Join(reconLeft, ",") != "1983-03" {
		t.Fatalf("남은 대사 결과: %v", reconLeft)
	}
	// 지우기: 3월(보류)과 5월 원래 분개(보류 중인 6월의 반대 분개가 가리킴), 6월 반대 분개가 남고 4월만 지워진다
	left := func() string {
		t.Helper()
		var ks []string
		if err := e.db.QueryRow(e.ctx, `SELECT coalesce(array_agg(to_char(period, 'YYYY-MM') ORDER BY period), '{}') FROM iap_journal WHERE period < '1984-01-01'`).Scan(&ks); err != nil {
			t.Fatal(err)
		}
		return strings.Join(ks, ",")
	}
	if _, err := e.db.Exec(e.ctx, `SELECT iap_ledger_purge('1984-01-01', 1000)`); err != nil {
		t.Fatal(err)
	}
	if got := left(); got != "1983-03,1983-05,1983-06" {
		t.Fatalf("보류 중 지운 뒤 남은 달: %s", got)
	}
	// 6월 보류를 풀면 5월과 6월이 함께 지워진다
	if code, out := hold("1983-06", map[string]any{"until": nil, "reason": "공제 끝남"}); code != 200 || out["holdUntil"] != nil {
		t.Fatalf("보류 풀기: %d %v", code, out)
	}
	if _, err := e.db.Exec(e.ctx, `SELECT iap_ledger_purge('1984-01-01', 1000)`); err != nil {
		t.Fatal(err)
	}
	if got := left(); got != "1983-03" {
		t.Fatalf("보류를 푼 뒤 남은 달: %s", got)
	}
	// 지난 날짜까지의 보류는 지우기를 막지 않는다(그 날까지만)
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_periods SET purge_hold_until = (now() AT TIME ZONE 'UTC')::date - 1 WHERE period = '1983-03-01'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, `SELECT iap_ledger_purge('1984-01-01', 1000)`); err != nil {
		t.Fatal(err)
	}
	if got := left(); got != "" {
		t.Fatalf("보류가 끝난 뒤 남은 달: %s", got)
	}
	// 보류 기록은 사유가 있어야 한다(DB도 막는다)
	_, err := e.db.Exec(e.ctx, `INSERT INTO iap_period_log(period, action, actor) VALUES ('1983-03-01', 'hold', 'x')`)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "23514" {
		t.Fatalf("사유 없는 보류 기록: %v", err)
	}
	ledgerPurgeGuards(t, e.ctx, e)
}

// ledgerPurgeGuards는 보관 삭제 함수의 안전 장치가 그대로인지 본다: SECURITY DEFINER, search_path 고정, PUBLIC 실행 권한 없음, 5년 하한
func ledgerPurgeGuards(t *testing.T, ctx context.Context, e *ledgerEnv) {
	t.Helper()
	var definer, pinned, public bool
	if err := e.db.QueryRow(ctx, `SELECT p.prosecdef, coalesce(array_to_string(p.proconfig, ',') LIKE 'search_path=%', false),
			has_function_privilege('public', p.oid, 'EXECUTE')
		FROM pg_proc p WHERE p.proname = 'iap_ledger_purge' AND p.pronamespace = current_schema()::regnamespace`).Scan(&definer, &pinned, &public); err != nil {
		t.Fatal(err)
	}
	if !definer || !pinned || public {
		t.Fatalf("보관 삭제 함수: definer=%v search_path=%v public=%v", definer, pinned, public)
	}
	_, err := e.db.Exec(ctx, `SELECT iap_ledger_purge($1::date, 1000)`, time.Now().UTC().AddDate(-4, 0, 0).Format("2006-01-02"))
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "42501" || !strings.Contains(pe.Message, "minimum retention") {
		t.Fatalf("5년 하한: %v", err)
	}
}

// 달 목록의 마감 점검: 다음에 닫을 달 끝까지 빠진 분개 수(마감이 막는 수와 같다)
func TestLedgerPeriodsCloseCheck(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{txn: "cc-1", kind: "product", product: "ledger.item", at: "2031-03-10 10:00"})
	e.fill()
	e.buy(lb{txn: "cc-2", kind: "product", product: "ledger.item", at: "2031-03-20 10:00"}) // 아직 안 적힘
	e.buy(lb{txn: "cc-3", kind: "product", product: "ledger.item", at: "2031-05-20 10:00"}) // 닫을 달(3월) 뒤라 세지 않는다
	_, out, _ := e.do("GET", "/admin/iap/ledger/periods", "", nil)
	cc, _ := out["closeCheck"].(map[string]any)
	if cc == nil || cc["period"] != "2031-03" || cc["ended"] != true {
		t.Fatalf("마감 점검: %v", out["closeCheck"])
	}
	if m := cc["missing"].(map[string]any); m["purchases"].(float64) != 1 || m["refunds"].(float64) != 0 {
		t.Fatalf("빠진 분개: %v", m)
	}
	// 마감도 같은 수로 막는다
	if code, out, _ := e.do("POST", "/admin/iap/ledger/periods/2031-03/close", "ops-a", nil); code != 200 {
		t.Fatalf("마감(채운 뒤 닫힘): %d %v", code, out)
	}
	_, out, _ = e.do("GET", "/admin/iap/ledger/periods", "", nil)
	cc = out["closeCheck"].(map[string]any)
	if cc["period"] != "2031-05" && cc["period"] != "2031-04" {
		t.Fatalf("다음 닫을 달: %v", cc)
	}
}

// 달력 계산(스토어 값이 없을 때): 애플은 첫 거래의 날로 돌아가고, 구글은 줄어든 날에 머문다
func TestLedgerCalendarEndByStore(t *testing.T) {
	d := func(s string) time.Time { v, _ := time.Parse("2006-01-02 15:04", s); return v }
	for _, c := range []struct {
		route, start, first string
		months              int
		want                string
	}{
		{"apple", "2031-02-28 10:00", "2031-01-31 10:00", 1, "2031-03-31 10:00"},  // 원래 날로 돌아간다
		{"google", "2031-02-28 10:00", "2031-01-31 10:00", 1, "2031-03-28 10:00"}, // 줄어든 날에 머문다
		{"apple", "2031-02-28 10:00", "", 1, "2031-03-28 10:00"},                  // 첫 거래를 모르면 직전 갱신일 기준
		{"apple", "2031-04-30 10:00", "2031-01-31 10:00", 1, "2031-05-31 10:00"},  // 30일 달 뒤
		{"apple", "2031-03-31 10:00", "2031-01-31 10:00", 1, "2031-04-30 10:00"},  // 말일에서 멈춤
		{"apple", "2031-02-28 10:00", "2031-01-30 10:00", 1, "2031-03-30 10:00"},  // 애플 문서의 예(1/30 → 2/28 → 3/30)
		{"apple", "2032-02-29 10:00", "2032-01-31 10:00", 1, "2032-03-31 10:00"},  // 윤년
		{"apple", "2031-02-15 10:00", "2031-01-31 10:00", 1, "2031-03-15 10:00"},  // 말일이 아니면 직전 갱신일 기준(결제 재시도로 바뀐 날)
		{"apple", "2031-06-30 10:00", "2031-01-15 10:00", 1, "2031-07-30 10:00"},  // 첫 거래의 날이 더 작으면 그대로
		{"apple", "2032-02-29 10:00", "2031-01-31 10:00", 12, "2033-02-28 10:00"}, // 연 구독
	} {
		var first time.Time
		if c.first != "" {
			first = d(c.first)
		}
		if got := iapCalendarEnd(c.route, d(c.start), first, c.months); !got.Equal(d(c.want)) {
			t.Errorf("%s %s(첫 거래 %s) + %d달 = %s, 기대 %s", c.route, c.start, c.first, c.months, got.Format("2006-01-02 15:04"), c.want)
		}
	}
	// 원장으로: 다음 거래도 스토어 만료도 없는 갱신 거래의 끝
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.plan("ledger.monthly", "month")
	for _, q := range []string{
		`INSERT INTO iap_products(route, product_id, kind, entitlement, units) VALUES('google', 'ledger.monthly', 'subscription', 'plus', NULL) ON CONFLICT DO NOTHING`,
		`INSERT INTO iap_plans(route, product_id, plan_id, period) VALUES('google', 'ledger.monthly', '', 'month') ON CONFLICT DO NOTHING`,
	} {
		if _, err := e.db.Exec(e.ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, route := range []string{"apple", "google"} {
		e.buy(lb{route: route, txn: route + "-c1", original: route + "-c", at: "2031-01-31 10:00"})
		e.buy(lb{route: route, txn: route + "-c2", original: route + "-c", at: "2031-02-28 10:00"})
	}
	day := func(t time.Time) string { return iapCivilDate(t, ledgerSeoul).Format("2006-01-02") }
	for route, want := range map[string]string{"apple": "2031-03-31", "google": "2031-03-28"} {
		sp, err := e.k.iapServicePeriod(e.ctx, e.db, route, route+"-c2")
		if err != nil || sp.Source != "plan" || day(sp.End) != want {
			t.Errorf("%s 갱신 거래의 끝: %s %s %v, 기대 %s", route, day(sp.End), sp.Source, err, want)
		}
	}
}

// 마이그레이션 011: v0.8.0 상태(009·010 적용, 분개가 있고 닫힌 달이 있음)의 DB에 적용된다. 기존 줄, 잠금, 수정 금지 트리거는 그대로다.
// 빈 DB에는 다른 장부 시험(newLedgerEnv)이 늘 처음부터 적용한다
func TestMigration011OnLedgerDB(t *testing.T) {
	ctx, db := iapSchemaDB(t, "m011")
	if _, err := db.Exec(ctx, "CREATE TABLE users (id BIGSERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now())"); err != nil {
		t.Fatal(err)
	}
	files, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 11 || files[10] != "011_ledger_fees.sql" {
		t.Fatalf("마이그레이션 파일: %v", files)
	}
	users, err := buildUsers(applyOptions(nil).users)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, "CREATE TABLE iapkit_schema_history (version integer PRIMARY KEY, name text NOT NULL, installed_at timestamptz NOT NULL DEFAULT now())"); err != nil {
		t.Fatal(err)
	}
	for i, name := range files[:10] { // v0.8.0까지
		data, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(ctx, renderMigration(string(data), users)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err = db.Exec(ctx, "INSERT INTO iapkit_schema_history(version, name) VALUES ($1,$2)", i+1, name); err != nil {
			t.Fatal(err)
		}
	}
	// v0.8.0 상태: 분개(구매, 옛 수수료 설정의 수수료, 환불), 닫힌 달과 마감 스냅샷
	// 채우기는 지금 코드로 하므로 그 코드가 읽는 칸(023)을 잠깐 더했다가 뺀다. 칸은 아래 Migrate가 023에서 다시 더한다
	if _, err = db.Exec(ctx, "ALTER TABLE iap_purchases ADD COLUMN refund_milli_percent INT; ALTER TABLE iap_withdrawn_purchases ADD COLUMN refund_milli_percent INT"); err != nil {
		t.Fatal(err)
	}
	k := iapTestKit(db, WithAccounting(Accounting{Timezone: "Asia/Seoul", VATRates: map[string]int{"KR": 1000}, FeeRate: func(FeeInput) int { return 3000 }, FeeOnNet: true}))
	k.ledgerClock = func() time.Time { return kst("2031-06-15 12:00") }
	user := iapTestUser(t, ctx, db)
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: "m-p1", country: "KR", price: 11_000_000, at: "2031-03-05T00:00:00Z"})
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: "m-p2", country: "KR", price: 11_000_000, at: "2031-03-06T00:00:00Z", revoked: "2031-04-02T00:00:00Z"})
	if _, err = k.iapLedgerFill(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = k.iapClosePeriod(ctx, time.Date(2031, 3, 1, 0, 0, 0, 0, time.UTC), "closer", ""); err != nil {
		t.Fatal(err)
	}
	var before, journals int
	var sum int64
	if err = db.QueryRow(ctx, `SELECT count(*), coalesce(sum(debit_milli - credit_milli), 0)::bigint FROM iap_journal_lines`).Scan(&before, &sum); err != nil || before == 0 || sum != 0 {
		t.Fatalf("v0.8.0 상태: %d줄 합 %d %v", before, sum, err)
	}
	if _, err = db.Exec(ctx, "ALTER TABLE iap_purchases DROP COLUMN refund_milli_percent; ALTER TABLE iap_withdrawn_purchases DROP COLUMN refund_milli_percent"); err != nil {
		t.Fatal(err)
	}
	// 011 적용(Migrate는 적용한 것은 건너뛴다)
	if err = Migrate(ctx, db, WithModules(AllModules...)); err != nil {
		t.Fatalf("011 적용: %v", err)
	}
	var version int
	if err = db.QueryRow(ctx, `SELECT max(version) FROM iapkit_schema_history`).Scan(&version); err != nil || version < 11 {
		t.Fatalf("적용 기록: %d %v", version, err)
	}
	var after int
	if err = db.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM iap_journal) FROM iap_journal_lines`).Scan(&after, &journals); err != nil || after != before {
		t.Fatalf("기존 줄 %d → %d %v", before, after, err)
	}
	var snap bool
	if err = db.QueryRow(ctx, `SELECT state = 'closed' AND snapshot IS NOT NULL AND purge_hold_until IS NULL FROM iap_periods WHERE period = '2031-03-01'`).Scan(&snap); err != nil || !snap {
		t.Fatalf("닫힌 달: %v %v", snap, err)
	}
	// 닫힌 달 잠금과 수정 금지는 그대로
	_, err = db.Exec(ctx, `INSERT INTO iap_journal(event_key, kind, currency, occurred_at, period, basis) VALUES ('m-direct', 'adjustment', 'KRW', '2031-03-02', '2031-03-01', 'estimated')`)
	if err == nil || !strings.Contains(err.Error(), "is not open") {
		t.Fatalf("닫힌 달에 들어감: %v", err)
	}
	var pe *pgconn.PgError
	if _, err = db.Exec(ctx, `UPDATE iap_journal_lines SET debit_milli = debit_milli WHERE id = (SELECT min(id) FROM iap_journal_lines)`); !errors.As(err, &pe) || pe.Code != "42501" {
		t.Fatalf("수정 금지: %v", err)
	}
	// 새 계정과 새 수수료 설정으로 이어서 적는다
	k2 := iapTestKit(db, WithAccounting(Accounting{Timezone: "Asia/Seoul", VATRates: map[string]int{"KR": 1000},
		Fees: map[string]StoreFee{"apple": {RateBP: 3000, OnNet: true, VATOnFeeBP: 1000}}}))
	k2.ledgerClock = k.ledgerClock
	ledgerInsert(t, ctx, db, user, ledgerRow{txn: "m-p3", country: "KR", price: 11_000_000, at: "2031-04-05T00:00:00Z"})
	if _, err = k2.iapLedgerFill(ctx); err != nil {
		t.Fatal(err)
	}
	if j, ok := ledgerGet(t, ctx, db, "fee:apple:m-p3"); !ok || j.lines["input_vat"] != 300_000 {
		t.Fatalf("011 뒤 수수료 분개: %+v %v", j, ok)
	}
	// 옛 수수료 분개(011 전)는 그대로고, 그 환불도 그대로다
	if j, ok := ledgerGet(t, ctx, db, "fee:apple:m-p1"); !ok || !sameLines(j.lines, map[string]int64{"store_fee": 3_000_000, "store_receivable": -3_000_000}) {
		t.Fatalf("옛 수수료 분개: %+v", j)
	}
	// 기간 보류 칸과 함수
	e := &ledgerEnv{t: t, ctx: ctx, db: db, k: k2}
	ledgerPurgeGuards(t, ctx, e)
	if _, err = db.Exec(ctx, `UPDATE iap_periods SET purge_hold_until = '2099-12-31' WHERE period = '2031-03-01'`); err != nil {
		t.Fatalf("보류 칸: %v", err)
	}
	// 두 번 불러도 같다
	if err = Migrate(ctx, db, WithModules(AllModules...)); err != nil {
		t.Fatal(err)
	}
}
