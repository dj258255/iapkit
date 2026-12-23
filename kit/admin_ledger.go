package iapkit

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// 운영 화면용 조회 경로. 읽기만 한다. 지급 판정과 원장은 건드리지 않는다.
//   - GET /admin/iap/purchases      전체 거래 장부(조건, 다음 쪽, 조건 전체의 건수와 통화별 합계)
//   - GET /admin/iap/daily          날짜별 구매·환불 수와 소비자가 합계(기간 제한 없음)
//   - GET /admin/iap/subscriptions  구독 현황(지금 상태별 수, 상품별, 달마다 시작·끝)과 구독 목록
//   - GET /admin/iap/notifications  받은 스토어 알림 목록
// 구매 토큰, 거래 ID, 알림 원문, 오류 문구는 내보내지 않는다(iapAdminUser와 같다). 줄은 번호(id)로 가리킨다.

const iapAdminPage = 100

// iapAdminFilter는 쿼리 조건을 모은다. 값은 모두 자리 표시($n)로 넘긴다
type iapAdminFilter struct {
	where []string
	args  []any
}

func (f *iapAdminFilter) add(cond string, v any) {
	f.args = append(f.args, v)
	f.where = append(f.where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(f.args))))
}

func (f *iapAdminFilter) sql() string {
	if len(f.where) == 0 {
		return "true"
	}
	return strings.Join(f.where, " AND ")
}

// iapAdminEnv는 env 조건을 읽는다. 없으면 운영 거래만, all이면 둘 다
func iapAdminEnv(q url.Values, f *iapAdminFilter, col string) (string, bool) {
	env := q.Get("env")
	switch env {
	case "":
		env = "production"
	case "production", "sandbox", "all":
	default:
		return "", false
	}
	if env != "all" {
		f.add(col+" = ?", env)
	}
	return env, true
}

// iapAdminOneOf는 정해진 값 중 하나일 때만 조건을 붙인다. 빈 값은 조건 없음
func iapAdminOneOf(q url.Values, f *iapAdminFilter, name, col string, allowed ...string) bool {
	v := q.Get(name)
	if v == "" {
		return true
	}
	for _, a := range allowed {
		if v == a {
			f.add(col+" = ?", v)
			return true
		}
	}
	return false
}

// iapAdminRange는 from(이상)과 to(미만)를 RFC 3339 시각으로 읽는다. 둘 다 없어도 된다(전체 기간)
func iapAdminRange(q url.Values, f *iapAdminFilter, col string) bool {
	for _, p := range [][2]string{{"from", " >= ?"}, {"to", " < ?"}} {
		v := q.Get(p[0])
		if v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return false
		}
		f.add(col+p[1], t)
	}
	return true
}

func iapAdminLimit(q url.Values) (int, bool) {
	v := q.Get("limit")
	if v == "" {
		return iapAdminPage, true
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 1 && n <= 500
}

// iapAdminBefore는 다음 쪽의 시작(이 번호보다 작은 줄)을 읽는다
func iapAdminBefore(q url.Values) (int64, bool) {
	v := q.Get("before")
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n > 0
}

// iapAdminPurchases는 전체 거래 장부다. GET /admin/iap/purchases
//
//	조건(모두 선택): env(production 기본 | sandbox | all), route, state(paid | revoked), kind(subscription | product),
//	product(상품 ID), from·to(산 때, RFC 3339), issue(unconfirmed | over_cap | no_price | refund_wait), archived(1이면 탈퇴 보관분도)
//	쪽: 산 때가 늦은 순. 응답의 next를 beforeAt·beforeId로 다시 주면 다음 쪽이다. limit 1~500(기본 100)
//
// 응답: {"items", "next": {"at","id"} 또는 null, "total": 조건 전체의 건수, "sums": 통화별 {currency, count, refunded, consumer_total_milli}}
// 금액은 소비자 가격의 합이고 수수료를 빼기 전이다(iapAdminMonthly와 같다). 환불된 거래의 금액도 합계에 들어 있고 refunded로 따로 센다
func (s *Kit) iapAdminPurchases(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.usersConfig()
	if err != nil {
		return err
	}
	q := r.URL.Query()
	f := &iapAdminFilter{}
	if _, ok := iapAdminEnv(q, f, "env"); !ok {
		return bad
	}
	if !iapAdminOneOf(q, f, "route", "route", "apple", "google") || !iapAdminOneOf(q, f, "state", "state", "paid", "revoked") ||
		!iapAdminOneOf(q, f, "kind", "kind", "subscription", "product") || !iapAdminRange(q, f, "purchased_at") {
		return bad
	}
	if p := q.Get("product"); p != "" {
		if len(p) > 200 || !validLookupOrder(p) {
			return bad
		}
		f.add("product_id = ?", p)
	}
	switch q.Get("issue") {
	case "":
	case "unconfirmed":
		f.where = append(f.where, "confirmed_at IS NULL AND state = 'paid'")
	case "over_cap":
		f.where = append(f.where, "over_cap")
	case "no_price":
		f.where = append(f.where, "price_milli IS NULL")
	case "refund_wait":
		f.where = append(f.where, "over_cap AND state = 'paid' AND refund_requested_at IS NULL")
	default:
		return bad
	}
	limit, ok := iapAdminLimit(q)
	if !ok {
		return bad
	}
	const cols = `id, route, product_id, kind, env, state, over_cap, offer_kind, currency, price_milli, country,
		purchased_at, revoked_at, refund_milli_percent, confirmed_at, refund_requested_at, refund_attempts`
	src := `(SELECT ` + cols + `, ` + cfg.idOut + ` AS uid, false AS archived FROM iap_purchases`
	switch q.Get("archived") {
	case "":
		src += `) p`
	case "1":
		src += ` UNION ALL SELECT ` + cols + `, NULL, true FROM iap_withdrawn_purchases) p`
	default:
		return bad
	}
	ctx := r.Context()
	// 합계는 쪽과 관계없이 조건 전체를 센다
	sums, err := iapAdminRows(ctx, s.DB, `SELECT currency, count(*) AS count, count(*) FILTER (WHERE state = 'revoked') AS refunded,
			coalesce(sum(price_milli), 0)::bigint AS consumer_total_milli
		FROM `+src+` WHERE `+f.sql()+` GROUP BY 1 ORDER BY 2 DESC`, f.args...)
	if err != nil {
		return err
	}
	var total int64
	for _, row := range sums {
		if n, ok := row["count"].(int64); ok {
			total += n
		}
	}
	if at := q.Get("beforeAt"); at != "" {
		t, err := time.Parse(time.RFC3339Nano, at)
		id, err2 := strconv.ParseInt(q.Get("beforeId"), 10, 64)
		if err != nil || err2 != nil {
			return bad
		}
		f.args = append(f.args, t, id)
		f.where = append(f.where, fmt.Sprintf("(purchased_at, id) < ($%d, $%d)", len(f.args)-1, len(f.args)))
	}
	f.args = append(f.args, limit+1)
	items, err := iapAdminRows(ctx, s.DB, `SELECT id, uid AS "userId", archived, route, product_id AS "productId", kind, env, state,
			over_cap AS "overCap", offer_kind AS "offerKind", currency, price_milli AS "priceMilli", country,
			purchased_at AS "purchasedAt", revoked_at AS "revokedAt", refund_milli_percent AS "refundMilliPercent", confirmed_at AS "confirmedAt",
			refund_requested_at AS "refundRequestedAt", refund_attempts AS "refundAttempts"
		FROM `+src+` WHERE `+f.sql()+` ORDER BY purchased_at DESC, id DESC LIMIT $`+strconv.Itoa(len(f.args)), f.args...)
	if err != nil {
		return err
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = map[string]any{"at": last["purchasedAt"], "id": last["id"]}
	}
	writeJSON(w, 200, map[string]any{"items": items, "next": next, "total": total, "sums": sums})
	return nil
}

// iapAdminDaily는 날짜별 구매·환불이다. GET /admin/iap/daily?[from=&to=&env=&tz=Asia/Seoul]
//
//	from·to가 없으면 전체 기간이다. 날짜는 tz(IANA 이름, 기본 UTC)로 끊는다
//	bought: 그날 산 거래(통화별). refunded: 그날 환불된 거래(산 날과 다를 수 있다)
//	거래가 없는 날은 줄이 없다. 탈퇴한 계정의 거래도 센다(그날의 매출이다)
//
// 응답: {"env", "tz", "bought": [{date, currency, count, subscriptions, products, consumer_total_milli}], "refunded": [{date, count}]}
func (s *Kit) iapAdminDaily(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	tz := q.Get("tz")
	if tz == "" {
		tz = "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil || len(tz) > 64 {
		return bad
	}
	bought, refunded := &iapAdminFilter{args: []any{tz}}, &iapAdminFilter{args: []any{tz}}
	env, ok := iapAdminEnv(q, bought, "env")
	if !ok || !iapAdminRange(q, bought, "purchased_at") {
		return bad
	}
	iapAdminEnv(q, refunded, "env")
	iapAdminRange(q, refunded, "revoked_at")
	refunded.where = append(refunded.where, "revoked_at IS NOT NULL")
	ctx := r.Context()
	b, err := iapAdminRows(ctx, s.DB, `SELECT to_char(purchased_at AT TIME ZONE $1, 'YYYY-MM-DD') AS date, currency, count(*) AS count,
			count(*) FILTER (WHERE kind = 'subscription') AS subscriptions, count(*) FILTER (WHERE kind = 'product') AS products,
			coalesce(sum(price_milli), 0)::bigint AS consumer_total_milli
		FROM `+iapAllPurchases+` WHERE `+bought.sql()+` GROUP BY 1, 2 ORDER BY 1, 2`, bought.args...)
	if err != nil {
		return err
	}
	rf, err := iapAdminRows(ctx, s.DB, `SELECT to_char(revoked_at AT TIME ZONE $1, 'YYYY-MM-DD') AS date, count(*) AS count
		FROM `+iapAllPurchases+` WHERE `+refunded.sql()+` GROUP BY 1 ORDER BY 1`, refunded.args...)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"env": env, "tz": tz, "bought": b, "refunded": rf})
	return nil
}

// iapSubActive는 지금 권한이 있는 구독이다(유예 중 포함). iapExtendTargets의 조건과 같다
const iapSubActive = `state = 'paid' AND coalesce(grace_until, expires_at) > now()`

// iapAdminSubscriptions는 구독 현황과 목록이다. GET /admin/iap/subscriptions?[env=&show=&route=&before=&limit=]
//
//	summary: 지금 상태를 센 것. active(권한 있음), autoRenewOff(그중 해지 예약), inGrace(유예 중), billingRetry(결제 재시도 중, 권한 없음),
//	  priceChangePending, expiring7Days(해지 예약이고 7일 안에 끝남), ended(끝남), revoked(환불로 회수), trial(무료 체험 회차)
//	byProduct: 상품·요금제별 active와 autoRenewOff
//	monthly: 달마다(UTC) started(구독 줄이 생긴 달)와 ended(지금 끝난 상태인 줄이 마지막으로 바뀐 달). 최근 24달
//	  ended는 줄이 마지막으로 바뀐 때로 세는 근사다. 끝난 뒤 다른 이유로 줄이 고쳐지면 그 달로 옮겨진다
//	items: show(active | cancelling | grace | retry | ended | revoked, 없으면 전부)에 맞는 구독. 번호가 큰 순. next를 before로 주면 다음 쪽
func (s *Kit) iapAdminSubscriptions(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	cfg, err := s.usersConfig()
	if err != nil {
		return err
	}
	q := r.URL.Query()
	base := &iapAdminFilter{}
	env, ok := iapAdminEnv(q, base, "env")
	if !ok {
		return bad
	}
	ctx := r.Context()
	sum, err := iapAdminRows(ctx, s.DB, `SELECT count(*) AS total,
			count(*) FILTER (WHERE `+iapSubActive+`) AS active,
			count(*) FILTER (WHERE `+iapSubActive+` AND NOT auto_renew) AS "autoRenewOff",
			count(*) FILTER (WHERE `+iapSubActive+` AND grace_until IS NOT NULL AND expires_at <= now()) AS "inGrace",
			count(*) FILTER (WHERE billing_retry AND NOT (`+iapSubActive+`)) AS "billingRetry",
			count(*) FILTER (WHERE price_change = 'pending') AS "priceChangePending",
			count(*) FILTER (WHERE `+iapSubActive+` AND NOT auto_renew AND expires_at < now() + interval '7 days') AS "expiring7Days",
			count(*) FILTER (WHERE state = 'revoked') AS revoked,
			count(*) FILTER (WHERE state <> 'revoked' AND NOT (`+iapSubActive+`)) AS ended,
			count(*) FILTER (WHERE `+iapSubActive+` AND offer_kind = 'free_trial') AS trial
		FROM iap_subscriptions WHERE `+base.sql(), base.args...)
	if err != nil {
		return err
	}
	byProduct, err := iapAdminRows(ctx, s.DB, `SELECT route, product_id AS "productId", plan_id AS "planId",
			count(*) FILTER (WHERE `+iapSubActive+`) AS active,
			count(*) FILTER (WHERE `+iapSubActive+` AND NOT auto_renew) AS "autoRenewOff", count(*) AS total
		FROM iap_subscriptions WHERE `+base.sql()+` GROUP BY 1, 2, 3 ORDER BY 4 DESC, 1, 2, 3`, base.args...)
	if err != nil {
		return err
	}
	monthly, err := iapAdminRows(ctx, s.DB, `SELECT month, sum(started)::bigint AS started, sum(ended)::bigint AS ended FROM (
			SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM') AS month, 1 AS started, 0 AS ended FROM iap_subscriptions WHERE `+base.sql()+`
			UNION ALL
			SELECT to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM'), 0, 1 FROM iap_subscriptions WHERE `+base.sql()+` AND NOT (`+iapSubActive+`)) m
		GROUP BY 1 ORDER BY 1 DESC LIMIT 24`, base.args...)
	if err != nil {
		return err
	}
	list := &iapAdminFilter{where: append([]string{}, base.where...), args: append([]any{}, base.args...)}
	if !iapAdminOneOf(q, list, "route", "route", "apple", "google") {
		return bad
	}
	switch q.Get("show") {
	case "":
	case "active":
		list.where = append(list.where, iapSubActive)
	case "cancelling":
		list.where = append(list.where, iapSubActive+" AND NOT auto_renew")
	case "grace":
		list.where = append(list.where, iapSubActive+" AND grace_until IS NOT NULL AND expires_at <= now()")
	case "retry":
		list.where = append(list.where, "billing_retry AND NOT ("+iapSubActive+")")
	case "ended":
		list.where = append(list.where, "state <> 'revoked' AND NOT ("+iapSubActive+")")
	case "revoked":
		list.where = append(list.where, "state = 'revoked'")
	default:
		return bad
	}
	limit, ok1 := iapAdminLimit(q)
	before, ok2 := iapAdminBefore(q)
	if !ok1 || !ok2 {
		return bad
	}
	if before > 0 {
		list.add("id < ?", before)
	}
	list.args = append(list.args, limit+1)
	items, err := iapAdminRows(ctx, s.DB, `SELECT id, `+cfg.idOut+` AS "userId", route, product_id AS "productId", plan_id AS "planId", env, state,
			(`+iapSubActive+`) AS active, expires_at AS "expiresAt", grace_until AS "graceUntil", auto_renew AS "autoRenew",
			billing_retry AS "billingRetry", offer_kind AS "offerKind", price_change AS "priceChange",
			created_at AS "createdAt", updated_at AS "updatedAt"
		FROM iap_subscriptions WHERE `+list.sql()+` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(list.args)), list.args...)
	if err != nil {
		return err
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1]["id"]
	}
	writeJSON(w, 200, map[string]any{"env": env, "summary": sum[0], "byProduct": byProduct, "monthly": monthly, "items": items, "next": next})
	return nil
}

// iapAdminNotifications는 받은 스토어 알림 목록이다. GET /admin/iap/notifications?[result=&route=&from=&to=&before=&limit=]
//
//	result: received(처리 전) | processed | ignored | failed. 번호가 큰(늦게 받은) 순. next를 before로 주면 다음 쪽
//	원문과 오류 문구는 내보내지 않는다(오류 문구에 거래 ID가 들어 있다). 오류가 있었는지(hasError)만 준다
//	counts: 조건의 기간·스토어 안에서 결과별 건수(result 조건은 빼고 센다)
func (s *Kit) iapAdminNotifications(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	f := &iapAdminFilter{}
	if !iapAdminOneOf(q, f, "route", "route", "apple", "google") || !iapAdminRange(q, f, "received_at") {
		return bad
	}
	ctx := r.Context()
	counts, err := iapAdminRows(ctx, s.DB, `SELECT result, count(*) AS count FROM iap_notifications WHERE `+f.sql()+` GROUP BY 1 ORDER BY 1`, f.args...)
	if err != nil {
		return err
	}
	if !iapAdminOneOf(q, f, "result", "result", "received", "processed", "ignored", "failed") {
		return bad
	}
	limit, ok1 := iapAdminLimit(q)
	before, ok2 := iapAdminBefore(q)
	if !ok1 || !ok2 {
		return bad
	}
	if before > 0 {
		f.add("id < ?", before)
	}
	f.args = append(f.args, limit+1)
	items, err := iapAdminRows(ctx, s.DB, `SELECT id, route, kind, target_kind AS "targetKind", result, (coalesce(error,'') <> '') AS "hasError",
			attempts, received_at AS "receivedAt", processed_at AS "processedAt"
		FROM iap_notifications WHERE `+f.sql()+` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(f.args)), f.args...)
	if err != nil {
		return err
	}
	var next any
	if len(items) > limit {
		items = items[:limit]
		next = items[limit-1]["id"]
	}
	writeJSON(w, 200, map[string]any{"items": items, "next": next, "counts": counts})
	return nil
}
