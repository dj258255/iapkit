package iap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/awa/go-iap/appstore/api"
	"github.com/awa/go-iap/playstore"
)

// 알림은 빠질 수 있다. 스토어가 "보냈던 것"과 "환불한 것"의 목록을 따로 주므로 주기적으로 받아 빈 곳을 메운다.
// 모든 스토어가 가진 기능이 아니라서 Store에 넣지 않고 선택 인터페이스로 둔다.
// 받는 쪽은 `h, ok := store.(iap.NoticeHistory)`로 있는지 물어본다(Java의 instanceof 자리).

// PastNotice는 스토어가 전에 보낸 알림 한 건이다. Payload는 알림 수신 경로가 받는 본문과 같은 모양이다.
type PastNotice struct {
	Notice  Notice
	Payload string
}

// NoticeHistory는 보냈던 알림을 다시 내줄 수 있는 스토어다(애플 Get Notification History).
type NoticeHistory interface {
	// NoticeHistory는 since부터 지금까지 스토어가 보낸 알림을 돌려준다. skipped는 풀지 못해 건너뛴 건수다.
	NoticeHistory(ctx context.Context, since time.Time) (notices []PastNotice, skipped int, err error)
}

// VoidedPurchase는 스토어가 환불·취소한 구매 한 건이다.
type VoidedPurchase struct {
	Token    string // 구매 토큰
	OrderID  string
	VoidedAt time.Time
}

// VoidedLister는 환불·취소된 구매 목록을 내줄 수 있는 스토어다(구글 Voided Purchases API).
type VoidedLister interface {
	Voided(ctx context.Context, since time.Time) ([]VoidedPurchase, error)
}

var (
	_ NoticeHistory = (*Apple)(nil)
	_ VoidedLister  = (*Google)(nil)
	_ NoticeHistory = (*Fake)(nil)
	_ VoidedLister  = (*Fake)(nil)
)

// appleHistoryPause는 이력의 쪽과 쪽 사이에 쉬는 시간이다(애플 한도: 엔드포인트당 초당 50회).
const appleHistoryPause = 100 * time.Millisecond

// NoticeHistory는 애플이 since 이후에 보낸 알림을 받는다. 우리가 받았든 못 받았든 전부 들어 있다.
// 운영과 샌드박스 두 환경의 이력을 모두 묻는다. 애플은 샌드박스 알림을 다시 보내 주지 않는데, 심사와 TestFlight 결제는
// 전부 샌드박스라 이력으로 메우지 않으면 놓친 알림이 영영 빠진다. 샌드박스를 받지 않는 서버는 처리 단계에서 버린다(ErrSandbox).
//   - 운영이 401: 앱이 App Store에 한 번도 출시되지 않으면 운영 API가 401을 준다(같은 키로 샌드박스는 200). 샌드박스 이력만 쓰고 오류로 치지 않는다.
//     샌드박스도 실패하면 키가 틀린 것일 수 있어 오류로 올린다. 운영 이력이 한 번이라도 성공한 뒤의 401은 출시 전이 아니므로 오류다
//   - 한쪽이라도 실패하면 아무것도 돌려주지 않는다. 받은 쪽만 넣으면 그 줄의 받은 시각 때문에 다음 조회의 시작 시각이
//     당겨져(iapCatchUpSince), 실패한 쪽의 그 앞 알림을 다시 물을 기회가 사라진다
//
// 애플이 주는 이력은 최근 180일까지다.
func (a *Apple) NoticeHistory(ctx context.Context, since time.Time) ([]PastNotice, int, error) {
	now := time.Now()
	if limit := now.Add(-180 * 24 * time.Hour); since.Before(limit) {
		since = limit
	}
	if err := a.listLim.check(RouteApple); err != nil {
		return nil, 0, err
	}
	req := api.NotificationHistoryRequest{StartDate: since.UnixMilli(), EndDate: now.UnixMilli()}
	items, err := a.api.GetAllNotificationHistory(ctx, req, appleHistoryPause)
	unreleased := false
	if err != nil {
		if rl := a.listLim.note(RouteApple, err); isRateLimit(rl) {
			return nil, 0, rl
		}
		var withStatus interface{ StatusCode() int }
		unreleased = a.sandboxHistory != nil && !a.prodHistoryOK.Load() && errors.As(err, &withStatus) && withStatus.StatusCode() == http.StatusUnauthorized
		if !unreleased {
			return nil, 0, fmt.Errorf("apple 알림 이력 조회: %w", err)
		}
		items = nil
	} else {
		a.prodHistoryOK.Store(true)
	}
	if a.sandboxHistory != nil {
		more, serr := a.sandboxHistory.GetAllNotificationHistory(ctx, req, appleHistoryPause)
		rl := a.listLim.note(RouteApple, serr) // 한도 초과면 다음 조회를 쉬게 적어 둔다
		switch {
		case serr == nil:
			items = append(items, more...)
			if unreleased {
				log.Printf("iap apple notification history: production answered 401 (app not released yet?), using sandbox history only")
			}
		case unreleased && isRateLimit(rl):
			return nil, 0, rl
		case unreleased:
			return nil, 0, fmt.Errorf("apple 알림 이력 조회: 운영 401(%v), 샌드박스도 실패(키 확인 필요): %w", err, serr)
		case isRateLimit(rl):
			return nil, 0, rl
		default:
			return nil, 0, fmt.Errorf("apple 샌드박스 알림 이력 조회: %w", serr)
		}
	}
	var out []PastNotice
	skipped := 0
	for _, item := range items {
		// 수신 경로가 받는 본문과 같은 모양으로 만들어 같은 해석 함수를 거친다(서명·번들 확인 포함)
		body, _ := json.Marshal(map[string]string{"signedPayload": item.SignedPayload})
		n, err := a.ParseNotice(body)
		if err != nil {
			if !errors.Is(err, ErrWrongApp) {
				skipped++
			}
			continue
		}
		out = append(out, PastNotice{Notice: n, Payload: string(body)})
	}
	return out, skipped, nil
}

// googleVoidedPages는 한 번에 넘길 쪽 수의 상한이다(한 쪽에 최대 1000건). 넘은 쪽은 이번에 받지 않는다. 다음 대조도 같은 시작 시각부터 처음 쪽을 다시 받으므로 이어지지 않는다(6시간 동안 1000건×상한을 넘는 환불이 올 때만 문제다).
const googleVoidedPages = 20

// Voided는 구글이 since 이후에 환불·취소한 구매(구독 포함)를 받는다. 구글이 주는 목록은 최근 30일까지다.
// 목록에는 구독인지 한 번 사는 상품인지가 없다. 받는 쪽이 구매 토큰과 주문 ID 둘 다로 원장을 찾는다.
func (g *Google) Voided(ctx context.Context, since time.Time) ([]VoidedPurchase, error) {
	now := time.Now()
	if limit := now.Add(-30*24*time.Hour + time.Hour); since.Before(limit) {
		since = limit
	}
	if err := g.listLim.check(RouteGoogle); err != nil {
		return nil, err
	}
	var out []VoidedPurchase
	token := ""
	for page := 0; page < googleVoidedPages; page++ {
		rsp, err := g.api.VoidedPurchases(ctx, g.packageName, since.UnixMilli(), now.UnixMilli(), 1000, token, 0, playstore.VoidedPurchaseTypeWithSubscription)
		if err != nil {
			if rl := g.listLim.note(RouteGoogle, err); isRateLimit(rl) {
				return nil, rl
			}
			return nil, fmt.Errorf("google 무효 구매 목록: %w", googleErr(err))
		}
		for _, v := range rsp.VoidedPurchases {
			if v == nil || v.PurchaseToken == "" {
				continue
			}
			out = append(out, VoidedPurchase{Token: v.PurchaseToken, OrderID: v.OrderId, VoidedAt: msTime(v.VoidedTimeMillis)})
		}
		if rsp.TokenPagination == nil || rsp.TokenPagination.NextPageToken == "" {
			break
		}
		token = rsp.TokenPagination.NextPageToken
	}
	return out, nil
}

// NoticeHistory는 History에 넣어 둔 알림을 돌려준다(시험용).
func (f *Fake) NoticeHistory(context.Context, time.Time) ([]PastNotice, int, error) {
	if err := f.listLimited(); err != nil {
		return nil, 0, err
	}
	if f.Err != nil {
		return nil, 0, f.Err
	}
	out := make([]PastNotice, 0, len(f.History))
	for _, n := range f.History {
		n.Route = f.R
		body, _ := json.Marshal(n)
		out = append(out, PastNotice{Notice: n, Payload: string(body)})
	}
	return out, 0, nil
}

// Voided는 VoidedList에 넣어 둔 목록을 돌려준다(시험용).
func (f *Fake) Voided(context.Context, time.Time) ([]VoidedPurchase, error) {
	if err := f.listLimited(); err != nil {
		return nil, err
	}
	if f.Err != nil {
		return nil, f.Err
	}
	return f.VoidedList, nil
}
