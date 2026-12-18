package iapkit

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// 스토어 밖 결제 테이블(019)의 제약이 규격 16장대로 막는지 본다. 아직 쓰는 코드가 없어 SQL로 직접 넣는다.

var webOrderSeq atomic.Int64

// 주문 번호 모양(^[A-Za-z0-9_-]{6,64}$)에 맞고 시험끼리 겹치지 않는 값
func webOrderID() string {
	return fmt.Sprintf("ord_%d_%d", time.Now().UnixNano(), webOrderSeq.Add(1))
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func TestWebPaymentSchema(t *testing.T) {
	e := newIAPEnv(t)
	_, user := e.user()
	product := iapTestID(t, "web")
	if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_products(route, product_id, kind, units) VALUES ('toss', $1, 'product', 1)`, product); err != nil {
		t.Fatal(err)
	}
	pay := func(order, state string, target any) error {
		_, err := e.db.Exec(e.ctx, `INSERT INTO iap_payments(route, order_id, user_id, product_id, target, env, amount, currency, state)
			VALUES ('toss', $1, $2, $3, $4, 'sandbox', 1000, 'KRW', $5)`, order, user, product, target, state)
		return err
	}

	t.Run("주문 번호 모양", func(t *testing.T) {
		for _, bad := range []string{"abc", "has space 123", "a@b.c-1234", "가나다라마바"} {
			if err := pay(bad, "pending", "bad-"+bad); pgCode(err) != "23514" {
				t.Errorf("%q: CHECK 위반이어야 하는데 %v", bad, err)
			}
		}
	})

	t.Run("진행 중 결제는 하나", func(t *testing.T) {
		a, b := webOrderID(), webOrderID()
		if err := pay(a, "pending", "t1"); err != nil {
			t.Fatal(err)
		}
		if err := pay(b, "pending", "t1"); pgCode(err) != "23505" {
			t.Fatalf("같은 대상에 두 번째 pending: %v", err)
		}
		// 결과 모름도 막는다(돈이 나갔는지 모르는 동안 새 결제를 열지 않는다)
		if _, err := e.db.Exec(e.ctx, `UPDATE iap_payments SET state='unknown' WHERE order_id=$1`, a); err != nil {
			t.Fatal(err)
		}
		if err := pay(b, "pending", "t1"); pgCode(err) != "23505" {
			t.Fatalf("unknown이 있는데 pending: %v", err)
		}
		// 끝나면(만료) 새로 열 수 있다. 다른 대상은 처음부터 따로다
		if _, err := e.db.Exec(e.ctx, `UPDATE iap_payments SET state='expired' WHERE order_id=$1`, a); err != nil {
			t.Fatal(err)
		}
		if err := pay(b, "pending", "t1"); err != nil {
			t.Fatalf("만료 뒤 새 결제: %v", err)
		}
		if err := pay(webOrderID(), "pending", "t2"); err != nil {
			t.Fatalf("다른 대상: %v", err)
		}
		// 대상 없는 상품(NULL)끼리도 하나로 센다
		if err := pay(webOrderID(), "pending", nil); err != nil {
			t.Fatal(err)
		}
		if err := pay(webOrderID(), "pending", nil); pgCode(err) != "23505" {
			t.Fatalf("대상 없는 상품 두 번째 pending: %v", err)
		}
	})

	t.Run("끝난 결제는 원장 줄이 있다", func(t *testing.T) {
		for _, st := range []string{"paid", "partial_canceled", "disputed"} {
			if err := pay(webOrderID(), st, "done-"+st); pgCode(err) != "23514" {
				t.Errorf("%s인데 purchase_id 없음: %v", st, err)
			}
		}
		// 입금 대기에서 취소된 결제는 원장 줄이 없다
		if err := pay(webOrderID(), "canceled", "va"); err != nil {
			t.Errorf("원장 없는 canceled: %v", err)
		}
	})

	t.Run("취소 합계는 결제 금액을 넘지 않는다", func(t *testing.T) {
		o := webOrderID()
		if err := pay(o, "failed", "c"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(e.ctx, `UPDATE iap_payments SET canceled_amount=1001 WHERE order_id=$1`, o); pgCode(err) != "23514" {
			t.Fatalf("금액보다 큰 취소: %v", err)
		}
		if _, err := e.db.Exec(e.ctx, `UPDATE iap_payments SET canceled_amount=1000 WHERE order_id=$1`, o); err != nil {
			t.Fatalf("전액 취소: %v", err)
		}
	})

	t.Run("공급자 결제 키 하나에 결제 하나", func(t *testing.T) {
		a, b := webOrderID(), webOrderID()
		_ = pay(a, "failed", "k")
		_ = pay(b, "failed", "k")
		key := "pk_" + webOrderID()
		if _, err := e.db.Exec(e.ctx, `UPDATE iap_payments SET provider_key=$2 WHERE order_id=$1`, a, key); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(e.ctx, `UPDATE iap_payments SET provider_key=$2 WHERE order_id=$1`, b, key); pgCode(err) != "23505" {
			t.Fatalf("같은 결제 키: %v", err)
		}
	})

	t.Run("가격표는 있는 상품만", func(t *testing.T) {
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_web_prices(route, product_id, currency, amount) VALUES ('toss', $1, 'KRW', 4900)`, product); err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_web_prices(route, product_id, currency, amount) VALUES ('toss', 'nope', 'KRW', 4900)`); pgCode(err) != "23503" {
			t.Fatalf("없는 상품: %v", err)
		}
		if _, err := e.db.Exec(e.ctx, `INSERT INTO iap_web_prices(route, product_id, currency, amount) VALUES ('toss', $1, 'krw', 4900)`, product); pgCode(err) != "23514" {
			t.Fatalf("소문자 통화: %v", err)
		}
	})
}

// 계정을 지우면: 결제 시도와 증적은 주인 없이 남고(거래 기록), 빌링키는 지워지며, 갱신 일정은 빌링키를 잃어 멈춘다
func TestWebPaymentAccountDelete(t *testing.T) {
	e := newIAPEnv(t)
	_, user := e.user()
	product := iapTestID(t, "websub")
	orig := "sub_" + webOrderID()
	order := webOrderID()
	steps := []struct {
		q    string
		args []any
	}{
		{`INSERT INTO iap_products(route, product_id, kind, entitlement) VALUES ('toss', $1, 'subscription', 'plus')`, []any{product}},
		{`INSERT INTO iap_subscriptions(route, original_id, user_id, product_id, env, state, expires_at, auto_renew)
			VALUES ('toss', $1, $2, $3, 'sandbox', 'paid', now() + interval '30 days', true)`, []any{orig, user, product}},
		{`INSERT INTO iap_billing_keys(user_id, route, customer_ref, key_cipher, key_id, card_last4)
			VALUES ($1, 'toss', 'c_ref', '\x00'::bytea, 'k1', '1234')`, []any{user}},
		{`INSERT INTO iap_web_subscriptions(route, original_id, billing_key_id, period, next_charge_at)
			SELECT 'toss', $1, id, interval '1 month', now() + interval '29 days' FROM iap_billing_keys WHERE user_id=$2`, []any{orig, user}},
		{`INSERT INTO iap_payments(route, order_id, user_id, product_id, env, amount, currency, state, subscription_id)
			VALUES ('toss', $1, $2, $3, 'sandbox', 4900, 'KRW', 'failed', $4)`, []any{order, user, product, orig}},
		{`INSERT INTO iap_consents(user_id, kind, version, channel) VALUES ($1, 'recurring_notice', 'v1', 'app')`, []any{user}},
	}
	for i, st := range steps {
		if _, err := e.db.Exec(e.ctx, st.q, st.args...); err != nil {
			t.Fatalf("준비 %d: %v", i, err)
		}
	}
	if _, err := e.db.Exec(e.ctx, `DELETE FROM users WHERE id=$1`, user); err != nil {
		t.Fatal(err)
	}
	var keys, consents int
	var payOwner, keyRef *int64
	if err := e.db.QueryRow(e.ctx, `SELECT
			(SELECT count(*) FROM iap_billing_keys WHERE customer_ref='c_ref' AND user_id=$1),
			(SELECT count(*) FROM iap_consents WHERE user_id IS NULL AND version='v1'),
			(SELECT user_id FROM iap_payments WHERE order_id=$2),
			(SELECT billing_key_id FROM iap_web_subscriptions WHERE original_id=$3)`, user, order, orig).Scan(&keys, &consents, &payOwner, &keyRef); err != nil {
		t.Fatal(err)
	}
	if keys != 0 || consents < 1 || payOwner != nil || keyRef != nil {
		t.Fatalf("빌링키 %d(0), 주인 없는 증적 %d(1 이상), 결제 주인 %v(nil), 갱신 일정의 빌링키 %v(nil)", keys, consents, payOwner, keyRef)
	}
	// 구독 줄이 지워지면(보관 기간 정리) 갱신 일정도 함께 지워진다
	if _, err := e.db.Exec(e.ctx, `DELETE FROM iap_subscriptions WHERE route='toss' AND original_id=$1`, orig); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.db.QueryRow(e.ctx, `SELECT count(*) FROM iap_web_subscriptions WHERE original_id=$1`, orig).Scan(&left); err != nil || left != 0 {
		t.Fatalf("갱신 일정이 남음: %d %v", left, err)
	}
}
