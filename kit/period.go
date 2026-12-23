package iapkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// 달 마감, 다시 열기, 검토와 시산표(plan.json design.ledger.admin_api).
//
// 회계 기간은 회계 시간대(Accounting.Timezone)의 달력 월이다. 달 줄(iap_periods)의 상태가 open이면 분개가 들어가고 closed면 막힌다(마이그레이션 009의 트리거).
//   - 마감(close): 그 달이 끝났고, 앞 달이 모두 닫혀 있고, 그 달까지의 구매·환불·수익 인식 분개가 다 적혔을 때만 닫는다.
//     닫는 순간의 시산표를 iap_periods.snapshot과 iap_period_log(마감 기록)에 남긴다.
//     넣기는 달 줄을 FOR SHARE로 잡고 마감은 그 줄을 고치므로, 마감은 진행 중인 넣기의 커밋을 기다린다. 그래서 마감 직후의 시산표에
//     마감 전에 시작한 넣기가 모두 보이고, 마감 뒤의 넣기는 다음 열린 달에 origin_period와 함께 들어간다(TestLedgerCloseConcurrent)
//   - 다시 열기(reopen): 사유가 있어야 한다. 그 달과 그 뒤의 닫힌 달이 모두 함께 열린다(NetSuite와 같다. 앞 달이 닫혀야 뒤 달을 닫는 규칙과 맞춘다)
//   - 검토(review): 닫힌 달만, 한 번. 운영자 이름(Kit.AdminName)이 있으면 마감한 사람과 다른 사람이어야 한다(2명 팀의 보완 통제: 한 사람이 처리하고 다른 사람이 본다)
//   - 보관 삭제 보류(hold): 달 줄의 purge_hold_until까지 보관 기간 삭제(iap_ledger_purge)가 그 달을 건너뛴다(마이그레이션 011).
//     사유가 있어야 한다. 이월결손금 공제처럼 장부를 보관 기간보다 오래 둬야 할 때 쓴다. 상태(열림·닫힘)와 상관없이 걸 수 있다
//   - 마감·다시 열기·검토·보류는 모두 iap_period_log에 남는다(추가만, 고치기·지우기는 트리거가 막는다)
//   - 상태를 바꾸는 일은 advisory lock 하나로 차례로 선다(두 사람이 같이 눌러도 한쪽씩)

// iapTBRow는 시산표의 한 줄(통화 × 계정)이다. 잔액은 차변 − 대변이다(자산·비용은 양수, 부채·수익은 음수).
type iapTBRow struct {
	Currency string `json:"currency"`
	Account  string `json:"account"`
	Opening  int64  `json:"openingMilli"` // 그 달 앞까지의 잔액
	Debit    int64  `json:"debitMilli"`   // 그 달의 차변 합
	Credit   int64  `json:"creditMilli"`  // 그 달의 대변 합
	Closing  int64  `json:"closingMilli"` // Opening + Debit − Credit
}

// iapTBTotal은 통화별 합계다. 분개가 모두 균형이면 차변 합 = 대변 합이고 끝 잔액의 합은 0이다.
type iapTBTotal struct {
	Currency string `json:"currency"`
	Debit    int64  `json:"debitMilli"`
	Credit   int64  `json:"creditMilli"`
	Opening  int64  `json:"openingMilli"` // 계정 잔액의 합(0이어야 한다)
	Closing  int64  `json:"closingMilli"` // 계정 잔액의 합(0이어야 한다)
	Balanced bool   `json:"balanced"`
}

// iapTrialBalance는 한 달의 시산표다. GET /admin/iap/ledger/trial-balance, 마감 스냅샷.
type iapTrialBalance struct {
	Period   string       `json:"period"`
	Rows     []iapTBRow   `json:"rows"`
	Totals   []iapTBTotal `json:"totals"`
	Balanced bool         `json:"balanced"` // 통화마다 차변 합 = 대변 합이고 잔액의 합이 0
	Journals int          `json:"journals"` // 그 달의 분개 수
}

// iapTrialBalanceOf는 달 p(1일)의 시산표를 만든다. 분개의 period(적힌 달) 기준이다.
// 보관 기간이 지나 지운 분개는 빠지므로 아주 오래된 달 뒤의 시작 잔액은 지운 만큼 달라진다(마감 스냅샷은 그대로 남는다).
func iapTrialBalanceOf(ctx context.Context, q dbtx, p time.Time) (iapTrialBalance, error) {
	tb := iapTrialBalance{Period: p.Format("2006-01"), Rows: []iapTBRow{}, Totals: []iapTBTotal{}, Balanced: true}
	rows, err := q.Query(ctx, `SELECT j.currency, l.account,
			coalesce(sum(l.debit_milli - l.credit_milli) FILTER (WHERE j.period < $1), 0)::bigint,
			coalesce(sum(l.debit_milli) FILTER (WHERE j.period = $1), 0)::bigint,
			coalesce(sum(l.credit_milli) FILTER (WHERE j.period = $1), 0)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
		WHERE j.period <= $1 GROUP BY 1, 2 ORDER BY 1, 2`, p)
	if err != nil {
		return tb, err
	}
	defer rows.Close()
	totals := map[string]*iapTBTotal{}
	var order []string
	for rows.Next() {
		var r iapTBRow
		if err = rows.Scan(&r.Currency, &r.Account, &r.Opening, &r.Debit, &r.Credit); err != nil {
			return tb, err
		}
		r.Closing = r.Opening + r.Debit - r.Credit
		tb.Rows = append(tb.Rows, r)
		t := totals[r.Currency]
		if t == nil {
			t = &iapTBTotal{Currency: r.Currency}
			totals[r.Currency] = t
			order = append(order, r.Currency)
		}
		t.Debit += r.Debit
		t.Credit += r.Credit
		t.Opening += r.Opening
		t.Closing += r.Closing
	}
	if err = rows.Err(); err != nil {
		return tb, err
	}
	for _, c := range order {
		t := totals[c]
		t.Balanced = t.Debit == t.Credit && t.Opening == 0 && t.Closing == 0
		tb.Balanced = tb.Balanced && t.Balanced
		tb.Totals = append(tb.Totals, *t)
	}
	err = q.QueryRow(ctx, `SELECT count(*)::int FROM iap_journal WHERE period = $1`, p).Scan(&tb.Journals)
	return tb, err
}

// iapCloseBlockers는 마감을 막는 빠진 분개의 수다(그 달 끝까지 일어난 일 가운데 아직 적히지 않은 것).
type iapCloseBlockers struct {
	Purchases    int `json:"purchases"`    // 구매 분개가 없는 운영 거래
	Refunds      int `json:"refunds"`      // 환불됐는데 환불 분개가 없는 거래
	Reversals    int `json:"reversals"`    // 환불이 되돌려졌는데 반대 분개가 없는 거래
	Recognitions int `json:"recognitions"` // 그 달까지 끝난 달인데 인식 분개가 없는 구독 거래
}

func (b iapCloseBlockers) any() bool {
	return b.Purchases+b.Refunds+b.Reversals+b.Recognitions > 0
}

// errLedgerNotReady는 마감할 수 없게 빠진 분개가 있다는 뜻이다. 응답에 수를 함께 준다.
type errLedgerNotReady struct{ missing iapCloseBlockers }

func (e errLedgerNotReady) Error() string {
	return fmt.Sprintf("ledger not ready: %+v", e.missing)
}

var (
	errLedgerNotEnded     = apiError{409, "ledger_period_not_ended", "아직 끝나지 않은 달은 마감할 수 없어요"}
	errLedgerPrevOpen     = apiError{409, "ledger_previous_open", "앞 달이 모두 닫혀 있어야 이 달을 마감할 수 있어요"}
	errLedgerAlready      = apiError{409, "ledger_period_closed", "이미 닫힌 달이에요"}
	errLedgerNotClosed    = apiError{409, "ledger_period_open", "닫힌 달이 아니에요"}
	errLedgerReviewed     = apiError{409, "ledger_already_reviewed", "이미 검토한 달이에요"}
	errLedgerSameReviewer = apiError{409, "ledger_same_reviewer", "마감한 사람과 다른 사람이 검토해야 해요"}
	errLedgerReason       = apiError{400, "ledger_reason_required", "사유를 적어 주세요"}
)

// iapPeriodLock은 달 상태를 바꾸는 일(마감, 다시 열기, 검토)을 차례로 세운다.
func iapPeriodLock(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('iapkit.ledger.periods', 0))")
	return err
}

// iapCloseCheck는 달 p 끝까지 일어난 일 가운데 적히지 않은 분개를 센다(부르는 쪽의 트랜잭션에서).
func (s *Kit) iapCloseCheck(ctx context.Context, q dbtx, cfg *iapLedgerConfig, p time.Time) (iapCloseBlockers, error) {
	var b iapCloseBlockers
	end := cfg.monthEnd(p)
	openRefund := `EXISTS (SELECT 1 FROM iap_journal r WHERE r.route = src.route AND r.transaction_id = src.transaction_id AND r.kind = 'refund'
		AND NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id))`
	hasPurchase := `EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'purchase:' || src.route || ':' || src.transaction_id)`
	err := q.QueryRow(ctx, `SELECT
			count(*) FILTER (WHERE NOT `+hasPurchase+` AND src.purchased_at < $1)::int,
			count(*) FILTER (WHERE src.state = 'revoked' AND src.revoked_at < $1 AND `+hasPurchase+` AND NOT `+openRefund+`)::int,
			count(*) FILTER (WHERE src.state = 'paid' AND `+openRefund+`)::int
		FROM `+iapLedgerSource+` src WHERE `+iapLedgerPostable, end).Scan(&b.Purchases, &b.Refunds, &b.Reversals)
	if err != nil {
		return b, err
	}
	st, err := s.iapRecognitionStatus(ctx, q, cfg, end, end)
	b.Recognitions = st.Due
	return b, err
}

// iapClosePeriod는 달 p를 닫는다. 닫은 순간의 시산표를 준다.
// 먼저 빠진 분개를 채우고(채우기와 인식은 다시 돌려도 안전하다), 잠금을 잡은 뒤 다시 세어 0일 때만 닫는다.
func (s *Kit) iapClosePeriod(ctx context.Context, p time.Time, actor, reason string) (iapTrialBalance, error) {
	cfg, err := s.ledgerConfig()
	if err != nil {
		return iapTrialBalance{}, err
	}
	if s.ledgerNow().Before(cfg.monthEnd(p)) {
		return iapTrialBalance{}, errLedgerNotEnded
	}
	// 정기 처리를 기다리지 않고 지금 채운다(실패는 아래 확인이 센다)
	catchUp, cancel := context.WithTimeout(ctx, 20*time.Second)
	if _, err := s.iapLedgerFill(catchUp); err != nil {
		log.Printf("iap ledger close: fill before close: %v", err)
	}
	if _, err := s.iapLedgerRecognize(catchUp); err != nil {
		log.Printf("iap ledger close: recognition before close: %v", err)
	}
	cancel()
	tx, err := s.DB.Begin(ctx) // 시산표와 확인이 오래 걸릴 수 있어 결제 트랜잭션의 짧은 제한(iapBegin)을 쓰지 않는다
	if err != nil {
		return iapTrialBalance{}, err
	}
	defer tx.Rollback(ctx)
	if err = iapPeriodLock(ctx, tx); err != nil {
		return iapTrialBalance{}, err
	}
	var prevOpen int
	if err = tx.QueryRow(ctx, `SELECT count(*)::int FROM iap_periods WHERE period < $1 AND state <> 'closed'`, p).Scan(&prevOpen); err != nil {
		return iapTrialBalance{}, err
	}
	if prevOpen > 0 {
		return iapTrialBalance{}, errLedgerPrevOpen
	}
	// 달 줄이 없으면 만든다. INSERT … ON CONFLICT DO UPDATE라 넣기가 막 만든(커밋 전) 달 줄과도 유일 키에서 차례로 서고,
	// 줄이 있으면 FOR SHARE로 잡은 넣기가 커밋할 때까지 기다린다(UPDATE만 쓰면 커밋 전 줄을 못 보고 지나간다. TestLedgerClosedPeriod)
	var closedAt time.Time
	err = tx.QueryRow(ctx, `INSERT INTO iap_periods (period, state, closed_at, closed_by) VALUES ($1, 'closed', now(), $2)
		ON CONFLICT (period) DO UPDATE SET state = 'closed', closed_at = now(), closed_by = $2, reviewed_at = NULL, reviewed_by = NULL
		WHERE iap_periods.state = 'open' RETURNING closed_at`, p, actor).Scan(&closedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return iapTrialBalance{}, errLedgerAlready
	}
	if err != nil {
		return iapTrialBalance{}, err
	}
	// 잠금을 잡은 뒤(진행 중이던 넣기가 다 커밋된 뒤) 다시 센다. 새 문장은 새 스냅샷이라 그 커밋이 보인다(READ COMMITTED)
	missing, err := s.iapCloseCheck(ctx, tx, cfg, p)
	if err != nil {
		return iapTrialBalance{}, err
	}
	if missing.any() {
		return iapTrialBalance{}, errLedgerNotReady{missing}
	}
	tb, err := iapTrialBalanceOf(ctx, tx, p)
	if err != nil {
		return tb, err
	}
	snap, err := json.Marshal(tb)
	if err != nil {
		return tb, err
	}
	if _, err = tx.Exec(ctx, `UPDATE iap_periods SET snapshot = $2 WHERE period = $1`, p, snap); err != nil {
		return tb, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_period_log (period, action, actor, reason, snapshot) VALUES ($1, 'close', $2, nullif($3, ''), $4)`,
		p, actor, reason, snap); err != nil {
		return tb, err
	}
	if err = tx.Commit(ctx); err != nil {
		return tb, err
	}
	log.Printf("iap ledger period closed: period=%s actor=%s journals=%d", tb.Period, actor, tb.Journals)
	return tb, nil
}

// iapReopenPeriod는 달 p와 그 뒤의 닫힌 달을 모두 연다. 연 달들을 준다.
func (s *Kit) iapReopenPeriod(ctx context.Context, p time.Time, actor, reason string) ([]string, error) {
	if strings.TrimSpace(reason) == "" {
		return nil, errLedgerReason
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = iapPeriodLock(ctx, tx); err != nil {
		return nil, err
	}
	var state string
	err = tx.QueryRow(ctx, `SELECT state FROM iap_periods WHERE period = $1`, p).Scan(&state)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if state != "closed" {
		return nil, errLedgerNotClosed
	}
	rows, err := tx.Query(ctx, `UPDATE iap_periods SET state = 'open', closed_at = NULL, closed_by = NULL, reviewed_at = NULL, reviewed_by = NULL, snapshot = NULL
		WHERE period >= $1 AND state = 'closed' RETURNING period`, p)
	if err != nil {
		return nil, err
	}
	var periods []time.Time
	for rows.Next() {
		var t time.Time
		if err = rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		periods = append(periods, t)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(periods, func(i, j int) bool { return periods[i].Before(periods[j]) })
	out := make([]string, 0, len(periods))
	for _, t := range periods {
		if _, err = tx.Exec(ctx, `INSERT INTO iap_period_log (period, action, actor, reason) VALUES ($1, 'reopen', $2, $3)`, t, actor, reason); err != nil {
			return nil, err
		}
		out = append(out, t.Format("2006-01"))
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	log.Printf("iap ledger period reopened: periods=%v actor=%s", out, actor)
	return out, nil
}

// iapReviewPeriod는 닫힌 달을 검토했다고 남긴다. named면 마감한 사람과 같은 이름을 거절한다.
func (s *Kit) iapReviewPeriod(ctx context.Context, p time.Time, actor string, named bool, note string) (separated bool, err error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err = iapPeriodLock(ctx, tx); err != nil {
		return false, err
	}
	var state string
	var closedBy *string
	var reviewed *time.Time
	err = tx.QueryRow(ctx, `SELECT state, closed_by, reviewed_at FROM iap_periods WHERE period = $1`, p).Scan(&state, &closedBy, &reviewed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if state != "closed" {
		return false, errLedgerNotClosed
	}
	if reviewed != nil {
		return false, errLedgerReviewed
	}
	// 이름이 있으면(named) 마감한 사람과 같은 이름을 거절한다. 예약된 이름("admin")과 빈 이름은 adminName이 named=false로 돌려주므로
	// 여기서 예외를 두지 않는다(앞에는 actor가 "admin"이면 건너뛰어, 앱이 실제 이름으로 "admin"을 주면 같은 사람이 마감하고 검토할 수 있었다)
	if named && closedBy != nil && *closedBy == actor {
		return false, errLedgerSameReviewer
	}
	if _, err = tx.Exec(ctx, `UPDATE iap_periods SET reviewed_at = now(), reviewed_by = $2 WHERE period = $1`, p, actor); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_period_log (period, action, actor, reason) VALUES ($1, 'review', $2, nullif($3, ''))`, p, actor, note); err != nil {
		return false, err
	}
	// 이름 없이 마감한 달은 closed_by가 예약된 이름이라, 검토한 사람의 이름이 있어도 다른 사람인지 알 수 없다
	separated = named && closedBy != nil && *closedBy != iapAdminDefaultName
	return separated, tx.Commit(ctx)
}

// iapAdminDefaultName은 운영자 이름을 모를 때 적는 이름이다.
const iapAdminDefaultName = "admin"

// adminName은 운영자 이름이다(Kit.AdminName). 보이는 글자만 64자까지, 없으면 "admin". named는 앱이 이름을 줬는지다.
// 앱이 예약된 이름 "admin"(대소문자 무시)을 주면 이름을 모르는 것과 같이 본다(named=false). 이름 없이 적은 마감·검토와 구별할 수 없어서다.
func (s *Kit) adminName(r *http.Request) (name string, named bool) {
	if s.AdminName == nil {
		return iapAdminDefaultName, false
	}
	var b strings.Builder
	for _, c := range strings.TrimSpace(s.AdminName(r)) {
		if b.Len() >= 64 {
			break
		}
		if unicode.IsPrint(c) {
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 || strings.EqualFold(b.String(), iapAdminDefaultName) {
		return iapAdminDefaultName, false
	}
	return b.String(), true
}

// iapParsePeriod는 YYYY-MM을 그 달의 1일(UTC 자정)로 읽는다.
func iapParsePeriod(v string) (time.Time, bool) {
	t, err := time.Parse("2006-01", v)
	return t, err == nil && t.Year() >= 1970 && t.Year() <= 9999
}

// decodeOptional은 본문이 없으면 그대로 두고, 있으면 JSON으로 읽는다.
func decodeOptional(r *http.Request, v any) error {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(v)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return bad
	}
	return nil
}

type iapPeriodBody struct {
	Reason string `json:"reason"`
}

func (b iapPeriodBody) reason() (string, bool) {
	r := strings.TrimSpace(b.Reason)
	return r, len([]rune(r)) <= 500
}

// iapAdminPeriodAction은 POST /admin/iap/ledger/periods/{period}/close, /reopen, /review다.
//
//	close: 본문 {"reason"} 선택. 응답 {"period", "state":"closed", "closedBy", "trialBalance"}. 빠진 분개가 있으면 409 ledger_not_ready와 {"missing"}
//	reopen: 본문 {"reason"} 필수. 응답 {"reopened": ["YYYY-MM", ...]}(그 달과 뒤의 닫힌 달)
//	review: 본문 {"reason"} 선택(메모). 응답 {"period", "reviewedBy", "separationChecked"}. 이름이 있으면 마감한 사람과 같을 때 409 ledger_same_reviewer.
//	  이름이 없으면(Kit.AdminName 없음, 빈 값, 예약된 "admin") 둘 다 "admin"으로 적혀 같은 사람인지 알 수 없고 separationChecked가 false다
func (s *Kit) iapAdminPeriodAction(action string) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if !s.adminOK(r) {
			return notFound
		}
		p, ok := iapParsePeriod(r.PathValue("period"))
		if !ok {
			return bad
		}
		var body iapPeriodBody
		if err := decodeOptional(r, &body); err != nil {
			return err
		}
		reason, ok := body.reason()
		if !ok {
			return bad
		}
		actor, named := s.adminName(r)
		ctx := r.Context()
		switch action {
		case "close":
			tb, err := s.iapClosePeriod(ctx, p, actor, reason)
			var nr errLedgerNotReady
			if errors.As(err, &nr) {
				writeJSON(w, 409, map[string]any{"error": map[string]string{"code": "ledger_not_ready",
					"message": "아직 적히지 않은 분개가 있어 마감할 수 없어요. 잠시 뒤 다시 시도하거나 장부 건강을 확인해 주세요"}, "missing": nr.missing})
				return nil
			}
			if err != nil {
				return err
			}
			writeJSON(w, 200, map[string]any{"period": tb.Period, "state": "closed", "closedBy": actor, "trialBalance": tb})
		case "reopen":
			reopened, err := s.iapReopenPeriod(ctx, p, actor, reason)
			if err != nil {
				return err
			}
			writeJSON(w, 200, map[string]any{"reopened": reopened})
		case "review":
			separated, err := s.iapReviewPeriod(ctx, p, actor, named, reason)
			if err != nil {
				return err
			}
			// separationChecked: "마감한 사람과 다른 사람" 조건을 봤는지. 마감이나 검토 가운데 한쪽이라도 운영자 이름이 없으면(Kit.AdminName이 없거나 빈 값, "admin") false다
			writeJSON(w, 200, map[string]any{"period": p.Format("2006-01"), "reviewedBy": actor, "separationChecked": separated})
		default:
			return notFound
		}
		return nil
	}
}

// iapPeriodHold는 달 p의 보관 삭제 보류를 걸거나(until) 푼다(until이 zero). 달 줄이 없으면 errNoPeriod.
func (s *Kit) iapPeriodHold(ctx context.Context, p, until time.Time, actor, reason string) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = iapPeriodLock(ctx, tx); err != nil {
		return err
	}
	var untilArg any
	if !until.IsZero() {
		untilArg = until
	}
	tag, err := tx.Exec(ctx, `UPDATE iap_periods SET purge_hold_until = $2 WHERE period = $1`, p, untilArg)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return notFound
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_period_log (period, action, actor, reason, hold_until) VALUES ($1, 'hold', $2, $3, $4)`,
		p, actor, reason, untilArg); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	log.Printf("iap ledger period purge hold: period=%s until=%v actor=%s", p.Format("2006-01"), untilArg, actor)
	return nil
}

// iapHoldBody는 보류 요청이다. until이 null(또는 없음)이면 보류를 푼다.
type iapHoldBody struct {
	Until  *string `json:"until"`
	Reason string  `json:"reason"`
}

// iapAdminPeriodHold는 달의 보관 삭제 보류를 걸거나 푼다. POST /admin/iap/ledger/periods/{period}/hold
//
//	본문: {"until": "YYYY-MM-DD" | null, "reason"}. 사유 필수(500자까지, 없으면 400 ledger_reason_required).
//	until은 오늘(UTC)보다 늦어야 한다(아니면 400 bad_request). null이면 보류를 푼다. 그 날까지(그 날 포함) 그 달의 분개는 보관 기간이 지나도 지우지 않는다.
//	달 줄이 없는 달(분개가 한 번도 없던 달)은 404. 응답 {"period", "holdUntil"(없으면 null)}. iap_period_log에 action=hold로 남는다
func (s *Kit) iapAdminPeriodHold(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	p, ok := iapParsePeriod(r.PathValue("period"))
	if !ok {
		return bad
	}
	var body iapHoldBody
	if err := decode(r, &body); err != nil {
		return err
	}
	reason, ok := iapPeriodBody{Reason: body.Reason}.reason()
	if !ok {
		return bad
	}
	if reason == "" {
		return errLedgerReason
	}
	var until time.Time
	var holdUntil any
	if body.Until != nil {
		t, err := time.Parse("2006-01-02", *body.Until)
		today := time.Now().UTC().Truncate(24 * time.Hour)
		if err != nil || !t.After(today) || t.Year() > 9999 {
			return bad
		}
		until, holdUntil = t, t.Format("2006-01-02")
	}
	actor, _ := s.adminName(r)
	if err := s.iapPeriodHold(r.Context(), p, until, actor, reason); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"period": p.Format("2006-01"), "holdUntil": holdUntil})
	return nil
}

// iapAdminPeriods는 달 목록과 기록이다. GET /admin/iap/ledger/periods
//
//	응답: {"timezone", "current": 지금 달, "firstOpen": 가장 이른 열린 달(없으면 null),
//	  "items": [{period, state, closedAt, closedBy, reviewedAt, reviewedBy, journals, hasSnapshot, holdUntil}] (늦은 달 먼저),
//	  "log": [{period, action, actor, reason, holdUntil, at}] (최근 200건),
//	  "closeCheck": 다음에 닫을 달의 마감 점검(없으면 null)}
//	holdUntil은 보관 삭제 보류 날짜(YYYY-MM-DD, 없으면 null).
//	closeCheck는 {period, ended, missing: {purchases, refunds, reversals, recognitions}}다. period는 가장 이른 열린 달
//	(열린 달이 없으면 가장 늦은 닫힌 달의 다음 달), ended는 그 달이 끝났는지, missing은 그 달 끝까지 일어난 일 가운데 아직 적히지 않은
//	분개 수다(마감이 같은 수로 막는다. 건강 점검의 missing*는 지금까지 전체라 다르다). 아직 안 끝난 달이면 missing은 null이다
//	마감 스냅샷은 GET /admin/iap/ledger/trial-balance?period=YYYY-MM&snapshot=1로 본다
func (s *Kit) iapAdminPeriods(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.ledgerConfig()
	if err != nil {
		return err
	}
	ctx := r.Context()
	items, err := iapAdminRows(ctx, s.DB, `SELECT to_char(p.period, 'YYYY-MM') AS period, p.state, p.closed_at AS "closedAt", p.closed_by AS "closedBy",
			p.reviewed_at AS "reviewedAt", p.reviewed_by AS "reviewedBy", (p.snapshot IS NOT NULL) AS "hasSnapshot",
			(SELECT count(*) FROM iap_journal j WHERE j.period = p.period) AS journals,
			to_char(p.purge_hold_until, 'YYYY-MM-DD') AS "holdUntil"
		FROM iap_periods p ORDER BY p.period DESC`)
	if err != nil {
		return err
	}
	logRows, err := iapAdminRows(ctx, s.DB, `SELECT id, to_char(period, 'YYYY-MM') AS period, action, actor, reason,
			to_char(hold_until, 'YYYY-MM-DD') AS "holdUntil", at
		FROM iap_period_log ORDER BY id DESC LIMIT 200`)
	if err != nil {
		return err
	}
	var firstOpen any
	var fo, lc *time.Time
	if err = s.DB.QueryRow(ctx, `SELECT min(period) FILTER (WHERE state = 'open'), max(period) FILTER (WHERE state = 'closed') FROM iap_periods`).Scan(&fo, &lc); err != nil {
		return err
	}
	if fo != nil {
		firstOpen = fo.Format("2006-01")
	}
	// 다음에 닫을 달의 마감 점검(마감 경로와 같은 계산. 그 달이 끝났을 때만 센다)
	var closeCheck any
	next := fo
	if next == nil && lc != nil {
		t := lc.AddDate(0, 1, 0)
		next = &t
	}
	if next != nil {
		cc := map[string]any{"period": next.Format("2006-01"), "ended": !s.ledgerNow().Before(cfg.monthEnd(*next)), "missing": nil}
		if cc["ended"] == true {
			missing, err := s.iapCloseCheck(ctx, s.DB, cfg, *next)
			if err != nil {
				return err
			}
			cc["missing"] = missing
		}
		closeCheck = cc
	}
	writeJSON(w, 200, map[string]any{"timezone": cfg.tz, "current": cfg.period(s.ledgerNow()).Format("2006-01"), "firstOpen": firstOpen,
		"items": items, "log": logRows, "closeCheck": closeCheck})
	return nil
}

// iapAdminTrialBalance는 한 달의 시산표다. GET /admin/iap/ledger/trial-balance?period=YYYY-MM[&snapshot=1]
//
//	통화 × 계정마다 시작 잔액, 그 달의 차변·대변, 끝 잔액(차변 − 대변). totals는 통화별 합계와 균형 여부.
//	snapshot=1이면 지금 계산하지 않고 마감할 때 남긴 시산표를 준다(닫힌 달만. 없으면 404)
func (s *Kit) iapAdminTrialBalance(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	p, ok := iapParsePeriod(q.Get("period"))
	if !ok {
		return bad
	}
	ctx := r.Context()
	switch q.Get("snapshot") {
	case "":
	case "1":
		var snap []byte
		err := s.DB.QueryRow(ctx, `SELECT snapshot FROM iap_periods WHERE period = $1 AND snapshot IS NOT NULL`, p).Scan(&snap)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		}
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write(snap)
		return nil
	default:
		return bad
	}
	tb, err := iapTrialBalanceOf(ctx, s.DB, p)
	if err != nil {
		return err
	}
	writeJSON(w, 200, tb)
	return nil
}
