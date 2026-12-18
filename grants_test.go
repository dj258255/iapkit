package iapkit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

// grantCall은 운영자 경로를 본문과 함께 부른다
func (e *iapEnv) grantCall(method, path, admin string, body any) (int, map[string]any) {
	e.t.Helper()
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	if admin != "" {
		req.Header.Set("X-Admin-Token", admin)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func hasEntitlement(me map[string]any, name string) bool {
	list, _ := me["entitlements"].([]any)
	for _, v := range list {
		if v == name {
			return true
		}
	}
	return false
}

// 운영자 지급: 스토어 결제 없이 권한이 생기고, 기한 · 회수 · 다시 주기가 권한에 바로 반영된다. 거래 · 장부에는 들어가지 않는다
func TestIAPAdminGrants(t *testing.T) {
	e := newIAPEnv(t)
	const admin = "test-admin-token"
	t.Setenv("ADMIN_TOKEN", admin)
	token, user := e.user()
	path := fmt.Sprintf("/admin/iap/users/%d/grants", user)
	in30 := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)

	// 운영자만. 토큰이 없으면 없는 경로다
	if code, _ := e.grantCall("POST", path, "", map[string]any{"entitlement": "plus", "reason": "x"}); code != 404 {
		t.Fatalf("토큰 없이: %d", code)
	}
	// 잘못된 요청: 사유 없음, 지난 기한, 10년 넘는 기한, 날짜 모양이 아님, 사유가 너무 김
	long := string(bytes.Repeat([]byte("가"), iapGrantReasonMax+1))
	for _, body := range []map[string]any{
		{"entitlement": "plus", "reason": " "},
		{"entitlement": "plus", "reason": "x", "expiresAt": time.Now().Add(-time.Hour).Format(time.RFC3339)},
		{"entitlement": "plus", "reason": "x", "expiresAt": time.Now().AddDate(11, 0, 0).Format(time.RFC3339)},
		{"entitlement": "plus", "reason": "x", "expiresAt": "2027-01-01"},
		{"entitlement": "plus", "reason": long},
		{"entitlement": "", "reason": "x"},
	} {
		if code, out := e.grantCall("POST", path, admin, body); code != 400 {
			t.Fatalf("%v: %d %v", body, code, out)
		}
	}
	// 상품 목록에 없는 권한, 없는 사용자
	if code, out := e.grantCall("POST", path, admin, map[string]any{"entitlement": "plsu", "reason": "x"}); code != 422 || out["error"].(map[string]any)["code"] != "iap_grant_unknown" {
		t.Fatalf("모르는 권한: %d %v", code, out)
	}
	if code, _ := e.grantCall("POST", "/admin/iap/users/999999999/grants", admin, map[string]any{"entitlement": "plus", "reason": "x"}); code != 404 {
		t.Fatalf("없는 사용자: %d", code)
	}
	if me := e.me(token); hasEntitlement(me, "plus") || len(me["grants"].([]any)) != 0 {
		t.Fatalf("주기 전: %v", me)
	}

	// 30일 지급 → /iap/me에 권한과 지급이 보인다. 사유와 준 사람은 사용자에게 보이지 않는다
	code, out := e.grantCall("POST", path, admin, map[string]any{"entitlement": "plus", "reason": "운영진", "expiresAt": in30})
	if code != 201 || len(out["replaced"].([]any)) != 0 {
		t.Fatalf("지급: %d %v", code, out)
	}
	first := out["grant"].(map[string]any)
	if first["active"] != true || first["reason"] != "운영진" || first["granted_by"] != iapAdminDefaultName {
		t.Fatalf("지급 줄: %v", first)
	}
	me := e.me(token)
	grants := me["grants"].([]any)
	if !hasEntitlement(me, "plus") || len(grants) != 1 || me["subscription"] != nil {
		t.Fatalf("지급 뒤: %v", me)
	}
	g := grants[0].(map[string]any)
	if g["entitlement"] != "plus" || g["expiresAt"] != in30 || g["reason"] != nil || g["granted_by"] != nil {
		t.Fatalf("사용자에게 보이는 지급: %v", g)
	}
	if list, err := e.srv.Entitlements(e.ctx, user); err != nil || len(list) != 1 || list[0] != "plus" {
		t.Fatalf("Entitlements: %v %v", list, err)
	}

	// 다시 주면 앞의 것을 닫고 새로 연다(기한 없음으로 바꾸기). 유효한 지급은 늘 하나다
	code, out = e.grantCall("POST", path, admin, map[string]any{"entitlement": "plus", "reason": "기한 없앰", "expiresAt": nil})
	if code != 201 || len(out["replaced"].([]any)) != 1 || out["replaced"].([]any)[0] != first["id"] {
		t.Fatalf("다시 주기: %d %v", code, out)
	}
	second := out["grant"].(map[string]any)
	if g := e.me(token)["grants"].([]any); len(g) != 1 || g[0].(map[string]any)["expiresAt"] != nil {
		t.Fatalf("기한 없음: %v", g)
	}

	// 운영자 화면: 사용자 상세에는 닫힌 것까지, 목록에는 유효한 것만
	_, detail, _ := e.admin("GET", fmt.Sprintf("/admin/iap/users/%d", user), admin)
	if rows := detail["grants"].([]any); len(rows) != 2 || rows[0].(map[string]any)["active"] != true || rows[1].(map[string]any)["revoked_at"] == nil {
		t.Fatalf("사용자 상세: %v", detail["grants"])
	}
	_, list, _ := e.admin("GET", "/admin/iap/grants", admin)
	found := 0
	for _, r := range list["grants"].([]any) {
		if r.(map[string]any)["user_id"] == float64(user) {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("유효한 지급 목록: %v", list)
	}

	// 회수 → 권한이 바로 사라진다. 두 번 회수해도 같다. 없는 번호는 404
	revoke := fmt.Sprintf("/admin/iap/grants/%v/revoke", second["id"])
	if code, out = e.grantCall("POST", revoke, admin, nil); code != 200 || out["already"] != nil || out["grant"].(map[string]any)["active"] != false {
		t.Fatalf("회수: %d %v", code, out)
	}
	if code, out = e.grantCall("POST", revoke, admin, nil); code != 200 || out["already"] != true {
		t.Fatalf("다시 회수: %d %v", code, out)
	}
	if code, _ = e.grantCall("POST", "/admin/iap/grants/999999999/revoke", admin, nil); code != 404 {
		t.Fatalf("없는 지급: %d", code)
	}
	if me := e.me(token); hasEntitlement(me, "plus") || len(me["grants"].([]any)) != 0 {
		t.Fatalf("회수 뒤: %v", me)
	}

	// 기한이 지난 지급은 권한이 없다(줄은 남는다)
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_grants(user_id, entitlement, expires_at, reason, granted_by, created_at)
		VALUES($1, 'plus', now() - interval '1 hour', '지난 것', 'admin', now() - interval '2 days')`, user); err != nil {
		t.Fatal(err)
	}
	if me := e.me(token); hasEntitlement(me, "plus") {
		t.Fatalf("기한 지난 지급: %v", me)
	}

	// 돈이 오가지 않았다: 거래 · 장부 · 구독 줄이 없다
	var n int
	if err := e.db.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM iap_purchases WHERE user_id=$1) + (SELECT count(*) FROM iap_subscriptions WHERE user_id=$1)`, user).Scan(&n); err != nil || n != 0 {
		t.Fatalf("거래 · 구독 줄: %d %v", n, err)
	}
}

// 스토어 구독과 지급이 겹쳐도 권한 이름은 하나다. 지급을 회수해도 구독이 있으면 권한이 남는다
func TestIAPGrantWithSubscription(t *testing.T) {
	e := newIAPEnv(t)
	const admin = "test-admin-token"
	t.Setenv("ADMIN_TOKEN", admin)
	token, user := e.user()
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, e.accountToken(token), time.Now().UTC().Add(10*24*time.Hour).Truncate(time.Second))
	if code, body := e.submit(token, "apple", e.plus, txn, false); code != 200 {
		t.Fatalf("구독: %d %v", code, body)
	}
	code, out := e.grantCall("POST", fmt.Sprintf("/admin/iap/users/%d/grants", user), admin, map[string]any{"entitlement": "plus", "reason": "보상"})
	if code != 201 {
		t.Fatalf("지급: %d %v", code, out)
	}
	me := e.me(token)
	if list := me["entitlements"].([]any); len(list) != 1 || list[0] != "plus" || me["subscription"] == nil {
		t.Fatalf("겹친 권한: %v", me)
	}
	if code, _ = e.grantCall("POST", fmt.Sprintf("/admin/iap/grants/%v/revoke", out["grant"].(map[string]any)["id"]), admin, nil); code != 200 {
		t.Fatalf("회수: %d", code)
	}
	if !hasEntitlement(e.me(token), "plus") {
		t.Fatal("구독이 있는데 권한이 사라짐")
	}
}
