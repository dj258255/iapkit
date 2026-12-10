package iapkit

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// Metrics는 앱이 키트에 넘기는 운영 지표 수집기다(이슈 #52). 키트는 특정 지표 라이브러리를 쓰지 않는다.
// Prometheus, OpenTelemetry, expvar 등 앱이 쓰는 것에 맞춰 세 메서드만 채우면 된다.
// Kit.Metrics가 nil이면 아무 일도 하지 않는다. 이름과 뜻은 docs/spec.md 13장.
//
// 약속:
//   - 지급 판정의 잠금과 트랜잭션 밖에서만 불린다. 받는 쪽이 오래 걸려도 잠금이 길어지지 않는다
//   - 패닉이 나도 삼킨다. 지표가 틀려도 지급에는 영향이 없다
//   - 여러 고루틴에서 동시에 불린다. 받는 쪽이 안전해야 한다
//   - labels는 부르는 쪽이 다시 쓰지 않는다. 받는 쪽이 보관해도 된다
type Metrics interface {
	// Inc는 세는 값(counter)을 1 올린다
	Inc(name string, labels map[string]string)
	// Observe는 걸린 시간(초)을 기록한다(histogram, summary)
	Observe(name string, seconds float64, labels map[string]string)
	// Gauge는 지금 값을 알린다(처리 대기 수 등)
	Gauge(name string, value float64, labels map[string]string)
}

// 지표 이름. 바꾸면 앱의 대시보드가 깨지므로 판이 바뀔 때만 바꾼다.
const (
	MetricVerifyRequests     = "iapkit_verify_requests_total"                   // 구매 제출 요청 수. labels: route, result(ok|pending|failed)
	MetricVerifyFailures     = "iapkit_verify_failures_total"                   // 실패한 제출 수. labels: route, reason(오류 코드)
	MetricVerifySeconds      = "iapkit_verify_duration_seconds"                 // 제출 요청이 걸린 시간. labels: route, result
	MetricNotifyReceived     = "iapkit_notifications_received_total"            // 받은 알림 요청. labels: route, result(accepted|duplicate|test|rejected)
	MetricNotifyRejected     = "iapkit_notifications_rejected_total"            // 받지 않은 알림. labels: route, reason(auth|otherApp|malformed|unverified)
	MetricNotifyProcessed    = "iapkit_notifications_processed_total"           // 알림 처리 결과. labels: route, result(processed|ignored|failed)
	MetricNotifyRetries      = "iapkit_notification_retries_total"              // 실패해서 다시 시도하게 남긴 알림 수. labels: route
	MetricNotifyPending      = "iapkit_notifications_pending"                   // 받았지만 아직 처리하지 못한 알림 수(gauge)
	MetricNotifyFailed       = "iapkit_notifications_failed"                    // 실패해 재시도를 기다리는 알림 수(gauge)
	MetricUnconfirmed        = "iapkit_purchases_unconfirmed"                   // 스토어 확인을 못 마친 거래 수(gauge)
	MetricOldestPendingSecs  = "iapkit_oldest_pending_notification_age_seconds" // 가장 오래된 처리 대기 알림의 나이(gauge)
	MetricOldestUnconfirmedS = "iapkit_oldest_unconfirmed_purchase_age_seconds" // 가장 오래된 확인 대기 거래의 나이(gauge)
)

// emit은 지표를 안전하게 낸다. nil이면 아무것도 안 하고, 받는 쪽의 패닉은 삼킨다.
func (s *Kit) emit(f func(m Metrics)) {
	if s == nil || s.Metrics == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("iap metrics panic: %v", r)
		}
	}()
	f(s.Metrics)
}

func (s *Kit) metricInc(name string, labels map[string]string) {
	s.emit(func(m Metrics) { m.Inc(name, labels) })
}

func (s *Kit) metricGauge(name string, v float64) {
	s.emit(func(m Metrics) { m.Gauge(name, v, nil) })
}

// statusWriter는 응답 상태 코드를 기억한다(제출 성공이 200인지 202인지 가르려고)
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap은 http.ResponseController가 안쪽 writer를 찾게 한다
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// verifyReason은 제출 실패를 오류 코드로 바꾼다. 응답 코드와 같은 값이라 로그와 맞춰 볼 수 있다.
func verifyReason(err error) string {
	var ke keyedError
	var ae apiError
	switch {
	case errors.As(err, &ke):
		return ke.code
	case errors.As(err, &ae):
		return ae.code
	case iapDBBusy(err):
		return "iap_busy"
	}
	return "internal_error"
}

// iapSubmitMetered는 제출 처리(iapSubmit)를 지표와 함께 돌린다. 지표는 처리가 끝난 뒤에만 낸다(잠금 밖).
func (s *Kit) iapSubmitMetered(w http.ResponseWriter, r *http.Request) error {
	if s.Metrics == nil {
		return s.iapSubmit(w, r)
	}
	start := time.Now()
	sw := &statusWriter{ResponseWriter: w}
	var rt iap.Route
	err := s.iapSubmit(sw, r.WithContext(context.WithValue(r.Context(), submitRouteKey{}, &rt)))
	route := string(rt)
	if route == "" {
		route = "unknown" // 경로를 읽기 전에 거절됨(본문 오류, 인증 실패, 모르는 경로)
	}
	result := "ok"
	switch {
	case err != nil:
		result = "failed"
	case sw.status == http.StatusAccepted:
		result = "pending"
	}
	l := map[string]string{"route": route, "result": result}
	s.emit(func(m Metrics) {
		m.Inc(MetricVerifyRequests, l)
		m.Observe(MetricVerifySeconds, time.Since(start).Seconds(), l)
		if result == "failed" {
			reason := "unauthorized"
			if !errors.Is(err, errAnswered) {
				reason = verifyReason(err)
			}
			m.Inc(MetricVerifyFailures, map[string]string{"route": route, "reason": reason})
		}
	})
	return err
}

// submitRoute는 제출 요청이 가리킨 경로를 iapSubmit에서 지표 쪽으로 넘기는 칸이다(요청 본문은 iapSubmit이 읽는다)
type submitRouteKey struct{}

func noteSubmitRoute(ctx context.Context, route iap.Route) {
	if p, ok := ctx.Value(submitRouteKey{}).(*iap.Route); ok {
		*p = route
	}
}
