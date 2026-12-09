package iapkit

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Subscription은 구독 상품 하나다. 스토어 콘솔에 만든 상품 ID와 글자까지 같아야 한다(가격은 스토어에만 있다).
type Subscription struct {
	Route       string // "apple" 또는 "google"
	ProductID   string
	Entitlement string // 이 구독이 켜는 권한 이름. 뜻은 앱이 정한다("plus", "noads")
}

// OneTime은 한 번 사는 상품 하나다. 사면 대상(Rules 참고)에 Units만큼 더한다.
type OneTime struct {
	Route     string
	ProductID string
	Units     int
}

// Plan은 구독 요금제의 결제 주기다. 스토어 응답에는 주기가 없어서 앱이 알려 준다.
// 애플은 상품 ID가 곧 요금제라 PlanID가 빈 값이고, 구글은 기본 요금제(base plan) ID다.
type Plan struct {
	Route     string
	ProductID string
	PlanID    string
	Period    string // "month" 또는 "year"
}

// Catalog는 앱이 파는 것 전부다.
type Catalog struct {
	Subscriptions []Subscription
	OneTimes      []OneTime
	Plans         []Plan
}

// Seed는 목록에서 DB에 없는 줄만 넣는다. Migrate 뒤, 서버를 켤 때마다 불러도 된다.
// 줄이 없는 상품은 서버가 모르는 상품이라 구매를 받아도 아무것도 주지 못한다. 그래서 사람이 DB에 손으로 넣지 않고 서버가 채운다.
//   - 이미 있는 줄은 건드리지 않는다(운영자가 팔지 않게 꺼 둔 상품 active=false를 다시 켜지 않는다)
//   - 목록에서 뺀 상품의 줄도 지우지 않는다(이미 산 것은 인정해야 한다)
func Seed(ctx context.Context, db *pgxpool.Pool, c Catalog) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	const add = `INSERT INTO iap_products(route, product_id, kind, entitlement, units, consume)
		VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT (route, product_id) DO NOTHING`
	for _, p := range c.Subscriptions {
		if _, err = tx.Exec(ctx, add, p.Route, p.ProductID, "subscription", p.Entitlement, nil, false); err != nil {
			return fmt.Errorf("iap catalog %s/%s: %w", p.Route, p.ProductID, err)
		}
	}
	for _, p := range c.OneTimes {
		if _, err = tx.Exec(ctx, add, p.Route, p.ProductID, "product", nil, p.Units, true); err != nil {
			return fmt.Errorf("iap catalog %s/%s: %w", p.Route, p.ProductID, err)
		}
	}
	for _, p := range c.Plans {
		if _, err = tx.Exec(ctx, `INSERT INTO iap_plans(route, product_id, plan_id, period)
			VALUES($1,$2,$3,$4) ON CONFLICT (route, product_id, plan_id) DO NOTHING`, p.Route, p.ProductID, p.PlanID, p.Period); err != nil {
			return fmt.Errorf("iap catalog plan %s/%s/%s: %w", p.Route, p.ProductID, p.PlanID, err)
		}
	}
	return tx.Commit(ctx)
}
