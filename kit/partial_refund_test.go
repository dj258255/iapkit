package iapkit

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 애플 부분 환불(#171, 마이그레이션 023): 장부는 비율만큼만 되돌리고, 한 번 사는 상품은 남은 비율의 수량(내림)만 인정한다.

// 줄의 합은 늘 0이고, 받을 돈은 늘지 않고, 구독이면 선수수익이 남지 않는다. 상한 가격에서도 넘치지 않는다
func TestPartialRefundLinesProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(171))
	for i := 0; i < 20000; i++ {
		cur := []string{"KRW", "USD", "BHD"}[rng.Intn(3)]
		unit := iapCurrencyUnit(cur)
		price := (1 + rng.Int63n(1_000_000_000_000_000/unit)) * unit
		if rng.Intn(2) == 0 {
			price = (1 + rng.Int63n(50_000)) * unit
		}
		part := func(of int64) int64 { return rng.Int63n(of/unit+1) * unit }
		vat := part(price / 10)
		revenue := part(price - vat)
		fee := part((price - vat) / 3)
		bal := map[string]int64{"store_receivable": price - fee, "store_fee": fee, "vat_payable": -vat, "revenue": -revenue, "deferred_revenue": -(price - vat - revenue)}
		percent, closing := 1+rng.Intn(99_999), rng.Intn(2) == 0
		after, sum := map[string]int64{}, int64(0)
		for a, b := range bal {
			after[a] = b
		}
		for _, l := range partialRefundLines(bal, percent, cur, closing) {
			if l.Debit < 0 || l.Credit < 0 || (l.Debit == 0) == (l.Credit == 0) || (l.Debit+l.Credit)%unit != 0 {
				t.Fatalf("줄 모양: %+v (%v %d %s)", l, bal, percent, cur)
			}
			sum += l.Debit - l.Credit
			after[l.Account] += l.Debit - l.Credit
		}
		if sum != 0 {
			t.Fatalf("합 %d: %v %d %s", sum, bal, percent, cur)
		}
		if closing && after["deferred_revenue"] != 0 {
			t.Fatalf("구독인데 선수수익 %d이 남음", after["deferred_revenue"])
		}
		// 남은 순매출은 (100% − 비율)이다. 계정 둘을 따로 반올림하므로 최소 단위 하나까지 어긋난다
		net := after["revenue"] + after["refunds"] + after["deferred_revenue"]
		want := -(price - vat - iapRefundPart(price-vat, percent, cur))
		if d := net - want; d > 2*unit || d < -2*unit {
			t.Fatalf("남은 매출 %d, 기대 %d (%v %d %s)", net, want, bal, percent, cur)
		}
	}
}

func (e *ledgerEnv) partial(txn, at string, percent int) {
	e.t.Helper()
	if _, _, err := e.k.iapApplyPurchaseState(e.ctx, iap.RouteApple, txn, iap.StateRevoked, kst(at), percent); err != nil {
		e.t.Fatal(err)
	}
}

func TestLedgerPartialRefund(t *testing.T) {
	e := newLedgerEnv(t, "2031-02-20 10:00")
	e.plan("ledger.monthly", "month")
	e.k.ledger.setFeeRate(func(FeeInput) int { return 3000 })
	e.buy(lb{txn: "s", at: "2031-01-10 10:00"})
	e.sub("s", "ledger.monthly", "2031-02-10 10:00", "", "s")
	e.buy(lb{txn: "p", kind: "product", at: "2031-01-10 10:00"})
	e.fill() // 구독: 1월 7096원 인식, 2904원 남음(2월 9일치는 2월이 끝나야 인식)
	want := func(key string, lines map[string]int64) ledgerJournal {
		t.Helper()
		j, ok := ledgerGet(t, e.ctx, e.db, key)
		if !ok || !sameLines(j.lines, lines) || j.debit != j.credit {
			t.Fatalf("%s: %+v %v, 기대 %v", key, j, ok, lines)
		}
		return j
	}

	// 구독 40% 환불: 인식한 매출과 선수수익을 같은 비율로 되돌리고, 돌려주지 않은 선수수익 1742원은 매출이 된다
	e.partial("s", "2031-02-05 09:00", 40_000)
	e.partial("p", "2031-02-05 09:00", 40_000)
	e.fill()
	first := want("refund:apple:s:1", map[string]int64{"refunds": 2_838_000, "deferred_revenue": 2_904_000, "revenue": -1_742_000,
		"vat_payable": 400_000, "store_fee": -1_320_000, "store_receivable": -3_080_000})
	want("refund:apple:p:1", map[string]int64{"refunds": 4_000_000, "vat_payable": 400_000, "store_fee": -1_320_000, "store_receivable": -3_080_000})
	for a, v := range map[string]int64{"deferred_revenue": 0, "store_receivable": 4_620_000, "vat_payable": -600_000} {
		if b := e.balance("s", a); b != v {
			t.Fatalf("부분 환불 뒤 %s 잔액 %d, 기대 %d", a, b, v)
		}
	}
	// 다시 돌려도, 2월이 끝나도 더 적히지 않는다
	e.now = kst("2031-03-05 10:00")
	e.fill()
	if n := ledgerCount(t, e.ctx, e.db, "%:s%"); n != 4 { // 구매, 수수료, 1월 인식, 환불
		t.Fatalf("구독 분개 %d개", n)
	}

	// 비율이 바뀌면(나머지도 환불) 앞 환불을 되돌리고 같은 바퀴에 전액으로 다시 적는다
	e.partial("s", "2031-03-02 09:00", 0)
	if b, err := e.k.iapCloseCheck(e.ctx, e.db, mustLedgerConfig(t, e.k), ledgerMonth("2031-03")); err != nil || b.Reversals != 1 {
		t.Fatalf("되돌릴 환불이 마감 확인에 안 보임: %+v %v", b, err)
	}
	e.fill()
	want(fmt.Sprintf("reversal:%d", first.id), map[string]int64{"refunds": -2_838_000, "deferred_revenue": -2_904_000, "revenue": 1_742_000,
		"vat_payable": -400_000, "store_fee": 1_320_000, "store_receivable": 3_080_000})
	if _, ok := ledgerGet(t, e.ctx, e.db, "refund:apple:s:2"); !ok {
		t.Fatal("전액 환불 분개가 같은 바퀴에 없음")
	}
	for _, a := range []string{"deferred_revenue", "store_receivable", "vat_payable", "store_fee"} {
		if b := e.balance("s", a); b != 0 {
			t.Fatalf("전액 환불 뒤 %s 잔액 %d", a, b)
		}
	}
	if r, f := e.balance("s", "revenue"), e.balance("s", "refunds"); r+f != 0 {
		t.Fatalf("전액 환불 뒤 매출 %d + 환불 %d", r, f)
	}
	if b, err := e.k.iapCloseCheck(e.ctx, e.db, mustLedgerConfig(t, e.k), ledgerMonth("2031-02")); err != nil || b != (iapCloseBlockers{}) {
		t.Fatalf("마감할 수 없음: %+v %v", b, err)
	}

	// 환불이 되돌려지면 비율도 비고 장부가 산 때로 돌아간다
	if _, _, err := e.k.iapApplyPurchaseState(e.ctx, iap.RouteApple, "p", iap.StatePaid, time.Time{}, 0); err != nil {
		t.Fatal(err)
	}
	e.fill()
	var left bool
	if err := e.db.QueryRow(e.ctx, "SELECT refund_milli_percent IS NOT NULL FROM iap_purchases WHERE transaction_id='p'").Scan(&left); err != nil || left {
		t.Fatalf("되돌린 거래에 비율이 남음: %v %v", left, err)
	}
	if b := e.balance("p", "store_receivable"); b != 7_700_000 {
		t.Fatalf("되돌림 뒤 받을 돈 %d", b)
	}
}

func mustLedgerConfig(t *testing.T, k *Kit) *iapLedgerConfig {
	t.Helper()
	cfg, err := k.ledgerConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// 정산 보고서 대사: 원장 금액에서 환불한 비율만 뺀다
func TestReconApplePartialRefund(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{txn: "pr-1", product: "plus.monthly", at: "2031-04-05 10:00"})
	e.buy(lb{txn: "pr-2", product: "plus.monthly", at: "2031-04-06 10:00"})
	e.partial("pr-2", "2031-04-20 10:00", 40_000)
	head := "Start Date\tEnd Date\tVendor Identifier\tQuantity\tPartner Share\tExtended Partner Share\tPartner Share Currency\tSale or Return\tCountry Of Sale\tCustomer Price\tCustomer Currency"
	file := strings.Join([]string{head,
		"04/01/2031\t04/30/2031\tplus.monthly\t2\t7700.00\t15400.00\tKRW\tS\tKR\t11000.00\tKRW",
		"04/01/2031\t04/30/2031\tplus.monthly\t-1\t3080.00\t-3080.00\tKRW\tR\tKR\t-4400.00\tKRW", ""}, "\n")
	code, out, raw := e.upload(reconAppleFinancial, "2031-04", "kr.txt", []byte(file))
	if code != 201 {
		t.Fatalf("올리기: %d %s", code, raw)
	}
	it := e.reconItems(out["report"].(map[string]any)["id"].(float64))["plus.monthly|KR|KRW"]
	if it == nil || it["status"] != "matched" || it["ledgerAmountMilli"].(float64) != 17_600_000 {
		t.Fatalf("부분 환불 묶음: %v", it)
	}
}

// 수량: 알림 → 남은 수량, 고지, 내역, 이벤트, 비율 변경, 되돌림
func TestIAPPartialRefundUnits(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	account := e.oneTimeToken(token, 2026)
	three := e.oneTimeProduct(3)
	buy := func(product string) (string, iap.Purchase) {
		txn := iapTestID(t, "atxn"+product[len(product)-2:])
		p := e.oneTimePurchase(txn, account)
		p.Route, p.TransactionID, p.ProductID, p.Acknowledged = iap.RouteApple, txn, product, true
		e.apple.Purchases[txn] = p
		if code, body := e.submitYear(token, "apple", product, txn, 2026); code != 200 {
			t.Fatalf("제출 %d %v", code, body)
		}
		return txn, p
	}
	refund := func(name, txn string, p iap.Purchase, state iap.State, percent int) {
		p.State, p.RefundMilliPercent = state, percent
		e.apple.Purchases[txn] = p
		e.notify("apple", iap.Notice{ID: iapTestID(t, name), Type: "REFUND", Target: &iap.Ref{Kind: iap.KindProduct, ID: txn}}, "")
		e.sweep()
	}
	txn, p := buy(three)
	if n := unitsIn(e.me(token), 2026); n != 3 {
		t.Fatalf("산 수량 %v", n)
	}
	// 3칸의 40% 환불: 1.8칸이 남으니 1칸만 인정한다. 잠긴 수량은 2칸
	refund("r1", txn, p, iap.StateRevoked, 40_000)
	if n := unitsIn(e.me(token), 2026); n != 1 {
		t.Fatalf("40%% 환불 뒤 %v칸", n)
	}
	h := e.purchases(token)[0]
	if h["state"] != "revoked" || h["units"] != float64(3) || h["unitsKept"] != float64(1) || h["refundMilliPercent"] != float64(40_000) {
		t.Fatalf("내역: %v", h)
	}
	var note map[string]any
	for _, n := range e.notices(token) {
		if n["kind"] == "product_refunded" {
			note = n["params"].(map[string]any)
		}
	}
	if note["units"] != float64(2) || note["refundMilliPercent"] != float64(40_000) {
		t.Fatalf("환불 고지: %v", note)
	}
	e.wantReasons(user, "부분 환불", "purchase", "refund")
	// 같은 알림이 또 와도 그대로다
	refund("r1-again", txn, p, iap.StateRevoked, 40_000)
	e.wantReasons(user, "같은 비율", "purchase", "refund")
	// 나머지도 환불되면 0칸. 고지는 한 번이고 이벤트는 나간다
	refund("r2", txn, p, iap.StateRevoked, 0)
	if n := unitsIn(e.me(token), 2026); n != 0 {
		t.Fatalf("전액 환불 뒤 %v칸", n)
	}
	if by, ok := e.me(token)["unitsByTarget"].(map[string]any); ok && len(by) != 0 {
		t.Fatalf("산 것이 없는 대상이 나옴: %v", by)
	}
	if evs := e.reasonsOf(user); len(evs) != 4 || evs[3] != "refund" {
		t.Fatalf("비율이 바뀐 이벤트: %v", evs)
	}
	count := 0
	for _, k := range e.noticeKinds(token) {
		if k == "product_refunded" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("환불 고지 %d건", count)
	}
	// 환불이 번복되면 3칸이 돌아온다
	refund("r3", txn, p, iap.StatePaid, 0)
	if n := unitsIn(e.me(token), 2026); n != 3 {
		t.Fatalf("번복 뒤 %v칸", n)
	}
	// 탈퇴 보관 줄에도 비율이 남고, 비율이 바뀌면 고친다
	if _, err := e.db.Exec(e.ctx, `WITH m AS (DELETE FROM iap_purchases WHERE transaction_id=$1 RETURNING `+iapArchivePurchaseCols+`)
		INSERT INTO iap_withdrawn_purchases (`+iapArchivePurchaseCols+`) SELECT `+iapArchivePurchaseCols+` FROM m`, txn); err != nil {
		t.Fatal(err)
	}
	for _, percent := range []int{40_000, 70_000, 0} {
		refund(fmt.Sprint("w", percent), txn, p, iap.StateRevoked, percent)
		var got int
		if err := e.db.QueryRow(e.ctx, "SELECT coalesce(refund_milli_percent, 0) FROM iap_withdrawn_purchases WHERE transaction_id=$1 AND state='revoked'", txn).Scan(&got); err != nil || got != percent {
			t.Fatalf("보관 줄의 비율 %d, 기대 %d %v", got, percent, err)
		}
	}
	// 1칸짜리는 나눌 수 없어 일부만 환불돼도 잠긴다
	one := e.oneTimeProduct(1)
	txn1, p1 := buy(one)
	refund("one", txn1, p1, iap.StateRevoked, 10_000)
	if n := unitsIn(e.me(token), 2026); n != 0 {
		t.Fatalf("1칸의 부분 환불 뒤 %v칸", n)
	}
}

// 023 전에 전액으로 적힌 부분 환불은 운영자가 "다시 확인"하면 고쳐진다. 구독의 지난 회차도 같다
func TestAdminResyncPartialRefund(t *testing.T) {
	e := newIAPEnv(t)
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	token, _ := e.user()
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	p := e.subscription(orig, txn, e.accountToken(token), time.Now().Add(time.Hour))
	e.apple.Purchases[txn] = p
	if code, body := e.submit(token, "apple", e.plus, txn, false); code != 200 {
		t.Fatalf("제출 %d %v", code, body)
	}
	if ok, err := iapRevokePurchase(e.ctx, e.db, iap.RouteApple, txn, time.Now().UTC(), 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.State, p.RefundMilliPercent = iap.StateRevoked, 25_000
	e.apple.Purchases[txn] = p
	e.apple.Purchases[orig] = p
	var id int64
	if err := e.db.QueryRow(e.ctx, "SELECT id FROM iap_purchases WHERE transaction_id=$1", txn).Scan(&id); err != nil {
		t.Fatal(err)
	}
	code, out, raw := e.admin("POST", fmt.Sprintf("/admin/iap/purchases/%d/resync", id), "test-admin-token")
	if code != 200 || out["purchase"].(map[string]any)["refund_milli_percent"] != float64(25_000) {
		t.Fatalf("다시 확인 %d %s", code, raw)
	}
}
