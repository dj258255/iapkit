package iap

import (
	"context"
	"errors"
	"testing"
)

type fakeProbeAPI struct {
	code   int
	body   string
	err    error
	asked  string
	status string
}

func (f *fakeProbeAPI) SendRequestTestNotification(ctx context.Context) (int, []byte, error) {
	return f.code, []byte(f.body), f.err
}

func (f *fakeProbeAPI) GetTestNotificationStatus(ctx context.Context, token string) (int, []byte, error) {
	f.asked = token
	return f.code, []byte(f.status), f.err
}

func TestAppleProbe(t *testing.T) {
	ctx := context.Background()
	a := &Apple{probe: &fakeProbeAPI{code: 200, body: `{"testNotificationToken":"abc"}`}}
	if token, err := a.Probe(ctx); err != nil || token != "abc" {
		t.Fatalf("token %q %v", token, err)
	}
	for name, api := range map[string]*fakeProbeAPI{
		"http error":     {code: 404, body: `{"errorCode":4040009}`},
		"no token":       {code: 200, body: `{}`},
		"not json":       {code: 200, body: `oops`},
		"network":        {err: errors.New("down")},
		"not configured": nil,
	} {
		a := &Apple{}
		if api != nil {
			a.probe = api
		}
		if token, err := a.Probe(ctx); err == nil || token != "" {
			t.Fatalf("%s: token %q err %v", name, token, err)
		}
	}
}

func TestAppleProbeResult(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		status   string
		code     int
		result   string
		ok, sent bool
		fails    bool
	}{
		"delivered":  {`{"signedPayload":"x","sendAttempts":[{"attemptDate":10,"sendAttemptResult":"SUCCESS"}]}`, 200, "SUCCESS", true, true, false},
		"refused":    {`{"sendAttempts":[{"attemptDate":10,"sendAttemptResult":"UNSUCCESSFUL_HTTP_RESPONSE_CODE"}]}`, 200, "UNSUCCESSFUL_HTTP_RESPONSE_CODE", false, true, false},
		"not yet":    {`{"sendAttempts":[]}`, 200, "", false, false, false},
		"no field":   {`{}`, 200, "", false, false, false},
		"not found":  {`{"errorCode":4040008}`, 404, "", false, false, false}, // 결과가 아직 없다로 본다
		"http error": {`{"errorCode":5000001}`, 500, "", false, false, true},
		"not json":   {`oops`, 200, "", false, false, true},
		// 순서와 상관없이 가장 늦은 시도를 본다: 처음에는 실패했다가 다시 보내 성공한 경우와 그 반대
		"retry won":   {`{"sendAttempts":[{"attemptDate":20,"sendAttemptResult":"SUCCESS"},{"attemptDate":10,"sendAttemptResult":"TIMED_OUT"}]}`, 200, "SUCCESS", true, true, false},
		"latest lost": {`{"sendAttempts":[{"attemptDate":10,"sendAttemptResult":"SUCCESS"},{"attemptDate":20,"sendAttemptResult":"TLS_ISSUE"}]}`, 200, "TLS_ISSUE", false, true, false},
	} {
		api := &fakeProbeAPI{code: c.code, status: c.status}
		result, ok, sent, err := (&Apple{probe: api}).ProbeResult(ctx, "abc")
		if (err != nil) != c.fails || result != c.result || ok != c.ok || sent != c.sent {
			t.Fatalf("%s: %q ok=%v sent=%v err=%v", name, result, ok, sent, err)
		}
		if api.asked != "abc" {
			t.Fatalf("%s: asked %q", name, api.asked)
		}
	}
	if _, _, _, err := (&Apple{}).ProbeResult(ctx, "abc"); err == nil {
		t.Fatalf("not configured should fail")
	}
}

// 출시 전(운영 조회가 된 적 없음)의 401은 "아직"이고, 운영 조회가 된 뒤의 401은 고장이다
func TestAppleProbeNotReady(t *testing.T) {
	ctx := context.Background()
	a := &Apple{probe: &fakeProbeAPI{code: 401, err: errors.New("unauthorized")}}
	if _, err := a.Probe(ctx); !errors.Is(err, ErrProbeNotReady) {
		t.Fatalf("before release: %v", err)
	}
	a.prodHistoryOK.Store(true)
	if _, err := a.Probe(ctx); err == nil || errors.Is(err, ErrProbeNotReady) {
		t.Fatalf("after production worked, 401 is a failure: %v", err)
	}
	b := &Apple{probe: &fakeProbeAPI{code: 500, err: errors.New("down")}}
	if _, err := b.Probe(ctx); err == nil || errors.Is(err, ErrProbeNotReady) {
		t.Fatalf("500 is a failure: %v", err)
	}
}

// 출시 전(운영 401)에는 샌드박스에 요청하고, 결과도 샌드박스에 묻는다. 운영 조회가 된 뒤에는 샌드박스로 넘어가지 않는다
func TestAppleProbeSandboxBeforeRelease(t *testing.T) {
	ctx := context.Background()
	prod := &fakeProbeAPI{code: 401, err: errors.New("unauthorized")}
	sand := &fakeProbeAPI{code: 200, body: `{"testNotificationToken":"abc"}`, status: `{"sendAttempts":[{"attemptDate":10,"sendAttemptResult":"SUCCESS"}]}`}
	a := &Apple{probe: prod, sandboxProbe: sand}
	token, err := a.Probe(ctx)
	if err != nil || token != "sandbox:abc" {
		t.Fatalf("token %q %v", token, err)
	}
	result, ok, sent, err := a.ProbeResult(ctx, token)
	if err != nil || !ok || !sent || result != "SUCCESS" {
		t.Fatalf("result %q ok=%v sent=%v err=%v", result, ok, sent, err)
	}
	if sand.asked != "abc" || prod.asked != "" {
		t.Fatalf("asked sandbox %q production %q", sand.asked, prod.asked)
	}
	// 샌드박스 요청이 실패하면 건너뛰지 않고 실패로 알린다(알림 주소를 적지 않은 경우 등)
	b := &Apple{probe: prod, sandboxProbe: &fakeProbeAPI{code: 404, body: `{"errorCode":4040009}`, err: errors.New("not found")}}
	if _, err := b.Probe(ctx); err == nil || errors.Is(err, ErrProbeNotReady) {
		t.Fatalf("sandbox failure should be a failure: %v", err)
	}
	// 샌드박스도 401이면 아직 시험할 수 없는 상태다
	c := &Apple{probe: prod, sandboxProbe: &fakeProbeAPI{code: 401, err: errors.New("unauthorized")}}
	if _, err := c.Probe(ctx); !errors.Is(err, ErrProbeNotReady) {
		t.Fatalf("sandbox 401: %v", err)
	}
	// 운영 조회가 된 뒤의 401은 고장이다. 샌드박스로 넘어가 통과시키지 않는다
	d := &Apple{probe: prod, sandboxProbe: sand}
	d.prodHistoryOK.Store(true)
	if _, err := d.Probe(ctx); err == nil || errors.Is(err, ErrProbeNotReady) {
		t.Fatalf("after production worked: %v", err)
	}
	// 운영 표는 운영에 묻는다
	e := &Apple{probe: &fakeProbeAPI{code: 200, status: `{"sendAttempts":[]}`}, sandboxProbe: sand}
	sand.asked = ""
	if _, _, _, err := e.ProbeResult(ctx, "xyz"); err != nil || sand.asked != "" {
		t.Fatalf("production token asked sandbox %q err %v", sand.asked, err)
	}
}
