package iapkit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func ledgerMonth(s string) time.Time {
	t, err := time.Parse("2006-01", s)
	if err != nil {
		panic(err)
	}
	return t
}

// snapshotOf는 달 줄에 남은 마감 시산표다.
func (e *ledgerEnv) snapshotOf(period string) iapTrialBalance {
	e.t.Helper()
	var raw []byte
	if err := e.db.QueryRow(e.ctx, `SELECT snapshot FROM iap_periods WHERE period=$1`, ledgerMonth(period)).Scan(&raw); err != nil {
		e.t.Fatal(err)
	}
	var tb iapTrialBalance
	if err := json.Unmarshal(raw, &tb); err != nil {
		e.t.Fatal(err)
	}
	return tb
}

func (e *ledgerEnv) trialBalance(period string) iapTrialBalance {
	e.t.Helper()
	tb, err := iapTrialBalanceOf(e.ctx, e.db, ledgerMonth(period))
	if err != nil {
		e.t.Fatal(err)
	}
	return tb
}

func sameTB(a, b iapTrialBalance) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// adjust는 그 시각에 조정 분개 하나를 넣는다(닫힌 달이면 다음 열린 달로).
func (e *ledgerEnv) adjust(key string, at time.Time, amount int64) (int64, error) {
	var id int64
	_, err := e.k.iapLedgerTx(e.ctx, "test", key, func(tx pgx.Tx) (bool, error) {
		var posted bool
		var err error
		id, posted, err = e.k.iapInsertJournal(e.ctx, tx, iapJournalEntry{Key: key, Kind: "adjustment", Currency: "KRW", OccurredAt: at,
			Lines: []iapJournalLine{{Account: "adjustment", Debit: amount}, {Account: "revenue", Credit: amount}}})
		return posted, err
	})
	return id, err
}

// 시산 검사: 통화마다 차변 합 = 대변 합, 끝 잔액 = 시작 잔액 + 증감, 다음 달 시작 잔액 = 이번 달 끝 잔액
func TestLedgerTrialBalance(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.k.ledger.fee = func(FeeInput) int { return 3000 }
	e.plan("ledger.monthly", "month")
	e.buy(lb{txn: "s-1", at: "2031-03-10 10:00"})
	e.sub("s-1", "ledger.monthly", "2031-04-10 10:00", "", "s-1")
	e.buy(lb{txn: "p-1", kind: "product", product: "ledger.item", at: "2031-04-02 10:00", revoked: "2031-05-03 10:00"})
	e.buy(lb{txn: "u-1", kind: "product", product: "ledger.item", country: "US", currency: "USD", price: 2_990, at: "2031-04-20 10:00"})
	e.fill()
	months := []string{"2031-03", "2031-04", "2031-05", "2031-06"}
	prevClosing := map[string]int64{}
	for _, m := range months {
		tb := e.trialBalance(m)
		if !tb.Balanced {
			t.Fatalf("%s 시산표가 맞지 않음: %+v", m, tb)
		}
		for _, r := range tb.Rows {
			k := r.Currency + "/" + r.Account
			if r.Closing != r.Opening+r.Debit-r.Credit {
				t.Fatalf("%s %s: 끝 잔액 %d ≠ 시작 %d + 차변 %d − 대변 %d", m, k, r.Closing, r.Opening, r.Debit, r.Credit)
			}
			if r.Opening != prevClosing[k] {
				t.Fatalf("%s %s: 시작 잔액 %d, 앞 달 끝 잔액 %d", m, k, r.Opening, prevClosing[k])
			}
			prevClosing[k] = r.Closing
		}
		for _, tot := range tb.Totals {
			if tot.Debit != tot.Credit || tot.Closing != 0 {
				t.Fatalf("%s %s 합계: %+v", m, tot.Currency, tot)
			}
		}
	}
	// 4월 끝: 구독 선수수익은 3월 22일분 인식 뒤 남은 9일분(10000 × 9/31 = 2903.2원 → 인식 7096원, 남은 2904원)이 4월에 인식돼 0
	apr := e.trialBalance("2031-04")
	for _, r := range apr.Rows {
		if r.Currency == "KRW" && r.Account == "deferred_revenue" && r.Closing != 0 {
			t.Fatalf("4월 끝 선수수익 %d", r.Closing)
		}
	}
	code, out, _ := e.do("GET", "/admin/iap/ledger/trial-balance?period=2031-04", "", nil)
	if code != 200 || out["balanced"] != true || len(out["rows"].([]any)) == 0 {
		t.Fatalf("시산표 경로: %d %v", code, out)
	}
	if code, _, _ = e.do("GET", "/admin/iap/ledger/trial-balance?period=2031-4", "", nil); code != 400 {
		t.Fatalf("틀린 달: %d", code)
	}
}

// 마감 규칙: 끝난 달만, 앞 달이 닫혀야, 빠진 분개가 없어야. 다시 열기는 사유가 필요하고 뒤 달도 함께 열린다. 검토는 마감한 사람과 다른 사람
func TestLedgerCloseRules(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.buy(lb{txn: "a-1", kind: "product", product: "ledger.item", at: "2031-04-02 10:00"})
	e.buy(lb{txn: "m-1", kind: "product", product: "ledger.item", at: "2031-05-02 10:00"})
	e.fill()
	post := func(path, name string, body any) (int, map[string]any) {
		t.Helper()
		code, out, _ := e.do("POST", path, name, body)
		return code, out
	}
	errCode := func(out map[string]any) string {
		m, _ := out["error"].(map[string]any)
		s, _ := m["code"].(string)
		return s
	}
	// 진행 중인 달
	if code, out := post("/admin/iap/ledger/periods/2031-06/close", "ops-a", nil); code != 409 || errCode(out) != "ledger_period_not_ended" {
		t.Fatalf("진행 중인 달 마감: %d %v", code, out)
	}
	// 앞 달(4월)이 열려 있다
	if code, out := post("/admin/iap/ledger/periods/2031-05/close", "ops-a", nil); code != 409 || errCode(out) != "ledger_previous_open" {
		t.Fatalf("앞 달이 열린 채 마감: %d %v", code, out)
	}
	// 빠진 분개: 이 거래의 분개만 DB가 거부하게 해 채우기가 실패하게 한다
	e.buy(lb{txn: "boom-1", kind: "product", product: "ledger.item", at: "2031-04-20 10:00"})
	for _, tc := range []struct {
		period  string
		missing float64
	}{
		{"2031-03", 0},
		{"2031-04", 1},
	} {
		code, out, _ := e.do("GET", "/admin/iap/ledger/periods/"+tc.period+"/check", "", nil)
		missing, _ := out["missing"].(map[string]any)
		if code != 200 || out["period"] != tc.period || missing["purchases"] != tc.missing {
			t.Fatalf("%s 마감 전 점검: %d %v", tc.period, code, out)
		}
	}
	if code, out, _ := e.do("GET", "/admin/iap/ledger/periods/2031-06/check", "", nil); code != 409 || errCode(out) != "ledger_period_not_ended" {
		t.Fatalf("진행 중인 달 마감 전 점검: %d %v", code, out)
	}
	if code, _, _ := e.do("GET", "/admin/iap/ledger/periods/2031-13/check", "", nil); code != 400 {
		t.Fatalf("잘못된 마감 전 점검 월: %d", code)
	}
	if _, err := e.db.Exec(e.ctx, `CREATE FUNCTION ledger_test_boom() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.transaction_id = 'boom-1' THEN RAISE EXCEPTION 'boom'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER ledger_test_boom BEFORE INSERT ON iap_journal FOR EACH ROW EXECUTE FUNCTION ledger_test_boom();`); err != nil {
		t.Fatal(err)
	}
	code, out := post("/admin/iap/ledger/periods/2031-04/close", "ops-a", nil)
	missing, _ := out["missing"].(map[string]any)
	if code != 409 || errCode(out) != "ledger_not_ready" || missing["purchases"] != float64(1) {
		t.Fatalf("빠진 분개가 있는데 마감: %d %v", code, out)
	}
	var state string
	if err := e.db.QueryRow(e.ctx, `SELECT state FROM iap_periods WHERE period='2031-04-01'`).Scan(&state); err != nil || state != "open" {
		t.Fatalf("거절된 마감 뒤 4월: %s %v", state, err)
	}
	if _, err := e.db.Exec(e.ctx, `DROP TRIGGER ledger_test_boom ON iap_journal`); err != nil {
		t.Fatal(err)
	}
	// 마감(채우기를 먼저 돌려 빠진 것을 적는다), 시산표 스냅샷
	code, out = post("/admin/iap/ledger/periods/2031-04/close", "ops-a", map[string]any{"reason": "4월 마감"})
	if code != 200 || out["state"] != "closed" || out["closedBy"] != "ops-a" {
		t.Fatalf("4월 마감: %d %v", code, out)
	}
	snap := e.snapshotOf("2031-04")
	if !sameTB(snap, e.trialBalance("2031-04")) || snap.Journals != 2 {
		t.Fatalf("스냅샷: %+v", snap)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/close", "ops-a", nil); code != 409 || errCode(out) != "ledger_period_closed" {
		t.Fatalf("두 번 마감: %d %v", code, out)
	}
	code, out, _ = e.do("GET", "/admin/iap/ledger/trial-balance?period=2031-04&snapshot=1", "", nil)
	if code != 200 || out["period"] != "2031-04" {
		t.Fatalf("스냅샷 경로: %d %v", code, out)
	}
	if code, _, _ = e.do("GET", "/admin/iap/ledger/trial-balance?period=2031-05&snapshot=1", "", nil); code != 404 {
		t.Fatalf("열린 달의 스냅샷: %d", code)
	}
	// 닫힌 달에는 조정 분개가 들어가지 않는다
	code, out = post("/admin/iap/ledger/adjustments", "ops-a", map[string]any{"period": "2031-04", "currency": "KRW", "reason": "늦은 조정",
		"lines": []map[string]any{{"account": "adjustment", "debitMilli": 1000}, {"account": "revenue", "creditMilli": 1000}}})
	if code != 409 || errCode(out) != "ledger_period_closed" {
		t.Fatalf("닫힌 달 조정: %d %v", code, out)
	}
	// 검토: 마감한 사람은 못 하고, 다른 사람은 한 번
	if code, out = post("/admin/iap/ledger/periods/2031-04/review", "ops-a", nil); code != 409 || errCode(out) != "ledger_same_reviewer" {
		t.Fatalf("같은 사람 검토: %d %v", code, out)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/review", "ops-b", map[string]any{"reason": "원본과 맞춰 봄"}); code != 200 || out["reviewedBy"] != "ops-b" {
		t.Fatalf("검토: %d %v", code, out)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/review", "ops-c", nil); code != 409 || errCode(out) != "ledger_already_reviewed" {
		t.Fatalf("두 번 검토: %d %v", code, out)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-05/review", "ops-b", nil); code != 409 || errCode(out) != "ledger_period_open" {
		t.Fatalf("열린 달 검토: %d %v", code, out)
	}
	// 5월 마감 뒤 4월을 다시 열면 5월도 열린다. 사유가 없으면 거절
	if code, out = post("/admin/iap/ledger/periods/2031-05/close", "ops-b", nil); code != 200 {
		t.Fatalf("5월 마감: %d %v", code, out)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/reopen", "ops-a", map[string]any{"reason": "  "}); code != 400 || errCode(out) != "ledger_reason_required" {
		t.Fatalf("사유 없는 다시 열기: %d %v", code, out)
	}
	code, out = post("/admin/iap/ledger/periods/2031-04/reopen", "ops-a", map[string]any{"reason": "정산 보고서 차이 반영"})
	if code != 200 || fmt.Sprint(out["reopened"]) != "[2031-04 2031-05]" {
		t.Fatalf("다시 열기: %d %v", code, out)
	}
	var snapNull, reviewNull bool
	if err := e.db.QueryRow(e.ctx, `SELECT snapshot IS NULL, reviewed_at IS NULL FROM iap_periods WHERE period='2031-04-01'`).Scan(&snapNull, &reviewNull); err != nil || !snapNull || !reviewNull {
		t.Fatalf("다시 연 달의 스냅샷·검토가 남음: %v %v %v", snapNull, reviewNull, err)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/reopen", "ops-a", map[string]any{"reason": "again"}); code != 409 || errCode(out) != "ledger_period_open" {
		t.Fatalf("열린 달 다시 열기: %d %v", code, out)
	}
	// 기록: 마감·검토·다시 열기가 모두 남고, 마감 기록에는 스냅샷이 있다(다시 연 뒤에도 앞 마감의 숫자가 남는다)
	rows, err := e.db.Query(e.ctx, `SELECT to_char(period, 'YYYY-MM'), action, actor, coalesce(reason, ''), snapshot IS NOT NULL FROM iap_period_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var p, a, who, why string
		var hasSnap bool
		if err = rows.Scan(&p, &a, &who, &why, &hasSnap); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %s %s %s %v", p, a, who, why, hasSnap))
	}
	rows.Close()
	want := []string{
		"2031-04 close ops-a 4월 마감 true",
		"2031-04 review ops-b 원본과 맞춰 봄 false",
		"2031-05 close ops-b  true",
		"2031-04 reopen ops-a 정산 보고서 차이 반영 false",
		"2031-05 reopen ops-a 정산 보고서 차이 반영 false",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("마감 기록:\n%v\n기대\n%v", got, want)
	}
	// 기록은 고칠 수 없다
	if _, err = e.db.Exec(e.ctx, `UPDATE iap_period_log SET actor='x'`); err == nil {
		t.Fatal("마감 기록이 고쳐짐")
	}
	// 달 목록
	code, out, _ = e.do("GET", "/admin/iap/ledger/periods", "", nil)
	items, _ := out["items"].([]any)
	if code != 200 || len(items) < 2 || out["firstOpen"] != "2031-04" || out["current"] != "2031-06" || len(out["log"].([]any)) != 5 {
		t.Fatalf("달 목록: %d %v", code, out)
	}
	// 이름을 주지 않는 앱: 모두 admin으로 남고 검토의 다른 사람 조건은 보지 않는다
	e.k.AdminName = nil
	if code, out = post("/admin/iap/ledger/periods/2031-04/close", "", nil); code != 200 || out["closedBy"] != "admin" {
		t.Fatalf("이름 없는 마감: %d %v", code, out)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/review", "", nil); code != 200 || out["reviewedBy"] != "admin" || out["separationChecked"] != false {
		t.Fatalf("이름 없는 검토: %d %v", code, out)
	}
	// 앱이 실제 이름으로 예약된 "admin"을 주면 이름이 없는 것과 같다(named=false, separationChecked=false).
	// 앞에는 이름 검사가 "admin"을 건너뛰어 같은 사람이 마감·검토할 수 있었다(reviewNotes)
	e.k.AdminName = func(r *http.Request) string { return r.Header.Get("X-Admin-Name") }
	if code, _ = post("/admin/iap/ledger/periods/2031-04/reopen", "ops-a", map[string]any{"reason": "검토 이름 시험"}); code != 200 {
		t.Fatalf("다시 열기: %d", code)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/close", "Admin", nil); code != 200 || out["closedBy"] != "admin" {
		t.Fatalf("예약된 이름으로 마감: %d %v", code, out)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/review", "admin", nil); code != 200 || out["separationChecked"] != false {
		t.Fatalf("예약된 이름으로 검토: %d %v", code, out)
	}
	if name, named := e.k.adminName(httptest.NewRequest("GET", "/", nil)); name != "admin" || named {
		t.Fatalf("빈 이름: %q %v", name, named)
	}
	// 이름이 있으면 같은 사람은 거절, 다른 사람은 separationChecked=true
	if code, _ = post("/admin/iap/ledger/periods/2031-04/reopen", "ops-a", map[string]any{"reason": "검토 이름 시험 2"}); code != 200 {
		t.Fatalf("다시 열기: %d", code)
	}
	if code, _ = post("/admin/iap/ledger/periods/2031-04/close", "ops-a", nil); code != 200 {
		t.Fatalf("마감: %d", code)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/review", "ops-a", nil); code != 409 || errCode(out) != "ledger_same_reviewer" {
		t.Fatalf("같은 사람 검토: %d %v", code, out)
	}
	if code, out = post("/admin/iap/ledger/periods/2031-04/review", "ops-b", nil); code != 200 || out["separationChecked"] != true {
		t.Fatalf("다른 사람 검토: %d %v", code, out)
	}
	// 토큰이 없으면 없는 경로
	for _, p := range []string{"/admin/iap/ledger/periods/2031-05/close", "/admin/iap/ledger/adjustments"} {
		t.Setenv("ADMIN_TOKEN", "other")
		if code, _ = post(p, "ops-a", nil); code != 404 {
			t.Fatalf("%s 토큰 없이: %d", p, code)
		}
		t.Setenv("ADMIN_TOKEN", "ledger-admin")
	}
}

// 닫는 순간과 분개 넣기가 겹쳐도: 닫힌 달에는 줄이 들어가지 않는다(마감 스냅샷 = 마감 뒤 다시 계산한 시산표),
// 마감 뒤에 들어온 분개는 다음 달에 origin_period와 함께 적힌다
func TestLedgerCloseConcurrent(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	may := kst("2031-05-20 10:00")
	if _, err := e.adjust("seed", may, 1000); err != nil { // 5월 줄을 미리 만든다
		t.Fatal(err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	var inserted atomic.Int64
	errs := make(chan error, 64)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				key := fmt.Sprintf("c-%d-%d", w, i)
				_, err := e.k.iapLedgerTx(e.ctx, "test", key, func(tx pgx.Tx) (bool, error) {
					_, posted, err := e.k.iapInsertJournal(e.ctx, tx, iapJournalEntry{Key: key, Kind: "adjustment", Currency: "KRW", OccurredAt: may,
						Lines: []iapJournalLine{{Account: "adjustment", Debit: 1000}, {Account: "revenue", Credit: 1000}}})
					time.Sleep(2 * time.Millisecond) // 달 줄(FOR SHARE)을 잡은 채 잠깐 머문다
					return posted, err
				})
				if err != nil {
					errs <- err
					return
				}
				inserted.Add(1)
			}
		}()
	}
	time.Sleep(150 * time.Millisecond)
	tb, err := e.k.iapClosePeriod(e.ctx, ledgerMonth("2031-05"), "ops-a", "")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("넣기 실패: %v", err)
	}
	// 마감 뒤 다시 계산해도 5월은 마감 때와 같다
	if now := e.trialBalance("2031-05"); !sameTB(now, tb) || !sameTB(now, e.snapshotOf("2031-05")) {
		t.Fatalf("마감 뒤 5월이 바뀜:\n마감 %+v\n지금 %+v", tb, now)
	}
	var inMay, inJune, total int
	if err = e.db.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE period='2031-05-01' AND origin_period IS NULL),
			count(*) FILTER (WHERE period='2031-06-01' AND origin_period='2031-05-01'), count(*) FROM iap_journal`).Scan(&inMay, &inJune, &total); err != nil {
		t.Fatal(err)
	}
	if inMay != tb.Journals || inJune == 0 || inMay+inJune != total || int64(total) != inserted.Load()+1 {
		t.Fatalf("5월 %d(스냅샷 %d), 6월로 간 것 %d, 전체 %d, 넣은 수 %d", inMay, tb.Journals, inJune, total, inserted.Load()+1)
	}
	t.Logf("마감 전 5월 %d건, 마감 뒤 6월로 %d건", inMay, inJune)
}

// 마감한 달의 숫자는 늦은 환불로 바뀌지 않는다. 환불은 가장 이른 열린 달에 origin_period(환불된 달)와 함께 적히고,
// 환불 분개의 refunds는 그때까지 인식한 금액이다
func TestLedgerLateRefundAfterClose(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.plan("ledger.monthly", "month")
	e.buy(lb{txn: "s-1", at: "2031-03-10 10:00"})
	e.sub("s-1", "ledger.monthly", "2031-04-10 10:00", "", "s-1")
	e.fill()
	if got := e.recog("s-1"); !sameMonths(got, map[string]int64{"2031-03": 7_096_000, "2031-04": 2_904_000}) {
		t.Fatalf("인식: %v", got)
	}
	snaps := map[string]iapTrialBalance{}
	for _, m := range []string{"2031-03", "2031-04", "2031-05"} {
		tb, err := e.k.iapClosePeriod(e.ctx, ledgerMonth(m), "ops-a", "")
		if err != nil {
			t.Fatalf("%s 마감: %v", m, err)
		}
		snaps[m] = tb
	}
	// 4월 5일에 환불됐다는 소식이 6월에 온다
	e.revoke("s-1", "2031-04-05 09:00")
	e.fill()
	refund, ok := ledgerGet(t, e.ctx, e.db, "refund:apple:s-1:1")
	if !ok || refund.period != "2031-06" || refund.origin != "2031-04" {
		t.Fatalf("늦은 환불: %+v %v", refund, ok)
	}
	if !sameLines(refund.lines, map[string]int64{"refunds": 10_000_000, "vat_payable": 1_000_000, "store_receivable": -11_000_000}) {
		t.Fatalf("환불 분개: %v", refund.lines)
	}
	for m, s := range snaps {
		if now := e.trialBalance(m); !sameTB(now, s) {
			t.Fatalf("%s가 늦은 환불로 바뀜", m)
		}
	}
	// 6월 시산표에 환불이 들어 있다
	jun := e.trialBalance("2031-06")
	var refunds int64
	for _, r := range jun.Rows {
		if r.Account == "refunds" {
			refunds = r.Debit
		}
	}
	if refunds != 10_000_000 || !jun.Balanced {
		t.Fatalf("6월 환불 %d %+v", refunds, jun)
	}
	// 닫힌 달 사이에 끝을 늦게 안 인식도 열린 달로 간다: 유예 중이라 끝을 몰랐던 거래가 6월에 풀리면 3·4월분이 6월에 origin_period와 함께
	e.buy(lb{txn: "g-1", product: "ledger.noplan", at: "2031-03-20 10:00"})
	e.sub("g-1", "ledger.noplan", "2031-04-20 10:00", "2031-04-27 10:00", "g-1")
	e.fill()
	if got := e.recog("g-1"); len(got) != 0 {
		t.Fatalf("끝을 모르는데 인식: %v", got)
	}
	e.sub("g-1", "ledger.noplan", "2031-04-20 10:00", "", "g-1")
	e.fill()
	j, ok := ledgerGet(t, e.ctx, e.db, iapRecognitionKey("apple", "g-1", ledgerMonth("2031-03")))
	if !ok || j.period != "2031-06" || j.origin != "2031-03" {
		t.Fatalf("늦은 인식: %+v %v", j, ok)
	}
	for m, s := range snaps {
		if now := e.trialBalance(m); !sameTB(now, s) {
			t.Fatalf("%s가 늦은 인식으로 바뀜", m)
		}
	}
}
