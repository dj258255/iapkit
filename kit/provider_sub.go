package iapkit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/jackc/pgx/v5"
)

// 공급자가 갱신하는 구독(state_owner = provider, spec.md 16.6). Stripe Billing처럼 결제창에서 구독을 만들면 공급자가 주기마다 청구한다.
// 키트는 구독을 다시 읽어(웹훅, 정기 처리) iap_subscriptions 한 줄과 원장을 맞춘다. 갱신 일정(iap_web_subscriptions)은 두지 않는다.
//
//   - 시작: POST /iap/web/checkout(구독 상품) → 결제창 → confirm. 첫 결제가 끝나면 구독 줄과 첫 인보이스 원장 줄을 넣는다(iapPayProviderSubGrant)
//   - 갱신 · 실패 · 해지 · 끝: 공급자 알림(Stripe invoice.*, customer.subscription.*)이나 정기 처리가 구독을 다시 읽는다(iapProviderSubSync)
//     결제된 인보이스마다 원장 줄 하나(transaction_id = 인보이스 ID). 결제 실패로 다시 시도하는 중이면 만료 + 3일 유예
//   - 해지 · 해지 취소: POST /iap/web/billing/cancel · resume이 공급자에 기간 끝 해지를 걸거나 풀고 다시 읽는다
//   - 하지 않는 것: 갱신 인보이스의 환불 · 분쟁 반영(공급자 화면에서 한다. 구독을 해지하면 끝은 반영된다)

const iapProviderSubBatch = 50

var iapSubEnded = apiError{409, "iap_subscription_ended", "끝난 구독이에요. 새로 구독해 주세요"}

// iapPayProviderSubGrant는 구독 결제창의 첫 결제를 지급한다(iapPayApply가 같은 트랜잭션에서 부른다).
// 기간 끝은 요금제 주기로 어림하고, 공급자 알림 · 정기 처리가 다시 읽어 맞춘다(트랜잭션 안에서 공급자를 부르지 않는다)
func (s *Kit) iapPayProviderSubGrant(ctx context.Context, tx pgx.Tx, row iapPayRow, p iap.Payment) (*int64, error) {
	if p.InvoiceID == "" {
		// 원장 키를 인보이스로 맞춰야 갱신 반영이 같은 인보이스를 두 번 넣지 않는다
		return nil, fmt.Errorf("iap web: provider subscription %s paid without an invoice (order %s)", p.SubscriptionID, row.OrderID)
	}
	at := p.ApprovedAt
	if at.IsZero() {
		at = time.Now()
	}
	// 결제창을 열 때 고른 요금제(공급자가 돌려준 값). 요금제가 여럿인데 모르면 멈춘다(주기를 잘못 어림하지 않게)
	var plans int
	var planID, period string
	if err := tx.QueryRow(ctx, `SELECT count(*) OVER (), plan_id, period FROM iap_plans WHERE route=$1 AND product_id=$2 AND ($3='' OR plan_id=$3)
		ORDER BY plan_id LIMIT 1`, string(row.Route), row.ProductID, p.PlanID).Scan(&plans, &planID, &period); err != nil {
		return nil, fmt.Errorf("iap web: plan %q missing for %s/%s: %w", p.PlanID, row.Route, row.ProductID, err)
	} else if plans > 1 {
		return nil, fmt.Errorf("iap web: plan not known for %s/%s (order %s)", row.Route, row.ProductID, row.OrderID)
	}
	end := at.AddDate(0, 1, 0)
	if period == "year" {
		end = at.AddDate(1, 0, 0)
	}
	id, inserted, err := s.iapProviderSubLedger(ctx, tx, row.User, row.Route, row.Env, p.SubscriptionID, row.ProductID, p.InvoiceID, row.Amount, row.Currency, at, at, end)
	if err != nil || !inserted {
		return id, err
	}
	if !row.User.none() {
		// 같은 권한을 이미 다른 구독으로 쓰고 있으면(결제창을 둘 열어 둘 다 결제) 알린다. 운영자가 공급자 화면에서 하나를 해지 · 환불한다
		if covered, err := iapStillEntitled(ctx, tx, row.User, iapSubscription{Route: row.Route, OriginalID: p.SubscriptionID, ProductID: row.ProductID}); err != nil {
			return nil, err
		} else if covered {
			s.alert(fmt.Sprintf("duplicate web subscription paid: route=%s sub=%s order=%s", row.Route, p.SubscriptionID, row.OrderID))
		}
	}
	before, err := iapSubBeforeOf(ctx, tx, row.Route, p.SubscriptionID)
	if err != nil {
		return nil, err
	}
	if !before.found {
		// 결제 중에 계정이 지워졌어도 줄을 만든다(주인 없음, 자동 갱신 켜짐). 정기 처리가 공급자에 해지를 건다(iapProviderSubOrphans)
		sub := iapSubscription{Route: row.Route, OriginalID: p.SubscriptionID, ProductID: row.ProductID, PlanID: planID, Env: row.Env,
			State: iap.StatePaid, ExpiresAt: end, AutoRenew: true, LatestTxnID: p.InvoiceID}
		if _, err = iapUpsertSubscription(ctx, tx, row.User, sub); err != nil {
			return nil, err
		}
	} // 있으면 알림이 먼저 와서 만들었다(공급자 값이 더 정확하다)
	_, err = tx.Exec(ctx, `UPDATE iap_payments SET subscription_id=$2 WHERE id=$1`, row.ID, p.SubscriptionID)
	return id, err
}

// iapProviderSubLedger는 구독 청구 한 번을 원장에 넣고 결제 완료 고지를 쓴다. 이미 있으면 그 줄 번호만 준다
func (s *Kit) iapProviderSubLedger(ctx context.Context, tx pgx.Tx, user userID, route iap.Route, env iap.Env, subID, productID, txn string,
	amount int64, currency string, at, start, end time.Time) (*int64, bool, error) {
	exp, _ := iap.CurrencyExp(currency)
	milli := amount * 1000
	for range exp {
		milli /= 10
	}
	pur := iap.Purchase{Route: route, TransactionID: txn, OriginalTransactionID: subID, ProductID: productID, State: iap.StatePaid, Env: env,
		PurchasedAt: at, Currency: currency, PriceMilli: milli, Acknowledged: true, Quantity: 1, ExpiresAt: end}
	// DB는 마이크로초까지 둔다. 자른 뒤에도 시작 < 끝일 때만 적는다(iap_purchase_service_period)
	if start, end = start.Truncate(time.Microsecond), end.Truncate(time.Microsecond); end.After(start) {
		pur.ServicePeriodStart, pur.ServicePeriodEnd = start, end
	}
	inserted, err := iapRecordPurchase(ctx, tx, user, iap.KindSubscription, pur, false)
	if err != nil {
		return nil, false, err
	}
	var id int64
	if err = tx.QueryRow(ctx, `SELECT id FROM iap_purchases WHERE route=$1 AND transaction_id=$2`, string(route), txn).Scan(&id); err != nil {
		return nil, false, err
	}
	if inserted && !user.none() {
		if err = iapNotePurchaseDone(ctx, tx, user, iap.KindSubscription, pur, iapGrant{}); err != nil {
			return nil, false, err
		}
	}
	return &id, inserted, nil
}

// iapProviderSubSync는 공급자 구독을 다시 읽어 구독 줄과 원장을 맞춘다. 우리 줄이 아직 없으면(첫 결제를 지급하기 전) 아무것도 하지 않는다
func (s *Kit) iapProviderSubSync(ctx context.Context, route iap.Route, subID string) error {
	sp, ok := s.Payments[route].(iap.SubscriptionProvider)
	if !ok || subID == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
	ps, err := sp.GetSubscription(callCtx, subID)
	cancel()
	if errors.Is(err, iap.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return s.iapProviderSubApply(ctx, route, ps)
}

func (s *Kit) iapProviderSubApply(ctx context.Context, route iap.Route, ps iap.ProviderSubscription) error {
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.iapBillLockOwner(ctx, tx, route, ps.ID); err != nil {
		return err
	}
	before, err := iapSubBeforeOf(ctx, tx, route, ps.ID)
	if err != nil || !before.found {
		return err
	}
	var (
		productID, planID, env, latest string
		expires                        time.Time
		grace                          *time.Time
	)
	if err = tx.QueryRow(ctx, `SELECT product_id, plan_id, env, coalesce(latest_transaction_id,''), expires_at, grace_until
		FROM iap_subscriptions WHERE route=$1 AND original_id=$2`, string(route), ps.ID).Scan(&productID, &planID, &env, &latest, &expires, &grace); err != nil {
		return err
	}
	if inv := ps.Invoice; inv != nil && inv.Paid && inv.ID != "" && inv.Amount > 0 {
		at := inv.PaidAt
		if at.IsZero() {
			at = time.Now()
		}
		// 이 인보이스가 산 기간: 공급자 기간 끝에서 한 주기 전부터 기간 끝까지
		var period string
		if err = tx.QueryRow(ctx, `SELECT period FROM iap_plans WHERE route=$1 AND product_id=$2 AND plan_id=$3`, string(route), productID, planID).Scan(&period); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		start := ps.PeriodEnd.AddDate(0, -1, 0)
		if period == "year" {
			start = ps.PeriodEnd.AddDate(-1, 0, 0)
		}
		_, inserted, err := s.iapProviderSubLedger(ctx, tx, before.user, route, iap.Env(env), ps.ID, productID, inv.ID, inv.Amount, inv.Currency,
			at, start, ps.PeriodEnd)
		if err != nil {
			return err
		}
		if inserted {
			latest = inv.ID
		}
	}
	sub := iapSubscription{Route: route, OriginalID: ps.ID, ProductID: productID, PlanID: planID, Env: iap.Env(env), ExpiresAt: expires,
		AutoRenew: ps.AutoRenew, LatestTxnID: latest}
	now := time.Now()
	switch {
	case ps.Access:
		sub.State = iap.StatePaid
		if ps.PeriodEnd.After(expires) {
			sub.ExpiresAt = ps.PeriodEnd
		}
	case ps.Retrying:
		// 공급자가 갱신 결제를 다시 시도하는 중. 결제된 기간 끝 + 3일까지 권한을 둔다
		sub.State, sub.GraceUntil, sub.BillingRetry = iap.StatePaid, expires.Add(iapBillGrace), true
		if grace != nil {
			sub.GraceUntil = *grace
		}
	default:
		// 끝났거나(해지 · 재시도 끝) 첫 결제 전 · 멈춤. 남은 기간을 지금에서 끊는다
		sub.State, sub.AutoRenew = iap.StateInactive, false
		if sub.ExpiresAt.After(now) {
			sub.ExpiresAt = now
		}
	}
	if before.state == iap.StateRevoked {
		sub.State = iap.StateRevoked // 환불로 회수한 구독은 되살리지 않는다
	}
	if _, err = iapUpsertSubscription(ctx, tx, before.user, sub); err != nil {
		return err
	}
	if err = iapNoteSubscriptionChange(ctx, tx, before.user, before, sub, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// iapProviderSubSweep은 정기 처리의 한 단계다: 기간 끝이 지났거나 유예 중인 공급자 구독을 다시 읽는다(알림을 놓쳐도 맞춘다).
// 같은 구독을 30분 안에 다시 묻지 않는다
func (s *Kit) iapProviderSubSweep(ctx context.Context, over func(context.Context) bool) (int, error) {
	var routes []string
	for r, p := range s.Payments {
		if _, ok := p.(iap.SubscriptionProvider); ok {
			routes = append(routes, string(r))
		}
	}
	if len(routes) == 0 {
		return 0, nil
	}
	// 1. 계정을 지운 구독(user_id가 NULL, ON DELETE SET NULL)은 공급자에 해지를 건다. 공급자가 갱신하니 두면 계속 청구된다(spec.md 15.2)
	n, err := s.iapProviderSubOrphans(ctx, routes, over)
	if err != nil {
		return n, err
	}
	// 2. 기간 끝이 지났거나 유예 중인 구독을 다시 읽는다
	rows, err := s.DB.Query(ctx, `SELECT s.route, s.original_id FROM iap_subscriptions s
		WHERE s.route = ANY($1) AND s.state='paid' AND s.expires_at <= now() + interval '1 hour'
			AND coalesce(s.grace_until, s.expires_at) > now() - interval '30 days'
			AND s.updated_at < now() - interval '30 minutes'
			AND NOT EXISTS (SELECT 1 FROM iap_web_subscriptions ws WHERE ws.route=s.route AND ws.original_id=s.original_id)
		ORDER BY s.expires_at LIMIT $2`, routes, iapProviderSubBatch)
	if err != nil {
		return 0, err
	}
	var due [][2]string
	for rows.Next() {
		var d [2]string
		if err = rows.Scan(&d[0], &d[1]); err != nil {
			rows.Close()
			return 0, err
		}
		due = append(due, d)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	for _, d := range due {
		if over(ctx) {
			break
		}
		if err := s.iapProviderSubSync(ctx, iap.Route(d[0]), d[1]); err != nil {
			log.Printf("iap provider subscription sync: route=%s sub=%s err=%v", d[0], d[1], err)
		}
		// 바뀐 게 없거나(공급자에 없음 포함) 실패해도 시각을 남겨 같은 구독을 30분 안에 다시 묻지 않는다. 다음 바퀴에 다른 구독이 차례를 얻는다
		if _, e := s.DB.Exec(ctx, `UPDATE iap_subscriptions SET updated_at=now() WHERE route=$1 AND original_id=$2`, d[0], d[1]); e != nil {
			return n, e
		}
		n++
	}
	return n, nil
}

// iapProviderSubAutoRenew는 공급자 구독의 해지(on=false) · 해지 취소다. 공급자에 걸고 돌아온 구독으로 맞춘다
func (s *Kit) iapProviderSubAutoRenew(ctx context.Context, user userID, route iap.Route, orig string, on bool) (iap.ProviderSubscription, error) {
	sp, ok := s.Payments[route].(iap.SubscriptionProvider)
	if !ok {
		return iap.ProviderSubscription{}, notFound
	}
	// 끝난 구독은 공급자를 부르지 않는다(회수한 구독의 갱신을 다시 켜지 않게)
	var live bool
	if err := s.DB.QueryRow(ctx, `SELECT state='paid' AND greatest(expires_at, coalesce(grace_until, expires_at)) > now()
		FROM iap_subscriptions WHERE route=$1 AND original_id=$2`, string(route), orig).Scan(&live); err != nil {
		return iap.ProviderSubscription{}, err
	}
	if !live {
		return iap.ProviderSubscription{}, iapSubEnded
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
	ps, err := sp.SetAutoRenew(callCtx, orig, on)
	cancel()
	var pe *iap.PaymentError
	if errors.As(err, &pe) || errors.Is(err, iap.ErrNotFound) {
		// 공급자가 확정으로 거절했다(Stripe: 끝난 구독은 고칠 수 없다). 다시 읽어 맞추고 끝난 구독으로 답한다
		if e := s.iapProviderSubSync(context.WithoutCancel(ctx), route, orig); e != nil {
			log.Printf("iap provider subscription sync after rejection: route=%s sub=%s err=%v", route, orig, e)
		}
		return ps, iapSubEnded
	}
	if err != nil {
		log.Printf("iap provider subscription auto-renew: route=%s sub=%s on=%v err=%v", route, orig, on, err)
		return ps, iapWebProviderDown
	}
	if err = s.iapProviderSubApply(context.WithoutCancel(ctx), route, ps); err != nil {
		return ps, err
	}
	if !on {
		if _, err = s.DB.Exec(context.WithoutCancel(ctx), `INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES($1,'cancel','auto_renew_off','web',$2)`,
			user, string(route)+":"+orig); err != nil {
			return ps, err
		}
	}
	return ps, nil
}

// iapProviderSubOrphans는 주인 없는 공급자 구독의 자동 갱신을 공급자에서 끈다. 실패하면 다음 바퀴에 다시 한다
func (s *Kit) iapProviderSubOrphans(ctx context.Context, routes []string, over func(context.Context) bool) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT s.route, s.original_id FROM iap_subscriptions s
		WHERE s.route = ANY($1) AND s.user_id IS NULL AND s.auto_renew AND s.state <> 'revoked'
			AND NOT EXISTS (SELECT 1 FROM iap_web_subscriptions ws WHERE ws.route=s.route AND ws.original_id=s.original_id)
		ORDER BY s.updated_at LIMIT $2`, routes, iapProviderSubBatch)
	if err != nil {
		return 0, err
	}
	var orphans [][2]string
	for rows.Next() {
		var d [2]string
		if err = rows.Scan(&d[0], &d[1]); err != nil {
			rows.Close()
			return 0, err
		}
		orphans = append(orphans, d)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, d := range orphans {
		if over(ctx) {
			break
		}
		sp := s.Payments[iap.Route(d[0])].(iap.SubscriptionProvider)
		callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		_, err := sp.SetAutoRenew(callCtx, d[1], false)
		cancel()
		var pe *iap.PaymentError
		if err != nil && !errors.Is(err, iap.ErrNotFound) && !errors.As(err, &pe) { // 확정 거절은 이미 끝난 구독이다
			log.Printf("iap provider subscription orphan cancel: route=%s sub=%s err=%v", d[0], d[1], err)
			s.alert(fmt.Sprintf("deleted account's web subscription still renews: route=%s sub=%s", d[0], d[1]))
			if _, e := s.DB.Exec(ctx, `UPDATE iap_subscriptions SET updated_at=now() WHERE route=$1 AND original_id=$2`, d[0], d[1]); e != nil {
				return n, e
			}
			continue
		}
		if _, err = s.DB.Exec(ctx, `UPDATE iap_subscriptions SET auto_renew=false, updated_at=now()
			WHERE route=$1 AND original_id=$2 AND user_id IS NULL`, d[0], d[1]); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
