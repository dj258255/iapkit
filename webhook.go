package iapkit

// 웹훅 전송(spec.md 14.7, 이슈 #96). 권한 변경 이벤트(events.go)를 받는 곳에 HTTP POST로 밀어 준다.
//
//   - 받는 곳마다 꺼내 가기 커서 하나(iap_webhook_state). 이벤트를 차례로 하나씩 보내고, 성공하면 커서를 넘긴다
//   - 실패하면 webhookRetry 간격으로 같은 이벤트를 다시 보낸다(약 27시간). 끝까지 안 되면 iap_webhook_failed로 옮기고 넘긴다
//   - 서명은 Standard Webhooks(webhook-id, webhook-timestamp, webhook-signature: v1,<HMAC-SHA256 base64>)
//   - 받는 곳마다 한 서버만 보낸다: 연결 하나에서 세션 advisory lock을 잡고, 트랜잭션은 열지 않은 채 보낸다.
//     트랜잭션을 연 채 HTTP를 기다리면 그 트랜잭션이 스냅숏 xmin을 붙잡아 모든 이벤트의 꺼내 가기를 멈춘다(spec.md 14.3)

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
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Webhook은 이벤트를 받는 곳 하나다.
type Webhook struct {
	Name string // 상태 줄의 키. 소문자·숫자·-·_ 63자까지. 바꾸면 처음 켠 것으로 본다
	URL  string // https:// (시험·로컬은 http://)
	// Secrets는 서명 키다. Standard Webhooks 모양 "whsec_<base64>". 여러 개면 모두로 서명해 webhook-signature에 나란히 싣는다
	// (키를 바꾸는 동안 받는 쪽이 옛 키와 새 키 중 하나로 확인할 수 있다)
	Secrets []string
}

var (
	webhookNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	// webhookRetry[i]는 i+1번째 실패 뒤 기다리는 시간이다. 다 쓰면(8번 실패) 포기한다. Standard Webhooks(Svix)의 간격과 같다
	webhookRetry = []time.Duration{5 * time.Second, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 5 * time.Hour, 10 * time.Hour, 10 * time.Hour}
	// webhookAlertAt번째 실패에서 경보를 한 번 남긴다(첫 실패부터 약 35분)
	webhookAlertAt = 4
	webhookPoll    = time.Second
	webhookTimeout = 15 * time.Second
	webhookBatch   = 100
)

const webhookFailedKeepDays = 90

type webhookPayload struct {
	Type      string    `json:"type"`
	Timestamp time.Time `json:"timestamp"`
	Data      Event     `json:"data"`
}

// Check는 설정이 쓸 수 있는지 본다. 켤 때 미리 확인하려고 공개한다(StartWorker는 틀린 받는 곳을 경보만 남기고 건너뛴다).
func (w Webhook) Check() error { return webhookCheck(w) }

func webhookCheck(w Webhook) error {
	if !webhookNameRe.MatchString(w.Name) {
		return fmt.Errorf("이름 %q: 소문자·숫자·-·_ 63자까지", w.Name)
	}
	u, err := url.Parse(w.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s: 주소가 http(s)://가 아니다", w.Name)
	}
	if len(w.Secrets) == 0 {
		return fmt.Errorf("%s: 서명 키가 없다", w.Name)
	}
	for _, s := range w.Secrets {
		if _, err := webhookKey(s); err != nil {
			return fmt.Errorf("%s: %v", w.Name, err)
		}
	}
	return nil
}

func webhookKey(secret string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil || len(k) < 24 {
		return nil, errors.New("서명 키는 whsec_ 뒤에 24바이트 이상을 base64로")
	}
	return k, nil
}

// WebhookSign은 Standard Webhooks 서명이다: base64(HMAC-SHA256(key, id + "." + timestamp + "." + body)).
// 받는 쪽 시험과 다른 언어 구현의 대조용으로 공개한다.
func WebhookSign(secret, id string, timestamp int64, body []byte) (string, error) {
	k, err := webhookKey(secret)
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, k)
	m.Write([]byte(id + "." + strconv.FormatInt(timestamp, 10) + "."))
	m.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil)), nil
}

// startWebhooks는 받는 곳마다 보내기 고루틴을 띄운다(StartWorker가 부른다).
func (s *Kit) startWebhooks(ctx context.Context) {
	for _, w := range s.Webhooks {
		if err := webhookCheck(w); err != nil {
			s.alert("webhook off: " + err.Error())
			continue
		}
		go func(w Webhook) {
			t := time.NewTicker(webhookPoll)
			defer t.Stop()
			for {
				if err := s.webhookRound(ctx, w); err != nil && ctx.Err() == nil {
					log.Printf("iap webhook %s: %v", w.Name, err)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}(w)
	}
}

type webhookState struct {
	cursor   string
	attempts int
	nextAt   time.Time
}

// webhookRound는 한 바퀴다: 잠금을 잡고, 보낼 때가 되었으면 쌓인 이벤트를 차례로 보낸다. 실패하면 다음 시각을 적고 멈춘다.
func (s *Kit) webhookRound(ctx context.Context, w Webhook) error {
	conn, err := s.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var got bool
	if err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('iapkit.webhook:' || current_schema() || ':' || $1, 0))`, w.Name).Scan(&got); err != nil || !got {
		return err
	}
	defer func() {
		// 요청이 취소돼도 풀어야 한다. 연결이 끊겼으면 DB가 이미 풀었다
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(uctx, `SELECT pg_advisory_unlock(hashtextextended('iapkit.webhook:' || current_schema() || ':' || $1, 0))`, w.Name)
	}()

	st, err := s.webhookLoad(ctx, conn, w.Name)
	if err != nil || time.Now().Before(st.nextAt) {
		return err
	}
	page, err := s.Events(ctx, st.cursor, webhookBatch)
	if errors.Is(err, ErrEventsExpired) {
		// 보내지 못한 채 보존 기간(EventKeep)이 지났다. 받는 쪽은 그사이 바뀐 것을 모른다: 지금 끝으로 넘기고 경보를 남긴다
		tail, terr := eventTail(ctx, conn)
		if terr != nil {
			return terr
		}
		s.alert(fmt.Sprintf("webhook %s fell behind event retention: skipped to now, receivers must reload all users", w.Name))
		_, err = conn.Exec(ctx, `UPDATE iap_webhook_state SET cursor=$2, attempts=0, next_at=now(), failing_since=NULL, updated_at=now() WHERE name=$1`, w.Name, tail)
		return err
	}
	if err != nil {
		return err
	}
	for _, ev := range page.Events {
		body, _ := json.Marshal(webhookPayload{Type: ev.Type, Timestamp: ev.At, Data: ev})
		status, perr := s.webhookPost(ctx, w, ev.ID, body)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if perr == nil {
			if _, err = conn.Exec(ctx, `UPDATE iap_webhook_state SET cursor=$2, attempts=0, next_at=now(), failing_since=NULL,
				last_status=$3, last_error=NULL, delivered=delivered+1, updated_at=now() WHERE name=$1`, w.Name, ev.Cursor, status); err != nil {
				return err
			}
			continue
		}
		st.attempts++
		var code *int
		if status != 0 {
			code = &status
		}
		msg := perr.Error()
		if st.attempts > len(webhookRetry) {
			// 포기: 본문째 옮기고 다음 이벤트로 간다. 운영자가 POST /admin/iap/webhooks/failed/{id}/resend로 다시 보낸다
			if _, err = conn.Exec(ctx, `INSERT INTO iap_webhook_failed(name, event_id, payload, attempts, last_status, last_error)
				VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (name, event_id) DO NOTHING`, w.Name, ev.ID, string(body), st.attempts, code, msg); err != nil {
				return err
			}
			if _, err = conn.Exec(ctx, `UPDATE iap_webhook_state SET cursor=$2, attempts=0, next_at=now(), failing_since=NULL,
				last_status=$3, last_error=$4, updated_at=now() WHERE name=$1`, w.Name, ev.Cursor, code, msg); err != nil {
				return err
			}
			s.alert(fmt.Sprintf("webhook %s gave up event %s after %d attempts (%s): resend from /admin/iap/webhooks", w.Name, ev.ID, st.attempts, msg))
			st.attempts = 0
			continue
		}
		if st.attempts == webhookAlertAt {
			s.alert(fmt.Sprintf("webhook %s failing for %d attempts (%s): events are waiting", w.Name, st.attempts, msg))
		}
		_, err = conn.Exec(ctx, `UPDATE iap_webhook_state SET attempts=$2, next_at=now() + $3::interval, failing_since=COALESCE(failing_since, now()),
			last_status=$4, last_error=$5, updated_at=now() WHERE name=$1`, w.Name, st.attempts, webhookRetry[st.attempts-1].String(), code, msg)
		return err
	}
	return nil
}

// webhookLoad는 상태 줄을 읽는다. 처음 켠 받는 곳은 지금 끝에서 시작한다(지난 30일을 한꺼번에 보내지 않는다).
// 받는 쪽은 처음 붙을 때 권한을 한 번 모두 읽어 둔다.
func (s *Kit) webhookLoad(ctx context.Context, conn interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, name string) (webhookState, error) {
	var st webhookState
	err := conn.QueryRow(ctx, `SELECT cursor, attempts, next_at FROM iap_webhook_state WHERE name=$1`, name).Scan(&st.cursor, &st.attempts, &st.nextAt)
	if !errors.Is(err, pgx.ErrNoRows) {
		return st, err
	}
	tail, err := eventTail(ctx, conn)
	if err != nil {
		return st, err
	}
	err = conn.QueryRow(ctx, `INSERT INTO iap_webhook_state(name, cursor) VALUES ($1,$2)
		ON CONFLICT (name) DO UPDATE SET name=EXCLUDED.name RETURNING cursor, attempts, next_at`, name, tail).Scan(&st.cursor, &st.attempts, &st.nextAt)
	return st, err
}

// eventTail은 지금 꺼내 갈 수 있는 마지막 이벤트의 커서다. 아직 끝나지 않은 트랜잭션의 줄은 모두 이보다 뒤에 온다
// (그 트랜잭션 ID가 스냅숏 xmin 이상이므로). 이벤트가 없으면 빈 값(처음부터).
func eventTail(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (string, error) {
	var c eventCursor
	err := q.QueryRow(ctx, `SELECT tx_id, seq FROM iap_events WHERE tx_id < txid_snapshot_xmin(txid_current_snapshot())
		ORDER BY tx_id DESC, seq DESC LIMIT 1`).Scan(&c.tx, &c.seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return c.String(), nil
}

// webhookPost는 한 번 보낸다. 2xx면 성공이다. 넘겨주기(3xx)는 따라가지 않고 실패로 본다(주소를 고치라는 뜻).
func (s *Kit) webhookPost(ctx context.Context, w Webhook, id string, body []byte) (int, error) {
	ts := time.Now().Unix()
	sigs := make([]string, 0, len(w.Secrets))
	for _, sec := range w.Secrets {
		sig, err := WebhookSign(sec, id, ts, body)
		if err != nil {
			return 0, err
		}
		sigs = append(sigs, sig)
	}
	rctx, cancel := context.WithTimeout(ctx, webhookTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "iapkit-webhook")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(ts, 10))
	req.Header.Set("webhook-signature", strings.Join(sigs, " "))
	resp, err := s.webhookClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

func (s *Kit) webhookClient() *http.Client {
	c := &http.Client{}
	if s.HTTP != nil {
		*c = *s.HTTP
	}
	c.Timeout = webhookTimeout
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// ResendWebhook은 포기한 이벤트 한 건을 지금 다시 보낸다(운영자). 성공하면 resent_at을 채운다.
// 같은 본문에 지금 시각으로 다시 서명한다. 받는 쪽은 webhook-id로 중복을 거른다.
func (s *Kit) ResendWebhook(ctx context.Context, id int64) (status int, err error) {
	var name, eventID, payload string
	if err = s.DB.QueryRow(ctx, `SELECT name, event_id::text, payload FROM iap_webhook_failed WHERE id=$1`, id).Scan(&name, &eventID, &payload); err != nil {
		return 0, err
	}
	var w *Webhook
	for i := range s.Webhooks {
		if s.Webhooks[i].Name == name {
			w = &s.Webhooks[i]
		}
	}
	if w == nil {
		return 0, fmt.Errorf("받는 곳 %s가 설정에 없다", name)
	}
	if status, err = s.webhookPost(ctx, *w, eventID, []byte(payload)); err != nil {
		_, _ = s.DB.Exec(ctx, `UPDATE iap_webhook_failed SET last_status=$2, last_error=$3 WHERE id=$1`, id, nullableStatus(status), err.Error())
		return status, err
	}
	_, err = s.DB.Exec(ctx, `UPDATE iap_webhook_failed SET resent_at=now(), last_status=$2, last_error=NULL WHERE id=$1`, id, status)
	return status, err
}

func nullableStatus(c int) *int {
	if c == 0 {
		return nil
	}
	return &c
}

// iapPurgeWebhookFailed는 90일이 지난 포기 기록을 지운다(보존 정리가 하루에 한 번 부른다).
func (s *Kit) iapPurgeWebhookFailed(ctx context.Context) (int64, error) {
	tag, err := s.DB.Exec(ctx, `DELETE FROM iap_webhook_failed WHERE failed_at < now() - make_interval(days => $1)`, webhookFailedKeepDays)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ---- 운영자 경로 ----

func (s *Kit) routeWebhooks(m *http.ServeMux) {
	m.HandleFunc("GET /admin/iap/webhooks", s.wrap(s.iapAdminWebhooks))
	m.HandleFunc("POST /admin/iap/webhooks/failed/{id}/resend", s.wrap(s.iapAdminWebhookResend))
}

// GET /admin/iap/webhooks: 받는 곳마다 상태, 아직 다시 보내지 않은 포기 건(최근 500건)
func (s *Kit) iapAdminWebhooks(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	states, err := iapAdminRows(r.Context(), s.DB, `SELECT name, cursor, attempts, next_at, failing_since, last_status, last_error, delivered, updated_at
		FROM iap_webhook_state ORDER BY name`)
	if err != nil {
		return err
	}
	failed, err := iapAdminRows(r.Context(), s.DB, `SELECT id, name, event_id::text AS event_id, attempts, last_status, last_error, failed_at
		FROM iap_webhook_failed WHERE resent_at IS NULL ORDER BY failed_at DESC, id DESC LIMIT 500`)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"endpoints": states, "failed": failed})
	return nil
}

// POST /admin/iap/webhooks/failed/{id}/resend: 200 {"status":204} 또는 502 {"error":..., "status":500}
func (s *Kit) iapAdminWebhookResend(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return notFound
	}
	status, err := s.ResendWebhook(r.Context(), id)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return notFound
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "status": status})
		return nil
	}
	writeJSON(w, 200, map[string]any{"status": status})
	return nil
}
