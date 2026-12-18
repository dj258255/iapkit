package iapkit

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRequestIDOf(t *testing.T) {
	const trace = "4bf92f3577b34da6a3ce929d0e0e4736"
	for _, c := range []struct {
		name, rid, traceparent, want string
	}{
		{"들어온 값", "order-svc:42", "", "order-svc:42"},
		{"앞뒤 공백", "  abc  ", "", "abc"},
		{"X-Request-Id가 traceparent보다 먼저", "abc", "00-" + trace + "-00f067aa0ba902b7-01", "abc"},
		{"traceparent의 trace-id", "", "00-" + trace + "-00f067aa0ba902b7-01", trace},
		{"모양이 틀린 값은 traceparent로", "a b", "00-" + trace + "-00f067aa0ba902b7-01", trace},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if c.rid != "" {
			r.Header.Set(RequestIDHeader, c.rid)
		}
		if c.traceparent != "" {
			r.Header.Set("traceparent", c.traceparent)
		}
		if got := requestIDOf(r); got != c.want {
			t.Fatalf("%s: %q", c.name, got)
		}
	}
	// 받지 않는 값: 새로 만든다(UUID)
	for _, bad := range []string{"a\nb", "a b", `a"b`, strings.Repeat("x", 129), "한글"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set(RequestIDHeader, bad)
		r.Header.Set("traceparent", "00-00000000000000000000000000000000-00f067aa0ba902b7-01") // 모두 0인 trace-id는 무효
		got := requestIDOf(r)
		if _, err := uuid.Parse(got); err != nil || got == bad {
			t.Fatalf("%q를 받았다: %q", bad, got)
		}
	}
	if WithRequestID(t.Context(), "a\nb") != t.Context() {
		t.Fatal("WithRequestID가 틀린 모양을 실었다")
	}
}

// 키트 경로로 권한을 바꾸면 이벤트에 그 요청의 ID가 실리고 응답 헤더로도 돌아온다(#102).
// 요청 없이 바뀐 것(정기 작업, 직접 쓰기)은 비어 있다. 같은 연결에서 앞 트랜잭션이 심은 값이 남지 않는다
func TestRequestIDInEvents(t *testing.T) {
	e := newIAPEnv(t)
	tail := e.eventTail()
	token, id := e.user()
	user := strconv.FormatInt(id, 10)
	tok := iapTestID(t, "tok")
	e.google.Purchases[tok] = e.oneTimePurchase(tok, e.oneTimeToken(token, 2026))

	send := func(rid string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"route": "google", "productId": e.oneTime, "proof": tok, "target": iapY(2026)})
		req := httptest.NewRequest("POST", "/iap/purchases", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if rid != "" {
			req.Header.Set(RequestIDHeader, rid)
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec
	}
	rec := send("order-svc:42")
	if rec.Code != 200 || rec.Header().Get(RequestIDHeader) != "order-svc:42" {
		t.Fatalf("제출 %d, 응답 헤더 %q", rec.Code, rec.Header().Get(RequestIDHeader))
	}
	// 오류 응답에도 ID가 있다(모양이 틀린 값은 새로 만든다)
	bad := httptest.NewRequest("GET", "/iap/me", nil)
	bad.Header.Set(RequestIDHeader, "a b")
	brec := httptest.NewRecorder()
	e.h.ServeHTTP(brec, bad)
	if brec.Code != http.StatusUnauthorized && brec.Code != http.StatusForbidden {
		t.Fatalf("인증 없는 요청 %d", brec.Code)
	}
	if got := brec.Header().Get(RequestIDHeader); got == "" || got == "a b" {
		t.Fatalf("오류 응답의 요청 ID %q", got)
	}

	// 같은 연결에서: 앞 트랜잭션이 심은 값은 끝나면 남지 않는다
	conn, err := e.db.Acquire(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	tx, err := conn.Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(e.ctx, `SELECT set_config('iapkit.request_id', 'earlier', true)`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(e.ctx, `SELECT iap_event($1, 'grant')`, user); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{"purchase": "order-svc:42", "grant": ""}
	got := map[string]string{}
	eventually(t, "이벤트 두 건", func() bool {
		after := tail
		for {
			p, err := e.srv.Events(e.ctx, after, eventPageMax)
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range p.Events {
				if ev.UserID == user {
					got[ev.Reason] = ev.RequestID
				}
			}
			after = p.Next
			if !p.HasMore {
				return len(got) == len(want)
			}
		}
	})
	for reason, rid := range want {
		if got[reason] != rid {
			t.Fatalf("%s 이벤트의 요청 ID %q(기대 %q)", reason, got[reason], rid)
		}
	}
	// JSON: 없으면 칸을 빼고, 있으면 requestId
	b, _ := json.Marshal(Event{ID: "x", RequestID: "r1"})
	if !strings.Contains(string(b), `"requestId":"r1"`) {
		t.Fatalf("JSON %s", b)
	}
	if b, _ = json.Marshal(Event{ID: "x"}); strings.Contains(string(b), "requestId") {
		t.Fatalf("빈 요청 ID가 JSON에 남음 %s", b)
	}
}
