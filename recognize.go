package iapkit

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
)

// 수익 인식(recognition 분개)과 구독 거래의 서비스 기간(plan.json design.ledger.postings.recognition, serviceperiod).
//
// 구독 구매는 산 때 선수수익(deferred_revenue)으로 적힌다(journal.go). 여기서 그 선수수익을 서비스 기간에 걸쳐 매출(revenue)로 옮긴다.
//   - 거래 하나와 달 하나마다 분개 하나: 차변 deferred_revenue / 대변 revenue. 멱등 키 recognition:<route>:<거래>:<YYYY-MM>
//   - 금액: N = 구매 분개가 선수수익에 적은 금액(P − V). 서비스 기간의 날짜 수(회계 시간대 기준 하루 단위)로 나눈다.
//     누적 내림: 달 m까지의 누적 인식액 C(m) = N × (그 달 끝까지의 서비스 일수) ÷ (전체 일수)를 통화의 최소 단위로 내린 값.
//     그 달의 분개 = C(m) − 이미 인식한 합. 마지막 달은 C = N이라 나머지가 거기 모이고 거래 하나의 인식 합은 정확히 N이다.
//     2월(28일, 윤년 29일)과 31일 달은 날짜 차이에서 자연히 갈린다. 28일 달과 31일 달의 금액이 다른 것이 맞는 동작이다
//   - 진행 중인 달은 인식하지 않는다. 회계 시간대로 끝난 달만 적는다. 마감과 맞추려고 골랐다(진행 중인 달의 숫자가 매일 바뀌지 않고,
//     끝난 달은 한 번 적으면 그대로다). 조사(research-ledger-open.md 3절): Stripe는 초 단위로 쌓는다. "표준"이라는 문장은 확인 못 함
//   - 환불: 되돌려지지 않은 환불 분개가 있는 거래는 인식을 멈춘다. 환불된 거래는 환불 시각 전에 끝난 달까지만 인식하고,
//     환불 분개를 적기 직전에 같은 트랜잭션에서 그 인식을 먼저 적는다(journal.go의 환불 단계). 그래서 환불 분개의 refunds R은
//     정확히 "그때까지 인식한 금액"이고, 남은 선수수익 (N − R)과 부가세 V가 되돌려진다
//   - 기간이 바뀌면(다음 갱신이 들어와 끝이 당겨짐, 유예가 풀려 끝이 정해짐) 이미 적은 달은 고치지 않는다. 다음에 끝나는 달의 분개가
//     새 기간의 누적액과의 차이를 함께 적는다(차액 분개. 음수면 차변 revenue / 대변 deferred_revenue). 마지막 달에 C = N이라 합은 늘 맞는다
//   - 닫힌 달에 귀속될 인식이 늦게 적히면(정기 처리가 멈췄던 경우, 기간의 끝을 늦게 안 경우) 다른 분개처럼 가장 이른 열린 달에
//     origin_period와 함께 적힌다(iapInsertJournal). 닫힌 달의 숫자는 바뀌지 않는다
//   - 한 번 사는 상품은 여기서 다루지 않는다(ProductRecognition이 deferred면 사람이 조정 분개로 옮긴다)

// iapServiceSlack은 다음 거래의 시작이 달력 계산의 끝보다 이만큼 넘게 늦으면, 그 사이를 결제가 비어 있던 날(결제 재시도, 계정 보류)로 보는 여유다.
// 달력 계산은 스토어마다 규칙을 따른다(iapCalendarEnd): 애플은 첫 거래의 날로 돌아가고(1/31 → 2/28 → 3/31), 구글은 줄어든 날에 머문다
// (1/31 → 2/28 → 3/28). 첫 거래를 원장에서 못 찾거나 결제 재시도 뒤 갱신일이 바뀐 애플 구독은 달력 계산이 최대 3일 이르다
// (2/28 + 1달 = 3/28, 실제 3/31). 갱신 거래의 산 시각은 만료 시각과 몇 시간 어긋날 수 있어 하루를 더 둔다
const iapServiceSlack = 4 * 24 * time.Hour

// iapLedgerRecogEvery는 정기 처리에서 수익 인식을 도는 간격이다. 끝난 달만 인식하므로 10분 늦어도 숫자는 같다.
// 환불 분개 직전의 인식은 이 간격과 관계없이 그 자리에서 돈다
const iapLedgerRecogEvery = 10 * time.Minute

// errIAPServicePeriod는 서비스 기간의 끝을 아직 모른다는 뜻이다(유예 중이고 요금제 주기도 모름 등). 인식은 끝을 알 때까지 기다린다.
var errIAPServicePeriod = errors.New("iapkit: service period end is not known yet")

// iapServiceSpan은 구독 거래 하나의 서비스 기간 [Start, End)다.
type iapServiceSpan struct {
	Start, End time.Time
	// Source는 End를 어디서 얻었는지다: next(같은 구독의 다음 거래 시작), store(스토어가 준 만료 시각),
	// extension(운영자 연장 전의 만료 시각), plan(요금제 주기로 달력 계산),
	// reported(스토어가 거래에 적어 준 서비스 기간. 시작과 끝을 모두 이것으로 쓴다)
	Source string
}

// iapLedgerChain은 거래 원장과 탈퇴 보관 테이블에서 서비스 기간에 필요한 칸만 읽는다.
const iapLedgerChain = `(SELECT id, route, transaction_id, original_id, product_id, kind, env, purchased_at, service_period_start, service_period_end FROM iap_purchases
	UNION ALL SELECT id, route, transaction_id, original_id, product_id, kind, env, purchased_at, service_period_start, service_period_end FROM iap_withdrawn_purchases)`

// iapLedgerSubs는 구독 줄이다. 탈퇴 보관 테이블보다 원래 테이블을 먼저 본다(되살아난 구독은 원래 테이블에 새 줄이 생긴다).
const iapLedgerSubs = `(SELECT 0 AS src, route, original_id, product_id, plan_id, expires_at, grace_until, latest_transaction_id FROM iap_subscriptions
	UNION ALL SELECT 1, route, original_id, product_id, plan_id, expires_at, grace_until, latest_transaction_id FROM iap_withdrawn_subscriptions)`

// iapServicePeriod는 구독 거래 하나의 서비스 기간을 준다. 수익 인식이 이 기간의 날짜 수로 N을 달마다 나눈다.
//   - 맨 먼저: 거래에 스토어가 준 기간(service_period_start, service_period_end)이 저장돼 있으면 그 기간을 그대로 쓴다(Source reported).
//     애플은 거래의 구매 시각과 만료 시각, 구글은 주문의 서비스 기간이다. 끝이 시작보다 늦을 때만 쓴다. 없으면(NULL) 아래로 추정한다
//     (키트 전의 구매, 스토어가 기간을 안 준 거래). 아래 추정은 구글 주문 조회가 실패했거나 결제 재시도로 갱신일이 밀린 구독에서 어긋날 수 있다
//   - 시작: 그 거래의 purchased_at
//   - 끝(같은 구독 (route, original_id)에 다음 거래가 있으면): 다음 거래의 purchased_at. 업그레이드로 일찍 바뀌면 거기서 잘린다.
//     다만 요금제 주기를 알고 다음 거래가 달력 계산의 끝 + iapServiceSlack보다 늦으면(결제 재시도 뒤 회복) 달력 계산의 끝에서 자른다.
//     그 사이는 대가를 받지 않은 날이다(애플 문서: 유예 중 제공한 서비스의 대가는 걷지 못한다)
//   - 끝(마지막 거래): iap_subscriptions.expires_at(스토어가 준 값). 그 구독의 최신 거래가 이 거래이고 유예 중이 아닐 때만 쓴다
//     (구글은 유예 중 expiryTime을 유예 끝까지 늘려 두므로 유예 중에는 확정하지 않는다. research-ledger-open.md 2-2)
//   - 운영자 연장(iap_extensions, 장애 보상): 연장 전의 만료 시각에서 끝낸다. 원래 결제한 기간에만 인식하고 연장한 날은 인식에 넣지 않는다
//     (조사 2-3의 권고. 스토어 문서도 Stripe 문서도 이 경우를 정하지 않았다). 다음 거래가 있는 거래에도 같다
//   - 위에서 못 정하면 iap_plans.period로 달력 계산(iapCalendarEnd). 시작은 이 거래의 산 시각이고, 거기에 1 또는 12달을 더한다.
//     이 거래는 그 구독의 직전 갱신이므로 "직전 갱신일 기준"이다. 말일을 넘기지 않는다(1/31 + 1달 = 2/28). AddDate(0, 1, 0)은 3/3을 주므로 쓰지 않는다
//     구글: 직전 갱신일 기준 그대로(공식 문서: 2월 28일로 옮겨진 뒤 계속 28일). 스토어 규칙과 어긋나는 날은 없다
//     (갱신 거래의 산 시각이 갱신 시각과 다르면 그만큼만 다르다)
//     애플: 원래 날짜로 돌아간다(공식 문서의 예: 1/30 → 2/28 → 3/30). 이 거래의 날이 그 달의 말일이고 같은 구독의 첫 거래의 날이 그보다 크면
//     첫 거래의 날(그 달에 없으면 말일)로 계산한다: 2/28 시작, 첫 거래 1/31이면 3/31. 그 밖에는 직전 갱신일 기준과 같다.
//     첫 거래는 원장(iap_purchases, 탈퇴 보관)에서 같은 original_id의 가장 이른 운영 거래다. 원장에 없거나(키트 전의 구매)
//     결제 재시도로 갱신일이 바뀐 구독은 직전 갱신일 기준으로 남아 최대 3일(2/28 → 3/28, 실제 3/31) 이르게 끝난다.
//     거꾸로 결제 재시도로 갱신일이 말일 쪽으로 당겨진 구독(첫 거래 31일, 회복 6/30)은 1일 늦게(7/31, 실제 7/30) 끝날 수 있다
//   - 그래도 못 정하면 errIAPServicePeriod(인식을 기다린다. 건강 점검의 recognitionUnknown에 센다)
//
// 확인 못 한 것: 구글 계정 보류 뒤 expiryTime의 값, 애플 연장이 그 거래의 expiresDate를 바꾸는지, 구글 주문 조회가 실패해
// 산 시각이 구독 시작일로 남은 갱신 거래(그런 거래는 다음 거래 순서가 어긋나 기간이 0일이 될 수 있고, 그러면 산 달에 모두 인식한다).
func (s *Kit) iapServicePeriod(ctx context.Context, q dbtx, route, txn string) (iapServiceSpan, error) {
	var sp iapServiceSpan
	var id int64
	var original, product, kind string
	var reportedStart, reportedEnd *time.Time
	err := q.QueryRow(ctx, `SELECT c.id, c.original_id, c.product_id, c.kind, c.purchased_at, c.service_period_start, c.service_period_end FROM `+iapLedgerChain+` c
		WHERE c.route=$1 AND c.transaction_id=$2 ORDER BY c.id LIMIT 1`, route, txn).Scan(&id, &original, &product, &kind, &sp.Start, &reportedStart, &reportedEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return sp, errIAPServicePeriod // 원장 줄이 없다(보관 기간이 지나 지워짐 등)
	}
	if err != nil {
		return sp, err
	}
	if kind != "subscription" {
		return sp, errors.New("iapkit: service period is only for subscriptions")
	}
	if reportedStart != nil && reportedEnd != nil && reportedEnd.After(*reportedStart) {
		return iapServiceSpan{Start: *reportedStart, End: *reportedEnd, Source: "reported"}, nil
	}
	// 구독 줄(최신 거래, 만료 시각, 유예, 요금제)
	var hasSub bool
	var expires time.Time
	var grace *time.Time
	var latest, subProduct, subPlan string
	err = q.QueryRow(ctx, `SELECT s.expires_at, s.grace_until, coalesce(s.latest_transaction_id, ''), s.product_id, s.plan_id FROM `+iapLedgerSubs+` s
		WHERE s.route=$1 AND s.original_id=$2 ORDER BY s.src LIMIT 1`, route, original).Scan(&expires, &grace, &latest, &subProduct, &subPlan)
	switch {
	case err == nil:
		hasSub = true
	case !errors.Is(err, pgx.ErrNoRows):
		return sp, err
	}
	// 달력 계산의 끝(요금제 주기를 알 때)
	plan := ""
	if hasSub && subProduct == product {
		plan = subPlan
	}
	months, err := iapPlanMonths(ctx, q, route, product, plan)
	if err != nil {
		return sp, err
	}
	var calEnd time.Time
	if months > 0 {
		// 달력 계산은 회계 시간대의 날짜로 한다(UTC로 하면 서울 1월 31일 아침이 UTC 1월 30일이라 끝이 2월 28일 아침이 아니게 된다)
		loc := time.UTC
		if cfg, err := s.ledgerConfig(); err == nil {
			loc = cfg.loc
		}
		var first time.Time
		if route == "apple" {
			// 애플만: 같은 구독의 첫 거래(원장에서 읽기만 한다)
			var at *time.Time
			if err = q.QueryRow(ctx, `SELECT min(c.purchased_at) FROM `+iapLedgerChain+` c WHERE c.route=$1 AND c.original_id=$2 AND c.env='production'`,
				route, original).Scan(&at); err != nil {
				return sp, err
			}
			if at != nil {
				first = at.In(loc)
			}
		}
		calEnd = iapCalendarEnd(route, sp.Start.In(loc), first, months)
	}
	// 연장 전의 만료 시각(이 거래의 기간 안에서 처음 한 연장)
	extendedFrom := func(before time.Time) (time.Time, error) {
		var at *time.Time
		err := q.QueryRow(ctx, `SELECT min(expires_before) FROM iap_extensions WHERE route=$1 AND original_id=$2 AND done_at IS NOT NULL
			AND expires_before > $3 AND expires_before < $4`, route, original, sp.Start, before).Scan(&at)
		if err != nil || at == nil {
			return time.Time{}, err
		}
		return *at, nil
	}
	var next time.Time
	err = q.QueryRow(ctx, `SELECT c.purchased_at FROM `+iapLedgerChain+` c
		WHERE c.route=$1 AND c.original_id=$2 AND c.env='production' AND (c.purchased_at, c.id) > ($3, $4)
		ORDER BY c.purchased_at, c.id LIMIT 1`, route, original, sp.Start, id).Scan(&next)
	switch {
	case err == nil:
		sp.End, sp.Source = next, "next"
		if ext, err := extendedFrom(next); err != nil {
			return sp, err
		} else if !ext.IsZero() {
			sp.End, sp.Source = ext, "extension"
		}
		if !calEnd.IsZero() && sp.End.After(calEnd.Add(iapServiceSlack)) {
			sp.End, sp.Source = calEnd, "plan"
		}
		return sp, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return sp, err
	}
	if hasSub && grace == nil && (latest == "" || latest == txn) && expires.After(sp.Start) {
		sp.End, sp.Source = expires, "store"
		if ext, err := extendedFrom(expires); err != nil {
			return sp, err
		} else if !ext.IsZero() {
			sp.End, sp.Source = ext, "extension"
		}
		return sp, nil
	}
	if !calEnd.IsZero() {
		sp.End, sp.Source = calEnd, "plan"
		return sp, nil
	}
	return sp, errIAPServicePeriod
}

// iapCalendarEnd는 요금제 주기로 계산한 서비스 기간의 끝이다(스토어 값이 없을 때만 쓴다). start는 이 거래의 시작(회계 시간대),
// first는 같은 구독의 첫 거래(애플만, 모르면 zero).
//   - 구글과 그 밖: iapAddMonthsClamped(start, months). 직전 갱신일 기준(줄어든 날에 머문다)
//   - 애플: start가 그 달의 말일이고 first의 날이 더 크면 first의 날로 돌아간다(그 달에 없으면 말일). 시각은 start의 시각
func iapCalendarEnd(route string, start, first time.Time, months int) time.Time {
	end := iapAddMonthsClamped(start, months)
	if route != "apple" || first.IsZero() {
		return end
	}
	y, m, d := start.Date()
	lastOfStart := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
	anchor := first.Day()
	if d != lastOfStart || anchor <= d {
		return end
	}
	ey, em, _ := end.Date()
	if last := time.Date(ey, em+1, 0, 0, 0, 0, 0, time.UTC).Day(); anchor > last {
		anchor = last
	}
	return time.Date(ey, em, anchor, end.Hour(), end.Minute(), end.Second(), end.Nanosecond(), end.Location())
}

// iapPlanMonths는 요금제 주기를 달 수로 준다(month 1, year 12, 모르면 0). 같은 요금제가 없으면 요금제 이름이 빈 줄(애플),
// 그것도 없으면 그 상품의 요금제들이 모두 같은 주기일 때 그 주기를 쓴다.
func iapPlanMonths(ctx context.Context, q dbtx, route, product, plan string) (int, error) {
	rows, err := q.Query(ctx, `SELECT plan_id, period FROM iap_plans WHERE route=$1 AND product_id=$2`, route, product)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	periods := map[string]string{}
	distinct := map[string]bool{}
	for rows.Next() {
		var id, period string
		if err = rows.Scan(&id, &period); err != nil {
			return 0, err
		}
		periods[id] = period
		distinct[period] = true
	}
	if err = rows.Err(); err != nil {
		return 0, err
	}
	period, ok := periods[plan]
	if !ok {
		period, ok = periods[""]
	}
	if !ok && len(distinct) == 1 {
		for p := range distinct {
			period = p
		}
	}
	switch period {
	case "month":
		return 1, nil
	case "year":
		return 12, nil
	}
	return 0, nil
}

// iapCivilDate는 그 시각의 회계 시간대 날짜를 UTC 자정으로 준다(날짜끼리 빼면 정확히 24시간의 배수다).
func iapCivilDate(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

func iapDaysBetween(a, b time.Time) int { return int(b.Sub(a) / (24 * time.Hour)) }

// monthEnd는 달 m(1일, UTC 자정)이 회계 시간대에서 끝나는 순간(다음 달 1일 0시)이다.
func (c *iapLedgerConfig) monthEnd(m time.Time) time.Time {
	return time.Date(m.Year(), m.Month()+1, 1, 0, 0, 0, 0, c.loc)
}

// iapRecognized는 누적 인식액 C = n × through ÷ days를 통화의 최소 단위(unit)로 내린다. through가 days 이상이면 정확히 n이다.
// 곱이 int64를 넘을 수 있어(가격 상한 1e15 × 일수) 128비트로 곱한다.
func iapRecognized(n int64, through, days int, unit int64) int64 {
	if days <= 0 || through >= days {
		return n
	}
	if through <= 0 || n <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(n), uint64(through))
	q, _ := bits.Div64(hi, lo, uint64(days)*uint64(unit)) // 몫 < n이라 넘치지 않는다
	return int64(q) * unit
}

// iapRecogEntry는 인식 분개 하나(달 하나)다.
type iapRecogEntry struct {
	Month   time.Time // 달의 1일(UTC 자정)
	Amount  int64     // 음수면 차액을 되돌린다
	Through int       // 그 달 끝까지의 서비스 일수
}

// iapRecognitionSchedule은 인식할 달과 금액을 계산한다(DB를 보지 않는 순수 계산. 속성 시험이 직접 부른다).
//   - n: 인식할 전체 금액, posted: 이미 인식한 합, first: 이번에 볼 첫 달(이미 적은 마지막 달의 다음 달, 없으면 시작 달)
//   - limit: 이 순간까지 끝난 달만(zero면 끝까지, 앞으로의 일정)
//
// 기간이 0일 이하(같은 날 다음 거래)면 시작 달에 모두 인식한다.
func (c *iapLedgerConfig) iapRecognitionSchedule(sp iapServiceSpan, n, posted int64, currency string, first, limit time.Time) (days int, out []iapRecogEntry) {
	start, end := iapCivilDate(sp.Start, c.loc), iapCivilDate(sp.End, c.loc)
	days = iapDaysBetween(start, end)
	unit := iapCurrencyUnit(currency)
	if m := c.period(sp.Start); first.Before(m) {
		first = m
	}
	running := posted
	for i, m := 0, first; i < 1200; i, m = i+1, m.AddDate(0, 1, 0) {
		if !limit.IsZero() && c.monthEnd(m).After(limit) {
			break
		}
		through := iapDaysBetween(start, m.AddDate(0, 1, 0))
		cum := iapRecognized(n, through, days, unit)
		if amt := cum - running; amt != 0 {
			out = append(out, iapRecogEntry{Month: m, Amount: amt, Through: min(max(through, 0), max(days, 0))})
			running = cum
		}
		if cum == n {
			break
		}
	}
	return days, out
}

// iapRecogPlan은 거래 하나의 인식 계획이다.
type iapRecogPlan struct {
	OK             bool // 인식할 구독 거래다(구매 분개가 있고 선수수익 N > 0, 되돌려지지 않은 환불 없음)
	Unknown        bool // 서비스 기간의 끝을 아직 모른다
	Revoked        bool // 환불됐는데 환불 분개는 아직 없다(환불 시각 전에 끝난 달까지만 인식)
	N, Posted      int64
	Span           iapServiceSpan
	Days           int
	ProductID      string
	Country        string
	Currency       string
	PurchasePeriod time.Time // 구매 분개의 달(결제한 달)
	Entries        []iapRecogEntry
}

// Remaining은 아직 인식하지 않은 선수수익(N − 인식한 합)이다. 그 거래의 deferred_revenue 대변 잔액과 같다.
func (p iapRecogPlan) Remaining() int64 { return p.N - p.Posted }

// iapRecognitionPlan은 거래 하나에서 limit까지 끝난 달의 인식 분개를 계산한다(넣지는 않는다). limit이 zero면 남은 일정 전부.
func (s *Kit) iapRecognitionPlan(ctx context.Context, q dbtx, cfg *iapLedgerConfig, route, txn string, limit time.Time) (iapRecogPlan, error) {
	var p iapRecogPlan
	var pkind string
	var country *string
	err := q.QueryRow(ctx, `SELECT coalesce(j.product_id, ''), coalesce(j.purchase_kind, ''), j.country, j.currency, j.period,
			coalesce(sum(l.credit_milli - l.debit_milli) FILTER (WHERE l.account = 'deferred_revenue'), 0)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id WHERE j.event_key = $1
		GROUP BY j.id`, iapPurchaseKey(route, txn)).Scan(&p.ProductID, &pkind, &country, &p.Currency, &p.PurchasePeriod, &p.N)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if country != nil {
		p.Country = *country
	}
	if pkind != "subscription" || p.N <= 0 {
		return p, nil
	}
	if _, open, err := iapTxnRefunds(ctx, q, route, txn); err != nil || open != 0 {
		return p, err // 환불 분개가 선수수익을 0으로 만들었다. 되돌려지면 다시 인식한다
	}
	var last *time.Time
	if err = q.QueryRow(ctx, `SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint, max(j.occurred_at)
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
		WHERE j.route=$1 AND j.transaction_id=$2 AND j.kind='recognition' AND l.account='deferred_revenue'`, route, txn).Scan(&p.Posted, &last); err != nil {
		return p, err
	}
	p.OK = true
	cur, ok, err := iapLedgerReread(ctx, q, route, txn)
	if err != nil {
		return p, err
	}
	if ok && cur.State == "revoked" && cur.RevokedAt != nil {
		p.Revoked = true
		if limit.IsZero() || cur.RevokedAt.Before(limit) {
			limit = *cur.RevokedAt
		}
	}
	p.Span, err = s.iapServicePeriod(ctx, q, route, txn)
	if errors.Is(err, errIAPServicePeriod) {
		p.Unknown = true
		return p, nil
	}
	if err != nil {
		return p, err
	}
	var first time.Time
	if last != nil {
		first = cfg.period(*last).AddDate(0, 1, 0) // 이미 적은 마지막 달의 다음 달부터(적은 달은 고치지 않는다)
	}
	p.Days, p.Entries = cfg.iapRecognitionSchedule(p.Span, p.N, p.Posted, p.Currency, first, limit)
	return p, nil
}

func iapRecognitionKey(route, txn string, m time.Time) string {
	return "recognition:" + route + ":" + txn + ":" + m.Format("2006-01")
}

// iapPostRecognition은 거래 하나의 끝난 달 인식 분개를 넣는다(부르는 쪽의 트랜잭션, 그 거래의 장부 잠금 안에서). 넣은 수를 준다.
func (s *Kit) iapPostRecognition(ctx context.Context, tx pgx.Tx, cfg *iapLedgerConfig, route, txn string, now time.Time) (int, error) {
	p, err := s.iapRecognitionPlan(ctx, tx, cfg, route, txn, now)
	if err != nil || !p.OK {
		return 0, err
	}
	n := 0
	for _, e := range p.Entries {
		lines := []iapJournalLine{{Account: "deferred_revenue", Debit: e.Amount}, {Account: "revenue", Credit: e.Amount}}
		memo := fmt.Sprintf("service %s~%s %dd (%s), through %dd", iapCivilDate(p.Span.Start, cfg.loc).Format("2006-01-02"),
			iapCivilDate(p.Span.End, cfg.loc).Format("2006-01-02"), p.Days, p.Span.Source, e.Through)
		if e.Amount < 0 {
			lines = []iapJournalLine{{Account: "revenue", Debit: -e.Amount}, {Account: "deferred_revenue", Credit: -e.Amount}}
			memo += ", true-up"
		}
		_, posted, err := s.iapInsertJournal(ctx, tx, iapJournalEntry{
			Key: iapRecognitionKey(route, txn, e.Month), Kind: "recognition",
			Route: route, TransactionID: txn, ProductID: p.ProductID, PurchaseKind: "subscription",
			Country: p.Country, Currency: p.Currency, OccurredAt: cfg.monthEnd(e.Month).Add(-time.Second), Memo: memo, Lines: lines,
		})
		if err != nil {
			return n, err
		}
		if posted {
			n++
		}
	}
	return n, nil
}

// iapRecogCandidates는 인식할 것이 남은 구독 거래다: 그 거래의 선수수익 잔액이 0이 아니다(다 인식했거나 환불되면 0).
// 구매 분개를 (route, transaction_id) 순으로 색인(iap_journal_txn_idx)을 따라 읽고 거래마다 잔액을 본다(keyset, LIMIT에서 멈춘다).
//
// $4, $5가 있으면(끝난 달만 볼 때) 끝난 달이 남았을 수 있는 거래만 고른다. 인식은 이미 적은 마지막 달의 다음 달(없으면 산 달)부터
// 끝난 달까지만 적으므로 그런 달이 없는 거래는 볼 필요가 없다:
//   - 인식 분개가 없으면 산 시각이 $4(limit이 든 달의 1일 0시, 회계 시간대)보다 앞
//   - 있으면 마지막 인식 분개의 시각(그 달 끝 − 1초)이 $5(그 앞 달의 1일 0시)보다 앞
//
// 이 거름은 넓은 쪽이다(환불 시각이 limit을 더 줄여도 걸러지지 않는다). 앞에는 이 거름이 없어, 진행 중인 달만 남은 거래(살아 있는 구독마다
// 하나)의 서비스 기간과 일정을 10분마다 모두 다시 계산했다. 구독 5만 개(로컬 PostgreSQL)에서 할 일이 없는 인식 한 번이 26초,
// 건강 점검이 23초였고, 장부 단계의 30초를 넘기면 늘 처음부터 다시 해 뒤쪽 거래가 인식되지 않을 수 있었다(K4에서 잼)
const iapRecogCandidates = `SELECT p.route, p.transaction_id FROM iap_journal p
	CROSS JOIN LATERAL (SELECT sum(l.credit_milli - l.debit_milli) AS remaining, max(j.occurred_at) FILTER (WHERE j.kind = 'recognition') AS last_recog
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
		WHERE j.route = p.route AND j.transaction_id = p.transaction_id AND l.account = 'deferred_revenue') b
	WHERE p.kind = 'purchase' AND p.purchase_kind = 'subscription' AND p.transaction_id IS NOT NULL
	  AND (p.route, p.transaction_id) > ($1, $2) AND b.remaining <> 0
	  AND ($4::timestamptz IS NULL OR coalesce(b.last_recog < $5::timestamptz, p.occurred_at < $4::timestamptz))
	ORDER BY p.route, p.transaction_id LIMIT $3`

// iapRecogCursor는 인식 후보를 도는 자리다((route, transaction_id) 순, 이 값 다음부터). 빈 값이면 처음부터다.
type iapRecogCursor struct{ Route, Txn string }

// recogDueBounds는 limit까지 끝난 달만 볼 때의 거름 경계다(iapRecogCandidates의 $4, $5): limit이 든 달의 1일 0시와 그 앞 달의 1일 0시(회계 시간대).
func (c *iapLedgerConfig) recogDueBounds(limit time.Time) []any {
	l := limit.In(c.loc)
	return []any{time.Date(l.Year(), l.Month(), 1, 0, 0, 0, 0, c.loc), time.Date(l.Year(), l.Month()-1, 1, 0, 0, 0, 0, c.loc)}
}

// iapEachRecogCandidate는 from 다음의 인식 후보마다 fn을 부른다. due가 nil이면 모든 후보, 있으면 recogDueBounds의 거름을 쓴다.
// max가 0보다 크면 그만큼만 본다. 마지막으로 끝까지 본 후보(다음에 이어서 할 자리)와 후보를 다 봤는지(done)를 준다.
// ctx가 끝나 fn이 중간에 끊긴 후보는 자리에 넣지 않는다(다음에 다시 본다). fn이 오류를 주면 멈춘다.
func iapEachRecogCandidate(ctx context.Context, q dbtx, from iapRecogCursor, due []any, max int, fn func(route, txn string) error) (iapRecogCursor, bool, error) {
	var dueCur, duePrev any
	if len(due) == 2 {
		dueCur, duePrev = due[0], due[1]
	}
	cur, seen := from, 0
	for ctx.Err() == nil {
		page := iapLedgerBatch
		if max > 0 && max-seen < page {
			page = max - seen
		}
		rows, err := q.Query(ctx, iapRecogCandidates, cur.Route, cur.Txn, page, dueCur, duePrev)
		if err != nil {
			return cur, false, err
		}
		var list []iapRecogCursor
		for rows.Next() {
			var r iapRecogCursor
			if err = rows.Scan(&r.Route, &r.Txn); err != nil {
				rows.Close()
				return cur, false, err
			}
			list = append(list, r)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return cur, false, err
		}
		for _, r := range list {
			if err = fn(r.Route, r.Txn); err != nil {
				return cur, false, err
			}
			if ctx.Err() != nil {
				return cur, false, ctx.Err()
			}
			cur = r
			seen++
		}
		if len(list) < page {
			return cur, true, nil
		}
		if max > 0 && seen >= max {
			return cur, false, nil
		}
	}
	return cur, false, ctx.Err()
}

// ledgerNow는 장부가 보는 지금 시각이다(시험은 ledgerClock으로 바꾼다).
func (s *Kit) ledgerNow() time.Time {
	if s.ledgerClock != nil {
		return s.ledgerClock()
	}
	return time.Now()
}

// iapLedgerRecognize는 끝난 달의 수익 인식 분개를 처음부터 끝까지 채운다(마감 전 따라잡기). 다시 돌려도 안전하다.
// 넣은 분개 수와 첫 실패를 준다(한 거래의 실패는 세고 넘어간다).
func (s *Kit) iapLedgerRecognize(ctx context.Context) (int, error) {
	posted, _, _, err := s.iapLedgerRecognizeFrom(ctx, iapRecogCursor{}, 0)
	return posted, err
}

// iapLedgerRecognizeFrom은 from 다음의 후보부터 인식한다(max > 0이면 그만큼만). 정기 처리는 한 바퀴의 시간 안에 다 못 하면
// 돌려받은 자리(next)를 들고 있다가 다음 바퀴에 이어서 한다(done이 될 때까지). 처음부터 다시 하면 시간 안에 늘 앞쪽 후보만 보고
// 뒤쪽 거래(예: apple 뒤의 google)는 인식되지 않는다(K4에서 찾은 문제).
func (s *Kit) iapLedgerRecognizeFrom(ctx context.Context, from iapRecogCursor, max int) (posted int, next iapRecogCursor, done bool, err error) {
	cfg, err := s.ledgerConfig()
	if err != nil {
		return 0, from, false, err
	}
	now := s.ledgerNow()
	var firstErr error
	next, done, err = iapEachRecogCandidate(ctx, s.DB, from, cfg.recogDueBounds(now), max, func(route, txn string) error {
		var n int
		_, err := s.iapLedgerTx(ctx, route, txn, func(tx pgx.Tx) (bool, error) {
			var e error
			n, e = s.iapPostRecognition(ctx, tx, cfg, route, txn, now)
			return n > 0, e
		})
		if err != nil {
			if ctx.Err() == nil && firstErr == nil {
				firstErr = fmt.Errorf("recognition route=%s: %w", route, err)
			}
			return nil
		}
		posted += n
		return nil
	})
	if err != nil && ctx.Err() == nil && firstErr == nil {
		firstErr = err
	}
	return posted, next, done, firstErr
}

// iapRecogStatus는 인식이 밀린 정도다(건강 점검, 마감 확인).
type iapRecogStatus struct {
	Due      int // 끝난 달인데 인식 분개가 아직 없는 거래
	DueStale int // 그 가운데 가장 이른 밀린 달이 staleBefore보다 먼저 끝난 거래
	Unknown  int // 끝난 달이 있는데 서비스 기간의 끝을 몰라 인식을 기다리는 거래
}

// iapRecognitionStatus는 limit까지 끝난 달 가운데 인식되지 않은 것이 있는 거래를 센다(끝난 달이 남았을 수 있는 후보만 본다).
func (s *Kit) iapRecognitionStatus(ctx context.Context, q dbtx, cfg *iapLedgerConfig, limit, staleBefore time.Time) (iapRecogStatus, error) {
	var st iapRecogStatus
	_, _, err := iapEachRecogCandidate(ctx, q, iapRecogCursor{}, cfg.recogDueBounds(limit), 0, func(route, txn string) error {
		p, err := s.iapRecognitionPlan(ctx, q, cfg, route, txn, limit)
		if err != nil {
			return err
		}
		switch {
		case !p.OK:
		case p.Unknown:
			st.Unknown++
		case len(p.Entries) > 0:
			st.Due++
			if !cfg.monthEnd(p.Entries[0].Month).After(staleBefore) {
				st.DueStale++
			}
		}
		return nil
	})
	return st, err
}

// iapDeferredCell은 이연수익 표의 칸 하나다(결제한 달 × 인식하는 달, 통화별).
type iapDeferredCell struct {
	Currency       string `json:"currency"`
	PurchasePeriod string `json:"purchasePeriod"` // 구매 분개의 달
	Month          string `json:"month"`          // 인식하는 달
	Amount         int64  `json:"amountMilli"`
	Due            bool   `json:"due,omitempty"` // 일정에서: 이미 끝난 달인데 아직 적히지 않았다(다음 정기 처리가 적는다)
}

// iapDeferredRemain은 통화별 남은 선수수익의 내역이다. balance = scheduled + unscheduled + other.
type iapDeferredRemain struct {
	Currency    string `json:"currency"`
	Balance     int64  `json:"balanceMilli"`     // 장부의 deferred_revenue 대변 잔액(모든 분개)
	Scheduled   int64  `json:"scheduledMilli"`   // 구독 거래에서 앞으로 인식될 일정의 합(schedule의 합)
	Unscheduled int64  `json:"unscheduledMilli"` // 구독 거래인데 일정을 아직 못 정한 것(기간의 끝을 모름, 환불 분개를 기다림)
	Other       int64  `json:"otherMilli"`       // 구독 거래가 아닌 선수수익(한 번 사는 상품의 deferred 설정, 조정 분개)
	Unknown     int    `json:"unknownCount"`     // 기간의 끝을 모르는 구독 거래 수
}

// iapDeferredSchedule은 인식할 것이 남은 구독 거래마다 남은 일정을 펴서 결제한 달 × 인식하는 달로 모은다.
func (s *Kit) iapDeferredSchedule(ctx context.Context, q dbtx, cfg *iapLedgerConfig, now time.Time) ([]iapDeferredCell, map[string]*iapDeferredRemain, error) {
	cells := map[[3]string]*iapDeferredCell{}
	remain := map[string]*iapDeferredRemain{}
	get := func(cur string) *iapDeferredRemain {
		r := remain[cur]
		if r == nil {
			r = &iapDeferredRemain{Currency: cur}
			remain[cur] = r
		}
		return r
	}
	_, _, err := iapEachRecogCandidate(ctx, q, iapRecogCursor{}, nil, 0, func(route, txn string) error {
		p, err := s.iapRecognitionPlan(ctx, q, cfg, route, txn, time.Time{})
		if err != nil || !p.OK {
			return err
		}
		r := get(p.Currency)
		left := p.Remaining()
		if p.Unknown {
			r.Unknown++
		}
		for _, e := range p.Entries {
			k := [3]string{p.Currency, p.PurchasePeriod.Format("2006-01"), e.Month.Format("2006-01")}
			c := cells[k]
			if c == nil {
				c = &iapDeferredCell{Currency: k[0], PurchasePeriod: k[1], Month: k[2]}
				cells[k] = c
			}
			c.Amount += e.Amount
			c.Due = c.Due || !cfg.monthEnd(e.Month).After(now)
			r.Scheduled += e.Amount
			left -= e.Amount
		}
		r.Unscheduled += left
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	out := make([]iapDeferredCell, 0, len(cells))
	for _, c := range cells {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Currency != b.Currency {
			return a.Currency < b.Currency
		}
		if a.PurchasePeriod != b.PurchasePeriod {
			return a.PurchasePeriod < b.PurchasePeriod
		}
		return a.Month < b.Month
	})
	return out, remain, nil
}
