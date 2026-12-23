package iapkit

import (
	"testing"
	"time"

	"github.com/dj258255/iapkit/iap"
)

// 결제 완료 고지의 결제 시각: 고지를 쓴 때가 아니라 스토어가 준 결제 시각이다
func TestNoticePaidAt(t *testing.T) {
	paid := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		kind iap.Kind
		p    iap.Purchase
		want time.Time
	}{
		{"애플 구독", iap.KindSubscription, iap.Purchase{Route: iap.RouteApple, PurchasedAt: paid}, paid},
		{"구글 한 번 사는 상품", iap.KindProduct, iap.Purchase{Route: iap.RouteGoogle, PurchasedAt: paid}, paid},
		{"구글 구독, 주문 조회 성공", iap.KindSubscription, iap.Purchase{Route: iap.RouteGoogle, PurchasedAt: paid, ServicePeriodStart: paid}, paid},
		{"구글 구독, 주문 조회 실패(첫 시작 시각이 남음)", iap.KindSubscription, iap.Purchase{Route: iap.RouteGoogle, PurchasedAt: paid}, time.Time{}},
	} {
		if got := iapNoticePaidAt(c.kind, c.p); !got.Equal(c.want) {
			t.Errorf("%s: %v, 기대 %v", c.name, got, c.want)
		}
	}
}
