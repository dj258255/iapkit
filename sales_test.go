package iapkit

import (
	"testing"
	"time"

)

// 새 판매만 막기(IAP_SALES_PAUSED): 결제를 시작하는 길만 막는다.
// 이미 스토어에서 결제한 거래의 제출·구독 제출·환불 알림·가진 것 조회는 그대로다(제출을 거절하면 돈만 내고 못 받는다)
func TestIAPSalesPaused(t *testing.T) {
	e := newIAPEnv(t)
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	token, uid := e.user()

	// 막기 전에 결제창까지 간 거래(의도는 남겼고 스토어 결제는 끝남)
	paidBefore := e.oneTimeToken(token, 2026)
	e.google.Purchases["sp-1"] = e.oneTimePurchase("sp-1", paidBefore)
	if me := e.me(token); me["sales"] != true {
		t.Fatalf("평소에는 sales가 true: %v", me["sales"])
	}

	e.srv.SalesPaused = true
	if me := e.me(token); me["sales"] != false {
		t.Fatalf("막으면 sales가 false: %v", me["sales"])
	} else if len(me["products"].([]any)) == 0 {
		t.Fatal("막아도 상품 목록은 준다(가진 것을 보여 주려면 필요)")
	}
	code, body := e.call("POST", "/iap/intent", token, map[string]any{"target": "2026"})
	if code != 409 || errCode(body) != "iap_sales_paused" {
		t.Fatalf("결제 의도는 409 iap_sales_paused: %d %v", code, body)
	}
	var held int
	if err := e.db.QueryRow(e.ctx, "SELECT count(*) FROM iap_reservations WHERE user_id=$1 AND expires_at > now()", uid).Scan(&held); err != nil || held != 0 {
		t.Fatalf("거절한 의도가 상한을 잡으면 안 됨: %d %v", held, err)
	}

	// 이미 결제한 거래는 받는다
	if code, body = e.submitYear(token, "google", e.oneTime, "sp-1", 2026); code != 200 || body["status"] != "granted" {
		t.Fatalf("막기 전에 결제한 거래는 지급: %d %v", code, body)
	}
	// 구독(의도를 거치지 않는다)도 스토어에서 결제가 끝났으면 받는다
	e.apple.Purchases["sp-sub"] = e.subscription("sp-sub", "sp-sub", e.accountToken(token), time.Now().Add(24*time.Hour))
	if code, body = e.submit(token, "apple", e.plus, "sp-sub", false); code != 200 || body["status"] != "granted" {
		t.Fatalf("결제가 끝난 구독은 지급: %d %v", code, body)
	}
	if me := e.me(token); !plusIn(me) || unitsIn(me, 2026) != 2 {
		t.Fatalf("가진 것은 그대로 보인다: %v", me)
	}
	// 운영자 화면에 상태가 보인다
	if code, stats, _ := e.admin("GET", "/admin/iap/stats", "test-admin-token"); code != 200 || stats["salesPaused"] != true {
		t.Fatalf("stats.salesPaused: %d %v", code, stats["salesPaused"])
	}

	// 다시 열면 의도가 된다
	e.srv.SalesPaused = false
	if code, body = e.call("POST", "/iap/intent", token, map[string]any{"target": "2027"}); code != 200 {
		t.Fatalf("다시 열면 결제 의도: %d %v", code, body)
	}
}

func TestEnvOn(t *testing.T) {
	for v, want := range map[string]bool{"1": true, " TRUE ": true, "on": true, "yes": true, "": false, "0": false, "off": false, "no": false} {
		if envOn(v) != want {
			t.Fatalf("envOn(%q) = %v", v, !want)
		}
	}
}
