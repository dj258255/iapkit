package iap

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGoogleExternalErrors(t *testing.T) {
	status, reason := 0, "r"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(`{"error":{"code":0,"message":"m","errors":[{"reason":"` + reason + `"}]}}`))
	}))
	defer srv.Close()
	g, err := NewGoogleExternal(GoogleExternalConfig{PackageName: "com.example.app", Endpoint: srv.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx := GoogleExternalTransaction{ID: "iapkit-p1", Currency: "KRW", At: time.Now(), RegionCode: "KR", Token: "t"}
	var pe *PaymentError
	for _, c := range []struct {
		status int
		check  func(error) bool
	}{
		{400, func(err error) bool { return errors.As(err, &pe) && pe.Final && pe.Code == "r" }},
		{403, func(err error) bool { return errors.As(err, &pe) && pe.Final }},
		{409, func(err error) bool { return errors.Is(err, ErrGoogleExternalExists) }},
		{401, func(err error) bool { return errors.Is(err, ErrPaymentUnknown) }},
		{429, func(err error) bool { return errors.Is(err, ErrPaymentUnknown) }},
		{503, func(err error) bool { return errors.Is(err, ErrPaymentUnknown) }},
	} {
		status = c.status
		if err := g.Create(ctx, tx); !c.check(err) {
			t.Errorf("%d: %v", c.status, err)
		}
	}
	status, reason = 403, "quotaExceeded" // 할당량은 기다리면 풀린다
	if err := g.Create(ctx, tx); !errors.Is(err, ErrPaymentUnknown) {
		t.Fatalf("403 할당량 %v", err)
	}
	status = 404
	if _, err := g.Get(ctx, "iapkit-p1"); !errors.Is(err, ErrGoogleExternalNotFound) {
		t.Fatalf("조회 404 %v", err)
	}
	if err := g.Refund(ctx, GoogleExternalRefund{TransactionID: "iapkit-p1", RefundID: "x y", At: time.Now()}); !errors.As(err, &pe) {
		t.Fatalf("틀린 환불 ID %v", err)
	}
	if err := g.Create(ctx, GoogleExternalTransaction{ID: "has space"}); !errors.As(err, &pe) {
		t.Fatalf("틀린 거래 ID %v", err)
	}
	for id, ok := range map[string]bool{"iapkit-p123": true, "a_b-C9": true, "": false, "a.b": false, string(make([]byte, 64)): false} {
		if ValidGoogleExternalID(id) != ok {
			t.Errorf("%q", id)
		}
	}
}

func TestGoogleExternalFromEnv(t *testing.T) {
	if g, err := GoogleExternalFromEnv(env(nil)); g != nil || err != nil {
		t.Fatalf("꺼짐 %v %v", g, err)
	}
	if _, err := GoogleExternalFromEnv(env(map[string]string{envGoogleExternal: "on"})); err == nil {
		t.Fatal("키 없이 켜짐")
	}
	if _, err := GoogleExternalFromEnv(env(map[string]string{envGoogleExternal: "1"})); err == nil {
		t.Fatal("모르는 값")
	}
}
