package iapkit

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// 요청 ID(spec.md 2.6, #102): 서비스를 넘나드는 요청 하나를 로그와 이벤트에서 같은 값으로 찾는다. 분산 추적의 최소형이다.
//
//   - 헤더는 X-Request-Id. 들어온 값이 모양에 맞으면 그대로 쓰고, 없으면 W3C traceparent의 trace-id를, 그것도 없으면 새로 만든다
//   - 응답에 같은 헤더로 돌려준다
//   - 키트가 여는 트랜잭션에 심어(set_config('iapkit.request_id', …, true)) 트리거가 넣는 이벤트(iap_events.request_id)에 실린다
//   - 앱의 트랜잭션에서 키트 함수를 부르면(구성 A) TagTx로 같은 값을 심는다

// RequestIDHeader는 요청 ID를 주고받는 헤더 이름이다.
const RequestIDHeader = "X-Request-Id"

// 로그에 그대로 찍히므로 공백·줄바꿈·따옴표를 받지 않는다(로그 줄을 꾸며 넣지 못하게). 128자까지
var requestIDShape = regexp.MustCompile(`^[A-Za-z0-9._:/+=@-]{1,128}$`)

// traceparent: 버전-trace_id(32 hex)-parent_id(16 hex)-flags. trace_id가 모두 0이면 무효
var traceparentShape = regexp.MustCompile(`^[0-9a-f]{2}-([0-9a-f]{32})-[0-9a-f]{16}-[0-9a-f]{2}$`)

type requestIDKey struct{}

// WithRequestID는 ctx에 요청 ID를 싣는다. 모양이 틀린 값은 싣지 않는다.
func WithRequestID(ctx context.Context, id string) context.Context {
	if !requestIDShape.MatchString(id) {
		return ctx
	}
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID는 ctx의 요청 ID다. 없으면 빈 값.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// requestIDOf는 요청에서 쓸 ID를 고른다: ctx에 이미 있으면(바깥 미들웨어) 그것, X-Request-Id, traceparent의 trace-id, 새 값 순.
func requestIDOf(r *http.Request) string {
	if id := RequestID(r.Context()); id != "" {
		return id
	}
	if id := strings.TrimSpace(r.Header.Get(RequestIDHeader)); requestIDShape.MatchString(id) {
		return id
	}
	if m := traceparentShape.FindStringSubmatch(strings.TrimSpace(r.Header.Get("traceparent"))); m != nil && m[1] != strings.Repeat("0", 32) {
		return m[1]
	}
	return uuid.NewString()
}

// RequestIDMiddleware는 요청마다 ID를 정해 ctx에 싣고 응답 헤더로 돌려준다. 키트 경로는 이미 이렇게 하므로,
// 앱이 키트 밖의 자기 경로에도 같은 ID를 쓰고 싶을 때 mux 전체를 감싼다.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := requestIDOf(r)
		w.Header().Set(RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// TagTx는 ctx의 요청 ID를 이 트랜잭션에 심는다. 이 트랜잭션에서 권한이 바뀌면 이벤트에 그 ID가 실린다.
// 키트가 여는 트랜잭션은 이미 심는다. 앱이 연 트랜잭션에서 키트 함수(Grant 등)를 부를 때 쓴다. ID가 없으면 아무것도 하지 않는다.
func TagTx(ctx context.Context, tx pgx.Tx) error {
	id := RequestID(ctx)
	if id == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `SELECT set_config('iapkit.request_id', $1, true)`, id)
	return err
}
