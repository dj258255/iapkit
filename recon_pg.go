package iapkit

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/jackc/pgx/v5"
)

// PG 정산 대사(spec.md 16.10, #108). 스토어 정산 대사(recon.go)와 같은 결과 테이블(iap_recon_items)에 kind = "pg:<경로>"로 남긴다.
// 스토어는 운영자가 파일을 올리지만, PG는 공급자 정산 API(iap.Settler)에서 그 달 내역을 받아 온다. 받은 내역은 보관하지 않는다(다시 받으면 된다).
//
// 맞추는 법: 주문 번호마다 한 줄
//   - 보고서 쪽: 그 달 정산 내역의 결제 합, 취소 합, 수수료, 정산액
//   - 원장 쪽: 그 결제가 그 달에 승인됐으면 결제 금액, 그 달에 생긴 취소 기록의 합
//   - 다르면 mismatch(amount, refund, currency, dispute, period). period는 금액은 맞는데 승인 시각이 달 경계 너머인 것(정산 매출일과 승인 시각 차이)
//   - 원장에만 있고 3일이 안 됐으면 pending(정산 내역은 다음 날부터 보인다)
//   - 주문 번호를 못 찾은 정산 줄은 '?<공급자 번호>' 키로 only_store
// 맞은 결제에는 수수료 · 정산액 · 지급일을 iap_payments(fee_amount, settled_amount, settled_currency, settled_at)에 적는다.
//
// 경로
//   - POST /admin/iap/recon/pg/{route}/sync   {period: YYYY-MM, timezone?}  받아 와 맞춘다(기본 시간대 Asia/Seoul)
//   - GET  /admin/iap/recon/pg/{route}        ?period&status[&limit&before]  결과(상태별 수 포함). 처리 표시는 POST /admin/iap/recon/items/{id}/resolve

const (
	iapReconPGLag     = 72 * time.Hour  // 이보다 최근의 원장 줄은 정산 내역에 아직 없을 수 있다
	iapReconPGTimeout = 5 * time.Minute // 공급자 정산 API를 받아 오는 시간 상한(토스는 한 번에 60초까지 걸린다고 한다)
)

func iapReconPGKind(route string) string { return "pg:" + route }

func (s *Kit) routeReconPG(m *http.ServeMux) {
	both := func(h handler) handler { return s.needs(ModuleLedger, s.needs(ModuleWebPayments, h)) }
	m.HandleFunc("POST /admin/iap/recon/pg/{route}/sync", s.wrap(both(s.iapAdminReconPGSync)))
	m.HandleFunc("GET /admin/iap/recon/pg/{route}", s.wrap(both(s.iapAdminReconPGItems)))
}

func (s *Kit) iapAdminReconPGSync(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	route := r.PathValue("route")
	var body struct {
		Period   string `json:"period"`
		Timezone string `json:"timezone"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	p, ok := iapParsePeriod(body.Period)
	if !ok {
		return bad
	}
	tz := body.Timezone
	if tz == "" {
		tz = "Asia/Seoul"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return bad
	}
	counts, err := s.iapReconPG(r.Context(), route, p, loc, time.Now())
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"kind": iapReconPGKind(route), "period": p.Format("2006-01"), "timezone": tz, "counts": counts})
	return nil
}

var (
	errReconPGUnsupported = apiError{422, "recon_pg_unsupported", "이 결제사는 정산 내역 API가 없어요"}
	errReconPGFuture      = apiError{400, "recon_pg_future", "아직 시작하지 않은 달이에요"}
	errReconPGProvider    = apiError{502, "recon_pg_unavailable", "결제사 정산 내역을 받지 못했어요. 잠시 뒤 다시 해 주세요"}
)

// reconPGStore는 한 주문의 정산 내역 합이다
type reconPGStore struct {
	order, ref, cur string
	curMixed        bool
	charge, cancel  int64 // 절댓값의 합
	fee, net        int64
	netCur          string
	dispute         bool
	payout          time.Time
	feePay, netPay  int64 // 결제 줄만의 수수료 · 정산액(iap_payments에 적는다)
	hasPay          bool
}

// reconPGLedger는 원장(iap_payments) 한 줄과 그 달의 몫이다
type reconPGLedger struct {
	id, amount, chargeIn, cancelIn int64
	order, key, product, cur, state string
	purchaseID                      *int64
	paidAt                          *time.Time
	lastAt                          time.Time // 그 달 안의 마지막 일(승인 · 취소)
	inMonth                         bool
}

func (s *Kit) iapReconPG(ctx context.Context, route string, p time.Time, loc *time.Location, now time.Time) (map[string]int, error) {
	prov := s.Payments[iap.Route(route)]
	settler, ok := prov.(iap.Settler)
	if !ok {
		return nil, errReconPGUnsupported
	}
	env := string(prov.Env())
	if env == "" {
		env = "production"
	}
	from := time.Date(p.Year(), p.Month(), 1, 0, 0, 0, 0, loc)
	to := from.AddDate(0, 1, 0)
	if !from.Before(now) {
		return nil, errReconPGFuture
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapReconPGTimeout)
	lines, err := settler.Settlements(callCtx, from, to)
	cancel()
	if err != nil {
		log.Printf("iap recon pg: route=%s period=%s err=%v", route, p.Format("2006-01"), err)
		return nil, errReconPGProvider
	}
	kind := iapReconPGKind(route)
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = iapReconLock(ctx, tx, kind, p); err != nil {
		return nil, err
	}

	// 결제 키만 있는 줄은 원장에서 주문 번호를 찾는다
	var keys []string
	for _, l := range lines {
		if l.OrderID == "" && l.ProviderKey != "" {
			keys = append(keys, l.ProviderKey)
		}
	}
	orderOfKey := map[string]string{}
	if len(keys) > 0 {
		rows, err := tx.Query(ctx, `SELECT provider_key, order_id FROM iap_payments WHERE route=$1 AND provider_key = ANY($2)`, route, keys)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k, o string
			if err = rows.Scan(&k, &o); err != nil {
				rows.Close()
				return nil, err
			}
			orderOfKey[k] = o
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return nil, err
		}
	}
	store := map[string]*reconPGStore{}
	for _, l := range lines {
		order := l.OrderID
		if order == "" {
			order = orderOfKey[l.ProviderKey]
		}
		key := order
		if key == "" {
			key = "?" + firstSet(l.Ref, l.ProviderKey)
		}
		st := store[key]
		if st == nil {
			st = &reconPGStore{order: order, ref: firstSet(l.Ref, l.ProviderKey), cur: l.Currency}
			store[key] = st
		}
		if l.Currency != st.cur {
			st.curMixed = true
		}
		netCur := firstSet(l.NetCurrency, l.Currency)
		if st.netCur == "" {
			st.netCur = netCur
		}
		switch l.Kind {
		case iap.SettlePayment:
			st.charge += l.Amount
			st.feePay += l.Fee
			st.netPay += l.Net
			st.hasPay = true
			if !l.PayoutOn.IsZero() {
				st.payout = l.PayoutOn
			}
		case iap.SettleCancel:
			st.cancel += l.Amount
		case iap.SettleDispute:
			st.dispute = true
		}
		st.fee += l.Fee
		st.net += l.Net
	}

	// 원장: 정산 내역에 나온 주문 + 그 달에 승인됐거나 취소가 생긴 결제
	orders := make([]string, 0, len(store))
	for _, st := range store {
		if st.order != "" {
			orders = append(orders, st.order)
		}
	}
	rows, err := tx.Query(ctx, `SELECT p.id, p.order_id, coalesce(p.provider_key, ''), p.product_id, p.amount, p.currency, p.state, p.purchase_id, pu.purchased_at,
			coalesce((SELECT sum(c.amount) FROM iap_payment_cancels c WHERE c.payment_id = p.id AND c.canceled_at >= $2 AND c.canceled_at < $3), 0),
			(SELECT max(c.canceled_at) FROM iap_payment_cancels c WHERE c.payment_id = p.id AND c.canceled_at >= $2 AND c.canceled_at < $3)
		FROM iap_payments p LEFT JOIN iap_purchases pu ON pu.id = p.purchase_id
		WHERE p.route = $1 AND p.env = $5 AND (p.order_id = ANY($4)
			OR (pu.purchased_at >= $2 AND pu.purchased_at < $3)
			OR EXISTS (SELECT 1 FROM iap_payment_cancels c WHERE c.payment_id = p.id AND c.canceled_at >= $2 AND c.canceled_at < $3))`,
		route, from, to, orders, env)
	if err != nil {
		return nil, err
	}
	ledger := map[string]*reconPGLedger{}
	for rows.Next() {
		l := &reconPGLedger{}
		var lastCancel *time.Time
		if err = rows.Scan(&l.id, &l.order, &l.key, &l.product, &l.amount, &l.cur, &l.state, &l.purchaseID, &l.paidAt, &l.cancelIn, &lastCancel); err != nil {
			rows.Close()
			return nil, err
		}
		if l.paidAt != nil && !l.paidAt.Before(from) && l.paidAt.Before(to) {
			l.chargeIn, l.inMonth, l.lastAt = l.amount, true, *l.paidAt
		}
		if lastCancel != nil && lastCancel.After(l.lastAt) {
			l.lastAt = *lastCancel
		}
		ledger[l.order] = l
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}

	unit := func(cur string) int64 { return iapCurrencyUnit(cur) }
	var items []iapReconItem
	for key, st := range store {
		l := ledger[st.order]
		it := iapReconItem{Key: key, Route: route, Currency: st.cur, TxnID: st.ref,
			StoreAmount: ptr((st.charge - st.cancel) * unit(st.cur)), StoreRefunded: ptr(st.cancel > 0),
			StoreFee: ptr(st.fee * unit(st.netCur)), StoreNet: ptr(st.net * unit(st.netCur)), StoreNetCur: st.netCur}
		if l == nil || st.order == "" {
			it.Status = "only_store"
			items = append(items, it)
			continue
		}
		delete(ledger, st.order)
		it.ProductID, it.PurchaseID, it.TxnID = l.product, l.purchaseID, firstSet(l.key, st.ref)
		it.LedgerAmount, it.LedgerRefunded = ptr((l.chargeIn-l.cancelIn)*unit(l.cur)), ptr(l.cancelIn > 0)
		switch {
		case st.curMixed || st.cur != l.cur:
			it.Reasons = append(it.Reasons, "currency")
		default:
			if st.charge != l.chargeIn {
				if st.charge == l.amount && l.chargeIn == 0 {
					it.Reasons = append(it.Reasons, "period") // 금액은 맞고 승인 시각이 달 경계 너머
				} else {
					it.Reasons = append(it.Reasons, "amount")
				}
			}
			if st.cancel != l.cancelIn {
				it.Reasons = append(it.Reasons, "refund")
			}
		}
		if st.dispute && l.state != "disputed" {
			it.Reasons = append(it.Reasons, "dispute")
		}
		it.Status = "matched"
		if len(it.Reasons) > 0 {
			it.Status = "mismatch"
		}
		items = append(items, it)
	}
	for _, l := range ledger {
		if l.chargeIn == 0 && l.cancelIn == 0 {
			continue // 정산 내역이 가리켜 불러왔지만 그 달 몫이 없는 결제는 위에서 다뤘다
		}
		it := iapReconItem{Key: l.order, Route: route, Currency: l.cur, ProductID: l.product, PurchaseID: l.purchaseID, TxnID: l.key,
			LedgerAmount: ptr((l.chargeIn - l.cancelIn) * unit(l.cur)), LedgerRefunded: ptr(l.cancelIn > 0), Status: "only_ledger"}
		if now.Sub(l.lastAt) < iapReconPGLag {
			it.Status = "pending"
		}
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	if err = reconSaveItems(ctx, tx, kind, p, items); err != nil {
		return nil, err
	}

	// 맞은 결제에 수수료 · 정산액을 적는다(결제 줄이 이 달에 있는 것만)
	for key, st := range store {
		if !st.hasPay || st.order == "" {
			continue
		}
		var settledAt any
		if !st.payout.IsZero() {
			settledAt = st.payout
		}
		if _, err = tx.Exec(ctx, `UPDATE iap_payments SET fee_amount=$3, settled_amount=$4, settled_currency=$5, settled_at=$6, updated_at=now()
			WHERE route=$1 AND order_id=$2 AND currency=$5`, route, key, st.feePay, st.netPay, st.netCur, settledAt); err != nil {
			return nil, err
		}
	}
	counts, err := iapReconCounts(ctx, tx, kind, p)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	log.Printf("iap recon pg: route=%s period=%s lines=%d items=%d counts=%v", route, p.Format("2006-01"), len(lines), len(items), counts)
	return counts, nil
}

func (s *Kit) iapAdminReconPGItems(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	kind := iapReconPGKind(r.PathValue("route"))
	q := r.URL.Query()
	p, ok := iapParsePeriod(q.Get("period"))
	if !ok {
		return bad
	}
	f := &iapAdminFilter{}
	f.add("i.kind = ?", kind)
	f.add("i.period = ?", p)
	switch st := q.Get("status"); st {
	case "":
	case "open":
		f.where = append(f.where, "i.status <> 'matched' AND i.resolved_at IS NULL")
	default:
		if !iapAdminOneOf(q, f, "status", "i.status", iapReconStatuses...) {
			return bad
		}
	}
	limit, ok1 := iapAdminLimit(q)
	before, ok2 := iapAdminBefore(q)
	if !ok1 || !ok2 {
		return bad
	}
	if before > 0 {
		f.add("i.id < ?", before)
	}
	f.args = append(f.args, limit+1)
	ctx := r.Context()
	items, err := iapAdminRows(ctx, s.DB, `SELECT `+iapReconItemCols+`, i.transaction_id AS "providerKey"
		FROM iap_recon_items i WHERE `+f.sql()+` ORDER BY i.id DESC LIMIT $`+strconv.Itoa(len(f.args)), f.args...)
	if err != nil {
		return err
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1]["id"]
	}
	counts, err := iapReconCounts(ctx, s.DB, kind, p)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	writeJSON(w, 200, map[string]any{"kind": kind, "period": p.Format("2006-01"), "counts": counts, "items": items, "next": next})
	return nil
}

func firstSet(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
