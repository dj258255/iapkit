package iapkit

import (
	"encoding/csv"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// 장부 조회 경로: 분개 목록(조건, 쪽 넘김, 줄), 하나(반대 분개, 같은 거래), 월 요약(총액·순액), 내보내기(CSV, BOM), 조정 분개.
// 응답에 거래 ID와 구매 토큰이 나가지 않는다
func TestLedgerAdminPaths(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	e.k.ledger.fee = func(FeeInput) int { return 3000 }
	e.plan("ledger.monthly", "month")
	secret := "GPA.0000-SECRET-TOKEN-LIKE-0001"
	e.buy(lb{txn: secret, route: "google", kind: "product", product: "ledger.item", at: "2031-04-02 10:00", revoked: "2031-05-03 10:00"})
	e.buy(lb{txn: "sub-secret-1", at: "2031-03-10 10:00"})
	e.sub("sub-secret-1", "ledger.monthly", "2031-04-10 10:00", "", "sub-secret-1")
	e.buy(lb{txn: "usd-secret-1", kind: "product", product: "ledger.item", country: "US", currency: "USD", price: 2_990, at: "2031-04-20 10:00"})
	e.fill()
	noSecret := func(raw string) {
		t.Helper()
		for _, s := range []string{secret, "sub-secret-1", "usd-secret-1", "purchase:", "refund:"} {
			if strings.Contains(raw, s) {
				t.Fatalf("응답에 %q가 들어 있음", s)
			}
		}
	}
	// 목록: 전체, 쪽 넘김
	code, out, raw := e.do("GET", "/admin/iap/ledger/journal?limit=3", "", nil)
	items, _ := out["items"].([]any)
	if code != 200 || len(items) != 3 || out["next"] == nil {
		t.Fatalf("목록: %d %v", code, out)
	}
	noSecret(raw)
	first := items[0].(map[string]any)
	lines, _ := first["lines"].([]any)
	if len(lines) < 2 || first["debitMilli"] == nil || first["purchaseId"] == nil {
		t.Fatalf("분개 줄: %v", first)
	}
	seen := map[float64]bool{}
	next := out["next"]
	pages := 1
	for _, it := range items {
		seen[it.(map[string]any)["id"].(float64)] = true
	}
	for next != nil {
		_, out, raw = e.do("GET", fmt.Sprintf("/admin/iap/ledger/journal?limit=3&before=%.0f", next.(float64)), "", nil)
		noSecret(raw)
		for _, it := range out["items"].([]any) {
			id := it.(map[string]any)["id"].(float64)
			if seen[id] {
				t.Fatalf("쪽이 겹침: %v", id)
			}
			seen[id] = true
		}
		next = out["next"]
		pages++
	}
	var total int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_journal`).Scan(&total); err != nil || len(seen) != total {
		t.Fatalf("쪽을 다 넘긴 수 %d, 분개 %d %v", len(seen), total, err)
	}
	// 조건: 종류, 계정, 달, 거래(원장 줄 번호)
	_, out, _ = e.do("GET", "/admin/iap/ledger/journal?kind=recognition", "", nil)
	if n := len(out["items"].([]any)); n != 2 {
		t.Fatalf("인식 분개 %d개", n)
	}
	_, out, _ = e.do("GET", "/admin/iap/ledger/journal?account=refunds", "", nil)
	if n := len(out["items"].([]any)); n != 1 {
		t.Fatalf("refunds 계정 분개 %d개", n)
	}
	_, out, _ = e.do("GET", "/admin/iap/ledger/journal?period=2031-05", "", nil)
	if n := len(out["items"].([]any)); n != 1 {
		t.Fatalf("5월 분개 %d개(환불 하나)", n)
	}
	var pid int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM iap_purchases WHERE transaction_id=$1`, secret).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	_, out, raw = e.do("GET", fmt.Sprintf("/admin/iap/ledger/journal?purchase=%d", pid), "", nil)
	noSecret(raw)
	if n := len(out["items"].([]any)); n != 3 { // 구매, 수수료, 환불
		t.Fatalf("거래의 분개 %d개", n)
	}
	if _, out, _ = e.do("GET", "/admin/iap/ledger/journal?purchase=999999", "", nil); len(out["items"].([]any)) != 0 {
		t.Fatalf("없는 거래: %v", out)
	}
	for _, bad := range []string{"kind=nope", "account=cashx", "period=2031-13", "route=paypal", "basis=maybe", "from=yesterday", "limit=0", "before=-1", "purchase=x"} {
		if code, _, _ = e.do("GET", "/admin/iap/ledger/journal?"+bad, "", nil); code != 400 {
			t.Fatalf("%s: %d", bad, code)
		}
	}
	// 하나: 같은 거래의 다른 분개가 related로
	var refundID int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM iap_journal WHERE kind='refund'`).Scan(&refundID); err != nil {
		t.Fatal(err)
	}
	code, out, raw = e.do("GET", fmt.Sprintf("/admin/iap/ledger/journal/%d", refundID), "", nil)
	noSecret(raw)
	if code != 200 || out["kind"] != "refund" || len(out["related"].([]any)) != 2 || out["purchaseId"].(float64) != float64(pid) {
		t.Fatalf("분개 하나: %d %v", code, out)
	}
	if code, _, _ = e.do("GET", "/admin/iap/ledger/journal/999999", "", nil); code != 404 {
		t.Fatalf("없는 분개: %d", code)
	}

	// 월 요약: 4월(KRW) 결제 총액 = 상품 11000원. 매출 = 상품 10000원 + 구독 인식 2904원. 수수료 3300원
	code, out, _ = e.do("GET", "/admin/iap/ledger/summary?from=2031-03&to=2031-06", "", nil)
	if code != 200 {
		t.Fatalf("요약: %d %v", code, out)
	}
	byKey := map[string]map[string]any{}
	for _, it := range out["items"].([]any) {
		m := it.(map[string]any)
		byKey[m["period"].(string)+"/"+m["currency"].(string)] = m
	}
	apr := byKey["2031-04/KRW"]
	if apr == nil || apr["billingsMilli"] != float64(11_000_000) || apr["revenueMilli"] != float64(12_904_000) || apr["feeMilli"] != float64(3_300_000) ||
		apr["vatMilli"] != float64(1_000_000) || apr["deferredEndMilli"] != float64(0) {
		t.Fatalf("4월 요약: %v", apr)
	}
	gross, net := apr["gross"].(map[string]any), apr["net"].(map[string]any)
	if gross["revenueMilli"] != float64(12_904_000) || gross["feeMilli"] != float64(3_300_000) || gross["resultMilli"] != float64(9_604_000) || net["revenueMilli"] != float64(9_604_000) {
		t.Fatalf("총액·순액: %v %v", gross, net)
	}
	// 5월: 상품 환불(인식한 10000원이 refunds로, 수수료 되돌림)
	mayK := byKey["2031-05/KRW"]
	if mayK == nil || mayK["refundsMilli"] != float64(10_000_000) || mayK["feeMilli"] != float64(-3_300_000) || mayK["refunds"] != float64(1) ||
		mayK["gross"].(map[string]any)["revenueMilli"] != float64(-10_000_000) {
		t.Fatalf("5월 요약: %v", mayK)
	}
	// 3월: 구독 결제 11000원, 인식 7096원, 선수수익 끝 잔액 2904원
	mar := byKey["2031-03/KRW"]
	if mar == nil || mar["billingsMilli"] != float64(11_000_000) || mar["revenueMilli"] != float64(7_096_000) || mar["deferredEndMilli"] != float64(2_904_000) {
		t.Fatalf("3월 요약: %v", mar)
	}
	if usd := byKey["2031-04/USD"]; usd == nil || usd["billingsMilli"] != float64(2_990) || usd["feeMilli"] != float64(900) {
		t.Fatalf("USD 요약: %v", usd)
	}
	if code, _, _ = e.do("GET", "/admin/iap/ledger/summary?from=2031-06&to=2031-01", "", nil); code != 400 {
		t.Fatalf("거꾸로 된 기간: %d", code)
	}

	// 내보내기: BOM, 칸, 금액은 통화 단위
	get := func(path string) (int, string, string) {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Admin-Token", "ledger-admin")
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec.Code, rec.Header().Get("Content-Type"), rec.Body.String()
	}
	code, ctype, body := get("/admin/iap/ledger/export?period=2031-04&kind=lines")
	if code != 200 || !strings.HasPrefix(ctype, "text/csv") || !strings.HasPrefix(body, "\xEF\xBB\xBF") {
		t.Fatalf("내보내기: %d %s %q", code, ctype, body[:min(len(body), 40)])
	}
	noSecret(body)
	recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xEF\xBB\xBF"))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if recs[0][0] != "journal_no" || recs[0][12] != "debit" || len(recs) < 5 {
		t.Fatalf("CSV 머리: %v (%d행)", recs[0], len(recs))
	}
	var hasUSD bool
	for _, r := range recs[1:] {
		if r[10] == "USD" && r[11] == "store_receivable" && r[12] == "2.99" {
			hasUSD = true
		}
		if r[10] == "KRW" && r[11] == "store_receivable" && r[12] != "" && r[12] != "0" && r[12] != "11000" {
			t.Fatalf("KRW 금액: %v", r)
		}
	}
	if !hasUSD {
		t.Fatalf("USD 줄(2.99)이 없음: %v", recs)
	}
	code, _, body = get("/admin/iap/ledger/export?period=2031-04")
	recs, _ = csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xEF\xBB\xBF"))).ReadAll()
	if code != 200 || strings.Join(recs[0], ",") != "period,currency,account,opening,debit,credit,closing" || len(recs) < 4 {
		t.Fatalf("합계 내보내기: %d %v", code, recs)
	}
	if code, _, _ = get("/admin/iap/ledger/export?period=2031-04&kind=all"); code != 400 {
		t.Fatalf("틀린 종류: %d", code)
	}

	// 조정 분개: 사유 필수, 합 0, 정해진 계정, 앞으로의 달 금지, requestId로 두 번 누름 방지, 운영자 이름이 남는다
	adj := func(body map[string]any) (int, map[string]any) {
		t.Helper()
		code, out, _ := e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", body)
		return code, out
	}
	lines2 := []map[string]any{{"account": "store_fee", "debitMilli": 500_000}, {"account": "store_receivable", "creditMilli": 500_000}}
	for name, b := range map[string]map[string]any{
		"사유 없음":    {"currency": "KRW", "lines": lines2},
		"불균형":      {"currency": "KRW", "reason": "x", "lines": []map[string]any{{"account": "store_fee", "debitMilli": 2_000}, {"account": "store_receivable", "creditMilli": 1_000}}},
		"모르는 계정":   {"currency": "KRW", "reason": "x", "lines": []map[string]any{{"account": "bonus", "debitMilli": 500}, {"account": "store_receivable", "creditMilli": 500}}},
		"양쪽 금액":    {"currency": "KRW", "reason": "x", "lines": []map[string]any{{"account": "store_fee", "debitMilli": 500, "creditMilli": 500}, {"account": "store_receivable", "creditMilli": 500}}},
		"줄 하나":     {"currency": "KRW", "reason": "x", "lines": lines2[:1]},
		"통화":       {"currency": "won", "reason": "x", "lines": lines2},
		"앞으로의 달":   {"currency": "KRW", "reason": "x", "period": "2031-07", "lines": lines2},
		"틀린 basis": {"currency": "KRW", "reason": "x", "basis": "guess", "lines": lines2},
	} {
		if code, out := adj(b); code != 400 {
			t.Fatalf("%s: %d %v", name, code, out)
		}
	}
	code, out = adj(map[string]any{"currency": "KRW", "reason": "4월 수수료 정산 차이(보고서 기준)", "period": "2031-04", "basis": "confirmed", "requestId": "fee-2031-04", "lines": lines2})
	if code != 201 || out["posted"] != true || out["period"] != "2031-04" {
		t.Fatalf("조정: %d %v", code, out)
	}
	id := out["id"].(float64)
	code, out = adj(map[string]any{"currency": "KRW", "reason": "4월 수수료 정산 차이(보고서 기준)", "period": "2031-04", "requestId": "fee-2031-04", "lines": lines2})
	if code != 200 || out["posted"] != false || out["id"].(float64) != id {
		t.Fatalf("같은 requestId: %d %v", code, out)
	}
	_, out, _ = e.do("GET", fmt.Sprintf("/admin/iap/ledger/journal/%.0f", id), "", nil)
	if out["kind"] != "adjustment" || out["actor"] != "ops-a" || out["basis"] != "confirmed" || out["memo"] != "4월 수수료 정산 차이(보고서 기준)" || out["purchaseId"] != nil {
		t.Fatalf("조정 분개: %v", out)
	}
	// 지금 달(requestId 없이): 발생 시각은 지금, 6월
	if code, out = adj(map[string]any{"currency": "KRW", "reason": "현금 입금 확인", "lines": []map[string]any{{"account": "cash", "debitMilli": 7_700_000}, {"account": "store_receivable", "creditMilli": 7_700_000}}}); code != 201 || out["period"] != "2031-06" {
		t.Fatalf("지금 달 조정: %d %v", code, out)
	}
	if !e.trialBalance("2031-04").Balanced || !e.trialBalance("2031-06").Balanced {
		t.Fatal("조정 뒤 시산표가 맞지 않음")
	}
	// CSV 수식 주입: 메모가 =로 시작하면 '를 붙여 내보낸다
	if code, _ = adj(map[string]any{"currency": "KRW", "reason": "=HYPERLINK(\"x\")", "lines": lines2}); code != 201 {
		t.Fatalf("수식 메모: %d", code)
	}
	_, _, body = get("/admin/iap/ledger/export?period=2031-06&kind=lines")
	if !strings.Contains(body, "'=HYPERLINK") {
		t.Fatalf("수식 칸이 막히지 않음: %s", body)
	}
}

func TestLedgerAdjustmentPeriod(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-01 00:30")
	body := map[string]any{
		"currency": "KRW",
		"reason":   "기간 확인",
		"lines": []map[string]any{
			{"account": "store_fee", "debitMilli": 1_000},
			{"account": "store_receivable", "creditMilli": 1_000},
		},
	}
	body["period"] = ""
	code, out, _ := e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", body)
	reply, _ := out["error"].(map[string]any)
	if code != 400 || reply["code"] != "ledger_period_empty" {
		t.Fatalf("빈 period: %d %v", code, out)
	}

	delete(body, "period")
	code, out, _ = e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", body)
	if code != 201 || out["period"] != "2031-06" || out["posted"] != true {
		t.Fatalf("period 생략: %d %v", code, out)
	}
}

func TestLedgerAdjustmentCurrencyUnit(t *testing.T) {
	e := newLedgerEnv(t, "2031-06-15 12:00")
	for _, tc := range []struct {
		name, currency  string
		debits, credits []int64
		wantStatus      int
	}{
		{"KRW_소수_차변", "KRW", []int64{500, 500}, []int64{1_000}, 400},
		{"USD_소수_대변", "USD", []int64{1_000}, []int64{499, 501}, 400},
		{"USD_센트", "USD", []int64{2_990}, []int64{2_990}, 201},
		{"KWD_천분의_일", "KWD", []int64{1}, []int64{1}, 201},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lines []map[string]any
			for _, amount := range tc.debits {
				lines = append(lines, map[string]any{"account": "store_fee", "debitMilli": amount})
			}
			for _, amount := range tc.credits {
				lines = append(lines, map[string]any{"account": "store_receivable", "creditMilli": amount})
			}
			body := map[string]any{"period": "2031-05", "currency": tc.currency, "reason": "금액 확인", "lines": lines}
			code, out, _ := e.do("POST", "/admin/iap/ledger/adjustments", "ops-a", body)
			if code != tc.wantStatus {
				t.Fatalf("통화 최소 단위: %d %v", code, out)
			}
			if tc.wantStatus == 400 {
				reply, _ := out["error"].(map[string]any)
			if reply["code"] != "ledger_invalid_amount_unit" {
					t.Fatalf("금액 오류: %v", out)
				}
			} else if out["period"] != "2031-05" || out["posted"] != true {
				t.Fatalf("조정 분개: %v", out)
			}
		})
	}
}

func TestLedgerFormatMilli(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 4_900_000: "4900", 2_990: "2.99", 2_900: "2.9", 1: "0.001", -1_500: "-1.5", -11_000_000: "-11000"} {
		if got := iapFormatMilli(in); got != want {
			t.Errorf("%d → %s, 기대 %s", in, got, want)
		}
	}
	for in, want := range map[string]string{"=1+1": "'=1+1", "+x": "'+x", "-3": "'-3", "@a": "'@a", "plain": "plain", "": ""} {
		if got := iapCSVSafe(in); got != want {
			t.Errorf("%q → %q", in, got)
		}
	}
}
