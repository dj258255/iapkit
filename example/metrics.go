package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// textMetrics는 iapkit.Metrics를 라이브러리 없이 채운 본보기다. GET /metrics가 Prometheus 글 형식으로 보여 준다.
// 실제 앱은 쓰던 지표 라이브러리(Prometheus 클라이언트, OpenTelemetry 등)로 같은 세 메서드를 채우면 된다.
// 걸린 시간은 개수와 합만 낸다(_count, _sum). 이 경로는 인증이 없으니 실제 앱에서는 내부망에만 연다.
type textMetrics struct {
	mu     sync.Mutex
	values map[string]float64
}

func newTextMetrics() *textMetrics { return &textMetrics{values: map[string]float64{}} }

func series(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%q", k, labels[k])
	}
	return name + "{" + strings.Join(parts, ",") + "}"
}

func (m *textMetrics) Inc(name string, labels map[string]string) {
	m.mu.Lock()
	m.values[series(name, labels)]++
	m.mu.Unlock()
}

func (m *textMetrics) Observe(name string, seconds float64, labels map[string]string) {
	m.mu.Lock()
	m.values[series(name+"_count", labels)]++
	m.values[series(name+"_sum", labels)] += seconds
	m.mu.Unlock()
}

func (m *textMetrics) Gauge(name string, v float64, labels map[string]string) {
	m.mu.Lock()
	m.values[series(name, labels)] = v
	m.mu.Unlock()
}

func (m *textMetrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	lines := make([]string, 0, len(m.values))
	for k, v := range m.values {
		lines = append(lines, fmt.Sprintf("%s %g", k, v))
	}
	m.mu.Unlock()
	sort.Strings(lines)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	_, _ = fmt.Fprintln(w, strings.Join(lines, "\n"))
}
