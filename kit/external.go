package iapkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dj258255/iapkit/iap"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// 애플 외부 구매 보고(spec.md 16.20, External Purchase Server API). 앱이 StoreKit 외부 구매 API로 받은 토큰과
// 그 토큰으로 일어난 웹 결제를 애플에 보고한다. 켜는 법: Kit.AppleExternal(iap.AppleExternalFromEnv)과 Kit.ExternalTax.
//   - 토큰: POST /iap/web/apple/tokens {token} → 사용자와 묶어 iap_external_tokens에. 애플 알림(EXTERNAL_PURCHASE_TOKEN)으로 처음 안 토큰은 주인 없이 넣는다
//   - 결제: POST /iap/web/checkout {…, externalPurchaseId} → 결제 줄에 토큰을 적는다. 구독 회차는 첫 결제의 토큰을 따른다
//   - 거래 줄: 정기 처리가 원장 줄(iap_purchases)마다 BUY 줄, 취소 기록(iap_payment_cancels)마다 REFUND 줄을 만든다(iap_external_lines)
//   - 보고: 줄을 토큰마다 묶어 LINE_ITEM 보고를 먼저 적고(iap_external_reports) 보낸다. 거래가 없었던 토큰은 NO_LINE_ITEM,
//     애플만 아는 토큰은 UNRECOGNIZED_TOKEN. 결과를 모르면 같은 requestIdentifier로 받았는지 먼저 묻고 다시 보낸다
//   - 하지 않는 것: 정정 보고(restatement), DUPLICATE_TOKEN, 빌링키 정기 결제(카드 등록 경로)의 토큰 연결

// ExternalTaxInput은 세금을 정할 거래 하나다. 금액은 결제 통화의 milli-units(1 단위 = 1000)
type ExternalTaxInput struct {
	Store       string // 보고할 스토어: "apple" 또는 "google"
	ProductID   string
	Country     string // 결제한 나라(ISO 3166-1 두 글자). 모르면 빈 값
	Currency    string // 결제 통화(ISO 4217)
	AmountMilli int64  // 세금 포함 금액
	At          time.Time
}

// ExternalTax는 앱이 정한 세금과 보고 통화다. 키트는 세율 · 환율을 모른다
type ExternalTax struct {
	// TaxCountry는 세금을 거두는 나라다. 애플은 ISO 3166-1 세 글자(예: ESP), 구글은 사용자 세금 주소의 두 글자(예: KR)
	TaxCountry string
	TaxMilli   int64 // 금액에 든 세금(결제 통화 milli-units)
	// ReportingCurrency는 보고 통화다. 결제 통화가 애플 보고 통화 목록에 있으면 그 통화(환율 없음), 없으면 EUR · USD와 ExchangeRate.
	// 비면 결제 통화
	ReportingCurrency string
	ExchangeRate      float64 // 결제 통화 금액 × 환율 = 보고 통화 금액. 두 통화가 같으면 0
	// AdministrativeArea는 구글 인도(IN) 거래에만 넣는 주 이름(구글 목록). 구글은 보고 통화 · 환율을 쓰지 않는다
	AdministrativeArea string
}

// 애플 보고 통화(reportingCurrency 허용 값)
var appleReportingCurrencies = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`CLP EUR QAR COP VND EGP THB HKD NOK BRL GBP AUD SEK INR BGN ZAR KZT NGN TWD MXN CHF PEN DKK AED ILS KRW
		PHP TZS PKR HUF IDR CNY MYR RUB RON SGD TRY CZK SAR USD NZD PLN JPY CAD`) {
		appleReportingCurrencies[c] = true
	}
}

const (
	iapExternalBatch      = 50
	iapExternalIdleMax    = 20                 // 한 사용자가 결제 없이 쌓아 둘 수 있는 보고 전 토큰
	iapExternalMaxLines   = 100                // 보고 한 건에 담는 줄
	iapExternalNoSale     = 7 * 24 * time.Hour // 거래 없이 이만큼 지난 토큰은 NO_LINE_ITEM(애플은 10일 뒤 UNREPORTED 알림을 보낸다)
	iapExternalUnknownAge = 24 * time.Hour     // 알림으로만 안 토큰을 앱이 보내 줄 때까지 기다리는 시간
	iapExternalMaxBackoff = 6 * time.Hour
)

var (
	iapExternalOff   = apiError{404, "iap_external_off", "외부 구매 보고를 쓰지 않아요"}
	iapExternalBad   = apiError{400, "iap_external_token", "외부 구매 토큰을 읽지 못했어요"}
	iapExternalTaken = apiError{409, "iap_external_token_taken", "다른 계정의 외부 구매 토큰이에요"}
)

func (s *Kit) routeExternal(m *http.ServeMux) {
	if s.AppleExternal == nil {
		return
	}
	m.HandleFunc("POST /iap/web/apple/tokens", s.wrap(s.needs(ModuleWebPayments, s.iapExternalToken)))
	m.HandleFunc("GET /admin/iap/web/apple/reports", s.wrap(s.needs(ModuleWebPayments, s.iapAdminExternalReports)))
	m.HandleFunc("POST /admin/iap/web/apple/reports/{id}/requeue", s.wrap(s.needs(ModuleWebPayments, s.iapAdminExternalRequeue)))
}

// iapAdminExternalReports는 보고 목록이다(운영자). ?state=pending|accepted|rejected|requeued, 최근 것부터 100건
func (s *Kit) iapAdminExternalReports(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	state := r.URL.Query().Get("state")
	rows, err := s.DB.Query(r.Context(), `SELECT request_id::text, external_purchase_id, status, state, attempts, coalesce(last_error,''),
			created_at, accepted_at, (SELECT count(*) FROM iap_external_lines l WHERE l.request_id=x.request_id)
		FROM iap_external_reports x WHERE $1='' OR state=$1 ORDER BY created_at DESC LIMIT 100`, state)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, token, status, st, lastErr string
		var attempts, lines int
		var created time.Time
		var accepted *time.Time
		if err = rows.Scan(&id, &token, &status, &st, &attempts, &lastErr, &created, &accepted, &lines); err != nil {
			return err
		}
		out = append(out, map[string]any{"requestId": id, "externalPurchaseId": token, "status": status, "state": st, "attempts": attempts,
			"lastError": lastErr, "createdAt": created, "acceptedAt": accepted, "lines": lines})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"reports": out})
	return nil
}

// iapAdminExternalRequeue는 애플이 거절한 보고를 다시 보낼 수 있게 푼다(운영자). 보고는 requeued로 닫고,
// 줄은 다음 정기 처리가 새 요청 ID로 다시 묶는다. rebuild면 줄을 지워 지금의 ExternalTax로 다시 만든다
// (다른 보고의 줄이 가리키는 줄이 있으면 409). 거래 없음 · 모르는 토큰 보고는 토큰을 열어 다시 판단하게 한다
func (s *Kit) iapAdminExternalRequeue(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	var body struct {
		Rebuild bool `json:"rebuild"`
	}
	if err := decode(r, &body); err != nil {
		return err
	}
	id := r.PathValue("id")
	ctx := r.Context()
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var token, state, status string
	err = tx.QueryRow(ctx, `SELECT external_purchase_id, state, status FROM iap_external_reports WHERE request_id::text=$1 FOR UPDATE`, id).Scan(&token, &state, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound
	} else if err != nil {
		return err
	}
	if state != "rejected" {
		return apiError{409, "iap_external_not_rejected", "거절된 보고만 다시 보낼 수 있어요"}
	}
	if body.Rebuild {
		var used bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM iap_external_lines o JOIN iap_external_lines l ON o.reference_line_id=l.line_item_id
			WHERE l.request_id::text=$1 AND o.request_id IS DISTINCT FROM l.request_id)`, id).Scan(&used); err != nil {
			return err
		}
		if used {
			return apiError{409, "iap_external_line_referenced", "다른 보고의 줄이 이 보고의 줄을 가리켜 다시 만들 수 없어요"}
		}
		_, err = tx.Exec(ctx, `DELETE FROM iap_external_lines WHERE request_id::text=$1`, id)
	} else {
		_, err = tx.Exec(ctx, `UPDATE iap_external_lines SET request_id=NULL WHERE request_id::text=$1`, id)
	}
	if err != nil {
		return err
	}
	if status != iap.ExternalReportLineItem {
		if _, err = tx.Exec(ctx, `UPDATE iap_external_tokens SET report_state='open', updated_at=now() WHERE external_purchase_id=$1`, token); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE iap_external_reports SET state='requeued' WHERE request_id::text=$1`, id); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"requestId": id, "state": "requeued"})
	return nil
}

// iapExternalToken: POST /iap/web/apple/tokens {token} → {externalPurchaseId, tokenType, expiresAt}. 같은 토큰을 다시 보내도 된다
func (s *Kit) iapExternalToken(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	var body struct {
		Token string `json:"token"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	t, err := iap.DecodeExternalPurchaseToken(body.Token)
	if err != nil || t.BundleID != s.AppleExternal.BundleID() || t.CreatedAt.After(time.Now().Add(time.Hour)) {
		return iapExternalBad
	}
	// 토큰은 서명이 없고 애플에 물어볼 길도 없다. 지어낸 토큰을 쏟아부어 거절 보고 · 경보를 넘치게 하지 못하게
	// 제출 속도와, 결제가 걸리지 않은 채 보고를 기다리는 토큰 수를 묶는다
	ctx := r.Context()
	if ok, err := s.iapAllow(ctx, user); err != nil {
		return err
	} else if !ok {
		return iapTooMany
	}
	// 세기와 넣기를 사용자마다 한 줄로 세운다(동시 요청이 상한을 넘지 않게)
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('iapkit.external:' || $1, 0))`, user.String()); err != nil {
		return err
	}
	var idle int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM iap_external_tokens t WHERE t.user_id=$1 AND t.report_state='open' AND t.external_purchase_id<>$2
		AND NOT EXISTS (SELECT 1 FROM iap_payments p WHERE p.external_purchase_id=t.external_purchase_id)`, user, t.ExternalPurchaseID).Scan(&idle); err != nil {
		return err
	}
	if idle >= iapExternalIdleMax {
		return apiError{429, "iap_external_too_many", "외부 구매 토큰이 너무 많아요. 잠시 뒤 다시 해 주세요"}
	}
	var owner userID
	err = tx.QueryRow(ctx, `INSERT INTO iap_external_tokens(external_purchase_id, user_id, env, token_type, token_created_at, token_expires_at, source)
		VALUES($1,$2,$3,nullif($4,''),$5,$6,'app')
		ON CONFLICT (external_purchase_id) DO UPDATE SET user_id=coalesce(iap_external_tokens.user_id, EXCLUDED.user_id),
			-- 알림으로 먼저 안 토큰을 앱이 가져가면 앱 토큰이다(거래가 없으면 NO_LINE_ITEM으로 보고한다)
			source=CASE WHEN iap_external_tokens.user_id IS NULL THEN 'app' ELSE iap_external_tokens.source END, updated_at=now()
		RETURNING user_id`, t.ExternalPurchaseID, user, string(t.Env()), t.TokenType, t.CreatedAt, iapNullTime(t.ExpiresAt)).Scan(&owner)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if owner != user {
		return iapExternalTaken
	}
	out := map[string]any{"externalPurchaseId": t.ExternalPurchaseID, "tokenType": t.TokenType}
	if !t.ExpiresAt.IsZero() {
		out["expiresAt"] = t.ExpiresAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, 200, out)
	return nil
}

// iapExternalCheck는 결제창에 붙일 토큰이 이 사용자의 것이고 쓸 수 있는지 본다(트랜잭션 안에서)
func (s *Kit) iapExternalCheck(ctx context.Context, tx pgx.Tx, user userID, id string, env iap.Env) error {
	if s.AppleExternal == nil {
		return iapExternalOff
	}
	var owner userID
	var tokEnv, reported string
	var expires *time.Time
	err := tx.QueryRow(ctx, `SELECT user_id, env, token_expires_at, report_state FROM iap_external_tokens WHERE external_purchase_id=$1 FOR SHARE`, id).
		Scan(&owner, &tokEnv, &expires, &reported)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return iapExternalBad // 앱이 토큰을 먼저 보내야 한다
	case err != nil:
		return err
	case owner != user:
		return iapExternalTaken
	case tokEnv != string(env):
		return iapExternalBad // 샌드박스 토큰으로 운영 결제(또는 반대)
	case expires != nil && !expires.After(time.Now()):
		return apiError{409, "iap_external_token_expired", "외부 구매 토큰이 만료됐어요. 앱에서 다시 받아 주세요"}
	case reported != "open":
		// 거래 없음 · 모르는 토큰으로 이미 보고했다. 같은 토큰에 거래를 더 보고하지 않는다
		return apiError{409, "iap_external_token_expired", "외부 구매 토큰을 다시 받아 주세요"}
	}
	return nil
}

// iapExternalNoticed는 애플 알림으로 받은 토큰을 넣는다. 이미 있으면 그대로 둔다(정기 처리가 보고한다)
func (s *Kit) iapExternalNoticed(ctx context.Context, t iap.ExternalPurchaseToken) (string, error) {
	if s.AppleExternal == nil {
		return "외부 구매 보고 꺼짐", nil
	}
	if on, err := s.moduleOn(ctx, ModuleWebPayments); err != nil || !on {
		return "web 모듈 없음", err
	}
	_, err := s.DB.Exec(ctx, `INSERT INTO iap_external_tokens(external_purchase_id, env, token_type, token_created_at, token_expires_at, source)
		VALUES($1,$2,nullif($3,''),$4,$5,'notification') ON CONFLICT (external_purchase_id) DO NOTHING`,
		t.ExternalPurchaseID, string(t.Env()), t.TokenType, t.CreatedAt, iapNullTime(t.ExpiresAt))
	return "", err
}

// iapExternalNotice는 외부 구매 토큰 알림의 토큰을 적고 알림을 닫는다. 여러 번 불러도 된다
func (s *Kit) iapExternalNotice(ctx context.Context, route iap.Route, n iap.Notice) error {
	note, err := s.iapExternalNoticed(ctx, *n.ExternalToken)
	if err != nil {
		return err
	}
	result := "processed"
	if note != "" {
		result = "ignored"
	}
	return iapFinishNotification(ctx, s.DB, route, n.ID, result, note)
}

// iapExternalSweep은 정기 처리의 한 단계다: 거래 줄을 만들고, 보고를 적고, 보낸다
func (s *Kit) iapExternalSweep(ctx context.Context, over func(context.Context) bool) (int, error) {
	if s.AppleExternal == nil {
		return 0, nil
	}
	var errs []error
	n := 0
	if s.ExternalTax != nil {
		k, err := s.iapExternalBuyLines(ctx, over)
		n += k
		errs = append(errs, err)
		k, err = s.iapExternalRefundLines(ctx, over)
		n += k
		errs = append(errs, err)
	}
	errs = append(errs, s.iapExternalQueue(ctx))
	k, err := s.iapExternalSend(ctx, over)
	return n + k, errors.Join(append(errs, err)...)
}

type iapExternalLedger struct {
	id                     int64
	route, txn, orig       string
	productID, kind        string
	priceMilli             int64
	currency, country      string
	at                     time.Time
	periodStart, periodEnd *time.Time
	token                  string
}

// iapExternalBuyLines는 토큰으로 일어난 원장 줄마다 BUY 줄을 만든다
func (s *Kit) iapExternalBuyLines(ctx context.Context, over func(context.Context) bool) (int, error) {
	routes := s.iapPayRoutes()
	n, after := 0, int64(math.MinInt64)
	var errs []error
	// 계속 실패하는 줄(가격이나 세금을 모르는 줄)이 한 묶음을 채워도 뒤의 줄을 막지 않게, 만든 줄이 한 묶음이 될 때까지 넘겨 본다
pages:
	for n < iapExternalBatch {
		rows, err := s.DB.Query(ctx, `SELECT pu.id, pu.route, pu.transaction_id, pu.original_id, pu.product_id, pu.kind, coalesce(pu.price_milli,0),
				coalesce(pu.currency,''), coalesce(pu.country,''), pu.purchased_at, pu.service_period_start, pu.service_period_end, tok.external_purchase_id
			FROM iap_purchases pu
			JOIN LATERAL (SELECT p.external_purchase_id FROM iap_payments p
				WHERE p.route=pu.route AND p.external_purchase_id IS NOT NULL AND (p.purchase_id=pu.id OR p.subscription_id=pu.original_id)
				ORDER BY p.id LIMIT 1) tok ON true
			WHERE pu.route = ANY($1) AND NOT EXISTS (SELECT 1 FROM iap_external_lines l WHERE l.purchase_id=pu.id)
			AND pu.id > $3 ORDER BY pu.id LIMIT $2`, routes, iapExternalBatch, after)
		if err != nil {
			return n, err
		}
		var todo []iapExternalLedger
		for rows.Next() {
			var l iapExternalLedger
			if err = rows.Scan(&l.id, &l.route, &l.txn, &l.orig, &l.productID, &l.kind, &l.priceMilli, &l.currency, &l.country, &l.at,
				&l.periodStart, &l.periodEnd, &l.token); err != nil {
				rows.Close()
				return n, err
			}
			todo = append(todo, l)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return n, err
		}
		for _, l := range todo {
			if over(ctx) {
				break pages
			}
			after = l.id
			made, err := s.iapExternalBuyLine(ctx, l)
			if err != nil {
				log.Printf("iap external buy line: purchase=%d err=%v", l.id, err)
				errs = append(errs, err)
				continue
			}
			if made {
				n++
			}
		}
		if len(todo) < iapExternalBatch {
			break
		}
	}
	if len(errs) > 0 {
		s.alert(fmt.Sprintf("apple external purchase lines failed: %d (first: %v)", len(errs), errs[0]))
	}
	return n, nil
}

func (s *Kit) iapPayRoutes() []string {
	var out []string
	for r := range s.Payments {
		out = append(out, string(r))
	}
	return out
}

func (s *Kit) iapExternalBuyLine(ctx context.Context, l iapExternalLedger) (bool, error) {
	if l.priceMilli <= 0 || l.currency == "" {
		return false, fmt.Errorf("purchase %d has no price", l.id)
	}
	tax, err := s.ExternalTax(ctx, ExternalTaxInput{Store: "apple", ProductID: l.productID, Country: l.country, Currency: l.currency, AmountMilli: l.priceMilli, At: l.at})
	if err != nil {
		return false, err
	}
	item, err := iapExternalAmounts(l.currency, l.priceMilli, tax)
	if err != nil {
		return false, err
	}
	item.LineItemID = uuid.NewString()
	item.CreationDate = l.at.UnixMilli()
	item.EventType = "BUY"
	item.ProductIdentifier = l.productID
	item.Quantity = 1
	item.ProductType = "ONE_TIME_BUY"

	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var ref *string
	if l.kind == string(iap.KindSubscription) {
		item.ProductType = "SUBSCRIPTION"
		// 이 구독의 앞선 원장 줄이 줄을 아직 못 만들었으면 기다린다(구독 시작이 먼저 나가야 갱신이 가리킬 수 있다)
		var waiting bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM iap_purchases pu WHERE pu.route=$1 AND pu.original_id=$2 AND pu.id < $3
			AND NOT EXISTS (SELECT 1 FROM iap_external_lines l WHERE l.purchase_id=pu.id))`, l.route, l.orig, l.id).Scan(&waiting); err != nil {
			return false, err
		}
		if waiting {
			return false, nil
		}
		var startID string
		var startAt time.Time
		// 원장 줄을 JOIN하지 않는다: 탈퇴한 사용자의 구독 시작 원장 줄은 보관 정리로 옮겨졌을 수 있다(#146)
		err = tx.QueryRow(ctx, `SELECT line_item_id::text, (body->>'subscriptionStartDate')::bigint FROM iap_external_lines
			WHERE route=$1 AND original_id=$2 AND event_type='BUY' ORDER BY purchase_id LIMIT 1`, l.route, l.orig).Scan(&startID, iapMilliTime{&startAt})
		start, end := l.at, l.at
		if l.periodStart != nil && l.periodEnd != nil {
			start, end = *l.periodStart, *l.periodEnd
		}
		item.SubscriptionStartDate, item.SubscriptionEndDate = start.UnixMilli(), end.UnixMilli()
		days := int32(0)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			item.SubscriptionEvent = "SUBSCRIPTION_START"
		case err != nil:
			return false, err
		default:
			// 갱신: 구독 시작부터 이번 기간 시작까지 돈을 낸 날 수(무료 기간은 다루지 않는다)
			item.SubscriptionEvent, item.ReferenceLineItemID, ref = "RENEWAL", startID, &startID
			days = int32(math.Round(start.Sub(startAt).Hours() / 24))
		}
		item.SubscriptionDaysOfPaidService = &days
	}
	body, err := json.Marshal(item)
	if err != nil {
		return false, err
	}
	var orig *string
	if l.kind == string(iap.KindSubscription) {
		orig = &l.orig
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iap_external_lines(line_item_id, external_purchase_id, event_type, purchase_id, route, original_id, reference_line_id, body)
		VALUES($1,$2,'BUY',$3,$4,$5,$6::uuid,$7) ON CONFLICT DO NOTHING`, item.LineItemID, l.token, l.id, l.route, orig, ref, body); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// iapMilliTime은 UNIX 밀리초 칸을 time.Time으로 읽는다
type iapMilliTime struct{ t *time.Time }

func (m iapMilliTime) Scan(v any) error {
	switch x := v.(type) {
	case int64:
		*m.t = time.UnixMilli(x)
	case nil:
		*m.t = time.Time{}
	default:
		return fmt.Errorf("iapMilliTime: %T", v)
	}
	return nil
}

// iapExternalAmounts는 세금 포함 금액과 앱이 준 세금으로 보고 통화의 금액 칸을 채운다.
// 애플 규칙: 포함 = 제외 + 세금. 결제 통화가 보고 통화 목록에 있으면 그 통화로, 없으면 EUR · USD와 환율
func iapExternalAmounts(currency string, inclMilli int64, t ExternalTax) (iap.ExternalLineItem, error) {
	var item iap.ExternalLineItem
	if len(t.TaxCountry) != 3 || t.TaxMilli < 0 || t.TaxMilli > inclMilli {
		return item, fmt.Errorf("external tax: bad tax %+v", t)
	}
	rc := strings.ToUpper(t.ReportingCurrency)
	if rc == "" {
		rc = currency
	}
	switch {
	case rc == currency:
		if !appleReportingCurrencies[currency] {
			return item, fmt.Errorf("external tax: %s is not an Apple reporting currency, use EUR or USD with a rate", currency)
		}
	case appleReportingCurrencies[currency]:
		return item, fmt.Errorf("external tax: report %s in %s itself", currency, currency)
	case rc != "EUR" && rc != "USD":
		return item, fmt.Errorf("external tax: reporting currency %s must be EUR or USD", rc)
	case !(t.ExchangeRate > 0):
		return item, fmt.Errorf("external tax: exchange rate required for %s → %s", currency, rc)
	}
	incl, tax := inclMilli, t.TaxMilli
	if rc != currency {
		incl, tax = int64(math.Round(float64(inclMilli)*t.ExchangeRate)), int64(math.Round(float64(t.TaxMilli)*t.ExchangeRate))
		item.ExchangeRate = t.ExchangeRate
	}
	item.AmountTaxInclusive, item.TaxAmount, item.AmountTaxExclusive = incl, tax, incl-tax
	item.NetAmountTaxExclusive = item.AmountTaxExclusive
	item.TaxCountry, item.PricingCurrency, item.ReportingCurrency = strings.ToUpper(t.TaxCountry), currency, rc
	return item, nil
}

// iapExternalRefundLines는 BUY 줄이 있는 결제의 취소 기록마다 REFUND 줄을 만든다. 금액 · 세금은 원래 줄에서 비율로 나눈다
func (s *Kit) iapExternalRefundLines(ctx context.Context, over func(context.Context) bool) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT c.id, c.amount, c.canceled_at, p.amount, b.line_item_id::text, b.external_purchase_id, b.body
		FROM iap_payment_cancels c JOIN iap_payments p ON p.id=c.payment_id
		JOIN iap_external_lines b ON b.purchase_id=p.purchase_id AND b.event_type='BUY'
		WHERE NOT EXISTS (SELECT 1 FROM iap_external_lines r WHERE r.cancel_id=c.id)
		ORDER BY c.id LIMIT $1`, iapExternalBatch)
	if err != nil {
		return 0, err
	}
	type refund struct {
		id, amount, paid int64
		at               time.Time
		buyID, token     string
		buy              iap.ExternalLineItem
	}
	var todo []refund
	for rows.Next() {
		var r refund
		var raw []byte
		if err = rows.Scan(&r.id, &r.amount, &r.at, &r.paid, &r.buyID, &r.token, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		if err = json.Unmarshal(raw, &r.buy); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, r)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range todo {
		if over(ctx) {
			break
		}
		b := r.buy
		item := iap.ExternalLineItem{LineItemID: uuid.NewString(), CreationDate: r.at.UnixMilli(), EventType: "REFUND",
			TaxCountry: b.TaxCountry, PricingCurrency: b.PricingCurrency, ReportingCurrency: b.ReportingCurrency, ExchangeRate: b.ExchangeRate,
			ReferenceLineItemID: r.buyID}
		share := func(v int64) int64 { return int64(math.Round(float64(v) * float64(r.amount) / float64(r.paid))) }
		item.AmountTaxInclusive, item.TaxAmount = share(b.AmountTaxInclusive), share(b.TaxAmount)
		item.AmountTaxExclusive = item.AmountTaxInclusive - item.TaxAmount
		tx, err := iapBegin(ctx, s.DB)
		if err != nil {
			return n, err
		}
		// 원래 구매에서 지금까지(이번 포함) 환불한 세금 제외 금액을 뺀 값
		var refunded int64
		if err = tx.QueryRow(ctx, `SELECT coalesce(sum((body->>'amountTaxExclusive')::bigint),0) FROM iap_external_lines
			WHERE reference_line_id=$1::uuid AND event_type='REFUND'`, r.buyID).Scan(&refunded); err != nil {
			tx.Rollback(ctx)
			return n, err
		}
		item.NetAmountTaxExclusive = b.AmountTaxExclusive - refunded - item.AmountTaxExclusive
		body, _ := json.Marshal(item)
		if _, err = tx.Exec(ctx, `INSERT INTO iap_external_lines(line_item_id, external_purchase_id, event_type, cancel_id, reference_line_id, body)
			VALUES($1,$2,'REFUND',$3,$4::uuid,$5) ON CONFLICT DO NOTHING`, item.LineItemID, r.token, r.id, r.buyID, body); err != nil {
			tx.Rollback(ctx)
			return n, err
		}
		if err = tx.Commit(ctx); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// iapExternalQueue는 보낼 보고를 적는다: 보내지 않은 줄(LINE_ITEM), 거래 없이 지난 토큰(NO_LINE_ITEM), 애플만 아는 토큰(UNRECOGNIZED_TOKEN)
func (s *Kit) iapExternalQueue(ctx context.Context) error {
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// 1. 줄 보고: 토큰마다 한 건, 줄은 오래된 것부터 iapExternalMaxLines개까지
	rows, err := tx.Query(ctx, `SELECT DISTINCT external_purchase_id FROM iap_external_lines WHERE request_id IS NULL LIMIT $1`, iapExternalBatch)
	if err != nil {
		return err
	}
	var tokens []string
	for rows.Next() {
		var t string
		if err = rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tokens = append(tokens, t)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, t := range tokens {
		req := uuid.NewString()
		var items []json.RawMessage
		if _, err = tx.Exec(ctx, `WITH picked AS (
				SELECT line_item_id FROM iap_external_lines WHERE external_purchase_id=$1 AND request_id IS NULL
				ORDER BY created_at, line_item_id LIMIT $3 FOR UPDATE)
			UPDATE iap_external_lines l SET request_id=$2::uuid FROM picked WHERE l.line_item_id=picked.line_item_id`,
			t, req, iapExternalMaxLines); err != nil {
			return err
		}
		if err = func() error {
			r, err := tx.Query(ctx, `SELECT body FROM iap_external_lines WHERE request_id=$1::uuid ORDER BY created_at, line_item_id`, req)
			if err != nil {
				return err
			}
			defer r.Close()
			for r.Next() {
				var b json.RawMessage
				if err = r.Scan(&b); err != nil {
					return err
				}
				items = append(items, b)
			}
			return r.Err()
		}(); err != nil {
			return err
		}
		if len(items) == 0 {
			continue
		}
		body, _ := json.Marshal(map[string]any{"requestIdentifier": req, "externalPurchaseId": t, "status": iap.ExternalReportLineItem, "lineItems": items})
		if _, err = tx.Exec(ctx, `INSERT INTO iap_external_reports(request_id, external_purchase_id, status, body) VALUES($1::uuid,$2,$3,$4)`,
			req, t, iap.ExternalReportLineItem, body); err != nil {
			return err
		}
	}
	// 2. 거래 없음: 앱이 보낸 토큰인데 결제가 끝나지 않았고(진행 중 · 끝난 결제 없음) 줄도 없이 기한(커스텀 링크는 만료, 그 밖은 7일)이 지났다
	// 3. 모르는 토큰: 애플 알림으로만 알았고 하루가 지나도 앱이 보내지 않았다
	if err = s.iapExternalQueueStatus(ctx, tx, iap.ExternalReportNoLineItem, "no_line_item", `t.source='app' AND
		coalesce(t.token_expires_at, t.token_created_at + make_interval(secs => $1)) <= now()`, iapExternalNoSale.Seconds()); err != nil {
		return err
	}
	if err = s.iapExternalQueueStatus(ctx, tx, iap.ExternalReportUnrecognizedToken, "unrecognized", `t.source='notification' AND t.user_id IS NULL AND
		t.created_at <= now() - make_interval(secs => $1)`, iapExternalUnknownAge.Seconds()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Kit) iapExternalQueueStatus(ctx context.Context, tx pgx.Tx, status, state, where string, arg any) error {
	rows, err := tx.Query(ctx, `SELECT t.external_purchase_id FROM iap_external_tokens t
		WHERE t.report_state='open' AND `+where+`
			AND NOT EXISTS (SELECT 1 FROM iap_external_lines l WHERE l.external_purchase_id=t.external_purchase_id)
			AND NOT EXISTS (SELECT 1 FROM iap_payments p WHERE p.external_purchase_id=t.external_purchase_id
				AND p.state NOT IN ('failed','expired','conflicted'))
		ORDER BY t.created_at LIMIT `+fmt.Sprint(iapExternalBatch)+` FOR UPDATE OF t SKIP LOCKED`, arg)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		req := uuid.NewString()
		body, _ := json.Marshal(iap.ExternalReport{RequestIdentifier: req, ExternalPurchaseID: id, Status: status})
		if _, err = tx.Exec(ctx, `INSERT INTO iap_external_reports(request_id, external_purchase_id, status, body) VALUES($1::uuid,$2,$3,$4)`,
			req, id, status, body); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE iap_external_tokens SET report_state=$2, updated_at=now() WHERE external_purchase_id=$1`, id, state); err != nil {
			return err
		}
	}
	return nil
}

// iapExternalSend는 때가 된 보고를 보낸다. 한 번 시도한 보고는 받았는지 먼저 묻는다(같은 보고를 두 번 보내면 애플이 400을 준다)
func (s *Kit) iapExternalSend(ctx context.Context, over func(context.Context) bool) (int, error) {
	rows, err := s.DB.Query(ctx, `SELECT request_id::text, external_purchase_id, body, attempts FROM iap_external_reports
		WHERE state='pending' AND next_try_at <= now() ORDER BY created_at LIMIT $1`, iapExternalBatch)
	if err != nil {
		return 0, err
	}
	type pending struct {
		id, token string
		body      []byte
		attempts  int
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if err = rows.Scan(&p.id, &p.token, &p.body, &p.attempts); err != nil {
			rows.Close()
			return 0, err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, p := range todo {
		if over(ctx) {
			break
		}
		var report iap.ExternalReport
		if err = json.Unmarshal(p.body, &report); err != nil {
			return n, err
		}
		sandbox := strings.HasPrefix(p.token, "SANDBOX")
		// 보내기 전에 시도를 먼저 적는다. 보낸 뒤 적지 못하고 꺼져도 다음 바퀴가 조회부터 해서
		// 애플이 이미 받은 보고를 같은 요청 ID로 다시 보내지 않는다(중복은 400이라 거절로 잘못 닫힌다)
		wait := min(time.Duration(1<<min(p.attempts, 20))*time.Minute, iapExternalMaxBackoff)
		tag, err := s.DB.Exec(ctx, `UPDATE iap_external_reports SET attempts=attempts+1, next_try_at=now()+make_interval(secs => $3)
			WHERE request_id=$1::uuid AND state='pending' AND attempts=$2`, p.id, p.attempts, wait.Seconds())
		if err != nil {
			return n, err
		}
		if tag.RowsAffected() == 0 {
			continue // 다른 처리가 먼저 집었다
		}
		callCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
		err = iap.ErrExternalReportNotFound
		if p.attempts > 0 {
			err = s.AppleExternal.Get(callCtx, p.id, sandbox)
		}
		if errors.Is(err, iap.ErrExternalReportNotFound) {
			err = s.AppleExternal.Send(callCtx, report)
			var pe *iap.PaymentError
			if errors.As(err, &pe) {
				// 400은 하나도 받지 않았다는 뜻이지만, 앞서 받은 같은 요청 ID의 중복일 수도 있어 한 번 더 묻는다
				if gerr := s.AppleExternal.Get(callCtx, p.id, sandbox); gerr == nil {
					err = nil
				} else if !errors.Is(gerr, iap.ErrExternalReportNotFound) {
					err = gerr // 모름: 다음 바퀴가 다시 묻는다
				}
			}
		}
		cancel()
		// 결과는 정기 처리 마감과 상관없이 적는다
		dbCtx := context.WithoutCancel(ctx)
		var pe *iap.PaymentError
		switch {
		case err == nil:
			_, err = s.DB.Exec(dbCtx, `UPDATE iap_external_reports SET state='accepted', accepted_at=now(), last_error=NULL WHERE request_id=$1::uuid`, p.id)
			n++
		case errors.As(err, &pe):
			// 애플이 보고를 하나도 받지 않았다. 운영자가 고쳐 다시 보낸다(POST /admin/iap/web/apple/reports/{id}/requeue)
			s.alert(fmt.Sprintf("apple external purchase report rejected: request=%s token=%s code=%s %s", p.id, p.token, pe.Code, pe.Message))
			_, err = s.DB.Exec(dbCtx, `UPDATE iap_external_reports SET state='rejected', last_error=$2 WHERE request_id=$1::uuid`,
				p.id, iapTrim(pe.Code+" "+pe.Message, 500))
		default:
			log.Printf("iap external report: request=%s err=%v", p.id, err)
			_, err = s.DB.Exec(dbCtx, `UPDATE iap_external_reports SET last_error=$2 WHERE request_id=$1::uuid`, p.id, iapTrim(err.Error(), 500))
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// iapTrim은 n바이트 안으로 자른다. UTF-8 글자 중간에서 자르지 않는다(깨진 글자는 TEXT 칸에 들어가지 않는다)
func iapTrim(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
