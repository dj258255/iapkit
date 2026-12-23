package iapkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/bits"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dj258255/iapkit/iap"
)

// 수익 인식(recognize.go), 마감(period.go), 장부 조회(admin_journal.go) 시험은 스키마를 따로 만들어 돈다.
// 마감은 "앞 달이 모두 닫혀 있어야" 하고 인식과 마감 확인은 장부 전체를 보므로, 다른 시험의 거래와 달이 섞이면 안 된다.

var ledgerSeoul = func() *time.Location {
	l, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		panic(err)
	}
	return l
}()

// kst는 "2006-01-02 15:04" 모양의 서울 시각이다.
func kst(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, ledgerSeoul)
	if err != nil {
		panic(err)
	}
	return t
}

type ledgerEnv struct {
	t    *testing.T
	ctx  context.Context
	db   *pgxpool.Pool
	k    *Kit
	h    http.Handler
	user int64
	now  time.Time
}

// newLedgerEnv는 따로 만든 스키마 위의 키트다. 시간대는 서울, 한국 부가세 10%. 장부의 지금 시각은 e.now다.
func newLedgerEnv(t *testing.T, now string) *ledgerEnv {
	t.Helper()
	ctx, db := iapSchemaDB(t, "ledger")
	if _, err := db.Exec(ctx, "CREATE TABLE users (id BIGSERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now())"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db, WithModules(AllModules...)); err != nil {
		t.Fatal(err)
	}
	e := &ledgerEnv{t: t, ctx: ctx, db: db, now: kst(now)}
	e.k = iapTestKit(db, WithAccounting(Accounting{Timezone: "Asia/Seoul", VATRates: map[string]int{"KR": 1000}}))
	e.k.IAP = map[iap.Route]iap.Store{iap.RouteApple: &iap.Fake{R: iap.RouteApple, App: "com.example.app", Purchases: map[string]iap.Purchase{}}}
	e.k.ledgerClock = func() time.Time { return e.now }
	e.k.AdminName = func(r *http.Request) string { return r.Header.Get("X-Admin-Name") }
	e.h = e.k.Handler()
	t.Setenv("ADMIN_TOKEN", "ledger-admin")
	e.user = iapTestUser(t, ctx, db)
	return e
}

// lb는 원장에 넣는 거래다. 빈 칸은 기본값(애플, 구독, 상품 ledger.monthly, KR, KRW, 11000원).
type lb struct {
	route, txn, original, kind, product, country, currency string
	price                                                  int64
	at, revoked                                            string // 서울 시각
}

func (e *ledgerEnv) buy(b lb) {
	e.t.Helper()
	def := func(v *string, d string) {
		if *v == "" {
			*v = d
		}
	}
	def(&b.route, "apple")
	def(&b.kind, "subscription")
	def(&b.product, "ledger.monthly")
	def(&b.country, "KR")
	def(&b.currency, "KRW")
	def(&b.original, b.txn)
	if b.price == 0 {
		b.price = 11_000_000
	}
	state, revoked := "paid", any(nil)
	if b.revoked != "" {
		state, revoked = "revoked", kst(b.revoked)
	}
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_purchases(route, transaction_id, original_id, user_id, product_id, kind, env, state, purchased_at, revoked_at, currency, price_milli, country)
		VALUES($1, $2, $3, $4, $5, $6, 'production', $7, $8, $9, $10, $11, $12)`,
		b.route, b.txn, b.original, e.user, b.product, b.kind, state, kst(b.at), revoked, b.currency, b.price, b.country); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ledgerEnv) revoke(txn, at string) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET state='revoked', revoked_at=$2, updated_at=now() WHERE transaction_id=$1`, txn, kst(at)); err != nil {
		e.t.Fatal(err)
	}
}

// sub는 구독 줄을 넣거나 고친다. grace가 비어 있지 않으면 유예 중이다.
func (e *ledgerEnv) sub(original, product, expires, grace, latest string) {
	e.t.Helper()
	var g any
	if grace != "" {
		g = kst(grace)
	}
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, plan_id, env, state, expires_at, grace_until, auto_renew, latest_transaction_id)
		VALUES('apple', $1, $2, $3, '', 'production', 'paid', $4, $5, true, nullif($6, ''))
		ON CONFLICT (route, original_id) DO UPDATE SET expires_at=EXCLUDED.expires_at, grace_until=EXCLUDED.grace_until, latest_transaction_id=EXCLUDED.latest_transaction_id`,
		original, e.user, product, kst(expires), g, latest); err != nil {
		e.t.Fatal(err)
	}
}

// plan은 상품의 요금제 주기를 등록한다(month | year).
func (e *ledgerEnv) plan(product, period string) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_products(route, product_id, kind, entitlement, units) VALUES('apple', $1, 'subscription', 'plus', NULL) ON CONFLICT DO NOTHING;`, product); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_plans(route, product_id, plan_id, period) VALUES('apple', $1, '', $2)
		ON CONFLICT (route, product_id, plan_id) DO UPDATE SET period=EXCLUDED.period`, product, period); err != nil {
		e.t.Fatal(err)
	}
}

// fill은 채우기와 수익 인식을 돈다. 실패하면 시험 실패다.
func (e *ledgerEnv) fill() {
	e.t.Helper()
	if res, err := e.k.iapLedgerFill(e.ctx); err != nil {
		e.t.Fatalf("채우기: %v %+v", err, res)
	}
	if _, err := e.k.iapLedgerRecognize(e.ctx); err != nil {
		e.t.Fatalf("수익 인식: %v", err)
	}
}

// recog는 거래의 인식 분개를 달(인식한 달, 서울)마다 금액으로 준다.
func (e *ledgerEnv) recog(txn string) map[string]int64 {
	e.t.Helper()
	rows, err := e.db.Query(e.ctx, `SELECT to_char(j.occurred_at AT TIME ZONE 'Asia/Seoul', 'YYYY-MM'), sum(l.debit_milli - l.credit_milli)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id
		WHERE j.transaction_id=$1 AND j.kind='recognition' AND l.account='deferred_revenue' GROUP BY 1`, txn)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var m string
		var v int64
		if err = rows.Scan(&m, &v); err != nil {
			e.t.Fatal(err)
		}
		out[m] = v
	}
	return out
}

// balance는 거래 하나의 계정 잔액(차변 − 대변)이다.
func (e *ledgerEnv) balance(txn, account string) int64 {
	e.t.Helper()
	var v int64
	if err := e.db.QueryRow(e.ctx, `SELECT coalesce(sum(l.debit_milli - l.credit_milli), 0)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id
		WHERE j.transaction_id=$1 AND l.account=$2`, txn, account).Scan(&v); err != nil {
		e.t.Fatal(err)
	}
	return v
}

// do는 운영자 요청을 보낸다. name은 X-Admin-Name(Kit.AdminName)이다.
func (e *ledgerEnv) do(method, path, name string, body any) (int, map[string]any, string) {
	e.t.Helper()
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	req.Header.Set("X-Admin-Token", "ledger-admin")
	if name != "" {
		req.Header.Set("X-Admin-Name", name)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func sameMonths(got, want map[string]int64) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// 날짜 수 배분: 28일 달과 31일 달의 인식액이 다르고, 거래 하나의 합은 정확히 N이다
func TestLedgerRecognitionScheduleDays(t *testing.T) {
	cfg, _ := buildLedgerConfig(Accounting{Timezone: "Asia/Seoul"})
	sched := func(start, end string, n int64, cur string) map[string]int64 {
		days, list := cfg.iapRecognitionSchedule(iapServiceSpan{Start: kst(start), End: kst(end)}, n, 0, cur, time.Time{}, time.Time{})
		out := map[string]int64{}
		var sum int64
		for _, e := range list {
			out[e.Month.Format("2006-01")] = e.Amount
			sum += e.Amount
		}
		if sum != n {
			t.Fatalf("%s~%s(%d일): 합 %d, 기대 %d", start, end, days, sum, n)
		}
		return out
	}
	// 2월 1일 ~ 4월 1일(59일)에 59000원: 2월 28000원, 3월 31000원
	if got := sched("2031-02-01 00:00", "2031-04-01 00:00", 59_000_000, "KRW"); !sameMonths(got, map[string]int64{"2031-02": 28_000_000, "2031-03": 31_000_000}) {
		t.Fatalf("28일 달과 31일 달: %v", got)
	}
	// 윤년: 2032년 2월 1일 ~ 4월 1일(60일)에 60000원: 2월 29000원
	if got := sched("2032-02-01 09:00", "2032-04-01 09:00", 60_000_000, "KRW"); !sameMonths(got, map[string]int64{"2032-02": 29_000_000, "2032-03": 31_000_000}) {
		t.Fatalf("윤년 2월: %v", got)
	}
	// 1월 31일에 산 월 구독(2월 28일까지 28일), 10000원: 1월 1일분 357원(원 단위 내림), 나머지는 2월
	if got := sched("2031-01-31 10:00", "2031-02-28 10:00", 10_000_000, "KRW"); !sameMonths(got, map[string]int64{"2031-01": 357_000, "2031-02": 9_643_000}) {
		t.Fatalf("1월 31일 시작: %v", got)
	}
	// 시각은 서울 날짜로 내려 센다: 서울 1월 31일 23:30(UTC로는 14:30)도 1월 31일이다
	if got := sched("2031-01-31 23:30", "2031-02-28 23:30", 28_000_000, "KRW"); got["2031-01"] != 1_000_000 {
		t.Fatalf("서울 날짜: %v", got)
	}
	// 센트 통화는 센트로 내린다(9.99달러 30일, 1월 10일 시작 → 1월 22일분 7.32달러)
	if got := sched("2031-01-10 00:00", "2031-02-09 00:00", 9_990, "USD"); got["2031-01"] != 7_320 || got["2031-02"] != 2_670 {
		t.Fatalf("센트: %v", got)
	}
	// 기간이 0일(같은 날 다음 거래)이면 시작 달에 모두
	if got := sched("2031-05-03 10:00", "2031-05-03 18:00", 5_000_000, "KRW"); !sameMonths(got, map[string]int64{"2031-05": 5_000_000}) {
		t.Fatalf("0일 기간: %v", got)
	}
	// 이미 인식한 것이 새 누적액보다 많으면(기간이 늘어남) 다음 달에 음수 차액을 적는다
	_, list := cfg.iapRecognitionSchedule(iapServiceSpan{Start: kst("2031-01-01 00:00"), End: kst("2031-03-01 00:00")}, 59_000_000, 40_000_000, "KRW",
		time.Date(2031, 2, 1, 0, 0, 0, 0, time.UTC), time.Time{})
	if len(list) != 1 || list[0].Amount != 19_000_000 {
		t.Fatalf("차액: %+v", list)
	}
	_, list = cfg.iapRecognitionSchedule(iapServiceSpan{Start: kst("2031-01-01 00:00"), End: kst("2031-04-01 00:00")}, 90_000_000, 40_000_000, "KRW",
		time.Date(2031, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2031, 2, 28, 15, 0, 0, 0, time.UTC))
	// 2월 끝 누적 = 90000 × 59/90 = 59000원 → 19000원. 3월은 limit 밖
	if len(list) != 1 || list[0].Amount != 19_000_000 {
		t.Fatalf("limit까지만: %+v", list)
	}
	_, list = cfg.iapRecognitionSchedule(iapServiceSpan{Start: kst("2031-01-01 00:00"), End: kst("2031-01-21 00:00")}, 20_000_000, 25_000_000, "KRW",
		time.Date(2031, 2, 1, 0, 0, 0, 0, time.UTC), time.Time{})
	if len(list) != 1 || list[0].Amount != -5_000_000 {
		t.Fatalf("음수 차액: %+v", list)
	}
}

// 속성 시험: 여러 시작일, 금액, 기간, 통화에서 인식 합이 정확히 N이고, 달마다 금액은 날짜 비례에서 최소 단위 하나 넘게 벗어나지 않으며,
// 중간에 끊어 이어서 계산해도(정기 처리가 달마다 돌아도) 한 번에 계산한 것과 같다
func TestLedgerRecognitionProperty(t *testing.T) {
	rng := rand.New(rand.NewSource(20261212))
	for _, tz := range []string{"Asia/Seoul", "UTC", "America/Los_Angeles"} {
		cfg, err := buildLedgerConfig(Accounting{Timezone: tz})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3000; i++ {
			start := time.Date(2024, 1, 1, 0, 0, 0, 0, cfg.loc).Add(time.Duration(rng.Int63n(int64(7 * 365 * 24 * time.Hour))))
			var end time.Time
			switch rng.Intn(4) {
			case 0:
				end = iapAddMonthsClamped(start, 1)
			case 1:
				end = iapAddMonthsClamped(start, 12)
			case 2:
				end = start.Add(time.Duration(rng.Int63n(int64(400 * 24 * time.Hour))))
			default:
				end = iapAddMonthsClamped(start, 1+rng.Intn(3)).Add(time.Duration(rng.Intn(5*24)) * time.Hour)
			}
			cur := []string{"KRW", "USD", "BHD", "JPY"}[rng.Intn(4)]
			n := 1 + rng.Int63n(1_000_000_000)
			if rng.Intn(10) == 0 {
				n = iapMaxPrice // 큰 금액에서도 넘치지 않는다
			}
			sp := iapServiceSpan{Start: start, End: end}
			days, all := cfg.iapRecognitionSchedule(sp, n, 0, cur, time.Time{}, time.Time{})
			unit := iapCurrencyUnit(cur)
			var sum int64
			prev := time.Time{}
			for _, e := range all {
				if e.Amount < 0 {
					t.Fatalf("%s %v~%v n=%d: 음수 %+v", tz, start, end, n, e)
				}
				if !prev.IsZero() && !e.Month.After(prev) {
					t.Fatalf("달 순서: %+v", all)
				}
				prev = e.Month
				sum += e.Amount
				// 누적액은 정확한 비례값(n × through ÷ days)을 최소 단위로 내린 것이라 그 값보다 크지 않고 단위 하나 안쪽이다
				if days > 0 && e.Through < days {
					hi, lo := bits.Mul64(uint64(n), uint64(e.Through))
					q, _ := bits.Div64(hi, lo, uint64(days))
					if exact := int64(q); sum > exact || exact-sum >= unit {
						t.Fatalf("%s n=%d days=%d through=%d: 누적 %d, 비례 %d", tz, n, days, e.Through, sum, exact)
					}
				}
			}
			if sum != n {
				t.Fatalf("%s %v~%v(%d일) %s n=%d: 합 %d", tz, start, end, days, cur, n, sum)
			}
			if days > 0 && len(all) > 0 {
				lastDay := iapCivilDate(end, cfg.loc).AddDate(0, 0, -1)
				if want := time.Date(lastDay.Year(), lastDay.Month(), 1, 0, 0, 0, 0, time.UTC); all[len(all)-1].Month.After(want) || all[0].Month.Before(cfg.period(start)) {
					t.Fatalf("기간 밖의 달: %v~%v %+v", start, end, all)
				}
			}
			// 중간에 끊어 이어서: 처음 k달만(limit) 적고, 그 합과 마지막 달 다음부터 다시 계산
			if len(all) < 2 {
				continue
			}
			k := 1 + rng.Intn(len(all)-1)
			limit := cfg.monthEnd(all[k-1].Month)
			_, head := cfg.iapRecognitionSchedule(sp, n, 0, cur, time.Time{}, limit)
			var posted int64
			for _, e := range head {
				posted += e.Amount
			}
			_, tail := cfg.iapRecognitionSchedule(sp, n, posted, cur, head[len(head)-1].Month.AddDate(0, 1, 0), time.Time{})
			joined := append(append([]iapRecogEntry{}, head...), tail...)
			if len(joined) != len(all) {
				t.Fatalf("이어서 계산한 달 수 %d, 한 번에 %d", len(joined), len(all))
			}
			for j := range all {
				if joined[j] != all[j] {
					t.Fatalf("이어서 계산이 다름: %+v / %+v", joined[j], all[j])
				}
			}
		}
	}
}

// 서비스 기간: 1월 31일 월 구독, 윤년 2월 29일, 연 구독, 다음 갱신으로 끝이 바뀜, 결제 재시도 공백, 구독 기간 연장, 유예, 원장 없음
func TestLedgerServicePeriod(t *testing.T) {
	e := newLedgerEnv(t, "2033-06-01 00:00")
	e.plan("ledger.monthly", "month")
	e.plan("ledger.yearly", "year")
	// 1) 1월 31일 시작 월 구독(애플): 2월 28일, 3월 31일 갱신, 4월 30일 만료
	e.buy(lb{txn: "m31-1", original: "m31", at: "2031-01-31 10:00"})
	e.buy(lb{txn: "m31-2", original: "m31", at: "2031-02-28 10:00"})
	e.buy(lb{txn: "m31-3", original: "m31", at: "2031-03-31 10:00"})
	e.sub("m31", "ledger.monthly", "2031-04-30 10:00", "", "m31-3")
	// 2) 윤년: 2032년 1월 31일 → 2월 29일 갱신, 3월 31일 만료
	e.buy(lb{txn: "leap-1", original: "leap", at: "2032-01-31 09:00"})
	e.buy(lb{txn: "leap-2", original: "leap", at: "2032-02-29 09:00"})
	e.sub("leap", "ledger.monthly", "2032-03-31 09:00", "", "leap-2")
	// 3) 연 구독: 스토어 만료가 있으면 그 값, 없으면 달력 계산(윤일 2월 29일 + 1년 = 2월 28일)
	e.buy(lb{txn: "y-1", original: "y", product: "ledger.yearly", at: "2031-02-28 12:00"})
	e.sub("y", "ledger.yearly", "2032-02-28 12:00", "", "y-1")
	e.buy(lb{txn: "y2-1", original: "y2", product: "ledger.yearly", at: "2032-02-29 12:00"})
	// 4) 다음 갱신이 들어와 끝이 바뀐다: 처음엔 마지막 거래라 스토어 만료, 업그레이드 거래가 들어오면 그 시각에서 끝난다
	e.buy(lb{txn: "up-1", original: "up", at: "2031-06-10 10:00"})
	e.sub("up", "ledger.monthly", "2031-07-10 10:00", "", "up-1")
	// 5) 결제 재시도 공백: 다음 거래가 달력 계산의 끝(2/10)보다 20일 늦다 → 2/10에서 끝(그 사이는 대가가 없는 날)
	e.buy(lb{txn: "gap-1", original: "gap", at: "2031-01-10 10:00"})
	e.buy(lb{txn: "gap-2", original: "gap", at: "2031-03-02 10:00"})
	e.sub("gap", "ledger.monthly", "2031-04-02 10:00", "", "gap-2")
	// 6) 구독 기간 연장(장애 보상 10일): 만료는 2/20이지만 연장 전 만료 2/10에서 끝(연장한 날은 인식하지 않는다)
	e.buy(lb{txn: "ext-1", original: "ext", at: "2031-01-10 10:00"})
	e.sub("ext", "ledger.monthly", "2031-02-20 10:00", "", "ext-1")
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_extensions(request_id, route, original_id, days, expires_before, expires_after, attempts, done_at)
		VALUES('outage-1', 'apple', 'ext', 10, $1, $2, 1, now())`, kst("2031-02-10 10:00"), kst("2031-02-20 10:00")); err != nil {
		t.Fatal(err)
	}
	// 7) 유예 중: 요금제 주기를 모르면 끝을 모른다(기다린다), 알면 달력 계산
	e.buy(lb{txn: "gr-1", original: "gr", product: "ledger.noplan", at: "2031-01-10 10:00"})
	e.sub("gr", "ledger.noplan", "2031-02-26 10:00", "2031-02-26 10:00", "gr-1")
	e.buy(lb{txn: "gr2-1", original: "gr2", at: "2031-01-10 10:00"})
	e.sub("gr2", "ledger.monthly", "2031-02-26 10:00", "2031-02-26 10:00", "gr2-1")
	// 8) 구독 줄의 최신 거래가 다른 거래(아직 원장에 안 들어온 갱신): 그 만료는 이 거래의 것이 아니다 → 달력 계산
	e.buy(lb{txn: "lag-1", original: "lag", at: "2031-01-15 10:00"})
	e.sub("lag", "ledger.monthly", "2031-03-15 10:00", "", "lag-2")

	day := func(t time.Time) string { return iapCivilDate(t, ledgerSeoul).Format("2006-01-02") }
	cases := []struct {
		txn, start, end, source string
		days                    int
	}{
		{"m31-1", "2031-01-31", "2031-02-28", "next", 28},
		{"m31-2", "2031-02-28", "2031-03-31", "next", 31}, // 달력 계산(3/28)보다 3일 늦지만 여유(4일) 안이라 다음 거래에서 끝
		{"m31-3", "2031-03-31", "2031-04-30", "store", 30},
		{"leap-1", "2032-01-31", "2032-02-29", "next", 29},
		{"leap-2", "2032-02-29", "2032-03-31", "store", 31},
		{"y-1", "2031-02-28", "2032-02-28", "store", 365},
		{"y2-1", "2032-02-29", "2033-02-28", "plan", 365},
		{"up-1", "2031-06-10", "2031-07-10", "store", 30},
		{"gap-1", "2031-01-10", "2031-02-10", "plan", 31},
		{"ext-1", "2031-01-10", "2031-02-10", "extension", 31},
		{"gr2-1", "2031-01-10", "2031-02-10", "plan", 31},
		{"lag-1", "2031-01-15", "2031-02-15", "plan", 31},
	}
	for _, c := range cases {
		sp, err := e.k.iapServicePeriod(e.ctx, e.db, "apple", c.txn)
		if err != nil {
			t.Fatalf("%s: %v", c.txn, err)
		}
		if got := iapDaysBetween(iapCivilDate(sp.Start, ledgerSeoul), iapCivilDate(sp.End, ledgerSeoul)); day(sp.Start) != c.start || day(sp.End) != c.end || sp.Source != c.source || got != c.days {
			t.Errorf("%s: %s~%s(%d일, %s), 기대 %s~%s(%d일, %s)", c.txn, day(sp.Start), day(sp.End), got, sp.Source, c.start, c.end, c.days, c.source)
		}
	}
	if _, err := e.k.iapServicePeriod(e.ctx, e.db, "apple", "gr-1"); !errors.Is(err, errIAPServicePeriod) {
		t.Fatalf("유예 중이고 주기를 모름: %v", err)
	}
	if _, err := e.k.iapServicePeriod(e.ctx, e.db, "apple", "nothing"); !errors.Is(err, errIAPServicePeriod) {
		t.Fatalf("원장에 없는 거래: %v", err)
	}
	// 업그레이드 거래가 들어오면 끝이 그 시각으로 당겨진다
	e.buy(lb{txn: "up-2", original: "up", at: "2031-06-25 15:00"})
	sp, err := e.k.iapServicePeriod(e.ctx, e.db, "apple", "up-1")
	if err != nil || day(sp.End) != "2031-06-25" || sp.Source != "next" {
		t.Fatalf("업그레이드 뒤: %s %s %v", day(sp.End), sp.Source, err)
	}
	// 한 번 사는 상품은 서비스 기간이 없다
	e.buy(lb{txn: "item-1", kind: "product", product: "ledger.item", at: "2031-01-10 10:00"})
	if _, err := e.k.iapServicePeriod(e.ctx, e.db, "apple", "item-1"); err == nil || errors.Is(err, errIAPServicePeriod) {
		t.Fatalf("상품: %v", err)
	}
}

// 스토어가 준 서비스 기간이 저장돼 있으면 추정보다 먼저 쓴다. 없으면(NULL) 예전 추정으로 돌아간다
func TestLedgerServicePeriodReported(t *testing.T) {
	e := newLedgerEnv(t, "2033-06-01 00:00")
	e.plan("ledger.monthly", "month")
	// 결제 재시도로 다음 거래가 20일 늦게 들어온 구독: 추정은 달력 계산의 끝(2/10)이다
	e.buy(lb{txn: "rep-1", original: "rep", at: "2031-01-10 10:00"})
	e.buy(lb{txn: "rep-2", original: "rep", at: "2031-03-02 10:00"})
	e.sub("rep", "ledger.monthly", "2031-04-02 10:00", "", "rep-2")
	day := func(t time.Time) string { return iapCivilDate(t, ledgerSeoul).Format("2006-01-02") }
	check := func(txn, start, end, source string) {
		t.Helper()
		sp, err := e.k.iapServicePeriod(e.ctx, e.db, "apple", txn)
		if err != nil || day(sp.Start) != start || day(sp.End) != end || sp.Source != source {
			t.Fatalf("%s: %s~%s(%s) %v, 기대 %s~%s(%s)", txn, day(sp.Start), day(sp.End), sp.Source, err, start, end, source)
		}
	}
	check("rep-1", "2031-01-10", "2031-02-10", "plan")
	// 스토어가 준 기간이 있으면 그것이 먼저다(시작과 끝 모두)
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET service_period_start=$1, service_period_end=$2 WHERE transaction_id='rep-1'`,
		kst("2031-01-11 10:00"), kst("2031-03-02 10:00")); err != nil {
		t.Fatal(err)
	}
	check("rep-1", "2031-01-11", "2031-03-02", "reported")
	// 마지막 거래도 스토어 만료(4/2) 대신 저장된 기간을 쓴다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET service_period_start=$1, service_period_end=$2 WHERE transaction_id='rep-2'`,
		kst("2031-03-02 10:00"), kst("2031-04-01 10:00")); err != nil {
		t.Fatal(err)
	}
	check("rep-2", "2031-03-02", "2031-04-01", "reported")
	// 저장된 기간이 비면(NULL) 예전 추정으로 돌아간다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET service_period_start=NULL, service_period_end=NULL WHERE transaction_id='rep-2'`); err != nil {
		t.Fatal(err)
	}
	check("rep-2", "2031-03-02", "2031-04-02", "store")
}

// 인식 분개: 끝난 달만, 날짜 수 배분, 다음 갱신으로 끝이 당겨지면 다음 달에 차액, 멱등, 정기 처리 단계에서도 돈다
func TestLedgerRecognitionPosting(t *testing.T) {
	e := newLedgerEnv(t, "2031-04-15 12:00")
	e.plan("ledger.monthly", "month")
	e.buy(lb{txn: "m31-1", original: "m31", at: "2031-01-31 10:00"})
	e.buy(lb{txn: "m31-2", original: "m31", at: "2031-02-28 10:00"})
	e.buy(lb{txn: "m31-3", original: "m31", at: "2031-03-31 10:00"})
	e.sub("m31", "ledger.monthly", "2031-04-30 10:00", "", "m31-3")
	// 인식 전에는 건강 점검이 밀린 인식을 센다(끝난 지 1시간이 넘은 달이라 경보 대상)
	if _, err := e.k.iapLedgerFill(e.ctx); err != nil {
		t.Fatal(err)
	}
	h, err := e.k.iapLedgerCheck(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.RecognitionDue != 3 || h.RecognitionDueStale != 3 || h.OK {
		t.Fatalf("밀린 인식: %+v", h)
	}
	if a := iapLedgerAlerts(h); len(a) == 0 || !strings.Contains(a[0].Msg, "recognitions=3") {
		t.Fatalf("경보: %+v", a)
	}
	e.fill()
	// N = 11000 − 1000(부가세) = 10000원. 28일 달(1/31~2/28)과 31일(2/28~3/31), 30일(3/31~4/30)
	want := map[string]map[string]int64{
		"m31-1": {"2031-01": 357_000, "2031-02": 9_643_000},
		"m31-2": {"2031-02": 322_000, "2031-03": 9_678_000},
		"m31-3": {"2031-03": 333_000}, // 4월은 진행 중이라 아직 없다
	}
	for txn, w := range want {
		if got := e.recog(txn); !sameMonths(got, w) {
			t.Fatalf("%s: %v, 기대 %v", txn, got, w)
		}
	}
	if b := e.balance("m31-3", "deferred_revenue"); b != -9_667_000 {
		t.Fatalf("m31-3 남은 선수수익 %d", b)
	}
	// 달마다 매출: 2월(28일)과 3월(31일)이 다르다
	var feb, mar int64
	if err := e.db.QueryRow(e.ctx, `SELECT
			coalesce(sum(l.credit_milli - l.debit_milli) FILTER (WHERE j.period='2031-02-01'), 0)::bigint,
			coalesce(sum(l.credit_milli - l.debit_milli) FILTER (WHERE j.period='2031-03-01'), 0)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id WHERE l.account='revenue'`).Scan(&feb, &mar); err != nil {
		t.Fatal(err)
	}
	if feb != 9_965_000 || mar != 10_011_000 {
		t.Fatalf("2월 매출 %d, 3월 매출 %d", feb, mar)
	}
	// 멱등: 다시 돌려도 그대로
	before := ledgerCount(t, e.ctx, e.db, "recognition:%")
	e.fill()
	if after := ledgerCount(t, e.ctx, e.db, "recognition:%"); after != before || before != 5 {
		t.Fatalf("인식 분개 %d → %d(5개)", before, after)
	}
	// 4월이 끝나면 정기 처리 단계가 적는다(거래 합은 정확히 N)
	e.now = kst("2031-05-01 00:10")
	var res iapSweepResult
	e.k.iapLedgerStage(e.ctx, &res)
	if res.Journaled != 1 {
		t.Fatalf("단계가 적은 분개 %d", res.Journaled)
	}
	for _, txn := range []string{"m31-1", "m31-2", "m31-3"} {
		var sum int64
		for _, v := range e.recog(txn) {
			sum += v
		}
		if sum != 10_000_000 || e.balance(txn, "deferred_revenue") != 0 {
			t.Fatalf("%s 인식 합 %d, 남은 선수수익 %d", txn, sum, e.balance(txn, "deferred_revenue"))
		}
	}
	// 다음 갱신이 들어와 끝이 당겨짐: 6/10 시작(만료 7/10), 6월분을 적은 뒤 6/25에 업그레이드 거래가 들어오면 7월에 나머지를 적는다
	e.buy(lb{txn: "up-1", original: "up", at: "2031-06-10 10:00"})
	e.sub("up", "ledger.monthly", "2031-07-10 10:00", "", "up-1")
	e.now = kst("2031-07-05 00:00")
	e.fill()
	if got := e.recog("up-1"); !sameMonths(got, map[string]int64{"2031-06": 7_000_000}) { // 30일 중 21일
		t.Fatalf("업그레이드 전: %v", got)
	}
	e.buy(lb{txn: "up-2", original: "up", at: "2031-06-25 15:00"})
	e.sub("up", "ledger.monthly", "2031-07-25 15:00", "", "up-2")
	e.now = kst("2031-08-01 00:00")
	e.fill()
	if got := e.recog("up-1"); !sameMonths(got, map[string]int64{"2031-06": 7_000_000, "2031-07": 3_000_000}) {
		t.Fatalf("업그레이드 뒤 차액: %v", got)
	}
	// 업그레이드 거래는 6/25~7/25(30일): 6월 6일분 2000원, 7월 8000원(6월은 열려 있어 6월에 적힌다)
	if got := e.recog("up-2"); !sameMonths(got, map[string]int64{"2031-06": 2_000_000, "2031-07": 8_000_000}) {
		t.Fatalf("업그레이드 거래: %v", got)
	}
}

// 환불: 환불 시각 전에 끝난 달까지만 인식하고 환불 분개가 그 인식액 R을 정확히 되돌린다. 환불이 되돌려지면 인식을 이어 간다
func TestLedgerRecognitionRefund(t *testing.T) {
	e := newLedgerEnv(t, "2031-03-15 00:00")
	e.plan("ledger.monthly", "month")
	// 1/10~2/10(31일), 2/5에 환불. 1월분 22일 = 10000 × 22/31 = 7096.77원 → 7096원
	e.buy(lb{txn: "r-1", at: "2031-01-10 10:00", revoked: "2031-02-05 09:00"})
	e.sub("r-1", "ledger.monthly", "2031-02-10 10:00", "", "r-1")
	if _, err := e.k.iapLedgerFill(e.ctx); err != nil { // 인식을 따로 돌리지 않아도 환불 단계가 먼저 적는다
		t.Fatal(err)
	}
	if got := e.recog("r-1"); !sameMonths(got, map[string]int64{"2031-01": 7_096_000}) {
		t.Fatalf("환불 전 인식: %v", got)
	}
	refund, ok := ledgerGet(t, e.ctx, e.db, "refund:apple:r-1:1")
	if !ok || refund.period != "2031-02" || !sameLines(refund.lines, map[string]int64{
		"refunds": 7_096_000, "deferred_revenue": 2_904_000, "vat_payable": 1_000_000, "store_receivable": -11_000_000}) {
		t.Fatalf("환불 분개: %+v", refund)
	}
	// 환불 뒤에는 인식하지 않는다(2월이 끝나도)
	e.fill()
	if got := e.recog("r-1"); len(got) != 1 {
		t.Fatalf("환불 뒤 인식: %v", got)
	}
	for _, a := range []string{"deferred_revenue", "revenue", "vat_payable", "store_receivable"} {
		if b := e.balance("r-1", a); a != "revenue" && b != 0 {
			t.Fatalf("환불 뒤 %s 잔액 %d", a, b)
		}
	}
	// 인식이 환불 분개보다 먼저 돌아도 같다(환불 시각 전에 끝난 달까지만): 산 뒤 구매 분개만 적고, 환불된 다음 인식부터 돌린다
	e.buy(lb{txn: "r-2", at: "2031-01-10 10:00"})
	e.sub("r-2", "ledger.monthly", "2031-02-10 10:00", "", "r-2")
	if _, err := e.k.iapLedgerFill(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.revoke("r-2", "2031-02-05 09:00")
	if _, err := e.k.iapLedgerRecognize(e.ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.recog("r-2"); !sameMonths(got, map[string]int64{"2031-01": 7_096_000}) {
		t.Fatalf("r-2 인식: %v", got)
	}
	e.fill()
	if r2, ok := ledgerGet(t, e.ctx, e.db, "refund:apple:r-2:1"); !ok || r2.lines["refunds"] != 7_096_000 || r2.lines["deferred_revenue"] != 2_904_000 {
		t.Fatalf("r-2 환불: %+v", r2)
	}
	// 환불이 되돌려지면(애플) 반대 분개 뒤 남은 2월분을 이어서 인식한다
	if _, err := e.db.Exec(e.ctx, `UPDATE iap_purchases SET state='paid', revoked_at=NULL WHERE transaction_id='r-1'`); err != nil {
		t.Fatal(err)
	}
	e.fill()
	if got := e.recog("r-1"); !sameMonths(got, map[string]int64{"2031-01": 7_096_000, "2031-02": 2_904_000}) {
		t.Fatalf("되돌림 뒤 인식: %v", got)
	}
	if b := e.balance("r-1", "deferred_revenue"); b != 0 {
		t.Fatalf("되돌림 뒤 선수수익 %d", b)
	}
	// 다시 환불되면 이번에는 인식한 10000원 전부가 R이다
	e.revoke("r-1", "2031-03-01 10:00")
	e.fill()
	again, ok := ledgerGet(t, e.ctx, e.db, "refund:apple:r-1:2")
	if !ok || again.lines["refunds"] != 10_000_000 || again.lines["deferred_revenue"] != 0 || again.lines["store_receivable"] != -11_000_000 {
		t.Fatalf("두 번째 환불: %+v", again)
	}
}

// 이연수익 일정: 거래의 선수수익 잔액 = 앞으로의 일정 합(+ 일정을 못 정한 것). 통화 합계도 맞는다
func TestLedgerDeferredSchedule(t *testing.T) {
	e := newLedgerEnv(t, "2031-04-15 12:00")
	e.plan("ledger.monthly", "month")
	e.plan("ledger.yearly", "year")
	e.buy(lb{txn: "y-1", product: "ledger.yearly", at: "2031-02-28 12:00"})
	e.sub("y-1", "ledger.yearly", "2032-02-28 12:00", "", "y-1")
	e.buy(lb{txn: "m-1", at: "2031-03-20 12:00"})
	e.sub("m-1", "ledger.monthly", "2031-04-20 12:00", "", "m-1")
	e.buy(lb{txn: "g-1", product: "ledger.noplan", at: "2031-03-05 12:00"})
	e.sub("g-1", "ledger.noplan", "2031-04-05 12:00", "2031-04-12 12:00", "g-1") // 유예 중, 주기 모름 → 일정 없음
	e.buy(lb{txn: "p-1", kind: "product", product: "ledger.item", at: "2031-03-05 12:00"})
	e.fill()
	cfg, _ := e.k.ledgerConfig()
	for _, txn := range []string{"y-1", "m-1", "g-1"} {
		p, err := e.k.iapRecognitionPlan(e.ctx, e.db, cfg, "apple", txn, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		var sched int64
		for _, en := range p.Entries {
			sched += en.Amount
		}
		left := -e.balance(txn, "deferred_revenue")
		if txn == "g-1" {
			if !p.Unknown || sched != 0 || left != 10_000_000 {
				t.Fatalf("g-1: %+v 잔액 %d", p, left)
			}
			continue
		}
		if sched != left || left == 0 {
			t.Fatalf("%s: 일정 합 %d, 선수수익 잔액 %d", txn, sched, left)
		}
	}
	code, out, _ := e.do("GET", "/admin/iap/ledger/deferred", "", nil)
	rem, _ := out["remaining"].([]any)
	if code != 200 || len(rem) != 1 {
		t.Fatalf("deferred: %d %v", code, out)
	}
	r := rem[0].(map[string]any)
	bal, sched, unsched, other := r["balanceMilli"].(float64), r["scheduledMilli"].(float64), r["unscheduledMilli"].(float64), r["otherMilli"].(float64)
	if bal != sched+unsched+other || unsched != 10_000_000 || other != 0 || r["unknownCount"].(float64) != 1 {
		t.Fatalf("남은 선수수익: %v", r)
	}
	// 연 구독의 일정은 2032-02까지, 결제한 달은 2031-02
	var lastMonth string
	var ySum float64
	for _, c := range out["schedule"].([]any) {
		cell := c.(map[string]any)
		if cell["purchasePeriod"] == "2031-02" {
			lastMonth = cell["month"].(string)
			ySum += cell["amountMilli"].(float64)
		}
	}
	if lastMonth != "2032-02" || ySum != float64(-e.balance("y-1", "deferred_revenue")) {
		t.Fatalf("연 구독 일정: 마지막 달 %s 합 %.0f", lastMonth, ySum)
	}
	booked, _ := out["booked"].([]any)
	if len(booked) == 0 {
		t.Fatalf("적은 인식이 없음: %v", out)
	}
}
