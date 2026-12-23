package iap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 정산 내역(spec.md 16.10). 공급자가 건마다 떼어 간 수수료와 정산액을 API로 받아 원장과 맞춘다.
//
// 건별 정산 API가 있는 공급자만 Settler를 구현한다(2026-12 조사).
//   - 토스: GET /v1/settlements(정산 매출일 기준, 결제 다음 날부터 보인다)
//   - Stripe: GET /v1/balance_transactions(거래 생성 시각 기준). 환불 · 분쟁은 음수다
//   - PayPal: GET /v1/reporting/transactions(거래 일시 기준, 한 번에 31일까지). 계정에서 Transaction Search를 켜야 한다고 알려져 있다(문서로 확인 못 함)
//   - PortOne V2: 건별 수수료 API가 없다(콘솔 엑셀만). 나이스 Start: 정산 API 문서가 "개발 중"이다. 둘은 구현하지 않는다
//
// 실제 응답으로 확인하지 못한 것: 토스 취소 건 금액의 부호, PayPal 환불 줄에 custom_field가 오는지, Stripe 결제 줄의 metadata.
// 그래서 금액은 절댓값으로 받고 종류(Kind)로 방향을 정한다. 주문 번호를 못 찾은 줄은 Ref만 채워 보낸다(키트가 '보고서에만 있음'으로 보인다)

// SettlementLine은 정산 내역의 한 건이다. 금액은 최소 단위 정수다.
type SettlementLine struct {
	Kind        string    // SettlePayment, SettleCancel, SettleDispute
	OrderID     string    // 우리 주문 번호(알면)
	ProviderKey string    // 우리가 저장한 결제 키(알면)
	Ref         string    // 공급자 쪽 이 거래의 번호(주문 번호를 못 찾았을 때 줄을 가리킨다)
	Amount      int64     // 거래 금액의 절댓값
	Fee         int64     // 공급자가 뗀 수수료(부가세 포함). 취소에서 수수료를 돌려주면 음수
	Net         int64     // 정산액. 받으면 +, 돌려주면 −
	Currency    string    // 거래 통화(대문자)
	NetCurrency string    // 정산 통화(비면 Currency와 같다)
	At          time.Time // 거래 시각
	PayoutOn    time.Time // 지급(예정)일. 모르면 0
}

const (
	SettlePayment = "payment"
	SettleCancel  = "cancel"
	SettleDispute = "dispute"
)

// SettleMaxLines는 한 번에 받는 정산 줄의 상한이다(넘으면 오류. 기간을 줄여 다시 부른다)
const SettleMaxLines = 200_000

// Settler는 [from, to) 사이의 정산 내역을 준다. 결제 · 취소 · 분쟁 말고 지급(payout)이나 계정 수수료 같은 줄은 빼고 준다
type Settler interface {
	Settlements(ctx context.Context, from, to time.Time) ([]SettlementLine, error)
}

// Settlements는 토스 정산 내역이다. 날짜는 한국 시간의 정산 매출일(soldDate)이다: [from, to)를 날짜로 바꿔 끝 날짜까지 받는다.
// 응답에 최대 60초가 걸릴 수 있다고 문서가 말한다(Client 시간 제한을 그보다 길게)
func (t *Toss) Settlements(ctx context.Context, from, to time.Time) ([]SettlementLine, error) {
	start, end := from.In(kst).Format("2006-01-02"), to.Add(-time.Nanosecond).In(kst).Format("2006-01-02")
	var out []SettlementLine
	for page := 1; ; page++ {
		q := url.Values{"startDate": {start}, "endDate": {end}, "dateType": {"soldDate"}, "page": {strconv.Itoa(page)}, "size": {"5000"}}
		data, err := t.call(ctx, http.MethodGet, "/v1/settlements?"+q.Encode(), nil, "")
		if err != nil {
			return nil, err
		}
		var rows []struct {
			PaymentKey   string      `json:"paymentKey"`
			OrderID      string      `json:"orderId"`
			TxKey        string      `json:"transactionKey"`
			Currency     string      `json:"currency"`
			Amount       json.Number `json:"amount"`
			PayOutAmount json.Number `json:"payOutAmount"`
			SupplyAmount json.Number `json:"supplyAmount"`
			VAT          json.Number `json:"vat"`
			InterestFee  json.Number `json:"interestFee"`
			ApprovedAt   string      `json:"approvedAt"`
			PaidOutDate  string      `json:"paidOutDate"`
			Cancel       *struct {
				CanceledAt string `json:"canceledAt"`
			} `json:"cancel"`
		}
		if err = json.Unmarshal(data, &rows); err != nil {
			return nil, fmt.Errorf("iap: toss settlements: %w", err)
		}
		for _, r := range rows {
			cur := upperOr(r.Currency, "KRW")
			var v [5]int64 // 거래 금액, 정산액, 공급가액, 부가세, 무이자 수수료
			for i, n := range []json.Number{r.Amount, r.PayOutAmount, r.SupplyAmount, r.VAT, r.InterestFee} {
				m, neg, err := money{Currency: cur, Value: n.String()}.minor()
				if err != nil {
					return nil, fmt.Errorf("iap: toss settlements: %w", err)
				}
				if neg {
					m = -m
				}
				v[i] = m
			}
			l := SettlementLine{Kind: SettlePayment, OrderID: r.OrderID, ProviderKey: r.PaymentKey, Ref: r.TxKey,
				Amount: abs64(v[0]), Fee: v[2] + v[3] + v[4], Currency: cur}
			at := r.ApprovedAt
			if r.Cancel != nil {
				l.Kind, at = SettleCancel, r.Cancel.CanceledAt
				l.Net = -abs64(v[1])
			} else {
				l.Net = abs64(v[1])
			}
			l.At, _ = time.Parse(time.RFC3339, at)
			l.PayoutOn, _ = time.ParseInLocation("2006-01-02", r.PaidOutDate, kst)
			out = append(out, l)
		}
		if len(out) > SettleMaxLines {
			return nil, fmt.Errorf("iap: toss settlements: more than %d lines, use a shorter range", SettleMaxLines)
		}
		if len(rows) < 5000 {
			return out, nil
		}
	}
}

// Settlements는 Stripe 잔액 거래(balance transaction)다. 결제(charge, payment), 환불(refund, payment_refund),
// 분쟁(adjustment 중 dispute에서 온 것)만 준다. 주문 번호는 원 객체의 metadata.order_id(우리가 넣었다)에서,
// 없으면 PaymentIntent로 Checkout Session을 찾아 그 metadata에서 읽는다
func (s *Stripe) Settlements(ctx context.Context, from, to time.Time) ([]SettlementLine, error) {
	var out []SettlementLine
	orders := map[string]string{} // PaymentIntent → 주문 번호
	after := ""
	for {
		q := url.Values{"created[gte]": {strconv.FormatInt(from.Unix(), 10)}, "created[lt]": {strconv.FormatInt(to.Unix(), 10)},
			"limit": {"100"}, "expand[]": {"data.source"}}
		if after != "" {
			q.Set("starting_after", after)
		}
		data, err := s.call(ctx, http.MethodGet, "/v1/balance_transactions?"+q.Encode(), nil, "")
		if err != nil {
			return nil, err
		}
		var page struct {
			Data []struct {
				ID          string `json:"id"`
				Type        string `json:"type"`
				Amount      int64  `json:"amount"`
				Fee         int64  `json:"fee"`
				Net         int64  `json:"net"`
				Currency    string `json:"currency"`
				Created     int64  `json:"created"`
				AvailableOn int64  `json:"available_on"`
				Source      struct {
					ID            string            `json:"id"`
					Object        string            `json:"object"`
					Amount        int64             `json:"amount"`
					Currency      string            `json:"currency"`
					PaymentIntent json.RawMessage   `json:"payment_intent"`
					Metadata      map[string]string `json:"metadata"`
					Charge        json.RawMessage   `json:"charge"`
				} `json:"source"`
			} `json:"data"`
			HasMore bool `json:"has_more"`
		}
		if err = json.Unmarshal(data, &page); err != nil {
			return nil, fmt.Errorf("iap: stripe balance transactions: %w", err)
		}
		for _, b := range page.Data {
			after = b.ID
			var kind string
			switch {
			case b.Type == "charge" || b.Type == "payment":
				kind = SettlePayment
			case b.Type == "refund" || b.Type == "payment_refund":
				kind = SettleCancel
			case b.Type == "adjustment" && b.Source.Object == "dispute":
				kind = SettleDispute
			default:
				continue // payout, stripe_fee 같은 계정 줄
			}
			pi := rawID(b.Source.PaymentIntent)
			order := b.Source.Metadata["order_id"]
			if order == "" && pi != "" {
				if order, err = s.orderOfIntent(ctx, pi, orders); err != nil {
					return nil, err
				}
			}
			// 잔액 거래의 금액은 정산 통화다. 다른 통화로 받은 결제는 원 객체의 금액과 통화가 우리 주문의 것이다
			netCur := strings.ToUpper(b.Currency)
			amount, cur := abs64(b.Amount), netCur
			if b.Source.Currency != "" && b.Source.Amount != 0 {
				amount, cur = abs64(b.Source.Amount), strings.ToUpper(b.Source.Currency)
			}
			out = append(out, SettlementLine{Kind: kind, OrderID: order, Ref: firstNonEmpty(pi, b.Source.ID, b.ID),
				Amount: amount, Fee: b.Fee, Net: b.Net, Currency: cur, NetCurrency: netCur,
				At: time.Unix(b.Created, 0).UTC(), PayoutOn: time.Unix(b.AvailableOn, 0).UTC()})
		}
		if len(out) > SettleMaxLines {
			return nil, fmt.Errorf("iap: stripe settlements: more than %d lines, use a shorter range", SettleMaxLines)
		}
		if !page.HasMore || len(page.Data) == 0 {
			return out, nil
		}
	}
}

// orderOfIntent는 PaymentIntent를 만든 Checkout Session의 주문 번호다(GET /v1/checkout/sessions?payment_intent=)
func (s *Stripe) orderOfIntent(ctx context.Context, pi string, cache map[string]string) (string, error) {
	if v, ok := cache[pi]; ok {
		return v, nil
	}
	data, err := s.call(ctx, http.MethodGet, "/v1/checkout/sessions?"+url.Values{"payment_intent": {pi}, "limit": {"1"}}.Encode(), nil, "")
	if err != nil {
		return "", err
	}
	var list struct {
		Data []struct {
			ID                string            `json:"id"`
			ClientReferenceID string            `json:"client_reference_id"`
			Metadata          map[string]string `json:"metadata"`
		} `json:"data"`
	}
	if err = json.Unmarshal(data, &list); err != nil {
		return "", fmt.Errorf("iap: stripe sessions: %w", err)
	}
	v := ""
	if len(list.Data) > 0 {
		v = firstNonEmpty(list.Data[0].Metadata["order_id"], list.Data[0].ClientReferenceID)
	}
	cache[pi] = v
	return v, nil
}

// Settlements는 PayPal 거래 검색이다. 한 번에 31일까지라 나눠 부른다. 주문 번호는 custom_field(우리가 custom_id로 넣었다)에서 읽고,
// 없으면(환불 줄) 같은 응답의 원 거래(paypal_reference_id)에서 이어받는다. 이벤트 코드로 결제 · 환불 · 분쟁만 고른다(paypalSettleKind)
func (p *PayPal) Settlements(ctx context.Context, from, to time.Time) ([]SettlementLine, error) {
	var out []SettlementLine
	orderOf := map[string]string{} // capture(거래) 번호 → 주문 번호
	for start := from; start.Before(to); {
		end := start.Add(31 * 24 * time.Hour)
		if end.After(to) {
			end = to
		}
		for page := 1; ; page++ {
			q := url.Values{"start_date": {start.UTC().Format("2006-01-02T15:04:05Z")}, "end_date": {end.Add(-time.Second).UTC().Format("2006-01-02T15:04:05Z")},
				"fields": {"transaction_info"}, "page_size": {"500"}, "page": {strconv.Itoa(page)}}
			data, err := p.call(ctx, http.MethodGet, "/v1/reporting/transactions?"+q.Encode(), nil, "")
			if err != nil {
				return nil, err
			}
			var res struct {
				Details []struct {
					Info struct {
						ID      string `json:"transaction_id"`
						RefID   string `json:"paypal_reference_id"`
						Code    string `json:"transaction_event_code"`
						Amount  money  `json:"transaction_amount"`
						Fee     money  `json:"fee_amount"`
						Init    string `json:"transaction_initiation_date"`
						Custom  string `json:"custom_field"`
						Invoice string `json:"invoice_id"`
					} `json:"transaction_info"`
				} `json:"transaction_details"`
				TotalPages int `json:"total_pages"`
			}
			if err = json.Unmarshal(data, &res); err != nil {
				return nil, fmt.Errorf("iap: paypal transactions: %w", err)
			}
			for _, d := range res.Details {
				i := d.Info
				amt, neg, err := i.Amount.minor()
				if err != nil {
					return nil, err
				}
				fee, feeNeg, err := i.Fee.minor()
				if err != nil {
					return nil, err
				}
				if !feeNeg { // PayPal은 뗀 수수료를 음수로 적는다(우리는 +). 양수면 돌려받은 수수료다(우리는 −)
					fee = -fee
				}
				kind := paypalSettleKind(i.Code, amt, neg)
				if kind == "" {
					continue
				}
				order := firstNonEmpty(i.Custom, i.Invoice)
				if order == "" {
					order = orderOf[i.RefID]
				}
				if order != "" {
					orderOf[i.ID] = order
				}
				signed := amt
				if neg {
					signed = -amt
				}
				net := signed - fee // 잔액이 바뀐 만큼
				at, _ := time.Parse(time.RFC3339, i.Init)
				out = append(out, SettlementLine{Kind: kind, OrderID: order, Ref: firstNonEmpty(i.RefID, i.ID), Amount: amt, Fee: fee, Net: net,
					Currency: i.Amount.Currency, At: at.UTC()})
			}
			if len(out) > SettleMaxLines {
				return nil, fmt.Errorf("iap: paypal settlements: more than %d lines, use a shorter range", SettleMaxLines)
			}
			if page >= res.TotalPages {
				break
			}
		}
		start = end
	}
	return out, nil
}

// paypalSettleKind는 거래 이벤트 코드의 종류다. 출금(T04) · 환전(T02) · 계정 보류(T15) · 조정처럼 주문과 상관없는 줄은 ""다.
// 코드표(2026-12-23 확인): developer.paypal.com/docs/transaction-search/transaction-event-codes
func paypalSettleKind(code string, amt int64, neg bool) string {
	switch code {
	case "T1106", "T1107", "T1120": // 결제 되돌림, 환불, 승인 거래의 환불
		if neg {
			return SettleCancel
		}
	case "T1201", "T1202", "T1205": // 차지백, 차지백 되돌림, 차지백 보전
		return SettleDispute
	default:
		if strings.HasPrefix(code, "T00") && !neg && amt > 0 { // 받은 결제. 음수는 우리가 보낸 결제다
			return SettlePayment
		}
	}
	return ""
}

// money는 {currency_code, value}다. value는 부호가 붙을 수 있는 10진 글자다
type money struct {
	Currency string `json:"currency_code"`
	Value    string `json:"value"`
}

func (m money) minor() (v int64, neg bool, err error) {
	s := strings.TrimSpace(m.Value)
	if s == "" {
		return 0, false, nil
	}
	if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	}
	v, err = MinorFrom(s, m.Currency)
	return
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func upperOr(v, def string) string {
	if v == "" {
		return def
	}
	return strings.ToUpper(v)
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// rawID는 펼쳤거나(객체) 안 펼친(글자) Stripe 참조에서 ID를 꺼낸다
func rawID(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.ID
}

// Settlements는 시험용 정산 내역이다: Settled에서 [from, to) 안의 줄을 준다
func (f *FakePG) Settlements(_ context.Context, from, to time.Time) ([]SettlementLine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("Settlements")
	var out []SettlementLine
	for _, l := range f.Settled {
		if !l.At.Before(from) && l.At.Before(to) {
			out = append(out, l)
		}
	}
	return out, nil
}
