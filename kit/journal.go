package iapkit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 회계 장부(분개장, 마이그레이션 009). 거래 원장(iap_purchases, iap_withdrawn_purchases)을 읽어 돈의 흐름을 차변·대변으로 적는다.
//
// 지급 판정과는 떨어져 있다. 제출, 알림 처리, 권한 지급·회수 코드는 장부를 부르지 않는다. 정기 처리(iapSweep)의 마지막 단계가
// 원장을 읽어 빠진 분개를 채운다(iapLedgerFill). 그래서 장부 처리가 실패하거나 느려도 구매와 알림은 그대로 돈다.
// 채우기는 멱등이다(분개마다 event_key가 UNIQUE). 처음 돌면 지금까지의 거래를 모두 채운다(한 번에 iapLedgerBatch줄씩, 다음 바퀴에 이어서).
//
// 적는 분개(plan.json design.ledger.postings)
//   - purchase: 차변 store_receivable P / 대변 deferred_revenue (P−V), vat_payable V.
//     한 번 사는 상품은 ProductRecognition이 immediate(기본)면 deferred_revenue 대신 revenue
//   - fee: 그 스토어의 수수료 설정(Accounting.Fees, 옛 FeeRate)이 있을 때만. 차변 store_fee F / 대변 store_receivable F.
//     수수료 부가세율(StoreFee.VATOnFeeBP)이 있으면 차변 store_fee F, input_vat FV / 대변 store_receivable F+FV
//   - refund: 그 거래의 분개 잔액을 모두 되돌린다. 인식한 매출(revenue 잔액)은 refunds로, 남은 선수수익과 부가세는 그대로 차변,
//     수수료는 대변, 받을 돈(store_receivable)은 대변. 환불된 때의 달에 적는다
//   - reversal: 환불이 되돌려지면(애플) 그 환불 분개를 뒤집는다
//   - recognition(수익 인식): 구독의 선수수익을 서비스 기간에 걸쳐 끝난 달마다 revenue로 옮긴다(recognize.go)
//
// 가격이 0인 거래(무료 체험, 같은 요금제로 다시 가입한 0원 주문)와 가격을 모르는 거래(구글 주문 조회 실패)는 분개를 만들지 않고
// 건강 점검에서 따로 센다. 나중에 가격이 채워지면 다음 바퀴에 적힌다. 샌드박스 거래는 적지 않는다(D15).
//
// 금액은 모두 정수다(통화 1단위 = 1000, D20). 서버가 받은 가격은 추정이다(애플 문서: 서버 API의 price는 매출 인식·대사에 쓰지 말고
// App Store Connect 보고서를 기준으로 하라). 그래서 이 단계가 적는 분개는 모두 basis=estimated이고, 정산 보고서로 확인한 값은
// 따로 confirmed 분개로 적는다(정산 대사 단계).

// Accounting은 장부 설정이다(WithAccounting). 빈 값이 기본이다: 시간대 UTC, 부가세·수수료 줄 없음, 한 번 사는 상품은 바로 매출.
// 설정이 없어도 총액 분개(받을 돈과 매출·선수수익)는 적힌다.
type Accounting struct {
	// Timezone은 분개의 기간(달)을 정하는 시간대다(IANA 이름, 예: "Asia/Seoul"). 비우면 UTC
	Timezone string
	// VATRates는 나라(ISO 3166-1 두 글자, 대문자)마다 부가세율(만분율, 10% = 1000)이다. 소비자 가격에 부가세가 들어 있다고 보고
	// V = P × r ÷ (10000 + r)로 뗀다. 없는 나라와 나라를 모르는 거래는 부가세 줄이 없다
	VATRates map[string]int
	// VATRounding은 부가세를 통화의 최소 단위(원, 센트)로 맞추는 방법이다. 기본은 내림(RoundDown)
	VATRounding Rounding
	// Fees는 스토어(route: "apple", "google")마다 수수료 설정이다. 없는 스토어는 수수료 분개가 없다.
	// 하나라도 있으면 옛 설정(FeeRate, FeeOnNet)은 보지 않는다(New가 로그를 남기고 건강 점검의 config.feeLegacyIgnored가 true).
	// 값은 기본값이 없다. 스토어 계약과 세무사 확인 뒤 넣는다. 수수료는 추정값이고 정산 대사가 차액을 맞춘다
	Fees map[string]StoreFee
	// Deprecated: Fees를 쓴다. FeeRate는 두 스토어에 같이 쓰는 수수료율(만분율, 30% = 3000) 함수다. Fees가 비어 있을 때만 본다.
	// nil이면 수수료 분개가 없다. 0을 주면 그 거래는 수수료 분개를 만들지 않는다. 같은 거래에는 늘 같은 값을 줘야 한다
	FeeRate func(FeeInput) int
	// Deprecated: Fees의 OnNet을 쓴다. FeeRate와 함께일 때만 본다. 수수료를 부가세를 뺀 금액(P − V)에 매긴다. 수수료 부가세는 없다
	FeeOnNet bool
	// ProductRecognition은 한 번 사는 상품의 매출을 언제 인식하는지다. RecognizeImmediate(기본)면 산 때 revenue로,
	// RecognizeDeferred면 deferred_revenue로 적고 사람이 조정 분개로 옮긴다
	ProductRecognition string
	// JournalKeepYears는 분개를 남기는 해 수다. 0이면 기본(iapJournalKeepYears = 10). 5보다 작으면 5로 본다. 음수면 지우지 않는다
	JournalKeepYears int
}

// StoreFee는 스토어 하나의 수수료 설정이다(Accounting.Fees). 수수료 F와 수수료 부가세 FV는 통화의 최소 단위로 반올림한다.
//
// 예(지어낸 금액, 소비자가 11,000원, 나라 KR의 부가세율 10%를 VATRates에 준 경우. 요율은 예시일 뿐 권고값이 아니다):
// RateBP 3000, OnNet, VATOnFeeBP 1000이면 기준 금액 = 11,000 − 1,000 = 10,000, F = 3,000, FV = 300.
// 분개는 차변 store_fee 3,000, input_vat 300 / 대변 store_receivable 3,300이고, 받을 돈의 잔액은 7,700이다.
type StoreFee struct {
	// RateBP는 수수료율(만분율, 30% = 3000)이다. 0이고 Rate도 없으면 그 스토어는 수수료 분개가 없다
	RateBP int
	// Rate는 거래마다 수수료율(만분율)을 정할 때 준다(선택, 예: 상품이나 산 날에 따라 요율이 다를 때). 있으면 RateBP 대신 쓴다.
	// 0을 주면 그 거래는 수수료 분개를 만들지 않는다(다음 전체 훑기에 다시 본다). 같은 거래에는 늘 같은 값을 줘야 한다(한 번 적은 수수료는 고치지 않는다)
	Rate func(FeeInput) int
	// OnNet이면 수수료를 소비자가에서 그 거래의 부가세(구매 분개의 vat_payable, VATRates로 뗀 값)를 뺀 금액에 매긴다.
	// 아니면 소비자가 전체에 매긴다. 나라를 몰라 부가세 줄이 없는 거래는 두 쪽이 같다
	OnNet bool
	// VATOnFeeBP는 수수료에 얹는 부가세율(만분율, 10% = 1000)이다. 0이면 없다. 스토어가 수수료 부가세를 정산액에서 떼고
	// 그 부가세를 매입세액으로 공제받을 수 있을 때 준다(input_vat, 부가세대급금). 공제받지 못하는 부가세는 여기에 넣지 않는다(비용이다)
	VATOnFeeBP int
}

// Rounding은 금액을 통화의 최소 단위로 맞추는 방법이다.
type Rounding int

const (
	RoundDown   Rounding = iota // 내림(기본)
	RoundHalfUp                 // 반올림
)

// 한 번 사는 상품의 매출 인식 시점
const (
	RecognizeImmediate = "immediate"
	RecognizeDeferred  = "deferred"
)

// FeeInput은 수수료율을 정할 때 보는 거래의 값이다.
type FeeInput struct {
	Route       string // apple, google
	ProductID   string
	Kind        string // subscription, product
	Country     string // 모르면 빈 값
	Currency    string
	PriceMilli  int64
	PurchasedAt time.Time
}

// WithAccounting은 장부 설정을 준다(New에만 쓰인다. Migrate는 보지 않는다).
func WithAccounting(a Accounting) Option {
	return func(o *options) { o.accounting = &a }
}

// 분개 보관 기간의 기본값. 상법 제33조는 상업장부를 10년 보존하게 하고, 그 기간을 장부를 폐쇄한 날부터 센다
// (조문 원문은 직접 열지 못했고 검색 요약과 해설로 확인했다). 세법(국세기본법)의 장부 보존 5년은 법정신고기한이 지난 날부터 센다.
// 그래서 더 긴 10년을 기본으로 하고, 기산점을 늦게 잡아 달이 든 해의 다음 해 1월 1일부터 센다(iapLedgerConfig.purgeBefore).
// 분개에는 사용자 번호가 없어 원장 줄(계정이 없어진 뒤 5년)보다 오래 남겨도 개인정보 보관 기간과 부딪히지 않는다.
// 이 값은 사업자가 세무사와 확인해 Accounting.JournalKeepYears로 바꿀 수 있다
const (
	iapJournalKeepYears    = 10
	iapJournalKeepYearsMin = 5
)

const (
	iapLedgerBatch      = 500              // 채우기 한 쪽의 줄 수
	iapLedgerCheckEvery = 10 * time.Minute // 건강 점검과 경보
	iapLedgerStaleAfter = time.Hour        // 이보다 오래 빠져 있으면 경보(그 전은 다음 바퀴가 채운다)
)

// iapLedgerStageMax는 정기 처리 한 바퀴에서 장부 단계가 쓰는 최대 시간이다(앞 단계가 남긴 시간 안에서). 시험이 줄여 쓴다
var iapLedgerStageMax = 30 * time.Second

// iapLedgerFeeRoundMax는 정기 처리 한 바퀴에서 수수료 단계가 보는 후보 수의 상한이다(0이면 시간 안에서 끝까지). 시험이 줄여 쓴다
var iapLedgerFeeRoundMax = 0

// iapLedgerFeeRescanEvery는 수수료 단계가 처음부터 다시 훑는 간격이다(그 사이에는 이어 간 자리 뒤의 새 거래만 본다)
const iapLedgerFeeRescanEvery = 10 * time.Minute

// iapLedgerConfig는 Accounting을 풀어 둔 것이다. 만든 뒤 바뀌지 않는다.
type iapLedgerConfig struct {
	tz               string
	loc              *time.Location
	vat              map[string]int
	vatRound         Rounding
	fees             map[string]iapFeeRule // 스토어마다 수수료 규칙. 비어 있으면 수수료 분개가 없다
	feeSource        string                // "stores"(Fees), "legacy"(FeeRate), ""(없음)
	feeOnNetLegacy   bool                  // 옛 FeeOnNet 값(건강 점검에 보여 주기만)
	feeLegacyIgnored bool                  // Fees와 FeeRate를 함께 줘서 FeeRate를 보지 않았다
	productImmediate bool
	keepYears        int // 0 이하면 지우지 않는다
}

var defaultLedgerConfig = &iapLedgerConfig{tz: "UTC", loc: time.UTC, vat: map[string]int{}, fees: map[string]iapFeeRule{}, productImmediate: true, keepYears: iapJournalKeepYears}

// iapFeeRule은 스토어 하나의 수수료 규칙이다(StoreFee를 풀어 둔 것).
type iapFeeRule struct {
	rateBP int
	rate   func(FeeInput) int
	onNet  bool
	vatBP  int
}

// rateOf는 그 거래의 수수료율이다.
func (r iapFeeRule) rateOf(in FeeInput) int {
	if r.rate != nil {
		return r.rate(in)
	}
	return r.rateBP
}

// iapFeeRoutes는 수수료 설정을 받는 스토어다.
var iapFeeRoutes = map[string]bool{"apple": true, "google": true}

// buildFees는 수수료 설정을 푼다. Fees가 하나라도 있으면 그것만 쓰고, 없으면 옛 FeeRate·FeeOnNet을 두 스토어에 같이 쓴다.
func (c *iapLedgerConfig) buildFees(a Accounting) error {
	c.fees = map[string]iapFeeRule{}
	if len(a.Fees) > 0 {
		for route, f := range a.Fees {
			if !iapFeeRoutes[route] {
				return fmt.Errorf("iapkit accounting fees %q: use apple or google (ledger is off)", route)
			}
			if f.RateBP < 0 || f.RateBP > 10000 || f.VATOnFeeBP < 0 || f.VATOnFeeBP > 10000 {
				return fmt.Errorf("iapkit accounting fees %q: rate %d, vat on fee %d: use 0..10000 basis points (ledger is off)", route, f.RateBP, f.VATOnFeeBP)
			}
			if f.Rate == nil && f.RateBP == 0 {
				continue // 수수료 없음
			}
			c.fees[route] = iapFeeRule{rateBP: f.RateBP, rate: f.Rate, onNet: f.OnNet, vatBP: f.VATOnFeeBP}
		}
		c.feeSource = "stores"
		if a.FeeRate != nil || a.FeeOnNet {
			c.feeLegacyIgnored = true
			log.Printf("iapkit accounting: Fees is set, so the deprecated FeeRate and FeeOnNet are ignored")
		}
		return nil
	}
	if a.FeeRate != nil {
		for route := range iapFeeRoutes {
			c.fees[route] = iapFeeRule{rate: a.FeeRate, onNet: a.FeeOnNet}
		}
		c.feeSource, c.feeOnNetLegacy = "legacy", a.FeeOnNet
	}
	return nil
}

// feeRoutesSQL은 수수료 규칙이 있는 스토어를 SQL 목록으로 준다(이름은 iapFeeRoutes로 걸렀다). 없으면 빈 값이다.
func (c *iapLedgerConfig) feeRoutesSQL() string {
	routes := make([]string, 0, len(c.fees))
	for r := range c.fees {
		routes = append(routes, "'"+r+"'")
	}
	sort.Strings(routes)
	return strings.Join(routes, ", ")
}

func buildLedgerConfig(a Accounting) (*iapLedgerConfig, error) {
	c := &iapLedgerConfig{tz: a.Timezone, vat: map[string]int{}, vatRound: a.VATRounding}
	if err := c.buildFees(a); err != nil {
		return nil, err
	}
	if c.tz == "" {
		c.tz = "UTC"
	}
	loc, err := time.LoadLocation(c.tz)
	if err != nil {
		return nil, fmt.Errorf("iapkit accounting timezone %q: %v (ledger is off)", a.Timezone, err)
	}
	c.loc = loc
	for country, r := range a.VATRates {
		if len(country) != 2 || strings.ToUpper(country) != country || r < 0 || r > 10000 {
			return nil, fmt.Errorf("iapkit accounting vat rate %q=%d: use upper-case alpha-2 country and 0..10000 basis points (ledger is off)", country, r)
		}
		c.vat[country] = r
	}
	if a.VATRounding != RoundDown && a.VATRounding != RoundHalfUp {
		return nil, fmt.Errorf("iapkit accounting vat rounding %d: unknown (ledger is off)", a.VATRounding)
	}
	switch a.ProductRecognition {
	case "", RecognizeImmediate:
		c.productImmediate = true
	case RecognizeDeferred:
	default:
		return nil, fmt.Errorf("iapkit accounting product recognition %q: use immediate or deferred (ledger is off)", a.ProductRecognition)
	}
	switch k := a.JournalKeepYears; {
	case k == 0:
		c.keepYears = iapJournalKeepYears
	case k < 0:
		c.keepYears = 0
	case k < iapJournalKeepYearsMin:
		log.Printf("iapkit accounting: journal keep years %d is below %d, using %d", k, iapJournalKeepYearsMin, iapJournalKeepYearsMin)
		c.keepYears = iapJournalKeepYearsMin
	default:
		c.keepYears = k
	}
	return c, nil
}

// ledgerConfig는 이 Kit의 장부 설정이다. New 없이 만든 Kit(&Kit{})은 기본값이다. 설정이 틀렸으면 오류다(장부를 적지 않는다).
func (s *Kit) ledgerConfig() (*iapLedgerConfig, error) {
	if s.ledgerErr != nil {
		return nil, s.ledgerErr
	}
	if s.ledger == nil {
		return defaultLedgerConfig, nil
	}
	return s.ledger, nil
}

// period는 그 시각이 든 회계 달의 1일이다(회계 시간대 기준). DATE로 넘기려고 UTC 자정으로 만든다.
// 예: 시간대가 Asia/Seoul이면 2026-02-28T15:00:00Z(서울 3월 1일 0시)는 3월이다.
func (c *iapLedgerConfig) period(t time.Time) time.Time {
	l := t.In(c.loc)
	return time.Date(l.Year(), l.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// iapCurrencyUnit은 통화의 최소 단위를 원장 금액 단위(1/1000)로 준다. ISO 4217의 소수 자리(minor unit)를 따른다.
// 소수 0자리: KRW, JPY 등(1단위 = 1000), 3자리: BHD, KWD 등(= 1), 나머지는 2자리(= 10).
// 목록은 ISO 4217 표를 옮긴 결제사 문서와 라이브러리로 확인했다(ISO 원문은 유료라 직접 보지 못함). 모르는 통화는 2자리로 본다
func iapCurrencyUnit(currency string) int64 {
	switch currency {
	case "BIF", "CLP", "DJF", "GNF", "ISK", "JPY", "KMF", "KRW", "PYG", "RWF", "UGX", "UYI", "VND", "VUV", "XAF", "XOF", "XPF":
		return 1000
	case "BHD", "IQD", "JOD", "KWD", "LYD", "OMR", "TND":
		return 1
	}
	return 10
}

// iapRoundUnits는 num ÷ den을 unit의 배수로 맞춘다(num, den > 0).
func iapRoundUnits(num, den, unit int64, mode Rounding) int64 {
	step := den * unit
	q, r := num/step, num%step
	if mode == RoundHalfUp && 2*r >= step {
		q++
	}
	return q * unit
}

// iapMaxPrice는 금액 곱셈이 int64를 넘지 않게 받는 가격의 상한이다(통화 1조 단위). 넘는 거래는 적지 않고 실패로 센다
const iapMaxPrice = int64(1e15)

// iapVATIncluded는 부가세가 든 가격 P(1/1000 단위)에서 부가세 V를 뗀다. V = P × r ÷ (10000 + r), 통화의 최소 단위로 맞춘다.
//
// 근거: 대가에 부가세가 포함됐는지 분명하지 않으면 대가의 110분의 100이 공급가액이다(부가가치세법 제29조 제7항,
// 검색 요약으로만 확인, 조문 원문은 못 열었다). 10%면 V = P × 1000 ÷ 11000 = P의 110분의 10이다.
// 원 미만 처리는 법령 규정을 찾지 못했고, 세액의 1원 미만을 버리는 실무 관행만 확인했다(블로그 수준). 그래서 기본을 내림으로 두고
// 설정(VATRounding)으로 바꿀 수 있게 했다. 세무사 확인 항목이다. 건마다 떼므로 달 합계의 부가세는 "합계 × 10/110"과 몇 원 다를 수 있다
func iapVATIncluded(p int64, rateBP int, currency string, mode Rounding) int64 {
	if p <= 0 || rateBP <= 0 {
		return 0
	}
	return iapRoundUnits(p*int64(rateBP), int64(10000+rateBP), iapCurrencyUnit(currency), mode)
}

// iapFeeAmount는 수수료 F = 기준 금액 × r ÷ 10000을 통화의 최소 단위로 반올림한다(추정값이라 한쪽으로 치우치지 않게).
func iapFeeAmount(base int64, rateBP int, currency string) int64 {
	if base <= 0 || rateBP <= 0 {
		return 0
	}
	return iapRoundUnits(base*int64(rateBP), 10000, iapCurrencyUnit(currency), RoundHalfUp)
}

// iapAddMonthsClamped는 기준 시각에 n달을 한 번에 더하되, 그 달에 같은 날이 없으면 그 달의 말일로 줄인다(시각은 그대로).
// 예: 1월 31일 + 1달 = 2월 28일(윤년 29일), 1월 31일 + 2달 = 3월 31일, 3월 31일 + 1달 = 4월 30일.
// Go의 AddDate(0, n, 0)은 1월 31일 + 1달을 3월 3일로 넘긴다(날짜를 정규화한다). 그래서 쓰지 않는다.
// 한 달씩 되풀이해 더하면 줄어든 날짜가 이어진다(1/31 → 2/28 → 3/28). 늘 첫 기준일에서 n달을 한 번에 더한다.
//
// 스토어 값(만료 시각)이 없을 때만 쓰는 대체 계산이다. 실제 갱신일은 스토어가 정하고 이 계산과 다를 수 있다
// (애플 공식 문서는 30일 시작 예만 있다: 1/30 → 2/28 → 3/30. 구글 Play는 공식 문서(Subscription lifecycle)에 따르면 29·30·31일 갱신이
// 평년 2월에 28일로 옮겨진 뒤 계속 28일에 갱신된다: 1/31 → 2/28 → 3/28. 3/31 시작이면 4/30 뒤 계속 30일. K4에서 확인).
// 직전 갱신일에 더하면 구글 규칙이고, 애플은 recognize.go의 iapCalendarEnd가 첫 거래의 날로 되돌린다.
func iapAddMonthsClamped(base time.Time, n int) time.Time {
	y, m, d := base.Date()
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).AddDate(0, n, 0) // 1일에 더하면 정규화로 넘어가지 않는다
	last := time.Date(first.Year(), first.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if d > last {
		d = last
	}
	return time.Date(first.Year(), first.Month(), d, base.Hour(), base.Minute(), base.Second(), base.Nanosecond(), base.Location())
}

// iapJournalLine은 분개의 줄 하나다. Debit과 Credit 중 하나만 양수다.
type iapJournalLine struct {
	Account       string
	Debit, Credit int64
}

// iapJournalEntry는 넣을 분개 하나다. 빈 문자열 칸은 NULL로 들어간다.
type iapJournalEntry struct {
	Key, Kind                                     string
	Route, TransactionID, ProductID, PurchaseKind string
	Country, Currency                             string
	OccurredAt                                    time.Time
	ReversesID                                    int64
	Basis, Memo, Actor                            string
	Lines                                         []iapJournalLine
	// Strict면 발생 시각의 달이 닫혀 있을 때 다른 달로 옮기지 않고 errIAPPeriodClosed를 준다(사람이 적는 조정 분개는 고른 달에만 들어간다)
	Strict bool
}

// errIAPPeriodClosed는 닫힌 달에 적으려 했다는 뜻이다(Strict 분개).
var errIAPPeriodClosed = apiError{409, "ledger_period_closed", "닫힌 달이에요. 그 달을 다시 열거나 열린 달에 적어 주세요"}

// iapLedgerAccounts는 줄에 쓸 수 있는 계정이다(마이그레이션의 CHECK와 같다. input_vat는 011에서 더했다).
var iapLedgerAccounts = map[string]bool{
	"store_receivable": true, "deferred_revenue": true, "vat_payable": true, "revenue": true, "refunds": true,
	"store_fee": true, "cash": true, "fx_difference": true, "adjustment": true, "input_vat": true,
}

// iapLedgerNormal은 계정의 성격(잔액이 보통 서는 쪽)이다. 자산·비용은 debit, 부채·수익은 credit.
// 보여 주기만 한다. 잔액의 부호는 계정과 상관없이 늘 차변 − 대변이다(시산표와 같다).
//   - refunds는 수익 차감 계정이라 debit
//   - fx_difference(환차)는 손실 쪽 비용으로 보고 debit. 이익이 크면 잔액이 음수가 된다
//   - adjustment는 조정 분개의 상대 계정(임시 계정)이라 성격이 없지만 debit으로 둔다
//   - input_vat(부가세대급금, 수수료에 붙은 매입세액)는 자산이라 debit
var iapLedgerNormal = map[string]string{
	"store_receivable": "debit", "cash": "debit", "store_fee": "debit", "refunds": "debit", "fx_difference": "debit", "adjustment": "debit",
	"input_vat":        "debit",
	"deferred_revenue": "credit", "vat_payable": "credit", "revenue": "credit",
}

// check는 넣기 전에 분개의 모양을 본다. 오류에 분개 키를 넣지 않는다(스토어 거래 번호가 들어 있고, 문구가 로그와 경보로 나간다). DB도 같은 것을 막지만(CHECK, 합 0 트리거) 여기서 먼저 알기 쉬운 오류를 준다.
func (e iapJournalEntry) check() error {
	if e.Key == "" || e.Kind == "" || e.OccurredAt.IsZero() || len(e.Currency) != 3 {
		return fmt.Errorf("iap journal kind=%q: key, kind, currency and occurred_at are required", e.Kind)
	}
	if len(e.Lines) == 0 {
		return fmt.Errorf("iap journal kind=%q: no lines", e.Kind)
	}
	var d, c int64
	for _, l := range e.Lines {
		if !iapLedgerAccounts[l.Account] || l.Debit < 0 || l.Credit < 0 || (l.Debit > 0) == (l.Credit > 0) {
			return fmt.Errorf("iap journal kind=%q: bad line %+v", e.Kind, l)
		}
		d += l.Debit
		c += l.Credit
	}
	if d != c {
		return fmt.Errorf("iap journal kind=%q: unbalanced (debit %d, credit %d)", e.Kind, d, c)
	}
	return nil
}

// iapOpenPeriod는 분개를 넣을 달을 정한다. 원래 달이 열려 있으면 그 달, 닫혀 있으면 그 뒤의 가장 이른 열린 달이다.
// 가장 늦은 닫힌 달보다 앞선 달에는 넣지 않는다. 달 줄이 없는 빈 달(그 달에 분개가 없어 줄이 안 생긴 달)도 마찬가지다.
// 빈 달을 새로 열어 거기 적으면 뒤의 닫힌 달의 시작·끝 잔액이 바뀐다(K4에서 찾은 문제. TestLedgerGapMonthAfterClose).
// 달 줄이 없으면 열린 달로 만든다. 고른 달 줄은 FOR SHARE로 잠가 커밋까지 마감(UPDATE)이 기다리게 한다.
// 잠그기 전에 마감됐으면 잠근 뒤 읽은 상태가 closed라 다음 달로 넘어간다(READ COMMITTED에서 FOR SHARE는 최신 줄을 읽는다).
// 마감·다시 열기·검토가 잡는 잠금(iapPeriodLock)을 공유로 잡아, 넣는 동안에는 달 상태가 바뀌지 않는다. 그래야 "가장 늦은 닫힌 달"을
// 읽은 뒤 커밋할 때까지 그 값이 그대로다(빈 달은 줄이 없어 FOR SHARE로 잠글 수 없다)
func iapOpenPeriod(ctx context.Context, tx pgx.Tx, p time.Time) (time.Time, error) {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared(hashtextextended('iapkit.ledger.periods', 0))"); err != nil {
		return time.Time{}, err
	}
	var lastClosed *time.Time
	if err := tx.QueryRow(ctx, "SELECT max(period) FROM iap_periods WHERE state = 'closed'").Scan(&lastClosed); err != nil {
		return time.Time{}, err
	}
	if lastClosed != nil && !p.After(*lastClosed) {
		p = lastClosed.AddDate(0, 1, 0)
	}
	for i := 0; i < 1200; i++ {
		if _, err := tx.Exec(ctx, "INSERT INTO iap_periods (period) VALUES ($1) ON CONFLICT DO NOTHING", p); err != nil {
			return time.Time{}, err
		}
		var state string
		if err := tx.QueryRow(ctx, "SELECT state FROM iap_periods WHERE period=$1 FOR SHARE", p).Scan(&state); err != nil {
			return time.Time{}, err
		}
		if state == "open" {
			return p, nil
		}
		p = p.AddDate(0, 1, 0) // 달의 1일이라 정규화로 건너뛰지 않는다
	}
	return time.Time{}, fmt.Errorf("iap journal: no open period after %s", p.Format("2006-01"))
}

// iapInsertJournal은 분개 하나를 넣는다. 장부의 모든 분개가 이 함수를 지난다.
//   - 멱등: event_key가 이미 있으면 넣지 않고 posted=false다(정기 처리가 두 곳에서 같이 돌아도 한 번)
//   - 합 0: 넣기 전에 Go에서 보고, 커밋 때 DB 트리거가 다시 본다. 불균형이면 tx.Commit이 실패한다
//   - 기간: 발생 시각의 회계 달. 닫혀 있으면 가장 이른 열린 달에 적고 origin_period에 원래 달을 남긴다
//
// 부르는 쪽이 연 트랜잭션 안에서 돈다. 커밋은 부르는 쪽이 한다(머리와 줄이 한 트랜잭션이어야 합 검사가 커밋 때 돈다).
// SET CONSTRAINTS ... IMMEDIATE를 쓰지 않는다(줄을 넣는 중간에 검사가 돌아 실패한다).
func (s *Kit) iapInsertJournal(ctx context.Context, tx pgx.Tx, e iapJournalEntry) (id int64, posted bool, err error) {
	cfg, err := s.ledgerConfig()
	if err != nil {
		return 0, false, err
	}
	if e.Basis == "" {
		e.Basis = "estimated"
	}
	// 0인 줄은 넣지 않는다(CHECK가 막는다). 금액이 0이 되는 줄(인식 0, 부가세 0)은 빠져도 합은 같다
	lines := e.Lines[:0:0]
	for _, l := range e.Lines {
		if l.Debit != 0 || l.Credit != 0 {
			lines = append(lines, l)
		}
	}
	e.Lines = lines
	if err = e.check(); err != nil {
		return 0, false, err
	}
	origin := cfg.period(e.OccurredAt)
	period, err := iapOpenPeriod(ctx, tx, origin)
	if err != nil {
		return 0, false, err
	}
	var originArg any
	if !period.Equal(origin) {
		if e.Strict {
			return 0, false, errIAPPeriodClosed
		}
		originArg = origin
	}
	var reverses any
	if e.ReversesID != 0 {
		reverses = e.ReversesID
	}
	env := any(nil)
	if e.Route != "" {
		env = "production" // 원장에서 온 분개는 운영 거래뿐이다(샌드박스는 채우기가 고르지 않는다)
	}
	err = tx.QueryRow(ctx, `INSERT INTO iap_journal (event_key, kind, route, transaction_id, product_id, purchase_kind, env, country, currency,
			occurred_at, period, origin_period, reverses_id, basis, memo, actor)
		VALUES ($1, $2, nullif($3,''), nullif($4,''), nullif($5,''), nullif($6,''), $7, nullif($8,''), $9, $10, $11, $12, $13, $14, nullif($15,''), nullif($16,''))
		ON CONFLICT (event_key) DO NOTHING RETURNING id`,
		e.Key, e.Kind, e.Route, e.TransactionID, e.ProductID, e.PurchaseKind, env, e.Country, e.Currency,
		e.OccurredAt, period, originArg, reverses, e.Basis, e.Memo, e.Actor).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil // 이미 적힌 사건
	}
	if err != nil {
		return 0, false, err
	}
	accounts := make([]string, len(e.Lines))
	debits := make([]int64, len(e.Lines))
	credits := make([]int64, len(e.Lines))
	for i, l := range e.Lines {
		accounts[i], debits[i], credits[i] = l.Account, l.Debit, l.Credit
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_journal_lines (journal_id, account, debit_milli, credit_milli)
		SELECT $1, a, d, c FROM unnest($2::text[], $3::bigint[], $4::bigint[]) AS t(a, d, c)`, id, accounts, debits, credits); err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// iapLedgerTx는 거래 하나의 분개를 적는 트랜잭션이다. 그 거래의 장부 잠금(advisory xact lock)을 먼저 잡아,
// 같은 거래의 구매·수수료·환불 분개가 잔액을 읽고 쓰는 동안 다른 작업이 끼지 못하게 한다. fn이 posted=false를 주면 되돌린다.
func (s *Kit) iapLedgerTx(ctx context.Context, route, txn string, fn func(tx pgx.Tx) (bool, error)) (bool, error) {
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('iapkit.ledger:' || $1 || ':' || $2, 0))", route, txn); err != nil {
		return false, err
	}
	posted, err := fn(tx)
	if err != nil || !posted {
		return false, err
	}
	// 합 0 검사(constraint trigger)는 여기서 돈다. 불균형이면 커밋이 실패하고 아무것도 남지 않는다
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// iapLedgerSource는 장부가 읽는 거래다: 원장과 탈퇴 보관 테이블. 보관 테이블로 옮기는 일은 한 문장이라 한 스냅샷에서 두 번 보이지 않는다.
// id는 같은 시퀀스에서 나와 두 테이블을 합쳐도 겹치지 않는다(옮길 때 id를 그대로 가져간다).
const iapLedgerSource = `(SELECT id, route, transaction_id, product_id, kind, env, state, country, currency, price_milli, purchased_at, revoked_at, refund_milli_percent, created_at, updated_at FROM iap_purchases
	UNION ALL SELECT id, route, transaction_id, product_id, kind, env, state, country, currency, price_milli, purchased_at, revoked_at, refund_milli_percent, created_at, updated_at FROM iap_withdrawn_purchases)`

// 장부에 적을 수 있는 거래: 운영 거래, 가격이 양수, 통화를 앎
const iapLedgerPostable = `src.env = 'production' AND src.price_milli > 0 AND src.currency IS NOT NULL`

// iapLedgerRow는 장부가 읽은 거래 한 줄이다.
type iapLedgerRow struct {
	ID                                   int64
	Route, TxnID, ProductID, Kind, State string
	Country, Currency                    string
	Price                                int64
	PurchasedAt                          time.Time
	RevokedAt                            *time.Time
	Partial                              int // 일부만 환불된 비율(1000분의 1퍼센트). 0이면 전액 환불이거나 환불이 아니다
}

func iapScanLedgerRows(rows pgx.Rows) ([]iapLedgerRow, error) {
	defer rows.Close()
	var out []iapLedgerRow
	for rows.Next() {
		var r iapLedgerRow
		var country *string
		if err := rows.Scan(&r.ID, &r.Route, &r.TxnID, &r.ProductID, &r.Kind, &r.State, &country, &r.Currency, &r.Price, &r.PurchasedAt, &r.RevokedAt, &r.Partial); err != nil {
			return nil, err
		}
		if country != nil {
			r.Country = *country
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const iapLedgerRowCols = `src.id, src.route, src.transaction_id, src.product_id, src.kind, src.state, src.country, src.currency, src.price_milli, src.purchased_at, src.revoked_at, coalesce(src.refund_milli_percent, 0)`

// iapLedgerReread는 잠근 뒤 거래를 다시 읽는다(고른 뒤 환불되거나 되돌려졌을 수 있다).
func iapLedgerReread(ctx context.Context, q dbtx, route, txn string) (iapLedgerRow, bool, error) {
	rows, err := q.Query(ctx, `SELECT `+iapLedgerRowCols+` FROM `+iapLedgerSource+` src
		WHERE src.route=$1 AND src.transaction_id=$2 AND `+iapLedgerPostable+` ORDER BY src.id LIMIT 1`, route, txn)
	if err != nil {
		return iapLedgerRow{}, false, err
	}
	list, err := iapScanLedgerRows(rows)
	if err != nil || len(list) == 0 {
		return iapLedgerRow{}, false, err
	}
	return list[0], true, nil
}

func iapPurchaseKey(route, txn string) string { return "purchase:" + route + ":" + txn }
func iapFeeKey(route, txn string) string      { return "fee:" + route + ":" + txn }

// purchaseEntry는 구매 분개를 만든다.
func (c *iapLedgerConfig) purchaseEntry(r iapLedgerRow) (iapJournalEntry, int64) {
	p := r.Price
	var v int64
	memo := ""
	if rate := c.vat[r.Country]; rate > 0 && r.Country != "" {
		v = iapVATIncluded(p, rate, r.Currency, c.vatRound)
		memo = fmt.Sprintf("vat %dbp", rate)
	}
	credit := "deferred_revenue"
	if r.Kind == "product" && c.productImmediate {
		credit = "revenue"
	}
	return iapJournalEntry{
		Key: iapPurchaseKey(r.Route, r.TxnID), Kind: "purchase",
		Route: r.Route, TransactionID: r.TxnID, ProductID: r.ProductID, PurchaseKind: r.Kind,
		Country: r.Country, Currency: r.Currency, OccurredAt: r.PurchasedAt, Memo: memo,
		Lines: []iapJournalLine{
			{Account: "store_receivable", Debit: p},
			{Account: credit, Credit: p - v},
			{Account: "vat_payable", Credit: v},
		},
	}, v
}

// feeEntry는 수수료 분개를 만든다. 그 스토어의 규칙이 없거나 수수료가 0이면 ok=false다.
//   - F = 기준 금액 × 수수료율 ÷ 10000(기준 금액은 OnNet이면 P − V, 아니면 P), 통화의 최소 단위로 반올림
//   - FV = F × VATOnFeeBP ÷ 10000, 통화의 최소 단위로 반올림(RoundHalfUp). 0이면 줄이 없다
//   - 차변 store_fee F, input_vat FV / 대변 store_receivable F + FV
func (c *iapLedgerConfig) feeEntry(r iapLedgerRow, vat int64) (iapJournalEntry, bool) {
	rule, ok := c.fees[r.Route]
	if !ok {
		return iapJournalEntry{}, false
	}
	rate := rule.rateOf(FeeInput{Route: r.Route, ProductID: r.ProductID, Kind: r.Kind, Country: r.Country, Currency: r.Currency, PriceMilli: r.Price, PurchasedAt: r.PurchasedAt})
	if rate > 10000 {
		rate = 0 // 100%를 넘는 요율은 설정 실수다. 적지 않는다(다음 전체 훑기에 다시 본다)
	}
	base := r.Price
	if rule.onNet {
		base -= vat
	}
	f := iapFeeAmount(base, rate, r.Currency)
	if f <= 0 {
		return iapJournalEntry{}, false
	}
	fv := iapFeeAmount(f, rule.vatBP, r.Currency)
	memo := fmt.Sprintf("fee %dbp", rate)
	if rule.onNet {
		memo += " on net"
	}
	lines := []iapJournalLine{{Account: "store_fee", Debit: f}, {Account: "store_receivable", Credit: f}}
	if fv > 0 {
		memo += fmt.Sprintf(", vat on fee %dbp", rule.vatBP)
		lines = []iapJournalLine{{Account: "store_fee", Debit: f}, {Account: "input_vat", Debit: fv}, {Account: "store_receivable", Credit: f + fv}}
	}
	return iapJournalEntry{
		Key: iapFeeKey(r.Route, r.TxnID), Kind: "fee",
		Route: r.Route, TransactionID: r.TxnID, ProductID: r.ProductID, PurchaseKind: r.Kind,
		Country: r.Country, Currency: r.Currency, OccurredAt: r.PurchasedAt, Memo: memo, Lines: lines,
	}, true
}

// iapTxnRefunds는 그 거래의 환불 분개 수와, 되돌려지지 않은 환불 분개(있으면)의 번호다.
func iapTxnRefunds(ctx context.Context, q dbtx, route, txn string) (count int, open int64, err error) {
	err = q.QueryRow(ctx, `SELECT count(*)::int,
			coalesce(max(r.id) FILTER (WHERE NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id)), 0)
		FROM iap_journal r WHERE r.route=$1 AND r.transaction_id=$2 AND r.kind='refund'`, route, txn).Scan(&count, &open)
	return
}

// iapTxnBalances는 그 거래의 모든 분개를 계정별로 합친 잔액(차변 − 대변)이다.
func iapTxnBalances(ctx context.Context, q dbtx, route, txn string) (map[string]int64, error) {
	rows, err := q.Query(ctx, `SELECT l.account, sum(l.debit_milli - l.credit_milli)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id
		WHERE j.route=$1 AND j.transaction_id=$2 GROUP BY l.account`, route, txn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var a string
		var b int64
		if err = rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		out[a] = b
	}
	return out, rows.Err()
}

// refundLines는 거래의 잔액을 모두 0으로 되돌리는 환불 줄이다. 인식한 매출(revenue 대변 잔액)은 revenue가 아니라 refunds(매출 차감)
// 차변으로 적는다(Stripe 방식: 이미 인식한 부분은 매출 차감, 남은 선수수익은 소멸). 수수료 잔액은 대변으로 되돌린다(스토어가 환불하면 수수료도 돌려준다).
// 그 거래의 분개가 모두 균형이므로 잔액 합은 0이고 이 줄들의 합도 0이다.
func refundLines(bal map[string]int64) []iapJournalLine {
	accounts := make([]string, 0, len(bal))
	for a := range bal {
		accounts = append(accounts, a)
	}
	sort.Strings(accounts)
	var lines []iapJournalLine
	for _, a := range accounts {
		b := bal[a]
		switch {
		case b == 0:
		case a == "revenue" && b < 0:
			lines = append(lines, iapJournalLine{Account: "refunds", Debit: -b})
		case b < 0:
			lines = append(lines, iapJournalLine{Account: a, Debit: -b})
		default:
			lines = append(lines, iapJournalLine{Account: a, Credit: b})
		}
	}
	return lines
}

// iapPartialMemo는 부분 환불 분개의 메모다. 비율이 달라졌는지도 이 글자로 본다(iapStaleRefund). 전액이면 빈 값이다
func iapPartialMemo(milliPercent int) string {
	if milliPercent <= 0 {
		return ""
	}
	return fmt.Sprintf("partial refund %d/100000", milliPercent)
}

// iapStaleRefund는 되돌려야 할 환불 분개가 있는 거래의 조건이다: 거래가 다시 paid이거나, 애플의 환불 비율이 분개에 적은 것과 다르다
const iapStaleRefund = `((src.state = 'paid' OR (src.state = 'revoked' AND src.route = 'apple')) AND EXISTS (SELECT 1 FROM iap_journal r
	WHERE r.route = src.route AND r.transaction_id = src.transaction_id AND r.kind = 'refund'
		AND NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id)
		AND (src.state = 'paid' OR coalesce(r.memo, '') <> coalesce('partial refund ' || src.refund_milli_percent || '/100000', ''))))`

// iapRefundPart는 금액 가운데 환불된 비율의 몫이다. 통화의 최소 단위로 반올림한다. 가격 상한(1e15)에 비율을 곱하면 int64를 넘어 나눠 곱한다
func iapRefundPart(amount int64, milliPercent int, currency string) int64 {
	unit := iapCurrencyUnit(currency)
	units, p := amount/unit, int64(milliPercent)
	return min((units/100000*p+(units%100000*p+50000)/100000)*unit, amount)
}

// partialRefundLines는 일부만 환불된 거래의 환불 줄이다. 계정마다 잔액의 그 비율만 되돌린다(Stripe의 부분 환불과 같다:
// 이미 인식한 매출과 남은 선수수익을 같은 비율로 줄인다). 반올림에서 남는 끝수는 store_receivable이 받아 합이 0이다.
// closing(구독)이면 환불과 함께 서비스가 끝난 것이므로, 돌려주지 않은 선수수익을 같은 분개에서 매출로 옮긴다. 환불이 되돌려지면 함께 되돌아간다.
// 스토어는 비율만 주고 금액을 주지 않는다. 그래서 추정값이고 정산 보고서가 기준이다
func partialRefundLines(bal map[string]int64, milliPercent int, currency string, closing bool) []iapJournalLine {
	part := map[string]int64{"store_receivable": 0}
	var sum int64
	for a, b := range bal {
		if a == "store_receivable" {
			continue
		}
		v := iapRefundPart(max(b, -b), milliPercent, currency)
		if b < 0 {
			v = -v
		}
		part[a] = v
		sum += v
	}
	part["store_receivable"] = -sum
	lines := refundLines(part)
	if rest := part["deferred_revenue"] - bal["deferred_revenue"]; closing && rest > 0 {
		lines = append(lines, iapJournalLine{Account: "deferred_revenue", Debit: rest}, iapJournalLine{Account: "revenue", Credit: rest})
	}
	return lines
}

// iapLedgerFillResult는 채우기 한 번의 결과다.
type iapLedgerFillResult struct {
	Purchases, Fees, Refunds, Reversals int
	Recognitions                        int // 환불 분개 직전에 적은 수익 인식 분개(recognize.go)
	Failed                              int
}

func (r iapLedgerFillResult) posted() int {
	return r.Purchases + r.Fees + r.Refunds + r.Reversals + r.Recognitions
}

// iapLedgerFill은 원장에 있는데 장부에 없는 분개를 채운다. 다시 돌려도 안전하다(이미 적힌 사건은 건너뛴다).
// 순서: 구매 → 수수료 → 환불 되돌림 → 환불(앞 분개가 있어야 뒤 분개의 잔액을 안다. 환불 비율이 바뀐 거래는 되돌린 뒤 같은 바퀴에 다시 적는다). 끝난 달의 수익 인식은 iapLedgerRecognize가 따로 하고,
// 환불 단계는 환불 분개 직전에 그 거래의 인식(환불 시각 전에 끝난 달까지)을 같은 트랜잭션에서 먼저 적는다. 한 쪽은 iapLedgerBatch줄이고
// ctx가 끝날 때까지 다음 쪽으로 넘어간다(번호 순 keyset이라 실패하는 줄이 앞을 막지 않는다). 남은 것은 다음 바퀴에 한다.
// 줄 하나의 실패는 세고 넘어간다. 돌려주는 오류는 첫 실패다. 수수료 단계도 처음부터 끝까지 본다(마감 전 따라잡기와 시험이 쓴다).
func (s *Kit) iapLedgerFill(ctx context.Context) (iapLedgerFillResult, error) {
	res, _, _, err := s.iapLedgerFillFrom(ctx, 0, 0)
	return res, err
}

// iapLedgerFillFrom은 iapLedgerFill과 같되, 수수료 단계만 원장 번호 feeFrom 다음부터 본다(feeMax > 0이면 그만큼의 후보만).
// 수수료 단계가 마지막으로 끝까지 본 원장 번호(feeNext, 다음에 이어서 할 자리)와 후보를 끝까지 봤는지(feeDone)를 준다.
// 정기 처리(iapLedgerStage)가 이 자리를 들고 있다가 다음 바퀴에 이어서 한다. 수수료 단계의 후보에는 수수료를 적지 않는 거래
// (그 거래의 요율이 0, 환불 분개가 있는 거래)가 남아 있어, 매 바퀴 처음부터 보면 그 거래들에 시간을 다 쓰고 뒤쪽 거래에 닿지 못할 수 있었다.
func (s *Kit) iapLedgerFillFrom(ctx context.Context, feeFrom int64, feeMax int) (res iapLedgerFillResult, feeNext int64, feeDone bool, err error) {
	feeNext = feeFrom
	cfg, err := s.ledgerConfig()
	if err != nil {
		return res, feeNext, false, err
	}
	now := s.ledgerNow()
	var firstErr error
	keep := func(e error) {
		if e != nil {
			res.Failed++
			if firstErr == nil {
				firstErr = e
			}
		}
	}
	type step struct {
		where string
		post  func(r iapLedgerRow) (bool, error)
		n     *int
		off   bool
		// 수수료 단계만: 이 번호 다음부터, 후보 max개까지(0이면 끝까지). 끝까지 본 자리와 다 봤는지를 돌려준다
		from int64
		max  int
		next *int64
		done *bool
	}
	feeWhere := `false`
	if routes := cfg.feeRoutesSQL(); routes != "" {
		feeWhere = `src.route IN (` + routes + `)`
	}
	steps := []step{
		{ // 구매 분개가 없는 거래
			where: `NOT EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'purchase:' || src.route || ':' || src.transaction_id)`,
			post: func(r iapLedgerRow) (bool, error) {
				return s.iapLedgerTx(ctx, r.Route, r.TxnID, func(tx pgx.Tx) (bool, error) {
					cur, ok, err := iapLedgerReread(ctx, tx, r.Route, r.TxnID)
					if err != nil || !ok {
						return false, err
					}
					e, _ := cfg.purchaseEntry(cur)
					_, posted, err := s.iapInsertJournal(ctx, tx, e)
					return posted, err
				})
			},
			n: &res.Purchases,
		},
		{ // 구매 분개는 있고 수수료 분개가 없는 거래(그 스토어의 수수료 설정이 있을 때만. 환불 분개가 걸린 거래는 고르지 않는다)
			where: feeWhere + ` AND EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'purchase:' || src.route || ':' || src.transaction_id)
				AND NOT EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'fee:' || src.route || ':' || src.transaction_id)
				AND NOT EXISTS (SELECT 1 FROM iap_journal r WHERE r.route = src.route AND r.transaction_id = src.transaction_id AND r.kind = 'refund'
					AND NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id))`,
			post: func(r iapLedgerRow) (bool, error) {
				return s.iapLedgerTx(ctx, r.Route, r.TxnID, func(tx pgx.Tx) (bool, error) {
					// 환불이 이미 적혔으면 적지 않는다. 그 환불은 수수료 잔액 0으로 적혔으니 지금 적으면 되돌리지 못한 수수료가 남는다.
					// 환불이 되돌려지면 다음 바퀴에 적힌다
					if _, open, err := iapTxnRefunds(ctx, tx, r.Route, r.TxnID); err != nil || open != 0 {
						return false, err
					}
					cur, ok, err := iapLedgerReread(ctx, tx, r.Route, r.TxnID)
					if err != nil || !ok {
						return false, err
					}
					// 부가세는 구매 분개에 적힌 값을 쓴다(설정이 그사이 바뀌어도 그 거래의 값으로)
					var vat int64
					if err = tx.QueryRow(ctx, `SELECT coalesce(sum(l.credit_milli), 0)::bigint FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id=j.id
						WHERE j.event_key=$1 AND l.account='vat_payable'`, iapPurchaseKey(r.Route, r.TxnID)).Scan(&vat); err != nil {
						return false, err
					}
					e, ok := cfg.feeEntry(cur, vat)
					if !ok {
						return false, nil
					}
					_, posted, err := s.iapInsertJournal(ctx, tx, e)
					return posted, err
				})
			},
			n:    &res.Fees,
			off:  len(cfg.fees) == 0,
			from: feeFrom, max: feeMax, next: &feeNext, done: &feeDone,
		},
		{ // 환불이 되돌려진 거래(애플): 되돌려지지 않은 환불 분개가 있는데 거래는 paid. 환불 비율이 달라진 거래도 되돌린다(바로 아래 환불 단계가 새 비율로 다시 적는다)
			where: iapStaleRefund,
			post: func(r iapLedgerRow) (bool, error) {
				return s.iapLedgerTx(ctx, r.Route, r.TxnID, func(tx pgx.Tx) (bool, error) {
					cur, ok, err := iapLedgerReread(ctx, tx, r.Route, r.TxnID)
					if err != nil || !ok {
						return false, err
					}
					_, open, err := iapTxnRefunds(ctx, tx, r.Route, r.TxnID)
					if err != nil || open == 0 {
						return false, err
					}
					memo := "refund reversed at store"
					if cur.State != "paid" {
						var was string
						if err = tx.QueryRow(ctx, "SELECT coalesce(memo, '') FROM iap_journal WHERE id=$1", open).Scan(&was); err != nil {
							return false, err
						}
						if cur.Route != "apple" || cur.State != "revoked" || was == iapPartialMemo(cur.Partial) {
							return false, nil
						}
						memo = "refund percentage changed at store"
					}
					_, posted, err := s.iapReverseJournal(ctx, tx, open, now, memo, "")
					return posted, err
				})
			},
			n: &res.Reversals,
		},
		{ // 환불됐는데 되돌려지지 않은 환불 분개가 없는 거래
			where: `src.state = 'revoked'
				AND EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'purchase:' || src.route || ':' || src.transaction_id)
				AND NOT EXISTS (SELECT 1 FROM iap_journal r WHERE r.route = src.route AND r.transaction_id = src.transaction_id AND r.kind = 'refund'
					AND NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id))`,
			post: func(r iapLedgerRow) (bool, error) {
				return s.iapLedgerTx(ctx, r.Route, r.TxnID, func(tx pgx.Tx) (bool, error) {
					cur, ok, err := iapLedgerReread(ctx, tx, r.Route, r.TxnID)
					if err != nil || !ok || cur.State != "revoked" {
						return false, err
					}
					count, open, err := iapTxnRefunds(ctx, tx, r.Route, r.TxnID)
					if err != nil || open != 0 {
						return false, err
					}
					// 환불 시각 전에 끝난 달의 인식을 먼저 적는다. 그래야 아래 잔액의 revenue가 "환불 때까지 인식한 금액 R"이다
					recognized, err := s.iapPostRecognition(ctx, tx, cfg, r.Route, r.TxnID, now)
					if err != nil {
						return false, err
					}
					bal, err := iapTxnBalances(ctx, tx, r.Route, r.TxnID)
					if err != nil {
						return false, err
					}
					at := cur.PurchasedAt
					if cur.RevokedAt != nil {
						at = *cur.RevokedAt
					}
					lines := refundLines(bal)
					memo := ""
					if cur.Partial > 0 {
						lines, memo = partialRefundLines(bal, cur.Partial, cur.Currency, cur.Kind == "subscription"), iapPartialMemo(cur.Partial)
					}
					if len(lines) == 0 {
						return false, nil
					}
					_, posted, err := s.iapInsertJournal(ctx, tx, iapJournalEntry{
						Key: fmt.Sprintf("refund:%s:%s:%d", r.Route, r.TxnID, count+1), Kind: "refund",
						Route: r.Route, TransactionID: r.TxnID, ProductID: cur.ProductID, PurchaseKind: cur.Kind,
						Country: cur.Country, Currency: cur.Currency, OccurredAt: at, Memo: memo, Lines: lines,
					})
					if posted && err == nil {
						res.Recognitions += recognized // 커밋이 실패하면 함께 되돌려지지만 수는 세어진다(로그용 수라 괜찮다)
					}
					return posted, err
				})
			},
			n: &res.Refunds,
		},
	}
	for _, st := range steps {
		if st.off {
			if st.done != nil {
				*st.done = true // 볼 것이 없다
			}
			continue
		}
		cursor, last, seen := st.from, st.from, 0 // cursor: 다음 쪽을 읽을 자리, last: 끝까지 본 마지막 줄
		done := false
	pages:
		for ctx.Err() == nil {
			page := iapLedgerBatch
			if st.max > 0 && st.max-seen < page {
				page = st.max - seen
			}
			rows, err := s.DB.Query(ctx, `SELECT `+iapLedgerRowCols+` FROM `+iapLedgerSource+` src
				WHERE `+iapLedgerPostable+` AND src.id > $1 AND `+st.where+` ORDER BY src.id LIMIT $2`, cursor, page)
			if err != nil {
				keep(err)
				break
			}
			list, err := iapScanLedgerRows(rows)
			if err != nil {
				keep(err)
				break
			}
			for _, r := range list {
				if ctx.Err() != nil {
					break pages
				}
				cursor = r.ID
				posted, err := st.post(r)
				if err != nil {
					if ctx.Err() != nil {
						break pages // 시간이 다 돼 끊긴 줄은 끝까지 본 것으로 치지 않는다(다음에 다시 본다)
					}
					keep(fmt.Errorf("route=%s id=%d: %w", r.Route, r.ID, err))
				} else if posted {
					*st.n++
				}
				last = r.ID
				seen++
			}
			if len(list) < page {
				done = true
				break
			}
			if st.max > 0 && seen >= st.max {
				break
			}
		}
		if st.next != nil {
			*st.next, *st.done = last, done
		}
	}
	return res, feeNext, feeDone, firstErr
}

// iapReverseJournal은 분개 하나를 뒤집는 반대 분개를 넣는다(차변과 대변을 바꾼다). 한 분개는 한 번만 뒤집힌다(reverses_id UNIQUE, 멱등 키).
// 부르는 쪽의 트랜잭션에서 돈다.
func (s *Kit) iapReverseJournal(ctx context.Context, tx pgx.Tx, id int64, at time.Time, memo, actor string) (int64, bool, error) {
	var e iapJournalEntry
	var route, txn, product, pkind, country *string
	if err := tx.QueryRow(ctx, `SELECT route, transaction_id, product_id, purchase_kind, country, currency FROM iap_journal WHERE id=$1`, id).
		Scan(&route, &txn, &product, &pkind, &country, &e.Currency); err != nil {
		return 0, false, err
	}
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	e.Route, e.TransactionID, e.ProductID, e.PurchaseKind, e.Country = deref(route), deref(txn), deref(product), deref(pkind), deref(country)
	rows, err := tx.Query(ctx, `SELECT account, debit_milli, credit_milli FROM iap_journal_lines WHERE journal_id=$1 ORDER BY id`, id)
	if err != nil {
		return 0, false, err
	}
	for rows.Next() {
		var l iapJournalLine
		if err = rows.Scan(&l.Account, &l.Credit, &l.Debit); err != nil { // 바꿔 읽는다
			rows.Close()
			return 0, false, err
		}
		e.Lines = append(e.Lines, l)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, false, err
	}
	e.Key, e.Kind, e.ReversesID, e.OccurredAt, e.Memo, e.Actor = fmt.Sprintf("reversal:%d", id), "reversal", id, at, memo, actor
	return s.iapInsertJournal(ctx, tx, e)
}

// iapLedgerHealth는 장부의 완전성 점검 결과다. GET /admin/iap/ledger/health, /admin/iap/stats의 ledger.
// missing* 칸은 원장에 있는데 장부에 없는 것이다. 정기 처리가 1분마다 채우므로 방금 생긴 거래는 잠깐 보일 수 있다.
// *Stale은 그 가운데 1시간 넘게 빠진 것이고, 0이 아니면 경보가 울린다.
type iapLedgerHealth struct {
	OK                    bool                  `json:"ok"`                    // 아래 점검이 모두 정상
	Journals              int                   `json:"journals"`              // 분개 수
	MissingPurchases      int                   `json:"missingPurchases"`      // 구매 분개가 없는 운영 거래(가격 있음)
	MissingPurchasesStale int                   `json:"missingPurchasesStale"` // 그 가운데 넣은 지 1시간이 넘은 것
	MissingRefunds        int                   `json:"missingRefunds"`        // 환불됐는데 환불 분개가 없는 거래(구매 분개는 있음)
	MissingRefundsStale   int                   `json:"missingRefundsStale"`   // 그 가운데 환불 기록이 1시간이 넘은 것
	MissingReversals      int                   `json:"missingReversals"`      // 환불이 되돌려졌는데 반대 분개가 없는 거래
	Unbalanced            int                   `json:"unbalanced"`            // 차변 합 ≠ 대변 합인 분개(0이어야 한다. DB 트리거가 막는다)
	Totals                []iapLedgerTotal      `json:"totals"`                // 통화별 전체 차변·대변 합(같아야 한다)
	SkippedFree           int                   `json:"skippedFree"`           // 가격이 0이라 적지 않은 운영 거래(무료 체험 등)
	SkippedNoPrice        int                   `json:"skippedNoPrice"`        // 가격이나 통화를 몰라 적지 않은 운영 거래(구글 주문 조회 실패 등). 가격이 채워지면 적힌다
	NoCountry             int                   `json:"noCountry"`             // 부가세율이 설정됐는데 나라를 몰라 부가세 줄 없이 적힌 구매 분개
	RecognitionDue        int                   `json:"recognitionDue"`        // 끝난 달인데 수익 인식 분개가 아직 없는 구독 거래(10분마다 채운다)
	RecognitionDueStale   int                   `json:"recognitionDueStale"`   // 그 가운데 밀린 달이 끝난 지 1시간이 넘은 것(경보)
	RecognitionUnknown    int                   `json:"recognitionUnknown"`    // 서비스 기간의 끝을 몰라 인식을 기다리는 구독 거래(유예 중이고 요금제 주기를 모름 등)
	LastRunAt             *time.Time            `json:"lastRunAt,omitempty"`   // 이 서버가 장부 단계를 마지막으로 돌린 때
	LastPosted            int                   `json:"lastPosted"`            // 그때 적은 분개 수
	LastError             string                `json:"lastError,omitempty"`   // 그때의 오류
	Config                iapLedgerHealthConfig `json:"config"`
}

type iapLedgerTotal struct {
	Currency string `json:"currency"`
	Debit    int64  `json:"debitMilli"`
	Credit   int64  `json:"creditMilli"`
}

type iapLedgerHealthConfig struct {
	Timezone           string                       `json:"timezone"`
	VATRates           map[string]int               `json:"vatRates"` // 나라마다 만분율
	Fee                bool                         `json:"fee"`      // 수수료 분개를 적는지(한 스토어라도)
	FeeOnNet           bool                         `json:"feeOnNet"` // 옛 설정 FeeOnNet의 값(스토어별 값은 fees)
	Fees               map[string]iapFeeHealthEntry `json:"fees"`     // 스토어마다 수수료 설정
	FeeSource          string                       `json:"feeSource"`
	FeeLegacyIgnored   bool                         `json:"feeLegacyIgnored,omitempty"` // Fees와 옛 FeeRate를 함께 줘서 FeeRate를 보지 않았다
	ProductRecognition string                       `json:"productRecognition"`
	KeepYears          int                          `json:"keepYears"` // 0이면 지우지 않는다
	Problem            string                       `json:"problem,omitempty"`
}

// iapFeeHealthEntry는 스토어 하나의 수수료 설정을 보여 준다.
type iapFeeHealthEntry struct {
	RateBP     int  `json:"rateBP"`   // 함수로 정하면 0
	RateFunc   bool `json:"rateFunc"` // 거래마다 함수로 정한다(StoreFee.Rate, 옛 FeeRate)
	OnNet      bool `json:"onNet"`
	VATOnFeeBP int  `json:"vatOnFeeBP"`
}

// iapLedgerCheck는 완전성 점검을 한다. 원장 두 테이블을 장부와 맞춰 센다.
func (s *Kit) iapLedgerCheck(ctx context.Context) (iapLedgerHealth, error) {
	var h iapLedgerHealth
	cfg, cfgErr := s.ledgerConfig()
	problem := ""
	if cfgErr != nil {
		problem, cfg = cfgErr.Error(), defaultLedgerConfig
	}
	recognition := RecognizeDeferred
	if cfg.productImmediate {
		recognition = RecognizeImmediate
	}
	fees := map[string]iapFeeHealthEntry{}
	for route, f := range cfg.fees {
		e := iapFeeHealthEntry{RateFunc: f.rate != nil, OnNet: f.onNet, VATOnFeeBP: f.vatBP}
		if f.rate == nil {
			e.RateBP = f.rateBP
		}
		fees[route] = e
	}
	h.Config = iapLedgerHealthConfig{Timezone: cfg.tz, VATRates: cfg.vat, Fee: len(cfg.fees) > 0, FeeOnNet: cfg.feeOnNetLegacy, Fees: fees,
		FeeSource: cfg.feeSource, FeeLegacyIgnored: cfg.feeLegacyIgnored, ProductRecognition: recognition, KeepYears: cfg.keepYears, Problem: problem}
	countries := make([]string, 0, len(cfg.vat))
	for c, r := range cfg.vat {
		if r > 0 {
			countries = append(countries, c)
		}
	}
	stale := time.Now().Add(-iapLedgerStaleAfter)
	openRefund := `EXISTS (SELECT 1 FROM iap_journal r WHERE r.route = src.route AND r.transaction_id = src.transaction_id AND r.kind = 'refund'
		AND NOT EXISTS (SELECT 1 FROM iap_journal v WHERE v.reverses_id = r.id))`
	hasPurchase := `EXISTS (SELECT 1 FROM iap_journal j WHERE j.event_key = 'purchase:' || src.route || ':' || src.transaction_id)`
	err := s.DB.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM iap_journal)::int,
			count(*) FILTER (WHERE `+iapLedgerPostable+` AND NOT `+hasPurchase+`)::int,
			count(*) FILTER (WHERE `+iapLedgerPostable+` AND NOT `+hasPurchase+` AND src.created_at < $1)::int,
			count(*) FILTER (WHERE `+iapLedgerPostable+` AND src.state = 'revoked' AND `+hasPurchase+` AND NOT `+openRefund+`)::int,
			count(*) FILTER (WHERE `+iapLedgerPostable+` AND src.state = 'revoked' AND `+hasPurchase+` AND NOT `+openRefund+` AND src.updated_at < $1)::int,
			count(*) FILTER (WHERE `+iapLedgerPostable+` AND `+iapStaleRefund+`)::int,
			count(*) FILTER (WHERE src.env = 'production' AND src.price_milli = 0)::int,
			count(*) FILTER (WHERE src.env = 'production' AND (src.price_milli IS NULL OR (src.price_milli > 0 AND src.currency IS NULL)))::int,
			(SELECT count(*) FROM (SELECT l.journal_id FROM iap_journal_lines l GROUP BY l.journal_id HAVING sum(l.debit_milli) <> sum(l.credit_milli)) u)::int,
			(SELECT count(*) FROM iap_journal j WHERE j.kind = 'purchase' AND j.country IS NULL AND cardinality($2::text[]) > 0)::int
		FROM `+iapLedgerSource+` src`, stale, countries).
		Scan(&h.Journals, &h.MissingPurchases, &h.MissingPurchasesStale, &h.MissingRefunds, &h.MissingRefundsStale, &h.MissingReversals,
			&h.SkippedFree, &h.SkippedNoPrice, &h.Unbalanced, &h.NoCountry)
	if err != nil {
		return h, err
	}
	rows, err := s.DB.Query(ctx, `SELECT j.currency, coalesce(sum(l.debit_milli), 0)::bigint, coalesce(sum(l.credit_milli), 0)::bigint
		FROM iap_journal j JOIN iap_journal_lines l ON l.journal_id = j.id GROUP BY j.currency ORDER BY j.currency`)
	if err != nil {
		return h, err
	}
	defer rows.Close()
	h.Totals = []iapLedgerTotal{}
	balanced := true
	for rows.Next() {
		var t iapLedgerTotal
		if err = rows.Scan(&t.Currency, &t.Debit, &t.Credit); err != nil {
			return h, err
		}
		balanced = balanced && t.Debit == t.Credit
		h.Totals = append(h.Totals, t)
	}
	if err = rows.Err(); err != nil {
		return h, err
	}
	// 수익 인식이 밀렸는지(설정이 틀렸으면 장부를 적지 않으니 보지 않는다)
	if cfgErr == nil {
		now := s.ledgerNow()
		st, err := s.iapRecognitionStatus(ctx, s.DB, cfg, now, now.Add(-iapLedgerStaleAfter))
		if err != nil {
			return h, err
		}
		h.RecognitionDue, h.RecognitionDueStale, h.RecognitionUnknown = st.Due, st.DueStale, st.Unknown
	}
	s.iapMu.Lock()
	if !s.ledgerRunAt.IsZero() {
		at := s.ledgerRunAt
		h.LastRunAt = &at
	}
	h.LastPosted, h.LastError = s.ledgerPosted, s.ledgerLastErr
	s.iapMu.Unlock()
	h.OK = balanced && cfgErr == nil && h.MissingPurchasesStale == 0 && h.MissingRefundsStale == 0 && h.MissingReversals == 0 && h.Unbalanced == 0 && h.LastError == "" &&
		h.RecognitionDueStale == 0
	return h, nil
}

// iapLedgerAlerts는 점검 결과에서 사람이 봐야 하는 것을 고른다.
func iapLedgerAlerts(h iapLedgerHealth) []iapAlert {
	var out []iapAlert
	if h.Config.Problem != "" {
		out = append(out, iapAlert{"ledger:config", h.Config.Problem})
	}
	if n := h.MissingPurchasesStale + h.MissingRefundsStale + h.MissingReversals + h.RecognitionDueStale; n > 0 {
		out = append(out, iapAlert{"ledger:missing", fmt.Sprintf("ledger is missing %d journals for over 1h (purchases=%d refunds=%d reversals=%d recognitions=%d, see /admin/iap/ledger/health)",
			n, h.MissingPurchasesStale, h.MissingRefundsStale, h.MissingReversals, h.RecognitionDueStale)})
	}
	unbalancedTotals := 0
	for _, t := range h.Totals {
		if t.Debit != t.Credit {
			unbalancedTotals++
		}
	}
	if h.Unbalanced > 0 || unbalancedTotals > 0 {
		out = append(out, iapAlert{"ledger:unbalanced", fmt.Sprintf("ledger is unbalanced: %d journals, %d currencies (debit != credit)", h.Unbalanced, unbalancedTotals)})
	}
	if h.LastError != "" {
		out = append(out, iapAlert{"ledger:error", "ledger step failed: " + h.LastError})
	}
	return out
}

// iapAlertHourly는 경보 하나를 종류마다 한 시간에 한 번만 남긴다(1분마다 같은 경보가 쌓이지 않게).
func (s *Kit) iapAlertHourly(a iapAlert, now time.Time) {
	s.iapMu.Lock()
	if s.iapAlertedAt == nil {
		s.iapAlertedAt = map[string]time.Time{}
	}
	due := now.Sub(s.iapAlertedAt[a.Key]) >= time.Hour
	if due {
		s.iapAlertedAt[a.Key] = now
	}
	s.iapMu.Unlock()
	if due {
		s.alert(a.Msg)
	}
}

// purgeBefore는 보관 기간이 지나 지울 수 있는 달의 경계다: 이 날짜보다 앞선 달의 분개를 지운다.
// 달이 든 해가 끝난 뒤 keepYears년이 지난 다음 해 1월 1일부터 지운다(2026년의 분개는 keepYears=10이면 2037년 1월 1일부터).
// keepYears가 0 이하면 지우지 않는다(zero).
func (c *iapLedgerConfig) purgeBefore(now time.Time) time.Time {
	if c.keepYears <= 0 {
		return time.Time{}
	}
	return time.Date(now.In(c.loc).Year()-c.keepYears, 1, 1, 0, 0, 0, 0, time.UTC)
}

// iapLedgerPurge는 보관 기간이 지난 분개를 지운다(iap_ledger_purge 함수로만. 트리거가 다른 지우기를 막는다). 지운 분개 수를 준다.
func (s *Kit) iapLedgerPurge(ctx context.Context, now time.Time) (int64, error) {
	cfg, err := s.ledgerConfig()
	if err != nil {
		return 0, err
	}
	before := cfg.purgeBefore(now)
	if before.IsZero() {
		return 0, nil
	}
	var n int64
	err = s.DB.QueryRow(ctx, "SELECT iap_ledger_purge($1, $2)", before, iapPurgeBatch).Scan(&n)
	if err == nil && n > 0 {
		log.Printf("iap ledger purge: journals=%d (periods before %s)", n, before.Format("2006-01"))
	}
	return n, err
}

// iapLedgerStage는 정기 처리의 마지막 단계다: 빠진 분개 채우기, 10분마다 수익 인식(recognize.go)과 완전성 점검·경보,
// 하루에 한 번 보관 기간이 지난 분개 지우기.
// 앞 단계가 남긴 시간 안에서 최대 iapLedgerStageMax만 쓴다. 실패하거나 시간이 넘어도 다른 단계에 영향이 없다:
// 오류는 정기 처리의 결과 오류로 올리지 않고 로그와 경보로 알리며, 패닉은 이 단계 안에 가둔다. 남은 일은 다음 바퀴에 한다.
func (s *Kit) iapLedgerStage(jobCtx context.Context, res *iapSweepResult) {
	if jobCtx.Err() != nil {
		res.Cut++
		return
	}
	if _, err := s.ledgerConfig(); err != nil {
		return // 설정 문제는 켤 때 config 경보로 한 시간마다 알린다. 틀린 설정(시간대)으로 적지 않는다
	}
	if on, err := s.moduleOn(jobCtx, ModuleLedger); err != nil {
		return // DB 오류는 다음 바퀴에 다시
	} else if !on {
		if s.ledger != nil { // WithAccounting을 줬는데 테이블이 없다: 설정 실수라 한 번 알린다
			s.moduleOffOnce(ModuleLedger, "ledger stage")
		}
		return
	}
	ctx, cancel := context.WithTimeout(jobCtx, iapLedgerStageMax)
	defer cancel()
	now := time.Now()
	// 수수료 단계는 앞 바퀴가 멈춘 자리에서 이어 간다(ledgerFeeCur). 끝까지 본 뒤에는 그 자리 뒤의 새 거래만 보고,
	// iapLedgerFeeRescanEvery마다 처음부터 다시 본다(요율이 0이던 거래, 환불이 되돌려져 이제 적을 수 있는 거래).
	// 서버를 켠 뒤 첫 바퀴는 처음부터다. 그래서 수수료 설정을 나중에 켜면(다시 켜면) 지난 거래의 수수료도 모두 적힌다
	s.iapMu.Lock()
	if !s.ledgerFeeFull && now.Sub(s.ledgerFeeAt) >= iapLedgerFeeRescanEvery {
		s.ledgerFeeCur, s.ledgerFeeFull = 0, true
	}
	feeFrom := s.ledgerFeeCur
	s.iapMu.Unlock()
	var fill iapLedgerFillResult
	var fillErr error
	var feeNext int64
	var feeDone bool
	if iapSafely("ledger", func() { fill, feeNext, feeDone, fillErr = s.iapLedgerFillFrom(ctx, feeFrom, iapLedgerFeeRoundMax) }) {
		fillErr = errors.New("panic in ledger fill")
	} else {
		s.iapMu.Lock()
		s.ledgerFeeCur = feeNext
		if feeDone && s.ledgerFeeFull {
			s.ledgerFeeFull, s.ledgerFeeAt = false, now
		}
		s.iapMu.Unlock()
	}
	// 수익 인식(끝난 달만이라 10분마다). 채우기가 시간을 다 썼으면 다음 바퀴에 한다.
	// 한 바퀴의 시간 안에 후보를 다 못 보면 본 자리(ledgerRecogCur)를 남기고 다음 바퀴에 거기서 이어 간다(10분을 기다리지 않는다)
	s.iapMu.Lock()
	from := s.ledgerRecogCur
	recog := (from != iapRecogCursor{} || now.Sub(s.ledgerRecogAt) >= iapLedgerRecogEvery) && ctx.Err() == nil
	s.iapMu.Unlock()
	var recognized int
	var recogErr error
	if recog {
		var next iapRecogCursor
		var done bool
		panicked := iapSafely("ledger recognition", func() { recognized, next, done, recogErr = s.iapLedgerRecognizeFrom(ctx, from, 0) })
		if panicked {
			recogErr = errors.New("panic in ledger recognition")
		}
		s.iapMu.Lock()
		if done || panicked { // 한 번 다 돌았다(또는 패닉이라 같은 자리에서 되풀이하지 않게 처음부터 10분 뒤에)
			s.ledgerRecogCur, s.ledgerRecogAt = iapRecogCursor{}, now
		} else {
			s.ledgerRecogCur = next
		}
		s.iapMu.Unlock()
	}
	res.Journaled = fill.posted() + recognized
	errText := ""
	if fillErr != nil && jobCtx.Err() == nil {
		errText = fmt.Sprintf("%d failed, first: %v", fill.Failed, fillErr)
		if ctx.Err() != nil && fill.Failed == 0 {
			errText = "" // 단계 시간이 다 된 것은 실패가 아니다. 다음 바퀴에 이어서 한다
		}
	}
	if recogErr != nil && ctx.Err() == nil {
		if errText != "" {
			errText += "; "
		}
		errText += recogErr.Error()
	}
	s.iapMu.Lock()
	if errText != "" && errText != s.ledgerLastErr {
		log.Printf("iap ledger fill: %s", errText) // 같은 오류가 이어지면 다시 적지 않는다(경보가 한 시간마다 알린다)
	}
	s.ledgerRunAt, s.ledgerPosted, s.ledgerLastErr = now, fill.posted()+recognized, errText
	check := now.Sub(s.ledgerCheckedAt) >= iapLedgerCheckEvery
	if check {
		s.ledgerCheckedAt = now
	}
	purge := now.Sub(s.ledgerPurgedAt) >= iapPurgeEvery
	if purge {
		s.ledgerPurgedAt = now
	}
	s.iapMu.Unlock()
	if check && ctx.Err() == nil {
		iapSafely("ledger check", func() {
			h, err := s.iapLedgerCheck(ctx)
			if err != nil {
				log.Printf("iap ledger check failed: %v", err)
				return
			}
			for _, a := range iapLedgerAlerts(h) {
				s.iapAlertHourly(a, now)
			}
		})
	}
	if purge && ctx.Err() == nil {
		iapSafely("ledger purge", func() {
			if _, err := s.iapLedgerPurge(ctx, now); err != nil && ctx.Err() == nil {
				log.Printf("iap ledger purge failed: %v", err)
			}
			if _, err := s.iapReconPurge(ctx, now); err != nil && ctx.Err() == nil {
				log.Printf("iap recon purge failed: %v", err)
			}
		})
	}
}

// iapAdminLedgerHealth는 장부의 완전성 점검 결과를 준다. GET /admin/iap/ledger/health
// 응답 모양은 iapLedgerHealth다. ok가 false면 무엇이 빠졌는지 칸을 본다. 금액은 통화별 합계만 있고 거래 ID는 없다.
func (s *Kit) iapAdminLedgerHealth(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	h, err := s.iapLedgerCheck(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, 200, h)
	return nil
}
