package iapkit

import (
	"context"
	"log"
	"time"
)

// 보관 기간이 지난 결제 기록 지우기(ADR-0003 L13, 처리방침 '결제').
//
// 무엇을 지우나: 계정과의 연결이 끊긴 기록(회원탈퇴로 user_id가 NULL) 가운데 5년이 지난 것.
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

// iapPastRetention은 그 거래가 보관 기간(하루 여유)보다 오래됐는지 본다. 시각이 없으면 오래된 것으로 본다(스토어는 늘 준다).
func iapPastRetention(purchasedAt, now time.Time) bool {
	return purchasedAt.Before(now.AddDate(-iapRecordKeepYears, 0, 1))
}

// iapPurged는 한 번에 지운 줄 수다.
type iapPurged struct{ Purchases, Subscriptions, Notices, Notifications int64 }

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
		{&out.Notifications, `DELETE FROM iap_notifications WHERE id IN (SELECT id FROM iap_notifications
			WHERE received_at < now() - make_interval(years => $1) AND result <> 'received'
			ORDER BY id LIMIT $2)`},
	} {
		tag, err := s.DB.Exec(ctx, step.sql, iapRecordKeepYears, iapPurgeBatch)
		if err != nil {
			return out, err
		}
		*step.n = tag.RowsAffected()
	}
	if out != (iapPurged{}) {
		// 번호는 남기지 않는다. 몇 줄을 지웠는지만 적는다
		log.Printf("iap purge: purchases=%d subscriptions=%d notices=%d notifications=%d (older than %d years, detached from accounts)",
			out.Purchases, out.Subscriptions, out.Notices, out.Notifications, iapRecordKeepYears)
	}
	return out, nil
}
