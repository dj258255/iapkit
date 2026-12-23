package iapkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// 정산 보고서 대사(마이그레이션 010, plan.json design.ledger.recon). 운영자가 스토어 정산 보고서를 올리면 원장과 맞춰 본다.
//
// 회계의 기준은 스토어 보고서다. 원장의 가격은 서버가 받은 추정값이다(애플 문서: 서버 API의 price를 매출 인식·대사에 쓰지 말고
// App Store Connect 보고서를 기준으로 하라). 대사는 원장과 장부를 고치지 않는다. 결과를 보여 주고, 사람이 사유를 적어 닫는다.
// 수수료 추정과 보고서 수수료의 차액은 자동으로 적지 않는다. 차액을 계산해 보여 주고(GET confirm), 사람이 눌러야 조정 분개(basis=confirmed)로 적힌다.
//
// 맞추는 법
//   - 구글: 주문 번호로 건마다. 원장의 구독 거래는 transaction_id(갱신마다의 주문 번호 GPA….N), 한 번 사는 상품은 order_id가 주문 번호다.
//     탈퇴 보관 테이블(iap_withdrawn_purchases)의 거래도 본다. Earnings는 주문 하나에 Charge, Google fee, Tax, Charge refund 줄이 여럿이라 주문마다 모은다
//   - 애플: 보고서에 거래 번호가 없어(조사 5절) (상품, 나라, 통화)마다 수량과 금액(Customer Price × Quantity)의 합으로 맞춘다.
//     원장은 보고서 기간(Start Date ~ End Date, 올릴 때 고른 시간대) 안에 산 거래 수 − 환불된 거래 수, 금액도 같은 식이다
//
// 상태(조사 3절의 포트원 분류와 같다)
//   - matched: 맞음
//   - mismatch: 둘 다 있는데 다름. reasons에 무엇이 다른지(amount, currency, refund, product, quantity, partial_refund)
//   - only_store: 보고서에만 있음(원장에 없는 거래, 앱 판매 같은 키트 밖의 상품도 여기에 든다)
//   - only_ledger: 원장에만 있음
//   - pending: 원장에만 있지만 보고서가 아직 그 때까지 다루지 않음(보고서의 마지막 거래보다 뒤이거나 그 달이 아직 안 끝남)
//
// 결과는 (종류, 달)마다 한 묶음이다. 같은 달에 파일이 여럿이면(애플은 지역마다 파일이 따로 온다) 합쳐서 맞춘다.
// 같은 파일(sha256)을 다시 올리면 처음 것을 돌려준다. 같은 달의 새 파일은 앞 파일을 대체한다(구글은 늘, 애플은 나라·통화가 겹칠 때).
// 다시 맞추면 결과 줄이 늘지 않고 고쳐진다(UNIQUE(kind, period, match_key)). 사람이 처리한 표시는 결과가 그대로일 때만 남는다.
//
// 실제 정산 파일로 확인하지 못했다(recon_parse.go 머리말). 구글 Earnings의 Charge 금액이 세금을 뺀 값인지 확인 못 해,
// 원장 가격이 Charge와 같거나 Charge + Tax와 같으면 맞다고 본다(Estimated sales는 Charged Amount나 세금을 뺀 Item Price).

// 대사 경로를 붙인다(purchase.go의 routeIAP가 부른다).
//   - POST /admin/iap/recon/reports                  보고서 올리기(본문은 파일 그대로. ?kind=&period=YYYY-MM&name=[&timezone=])
//   - GET  /admin/iap/recon/reports                  올린 보고서 목록(?kind&period, 쪽 넘김)
//   - GET  /admin/iap/recon/reports/{id}             보고서 하나와 그 달의 대사 결과(?status, 쪽 넘김, 상태별 수)
//   - GET  /admin/iap/recon/reports/{id}/raw         보관한 원문(gzip)
//   - POST /admin/iap/recon/reconcile                다시 맞추기({kind, period}. 원장에 늦게 들어온 거래를 반영)
//   - POST /admin/iap/recon/items/{id}/resolve       결과 한 줄을 처리했다고 남기기({reason} 필수)
//   - GET  /admin/iap/recon/confirm                  수수료 차액(?kind&period)
//   - POST /admin/iap/recon/confirm                  수수료 차액을 조정 분개로 적기({kind, period, currency})
func (s *Kit) routeIAPRecon(m *http.ServeMux) {
	m.HandleFunc("POST /admin/iap/recon/reports", s.wrap(s.needs(ModuleLedger, s.iapAdminReconUpload)))
	m.HandleFunc("GET /admin/iap/recon/reports", s.wrap(s.needs(ModuleLedger, s.iapAdminReconReports)))
	m.HandleFunc("GET /admin/iap/recon/reports/{id}", s.wrap(s.needs(ModuleLedger, s.iapAdminReconReport)))
	m.HandleFunc("GET /admin/iap/recon/reports/{id}/raw", s.wrap(s.needs(ModuleLedger, s.iapAdminReconRaw)))
	m.HandleFunc("POST /admin/iap/recon/reconcile", s.wrap(s.needs(ModuleLedger, s.iapAdminReconcile)))
	m.HandleFunc("POST /admin/iap/recon/items/{id}/resolve", s.wrap(s.needs(ModuleLedger, s.iapAdminReconResolve)))
	m.HandleFunc("GET /admin/iap/recon/confirm", s.wrap(s.needs(ModuleLedger, s.iapAdminReconConfirmView)))
	m.HandleFunc("POST /admin/iap/recon/confirm", s.wrap(s.needs(ModuleLedger, s.iapAdminReconConfirm)))
	s.routeReconPG(m)
}

// 보관하는 원문(gzip)의 상한. 마이그레이션 010의 CHECK와 같다
const iapReconMaxRaw = 32 << 20

var (
	errReconUnresolved = apiError{409, "recon_unresolved", "처리하지 않은 대사 결과가 있어요. 먼저 사유를 적어 닫아 주세요"}
	errReconNoFee      = apiError{400, "recon_no_fee", "수수료가 없는 보고서예요(구글 Earnings와 애플 재무 보고서만)"}
	errReconPeriod     = apiError{400, "recon_period_mismatch", "파일 이름의 달과 고른 달이 달라요"}
)

// iapReconLock은 한 (종류, 달)의 대사를 차례로 세운다(올리기와 다시 맞추기가 겹쳐도 한쪽씩).
func iapReconLock(ctx context.Context, tx pgx.Tx, kind string, p time.Time) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('iapkit.recon:' || $1 || ':' || $2, 0))", kind, p.Format("2006-01"))
	return err
}

func iapReconKindOK(kind string) bool {
	for _, k := range iapReconKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// reconFileName은 파일 이름에서 경로를 떼고 보이는 글자만 200자까지 남긴다.
func reconFileName(v string) string {
	v = path.Base(strings.ReplaceAll(v, "\\", "/"))
	var b strings.Builder
	for _, c := range v {
		if b.Len() >= 200 {
			break
		}
		if unicode.IsPrint(c) {
			b.WriteRune(c)
		}
	}
	if s := b.String(); s != "." && s != "/" {
		return s
	}
	return ""
}

var reconNamePeriod = regexp.MustCompile(`(?i)(?:earnings|salesreport)_(\d{4})(\d{2})`)

// iapAdminReconUpload는 정산 보고서를 올린다. POST /admin/iap/recon/reports?kind=&period=YYYY-MM&name=파일이름[&timezone=IANA]
//
//	본문: 파일 바이트 그대로(구글 zip 또는 csv, 애플 gz 또는 txt). 32 MiB까지(넘으면 413 recon_too_large)
//	timezone: 날짜만 있는 칸을 읽는 시간대. 없으면 구글 Earnings와 애플은 America/Los_Angeles, 구글 Estimated sales는 UTC
//	응답: 201 {"report", "counts", "superseded": [앞 보고서 번호]} 또는 같은 파일이면 200 {"report", "counts", "duplicate": true}
//	오류: 400 recon_bad_file(무엇이 문제인지 문구에), 400 recon_missing_columns(없는 칸 이름), 400 recon_period_mismatch, 413 recon_too_large
func (s *Kit) iapAdminReconUpload(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	kind := q.Get("kind")
	p, ok := iapParsePeriod(q.Get("period"))
	name := reconFileName(q.Get("name"))
	if !iapReconKindOK(kind) || !ok || name == "" {
		return bad
	}
	tz := q.Get("timezone")
	if tz == "" {
		tz = reconDefaultTZ(kind)
	}
	loc, err := time.LoadLocation(tz)
	if err != nil || len(tz) > 64 {
		return bad
	}
	if m := reconNamePeriod.FindStringSubmatch(name); m != nil && reconIsGoogle(kind) && m[1]+"-"+m[2] != p.Format("2006-01") {
		return errReconPeriod
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, iapReconMaxBody))
	if err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			return errReconTooLarge
		}
		return bad
	}
	if len(data) == 0 {
		return errReconFile("빈 파일이에요")
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	ctx := r.Context()
	if id, found, err := s.iapReconByHash(ctx, hash); err != nil {
		return err
	} else if found {
		return s.iapReconWriteReport(w, ctx, 200, id, map[string]any{"duplicate": true})
	}
	parsed, err := iapParseReport(kind, data, loc)
	if err != nil {
		return err
	}
	if len(parsed.Raw) > iapReconMaxRaw {
		return errReconTooLarge
	}
	start, end := reconRange(kind, parsed.Lines, loc)
	actor, _ := s.adminName(r)
	tx, err := s.DB.Begin(ctx) // 파일이 크면 오래 걸려 결제 트랜잭션의 짧은 제한(iapBegin)을 쓰지 않는다
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = iapReconLock(ctx, tx, kind, p); err != nil {
		return err
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO iap_recon_reports (kind, period, file_name, sha256, size_bytes, raw, raw_note, timezone, line_count, skipped,
			range_start, range_end, uploaded_by)
		VALUES ($1, $2, $3, $4, $5, $6, nullif($7, ''), $8, $9, $10, $11, $12, $13) ON CONFLICT (sha256) DO NOTHING RETURNING id`,
		kind, p, name, hash, len(data), parsed.Raw, reconRawNote(parsed.Removed), tz, len(parsed.Lines), parsed.Skipped, start, end, actor).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// 같은 파일이 막 들어왔다(동시에 두 번 올림)
		_ = tx.Rollback(ctx)
		id, _, err = s.iapReconByHash(ctx, hash)
		if err != nil {
			return err
		}
		return s.iapReconWriteReport(w, ctx, 200, id, map[string]any{"duplicate": true})
	}
	if err != nil {
		return err
	}
	if err = reconCopyLines(ctx, tx, id, parsed.Lines); err != nil {
		return err
	}
	superseded, err := reconSupersede(ctx, tx, kind, p, id)
	if err != nil {
		return err
	}
	if _, err = s.iapReconcile(ctx, tx, kind, p); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	log.Printf("iap recon report uploaded: id=%d kind=%s period=%s lines=%d skipped=%d superseded=%v actor=%s",
		id, kind, p.Format("2006-01"), len(parsed.Lines), parsed.Skipped, superseded, actor)
	return s.iapReconWriteReport(w, ctx, 201, id, map[string]any{"superseded": superseded})
}

func reconRawNote(removed []string) string {
	if len(removed) == 0 {
		return ""
	}
	return "removed columns: " + strings.Join(removed, ", ")
}

// reconRange는 보고서가 다루는 때 [start, end)다. 구글은 줄의 가장 이른·늦은 시각(+1초), 애플은 Start Date 0시 ~ End Date 다음 날 0시(loc).
func reconRange(kind string, lines []iapReconLine, loc *time.Location) (any, any) {
	var start, end time.Time
	for _, l := range lines {
		a, b := l.OccurredAt, l.OccurredAt.Add(time.Second)
		if !reconIsGoogle(kind) {
			a = time.Date(l.StartDate.Year(), l.StartDate.Month(), l.StartDate.Day(), 0, 0, 0, 0, loc)
			b = time.Date(l.EndDate.Year(), l.EndDate.Month(), l.EndDate.Day()+1, 0, 0, 0, 0, loc)
		}
		if start.IsZero() || a.Before(start) {
			start = a
		}
		if b.After(end) {
			end = b
		}
	}
	if start.IsZero() {
		return nil, nil
	}
	return start, end
}

func reconNullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func reconNullStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// reconCopyLines는 파싱한 줄을 한 번에 넣는다(COPY).
func reconCopyLines(ctx context.Context, tx pgx.Tx, report int64, lines []iapReconLine) error {
	rows := make([][]any, len(lines))
	for i, l := range lines {
		var qty, tax, merch any
		if l.Quantity != 0 || !l.StartDate.IsZero() {
			qty = l.Quantity
		}
		if l.Tax != 0 {
			tax = l.Tax
		}
		if l.MerchantCur != "" {
			merch = l.MerchantAmount
		}
		var start, end any
		if !l.StartDate.IsZero() {
			start, end = l.StartDate, l.EndDate
		}
		rows[i] = []any{report, l.LineNo, reconNullStr(l.OrderID), reconNullStr(l.TxnType), reconNullStr(l.RefundType), reconNullTime(l.OccurredAt),
			start, end, reconNullStr(l.ProductID), reconNullStr(l.Country), reconNullStr(l.Currency), l.Amount, qty, tax, reconNullStr(l.MerchantCur), merch}
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"iap_recon_lines"}, []string{"report_id", "line_no", "order_id", "txn_type", "refund_type", "occurred_at",
		"start_date", "end_date", "product_id", "country", "currency", "amount_milli", "quantity", "tax_milli", "merchant_currency", "merchant_amount_milli"},
		pgx.CopyFromRows(rows))
	return err
}

// reconSupersede는 같은 (종류, 달)의 앞 보고서 가운데 새 보고서가 대체하는 것에 superseded_by를 적는다.
// 구글은 달마다 파일이 하나라 앞 보고서를 모두 대체한다. 애플은 지역마다 파일이 따로라 나라·통화가 겹치는 앞 보고서만 대체한다
// (전 지역 한 파일을 올리면 지역 파일을 모두 대체하고, 지역 파일을 다시 올리면 그 지역만 바뀐다).
func reconSupersede(ctx context.Context, tx pgx.Tx, kind string, p time.Time, id int64) ([]int64, error) {
	cond := `TRUE`
	if !reconIsGoogle(kind) {
		cond = `EXISTS (SELECT 1 FROM iap_recon_lines o JOIN iap_recon_lines n ON n.report_id = $3 AND n.country = o.country AND n.currency = o.currency
			WHERE o.report_id = r.id)`
	}
	rows, err := tx.Query(ctx, `UPDATE iap_recon_reports r SET superseded_by = $3
		WHERE r.kind = $1 AND r.period = $2 AND r.id <> $3 AND r.superseded_by IS NULL AND `+cond+` RETURNING r.id`, kind, p, id)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if out == nil {
		out = []int64{}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, err
}

// iapReconItem은 대사 결과 한 줄이다(iap_recon_items).
type iapReconItem struct {
	Key, Status                  string
	Reasons                      []string
	ReportID                     *int64
	ProductID, Country, Currency string
	StoreQty                     *int32
	StoreAmount                  *int64
	StoreRefunded                *bool
	StoreFee, StoreNet           *int64
	StoreNetCur                  string
	LedgerQty                    *int32
	LedgerAmount                 *int64
	LedgerRefunded               *bool
	PurchaseID                   *int64
	Route, TxnID                 string
}

func ptr[T any](v T) *T { return &v }

func reconFmt[T any](p *T) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprint(*p)
}

// fingerprint는 결과가 바뀌었는지 보는 값이다. 같으면 사람이 처리한 표시가 남는다.
func (it iapReconItem) fingerprint() string {
	return strings.Join([]string{it.Status, strings.Join(it.Reasons, ","), it.Currency, reconFmt(it.StoreQty), reconFmt(it.StoreAmount),
		reconFmt(it.StoreRefunded), reconFmt(it.LedgerQty), reconFmt(it.LedgerAmount), reconFmt(it.LedgerRefunded)}, "|")
}

// reconActive는 (종류, 달)에서 대체되지 않은 보고서들이다.
type reconActive struct {
	ids        []int64
	loc        *time.Location
	start, end time.Time // 보고서들이 다루는 때를 합친 것
}

func reconActiveReports(ctx context.Context, q dbtx, kind string, p time.Time) (reconActive, error) {
	var a reconActive
	rows, err := q.Query(ctx, `SELECT id, timezone, range_start, range_end FROM iap_recon_reports
		WHERE kind = $1 AND period = $2 AND superseded_by IS NULL ORDER BY id`, kind, p)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	tz := ""
	for rows.Next() {
		var id int64
		var zone string
		var s, e *time.Time
		if err = rows.Scan(&id, &zone, &s, &e); err != nil {
			return a, err
		}
		a.ids = append(a.ids, id)
		tz = zone // 늦게 올린 보고서의 시간대
		if s != nil && (a.start.IsZero() || s.Before(a.start)) {
			a.start = *s
		}
		if e != nil && e.After(a.end) {
			a.end = *e
		}
	}
	if err = rows.Err(); err != nil {
		return a, err
	}
	if tz != "" {
		if a.loc, err = time.LoadLocation(tz); err != nil {
			return a, err
		}
	}
	return a, nil
}

func reconLoadLines(ctx context.Context, q dbtx, ids []int64) ([]iapReconLine, []int64, error) {
	rows, err := q.Query(ctx, `SELECT report_id, line_no, coalesce(order_id, ''), coalesce(txn_type, ''), coalesce(refund_type, ''), occurred_at,
			start_date, end_date, coalesce(product_id, ''), coalesce(country, ''), coalesce(currency, ''), coalesce(amount_milli, 0),
			coalesce(quantity, 0), coalesce(tax_milli, 0), coalesce(merchant_currency, ''), coalesce(merchant_amount_milli, 0)
		FROM iap_recon_lines WHERE report_id = ANY($1) ORDER BY report_id, line_no`, ids)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []iapReconLine
	var reports []int64
	for rows.Next() {
		var l iapReconLine
		var rep int64
		var occ, sd, ed *time.Time
		var qty int32
		if err = rows.Scan(&rep, &l.LineNo, &l.OrderID, &l.TxnType, &l.RefundType, &occ, &sd, &ed, &l.ProductID, &l.Country, &l.Currency,
			&l.Amount, &qty, &l.Tax, &l.MerchantCur, &l.MerchantAmount); err != nil {
			return nil, nil, err
		}
		l.Quantity = int(qty)
		if occ != nil {
			l.OccurredAt = *occ
		}
		if sd != nil {
			l.StartDate, l.EndDate = *sd, *ed
		}
		out = append(out, l)
		reports = append(reports, rep)
	}
	return out, reports, rows.Err()
}

// iapReconcile은 (종류, 달)을 다시 맞추고 결과를 저장한다. 부르는 쪽이 연 트랜잭션에서 돈다(iapReconLock을 먼저 잡는다). 상태별 수를 준다.
func (s *Kit) iapReconcile(ctx context.Context, tx pgx.Tx, kind string, p time.Time) (map[string]int, error) {
	act, err := reconActiveReports(ctx, tx, kind, p)
	if err != nil {
		return nil, err
	}
	var items []iapReconItem
	if len(act.ids) > 0 {
		lines, reports, err := reconLoadLines(ctx, tx, act.ids)
		if err != nil {
			return nil, err
		}
		if reconIsGoogle(kind) {
			items, err = s.reconGoogle(ctx, tx, kind, p, act, lines, reports)
		} else {
			items, err = s.reconApple(ctx, tx, act, lines, reports)
		}
		if err != nil {
			return nil, err
		}
	}
	if err = reconSaveItems(ctx, tx, kind, p, items); err != nil {
		return nil, err
	}
	return iapReconCounts(ctx, tx, kind, p)
}

// reconGOrder는 구글 주문 하나에 모은 보고서 값이다.
type reconGOrder struct {
	key, product, country, currency string
	report                          int64
	currencyMixed                   bool
	hasCharge, hasRefund, partial   bool
	charge, refund, tax             int64 // 구매자 통화, 절댓값의 합
	fee                             int64 // 판매자 통화. 수수료는 +, 수수료 환불은 −(부호는 Transaction Type으로 정한다)
	net                             int64 // 판매자 통화. 파일에 적힌 부호 그대로의 합
	netCur                          string
	netMixed, hasFee                bool
}

// reconGLedger는 구글 원장 거래 한 줄이다.
type reconGLedger struct {
	id                                      int64
	kind, txn, order, product, country, cur string
	price                                   *int64
	revoked                                 *time.Time
	purchased                               time.Time
}

func (l reconGLedger) key() string {
	switch {
	case l.kind == "subscription":
		return l.txn
	case l.order != "":
		return l.order
	}
	return "#" + strconv.FormatInt(l.id, 10)
}

func (s *Kit) reconGoogle(ctx context.Context, q dbtx, kind string, p time.Time, act reconActive, lines []iapReconLine, reports []int64) ([]iapReconItem, error) {
	loc := act.loc
	ps := time.Date(p.Year(), p.Month(), 1, 0, 0, 0, 0, loc)
	pe := time.Date(p.Year(), p.Month()+1, 1, 0, 0, 0, 0, loc)
	cover := act.end // 보고서가 다룬 마지막 시각(다음 초)
	now := s.ledgerNow()
	orders := map[string]*reconGOrder{}
	var keys []string
	for i, l := range lines {
		o := orders[l.OrderID]
		if o == nil {
			o = &reconGOrder{key: l.OrderID, report: reports[i], currency: l.Currency, netCur: l.MerchantCur}
			orders[l.OrderID] = o
			keys = append(keys, l.OrderID)
		}
		if o.product == "" {
			o.product = l.ProductID
		}
		if o.country == "" {
			o.country = l.Country
		}
		if l.Currency != o.currency {
			o.currencyMixed = true
		}
		t := strings.ToLower(l.TxnType)
		amt := absMilli(l.Amount)
		if kind == reconGoogleEarnings {
			if l.MerchantCur != o.netCur {
				o.netMixed = true
			}
			o.net += l.MerchantAmount
			switch {
			case strings.Contains(t, "google fee"):
				o.hasFee = true
				if strings.Contains(t, "refund") {
					o.fee -= absMilli(l.MerchantAmount)
				} else {
					o.fee += absMilli(l.MerchantAmount)
				}
			case strings.Contains(t, "tax"):
				if !strings.Contains(t, "refund") {
					o.tax += amt
				}
			case t == "charge refund":
				o.hasRefund, o.refund = true, o.refund+amt
				if strings.EqualFold(l.RefundType, "partial") {
					o.partial = true
				}
			case t == "charge" || t == "charge rebill":
				o.hasCharge, o.charge = true, o.charge+amt
			}
		} else {
			switch {
			case strings.Contains(t, "refund"):
				o.hasRefund, o.refund = true, o.refund+amt
				if strings.Contains(t, "partial") {
					o.partial = true
				}
			default:
				o.hasCharge, o.charge, o.tax = true, o.charge+amt, o.tax+absMilli(l.Tax)
			}
		}
	}
	// 원장: 보고서의 주문 번호와 같은 거래, 그리고 그 달에 사거나 환불된 거래
	rows, err := q.Query(ctx, `SELECT id, kind, transaction_id, coalesce(order_id, ''), product_id, coalesce(country, ''), coalesce(currency, ''),
			price_milli, purchased_at, CASE WHEN state = 'revoked' THEN revoked_at END
		FROM (SELECT id, route, kind, env, transaction_id, order_id, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_purchases
			UNION ALL SELECT id, route, kind, env, transaction_id, order_id, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_withdrawn_purchases) src
		WHERE route = 'google' AND env = 'production' AND (transaction_id = ANY($1) OR order_id = ANY($1)
			OR (price_milli > 0 AND currency IS NOT NULL AND ((purchased_at >= $2 AND purchased_at < $3)
				OR (state = 'revoked' AND revoked_at >= $2 AND revoked_at < $3))))
		ORDER BY id`, keys, ps, pe)
	if err != nil {
		return nil, err
	}
	var ledger []reconGLedger
	for rows.Next() {
		var l reconGLedger
		if err = rows.Scan(&l.id, &l.kind, &l.txn, &l.order, &l.product, &l.country, &l.cur, &l.price, &l.purchased, &l.revoked); err != nil {
			rows.Close()
			return nil, err
		}
		ledger = append(ledger, l)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	byKey := map[string]int{}
	for i, l := range ledger {
		for _, k := range []string{l.txn, l.order} {
			if _, dup := byKey[k]; k != "" && !dup {
				byKey[k] = i
			}
		}
	}
	used := map[int]bool{}
	var items []iapReconItem
	for _, k := range keys {
		o := orders[k]
		it := iapReconItem{Key: k, ReportID: ptr(o.report), ProductID: o.product, Country: o.country, Currency: o.currency,
			StoreRefunded: ptr(o.hasRefund)}
		if o.hasCharge {
			it.StoreAmount = ptr(o.charge)
		} else {
			it.StoreAmount = ptr(-o.refund)
		}
		if kind == reconGoogleEarnings {
			it.StoreNet, it.StoreNetCur = ptr(o.net), o.netCur
			if o.hasFee {
				it.StoreFee = ptr(o.fee)
			}
			if o.netMixed {
				it.StoreNetCur = "" // 판매자 통화가 섞이면 정산액을 한 통화로 보일 수 없다
			}
		}
		li, ok := byKey[k]
		if !ok {
			it.Status = "only_store"
			items = append(items, it)
			continue
		}
		used[li] = true
		l := ledger[li]
		it.PurchaseID, it.Route, it.TxnID = ptr(l.id), "google", l.txn
		it.LedgerAmount = l.price
		refunded := l.revoked != nil
		it.LedgerRefunded = ptr(refunded)
		if it.ProductID == "" {
			it.ProductID = l.product
		}
		var reasons []string
		if o.currencyMixed || (l.cur != "" && l.cur != o.currency) {
			reasons = append(reasons, "currency")
		}
		switch {
		case l.price == nil:
			reasons = append(reasons, "amount")
		case o.hasCharge:
			ok := *l.price == o.charge
			if kind == reconGoogleEarnings {
				ok = ok || *l.price == o.charge+o.tax
			} else {
				ok = ok || *l.price == o.charge-o.tax
			}
			if !ok {
				reasons = append(reasons, "amount")
			}
		case o.hasRefund && !o.partial && o.refund != *l.price:
			reasons = append(reasons, "amount")
		}
		if o.partial {
			reasons = append(reasons, "partial_refund") // 원장은 부분 환불을 모른다
		}
		refundedByCover := refunded && l.revoked.Before(cover)
		if (o.hasRefund && !refundedByCover) || (!o.hasRefund && refunded && !l.revoked.Before(ps) && l.revoked.Before(cover)) {
			reasons = append(reasons, "refund")
		}
		if o.product != "" && l.product != "" && o.product != l.product {
			reasons = append(reasons, "product")
		}
		it.Reasons = reasons
		it.Status = "matched"
		if len(reasons) > 0 {
			it.Status = "mismatch"
		}
		items = append(items, it)
	}
	for i, l := range ledger {
		if used[i] || l.price == nil || *l.price <= 0 || l.cur == "" {
			continue
		}
		at := l.purchased
		if at.Before(ps) || !at.Before(pe) {
			if l.revoked == nil {
				continue // 그 달의 거래가 아니다(주문 번호로만 읽혔다)
			}
			at = *l.revoked
		}
		it := iapReconItem{Key: l.key(), ProductID: l.product, Country: l.country, Currency: l.cur, LedgerAmount: l.price,
			LedgerRefunded: ptr(l.revoked != nil), PurchaseID: ptr(l.id), Route: "google", TxnID: l.txn, Status: "only_ledger"}
		if !at.Before(cover) || now.Before(pe) {
			it.Status = "pending"
		}
		items = append(items, it)
	}
	return items, nil
}

// reconAGroup은 애플 (상품, 나라, 통화) 묶음 하나다.
type reconAGroup struct {
	product, country, currency string
	report                     int64
	qty                        int64
	amount, net                int64
	netCur                     string
	netMixed                   bool
}

func (s *Kit) reconApple(ctx context.Context, q dbtx, act reconActive, lines []iapReconLine, reports []int64) ([]iapReconItem, error) {
	groups := map[string]*reconAGroup{}
	var keys []string
	for i, l := range lines {
		k := l.ProductID + "|" + l.Country + "|" + l.Currency
		g := groups[k]
		if g == nil {
			g = &reconAGroup{product: l.ProductID, country: l.Country, currency: l.Currency, report: reports[i], netCur: l.MerchantCur}
			groups[k] = g
			keys = append(keys, k)
		}
		g.qty += int64(l.Quantity)
		g.amount += int64(l.Quantity) * l.Amount
		g.net += l.MerchantAmount
		if l.MerchantCur != g.netCur {
			g.netMixed = true
		}
	}
	type lg struct{ qty, amount int64 }
	ledger := map[string]lg{}
	rows, err := q.Query(ctx, `SELECT product_id, coalesce(country, ''), currency,
			(count(*) FILTER (WHERE purchased_at >= $1 AND purchased_at < $2) - count(*) FILTER (WHERE state = 'revoked' AND revoked_at >= $1 AND revoked_at < $2))::bigint,
			(coalesce(sum(price_milli) FILTER (WHERE purchased_at >= $1 AND purchased_at < $2), 0)
				- coalesce(sum(price_milli) FILTER (WHERE state = 'revoked' AND revoked_at >= $1 AND revoked_at < $2), 0))::bigint
		FROM (SELECT route, env, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_purchases
			UNION ALL SELECT route, env, product_id, country, currency, price_milli, state, purchased_at, revoked_at FROM iap_withdrawn_purchases) src
		WHERE route = 'apple' AND env = 'production' AND price_milli > 0 AND currency IS NOT NULL
			AND ((purchased_at >= $1 AND purchased_at < $2) OR (state = 'revoked' AND revoked_at >= $1 AND revoked_at < $2))
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, act.start, act.end)
	if err != nil {
		return nil, err
	}
	var lkeys []string
	for rows.Next() {
		var prod, country, cur string
		var v lg
		if err = rows.Scan(&prod, &country, &cur, &v.qty, &v.amount); err != nil {
			rows.Close()
			return nil, err
		}
		k := prod + "|" + country + "|" + cur
		ledger[k] = v
		lkeys = append(lkeys, k)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// 위에서는 환불을 모두 전액으로 뺐다. 일부만 환불된 거래는 돌려주지 않은 금액을 다시 더한다(건수는 보고서처럼 환불 1건이다)
	partial, err := q.Query(ctx, `SELECT product_id, coalesce(country, ''), currency, price_milli, refund_milli_percent
		FROM (SELECT route, env, product_id, country, currency, price_milli, state, revoked_at, refund_milli_percent FROM iap_purchases
			UNION ALL SELECT route, env, product_id, country, currency, price_milli, state, revoked_at, refund_milli_percent FROM iap_withdrawn_purchases) src
		WHERE route = 'apple' AND env = 'production' AND price_milli > 0 AND currency IS NOT NULL
			AND state = 'revoked' AND revoked_at >= $1 AND revoked_at < $2 AND refund_milli_percent IS NOT NULL`, act.start, act.end)
	if err != nil {
		return nil, err
	}
	for partial.Next() {
		var prod, country, cur string
		var price int64
		var percent int
		if err = partial.Scan(&prod, &country, &cur, &price, &percent); err != nil {
			partial.Close()
			return nil, err
		}
		k := prod + "|" + country + "|" + cur
		v := ledger[k]
		v.amount += price - iapRefundPart(price, percent, cur)
		ledger[k] = v
	}
	partial.Close()
	if err = partial.Err(); err != nil {
		return nil, err
	}
	now := s.ledgerNow()
	var items []iapReconItem
	for _, k := range keys {
		g := groups[k]
		it := iapReconItem{Key: k, ReportID: ptr(g.report), ProductID: g.product, Country: g.country, Currency: g.currency,
			StoreQty: ptr(int32(g.qty)), StoreAmount: ptr(g.amount), StoreNet: ptr(g.net), StoreNetCur: g.netCur}
		if g.netMixed {
			it.StoreNetCur = ""
		} else if g.netCur == g.currency {
			it.StoreFee = ptr(g.amount - g.net) // 애플이 뗀 것(수수료와 애플이 걷어 낸 세금)
		}
		l, ok := ledger[k]
		if !ok {
			it.Status = "only_store"
			items = append(items, it)
			continue
		}
		it.LedgerQty, it.LedgerAmount = ptr(int32(l.qty)), ptr(l.amount)
		var reasons []string
		if l.qty != g.qty {
			reasons = append(reasons, "quantity")
		}
		if l.amount != g.amount {
			reasons = append(reasons, "amount")
		}
		it.Reasons = reasons
		it.Status = "matched"
		if len(reasons) > 0 {
			it.Status = "mismatch"
		}
		items = append(items, it)
	}
	for _, k := range lkeys {
		if groups[k] != nil {
			continue
		}
		l := ledger[k]
		parts := strings.SplitN(k, "|", 3)
		it := iapReconItem{Key: k, ProductID: parts[0], Country: parts[1], Currency: parts[2], LedgerQty: ptr(int32(l.qty)), LedgerAmount: ptr(l.amount),
			Status: "only_ledger"}
		if now.Before(act.end) {
			it.Status = "pending"
		}
		items = append(items, it)
	}
	return items, nil
}

// reconSaveItems는 결과를 저장한다. 같은 키는 고치고(fingerprint가 바뀌면 처리 표시를 지운다), 이번에 없는 키는 지운다.
func reconSaveItems(ctx context.Context, tx pgx.Tx, kind string, p time.Time, items []iapReconItem) error {
	keys := make([]string, len(items))
	for i, it := range items {
		keys[i] = it.Key
	}
	if _, err := tx.Exec(ctx, `DELETE FROM iap_recon_items WHERE kind = $1 AND period = $2 AND NOT (match_key = ANY($3))`, kind, p, keys); err != nil {
		return err
	}
	const chunk = 1000
	for from := 0; from < len(items); from += chunk {
		part := items[from:min(from+chunk, len(items))]
		n := len(part)
		var (
			k, st, rs, prod, ctry, cur, snc, rt, tx_, fp = make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n),
				make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
			rep, sa, sf, sn, la, pid = make([]*int64, n), make([]*int64, n), make([]*int64, n), make([]*int64, n), make([]*int64, n), make([]*int64, n)
			sq, lq                   = make([]*int32, n), make([]*int32, n)
			sr, lr                   = make([]*bool, n), make([]*bool, n)
		)
		for i, it := range part {
			k[i], st[i], rs[i], prod[i], ctry[i], cur[i], snc[i], rt[i], tx_[i], fp[i] = it.Key, it.Status, strings.Join(it.Reasons, ","), it.ProductID,
				it.Country, it.Currency, it.StoreNetCur, it.Route, it.TxnID, it.fingerprint()
			rep[i], sa[i], sf[i], sn[i], la[i], pid[i] = it.ReportID, it.StoreAmount, it.StoreFee, it.StoreNet, it.LedgerAmount, it.PurchaseID
			sq[i], lq[i], sr[i], lr[i] = it.StoreQty, it.LedgerQty, it.StoreRefunded, it.LedgerRefunded
		}
		if _, err := tx.Exec(ctx, `INSERT INTO iap_recon_items (kind, period, match_key, status, reasons, report_id, product_id, country, currency,
				store_quantity, store_amount_milli, store_refunded, store_fee_milli, store_net_milli, store_net_currency,
				ledger_quantity, ledger_amount_milli, ledger_refunded, purchase_id, route, transaction_id, fingerprint, checked_at)
			SELECT $1, $2, t.k, t.st, coalesce(string_to_array(nullif(t.rs, ''), ','), '{}'), t.rep, nullif(t.prod, ''), nullif(t.ctry, ''), nullif(t.cur, ''),
				t.sq, t.sa, t.sr, t.sf, t.sn, nullif(t.snc, ''), t.lq, t.la, t.lr, t.pid, nullif(t.rt, ''), nullif(t.tx, ''), t.fp, now()
			FROM unnest($3::text[], $4::text[], $5::text[], $6::bigint[], $7::text[], $8::text[], $9::text[], $10::int[], $11::bigint[], $12::bool[],
				$13::bigint[], $14::bigint[], $15::text[], $16::int[], $17::bigint[], $18::bool[], $19::bigint[], $20::text[], $21::text[], $22::text[])
				AS t(k, st, rs, rep, prod, ctry, cur, sq, sa, sr, sf, sn, snc, lq, la, lr, pid, rt, tx, fp)
			ON CONFLICT (kind, period, match_key) DO UPDATE SET status = EXCLUDED.status, reasons = EXCLUDED.reasons, report_id = EXCLUDED.report_id,
				product_id = EXCLUDED.product_id, country = EXCLUDED.country, currency = EXCLUDED.currency,
				store_quantity = EXCLUDED.store_quantity, store_amount_milli = EXCLUDED.store_amount_milli, store_refunded = EXCLUDED.store_refunded,
				store_fee_milli = EXCLUDED.store_fee_milli, store_net_milli = EXCLUDED.store_net_milli, store_net_currency = EXCLUDED.store_net_currency,
				ledger_quantity = EXCLUDED.ledger_quantity, ledger_amount_milli = EXCLUDED.ledger_amount_milli, ledger_refunded = EXCLUDED.ledger_refunded,
				purchase_id = EXCLUDED.purchase_id, route = EXCLUDED.route, transaction_id = EXCLUDED.transaction_id, checked_at = now(),
				resolved_at = CASE WHEN iap_recon_items.fingerprint = EXCLUDED.fingerprint THEN iap_recon_items.resolved_at END,
				resolved_by = CASE WHEN iap_recon_items.fingerprint = EXCLUDED.fingerprint THEN iap_recon_items.resolved_by END,
				resolution = CASE WHEN iap_recon_items.fingerprint = EXCLUDED.fingerprint THEN iap_recon_items.resolution END,
				fingerprint = EXCLUDED.fingerprint`,
			kind, p, k, st, rs, rep, prod, ctry, cur, sq, sa, sr, sf, sn, snc, lq, la, lr, pid, rt, tx_, fp); err != nil {
			return err
		}
	}
	return nil
}

var iapReconStatuses = []string{"matched", "mismatch", "only_store", "only_ledger", "pending"}

// iapReconCounts는 (종류, 달)의 상태별 수와 처리하지 않은 수(matched가 아닌데 사유가 없는 것)다.
func iapReconCounts(ctx context.Context, q dbtx, kind string, p time.Time) (map[string]int, error) {
	out := map[string]int{"unresolved": 0}
	for _, st := range iapReconStatuses {
		out[st] = 0
	}
	rows, err := q.Query(ctx, `SELECT status, count(*)::int, count(*) FILTER (WHERE status <> 'matched' AND resolved_at IS NULL)::int
		FROM iap_recon_items WHERE kind = $1 AND period = $2 GROUP BY 1`, kind, p)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n, open int
		if err = rows.Scan(&st, &n, &open); err != nil {
			return nil, err
		}
		out[st] = n
		out["unresolved"] += open
	}
	return out, rows.Err()
}

func (s *Kit) iapReconByHash(ctx context.Context, hash string) (int64, bool, error) {
	var id int64
	err := s.DB.QueryRow(ctx, `SELECT id FROM iap_recon_reports WHERE sha256 = $1`, hash).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// 보고서를 내보낼 때의 칸(원문은 뺀다)
const iapReconReportCols = `r.id, r.kind, to_char(r.period, 'YYYY-MM') AS period, r.file_name AS "fileName", r.sha256, r.size_bytes AS "sizeBytes",
	octet_length(r.raw) AS "rawBytes", r.raw_note AS "rawNote", r.timezone, r.line_count AS lines, r.skipped, r.range_start AS "rangeStart",
	r.range_end AS "rangeEnd", r.superseded_by AS "supersededBy", r.uploaded_by AS "uploadedBy", r.uploaded_at AS "uploadedAt"`

func (s *Kit) iapReconReportRow(ctx context.Context, id int64) (map[string]any, error) {
	rows, err := iapAdminRows(ctx, s.DB, `SELECT `+iapReconReportCols+` FROM iap_recon_reports r WHERE r.id = $1`, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, notFound
	}
	return rows[0], nil
}

// iapReconWriteReport는 보고서와 그 달의 상태별 수를 응답으로 쓴다(extra를 더한다).
func (s *Kit) iapReconWriteReport(w http.ResponseWriter, ctx context.Context, status int, id int64, extra map[string]any) error {
	rep, err := s.iapReconReportRow(ctx, id)
	if err != nil {
		return err
	}
	p, _ := iapParsePeriod(rep["period"].(string))
	counts, err := iapReconCounts(ctx, s.DB, rep["kind"].(string), p)
	if err != nil {
		return err
	}
	out := map[string]any{"report": rep, "counts": counts}
	for k, v := range extra {
		out[k] = v
	}
	writeJSON(w, status, out)
	return nil
}

// iapAdminReconReports는 올린 보고서 목록이다. GET /admin/iap/recon/reports?[kind=&period=YYYY-MM&before=&limit=]
//
//	응답: {"items": [{id, kind, period, fileName, sha256, sizeBytes, rawBytes, rawNote, timezone, lines, skipped, rangeStart, rangeEnd,
//	  supersededBy, uploadedBy, uploadedAt, counts}], "next"}. counts는 그 (종류, 달)의 상태별 수(대체된 보고서는 null)
func (s *Kit) iapAdminReconReports(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	f := &iapAdminFilter{}
	if !iapAdminOneOf(q, f, "kind", "r.kind", iapReconKinds...) {
		return bad
	}
	if v := q.Get("period"); v != "" {
		p, ok := iapParsePeriod(v)
		if !ok {
			return bad
		}
		f.add("r.period = ?", p)
	}
	limit, ok1 := iapAdminLimit(q)
	before, ok2 := iapAdminBefore(q)
	if !ok1 || !ok2 {
		return bad
	}
	if before > 0 {
		f.add("r.id < ?", before)
	}
	f.args = append(f.args, limit+1)
	ctx := r.Context()
	items, err := iapAdminRows(ctx, s.DB, `SELECT `+iapReconReportCols+` FROM iap_recon_reports r WHERE `+f.sql()+`
		ORDER BY r.id DESC LIMIT $`+strconv.Itoa(len(f.args)), f.args...)
	if err != nil {
		return err
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1]["id"]
	}
	cache := map[string]map[string]int{}
	for _, it := range items {
		if it["supersededBy"] != nil {
			it["counts"] = nil
			continue
		}
		key := it["kind"].(string) + ":" + it["period"].(string)
		c, ok := cache[key]
		if !ok {
			p, _ := iapParsePeriod(it["period"].(string))
			if c, err = iapReconCounts(ctx, s.DB, it["kind"].(string), p); err != nil {
				return err
			}
			cache[key] = c
		}
		it["counts"] = c
	}
	writeJSON(w, 200, map[string]any{"items": items, "next": next})
	return nil
}

// 대사 결과를 내보낼 때의 칸(거래 ID는 빼고 원장 줄 번호로 가리킨다)
const iapReconItemCols = `i.id, i.kind, to_char(i.period, 'YYYY-MM') AS period, i.match_key AS key, i.status, i.reasons, i.report_id AS "reportId",
	i.product_id AS "productId", i.country, i.currency, i.store_quantity AS "storeQuantity", i.store_amount_milli AS "storeAmountMilli",
	i.store_refunded AS "storeRefunded", i.store_fee_milli AS "storeFeeMilli", i.store_net_milli AS "storeNetMilli", i.store_net_currency AS "storeNetCurrency",
	i.ledger_quantity AS "ledgerQuantity", i.ledger_amount_milli AS "ledgerAmountMilli", i.ledger_refunded AS "ledgerRefunded", i.purchase_id AS "purchaseId",
	i.checked_at AS "checkedAt", i.resolved_at AS "resolvedAt", i.resolved_by AS "resolvedBy", i.resolution`

// iapAdminReconReport는 보고서 하나와 그 (종류, 달)의 대사 결과다. GET /admin/iap/recon/reports/{id}?[status=&before=&limit=]
//
//	응답: {"report", "counts": {matched, mismatch, only_store, only_ledger, pending, unresolved}, "items": [대사 결과], "next"}
//	대사 결과: {id, kind, period, key(구글 주문 번호 또는 '상품|나라|통화'), status, reasons, reportId, productId, country, currency,
//	  storeQuantity, storeAmountMilli, storeRefunded, storeFeeMilli, storeNetMilli, storeNetCurrency,
//	  ledgerQuantity, ledgerAmountMilli, ledgerRefunded, purchaseId, checkedAt, resolvedAt, resolvedBy, resolution}
//	status=open이면 처리하지 않은 것(matched가 아니고 사유가 없는 것)만. 쪽: 번호가 큰 순, next를 before로
func (s *Kit) iapAdminReconReport(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return bad
	}
	ctx := r.Context()
	rep, err := s.iapReconReportRow(ctx, id)
	if err != nil {
		return err
	}
	p, _ := iapParsePeriod(rep["period"].(string))
	kind := rep["kind"].(string)
	q := r.URL.Query()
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
	items, err := iapAdminRows(ctx, s.DB, `SELECT `+iapReconItemCols+` FROM iap_recon_items i WHERE `+f.sql()+`
		ORDER BY i.id DESC LIMIT $`+strconv.Itoa(len(f.args)), f.args...)
	if err != nil {
		return err
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1]["id"]
	}
	counts, err := iapReconCounts(ctx, s.DB, kind, p)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"report": rep, "counts": counts, "items": items, "next": next})
	return nil
}

// iapAdminReconRaw는 보관한 원문을 준다(gzip). GET /admin/iap/recon/reports/{id}/raw
// 구글 보고서는 구매자의 주·우편번호·도시와 기기 칸을 지운 CSV다(rawNote에 지운 칸)
func (s *Kit) iapAdminReconRaw(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return bad
	}
	var raw []byte
	var name string
	err = s.DB.QueryRow(r.Context(), `SELECT raw, file_name FROM iap_recon_reports WHERE id = $1`, id).Scan(&raw, &name)
	if err != nil {
		return err
	}
	name = strings.Map(func(c rune) rune {
		if c == '"' || c == '\\' || c > unicode.MaxASCII || !unicode.IsPrint(c) {
			return '_'
		}
		return c
	}, name)
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="report-%d-%s.gz"`, id, name))
	w.WriteHeader(200)
	_, _ = w.Write(raw)
	return nil
}

type iapReconBatchBody struct {
	Kind      string `json:"kind"`
	Period    string `json:"period"`
	Currency  string `json:"currency"`
	RequestID string `json:"requestId"`
}

func (b iapReconBatchBody) batch() (string, time.Time, bool) {
	p, ok := iapParsePeriod(b.Period)
	return b.Kind, p, ok && iapReconKindOK(b.Kind)
}

// iapAdminReconcile은 (종류, 달)을 다시 맞춘다. POST /admin/iap/recon/reconcile {"kind", "period"}
// 원장에 늦게 들어온 거래, 환불을 반영한다. 응답: {"kind", "period", "counts"}. 올린 보고서가 없으면 404
func (s *Kit) iapAdminReconcile(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	var body iapReconBatchBody
	if err := decode(r, &body); err != nil {
		return err
	}
	kind, p, ok := body.batch()
	if !ok {
		return bad
	}
	ctx := r.Context()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = iapReconLock(ctx, tx, kind, p); err != nil {
		return err
	}
	var n int
	if err = tx.QueryRow(ctx, `SELECT count(*)::int FROM iap_recon_reports WHERE kind = $1 AND period = $2`, kind, p).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return notFound
	}
	counts, err := s.iapReconcile(ctx, tx, kind, p)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"kind": kind, "period": p.Format("2006-01"), "counts": counts})
	return nil
}

// iapAdminReconResolve는 대사 결과 한 줄을 처리했다고 남긴다. POST /admin/iap/recon/items/{id}/resolve {"reason"}
//
//	사유 필수(500자까지). matched는 처리할 것이 없어 409 recon_nothing_to_resolve, 이미 처리했으면 409 recon_already_resolved.
//	다시 맞춘 결과가 바뀌면 처리 표시는 지워진다(다시 봐야 한다). 응답: {"id", "resolvedBy", "resolvedAt"}
func (s *Kit) iapAdminReconResolve(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return bad
	}
	var body iapPeriodBody
	if err = decodeOptional(r, &body); err != nil {
		return err
	}
	reason, ok := body.reason()
	if !ok {
		return bad
	}
	if reason == "" {
		return errLedgerReason
	}
	actor, _ := s.adminName(r)
	ctx := r.Context()
	var at time.Time
	err = s.DB.QueryRow(ctx, `UPDATE iap_recon_items SET resolved_at = now(), resolved_by = $2, resolution = $3
		WHERE id = $1 AND status <> 'matched' AND resolved_at IS NULL RETURNING resolved_at`, id, actor, reason).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		var status string
		var resolved *time.Time
		err = s.DB.QueryRow(ctx, `SELECT status, resolved_at FROM iap_recon_items WHERE id = $1`, id).Scan(&status, &resolved)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return notFound
		case err != nil:
			return err
		case status == "matched":
			return apiError{409, "recon_nothing_to_resolve", "맞은 결과는 처리할 것이 없어요"}
		}
		return apiError{409, "recon_already_resolved", "이미 처리한 결과예요"}
	}
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"id": id, "resolvedBy": actor, "resolvedAt": at})
	return nil
}

// iapReconFee는 한 통화의 수수료 차액이다. GET /admin/iap/recon/confirm의 한 줄.
type iapReconFee struct {
	Currency  string `json:"currency"`
	Items     int    `json:"items"`          // 넣은 대사 결과 수(원장과 짝이 있고 정산 통화가 구매 통화와 같은 것)
	ReportFee int64  `json:"reportFeeMilli"` // 보고서의 수수료
	LedgerFee int64  `json:"ledgerFeeMilli"` // 장부의 수수료 추정(그 거래들의 그 기간 store_fee)
	// LedgerFeeVAT는 장부의 수수료 부가세 추정(그 거래들의 그 기간 input_vat. StoreFee.VATOnFeeBP가 있을 때만 0이 아니다).
	// 보고서의 수수료(구글 Google fee, 애플 Customer Price − Partner Share)는 스토어가 떼어 간 전체라서 수수료 부가세가 들어 있을 수 있다.
	// 그래서 차액에서 함께 뺀다. 빼지 않으면 이미 input_vat에 적은 부가세를 store_fee에 한 번 더 적는다
	LedgerFeeVAT int64            `json:"ledgerFeeVatMilli"`
	Confirmed    int64            `json:"confirmedMilli"` // 이미 적은 확정 조정
	Diff         int64            `json:"diffMilli"`      // ReportFee − LedgerFee − LedgerFeeVAT − Confirmed. 양수면 수수료를 더 적어야 한다
	Lines        []map[string]any `json:"lines"`          // 적게 될 줄
}

// iapReconFeeView는 (종류, 달)의 수수료 차액이다.
type iapReconFeeView struct {
	Kind       string         `json:"kind"`
	Period     string         `json:"period"`
	Counts     map[string]int `json:"counts"`
	Currencies []iapReconFee  `json:"currencies"`
	Skipped    map[string]any `json:"skipped"` // noLedger: 원장에 없는 보고서 줄의 수, crossCurrency: 정산 통화가 구매 통화와 달라 환산이 필요한 것
}

func reconFeeKeyPrefix(kind string, p time.Time, cur string) string {
	return "recon:fee:" + kind + ":" + p.Format("2006-01") + ":" + cur + ":"
}

// reconFeeFamily는 같은 판매를 담아 수수료 확정을 함께 세야 하는 보고서 종류다. 애플 재무 보고서와 상세 재무 보고서는 같은 회계 월의
// 같은 판매라, 하나로 확정한 차액을 다른 하나가 모르면 같은 차액이 두 번 적힌다(K4에서 찾은 문제. TestReconAppleFeeConfirmOnce)
func reconFeeFamily(kind string) []string {
	if kind == reconAppleFinancial || kind == reconAppleDetail {
		return []string{reconAppleFinancial, reconAppleDetail}
	}
	return []string{kind}
}

func reconFeeKeyPrefixes(kind string, p time.Time, cur string) []string {
	var out []string
	for _, k := range reconFeeFamily(kind) {
		out = append(out, reconFeeKeyPrefix(k, p, cur))
	}
	return out
}

// iapReconFeeDiff는 수수료 차액을 계산한다. 같은 통화(구매 통화 = 정산 통화)만 차액을 낸다. 다른 통화는 환산이 필요해 skipped로만 보인다.
//
// 장부 쪽은 그 거래들의 수수료 분개(fee, refund, reversal)의 store_fee 잔액 가운데 보고서 기간에 일어난 것만 센다.
// 그래서 달을 넘긴 환불은 다음 달 보고서의 수수료 환불 줄과 함께 맞춰진다.
func (s *Kit) iapReconFeeDiff(ctx context.Context, q dbtx, kind string, p time.Time) (iapReconFeeView, error) {
	v := iapReconFeeView{Kind: kind, Period: p.Format("2006-01"), Currencies: []iapReconFee{}}
	if kind != reconGoogleEarnings && kind != reconAppleFinancial && kind != reconAppleDetail {
		return v, errReconNoFee
	}
	counts, err := iapReconCounts(ctx, q, kind, p)
	if err != nil {
		return v, err
	}
	v.Counts = counts
	act, err := reconActiveReports(ctx, q, kind, p)
	if err != nil {
		return v, err
	}
	if len(act.ids) == 0 {
		return v, notFound
	}
	from, to := act.start, act.end
	if kind == reconGoogleEarnings {
		from = time.Date(p.Year(), p.Month(), 1, 0, 0, 0, 0, act.loc)
		to = time.Date(p.Year(), p.Month()+1, 1, 0, 0, 0, 0, act.loc)
	}
	rows, err := q.Query(ctx, `SELECT status, coalesce(currency, ''), coalesce(store_net_currency, ''), store_fee_milli, coalesce(transaction_id, ''),
			coalesce(product_id, ''), coalesce(country, '')
		FROM iap_recon_items WHERE kind = $1 AND period = $2 AND store_fee_milli IS NOT NULL`, kind, p)
	if err != nil {
		return v, err
	}
	type acc struct {
		items  int
		report int64
		txns   []string
		groups [][3]string
	}
	byCur := map[string]*acc{}
	noLedger := 0
	cross := map[string]map[string]any{}
	for rows.Next() {
		var st, cur, netCur, txn, prod, country string
		var fee int64
		if err = rows.Scan(&st, &cur, &netCur, &fee, &txn, &prod, &country); err != nil {
			rows.Close()
			return v, err
		}
		if st != "matched" && st != "mismatch" {
			noLedger++
			continue
		}
		if netCur != cur || cur == "" {
			k := cur + ">" + netCur
			c := cross[k]
			if c == nil {
				c = map[string]any{"currency": cur, "netCurrency": netCur, "feeMilli": int64(0), "items": 0}
				cross[k] = c
			}
			c["feeMilli"] = c["feeMilli"].(int64) + fee
			c["items"] = c["items"].(int) + 1
			continue
		}
		a := byCur[cur]
		if a == nil {
			a = &acc{}
			byCur[cur] = a
		}
		a.items++
		a.report += fee
		if txn != "" {
			a.txns = append(a.txns, txn)
		}
		a.groups = append(a.groups, [3]string{prod, country, cur})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return v, err
	}
	curs := make([]string, 0, len(byCur))
	for c := range byCur {
		curs = append(curs, c)
	}
	sort.Strings(curs)
	for _, cur := range curs {
		a := byCur[cur]
		f := iapReconFee{Currency: cur, Items: a.items, ReportFee: a.report, Lines: []map[string]any{}}
		// 수수료(store_fee)와 수수료 부가세(input_vat). 환불 분개와 반대 분개가 되돌린 것도 같은 계정이라 함께 더해진다
		const feeCols = `coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account = 'store_fee'), 0)::bigint,
			coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE l.account = 'input_vat'), 0)::bigint`
		if kind == reconGoogleEarnings {
			err = q.QueryRow(ctx, `SELECT `+feeCols+` FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
				WHERE j.route = 'google' AND j.transaction_id = ANY($1) AND j.currency = $2 AND l.account IN ('store_fee', 'input_vat')
					AND j.occurred_at >= $3 AND j.occurred_at < $4`, a.txns, cur, from, to).Scan(&f.LedgerFee, &f.LedgerFeeVAT)
		} else {
			prods, ctrys := make([]string, len(a.groups)), make([]string, len(a.groups))
			for i, g := range a.groups {
				prods[i], ctrys[i] = g[0], g[1]
			}
			err = q.QueryRow(ctx, `SELECT `+feeCols+` FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
				JOIN unnest($1::text[], $2::text[]) AS g(prod, country) ON g.prod = j.product_id AND g.country = coalesce(j.country, '')
				WHERE j.route = 'apple' AND j.currency = $3 AND l.account IN ('store_fee', 'input_vat') AND j.occurred_at >= $4 AND j.occurred_at < $5`,
				prods, ctrys, cur, from, to).Scan(&f.LedgerFee, &f.LedgerFeeVAT)
		}
		if err != nil {
			return v, err
		}
		// 이미 적은 확정(같은 판매를 담은 보고서 종류 모두). ^@는 앞부분이 같은지다(LIKE는 종류 이름의 _를 아무 글자로 읽는다)
		err = q.QueryRow(ctx, `SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
			WHERE j.event_key ^@ ANY($1::text[]) AND l.account = 'store_fee'`, reconFeeKeyPrefixes(kind, p, cur)).Scan(&f.Confirmed)
		if err != nil {
			return v, err
		}
		f.Diff = f.ReportFee - f.LedgerFee - f.LedgerFeeVAT - f.Confirmed
		for _, l := range reconFeeLines(f.Diff) {
			f.Lines = append(f.Lines, map[string]any{"account": l.Account, "debitMilli": l.Debit, "creditMilli": l.Credit})
		}
		v.Currencies = append(v.Currencies, f)
	}
	crossList := make([]map[string]any, 0, len(cross))
	for _, c := range cross {
		crossList = append(crossList, c)
	}
	sort.Slice(crossList, func(i, j int) bool {
		return crossList[i]["currency"].(string)+crossList[i]["netCurrency"].(string) < crossList[j]["currency"].(string)+crossList[j]["netCurrency"].(string)
	})
	v.Skipped = map[string]any{"noLedger": noLedger, "crossCurrency": crossList}
	return v, nil
}

// reconFeeLines는 수수료 차액의 줄이다. 더 적어야 하면 차변 store_fee / 대변 store_receivable, 줄여야 하면 반대.
// 차액은 모두 store_fee에 적는다(input_vat는 건드리지 않는다). 보고서에는 수수료와 수수료 부가세가 나뉘어 있지 않아(애플은 Customer Price −
// Partner Share 하나, 구글은 Google fee 줄) 차액을 둘로 가를 근거가 없기 때문이다. 한계: 추정 수수료 부가세(input_vat)가 실제
// 세금계산서의 세액과 다르면 그 차이도 store_fee로 간다. 세금계산서로 세액을 확인한 뒤 input_vat와 store_fee 사이의 조정 분개로 옮긴다
func reconFeeLines(diff int64) []iapJournalLine {
	switch {
	case diff > 0:
		return []iapJournalLine{{Account: "store_fee", Debit: diff}, {Account: "store_receivable", Credit: diff}}
	case diff < 0:
		return []iapJournalLine{{Account: "store_receivable", Debit: -diff}, {Account: "store_fee", Credit: -diff}}
	}
	return nil
}

// iapAdminReconConfirmView는 수수료 차액을 보여 준다. GET /admin/iap/recon/confirm?kind=&period=YYYY-MM
//
//	응답: {"kind", "period", "counts", "currencies": [{currency, items, reportFeeMilli, ledgerFeeMilli, ledgerFeeVatMilli, confirmedMilli, diffMilli, lines}],
//	  "skipped": {"noLedger", "crossCurrency": [{currency, netCurrency, feeMilli, items}]}}
//	구글 Earnings, 애플 재무 보고서만(400 recon_no_fee). 애플의 보고서 수수료는 Customer Price 합 − Extended Partner Share 합이라
//	애플이 걷어 낸 세금이 섞여 있을 수 있다(사람이 확인한 뒤 적는다)
func (s *Kit) iapAdminReconConfirmView(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	p, ok := iapParsePeriod(q.Get("period"))
	if !ok || !iapReconKindOK(q.Get("kind")) {
		return bad
	}
	v, err := s.iapReconFeeDiff(r.Context(), s.DB, q.Get("kind"), p)
	if err != nil {
		return err
	}
	writeJSON(w, 200, v)
	return nil
}

// iapAdminReconConfirm은 한 통화의 수수료 차액을 조정 분개로 적는다. POST /admin/iap/recon/confirm {"kind", "period", "currency"}
//
//	대사 결과가 모두 처리돼 있어야 한다(pending이나 사유 없는 불일치가 있으면 409 recon_unresolved와 counts).
//	분개: kind=adjustment, basis=confirmed, 메모에 보고서와 장부 금액. 보고서 달의 마지막 순간에 적고, 그 달이 닫혀 있으면 가장 이른 열린 달에
//	origin_period와 함께 적는다. 차액이 0이면 적지 않는다. 같은 차액을 두 번 눌러도 한 번만 적힌다(키에 이미 적은 횟수를 넣는다).
//	응답: 201 {"id", "period", "posted": true, "diffMilli"} 또는 200 {"posted": false, "diffMilli": 0}
func (s *Kit) iapAdminReconConfirm(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.ledgerConfig()
	if err != nil {
		return err
	}
	var body iapReconBatchBody
	if err = decode(r, &body); err != nil {
		return err
	}
	kind, p, ok := body.batch()
	if !ok || !iapCurrencyCode.MatchString(body.Currency) {
		return bad
	}
	actor, _ := s.adminName(r)
	ctx := r.Context()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// 같은 판매를 담은 보고서 종류를 모두 잠근다(늘 같은 순서). 애플 두 종류의 확정이 겹쳐도 한쪽씩 서서 앞 확정을 본다
	for _, k := range reconFeeFamily(kind) {
		if err = iapReconLock(ctx, tx, k, p); err != nil {
			return err
		}
	}
	v, err := s.iapReconFeeDiff(ctx, tx, kind, p)
	if err != nil {
		return err
	}
	if v.Counts["unresolved"] > 0 {
		writeJSON(w, 409, map[string]any{"error": map[string]string{"code": errReconUnresolved.code, "message": errReconUnresolved.message}, "counts": v.Counts})
		return nil
	}
	var f *iapReconFee
	for i := range v.Currencies {
		if v.Currencies[i].Currency == body.Currency {
			f = &v.Currencies[i]
		}
	}
	if f == nil {
		return notFound
	}
	if f.Diff == 0 {
		writeJSON(w, 200, map[string]any{"posted": false, "diffMilli": 0})
		return nil
	}
	prefix := reconFeeKeyPrefix(kind, p, body.Currency)
	var n int
	if err = tx.QueryRow(ctx, `SELECT count(*)::int FROM iap_journal WHERE event_key ^@ $1`, prefix).Scan(&n); err != nil {
		return err
	}
	occurred := cfg.monthEnd(p).Add(-time.Second)
	if now := s.ledgerNow(); now.Before(occurred) {
		occurred = now
	}
	memo := fmt.Sprintf("정산 대사 수수료 차액 %s %s %s: 보고서 %s, 장부 추정 %s, 앞서 확정 %s", kind, p.Format("2006-01"), body.Currency,
		iapFormatMilli(f.ReportFee), iapFormatMilli(f.LedgerFee), iapFormatMilli(f.Confirmed))
	if f.LedgerFeeVAT != 0 {
		memo += ", 장부 수수료 부가세 " + iapFormatMilli(f.LedgerFeeVAT)
	}
	id, posted, err := s.iapInsertJournal(ctx, tx, iapJournalEntry{Key: prefix + strconv.Itoa(n+1), Kind: "adjustment", Currency: body.Currency,
		OccurredAt: occurred, Basis: "confirmed", Memo: memo, Actor: actor, Lines: reconFeeLines(f.Diff)})
	if err != nil {
		return err
	}
	if !posted {
		writeJSON(w, 200, map[string]any{"posted": false, "diffMilli": 0})
		return nil
	}
	var period time.Time
	if err = tx.QueryRow(ctx, `SELECT period FROM iap_journal WHERE id = $1`, id).Scan(&period); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	log.Printf("iap recon fee confirmed: kind=%s period=%s currency=%s diff=%d journal=%d actor=%s", kind, p.Format("2006-01"), body.Currency, f.Diff, id, actor)
	writeJSON(w, 201, map[string]any{"id": id, "period": period.Format("2006-01"), "posted": true, "diffMilli": f.Diff})
	return nil
}

// iapReconPurge는 보관 기간이 지난 정산 보고서(원문과 줄)와 대사 결과를 지운다. 장부와 같은 기간이다(iapLedgerConfig.purgeBefore:
// 보고서 달이 든 해가 끝난 뒤 JournalKeepYears년, 기본 10년). 확정 조정 분개의 근거라서 분개보다 먼저 지우지 않는다.
// 보고서에는 사용자 번호가 없고, 구글 보고서의 구매자 위치·기기 칸은 올릴 때 지웠다. 한 번에 iapPurgeBatch개까지.
// 보관 삭제 보류가 걸린 달(장부와 같은 달 기준)의 보고서와 결과는 지우지 않는다.
func (s *Kit) iapReconPurge(ctx context.Context, now time.Time) (int64, error) {
	cfg, err := s.ledgerConfig()
	if err != nil {
		return 0, err
	}
	before := cfg.purgeBefore(now)
	if before.IsZero() {
		return 0, nil
	}
	// 장부의 보관 삭제 보류(iap_periods.purge_hold_until)가 걸린 달의 보고서와 대사 결과도 남긴다(그 달 분개의 근거라서)
	const held = `NOT EXISTS (SELECT 1 FROM iap_periods hp WHERE hp.period = x.period AND hp.purge_hold_until >= (now() AT TIME ZONE 'UTC')::date)`
	if _, err = s.DB.Exec(ctx, `DELETE FROM iap_recon_items WHERE id IN (SELECT id FROM iap_recon_items x WHERE period < $1 AND `+held+` ORDER BY id LIMIT $2)`,
		before, iapPurgeBatch); err != nil {
		return 0, err
	}
	tag, err := s.DB.Exec(ctx, `DELETE FROM iap_recon_reports WHERE id IN (SELECT id FROM iap_recon_reports x WHERE period < $1 AND `+held+` ORDER BY id LIMIT $2)`,
		before, iapPurgeBatch)
	if err != nil {
		return 0, err
	}
	if n := tag.RowsAffected(); n > 0 {
		log.Printf("iap recon purge: reports=%d (periods before %s)", n, before.Format("2006-01"))
	}
	return tag.RowsAffected(), nil
}
