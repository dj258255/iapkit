package iap

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/awa/go-iap/appstore/api"
	"google.golang.org/api/androidpublisher/v3"
)

type fakeExtendAPI struct {
	status int
	err    error
	got    *[]string
}

func (f fakeExtendAPI) ExtendSubscriptionRenewalDate(_ context.Context, original string, body api.ExtendRenewalDateRequest) (int, error) {
	*f.got = append(*f.got, original)
	if body.ExtendReasonCode != 3 || body.RequestIdentifier == "" {
		return 400, errors.New("사유 코드는 3(서비스 장애), 요청 이름은 꼭")
	}
	return f.status, f.err
}

// 애플 연장: 200만 성공이다. 운영에 없는 구독(404)과 출시 전(401)은 샌드박스에 다시 요청한다. 날수는 1~90
func TestAppleExtend(t *testing.T) {
	var prod, sandbox []string
	a := &Apple{extend: fakeExtendAPI{status: 200, got: &prod}, sandboxExtend: fakeExtendAPI{status: 200, got: &sandbox}}
	if err := a.Extend(context.Background(), "orig-1", 3, "outage-1-7"); err != nil || len(prod) != 1 || len(sandbox) != 0 {
		t.Fatalf("운영 구독: %v %v %v", err, prod, sandbox)
	}
	for _, status := range []int{404, 401} {
		prod, sandbox = nil, nil
		a = &Apple{extend: fakeExtendAPI{status: status, err: errors.New("없음"), got: &prod}, sandboxExtend: fakeExtendAPI{status: 200, got: &sandbox}}
		if err := a.Extend(context.Background(), "orig-2", 3, "r"); err != nil || len(prod) != 1 || len(sandbox) != 1 {
			t.Fatalf("운영 %d → 샌드박스: %v %v %v", status, err, prod, sandbox)
		}
	}
	// 대상이 아닌 구독(403)은 샌드박스로 넘기지 않고 실패다
	prod, sandbox = nil, nil
	a = &Apple{extend: fakeExtendAPI{status: 403, got: &prod}, sandboxExtend: fakeExtendAPI{status: 200, got: &sandbox}}
	if err := a.Extend(context.Background(), "orig-3", 3, "r"); err == nil || len(sandbox) != 0 {
		t.Fatalf("403인데 성공하거나 샌드박스를 부름: %v %v", err, sandbox)
	}
	for _, days := range []int{0, -1, 91} {
		prod = nil
		if err := a.Extend(context.Background(), "orig-4", days, "r"); err == nil || len(prod) != 0 {
			t.Fatalf("%d일인데 스토어를 부름", days)
		}
	}
	if err := (&Apple{}).Extend(context.Background(), "o", 1, "r"); err == nil {
		t.Fatal("클라이언트가 없는데 성공")
	}
}

// 구글 연장: 구독을 조회해 받은 etag와 초 단위 기간으로 defer를 부른다. etag가 없으면 부르지 않는다
func TestGoogleExtend(t *testing.T) {
	var calls []string
	g := &Google{packageName: "com.example.app", api: fakeGoogleAPI{calls: &calls, sub: &androidpublisher.SubscriptionPurchaseV2{Etag: "etag-1"}}}
	if err := g.Extend(context.Background(), "tok", 3, "ignored"); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != "defer com.example.app tok etag-1 259200s" {
		t.Fatalf("defer 호출: %v", calls)
	}
	calls = nil
	g = &Google{packageName: "com.example.app", api: fakeGoogleAPI{calls: &calls, sub: &androidpublisher.SubscriptionPurchaseV2{}}}
	if err := g.Extend(context.Background(), "tok", 3, ""); err == nil || !strings.Contains(err.Error(), "etag") || len(calls) != 0 {
		t.Fatalf("etag 없는 구독: %v %v", err, calls)
	}
	g = &Google{packageName: "com.example.app", api: fakeGoogleAPI{calls: &calls, err: errors.New("구글 장애"), sub: &androidpublisher.SubscriptionPurchaseV2{Etag: "e"}}}
	if err := g.Extend(context.Background(), "tok", 3, ""); err == nil {
		t.Fatal("조회가 실패했는데 성공")
	}
	if err := g.Extend(context.Background(), "tok", 0, ""); err == nil {
		t.Fatal("0일인데 성공")
	}
}
