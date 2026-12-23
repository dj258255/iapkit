package iapkit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dj258255/iapkit/iap"
	"github.com/jackc/pgx/v5"
)

// 운영자 화면의 스토어 밖 결제(spec.md 16.7).
//   - GET  /admin/iap/web/payments            결제 시도 목록(?user&state&route&order&before, 최근 것부터 100건)
//   - GET  /admin/iap/web/payments/{id}       한 건과 취소 기록
//   - POST /admin/iap/web/payments/{id}/cancel {amount?, reason}  취소·부분 취소. amount는 최소 단위 정수, 없으면 남은 전액
//
// 취소 멱등 키는 "cancel:<결제 id>:<지금까지 취소한 금액>:<이번 금액>"이다. 같은 단추를 두 번 눌러도(앞 요청의 결과를 몰라도) 같은 키라
// 공급자가 한 번만 취소한다. 앞 취소가 반영된 뒤의 새 부분 취소는 취소한 금액이 달라 새 키가 된다

const iapAdminPayListMax = 100

var (
	iapWebNotCancelable = apiError{409, "iap_not_cancelable", "취소할 수 있는 결제가 아니에요"}
	iapWebOverBalance   = apiError{400, "iap_cancel_over_balance", "남은 금액보다 많이 취소할 수 없어요"}
)

const iapAdminPayCols = `p.id, p.route, p.order_id, p.user_id::text AS user_id, p.product_id, p.target, p.units, p.env, p.amount, p.currency,
	p.state, p.provider_state, p.provider_key, p.canceled_amount, p.purchase_id, p.expires_at, p.deposit_due, p.created_at, p.updated_at`

func (s *Kit) routeWebPayAdmin(m *http.ServeMux) {
	m.HandleFunc("GET /admin/iap/web/payments", s.wrap(s.needs(ModuleWebPayments, s.iapAdminWebPayments)))
	m.HandleFunc("GET /admin/iap/web/payments/{id}", s.wrap(s.needs(ModuleWebPayments, s.iapAdminWebPayment)))
	m.HandleFunc("POST /admin/iap/web/payments/{id}/cancel", s.wrap(s.needs(ModuleWebPayments, s.iapAdminWebCancel)))
}

func (s *Kit) iapAdminWebPayments(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	where, args := []string{"true"}, []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, fmt.Sprintf(cond, len(args)))
	}
	if v := q.Get("user"); v != "" {
		cfg, err := s.usersConfig()
		if err != nil {
			return err
		}
		user, ok := cfg.parseUser(v)
		if !ok {
			return bad
		}
		add("p.user_id=$%d", user)
	}
	for _, f := range []struct{ param, col string }{{"state", "p.state"}, {"route", "p.route"}, {"order", "p.order_id"}} {
		if v := q.Get(f.param); v != "" {
			if len(v) > 64 {
				return bad
			}
			add(f.col+"=$%d", v)
		}
	}
	if v := q.Get("before"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return bad
		}
		add("p.id<$%d", id)
	}
	rows, err := iapAdminRows(r.Context(), s.DB, `SELECT `+iapAdminPayCols+` FROM iap_payments p WHERE `+strings.Join(where, " AND ")+`
		ORDER BY p.id DESC LIMIT `+strconv.Itoa(iapAdminPayListMax), args...)
	if err != nil {
		return err
	}
	out := map[string]any{"payments": rows, "next": nil}
	if len(rows) == iapAdminPayListMax {
		out["next"] = rows[len(rows)-1]["id"]
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Kit) iapAdminWebPayment(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return bad
	}
	out, err := s.iapAdminWebPaymentView(r.Context(), id)
	if err != nil {
		return err
	}
	writeJSON(w, 200, out)
	return nil
}

// iapAdminWebPaymentView는 결제 한 건과 취소 기록이다. 없으면 404
func (s *Kit) iapAdminWebPaymentView(ctx context.Context, id int64) (map[string]any, error) {
	rows, err := iapAdminRows(ctx, s.DB, `SELECT `+iapAdminPayCols+` FROM iap_payments p WHERE p.id=$1`, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, notFound
	}
	cancels, err := iapAdminRows(ctx, s.DB, `SELECT id, provider_cancel_key, amount, reason, requested_by, canceled_at
		FROM iap_payment_cancels WHERE payment_id=$1 ORDER BY canceled_at, id`, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"payment": rows[0], "cancels": cancels}, nil
}

func (s *Kit) iapAdminWebCancel(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return bad
	}
	var body struct {
		Amount *int64 `json:"amount"`
		Reason string `json:"reason"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" || utf8.RuneCountInString(reason) > iapGrantReasonMax || !utf8.ValidString(reason) || (body.Amount != nil && *body.Amount <= 0) {
		return bad
	}
	who := "admin"
	if name, named := s.adminName(r); named {
		who += ":" + name
	}
	ctx := r.Context()
	row, err := iapScanPay(s.DB.QueryRow(ctx, `SELECT `+iapPayCols+` FROM iap_payments WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound
	} else if err != nil {
		return err
	}
	prov := s.Payments[row.Route]
	if prov == nil || row.ProviderKey == "" || (row.State != "paid" && row.State != "partial_canceled") {
		return iapWebNotCancelable
	}
	var canceled int64
	if err = s.DB.QueryRow(ctx, `SELECT canceled_amount FROM iap_payments WHERE id=$1`, id).Scan(&canceled); err != nil {
		return err
	}
	balance := row.Amount - canceled
	amount := balance
	if body.Amount != nil {
		amount = *body.Amount
	}
	if amount > balance || balance <= 0 {
		return iapWebOverBalance
	}
	base, err := s.iapCancelBase(ctx, row)
	if err != nil {
		return err
	}
	req := iap.CancelRequest{ProviderKey: row.ProviderKey, Currency: row.Currency, Reason: reason, Payment: base,
		IdempotencyKey: fmt.Sprintf("cancel:%d:%d:%d", row.ID, canceled, amount)}
	if amount < balance {
		req.Amount = amount // 남은 전액이면 0(전액 취소)으로 보낸다: 공급자가 부분 취소를 받지 않는 수단에서도 된다
	}
	before, err := s.iapCancelKeys(ctx, row.ID)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
	p, err := prov.Cancel(callCtx, req)
	cancel()
	switch {
	case errors.Is(err, iap.ErrPaymentUnknown):
		// 다시 눌러도 같은 멱등 키라 두 번 나가지 않는다
		log.Printf("iap admin web cancel unknown: id=%d err=%v", row.ID, err)
		return iapWebProviderDown
	case err != nil:
		var pe *iap.PaymentError
		if errors.As(err, &pe) {
			return apiError{422, "iap_cancel_rejected", "결제사가 취소를 받지 않았어요: " + pe.Code}
		}
		return err
	}
	ctx = context.WithoutCancel(ctx)
	if _, err = s.iapPayApply(ctx, row.ID, p); err != nil {
		return err
	}
	// 이번에 생긴 취소 기록에 운영자와 사유를 적는다(웹훅이 먼저 'provider'로 넣었어도 고친다)
	if _, err = s.DB.Exec(ctx, `UPDATE iap_payment_cancels SET requested_by=$3, reason=$4
		WHERE payment_id=$1 AND NOT (provider_cancel_key = ANY($2))`, row.ID, before, who, reason); err != nil {
		return err
	}
	out, err := s.iapAdminWebPaymentView(ctx, row.ID)
	if err != nil {
		return err
	}
	writeJSON(w, 200, out)
	return nil
}

// iapCancelBase는 취소 요청에 실을 결제의 지금 모습이다(iap.CancelRequest.Payment). 결제 조회가 없는 공급자가 남은 금액을 구하는 데 쓴다
func (s *Kit) iapCancelBase(ctx context.Context, row iapPayRow) (iap.Payment, error) {
	p := iap.Payment{Route: row.Route, ProviderKey: row.ProviderKey, OrderID: row.OrderID, Amount: row.Amount, Currency: row.Currency}
	rows, err := s.DB.Query(ctx, `SELECT provider_cancel_key, amount FROM iap_payment_cancels WHERE payment_id=$1 ORDER BY canceled_at, id`, row.ID)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var c iap.PayCancel
		if err = rows.Scan(&c.Key, &c.Amount); err != nil {
			return p, err
		}
		p.Cancels = append(p.Cancels, c)
	}
	if err = rows.Err(); err != nil {
		return p, err
	}
	// 취소 합계의 기준은 결제 줄이다. 건별 기록이 모자라면(키 없는 취소) 채워, 이미 반영한 취소를 모르는 취소로 보지 않게 한다
	var canceled int64
	if err = s.DB.QueryRow(ctx, `SELECT canceled_amount FROM iap_payments WHERE id=$1`, row.ID).Scan(&canceled); err != nil {
		return p, err
	}
	if left := canceled - p.Canceled(); left > 0 {
		p.Cancels = append(p.Cancels, iap.PayCancel{Amount: left})
	}
	return p, nil
}

func (s *Kit) iapCancelKeys(ctx context.Context, id int64) ([]string, error) {
	keys := []string{}
	rows, err := s.DB.Query(ctx, `SELECT provider_cancel_key FROM iap_payment_cancels WHERE payment_id=$1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err = rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}
