package iapkit

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 다른 앱의 규칙으로도 결제가 돈다(결제 키트). 대상이 없는 상품(계정 전체에 붙음)을 판다.
//   - 상한이 없으면: 예약 없이 값만 주고, 살 때마다 수량이 쌓인다
//   - 상한이 있으면: 대상이 없어도 계정 하나의 상한으로 예약·넘김 환불이 똑같이 돈다
func TestIAPRulesWithoutTarget(t *testing.T) {
	e := newIAPEnv(t)
	e.srv.IAPRules = Rules{} // 대상 없음, 상한 없음, 기본 문구
	token, _ := e.user()

	// 대상을 보내면 받지 않는다(이 앱에는 대상이 없다)
	if code, _ := e.call("POST", "/iap/intent", token, map[string]any{"target": "2026"}); code != 400 {
		t.Fatalf("대상 없는 앱에 대상: %d", code)
	}
	code, body := e.call("POST", "/iap/intent", token, map[string]any{})
	if code != 200 || body["token"] == nil || body["target"] != "" || body["reservation"] != nil {
		t.Fatalf("상한 없는 값 받기: %d %v", code, body)
	}
	acct := body["token"].(string)
	buy := func(target string) (int, map[string]any) {
		t.Helper()
		id := iapTestID(t, "tok")
		e.google.Purchases[id] = e.oneTimePurchase(id, acct)
		return e.call("POST", "/iap/purchases", token, map[string]any{"route": "google", "productId": e.oneTime, "proof": id, "target": target})
	}
	for i, want := range []float64{2, 4, 6} {
		code, body = buy("")
		units, _ := body["unitsByTarget"].(map[string]any)
		if code != 200 || body["target"] != "" || units[""] != want || body["overCap"] != nil || body["capPerTarget"] != float64(0) {
			t.Fatalf("%d번째 구매: %d %v", i+1, code, body)
		}
	}
	if code, _ = buy("2026"); code != 400 {
		t.Fatalf("제출에 대상: %d", code)
	}
	// 결제 의도 없이 산 거래도 대상 없는 상품으로 받는다(대상을 모르는 거래가 생기지 않는다)
	id := iapTestID(t, "plain")
	e.google.Purchases[id] = e.oneTimePurchase(id, e.accountToken(token))
	if code, body = e.submit(token, "google", e.oneTime, id, false); code != 200 || body["target"] != "" {
		t.Fatalf("결제 의도 없이 산 거래: %d %v", code, body)
	}

	// 상한 3: 2 + 2는 넘는다. 계정 하나가 대상 하나('')다
	e.srv.IAPRules = Rules{Cap: 3, Hold: testRules.Hold}
	other, _ := e.user()
	code, body = e.call("POST", "/iap/intent", other, map[string]any{"units": 2})
	if code != 200 || body["reservation"] == nil {
		t.Fatalf("상한 있는 값 받기: %d %v", code, body)
	}
	acct = body["token"].(string)
	e.release(other, body)
	token = other
	if code, body = buy(""); code != 200 || body["overCap"] != nil {
		t.Fatalf("상한 안: %d %v", code, body)
	}
	if code, body = e.call("POST", "/iap/intent", other, map[string]any{"units": 2}); code != 409 || errCode(body) != "iap_cap_full" ||
		body["error"].(map[string]any)["message"] != DefaultMessages["iap_cap_too_many"] {
		t.Fatalf("남은 수량보다 많음(기본 문구): %d %v", code, body)
	}
	if code, body = buy(""); code != 200 || body["overCap"] != true {
		t.Fatalf("예약을 지나쳐 넘게 산 거래: %d %v", code, body)
	}
	if units, _ := body["unitsByTarget"].(map[string]any); units[""] != float64(2) {
		t.Fatalf("넘은 거래는 세지 않음: %v", body)
	}
}

// Hold를 주지 않은 앱도 결제 중 예약이 5분 산다(0이면 만들자마자 끝나 상한을 지키지 못한다)
func TestIAPRulesHoldDefault(t *testing.T) {
	if got := (Rules{}).hold(); got != 5*time.Minute {
		t.Fatalf("기본 5분, got %v", got)
	}
	if got := (Rules{Hold: time.Minute}).hold(); got != time.Minute {
		t.Fatalf("준 값을 쓴다, got %v", got)
	}
}

// 공통 오류(로그인 필요 등)의 문구도 Rules.Messages로 바꿀 수 있고, 주지 않으면 기본 문구다
func TestIAPRulesCommonMessages(t *testing.T) {
	read := func(r Rules, err error) string {
		w := httptest.NewRecorder()
		r.fail(w, err)
		var body map[string]map[string]string
		if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
			t.Fatal(e)
		}
		return body["error"]["message"]
	}
	if got := read(Rules{}, unauthorized); got != "로그인이 필요해요" {
		t.Fatalf("기본 문구: %q", got)
	}
	if got := read(Rules{Messages: map[string]string{"unauthorized": "Sign in required"}}, unauthorized); got != "Sign in required" {
		t.Fatalf("바꾼 문구: %q", got)
	}
}

// 공통 오류의 상태 코드와 코드 값은 앱과의 약속이다(앱은 상태 코드로 거래를 끝낼지 다시 낼지 정한다).
// 문구를 설정으로 바꿀 수 있게 한 뒤에도(PR #73) 이 둘은 바뀌지 않아야 한다. 문구를 바꿔도 마찬가지다
func TestIAPCommonErrorContract(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"잘못된 요청", bad, 400, "bad_request"},
		{"로그인 없음", unauthorized, 401, "unauthorized"},
		{"없는 것", notFound, 404, "not_found"},
		{"줄 없음(DB)", pgx.ErrNoRows, 404, "not_found"},
		{"제약 위반(DB)", &pgconn.PgError{Code: "23505"}, 400, "bad_request"},
		{"잠금 대기 초과", &pgconn.PgError{Code: "55P03"}, 503, "iap_busy"},
		{"문장 시간 초과", &pgconn.PgError{Code: "57014"}, 503, "iap_busy"},
		{"교착", &pgconn.PgError{Code: "40P01"}, 503, "iap_busy"},
		{"감싼 오류도 같다", fmt.Errorf("제출: %w", &pgconn.PgError{Code: "55P03"}), 503, "iap_busy"},
		{"모르는 오류", errors.New("boom"), 500, "internal_error"},
		{"스토어 꺼짐", keyedError{409, "iap_store_off", "iap_store_off"}, 409, "iap_store_off"},
	}
	for _, rules := range []Rules{{}, {Messages: map[string]string{"bad_request": "x", "unauthorized": "x", "not_found": "x", "iap_busy": "x", "internal_error": "x", "iap_store_off": "x"}}} {
		for _, c := range cases {
			w := httptest.NewRecorder()
			rules.fail(w, c.err)
			var body map[string]map[string]string
			if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
				t.Fatal(e)
			}
			if w.Code != c.status || body["error"]["code"] != c.code || body["error"]["message"] == "" {
				t.Fatalf("%s: %d %v (기대 %d %s)", c.name, w.Code, body["error"], c.status, c.code)
			}
		}
	}
}

// 한국어·영어 기본 문구 묶음의 키가 같고 비어 있지 않다. Locale 기본(빈 값)은 한국어 그대로다
func TestIAPDefaultMessagesLocales(t *testing.T) {
	for k := range DefaultMessages {
		if DefaultMessagesEN[k] == "" {
			t.Errorf("영어 묶음에 %q 없음", k)
		}
	}
	for k, v := range DefaultMessagesEN {
		if v == "" || DefaultMessages[k] == "" {
			t.Errorf("한국어 묶음에 %q 없음 또는 빈 문구", k)
		}
	}
	for k := range DefaultMessages {
		if got := (Rules{}).message(k); got != DefaultMessages[k] {
			t.Errorf("기본 Locale이 한국어가 아님: %q", k)
		}
		if got := (Rules{Locale: "ko"}).message(k); got != DefaultMessages[k] {
			t.Errorf("ko: %q", k)
		}
		if got := (Rules{Locale: "fr"}).message(k); got != DefaultMessages[k] {
			t.Errorf("모르는 Locale은 한국어: %q", k)
		}
		if got := (Rules{Locale: "en"}).message(k); got != DefaultMessagesEN[k] {
			t.Errorf("en: %q", k)
		}
	}
	// 앱이 준 문구가 영어 묶음보다 앞선다
	if got := (Rules{Locale: "en", Messages: map[string]string{"unauthorized": "x"}}).message("unauthorized"); got != "x" {
		t.Errorf("Messages 우선 아님: %q", got)
	}
}
