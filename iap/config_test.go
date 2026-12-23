package iap

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestFromEnv(t *testing.T) {
	// 아무것도 없으면 결제가 꺼진 것이다
	stores, err := FromEnv(env(nil))
	if err != nil || len(stores) != 0 {
		t.Fatalf("빈 환경: %v %v", stores, err)
	}
	// 애플만 설정
	stores, err = FromEnv(env(map[string]string{
		envAppleKey: "-----BEGIN PRIVATE KEY-----\\nabc\\n-----END PRIVATE KEY-----", envAppleKeyID: "K", envAppleIssuer: "I", envAppleBundle: "com.example.app",
	}))
	if err != nil || stores[RouteApple] == nil || stores[RouteGoogle] != nil {
		t.Fatalf("애플만: %v %v", stores, err)
	}
	// 일부만 있으면 켜지지 않고, 오류에 빠진 이름은 나오되 값은 나오지 않는다
	_, err = FromEnv(env(map[string]string{envAppleKey: "-----BEGIN secret", envAppleKeyID: "K"}))
	if err == nil || !strings.Contains(err.Error(), envAppleIssuer) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("일부 설정: %v", err)
	}
	_, err = FromEnv(env(map[string]string{envGooglePkg: "com.example.app"}))
	if err == nil || !strings.Contains(err.Error(), envGoogleKey) {
		t.Fatalf("구글 일부 설정: %v", err)
	}
	// 구글만 틀려도 제대로 된 애플은 켜진다(오류는 함께 준다)
	stores, err = FromEnv(env(map[string]string{
		envAppleKey: "-----BEGIN PRIVATE KEY-----\\nabc\\n-----END PRIVATE KEY-----", envAppleKeyID: "K", envAppleIssuer: "I", envAppleBundle: "com.example.app",
		envGooglePkg: "com.example.app",
	}))
	if err == nil || stores[RouteApple] == nil || stores[RouteGoogle] != nil {
		t.Fatalf("구글만 틀림: %v %v", stores, err)
	}
}

func TestDecodeKey(t *testing.T) {
	pem := "-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----"
	for name, in := range map[string]string{
		"그대로":    pem,
		"글자 \\n": strings.ReplaceAll(pem, "\n", `\n`),
		"base64": base64.StdEncoding.EncodeToString([]byte(pem)),
		"앞뒤 공백":  "  " + pem + "\n",
	} {
		got, err := decodeKey(in, "-----BEGIN")
		if err != nil || string(got) != pem {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	for _, bad := range []string{"", "아무 글자", base64.StdEncoding.EncodeToString([]byte("not a key"))} {
		if _, err := decodeKey(bad, "-----BEGIN"); err == nil {
			t.Errorf("%q가 통과됨", bad)
		}
	}
}

// 한 줄짜리 입력 칸에 .p8을 붙이면 줄바꿈이 사라진다. 그래도 애플 클라이언트가 읽는 키가 나와야 한다
func TestDecodeKeyLostNewlines(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	p8 := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	for name, in := range map[string]string{
		"그대로":     p8,
		"줄바꿈 없음":  strings.ReplaceAll(p8, "\n", ""),
		"줄바꿈이 공백": strings.ReplaceAll(p8, "\n", " "),
		"윈도 줄바꿈":  strings.ReplaceAll(p8, "\n", "\r\n"),
		"글자 \\n":  strings.ReplaceAll(p8, "\n", `\n`),
		"base64":  base64.StdEncoding.EncodeToString([]byte(p8)),
	} {
		got, err := decodeKey(in, "-----BEGIN")
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		b, _ := pem.Decode(got)
		if b == nil || !bytes.Equal(b.Bytes, der) {
			t.Errorf("%s: 키를 읽지 못함", name)
		}
	}
	// 되살릴 수 없는 글은 손대지 않는다
	for _, bad := range []string{"-----BEGIN PRIVATE KEY-----", "-----BEGIN PRIVATE KEY-----!!!-----END PRIVATE KEY-----"} {
		if got, err := decodeKey(bad, "-----BEGIN"); err != nil || string(got) != bad {
			t.Errorf("%q: %q %v", bad, got, err)
		}
	}
}
