// orders는 MSA 예제의 주문 서비스다(docs/msa.md 4장). 결제 서비스의 권한을 캐시해 두고 주문을 받을지 정한다.
// 권한이 바뀌었다는 이벤트를 받으면 그 사용자의 캐시를 지운다. 이벤트는 "다시 읽어라"만 담으므로 내용을 해석하지 않는다.
//
// 이벤트를 받는 길(OUTLET) 셋 중 하나를 쓴다. 셋 모두 내려갔다 올라와도 이어 받는다.
//   - pull:    GET /v1/events?after=<커서>를 돈다. 커서는 파일(CURSOR_FILE)에 적어 다시 켜도 이어 읽는다
//   - webhook: POST /hooks/iapkit을 받는다. Standard Webhooks 서명을 확인하고 webhook-id로 거른다. 못 받은 것은 결제 서비스가 다시 보낸다
//   - kafka:   소비자 그룹으로 읽는다. 처리한 뒤 오프셋을 커밋한다(다시 켜면 그 뒤부터)
//
// 환경 변수: IAPKIT_URL, IAPKIT_KEY, OUTLET, LISTEN(:8080), CURSOR_FILE(pull), WEBHOOK_SECRET(webhook, whsec_…),
// KAFKA_BROKERS, KAFKA_TOPIC, KAFKA_GROUP(kafka)
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

type event struct {
	ID        string `json:"id"`
	UserID    string `json:"userId"`
	Reason    string `json:"reason"`
	Cursor    string `json:"cursor"`
	RequestID string `json:"requestId"`
}

type service struct {
	iapkit, key string
	client      *http.Client

	mu    sync.Mutex
	cache map[string][]string // 사용자 → 권한
	seen  map[string]bool     // 받은 이벤트 ID(중복 거르기)
	log   []event             // 이번에 켠 뒤 받은 이벤트(시험이 읽는다)
}

func main() {
	s := &service{iapkit: strings.TrimRight(os.Getenv("IAPKIT_URL"), "/"), key: os.Getenv("IAPKIT_KEY"),
		client: &http.Client{Timeout: 10 * time.Second}, cache: map[string][]string{}, seen: map[string]bool{}}
	if s.iapkit == "" || s.key == "" {
		log.Fatal("IAPKIT_URL과 IAPKIT_KEY가 필요하다")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /can-order/{user}", s.canOrder)
	mux.HandleFunc("GET /seen", s.seenHandler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	ctx := context.Background()
	switch outlet := os.Getenv("OUTLET"); outlet {
	case "pull":
		go s.pull(ctx, os.Getenv("CURSOR_FILE"))
	case "webhook":
		keys, err := webhookKeys(os.Getenv("WEBHOOK_SECRET"))
		if err != nil {
			log.Fatal(err)
		}
		mux.HandleFunc("POST /hooks/iapkit", s.webhook(keys))
	case "kafka":
		go s.kafka(ctx, strings.Split(os.Getenv("KAFKA_BROKERS"), ","), os.Getenv("KAFKA_TOPIC"), os.Getenv("KAFKA_GROUP"))
	default:
		log.Fatalf("OUTLET은 pull, webhook, kafka 중 하나(%q)", outlet)
	}
	addr := os.Getenv("LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	log.Printf("orders(%s) %s", os.Getenv("OUTLET"), addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

// canOrder: 캐시에 있으면 그것, 없으면 결제 서비스에 묻고 캐시에 넣는다
func (s *service) canOrder(w http.ResponseWriter, r *http.Request) {
	user := r.PathValue("user")
	s.mu.Lock()
	ents, cached := s.cache[user]
	s.mu.Unlock()
	if !cached {
		var err error
		if ents, err = s.entitlements(r.Context(), user); err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		s.mu.Lock()
		s.cache[user] = ents
		s.mu.Unlock()
	}
	writeJSON(w, map[string]any{"entitlements": ents, "cached": cached})
}

func (s *service) entitlements(ctx context.Context, user string) ([]string, error) {
	var out struct {
		Entitlements []string `json:"entitlements"`
	}
	if err := s.get(ctx, "/v1/users/"+user+"/entitlements", &out); err != nil {
		return nil, err
	}
	if out.Entitlements == nil {
		out.Entitlements = []string{}
	}
	return out.Entitlements, nil
}

// apply는 이벤트 하나를 처리한다: 처음 보는 것이면 그 사용자의 캐시를 지운다. 다시 온 것(최소 한 번)은 무시한다
func (s *service) apply(ev event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[ev.ID] {
		return
	}
	s.seen[ev.ID] = true
	delete(s.cache, ev.UserID)
	s.log = append(s.log, ev)
	log.Printf("이벤트 %s user=%s reason=%s req=%s → 캐시 지움", ev.ID, ev.UserID, ev.Reason, ev.RequestID)
}

func (s *service) seenHandler(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, map[string]any{"events": append([]event{}, s.log...)})
}

// ---- pull ----

func (s *service) pull(ctx context.Context, file string) {
	cursor := ""
	if b, err := os.ReadFile(file); err == nil {
		cursor = strings.TrimSpace(string(b))
	}
	for {
		var page struct {
			Events  []event `json:"events"`
			Next    string  `json:"next"`
			HasMore bool    `json:"hasMore"`
		}
		err := s.get(ctx, "/v1/events?limit=100&after="+cursor, &page)
		var gone *statusError
		switch {
		case errors.As(err, &gone) && gone.code == 410:
			// 커서가 보존 기간보다 뒤처졌다: 캐시를 모두 비우고 끝에서 다시 시작한다(spec.md 14.4)
			log.Print("커서가 만료됐다. 캐시를 비우고 끝에서 다시 시작한다")
			s.mu.Lock()
			s.cache = map[string][]string{}
			s.mu.Unlock()
			cursor = ""
			continue
		case err != nil:
			log.Printf("꺼내 가기 실패: %v", err)
			time.Sleep(time.Second)
			continue
		}
		for _, ev := range page.Events {
			s.apply(ev)
		}
		if page.Next != cursor {
			cursor = page.Next
			// 처리한 뒤 적는다. 적기 전에 죽으면 같은 것을 다시 받고 ID로 거른다
			if err := os.WriteFile(file+".tmp", []byte(cursor), 0o600); err == nil {
				_ = os.Rename(file+".tmp", file)
			}
		}
		if !page.HasMore {
			time.Sleep(500 * time.Millisecond)
		}
	}
}

// ---- webhook ----

func webhookKeys(secret string) ([][]byte, error) {
	var keys [][]byte
	for _, s := range strings.Split(secret, ",") {
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(s), "whsec_"))
		if err != nil || len(b) == 0 {
			return nil, fmt.Errorf("WEBHOOK_SECRET은 whsec_<base64>")
		}
		keys = append(keys, b)
	}
	return keys, nil
}

// webhook은 Standard Webhooks 서명을 확인한다: v1,base64(HMAC-SHA256(key, id.timestamp.body)). 5분보다 오래된 것은 받지 않는다
func (s *service) webhook(keys [][]byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "body", 400)
			return
		}
		id, ts := r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp")
		sec, err := strconv.ParseInt(ts, 10, 64)
		if err != nil || time.Since(time.Unix(sec, 0)).Abs() > 5*time.Minute {
			http.Error(w, "timestamp", 400)
			return
		}
		if !verified(keys, id, ts, body, r.Header.Get("webhook-signature")) {
			http.Error(w, "signature", 401)
			return
		}
		// 본문은 {"type","timestamp","data":<이벤트>}(spec.md 14.7)
		var msg struct {
			Data event `json:"data"`
		}
		if err = json.Unmarshal(body, &msg); err != nil || msg.Data.ID == "" {
			http.Error(w, "json", 400)
			return
		}
		s.apply(msg.Data)
		w.WriteHeader(204)
	}
}

func verified(keys [][]byte, id, ts string, body []byte, header string) bool {
	for _, key := range keys {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(id + "." + ts + "."))
		m.Write(body)
		want := "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil))
		for _, got := range strings.Fields(header) {
			if hmac.Equal([]byte(got), []byte(want)) {
				return true
			}
		}
	}
	return false
}

// ---- kafka ----

func (s *service) kafka(ctx context.Context, brokers []string, topic, group string) {
	c, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeTopics(topic), kgo.ConsumerGroup(group),
		kgo.DisableAutoCommit(), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	for {
		fs := c.PollFetches(ctx)
		fs.EachError(func(t string, p int32, err error) { log.Printf("kafka %s/%d: %v", t, p, err) })
		fs.EachRecord(func(r *kgo.Record) {
			var ev event
			if err := json.Unmarshal(r.Value, &ev); err != nil {
				log.Printf("kafka 메시지를 읽지 못함: %v", err)
				return
			}
			s.apply(ev)
		})
		// 처리한 뒤 커밋한다. 커밋 전에 죽으면 다시 받고 ID로 거른다
		if err := c.CommitUncommittedOffsets(ctx); err != nil {
			log.Printf("kafka 커밋 실패: %v", err)
		}
	}
}

// ---- 공통 ----

type statusError struct{ code int }

func (e *statusError) Error() string { return "HTTP " + strconv.Itoa(e.code) }

func (s *service) get(ctx context.Context, path string, out any) error {
	req, _ := http.NewRequestWithContext(ctx, "GET", s.iapkit+path, nil)
	req.Header.Set("X-Iapkit-Secret", s.key)
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode != 200 {
		return &statusError{res.StatusCode}
	}
	return json.NewDecoder(bytes.NewReader(b)).Decode(out)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
