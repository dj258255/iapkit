// Package iapkit은 [github.com/dj258255/iapkit/kit]을 예전 주소로도 쓰게 하는 별칭이다(v0.14.0에서 구현을 kit/로 옮겼다).
// 타입이 같아 두 주소를 섞어 써도 된다. 설명과 메서드는 kit에 있다. kit에 공개 이름을 더하면 여기에도 더한다(iapkit_test.go가 지킨다).
package iapkit

import (
	"context"
	"net/http"

	"github.com/dj258255/iapkit/iap"
	kit "github.com/dj258255/iapkit/kit" // 패키지 이름은 kit/에서도 iapkit이다
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type (
	Accounting       = kit.Accounting
	Catalog          = kit.Catalog
	Event            = kit.Event
	EventPage        = kit.EventPage
	EventPublisher   = kit.EventPublisher
	ExternalTax      = kit.ExternalTax
	ExternalTaxInput = kit.ExternalTaxInput
	FeeInput         = kit.FeeInput
	Kit              = kit.Kit
	Metrics          = kit.Metrics
	Module           = kit.Module
	OneTime          = kit.OneTime
	Option           = kit.Option
	Plan             = kit.Plan
	Publisher        = kit.Publisher
	Rounding         = kit.Rounding
	Rules            = kit.Rules
	StoreFee         = kit.StoreFee
	Subscription     = kit.Subscription
	Users            = kit.Users
	Webhook          = kit.Webhook
)

const (
	MetricNotifyFailed       = kit.MetricNotifyFailed
	MetricNotifyPending      = kit.MetricNotifyPending
	MetricNotifyProcessed    = kit.MetricNotifyProcessed
	MetricNotifyReceived     = kit.MetricNotifyReceived
	MetricNotifyRejected     = kit.MetricNotifyRejected
	MetricNotifyRetries      = kit.MetricNotifyRetries
	MetricOldestPendingSecs  = kit.MetricOldestPendingSecs
	MetricOldestUnconfirmedS = kit.MetricOldestUnconfirmedS
	MetricUnconfirmed        = kit.MetricUnconfirmed
	MetricVerifyFailures     = kit.MetricVerifyFailures
	MetricVerifyRequests     = kit.MetricVerifyRequests
	MetricVerifySeconds      = kit.MetricVerifySeconds
	ModuleEvents             = kit.ModuleEvents
	ModuleLedger             = kit.ModuleLedger
	ModuleWebPayments        = kit.ModuleWebPayments
	RecognizeDeferred        = kit.RecognizeDeferred
	RecognizeImmediate       = kit.RecognizeImmediate
	RequestIDHeader          = kit.RequestIDHeader
	RoundDown                = kit.RoundDown
	RoundHalfUp              = kit.RoundHalfUp
)

// 맵과 슬라이스는 kit의 것과 같은 값이다. 이 변수에 새 값을 넣어도 kit에는 닿지 않는다
var (
	AllModules        = kit.AllModules
	DefaultMessages   = kit.DefaultMessages
	DefaultMessagesEN = kit.DefaultMessagesEN
	ErrBadCursor      = kit.ErrBadCursor
	ErrEventsExpired  = kit.ErrEventsExpired
	ErrModuleOff      = kit.ErrModuleOff
)

// BillingKeysFromEnv: [kit.BillingKeysFromEnv]
func BillingKeysFromEnv() (map[string][]byte, string, error) { return kit.BillingKeysFromEnv() }

// EnvEnabled: [kit.EnvEnabled]
func EnvEnabled() bool { return kit.EnvEnabled() }

// Migrate: [kit.Migrate]
func Migrate(ctx context.Context, db *pgxpool.Pool, opts ...Option) error {
	return kit.Migrate(ctx, db, opts...)
}

// New: [kit.New]
func New(db *pgxpool.Pool, stores map[iap.Route]iap.Store, rules Rules, sandbox bool, opts ...Option) *Kit {
	return kit.New(db, stores, rules, sandbox, opts...)
}

// PaymentsFromEnv: [kit.PaymentsFromEnv]
func PaymentsFromEnv() map[iap.Route]iap.PaymentProvider { return kit.PaymentsFromEnv() }

// RequestID: [kit.RequestID]
func RequestID(ctx context.Context) string { return kit.RequestID(ctx) }

// RequestIDMiddleware: [kit.RequestIDMiddleware]
func RequestIDMiddleware(next http.Handler) http.Handler { return kit.RequestIDMiddleware(next) }

// SandboxFromEnv: [kit.SandboxFromEnv]
func SandboxFromEnv() bool { return kit.SandboxFromEnv() }

// Seed: [kit.Seed]
func Seed(ctx context.Context, db *pgxpool.Pool, c Catalog) error { return kit.Seed(ctx, db, c) }

// StoresFromEnv: [kit.StoresFromEnv]
func StoresFromEnv() map[iap.Route]iap.Store { return kit.StoresFromEnv() }

// TagTx: [kit.TagTx]
func TagTx(ctx context.Context, tx pgx.Tx) error { return kit.TagTx(ctx, tx) }

// WebhookSign: [kit.WebhookSign]
func WebhookSign(secret, id string, timestamp int64, body []byte) (string, error) {
	return kit.WebhookSign(secret, id, timestamp, body)
}

// WithAccounting: [kit.WithAccounting]
func WithAccounting(a Accounting) Option { return kit.WithAccounting(a) }

// WithModules: [kit.WithModules]
func WithModules(m ...Module) Option { return kit.WithModules(m...) }

// WithRequestID: [kit.WithRequestID]
func WithRequestID(ctx context.Context, id string) context.Context { return kit.WithRequestID(ctx, id) }

// WithUsers: [kit.WithUsers]
func WithUsers(u Users) Option { return kit.WithUsers(u) }
