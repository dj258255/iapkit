package iap

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/awa/go-iap/appstore"
	"github.com/awa/go-iap/appstore/api"
	"google.golang.org/api/androidpublisher/v3"
)

func TestAppleNoticeHistory(t *testing.T) {
	var since int64
	// 서명된 본문마다 다른 알림이 풀리게 한다. "other"는 다른 앱, "broken"은 서명 실패다
	a := &Apple{bundleID: "com.example.app",
		api: fakeAppleAPI{since: &since, tx: &api.JWSTransaction{TransactionID: "300", OriginalTransactionId: "100", Type: api.AutoRenewable},
			history: []api.NotificationHistoryResponseItem{{SignedPayload: "u-1"}, {SignedPayload: "other"}, {SignedPayload: "broken"}, {SignedPayload: "u-2"}}},
		verifyNotice: func(signed string, into *appstore.SubscriptionNotificationV2DecodedPayload) error {
			if signed == "broken" {
				return errors.New("bad signature")
			}
			bundle := "com.example.app"
			if signed == "other" {
				bundle = "com.other"
			}
			*into = appstore.SubscriptionNotificationV2DecodedPayload{NotificationType: "DID_RENEW", NotificationUUID: signed,
				Data: appstore.SubscriptionNotificationV2Data{BundleID: bundle, Environment: "Production", SignedTransactionInfo: "signed"}}
			return nil
		}}
	got, skipped, err := a.NoticeHistory(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// 다른 앱의 알림은 조용히 빼고, 풀지 못한 것은 건수로 알린다
	if len(got) != 2 || skipped != 1 || got[0].Notice.ID != "u-1" || got[1].Notice.ID != "u-2" {
		t.Fatalf("이력: %+v skipped=%d", got, skipped)
	}
	if got[0].Notice.OriginalID != "100" || got[0].Payload != `{"signedPayload":"u-1"}` {
		t.Fatalf("알림 내용: %+v", got[0])
	}
	// 수신 경로가 받는 본문과 같은 모양이라 다시 풀 수 있다
	if n, err := a.ParseNotice([]byte(got[1].Payload)); err != nil || n.ID != "u-2" {
		t.Fatalf("다시 풀기: %+v %v", n, err)
	}
	// 애플 이력은 180일까지다. 더 옛날을 물어도 180일로 줄인다
	if _, _, err = a.NoticeHistory(context.Background(), time.Now().Add(-400*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if age := time.Since(time.UnixMilli(since)); age > 181*24*time.Hour || age < 179*24*time.Hour {
		t.Fatalf("시작 시각이 180일이 아님: %v", age)
	}
	// 조회 실패는 오류로 올린다
	a.api = fakeAppleAPI{lookup: errors.New("timeout")}
	if _, _, err = a.NoticeHistory(context.Background(), time.Now()); err == nil {
		t.Fatal("조회 실패인데 통과")
	}
}

// 상태 코드만 가진 오류(라이브러리의 httpStatusError 자리)
type statusErr int

func (e statusErr) Error() string   { return "status" }
func (e statusErr) StatusCode() int { return int(e) }

// 출시 전 앱: 운영 이력은 401, 샌드박스는 된다. 샌드박스 이력으로 메우고 오류로 치지 않는다
func TestAppleNoticeHistorySandbox(t *testing.T) {
	verify := func(signed string, into *appstore.SubscriptionNotificationV2DecodedPayload) error {
		*into = appstore.SubscriptionNotificationV2DecodedPayload{NotificationType: "DID_RENEW", NotificationUUID: signed,
			Data: appstore.SubscriptionNotificationV2Data{BundleID: "com.example.app", Environment: "Sandbox", SignedTransactionInfo: "signed"}}
		return nil
	}
	tx := &api.JWSTransaction{TransactionID: "300", OriginalTransactionId: "100", Type: api.AutoRenewable}
	item := func(ids ...string) (out []api.NotificationHistoryResponseItem) {
		for _, id := range ids {
			out = append(out, api.NotificationHistoryResponseItem{SignedPayload: id})
		}
		return
	}
	run := func(prod, sandbox fakeAppleAPI) ([]PastNotice, error) {
		prod.tx = tx
		a := &Apple{bundleID: "com.example.app", api: prod, sandboxHistory: sandbox, verifyNotice: verify}
		got, _, err := a.NoticeHistory(context.Background(), time.Now().Add(-time.Hour))
		return got, err
	}
	// 운영 401 + 샌드박스 성공: 샌드박스 이력, 오류 없음
	got, err := run(fakeAppleAPI{lookup: statusErr(401)}, fakeAppleAPI{history: item("s-1")})
	if err != nil || len(got) != 1 || got[0].Notice.ID != "s-1" {
		t.Fatalf("출시 전: %+v %v", got, err)
	}
	// 둘 다 성공: 합친다
	got, err = run(fakeAppleAPI{history: item("p-1")}, fakeAppleAPI{history: item("s-1")})
	if err != nil || len(got) != 2 {
		t.Fatalf("둘 다: %+v %v", got, err)
	}
	// 운영 401 + 샌드박스 실패: 키가 틀렸을 수 있다. 오류
	if _, err = run(fakeAppleAPI{lookup: statusErr(401)}, fakeAppleAPI{lookup: statusErr(401)}); err == nil {
		t.Fatal("둘 다 401인데 통과")
	}
	// 운영 성공 + 샌드박스 실패: 아무것도 돌려주지 않는다(받은 쪽만 넣으면 다음 시작 시각이 당겨져 샌드박스 알림을 놓친다)
	got, err = run(fakeAppleAPI{history: item("p-1")}, fakeAppleAPI{lookup: errors.New("timeout")})
	if err == nil || len(got) != 0 {
		t.Fatalf("샌드박스만 실패: %+v %v", got, err)
	}
	// 샌드박스가 한도 초과: 한도 오류로 올리고 목록 조회를 쉰다(운영이 401이든 성공이든)
	for _, prod := range []fakeAppleAPI{{lookup: statusErr(401)}, {history: item("p-1")}} {
		prod.tx = tx
		a := &Apple{bundleID: "com.example.app", api: prod, sandboxHistory: fakeAppleAPI{lookup: statusErr(429)}, verifyNotice: verify}
		if _, _, err := a.NoticeHistory(context.Background(), time.Now().Add(-time.Hour)); !IsRateLimit(err) || a.ListRestingUntil().IsZero() {
			t.Fatalf("샌드박스 429: err=%v resting=%v", err, a.ListRestingUntil())
		}
	}
	// 운영 이력이 한 번 성공한 뒤의 401은 출시 전이 아니다. 샌드박스가 돼도 오류
	a := &Apple{bundleID: "com.example.app", api: fakeAppleAPI{tx: tx, history: item("p-1")}, sandboxHistory: fakeAppleAPI{history: item("s-1")}, verifyNotice: verify}
	if _, _, err := a.NoticeHistory(context.Background(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	a.api = fakeAppleAPI{tx: tx, lookup: statusErr(401)}
	if _, _, err := a.NoticeHistory(context.Background(), time.Now().Add(-time.Hour)); err == nil {
		t.Fatal("성공한 적 있는 운영이 401인데 통과")
	}
	// 운영이 401이 아닌 오류: 샌드박스로 넘어가지 않는다
	if got, err = run(fakeAppleAPI{lookup: statusErr(500)}, fakeAppleAPI{history: item("s-1")}); err == nil || len(got) != 0 {
		t.Fatalf("운영 500: %+v %v", got, err)
	}
}

func TestGoogleVoided(t *testing.T) {
	g := &Google{packageName: "com.example.app", api: fakeGoogleAPI{voided: map[string]*androidpublisher.VoidedPurchasesListResponse{
		"": {VoidedPurchases: []*androidpublisher.VoidedPurchase{{PurchaseToken: "tok-1", OrderId: "GPA.1", VoidedTimeMillis: 1_800_000_000_000}, nil, {OrderId: "토큰 없음"}},
			TokenPagination: &androidpublisher.TokenPagination{NextPageToken: "p2"}},
		"p2": {VoidedPurchases: []*androidpublisher.VoidedPurchase{{PurchaseToken: "tok-2", OrderId: "GPA.2"}}},
	}}}
	got, err := g.Voided(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Token != "tok-1" || got[0].OrderID != "GPA.1" || got[0].VoidedAt.IsZero() || got[1].Token != "tok-2" || !got[1].VoidedAt.IsZero() {
		t.Fatalf("무효 구매: %+v", got)
	}
	// 오류에 구매 토큰이 든 주소가 남지 않는다
	g.api = fakeGoogleAPI{err: &url.Error{Op: "Get", URL: "https://androidpublisher.googleapis.com/x?token=secret-token", Err: errors.New("context deadline exceeded")}}
	if _, err = g.Voided(context.Background(), time.Now()); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("오류: %v", err)
	}
}
