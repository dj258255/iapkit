package iap

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var (
	_ Settler = (*Toss)(nil)
	_ Settler = (*Stripe)(nil)
	_ Settler = (*PayPal)(nil)
	_ Settler = (*FakePG)(nil)
)

var settleFrom, settleTo = time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 15, 0, 0, 0, time.UTC) // 12월(KST)

func TestTossSettlements(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Path != "/v1/settlements" {
			t.Errorf("path %s", r.URL.Path)
		}
		io.WriteString(w, `[
		 {"paymentKey":"pk1","orderId":"o1","transactionKey":"tx1","currency":"KRW","amount":4900,"payOutAmount":4740,"supplyAmount":146,"vat":14,"interestFee":0,
		  "approvedAt":"2026-12-03T10:00:00+09:00","paidOutDate":"2026-12-06","cancel":null},
		 {"paymentKey":"pk1","orderId":"o1","transactionKey":"tx2","currency":"KRW","amount":-1000,"payOutAmount":-970,"supplyAmount":-27,"vat":-3,
		  "approvedAt":"2026-12-03T10:00:00+09:00","cancel":{"canceledAt":"2026-12-04T09:00:00+09:00"}},
		 {"paymentKey":"pk2","orderId":"o2","transactionKey":"tx3","currency":"USD","amount":10.50,"payOutAmount":10.08,"supplyAmount":0.38,"vat":0.04,
		  "approvedAt":"2026-12-05T10:00:00+09:00","cancel":null}]`+strings.Repeat(" ", 2<<20))
	}))
	defer srv.Close()
	lines, err := NewToss(TossConfig{SecretKey: "test_sk_x", BaseURL: srv.URL}).Settlements(context.Background(), settleFrom, settleTo)
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || !strings.Contains(queries[0], "startDate=2026-12-01") || !strings.Contains(queries[0], "endDate=2026-12-31") {
		t.Fatalf("query %v", queries)
	}
	if len(lines) != 3 {
		t.Fatalf("lines %+v", lines)
	}
	if l := lines[2]; l.Amount != 1050 || l.Fee != 42 || l.Net != 1008 || l.Currency != "USD" {
		t.Fatalf("달러 %+v", l)
	}
	p, c := lines[0], lines[1]
	if p.Kind != SettlePayment || p.OrderID != "o1" || p.ProviderKey != "pk1" || p.Amount != 4900 || p.Fee != 160 || p.Net != 4740 || p.PayoutOn.IsZero() {
		t.Fatalf("payment %+v", p)
	}
	// 취소: 부호가 음수로 와도 양수로 와도 금액은 절댓값, 정산액은 −
	if c.Kind != SettleCancel || c.Amount != 1000 || c.Net != -970 || c.At.Day() != 4 {
		t.Fatalf("cancel %+v", c)
	}
}

func TestStripeSettlements(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		switch {
		case r.URL.Path == "/v1/checkout/sessions":
			if r.URL.Query().Get("payment_intent") != "pi_2" {
				t.Errorf("session lookup %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"data":[{"id":"cs_2","metadata":{"order_id":"o2"}}]}`)
		case r.URL.Query().Get("starting_after") == "":
			io.WriteString(w, `{"has_more":true,"data":[
			 {"id":"txn_1","type":"charge","amount":1050,"fee":61,"net":989,"currency":"usd","created":1765000000,"available_on":1765400000,
			  "source":{"id":"ch_1","object":"charge","payment_intent":"pi_1","metadata":{"order_id":"o1"}}},
			 {"id":"txn_p","type":"payout","amount":-5000,"fee":0,"net":-5000,"currency":"usd","created":1765000100,"source":{"id":"po_1","object":"payout"}}]}`)
		default:
			io.WriteString(w, `{"has_more":false,"data":[
			 {"id":"txn_2","type":"refund","amount":-500,"fee":0,"net":-500,"currency":"usd","created":1765000200,
			  "source":{"id":"re_1","object":"refund","amount":700,"currency":"eur","payment_intent":"pi_2","metadata":{}}},
			 {"id":"txn_3","type":"adjustment","amount":-1050,"fee":1500,"net":-2550,"currency":"usd","created":1765000300,
			  "source":{"id":"dp_1","object":"dispute","payment_intent":"pi_1","metadata":{"order_id":"o1"}}}]}`)
		}
	}))
	defer srv.Close()
	lines, err := NewStripe(StripeConfig{SecretKey: "sk_test_x", BaseURL: srv.URL}).Settlements(context.Background(), settleFrom, settleTo)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 {
		t.Fatalf("payout을 빼고 셋: %+v", lines)
	}
	if !strings.Contains(paths[0], "created%5Bgte%5D=") || !strings.Contains(paths[0], "expand%5B%5D=data.source") || !strings.Contains(paths[1], "starting_after=txn_p") {
		t.Fatalf("paths %v", paths)
	}
	if l := lines[0]; l.Kind != SettlePayment || l.OrderID != "o1" || l.Amount != 1050 || l.Fee != 61 || l.Net != 989 || l.Currency != "USD" || l.Ref != "pi_1" {
		t.Fatalf("charge %+v", l)
	}
	if l := lines[1]; l.Kind != SettleCancel || l.OrderID != "o2" || l.Amount != 700 || l.Currency != "EUR" || l.Net != -500 || l.NetCurrency != "USD" {
		t.Fatalf("refund %+v", l)
	}
	if l := lines[2]; l.Kind != SettleDispute || l.OrderID != "o1" || l.Fee != 1500 {
		t.Fatalf("dispute %+v", l)
	}
}

func TestPayPalSettlements(t *testing.T) {
	p, f := newFakePayPal(t, func(r *http.Request, _ string) (int, string) {
		if r.URL.Path != "/v1/reporting/transactions" {
			t.Errorf("path %s", r.URL.Path)
		}
		if r.URL.Query().Get("page") == "2" {
			return 200, `{"total_pages":2,"transaction_details":[
			 {"transaction_info":{"transaction_id":"R1","paypal_reference_id":"C1","transaction_event_code":"T1107",
			  "transaction_amount":{"currency_code":"USD","value":"-5.00"},"fee_amount":{"currency_code":"USD","value":"0.15"},"transaction_initiation_date":"2026-12-05T00:00:00Z"}}]}`
		}
		return 200, `{"total_pages":2,"transaction_details":[
		 {"transaction_info":{"transaction_id":"C1","transaction_event_code":"T0006","custom_field":"o1",
		  "transaction_amount":{"currency_code":"USD","value":"10.50"},"fee_amount":{"currency_code":"USD","value":"-0.61"},"transaction_initiation_date":"2026-12-03T00:00:00Z"}},
		 {"transaction_info":{"transaction_id":"W1","transaction_event_code":"T0400",
		  "transaction_amount":{"currency_code":"USD","value":"-900.00"},"transaction_initiation_date":"2026-12-03T00:00:00Z"}},
		 {"transaction_info":{"transaction_id":"H1","transaction_event_code":"T1503","transaction_amount":{"currency_code":"USD","value":"-3.00"}}}]}`
	})
	lines, err := p.Settlements(context.Background(), settleFrom, settleTo)
	if err != nil {
		t.Fatal(err)
	}
	q := f.reqs[0].URL.Query()
	if q.Get("start_date") != "2026-11-30T15:00:00Z" || q.Get("end_date") != "2026-12-31T14:59:59Z" || q.Get("page_size") != "500" {
		t.Fatalf("query %v", q)
	}
	if len(lines) != 2 {
		t.Fatalf("lines %+v", lines)
	}
	if l := lines[0]; l.Kind != SettlePayment || l.OrderID != "o1" || l.Amount != 1050 || l.Fee != 61 || l.Net != 989 {
		t.Fatalf("capture %+v", l)
	}
	// 환불 줄은 custom_field가 없어도 원 거래에서 주문 번호를 이어받는다. 돌려받은 수수료는 −, 정산액은 −500 + 15
	if l := lines[1]; l.Kind != SettleCancel || l.OrderID != "o1" || l.Amount != 500 || l.Fee != -15 || l.Net != -485 {
		t.Fatalf("refund %+v", l)
	}
}

func TestPayPalSettlementsSplit31Days(t *testing.T) {
	var starts []string
	p, _ := newFakePayPal(t, func(r *http.Request, _ string) (int, string) {
		starts = append(starts, r.URL.Query().Get("start_date"))
		return 200, `{"total_pages":1,"transaction_details":[]}`
	})
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := p.Settlements(context.Background(), from, from.AddDate(0, 0, 70)); err != nil {
		t.Fatal(err)
	}
	if len(starts) != 3 || starts[1] != "2026-02-01T00:00:00Z" {
		t.Fatalf("31일씩 나눔 %v", starts)
	}
}
