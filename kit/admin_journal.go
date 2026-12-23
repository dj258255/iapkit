package iapkit

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 장부 조회와 조정 분개 경로(plan.json design.ledger.admin_api). 운영자 토큰이 없으면 없는 경로다(adminOK).
//   - GET  /admin/iap/ledger/health                 완전성 점검(journal.go)
//   - GET  /admin/iap/ledger/journal                분개 목록(줄 포함)
//   - GET  /admin/iap/ledger/journal/{id}           분개 하나(반대 분개, 같은 거래의 다른 분개)
//   - GET  /admin/iap/ledger/trial-balance          시산표(period.go)
//   - GET  /admin/iap/ledger/accounts/{account}     계정별 원장(admin_accounts.go)
//   - GET  /admin/iap/ledger/general                총계정원장(계정 × 달, admin_accounts.go)
//   - GET  /admin/iap/ledger/summary                달마다 총액 방식과 순액 방식 숫자
//   - GET  /admin/iap/ledger/deferred               이연수익 표(결제한 달 × 인식하는 달, 앞으로의 일정 포함)
//   - GET  /admin/iap/ledger/periods                달 목록과 마감 기록(period.go)
//   - POST /admin/iap/ledger/periods/{period}/close, /reopen, /review, /hold (period.go)
//   - GET  /admin/iap/ledger/export                 CSV(UTF-8 BOM)
//   - POST /admin/iap/ledger/adjustments            사람이 적는 조정 분개
//
// 구매 토큰, 거래 ID, 사용자 번호는 내보내지 않는다. 분개의 event_key와 transaction_id에는 거래 ID(구글 한 번 사는 상품은 구매 토큰)가
// 들어 있어서 내보내지 않고, 거래는 원장 줄 번호(purchaseId, /admin/iap/purchases의 id)로 가리킨다. 원장 줄이 보관 기간이 지나 지워졌으면 null이다.
// 쪽 넘김은 admin_ledger.go와 같다: 번호가 큰 순, 응답의 next를 before로 다시 주면 다음 쪽, limit 1~500(기본 100).

// routeIAPLedger는 장부 경로를 붙인다(purchase.go의 routeIAP가 부른다).
func (s *Kit) routeIAPLedger(m *http.ServeMux) {
	m.HandleFunc("GET /admin/iap/ledger/journal", s.wrap(s.needs(ModuleLedger, s.iapAdminJournal)))
	m.HandleFunc("GET /admin/iap/ledger/journal/{id}", s.wrap(s.needs(ModuleLedger, s.iapAdminJournalOne)))
	m.HandleFunc("GET /admin/iap/ledger/trial-balance", s.wrap(s.needs(ModuleLedger, s.iapAdminTrialBalance)))
	m.HandleFunc("GET /admin/iap/ledger/accounts/{account}", s.wrap(s.needs(ModuleLedger, s.iapAdminAccountLedger)))
	m.HandleFunc("GET /admin/iap/ledger/general", s.wrap(s.needs(ModuleLedger, s.iapAdminGeneralLedger)))
	m.HandleFunc("GET /admin/iap/ledger/summary", s.wrap(s.needs(ModuleLedger, s.iapAdminLedgerSummary)))
	m.HandleFunc("GET /admin/iap/ledger/deferred", s.wrap(s.needs(ModuleLedger, s.iapAdminDeferred)))
	m.HandleFunc("GET /admin/iap/ledger/periods", s.wrap(s.needs(ModuleLedger, s.iapAdminPeriods)))
	m.HandleFunc("POST /admin/iap/ledger/periods/{period}/close", s.wrap(s.needs(ModuleLedger, s.iapAdminPeriodAction("close"))))
	m.HandleFunc("POST /admin/iap/ledger/periods/{period}/reopen", s.wrap(s.needs(ModuleLedger, s.iapAdminPeriodAction("reopen"))))
	m.HandleFunc("POST /admin/iap/ledger/periods/{period}/review", s.wrap(s.needs(ModuleLedger, s.iapAdminPeriodAction("review"))))
	m.HandleFunc("POST /admin/iap/ledger/periods/{period}/hold", s.wrap(s.needs(ModuleLedger, s.iapAdminPeriodHold)))
	m.HandleFunc("GET /admin/iap/ledger/export", s.wrap(s.needs(ModuleLedger, s.iapAdminLedgerExport)))
	m.HandleFunc("POST /admin/iap/ledger/adjustments", s.wrap(s.needs(ModuleLedger, s.iapAdminAdjustment)))
}

// iapJournalPurchaseID는 분개의 거래를 원장 줄 번호로 바꾸는 SQL 조각이다(원장, 탈퇴 보관 순).
const iapJournalPurchaseID = `(SELECT b.id FROM (SELECT id, route, transaction_id FROM iap_purchases
		UNION ALL SELECT id, route, transaction_id FROM iap_withdrawn_purchases) b
	WHERE b.route = j.route AND b.transaction_id = j.transaction_id ORDER BY b.id LIMIT 1)`

// iapJournalCols는 분개 머리를 내보낼 때의 칸이다(event_key, transaction_id는 뺀다).
const iapJournalCols = `j.id, j.kind, to_char(j.period, 'YYYY-MM') AS period, to_char(j.origin_period, 'YYYY-MM') AS "originPeriod",
	j.occurred_at AS "occurredAt", j.posted_at AS "postedAt", j.route, j.product_id AS "productId", j.purchase_kind AS "purchaseKind",
	j.country, j.currency, j.basis, j.memo, j.actor, j.reverses_id AS "reversesId",
	(SELECT v.id FROM iap_journal v WHERE v.reverses_id = j.id) AS "reversedBy", ` + iapJournalPurchaseID + ` AS "purchaseId"`

// iapAttachLines는 분개 목록에 줄을 붙인다(lines, debitMilli = 차변 합 = 대변 합).
func iapAttachLines(ctx context.Context, q dbtx, items []map[string]any) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(items))
	byID := map[int64]map[string]any{}
	for _, it := range items {
		id, _ := it["id"].(int64)
		ids = append(ids, id)
		byID[id] = it
		it["lines"] = []map[string]any{}
		it["debitMilli"] = int64(0)
	}
	rows, err := q.Query(ctx, `SELECT journal_id, account, debit_milli, credit_milli FROM iap_journal_lines WHERE journal_id = ANY($1) ORDER BY id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, d, c int64
		var a string
		if err = rows.Scan(&id, &a, &d, &c); err != nil {
			return err
		}
		it := byID[id]
		it["lines"] = append(it["lines"].([]map[string]any), map[string]any{"account": a, "debitMilli": d, "creditMilli": c})
		it["debitMilli"] = it["debitMilli"].(int64) + d
	}
	return rows.Err()
}

var iapJournalKinds = []string{"purchase", "fee", "recognition", "refund", "settlement", "adjustment", "reversal"}

// iapAdminJournal은 분개 목록이다. GET /admin/iap/ledger/journal
//
//	조건(모두 선택): period(YYYY-MM, 적힌 달), kind, account(그 계정의 줄이 있는 분개), route, product(상품 ID),
//	purchase(원장 줄 번호 = /admin/iap/purchases의 id. 그 거래의 분개만), basis(estimated | confirmed), from·to(발생 시각, RFC 3339)
//	쪽: 번호가 큰 순. next를 before로 주면 다음 쪽. limit 1~500(기본 100)
//
// 응답: {"items": [{id, kind, period, originPeriod, occurredAt, postedAt, route, productId, purchaseKind, country, currency, basis, memo, actor,
// reversesId, reversedBy, purchaseId, debitMilli, lines: [{account, debitMilli, creditMilli}]}], "next"}
func (s *Kit) iapAdminJournal(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	f := &iapAdminFilter{}
	if v := q.Get("period"); v != "" {
		p, ok := iapParsePeriod(v)
		if !ok {
			return bad
		}
		f.add("j.period = ?", p)
	}
	if !iapAdminOneOf(q, f, "kind", "j.kind", iapJournalKinds...) || !iapAdminOneOf(q, f, "route", "j.route", "apple", "google") ||
		!iapAdminOneOf(q, f, "basis", "j.basis", "estimated", "confirmed") || !iapAdminRange(q, f, "j.occurred_at") {
		return bad
	}
	if a := q.Get("account"); a != "" {
		if !iapLedgerAccounts[a] {
			return bad
		}
		f.add("EXISTS (SELECT 1 FROM iap_journal_lines l WHERE l.journal_id = j.id AND l.account = ?)", a)
	}
	if p := q.Get("product"); p != "" {
		if len(p) > 200 || !validLookupOrder(p) {
			return bad
		}
		f.add("j.product_id = ?", p)
	}
	ctx := r.Context()
	if v := q.Get("purchase"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return bad
		}
		var route, txn string
		err = s.DB.QueryRow(ctx, `SELECT route, transaction_id FROM (SELECT id, route, transaction_id FROM iap_purchases
			UNION ALL SELECT id, route, transaction_id FROM iap_withdrawn_purchases) b WHERE b.id = $1`, id).Scan(&route, &txn)
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, 200, map[string]any{"items": []any{}, "next": nil})
			return nil
		}
		if err != nil {
			return err
		}
		f.add("j.route = ?", route)
		f.add("j.transaction_id = ?", txn)
	}
	limit, ok1 := iapAdminLimit(q)
	before, ok2 := iapAdminBefore(q)
	if !ok1 || !ok2 {
		return bad
	}
	if before > 0 {
		f.add("j.id < ?", before)
	}
	f.args = append(f.args, limit+1)
	items, err := iapAdminRows(ctx, s.DB, `SELECT `+iapJournalCols+` FROM iap_journal j WHERE `+f.sql()+`
		ORDER BY j.id DESC LIMIT $`+strconv.Itoa(len(f.args)), f.args...)
	if err != nil {
		return err
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1]["id"]
	}
	if err = iapAttachLines(ctx, s.DB, items); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"items": items, "next": next})
	return nil
}

// iapAdminJournalOne은 분개 하나다. GET /admin/iap/ledger/journal/{id}
//
//	응답: 목록의 한 줄과 같은 모양에 "related"(같은 거래의 다른 분개: id, kind, period, originPeriod, occurredAt, debitMilli)를 더한다
func (s *Kit) iapAdminJournalOne(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return bad
	}
	ctx := r.Context()
	items, err := iapAdminRows(ctx, s.DB, `SELECT `+iapJournalCols+` FROM iap_journal j WHERE j.id = $1`, id)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return notFound
	}
	if err = iapAttachLines(ctx, s.DB, items); err != nil {
		return err
	}
	related, err := iapAdminRows(ctx, s.DB, `SELECT o.id, o.kind, to_char(o.period, 'YYYY-MM') AS period, to_char(o.origin_period, 'YYYY-MM') AS "originPeriod",
			o.occurred_at AS "occurredAt", (SELECT coalesce(sum(l.debit_milli), 0)::bigint FROM iap_journal_lines l WHERE l.journal_id = o.id) AS "debitMilli"
		FROM iap_journal j JOIN iap_journal o ON o.route = j.route AND o.transaction_id = j.transaction_id AND o.id <> j.id
		WHERE j.id = $1 AND j.transaction_id IS NOT NULL ORDER BY o.id`, id)
	if err != nil {
		return err
	}
	out := items[0]
	out["related"] = related
	writeJSON(w, 200, out)
	return nil
}

// iapLedgerMonths는 from·to(YYYY-MM, 둘 다 포함)를 읽는다. 없으면 지금 달까지 12달. 최대 120달.
func (s *Kit) iapLedgerMonths(r *http.Request, cfg *iapLedgerConfig) (from, to time.Time, ok bool) {
	q := r.URL.Query()
	to = cfg.period(s.ledgerNow())
	if v := q.Get("to"); v != "" {
		if to, ok = iapParsePeriod(v); !ok {
			return
		}
	}
	from = to.AddDate(0, -11, 0)
	if v := q.Get("from"); v != "" {
		if from, ok = iapParsePeriod(v); !ok {
			return
		}
	}
	if from.After(to) || from.AddDate(0, 120, 0).Before(to) {
		return from, to, false
	}
	return from, to, true
}

// iapAdminLedgerSummary는 달마다의 요약이다. GET /admin/iap/ledger/summary?[from=YYYY-MM&to=YYYY-MM] (기본 지금 달까지 12달, 최대 120달)
//
// 분개의 적힌 달(period) 기준이다. 금액은 1/1000 단위이고 통화별로 따로다(환산하지 않는다).
//   - billingsMilli: 결제 총액(구매 분개의 받을 돈, 부가세 포함 소비자가)
//   - vatMilli: 부가세 예수금의 증감(환불은 뺀다), feeMilli: 수수료(추정, 환불되면 되돌림)
//   - revenueMilli: 인식한 매출(한 번 사는 상품 + 구독 인식 + 조정), refundsMilli: 인식한 매출의 환불(매출 차감)
//   - deferredChangeMilli: 선수수익 증감, deferredEndMilli: 그 달 끝의 선수수익 잔액, receivableEndMilli: 그 달 끝의 받을 돈 잔액
//   - gross(총액 방식): {revenueMilli: 매출 − 환불, feeMilli: 수수료 비용, resultMilli: 둘의 차}
//   - net(순액 방식): {revenueMilli: 매출 − 환불 − 수수료}. 어느 방식이 맞는지는 세무사 확인 항목이라 둘 다 준다
//     (조사 2절: Chargebee는 총액, Stripe 애플 연동은 정산액 기준)
//   - inputVatMilli: 수수료 부가세(부가세대급금 input_vat)의 증감. 수수료 비용(feeMilli)에 넣지 않는다(공제받는 매입세액이라 자산이다)
//   - basis: {estimated: {...}, confirmed: {...}} 같은 금액 칸(vat, inputVat, fee, revenue, refunds, deferredChange)을 분개의 basis로 나눈 것.
//     estimated는 서버 값으로 적은 분개, confirmed는 정산 보고서로 확인해 적은 분개(수수료 확정, basis=confirmed 조정). 두 칸의 합이 위의 값이다
func (s *Kit) iapAdminLedgerSummary(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.ledgerConfig()
	if err != nil {
		return err
	}
	from, to, ok := s.iapLedgerMonths(r, cfg)
	if !ok {
		return bad
	}
	ctx := r.Context()
	rows, err := s.DB.Query(ctx, `WITH m AS (
			SELECT j.period, j.currency,
				coalesce(sum(l.debit_milli) FILTER (WHERE j.kind = 'purchase' AND l.account = 'store_receivable'), 0)::bigint AS billings,
				`+iapSummaryCols("")+`,
				`+iapSummaryCols("confirmed")+`,
				coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account = 'store_receivable'), 0)::bigint AS receivable,
				count(DISTINCT j.id) FILTER (WHERE j.kind = 'purchase') AS purchases,
				count(DISTINCT j.id) FILTER (WHERE j.kind = 'refund') AS refund_count
			FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
			WHERE j.period <= $1 GROUP BY 1, 2)
		SELECT to_char(period, 'YYYY-MM'), currency, billings, vat, input_vat, fee, revenue, refunds, deferred,
			c_vat, c_input_vat, c_fee, c_revenue, c_refunds, c_deferred, receivable, purchases, refund_count,
			(sum(deferred) OVER w)::bigint, (sum(receivable) OVER w)::bigint
		FROM m WINDOW w AS (PARTITION BY currency ORDER BY period)
		ORDER BY period, currency`, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var period, cur string
		var all, conf iapSummaryAmounts
		var billings, receivable, deferredEnd, receivableEnd, purchases, refundCount int64
		if err = rows.Scan(&period, &cur, &billings, &all.vat, &all.inputVat, &all.fee, &all.revenue, &all.refunds, &all.deferred,
			&conf.vat, &conf.inputVat, &conf.fee, &conf.revenue, &conf.refunds, &conf.deferred, &receivable, &purchases, &refundCount,
			&deferredEnd, &receivableEnd); err != nil {
			return err
		}
		if period < from.Format("2006-01") {
			continue // 앞 달은 끝 잔액을 쌓으려고만 읽었다
		}
		est := iapSummaryAmounts{all.vat - conf.vat, all.inputVat - conf.inputVat, all.fee - conf.fee, all.revenue - conf.revenue,
			all.refunds - conf.refunds, all.deferred - conf.deferred}
		revenue, refunds, fee := all.revenue, all.refunds, all.fee
		items = append(items, map[string]any{
			"period": period, "currency": cur, "purchases": purchases, "refunds": refundCount,
			"billingsMilli": billings, "vatMilli": all.vat, "inputVatMilli": all.inputVat, "feeMilli": fee, "revenueMilli": revenue, "refundsMilli": refunds,
			"deferredChangeMilli": all.deferred, "deferredEndMilli": deferredEnd, "receivableEndMilli": receivableEnd,
			"gross": map[string]int64{"revenueMilli": revenue - refunds, "feeMilli": fee, "resultMilli": revenue - refunds - fee},
			"net":   map[string]int64{"revenueMilli": revenue - refunds - fee},
			"basis": map[string]map[string]int64{"estimated": est.json(), "confirmed": conf.json()},
		})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"timezone": cfg.tz, "from": from.Format("2006-01"), "to": to.Format("2006-01"), "items": items})
	return nil
}

// iapSummaryAmounts는 월 요약의 금액 칸이다(basis별로 나눌 때 쓴다).
type iapSummaryAmounts struct{ vat, inputVat, fee, revenue, refunds, deferred int64 }

func (a iapSummaryAmounts) json() map[string]int64 {
	return map[string]int64{"vatMilli": a.vat, "inputVatMilli": a.inputVat, "feeMilli": a.fee, "revenueMilli": a.revenue,
		"refundsMilli": a.refunds, "deferredChangeMilli": a.deferred}
}

// iapSummaryCols는 월 요약의 금액 칸 SQL이다. basis가 있으면 그 basis의 분개만 세고 칸 이름 앞에 c_를 붙인다.
func iapSummaryCols(basis string) string {
	cond, prefix := "", ""
	if basis != "" {
		cond, prefix = " AND j.basis = '"+basis+"'", "c_"
	}
	col := func(sign, account, name string) string {
		return "coalesce(sum(" + sign + ") FILTER (WHERE l.account = '" + account + "'" + cond + "), 0)::bigint AS " + prefix + name
	}
	dc, cd := "l.debit_milli - l.credit_milli", "l.credit_milli - l.debit_milli"
	return strings.Join([]string{col(cd, "vat_payable", "vat"), col(dc, "input_vat", "input_vat"), col(dc, "store_fee", "fee"),
		col(cd, "revenue", "revenue"), col(dc, "refunds", "refunds"), col(cd, "deferred_revenue", "deferred")}, ",\n\t\t\t\t")
}

// iapAdminDeferred는 이연수익(선수수익) 표다. GET /admin/iap/ledger/deferred
//
//	booked: 이미 적은 인식(결제한 달 × 인식이 적힌 달, 통화별). [{currency, purchasePeriod, month, amountMilli}]
//	schedule: 앞으로 인식될 일정(지금 서비스 기간으로 계산. 기간이 바뀌면 달라진다). due는 끝난 달인데 아직 안 적힌 것
//	remaining: 통화별 {balanceMilli(장부의 선수수익 잔액), scheduledMilli(schedule의 합), unscheduledMilli(기간의 끝을 모르거나 환불 분개를 기다림),
//	  otherMilli(구독 거래가 아닌 선수수익: 한 번 사는 상품의 deferred 설정, 조정), unknownCount}. balance = scheduled + unscheduled + other
func (s *Kit) iapAdminDeferred(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.ledgerConfig()
	if err != nil {
		return err
	}
	ctx := r.Context()
	booked, err := iapAdminRows(ctx, s.DB, `SELECT j.currency, to_char(p.period, 'YYYY-MM') AS "purchasePeriod", to_char(j.period, 'YYYY-MM') AS month,
			sum(l.debit_milli - l.credit_milli)::bigint AS "amountMilli"
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id AND l.account = 'deferred_revenue'
		JOIN iap_journal p ON p.event_key = 'purchase:' || j.route || ':' || j.transaction_id
		WHERE j.kind = 'recognition' GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`)
	if err != nil {
		return err
	}
	now := s.ledgerNow()
	schedule, remain, err := s.iapDeferredSchedule(ctx, s.DB, cfg, now)
	if err != nil {
		return err
	}
	// 장부의 선수수익 잔액(통화별)
	rows, err := s.DB.Query(ctx, `SELECT j.currency, sum(l.credit_milli - l.debit_milli)::bigint FROM iap_journal j
		JOIN iap_journal_lines l ON l.journal_id = j.id WHERE l.account = 'deferred_revenue' GROUP BY 1 ORDER BY 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cur string
		var bal int64
		if err = rows.Scan(&cur, &bal); err != nil {
			return err
		}
		rm := remain[cur]
		if rm == nil {
			rm = &iapDeferredRemain{Currency: cur}
			remain[cur] = rm
		}
		rm.Balance = bal
	}
	if err = rows.Err(); err != nil {
		return err
	}
	out := make([]iapDeferredRemain, 0, len(remain))
	for _, rm := range remain {
		rm.Other = rm.Balance - rm.Scheduled - rm.Unscheduled
		out = append(out, *rm)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	writeJSON(w, 200, map[string]any{"timezone": cfg.tz, "asOf": now, "booked": booked, "schedule": schedule, "remaining": out})
	return nil
}

// iapFormatMilli는 1/1000 단위 금액을 통화 단위의 십진 문자열로 쓴다(4900000 → "4900", 2990 → "2.99"). 회계 프로그램에 옮기기 쉽게.
func iapFormatMilli(v int64) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	whole, frac := v/1000, v%1000
	if frac == 0 {
		return sign + strconv.FormatInt(whole, 10)
	}
	return sign + strconv.FormatInt(whole, 10) + "." + strings.TrimRight(fmt.Sprintf("%03d", frac), "0")
}

// iapCSVSafe는 표 계산 프로그램이 수식으로 읽을 수 있는 칸(= + - @ 탭 CR로 시작)의 앞에 '를 붙인다(CSV 수식 주입 방지).
func iapCSVSafe(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

// iapAdminLedgerExport는 한 달의 장부를 CSV로 준다. GET /admin/iap/ledger/export?period=YYYY-MM&kind=totals|lines|account[&account=&currency=]
//
//	UTF-8 BOM으로 시작한다(엑셀이 한글을 깨뜨리지 않게). 금액은 통화 단위의 십진수다(4900원 → 4900, 2.99달러 → 2.99).
//	totals: 통화 × 계정의 시작 잔액, 차변, 대변, 끝 잔액(시산표와 같다). 칸: period, currency, account, opening, debit, credit, closing
//	lines: 그 달에 적힌 분개의 줄마다 한 행. 칸: journal_no, journal_date(회계 시간대의 발생일), period, origin_period, kind, basis, route,
//	  product_id, purchase_id, country, currency, account, debit, credit, memo, actor, posted_at
//	account: 계정별 원장(account, currency 필수). 첫 행은 kind=opening(시작 잔액), 줄마다 한 행, 끝 행은 kind=closing(달의 차변·대변 합과 끝 잔액).
//	  칸: period, currency, account, journal_no, line_no, journal_date, kind, basis, route, product_id, purchase_id, origin_period,
//	  counter(상대 계정, 공백으로 나눔), debit, credit, balance, memo
//	거래 ID와 구매 토큰은 넣지 않는다. 메모와 운영자 이름은 수식으로 읽히지 않게 앞에 '를 붙일 수 있다
func (s *Kit) iapAdminLedgerExport(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.ledgerConfig()
	if err != nil {
		return err
	}
	q := r.URL.Query()
	p, ok := iapParsePeriod(q.Get("period"))
	kind := q.Get("kind")
	if kind == "" {
		kind = "totals"
	}
	if !ok || (kind != "totals" && kind != "lines" && kind != "account") {
		return bad
	}
	name := kind
	account, cur := q.Get("account"), q.Get("currency")
	if kind == "account" {
		if _, ok = iapAccountParams(account, q.Get("period"), cur); !ok {
			return bad
		}
		name = "account-" + account + "-" + cur
	}
	ctx := r.Context()
	var records [][]string
	switch kind {
	case "account":
		var al iapAccountLedger
		err = s.iapReadOnly(ctx, func(tx pgx.Tx) error {
			var err error
			al, err = iapAccountLedgerOf(ctx, tx, account, p, cur, 0, 0)
			return err
		})
		if err != nil {
			return err
		}
		records = append(records, []string{"period", "currency", "account", "journal_no", "line_no", "journal_date", "kind", "basis", "route",
			"product_id", "purchase_id", "origin_period", "counter", "debit", "credit", "balance", "memo"})
		records = append(records, []string{al.Period, cur, account, "", "", "", "opening", "", "", "", "", "", "", "", "", iapFormatMilli(al.Opening), ""})
		str := func(v *string) string {
			if v == nil {
				return ""
			}
			return *v
		}
		for _, l := range al.Lines {
			purchase := ""
			if l.PurchaseID != nil {
				purchase = strconv.FormatInt(*l.PurchaseID, 10)
			}
			records = append(records, []string{al.Period, cur, account, strconv.FormatInt(l.JournalID, 10), strconv.FormatInt(l.LineID, 10),
				l.OccurredAt.In(cfg.loc).Format("2006-01-02"), l.Kind, l.Basis, str(l.Route), iapCSVSafe(str(l.ProductID)), purchase, str(l.OriginPeriod),
				strings.Join(l.Counter, " "), iapFormatMilli(l.Debit), iapFormatMilli(l.Credit), iapFormatMilli(l.Balance), iapCSVSafe(str(l.Memo))})
		}
		records = append(records, []string{al.Period, cur, account, "", "", "", "closing", "", "", "", "", "", "", iapFormatMilli(al.Debit),
			iapFormatMilli(al.Credit), iapFormatMilli(al.Closing), ""})
	case "totals":
		tb, err := iapTrialBalanceOf(ctx, s.DB, p)
		if err != nil {
			return err
		}
		records = append(records, []string{"period", "currency", "account", "opening", "debit", "credit", "closing"})
		for _, row := range tb.Rows {
			records = append(records, []string{tb.Period, row.Currency, row.Account, iapFormatMilli(row.Opening), iapFormatMilli(row.Debit),
				iapFormatMilli(row.Credit), iapFormatMilli(row.Closing)})
		}
	case "lines":
		rows, err := s.DB.Query(ctx, `SELECT j.id, j.occurred_at, to_char(j.period, 'YYYY-MM'), coalesce(to_char(j.origin_period, 'YYYY-MM'), ''), j.kind, j.basis,
				coalesce(j.route, ''), coalesce(j.product_id, ''), coalesce(`+iapJournalPurchaseID+`::text, ''), coalesce(j.country, ''), j.currency,
				l.account, l.debit_milli, l.credit_milli, coalesce(j.memo, ''), coalesce(j.actor, ''), j.posted_at
			FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id WHERE j.period = $1 ORDER BY j.id, l.id`, p)
		if err != nil {
			return err
		}
		defer rows.Close()
		records = append(records, []string{"journal_no", "journal_date", "period", "origin_period", "kind", "basis", "route", "product_id", "purchase_id",
			"country", "currency", "account", "debit", "credit", "memo", "actor", "posted_at"})
		for rows.Next() {
			var id, d, c int64
			var occurred, posted time.Time
			var period, origin, jkind, basis, route, product, purchase, country, cur, account, memo, actor string
			if err = rows.Scan(&id, &occurred, &period, &origin, &jkind, &basis, &route, &product, &purchase, &country, &cur, &account, &d, &c,
				&memo, &actor, &posted); err != nil {
				return err
			}
			records = append(records, []string{strconv.FormatInt(id, 10), occurred.In(cfg.loc).Format("2006-01-02"), period, origin, jkind, basis, route,
				iapCSVSafe(product), purchase, country, cur, account, iapFormatMilli(d), iapFormatMilli(c), iapCSVSafe(memo), iapCSVSafe(actor),
				posted.UTC().Format(time.RFC3339)})
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="iap-ledger-%s-%s.csv"`, p.Format("2006-01"), name))
	w.WriteHeader(200)
	_, _ = w.Write([]byte("\xEF\xBB\xBF"))
	cw := csv.NewWriter(w)
	_ = cw.WriteAll(records)
	return nil
}

// iapAdjustmentBody는 조정 분개 요청이다.
type iapAdjustmentBody struct {
	Period    string `json:"period"`    // YYYY-MM. 필수(v0.9.0부터. 없거나 틀리면 400 bad_request). 열린 달만, 앞으로의 달은 안 된다
	Currency  string `json:"currency"`  // ISO 4217 세 글자
	Reason    string `json:"reason"`    // 필수. 분개의 memo로 남는다
	Basis     string `json:"basis"`     // estimated(기본) | confirmed(정산 보고서로 확인한 값)
	RequestID string `json:"requestId"` // 선택. 같은 값으로 다시 보내면 새로 적지 않고 처음 것을 준다(두 번 누름 방지)
	Lines     []struct {
		Account string `json:"account"`
		Debit   int64  `json:"debitMilli"`
		Credit  int64  `json:"creditMilli"`
	} `json:"lines"`
}

var iapCurrencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// errLedgerAmountUnit은 금액이 그 통화의 최소 단위(원, 센트)의 배수가 아니라는 뜻이다(예: KRW 0.5원 = 500).
var errLedgerAmountUnit = apiError{400, "ledger_amount_unit", "금액은 그 통화의 최소 단위(원, 센트 등)로 적어 주세요"}

// iapAdminAdjustment는 사람이 적는 조정 분개다. POST /admin/iap/ledger/adjustments
//
//	본문: {"period", "currency", "reason", "basis", "requestId", "lines": [{"account", "debitMilli", "creditMilli"}]}
//	  - 사유 필수(500자까지), 줄 2~50개, 줄마다 차변이나 대변 한쪽만 양수, 차변 합 = 대변 합, 계정은 정해진 목록(iapLedgerAccounts)
//	  - 금액은 그 통화의 최소 단위의 배수(1/1000 단위로 KRW는 1000, USD는 10의 배수). 아니면 400 ledger_amount_unit
//	  - period(YYYY-MM)는 필수다. 없거나 형식이 틀리거나 앞으로의 달이면 400 bad_request
//	  - 열린 달에만 적는다(닫힌 달이면 409 ledger_period_closed. 다른 달로 옮기지 않는다). 지금 달이면 발생 시각은 지금, 지난 달이면 그 달의 마지막 순간
//	  - 거래에 묶지 않는다(거래의 잔액으로 환불·인식을 계산하므로, 조정이 그 계산을 흔들지 않게)
//	응답: 201 {"id", "period", "posted": true} 또는 같은 requestId로 이미 적혔으면 200 {"id", "period", "posted": false}
func (s *Kit) iapAdminAdjustment(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.ledgerConfig()
	if err != nil {
		return err
	}
	var body iapAdjustmentBody
	if err = decode(r, &body); err != nil {
		return err
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		return errLedgerReason
	}
	if len([]rune(reason)) > 500 || !iapCurrencyCode.MatchString(body.Currency) || len(body.Lines) < 2 || len(body.Lines) > 50 ||
		len(body.RequestID) > 64 || (body.RequestID != "" && !validLookupOrder(body.RequestID)) {
		return bad
	}
	switch body.Basis {
	case "":
		body.Basis = "estimated"
	case "estimated", "confirmed":
	default:
		return bad
	}
	now := s.ledgerNow()
	current := cfg.period(now)
	p, ok := iapParsePeriod(body.Period) // 빈 값도 여기서 거절한다(화면이 늘 달을 보내므로 서버도 같은 규칙으로 막는다)
	if !ok || p.After(current) {
		return bad
	}
	occurred := now
	if p.Before(current) {
		occurred = cfg.monthEnd(p).Add(-time.Second)
	}
	unit := iapCurrencyUnit(body.Currency)
	lines := make([]iapJournalLine, 0, len(body.Lines))
	var d, c int64
	odd := false
	for _, l := range body.Lines {
		if !iapLedgerAccounts[l.Account] || l.Debit < 0 || l.Credit < 0 || (l.Debit > 0) == (l.Credit > 0) || l.Debit > iapMaxPrice || l.Credit > iapMaxPrice {
			return bad
		}
		odd = odd || l.Debit%unit != 0 || l.Credit%unit != 0
		d, c = d+l.Debit, c+l.Credit
		lines = append(lines, iapJournalLine{Account: l.Account, Debit: l.Debit, Credit: l.Credit})
	}
	if odd {
		return errLedgerAmountUnit
	}
	if d != c {
		return apiError{400, "ledger_unbalanced", "차변 합과 대변 합이 같아야 해요"}
	}
	key := body.RequestID
	if key == "" {
		b := make([]byte, 16)
		if _, err = rand.Read(b); err != nil {
			return err
		}
		key = hex.EncodeToString(b)
	}
	key = "adjustment:" + key
	actor, _ := s.adminName(r)
	ctx := r.Context()
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	id, posted, err := s.iapInsertJournal(ctx, tx, iapJournalEntry{Key: key, Kind: "adjustment", Currency: body.Currency, OccurredAt: occurred,
		Basis: body.Basis, Memo: reason, Actor: actor, Lines: lines, Strict: true})
	if err != nil {
		return err
	}
	if !posted {
		var at time.Time
		if err = tx.QueryRow(ctx, `SELECT id, period FROM iap_journal WHERE event_key = $1`, key).Scan(&id, &at); err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"id": id, "period": at.Format("2006-01"), "posted": false})
		return nil
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	writeJSON(w, 201, map[string]any{"id": id, "period": p.Format("2006-01"), "posted": true})
	return nil
}
