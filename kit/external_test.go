package iapkit

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// fakeAppleReports는 애플 외부 구매 보고 서버 흉내다
type fakeAppleReports struct {
	mu       sync.Mutex
	got      map[string]iap.ExternalReport // requestIdentifier → 받은 보고
	order    []string
	fail     int // 다음 PUT 몇 번을 500으로
	reject   bool
	gets     int
	noBearer int
}

func (f *fakeAppleReports) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
		f.noBearer++
	}
	switch {
	case r.Method == http.MethodPut && r.URL.Path == "/externalPurchase/v1/reports":
		if f.fail > 0 {
			f.fail--
			w.WriteHeader(500)
			return
		}
		if f.reject {
			w.WriteHeader(400)
			io.WriteString(w, `{"errorCode":4000027,"errorMessage":"An invalid value was provided"}`)
			return
		}
		var rep iap.ExternalReport
		_ = json.NewDecoder(r.Body).Decode(&rep)
		f.got[rep.RequestIdentifier] = rep
		f.order = append(f.order, rep.RequestIdentifier)
		io.WriteString(w, `{"requestIdentifier":"`+rep.RequestIdentifier+`"}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/externalPurchase/v1/reports/"):
		f.gets++
		if _, ok := f.got[strings.TrimPrefix(r.URL.Path, "/externalPurchase/v1/reports/")]; ok {
			io.WriteString(w, `{}`)
			return
		}
		w.WriteHeader(404)
	default:
		w.WriteHeader(405)
	}
}

func (f *fakeAppleReports) last() iap.ExternalReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.order) == 0 {
		return iap.ExternalReport{}
	}
	return f.got[f.order[len(f.order)-1]]
}

func (f *fakeAppleReports) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.order)
}

func testP8(t *testing.T) []byte {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func externalToken(id, bundle string, created time.Time, expires *time.Time) string {
	m := map[string]any{"externalPurchaseId": id, "appAppleId": 1234567890, "bundleId": bundle, "tokenCreationDate": created.UnixMilli()}
	if expires != nil {
		m["tokenExpirationDate"] = expires.UnixMilli()
		m["tokenType"] = "SERVICES"
	}
	b, _ := json.Marshal(m)
	return base64.RawURLEncoding.EncodeToString(b)
}

type extEnv struct {
	*webEnv
	apple *fakeAppleReports
}

func newExtEnv(t *testing.T) *extEnv {
	w := newWebEnv(t)
	f := &fakeAppleReports{got: map[string]iap.ExternalReport{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	w.srv.AppleExternal = iap.NewAppleExternal(iap.AppleExternalConfig{KeyP8: testP8(t), KeyID: "K1", IssuerID: "issuer", BundleID: "com.example.app",
		BaseURL: srv.URL, SandboxURL: srv.URL})
	// 세금: 한국 부가가치세 10%(포함가의 1/11)
	w.srv.ExternalTax = func(_ context.Context, in ExternalTaxInput) (ExternalTax, error) {
		return ExternalTax{TaxCountry: "KOR", TaxMilli: in.AmountMilli / 11}, nil
	}
	w.h = w.srv.Handler()
	return &extEnv{webEnv: w, apple: f}
}

func (e *extEnv) sendToken(token, tok string) (int, map[string]any) {
	e.t.Helper()
	return e.call("POST", "/iap/web/apple/tokens", token, map[string]any{"token": tok})
}

func TestExternalReportFlow(t *testing.T) {
	e := newExtEnv(t)
	t.Setenv("ADMIN_TOKEN", "pay-admin")
	token, _ := e.user()
	other, _ := e.user()
	now := time.Now()

	if code, _ := e.sendToken(token, externalToken("ext_a1", "com.other.app", now, nil)); code != 400 {
		t.Fatalf("다른 앱 토큰 %d", code)
	}
	if code, _ := e.sendToken(token, "not-base64!"); code != 400 {
		t.Fatalf("깨진 토큰 %d", code)
	}
	tok := externalToken("ext_a1", "com.example.app", now, nil)
	if code, body := e.sendToken(token, tok); code != 200 || body["externalPurchaseId"] != "ext_a1" {
		t.Fatalf("토큰 %d %v", code, body)
	}
	if code, _ := e.sendToken(token, tok); code != 200 {
		t.Fatalf("같은 토큰 다시 %d", code)
	}
	if code, body := e.sendToken(other, tok); code != 409 || errCode(body) != "iap_external_token_taken" {
		t.Fatalf("남의 토큰 %d %v", code, body)
	}
	// 남의 토큰 · 모르는 토큰으로 결제창을 열지 않는다
	if code, _ := e.call("POST", "/iap/web/checkout", other, map[string]any{"route": "toss", "productId": e.product, "target": iapY(2026), "externalPurchaseId": "ext_a1"}); code != 409 {
		t.Fatalf("남의 토큰 결제창 %d", code)
	}
	if code, _ := e.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": e.product, "target": iapY(2026), "externalPurchaseId": "nope"}); code != 400 {
		t.Fatalf("모르는 토큰 결제창 %d", code)
	}

	code, body := e.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": e.product, "target": iapY(2026), "externalPurchaseId": "ext_a1"})
	if code != 200 {
		t.Fatalf("결제창 %d %v", code, body)
	}
	order := body["orderId"].(string)
	key := e.pg.Authorize(order, 4900, "KRW")
	if code, body := e.confirm(token, order, key, 4900); code != 200 {
		t.Fatalf("확인 %d %v", code, body)
	}
	e.sweep()
	rep := e.apple.last()
	if rep.ExternalPurchaseID != "ext_a1" || rep.Status != "LINE_ITEM" || len(rep.LineItems) != 1 {
		t.Fatalf("구매 보고 %+v", rep)
	}
	buy := rep.LineItems[0]
	if buy.EventType != "BUY" || buy.ProductType != "ONE_TIME_BUY" || buy.ProductIdentifier != e.product || buy.Quantity != 1 ||
		buy.AmountTaxInclusive != 4_900_000 || buy.TaxAmount != 445_454 || buy.AmountTaxExclusive != 4_454_546 || buy.NetAmountTaxExclusive != 4_454_546 ||
		buy.TaxCountry != "KOR" || buy.PricingCurrency != "KRW" || buy.ReportingCurrency != "KRW" || buy.ExchangeRate != 0 {
		t.Fatalf("구매 줄 %+v", buy)
	}
	if e.apple.noBearer != 0 {
		t.Fatal("JWT 없이 불렀다")
	}
	e.sweep()
	if e.apple.count() != 1 {
		t.Fatal("같은 줄을 두 번 보고했다")
	}

	// 부분 환불 → REFUND 줄
	var id int64
	if err := e.db.QueryRow(e.ctx, `SELECT id FROM iap_payments WHERE order_id=$1`, order).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if code, body := e.grantCall("POST", fmt.Sprintf("/admin/iap/web/payments/%d/cancel", id), "pay-admin", map[string]any{"amount": 980, "reason": "부분 환불"}); code != 200 {
		t.Fatalf("부분 취소 %d %v", code, body)
	}
	// 탈퇴한 사용자의 원장 줄이 보관 정리로 먼저 옮겨져도 취소는 BUY 줄을 찾는다(#146)
	restore := takePurchase(t, e.iapEnv, order)
	e.sweep()
	restore()
	rep = e.apple.last()
	if len(rep.LineItems) != 1 {
		t.Fatalf("환불 보고 %+v", rep)
	}
	ref := rep.LineItems[0]
	if ref.EventType != "REFUND" || ref.ReferenceLineItemID != buy.LineItemID || ref.AmountTaxInclusive != 980_000 || ref.TaxAmount != 89_091 ||
		ref.AmountTaxExclusive != 890_909 || ref.NetAmountTaxExclusive != 4_454_546-890_909 || ref.Quantity != 0 {
		t.Fatalf("환불 줄 %+v", ref)
	}
}

func TestExternalReportNoSaleUnknownRetry(t *testing.T) {
	e := newExtEnv(t)
	token, _ := e.user()
	now := time.Now()
	// 거래 없이 지난 토큰: 7일 뒤 NO_LINE_ITEM
	if code, _ := e.sendToken(token, externalToken("ext_b1", "com.example.app", now, nil)); code != 200 {
		t.Fatal("토큰")
	}
	e.sweep()
	if e.apple.count() != 0 {
		t.Fatal("기한 전에 거래 없음을 보고했다")
	}
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_external_tokens SET token_created_at=now()-interval '8 days' WHERE external_purchase_id='ext_b1'`); err != nil {
		t.Fatal(err)
	}
	e.apple.fail = 1 // 첫 전송은 결과를 모른다
	e.sweep()
	if e.apple.count() != 0 {
		t.Fatal("실패한 전송이 받아졌다")
	}
	var attempts int
	if err := e.db.QueryRow(e.ctx, `SELECT attempts FROM iap_external_reports WHERE external_purchase_id='ext_b1'`).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("시도 %d %v", attempts, err)
	}
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_external_reports SET next_try_at=now() WHERE external_purchase_id='ext_b1'`); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	if rep := e.apple.last(); rep.Status != "NO_LINE_ITEM" || rep.ExternalPurchaseID != "ext_b1" || len(rep.LineItems) != 0 || e.apple.gets != 1 {
		t.Fatalf("거래 없음 보고 %+v gets=%d", rep, e.apple.gets)
	}

	// 애플 알림으로만 안 토큰: 하루가 지나도 앱이 보내지 않으면 UNRECOGNIZED_TOKEN
	if _, err := e.srv.iapExternalNoticed(e.ctx, iap.ExternalPurchaseToken{ExternalPurchaseID: "ext_c1", BundleID: "com.example.app", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_external_tokens SET created_at=now()-interval '2 days' WHERE external_purchase_id='ext_c1'`); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	if rep := e.apple.last(); rep.Status != "UNRECOGNIZED_TOKEN" || rep.ExternalPurchaseID != "ext_c1" {
		t.Fatalf("모르는 토큰 보고 %+v", rep)
	}
	// 앱이 늦게 보낸 토큰은 그 사용자에게 붙는다
	if code, _ := e.sendToken(token, externalToken("ext_c1", "com.example.app", now, nil)); code != 200 {
		t.Fatal("늦게 보낸 토큰")
	}

	// 애플이 거절한 보고는 다시 보내지 않고 경보
	var alerted string
	e.srv.OnAlert = func(m string) { alerted = m }
	if code, _ := e.sendToken(token, externalToken("ext_d1", "com.example.app", now.Add(-9*24*time.Hour), nil)); code != 200 {
		t.Fatal("토큰")
	}
	e.apple.reject = true
	e.sweep()
	var state string
	if err := e.db.QueryRow(e.ctx, `SELECT state FROM iap_external_reports WHERE external_purchase_id='ext_d1'`).Scan(&state); err != nil || state != "rejected" {
		t.Fatalf("거절 %s %v", state, err)
	}
	if !strings.Contains(alerted, "rejected") {
		t.Fatalf("경보 %q", alerted)
	}
	// 운영자가 풀면 토큰을 다시 판단해 새 요청 ID로 보낸다
	t.Setenv("ADMIN_TOKEN", "pay-admin")
	var rid string
	if err := e.db.QueryRow(e.ctx, `SELECT request_id::text FROM iap_external_reports WHERE external_purchase_id='ext_d1'`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.grantCall("POST", "/admin/iap/web/apple/reports/"+rid+"/requeue", "", map[string]any{}); code != 404 {
		t.Fatalf("운영자 아님 %d", code)
	}
	if code, body := e.grantCall("POST", "/admin/iap/web/apple/reports/"+rid+"/requeue", "pay-admin", map[string]any{}); code != 200 {
		t.Fatalf("다시 보내기 %d %v", code, body)
	}
	if code, _ := e.grantCall("POST", "/admin/iap/web/apple/reports/"+rid+"/requeue", "pay-admin", map[string]any{}); code != 409 {
		t.Fatalf("두 번 풀기 %d", code)
	}
	e.apple.reject = false
	e.sweep()
	if rep := e.apple.last(); rep.ExternalPurchaseID != "ext_d1" || rep.RequestIdentifier == rid || rep.Status != "NO_LINE_ITEM" {
		t.Fatalf("다시 보낸 보고 %+v", rep)
	}
	// 이미 보고한 토큰으로는 결제창을 열지 않는다
	if code, body := e.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": e.product, "target": iapY(2026), "externalPurchaseId": "ext_d1"}); code != 409 {
		t.Fatalf("보고한 토큰 결제창 %d %v", code, body)
	}
}

// 애플이 받은 뒤 결과를 적지 못하고 꺼져도, 다음 바퀴는 조회로 받은 것을 알고 거절로 닫지 않는다
func TestExternalSendAcceptedButNotRecorded(t *testing.T) {
	e := newExtEnv(t)
	token, _ := e.user()
	if code, _ := e.sendToken(token, externalToken("ext_f1", "com.example.app", time.Now().Add(-9*24*time.Hour), nil)); code != 200 {
		t.Fatal("토큰")
	}
	e.sweep()
	var rid string
	if err := e.db.QueryRow(e.ctx, `SELECT request_id::text FROM iap_external_reports WHERE external_purchase_id='ext_f1'`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	// 받은 것을 적기 전에 꺼진 상황: 보내기 전에 적은 시도만 남는다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_external_reports SET state='pending', accepted_at=NULL, next_try_at=now() WHERE request_id=$1::uuid`, rid); err != nil {
		t.Fatal(err)
	}
	e.apple.reject = true // 같은 요청 ID를 다시 보내면 중복 400이 온다
	e.sweep()
	var state string
	if err := e.db.QueryRow(e.ctx, `SELECT state FROM iap_external_reports WHERE request_id=$1::uuid`, rid).Scan(&state); err != nil || state != "accepted" {
		t.Fatalf("상태 %s %v", state, err)
	}
	if e.apple.count() != 1 {
		t.Fatalf("다시 보냄 %d", e.apple.count())
	}
}

// 세금 함수가 결제 통화를 보고할 수 없게 주면 줄을 만들지 않는다
func TestExternalAmounts(t *testing.T) {
	if _, err := iapExternalAmounts("KRW", 4_900_000, ExternalTax{TaxCountry: "KOR", TaxMilli: 1, ReportingCurrency: "USD", ExchangeRate: 0.0007}); err == nil {
		t.Fatal("보고 통화 목록에 있는 통화를 바꿔 보고")
	}
	if _, err := iapExternalAmounts("ISK", 1_000_000, ExternalTax{TaxCountry: "ISL", TaxMilli: 0}); err == nil {
		t.Fatal("목록에 없는 통화를 그대로 보고")
	}
	it, err := iapExternalAmounts("ISK", 1_000_000, ExternalTax{TaxCountry: "isl", TaxMilli: 193_548, ReportingCurrency: "EUR", ExchangeRate: 0.0066})
	if err != nil || it.AmountTaxInclusive != 6600 || it.TaxAmount != 1277 || it.AmountTaxExclusive != 5323 || it.TaxCountry != "ISL" || it.ExchangeRate != 0.0066 {
		t.Fatalf("환율 %+v %v", it, err)
	}
	if _, err := iapExternalAmounts("EUR", 1000, ExternalTax{TaxCountry: "DE", TaxMilli: 1}); err == nil {
		t.Fatal("두 글자 나라")
	}
}

// 알림으로 먼저 안 토큰을 앱이 가져가면 앱 토큰이다. 거래가 없으면 UNRECOGNIZED가 아니라 NO_LINE_ITEM으로 보고한다
func TestExternalNoticedThenClaimed(t *testing.T) {
	e := newExtEnv(t)
	token, _ := e.user()
	now := time.Now()
	if _, err := e.srv.iapExternalNoticed(e.ctx, iap.ExternalPurchaseToken{ExternalPurchaseID: "ext_e1", BundleID: "com.example.app", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.sendToken(token, externalToken("ext_e1", "com.example.app", now, nil)); code != 200 {
		t.Fatal("토큰")
	}
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_external_tokens SET created_at=now()-interval '9 days', token_created_at=now()-interval '9 days' WHERE external_purchase_id='ext_e1'`); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	if rep := e.apple.last(); rep.Status != "NO_LINE_ITEM" || rep.ExternalPurchaseID != "ext_e1" || e.apple.count() != 1 {
		t.Fatalf("보고 %+v (%d건)", rep, e.apple.count())
	}
}

// 알림만 적고 토큰을 못 적은 채 끊겨도, 스토어가 다시 보낸 알림과 이력 메우기가 토큰을 적는다
func TestExternalNoticeRedelivery(t *testing.T) {
	e := newExtEnv(t)
	notice := func(id string) iap.Notice {
		return iap.Notice{Route: iap.RouteApple, ID: "n-" + id, Type: "EXTERNAL_PURCHASE_TOKEN/UNREPORTED",
			ExternalToken: &iap.ExternalPurchaseToken{ExternalPurchaseID: id, BundleID: "com.example.app", CreatedAt: time.Now()}}
	}
	ids := []string{iapTestID(t, "a"), iapTestID(t, "b"), iapTestID(t, "c")}
	again, missed, known := notice(ids[0]), notice(ids[1]), notice(ids[2])
	// 앞선 요청이 알림 줄만 남기고 끊겼다
	for _, n := range []iap.Notice{again, known} {
		if inserted, err := iapRecordNotification(e.ctx, e.db, n, "{}"); err != nil || !inserted {
			t.Fatal(inserted, err)
		}
	}
	e.iapEnv.apple.History = []iap.Notice{missed, known}
	e.srv.IAP[iap.RouteApple] = &extNoticeStore{Fake: e.iapEnv.apple, notice: again}
	e.h = e.srv.Handler()
	if code, body := e.call("POST", "/iap/notifications/apple", "", map[string]any{}); code != 200 {
		t.Fatalf("다시 온 알림 %d %v", code, body)
	}
	e.srv.iapCatchUp(e.ctx, &iapSweepResult{})
	var tokens, done int
	if err := e.db.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM iap_external_tokens WHERE external_purchase_id=ANY($1)),
		(SELECT count(*) FROM iap_notifications WHERE notification_id=ANY($2) AND result='processed')`,
		ids, []string{again.ID, missed.ID, known.ID}).Scan(&tokens, &done); err != nil || tokens != 3 || done != 3 {
		t.Fatalf("토큰 %d 닫은 알림 %d %v", tokens, done, err)
	}
}

type extNoticeStore struct {
	*iap.Fake
	notice iap.Notice
}

func (s *extNoticeStore) ParseNotice([]byte) (iap.Notice, error) { return s.notice, nil }

// 가격이 없어 계속 실패하는 줄이 한 묶음보다 많아도 뒤의 줄은 보고한다
func TestExternalFailingLinesDoNotBlock(t *testing.T) {
	e := newExtEnv(t)
	token, _ := e.user()
	ext := iapTestID(t, "ext")
	e.sendToken(token, externalToken(ext, "com.example.app", time.Now(), nil))
	code, body := e.call("POST", "/iap/web/checkout", token, map[string]any{"route": "toss", "productId": e.product, "target": iapY(2026), "externalPurchaseId": ext})
	if code != 200 {
		t.Fatalf("결제창 %d %v", code, body)
	}
	order := body["orderId"].(string)
	if code, body = e.confirm(token, order, e.pg.Authorize(order, 4900, "KRW"), 4900); code != 200 {
		t.Fatalf("확인 %d %v", code, body)
	}
	_, g := newFakeGoogle(t)
	apple := e.srv.ExternalTax
	e.srv.GoogleExternal, e.srv.ExternalTax = g, func(ctx context.Context, in ExternalTaxInput) (ExternalTax, error) {
		if in.Store == "google" {
			return googleTax(ctx, in)
		}
		return apple(ctx, in)
	}
	var purchase int64
	if err := e.db.QueryRow(e.ctx, `UPDATE iap_payments SET subscription_id=$1, google_external_token=$1 WHERE order_id=$2 RETURNING purchase_id`, ext, order).Scan(&purchase); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.db.Exec(e.ctx, `DELETE FROM iap_purchases WHERE original_id=$1`, ext) })
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases SELECT (jsonb_populate_record(NULL::iap_purchases, to_jsonb(p) || jsonb_build_object('id', -1000*p.id-i,
		'transaction_id', $1||i, 'original_id', $1::text, 'price_milli', NULL, 'target', $1||i))).* FROM iap_purchases p, generate_series(1, 120) i WHERE p.id=$2`, ext, purchase); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	var lines, txns int
	if err := e.db.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM iap_external_lines WHERE purchase_id=$1), (SELECT count(*) FROM iap_google_external_txns WHERE purchase_id=$1)`, purchase).Scan(&lines, &txns); err != nil ||
		lines != 1 || txns != 1 {
		t.Fatalf("애플 줄 %d 구글 거래 %d %v", lines, txns, err)
	}
}

// 지어낸 토큰을 쏟아붓지 못하게 결제 없는 보고 전 토큰 수를 묶는다
func TestExternalTokenCap(t *testing.T) {
	e := newExtEnv(t)
	token, _ := e.user()
	now := time.Now()
	for i := 0; i < iapExternalIdleMax; i++ {
		if code, _ := e.sendToken(token, externalToken(fmt.Sprintf("ext_cap%d", i), "com.example.app", now, nil)); code != 200 {
			t.Fatalf("%d번째 %d", i, code)
		}
	}
	if code, body := e.sendToken(token, externalToken("ext_cap_over", "com.example.app", now, nil)); code != 429 || errCode(body) != "iap_external_too_many" {
		t.Fatalf("상한 %d %v", code, body)
	}
	if code, _ := e.sendToken(token, externalToken("ext_cap0", "com.example.app", now, nil)); code != 200 {
		t.Fatal("이미 가진 토큰은 다시 보내도 된다")
	}
	if code, _ := e.sendToken(token, externalToken("ext_future", "com.example.app", now.Add(48*time.Hour), nil)); code != 400 {
		t.Fatal("앞날짜 토큰")
	}
}

func TestIapTrimRune(t *testing.T) {
	if got := iapTrim("가나다", 4); got != "가" {
		t.Fatalf("%q", got)
	}
	if got := iapTrim("abc", 5); got != "abc" {
		t.Fatalf("%q", got)
	}
}

// takePurchase는 결제의 원장 줄을 지워(보관 정리 흉내) 두고, 되돌리는 함수를 준다
func takePurchase(t *testing.T, e *iapEnv, order string) func() {
	t.Helper()
	var kept []byte
	if err := e.db.QueryRow(e.ctx, `WITH d AS (DELETE FROM iap_purchases WHERE id=(SELECT purchase_id FROM iap_payments WHERE order_id=$1) RETURNING *)
		SELECT to_jsonb(d) FROM d`, order).Scan(&kept); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases SELECT * FROM jsonb_populate_record(NULL::iap_purchases, $1::jsonb)`, kept); err != nil {
			t.Fatal(err)
		}
	}
}

// 구독 시작 줄을 만든 원장 줄이 보관 정리로 옮겨진 뒤에 온 갱신도 시작 줄을 가리킨다(#146)
func TestExternalRenewalAfterRetention(t *testing.T) {
	p := newProvSubEnv(t)
	f := &fakeAppleReports{got: map[string]iap.ExternalReport{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	p.srv.AppleExternal = iap.NewAppleExternal(iap.AppleExternalConfig{KeyP8: testP8(t), KeyID: "K1", IssuerID: "issuer", BundleID: "com.example.app",
		BaseURL: srv.URL, SandboxURL: srv.URL})
	p.srv.ExternalTax = func(_ context.Context, in ExternalTaxInput) (ExternalTax, error) {
		return ExternalTax{TaxCountry: "USA", TaxMilli: 0}, nil
	}
	p.h = p.srv.Handler()
	token, _ := p.user()
	if code, body := p.call("POST", "/iap/web/apple/tokens", token, map[string]any{"token": externalToken("ext_s1", "com.example.app", time.Now(), nil)}); code != 200 {
		t.Fatalf("토큰 %d %v", code, body)
	}
	code, body := p.call("POST", "/iap/web/checkout", token, map[string]any{"route": "stripe", "productId": p.product, "externalPurchaseId": "ext_s1"})
	if code != 200 {
		t.Fatalf("결제창 %d %v", code, body)
	}
	order := body["orderId"].(string)
	key, subID := p.pg.PaySubscription(order)
	if code, body := p.call("POST", "/iap/web/confirm", token, map[string]any{"route": "stripe", "orderId": order, "providerKey": key}); code != 200 {
		t.Fatalf("확인 %d %v", code, body)
	}
	if _, err := p.srv.iapSweep(p.ctx); err != nil {
		t.Fatal(err)
	}
	start := f.last()
	if len(start.LineItems) != 1 || start.LineItems[0].SubscriptionEvent != "SUBSCRIPTION_START" {
		t.Fatalf("구독 시작 보고 %+v", start)
	}
	takePurchase(t, p.iapEnv, order) // 되돌리지 않는다
	p.pg.Renew(subID, true)
	p.sync(subID)
	if _, err := p.srv.iapSweep(p.ctx); err != nil {
		t.Fatal(err)
	}
	if f.count() != 2 {
		t.Fatalf("보고 %d", f.count())
	}
	renew := f.last().LineItems[0]
	if renew.SubscriptionEvent != "RENEWAL" || renew.ReferenceLineItemID != start.LineItems[0].LineItemID {
		t.Fatalf("갱신 줄 %+v", renew)
	}
}
