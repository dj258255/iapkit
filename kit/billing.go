package iapkit

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dj258255/iapkit/iap"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// 정기 결제(빌링키, spec.md 16.6, #107). 구독 상태는 스토어 구독과 같은 iap_subscriptions 한 줄이다(route = 공급자, original_id = 서버가 만든 구독 번호).
// 회차마다 iap_payments 한 줄과 원장 줄 하나가 생기고, 회차 결제는 한 번 결제와 같은 전이 함수(iapPayApply)를 탄다.
//
// 경로(로그인한 사용자)
//   - POST   /iap/web/billing/start    {route, productId, planId?}  → {customerRef, params, amount, currency, period}. 카드 등록 창에 넣을 값
//   - POST   /iap/web/billing/confirm  {route, productId, planId?, termsVersion, customerRef+params | billingKeyId}  카드를 등록(또는 등록한 카드로)하고 첫 회차를 결제한다
//   - GET    /iap/web/billing          등록한 카드와 웹 구독
//   - POST   /iap/web/billing/cancel   {originalId}  자동 갱신을 끈다(만료일까지 이용). 증적과 해지 접수 고지(T10)를 남긴다
//   - POST   /iap/web/billing/resume   {originalId}  만료 전이면 자동 갱신을 다시 켠다
//   - DELETE /iap/web/billing/cards/{id}  카드를 지운다(자동 갱신 중인 구독이 쓰면 409)
//   - POST   /iap/web/consents         {kind, version, ref?}  앱이 보인 동의 · 고지를 남긴다(16.15)
//
// 갱신(정기 처리, iapBillingSweep)
//   - 만료 하루 전(iapBillLead)에 건다. 멱등 키 "renew:<구독>:<회차>:<시도>"
//   - 거절: 유예(만료 + 3일) 동안 권한을 두고 하루 간격으로 두 번 더 건다. 카드 정지 · 분실 같은 거절(Permanent)은 더 걸지 않는다. 유예가 끝나면 inactive
//   - 결과 모름: 회차 결제가 unknown으로 남아 대조가 주문 번호로 닫는다(토스 자동결제는 웹훅이 없다). 24시간 안에 못 닫으면 expired로 두고 다시 걸지 않는다(경보)
//   - 갱신 예정 고지는 스토어 구독과 같은 T4(연 구독, iapNoteRenewals)이고, 웹 구독이면 증적(recurring_notice)도 남긴다
//
// 빌링키는 AES-256-GCM으로 잠가 iap_billing_keys에 둔다(BillingKeys). 덧붙인 데이터(AAD)에 경로와 고객 참조를 넣어 다른 줄로 옮긴 암호문은 풀리지 않는다.
// 로그 · 응답에는 빌링키를 싣지 않는다.

const (
	iapBillLead   = 24 * time.Hour   // 만료보다 이만큼 먼저 건다
	iapBillGrace  = 72 * time.Hour   // 갱신이 거절되면 만료 뒤 이만큼 권한을 둔다
	iapBillBatch  = 50               // 한 바퀴에 거는 구독 수
	iapBillMaxKey = 32               // AES-256 키 길이
	iapBillTTL    = iapWebUnknownTTL // 회차 결제의 결과를 모를 때 대조가 묻는 기간
)

// iapBillRetry는 거절 뒤 다시 거는 간격이다(시도마다). 다 쓰면 유예가 끝날 때 끝난다
var iapBillRetry = []time.Duration{24 * time.Hour, 24 * time.Hour}

var (
	iapBillOff          = apiError{404, "iap_billing_off", "정기 결제를 쓸 수 없어요"}
	iapAlreadyEntitled  = apiError{409, "iap_already_entitled", "이미 이용 중이에요. 같은 것을 두 번 결제하지 않도록 결제하지 않았어요"}
	iapBillCustomer     = apiError{400, "iap_billing_customer", "카드 등록 정보가 맞지 않아요. 처음부터 다시 등록해 주세요"}
	iapBillInUse        = apiError{409, "iap_billing_in_use", "자동 갱신 중인 구독이 쓰는 카드예요. 구독을 해지한 뒤 지워 주세요"}
	iapBillCardRejected = apiError{422, "iap_billing_rejected", "카드를 등록하지 못했어요. 다른 카드로 다시 시도해 주세요"}
)

// BillingKeysFromEnv는 IAP_BILLING_KEYS("키ID:base64키,키ID:base64키", 앞이 지금 잠그는 키)를 읽는다. 키는 32바이트(AES-256)다.
// 키를 바꿀 때는 새 키를 앞에 두고 옛 키를 뒤에 남긴다(옛 키로 잠근 줄을 읽는다). 비어 있으면 nil
func BillingKeysFromEnv() (map[string][]byte, string, error) {
	raw := strings.TrimSpace(os.Getenv("IAP_BILLING_KEYS"))
	if raw == "" {
		return nil, "", nil
	}
	keys, cur := map[string][]byte{}, ""
	for _, part := range strings.Split(raw, ",") {
		id, b64, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok || id == "" || len(id) > 32 {
			return nil, "", errors.New("iap: IAP_BILLING_KEYS: want id:base64key")
		}
		k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
		if err != nil || len(k) != iapBillMaxKey {
			return nil, "", fmt.Errorf("iap: IAP_BILLING_KEYS: key %s must be 32 bytes base64", id)
		}
		if cur == "" {
			cur = id
		}
		keys[id] = k
	}
	return keys, cur, nil
}

func (s *Kit) billAEAD(id string) (cipher.AEAD, error) {
	k, ok := s.BillingKeys[id]
	if !ok || len(k) != iapBillMaxKey {
		return nil, fmt.Errorf("iap: billing key %q not configured", id)
	}
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func billAAD(route iap.Route, customerRef string) []byte {
	return []byte("iapkit.billing|" + string(route) + "|" + customerRef)
}

func (s *Kit) billSeal(route iap.Route, customerRef, key string) ([]byte, string, error) {
	g, err := s.billAEAD(s.BillingKeyID)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return nil, "", err
	}
	return g.Seal(nonce, nonce, []byte(key), billAAD(route, customerRef)), s.BillingKeyID, nil
}

func (s *Kit) billOpen(route iap.Route, customerRef string, sealed []byte, keyID string) (string, error) {
	g, err := s.billAEAD(keyID)
	if err != nil {
		return "", err
	}
	if len(sealed) < g.NonceSize() {
		return "", errors.New("iap: billing key cipher too short")
	}
	plain, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], billAAD(route, customerRef))
	return string(plain), err
}

// billCustomerRef는 사용자의 고객 참조다. 사용자 번호를 그대로 쓰지 않고 지금 키로 HMAC한다(토스 customerKey 규칙: 22~255자, 영숫자 - _ = . @)
func (s *Kit) billCustomerRef(route iap.Route, user userID) string {
	m := hmac.New(sha256.New, s.BillingKeys[s.BillingKeyID])
	fmt.Fprintf(m, "customer|%s|%v", route, user)
	return "ck_" + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *Kit) biller(route string) (iap.Biller, iap.PaymentProvider, error) {
	prov := s.Payments[iap.Route(route)]
	b, ok := prov.(iap.Biller)
	if !ok || s.BillingKeyID == "" {
		return nil, nil, iapBillOff
	}
	return b, prov, nil
}

func (s *Kit) routeBilling(m *http.ServeMux) {
	on := func(h handler) http.HandlerFunc { return s.wrap(s.needs(ModuleWebPayments, h)) }
	m.HandleFunc("POST /iap/web/billing/start", on(s.iapBillStart))
	m.HandleFunc("POST /iap/web/billing/confirm", on(s.iapBillConfirm))
	m.HandleFunc("GET /iap/web/billing", on(s.iapBillList))
	m.HandleFunc("POST /iap/web/billing/cancel", on(s.iapBillAutoRenew(false)))
	m.HandleFunc("POST /iap/web/billing/resume", on(s.iapBillAutoRenew(true)))
	m.HandleFunc("DELETE /iap/web/billing/cards/{id}", on(s.iapBillDeleteCard))
	m.HandleFunc("POST /iap/web/consents", on(s.iapWebConsent))
}

// iapBillPlan은 웹 구독으로 팔 수 있는 상품의 주기 · 가격이다
type iapBillPlan struct {
	productID, planID, period, entitlement string
	amount                                 int64
	currency                               string
}

func (s *Kit) iapBillPlanOf(ctx context.Context, q dbtx, route iap.Route, productID, planID string) (iapBillPlan, error) {
	p := iapBillPlan{productID: productID}
	product, err := iapFindProduct(ctx, q, route, productID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!product.Active || product.Kind != iap.KindSubscription)) {
		return p, iapUnknownProduct
	} else if err != nil {
		return p, err
	}
	p.entitlement = product.Entitlement
	var plans int
	err = q.QueryRow(ctx, `SELECT count(*) OVER (), plan_id, period FROM iap_plans WHERE route=$1 AND product_id=$2 AND ($3='' OR plan_id=$3)
		ORDER BY plan_id LIMIT 1`, string(route), productID, planID).Scan(&plans, &p.planID, &p.period)
	if errors.Is(err, pgx.ErrNoRows) || plans > 1 {
		return p, iapUnknownProduct // 주기를 모르거나 요금제가 여럿인데 고르지 않았다
	} else if err != nil {
		return p, err
	}
	var prices int
	err = q.QueryRow(ctx, `SELECT count(*) OVER (), amount, currency FROM iap_web_prices WHERE route=$1 AND product_id=$2 AND active
		ORDER BY currency LIMIT 1`, string(route), productID).Scan(&prices, &p.amount, &p.currency)
	if errors.Is(err, pgx.ErrNoRows) || prices > 1 {
		return p, iapUnknownProduct
	}
	return p, err
}

func iapPeriodInterval(period string) string {
	if period == "year" {
		return "1 year"
	}
	return "1 month"
}

// iapBillGuard는 새 구독을 열어도 되는지 본다: 판매 중, 같은 권한이 이미 유효하지 않음(어느 경로든. 앱 안 결제와 웹 결제로 두 번 사지 않게)
func (s *Kit) iapBillGuard(ctx context.Context, q dbtx, user userID, plan iapBillPlan) error {
	if s.SalesPaused {
		return apiError{409, "iap_sales_paused", s.IAPRules.message("iap_sales_paused")}
	}
	// 첫 회차를 아직 모르는 웹 구독(자동 갱신 켜짐, 이용 전)이 있으면 새로 열지 않는다. 결제가 끝나기 전에는 권한이 없어 아래 검사를 지나간다
	var opening bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM iap_subscriptions s
		JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
		JOIN iap_products p ON p.route=s.route AND p.product_id=s.product_id
		WHERE s.user_id=$1 AND s.auto_renew AND s.state='inactive' AND ws.cycle=1
			AND (s.product_id=$2 OR (p.entitlement IS NOT NULL AND p.entitlement=nullif($3,''))))`,
		user, plan.productID, plan.entitlement).Scan(&opening); err != nil {
		return err
	}
	if opening {
		return iapWebInProgress
	}
	if plan.entitlement == "" {
		return nil
	}
	ents, _, err := iapEntitlements(ctx, q, user, s.IAPSandbox, s.IAPRules.Cap)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e == plan.entitlement {
			return iapAlreadyEntitled
		}
	}
	return nil
}

func (s *Kit) iapBillStart(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	var body struct {
		Route     string `json:"route"`
		ProductID string `json:"productId"`
		PlanID    string `json:"planId"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	b, prov, err := s.biller(body.Route)
	if err != nil {
		return err
	}
	ctx := r.Context()
	plan, err := s.iapBillPlanOf(ctx, s.DB, prov.Route(), body.ProductID, body.PlanID)
	if err != nil {
		return err
	}
	if err = s.iapBillGuard(ctx, s.DB, user, plan); err != nil {
		return err
	}
	ref := s.billCustomerRef(prov.Route(), user)
	writeJSON(w, 200, map[string]any{"customerRef": ref, "params": b.BillingParams(ref), "productId": plan.productID, "planId": plan.planID,
		"period": plan.period, "amount": plan.amount, "currency": plan.currency})
	return nil
}

func (s *Kit) iapBillConfirm(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	var body struct {
		Route        string            `json:"route"`
		ProductID    string            `json:"productId"`
		PlanID       string            `json:"planId"`
		CustomerRef  string            `json:"customerRef"`
		Params       map[string]string `json:"params"`
		BillingKeyID int64             `json:"billingKeyId"`
		TermsVersion string            `json:"termsVersion"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	if body.TermsVersion == "" || len(body.TermsVersion) > 64 || len(body.Params) > iapWebMaxParams {
		return bad
	}
	for k, v := range body.Params {
		if len(k) > 64 || len(v) > iapWebMaxParamValue {
			return bad
		}
	}
	b, prov, err := s.biller(body.Route)
	if err != nil {
		return err
	}
	route := prov.Route()
	ctx := r.Context()
	if ok, err := s.iapAllow(ctx, user); err != nil {
		return err
	} else if !ok {
		return iapTooMany
	}
	plan, err := s.iapBillPlanOf(ctx, s.DB, route, body.ProductID, body.PlanID)
	if err != nil {
		return err
	}
	if err = s.iapBillGuard(ctx, s.DB, user, plan); err != nil {
		return err
	}

	// 카드: 새로 등록하거나 등록한 카드를 쓴다
	cardID := body.BillingKeyID
	if cardID == 0 {
		if body.CustomerRef != s.billCustomerRef(route, user) {
			return iapBillCustomer // 남의 고객 참조로 등록한 카드를 이 계정에 붙이지 않는다
		}
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
		key, err := b.IssueBillingKey(callCtx, body.CustomerRef, body.Params)
		cancel()
		var pe *iap.PaymentError
		switch {
		case errors.As(err, &pe) && pe.Final:
			log.Printf("iap billing issue rejected: route=%s code=%s", route, pe.Code)
			return iapBillCardRejected
		case err != nil:
			log.Printf("iap billing issue failed: route=%s err=%v", route, err)
			return iapWebProviderDown
		}
		sealed, keyID, err := s.billSeal(route, key.CustomerRef, key.Key)
		if err != nil {
			return err
		}
		if err = s.DB.QueryRow(context.WithoutCancel(ctx), `INSERT INTO iap_billing_keys(user_id, route, customer_ref, key_cipher, key_id, card_last4, card_issuer)
			VALUES($1,$2,$3,$4,$5,nullif($6,''),nullif($7,'')) RETURNING id`,
			user, string(route), key.CustomerRef, sealed, keyID, key.CardLast4, key.CardIssuer).Scan(&cardID); err != nil {
			return err
		}
	}

	// 구독 줄을 만들고 첫 회차를 건다. 구독은 첫 결제가 될 때까지 inactive다
	orig := "ws_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.iapLockUser(ctx, tx, user); err != nil {
		return err
	}
	if err = s.iapBillGuard(ctx, tx, user, plan); err != nil {
		return err // 잠근 뒤 한 번 더(두 창에서 동시에 연 경우)
	}
	var owned bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM iap_billing_keys WHERE id=$1 AND user_id=$2 AND route=$3 AND deleted_at IS NULL)`,
		cardID, user, string(route)).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return notFound
	}
	env := iap.Env(prov.Env())
	if env == "" {
		env = iap.EnvProduction
	}
	if _, err = iapUpsertSubscription(ctx, tx, user, iapSubscription{Route: route, OriginalID: orig, ProductID: plan.productID, PlanID: plan.planID,
		Env: env, State: iap.StateInactive, ExpiresAt: time.Now(), AutoRenew: true}); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_web_subscriptions(route, original_id, billing_key_id, period, next_charge_at)
		VALUES($1,$2,$3,$4::interval,now())`, string(route), orig, cardID, iapPeriodInterval(plan.period)); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES($1,'terms',$2,'web',$3)`,
		user, body.TermsVersion, string(route)+":"+orig); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	out, err := s.iapBillCharge(context.WithoutCancel(ctx), route, orig)
	if err != nil {
		return err
	}
	if out.State == "failed" {
		// 첫 회차가 거절됐다: 구독을 열지 않는다(다시 걸지 않는다). 카드는 남는다(다른 카드로 다시 하거나 같은 카드로 다시)
		if _, err = s.DB.Exec(context.WithoutCancel(ctx), `UPDATE iap_subscriptions SET auto_renew=false, updated_at=now() WHERE route=$1 AND original_id=$2`, string(route), orig); err != nil {
			return err
		}
		if _, err = s.DB.Exec(context.WithoutCancel(ctx), `UPDATE iap_web_subscriptions SET next_charge_at=NULL, updated_at=now() WHERE route=$1 AND original_id=$2`, string(route), orig); err != nil {
			return err
		}
	}
	return s.iapWebReplyOutcome(ctx, w, user, out)
}

// iapBillCharge는 구독 한 회차를 건다. 결제 줄을 unknown으로 먼저 적고(커밋), 공급자를 부르고, 결과를 전이 함수에 넣는다.
// 진행 중인 회차 결제가 있으면 새로 걸지 않고 그 줄을 돌려준다
func (s *Kit) iapBillCharge(ctx context.Context, route iap.Route, orig string) (iapPayOutcome, error) {
	b, _, err := s.biller(string(route))
	if err != nil {
		return iapPayOutcome{}, err
	}
	var user userID
	if err = s.DB.QueryRow(ctx, `SELECT user_id FROM iap_subscriptions WHERE route=$1 AND original_id=$2`, string(route), orig).Scan(&user); err != nil {
		return iapPayOutcome{}, err
	}
	if user.none() {
		return iapPayOutcome{}, nil // 탈퇴한 계정. 걸지 않는다
	}
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return iapPayOutcome{}, err
	}
	defer tx.Rollback(ctx)
	if err = s.iapLockUser(ctx, tx, user); err != nil {
		return iapPayOutcome{}, err
	}
	if open, err := iapScanPay(tx.QueryRow(ctx, `SELECT `+iapPayCols+` FROM iap_payments WHERE route=$1 AND subscription_id=$2 AND state IN ('pending','unknown')
		ORDER BY id DESC LIMIT 1`, string(route), orig)); err == nil {
		return iapPayOutcome{State: open.State, Row: open}, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return iapPayOutcome{}, err
	}
	var (
		productID, env, customerRef, keyID string
		cycle, retries                     int
		sealed                             []byte
	)
	err = tx.QueryRow(ctx, `SELECT s.product_id, s.env, ws.cycle, ws.retry_count, k.customer_ref, k.key_cipher, k.key_id
		FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
		JOIN iap_billing_keys k ON k.id=ws.billing_key_id AND k.deleted_at IS NULL
		WHERE s.route=$1 AND s.original_id=$2 AND s.auto_renew AND ws.next_charge_at <= now()
		FOR UPDATE OF ws`, string(route), orig).Scan(&productID, &env, &cycle, &retries, &customerRef, &sealed, &keyID)
	if errors.Is(err, pgx.ErrNoRows) {
		// 걸 때가 아니다(다른 곳이 방금 걸었다, 해지했다, 카드가 지워졌다). 마지막 회차 결제가 있으면 그 결과를 준다
		last, e := iapScanPay(tx.QueryRow(ctx, `SELECT `+iapPayCols+` FROM iap_payments WHERE route=$1 AND subscription_id=$2 ORDER BY id DESC LIMIT 1`,
			string(route), orig))
		if errors.Is(e, pgx.ErrNoRows) {
			return iapPayOutcome{}, nil
		} else if e != nil {
			return iapPayOutcome{}, e
		}
		return iapPayOutcome{State: last.State, Row: last}, nil
	} else if err != nil {
		return iapPayOutcome{}, err
	}
	var amount int64
	var currency string
	if err = tx.QueryRow(ctx, `SELECT amount, currency FROM iap_web_prices WHERE route=$1 AND product_id=$2 AND active ORDER BY currency LIMIT 1`,
		string(route), productID).Scan(&amount, &currency); errors.Is(err, pgx.ErrNoRows) {
		log.Printf("iap billing: no web price, renewal skipped: route=%s sub=%s", route, orig)
		s.alert(fmt.Sprintf("web subscription has no price: route=%s product=%s", route, productID))
		_, err = tx.Exec(ctx, `UPDATE iap_web_subscriptions SET next_charge_at=now()+interval '1 hour', updated_at=now() WHERE route=$1 AND original_id=$2`, string(route), orig)
		return iapPayOutcome{}, errors.Join(err, tx.Commit(ctx))
	} else if err != nil {
		return iapPayOutcome{}, err
	}
	attempt := retries + 1
	orderID := "b_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var id int64
	if err = tx.QueryRow(ctx, `INSERT INTO iap_payments(route, order_id, user_id, product_id, units, env, amount, currency, state, subscription_id, attempt,
			check_after, expires_at)
		VALUES($1,$2,$3,$4,1,$5,$6,$7,'unknown',$8,$9, now()+interval '5 minutes', now()+$10::interval) RETURNING id`,
		string(route), orderID, user, productID, env, amount, currency, orig, attempt, iapBillTTL.String()).Scan(&id); err != nil {
		return iapPayOutcome{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return iapPayOutcome{}, err
	}
	row := iapPayRow{ID: id, Route: route, OrderID: orderID, User: user, ProductID: productID, Units: 1, Env: iap.Env(env), Amount: amount,
		Currency: currency, State: "unknown", SubscriptionID: orig}
	key, err := s.billOpen(route, customerRef, sealed, keyID)
	if err != nil {
		s.alert(fmt.Sprintf("web subscription billing key unreadable: route=%s sub=%s key_id=%s", route, orig, keyID))
		_, e := s.DB.Exec(ctx, `UPDATE iap_payments SET state='failed', provider_state='key_unreadable', check_after=NULL, updated_at=now() WHERE id=$1`, id)
		return iapPayOutcome{State: "failed", Row: row}, e
	}
	callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
	p, err := b.ChargeBillingKey(callCtx, iap.BillingChargeRequest{Key: key, CustomerRef: customerRef, OrderID: orderID, OrderName: productID,
		Amount: amount, Currency: currency, IdempotencyKey: fmt.Sprintf("renew:%s:%d:%d", orig, cycle, attempt)})
	cancel()
	var pe *iap.PaymentError
	switch {
	case err == nil:
		return s.iapPayApply(ctx, id, p)
	case errors.As(err, &pe) && pe.Final:
		state := pe.Code
		if pe.Permanent {
			state = "permanent:" + pe.Code
		}
		log.Printf("iap billing declined: route=%s sub=%s attempt=%d code=%s", route, orig, attempt, pe.Code)
		_, err = s.DB.Exec(ctx, `UPDATE iap_payments SET state='failed', provider_state=$2, check_after=NULL, updated_at=now()
			WHERE id=$1 AND state='unknown'`, id, state)
		row.State = "failed"
		return iapPayOutcome{State: "failed", Row: row}, err
	default:
		log.Printf("iap billing unknown (will check): route=%s sub=%s order=%s err=%v", route, orig, orderID, err)
		return iapPayOutcome{State: "unknown", Row: row}, nil
	}
}

// iapPaySubGrant는 구독 회차 결제를 지급한다(iapPayApply가 같은 트랜잭션에서 부른다). 원장 줄, 구독 기간 연장, 다음 회차 일정
func (s *Kit) iapPaySubGrant(ctx context.Context, tx pgx.Tx, row iapPayRow, p iap.Payment) (*int64, error) {
	at := p.ApprovedAt
	if at.IsZero() {
		at = time.Now()
	}
	var (
		start, end time.Time
		planID     string
		autoRenew  bool
	)
	if err := tx.QueryRow(ctx, `SELECT greatest(s.expires_at, $3), greatest(s.expires_at, $3) + ws.period, s.plan_id, s.auto_renew
		FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
		WHERE s.route=$1 AND s.original_id=$2`, string(row.Route), row.SubscriptionID, at).Scan(&start, &end, &planID, &autoRenew); err != nil {
		return nil, fmt.Errorf("iap billing: subscription missing for %s: %w", row.OrderID, err)
	}
	exp, _ := iap.CurrencyExp(row.Currency)
	milli := row.Amount * 1000
	for range exp {
		milli /= 10
	}
	pur := iap.Purchase{Route: row.Route, TransactionID: p.ProviderKey, OriginalTransactionID: row.SubscriptionID, ProductID: row.ProductID,
		State: iap.StatePaid, Env: row.Env, PurchasedAt: at, Currency: row.Currency, PriceMilli: milli, Acknowledged: true, Quantity: 1,
		ExpiresAt: end, ServicePeriodStart: start, ServicePeriodEnd: end}
	inserted, err := iapRecordPurchase(ctx, tx, row.User, iap.KindSubscription, pur, false)
	if err != nil {
		return nil, err
	}
	var id int64
	if err = tx.QueryRow(ctx, `SELECT id FROM iap_purchases WHERE route=$1 AND transaction_id=$2`, string(row.Route), p.ProviderKey).Scan(&id); err != nil {
		return nil, err
	}
	if !inserted || row.User.none() {
		return &id, nil
	}
	before, err := iapSubBeforeOf(ctx, tx, row.Route, row.SubscriptionID)
	if err != nil {
		return nil, err
	}
	sub := iapSubscription{Route: row.Route, OriginalID: row.SubscriptionID, ProductID: row.ProductID, PlanID: planID, Env: row.Env,
		State: iap.StatePaid, ExpiresAt: end, AutoRenew: autoRenew, LatestTxnID: p.ProviderKey}
	if _, err = iapUpsertSubscription(ctx, tx, row.User, sub); err != nil {
		return nil, err
	}
	if err = iapNoteSubscriptionChange(ctx, tx, row.User, before, sub, time.Now()); err != nil {
		return nil, err
	}
	if err = iapNotePurchaseDone(ctx, tx, row.User, iap.KindSubscription, pur, iapGrant{}); err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE iap_web_subscriptions SET cycle=cycle+1, retry_count=0,
		next_charge_at=CASE WHEN $3 THEN $4::timestamptz END, updated_at=now() WHERE route=$1 AND original_id=$2`,
		string(row.Route), row.SubscriptionID, autoRenew, end.Add(-iapBillLead))
	return &id, err
}

// iapPaySubRefunded는 구독 회차 결제가 전액 취소됐을 때 부른다. 지금 회차의 결제면 구독을 끝낸다(revoked, 자동 갱신 끔)
func (s *Kit) iapPaySubRefunded(ctx context.Context, tx pgx.Tx, row iapPayRow) error {
	before, err := iapSubBeforeOf(ctx, tx, row.Route, row.SubscriptionID)
	if err != nil || !before.found {
		return err
	}
	var latest, productID, planID string
	var expires time.Time
	if err = tx.QueryRow(ctx, `SELECT coalesce(latest_transaction_id,''), product_id, plan_id, expires_at FROM iap_subscriptions WHERE route=$1 AND original_id=$2`,
		string(row.Route), row.SubscriptionID).Scan(&latest, &productID, &planID, &expires); err != nil {
		return err
	}
	if latest != row.ProviderKey {
		return nil // 지난 회차의 환불. 지금 기간은 그대로
	}
	sub := iapSubscription{Route: row.Route, OriginalID: row.SubscriptionID, ProductID: productID, PlanID: planID, Env: row.Env,
		State: iap.StateRevoked, ExpiresAt: expires, AutoRenew: false, LatestTxnID: latest}
	if _, err = iapUpsertSubscription(ctx, tx, before.user, sub); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE iap_web_subscriptions SET next_charge_at=NULL, updated_at=now() WHERE route=$1 AND original_id=$2`,
		string(row.Route), row.SubscriptionID); err != nil {
		return err
	}
	return iapNoteSubscriptionChange(ctx, tx, before.user, before, sub, time.Now())
}

// iapBillingSweep는 정기 처리의 한 단계다: 거절을 세고 다음 시도를 정하고, 때가 된 회차를 걸고, 유예가 끝난 구독을 끝낸다
func (s *Kit) iapBillingSweep(ctx context.Context, over func(context.Context) bool) (int, error) {
	var routes []string
	for r, p := range s.Payments {
		if _, ok := p.(iap.Biller); ok && s.BillingKeyID != "" {
			routes = append(routes, string(r))
		}
	}
	if len(routes) == 0 {
		return 0, nil
	}
	n := 0
	// 1. 끝난 회차 결제(거절 · 기한 지남)를 센다. 진행 중인 결제가 없고, 마지막 결제의 시도가 센 수보다 크면 아직 안 센 것이다
	type pending struct {
		route, orig, state, provState string
		attempt                       int
	}
	var fails []pending
	rows, err := s.DB.Query(ctx, `SELECT ws.route, ws.original_id, p.state, coalesce(p.provider_state,''), p.attempt
		FROM iap_web_subscriptions ws
		JOIN LATERAL (SELECT state, provider_state, attempt FROM iap_payments x WHERE x.route=ws.route AND x.subscription_id=ws.original_id
			ORDER BY x.id DESC LIMIT 1) p ON true
		WHERE ws.route = ANY($1) AND p.state IN ('failed','expired','conflicted') AND p.attempt > ws.retry_count
		LIMIT $2`, routes, iapBillBatch)
	if err != nil {
		return n, err
	}
	for rows.Next() {
		var f pending
		if err = rows.Scan(&f.route, &f.orig, &f.state, &f.provState, &f.attempt); err != nil {
			rows.Close()
			return n, err
		}
		fails = append(fails, f)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return n, err
	}
	for _, f := range fails {
		if over(ctx) {
			return n, nil
		}
		// 결과를 끝내 모른 회차(expired)는 다시 걸지 않는다: 첫 결제가 사실은 됐을 수 있다(사람이 본다)
		stop := f.state != "failed" || strings.HasPrefix(f.provState, "permanent:") || f.provState == "key_unreadable" || f.attempt > len(iapBillRetry)
		if f.state != "failed" {
			s.alert(fmt.Sprintf("web subscription renewal result unknown, not retried: route=%s sub=%s", f.route, f.orig))
		}
		if err = s.iapBillFailed(ctx, iap.Route(f.route), f.orig, f.attempt, stop); err != nil {
			return n, err
		}
		n++
	}

	// 2. 때가 된 회차를 건다
	var due [][2]string
	rows, err = s.DB.Query(ctx, `SELECT ws.route, ws.original_id FROM iap_web_subscriptions ws
		JOIN iap_subscriptions s ON s.route=ws.route AND s.original_id=ws.original_id
		WHERE ws.route = ANY($1) AND ws.next_charge_at <= now() AND s.auto_renew AND s.user_id IS NOT NULL AND s.state IN ('paid','inactive')
			AND ws.billing_key_id IS NOT NULL
			AND NOT EXISTS (SELECT 1 FROM iap_payments x WHERE x.route=ws.route AND x.subscription_id=ws.original_id AND x.state IN ('pending','unknown'))
		ORDER BY ws.next_charge_at LIMIT $2`, routes, iapBillBatch)
	if err != nil {
		return n, err
	}
	for rows.Next() {
		var d [2]string
		if err = rows.Scan(&d[0], &d[1]); err != nil {
			rows.Close()
			return n, err
		}
		due = append(due, d)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return n, err
	}
	for _, d := range due {
		if over(ctx) {
			return n, nil
		}
		var e error
		iapSafely("web renewal", func() { _, e = s.iapBillCharge(ctx, iap.Route(d[0]), d[1]) })
		if e != nil {
			log.Printf("iap billing charge error: route=%s sub=%s err=%v", d[0], d[1], e)
		}
		n++
	}

	// 3. 유예가 끝났는데 결제되지 않은 구독을 끝낸다(inactive, 만료 고지)
	var ended [][2]string
	rows, err = s.DB.Query(ctx, `SELECT s.route, s.original_id FROM iap_subscriptions s
		JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
		WHERE s.route = ANY($1) AND s.state='paid' AND s.grace_until IS NOT NULL AND s.grace_until <= now()
			AND NOT EXISTS (SELECT 1 FROM iap_payments x WHERE x.route=s.route AND x.subscription_id=s.original_id AND x.state IN ('pending','unknown'))
		LIMIT $2`, routes, iapBillBatch)
	if err != nil {
		return n, err
	}
	for rows.Next() {
		var e [2]string
		if err = rows.Scan(&e[0], &e[1]); err != nil {
			rows.Close()
			return n, err
		}
		ended = append(ended, e)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return n, err
	}
	for _, e := range ended {
		if err = s.iapBillEnd(ctx, iap.Route(e[0]), e[1]); err != nil {
			return n, err
		}
		n++
	}

	// 4. 웹 구독의 갱신 예정 고지(T4)를 증적에도 남긴다
	if _, err = s.DB.Exec(ctx, `INSERT INTO iap_consents(user_id, kind, version, channel, ref)
		SELECT n.user_id, 'recurring_notice', n.template || ':' || n.template_version, 'server', n.dedupe_key FROM iap_notices n
		WHERE n.kind=$1 AND n.params->>'route' = ANY($2) AND n.created_at > now() - interval '30 days'
			AND NOT EXISTS (SELECT 1 FROM iap_consents c WHERE c.user_id=n.user_id AND c.kind='recurring_notice' AND c.ref=n.dedupe_key)`,
		noticeRenewalUpcoming, routes); err != nil {
		return n, err
	}
	return n, nil
}

// iapBillFailed는 거절된 회차를 센다. 갱신(이미 이용 중)이면 유예를 열고 다음 시도를 정한다. 첫 회차면 구독을 열지 않는다
func (s *Kit) iapBillFailed(ctx context.Context, route iap.Route, orig string, attempt int, stop bool) error {
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.iapBillLockOwner(ctx, tx, route, orig); err != nil {
		return err
	}
	before, err := iapSubBeforeOf(ctx, tx, route, orig)
	if err != nil || !before.found {
		return err
	}
	var (
		productID, planID, env, latest string
		expires                        time.Time
		grace                          *time.Time
		cycle                          int
	)
	if err = tx.QueryRow(ctx, `SELECT s.product_id, s.plan_id, s.env, coalesce(s.latest_transaction_id,''), s.expires_at, s.grace_until, ws.cycle
		FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
		WHERE s.route=$1 AND s.original_id=$2 FOR UPDATE OF ws`, string(route), orig).Scan(&productID, &planID, &env, &latest, &expires, &grace, &cycle); err != nil {
		return err
	}
	var next *time.Time
	if cycle == 1 || before.state != iap.StatePaid {
		// 첫 회차(아직 이용한 적 없음)나 이미 끝난 구독: 다시 걸지 않는다
		if _, err = tx.Exec(ctx, `UPDATE iap_subscriptions SET auto_renew=false, updated_at=now() WHERE route=$1 AND original_id=$2`, string(route), orig); err != nil {
			return err
		}
	} else {
		g := expires.Add(iapBillGrace)
		if grace != nil {
			g = *grace
		}
		if !stop && before.autoRenew {
			t := time.Now().Add(iapBillRetry[attempt-1])
			if t.Before(g) {
				next = &t
			}
		}
		sub := iapSubscription{Route: route, OriginalID: orig, ProductID: productID, PlanID: planID, Env: iap.Env(env), State: iap.StatePaid,
			ExpiresAt: expires, GraceUntil: g, AutoRenew: before.autoRenew, LatestTxnID: latest}
		if _, err = iapUpsertSubscription(ctx, tx, before.user, sub); err != nil {
			return err
		}
		if err = iapNoteSubscriptionChange(ctx, tx, before.user, before, sub, time.Now()); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE iap_web_subscriptions SET retry_count=$3, next_charge_at=$4, updated_at=now() WHERE route=$1 AND original_id=$2`,
		string(route), orig, attempt, next); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// iapBillLockOwner는 구독 주인의 잠금을 잡는다. 결제 전이(iapPayApply)와 같은 순서(사용자 → 구독)로 잠가 교착을 피한다
func (s *Kit) iapBillLockOwner(ctx context.Context, tx pgx.Tx, route iap.Route, orig string) error {
	var owner userID
	err := tx.QueryRow(ctx, `SELECT user_id FROM iap_subscriptions WHERE route=$1 AND original_id=$2`, string(route), orig).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner.none()) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.iapLockUser(ctx, tx, owner)
}

// iapBillEnd는 유예가 끝난 구독을 끝낸다
func (s *Kit) iapBillEnd(ctx context.Context, route iap.Route, orig string) error {
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.iapBillLockOwner(ctx, tx, route, orig); err != nil {
		return err
	}
	before, err := iapSubBeforeOf(ctx, tx, route, orig)
	if err != nil || !before.found {
		return err
	}
	var productID, planID, env, latest string
	var expires time.Time
	if err = tx.QueryRow(ctx, `SELECT product_id, plan_id, env, coalesce(latest_transaction_id,''), expires_at FROM iap_subscriptions WHERE route=$1 AND original_id=$2`,
		string(route), orig).Scan(&productID, &planID, &env, &latest, &expires); err != nil {
		return err
	}
	sub := iapSubscription{Route: route, OriginalID: orig, ProductID: productID, PlanID: planID, Env: iap.Env(env), State: iap.StateInactive,
		ExpiresAt: expires, AutoRenew: false, LatestTxnID: latest}
	if _, err = iapUpsertSubscription(ctx, tx, before.user, sub); err != nil {
		return err
	}
	if err = iapNoteSubscriptionChange(ctx, tx, before.user, before, sub, time.Now()); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE iap_web_subscriptions SET next_charge_at=NULL, updated_at=now() WHERE route=$1 AND original_id=$2`, string(route), orig); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Kit) iapBillList(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	cards, err := iapAdminRows(ctx, s.DB, `SELECT k.id, k.route, k.card_last4 AS "cardLast4", k.card_issuer AS "cardIssuer", k.created_at AS "createdAt",
			EXISTS(SELECT 1 FROM iap_web_subscriptions ws JOIN iap_subscriptions s ON s.route=ws.route AND s.original_id=ws.original_id
				WHERE ws.billing_key_id=k.id AND s.auto_renew) AS "inUse"
		FROM iap_billing_keys k WHERE k.user_id=$1 AND k.deleted_at IS NULL ORDER BY k.id DESC`, user)
	if err != nil {
		return err
	}
	// 웹 구독: 키트가 갱신하는 것(빌링키)과 공급자가 갱신하는 것(Stripe Billing). renewedBy로 나눈다
	var routes []string
	for r := range s.Payments {
		routes = append(routes, string(r))
	}
	subs, err := iapAdminRows(ctx, s.DB, `SELECT s.route, s.original_id AS "originalId", s.product_id AS "productId", s.state, s.expires_at AS "expiresAt",
			s.grace_until AS "graceUntil", s.auto_renew AS "autoRenew", ws.next_charge_at AS "nextChargeAt", ws.billing_key_id AS "cardId", ws.retry_count AS "retries",
			CASE WHEN ws.original_id IS NULL THEN 'provider' ELSE 'kit' END AS "renewedBy"
		FROM iap_subscriptions s LEFT JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
		WHERE s.user_id=$1 AND s.route = ANY($2) AND (s.state='paid' OR s.auto_renew) ORDER BY s.created_at DESC`, user, routes)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"cards": cards, "subscriptions": subs})
	return nil
}

// iapBillAutoRenew는 해지(false)와 해지 취소(true)다
func (s *Kit) iapBillAutoRenew(on bool) handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		user, err := s.user(w, r)
		if err != nil {
			return err
		}
		var body struct {
			OriginalID string `json:"originalId"`
		}
		if err = decode(r, &body); err != nil {
			return err
		}
		ctx := r.Context()
		// 공급자가 갱신하는 구독(갱신 일정 줄이 없음)이면 공급자에 해지를 건다
		var subRoute string
		var kitRenews bool
		err = s.DB.QueryRow(ctx, `SELECT s.route, EXISTS(SELECT 1 FROM iap_web_subscriptions ws WHERE ws.route=s.route AND ws.original_id=s.original_id)
			FROM iap_subscriptions s WHERE s.original_id=$1 AND s.user_id=$2`, body.OriginalID, user).Scan(&subRoute, &kitRenews)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		} else if err != nil {
			return err
		}
		if !kitRenews {
			if _, ok := s.Payments[iap.Route(subRoute)].(iap.SubscriptionProvider); !ok {
				return notFound // 스토어 구독은 스토어에서 해지한다
			}
			ps, err := s.iapProviderSubAutoRenew(ctx, user, iap.Route(subRoute), body.OriginalID, on)
			if err != nil {
				return err
			}
			if on && !ps.AutoRenew {
				return iapSubEnded
			}
			var expires time.Time
			if err = s.DB.QueryRow(ctx, `SELECT expires_at FROM iap_subscriptions WHERE route=$1 AND original_id=$2`, subRoute, body.OriginalID).Scan(&expires); err != nil {
				return err
			}
			writeJSON(w, 200, map[string]any{"originalId": body.OriginalID, "autoRenew": ps.AutoRenew, "expiresAt": expires.UTC().Format(time.RFC3339)})
			return nil
		}
		tx, err := iapBegin(ctx, s.DB)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if err = s.iapLockUser(ctx, tx, user); err != nil {
			return err
		}
		var route, productID, planID, env, latest string
		var expires time.Time
		var grace *time.Time
		var state string
		err = tx.QueryRow(ctx, `SELECT s.route, s.product_id, s.plan_id, s.env, coalesce(s.latest_transaction_id,''), s.expires_at, s.grace_until, s.state
			FROM iap_subscriptions s JOIN iap_web_subscriptions ws ON ws.route=s.route AND ws.original_id=s.original_id
			WHERE s.original_id=$1 AND s.user_id=$2`, body.OriginalID, user).Scan(&route, &productID, &planID, &env, &latest, &expires, &grace, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		} else if err != nil {
			return err
		}
		if on && (state != "paid" || !expires.After(time.Now())) {
			return apiError{409, "iap_subscription_ended", "끝난 구독이에요. 새로 구독해 주세요"}
		}
		before, err := iapSubBeforeOf(ctx, tx, iap.Route(route), body.OriginalID)
		if err != nil {
			return err
		}
		if before.autoRenew != on {
			sub := iapSubscription{Route: iap.Route(route), OriginalID: body.OriginalID, ProductID: productID, PlanID: planID, Env: iap.Env(env),
				State: iap.State(state), ExpiresAt: expires, AutoRenew: on, LatestTxnID: latest}
			if grace != nil {
				sub.GraceUntil = *grace
			}
			if _, err = iapUpsertSubscription(ctx, tx, user, sub); err != nil {
				return err
			}
			if err = iapNoteSubscriptionChange(ctx, tx, user, before, sub, time.Now()); err != nil {
				return err
			}
			var next any
			if on {
				next = expires.Add(-iapBillLead)
			}
			if _, err = tx.Exec(ctx, `UPDATE iap_web_subscriptions SET next_charge_at=$3, updated_at=now() WHERE route=$1 AND original_id=$2`,
				route, body.OriginalID, next); err != nil {
				return err
			}
			if !on {
				if _, err = tx.Exec(ctx, `INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES($1,'cancel','auto_renew_off','web',$2)`,
					user, route+":"+body.OriginalID); err != nil {
					return err
				}
			}
		}
		if err = tx.Commit(ctx); err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"originalId": body.OriginalID, "autoRenew": on, "expiresAt": expires.UTC().Format(time.RFC3339)})
		return nil
	}
}

func (s *Kit) iapBillDeleteCard(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return bad
	}
	ctx := r.Context()
	var route, customerRef, keyID string
	var sealed []byte
	var inUse bool
	err = s.DB.QueryRow(ctx, `SELECT k.route, k.customer_ref, k.key_cipher, k.key_id,
			EXISTS(SELECT 1 FROM iap_web_subscriptions ws JOIN iap_subscriptions s ON s.route=ws.route AND s.original_id=ws.original_id
				WHERE ws.billing_key_id=k.id AND s.auto_renew)
		FROM iap_billing_keys k WHERE k.id=$1 AND k.user_id=$2 AND k.deleted_at IS NULL`, id, user).Scan(&route, &customerRef, &sealed, &keyID, &inUse)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound
	} else if err != nil {
		return err
	}
	if inUse {
		return iapBillInUse
	}
	if b, _, e := s.biller(route); e == nil {
		if key, e := s.billOpen(iap.Route(route), customerRef, sealed, keyID); e == nil {
			callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), iapStoreTimeout)
			e = b.DeleteBillingKey(callCtx, key, customerRef)
			cancel()
			if e != nil {
				log.Printf("iap billing key delete failed: route=%s card=%d err=%v", route, id, e)
				return iapWebProviderDown
			}
		}
	}
	// 암호문은 지운다(빈 값). 줄은 남긴다(지난 회차 결제가 가리킨다)
	if _, err = s.DB.Exec(ctx, `UPDATE iap_billing_keys SET deleted_at=now(), key_cipher='\x' WHERE id=$1 AND deleted_at IS NULL`, id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// iapWebConsent는 앱이 보인 동의 · 고지를 남긴다(spec.md 16.15). 줄을 고치거나 지우지 않는다
func (s *Kit) iapWebConsent(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	var body struct {
		Kind    string `json:"kind"`
		Version string `json:"version"`
		Ref     string `json:"ref"`
		Channel string `json:"channel"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	switch body.Kind {
	case "terms", "recurring_notice", "cancel", "withdrawal":
	default:
		return bad
	}
	if body.Channel == "" {
		body.Channel = "app"
	}
	if (body.Channel != "app" && body.Channel != "web") || body.Version == "" || len(body.Version) > 64 || utf8.RuneCountInString(body.Ref) > 200 {
		return bad
	}
	var id int64
	if err = s.DB.QueryRow(r.Context(), `INSERT INTO iap_consents(user_id, kind, version, channel, ref) VALUES($1,$2,$3,$4,nullif($5,'')) RETURNING id`,
		user, body.Kind, body.Version, body.Channel, body.Ref).Scan(&id); err != nil {
		return err
	}
	writeJSON(w, 201, map[string]any{"id": id})
	return nil
}
