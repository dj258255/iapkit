// appserver는 MSA 예제의 사용자 서비스다(docs/msa.md 5장). 단독 서버(C) 앞에서 두 가지를 한다.
//
//  1. 앱 요청 넘기기(프록시): 앱은 이 서버에만 붙는다. /iap/*를 단독 서버로 넘기며
//     앱이 보낸 X-Iapkit-User·X-Iapkit-Secret을 지우고 이 서버가 확인한 사용자 번호와 서비스 키로 덮어쓴다(docs/standalone.md "인증").
//     X-Request-Id는 그대로 넘기고(없으면 단독 서버가 만든다) 응답 헤더로 돌려준다.
//  2. 계정 삭제: 자기 사용자를 지운 뒤 DELETE /v1/users/{id}를 204가 올 때까지 다시 보낸다(spec.md 15.3).
//
// 로그인은 예제용이다: Authorization: Bearer u<번호>. 실제 서비스는 자기 세션·토큰을 확인한다.
//
// 환경 변수: IAPKIT_URL(단독 서버), IAPKIT_KEY(서비스 키), LISTEN(기본 :8080)
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type server struct {
	iapkit *url.URL
	key    string
	nextID atomic.Int64
	mu     sync.Mutex
	users  map[int64]bool // 번호 → 지웠는지
	proxy  *httputil.ReverseProxy
	client *http.Client
}

func main() {
	u, err := url.Parse(os.Getenv("IAPKIT_URL"))
	if err != nil || u.Host == "" {
		log.Fatal("IAPKIT_URL이 필요하다")
	}
	s := &server{iapkit: u, key: os.Getenv("IAPKIT_KEY"), users: map[int64]bool{}, client: &http.Client{Timeout: 10 * time.Second}}
	if s.key == "" {
		log.Fatal("IAPKIT_KEY가 필요하다")
	}
	// 번호는 켤 때 시각에서 시작한다(예제를 다시 켜도 앞 번호와 겹치지 않게)
	s.nextID.Store(time.Now().Unix() % 1_000_000_000 * 10)
	s.proxy = &httputil.ReverseProxy{Rewrite: s.rewrite}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /signup", s.signup)
	mux.HandleFunc("DELETE /users/{id}", s.deleteUser)
	mux.HandleFunc("/iap/", s.iap)
	mux.HandleFunc("POST /dev/fake-purchase", s.fakePurchase)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	addr := os.Getenv("LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	log.Printf("appserver %s → %s", addr, u)
	log.Fatal(http.ListenAndServe(addr, requestID(mux)))
}

// requestID: 이 서비스가 요청 ID를 정한다(spec.md 2.6). 받은 것이 있으면 그대로, 없으면 만든다.
// 요청 헤더에 넣어 두면 프록시와 결제 서비스 호출이 같은 값을 넘기고, 응답 헤더로도 돌려준다.
// 모양 검사는 결제 서비스가 한다(틀린 값이면 결제 서비스가 새로 만들고 그 값이 응답에 온다)
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rid := r.Header.Get("X-Request-Id")
		if rid == "" {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			rid = hex.EncodeToString(b)
			r.Header.Set("X-Request-Id", rid)
		}
		w.Header().Set("X-Request-Id", rid)
		next.ServeHTTP(w, r)
	})
}

func (s *server) signup(w http.ResponseWriter, _ *http.Request) {
	id := s.nextID.Add(1)
	s.mu.Lock()
	s.users[id] = false
	s.mu.Unlock()
	writeJSON(w, 201, map[string]any{"id": id, "token": "u" + strconv.FormatInt(id, 10)})
}

// login은 예제용 로그인이다. 지운 사용자도 번호를 돌려준다(단독 서버가 410을 준다)
func (s *server) login(r *http.Request) (int64, bool) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer u")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(tok, 10, 64)
	if err != nil {
		return 0, false
	}
	s.mu.Lock()
	_, known := s.users[id]
	s.mu.Unlock()
	return id, known
}

type userKey struct{}

func (s *server) iap(w http.ResponseWriter, r *http.Request) {
	id, ok := s.login(r)
	if !ok {
		writeJSON(w, 401, map[string]any{"error": "login"})
		return
	}
	s.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, id)))
}

// rewrite가 덮어쓰기의 핵심이다. 앱이 보낸 인증 헤더는 하나도 넘기지 않는다
func (s *server) rewrite(pr *httputil.ProxyRequest) {
	pr.SetURL(s.iapkit)
	pr.Out.Host = s.iapkit.Host
	for _, h := range []string{"Authorization", "Cookie", "X-Iapkit-User", "X-Iapkit-Secret", "X-Iapkit-Admin-Secret"} {
		pr.Out.Header.Del(h)
	}
	pr.Out.Header.Set("X-Iapkit-Secret", s.key)
	if id, ok := pr.In.Context().Value(userKey{}).(int64); ok {
		pr.Out.Header.Set("X-Iapkit-User", strconv.FormatInt(id, 10))
	}
	// X-Request-Id는 그대로 둔다(Rewrite는 들어온 헤더를 복사한다). X-Forwarded-*는 넣지 않는다
}

// fakePurchase는 가짜 스토어에 거래를 넣는다(예제·시험용, 진짜 스토어에서는 결제 창이 하는 일). 로그인 없이 넘긴다
func (s *server) fakePurchase(w http.ResponseWriter, r *http.Request) {
	s.proxy.ServeHTTP(w, r)
}

// deleteUser: 자기 쪽을 먼저 지우고(로그인이 막힘) 결제 쪽에 알린다. 204가 올 때까지 다시 보낸다(같은 요청을 여러 번 보내도 결과가 같다)
func (s *server) deleteUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": "id"})
		return
	}
	s.mu.Lock()
	s.users[id] = true
	s.mu.Unlock()
	rid := r.Header.Get("X-Request-Id")
	for attempt := 0; ; attempt++ {
		err = s.callDelete(r.Context(), id, rid)
		if err == nil {
			break
		}
		if attempt == 20 || r.Context().Err() != nil {
			// 실제 서비스는 outbox나 작업 큐에 남겨 끝까지 보낸다
			log.Printf("결제 쪽 삭제 실패 user=%d req=%s: %v", id, rid, err)
			writeJSON(w, 502, map[string]any{"error": "iapkit"})
			return
		}
		time.Sleep(time.Duration(attempt+1) * 200 * time.Millisecond)
	}
	w.WriteHeader(204)
}

func (s *server) callDelete(ctx context.Context, id int64, rid string) error {
	req, _ := http.NewRequestWithContext(ctx, "DELETE", s.iapkit.JoinPath("/v1/users/"+strconv.FormatInt(id, 10)).String(), nil)
	req.Header.Set("X-Iapkit-Secret", s.key)
	if rid != "" {
		req.Header.Set("X-Request-Id", rid)
	}
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != 204 {
		return errors.New(res.Status)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
