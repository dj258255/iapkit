package iapkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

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

// 운영 화면용 조회(전체 장부, 날짜별, 구독 현황, 알림 목록). 읽기만 하고, 구매 토큰과 거래 ID는 응답에 없다
func TestIAPAdminLedger(t *testing.T) {
	e := newIAPEnv(t)
	_, user := e.user()
	for _, p := range []string{"/admin/iap/purchases", "/admin/iap/daily", "/admin/iap/subscriptions", "/admin/iap/notifications"} {
		if code, _, _ := e.admin("GET", p, "anything"); code != 404 {
			t.Fatalf("운영자 토큰 설정 없이 %s: %d", p, code)
		}
	}
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	const tok = "test-admin-token"
	prod := iapTestID(t, "ledger")
	secret := iapTestID(t, "secret-tx")
	add := func(n int, env, state, at, revoked string, price any) {
		t.Helper()
		var rev any
		if revoked != "" {
			rev = revoked
		}
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases(route, transaction_id, original_id, user_id, product_id, kind, env, state, purchased_at, revoked_at, currency, price_milli, confirmed_at)
			VALUES('google', $1, $1, $2, $3, 'product', $4, $5, $6::timestamptz, $7::timestamptz, 'KRW', $8, now())`, fmt.Sprintf("%s-%d", secret, n), user, prod, env, state, at, rev, price); err != nil {
			t.Fatal(err)
		}
	}
	add(1, "production", "paid", "2033-03-01T10:00:00Z", "", 1000000)
	add(2, "production", "revoked", "2033-03-01T20:00:00Z", "2033-03-05T00:00:00Z", 1000000) // 한국 날짜로는 3월 2일
	add(3, "production", "paid", "2033-03-03T00:00:00Z", "", nil)
	add(4, "sandbox", "paid", "2033-03-02T00:00:00Z", "", 1000000)
	q := "/admin/iap/purchases?product=" + prod
	code, out, raw := e.admin("GET", q, tok)
	items, _ := out["items"].([]any)
	if code != 200 || len(items) != 3 || out["total"] != 3.0 || out["next"] != nil || strings.Contains(raw, secret) {
		t.Fatalf("장부: %d %v", code, out)
	}
	if first := items[0].(map[string]any); !iapSameTime(first["purchasedAt"], "2033-03-03T00:00:00Z") || first["priceMilli"] != nil || first["archived"] != false {
		t.Fatalf("늦게 산 것이 먼저: %v", first)
	}
	sums := out["sums"].([]any)[0].(map[string]any)
	if sums["currency"] != "KRW" || sums["count"] != 3.0 || sums["refunded"] != 1.0 || sums["consumer_total_milli"] != 2000000.0 {
		t.Fatalf("합계: %v", sums)
	}
	// 쪽 넘김: 한 줄씩 끝까지. 합계는 쪽과 관계없이 조건 전체다
	seen := 0
	next := ""
	for i := 0; i < 5; i++ {
		_, out, _ = e.admin("GET", q+"&limit=1"+next, tok)
		seen += len(out["items"].([]any))
		if out["total"] != 3.0 {
			t.Fatalf("쪽마다 합계가 같아야 함: %v", out["total"])
		}
		n, _ := out["next"].(map[string]any)
		if n == nil {
			break
		}
		next = fmt.Sprintf("&beforeAt=%s&beforeId=%.0f", url.QueryEscape(n["at"].(string)), n["id"])
	}
	if seen != 3 {
		t.Fatalf("쪽 넘김으로 본 줄: %d", seen)
	}
	for path, want := range map[string]float64{"&state=revoked": 1, "&env=sandbox": 1, "&env=all": 4, "&issue=no_price": 1, "&from=2033-03-02T00:00:00Z": 1, "&to=2033-03-01T15:00:00Z": 1, "&route=apple": 0} {
		if _, out, _ = e.admin("GET", q+path, tok); out["total"] != want {
			t.Fatalf("조건 %s: %v, 기대 %v", path, out["total"], want)
		}
	}
	for _, path := range []string{"&env=prod", "&state=x", "&issue=x", "&from=2033-03-02", "&limit=0", "&limit=501", "&beforeAt=x", "&archived=2"} {
		if code, _, _ = e.admin("GET", q+path, tok); code != 400 {
			t.Fatalf("틀린 조건 %s: %d", path, code)
		}
	}
	// 날짜별: 한국 시간으로 끊으면 3월 1일 20시(UTC) 거래는 3월 2일이다
	day := func(out map[string]any, key, date string) map[string]any {
		rows, _ := out[key].([]any)
		for _, x := range rows {
			if row := x.(map[string]any); row["date"] == date {
				return row
			}
		}
		return nil
	}
	rng := "from=2033-03-01T00:00:00Z&to=2033-03-10T00:00:00Z"
	code, out, _ = e.admin("GET", "/admin/iap/daily?tz=Asia/Seoul&"+rng, tok)
	if d := day(out, "bought", "2033-03-02"); code != 200 || d == nil || d["count"] != 1.0 || d["products"] != 1.0 || d["consumer_total_milli"] != 1000000.0 {
		t.Fatalf("한국 날짜 3월 2일: %d %v", code, out)
	}
	if d := day(out, "refunded", "2033-03-05"); d == nil || d["count"] != 1.0 {
		t.Fatalf("환불된 날: %v", out["refunded"])
	}
	_, out, _ = e.admin("GET", "/admin/iap/daily?"+rng, tok)
	if d := day(out, "bought", "2033-03-01"); d == nil || d["count"] != 2.0 || out["tz"] != "UTC" {
		t.Fatalf("UTC 3월 1일: %v", out)
	}
	if code, _, _ = e.admin("GET", "/admin/iap/daily?tz=Nowhere/City", tok); code != 400 {
		t.Fatalf("틀린 시간대: %d", code)
	}
	// 구독 현황: 줄을 직접 넣고 늘어난 만큼을 본다(다른 시험의 줄이 섞여 있다)
	count := func(show string) (map[string]any, int) {
		_, out, _ := e.admin("GET", "/admin/iap/subscriptions?env=sandbox&limit=500&show="+show, tok)
		n := 0
		for _, x := range out["items"].([]any) {
			if x.(map[string]any)["productId"] == prod {
				n++
			}
		}
		return out["summary"].(map[string]any), n
	}
	before, _ := count("")
	sub := func(n int, state, expires string, renew bool, grace any) {
		t.Helper()
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew, grace_until)
			VALUES('apple', $1, $2, $3, 'sandbox', $4, now() + $5::interval, $6, now() + $7::interval)`, fmt.Sprintf("%s-s%d", secret, n), user, prod, state, expires, renew, grace); err != nil {
			t.Fatal(err)
		}
	}
	sub(1, "paid", "20 days", true, nil)
	sub(2, "paid", "3 days", false, nil)      // 해지 예약, 7일 안에 끝남
	sub(3, "paid", "-1 days", true, "2 days") // 유예 중
	sub(4, "inactive", "-5 days", false, nil) // 끝남
	sub(5, "revoked", "10 days", false, nil)  // 환불로 회수
	after, all := count("")
	diff := func(k string) float64 { return after[k].(float64) - before[k].(float64) }
	if all != 5 || diff("total") != 5 || diff("active") != 3 || diff("autoRenewOff") != 1 || diff("inGrace") != 1 || diff("expiring7Days") != 1 || diff("ended") != 1 || diff("revoked") != 1 {
		t.Fatalf("구독 현황: 목록 %d, %v -> %v", all, before, after)
	}
	for show, want := range map[string]int{"active": 3, "cancelling": 1, "grace": 1, "ended": 1, "revoked": 1, "retry": 0} {
		if _, n := count(show); n != want {
			t.Fatalf("구독 목록 %s: %d, 기대 %d", show, n, want)
		}
	}
	_, out, raw = e.admin("GET", "/admin/iap/subscriptions?env=sandbox", tok)
	if strings.Contains(raw, secret) || len(out["monthly"].([]any)) == 0 || len(out["byProduct"].([]any)) == 0 {
		t.Fatalf("구독 응답: %v", raw)
	}
	if code, _, _ = e.admin("GET", "/admin/iap/subscriptions?show=x", tok); code != 400 {
		t.Fatalf("틀린 show: %d", code)
	}
	// 알림 목록: 원문과 오류 문구는 나가지 않는다
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_notifications(route, notification_id, kind, payload, result, error, received_at)
		VALUES('google', $1, 'TEST_KIND', 'secret-payload', 'failed', $2, '2033-03-04T00:00:00Z')`, secret+"-n", "bad "+secret); err != nil {
		t.Fatal(err)
	}
	code, out, raw = e.admin("GET", "/admin/iap/notifications?result=failed&from=2033-03-01T00:00:00Z&to=2033-03-10T00:00:00Z", tok)
	items, _ = out["items"].([]any)
	if code != 200 || len(items) != 1 || items[0].(map[string]any)["hasError"] != true || strings.Contains(raw, "secret") {
		t.Fatalf("알림 목록: %d %v", code, raw)
	}
	if c := out["counts"].([]any)[0].(map[string]any); c["result"] != "failed" || c["count"] != 1.0 {
		t.Fatalf("알림 결과별 수: %v", out["counts"])
	}
	if code, _, _ = e.admin("GET", "/admin/iap/notifications?result=x", tok); code != 400 {
		t.Fatalf("틀린 result: %d", code)
	}
}

// iapSameTime은 응답의 시각 글자가 want와 같은 순간인지 본다(DB 연결의 시간대에 따라 표기가 달라진다)
func iapSameTime(got any, want string) bool {
	g, err := time.Parse(time.RFC3339Nano, fmt.Sprint(got))
	w, err2 := time.Parse(time.RFC3339, want)
	return err == nil && err2 == nil && g.Equal(w)
}
