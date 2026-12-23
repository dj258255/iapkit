package iapkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// 구글 Play 대체 결제 · 외부 혜택 거래 보고(spec.md 16.21, Play Developer API externaltransactions).
// 앱이 Play Billing Library에서 받은 externalTransactionToken을 checkout의 googleExternalToken으로 넘기면 결제 시도에 적는다.
// 정기 처리가 그 결제로 생긴 원장 줄마다 거래 하나(구독은 첫 거래와 갱신), 취소 기록마다 환불 하나를 만들어 보낸다.
//   - 거래 ID는 우리가 정한다(무작위 iapkit-t…, 환불은 iapkit-r…). 결과를 모르면 조회로 확인한 뒤 다시 보낸다
//   - 같은 거래의 환불은 차례대로 보낸다. 부분 환불은 남은 세전 금액보다 작아야 해서, 남은 것을 다 돌려주는 마지막 환불은 전액 환불로 보낸다
//   - 하지 않는 것: 외부 혜택의 앱 설치 정보(externalOfferDetails), 수동 보고에서 옮기기(migratedTransactionProgram), 수수료 계산

const (
	iapGoogleExternalBatch    = 50
	iapGoogleExternalAlertTry = 5 // 결과 모름이 이만큼 이어지면 경보(구매 뒤 24시간 기한)
)

func (s *Kit) routeGoogleExternal(m *http.ServeMux) {
	if s.GoogleExternal == nil {
		return
	}
	m.HandleFunc("GET /admin/iap/web/google/reports", s.wrap(s.needs(ModuleWebPayments, s.iapAdminGoogleReports)))
	m.HandleFunc("POST /admin/iap/web/google/reports/{id}/requeue", s.wrap(s.needs(ModuleWebPayments, s.iapAdminGoogleRequeue)))
}

// 거래 · 환불 ID는 무작위다. DB 일련번호로 지으면 개발 · 운영 DB가 같은 패키지에 보고할 때 겹친다
func iapGoogleTxnID() string    { return "iapkit-t" + strings.ReplaceAll(uuid.NewString(), "-", "") }
func iapGoogleRefundID() string { return "iapkit-r" + strings.ReplaceAll(uuid.NewString(), "-", "") }

func (s *Kit) iapGoogleExternalSweep(ctx context.Context, over func(context.Context) bool) (int, error) {
	if s.GoogleExternal == nil {
		return 0, nil
	}
	var errs []error
	n := 0
	if s.ExternalTax != nil {
		k, err := s.iapGoogleTxns(ctx, over)
		n += k
		errs = append(errs, err)
		k, err = s.iapGoogleRefunds(ctx, over)
		n += k
		errs = append(errs, err)
	}
	k, err := s.iapGoogleSendTxns(ctx, over)
	n += k
	errs = append(errs, err)
	k, err = s.iapGoogleSendRefunds(ctx, over)
	return n + k, errors.Join(append(errs, err)...)
}

// iapGoogleTxns는 구글 토큰으로 일어난 원장 줄에서 보낼 거래를 만든다
func (s *Kit) iapGoogleTxns(ctx context.Context, over func(context.Context) bool) (int, error) {
	n, after := 0, int64(math.MinInt64)
	var errs []error
	// 계속 실패하는 줄(가격이나 세금을 모르는 줄)이 한 묶음을 채워도 뒤의 줄을 막지 않게, 만든 줄이 한 묶음이 될 때까지 넘겨 본다
pages:
	for n < iapGoogleExternalBatch {
		rows, err := s.DB.Query(ctx, `SELECT pu.id, pu.route, pu.original_id, pu.product_id, pu.kind, coalesce(pu.price_milli,0),
				coalesce(pu.currency,''), coalesce(pu.country,''), pu.purchased_at, tok.google_external_token
			FROM iap_purchases pu
			JOIN LATERAL (SELECT p.google_external_token FROM iap_payments p
				WHERE p.route=pu.route AND p.google_external_token IS NOT NULL AND (p.purchase_id=pu.id OR p.subscription_id=pu.original_id)
				ORDER BY p.id LIMIT 1) tok ON true
			WHERE pu.route = ANY($1) AND NOT EXISTS (SELECT 1 FROM iap_google_external_txns t WHERE t.purchase_id=pu.id)
			AND pu.id > $3 ORDER BY pu.id LIMIT $2`, s.iapPayRoutes(), iapGoogleExternalBatch, after)
		if err != nil {
			return n, err
		}
		var todo []iapExternalLedger
		for rows.Next() {
			var l iapExternalLedger
			if err = rows.Scan(&l.id, &l.route, &l.orig, &l.productID, &l.kind, &l.priceMilli, &l.currency, &l.country, &l.at, &l.token); err != nil {
				rows.Close()
				return n, err
			}
			todo = append(todo, l)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return n, err
		}
		for _, l := range todo {
			if over(ctx) {
				break pages
			}
			after = l.id
			made, err := s.iapGoogleTxn(ctx, l)
			if err != nil {
				log.Printf("iap google external txn: purchase=%d err=%v", l.id, err)
				errs = append(errs, err)
				continue
			}
			if made {
				n++
			}
		}
		if len(todo) < iapGoogleExternalBatch {
			break
		}
	}
	if len(errs) > 0 {
		s.alert(fmt.Sprintf("google external transactions failed: %d (first: %v)", len(errs), errs[0]))
	}
	return n, nil
}

func (s *Kit) iapGoogleTxn(ctx context.Context, l iapExternalLedger) (bool, error) {
	if l.priceMilli <= 0 || l.currency == "" {
		return false, fmt.Errorf("purchase %d has no price", l.id)
	}
	tax, err := s.ExternalTax(ctx, ExternalTaxInput{Store: "google", ProductID: l.productID, Country: l.country, Currency: l.currency, AmountMilli: l.priceMilli, At: l.at})
	if err != nil {
		return false, err
	}
	t, err := iapGoogleAmounts(l.currency, l.priceMilli, tax)
	if err != nil {
		return false, err
	}
	t.ID, t.At = iapGoogleTxnID(), l.at
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var initial *string
	if l.kind == string(iap.KindSubscription) {
		t.Recurring = true
		// 앞선 원장 줄이 거래를 아직 못 만들었으면 기다린다(첫 거래가 먼저 있어야 갱신이 가리킨다)
		var waiting bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM iap_purchases pu WHERE pu.route=$1 AND pu.original_id=$2 AND pu.id < $3
			AND NOT EXISTS (SELECT 1 FROM iap_google_external_txns t WHERE t.purchase_id=pu.id))`, l.route, l.orig, l.id).Scan(&waiting); err != nil {
			return false, err
		}
		if waiting {
			return false, nil
		}
		var first string
		err = tx.QueryRow(ctx, `SELECT external_transaction_id FROM iap_google_external_txns
			WHERE route=$1 AND original_id=$2 AND initial_id IS NULL ORDER BY purchase_id LIMIT 1`, l.route, l.orig).Scan(&first)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			t.Token = l.token
		case err != nil:
			return false, err
		default:
			t.InitialID, initial = first, &first
		}
	} else {
		t.Token = l.token
	}
	body, err := json.Marshal(t)
	if err != nil {
		return false, err
	}
	var orig *string
	if t.Recurring {
		orig = &l.orig
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_google_external_txns(external_transaction_id, purchase_id, route, original_id, initial_id, pre_tax_micros, currency, body)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`, t.ID, l.id, l.route, orig, initial, t.PreTaxMicros, t.Currency, body); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// iapGoogleAmounts는 세금 포함 금액(milli)과 앱이 정한 세금으로 구글 거래 금액(micros)을 만든다. 구글은 거래 통화 그대로 받는다
func iapGoogleAmounts(currency string, inclMilli int64, t ExternalTax) (iap.GoogleExternalTransaction, error) {
	var out iap.GoogleExternalTransaction
	region := strings.ToUpper(t.TaxCountry)
	switch {
	case len(region) != 2:
		return out, fmt.Errorf("external tax: google needs a two-letter region, got %q", t.TaxCountry)
	case t.TaxMilli < 0 || t.TaxMilli > inclMilli:
		return out, fmt.Errorf("external tax: bad tax %d of %d", t.TaxMilli, inclMilli)
	case t.ReportingCurrency != "" && !strings.EqualFold(t.ReportingCurrency, currency) || t.ExchangeRate != 0:
		return out, fmt.Errorf("external tax: google is reported in the transaction currency %s", currency)
	case region == "IN" && t.AdministrativeArea == "":
		return out, errors.New("external tax: google needs the state (AdministrativeArea) for India")
	}
	out.PreTaxMicros, out.TaxMicros = (inclMilli-t.TaxMilli)*1000, t.TaxMilli*1000
	out.Currency, out.RegionCode, out.AdministrativeArea = currency, region, strings.ToUpper(t.AdministrativeArea)
	return out, nil
}

// iapGoogleRefunds는 보낼 거래가 있는 결제의 취소 기록에서 환불을 만든다
func (s *Kit) iapGoogleRefunds(ctx context.Context, over func(context.Context) bool) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.id, c.amount, c.canceled_at, p.amount, t.external_transaction_id, t.pre_tax_micros, t.currency,
			(SELECT coalesce(sum(c2.amount),0) FROM iap_payment_cancels c2 WHERE c2.payment_id=c.payment_id AND c2.id <= c.id)
		FROM iap_payment_cancels c JOIN iap_payments p ON p.id=c.payment_id
		JOIN iap_google_external_txns t ON t.purchase_id=p.purchase_id
		WHERE NOT EXISTS (SELECT 1 FROM iap_google_external_refunds r WHERE r.cancel_id=c.id)
		ORDER BY c.id LIMIT $1`, iapGoogleExternalBatch)
	if err != nil {
		return 0, err
	}
	type refund struct {
		id, amount, paid, txnPreTax, canceledSoFar int64
		at                                         time.Time
		txn, currency                              string
	}
	var todo []refund
	for rows.Next() {
		var r refund
		if err = rows.Scan(&r.id, &r.amount, &r.at, &r.paid, &r.txn, &r.txnPreTax, &r.currency, &r.canceledSoFar); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range todo {
		if over(ctx) {
			break
		}
		tx, err := iapBegin(ctx, s.DB)
		if err != nil {
			return n, err
		}
		var before int64
		if err = tx.QueryRow(ctx, `SELECT coalesce(sum(pre_tax_micros),0) FROM iap_google_external_refunds WHERE external_transaction_id=$1`, r.txn).Scan(&before); err != nil {
			tx.Rollback(ctx)
			return n, err
		}
		left := r.txnPreTax - before
		g := iap.GoogleExternalRefund{TransactionID: r.txn, Currency: r.currency, At: r.at}
		micros := int64(math.Round(float64(r.txnPreTax) * float64(r.amount) / float64(r.paid)))
		if r.canceledSoFar >= r.paid || micros >= left {
			g.Full, micros = true, left // 남은 것을 다 돌려준다
		} else {
			g.PreTaxMicros = micros
		}
		g.RefundID = iapGoogleRefundID() // 전액 환불이면 구글에 보내지 않고 줄의 키로만 쓴다
		body, _ := json.Marshal(g)
		if _, err = tx.Exec(ctx, `INSERT INTO iap_google_external_refunds(refund_id, external_transaction_id, cancel_id, full_refund, pre_tax_micros, body)
			VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, g.RefundID, r.txn, r.id, g.Full, micros, body); err != nil {
			tx.Rollback(ctx)
			return n, err
		}
		if err = tx.Commit(ctx); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

type iapGooglePending struct {
	id       string
	body     []byte
	attempts int
	preTax   int64 // 환불: 이 환불의 세전 금액
	txnLeft  int64 // 환불: 이 환불 뒤에 남아야 할 거래 세전 금액
	full     bool
	txn      string
}

// iapGoogleClaim은 보내기 전에 시도를 커밋한다. 다른 처리가 먼저 집었으면 false
func (s *Kit) iapGoogleClaim(ctx context.Context, table, key string, p iapGooglePending) (bool, error) {
	wait := min(time.Duration(1<<min(p.attempts, 20))*time.Minute, iapExternalMaxBackoff)
	tag, err := s.DB.Exec(ctx, `UPDATE `+table+` SET attempts=attempts+1, next_try_at=now()+make_interval(secs => $3)
		WHERE `+key+`=$1 AND state='pending' AND attempts=$2`, p.id, p.attempts, wait.Seconds())
	return err == nil && tag.RowsAffected() == 1, err
}

// iapGoogleSettle은 보낸 결과를 적는다. 정기 처리 마감과 상관없이 적는다
func (s *Kit) iapGoogleSettle(ctx context.Context, table, key, what string, p iapGooglePending, err error) (bool, error) {
	ctx = context.WithoutCancel(ctx)
	var pe *iap.PaymentError
	switch {
	case err == nil:
		_, err = s.DB.Exec(ctx, `UPDATE `+table+` SET state='reported', reported_at=now(), last_error=NULL WHERE `+key+`=$1`, p.id)
		return err == nil, err
	case errors.As(err, &pe):
		s.alert(fmt.Sprintf("google external %s rejected: id=%s status=%d code=%s %s", what, p.id, pe.Status, pe.Code, pe.Message))
		_, err = s.DB.Exec(ctx, `UPDATE `+table+` SET state='rejected', last_error=$2 WHERE `+key+`=$1`, p.id, iapTrim(fmt.Sprintf("%d %s %s", pe.Status, pe.Code, pe.Message), 500))
		return false, err
	default:
		log.Printf("iap google external %s: id=%s err=%v", what, p.id, err)
		if p.attempts+1 == iapGoogleExternalAlertTry {
			s.alert(fmt.Sprintf("google external %s still unknown after %d tries: id=%s %v", what, iapGoogleExternalAlertTry, p.id, err))
		}
		_, err = s.DB.Exec(ctx, `UPDATE `+table+` SET last_error=$2 WHERE `+key+`=$1`, p.id, iapTrim(err.Error(), 500))
		return false, err
	}
}

func (s *Kit) iapGoogleSendTxns(ctx context.Context, over func(context.Context) bool) (int, error) {
	todo, err := s.iapGoogleDue(ctx, `SELECT external_transaction_id, body, attempts, 0, 0, false, '' FROM iap_google_external_txns t
		WHERE state='pending' AND next_try_at <= now()
		AND (initial_id IS NULL OR EXISTS (SELECT 1 FROM iap_google_external_txns f WHERE f.external_transaction_id=t.initial_id AND f.state='reported'))
		ORDER BY created_at LIMIT $1`)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range todo {
		if over(ctx) {
			break
		}
		var t iap.GoogleExternalTransaction
		if err = json.Unmarshal(p.body, &t); err != nil {
			return n, err
		}
		ok, err := s.iapGoogleClaim(ctx, "iap_google_external_txns", "external_transaction_id", p)
		if err != nil {
			return n, err
		}
		if !ok {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		err = iap.ErrGoogleExternalNotFound
		if p.attempts > 0 {
			_, err = s.GoogleExternal.Get(callCtx, p.id) // 앞선 시도가 닿았는지
		}
		if errors.Is(err, iap.ErrGoogleExternalNotFound) {
			err = s.GoogleExternal.Create(callCtx, t)
			var pe *iap.PaymentError
			if errors.Is(err, iap.ErrGoogleExternalExists) || errors.As(err, &pe) {
				if _, gerr := s.GoogleExternal.Get(callCtx, p.id); gerr == nil {
					err = nil
				} else if !errors.Is(gerr, iap.ErrGoogleExternalNotFound) {
					err = gerr
				}
			}
		}
		cancel()
		done, err := s.iapGoogleSettle(ctx, "iap_google_external_txns", "external_transaction_id", "transaction", p, err)
		if err != nil {
			return n, err
		}
		if done {
			n++
		}
	}
	return n, nil
}

func (s *Kit) iapGoogleSendRefunds(ctx context.Context, over func(context.Context) bool) (int, error) {
	// 거래가 보고됐고, 같은 거래의 앞선 환불이 다 보고된 것만 보낸다
	todo, err := s.iapGoogleDue(ctx, `SELECT r.refund_id, r.body, r.attempts, r.pre_tax_micros,
			t.pre_tax_micros - (SELECT coalesce(sum(r2.pre_tax_micros),0) FROM iap_google_external_refunds r2
				WHERE r2.external_transaction_id=r.external_transaction_id AND (r2.created_at, r2.refund_id) <= (r.created_at, r.refund_id)),
			r.full_refund, r.external_transaction_id
		FROM iap_google_external_refunds r JOIN iap_google_external_txns t ON t.external_transaction_id=r.external_transaction_id
		WHERE r.state='pending' AND r.next_try_at <= now() AND t.state='reported'
		AND NOT EXISTS (SELECT 1 FROM iap_google_external_refunds r2 WHERE r2.external_transaction_id=r.external_transaction_id
			AND (r2.created_at, r2.refund_id) < (r.created_at, r.refund_id) AND r2.state <> 'reported')
		ORDER BY r.created_at LIMIT $1`)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range todo {
		if over(ctx) {
			break
		}
		var g iap.GoogleExternalRefund
		if err = json.Unmarshal(p.body, &g); err != nil {
			return n, err
		}
		ok, err := s.iapGoogleClaim(ctx, "iap_google_external_refunds", "refund_id", p)
		if err != nil {
			return n, err
		}
		if !ok {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		// 환불은 ID로 조회할 수 없어 거래의 남은 금액으로 닿았는지 본다(같은 거래의 환불은 하나씩 보내므로 셀 수 있다)
		applied := func() (bool, error) {
			st, err := s.GoogleExternal.Get(callCtx, p.txn)
			if err != nil {
				return false, err
			}
			if p.full {
				return st.Canceled, nil
			}
			return st.CurrentPreTaxMicros <= p.txnLeft, nil
		}
		err = nil
		done := false
		if p.attempts > 0 {
			done, err = applied()
		}
		if err == nil && !done {
			err = s.GoogleExternal.Refund(callCtx, g)
			var pe *iap.PaymentError
			if errors.As(err, &pe) {
				// 같은 refundId를 다시 보내면 실패한다. 앞선 시도가 닿은 것인지 확인한다
				if ok, gerr := applied(); gerr != nil {
					err = gerr
				} else if ok {
					err = nil
				}
			}
		}
		cancel()
		reported, err := s.iapGoogleSettle(ctx, "iap_google_external_refunds", "refund_id", "refund", p, err)
		if err != nil {
			return n, err
		}
		if reported {
			n++
		}
	}
	return n, nil
}

func (s *Kit) iapGoogleDue(ctx context.Context, q string) ([]iapGooglePending, error) {
	rows, err := s.DB.Query(ctx, q, iapGoogleExternalBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []iapGooglePending
	for rows.Next() {
		var p iapGooglePending
		if err = rows.Scan(&p.id, &p.body, &p.attempts, &p.preTax, &p.txnLeft, &p.full, &p.txn); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// iapAdminGoogleReports는 구글에 보낸(보낼) 거래 · 환불 목록이다(운영자). ?state=pending|reported|rejected, 최근 것부터 100건
func (s *Kit) iapAdminGoogleReports(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	rows, err := s.DB.Query(r.Context(), `SELECT * FROM (
			SELECT 'transaction' AS kind, external_transaction_id AS id, external_transaction_id AS txn, state, attempts, coalesce(last_error,'') AS last_error,
				created_at, reported_at FROM iap_google_external_txns
			UNION ALL
			SELECT 'refund', refund_id, external_transaction_id, state, attempts, coalesce(last_error,''), created_at, reported_at FROM iap_google_external_refunds
		) x WHERE $1='' OR state=$1 ORDER BY created_at DESC LIMIT 100`, r.URL.Query().Get("state"))
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var kind, id, txn, state, lastErr string
		var attempts int
		var created time.Time
		var reported *time.Time
		if err = rows.Scan(&kind, &id, &txn, &state, &attempts, &lastErr, &created, &reported); err != nil {
			return err
		}
		out = append(out, map[string]any{"kind": kind, "id": id, "externalTransactionId": txn, "state": state, "attempts": attempts,
			"lastError": lastErr, "createdAt": created, "reportedAt": reported})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"reports": out})
	return nil
}

// iapAdminGoogleRequeue는 구글이 받지 않은 거래 · 환불을 다시 보낸다(운영자). rebuild면 지워서 지금의 ExternalTax로 다시 만든다
// (갱신 거래나 환불이 가리키는 거래는 다시 만들 수 없다)
func (s *Kit) iapAdminGoogleRequeue(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	var body struct {
		Rebuild bool `json:"rebuild"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	id := r.PathValue("id")
	ctx := r.Context()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	table, key := "iap_google_external_txns", "external_transaction_id"
	var state string
	err = tx.QueryRow(ctx, `SELECT state FROM iap_google_external_txns WHERE external_transaction_id=$1 FOR UPDATE`, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		table, key = "iap_google_external_refunds", "refund_id"
		err = tx.QueryRow(ctx, `SELECT state FROM iap_google_external_refunds WHERE refund_id=$1 FOR UPDATE`, id).Scan(&state)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound
	} else if err != nil {
		return err
	}
	if state != "rejected" {
		return apiError{409, "iap_external_not_rejected", "구글이 받지 않은 것만 다시 보낼 수 있어요"}
	}
	if body.Rebuild {
		if table == "iap_google_external_txns" {
			var used bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM iap_google_external_txns WHERE initial_id=$1)
				OR EXISTS (SELECT 1 FROM iap_google_external_refunds WHERE external_transaction_id=$1)`, id).Scan(&used); err != nil {
				return err
			}
			if used {
				return apiError{409, "iap_external_line_referenced", "갱신 거래나 환불이 가리키는 거래는 다시 만들 수 없어요"}
			}
		}
		_, err = tx.Exec(ctx, `DELETE FROM `+table+` WHERE `+key+`=$1`, id)
	} else {
		_, err = tx.Exec(ctx, `UPDATE `+table+` SET state='pending', next_try_at=now(), last_error=NULL WHERE `+key+`=$1`, id)
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "rebuilt": body.Rebuild})
	return nil
}
