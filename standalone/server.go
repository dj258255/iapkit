// standalone은 iapkit만 얹은 단독 서버다. 앱 서버가 HTTP로 부른다. 라이브러리로 앱 서버에 넣는 방식이 기본이고,
// 이 서버는 Go·Java가 아닌 앱 서버(Node, Python 등)를 위한 선택 사항이다(docs/standalone.md).
// 읽는 순서: build(조립) → gate(인증) → 앱 서버 경로(entitlements, units, spend) → main.go(켜기).
//
// 인증은 두 겹이 아니라 한 곳(gate)에 모았다. 스토어가 부르는 알림 주소와 /healthz를 뺀 모든 경로는 서비스 키 헤더가 맞아야 한다.
// 서비스 키는 keys.go(여러 키를 함께 받아 끊김 없이 바꾼다. 환경 변수 공유 비밀은 이름이 "env"인 키다).
// 알림 주소는 키트가 스토어의 서명(애플), OIDC 토큰(구글)으로 확인한다.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/dj258255/iapkit/kit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// 앱 서버가 모든 요청에 붙이는 헤더. 값은 서비스 키(keys.go) 또는 환경 변수 IAPKIT_SHARED_SECRET
	headerSecret = "X-Iapkit-Secret"
	// 키트 경로(/iap/*)에서 사용자를 가리키는 헤더. 앱 서버가 자기 로그인을 확인한 뒤 정해서 넘긴다
	headerUser = "X-Iapkit-User"
	// 운영자 경로(/admin/*)의 비밀 헤더. 값은 IAPKIT_ADMIN_SECRET. 공유 비밀과 다르다
	headerAdmin = "X-Iapkit-Admin-Secret"

	// 비밀의 최소 길이. 짧은 비밀은 켜지 않는다
	minSecretLen = 24
)

// config는 환경 변수에서 읽은 값이다. 시험에서는 직접 채운다.
type config struct {
	Secret      string // 앱 서버와 나눈 공유 비밀(키 이름 "env"). 서비스 키 테이블에 쓸 수 있는 키가 있으면 비워도 된다
	AdminSecret string // 없으면 운영자 경로는 404
	Fake        bool   // 가짜 스토어. 명시적으로 켠 때만
	Sandbox     bool
	Catalog     iapkit.Catalog
	// 웹훅 받는 곳 하나(spec.md 14.7). IAPKIT_WEBHOOK_URL, IAPKIT_WEBHOOK_SECRET(whsec_…, 바꾸는 동안은 쉼표로 둘)
	IDs            idKind          // 사용자 번호 종류(IAPKIT_USER_ID_TYPE)
	Modules        []iapkit.Module // 만들 선택 모듈(IAPKIT_MODULES). 비면 events
	WebhookURL     string
	WebhookSecrets []string
}

// webhook은 설정의 받는 곳이다. 주소가 없으면 nil
func (c config) webhook() *iapkit.Webhook {
	if c.WebhookURL == "" {
		return nil
	}
	return &iapkit.Webhook{Name: "default", URL: c.WebhookURL, Secrets: c.WebhookSecrets}
}

// validate는 설정을 본다. dbKeys는 서비스 키 테이블에서 지금 쓸 수 있는 키 수다.
func (c config) validate(realStores, dbKeys int) error {
	if w := c.webhook(); w != nil {
		if err := w.Check(); err != nil {
			return errors.New("IAPKIT_WEBHOOK_URL·IAPKIT_WEBHOOK_SECRET: " + err.Error())
		}
	} else if len(c.WebhookSecrets) > 0 {
		return errors.New("IAPKIT_WEBHOOK_SECRET만 있고 IAPKIT_WEBHOOK_URL이 없다")
	}
	if c.Secret == "" && dbKeys == 0 {
		return errors.New("서비스 키가 없다. `iapkit-server keys add <이름>`으로 만들거나 IAPKIT_SHARED_SECRET(" + strconv.Itoa(minSecretLen) + "자 이상, 예: openssl rand -hex 32)을 준다")
	}
	if c.Secret != "" && len(c.Secret) < minSecretLen {
		return errors.New("IAPKIT_SHARED_SECRET은 " + strconv.Itoa(minSecretLen) + "자 이상")
	}
	if c.AdminSecret != "" {
		if len(c.AdminSecret) < minSecretLen {
			return errors.New("IAPKIT_ADMIN_SECRET은 " + strconv.Itoa(minSecretLen) + "자 이상")
		}
		if c.AdminSecret == c.Secret {
			return errors.New("IAPKIT_ADMIN_SECRET은 IAPKIT_SHARED_SECRET과 달라야 한다")
		}
	}
	// 가짜 스토어와 진짜 스토어를 한 서버에 섞지 않는다. 가짜가 켜진 서버는 누구나(비밀을 가진 쪽이) 권한을 만들 수 있다
	if c.Fake && realStores > 0 {
		return errors.New("IAPKIT_FAKE=1과 진짜 스토어 설정(IAP_ENABLED=1)을 함께 쓸 수 없다")
	}
	if !c.Fake && realStores == 0 {
		return errors.New("스토어가 하나도 켜지지 않았다. 진짜 스토어는 IAP_ENABLED=1과 키(docs/server.md의 환경 변수 표), 시험은 IAPKIT_FAKE=1")
	}
	return nil
}

// build는 사용자 테이블과 앱 서버용 테이블을 만들고 키트를 붙인 서버를 돌려준다.
// 순서: 사용자 테이블 → Migrate → Seed → New → Routes.
func build(ctx context.Context, db *pgxpool.Pool, cfg config, stores map[iap.Route]iap.Store) (http.Handler, *iapkit.Kit, error) {
	if err := ensureKeysTable(ctx, db); err != nil {
		return nil, nil, err
	}
	dbKeys, err := countUsableKeys(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	if err := cfg.validate(len(realOnly(cfg, stores)), dbKeys); err != nil {
		return nil, nil, err
	}
	// 사용자 테이블. 사용자 번호는 앱 서버가 정한다. 여기서는 번호만 저장한다
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS users (id `+cfg.IDs.sqlType()+` PRIMARY KEY)`); err != nil {
		return nil, nil, err
	}
	if err := cfg.IDs.checkUsersTable(ctx, db); err != nil {
		return nil, nil, err
	}
	mods := cfg.Modules
	if len(mods) == 0 {
		mods = []iapkit.Module{iapkit.ModuleEvents} // 단독 서버는 /v1/events와 웹훅이 기본 기능이다
	}
	if err := iapkit.Migrate(ctx, db, cfg.IDs.users(), iapkit.WithModules(mods...)); err != nil {
		return nil, nil, err
	}
	if err := iapkit.Seed(ctx, db, cfg.Catalog); err != nil {
		return nil, nil, err
	}
	// 쓴 양. 산 양은 결제 원장에서 읽는다(사본을 두지 않는다). 키트 테이블(iap_)과 이름이 겹치지 않는다
	if _, err := db.Exec(ctx, `CREATE TABLE IF NOT EXISTS iapsrv_spends (
		id         BIGSERIAL PRIMARY KEY,
		user_id    `+cfg.IDs.sqlType()+` REFERENCES users(id) ON DELETE SET NULL, -- 계정을 지워도 쓴 기록은 남긴다(spec.md 15.1)
		amount     INT NOT NULL CHECK (amount > 0),
		spend_key  TEXT NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		UNIQUE (user_id, spend_key))`); err != nil {
		return nil, nil, err
	}
	if err := ensureUsersTables(ctx, db, cfg.IDs); err != nil {
		return nil, nil, err
	}

	kit := iapkit.New(db, stores, iapkit.Rules{}, cfg.Sandbox, cfg.IDs.users())
	kit.AuthID = headerAuth(db, cfg.IDs)
	if w := cfg.webhook(); w != nil {
		kit.Webhooks = []iapkit.Webhook{*w}
	}
	if cfg.AdminSecret != "" {
		kit.Admin = func(r *http.Request) bool { return secretEq(r.Header.Get(headerAdmin), cfg.AdminSecret) }
	}

	mux := http.NewServeMux()
	kit.Routes(mux)
	mux.HandleFunc("GET /v1/users/{id}/entitlements", entitlements(kit, cfg.IDs))
	mux.HandleFunc("GET /v1/users/{id}/units", units(db, kit, cfg.IDs))
	mux.HandleFunc("POST /v1/users/{id}/spend", spend(db, kit, cfg.IDs))
	mux.HandleFunc("GET /v1/events", events(kit))
	mux.HandleFunc("DELETE /v1/users/{id}", deleteUserHandler(db, kit, cfg.IDs))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "iap": kit.Enabled(), "fake": cfg.Fake})
	})
	if cfg.Fake {
		if f, ok := stores[iap.RouteApple].(*lockedFake); ok {
			mux.HandleFunc("POST /dev/fake-purchase", devFakePurchase(f))
		}
	}
	// 요청 ID는 맨 바깥에서 정한다: 인증에 막힌 요청(401)도 응답 헤더에 ID가 있고, /v1 경로도 같은 ID를 쓴다
	return iapkit.RequestIDMiddleware(gate(mux, cfg, newKeyring(db, cfg.Secret))), kit, nil
}

// realOnly는 가짜가 아닌 스토어만 골라 준다(가짜 모드에서 진짜 스토어가 섞였는지 보려고).
func realOnly(cfg config, stores map[iap.Route]iap.Store) map[iap.Route]iap.Store {
	out := map[iap.Route]iap.Store{}
	for r, s := range stores {
		if _, fake := s.(*lockedFake); !fake {
			out[r] = s
		}
	}
	return out
}

// isPublic은 공유 비밀 없이 받는 경로인지 본다. 스토어가 부르는 알림은 앱 서버의 비밀을 알 수 없고,
// 키트가 보낸 쪽(애플 서명, 구글 OIDC 토큰)을 직접 확인한다. 확인에 실패한 요청은 아무것도 바꾸지 못한다.
// 가짜 모드는 예외다: 가짜 스토어의 알림 해석(Fake.ParseNotice)은 서명을 보지 않으므로 알림 주소도 비밀 뒤에 둔다.
func isPublic(p string, cfg config) bool {
	switch p {
	case "/healthz":
		return true
	case "/iap/notifications/apple", "/iap/notifications/google":
		return !cfg.Fake
	}
	return false
}

// gate는 모든 요청의 맨 앞에서 인증한다. 새 경로를 붙여도 기본은 막힘이다(허용 목록 방식).
//   - isPublic: 통과
//   - /admin/*: 운영자 비밀. 설정이 없거나 틀리면 없는 경로처럼 404(키트의 규칙과 같다)
//   - 그 밖: 서비스 키. 틀리거나 만료됐으면 401. 키를 찾다가 DB 오류가 나면 503(키가 맞는 요청을 401로 돌려보내지 않으려고)
//
// 인증한 요청은 한 줄씩 로그를 남긴다: 방법, 경로, 응답 코드, 걸린 시간, 키 이름. 키 이름으로 어느 서비스가 불렀는지,
// 옛 키를 아직 쓰는 곳이 있는지 안다. 키 원문과 요청 본문은 남기지 않는다.
func gate(next http.Handler, cfg config, keys *keyring) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		who := "-"
		switch {
		case isPublic(p, cfg):
			next.ServeHTTP(w, r)
			return
		case strings.HasPrefix(p, "/admin/"):
			if cfg.AdminSecret == "" || !secretEq(r.Header.Get(headerAdmin), cfg.AdminSecret) {
				http.NotFound(w, r)
				return
			}
			who = "admin"
		default:
			name, ok, err := keys.lookup(r.Context(), r.Header.Get(headerSecret))
			if err != nil {
				log.Printf("서비스 키 조회 실패: %v", err)
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "iap_busy"})
				return
			}
			if !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
				return
			}
			who = name
		}
		start := time.Now()
		rec := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("%s %s %d %dms key=%s", r.Method, p, rec.code, time.Since(start).Milliseconds(), who)
	})
}

// statusWriter는 응답 코드를 기억한다(요청 로그용).
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

// secretEq는 길이를 드러내지 않고 같은 시간에 비교한다.
func secretEq(got, want string) bool {
	if want == "" || got == "" {
		return false
	}
	a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// headerAuth는 kit.AuthID다. gate가 서비스 키를 이미 확인했다. 여기서는 앱 서버가 정한 사용자 번호를 읽고, 처음 보는 번호면 만든다.
// 지운 번호면 410 iap_user_deleted이고 사용자 줄을 만들지 않는다(spec.md 15.3).
func headerAuth(db *pgxpool.Pool, ids idKind) func(http.ResponseWriter, *http.Request) (any, bool) {
	return func(w http.ResponseWriter, r *http.Request) (any, bool) {
		id, ok := ids.parse(r.Header.Get(headerUser))
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": headerUser + " 헤더에 사용자 번호(" + ids.want() + ")를 넣는다"})
			return nil, false
		}
		switch err := ensureUser(r.Context(), db, id); {
		case errors.Is(err, errUserDeleted):
			writeJSON(w, http.StatusGone, map[string]any{"error": "iap_user_deleted"})
			return nil, false
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "db"})
			return nil, false
		}
		return id, true
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// events는 GET /v1/events?after=<커서>&limit=<1~500> 이다(spec.md 14.3). 권한이 바뀐 사용자를 차례로 준다.
// 받는 쪽은 next를 기억했다가 다음 요청의 after로 넘긴다. 커서가 보존 기간을 지났으면 410: 캐시를 모두 버리고 after 없이 다시 읽는다.
func events(kit *iapkit.Kit) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit := 0
		if v := r.URL.Query().Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 500 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "limit은 1~500"})
				return
			}
			limit = n
		}
		page, err := kit.Events(r.Context(), r.URL.Query().Get("after"), limit)
		switch {
		case errors.Is(err, iapkit.ErrBadCursor):
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "iap_bad_cursor"})
		case errors.Is(err, iapkit.ErrEventsExpired):
			writeJSON(w, http.StatusGone, map[string]any{"error": "iap_events_expired"})
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "db"})
		default:
			writeJSON(w, http.StatusOK, page)
		}
	}
}

// entitlements는 GET /v1/users/{id}/entitlements 이다. 지금 유효한 구독이 주는 권한 이름. 읽기만 하고 사용자를 만들지 않는다
// (모르는 사용자는 빈 목록). 앱 서버가 기능을 막을 때 쓴다. 앱이 보낸 값이 아니라 원장을 본다.
func entitlements(kit *iapkit.Kit, ids idKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := ids.path(w, r)
		if !ok {
			return
		}
		list, err := kit.Entitlements(r.Context(), user)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "db"})
			return
		}
		if list == nil {
			list = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"userId": user, "entitlements": list})
	}
}

// balance는 산 수량, 쓴 양, 남은 양이다. 호출한 쪽이 사용자 줄을 먼저 잠근 트랜잭션이어야 합계가 그사이 바뀌지 않는다.
func balance(ctx context.Context, tx pgx.Tx, kit *iapkit.Kit, user any) (bought, spent int, err error) {
	if bought, err = kit.Units(ctx, tx, user, ""); err != nil {
		return 0, 0, err
	}
	err = tx.QueryRow(ctx, `SELECT COALESCE(sum(amount), 0)::int FROM iapsrv_spends WHERE user_id = $1`, user).Scan(&spent)
	return bought, spent, err
}

// units는 GET /v1/users/{id}/units 이다. {"bought":100,"spent":60,"left":40}. 읽기만 한다. 모르는 사용자는 0
func units(db *pgxpool.Pool, kit *iapkit.Kit, ids idKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := ids.path(w, r)
		if !ok {
			return
		}
		tx, err := db.Begin(r.Context())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "db"})
			return
		}
		defer tx.Rollback(r.Context())
		bought, spent, err := balance(r.Context(), tx, kit, user)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "db"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"userId": user, "bought": bought, "spent": spent, "left": bought - spent})
	}
}

var (
	errNotEnough = errors.New("수량이 모자란다")
	errKeyReuse  = errors.New("같은 key에 다른 amount")
)

type spendResult struct {
	Left     int
	Replayed bool
}

// spendUnits는 수량을 쓴다. 한 트랜잭션에서 사용자 줄을 잠그고(키트의 지급·환불과 차례로 일어난다) 잔액을 읽고 쓴다.
// key는 앱 서버가 정하는 멱등 키다. 같은 (사용자, key)를 다시 보내면 한 번만 차감하고 같은 결과를 준다
// (앱 서버가 응답을 못 받고 다시 보내는 경우). 모르는 사용자는 잠글 줄이 없으므로 모자란 것으로 본다. 지운 사용자면 errUserDeleted.
func spendUnits(ctx context.Context, db *pgxpool.Pool, kit *iapkit.Kit, user any, amount int, key string) (spendResult, error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return spendResult{}, err
	}
	defer tx.Rollback(ctx)
	if err = kit.LockUser(ctx, tx, user); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if deleted, derr := isDeleted(ctx, tx, user); derr != nil {
				return spendResult{}, derr
			} else if deleted {
				return spendResult{}, errUserDeleted
			}
			return spendResult{}, errNotEnough
		}
		return spendResult{}, err
	}
	bought, spent, err := balance(ctx, tx, kit, user)
	if err != nil {
		return spendResult{}, err
	}
	var prev int
	switch err = tx.QueryRow(ctx, `SELECT amount FROM iapsrv_spends WHERE user_id = $1 AND spend_key = $2`, user, key).Scan(&prev); {
	case err == nil:
		if prev != amount {
			return spendResult{}, errKeyReuse
		}
		return spendResult{Left: bought - spent, Replayed: true}, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return spendResult{}, err
	}
	// 환불로 산 수량이 줄면 남은 양이 음수일 수 있다. 그때는 더 쓰지 못한다(이미 쓴 것을 어떻게 할지는 앱이 정한다)
	if bought-spent < amount {
		return spendResult{Left: bought - spent}, errNotEnough
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iapsrv_spends(user_id, amount, spend_key) VALUES ($1,$2,$3)`, user, amount, key); err != nil {
		return spendResult{}, err
	}
	return spendResult{Left: bought - spent - amount}, tx.Commit(ctx)
}

// spend는 POST /v1/users/{id}/spend {"amount":60,"key":"order-123"} 이다.
// 200 {"left":40,"replayed":false}, 모자라면 409 {"error":"...","left":n}, 같은 key에 다른 amount면 422
func spend(db *pgxpool.Pool, kit *iapkit.Kit, ids idKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := ids.path(w, r)
		if !ok {
			return
		}
		var in struct {
			Amount int    `json:"amount"`
			Key    string `json:"key"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Amount <= 0 || in.Key == "" || len(in.Key) > 128 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "amount는 1 이상, key는 1~128자"})
			return
		}
		res, err := spendUnits(r.Context(), db, kit, user, in.Amount, in.Key)
		switch {
		case errors.Is(err, errNotEnough):
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "left": res.Left})
		case errors.Is(err, errKeyReuse):
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error()})
		case errors.Is(err, errUserDeleted):
			writeJSON(w, http.StatusGone, map[string]any{"error": "iap_user_deleted"})
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "db"})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"userId": user, "left": res.Left, "replayed": res.Replayed})
		}
	}
}

// fakeStores는 IAPKIT_FAKE=1일 때 쓰는 가짜 스토어다. 진짜 결제는 되지 않는다.
func fakeStores(appID string) map[iap.Route]iap.Store {
	return map[iap.Route]iap.Store{
		iap.RouteApple: &lockedFake{Fake: &iap.Fake{R: iap.RouteApple, App: appID, Purchases: map[string]iap.Purchase{}}},
	}
}

// lockedFake는 Fake의 거래 지도를 잠금으로 감싼다. iap.Fake는 시험이 한 고루틴에서 채우는 것을 전제로 해서 지도에 잠금이 없다.
// 이 서버는 요청마다 다른 고루틴이 거래를 넣고 키트가 읽으므로, 지도를 읽는 두 함수(Lookup, Subscription)와 쓰는 Put을 같은 잠금으로 묶는다.
type lockedFake struct {
	*iap.Fake
	mu sync.RWMutex
}

func (f *lockedFake) Put(id string, p iap.Purchase) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Purchases[id] = p
}

func (f *lockedFake) Lookup(ctx context.Context, ref iap.Ref) (iap.Purchase, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.Fake.Lookup(ctx, ref)
}

func (f *lockedFake) Subscription(ctx context.Context, originalID string) (iap.Purchase, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.Fake.Subscription(ctx, originalID)
}

// devFakePurchase는 가짜 스토어에 "스토어에 있는 거래"를 하나 넣는다(진짜 스토어에서는 결제 창이 하는 일).
// 가짜 모드에서만 붙고 gate의 공유 비밀 뒤에 있다.
// 요청: {"id":"t1","productId":"com.example.pro","accountToken":"<GET /iap/me의 값>","days":30}
func devFakePurchase(f *lockedFake) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID           string `json:"id"`
			ProductID    string `json:"productId"`
			AccountToken string `json:"accountToken"`
			Days         int    `json:"days"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.ID == "" || in.ProductID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id와 productId가 필요하다"})
			return
		}
		f.Put(in.ID, fakePurchase(f.App, in.ID, in.ProductID, in.AccountToken, in.Days))
		writeJSON(w, http.StatusOK, map[string]any{"proof": in.ID})
	}
}

func fakePurchase(appID, id, product, accountToken string, days int) iap.Purchase {
	p := iap.Purchase{Route: iap.RouteApple, TransactionID: id, OriginalTransactionID: id, BundleID: appID, ProductID: product,
		AccountToken: accountToken, State: iap.StatePaid, Env: iap.EnvProduction, PurchasedAt: time.Now().UTC(), Acknowledged: true}
	if days > 0 {
		p.ExpiresAt, p.AutoRenew = time.Now().UTC().AddDate(0, 0, days), true
	}
	return p
}

func (f *lockedFake) Confirm(ctx context.Context, ref iap.Ref, a string, b bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Fake.Confirm(ctx, ref, a, b)
}
