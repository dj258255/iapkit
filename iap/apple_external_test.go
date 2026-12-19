package iap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/awa/go-iap/appstore"
)

func TestDecodeExternalPurchaseToken(t *testing.T) {
	raw := `{"appAppleId":1234567890,"bundleId":"com.example","tokenCreationDate":1798700000000,"externalPurchaseId":"SANDBOX_0001",
		"tokenType":"SERVICES","tokenExpirationDate":1798703600000}`
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.StdEncoding} {
		tk, err := DecodeExternalPurchaseToken(enc.EncodeToString([]byte(raw)))
		if err != nil || tk.ExternalPurchaseID != "SANDBOX_0001" || tk.BundleID != "com.example" || tk.AppAppleID != 1234567890 || tk.TokenType != ExternalTokenServices ||
			tk.CreatedAt.UnixMilli() != 1798700000000 || tk.ExpiresAt.UnixMilli() != 1798703600000 || !tk.Sandbox() || tk.Env() != EnvSandbox {
			t.Fatalf("토큰 %+v %v", tk, err)
		}
	}
	// 안내 시트 토큰: 종류 · 만료 없음
	tk, err := DecodeExternalPurchaseToken(base64.RawURLEncoding.EncodeToString([]byte(`{"bundleId":"com.example","tokenCreationDate":1,"externalPurchaseId":"0001"}`)))
	if err != nil || tk.TokenType != "" || !tk.ExpiresAt.IsZero() || tk.Env() != EnvProduction {
		t.Fatalf("시트 토큰 %+v %v", tk, err)
	}
	for _, bad := range []string{"", "!!!", base64.RawURLEncoding.EncodeToString([]byte(`{"bundleId":"x"}`)), base64.RawURLEncoding.EncodeToString([]byte(`[]`))} {
		if _, err := DecodeExternalPurchaseToken(bad); err == nil {
			t.Errorf("%q가 통과", bad)
		}
	}
}

// EXTERNAL_PURCHASE_TOKEN 알림은 data가 없고 토큰에 번들 ID가 있다
func TestAppleExternalTokenNotice(t *testing.T) {
	body := map[string]any{"notificationType": "EXTERNAL_PURCHASE_TOKEN", "subtype": "UNREPORTED", "notificationUUID": "u-ext",
		"externalPurchaseToken": map[string]any{"externalPurchaseId": "SANDBOX_77", "tokenCreationDate": 1798700000000, "appAppleId": 1, "bundleId": "com.example.app"}}
	payload, _ := json.Marshal(body)
	signed := "eyJhbGciOiJFUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
	a := &Apple{bundleID: "com.example.app", verifyNotice: func(s string, into *appstore.SubscriptionNotificationV2DecodedPayload) error {
		return jwsBody(s, into)
	}}
	env, _ := json.Marshal(map[string]string{"signedPayload": signed})
	n, err := a.ParseNotice(env)
	if err != nil || n.ExternalToken == nil || n.ExternalToken.ExternalPurchaseID != "SANDBOX_77" || n.Env != EnvSandbox || n.Target != nil || n.Type != "EXTERNAL_PURCHASE_TOKEN/UNREPORTED" {
		t.Fatalf("알림 %+v %v", n, err)
	}
	a.bundleID = "com.other"
	if _, err := a.ParseNotice(env); !errors.Is(err, ErrWrongApp) {
		t.Fatalf("다른 앱 %v", err)
	}
}

func testECKey(t *testing.T) []byte {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestAppleExternalClient(t *testing.T) {
	var hits []string
	status := 200
	h := func(tag string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hits = append(hits, tag+" "+r.Method+" "+r.URL.Path)
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				t.Errorf("JWT 없음")
			}
			switch {
			case r.Method == http.MethodGet:
				w.WriteHeader(404)
			case status == 400:
				w.WriteHeader(400)
				w.Write([]byte(`{"errorCode":4000006,"errorMessage":"Invalid request identifier."}`))
			default:
				w.WriteHeader(status)
			}
		}
	}
	prod, sbox := httptest.NewServer(h("prod")), httptest.NewServer(h("sbox"))
	defer prod.Close()
	defer sbox.Close()
	a := NewAppleExternal(AppleExternalConfig{KeyP8: testECKey(t), KeyID: "K", IssuerID: "I", BundleID: "com.example", BaseURL: prod.URL, SandboxURL: sbox.URL})
	ctx := context.Background()
	if err := a.Send(ctx, ExternalReport{RequestIdentifier: "r1", ExternalPurchaseID: "0001", Status: ExternalReportNoLineItem}); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(ctx, ExternalReport{RequestIdentifier: "r2", ExternalPurchaseID: "SANDBOX_1", Status: ExternalReportNoLineItem}); err != nil {
		t.Fatal(err)
	}
	if hits[0] != "prod PUT /externalPurchase/v1/reports" || hits[1] != "sbox PUT /externalPurchase/v1/reports" {
		t.Fatalf("주소 %v", hits)
	}
	status = 400
	var pe *PaymentError
	if err := a.Send(ctx, ExternalReport{RequestIdentifier: "r3", ExternalPurchaseID: "0001"}); !errors.As(err, &pe) || !pe.Final || pe.Code != "4000006" {
		t.Fatalf("400 %v", err)
	}
	for _, st := range []int{401, 429, 500} {
		status = st
		if err := a.Send(ctx, ExternalReport{RequestIdentifier: "r4", ExternalPurchaseID: "0001"}); !errors.Is(err, ErrPaymentUnknown) {
			t.Fatalf("%d %v", st, err)
		}
	}
	if err := a.Get(ctx, "r9", true); !errors.Is(err, ErrExternalReportNotFound) || hits[len(hits)-1] != "sbox GET /externalPurchase/v1/reports/r9" {
		t.Fatalf("조회 %v %v", err, hits)
	}
}

func TestAppleExternalFromEnv(t *testing.T) {
	if a, err := AppleExternalFromEnv(env(nil)); a != nil || err != nil {
		t.Fatalf("꺼짐 %v %v", a, err)
	}
	if _, err := AppleExternalFromEnv(env(map[string]string{envAppleExternal: "on"})); err == nil {
		t.Fatal("키 없이 켜짐")
	}
	if _, err := AppleExternalFromEnv(env(map[string]string{envAppleExternal: "yes"})); err == nil {
		t.Fatal("모르는 값")
	}
	a, err := AppleExternalFromEnv(env(map[string]string{envAppleExternal: "on",
		envAppleKey: "-----BEGIN PRIVATE KEY-----\\nabc\\n-----END PRIVATE KEY-----", envAppleKeyID: "K", envAppleIssuer: "I", envAppleBundle: "com.example.app"}))
	if err != nil || a == nil || a.BundleID() != "com.example.app" {
		t.Fatalf("켜짐 %v %v", a, err)
	}
}
