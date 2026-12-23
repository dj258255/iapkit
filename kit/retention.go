package iapkit

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 보관 기간이 지난 결제 기록 지우기(ADR-0003 L13, 처리방침 '결제').
//
// 무엇을 지우나: 계정과의 연결이 끊긴 기록(회원탈퇴로 user_id가 NULL) 가운데 5년이 지난 것.
// 주인 없는 줄은 먼저 보관 테이블(iap_withdrawn_*)로 옮겨지므로 대부분 거기서 지워진다. 원래 테이블의 조건은 아직 옮기지 못한 줄을 받친다.
//   - 거래(iap_purchases): 결제한 지 5년, 환불된 거래는 환불한 지도 5년
//   - 구독(iap_subscriptions): 끝난 지 5년(지금 유효한 구독은 지우지 않는다)
//   - 고지(iap_notices): 쓴 지 5년
//   - 스토어 알림 원문(iap_notifications): 받은 지 5년. 이 줄에는 계정 번호가 없어 계정이 살아 있어도 지운다
//     (상태는 거래·구독 줄에 있고 알림은 받을 때 한 번만 쓰인다. 스토어의 재전송은 길어야 30일이다)
//
// 무엇을 지우지 않나: 계정이 살아 있는 사람의 거래 · 구독 · 고지. 한 번 사는 상품은 거래 줄이 곧 "이 대상에 칸을 샀다"는 근거라서
// 지우면 산 것이 사라진다. 쓰는 동안은 계약을 이행하려고 두고, 탈퇴한 뒤에 법정 기간만 두었다가 지운다.
//
// 지운 거래가 다시 제출되면: 원장에 줄이 없으니 처음 보는 거래로 들어온다. 그래도 새로 주는 것은 없다.
//   - 구독은 스토어에 다시 물은 지금 상태(끝남)로 정해진다
//   - 한 번 사는 상품은 제출 경로가 막는다: 원장에 없고 보관 기간보다 오래된 거래는 새로 주지 않는다(iapPastRetention).
//     지우는 기준(결제한 지 5년)보다 하루 일찍 막아, 지워진 줄은 언제 다시 와도 이 조건에 걸린다(TestIAPPurgeOldRecords가 지킨다)
//
// 한 번에 지우는 줄 수를 묶는다(iapPurgeBatch). 남으면 다음 날 이어서 지운다.

const (
	iapRecordKeepYears = 5
	iapPurgeEvery      = 24 * time.Hour
	iapPurgeBatch      = 1000
)

// 탈퇴한 계정의 기록 분리 보관(마이그레이션 007, 이슈 #68).
//
// 왜: 법정 기간 때문에 남기는 기록은 이용 중인 회원의 기록과 따로 저장해야 한다(개인정보 보호법 제21조 제3항).
// 계정을 지우면 줄의 user_id가 NULL이 되는데(FK ON DELETE SET NULL), 그 줄을 하루에 한 번 iap_withdrawn_* 테이블로 옮긴다.
//
// 무엇을 옮기나
//   - 거래: 주인 없는 줄 중 넣은 지 iapArchiveSettleDays일이 지난 것. 그 안에는 정기 처리가 아직 그 줄을 쓴다
//     (주지 않은 거래의 환불 재시도 3일, 스토어 확인 재시도 4일)
//   - 구독: 주인 없는 줄 중 끝난(state가 paid가 아니고 만료·유예가 지난) 것. 탈퇴해도 스토어에서 계속 결제되는 구독은
//     계약이 이어지는 중이라 옮기지 않는다(알림이 상태를 고치고, 구매 복원으로 다른 계정이 가져갈 수 있다. D8)
//   - 고지: 주인 없는 줄 전부(주인 없는 고지는 읽는 곳이 없다)
//
// 옮긴 뒤에 그 줄을 보는 곳은 넷뿐이다(다른 경로는 읽지 않는다)
//   - 제출: 옮긴 거래가 다시 제출되면 주지 않는다(iapArchivedPurchase). 옮긴 거래가 다시 오면 처음 보는 거래처럼 보이기 때문이다
//   - 환불 알림: 옮긴 줄에 환불을 남긴다(iapApplyPurchaseState)
//   - 월별 집계·영수증 번호 조회(admin.go): 매출이 탈퇴로 줄지 않게, 분쟁 문의에 답할 수 있게
//   - 5년 뒤 삭제(아래 iapPurgeOldRecords)
//
// 옮기는 일과 제출이 겹쳐도 틈이 없게: 제출은 원장을 먼저 보고 보관 테이블을 나중에 본다(문장마다 스냅샷이 새로워서,
// 이 순서면 둘 다 "없음"으로 보일 수 없다). 구독 거래를 넣을 때는 넣은 뒤에 보관 테이블을 다시 본다(iapRecordPurchase).
const iapArchiveSettleDays = 5

// 보관 테이블로 옮기는 칸. 원래 테이블에서 user_id만 뺀 것이다. 칸을 더하면 여기와 마이그레이션에도 더한다(TestIAPArchiveColumns)
const (
	iapArchivePurchaseCols     = "id, route, transaction_id, original_id, account_token, target, over_cap, refund_requested_at, refund_attempts, product_id, kind, env, state, purchased_at, revoked_at, confirmed_at, currency, price_milli, country, created_at, updated_at, order_id, offer_kind, service_period_start, service_period_end, refund_milli_percent"
	iapArchiveSubscriptionCols = "id, route, original_id, product_id, plan_id, env, state, expires_at, grace_until, auto_renew, latest_transaction_id, created_at, updated_at, billing_retry, offer_kind, price_change, price_change_deadline, next_product_id"
	iapArchiveNoticeCols       = "id, kind, template, template_version, params, env, dedupe_key, created_at, read_at"
)

// iapArchived는 한 번에 보관 테이블로 옮긴 줄 수다.
type iapArchived struct{ Purchases, Subscriptions, Notices int64 }

// iapArchiveDetached는 탈퇴로 주인이 없어진 줄을 보관 테이블로 옮긴다. 한 문장이 지우고 넣어서 중간에 끊겨도 줄이 사라지지 않는다.
// 환불을 아직 못 보낸 넘게 산 거래는 옮기지 않는다. 옮기면 대조·통계(overCap)·경보에서 사라져 돈이 안 돌아간 것을 아무도 모른다.
// 환불이 나가거나(refund_requested_at) 스토어가 환불을 알려 오면(state) 그때 옮긴다.
func (s *Kit) iapArchiveDetached(ctx context.Context) (iapArchived, error) {
	var out iapArchived
	// 되살아났다가 다시 끝난 구독은 보관 테이블의 옛 줄을 덮어쓴다
	var subSet []string
	for _, c := range strings.Split(iapArchiveSubscriptionCols, ", ") {
		subSet = append(subSet, c+"=EXCLUDED."+c)
	}
	for _, step := range []struct {
		n   *int64
		sql string
	}{
		{&out.Subscriptions, `WITH moved AS (DELETE FROM iap_subscriptions WHERE id IN (SELECT id FROM iap_subscriptions
				WHERE user_id IS NULL AND state <> 'paid' AND coalesce(grace_until, expires_at) < now() - make_interval(days => $1)
				ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED) RETURNING ` + iapArchiveSubscriptionCols + `)
			INSERT INTO iap_withdrawn_subscriptions (` + iapArchiveSubscriptionCols + `) SELECT ` + iapArchiveSubscriptionCols + ` FROM moved
			ON CONFLICT (route, original_id) DO UPDATE SET ` + strings.Join(subSet, ", ") + `, archived_at=now()`},
		{&out.Purchases, `WITH moved AS (DELETE FROM iap_purchases WHERE id IN (SELECT id FROM iap_purchases
				WHERE user_id IS NULL AND created_at < now() - make_interval(days => $1)
				  AND NOT (over_cap AND state='paid' AND refund_requested_at IS NULL)
				ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED) RETURNING ` + iapArchivePurchaseCols + `)
			INSERT INTO iap_withdrawn_purchases (` + iapArchivePurchaseCols + `) SELECT ` + iapArchivePurchaseCols + ` FROM moved
			ON CONFLICT DO NOTHING`},
		{&out.Notices, `WITH moved AS (DELETE FROM iap_notices WHERE id IN (SELECT id FROM iap_notices
				WHERE user_id IS NULL AND $1::int IS NOT NULL
				ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED) RETURNING ` + iapArchiveNoticeCols + `)
			INSERT INTO iap_withdrawn_notices (` + iapArchiveNoticeCols + `) SELECT ` + iapArchiveNoticeCols + ` FROM moved
			ON CONFLICT DO NOTHING`},
	} {
		tag, err := s.DB.Exec(ctx, step.sql, iapArchiveSettleDays, iapPurgeBatch)
		if err != nil {
			return out, err
		}
		*step.n = tag.RowsAffected()
	}
	if out != (iapArchived{}) {
		log.Printf("iap archive: purchases=%d subscriptions=%d notices=%d (detached from accounts, moved to iap_withdrawn_*)",
			out.Purchases, out.Subscriptions, out.Notices)
	}
	return out, nil
}

// iapArchivedPurchase는 그 거래가 보관 테이블에 있는지 본다(탈퇴한 계정의 거래). 원장을 본 뒤에 부른다.
func iapArchivedPurchase(ctx context.Context, q dbtx, route iap.Route, key string) (bool, error) {
	var found bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM iap_withdrawn_purchases WHERE route=$1 AND transaction_id=$2)", string(route), key).Scan(&found)
	return found, err
}

// iapPastRetention은 그 거래가 보관 기간(하루 여유)보다 오래됐는지 본다. 시각이 없으면 오래된 것으로 본다(스토어는 늘 준다).
func iapPastRetention(purchasedAt, now time.Time) bool {
	return purchasedAt.Before(now.AddDate(-iapRecordKeepYears, 0, 1))
}

// iapPurged는 한 번에 지운 줄 수다.
type iapPurged struct{ Purchases, Subscriptions, Notices, Notifications, Extensions, Events int64 }

// iapPurgeOldRecords는 보관 기간이 지난 기록을 지운다. 하루에 한 번만 실제로 돈다(force면 바로).
func (s *Kit) iapPurgeOldRecords(ctx context.Context, force bool) (iapPurged, error) {
	var out iapPurged
	s.iapMu.Lock()
	due := force || time.Since(s.iapPurgedAt) >= iapPurgeEvery
	if due {
		s.iapPurgedAt = time.Now()
	}
	s.iapMu.Unlock()
	if !due {
		return out, nil
	}
	// 먼저 옮기고 지운다. 5년이 지난 주인 없는 줄은 옮겨진 뒤 아래에서 지워진다
	if _, err := s.iapArchiveDetached(ctx); err != nil {
		return out, err
	}
	for _, step := range []struct {
		n   *int64
		sql string
	}{
		{&out.Purchases, `DELETE FROM iap_purchases WHERE id IN (SELECT id FROM iap_purchases
			WHERE user_id IS NULL AND purchased_at < now() - make_interval(years => $1)
			  AND (revoked_at IS NULL OR revoked_at < now() - make_interval(years => $1))
			ORDER BY id LIMIT $2)`},
		{&out.Subscriptions, `DELETE FROM iap_subscriptions WHERE id IN (SELECT id FROM iap_subscriptions
			WHERE user_id IS NULL AND state <> 'paid' AND expires_at < now() - make_interval(years => $1)
			  AND updated_at < now() - make_interval(years => $1)
			ORDER BY id LIMIT $2)`},
		{&out.Notices, `DELETE FROM iap_notices WHERE id IN (SELECT id FROM iap_notices
			WHERE user_id IS NULL AND created_at < now() - make_interval(years => $1)
			ORDER BY id LIMIT $2)`},
		{&out.Purchases, `DELETE FROM iap_withdrawn_purchases WHERE id IN (SELECT id FROM iap_withdrawn_purchases
			WHERE purchased_at < now() - make_interval(years => $1)
			  AND (revoked_at IS NULL OR revoked_at < now() - make_interval(years => $1))
			ORDER BY id LIMIT $2)`},
		{&out.Subscriptions, `DELETE FROM iap_withdrawn_subscriptions WHERE id IN (SELECT id FROM iap_withdrawn_subscriptions
			WHERE expires_at < now() - make_interval(years => $1) AND updated_at < now() - make_interval(years => $1)
			ORDER BY id LIMIT $2)`},
		{&out.Notices, `DELETE FROM iap_withdrawn_notices WHERE id IN (SELECT id FROM iap_withdrawn_notices
			WHERE created_at < now() - make_interval(years => $1)
			ORDER BY id LIMIT $2)`},
		{&out.Extensions, `DELETE FROM iap_extensions WHERE id IN (SELECT id FROM iap_extensions
			WHERE created_at < now() - make_interval(years => $1)
			ORDER BY id LIMIT $2)`},
		{&out.Notifications, `DELETE FROM iap_notifications WHERE id IN (SELECT id FROM iap_notifications
			WHERE received_at < now() - make_interval(years => $1) AND result <> 'received'
			ORDER BY id LIMIT $2)`},
	} {
		tag, err := s.DB.Exec(ctx, step.sql, iapRecordKeepYears, iapPurgeBatch)
		if err != nil {
			return out, err
		}
		*step.n += tag.RowsAffected()
	}
	// 권한 변경 이벤트는 기록 보존(5년)이 아니라 전달용이라 따로 짧게 둔다(EventKeep, 기본 30일)
	ev, err := s.iapPurgeEvents(ctx)
	if err != nil {
		return out, err
	}
	out.Events = ev
	if ev > 0 {
		log.Printf("iap purge: events=%d (older than %s)", ev, s.eventKeep())
	}
	if n, err := s.iapPurgeWebhookFailed(ctx); err != nil {
		return out, err
	} else if n > 0 {
		log.Printf("iap purge: webhook failures=%d (older than %d days)", n, webhookFailedKeepDays)
	}
	// 제출 횟수: 하루 넘게 안 쓴 줄(창이 한참 지나 다음 제출이 어차피 1부터 센다)
	if _, err := s.DB.Exec(ctx, `DELETE FROM iap_rate WHERE window_start < now() - interval '1 day'`); err != nil {
		return out, err
	}
	if out != (iapPurged{Events: out.Events}) {
		// 번호는 남기지 않는다. 몇 줄을 지웠는지만 적는다
		log.Printf("iap purge: purchases=%d subscriptions=%d notices=%d notifications=%d extensions=%d (older than %d years, detached from accounts)",
			out.Purchases, out.Subscriptions, out.Notices, out.Notifications, out.Extensions, iapRecordKeepYears)
	}
	return out, nil
}
