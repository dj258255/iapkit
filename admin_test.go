package iapkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dj258255/iapkit/iap"
)

func (e *iapEnv) admin(method, path, token string) (int, map[string]any, string) {
	e.t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("X-Admin-Token", token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

// 운영자는 한 사용자의 결제 기록을 본다(이슈 #51). 토큰이 없으면 없는 경로이고, 구매 토큰은 응답에 나오지 않는다
func TestIAPAdminUser(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	_, other := e.user()
	tok := iapTestID(t, "secret-purchase-token")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 {
		t.Fatalf("지급: %d %v", code, body)
	}
	path := fmt.Sprintf("/admin/iap/users/%d", user)
	if code, _, _ := e.admin("GET", path, "anything"); code != 404 {
		t.Fatalf("운영자 토큰 설정 없이: %d", code)
	}
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	if code, _, _ := e.admin("GET", path, "wrong"); code != 404 {
		t.Fatalf("틀린 토큰: %d", code)
	}
	code, out, raw := e.admin("GET", path, "test-admin-token")
	purchases, _ := out["purchases"].([]any)
	if code != 200 || len(purchases) != 1 {
		t.Fatalf("사용자 조회: %d %v", code, out)
	}
	row := purchases[0].(map[string]any)
	if row["product_id"] != e.oneTime || row["state"] != "paid" || row["route"] != "google" || row["id"].(float64) <= 0 {
		t.Fatalf("거래 줄: %v", row)
	}
	if strings.Contains(raw, tok) {
		t.Fatal("응답에 구매 토큰이 들어 있음")
	}
	for _, k := range []string{"subscriptions", "notifications", "notices"} {
		if _, ok := out[k].([]any); !ok {
			t.Fatalf("%s가 목록이 아님: %v", k, out[k])
		}
	}
	// 알림의 오류 문구(거래 ID가 들어 있다)는 나가지 않고 실패 여부만 나간다
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_notifications(route, notification_id, kind, payload, target_kind, target_id, error, attempts)
		VALUES('google', $1, 'test', '{}', 'product', $2, $3, 1)`, iapTestID(t, "n"), tok, "거래 조회 "+tok+": 실패"); err != nil {
		t.Fatal(err)
	}
	_, out, raw = e.admin("GET", path, "test-admin-token")
	notes, _ := out["notifications"].([]any)
	if len(notes) != 1 || notes[0].(map[string]any)["has_error"] != true || strings.Contains(raw, tok) {
		t.Fatalf("알림 줄: %v", notes)
	}
	// 다른 사용자의 줄은 섞이지 않는다
	if _, out, _ = e.admin("GET", fmt.Sprintf("/admin/iap/users/%d", other), "test-admin-token"); len(out["purchases"].([]any)) != 0 {
		t.Fatalf("다른 사용자에게 거래가 보임: %v", out["purchases"])
	}
	if code, _, _ = e.admin("GET", "/admin/iap/users/abc", "test-admin-token"); code != 400 {
		t.Fatalf("숫자가 아닌 번호: %d", code)
	}
}

// 주문 번호로 사용자 찾기(이슈 #51): 찾음, 없음, 계정 연결 끊김, 권한 없음, 입력 검증. 응답에 번호·토큰이 나가지 않는다
func TestIAPAdminLookup(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	tok := iapTestID(t, "lookup-token")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 {
		t.Fatalf("지급: %d %v", code, body)
	}
	order := tok // 구글 한 번 사는 상품은 구매 토큰이 거래 ID로 저장된다
	path := "/admin/iap/lookup?order=" + order
	if code, _, _ := e.admin("GET", path, "anything"); code != 404 {
		t.Fatalf("운영자 토큰 설정 없이: %d", code)
	}
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	if code, _, _ := e.admin("GET", path, "wrong"); code != 404 {
		t.Fatalf("틀린 토큰: %d", code)
	}
	code, out, raw := e.admin("GET", path, "test-admin-token")
	ms, _ := out["matches"].([]any)
	if code != 200 || len(ms) != 1 {
		t.Fatalf("찾음: %d %v", code, out)
	}
	m := ms[0].(map[string]any)
	if m["userId"].(float64) != float64(user) || m["linked"] != true || m["route"] != "google" || m["productId"] != e.oneTime || m["state"] != "paid" || m["purchaseId"].(float64) <= 0 {
		t.Fatalf("찾은 줄: %v", m)
	}
	if strings.Contains(raw, order) {
		t.Fatal("응답에 거래 ID나 입력한 번호가 들어 있음")
	}
	// 애플 원 거래 ID로도 찾는다(갱신 거래가 여럿이면 모두)
	orig := iapTestID(t, "orig")
	for i := 0; i < 2; i++ {
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases(route, transaction_id, original_id, user_id, product_id, kind, env, state, purchased_at)
			VALUES('apple', $1, $2, $3, $4, 'subscription', 'production', 'paid', now())`, fmt.Sprintf("%s-%d", orig, i), orig, user, e.plus); err != nil {
			t.Fatal(err)
		}
	}
	if _, out, _ = e.admin("GET", "/admin/iap/lookup?order="+orig, "test-admin-token"); len(out["matches"].([]any)) != 2 {
		t.Fatalf("원 거래 ID: %v", out)
	}
	// 구글 한 번 사는 상품은 영수증의 주문 번호(GPA.…)로도 찾는다. 응답에는 그 번호도 없다
	code, out, raw = e.admin("GET", "/admin/iap/lookup?order=GPA."+tok, "test-admin-token")
	if ms, _ = out["matches"].([]any); code != 200 || len(ms) != 1 || ms[0].(map[string]any)["userId"].(float64) != float64(user) || strings.Contains(raw, "GPA.") {
		t.Fatalf("구글 주문 번호: %d %v", code, out)
	}
	// 칸이 생기기 전에 들어온 줄(order_id NULL)은 같은 거래가 다시 제출되면 채워진다
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_purchases SET order_id=NULL WHERE route='google' AND transaction_id=$1", tok); err != nil {
		t.Fatal(err)
	}
	if code, _, _ = e.admin("GET", "/admin/iap/lookup?order=GPA."+tok, "test-admin-token"); code != 404 {
		t.Fatalf("비운 뒤: %d", code)
	}
	if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 {
		t.Fatalf("다시 제출: %d %v", code, body)
	}
	if code, _, _ = e.admin("GET", "/admin/iap/lookup?order=GPA."+tok, "test-admin-token"); code != 200 {
		t.Fatalf("다시 제출한 뒤: %d", code)
	}
	// 정확 일치만이다: 부분 문자열, 와일드카드 문자, 없는 주문 번호는 없음
	for _, q := range []string{"GPA." + tok + "x", "GPA.", order[:len(order)-1], "%25", "_"} {
		if code, _, _ = e.admin("GET", "/admin/iap/lookup?order="+q, "test-admin-token"); code != 404 {
			t.Fatalf("%q: %d", q, code)
		}
	}
	// 탈퇴로 계정 연결이 끊긴 거래는 찾되 연결 없음으로 구분한다
	if _, err := e.db.Exec(e.ctx, "UPDATE iap_purchases SET user_id=NULL WHERE user_id=$1 AND route='google'", user); err != nil {
		t.Fatal(err)
	}
	_, out, _ = e.admin("GET", path, "test-admin-token")
	ms, _ = out["matches"].([]any)
	if len(ms) != 1 || ms[0].(map[string]any)["linked"] != false || ms[0].(map[string]any)["userId"] != nil {
		t.Fatalf("연결 끊김: %v", out)
	}
	// 입력 검증: 없음, 너무 김, 공백·제어 문자, 한글
	long := strings.Repeat("a", iapLookupMax+1)
	for _, q := range []string{"", long, "a%20b", "a%0Ab", "%EA%B0%80"} {
		if code, _, _ = e.admin("GET", "/admin/iap/lookup?order="+q, "test-admin-token"); code != 400 {
			t.Fatalf("%q: %d", q, code)
		}
	}
	if code, _, _ = e.admin("GET", "/admin/iap/lookup", "test-admin-token"); code != 400 {
		t.Fatalf("order 없음: %d", code)
	}
}

// 운영자의 다시 묻기는 스토어의 답만 반영한다(이슈 #51). 환불 알림을 놓친 거래를 다시 물으면 환불로 닫힌다
func TestIAPAdminResync(t *testing.T) {
	e := newIAPEnv(t)
	token, user := e.user()
	tok := iapTestID(t, "resync")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
	e.submit(token, "google", e.oneTime, tok, false)
	var id int64
	if err := e.db.QueryRow(e.ctx, "SELECT id FROM iap_purchases WHERE user_id=$1 AND transaction_id=$2", user, tok).Scan(&id); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/admin/iap/purchases/%d/resync", id)
	if code, _, _ := e.admin("POST", path, "anything"); code != 404 {
		t.Fatalf("운영자 토큰 설정 없이: %d", code)
	}
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	state := func() string {
		t.Helper()
		var s string
		if err := e.db.QueryRow(e.ctx, "SELECT state FROM iap_purchases WHERE id=$1", id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// 스토어가 그대로면 바뀌는 것이 없다
	if code, out, _ := e.admin("POST", path, "test-admin-token"); code != 200 || state() != "paid" || out["purchase"].(map[string]any)["state"] != "paid" {
		t.Fatalf("그대로인 거래: %d %v", code, out)
	}
	// 스토어 조회가 실패하면 502이고 원장은 그대로다
	e.google.Err = errors.New("구글 장애")
	if code, _, _ := e.admin("POST", path, "test-admin-token"); code != 502 || state() != "paid" {
		t.Fatalf("스토어 장애: %d %s", code, state())
	}
	e.google.Err = nil
	// 스토어가 환불이라고 답하면 환불로 닫는다
	p := e.google.Purchases[tok]
	p.State = iap.StateRevoked
	e.google.Purchases[tok] = p
	code, out, raw := e.admin("POST", path, "test-admin-token")
	if code != 200 || state() != "revoked" || out["purchase"].(map[string]any)["state"] != "revoked" {
		t.Fatalf("환불된 거래: %d %v", code, out)
	}
	if strings.Contains(raw, tok) {
		t.Fatal("응답에 구매 토큰이 들어 있음")
	}
	if code, _, _ = e.admin("POST", "/admin/iap/purchases/999999999/resync", "test-admin-token"); code != 404 {
		t.Fatalf("없는 줄: %d", code)
	}
}

// 월별 대조용 집계(이슈 #37): 그 달에 산 것과 환불된 것을 상품별로 센다. 운영과 샌드박스는 섞이지 않고, 토큰이 없으면 없는 경로다
func TestIAPAdminMonthly(t *testing.T) {
	e := newIAPEnv(t)
	_, user := e.user()
	if code, _, _ := e.admin("GET", "/admin/iap/monthly?month=2031-01", "anything"); code != 404 {
		t.Fatalf("운영자 토큰 설정 없이: %d", code)
	}
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	// 다른 시험과 겹치지 않는 먼 달에 줄을 직접 넣는다(상품 ID도 이 시험의 것)
	prod := iapTestID(t, "monthly")
	add := func(env, state, at, revoked string, price any) {
		t.Helper()
		id := iapTestID(t, "m")
		var rev any
		if revoked != "" {
			rev = revoked
		}
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases(route, transaction_id, original_id, user_id, product_id, kind, env, state, purchased_at, revoked_at, currency, price_milli)
			VALUES('google', $1, $1, $2, $3, 'product', $4, $5, $6::timestamptz, $7::timestamptz, 'KRW', $8)`, id, user, prod, env, state, at, rev, price); err != nil {
			t.Fatal(err)
		}
	}
	add("production", "paid", "2031-01-01T00:00:00Z", "", 1000000)                        // 달의 첫 순간은 든다
	add("production", "revoked", "2031-01-20T10:00:00Z", "2031-02-03T00:00:00Z", 1000000) // 1월에 사고 2월에 환불
	add("production", "paid", "2031-01-31T23:59:59Z", "", nil)                            // 금액 없는 거래
	add("production", "paid", "2031-02-01T00:00:00Z", "", 1000000)                        // 다음 달의 첫 순간은 안 든다
	add("sandbox", "paid", "2031-01-10T00:00:00Z", "", 1000000)                           // 샌드박스는 운영 집계에 안 든다
	find := func(out map[string]any, key string) map[string]any {
		t.Helper()
		rows, _ := out[key].([]any)
		for _, x := range rows {
			if row := x.(map[string]any); row["product_id"] == prod {
				return row
			}
		}
		return nil
	}
	code, out, _ := e.admin("GET", "/admin/iap/monthly?month=2031-01", "test-admin-token")
	row := find(out, "bought")
	if code != 200 || row == nil || row["bought"] != 3.0 || row["refunded"] != 1.0 || row["no_price"] != 1.0 || row["consumer_total_milli"] != 2000000.0 || row["currency"] != "KRW" {
		t.Fatalf("1월 구매: %d %v", code, row)
	}
	if out["env"] != "production" || find(out, "refunded") != nil {
		t.Fatalf("1월에 환불된 것은 없어야 함: %v", out)
	}
	_, out, _ = e.admin("GET", "/admin/iap/monthly?month=2031-02", "test-admin-token")
	if row = find(out, "bought"); row == nil || row["bought"] != 1.0 {
		t.Fatalf("2월 구매: %v", row)
	}
	if row = find(out, "refunded"); row == nil || row["refunded"] != 1.0 {
		t.Fatalf("2월 환불: %v", row)
	}
	_, out, _ = e.admin("GET", "/admin/iap/monthly?month=2031-01&env=sandbox", "test-admin-token")
	if row = find(out, "bought"); row == nil || row["bought"] != 1.0 {
		t.Fatalf("샌드박스: %v", row)
	}
	for _, bad := range []string{"", "?month=2031", "?month=2031-13", "?month=2031-01&env=test"} {
		if code, _, _ = e.admin("GET", "/admin/iap/monthly"+bad, "test-admin-token"); code != 400 {
			t.Fatalf("잘못된 입력 %q: %d", bad, code)
		}
	}
}
