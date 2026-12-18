package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestParseIDKind(t *testing.T) {
	for in, want := range map[string]bool{"": false, "bigint": false, "BIGINT": false, "uuid": true, " UUID ": true} {
		k, err := parseIDKind(in)
		if err != nil || k.uuid != want {
			t.Fatalf("%q → %v %v", in, k, err)
		}
	}
	if _, err := parseIDKind("text"); err == nil {
		t.Fatal("text를 받았다")
	}
	u := idKind{uuid: true}
	for s, ok := range map[string]bool{
		"6f9619ff-8b86-d011-b42d-00cf4fc964ff":   true,
		"6F9619FF-8B86-D011-B42D-00CF4FC964FF":   true, // 대문자는 소문자로 맞춘다
		"6f9619ff8b86d011b42d00cf4fc964ff":       false,
		"{6f9619ff-8b86-d011-b42d-00cf4fc964ff}": false,
		"00000000-0000-0000-0000-000000000000":   false,
		"7":                                      false,
		"":                                       false,
	} {
		if _, got := u.parse(s); got != ok {
			t.Fatalf("UUID %q → %v", s, got)
		}
	}
	if v, _ := u.parse("6F9619FF-8B86-D011-B42D-00CF4FC964FF"); v != "6f9619ff-8b86-d011-b42d-00cf4fc964ff" {
		t.Fatalf("소문자로 맞추지 않았다: %v", v)
	}
	if _, ok := (idKind{}).parse("6f9619ff-8b86-d011-b42d-00cf4fc964ff"); ok {
		t.Fatal("BIGINT 설정이 UUID를 받았다")
	}
}

// IAPKIT_USER_ID_TYPE=UUID: 키트 테이블·단독 서버 테이블이 UUID로 생기고, 앱 흐름과 /v1 경로, 삭제가 UUID 번호로 돈다(#99)
func TestStandaloneUUID(t *testing.T) {
	cfg := fakeCfg()
	cfg.IDs = idKind{uuid: true}
	e := newEnv(t, cfg)
	const id = "6f9619ff-8b86-d011-b42d-00cf4fc964ff"
	upper := strings.ToUpper(id)

	for table, col := range map[string]string{"users": "id", "iap_purchases": "user_id", "iap_account_tokens": "user_id", "iapsrv_spends": "user_id", "iapsrv_deleted_users": "id"} {
		if n := e.count(`SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2 AND data_type = 'uuid'`, table, col); n != 1 {
			t.Fatalf("%s.%s가 uuid가 아니다", table, col)
		}
	}
	if code, _ := e.call("GET", "/iap/me", app("7"), nil); code != http.StatusBadRequest {
		t.Fatalf("UUID 설정에서 정수 번호 %d", code)
	}
	// 헤더는 대문자, 경로는 소문자: 같은 사용자다
	code, me := e.call("GET", "/iap/me", app(upper), nil)
	token, _ := me["accountToken"].(string)
	if code != 200 || token == "" {
		t.Fatalf("/iap/me %d %v", code, me)
	}
	e.call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "sub-u", "productId": "com.example.pro", "accountToken": token, "days": 30})
	e.call("POST", "/dev/fake-purchase", app(""), map[string]any{"id": "coin-u", "productId": "com.example.coins.100", "accountToken": token})
	for _, p := range [][2]string{{"com.example.pro", "sub-u"}, {"com.example.coins.100", "coin-u"}} {
		if code, b := e.call("POST", "/iap/purchases", app(id), map[string]any{"route": "apple", "productId": p[0], "proof": p[1]}); code != 200 {
			t.Fatalf("제출 %s %d %v", p[1], code, b)
		}
	}
	if code, ent := e.call("GET", "/v1/users/"+upper+"/entitlements", app(""), nil); code != 200 || len(ent["entitlements"].([]any)) != 1 {
		t.Fatalf("entitlements %d %v", code, ent)
	}
	if code, b := e.call("POST", "/v1/users/"+id+"/spend", app(""), map[string]any{"amount": 30, "key": "o1"}); code != 200 || b["left"] != float64(70) {
		t.Fatalf("spend %d %v", code, b)
	}
	if code, u := e.call("GET", "/v1/users/"+id+"/units", app(""), nil); code != 200 || u["left"] != float64(70) {
		t.Fatalf("units %d %v", code, u)
	}
	if code, _ := e.call("GET", "/v1/users/7/units", app(""), nil); code != http.StatusBadRequest {
		t.Fatalf("경로의 정수 번호 %d", code)
	}
	if n := e.count(`SELECT count(*) FROM iap_events WHERE user_id = $1`, id); n == 0 {
		t.Fatal("이벤트의 사용자 번호가 UUID 글자가 아니다")
	}
	// 삭제: 204, 지운 번호는 410, 쓴 기록은 주인 없이 남는다
	if code, _ := e.call("DELETE", "/v1/users/"+upper, app(""), nil); code != http.StatusNoContent {
		t.Fatalf("DELETE %d", code)
	}
	if code, b := e.call("GET", "/iap/me", app(id), nil); code != http.StatusGone || b["error"] != "iap_user_deleted" {
		t.Fatalf("지운 번호 %d %v", code, b)
	}
	if n := e.count(`SELECT count(*) FROM iapsrv_spends WHERE user_id IS NULL`); n != 1 {
		t.Fatalf("주인 없는 쓴 기록 %d건", n)
	}
	if n := e.count(`SELECT count(*) FROM iapsrv_deleted_users WHERE id = $1`, id); n != 1 {
		t.Fatal("삭제 기록이 없다")
	}
}

// BIGINT로 만든 DB를 UUID 설정으로 켜면(또는 반대로) 켜지 않는다
func TestUserIDTypeMismatch(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if _, _, err := build(ctx, db, fakeCfg(), fakeStores(appID)); err != nil {
		t.Fatal(err)
	}
	cfg := fakeCfg()
	cfg.IDs = idKind{uuid: true}
	_, _, err := build(ctx, db, cfg, fakeStores(appID))
	if err == nil || !strings.Contains(err.Error(), "바꿀 수 없다") {
		t.Fatalf("종류가 다른 DB로 켜졌다: %v", err)
	}
}
