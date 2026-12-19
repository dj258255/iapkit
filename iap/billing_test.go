package iap

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 토스 자동결제 호출의 모양: 발급 · 청구 · 삭제, 거절 코드 분류
func TestTossBilling(t *testing.T) {
	ck := "ck_aaaaaaaaaaaaaaaaaaaaaaaa"
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var in map[string]any
		_ = json.Unmarshal(body, &in)
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Idempotency-Key"))
		switch {
		case r.URL.Path == "/v1/billing/authorizations/issue":
			if in["authKey"] != "auth_1" || in["customerKey"] != ck {
				t.Errorf("발급 본문 %v", in)
			}
			w.Write([]byte(`{"billingKey":"bk_1","customerKey":"` + ck + `","card":{"issuerCode":"61","number":"43301234****1234"}}`))
		case r.Method == "POST" && r.URL.Path == "/v1/billing/bk_1":
			if in["customerKey"] != ck || in["amount"] != float64(9900) || in["orderId"] != "b_1" {
				t.Errorf("청구 본문 %v", in)
			}
			w.Write([]byte(`{"paymentKey":"pk_1","orderId":"b_1","status":"DONE","totalAmount":9900,"balanceAmount":9900,"currency":"KRW","method":"카드","approvedAt":"2026-12-19T10:00:00+09:00"}`))
		case r.Method == "POST" && r.URL.Path == "/v1/billing/bk_stopped":
			w.WriteHeader(400)
			w.Write([]byte(`{"code":"INVALID_STOPPED_CARD","message":"정지된 카드"}`))
		case r.Method == "POST" && r.URL.Path == "/v1/billing/bk_poor":
			w.WriteHeader(400)
			w.Write([]byte(`{"code":"REJECT_CARD_PAYMENT","message":"한도 초과"}`))
		case r.Method == "DELETE" && r.URL.Path == "/v1/billing/bk_1":
			w.WriteHeader(200)
		case r.Method == "DELETE":
			w.WriteHeader(404)
			w.Write([]byte(`{"code":"NOT_FOUND_BILLING","message":"없음"}`))
		default:
			t.Errorf("모르는 호출 %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	tc := NewToss(TossConfig{SecretKey: "test_sk_x", BaseURL: srv.URL})
	ctx := context.Background()

	if p := tc.BillingParams(ck); p["customerKey"] != ck || p["method"] != "CARD" {
		t.Fatalf("창 값 %v", p)
	}
	if _, err := tc.IssueBillingKey(ctx, "short", map[string]string{"authKey": "a"}); err == nil {
		t.Fatal("규칙에 맞지 않는 customerKey를 보냈다")
	}
	if _, err := tc.IssueBillingKey(ctx, ck, map[string]string{"authKey": "a", "customerKey": "ck_other_bbbbbbbbbbbbbbbbbb"}); err == nil {
		t.Fatal("창이 돌려준 customerKey가 다른데 발급했다")
	}
	key, err := tc.IssueBillingKey(ctx, ck, map[string]string{"authKey": "auth_1", "customerKey": ck})
	if err != nil || key.Key != "bk_1" || key.CardIssuer != "61" || key.CardLast4 != "1234" {
		t.Fatalf("발급 %+v %v", key, err)
	}
	p, err := tc.ChargeBillingKey(ctx, BillingChargeRequest{Key: "bk_1", CustomerRef: ck, OrderID: "b_1", OrderName: "plus", Amount: 9900, Currency: "KRW", IdempotencyKey: "renew:ws_1:1:1"})
	if err != nil || p.State != PayPaid || p.ProviderKey != "pk_1" || p.Amount != 9900 {
		t.Fatalf("청구 %+v %v", p, err)
	}
	if _, err := tc.ChargeBillingKey(ctx, BillingChargeRequest{Key: "bk_1", CustomerRef: ck, OrderID: "b_1", Amount: 1, Currency: "USD", IdempotencyKey: "x"}); err == nil {
		t.Fatal("원화가 아닌 청구를 보냈다")
	}
	if _, err := tc.ChargeBillingKey(ctx, BillingChargeRequest{Key: "bk_1", CustomerRef: ck, OrderID: "b_1", Amount: 1, Currency: "KRW"}); err == nil {
		t.Fatal("멱등 키 없이 청구했다")
	}
	var pe *PaymentError
	_, err = tc.ChargeBillingKey(ctx, BillingChargeRequest{Key: "bk_stopped", CustomerRef: ck, OrderID: "b_2", Amount: 9900, Currency: "KRW", IdempotencyKey: "renew:ws_1:2:1"})
	if !errors.As(err, &pe) || !pe.Final || !pe.Permanent {
		t.Fatalf("정지 카드는 영구 거절 %v", err)
	}
	_, err = tc.ChargeBillingKey(ctx, BillingChargeRequest{Key: "bk_poor", CustomerRef: ck, OrderID: "b_3", Amount: 9900, Currency: "KRW", IdempotencyKey: "renew:ws_1:2:2"})
	if !errors.As(err, &pe) || !pe.Final || pe.Permanent {
		t.Fatalf("한도 초과는 다시 걸 수 있는 거절 %v", err)
	}
	if err := tc.DeleteBillingKey(ctx, "bk_1", ck); err != nil {
		t.Fatal(err)
	}
	if err := tc.DeleteBillingKey(ctx, "bk_gone", ck); err != nil {
		t.Fatalf("이미 없는 키 %v", err)
	}
	if seen[1] != "POST /v1/billing/bk_1 renew:ws_1:1:1" {
		t.Fatalf("멱등 키 %v", seen)
	}
}
