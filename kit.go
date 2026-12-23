// Package iapkit은 앱 안 결제(애플 App Store, 구글 Play)의 서버 쪽이다. 구매 확인, 원장, 스토어 알림, 정기 대조, 환불, 결제 고지를 맡는다.
// 앱마다 다른 것(무엇을 파는지, 한 번 사는 상품이 붙는 대상과 상한, 오류 문구)은 Rules로 받는다.
// 붙이는 법과 경계는 README.md에 있다. 결정 기록: docs/adr/0001, 0002(책장 한켠 저장소).
package iapkit

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Kit은 결제 서버 하나다. New로 만들고 Routes로 경로를 붙이고 StartWorker로 정기 처리를 돌린다.
type Kit struct {
	DB  *pgxpool.Pool
	IAP map[iap.Route]iap.Store // 결제 경로. 비어 있으면 결제 API가 없다
	// Payments는 스토어 밖 결제 공급자(PG)다(spec.md 16장, PaymentsFromEnv). 경로 이름이 스토어와 겹치면 안 된다.
	// 쓰려면 Migrate에 ModuleWebPayments를 켠다. New 뒤, Routes·StartWorker 전에 채운다
	Payments map[iap.Route]iap.PaymentProvider
	// BillingKeys는 빌링키를 잠그는 AES-256 키(키 ID → 32바이트), BillingKeyID는 지금 잠그는 키다(BillingKeysFromEnv).
	// 비어 있으면 정기 결제(/iap/web/billing/*)를 열지 않는다. 키를 바꾸는 동안 옛 키를 남겨 둔다
	BillingKeys  map[string][]byte
	BillingKeyID string
	// AppleExternal은 애플 외부 구매 보고 클라이언트다(spec.md 16.20, iap.AppleExternalFromEnv). ExternalTax는 거래의 세금 · 보고 통화를 정한다.
	// AppleExternal이 있으면 토큰 경로와 보고가 켜진다. ExternalTax가 없으면 거래 줄을 만들지 않는다(거래 없음 · 모르는 토큰 보고만 한다)
	AppleExternal *iap.AppleExternal
	ExternalTax   func(context.Context, ExternalTaxInput) (ExternalTax, error)
	// GoogleExternal은 구글 대체 결제 · 외부 혜택 거래 보고 클라이언트다(spec.md 16.21, iap.GoogleExternalFromEnv).
	// 있으면 checkout이 googleExternalToken을 받고, ExternalTax가 있을 때 거래 · 환불을 보고한다
	GoogleExternal *iap.GoogleExternal
	// SalesPaused는 새 판매만 막는 스위치다(IAP_SALES_PAUSED). 켜면 GET /iap/me가 sales:false를 주고 결제 의도를 409 iap_sales_paused로 거절한다.
	// 이미 스토어에서 결제한 거래의 제출, 알림, 갱신, 환불, 정기 대조는 그대로 한다(제출을 거절하면 돈만 내고 못 받는 사람이 생긴다)
	SalesPaused bool
	IAPSandbox  bool  // 샌드박스 거래에도 지급할지 (IAP_ALLOW_SANDBOX)
	IAPRules    Rules // 앱마다 다른 결제 규칙(대상·상한·문구)
	// Auth는 요청의 로그인한 유저 번호를 준다. 앱의 인증을 그대로 쓴다. ok가 false면 Auth가 이미 오류 응답을 썼다
	// 사용자 번호가 BIGINT(기본)인 앱이 쓴다. UUID 사용자 테이블이면 AuthID를 쓴다.
	Auth func(w http.ResponseWriter, r *http.Request) (user int64, ok bool)
	// AuthID는 Auth와 같지만 사용자 번호를 any로 준다: BIGINT이면 int64(int, int32도 됨), UUID이면 string 또는 uuid.UUID.
	// Users.IDType과 종류가 맞아야 한다. 맞지 않으면 그 요청은 500이다(엉뚱한 사용자에게 지급하지 않는다). 둘 다 있으면 AuthID를 쓴다
	AuthID func(w http.ResponseWriter, r *http.Request) (user any, ok bool)
	// Admin은 운영자 요청인지 본다(GET /admin/iap/stats). nil이거나 false면 없는 경로처럼 404다
	Admin func(r *http.Request) bool
	// AdminName은 운영자 요청을 보낸 사람의 이름을 준다(선택). 장부의 마감·다시 열기·검토·조정 분개에 누가 했는지 남긴다.
	// nil이거나 빈 값이면 "admin"으로 적는다. 이름이 없으면 검토의 "마감한 사람과 다른 사람" 조건을 볼 수 없어 보지 않는다
	// (검토 응답의 separationChecked가 false). "admin"은 예약된 이름이라 앱이 그 이름을 줘도 이름이 없는 것으로 본다
	AdminName func(r *http.Request) string
	// HTTP는 구글 알림 인증서를 받을 때 쓴다
	HTTP *http.Client

	users    *usersSQL // 사용자 테이블 설정. nil이면 기본(users(id)). New가 채운다
	usersErr error     // WithUsers의 이름이 틀렸을 때의 오류. 있으면 유저 줄 잠금이 모두 실패한다

	ledger          *iapLedgerConfig // 장부 설정(WithAccounting). nil이면 기본(UTC, 부가세·수수료 없음). journal.go
	ledgerErr       error            // 장부 설정이 틀렸을 때의 오류. 있으면 장부를 적지 않는다(틀린 시간대로 적지 않게)
	ledgerRunAt     time.Time        // 장부 단계를 마지막으로 돌린 때
	ledgerPosted    int              // 그때 적은 분개 수
	ledgerLastErr   string           // 그때의 오류(없으면 빈 값)
	ledgerCheckedAt time.Time        // 완전성 점검을 마지막으로 한 때
	ledgerPurgedAt  time.Time        // 보관 기간이 지난 분개를 마지막으로 지운 때
	ledgerRecogAt   time.Time        // 수익 인식을 마지막으로 끝까지 돌린 때(recognize.go)
	ledgerRecogCur  iapRecogCursor   // 수익 인식을 한 바퀴에 다 못 했을 때 다음 바퀴에 이어서 할 자리(빈 값이면 처음부터)
	ledgerFeeCur    int64            // 수수료 단계가 다음 바퀴에 이어서 볼 원장 번호(이 번호 다음부터. journal.go iapLedgerStage)
	ledgerFeeFull   bool             // 지금 수수료 단계가 처음부터 다시 훑는 중이다
	ledgerFeeAt     time.Time        // 수수료 단계가 처음부터 끝까지 마지막으로 훑은 때
	ledgerClock     func() time.Time // 장부가 보는 지금 시각. nil이면 time.Now(시험이 끝난 달을 정하려고 바꾼다)

	iapMu             sync.Mutex
	iapRenewalAt      time.Time                                             // 갱신 예정 고지를 마지막으로 찾은 때
	iapCatchUpAt      map[iap.Route]time.Time                               // 경로마다 스토어 목록으로 메우기를 마지막으로 돌린 때
	iapLoggedAt       time.Time                                             // 대조 요약 로그를 마지막으로 남긴 때
	iapOffProblem     string                                                // 결제 스위치는 켰는데 스토어가 하나도 켜지지 않은 이유. StartWorker가 되풀이해 알린다
	iapConfigProblems []string                                              // 켤 때 찾은 설정 문제(틀린 스토어 설정, 구글 알림 인증 없음). 경보와 운영자 통계에 나온다
	iapRejected       map[string]int                                        // 서버를 켠 뒤 거절한 알림 요청 수("경로/이유"). 운영자 통계에 나온다
	iapRejectLogs     map[string]*iapRejectLog                              // 받지 않은 알림의 로그를 종류마다 1분에 몇 줄까지만 남기려고 센다(notify.go)
	iapRefundCap      int                                                   // 24시간에 서버가 요청하는 환불의 상한(IAP_REFUND_DAILY_CAP). 0이면 기본값, 음수면 세기만 하고 환불하지 않는다
	iapPurgedAt       time.Time                                             // 보관 기간이 지난 기록을 마지막으로 지운 때(retention.go)
	iapAlertedAt      map[string]time.Time                                  // 경보 종류마다 로그를 마지막으로 남긴 때
	iapProbeProblems  map[string]string                                     // 경로마다 알림 연결 시험이 실패한 이유. 성공하면 지운다. 경보와 운영자 통계에 나온다
	iapWake           chan struct{}                                         // 새 알림이 오면 처리 작업을 깨운다
	iapPushAuth       func(ctx context.Context, authorization string) error // 구글 알림 요청의 인증 확인. 없으면 구글 알림을 받지 않는다
	// OnAlert는 경보("iap alert:" 로그)가 남을 때마다 같은 글로 불린다. 앱이 채운다(메신저로 보내기 등). 없으면 로그만 남는다.
	// 정기 처리 안에서 불리므로 오래 걸리면 안 된다(받는 쪽이 따로 보내고 바로 돌아와야 한다). New가 끝난 뒤, StartWorker 전에 채운다.
	// 켤 때 찾은 설정 문제는 New에서 로그로만 남고, 첫 대조(1분 안)가 config 경보로 다시 올리면서 여기로 온다
	OnAlert func(msg string)
	// Webhooks는 권한 변경 이벤트를 밀어 줄 곳이다(spec.md 14.7). 비어 있으면 보내지 않는다(꺼내 가기 Events는 늘 된다).
	// StartWorker가 받는 곳마다 보내기를 띄운다. 서버가 여러 대여도 받는 곳마다 한 대만 보낸다
	Webhooks []Webhook
	// Publishers는 이벤트를 다른 시스템으로 낼 출구다(Kafka는 iapkit/kafka 모듈, docs/msa.md 4.3). 이름은 웹훅과 겹치면 안 된다
	Publishers []Publisher
	// Metrics는 운영 지표를 받는다(이슈 #52). 앱이 쓰는 지표 라이브러리에 맞춰 채운다. 없으면 지표는 없다.
	// 지급 판정의 잠금 밖에서 불리고, 패닉은 삼킨다. New가 끝난 뒤, 경로와 StartWorker 전에 채운다. 이름과 뜻은 docs/spec.md 13장
	Metrics Metrics
	// EventKeep은 권한 변경 이벤트(iap_events)의 보존 기간이다. 0이면 30일, 1일보다 짧으면 1일(spec.md 14.5).
	// 받는 쪽이 이보다 오래 읽지 않으면 커서가 410(ErrEventsExpired)이 된다
	EventKeep    time.Duration
	modOn        sync.Map // 깔린 것으로 확인한 선택 모듈(modules.go)
	modOffLogged sync.Map // 정기 처리가 "모듈 없음"을 한 번 남긴 모듈
}

// New는 결제 서버를 만든다. stores가 비어 있으면 결제를 끈 것이다(경로도 정기 처리도 없다).
// 구글 경로가 있으면 구글 알림 요청의 인증 설정(IAP_GOOGLE_PUSH_AUDIENCE, IAP_GOOGLE_PUSH_EMAIL)을 환경 변수에서 읽는다.
// 사용자 테이블이 users(id)가 아니면 opts에 WithUsers를 준다(Migrate에도 같은 값을 준다).
func New(db *pgxpool.Pool, stores map[iap.Route]iap.Store, rules Rules, sandbox bool, opts ...Option) *Kit {
	k := &Kit{DB: db, IAP: stores, IAPRules: rules, IAPSandbox: sandbox, HTTP: &http.Client{Timeout: 8 * time.Second}, iapWake: make(chan struct{}, 1)}
	o := applyOptions(opts)
	if u, err := buildUsers(o.users); err != nil {
		k.usersErr = err
		k.iapConfigProblems = append(k.iapConfigProblems, err.Error())
		log.Printf("iap alert: %v", err)
	} else {
		k.users = u
	}
	if o.accounting != nil {
		if c, err := buildLedgerConfig(*o.accounting); err != nil {
			k.ledgerErr = err
			k.iapConfigProblems = append(k.iapConfigProblems, err.Error())
			log.Printf("iap alert: %v", err)
		} else {
			k.ledger = c
		}
	}
	if storeConfigProblem != "" {
		if len(stores) > 0 {
			k.iapConfigProblems = append(k.iapConfigProblems, storeConfigProblem)
		} else {
			// 켜진 스토어가 하나도 없다. 대조가 돌지 않아 경보를 실을 곳이 없으니 StartWorker가 따로 되풀이해 알린다
			k.iapOffProblem = storeConfigProblem
		}
	}
	k.iapRefundCap = refundCapFromEnv(os.Getenv("IAP_REFUND_DAILY_CAP"))
	k.SalesPaused = envOn(os.Getenv("IAP_SALES_PAUSED"))
	if stores[iap.RouteGoogle] != nil {
		k.iapPushAuth = k.iapGooglePushAuth()
		if k.iapPushAuth == nil {
			// 구글 알림 주소가 열리지 않는다. 환불·갱신은 6시간마다 도는 메우기와 구독 재조회로만 따라온다
			p := "google push auth not configured (IAP_GOOGLE_PUSH_AUDIENCE, IAP_GOOGLE_PUSH_EMAIL): google notifications route is off"
			log.Printf("iap alert: %s", p)
			k.iapConfigProblems = append(k.iapConfigProblems, p)
		}
	}
	return k
}

// Enabled는 결제 경로(스토어 또는 PG)가 하나라도 켜져 있는지다.
func (s *Kit) Enabled() bool { return s != nil && (len(s.IAP) > 0 || len(s.Payments) > 0) }

// Routes는 결제 API와 스토어 알림 주소를 붙인다. 결제가 꺼져 있으면 아무것도 붙이지 않는다.
func (s *Kit) Routes(m *http.ServeMux) {
	if !s.Enabled() {
		return
	}
	s.routeIAP(m)
	s.routeIAPNotify(m)
	s.routeWebPay(m)
}

// StartWorker는 정기 대조(알림 처리 재시도, 스토어 확인, 환불, 갱신 고지)를 돌린다. 결제가 꺼져 있으면 아무 일도 하지 않는다.
// 결제 스위치는 켰는데 설정이 틀려 스토어가 하나도 켜지지 않았으면, 한 시간에 한 번 경보 로그를 남긴다
// (결제 경로와 /admin/iap/stats가 모두 없어 달리 알릴 곳이 없다. 바깥에서는 /healthz의 iap가 false로 보인다).
func (s *Kit) StartWorker(ctx context.Context) {
	if !s.Enabled() {
		if s != nil && s.iapOffProblem != "" {
			go func() {
				ticker := time.NewTicker(time.Hour)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						s.alert(s.iapOffProblem + " (all stores off)")
					}
				}
			}()
		}
		return
	}
	s.StartIAPWorker(ctx)
	s.startWebhooks(ctx)
	s.startPublishers(ctx)
}

// alert는 경보를 로그에 남기고 OnAlert가 있으면 같은 글을 전한다.
func (s *Kit) alert(msg string) {
	log.Printf("iap alert: %s", msg)
	if s.OnAlert != nil {
		s.OnAlert(msg)
	}
}

// user는 요청의 유저다. 앱의 Auth가 응답을 썼으면 errAnswered를 돌려 wrap이 더 쓰지 않게 한다.
func (s *Kit) user(w http.ResponseWriter, r *http.Request) (userID, error) {
	switch {
	case s.AuthID != nil:
		v, ok := s.AuthID(w, r)
		if !ok {
			return userID{}, errAnswered
		}
		u, err := s.userOf(v)
		if err != nil {
			return userID{}, err
		}
		return u, nil
	case s.Auth != nil:
		v, ok := s.Auth(w, r)
		if !ok {
			return userID{}, errAnswered
		}
		return s.userOf(v)
	}
	return userID{}, unauthorized
}

// adminOK는 운영자 요청인지다. 다른 사이트의 페이지가 보낸 바꾸는 요청은 Admin에 묻지 않고 거절한다
// (Admin이 쿠키로 확인하면 로그인한 운영자의 브라우저가 쿠키를 붙여 보낸다). 브라우저가 아닌 요청에는 이 헤더가 없다.
func (s *Kit) adminOK(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	return s.Admin != nil && s.Admin(r)
}

// --- HTTP 도우미. 오류 응답 모양은 {"error":{"code","message"}}다.

type apiError struct {
	status        int
	code, message string
}

func (e apiError) Error() string { return e.message }

// keyedError는 문구를 Rules.message(key)로 정하는 오류다(앱이 Rules.Messages로 바꿀 수 있다)
type keyedError struct {
	status    int
	code, key string
}

func (e keyedError) Error() string { return DefaultMessages[e.key] }

var (
	bad          = keyedError{400, "bad_request", "bad_request"}
	unauthorized = keyedError{401, "unauthorized", "unauthorized"}
	notFound     = keyedError{404, "not_found", "not_found"}
	// errAnswered는 Auth가 이미 응답을 썼다는 뜻이다
	errAnswered = errors.New("iapkit: response already written")
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// fail은 기본 문구로 오류 응답을 쓴다(시험용). 서버는 Kit.wrap이 Rules.fail로 문구를 바꿔 쓴다
func fail(w http.ResponseWriter, err error) { Rules{}.fail(w, err) }

// failure는 오류 하나를 응답으로 바꾼 결과다. 응답(fail)과 지표 사유(verifyReason)가 같은 분류를 쓰게 한다.
type failure struct {
	status  int
	code    string
	key     string // 문구 키. message가 있으면 쓰지 않는다
	message string // apiError가 직접 가진 문구(direct일 때만 쓴다)
	direct  bool
	note    string // 비어 있지 않으면 예상 밖 오류라 이 머리말로 기록한다
}

// classifyFailure는 오류의 상태 코드와 오류 코드를 정한다. Rules.fail의 응답 규칙이 곧 이 함수다.
func classifyFailure(err error) failure {
	var ke keyedError
	var ae apiError
	switch {
	case errors.As(err, &ke):
		return failure{status: ke.status, code: ke.code, key: ke.key}
	case errors.As(err, &ae):
		return failure{status: ae.status, code: ae.code, message: ae.message, direct: true}
	}
	var pe *pgconn.PgError
	switch {
	case errors.As(err, &pe) && (strings.HasPrefix(pe.Code, "23") || strings.HasPrefix(pe.Code, "22")):
		ke = bad
	case errors.Is(err, pgx.ErrNoRows):
		ke = notFound
	case iapDBBusy(err):
		// 잠금을 기다리다 끊김(iapBegin의 제한 시간). 5xx라 앱은 거래를 끝내지 않고 다시 낸다
		return failure{status: 503, code: "iap_busy", key: "iap_busy", note: "iap request busy"}
	default:
		return failure{status: 500, code: "internal_error", key: "internal_error", note: "iap request failed"}
	}
	return failure{status: ke.status, code: ke.code, key: ke.key}
}

func (r Rules) fail(w http.ResponseWriter, err error) { r.failReq(w, "", err) }

// failReq는 fail과 같고, 남기는 로그에 요청 ID를 붙인다(다른 서비스 로그와 맞춰 보려고).
func (r Rules) failReq(w http.ResponseWriter, rid string, err error) {
	if errors.Is(err, errAnswered) {
		return
	}
	f := classifyFailure(err)
	if f.note != "" {
		if rid != "" {
			log.Printf("%s: %v req=%s", f.note, err, rid)
		} else {
			log.Printf("%s: %v", f.note, err)
		}
	}
	msg := f.message
	if !f.direct {
		msg = r.message(f.key)
	}
	writeJSON(w, f.status, map[string]any{"error": map[string]string{"code": f.code, "message": msg}})
}

type handler func(http.ResponseWriter, *http.Request) error

// wrap은 키트 경로 하나를 감싼다: 요청 ID를 정해 ctx와 응답 헤더에 싣고(requestid.go), 오류를 응답으로 바꾼다.
func (s *Kit) wrap(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rid := requestIDOf(r)
		w.Header().Set(RequestIDHeader, rid)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, rid))
		if err := h(w, r); err != nil {
			s.IAPRules.failReq(w, rid, err)
		}
	}
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v); err != nil {
		return bad
	}
	return nil
}
