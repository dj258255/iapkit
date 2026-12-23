package iapkit

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 스토어 밖 결제(spec.md 16장): 한 번 사는 상품의 일반 결제(#106).
//   - 결제창 열기(checkout) → 앱이 공급자 결제창을 띄움 → 돌아와 승인(confirm)
//   - 웹훅과 정기 대조도 같은 전이 함수(iapPayApply)를 부른다. 누가 먼저 오든 원장 줄은 하나이고 지급은 한 번이다
//   - 공급자 호출 중에는 트랜잭션을 열지 않는다. 호출 결과를 반영하는 쓰기는 사용자 줄 잠금 안의 한 트랜잭션이다

const (
	iapWebCheckoutTTL = 30 * time.Minute // 결제창을 연 뒤 승인을 기다리는 시간. 지나면 expired(돈은 승인 전이라 나가지 않았다)
	iapWebUnknownTTL  = 24 * time.Hour   // 결과를 모르는 승인을 다시 묻는 기간(spec.md 16.13: 멱등 키 수명이 짧은 공급자에 맞춘다)
	iapWebDepositPoll = time.Hour        // 입금 대기를 다시 묻는 간격(웹훅이 빠졌을 때)
)

var (
	iapWebAmountMismatch = apiError{409, "iap_amount_mismatch", "결제 금액이 주문과 달라 결제를 진행하지 않았어요"}
	iapWebPaymentFailed  = apiError{402, "iap_payment_failed", "결제가 승인되지 않았어요"}
	iapWebOrderClosed    = apiError{409, "iap_order_closed", "끝난 주문이에요. 처음부터 다시 결제해 주세요"}
	iapWebInProgress     = apiError{409, "iap_payment_in_progress", "이 상품의 결제를 확인하고 있어요. 잠시 뒤 다시 확인해 주세요"}
	iapWebProviderDown   = apiError{502, "iap_provider_unavailable", "결제사에 연결하지 못했어요. 잠시 뒤 다시 시도해 주세요"}
)

// 확인 요청의 params 한도(결제창이 돌려준 값을 그대로 넘긴다. 저장하지 않는다)
const (
	iapWebMaxParams     = 16
	iapWebMaxParamValue = 4096
)

// PaymentsFromEnv는 환경 변수로 켠 결제 공급자를 준다. 없으면 빈 맵이다. 웹훅 키·시크릿은 비면 서명을 보지 않는다
// (본문을 믿지 않고 조회하므로 지급은 안전하다). 쉼표로 둘까지 받는 값은 키를 바꾸는 동안 옛 키와 새 키를 함께 둔다.
//   - 토스: IAP_TOSS_SECRET_KEY(test_sk…면 샌드박스), IAP_TOSS_WEBHOOK_KEYS
//   - PortOne V2: IAP_PORTONE_API_SECRET, IAP_PORTONE_STORE_ID, IAP_PORTONE_CHANNEL_KEY, IAP_PORTONE_TEST(true면 테스트 채널), IAP_PORTONE_WEBHOOK_SECRETS
//   - Stripe: IAP_STRIPE_SECRET_KEY(sk_test_…면 샌드박스), IAP_STRIPE_SUCCESS_URL, IAP_STRIPE_CANCEL_URL, IAP_STRIPE_WEBHOOK_SECRETS, IAP_STRIPE_API_VERSION
//   - PayPal: IAP_PAYPAL_CLIENT_ID, IAP_PAYPAL_CLIENT_SECRET, IAP_PAYPAL_SANDBOX, IAP_PAYPAL_RETURN_URL, IAP_PAYPAL_CANCEL_URL, IAP_PAYPAL_WEBHOOK_ID, IAP_PAYPAL_BRAND
//   - 나이스페이: IAP_NICEPAY_CLIENT_KEY, IAP_NICEPAY_SECRET_KEY, IAP_NICEPAY_SANDBOX, IAP_NICEPAY_RETURN_URL
//   - KG이니시스: IAP_INICIS_MID, IAP_INICIS_SIGN_KEY, IAP_INICIS_API_KEY, IAP_INICIS_CLIENT_IP, IAP_INICIS_SANDBOX, IAP_INICIS_RETURN_URL, IAP_INICIS_CLOSE_URL
//   - NHN KCP: IAP_KCP_SITE_CODE, IAP_KCP_CERT, IAP_KCP_PRIVATE_KEY, IAP_KCP_PRIVATE_KEY_PASSWORD, IAP_KCP_SANDBOX, IAP_KCP_RETURN_URL, IAP_KCP_MOBILE
//
// 돌아올 주소의 {ORDER_ID}는 주문 번호로 바뀐다
func PaymentsFromEnv() map[iap.Route]iap.PaymentProvider {
	out := map[iap.Route]iap.PaymentProvider{}
	env := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }
	list := func(k string) []string {
		var vs []string
		for _, v := range strings.Split(os.Getenv(k), ",") {
			if v = strings.TrimSpace(v); v != "" {
				vs = append(vs, v)
			}
		}
		return vs
	}
	if key := env("IAP_TOSS_SECRET_KEY"); key != "" {
		var hooks [][]byte
		for _, k := range list("IAP_TOSS_WEBHOOK_KEYS") {
			hooks = append(hooks, []byte(k))
		}
		out[iap.RouteToss] = iap.NewToss(iap.TossConfig{SecretKey: key, WebhookKeys: hooks})
	}
	if key := env("IAP_PORTONE_API_SECRET"); key != "" {
		out[iap.RoutePortOne] = iap.NewPortOne(iap.PortOneConfig{APISecret: key, StoreID: env("IAP_PORTONE_STORE_ID"),
			ChannelKey: env("IAP_PORTONE_CHANNEL_KEY"), Test: env("IAP_PORTONE_TEST") == "true", WebhookSecrets: list("IAP_PORTONE_WEBHOOK_SECRETS")})
	}
	if key := env("IAP_STRIPE_SECRET_KEY"); key != "" {
		out[iap.RouteStripe] = iap.NewStripe(iap.StripeConfig{SecretKey: key, SuccessURL: env("IAP_STRIPE_SUCCESS_URL"), CancelURL: env("IAP_STRIPE_CANCEL_URL"),
			WebhookSecrets: list("IAP_STRIPE_WEBHOOK_SECRETS"), APIVersion: env("IAP_STRIPE_API_VERSION")})
	}
	if id := env("IAP_PAYPAL_CLIENT_ID"); id != "" {
		out[iap.RoutePayPal] = iap.NewPayPal(iap.PayPalConfig{ClientID: id, ClientSecret: env("IAP_PAYPAL_CLIENT_SECRET"), Sandbox: env("IAP_PAYPAL_SANDBOX") == "true",
			ReturnURL: env("IAP_PAYPAL_RETURN_URL"), CancelURL: env("IAP_PAYPAL_CANCEL_URL"), WebhookID: env("IAP_PAYPAL_WEBHOOK_ID"), BrandName: env("IAP_PAYPAL_BRAND")})
	}
	if ck := env("IAP_NICEPAY_CLIENT_KEY"); ck != "" {
		out[iap.RouteNicePay] = iap.NewNicePay(iap.NicePayConfig{ClientKey: ck, SecretKey: env("IAP_NICEPAY_SECRET_KEY"),
			Sandbox: env("IAP_NICEPAY_SANDBOX") == "true", ReturnURL: env("IAP_NICEPAY_RETURN_URL")})
	}
	if mid := env("IAP_INICIS_MID"); mid != "" {
		out[iap.RouteInicis] = iap.NewInicis(iap.InicisConfig{MID: mid, SignKey: env("IAP_INICIS_SIGN_KEY"), APIKey: env("IAP_INICIS_API_KEY"),
			ClientIP: env("IAP_INICIS_CLIENT_IP"), Sandbox: env("IAP_INICIS_SANDBOX") == "true", ReturnURL: env("IAP_INICIS_RETURN_URL"),
			CloseURL: env("IAP_INICIS_CLOSE_URL")})
	}
	if k, err := iap.KCPFromEnv(env); err != nil { // NHN KCP: 인증서·개인키가 틀리면 그 PG만 켜지 않는다
		log.Printf("iap alert: kcp config ignored: %v", err)
	} else if k != nil {
		out[iap.RouteKCP] = k
	}
	return out
}

// iapWebPrices는 /iap/me의 web 칸이다: [{route, productId, currency, amount}]. 공급자가 없거나 모듈이 없으면 nil
func (s *Kit) iapWebPrices(ctx context.Context) ([]map[string]any, error) {
	if len(s.Payments) == 0 {
		return nil, nil
	}
	if on, err := s.moduleOn(ctx, ModuleWebPayments); err != nil || !on {
		return nil, err
	}
	routes := make([]string, 0, len(s.Payments))
	for r := range s.Payments {
		routes = append(routes, string(r))
	}
	rows, err := s.DB.Query(ctx, `SELECT w.route, w.product_id, w.currency, w.amount FROM iap_web_prices w
		JOIN iap_products p ON p.route=w.route AND p.product_id=w.product_id
		WHERE w.active AND p.active AND p.kind='product' AND w.route = ANY($1) ORDER BY w.route, w.product_id, w.currency`, routes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var route, product, currency string
		var amount int64
		if err = rows.Scan(&route, &product, &currency, &amount); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"route": route, "productId": product, "currency": currency, "amount": amount})
	}
	return out, rows.Err()
}

func (s *Kit) routeWebPay(m *http.ServeMux) {
	if len(s.Payments) == 0 {
		return
	}
	m.HandleFunc("POST /iap/web/checkout", s.wrap(s.needs(ModuleWebPayments, s.iapWebCheckout)))
	m.HandleFunc("POST /iap/web/confirm", s.wrap(s.needs(ModuleWebPayments, s.iapWebConfirm)))
	s.routeWebPayAdmin(m)
	s.routeBilling(m)
	s.routeExternal(m)
	s.routeGoogleExternal(m)
	for route := range s.Payments {
		if s.IAP[route] != nil {
			continue // 스토어와 같은 경로 이름은 쓰지 않는다(New가 경보를 낸다)
		}
		m.HandleFunc("POST /iap/notifications/"+string(route), s.wrap(s.needs(ModuleWebPayments, s.iapWebNotify(route))))
	}
}

// iapPayRow는 결제 시도 한 줄이다.
type iapPayRow struct {
	ID          int64
	Route       iap.Route
	OrderID     string
	User        userID
	ProductID   string
	Target      string // 대상이 없으면 빈 값
	Units       int
	Env         iap.Env
	Amount      int64
	Currency    string
	State       string
	ProviderKey string
	PurchaseID  *int64
	ExpiresAt   *time.Time
	DepositDue  *time.Time
	CreatedAt   time.Time
	// SubscriptionID는 정기 결제 회차면 구독 번호(iap_subscriptions.original_id)다
	SubscriptionID string
}

const iapPayCols = `id, route, order_id, user_id, product_id, coalesce(target,''), units, env, amount, currency, state,
	coalesce(provider_key,''), purchase_id, expires_at, deposit_due, created_at, coalesce(subscription_id,'')`

func iapScanPay(row pgx.Row) (iapPayRow, error) {
	var p iapPayRow
	var route, env string
	err := row.Scan(&p.ID, &route, &p.OrderID, &p.User, &p.ProductID, &p.Target, &p.Units, &env, &p.Amount, &p.Currency, &p.State,
		&p.ProviderKey, &p.PurchaseID, &p.ExpiresAt, &p.DepositDue, &p.CreatedAt, &p.SubscriptionID)
	p.Route, p.Env = iap.Route(route), iap.Env(env)
	return p, err
}

// iapWebCheckout: POST /iap/web/checkout {route, productId, target?, currency?, method?}
// 금액은 서버의 웹 가격표에서 정한다. 응답 {orderId, amount, currency, orderName, expiresAt, checkout?}. 앱은 이 값으로 공급자 결제창을 띄운다.
// 공급자가 iap.Preparer면 줄을 넣은 뒤(트랜잭션 밖에서) Prepare를 불러 세션·주문을 만들고 checkout 칸에 {providerKey, url, params}를 싣는다
func (s *Kit) iapWebCheckout(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	var body struct {
		Route     string `json:"route"`
		ProductID string `json:"productId"`
		Target    string `json:"target"`
		Currency  string `json:"currency"`
		Method    string `json:"method"`
		PlanID    string `json:"planId"` // 구독 상품의 요금제(여럿일 때)
		// ExternalPurchaseID는 애플 외부 구매 토큰이다(16.20). 앱이 /iap/web/apple/tokens로 먼저 보낸 것
		ExternalPurchaseID string `json:"externalPurchaseId"`
		// GoogleExternalToken은 Play Billing Library가 준 externalTransactionToken이다(16.21)
		GoogleExternalToken string `json:"googleExternalToken"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	prov := s.Payments[iap.Route(body.Route)]
	target, ok := s.IAPRules.target(body.Target)
	if prov == nil || body.ProductID == "" || !ok || len(body.Method) > 32 || len(body.ExternalPurchaseID) > 128 ||
		len(body.GoogleExternalToken) > 4096 || (body.ExternalPurchaseID != "" && body.GoogleExternalToken != "") {
		return bad
	}
	prep, _ := prov.(iap.Preparer)
	if body.Method != "" && prep == nil {
		return bad // 수단을 바로 열 수 없는 공급자
	}
	if s.SalesPaused {
		return apiError{409, "iap_sales_paused", s.IAPRules.message("iap_sales_paused")}
	}
	ctx := r.Context()
	if ok, err := s.iapAllow(ctx, user); err != nil {
		return err
	} else if !ok {
		return iapTooMany
	}
	route := prov.Route()
	product, err := iapFindProduct(ctx, s.DB, route, body.ProductID)
	if errors.Is(err, pgx.ErrNoRows) {
		return iapUnknownProduct
	} else if err != nil {
		return err
	}
	if !product.Active {
		return iapUnknownProduct
	}
	if product.Kind != iap.KindSubscription && s.IAPRules.TargetRequired && target == "" {
		return bad // 대상은 한 번 사는 상품에만 쓴다. 구독은 대상 없이 연다
	}
	units := max(product.Units, 1)
	var amount int64
	var currency, period, planID string
	switch {
	case product.Kind == iap.KindSubscription:
		// 구독은 공급자가 갱신하는 곳(Stripe Billing, iap.SubscriptionProvider)만 결제창으로 연다. 키트가 갱신하는 곳은 빌링키(/iap/web/billing)
		if _, ok := prov.(iap.SubscriptionProvider); !ok || prep == nil {
			return iapUnknownProduct
		}
		target = "" // 구독은 대상 없이 연다(SDK가 기본 대상을 실어 보내도 쓰지 않는다)
		plan, err := s.iapBillPlanOf(ctx, s.DB, route, body.ProductID, body.PlanID)
		if err != nil {
			return err
		}
		if err = s.iapBillGuard(ctx, s.DB, user, plan); err != nil {
			return err
		}
		units, amount, currency, period, planID = 1, plan.amount, plan.currency, plan.period, plan.planID
	default:
		var prices int
		if err = s.DB.QueryRow(ctx, `SELECT count(*) OVER (), amount, currency FROM iap_web_prices
			WHERE route=$1 AND product_id=$2 AND active AND ($3='' OR currency=upper($3)) ORDER BY currency LIMIT 1`,
			string(route), body.ProductID, body.Currency).Scan(&prices, &amount, &currency); errors.Is(err, pgx.ErrNoRows) {
			return iapUnknownProduct
		} else if err != nil {
			return err
		}
		if prices > 1 {
			return bad // 통화가 여럿이면 앱이 고른다
		}
	}
	if _, ok := iap.CurrencyExp(currency); !ok {
		return fmt.Errorf("iap web: unsupported currency %s for %s/%s", currency, route, body.ProductID)
	}

	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.iapLockUser(ctx, tx, user); err != nil {
		return err
	}
	if body.ExternalPurchaseID != "" {
		if err = s.iapExternalCheck(ctx, tx, user, body.ExternalPurchaseID, prov.Env()); err != nil {
			return err
		}
	}
	if body.GoogleExternalToken != "" && s.GoogleExternal == nil {
		return iapExternalOff
	}
	if period != "" {
		if err = s.iapBillGuard(ctx, tx, user, iapBillPlan{productID: body.ProductID, entitlement: product.Entitlement}); err != nil {
			return err // 잠근 뒤 한 번 더
		}
	} else if cap := s.IAPRules.Cap; cap > 0 {
		paid, err := iapTargetPaid(ctx, tx, user, target, s.IAPSandbox)
		if err != nil {
			return err
		}
		if paid >= cap {
			return s.iapCapFull()
		}
		if paid+units > cap {
			return s.iapCapTooMany()
		}
	}
	// 같은 상품·대상의 진행 중 결제.
	//   - 승인을 불렀으면(unknown) 결과를 알 때까지 새로 열지 않는다(두 번 결제되지 않게)
	//   - 승인을 부르기 전이면 버려진 결제창으로 보고 닫는다. 결제 키가 없으면 돈이 나갈 길이 없다.
	//     Prepare로 세션을 만든 결제(키 있음)는 결제창 안에서 결제가 끝날 수 있어 원래 기한에 대조가 한 번 더 묻는다(늦게 끝났으면 준다)
	var openID int64
	var openKey, openState string
	err = tx.QueryRow(ctx, `SELECT id, coalesce(provider_key,''), state FROM iap_payments
		WHERE user_id=$1 AND product_id=$2 AND coalesce(target,'')=$3 AND state IN ('pending','unknown') FOR UPDATE`,
		user, body.ProductID, target).Scan(&openID, &openKey, &openState)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	case openState == "unknown":
		return iapWebInProgress
	default:
		if _, err = tx.Exec(ctx, `UPDATE iap_payments SET state='expired', updated_at=now(),
			check_after=CASE WHEN provider_key IS NULL THEN NULL ELSE greatest(expires_at, now()) + interval '5 minutes' END WHERE id=$1`, openID); err != nil {
			return err
		}
	}
	orderID := "o_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	expires := time.Now().Add(iapWebCheckoutTTL)
	if _, err = tx.Exec(ctx, `INSERT INTO iap_payments(route, order_id, user_id, product_id, target, units, env, amount, currency, state, check_after, expires_at, external_purchase_id, google_external_token)
		VALUES($1,$2,$3,$4,nullif($5,''),$6,$7,$8,$9,'pending',$10,$10,nullif($11,''),nullif($12,''))`,
		string(route), orderID, user, body.ProductID, target, units, string(prov.Env()), amount, currency, expires, body.ExternalPurchaseID,
		body.GoogleExternalToken); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	out := map[string]any{"orderId": orderID, "amount": amount, "currency": currency, "orderName": body.ProductID,
		"expiresAt": expires.UTC().Format(time.RFC3339)}
	if prep != nil {
		c, err := s.iapWebPrepare(ctx, prep, iap.CheckoutRequest{OrderID: orderID, Amount: amount, Currency: currency,
			OrderName: body.ProductID, ProductID: body.ProductID, Method: body.Method, Period: period, PlanID: planID, ExpiresAt: expires})
		if err != nil {
			return err
		}
		out["checkout"] = c
	}
	writeJSON(w, 200, out)
	return nil
}

// iapWebPrepare는 공급자에 결제창을 준비시킨다. 실패하면 방금 넣은 줄을 닫는다(결제 키가 없으니 돈이 나갈 길이 없다)
func (s *Kit) iapWebPrepare(ctx context.Context, prep iap.Preparer, req iap.CheckoutRequest) (map[string]any, error) {
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
	c, err := prep.Prepare(callCtx, req)
	cancel()
	ctx = context.WithoutCancel(ctx)
	if err == nil && c.ProviderKey != "" {
		// 공급자 세션이 우리 기한보다 길면(Stripe는 최소 30분) 줄의 기한도 늘린다. 세션이 살아 있는 동안 닫지 않는다
		due := req.ExpiresAt
		if c.ExpiresAt.After(due) {
			due = c.ExpiresAt
		}
		var tag pgconn.CommandTag
		tag, err = s.DB.Exec(ctx, `UPDATE iap_payments SET provider_key=$2, expires_at=$3, check_after=$3, updated_at=now()
			WHERE order_id=$1 AND state='pending' AND provider_key IS NULL`, req.OrderID, c.ProviderKey, due)
		if err == nil && tag.RowsAffected() == 0 {
			err = fmt.Errorf("iap web: order %s closed while preparing", req.OrderID)
		}
	}
	if err != nil {
		if _, e := s.DB.Exec(ctx, `UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now()
			WHERE order_id=$1 AND state='pending' AND provider_key IS NULL`, req.OrderID); e != nil {
			return nil, errors.Join(err, e)
		}
		switch {
		case errors.Is(err, iap.ErrUnsupportedMethod):
			return nil, bad
		case errors.Is(err, iap.ErrPaymentUnknown):
			log.Printf("iap web prepare failed: order=%s err=%v", req.OrderID, err)
			return nil, iapWebProviderDown
		}
		return nil, err
	}
	out := map[string]any{}
	if c.ProviderKey != "" {
		out["providerKey"] = c.ProviderKey
	}
	if c.URL != "" {
		out["url"] = c.URL
	}
	if len(c.Params) > 0 {
		out["params"] = c.Params
	}
	if !c.ExpiresAt.IsZero() {
		out["expiresAt"] = c.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return out, nil
}

// iapWebConfirm: POST /iap/web/confirm {route, orderId, providerKey?, amount?, params?}
//   - providerKey: 결제창이 준 결제 키. Prepare가 만든 키가 있거나 승인 뒤에야 키가 생기는 PG면 비워도 된다
//   - amount: 결제창이 돌려준 금액 그대로(원은 정수, 소수 통화는 "10.50"도 된다). 보내면 저장한 금액과 먼저 맞춰 보고, 다르면 승인을 부르지 않는다
//   - params: 결제창이 돌려준 그 밖의 값(iap.ConfirmRequest.Params). 저장하지 않는다
func (s *Kit) iapWebConfirm(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	var body struct {
		Route       string            `json:"route"`
		OrderID     string            `json:"orderId"`
		ProviderKey string            `json:"providerKey"`
		Amount      json.Number       `json:"amount"`
		Params      map[string]string `json:"params"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	prov := s.Payments[iap.Route(body.Route)]
	if prov == nil || body.OrderID == "" || len(body.ProviderKey) > 200 || len(body.OrderID) > 64 || len(body.Params) > iapWebMaxParams {
		return bad
	}
	for k, v := range body.Params {
		if len(k) > 64 || len(v) > iapWebMaxParamValue {
			return bad
		}
	}
	ctx := r.Context()
	if ok, err := s.iapAllow(ctx, user); err != nil {
		return err
	} else if !ok {
		return iapTooMany
	}
	row, err := iapScanPay(s.DB.QueryRow(ctx, `SELECT `+iapPayCols+` FROM iap_payments WHERE route=$1 AND order_id=$2`, string(prov.Route()), body.OrderID))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.User != user) {
		return notFound // 남의 주문은 없는 주문처럼
	} else if err != nil {
		return err
	}
	if row.State != "pending" && row.State != "unknown" {
		return s.iapWebReplyState(ctx, w, user, row)
	}
	if _, ok := prov.(iap.ApprovalKeyed); ok && body.ProviderKey != "" && row.ProviderKey == "" {
		return bad // 결제 키가 승인 응답에만 있는 공급자다. 앱이 보낸 키는 저장하지 않는다
	}
	if body.ProviderKey == "" {
		body.ProviderKey = row.ProviderKey
	}
	if row.ProviderKey != "" && row.ProviderKey != body.ProviderKey {
		return bad
	}
	if body.Amount == "" {
		// 금액 미리 맞추기는 건너뛴다. 승인 뒤 공급자가 준 금액을 iapPayApply가 다시 맞춘다
	} else if got, e := iap.MinorFrom(body.Amount.String(), row.Currency); e != nil || got != row.Amount {
		// 승인을 부르지 않는다. 공급자 쪽 결제는 승인 전이라 돈이 나가지 않고 공급자가 시간이 지나면 끝낸다
		if _, err = s.DB.Exec(ctx, `UPDATE iap_payments SET state='conflicted', provider_state='amount_mismatch', check_after=NULL, updated_at=now()
			WHERE id=$1 AND state='pending'`, row.ID); err != nil {
			return err
		}
		s.alert(fmt.Sprintf("web payment amount mismatch: route=%s order=%s", row.Route, row.OrderID))
		return iapWebAmountMismatch
	}
	out, err := s.iapWebConfirmNow(ctx, prov, row, body.ProviderKey, body.Params)
	if err != nil {
		return err
	}
	return s.iapWebReplyOutcome(ctx, w, user, out)
}

// iapWebConfirmNow는 결제를 "결과 모름"으로 적고 승인을 부른다. 확인 요청, 그리고 결제자가 승인만 해 둔 결제(NeedsConfirm)를 찾은 웹훅·대조가 쓴다.
// 부르기 전에 적어 두므로 호출 도중 서버가 죽어도 대조가 이어서 닫는다
func (s *Kit) iapWebConfirmNow(ctx context.Context, prov iap.PaymentProvider, row iapPayRow, key string, params map[string]string) (iapPayOutcome, error) {
	if key == "" {
		key = row.ProviderKey
	}
	tag, err := s.DB.Exec(ctx, `UPDATE iap_payments SET state='unknown', provider_key=coalesce(nullif($2,''), provider_key), check_after=now()+interval '1 minute',
		expires_at=$3, updated_at=now() WHERE id=$1 AND state IN ('pending','unknown') AND (provider_key IS NULL OR provider_key=$2)`,
		row.ID, key, time.Now().Add(iapWebUnknownTTL))
	if pgCodeIs(err, "23505") {
		return iapPayOutcome{}, bad // 다른 주문에 쓴 결제 키
	} else if err != nil {
		return iapPayOutcome{}, err
	}
	if tag.RowsAffected() == 0 {
		return iapPayOutcome{}, iapWebInProgress // 그사이 다른 요청이 상태를 바꿨다
	}
	row.ProviderKey, row.State = key, "unknown"
	if params == nil {
		params = map[string]string{} // nil은 "대조가 다시 부름"의 표시다(iapWebConfirmCall)
	}
	return s.iapWebConfirmCall(ctx, prov, row, params)
}

// iapWebApplyGot은 조회한 결제를 반영한다. 결제자가 승인만 해 둔 대기 결제면 승인을 부른다(앱이 돌아오지 못했어도 돈을 받고 준다)
func (s *Kit) iapWebApplyGot(ctx context.Context, prov iap.PaymentProvider, row iapPayRow, p iap.Payment) error {
	if p.NeedsConfirm && p.State == iap.PayPending && row.State == "pending" && p.OrderID == row.OrderID {
		_, err := s.iapWebConfirmNow(ctx, prov, row, p.ProviderKey, nil)
		if errors.Is(err, iapWebInProgress) {
			return nil
		}
		return err
	}
	_, err := s.iapPayApply(ctx, row.ID, p)
	return err
}

// iapWebConfirmCall은 승인을 부르고 결과를 반영한다. 확인 요청과 대조가 함께 쓴다(같은 멱등 키).
// params가 nil이면 대조가 다시 부른 것이다(결제창 값은 저장하지 않았다). 결제 키도 없으면 승인을 다시 부를 수 없으니 주문 번호로 묻는다
func (s *Kit) iapWebConfirmCall(ctx context.Context, prov iap.PaymentProvider, row iapPayRow, params map[string]string) (iapPayOutcome, error) {
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
	var p iap.Payment
	var err error
	if lookup, ok := prov.(iap.OrderLookup); ok && params == nil && row.ProviderKey == "" {
		p, err = lookup.GetByOrder(callCtx, row.OrderID)
		if errors.Is(err, iap.ErrNotFound) || (err == nil && p.State == iap.PayPending) {
			err = iap.ErrPaymentUnknown // 아직 모른다. 기한(24시간)까지 다시 묻는다
		}
	} else if params == nil && row.ProviderKey == "" {
		err = iap.ErrPaymentUnknown
	} else {
		p, err = prov.Confirm(callCtx, iap.ConfirmRequest{ProviderKey: row.ProviderKey, OrderID: row.OrderID, Amount: row.Amount,
			Currency: row.Currency, IdempotencyKey: "confirm:" + row.OrderID, Params: params})
	}
	cancel()
	switch {
	case err == nil:
		return s.iapPayApply(context.WithoutCancel(ctx), row.ID, p)
	case errors.Is(err, iap.ErrPaymentUnknown):
		log.Printf("iap web confirm unknown (will check): route=%s order=%s err=%v", row.Route, row.OrderID, err)
		return iapPayOutcome{State: "unknown", Row: row}, nil
	case iap.IsPaymentFinal(err) || errors.Is(err, iap.ErrNotFound):
		// 거절이다. 그래도 공급자에 한 번 물어 확정한다(앞 호출이 승인됐는데 이번 답만 거절일 수 있다)
		getCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
		var got iap.Payment
		gerr := iap.ErrNotFound
		if row.ProviderKey != "" {
			got, gerr = prov.Get(getCtx, row.ProviderKey)
		} else if lookup, ok := prov.(iap.OrderLookup); ok {
			got, gerr = lookup.GetByOrder(getCtx, row.OrderID)
		}
		cancel()
		if gerr == nil && got.OrderID == row.OrderID && got.State != iap.PayPending {
			return s.iapPayApply(context.WithoutCancel(ctx), row.ID, got)
		}
		code := ""
		var pe *iap.PaymentError
		if errors.As(err, &pe) {
			code = pe.Code
		}
		// 앱이 보낸 결제 키가 공급자에 없거나 다른 주문의 것이면 비운다. 남겨 두면 유일 키 때문에 그 키의 진짜 주문을 확인할 수 없다
		notOurs := errors.Is(gerr, iap.ErrNotFound) || (gerr == nil && got.OrderID != row.OrderID)
		if _, e := s.DB.Exec(context.WithoutCancel(ctx), `UPDATE iap_payments SET state='failed', provider_state=nullif($2,''), check_after=NULL, updated_at=now(),
			provider_key=CASE WHEN $3 THEN NULL ELSE provider_key END
			WHERE id=$1 AND state IN ('pending','unknown')`, row.ID, code, notOurs); e != nil {
			return iapPayOutcome{}, e
		}
		return iapPayOutcome{State: "failed", Row: row}, nil
	default:
		return iapPayOutcome{}, err // 우리 쪽 오류. 결과 모름으로 남아 대조가 닫는다
	}
}

// iapPayOutcome은 전이 한 번의 결과다.
type iapPayOutcome struct {
	State      string
	Row        iapPayRow
	Target     string
	Known      bool // 대상을 안다
	OverCap    bool
	Refund     bool // 주지 않고 돌려줄 결제(상한 넘김, 결제 중 탈퇴)
	Refunded   bool // 자동 취소를 요청해 받아들여졌다
	DepositDue time.Time
}

// iapPayMoves는 지금 상태에서 갈 수 있는 상태다(spec.md 16.4). 없는 전이는 무시한다(순서가 바뀐 오래된 답).
// 끝난 상태(failed, expired)에서 paid로 가는 길은 열어 둔다: 공급자가 늦게 결제를 끝냈으면 돈을 받았으니 준다(16.9)
var iapPayMoves = map[string]map[string]bool{
	"pending": {"pending": true, "waiting_deposit": true, "paid": true, "partial_canceled": true, "canceled": true, "failed": true, "expired": true},
	// unknown → pending은 두지 않는다: 승인이 아직 반영되지 않았을 뿐이라 대조가 같은 멱등 키로 다시 부를 수 있게 unknown으로 둔다
	"unknown":          {"waiting_deposit": true, "paid": true, "partial_canceled": true, "canceled": true, "failed": true, "expired": true},
	"waiting_deposit":  {"waiting_deposit": true, "paid": true, "partial_canceled": true, "canceled": true, "failed": true, "expired": true},
	"paid":             {"partial_canceled": true, "canceled": true},
	"partial_canceled": {"partial_canceled": true, "canceled": true},
	"failed":           {"paid": true, "partial_canceled": true, "canceled": true},
	"expired":          {"paid": true, "partial_canceled": true, "canceled": true},
}

// iapPayApply는 공급자에 다시 물어 받은 결제를 결제 시도 줄에 반영한다. 세 경로(확인, 웹훅, 대조)가 모두 이것을 부른다.
// 사용자 줄을 잠그고 결제 줄을 다시 읽은 뒤 "지금 X일 때만 Y로" 바꾼다. paid로 가는 쓰기가 원장 줄을 넣고(유일 키) 대상·상한·고지를 정한다.
func (s *Kit) iapPayApply(ctx context.Context, id int64, p iap.Payment) (iapPayOutcome, error) {
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return iapPayOutcome{}, err
	}
	defer tx.Rollback(ctx)
	var owner userID
	if err = tx.QueryRow(ctx, `SELECT user_id FROM iap_payments WHERE id=$1`, id).Scan(&owner); err != nil {
		return iapPayOutcome{}, err
	}
	if !owner.none() {
		if err = s.iapLockUser(ctx, tx, owner); err != nil {
			return iapPayOutcome{}, err
		}
	}
	row, err := iapScanPay(tx.QueryRow(ctx, `SELECT `+iapPayCols+` FROM iap_payments WHERE id=$1 FOR UPDATE`, id))
	if err != nil {
		return iapPayOutcome{}, err
	}
	out := iapPayOutcome{State: row.State, Row: row}
	next := string(p.State)

	// 공급자 값이 주문과 다르면 주지 않는다(우리가 정한 금액·통화, 같은 주문 번호, 같은 환경). 이미 준 결제면 상태는 두고 경보만 낸다.
	// 주문 번호가 다르면 결제 키는 남의 것이다. 유일 키를 잡고 있으면 그 주문이 확인되지 않으므로 비운다
	if (p.Env != "" && p.Env != row.Env) || (p.OrderID != "" && p.OrderID != row.OrderID) || p.Amount != row.Amount || !strings.EqualFold(p.Currency, row.Currency) ||
		(row.ProviderKey != "" && p.ProviderKey != row.ProviderKey) {
		s.alert(fmt.Sprintf("web payment does not match order: route=%s order=%s state=%s", row.Route, row.OrderID, row.State))
		if row.State == "pending" || row.State == "unknown" || row.State == "waiting_deposit" {
			if _, err = tx.Exec(ctx, `UPDATE iap_payments SET state='conflicted', provider_state=$2, check_after=NULL, updated_at=now(),
				provider_key=CASE WHEN $3 THEN NULL ELSE provider_key END WHERE id=$1`,
				row.ID, p.ProviderState, p.OrderID != "" && p.OrderID != row.OrderID); err != nil {
				return out, err
			}
			out.State = "conflicted"
		}
		return out, tx.Commit(ctx)
	}
	if !iapPayMoves[row.State][next] {
		if row.State != next {
			log.Printf("iap web transition ignored: route=%s order=%s %s -> %s", row.Route, row.OrderID, row.State, next)
		}
		out.DepositDue = p.DepositDue
		return out, tx.Commit(ctx)
	}
	if row.State == "failed" || row.State == "expired" {
		s.alert(fmt.Sprintf("web payment finished late: route=%s order=%s %s -> %s", row.Route, row.OrderID, row.State, next))
	}
	if next == "pending" && row.ExpiresAt != nil && time.Now().After(*row.ExpiresAt) {
		next = "expired" // 기한 안에 끝나지 않았다. 공급자 쪽도 승인 전이라 돈이 나가지 않는다
	}

	// 취소 기록. 공급자 취소 키로 한 번만 넣는다
	for _, c := range p.Cancels {
		if c.Key == "" || c.Amount <= 0 {
			continue
		}
		at := c.At
		if at.IsZero() {
			at = time.Now()
		}
		reason := c.Reason
		if reason == "" {
			reason = "-"
		}
		if len([]rune(reason)) > 200 {
			reason = string([]rune(reason)[:200])
		}
		key, amount := c.Key, c.Amount
		if c.Cumulative {
			// 합계만 주는 공급자: 이미 적은 것을 뺀 만큼이 새 취소다. 키에 합계를 붙여 같은 응답을 다시 받아도 한 번만 넣는다
			var known int64
			if err = tx.QueryRow(ctx, `SELECT coalesce(sum(amount),0)::bigint FROM iap_payment_cancels WHERE payment_id=$1`, row.ID).Scan(&known); err != nil {
				return out, err
			}
			if amount -= known; amount <= 0 {
				continue
			}
			key = fmt.Sprintf("%s:%d", c.Key, c.Amount)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO iap_payment_cancels(payment_id, provider_cancel_key, amount, reason, requested_by, canceled_at)
			VALUES($1,$2,$3,$4,'provider',$5) ON CONFLICT (payment_id, provider_cancel_key) DO NOTHING`,
			row.ID, key, amount, reason, at); err != nil {
			return out, err
		}
	}

	purchaseID := row.PurchaseID
	gives := next == "paid" || next == "partial_canceled"
	if gives && purchaseID == nil && row.SubscriptionID != "" {
		if purchaseID, err = s.iapPaySubGrant(ctx, tx, row, p); err != nil {
			return out, err
		}
	} else if gives && purchaseID == nil && p.SubscriptionID != "" {
		if purchaseID, err = s.iapPayProviderSubGrant(ctx, tx, row, p); err != nil {
			return out, err
		}
	} else if gives && purchaseID == nil {
		if purchaseID, err = s.iapPayGrant(ctx, tx, row, p, &out); err != nil {
			return out, err
		}
	}
	if next == "canceled" && row.PurchaseID != nil {
		at := time.Now().UTC()
		if n := len(p.Cancels); n > 0 && !p.Cancels[n-1].At.IsZero() {
			at = p.Cancels[n-1].At.UTC()
		}
		if _, err = iapRevokePurchase(ctx, tx, row.Route, row.ProviderKey, at, 0); err != nil {
			return out, err
		}
		if row.SubscriptionID != "" {
			if err = s.iapPaySubRefunded(ctx, tx, row); err != nil {
				return out, err
			}
		}
	}

	var checkAfter *time.Time
	switch next {
	case "pending":
		t := time.Now().Add(5 * time.Minute)
		if row.ExpiresAt != nil && row.ExpiresAt.Before(t) {
			t = *row.ExpiresAt
		}
		checkAfter = &t
	case "waiting_deposit":
		t := time.Now().Add(iapWebDepositPoll)
		if !p.DepositDue.IsZero() && p.DepositDue.Add(5*time.Minute).Before(t) {
			t = p.DepositDue.Add(5 * time.Minute)
		}
		checkAfter = &t
	}
	var due *time.Time
	if !p.DepositDue.IsZero() {
		due = &p.DepositDue
	}
	country := strings.ToUpper(p.Country)
	if len(country) != 2 {
		country = ""
	}
	var raw any
	if len(p.Raw) > 0 && json.Valid(p.Raw) {
		raw = string(p.Raw)
	}
	if _, err = tx.Exec(ctx, `UPDATE iap_payments SET state=$2, provider_key=coalesce(provider_key, nullif($3,'')), provider_state=nullif($4,''),
		method=coalesce(nullif($5,''), method), canceled_amount=least($6, amount), deposit_due=coalesce($7, deposit_due), check_after=$8,
		purchase_id=coalesce(purchase_id, $9), customer_country=coalesce(nullif($10,''), customer_country), raw=coalesce($11::jsonb, raw),
		updated_at=now() WHERE id=$1`,
		row.ID, next, p.ProviderKey, p.ProviderState, p.Method, p.Canceled(), due, checkAfter, purchaseID, country, raw); err != nil {
		return out, err
	}
	if err = tx.Commit(ctx); err != nil {
		return out, err
	}
	out.State, out.DepositDue = next, p.DepositDue
	out.Row.PurchaseID, out.Row.ProviderKey = purchaseID, p.ProviderKey
	if out.Refund {
		out.Refunded = s.iapWebAutoCancel(ctx, out.Row, "auto")
	}
	return out, nil
}

// iapPayGrant는 끝난 결제를 원장에 넣고 대상·상한·결제 완료 고지를 정한다. 원장 줄 번호를 돌려준다. iapPayApply의 트랜잭션 안에서 부른다
func (s *Kit) iapPayGrant(ctx context.Context, tx pgx.Tx, row iapPayRow, p iap.Payment, out *iapPayOutcome) (*int64, error) {
	// 구독 상품을 한 번 사는 상품으로 넣지 않는다(기간 없는 권한이 된다). 공급자가 구독 ID를 주지 않았으면 지급을 멈추고 오류로 남긴다
	var kind string
	if err := tx.QueryRow(ctx, `SELECT kind FROM iap_products WHERE route=$1 AND product_id=$2`, string(row.Route), row.ProductID).Scan(&kind); err != nil {
		return nil, err
	} else if kind == string(iap.KindSubscription) {
		return nil, fmt.Errorf("iap web: subscription product %s paid without a provider subscription (order %s)", row.ProductID, row.OrderID)
	}
	exp, _ := iap.CurrencyExp(row.Currency)
	milli := row.Amount * 1000
	for range exp {
		milli /= 10
	}
	at := p.ApprovedAt
	if at.IsZero() {
		at = time.Now()
	}
	pur := iap.Purchase{Route: row.Route, TransactionID: p.ProviderKey, OriginalTransactionID: p.ProviderKey, ProductID: row.ProductID,
		State: iap.StatePaid, Env: row.Env, PurchasedAt: at, Currency: row.Currency, PriceMilli: milli, Country: strings.ToUpper(p.Country),
		Acknowledged: true, Quantity: 1}
	if len(pur.Country) != 2 {
		pur.Country = ""
	}
	inserted, err := iapRecordPurchase(ctx, tx, row.User, iap.KindProduct, pur, s.IAPRules.TargetRequired)
	if err != nil {
		return nil, err
	}
	var id int64
	if err = tx.QueryRow(ctx, `SELECT id FROM iap_purchases WHERE route=$1 AND transaction_id=$2`, string(row.Route), p.ProviderKey).Scan(&id); err != nil {
		return nil, fmt.Errorf("iap web: ledger row missing for %s: %w", row.OrderID, err)
	}
	if row.User.none() {
		// 결제 중에 계정이 지워졌다. 주인 없이 남기고(거래 기록) 돌려준다(D8: 다른 계정에 주지 않는다)
		out.Refund = true
		return &id, nil
	}
	target, known, filled, err := iapSetTarget(ctx, tx, row.Route, p.ProviderKey, row.Target)
	if err != nil {
		return nil, err
	}
	out.Target, out.Known = target, known
	if known {
		if out.OverCap, err = s.iapSettleCap(ctx, tx, row.User, row.Route, p.ProviderKey, s.IAPSandbox, s.IAPRules.Cap); err != nil {
			return nil, err
		}
		if inserted || filled {
			if err = iapNoteProductGrant(ctx, tx, row.User, pur, iapGrant{Units: row.Units, Target: target, OverCap: out.OverCap}); err != nil {
				return nil, err
			}
		}
	}
	out.Refund = out.OverCap
	return &id, nil
}

// iapWebAutoCancel은 주지 않은 결제(상한 넘김, 결제 중 탈퇴)를 공급자에 전액 취소한다. DB 커밋 뒤에 부른다.
// 하루 환불 상한을 따른다. 실패하면 대조가 다시 한다(iapWebRefundDue). 받아들여졌으면 true
func (s *Kit) iapWebAutoCancel(ctx context.Context, row iapPayRow, tag string) bool {
	prov := s.Payments[row.Route]
	if prov == nil || row.ProviderKey == "" || row.PurchaseID == nil {
		return false
	}
	if !s.iapRefundAllowed(ctx) {
		log.Printf("iap web auto cancel held by daily cap: route=%s order=%s", row.Route, row.OrderID)
		return false
	}
	base, err := s.iapCancelBase(ctx, row)
	if err != nil {
		log.Printf("iap web auto cancel failed (will retry): route=%s order=%s err=%v", row.Route, row.OrderID, err)
		return false
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
	p, err := prov.Cancel(callCtx, iap.CancelRequest{ProviderKey: row.ProviderKey, Currency: row.Currency, Payment: base,
		Reason: "주지 않은 결제 자동 환불", IdempotencyKey: fmt.Sprintf("cancel:%d:%s", row.ID, tag)})
	cancel()
	ok := err == nil
	if _, e := s.DB.Exec(context.WithoutCancel(ctx), `UPDATE iap_purchases SET refund_attempts=refund_attempts+1,
		refund_requested_at=CASE WHEN $2 THEN coalesce(refund_requested_at, now()) ELSE refund_requested_at END, updated_at=now()
		WHERE id=$1`, *row.PurchaseID, ok); e != nil {
		log.Printf("iap web auto cancel not recorded: order=%s err=%v", row.OrderID, e)
	}
	if err != nil {
		log.Printf("iap web auto cancel failed (will retry): route=%s order=%s err=%v", row.Route, row.OrderID, err)
		return false
	}
	if _, err = s.iapPayApply(context.WithoutCancel(ctx), row.ID, p); err != nil {
		log.Printf("iap web auto cancel applied late: order=%s err=%v", row.OrderID, err)
	}
	return true
}

// iapWebReplyState는 이미 처리된 주문을 다시 확인할 때의 답이다(승인을 다시 부르지 않는다).
func (s *Kit) iapWebReplyState(ctx context.Context, w http.ResponseWriter, user userID, row iapPayRow) error {
	out := iapPayOutcome{State: row.State, Row: row}
	if row.DepositDue != nil {
		out.DepositDue = *row.DepositDue
	}
	if row.PurchaseID != nil {
		var target *string
		if err := s.DB.QueryRow(ctx, `SELECT target, over_cap FROM iap_purchases WHERE id=$1`, *row.PurchaseID).Scan(&target, &out.OverCap); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if target != nil {
			out.Target, out.Known = *target, true
		}
	}
	if row.State == "paid" || row.State == "partial_canceled" {
		return s.iapWebReplyPaid(ctx, w, user, out, "already")
	}
	return s.iapWebReplyOutcome(ctx, w, user, out)
}

func (s *Kit) iapWebReplyOutcome(ctx context.Context, w http.ResponseWriter, user userID, out iapPayOutcome) error {
	switch out.State {
	case "paid", "partial_canceled":
		return s.iapWebReplyPaid(ctx, w, user, out, "granted")
	case "waiting_deposit":
		reply := map[string]any{"status": "waiting_deposit", "orderId": out.Row.OrderID}
		if !out.DepositDue.IsZero() {
			reply["depositDue"] = out.DepositDue.UTC().Format(time.RFC3339)
		}
		writeJSON(w, 202, reply)
		return nil
	case "pending", "unknown":
		writeJSON(w, 202, map[string]any{"status": "pending", "orderId": out.Row.OrderID})
		return nil
	case "failed":
		return iapWebPaymentFailed
	case "conflicted":
		return iapWebAmountMismatch
	}
	return iapWebOrderClosed
}

func (s *Kit) iapWebReplyPaid(ctx context.Context, w http.ResponseWriter, user userID, out iapPayOutcome, status string) error {
	reply, err := s.iapStatus(ctx, user)
	if err != nil {
		return err
	}
	reply["status"], reply["orderId"] = status, out.Row.OrderID
	if out.Known {
		reply["target"] = out.Target
		if out.OverCap {
			reply["overCap"], reply["autoRefund"] = true, out.Refunded
		}
	}
	writeJSON(w, 200, reply)
	return nil
}

// iapWebNotify는 공급자 웹훅을 받는다. 본문은 "다시 조회하라"는 신호로만 쓴다(spec.md 16.14).
// 알림 테이블에 넣고(중복은 해시로 거름) 바로 200을 준다. 처리는 정기 처리가 한다(iapWebProcessNotice)
func (s *Kit) iapWebNotify(route iap.Route) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		ctx := r.Context()
		prov := s.Payments[route]
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			return bad
		}
		hint, err := prov.ParseWebhook(r.Header, body)
		switch {
		case err == nil:
		case errors.Is(err, iap.ErrBadSignature):
			s.iapCountRejected(route, "unverified")
			s.iapLogRejected(route, "unverified", nil)
			return unauthorized
		default:
			// 풀 수 없는 본문은 다시 받아도 못 푼다. 200을 줘 재시도를 멈춘다
			s.iapCountRejected(route, "malformed")
			s.iapLogRejected(route, "malformed", err)
			iapWebAck(w, prov)
			return nil
		}
		if hint.ProviderKey == "" && hint.OrderID == "" && hint.SubscriptionID == "" {
			iapWebAck(w, prov) // 결제와 상관없는 종류
			return nil
		}
		key := hint.ProviderKey
		if hint.DepositSecret != "" {
			// 가상 계좌 입금 알림은 결제 키가 없다. 주문 번호로 결제 키를 찾고, 공급자가 준 secret과 맞춰 본 뒤 넣는다
			if err = s.DB.QueryRow(ctx, `SELECT coalesce(provider_key,'') FROM iap_payments WHERE route=$1 AND order_id=$2`,
				string(route), hint.OrderID).Scan(&key); errors.Is(err, pgx.ErrNoRows) || (err == nil && key == "") {
				s.iapCountRejected(route, "unknownOrder")
				iapWebAck(w, prov)
				return nil
			} else if err != nil {
				return err
			}
			getCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			p, gerr := prov.Get(getCtx, key)
			cancel()
			if gerr != nil {
				return apiError{503, "iap_store_unavailable", "결제를 확인하지 못했어요"} // 공급자가 다시 보낸다
			}
			if p.DepositSecret == "" || subtle.ConstantTimeCompare([]byte(p.DepositSecret), []byte(hint.DepositSecret)) != 1 {
				s.iapCountRejected(route, "secret")
				s.iapLogRejected(route, "secret", nil)
				return unauthorized
			}
		}
		n := iap.Notice{Route: route, ID: hint.DedupID, Type: hint.Kind, OrderID: hint.OrderID}
		if key != "" {
			n.Target = &iap.Ref{Kind: iap.KindProduct, ID: key}
		} else if hint.SubscriptionID != "" {
			n.Target = &iap.Ref{Kind: iap.KindSubscription, ID: hint.SubscriptionID} // 공급자 구독의 갱신 · 해지. 구독을 다시 읽는다
		}
		if n.Type == "" {
			n.Type = "payment"
		}
		inserted, err := iapRecordNotification(ctx, s.DB, n, iapWebNoticePayload(hint, key))
		if err != nil {
			return err
		}
		result := "duplicate"
		if inserted {
			result = "accepted"
			s.iapWakeUp()
		}
		s.metricInc(MetricNotifyReceived, map[string]string{"route": string(route), "result": result})
		iapWebAck(w, prov)
		return nil
	}
}

// iapWebProcessNotice는 받아 둔 공급자 알림 한 건을 처리한다: 결제를 찾고, 공급자에 다시 묻고, 전이한다.
// iapWebNoticePayload는 iap_notifications.payload에 적을 값이다. 결제 공급자의 웹훅 원문에는 입금 secret, 가상 계좌 번호,
// 구매자 연락처가 있어 저장하지 않는다. 처리는 공급자에 다시 물어서 하므로 어느 결제인지만 있으면 된다
func iapWebNoticePayload(hint iap.PaymentHint, key string) string {
	out := map[string]string{"kind": hint.Kind}
	for k, v := range map[string]string{"providerKey": key, "orderId": hint.OrderID, "subscriptionId": hint.SubscriptionID} {
		if v != "" {
			out[k] = v
		}
	}
	b, _ := json.Marshal(out) // 글자만 든 맵이라 실패하지 않는다
	return string(b)
}

// iapWebAck은 웹훅을 받았다고 답한다. 정해진 본문을 요구하는 PG(나이스 "OK", 이니시스 "OK", KCP "result=0000")는 iap.WebhookAcker로 준다
func iapWebAck(w http.ResponseWriter, prov iap.PaymentProvider) {
	if a, ok := prov.(iap.WebhookAcker); ok {
		ct, body := a.WebhookAck()
		w.Header().Set("Content-Type", ct)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Kit) iapWebProcessNotice(ctx context.Context, prov iap.PaymentProvider, n iapNoticeRow) (result, note string) {
	if n.Kind == iap.KindSubscription {
		if err := s.iapProviderSubSync(ctx, n.Route, n.TargetID); err != nil {
			return "failed", err.Error()
		}
		return "processed", ""
	}
	find := func(key, order string) (iapPayRow, error) {
		return iapScanPay(s.DB.QueryRow(ctx, `SELECT `+iapPayCols+` FROM iap_payments
			WHERE route=$1 AND ((provider_key=$2 AND $2<>'') OR (order_id=$3 AND $3<>'')) ORDER BY (provider_key=$2) DESC LIMIT 1`,
			string(n.Route), key, order))
	}
	row, err := find(n.TargetID, n.OrderID)
	if errors.Is(err, pgx.ErrNoRows) && n.TargetID != "" {
		// 알림이 우리 결제 키가 아닌 다른 번호를 가리킨다(Stripe 환불·분쟁 이벤트의 PaymentIntent). 공급자에 물어 주문을 찾는다
		callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		p, gerr := prov.Get(callCtx, n.TargetID)
		cancel()
		if errors.Is(gerr, iap.ErrNotFound) {
			return "ignored", "우리가 연 결제가 아님"
		} else if gerr != nil {
			return "failed", gerr.Error()
		}
		if row, err = find(p.ProviderKey, p.OrderID); err == nil {
			if p.OrderID != row.OrderID {
				return "ignored", "주문 번호가 다른 결제"
			}
			if err = s.iapWebApplyGot(ctx, prov, row, p); err != nil {
				return "failed", err.Error()
			}
			return "processed", ""
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "ignored", "우리가 연 결제가 아님"
	} else if err != nil {
		return "failed", err.Error()
	}
	key := row.ProviderKey
	if key == "" {
		key = n.TargetID
	}
	if key == "" {
		return "ignored", "결제 키가 없음"
	}
	callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
	p, err := prov.Get(callCtx, key)
	cancel()
	if errors.Is(err, iap.ErrNotFound) {
		return "ignored", "공급자에 없는 결제"
	} else if err != nil {
		return "failed", err.Error()
	}
	if p.OrderID != row.OrderID {
		return "ignored", "주문 번호가 다른 결제"
	}
	if err = s.iapWebApplyGot(ctx, prov, row, p); err != nil {
		return "failed", err.Error()
	}
	return "processed", ""
}

// iapWebReconcile은 정기 처리의 한 단계다(spec.md 16.9).
//   - 결과 모름: 같은 멱등 키로 승인을 다시 부른다(처리됐으면 같은 답, 안 됐으면 지금 처리)
//   - 결제 대기·입금 대기: 공급자에 다시 묻는다. 결제 키가 없는 대기는 기한이 지나면 expired로 닫는다
//   - 주지 않은 결제의 자동 취소가 실패했으면 다시 한다
func (s *Kit) iapWebReconcile(ctx context.Context, over func(context.Context) bool) (checked int, err error) {
	if len(s.Payments) == 0 {
		return 0, nil
	}
	if on, e := s.moduleOn(ctx, ModuleWebPayments); e != nil || !on {
		return 0, e
	}
	routes := make([]string, 0, len(s.Payments))
	for r := range s.Payments {
		routes = append(routes, string(r))
	}
	rows, err := s.DB.Query(ctx, `SELECT `+iapPayCols+` FROM iap_payments
		WHERE (state IN ('pending','unknown','waiting_deposit') OR (state='expired' AND provider_key IS NOT NULL))
		  AND check_after <= now() AND route = ANY($1)
		ORDER BY id LIMIT 100`, routes)
	if err != nil {
		return 0, err
	}
	var due []iapPayRow
	for rows.Next() {
		p, e := iapScanPay(rows)
		if e != nil {
			rows.Close()
			return 0, e
		}
		due = append(due, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	for _, row := range due {
		if over(ctx) {
			break
		}
		iapSafely("web reconcile", func() {
			if e := s.iapWebCheckOne(ctx, row); e != nil && ctx.Err() == nil {
				log.Printf("iap web reconcile failed: route=%s order=%s err=%v", row.Route, row.OrderID, e)
				if err == nil {
					err = e
				}
			}
			checked++
		})
	}
	// 주지 않은 결제의 자동 취소 다시 하기(실패한 것만, 간격을 늘려 가며 20번까지)
	refunds, e := s.iapWebRefundDue(ctx, routes)
	if e != nil && err == nil {
		err = e
	}
	for _, row := range refunds {
		if over(ctx) {
			break
		}
		iapSafely("web refund", func() { s.iapWebAutoCancel(ctx, row, "auto") })
	}
	return checked, err
}

func (s *Kit) iapWebCheckOne(ctx context.Context, row iapPayRow) error {
	prov := s.Payments[row.Route]
	expired := row.ExpiresAt != nil && time.Now().After(*row.ExpiresAt)
	if row.State == "expired" {
		// 버린 결제창(Prepare로 세션을 만든 것)을 세션 기한 뒤 한 번 더 본다. 결제가 끝나 있으면 늦은 결제로 준다
		callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		p, err := prov.Get(callCtx, row.ProviderKey)
		cancel()
		if err != nil && !errors.Is(err, iap.ErrNotFound) {
			_, e := s.DB.Exec(ctx, `UPDATE iap_payments SET check_after=now()+interval '30 minutes' WHERE id=$1 AND state='expired'`, row.ID)
			return errors.Join(err, e)
		}
		if err == nil {
			if _, err = s.iapPayApply(ctx, row.ID, p); err != nil {
				return err
			}
		}
		_, err = s.DB.Exec(ctx, `UPDATE iap_payments SET check_after=NULL WHERE id=$1 AND state='expired'`, row.ID)
		return err
	}
	if row.ProviderKey == "" && row.State == "pending" {
		if !expired {
			_, err := s.DB.Exec(ctx, `UPDATE iap_payments SET check_after=expires_at WHERE id=$1 AND provider_key IS NULL`, row.ID)
			return err
		}
		// 승인을 부른 적 없는 결제창. 돈은 나가지 않았다
		_, err := s.DB.Exec(ctx, `UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now()
			WHERE id=$1 AND state='pending' AND provider_key IS NULL`, row.ID)
		return err
	}
	if row.State == "unknown" {
		out, err := s.iapWebConfirmCall(ctx, prov, row, nil)
		if err != nil {
			return err
		}
		if out.State == "unknown" {
			if expired {
				s.alert(fmt.Sprintf("web payment still unknown after %s: route=%s order=%s", iapWebUnknownTTL, row.Route, row.OrderID))
				_, err = s.DB.Exec(ctx, `UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now() WHERE id=$1 AND state='unknown'`, row.ID)
				return err
			}
			// 간격을 늘린다: 처음 1분, 오래될수록 길게(최대 1시간)
			wait := min(max(time.Since(row.CreatedAt)/4, time.Minute), time.Hour)
			_, err = s.DB.Exec(ctx, `UPDATE iap_payments SET check_after=$2 WHERE id=$1 AND state='unknown'`, row.ID, time.Now().Add(wait))
			return err
		}
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
	p, err := prov.Get(callCtx, row.ProviderKey)
	cancel()
	if errors.Is(err, iap.ErrNotFound) && expired {
		_, err = s.DB.Exec(ctx, `UPDATE iap_payments SET state='expired', check_after=NULL, updated_at=now() WHERE id=$1 AND state IN ('pending','waiting_deposit')`, row.ID)
		return err
	}
	if err != nil {
		_, e := s.DB.Exec(ctx, `UPDATE iap_payments SET check_after=now()+interval '5 minutes' WHERE id=$1`, row.ID)
		return errors.Join(err, e)
	}
	return s.iapWebApplyGot(ctx, prov, row, p)
}

// iapWebRefundDue는 자동 취소를 다시 할 결제다: 원장 줄이 상한을 넘었거나 주인이 없고, 취소 요청이 아직 받아들여지지 않은 것
func (s *Kit) iapWebRefundDue(ctx context.Context, routes []string) ([]iapPayRow, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+iapPayColsQualified+` FROM iap_payments p JOIN iap_purchases b ON b.id=p.purchase_id
		WHERE p.state IN ('paid','partial_canceled') AND b.state='paid' AND (b.over_cap OR b.user_id IS NULL)
		  AND b.refund_requested_at IS NULL AND b.refund_attempts < $2 AND p.route = ANY($1)
		  AND (b.refund_attempts = 0 OR b.updated_at < now() - least(interval '1 minute' * power(2, b.refund_attempts), interval '6 hours'))
		ORDER BY p.id LIMIT 50`, routes, iapRefundMaxAttempts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []iapPayRow
	for rows.Next() {
		p, err := iapScanPay(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const iapPayColsQualified = `p.id, p.route, p.order_id, p.user_id, p.product_id, coalesce(p.target,''), p.units, p.env, p.amount, p.currency, p.state,
	coalesce(p.provider_key,''), p.purchase_id, p.expires_at, p.deposit_due, p.created_at, coalesce(p.subscription_id,'')`

func pgCodeIs(err error, code string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == code
}
