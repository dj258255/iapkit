package iapkit

import (
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

func TestPurchaseServicePeriodIsPreserved(t *testing.T) {
	ctx, db := iapSchemaDB(t, "order_service_period")
	if _, err := db.Exec(ctx, `CREATE TABLE users (id BIGSERIAL PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db, WithModules(AllModules...)); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2031, time.January, 1, 3, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	p := iap.Purchase{Route: iap.RouteGoogle, State: iap.StatePaid, Env: iap.EnvProduction,
		ProductID: "com.example.plus", TransactionID: "GPA.period.1", OriginalTransactionID: "series",
		PurchasedAt: start}
	record := func(wantNew bool) {
		t.Helper()
		inserted, err := iapRecordPurchase(ctx, db, userID{}, iap.KindSubscription, p, false)
		if inserted != wantNew || err != nil {
			t.Fatalf("거래 저장: 새 거래 %t, 오류 %v", inserted, err)
		}
	}
	check := func(query string, wantPeriod bool) {
		t.Helper()
		var s, e *time.Time
		if err := db.QueryRow(ctx, query, p.TransactionID).Scan(&s, &e); err != nil {
			t.Fatal(err)
		}
		if !wantPeriod {
			if s != nil || e != nil {
				t.Fatalf("없는 기간은 NULL이어야 함: %v %v", s, e)
			}
		} else if s == nil || e == nil || !s.Equal(start) || !e.Equal(end) {
			t.Fatalf("저장한 기간이 다름: %v %v", s, e)
		}
	}
	const active = "SELECT service_period_start, service_period_end FROM iap_purchases WHERE transaction_id=$1"
	record(true)
	check(active, false)
	p.ServicePeriodStart, p.ServicePeriodEnd = start, end
	record(false)
	check(active, true)
	p.ServicePeriodEnd = end.AddDate(0, 0, 7)
	record(false)
	check(active, true)

	if _, err := db.Exec(ctx, "UPDATE iap_purchases SET created_at=now()-interval '6 days' WHERE transaction_id=$1", p.TransactionID); err != nil {
		t.Fatal(err)
	}
	if _, err := (&Kit{DB: db}).iapArchiveDetached(ctx); err != nil {
		t.Fatal(err)
	}
	check("SELECT service_period_start, service_period_end FROM iap_withdrawn_purchases WHERE transaction_id=$1", true)
}
