package iapkit

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// 계정별 원장과 총계정원장(읽기만). 운영자 토큰이 없으면 없는 경로다(adminOK).
//   - GET /admin/iap/ledger/accounts/{account}?period=YYYY-MM&currency=XXX[&limit=&after=]  계정별 원장
//   - GET /admin/iap/ledger/general?year=YYYY&currency=XXX                                  총계정원장(계정 × 달)
//
// 잔액은 시산표(period.go)와 같이 늘 차변 − 대변이다(계정 성격과 상관없이. 부채·수익 계정은 보통 음수다). normal은 보여 주기만 한다(iapLedgerNormal).
// 달은 분개의 적힌 달(iap_journal.period)이다. 시간대로 다시 끊지 않는다.
// 분개 목록과 같이 거래 ID, 구매 토큰, 분개의 멱등 키는 내보내지 않고 거래는 원장 줄 번호(purchaseId)로 가리킨다.

// iapAccountLine은 계정별 원장의 한 줄(분개 줄 하나)이다.
type iapAccountLine struct {
	JournalID    int64     `json:"journalId"`
	LineID       int64     `json:"lineId"`
	OccurredAt   time.Time `json:"occurredAt"`
	PostedAt     time.Time `json:"postedAt"`
	Kind         string    `json:"kind"`
	OriginPeriod *string   `json:"originPeriod"`
	Memo         *string   `json:"memo"`
	Route        *string   `json:"route"`
	ProductID    *string   `json:"productId"`
	PurchaseID   *int64    `json:"purchaseId"`
	Basis        string    `json:"basis"`
	ReversesID   *int64    `json:"reversesId"`
	Counter      []string  `json:"counter"` // 같은 분개에서 반대쪽(이 줄이 차변이면 대변)에 선 계정들, 입력 순서
	Debit        int64     `json:"debitMilli"`
	Credit       int64     `json:"creditMilli"`
	Balance      int64     `json:"balanceMilli"` // 이 줄까지의 잔액(시작 잔액부터 차변 − 대변을 더해 온 값)
}

// iapAccountLedger는 한 계정, 한 달, 한 통화의 원장이다.
type iapAccountLedger struct {
	Account  string           `json:"account"`
	Period   string           `json:"period"`
	Currency string           `json:"currency"`
	Normal   string           `json:"normal"`
	Opening  int64            `json:"openingMilli"` // 그 달보다 앞선 모든 달의 차변 − 대변
	Debit    int64            `json:"debitMilli"`   // 그 달의 차변 합(쪽과 상관없이 달 전체)
	Credit   int64            `json:"creditMilli"`  // 그 달의 대변 합
	Closing  int64            `json:"closingMilli"` // Opening + Debit − Credit. 시산표의 같은 (통화, 계정) 끝 잔액과 같다
	Lines    []iapAccountLine `json:"lines"`
	Next     *int64           `json:"next"` // 다음 쪽이 있으면 이 쪽 마지막 줄의 번호. after로 다시 준다
}

// iapAccountLedgerOf는 계정별 원장을 만든다. 줄은 분개 번호, 줄 번호 순이다.
// after(줄 번호)를 주면 그 줄 뒤부터 준다. 그 줄의 (분개 번호, 줄 번호) 뒤라는 뜻이다(줄 번호만으로는 분개 순서와 어긋날 수 있다:
// 두 분개가 같이 적히면 번호가 큰 분개의 줄이 먼저 들어갈 수 있다). 커서 앞까지의 합을 SQL로 다시 구해 잔액을 잇는다.
// limit이 0 이하면 모든 줄을 준다(내보내기). 같은 스냅샷에서 읽도록 부르는 쪽이 REPEATABLE READ 트랜잭션을 준다.
func iapAccountLedgerOf(ctx context.Context, q dbtx, account string, p time.Time, cur string, after int64, limit int) (iapAccountLedger, error) {
	out := iapAccountLedger{Account: account, Period: p.Format("2006-01"), Currency: cur, Normal: iapLedgerNormal[account], Lines: []iapAccountLine{}}
	var afterJournal int64
	if after > 0 {
		err := q.QueryRow(ctx, `SELECT journal_id FROM iap_journal_lines WHERE id = $1`, after).Scan(&afterJournal)
		if errors.Is(err, pgx.ErrNoRows) {
			return out, bad
		}
		if err != nil {
			return out, err
		}
	}
	var beforeCursor int64
	err := q.QueryRow(ctx, `SELECT
			coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE j.period < $1), 0)::bigint,
			coalesce(sum(l.debit_milli) FILTER (WHERE j.period = $1), 0)::bigint,
			coalesce(sum(l.credit_milli) FILTER (WHERE j.period = $1), 0)::bigint,
			coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE j.period = $1 AND (l.journal_id, l.id) <= ($4::bigint, $5::bigint)), 0)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
		WHERE j.period <= $1 AND j.currency = $2 AND l.account = $3`, p, cur, account, afterJournal, after).
		Scan(&out.Opening, &out.Debit, &out.Credit, &beforeCursor)
	if err != nil {
		return out, err
	}
	out.Closing = out.Opening + out.Debit - out.Credit
	var lim any // NULL이면 LIMIT이 없다
	if limit > 0 {
		lim = limit + 1
	}
	rows, err := q.Query(ctx, `SELECT pg.journal_id, pg.line_id, j.occurred_at, j.posted_at, j.kind, to_char(j.origin_period, 'YYYY-MM'), j.memo, j.route,
			j.product_id, `+iapJournalPurchaseID+`, j.basis, j.reverses_id,
			ARRAY(SELECT o.account FROM iap_journal_lines o WHERE o.journal_id = pg.journal_id AND (o.debit_milli > 0) = (pg.credit_milli > 0)
				GROUP BY o.account ORDER BY min(o.id)),
			pg.debit_milli, pg.credit_milli
		FROM (SELECT l.journal_id, l.id AS line_id, l.debit_milli, l.credit_milli
			FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
			WHERE j.period = $1 AND j.currency = $2 AND l.account = $3 AND (l.journal_id, l.id) > ($4::bigint, $5::bigint)
			ORDER BY l.journal_id, l.id LIMIT $6::bigint) pg
		JOIN iap_journal j ON j.id = pg.journal_id
		ORDER BY pg.journal_id, pg.line_id`, p, cur, account, afterJournal, after, lim)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	bal := out.Opening + beforeCursor
	for rows.Next() {
		var l iapAccountLine
		if err = rows.Scan(&l.JournalID, &l.LineID, &l.OccurredAt, &l.PostedAt, &l.Kind, &l.OriginPeriod, &l.Memo, &l.Route, &l.ProductID,
			&l.PurchaseID, &l.Basis, &l.ReversesID, &l.Counter, &l.Debit, &l.Credit); err != nil {
			return out, err
		}
		if l.Counter == nil {
			l.Counter = []string{}
		}
		bal += l.Debit - l.Credit
		l.Balance = bal
		out.Lines = append(out.Lines, l)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if limit > 0 && len(out.Lines) > limit {
		out.Lines = out.Lines[:limit]
		next := out.Lines[limit-1].LineID
		out.Next = &next
	}
	return out, nil
}

// iapReadOnly는 fn을 읽기 전용 REPEATABLE READ 트랜잭션에서 돌린다(합계와 줄이 같은 스냅샷을 보게).
func (s *Kit) iapReadOnly(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// iapAccountParams는 계정, 달, 통화를 읽는다. 셋 다 필수다.
func iapAccountParams(account, period, cur string) (time.Time, bool) {
	p, ok := iapParsePeriod(period)
	return p, ok && iapLedgerAccounts[account] && iapCurrencyCode.MatchString(cur)
}

// iapAdminAccountLedger는 계정별 원장이다. GET /admin/iap/ledger/accounts/{account}?period=YYYY-MM&currency=XXX[&limit=&after=]
//
//	account는 iapLedgerAccounts 가운데 하나, period와 currency는 필수. limit 1~500(기본 200), after는 앞 쪽의 next(줄 번호)
//	응답: {account, period, currency, normal, openingMilli, debitMilli, creditMilli, closingMilli,
//	  lines[{journalId, lineId, occurredAt, postedAt, kind, originPeriod, memo, route, productId, purchaseId, basis, reversesId, counter, debitMilli, creditMilli, balanceMilli}], next}
//	debitMilli, creditMilli, closingMilli는 쪽과 상관없이 달 전체 값이다. 마지막 쪽의 마지막 줄의 balanceMilli = closingMilli
func (s *Kit) iapAdminAccountLedger(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	account := r.PathValue("account")
	p, ok := iapAccountParams(account, q.Get("period"), q.Get("currency"))
	if !ok {
		return bad
	}
	limit := 200
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			return bad
		}
		limit = n
	}
	var after int64
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return bad
		}
		after = n
	}
	var out iapAccountLedger
	err := s.iapReadOnly(r.Context(), func(tx pgx.Tx) error {
		var err error
		out, err = iapAccountLedgerOf(r.Context(), tx, account, p, q.Get("currency"), after, limit)
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, out)
	return nil
}

// iapGLMonth는 총계정원장의 한 칸(계정 × 달)이다.
type iapGLMonth struct {
	Period  string `json:"period"`
	Debit   int64  `json:"debitMilli"`
	Credit  int64  `json:"creditMilli"`
	Closing int64  `json:"closingMilli"`
	Closed  bool   `json:"closed"`
}

type iapGLAccount struct {
	Account string       `json:"account"`
	Normal  string       `json:"normal"`
	Opening int64        `json:"openingMilli"` // 그 해 1월 앞까지의 차변 − 대변
	Months  []iapGLMonth `json:"months"`       // 1월~12월. 분개가 없는 달도 0으로 든다
}

type iapGeneralLedger struct {
	Year     string         `json:"year"`
	Currency string         `json:"currency"`
	Accounts []iapGLAccount `json:"accounts"` // 그 해 끝까지 그 통화의 줄이 하나라도 있는 계정만, 이름순(시산표와 같다)
}

// iapGeneralLedgerOf는 한 해, 한 통화의 총계정원장을 만든다.
// closed는 달 줄(iap_periods)이 닫혀 있는지다. 달 줄이 없는 빈 달은 그 뒤의 달이 닫혀 있으면 닫힌 것으로 본다(journal.go iapOpenPeriod와 같은 규칙).
func iapGeneralLedgerOf(ctx context.Context, q dbtx, year int, cur string) (iapGeneralLedger, error) {
	out := iapGeneralLedger{Year: strconv.Itoa(year), Currency: cur, Accounts: []iapGLAccount{}}
	start := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(1, 0, 0)
	// 달의 닫힘
	state := map[string]string{}
	var lastClosed *time.Time
	if err := q.QueryRow(ctx, `SELECT max(period) FROM iap_periods WHERE state = 'closed'`).Scan(&lastClosed); err != nil {
		return out, err
	}
	rows, err := q.Query(ctx, `SELECT to_char(period, 'YYYY-MM'), state FROM iap_periods WHERE period >= $1 AND period < $2`, start, end)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var p, st string
		if err = rows.Scan(&p, &st); err != nil {
			rows.Close()
			return out, err
		}
		state[p] = st
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return out, err
	}
	closed := make([]bool, 12)
	for i := range closed {
		m := start.AddDate(0, i, 0)
		if st, ok := state[m.Format("2006-01")]; ok {
			closed[i] = st == "closed"
		} else {
			closed[i] = lastClosed != nil && m.Before(*lastClosed)
		}
	}
	// 계정 × 달(0은 그 해 앞의 모든 달)
	rows, err = q.Query(ctx, `SELECT l.account, CASE WHEN j.period < $1 THEN 0 ELSE extract(month FROM j.period)::int END AS m,
			sum(l.debit_milli)::bigint, sum(l.credit_milli)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
		WHERE j.period < $2 AND j.currency = $3 GROUP BY 1, 2 ORDER BY 1, 2`, start, end, cur)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var acc *iapGLAccount
	for rows.Next() {
		var account string
		var m int
		var d, c int64
		if err = rows.Scan(&account, &m, &d, &c); err != nil {
			return out, err
		}
		if acc == nil || acc.Account != account {
			out.Accounts = append(out.Accounts, iapGLAccount{Account: account, Normal: iapLedgerNormal[account], Months: make([]iapGLMonth, 12)})
			acc = &out.Accounts[len(out.Accounts)-1]
		}
		if m == 0 {
			acc.Opening = d - c
			continue
		}
		acc.Months[m-1].Debit, acc.Months[m-1].Credit = d, c
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	for i := range out.Accounts {
		a := &out.Accounts[i]
		bal := a.Opening
		for k := range a.Months {
			mo := &a.Months[k]
			mo.Period = start.AddDate(0, k, 0).Format("2006-01")
			bal += mo.Debit - mo.Credit
			mo.Closing = bal
			mo.Closed = closed[k]
		}
	}
	return out, nil
}

// iapAdminGeneralLedger는 총계정원장이다. GET /admin/iap/ledger/general?year=YYYY&currency=XXX
//
//	응답: {year, currency, accounts[{account, normal, openingMilli, months[{period, debitMilli, creditMilli, closingMilli, closed}](12개)}]}
//	달마다의 closingMilli는 그 달 시산표의 끝 잔액, 같은 달의 계정별 원장 closingMilli와 같다
func (s *Kit) iapAdminGeneralLedger(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	y := q.Get("year")
	year, err := strconv.Atoi(y)
	if len(y) != 4 || err != nil || year < 1970 || !iapCurrencyCode.MatchString(q.Get("currency")) {
		return bad
	}
	var out iapGeneralLedger
	err = s.iapReadOnly(r.Context(), func(tx pgx.Tx) error {
		var err error
		out, err = iapGeneralLedgerOf(r.Context(), tx, year, q.Get("currency"))
		return err
	})
	if err != nil {
		return err
	}
	writeJSON(w, 200, out)
	return nil
}
