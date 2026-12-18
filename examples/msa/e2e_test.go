package msa

// MSA compose 시험(이슈 #103, docs/roadmap.md 2단계 끝 기준). docker-compose.yaml을 띄운 뒤 MSA_E2E=1로 돈다.
//
//	구매 → 이벤트 → 주문 서비스 셋(꺼내 가기, 웹훅, Kafka)의 권한 캐시 무효화
//	→ 주문 서비스를 모두 죽인 채 권한이 바뀜 → 다시 켜면 이어 받음(처음부터 다시 받지 않음)
//	→ 사용자 서비스가 계정을 지움 → 결제 쪽 410, 주문 서비스 캐시 무효화
//
// 요청 ID(X-Request-Id)가 앱 서버 → 단독 서버 → 이벤트 → 주문 서비스까지 같은 값으로 가는지도 본다.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"testing"
	"time"
)

var (
	appURL    = env("MSA_APP_URL", "http://127.0.0.1:18081")
	serverURL = env("MSA_SERVER_URL", "http://127.0.0.1:18080")
	orders    = map[string]string{
		"orders-pull":    env("MSA_ORDERS_PULL_URL", "http://127.0.0.1:18082"),
		"orders-webhook": env("MSA_ORDERS_WEBHOOK_URL", "http://127.0.0.1:18083"),
		"orders-kafka":   env("MSA_ORDERS_KAFKA_URL", "http://127.0.0.1:18084"),
	}
	names = []string{"orders-pull", "orders-webhook", "orders-kafka"}
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type event struct {
	ID, UserID, Reason, RequestID string
}

func TestMSA(t *testing.T) {
	if os.Getenv("MSA_E2E") != "1" {
		t.Skip("MSA_E2E=1과 docker compose up이 있어야 한다")
	}
	admin := os.Getenv("IAPKIT_ADMIN_SECRET")
	if admin == "" {
		t.Fatal("IAPKIT_ADMIN_SECRET이 없다(compose에 준 값)")
	}
	waitHealthy(t, append([]string{appURL, serverURL}, values(orders)...)...)
	// 중계기·웹훅은 처음 켤 때 그때의 끝에서 시작한다. 둘의 커서 줄이 생긴 뒤에 시작한다
	eventually(t, 60*time.Second, "중계기와 웹훅 커서", func() bool {
		var st struct{ Endpoints []struct{ Name string } }
		if call(t, "GET", serverURL+"/admin/iap/webhooks", map[string]string{"X-Iapkit-Admin-Secret": admin}, nil, &st) != 200 {
			return false
		}
		var got []string
		for _, e := range st.Endpoints {
			got = append(got, e.Name)
		}
		return slices.Contains(got, "default") && slices.Contains(got, "kafka")
	})

	// 1. 가입하고, 주문 서비스 셋이 빈 권한을 캐시한다
	var u struct {
		ID    int64
		Token string
	}
	if code := call(t, "POST", appURL+"/signup", nil, nil, &u); code != 201 {
		t.Fatalf("가입 %d", code)
	}
	user := strconv.FormatInt(u.ID, 10)
	login := map[string]string{"Authorization": "Bearer " + u.Token}
	for _, n := range names {
		for i, wantCached := range []bool{false, true} {
			ents, cached := canOrder(t, n, user)
			if len(ents) != 0 || cached != wantCached {
				t.Fatalf("%s %d번째: %v cached=%v", n, i+1, ents, cached)
			}
		}
	}

	// 2. 구매(앱 → 앱 서버 → 단독 서버). 앱이 보낸 사용자 헤더는 앱 서버가 덮어쓴다
	var me struct{ AccountToken string }
	if code := call(t, "GET", appURL+"/iap/me", map[string]string{"Authorization": "Bearer " + u.Token, "X-Iapkit-User": "1"}, nil, &me); code != 200 || me.AccountToken == "" {
		t.Fatalf("/iap/me %d", code)
	}
	sub := "sub-" + user
	if code := call(t, "POST", appURL+"/dev/fake-purchase", nil, map[string]any{"id": sub, "productId": "com.example.pro", "accountToken": me.AccountToken, "days": 30}, nil); code != 200 && code != 201 {
		t.Fatalf("가짜 구매 %d", code)
	}
	buy := "e2e-buy-" + user
	hdr := map[string]string{"Authorization": "Bearer " + u.Token, "X-Request-Id": buy}
	if code := call(t, "POST", appURL+"/iap/purchases", hdr, map[string]any{"route": "apple", "productId": "com.example.pro", "proof": sub}, nil); code != 200 {
		t.Fatalf("구매 제출 %d", code)
	}

	// 3. 세 출구 모두: 이벤트가 오고(요청 ID 그대로), 캐시가 지워져 다시 읽은 권한이 pro
	for _, n := range names {
		eventually(t, 60*time.Second, n+" 구매 이벤트", func() bool {
			return hasEvent(seen(t, n), user, "purchase", buy)
		})
		if ents, _ := canOrder(t, n, user); !slices.Contains(ents, "pro") {
			t.Fatalf("%s: 구매 뒤 권한 %v", n, ents)
		}
	}

	// 4. 주문 서비스 셋을 모두 죽이고, 그동안 운영자가 지급했다가 회수한다
	compose(t, "kill", names...)
	grantReq, revokeReq := "e2e-grant-"+user, "e2e-revoke-"+user
	var g struct{ Grant struct{ ID int64 } }
	adminHdr := func(rid string) map[string]string {
		return map[string]string{"X-Iapkit-Admin-Secret": admin, "X-Request-Id": rid}
	}
	if code := call(t, "POST", serverURL+"/admin/iap/users/"+user+"/grants", adminHdr(grantReq), map[string]any{"entitlement": "pro", "reason": "e2e"}, &g); code != 201 && code != 200 {
		t.Fatalf("지급 %d", code)
	}
	if code := call(t, "POST", serverURL+"/admin/iap/grants/"+strconv.FormatInt(g.Grant.ID, 10)+"/revoke", adminHdr(revokeReq), map[string]any{"reason": "e2e"}, nil); code != 200 {
		t.Fatalf("회수 %d", code)
	}
	// 웹훅이 한 번은 실패한 것을 본 뒤 다시 켠다(받는 쪽이 정말 내려가 있었다)
	eventually(t, 30*time.Second, "웹훅 실패", func() bool {
		var st struct {
			Endpoints []struct {
				Name     string
				Attempts int
			}
		}
		call(t, "GET", serverURL+"/admin/iap/webhooks", map[string]string{"X-Iapkit-Admin-Secret": admin}, nil, &st)
		for _, e := range st.Endpoints {
			if e.Name == "default" && e.Attempts > 0 {
				return true
			}
		}
		return false
	})
	compose(t, "start", names...)
	waitHealthy(t, values(orders)...)

	// 5. 다시 켠 뒤: 내려간 사이의 두 이벤트를 받고, 이미 받은 구매는 다시 받지 않는다(커서·오프셋에서 이어 읽음)
	// 웹훅은 실패 뒤 5초, 5분 간격으로 다시 보낸다. 5초 재시도가 켜기 전이면 5분을 기다린다
	for _, n := range names {
		eventually(t, 7*time.Minute, n+" 내려간 사이의 이벤트", func() bool {
			evs := seen(t, n)
			return hasEvent(evs, user, "grant", grantReq) && hasEvent(evs, user, "grant_revoke", revokeReq)
		})
		if hasEvent(seen(t, n), user, "purchase", "") {
			t.Fatalf("%s: 다시 켠 뒤 처음부터 다시 받았다(이미 받은 구매가 또 옴)", n)
		}
	}

	// 6. 계정 삭제: 사용자 서비스가 결제 쪽에 알린다. 결제 쪽은 410, 주문 서비스는 delete 이벤트로 캐시를 지운다
	for _, n := range names {
		canOrder(t, n, user) // 지우기 전 권한을 캐시에 넣어 둔다
	}
	del := "e2e-delete-" + user
	if code := call(t, "DELETE", appURL+"/users/"+user, map[string]string{"X-Request-Id": del}, nil, nil); code != 204 {
		t.Fatalf("계정 삭제 %d", code)
	}
	if code := call(t, "GET", appURL+"/iap/me", login, nil, nil); code != http.StatusGone {
		t.Fatalf("지운 계정의 /iap/me %d", code)
	}
	for _, n := range names {
		eventually(t, 60*time.Second, n+" 삭제 이벤트", func() bool {
			return hasEvent(seen(t, n), user, "delete", del)
		})
		if ents, cached := canOrder(t, n, user); len(ents) != 0 || cached {
			t.Fatalf("%s: 삭제 뒤 %v cached=%v", n, ents, cached)
		}
	}
}

// ---- 도우미 ----

func call(t *testing.T, method, url string, hdr map[string]string, body, out any) int {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if rid := hdr["X-Request-Id"]; rid != "" && res.Header.Get("X-Request-Id") != rid {
		t.Fatalf("%s %s: 응답의 요청 ID %q(보낸 값 %q)", method, url, res.Header.Get("X-Request-Id"), rid)
	}
	if out != nil {
		_ = json.Unmarshal(b, out)
	}
	return res.StatusCode
}

func canOrder(t *testing.T, name, user string) ([]string, bool) {
	t.Helper()
	var out struct {
		Entitlements []string
		Cached       bool
	}
	if code := call(t, "GET", orders[name]+"/can-order/"+user, nil, nil, &out); code != 200 {
		t.Fatalf("%s can-order %d", name, code)
	}
	return out.Entitlements, out.Cached
}

func seen(t *testing.T, name string) []event {
	t.Helper()
	var out struct{ Events []event }
	call(t, "GET", orders[name]+"/seen", nil, nil, &out)
	return out.Events
}

// hasEvent: 그 사용자의 그 이유 이벤트가 있나. rid가 비어 있지 않으면 요청 ID도 맞아야 한다
func hasEvent(evs []event, user, reason, rid string) bool {
	for _, e := range evs {
		if e.UserID == user && e.Reason == reason && (rid == "" || e.RequestID == rid) {
			return true
		}
	}
	return false
}

func compose(t *testing.T, verb string, services ...string) {
	t.Helper()
	args := append([]string{verb}, services...)
	cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker compose %v: %v\n%s", args, err, out)
	}
}

func waitHealthy(t *testing.T, urls ...string) {
	t.Helper()
	for _, u := range urls {
		eventually(t, 120*time.Second, u+" 켜짐", func() bool {
			res, err := http.Get(u + "/healthz")
			if err != nil {
				return false
			}
			res.Body.Close()
			return res.StatusCode < 300
		})
	}
}

func eventually(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); ; time.Sleep(300 * time.Millisecond) {
		if ok() {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%s: %s 안에 되지 않음", what, d)
		}
	}
}

func values(m map[string]string) []string {
	var out []string
	for _, n := range names {
		out = append(out, m[n])
	}
	return out
}
