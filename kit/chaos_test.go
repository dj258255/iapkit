package iapkit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 네트워크 장애 시험(toxiproxy). 서버와 DB 사이 연결을 구매 제출 도중 여러 지점에서 끊고, 다시 냈을 때 정확히 한 번만 주는지 본다.
//
// 돌리는 법(평소 시험에서는 건너뛴다):
//
//	toxiproxy-server &
//	toxiproxy-cli create -l 127.0.0.1:55433 -u 127.0.0.1:55432 pg
//	TEST_DATABASE_URL='postgres://test@127.0.0.1:55433/test?sslmode=disable' \
//	TEST_TOXIPROXY='http://127.0.0.1:8474/proxies/pg' go test ./iapkit/ -run TestIAPChaos -count=1 -v
//
// 끊는 방법: limit_data 독은 N바이트가 지나면 연결을 닫는다. N을 조금씩 늘려 요청 방향(upstream)과 응답 방향(downstream)을 따로 훑는다.
// 응답 방향에서 끊기면 "DB는 커밋했는데 서버는 실패로 아는" 경우가 생긴다. 이때 다시 내도 두 번 주지 않아야 한다.

var chaosProxy = os.Getenv("TEST_TOXIPROXY")

func chaosToxic(t *testing.T, stream string, n int) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"name": "cut", "type": "limit_data", "stream": stream, "attributes": map[string]any{"bytes": n}})
	res, err := http.Post(chaosProxy+"/toxics", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("toxic add: %s", res.Status)
	}
}

func chaosClear(t *testing.T) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, chaosProxy+"/toxics/cut", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
}

// chaosRetry는 장애가 걷힌 뒤 같은 요청을 다시 낸다. 끊긴 연결이 풀에 남아 있을 수 있어 몇 번까지 봐준다
func chaosRetry(e *iapEnv, do func() (int, map[string]any)) (int, map[string]any) {
	var code int
	var body map[string]any
	for i := 0; i < 8; i++ {
		if code, body = do(); code < 500 {
			return code, body
		}
		time.Sleep(20 * time.Millisecond)
	}
	return code, body
}

func TestIAPChaosSubmitCutPoints(t *testing.T) {
	if chaosProxy == "" {
		t.Skip("set TEST_TOXIPROXY (and point TEST_DATABASE_URL at the proxy) to run network fault tests")
	}
	e := newIAPEnv(t)
	chaosClear(t)
	t.Cleanup(func() { chaosClear(t) })
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := e.db.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	type tally struct{ tried, failedFirst, lostAck int }
	results := map[string]*tally{}
	for _, stream := range []string{"upstream", "downstream"} {
		for n := 1; n <= 9000; n += 53 {
			// 한 번 사는 상품
			token, user := e.user()
			tok := iapTestID(t, fmt.Sprintf("chaos-item-%s-%d", stream, n))
			e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
			// 구독
			original, txn := iapTestID(t, fmt.Sprintf("chaos-sub-%s-%d", stream, n)), iapTestID(t, fmt.Sprintf("chaos-txn-%s-%d", stream, n))
			e.apple.Purchases[txn] = e.subscription(original, txn, e.accountToken(token), time.Now().Add(30*24*time.Hour))

			for kind, submit := range map[string]func() (int, map[string]any){
				"oneTime/" + stream: func() (int, map[string]any) { return e.submit(token, "google", e.oneTime, tok, false) },
				"sub/" + stream:     func() (int, map[string]any) { return e.submit(token, "apple", e.plus, txn, false) },
			} {
				r := results[kind]
				if r == nil {
					r = &tally{}
					results[kind] = r
				}
				r.tried++
				chaosToxic(t, stream, n)
				first, _ := submit()
				chaosClear(t)
				code, body := chaosRetry(e, submit)
				if code != 200 || (body["status"] != "granted" && body["status"] != "already") {
					t.Fatalf("%s cut at %d bytes: after the fault cleared got %d %v (first try %d)", kind, n, code, body, first)
				}
				if first != 200 {
					r.failedFirst++
					if body["status"] == "already" {
						r.lostAck++ // DB는 커밋했는데 서버는 실패로 알았다
					}
				}
			}
			// 정확히 한 번: 원장 한 줄, 한 번 사는 상품 2칸(시험 상품), 구독 한 줄에 권한 하나
			if rows := count("SELECT count(*) FROM iap_purchases WHERE transaction_id=$1", tok); rows != 1 {
				t.Fatalf("%s cut at %d: %d ledger rows for the oneTime purchase", stream, n, rows)
			}
			if rows := count("SELECT count(*) FROM iap_subscriptions WHERE original_id=$1 AND user_id=$2 AND state='paid'", original, user); rows != 1 {
				t.Fatalf("%s cut at %d: %d subscription rows", stream, n, rows)
			}
			code, me := chaosRetry(e, func() (int, map[string]any) { return e.call("GET", "/iap/me", token, nil) })
			if code != 200 || unitsIn(me, 2026) != 2 {
				t.Fatalf("%s cut at %d: byTarget %v (want 2) %d", stream, n, me["unitsByTarget"], code)
			}
			if ents, _ := me["entitlements"].([]any); len(ents) != 1 {
				t.Fatalf("%s cut at %d: entitlements %v", stream, n, me["entitlements"])
			}
		}
	}
	for kind, r := range results {
		t.Logf("%-16s cuts=%d first-try-failed=%d committed-but-ack-lost=%d", kind, r.tried, r.failedFirst, r.lostAck)
		if r.failedFirst == 0 {
			t.Fatalf("%s: no cut ever broke the first try, the fault was not injected", kind)
		}
	}
}

// 환불 알림: 받는 도중과 처리하는 도중에 DB 연결을 끊는다. 스토어가 다시 보내고 정기 처리가 다시 돌면
// 알림은 한 줄만 남고, 한 번 사는 상품은 한 번만 빠지고, 환불 고지도 한 번만 쓰인다
func TestIAPChaosRefundNoticeCutPoints(t *testing.T) {
	if chaosProxy == "" {
		t.Skip("set TEST_TOXIPROXY (and point TEST_DATABASE_URL at the proxy) to run network fault tests")
	}
	e := newIAPEnv(t)
	chaosClear(t)
	t.Cleanup(func() { chaosClear(t) })
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := e.db.QueryRow(e.ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var brokeReceive, brokeSweep int
	for _, stream := range []string{"upstream", "downstream"} {
		for n := 1; n <= 6000; n += 61 {
			token, user := e.user()
			tok := iapTestID(t, fmt.Sprintf("chaos-refund-%s-%d", stream, n))
			e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))
			if code, body := e.submit(token, "google", e.oneTime, tok, false); code != 200 || body["status"] != "granted" {
				t.Fatalf("구매 %d %v", code, body)
			}
			id := iapTestID(t, fmt.Sprintf("chaos-n-%s-%d", stream, n))
			notice := iap.Notice{ID: id, Type: "voided/2", Voided: true, OrderID: "GPA." + tok, Target: &iap.Ref{Kind: iap.KindProduct, ID: tok}}

			// 1. 받는 도중에 끊는다. 2xx가 아니면 스토어가 다시 보낸다
			chaosToxic(t, stream, n)
			if code := e.notify("google", notice, "Bearer pubsub"); code >= 300 {
				brokeReceive++
			}
			chaosClear(t)
			ok := false
			for i := 0; i < 8 && !ok; i++ {
				ok = e.notify("google", notice, "Bearer pubsub") < 300
			}
			if !ok {
				t.Fatalf("%s cut at %d: 알림을 다시 보내도 받지 못함", stream, n)
			}
			// 2. 처리하는 도중에 끊는다
			chaosToxic(t, stream, n)
			if _, err := e.srv.iapSweep(e.ctx); err != nil {
				brokeSweep++
			}
			chaosClear(t)
			// 3. 장애가 걷힌 뒤 정기 처리가 다시 돈다. 실패한 알림은 다시 시도할 때가 되도록 시각을 당긴다
			done := false
			for i := 0; i < 8 && !done; i++ {
				if _, err := e.db.Exec(e.ctx, "UPDATE iap_notifications SET received_at = now() - interval '1 hour', processed_at = NULL WHERE notification_id=$1 AND result IN ('received','failed')", id); err != nil {
					continue
				}
				if _, err := e.srv.iapSweep(e.ctx); err != nil {
					continue
				}
				done = count("SELECT count(*) FROM iap_notifications WHERE notification_id=$1 AND result='processed'", id) == 1
			}
			if !done {
				res, note, attempts := e.noticeResult("google", id)
				t.Fatalf("%s cut at %d: 알림이 끝나지 않음: %s %q (시도 %d)", stream, n, res, note, attempts)
			}
			if rows := count("SELECT count(*) FROM iap_notifications WHERE notification_id=$1", id); rows != 1 {
				t.Fatalf("%s cut at %d: 알림 %d줄", stream, n, rows)
			}
			if st := count("SELECT count(*) FROM iap_purchases WHERE transaction_id=$1 AND state='revoked'", tok); st != 1 {
				t.Fatalf("%s cut at %d: 원장이 환불로 닫히지 않음", stream, n)
			}
			if unitsIn(e.me(token), 2026) != 0 {
				t.Fatalf("%s cut at %d: 환불 뒤 한 번 사는 상품 %v", stream, n, e.me(token)["unitsByTarget"])
			}
			if rows := count("SELECT count(*) FROM iap_notices WHERE user_id=$1 AND kind='product_refunded'", user); rows != 1 {
				t.Fatalf("%s cut at %d: 환불 고지 %d줄(한 줄이어야 함)", stream, n, rows)
			}
		}
	}
	t.Logf("cuts=%d receive-broken=%d sweep-broken=%d", 2*((6000-1)/61+1), brokeReceive, brokeSweep)
	if brokeReceive == 0 || brokeSweep == 0 {
		t.Fatalf("fault was not injected: receive=%d sweep=%d", brokeReceive, brokeSweep)
	}
}
