package iapkit

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dj258255/iapkit/iap"
)

// 문의 응대용 운영자 경로(이슈 #51). 운영 DB를 직접 열지 않고 한 사용자의 결제 기록을 보고, 거래 한 건을 스토어에 다시 물어 맞춘다.
// 운영자 토큰이 없으면 없는 경로처럼 답한다(iapAdminStats와 같다).
//   - 구매 토큰과 거래 ID는 내보내지 않는다. 구매 토큰은 그 자체가 구매 증거다. 줄은 번호(id)로 가리킨다.
//   - 손으로 권한을 주거나 뺏는 길은 없다. 다시 묻기는 알림을 받았을 때와 같은 함수를 부르므로 결과는 스토어의 답이다.

// iapAdminRows는 쿼리 결과를 칸 이름 그대로의 JSON으로 만든다. 줄이 없으면 빈 목록이다
func iapAdminRows(ctx context.Context, q dbtx, sql string, args ...any) ([]map[string]any, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToMap)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out, nil
}

// iapAdminUser는 한 사용자의 거래, 구독, 받은 알림, 보낸 고지를 준다. GET /admin/iap/users/{id}
// 샌드박스 줄도 보인다(env로 구분). 알림은 최근 50건이다.
// 알림의 오류 문구는 내보내지 않고 오류가 있었는지(has_error)만 준다. 오류 문구에 애플 거래 ID가 들어 있다(자세한 것은 서버 로그)
func (s *Kit) iapAdminUser(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.usersConfig()
	if err != nil {
		return err
	}
	user, ok := cfg.parseUser(r.PathValue("id"))
	if !ok {
		return bad
	}
	ctx := r.Context()
	out := map[string]any{"userId": user.jsonValue()}
	for name, sql := range map[string]string{
		"purchases": `SELECT id, route, product_id, kind, env, state, target, over_cap, purchased_at, revoked_at, refund_milli_percent, confirmed_at,
				refund_requested_at, refund_attempts, currency, price_milli
			FROM iap_purchases WHERE user_id=$1 ORDER BY purchased_at DESC, id DESC LIMIT 200`,
		"subscriptions": `SELECT id, route, product_id, plan_id, env, state, expires_at, grace_until, auto_renew, updated_at
			FROM iap_subscriptions WHERE user_id=$1 ORDER BY expires_at DESC`,
		"notifications": `SELECT n.id, n.route, n.kind, n.result, (coalesce(n.error,'') <> '') AS has_error, n.attempts, n.received_at, n.processed_at
			FROM iap_notifications n
			WHERE (n.route, n.original_id) IN (SELECT route, original_id FROM iap_subscriptions WHERE user_id=$1)
			   OR (n.route, n.target_id) IN (SELECT route, transaction_id FROM iap_purchases WHERE user_id=$1)
			ORDER BY n.received_at DESC LIMIT 50`,
		"notices": `SELECT kind, template, env, created_at, read_at FROM iap_notices WHERE user_id=$1 ORDER BY created_at DESC LIMIT 100`,
		"grants":  `SELECT ` + iapGrantCols + `, (` + iapGrantActive + `) AS active FROM iap_grants g WHERE g.user_id=$1 ORDER BY g.created_at DESC, g.id DESC LIMIT 100`,
	} {
		rows, err := iapAdminRows(ctx, s.DB, sql, user)
		if err != nil {
			return err
		}
		out[name] = rows
	}
	writeJSON(w, 200, out)
	return nil
}

// iapAdminResync는 원장의 거래 한 줄을 스토어에 다시 묻고 그 답으로 맞춘다. POST /admin/iap/purchases/{id}/resync
// 쓰는 때: 환불받았는데 권한이 남았다, 구독 상태가 스토어와 다르다는 문의(세팅 가이드 12-3).
// 구독의 거래면 그 구독 1건을, 한 번 사는 상품이면 그 거래를 묻는다. 알림 처리와 같은 함수라서 스토어가 말한 것만 반영된다.
// 응답: {"result": 처리 메모, "purchase": 맞춘 뒤의 그 줄}. 스토어 조회가 실패하면 502다(바뀐 것 없음)
func (s *Kit) iapAdminResync(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return bad
	}
	ctx := r.Context()
	var route, kind, key, original string
	err = s.DB.QueryRow(ctx, `SELECT route, kind, transaction_id, original_id FROM iap_purchases WHERE id=$1`, id).Scan(&route, &kind, &key, &original)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	store, ok := s.IAP[iap.Route(route)]
	if !ok {
		return keyedError{409, "iap_store_off", "iap_store_off"}
	}
	var note string
	if kind == string(iap.KindSubscription) {
		note, err = s.iapSyncSubscription(ctx, store, original)
		// 애플은 거래마다 환불 여부와 비율을 알려 준다. 구독 상태만 물으면 지난 회차의 환불(일부 환불의 비율 포함)은 고쳐지지 않는다
		if err == nil && route == string(iap.RouteApple) {
			var tx string
			if tx, err = s.iapSyncPurchase(ctx, store, iap.Ref{Kind: iap.KindSubscription, ID: key}); err == nil {
				note += ". 거래: " + tx
			}
		}
	} else {
		note, err = s.iapSyncPurchase(ctx, store, iap.Ref{Kind: iap.KindProduct, ID: key})
	}
	// 언제 무엇을 다시 물었는지는 서버 로그에 남는다(운영자 토큰이 하나라 누구인지는 문의 기록 시트로 맞춰 본다)
	log.Printf("iap admin resync: purchase=%d route=%s kind=%s note=%q err=%v", id, route, kind, note, err)
	if err != nil {
		return keyedError{502, "iap_store_unavailable", "iap_resync_failed"}
	}
	rows, err := iapAdminRows(ctx, s.DB, `SELECT id, route, product_id, kind, env, state, target, over_cap, purchased_at, revoked_at, refund_milli_percent, confirmed_at
		FROM iap_purchases WHERE id=$1`, id)
	if err != nil {
		return err
	}
	out := map[string]any{"result": note}
	if len(rows) == 1 {
		out["purchase"] = rows[0]
	}
	writeJSON(w, 200, out)
	return nil
}

// 주문 번호로 찾을 때 받는 입력의 최대 길이(구글 구매 토큰이 가장 길다)
const iapLookupMax = 256

// iapAdminLookup은 스토어 영수증의 주문 번호로 거래를 찾아 사용자 번호를 알려 준다. GET /admin/iap/lookup?order=번호 (이슈 #51)
// 문의가 영수증 번호로 오는데 위 조회는 사용자 번호로만 되기 때문에 있다. 찾은 뒤에는 iapAdminUser로 이어서 본다.
//   - 정확히 일치하는 것만 찾는다. 부분 일치·목록 훑기는 없다(번호를 모르는 사람이 사용자를 더듬어 찾는 길을 만들지 않는다)
//   - 저장된 식별자만 지원한다: 거래 ID(애플 거래 ID, 구글 구독 주문 ID, 구글 한 번 사는 상품의 구매 토큰),
//     애플 원 거래 ID, 구글 한 번 사는 상품의 주문 번호(GPA.…, 005의 order_id).
//     order_id 칸이 생기기 전에 들어온 구글 한 번 사는 상품은 같은 거래가 다시 제출·알림될 때까지 주문 번호로 못 찾는다
//   - 응답에 거래 ID·토큰은 없다. 운영자가 넣은 값도 되돌리지 않는다. 줄 번호(id)와 사용자 번호, 기존 조회가 주는 칸만 준다
//   - 탈퇴로 계정 연결이 끊긴 거래(user_id NULL)는 찾았지만 linked=false로 구분한다. 보관 테이블로 옮겨진 거래는 archived=true다(상세 조회는 안 된다)
//   - 여러 줄이 맞을 수 있다(애플 원 거래 ID는 갱신 거래마다 같다). 최근 20건까지 준다
//
// 응답: {"matches": [{purchaseId, userId(없으면 null), linked, route, productId, kind, env, state, purchasedAt}]}. 없으면 404.
// 운영 방침상 읽기만 한다(권한 지급·회수에 관여하지 않는다)
func (s *Kit) iapAdminLookup(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	order := r.URL.Query().Get("order")
	if order == "" || len(order) > iapLookupMax || !validLookupOrder(order) {
		return bad
	}
	cfg, err := s.usersConfig()
	if err != nil {
		return err
	}
	// userId는 정수 번호면 숫자, UUID면 글자로 나간다(idOut이 UUID를 ::text로 읽는다)
	// 탈퇴한 계정의 거래는 보관 테이블에서도 찾는다(archived=true). 분쟁 문의에 답하려고 보존하는 기록이다
	rows, err := iapAdminRows(r.Context(), s.DB, `SELECT * FROM (
			SELECT id AS "purchaseId", `+cfg.idOut+` AS "userId", (user_id IS NOT NULL) AS linked, false AS archived,
				route, product_id AS "productId", kind, env, state, purchased_at AS "purchasedAt"
			FROM iap_purchases
			WHERE transaction_id=$1 OR (route='apple' AND original_id=$1) OR order_id=$1
			UNION ALL
			SELECT id, NULL, false, true, route, product_id, kind, env, state, purchased_at
			FROM iap_withdrawn_purchases
			WHERE transaction_id=$1 OR (route='apple' AND original_id=$1) OR order_id=$1) m
		ORDER BY "purchasedAt" DESC, "purchaseId" DESC LIMIT 20`, order)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return notFound
	}
	// 서버 로그에는 번호를 남기지 않는다(거래 ID는 내보내지 않는 값이다). 몇 건 맞았는지만 적는다
	log.Printf("iap admin lookup: matches=%d", len(rows))
	writeJSON(w, 200, map[string]any{"matches": rows})
	return nil
}

// validLookupOrder는 공백·제어 문자 없는 보이는 ASCII만 받는다(스토어 번호는 숫자, 영문, . - _ 로 이뤄진다)
func validLookupOrder(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] <= ' ' || v[i] >= 0x7f {
			return false
		}
	}
	return true
}

// iapAllPurchases는 원장과 보관 테이블의 거래를 합친 것이다. 매출 집계에만 쓴다(탈퇴한 계정의 거래도 그 달의 매출이다).
const iapAllPurchases = `(SELECT route, product_id, kind, currency, env, state, price_milli, purchased_at, revoked_at, refund_milli_percent FROM iap_purchases
		UNION ALL SELECT route, product_id, kind, currency, env, state, price_milli, purchased_at, revoked_at, refund_milli_percent FROM iap_withdrawn_purchases) all_purchases`

// iapAdminMonthly는 한 달의 거래를 상품별로 세어 준다. GET /admin/iap/monthly?month=2027-01[&env=sandbox] (이슈 #37)
// 월별 대조(세팅 가이드 11-2)에서 운영 DB를 직접 열지 않고 스토어 보고서와 건수를 견주려고 있다. 읽기만 한다.
//   - 달의 경계는 UTC다. 스토어 보고서는 스토어의 시간대와 회계 달력을 써서 월말·월초 며칠은 옆 달로 넘어갈 수 있다
//   - env를 안 주면 운영 거래만 센다. sandbox는 시험 거래를 볼 때만 쓴다(매출이 아니다)
//   - 금액(consumer_total_milli)은 부가세가 든 소비자 가격의 합이고 수수료를 빼기 전이다. 정산 금액과 같을 수 없다. 건수를 맞춘다
//   - no_price는 금액을 못 받은 거래 수다(구글 주문 조회 실패 등). 건수에는 들어 있고 합계에는 빠져 있다
//
// 응답: {"month", "env", "from", "to", "bought": 그 달에 산 거래(상품·통화별), "refunded": 그 달에 환불된 거래(산 달과 다를 수 있다)}
func (s *Kit) iapAdminMonthly(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	from, err := time.Parse("2006-01", q.Get("month"))
	if err != nil {
		return bad
	}
	env := q.Get("env")
	if env == "" {
		env = "production"
	}
	if env != "production" && env != "sandbox" {
		return bad
	}
	to := from.AddDate(0, 1, 0)
	ctx := r.Context()
	bought, err := iapAdminRows(ctx, s.DB, `SELECT route, product_id, kind, currency, count(*) AS bought,
			count(*) FILTER (WHERE state = 'revoked') AS refunded,
			count(*) FILTER (WHERE state = 'revoked' AND refund_milli_percent IS NOT NULL) AS partially_refunded,
			count(*) FILTER (WHERE price_milli IS NULL) AS no_price,
			coalesce(sum(price_milli), 0)::bigint AS consumer_total_milli
		FROM `+iapAllPurchases+` WHERE env = $1 AND purchased_at >= $2 AND purchased_at < $3
		GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4`, env, from, to)
	if err != nil {
		return err
	}
	refunded, err := iapAdminRows(ctx, s.DB, `SELECT route, product_id, kind, count(*) AS refunded,
			count(*) FILTER (WHERE refund_milli_percent IS NOT NULL) AS partially_refunded
		FROM `+iapAllPurchases+` WHERE env = $1 AND revoked_at >= $2 AND revoked_at < $3
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, env, from, to)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{
		"month": from.Format("2006-01"), "env": env, "from": from, "to": to,
		"bought": bought, "refunded": refunded,
	})
	return nil
}
