package iapkit

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 구매 내역, 사업자 정보, 빠진 알림 메우기, 밀린 일의 숫자.

// iapPurchases는 내 구매 내역을 최신순으로 준다(ADR-0003 L17). 원장의 줄 그대로이고 환불된 줄도 보인다.
// 금액은 스토어가 알려 준 거래에만 있다(애플은 거래에, 구글은 주문 조회 orders.get에 있다. 조회가 실패한 구글 거래는 비어 있다).
//
// 응답: {"purchases":[{"route","productId","kind","state":"paid|revoked","purchasedAt","revokedAt","units","target","overCap","currency","priceMilli"}]}
// 일부만 환불됐으면 refundMilliPercent(40% = 40000)를, 한 번 사는 상품이면 남은 수량 unitsKept도 준다.
// 한 번 사는 상품은 units(상품이 주는 수량)와 target(받은 대상)을 준다. 대상을 모르는 거래는 target이 없다.
// 대상의 상한을 넘게 사서 주지 않은 거래는 "overCap":true다(환불 대상).
func (s *Kit) iapPurchases(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, `SELECT b.route, b.product_id, b.kind, b.state, b.purchased_at, b.revoked_at, coalesce(p.units,0), coalesce(b.currency,''), b.price_milli, b.target, b.over_cap, b.refund_milli_percent
		FROM iap_purchases b LEFT JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id
		WHERE b.user_id=$1 AND ($2 OR b.env='production')
		ORDER BY b.purchased_at DESC, b.id DESC LIMIT 200`, user, s.IAPSandbox)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var route, product, kind, state, currency string
		var purchased time.Time
		var revoked *time.Time
		var units int
		var partial *int
		var price *int64
		var target *string
		var overCap bool
		if err = rows.Scan(&route, &product, &kind, &state, &purchased, &revoked, &units, &currency, &price, &target, &overCap, &partial); err != nil {
			return err
		}
		item := map[string]any{"route": route, "productId": product, "kind": kind, "state": state, "purchasedAt": purchased.UTC().Format(time.RFC3339)}
		if revoked != nil {
			item["revokedAt"] = revoked.UTC().Format(time.RFC3339)
			if partial != nil {
				item["refundMilliPercent"] = *partial
			}
		}
		if kind == string(iap.KindProduct) && units > 0 {
			item["units"] = units
			if partial != nil {
				item["unitsKept"] = int(int64(units) * int64(100000-*partial) / 100000)
			}
			if target != nil {
				item["target"] = *target
			}
			if overCap {
				item["overCap"] = true
			}
		}
		if currency != "" && price != nil {
			item["currency"], item["priceMilli"] = currency, *price
		}
		out = append(out, item)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"purchases": out})
	return nil
}

// iapSellerKeys는 앱에 보여 줄 사업자 정보의 칸이다(ADR-0003 L14): 상호, 대표자, 주소, 전화, 전자우편, 사업자등록번호, 통신판매업 신고번호,
// 호스팅서비스 제공자의 상호(전자상거래법 제10조 제1항 제6호, 시행령 제11조의4).
var iapSellerKeys = []string{"name", "owner", "address", "phone", "email", "bizNo", "saleNo", "host"}

// iapSeller는 환경 변수 IAP_SELLER_JSON(JSON 객체)에서 사업자 정보를 읽는다. 저장소가 공개라 값을 코드에 적지 않는다.
// 없거나 깨졌으면 nil이다. 아는 칸의 글자 값만 내보낸다.
func iapSeller() map[string]string {
	raw := os.Getenv("IAP_SELLER_JSON")
	if raw == "" {
		return nil
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		log.Printf("iap seller info ignored: IAP_SELLER_JSON is not a JSON object")
		return nil
	}
	out := map[string]string{}
	for _, k := range iapSellerKeys {
		if v, ok := in[k].(string); ok && v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// iapCatchUpEvery는 스토어의 목록(애플 알림 이력, 구글 무효 구매)을 받아 빈 곳을 메우는 간격이다.
// 서버 한 대의 메모리로 센다. 서버를 다시 켜면 바로 한 번 돈다. 여러 대면 각자 돌지만 같은 것을 다시 넣어도 결과가 같다.
const iapCatchUpEvery = 6 * time.Hour

// iapCatchUpRetry는 메우기가 실패했을 때(스토어 장애, 시간 초과) 다시 해 볼 때까지의 간격이다. 6시간을 기다리면 그사이 빠진 환불을 못 되찾는다
const iapCatchUpRetry = 15 * time.Minute

// iapVoidedWindow는 구글 무효 구매 목록을 얼마나 거슬러 받을지다. 구글이 주는 한도(30일)를 다 받는다.
// 알림과 대조가 일주일 넘게 실패했어도(권한 문제, Pub/Sub 장애) 그사이의 환불을 놓치지 않는다
const iapVoidedWindow = 30 * 24 * time.Hour

// iapCatchUpDue는 이 경로의 메우기를 지금 돌릴 차례인지 보고, 차례면 돌린 것으로 적는다.
func (s *Kit) iapCatchUpDue(route iap.Route, now time.Time) bool {
	s.iapMu.Lock()
	defer s.iapMu.Unlock()
	if last, ok := s.iapCatchUpAt[route]; ok && now.Sub(last) < iapCatchUpEvery {
		return false
	}
	if s.iapCatchUpAt == nil {
		s.iapCatchUpAt = map[iap.Route]time.Time{} // nil 맵에는 쓸 수 없다
	}
	s.iapCatchUpAt[route] = now
	return true
}

// iapCatchUpWouldRun은 차례를 쓰지 않고 이번에 메울 차례인지만 본다.
func (s *Kit) iapCatchUpWouldRun(route iap.Route, now time.Time) bool {
	s.iapMu.Lock()
	defer s.iapMu.Unlock()
	last, ok := s.iapCatchUpAt[route]
	return !ok || now.Sub(last) >= iapCatchUpEvery
}

// iapListResting은 목록 조회가 한도에 걸려 쉬는 중인지 본다. 목록 한도를 따로 세지 않는 스토어는 전체 쉬기를 본다
func iapListResting(store iap.Store, now time.Time) bool {
	if r, ok := store.(iap.ListRester); ok {
		return now.Before(r.ListRestingUntil())
	}
	if r, ok := store.(iap.Rester); ok {
		return now.Before(r.RestingUntil())
	}
	return false
}

// iapCatchUpFailed는 이번 메우기가 실패했다고 적는다. iapCatchUpRetry 뒤에 다시 차례가 온다
func (s *Kit) iapCatchUpFailed(route iap.Route, now time.Time) {
	s.iapMu.Lock()
	defer s.iapMu.Unlock()
	if s.iapCatchUpAt != nil {
		s.iapCatchUpAt[route] = now.Add(iapCatchUpRetry - iapCatchUpEvery)
	}
}

// iapCatchUpSince는 어디서부터 다시 받을지 정한다.
//   - 기본은 7일 전: 애플의 재시도가 약 6.5일에 걸쳐 있어, 그 안에 못 받은 것은 이력으로만 되찾는다.
//   - 마지막으로 알림을 받은 지 오래됐으면(서버가 오래 죽어 있었으면) 그 하루 전부터.
//   - 30일보다 멀리 가지 않는다. 구글 무효 구매 목록은 이 값과 상관없이 늘 30일을 받는다(iapVoidedWindow).
func iapCatchUpSince(ctx context.Context, q dbtx, route iap.Route, now time.Time) time.Time {
	since := now.Add(-7 * 24 * time.Hour)
	var last *time.Time
	if err := q.QueryRow(ctx, "SELECT max(received_at) FROM iap_notifications WHERE route=$1", string(route)).Scan(&last); err == nil && last != nil {
		if t := last.Add(-24 * time.Hour); t.Before(since) {
			since = t
		}
	}
	if floor := now.Add(-30 * 24 * time.Hour); since.Before(floor) {
		since = floor
	}
	return since
}

// iapCatchUp은 스토어가 가진 목록으로 빠진 것을 메운다. 실패해도 다른 대조는 계속 돈다.
//   - 알림 이력: 우리가 못 받은 알림을 알림 테이블에 넣는다. 처리는 이어지는 알림 처리 단계가 한다. 이미 받은 것은 유일 키가 거른다.
//   - 무효 구매 목록: 환불을 원장에 반영한다. 환불 알림이 빠졌을 때의 대비다.
func (s *Kit) iapCatchUp(ctx context.Context, res *iapSweepResult) {
	now := time.Now().UTC()
	for route, store := range s.IAP {
		history, hasHistory := store.(iap.NoticeHistory)
		voided, hasVoided := store.(iap.VoidedLister)
		if (!hasHistory && !hasVoided) || !s.iapCatchUpWouldRun(route, now) {
			continue
		}
		if iapListResting(store, now) {
			// 목록 조회가 한도에 걸려 쉬는 중. 차례를 쓰지 않았으니 쉬기가 끝난 다음 바퀴에 바로 돈다
			res.Resting++
			continue
		}
		if !s.iapCatchUpDue(route, now) {
			continue
		}
		since := iapCatchUpSince(ctx, s.DB, route, now)
		if hasHistory {
			storeCtx, cancel := context.WithTimeout(ctx, 2*iapStoreTimeout)
			past, skipped, err := history.NoticeHistory(storeCtx, since)
			cancel()
			if err != nil {
				// 애플 라이브러리는 쪽을 끝까지 모아 한꺼번에 준다. 중간에 실패하면 받은 것이 없다. 곧 다시 해 본다
				log.Printf("iap notification history failed: route=%s err=%v", route, err)
				s.iapCatchUpFailed(route, now)
			}
			if skipped > 0 {
				log.Printf("iap notification history: route=%s unreadable=%d", route, skipped)
			}
			for _, p := range past {
				inserted, err := iapRecordNotification(ctx, s.DB, p.Notice, p.Payload)
				if err != nil {
					log.Printf("iap notification history save failed: route=%s err=%v", route, err)
					s.iapCatchUpFailed(route, now) // 받은 목록을 다 넣지 못했다. 6시간을 기다리지 않고 곧 다시
					break
				}
				if p.Notice.ExternalToken != nil { // 이미 받은 알림이어도 토큰은 못 적었을 수 있다
					if err = s.iapExternalNotice(ctx, route, p.Notice); err != nil {
						log.Printf("iap notification history external token failed: route=%s err=%v", route, err)
						s.iapCatchUpFailed(route, now)
						break
					}
				}
				if !inserted {
					continue
				}
				res.Backfilled++
				if p.Notice.Test {
					_ = iapFinishNotification(ctx, s.DB, route, p.Notice.ID, "ignored", "연결 확인용 알림")
				}
			}
		}
		if hasVoided {
			storeCtx, cancel := context.WithTimeout(ctx, 2*iapStoreTimeout)
			list, err := voided.Voided(storeCtx, now.Add(-iapVoidedWindow))
			cancel()
			if err != nil {
				log.Printf("iap voided list failed: route=%s err=%v", route, err)
				s.iapCatchUpFailed(route, now)
			}
			for _, v := range list {
				// 한 건의 패닉이 뒤의 환불 반영을 막지 않게(iapSafely)
				iapSafely("voided", func() {
					if s.iapApplyVoided(ctx, store, v, now) {
						res.Voided++
					}
				})
			}
		}
		if ctx.Err() != nil {
			// 단계 마감에 끊겼다. 받은 목록을 다 반영했는지 모르니 이번 차례를 쓰지 않은 것으로 하고 곧 다시 한다
			s.iapCatchUpFailed(route, now)
			res.Cut++
			break
		}
	}
	if res.Backfilled > 0 || res.Voided > 0 {
		log.Printf("iap catch-up: backfilled_notifications=%d voided_purchases=%d", res.Backfilled, res.Voided)
	}
}

// iapApplyVoided는 스토어가 환불했다고 알려 준 구매 한 건을 원장에 반영한다. 새로 바뀐 줄이 있으면 true다.
// 목록에는 구독인지 한 번 사는 상품인지가 없다. 한 번 사는 상품은 구매 토큰이, 구독의 갱신 거래는 주문 ID가 원장의 키라서 둘 다 찾는다.
// 우리 원장에 없는 구매(다른 서버 환경, 지급 전에 환불)는 바뀌는 줄이 없어 그냥 지나간다.
func (s *Kit) iapApplyVoided(ctx context.Context, store iap.Store, v iap.VoidedPurchase, now time.Time) bool {
	at := v.VoidedAt
	if at.IsZero() {
		at = now
	}
	changed := false
	for _, key := range []string{v.Token, v.OrderID} {
		if key == "" {
			continue
		}
		c, _, err := s.iapApplyPurchaseState(ctx, store.Route(), key, iap.StateRevoked, at, 0)
		if err != nil {
			log.Printf("iap voided apply failed: route=%s err=%v", store.Route(), err)
			return changed
		}
		changed = changed || c
	}
	if !changed {
		return false
	}
	// 구독의 거래였으면 구독 상태도 스토어의 답으로 맞춘다
	var isSub bool
	if err := s.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM iap_subscriptions WHERE route=$1 AND original_id=$2)", string(store.Route()), v.Token).Scan(&isSub); err == nil && isSub {
		if _, err = s.iapSyncSubscription(ctx, store, v.Token); err != nil {
			log.Printf("iap voided subscription refresh failed: route=%s err=%v", store.Route(), err)
		}
	}
	return true
}

// iapBacklog는 밀린 일의 숫자다(이슈 #39). 계속 크면 알림이 안 오거나 스토어 조회가 실패하고 있다는 신호다.
type iapBacklog struct {
	PendingNotices         int               `json:"pendingNotifications"`                      // 받았지만 아직 처리하지 않은 알림
	FailedNotices          int               `json:"failedNotifications"`                       // 처리에 실패해 다시 시도할 알림
	Unconfirmed            int               `json:"unconfirmedPurchases"`                      // 지급했는데 스토어 확인을 못 마친 구매(구글은 3일 안에 해야 한다). 일부러 소비하지 않은 대상 모르는 거래는 noTarget으로 따로 센다
	OldestPendingSecs      int64             `json:"oldestPendingSeconds"`                      // 가장 오래 기다린 알림의 나이
	Subscriptions          int               `json:"activeSubscriptions"`                       // 지금 유효한 구독 1건(운영 환경)
	RevokedPurchases       int               `json:"revokedPurchases30Days"`                    // 최근 30일에 환불된 거래
	OverCap                int               `json:"overCap"`                                   // 대상의 상한을 넘게 사서 주지 않은 거래 중 돈이 아직 돌아가지 않은 것(운영 환경). 애플 거래와 구글 환불 요청 실패(D1)
	OverCapRefunded        int               `json:"overCapRefunded"`                           // 넘게 산 구글 거래 중 서버가 환불을 요청한 것(운영 환경)
	OverCapApple           int               `json:"overCapApple"`                              // 넘게 산 애플 거래 중 아직 환불되지 않은 것(운영 환경). 개발자가 환불할 수 없어 사용자가 애플에 요청해야 한다
	OldestUnconfirmedSecs  int64             `json:"oldestUnconfirmedSeconds"`                  // 확인 못 한 구글 구매 중 가장 오래된 것의 나이(대상 모르는 거래는 일부러 안 하므로 뺌). 3일(259200초)이 지나면 구글이 환불한다. 하루를 넘으면 사람이 본다
	SandboxPurchases30Days int               `json:"sandboxPurchases30Days"`                    // 운영 서버가 받은 최근 30일 샌드박스 거래(심사·TestFlight). 갑자기 늘면 무료 누출을 의심한다(D15)
	NoTarget               int               `json:"noTarget"`                                  // 주지 않은 거래(대상 모름, 주인 없음) 중 환불을 요청하지 못한 것(운영 환경). 구글은 대조가 2일 뒤 환불하고, 애플은 사용자가 요청해야 한다
	NoPlan                 int               `json:"noPlan"`                                    // 이용 중인 운영 구독 중 요금제 주기(iap_plans)를 모르는 것. 0이 아니면 연 구독의 갱신 예정 고지(T4)가 나가지 않으니 iap_plans에 줄을 넣는다
	RefundsGaveUp          int               `json:"refundsGaveUp"`                             // 서버가 환불 요청을 그만둔 주지 않은 거래(시도 상한 20번, 주문 ID 없음 포함, 운영 환경). 돈이 돌아가지 않았으니 사람이 환불한다
	PriceIncreasePending   int               `json:"priceIncreasePending"`                      // 가격 인상에 동의하지 않아 기다리는 구독(운영 환경, 이용 중이고 자동 갱신이 켜진 것). 끝내 동의하지 않으면 구독이 끝난다
	BillingRetry           int               `json:"billingRetrySubscriptions"`                 // 결제 재시도 중인 운영 구독(권한 없음). 사용자가 결제 수단을 고치면 되살아난다
	NoticesGaveUp          int               `json:"notificationsGaveUp30Days"`                 // 8일 넘게 처리하지 못한 알림(받은 지 30일 안). 30일까지는 계속 다시 시도하니, 원인(키·권한)을 고치면 반영된다. 앱이 제출하기 전에 환불된 구글 거래의 알림(원장에 없음)은 할 일이 없어 뺀다
	NoticesAbandoned       int               `json:"notificationsAbandoned90Days"`              // 30일이 지나 더는 다시 시도하지 않는 알림(받은 지 90일 안). 그 거래는 사람이 스토어 화면과 맞춰 봐야 한다
	RefundsToday           int               `json:"refundsRequested24Hours"`                   // 최근 24시간에 서버가 스토어에 요청한 환불 수. refundDailyCap에 닿으면 자동 환불이 멈춘다
	RefundDailyCap         int               `json:"refundDailyCap"`                            // 24시간 환불 상한(IAP_REFUND_DAILY_CAP, 기본 20). 0이면 환불하지 않고 세기만 한다
	SilentRoutes           []string          `json:"silentRoutes,omitempty"`                    // 구독이 끝났는데(1~8일 전, 운영 환경) 그 무렵부터 알림이 한 건도 안 온 스토어. 알림 주소·Pub/Sub·인증 설정을 본다
	Rejected               map[string]int    `json:"rejectedNotificationsSinceStart,omitempty"` // 서버를 켠 뒤 받지 않은 알림 요청 수("경로/이유": auth, unverified, malformed, otherApp)
	ProbeProblems          map[string]string `json:"notificationProbeProblems,omitempty"`       // 알림 연결 시험이 실패한 스토어와 이유(애플 테스트 알림). 비어 있어야 한다. 서버를 켠 뒤 10분쯤 지나 처음 채워진다
	SalesPaused            bool              `json:"salesPaused"`                               // 새 판매를 막아 둔 상태(IAP_SALES_PAUSED). 평소에는 false
	ConfigProblems         []string          `json:"configProblems,omitempty"`                  // 켤 때 찾은 설정 문제. 비어 있어야 한다
	StuckSecs              int64             `json:"oldestUnprocessedSeconds"`                  // 한 번도 처리하지 않은 알림(received) 중 가장 오래된 것의 나이. 대조가 1분마다 처리하므로 2시간을 넘으면 대조가 막힌 것이다
}

// 경보로 올리는 나이. 확인 못 한 구글 구매는 3일(72시간)이 지나면 구글이 환불하므로 하루를 남기고 알린다.
// 처리하지 않은 알림은 대조가 1분마다 처리하고 한도에 걸려도 1시간이면 풀리므로 2시간이면 막힌 것이다
const (
	iapAlertUnconfirmedSecs = 48 * 3600
	iapAlertStuckSecs       = 2 * 3600
)

// iapAlert는 경보 한 건이다. Key는 경보 종류이고 종류마다 따로 한 시간에 한 번 남긴다.
type iapAlert struct{ Key, Msg string }

// iapAlerts는 사람이 봐야 하는 밀린 일을 돌려준다. 없으면 빈 목록이다.
// 로그에 "iap alert:"로 남기므로, 로그 기반 경보(로그 검색·알림)를 이 문자열에 걸면 된다.
// 대조 안에서 남기므로 대조 자체가 멈추면 경보도 멈춘다. 그것은 바깥에서 /admin/iap/stats를 주기적으로 보는 것으로 잡는다
func iapAlerts(b iapBacklog) []iapAlert {
	var out []iapAlert
	if b.OldestUnconfirmedSecs > iapAlertUnconfirmedSecs {
		out = append(out, iapAlert{"unconfirmed", fmt.Sprintf("google purchase unconfirmed for %dh (auto refund at 72h)", b.OldestUnconfirmedSecs/3600)})
	}
	if b.RefundsGaveUp > 0 {
		out = append(out, iapAlert{"refunds", fmt.Sprintf("%d refunds gave up (refund manually)", b.RefundsGaveUp)})
	}
	if b.NoticesGaveUp > 0 {
		out = append(out, iapAlert{"notices", fmt.Sprintf("%d notifications failing for over 8 days (fix the cause before day 30)", b.NoticesGaveUp)})
	}
	if b.NoticesAbandoned > 0 {
		out = append(out, iapAlert{"abandoned", fmt.Sprintf("%d notifications abandoned after 30 days (check those purchases by hand)", b.NoticesAbandoned)})
	}
	if b.RefundDailyCap > 0 && b.RefundsToday >= b.RefundDailyCap {
		out = append(out, iapAlert{"refund cap", fmt.Sprintf("%d refunds requested in 24h, daily cap %d reached: automatic refunds paused (look for a bug before raising IAP_REFUND_DAILY_CAP)", b.RefundsToday, b.RefundDailyCap)})
	}
	for _, route := range slices.Sorted(maps.Keys(b.ProbeProblems)) {
		out = append(out, iapAlert{"probe:" + route, fmt.Sprintf("%s test notification did not reach this server: %s (check the notification URL in the store console)", route, b.ProbeProblems[route])})
	}
	for _, route := range b.SilentRoutes {
		out = append(out, iapAlert{"silent:" + route, fmt.Sprintf("no %s notifications since a subscription ended over a day ago (check the notification URL and its auth)", route)})
	}
	for _, p := range b.ConfigProblems {
		out = append(out, iapAlert{"config:" + p, p})
	}
	if b.StuckSecs > iapAlertStuckSecs {
		out = append(out, iapAlert{"stuck", fmt.Sprintf("notification unprocessed for %dh (sweep stuck?)", b.StuckSecs/3600)})
	}
	return out
}

func iapBacklogNow(ctx context.Context, q dbtx) (b iapBacklog, err error) {
	err = q.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM iap_notifications WHERE result='received'),
		(SELECT count(*) FROM iap_notifications WHERE result='failed' AND received_at > now() - interval '30 days'),
		(SELECT count(*) FROM iap_purchases WHERE confirmed_at IS NULL AND state='paid' AND NOT (kind='product' AND target IS NULL)),
		coalesce((SELECT extract(epoch FROM now() - min(received_at)) FROM iap_notifications
			WHERE result IN ('received','failed') AND received_at > now() - interval '30 days'), 0)::bigint,
		(SELECT count(*) FROM iap_subscriptions WHERE state='paid' AND env='production' AND coalesce(grace_until, expires_at) > now()),
		(SELECT count(*) FROM iap_purchases WHERE state='revoked' AND revoked_at > now() - interval '30 days'),
		(SELECT count(*) FROM iap_purchases WHERE over_cap AND state='paid' AND env='production' AND refund_requested_at IS NULL),
		(SELECT count(*) FROM iap_purchases WHERE over_cap AND env='production' AND refund_requested_at IS NOT NULL),
		(SELECT count(*) FROM iap_purchases WHERE over_cap AND state='paid' AND env='production' AND route='apple'),
		(SELECT count(*) FROM iap_purchases WHERE kind='product' AND state='paid' AND env='production' AND target IS NULL AND refund_requested_at IS NULL),
		coalesce((SELECT extract(epoch FROM now() - min(purchased_at)) FROM iap_purchases
			WHERE route='google' AND confirmed_at IS NULL AND state='paid' AND NOT (kind='product' AND target IS NULL)), 0)::bigint,
		(SELECT count(*) FROM iap_purchases WHERE env='sandbox' AND purchased_at > now() - interval '30 days'),
		(SELECT count(*) FROM iap_subscriptions s WHERE s.state='paid' AND s.env='production' AND coalesce(s.grace_until, s.expires_at) > now()
			AND NOT EXISTS(SELECT 1 FROM iap_plans pl WHERE pl.route=s.route AND pl.product_id=s.product_id AND pl.plan_id=s.plan_id)),
		(SELECT count(*) FROM iap_subscriptions WHERE state='paid' AND env='production' AND coalesce(grace_until, expires_at) > now()
			AND auto_renew AND price_change='pending'),
		(SELECT count(*) FROM iap_subscriptions WHERE env='production' AND billing_retry AND state='inactive'),
		(SELECT count(*) FROM iap_purchases WHERE kind='product' AND state='paid' AND env='production' AND refund_requested_at IS NULL
			AND refund_attempts >= 20 AND (over_cap OR target IS NULL OR user_id IS NULL)),
		(SELECT count(*) FROM iap_notifications n WHERE n.result='failed' AND n.received_at <= now() - interval '8 days' AND n.received_at > now() - interval '30 days'
			AND NOT (n.kind LIKE 'voided/%' AND NOT EXISTS(SELECT 1 FROM iap_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id))
				AND NOT EXISTS(SELECT 1 FROM iap_withdrawn_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id)))),
		coalesce((SELECT extract(epoch FROM now() - min(received_at)) FROM iap_notifications WHERE result='received'), 0)::bigint,
		(SELECT count(*) FROM iap_notifications n WHERE n.result='failed' AND n.received_at <= now() - interval '30 days' AND n.received_at > now() - interval '90 days'
			AND NOT (n.kind LIKE 'voided/%' AND NOT EXISTS(SELECT 1 FROM iap_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id))
				AND NOT EXISTS(SELECT 1 FROM iap_withdrawn_purchases b WHERE b.route=n.route AND b.transaction_id IN (n.target_id, n.order_id)))),
		(SELECT count(*) FROM iap_purchases WHERE refund_requested_at > now() - interval '24 hours'),
		(SELECT coalesce(array_agg(e.route ORDER BY e.route), '{}') FROM (
				SELECT route, min(expires_at) AS ended FROM iap_subscriptions
				WHERE env='production' AND expires_at < now() - interval '1 day' AND expires_at > now() - interval '8 days' GROUP BY route) e
			WHERE NOT EXISTS(SELECT 1 FROM iap_notifications n WHERE n.route=e.route AND n.received_at > e.ended - interval '1 day'))`).
		Scan(&b.PendingNotices, &b.FailedNotices, &b.Unconfirmed, &b.OldestPendingSecs, &b.Subscriptions, &b.RevokedPurchases,
			&b.OverCap, &b.OverCapRefunded, &b.OverCapApple, &b.NoTarget, &b.OldestUnconfirmedSecs, &b.SandboxPurchases30Days, &b.NoPlan,
			&b.PriceIncreasePending, &b.BillingRetry, &b.RefundsGaveUp, &b.NoticesGaveUp, &b.StuckSecs, &b.NoticesAbandoned, &b.RefundsToday, &b.SilentRoutes)
	return
}

// iapFillBacklog는 DB가 아니라 서버가 들고 있는 값(설정 문제, 환불 상한, 거절한 알림 수)을 채운다
func (s *Kit) iapFillBacklog(b *iapBacklog) {
	b.ConfigProblems = s.iapConfigProblems
	b.RefundDailyCap = s.iapRefundCapNow()
	b.SalesPaused = s.SalesPaused
	s.iapMu.Lock()
	defer s.iapMu.Unlock()
	if len(s.iapProbeProblems) > 0 {
		b.ProbeProblems = maps.Clone(s.iapProbeProblems)
	}
	if len(s.iapRejected) > 0 {
		b.Rejected = make(map[string]int, len(s.iapRejected))
		for k, v := range s.iapRejected {
			b.Rejected[k] = v
		}
	}
}

// iapLogSweep은 한 번 돈 결과와 밀린 일을 한 줄로 남긴다. 한 일도 밀린 일도 없으면 한 시간에 한 번만 남긴다.
func (s *Kit) iapLogSweep(ctx context.Context, res iapSweepResult) {
	b, err := iapBacklogNow(ctx, s.DB)
	s.iapFillBacklog(&b)
	if err != nil {
		log.Printf("iap backlog query failed: %v", err)
		return
	}
	now := time.Now()
	s.metricGauge(MetricNotifyPending, float64(b.PendingNotices))
	s.metricGauge(MetricNotifyFailed, float64(b.FailedNotices))
	s.metricGauge(MetricUnconfirmed, float64(b.Unconfirmed))
	s.metricGauge(MetricOldestPendingSecs, float64(b.OldestPendingSecs))
	s.metricGauge(MetricOldestUnconfirmedS, float64(b.OldestUnconfirmedSecs))
	// 경보는 조건이 이어지는 동안 한 시간에 한 번 남긴다(1분마다 같은 경보가 쌓이지 않게)
	for _, a := range iapAlerts(b) {
		s.iapAlertHourly(a, now)
	}
	quiet := res == iapSweepResult{} && b.PendingNotices == 0 && b.FailedNotices == 0 && b.Unconfirmed == 0
	s.iapMu.Lock()
	skip := quiet && now.Sub(s.iapLoggedAt) < time.Hour
	if !skip {
		s.iapLoggedAt = now
	}
	s.iapMu.Unlock()
	if skip {
		return
	}
	log.Printf("iap sweep: notices=%d notices_failed=%d confirmed=%d refreshed=%d backfilled=%d voided=%d renewals=%d refunds=%d refunds_held=%d resting=%d cut=%d journaled=%d | backlog: pending=%d failed=%d unconfirmed=%d oldest_unconfirmed=%ds oldest_pending=%ds over_cap=%d over_cap_apple=%d no_target=%d no_plan=%d",
		res.Notices, res.NoticesFailed, res.Confirmed, res.Refreshed, res.Backfilled, res.Voided, res.Renewals, res.Refunds, res.RefundsHeld, res.Resting, res.Cut, res.Journaled,
		b.PendingNotices, b.FailedNotices, b.Unconfirmed, b.OldestUnconfirmedSecs, b.OldestPendingSecs, b.OverCap, b.OverCapApple, b.NoTarget, b.NoPlan)
}

// iapAdminStats는 밀린 일의 숫자를 준다. 운영자 토큰이 없으면 없는 경로처럼 답한다(community.go의 adminOK와 같은 방식).
func (s *Kit) iapAdminStats(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	b, err := iapBacklogNow(r.Context(), s.DB)
	if err != nil {
		return err
	}
	s.iapFillBacklog(&b)
	// 최근 30일에 유저에게 알린 고지 수(종류별)
	notices, err := iapNoticeCounts(r.Context(), s.DB)
	if err != nil {
		return err
	}
	// 장부 건강 요약(journal.go). 점검이 실패해도 통계는 준다(장부 문제로 운영 통계가 막히지 않게)
	var ledger *iapLedgerHealth
	if h, err := s.iapLedgerCheck(r.Context()); err != nil {
		log.Printf("iap ledger check failed: %v", err)
	} else {
		ledger = &h
	}
	writeJSON(w, 200, struct {
		iapBacklog
		Notices map[string]int   `json:"notices30Days"`
		Ledger  *iapLedgerHealth `json:"ledger,omitempty"` // 장부 건강(GET /admin/iap/ledger/health와 같다)
	}{b, notices, ledger})
	return nil
}
