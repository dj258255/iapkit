package iapkit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dj258255/iapkit/iap"
)

// fakeGooglePlay는 Play Developer API externaltransactions 흉내다
type fakeGooglePlay struct {
	mu      sync.Mutex
	txns    map[string]map[string]any // externalTransactionId → 받은 거래(+ 지금 세전 금액 · 상태)
	refunds map[string][]map[string]any
	order   []string
	fail    int  // 다음 쓰기 몇 번을 500으로
	reject  bool // 쓰기를 400으로
	gets    int
	creates int
}

const fakeGooglePrefix = "/androidpublisher/v3/applications/com.example.app/externalTransactions"

func (f *fakeGooglePlay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	write := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	gerr := func(code int, msg string) {
		write(code, map[string]any{"error": map[string]any{"code": code, "message": msg, "errors": []map[string]any{{"reason": "badRequest", "message": msg}}}})
	}
	if r.Method == http.MethodPost && (f.fail > 0 || f.reject) {
		if f.fail > 0 {
			f.fail--
			gerr(500, "backend")
		} else {
			gerr(400, "region not supported")
		}
		return
	}
	switch {
	case r.Method == http.MethodPost && path == fakeGooglePrefix:
		id := r.URL.Query().Get("externalTransactionId")
		f.creates++
		if _, ok := f.txns[id]; ok {
			gerr(409, "already exists")
			return
		}
		var t map[string]any
		_ = json.NewDecoder(r.Body).Decode(&t)
		t["externalTransactionId"] = id
		t["currentPreTaxAmount"] = t["originalPreTaxAmount"]
		t["transactionState"] = "TRANSACTION_REPORTED"
		f.txns[id] = t
		f.order = append(f.order, id)
		write(200, t)
	case r.Method == http.MethodGet && strings.HasPrefix(path, fakeGooglePrefix+"/"):
		f.gets++
		t, ok := f.txns[strings.TrimPrefix(path, fakeGooglePrefix+"/")]
		if !ok {
			gerr(404, "not found")
			return
		}
		write(200, t)
	case r.Method == http.MethodPost && strings.HasSuffix(path, ":refund"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, fakeGooglePrefix+"/"), ":refund")
		t, ok := f.txns[id]
		if !ok {
			gerr(404, "not found")
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		cur := t["currentPreTaxAmount"].(map[string]any)
		left, _ := strconv.ParseInt(cur["priceMicros"].(string), 10, 64)
		if p, ok := req["partialRefund"].(map[string]any); ok {
			for _, done := range f.refunds[id] {
				if pr, ok := done["partialRefund"].(map[string]any); ok && pr["refundId"] == p["refundId"] {
					gerr(400, "duplicate refund id")
					return
				}
			}
			amt, _ := strconv.ParseInt(p["refundPreTaxAmount"].(map[string]any)["priceMicros"].(string), 10, 64)
			if amt >= left {
				gerr(400, "partial refund must be less than the remaining amount")
				return
			}
			left -= amt
		} else {
			left = 0
			t["transactionState"] = "TRANSACTION_CANCELED"
		}
		t["currentPreTaxAmount"] = map[string]any{"currency": cur["currency"], "priceMicros": strconv.FormatInt(left, 10)}
		f.refunds[id] = append(f.refunds[id], req)
		write(200, t)
	default:
		gerr(404, "no route "+r.Method+" "+path)
	}
}

func (f *fakeGooglePlay) txn(id string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.txns[id]
}

func newFakeGoogle(t *testing.T) (*fakeGooglePlay, *iap.GoogleExternal) {
	f := &fakeGooglePlay{txns: map[string]map[string]any{}, refunds: map[string][]map[string]any{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	g, err := iap.NewGoogleExternal(iap.GoogleExternalConfig{PackageName: "com.example.app", Endpoint: srv.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	return f, g
}

// 한국 부가가치세 10%(포함가의 1/11). 구글은 두 글자 나라
func googleTax(_ context.Context, in ExternalTaxInput) (ExternalTax, error) {
	if in.Store != "google" {
		return ExternalTax{}, fmt.Errorf("store %s", in.Store)
	}
	return ExternalTax{TaxCountry: "kr", TaxMilli: in.AmountMilli / 11}, nil
}

// googleTxnOf는 원장 줄의 구글 거래 ID다(무작위라 표에서 읽는다)
func googleTxnOf(t *testing.T, e *iapEnv, purchase int64) string {
	t.Helper()
	var id string
	if err := e.db.QueryRow(e.ctx, `SELECT external_transaction_id FROM iap_google_external_txns WHERE purchase_id=$1`, purchase).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if !iap.ValidGoogleExternalID(id) || !strings.HasPrefix(id, "iapkit-t") {
		t.Fatalf("거래 ID %q", id)
	}
	return id
}

func micros(t map[string]any, key string) string {
	p, _ := t[key].(map[string]any)
	if p == nil {
		return ""
	}
	return fmt.Sprint(p["priceMicros"], " ", p["currency"])
}

func TestGoogleExternalOneTime(t *testing.T) {
	w := newWebEnv(t)
	t.Setenv("ADMIN_TOKEN", "pay-admin")
	f, g := newFakeGoogle(t)
	token, _ := w.user()
	// 꺼져 있으면 토큰을 받지 않는다
	if code, _ := w.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": w.product, "target": iapY(2026), "googleExternalToken": "gx"}); code != 404 {
		t.Fatalf("꺼짐 %d", code)
	}
	w.srv.GoogleExternal, w.srv.ExternalTax = g, googleTax
	w.h = w.srv.Handler()
	if code, _ := w.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": w.product, "target": iapY(2026),
		"googleExternalToken": "gx", "externalPurchaseId": "ext"}); code != 400 {
		t.Fatalf("두 스토어 토큰 %d", code)
	}
	code, body := w.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": w.product, "target": iapY(2026), "googleExternalToken": "gtok-1"})
	if code != 200 {
		t.Fatalf("결제창 %d %v", code, body)
	}
	order := body["orderId"].(string)
	key := w.pg.Authorize(order, 4900, "KRW")
	if code, body := w.confirm(token, order, key, 4900); code != 200 {
		t.Fatalf("확인 %d %v", code, body)
	}
	var purchase int64
	if err := w.db.QueryRow(w.ctx, `SELECT purchase_id FROM iap_payments WHERE order_id=$1`, order).Scan(&purchase); err != nil {
		t.Fatal(err)
	}
	f.fail = 1 // 첫 보고는 결과를 모른다
	w.sweep()
	id := googleTxnOf(t, w.iapEnv, purchase)
	if f.txn(id) != nil {
		t.Fatal("실패한 보고가 남았다")
	}
	if _, err := w.db.Exec(w.ctx, `UPDATE iap_google_external_txns SET next_try_at=now()`); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	tx := f.txn(id)
	if tx == nil || micros(tx, "originalPreTaxAmount") != "4454546000 KRW" || micros(tx, "originalTaxAmount") != "445454000 KRW" ||
		tx["oneTimeTransaction"].(map[string]any)["externalTransactionToken"] != "gtok-1" ||
		tx["userTaxAddress"].(map[string]any)["regionCode"] != "KR" || tx["recurringTransaction"] != nil {
		t.Fatalf("보고한 거래 %v", tx)
	}
	if f.gets != 1 || f.creates != 1 {
		t.Fatalf("재시도는 조회부터 gets=%d creates=%d", f.gets, f.creates)
	}
	w.sweep()
	if f.creates != 1 {
		t.Fatal("같은 거래를 두 번 보냈다")
	}

	// 부분 환불 → 남은 것 전부(전액 환불로)
	var pay int64
	if err := w.db.QueryRow(w.ctx, `SELECT id FROM iap_payments WHERE order_id=$1`, order).Scan(&pay); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/admin/iap/web/payments/%d/cancel", pay)
	if code, body := w.grantCall("POST", path, "pay-admin", map[string]any{"amount": 980, "reason": "부분 환불"}); code != 200 {
		t.Fatalf("부분 취소 %d %v", code, body)
	}
	// 탈퇴한 사용자의 원장 줄이 보관 정리로 먼저 옮겨져도 취소는 거래를 찾는다
	var kept []byte
	if err := w.db.QueryRow(w.ctx, `WITH d AS (DELETE FROM iap_purchases WHERE id=$1 RETURNING *) SELECT to_jsonb(d) FROM d`, purchase).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	// 나머지 취소는 원장 줄을 회수하므로 되돌려 둔다
	if _, err := w.db.Exec(w.ctx, `INSERT INTO iap_purchases SELECT * FROM jsonb_populate_record(NULL::iap_purchases, $1::jsonb)`, kept); err != nil {
		t.Fatal(err)
	}
	if rs := f.refunds[id]; len(rs) != 1 || rs[0]["partialRefund"].(map[string]any)["refundPreTaxAmount"].(map[string]any)["priceMicros"] != "890909200" {
		t.Fatalf("부분 환불 %v", rs)
	}
	if code, body := w.grantCall("POST", path, "pay-admin", map[string]any{"reason": "나머지"}); code != 200 {
		t.Fatalf("나머지 취소 %d %v", code, body)
	}
	w.sweep()
	if rs := f.refunds[id]; len(rs) != 2 || rs[1]["fullRefund"] == nil || f.txn(id)["transactionState"] != "TRANSACTION_CANCELED" {
		t.Fatalf("전액 환불 %v %v", rs, f.txn(id))
	}
	var states string
	if err := w.db.QueryRow(w.ctx, `SELECT string_agg(state, ',' ORDER BY created_at) FROM iap_google_external_refunds`).Scan(&states); err != nil || states != "reported,reported" {
		t.Fatalf("환불 상태 %s %v", states, err)
	}
}

// 구글이 받은 뒤 결과를 적지 못하고 꺼져도 다시 만들지 않는다. 받지 않으면 거절로 두고 운영자가 다시 보낸다
func TestGoogleExternalRetryAndReject(t *testing.T) {
	w := newWebEnv(t)
	t.Setenv("ADMIN_TOKEN", "pay-admin")
	f, g := newFakeGoogle(t)
	w.srv.GoogleExternal, w.srv.ExternalTax = g, googleTax
	var alerted string
	w.srv.OnAlert = func(m string) { alerted = m }
	w.h = w.srv.Handler()
	token, _ := w.user()
	pay := func(year int, tok string) int64 {
		code, body := w.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": w.product, "target": iapY(year), "googleExternalToken": tok})
		if code != 200 {
			t.Fatalf("결제창 %d %v", code, body)
		}
		order := body["orderId"].(string)
		if code, body := w.confirm(token, order, w.pg.Authorize(order, 4900, "KRW"), 4900); code != 200 {
			t.Fatalf("확인 %d %v", code, body)
		}
		var purchase int64
		if err := w.db.QueryRow(w.ctx, `SELECT purchase_id FROM iap_payments WHERE order_id=$1`, order).Scan(&purchase); err != nil {
			t.Fatal(err)
		}
		return purchase
	}
	p1 := pay(2026, "gtok-a")
	w.sweep()
	id := googleTxnOf(t, w.iapEnv, p1)
	if _, err := w.db.Exec(w.ctx, `UPDATE iap_google_external_txns SET state='pending', reported_at=NULL, next_try_at=now() WHERE external_transaction_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	w.sweep()
	var state string
	if err := w.db.QueryRow(w.ctx, `SELECT state FROM iap_google_external_txns WHERE external_transaction_id=$1`, id).Scan(&state); err != nil || state != "reported" || f.creates != 1 {
		t.Fatalf("받은 거래 %s creates=%d %v", state, f.creates, err)
	}

	f.reject = true
	p2 := pay(2027, "gtok-b")
	w.sweep()
	id2 := googleTxnOf(t, w.iapEnv, p2)
	if err := w.db.QueryRow(w.ctx, `SELECT state FROM iap_google_external_txns WHERE external_transaction_id=$1`, id2).Scan(&state); err != nil || state != "rejected" {
		t.Fatalf("거절 %s %v", state, err)
	}
	if !strings.Contains(alerted, "rejected") {
		t.Fatalf("경보 %q", alerted)
	}
	if code, body := w.grantCall("GET", "/admin/iap/web/google/reports?state=rejected", "pay-admin", nil); code != 200 || len(body["reports"].([]any)) != 1 {
		t.Fatalf("목록 %d %v", code, body)
	}
	f.reject = false
	if code, body := w.grantCall("POST", "/admin/iap/web/google/reports/"+id2+"/requeue", "pay-admin", map[string]any{"rebuild": true}); code != 200 {
		t.Fatalf("다시 만들기 %d %v", code, body)
	}
	if code, _ := w.grantCall("POST", "/admin/iap/web/google/reports/"+id+"/requeue", "pay-admin", map[string]any{}); code != 409 {
		t.Fatalf("보고된 것을 다시 %d", code)
	}
	w.sweep()
	id2 = googleTxnOf(t, w.iapEnv, p2) // 다시 만들면 새 ID
	if tx := f.txn(id2); tx == nil || tx["oneTimeTransaction"].(map[string]any)["externalTransactionToken"] != "gtok-b" {
		t.Fatalf("다시 보낸 거래 %v", tx)
	}
}

// 구독: 첫 거래는 토큰, 갱신은 첫 거래 ID를 가리킨다
func TestGoogleExternalSubscription(t *testing.T) {
	p := newProvSubEnv(t)
	f, g := newFakeGoogle(t)
	p.srv.GoogleExternal = g
	p.srv.ExternalTax = func(_ context.Context, in ExternalTaxInput) (ExternalTax, error) {
		return ExternalTax{TaxCountry: "US", TaxMilli: 0}, nil
	}
	p.h = p.srv.Handler()
	token, _ := p.user()
	code, body := p.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": p.product, "googleExternalToken": "gsub-1"})
	if code != 200 {
		t.Fatalf("결제창 %d %v", code, body)
	}
	order := body["orderId"].(string)
	key, subID := p.pg.PaySubscription(order)
	if code, body := p.call("POST", "/iap/web/confirm", token, map[string]any{"route": "stripe", "orderId": order, "providerKey": key}); code != 200 {
		t.Fatalf("확인 %d %v", code, body)
	}
	p.pg.Renew(subID, true)
	p.sync(subID)
	if _, err := p.srv.iapSweep(p.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.srv.iapSweep(p.ctx); err != nil { // 갱신은 첫 거래가 보고된 뒤에 나간다
		t.Fatal(err)
	}
	if len(f.order) != 2 {
		t.Fatalf("보고 %v", f.order)
	}
	first, renew := f.txn(f.order[0])["recurringTransaction"].(map[string]any), f.txn(f.order[1])["recurringTransaction"].(map[string]any)
	if first["externalTransactionToken"] != "gsub-1" || first["externalSubscription"].(map[string]any)["subscriptionType"] != "RECURRING" ||
		renew["initialExternalTransactionId"] != f.order[0] || renew["externalTransactionToken"] != nil {
		t.Fatalf("첫 거래 %v 갱신 %v", first, renew)
	}
	if micros(f.txn(f.order[0]), "originalPreTaxAmount") != "9990000 USD" {
		t.Fatalf("금액 %v", f.txn(f.order[0]))
	}
}

func TestGoogleAmounts(t *testing.T) {
	for _, bad := range []ExternalTax{{TaxCountry: "KOR"}, {TaxCountry: "KR", TaxMilli: -1}, {TaxCountry: "KR", ReportingCurrency: "USD"},
		{TaxCountry: "KR", ExchangeRate: 1}, {TaxCountry: "IN"}} {
		if _, err := iapGoogleAmounts("KRW", 1000, bad); err == nil {
			t.Errorf("%+v가 통과", bad)
		}
	}
	g, err := iapGoogleAmounts("INR", 118_000, ExternalTax{TaxCountry: "in", TaxMilli: 18_000, AdministrativeArea: "kerala"})
	if err != nil || g.PreTaxMicros != 100_000_000 || g.TaxMicros != 18_000_000 || g.RegionCode != "IN" || g.AdministrativeArea != "KERALA" {
		t.Fatalf("%+v %v", g, err)
	}
}
