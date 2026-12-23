package iapkit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/dj258255/iapkit/iap"
)

// 결제 고지(앱 안 알림함, ADR-0003 L8·L11·L18).
//
// 고지는 "상태가 바뀐 순간"에 한 번 쓴다. 그래서 고칠 줄의 이전 값을 먼저 읽고(FOR UPDATE) 새 값과 견준다.
// 스토어 알림은 같은 것이 여러 번 오고 대조 작업도 같은 줄을 다시 보므로, 유일 키(user_id, dedupe_key)로 한 번만 남긴다.
// 문구는 저장하지 않는다. 문구 번호와 채울 값만 남기고, 앱이 docs/legal/notice-templates.md의 문구로 보여 준다.

const (
	noticePurchaseDone    = "purchase_done"         // T3 결제 완료
	noticePaymentFailed   = "payment_failed"        // T7 결제 실패(유예 시작)
	noticeExpired         = "expired"               // T8 구독 만료
	noticeCancelScheduled = "cancel_scheduled"      // T10 해지 접수(자동 갱신 꺼짐)
	noticeSubRefunded     = "subscription_refunded" // T9 환불(구독)
	noticeProductRefunded = "product_refunded"      // T9 환불(한 번 사는 상품)
	noticeRenewalUpcoming = "renewal_upcoming"      // T4 갱신 예정(연 구독)
	noticeProductOverCap  = "product_over_cap"      // T15 대상의 상한을 넘게 사서 주지 않음, 환불(D1)
	noticeBillingRetry    = "billing_retry"         // T16 결제 재시도 중(권한 없음). 결제 수단을 확인해 달라는 안내(이슈 #14)
)

var iapNoticeTemplate = map[string]string{
	noticePurchaseDone: "T3", noticePaymentFailed: "T7", noticeExpired: "T8",
	noticeCancelScheduled: "T10", noticeSubRefunded: "T9", noticeProductRefunded: "T9", noticeProductOverCap: "T15",
	noticeRenewalUpcoming: "T4", noticeBillingRetry: "T16",
}

// iapStamp는 고지의 값과 유일 키에 쓰는 시각 표기다(UTC, 초 단위). SQL 쪽 표기(iapStampSQL)와 같아야 같은 일이 한 줄로 모인다.
func iapStamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

const iapStampSQL = `'YYYY-MM-DD"T"HH24:MI:SS"Z"'`

// iapWriteNotice는 고지 한 줄을 쓴다. 같은 일(dedupe)이 이미 있으면 아무것도 하지 않는다. 주인이 없으면 쓰지 않는다.
func iapWriteNotice(ctx context.Context, q dbtx, user userID, kind string, env iap.Env, dedupe string, params map[string]any) error {
	if user.none() {
		return nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if env == "" {
		env = iap.EnvProduction
	}
	_, err = q.Exec(ctx, `INSERT INTO iap_notices (user_id, kind, template, params, env, dedupe_key)
		VALUES ($1,$2,$3,$4::jsonb,$5,$6) ON CONFLICT (user_id, dedupe_key) DO NOTHING`,
		user, kind, iapNoticeTemplate[kind], string(raw), string(env), dedupe)
	return err
}

// iapNoticePaidAt은 결제 완료 고지(T3)에 적을 결제 시각이다. 고지를 쓴 시각(created_at)은 서버가 거래를 확인한 때라,
// 앱이 오프라인이었거나 알림이 늦으면 결제한 날과 다르다. 믿을 수 없으면 zero를 주고, 앱은 created_at을 쓴다.
// 구글 구독은 주문 조회가 실패하면 PurchasedAt에 구독을 처음 시작한 시각이 남는다. 갱신 결제를 첫 결제일로 알리지 않게 뺀다
func iapNoticePaidAt(kind iap.Kind, p iap.Purchase) time.Time {
	if kind == iap.KindSubscription && p.Route == iap.RouteGoogle && p.ServicePeriodStart.IsZero() {
		return time.Time{}
	}
	return p.PurchasedAt
}

// iapNotePurchaseDone은 새로 지급한 구매를 알린다(T3). 거래 키가 유일 키라 같은 거래는 한 번만 알린다.
// 한 번 사는 상품은 수량(units)과 받은 대상(target)을 함께 적는다. 상한을 넘게 산 거래에는 쓰지 않는다(iapNoteProductGrant).
// 구독이면 grant는 쓰지 않는다.
func iapNotePurchaseDone(ctx context.Context, q dbtx, user userID, kind iap.Kind, p iap.Purchase, grant iapGrant) error {
	params := map[string]any{"route": string(p.Route), "productId": p.ProductID, "kind": string(kind)}
	if kind == iap.KindSubscription {
		params["expiresAt"] = iapStamp(p.ExpiresAt)
	} else {
		params["units"], params["target"] = grant.Units, grant.Target
	}
	if at := iapNoticePaidAt(kind, p); !at.IsZero() {
		params["purchasedAt"] = iapStamp(at)
	}
	return iapWriteNotice(ctx, q, user, noticePurchaseDone, p.Env, "purchase_done:"+string(p.Route)+":"+iapTransactionKey(kind, p), params)
}

// iapGrant는 한 번 사는 상품 하나가 어느 대상에 얼마를 줬는지다(예: 어느 연도에 몇 칸).
type iapGrant struct {
	Units   int    // 상품이 주는 수량
	Target  string // 받은 대상. 대상이 없는 앱은 빈 값
	OverCap bool   // 대상의 상한을 넘게 샀다. 주지 않았다
}

// iapNoteProductGrant는 대상이 정해진 구매를 알린다. 줬으면 결제 완료(T3), 상한을 넘었으면 넘김 고지다.
// 넘김 고지의 autoRefund는 처음에 false이고, 서버가 스토어에 환불을 요청하면 true로 바뀐다(iapRefundOverCap).
// false면 앱이 "스토어에 환불을 요청해 주세요"(애플 등)를 안내한다.
func iapNoteProductGrant(ctx context.Context, q dbtx, user userID, p iap.Purchase, grant iapGrant) error {
	if !grant.OverCap {
		return iapNotePurchaseDone(ctx, q, user, iap.KindProduct, p, grant)
	}
	key := iapTransactionKey(iap.KindProduct, p)
	return iapWriteNotice(ctx, q, user, noticeProductOverCap, p.Env, iapOverCapDedupe(p.Route, key), map[string]any{
		"route": string(p.Route), "productId": p.ProductID, "target": grant.Target, "units": grant.Units, "autoRefund": false,
	})
}

// iapNoteOverCapRow는 원장 줄을 읽어 넘김 고지(T15)를 쓴다. 제출이 아니라 환불 되돌림으로 넘은 경우에 쓴다(스토어 응답 없이 원장만 있음).
// 같은 거래의 넘김 고지가 이미 있으면 쓰지 않는다(dedupe)
func iapNoteOverCapRow(ctx context.Context, q dbtx, user userID, route iap.Route, key string) error {
	var productID, env string
	var target *string
	var units *int
	if err := q.QueryRow(ctx, `SELECT b.product_id, b.env, b.target, p.units FROM iap_purchases b
		JOIN iap_products p ON p.route=b.route AND p.product_id=b.product_id
		WHERE b.route=$1 AND b.transaction_id=$2`, string(route), key).Scan(&productID, &env, &target, &units); err != nil {
		return err
	}
	params := map[string]any{"route": string(route), "productId": productID, "autoRefund": false}
	if target != nil {
		params["target"] = *target
	}
	if units != nil {
		params["units"] = *units
	}
	return iapWriteNotice(ctx, q, user, noticeProductOverCap, iap.Env(env), iapOverCapDedupe(route, key), params)
}

// iapOverCapDedupe는 넘김 고지의 유일 키다. 거래마다 한 번이다.
func iapOverCapDedupe(route iap.Route, key string) string {
	return noticeProductOverCap + ":" + string(route) + ":" + key
}

// iapSubBefore는 구독 줄을 고치기 전의 값이다. 고지는 이 값과 새 값이 달라진 순간에만 쓴다.
type iapSubBefore struct {
	found     bool
	user      userID // 주인이 없으면 없음(userID{})
	state     iap.State
	grace     time.Time // 유예 중이 아니었으면 zero
	autoRenew bool
	// 결제 재시도 중이었는가. 이 칸이 생기기 전의 줄(NULL)은 아니었던 것으로 본다
	billingRetry bool
}

// iapSubBeforeOf는 구독 줄의 지금 값을 읽고 잠근다. 같은 트랜잭션에서 줄을 고친 뒤 iapNoteSubscriptionChange에 넘긴다.
func iapSubBeforeOf(ctx context.Context, tx pgx.Tx, route iap.Route, originalID string) (iapSubBefore, error) {
	var (
		b     iapSubBefore
		user  userID
		grace *time.Time
	)
	err := tx.QueryRow(ctx, "SELECT user_id, state, grace_until, auto_renew, coalesce(billing_retry, false) FROM iap_subscriptions WHERE route=$1 AND original_id=$2 FOR UPDATE",
		string(route), originalID).Scan(&user, &b.state, &grace, &b.autoRenew, &b.billingRetry)
	if errors.Is(err, pgx.ErrNoRows) {
		return iapSubBefore{}, nil
	}
	if err != nil {
		return b, err
	}
	b.found = true
	b.user = user
	if grace != nil {
		b.grace = *grace
	}
	return b, nil
}

// iapNoteSubscriptionChange는 구독 줄이 before에서 s로 바뀌면서 유저에게 알릴 일이 생겼는지 보고 고지를 쓴다.
// 주인이 그대로인 줄에만 쓴다(새로 생긴 줄, 다른 계정으로 옮겨진 줄은 "바뀐 것"이 아니다).
//   - 환불(T9): revoked가 됐다
//   - 만료(T8): paid였는데 inactive가 됐다. 방금 환불을 알린 구독이면 만료는 따로 알리지 않는다
//   - 결제 실패(T7): 유예가 새로 시작됐다(유예 종료 시각이 전과 다르다)
//   - 결제 수단 확인(T16): 결제 재시도 중이 새로 시작됐다. 재시도 기간 하나에 한 번이다(키에 만료 시각). 이때는 만료(T8)를 쓰지 않는다.
//     재시도가 끝나 구독이 정말 끝났을 때(재시도 중이던 줄이 재시도 없이 inactive) 만료를 쓴다. 재시도 끝에 결제가 되살아나면 갱신 결제로 T3이 나간다
//   - 해지 접수(T10): 자동 갱신이 켜져 있다가 꺼졌고 아직 이용 기간이 남았다
func iapNoteSubscriptionChange(ctx context.Context, q dbtx, user userID, before iapSubBefore, s iapSubscription, now time.Time) error {
	if !before.found || before.user.none() || before.user != user {
		return nil
	}
	line := string(s.Route) + ":" + s.OriginalID
	base := map[string]any{"route": string(s.Route), "productId": s.ProductID, "kind": string(iap.KindSubscription)}
	with := func(k string, v any) map[string]any {
		m := map[string]any{k: v}
		for bk, bv := range base {
			m[bk] = bv
		}
		return m
	}
	switch {
	case s.State == iap.StateRevoked && before.state != iap.StateRevoked:
		// 환불은 거래마다 알린다(키에 거래 번호). 원장 쪽(iapRevokePurchase)이 하루 안에 이미 알렸으면 쓰지 않는다
		if refunded, err := iapRecentlyRefunded(ctx, q, user, line); err != nil || refunded {
			return err
		}
		txn := s.LatestTxnID
		if txn == "" {
			txn = iapStamp(s.ExpiresAt)
		}
		return iapWriteNotice(ctx, q, user, noticeSubRefunded, s.Env, "subscription_refunded:"+line+":"+txn, with("revokedAt", iapStamp(now)))
	case s.State == iap.StateInactive && s.BillingRetry:
		if before.billingRetry {
			return nil // 같은 재시도 기간이다. 이미 알렸다
		}
		if covered, err := iapStillEntitled(ctx, q, user, s); err != nil || covered {
			return err
		}
		return iapWriteNotice(ctx, q, user, noticeBillingRetry, s.Env, "billing_retry:"+line+":"+iapStamp(s.ExpiresAt), with("expiresAt", iapStamp(s.ExpiresAt)))
	case s.State == iap.StateInactive && (before.state == iap.StatePaid || before.billingRetry):
		if refunded, err := iapRecentlyRefunded(ctx, q, user, line); err != nil || refunded {
			return err
		}
		// 같은 권한의 다른 구독이 유효하면 "구독이 끝났습니다"는 틀린 말이다(구글 요금제 교체로 옛 구독이 끝남, 두 스토어 중복 구독)
		if covered, err := iapStillEntitled(ctx, q, user, s); err != nil || covered {
			return err
		}
		return iapWriteNotice(ctx, q, user, noticeExpired, s.Env, "expired:"+line+":"+iapStamp(s.ExpiresAt), with("expiresAt", iapStamp(s.ExpiresAt)))
	case s.State != iap.StatePaid:
		return nil
	}
	if !s.GraceUntil.IsZero() && s.GraceUntil.After(now) && !s.GraceUntil.Equal(before.grace) {
		m := with("graceUntil", iapStamp(s.GraceUntil))
		m["expiresAt"] = iapStamp(s.ExpiresAt)
		if err := iapWriteNotice(ctx, q, user, noticePaymentFailed, s.Env, "payment_failed:"+line+":"+iapStamp(s.GraceUntil), m); err != nil {
			return err
		}
	}
	if before.state == iap.StatePaid && before.autoRenew && !s.AutoRenew && s.ExpiresAt.After(now) {
		return iapWriteNotice(ctx, q, user, noticeCancelScheduled, s.Env, "cancel_scheduled:"+line+":"+iapStamp(s.ExpiresAt), with("expiresAt", iapStamp(s.ExpiresAt)))
	}
	return nil
}

// iapUnreadNotices는 아직 읽지 않은 고지 수다. 샌드박스 거래의 고지는 스위치가 켜졌을 때만 센다.
func iapUnreadNotices(ctx context.Context, q dbtx, user userID, allowSandbox bool) (n int, err error) {
	err = q.QueryRow(ctx, "SELECT count(*)::int FROM iap_notices WHERE user_id=$1 AND read_at IS NULL AND ($2 OR env='production')", user, allowSandbox).Scan(&n)
	return
}

// iapNotices는 내 고지 목록이다(알림함). 최신순 100건.
//
// 응답: {"notices":[{"id":1,"kind":"payment_failed","template":"T7","templateVersion":1,"createdAt":"...","readAt":"...(읽은 것만)","params":{...}}]}
func (s *Kit) iapNotices(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	rows, err := s.DB.Query(r.Context(), `SELECT id, kind, template, template_version, params, created_at, read_at FROM iap_notices
		WHERE user_id=$1 AND ($2 OR env='production') ORDER BY created_at DESC, id DESC LIMIT 100`, user, s.IAPSandbox)
	if err != nil {
		return err
	}
	defer rows.Close()
	list := []map[string]any{}
	for rows.Next() {
		var (
			id             int64
			kind, template string
			version        int
			raw            []byte
			created        time.Time
			read           *time.Time
			params         map[string]any
		)
		if err = rows.Scan(&id, &kind, &template, &version, &raw, &created, &read); err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &params); err != nil || params == nil {
			params = map[string]any{}
		}
		item := map[string]any{"id": id, "kind": kind, "template": template, "templateVersion": version, "createdAt": iapStamp(created), "params": params}
		if read != nil {
			item["readAt"] = iapStamp(*read)
		}
		list = append(list, item)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"notices": list})
	return nil
}

// iapNoticesRead는 고지를 읽음으로 표시한다. 요청: {"ids":[1,2]} 또는 {"all":true}. 응답: {"unread":n}
// 내 것이 아닌 번호는 조용히 지나친다(남의 고지가 있는지 알려 주지 않는다). 이미 읽은 것의 읽은 시각은 바꾸지 않는다.
func (s *Kit) iapNoticesRead(w http.ResponseWriter, r *http.Request) error {
	user, err := s.user(w, r)
	if err != nil {
		return err
	}
	var body struct {
		IDs []int64 `json:"ids"`
		All bool    `json:"all"`
	}
	if err = decode(r, &body); err != nil {
		return err
	}
	if len(body.IDs) > 500 {
		return bad
	}
	ctx := r.Context()
	if body.All {
		_, err = s.DB.Exec(ctx, "UPDATE iap_notices SET read_at=now() WHERE user_id=$1 AND read_at IS NULL", user)
	} else if len(body.IDs) > 0 {
		_, err = s.DB.Exec(ctx, "UPDATE iap_notices SET read_at=now() WHERE user_id=$1 AND read_at IS NULL AND id = ANY($2)", user, body.IDs)
	}
	if err != nil {
		return err
	}
	unread, err := iapUnreadNotices(ctx, s.DB, user, s.IAPSandbox)
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"unread": unread})
	return nil
}

// iapNoticeCounts는 최근 30일에 쓴 고지 수를 종류별로 센다(운영 숫자). 샌드박스는 뺀다.
func iapNoticeCounts(ctx context.Context, q dbtx) (map[string]int, error) {
	rows, err := q.Query(ctx, "SELECT kind, count(*)::int FROM iap_notices WHERE env='production' AND created_at > now() - interval '30 days' GROUP BY kind")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var (
			kind string
			n    int
		)
		if err = rows.Scan(&kind, &n); err != nil {
			return nil, err
		}
		out[kind] = n
	}
	return out, rows.Err()
}

// iapRenewalEvery는 갱신 예정 고지를 찾는 간격이다. 하루에 한 번이면 충분하지만, 한 회차가 실패했을 때 하루를 기다리지 않게 6시간으로 둔다.
// 같은 갱신은 유일 키로 한 번만 쓰이므로 자주 돌아도 결과는 같다.
const iapRenewalEvery = 6 * time.Hour

// iapRenewalNoticeDays는 갱신일 며칠 전부터 알릴지다(ADR-0003 L9·L12, 한국 기본 14일). IAP_RENEWAL_NOTICE_DAYS로 바꾼다.
// 최소 2일: T4 문구가 "갱신일 하루 전까지 해지"라서, 1일 전에 알리면 스토어의 해지 마감(24시간 전)이 이미 지났을 수 있다
func iapRenewalNoticeDays() int {
	if n, err := strconv.Atoi(os.Getenv("IAP_RENEWAL_NOTICE_DAYS")); err == nil && n >= 2 && n <= 60 {
		return n
	}
	return 14
}

// iapRenewalDue는 갱신 예정 고지를 지금 찾을 차례인지 보고, 차례면 찾은 것으로 적는다(서버 한 대의 메모리로 센다).
func (s *Kit) iapRenewalDue(now time.Time) bool {
	s.iapMu.Lock()
	defer s.iapMu.Unlock()
	if !s.iapRenewalAt.IsZero() && now.Sub(s.iapRenewalAt) < iapRenewalEvery {
		return false
	}
	s.iapRenewalAt = now
	return true
}

// iapNoteRenewals는 곧 갱신될 연 구독에 갱신 예정 고지(T4)를 쓴다. 쓴 줄 수를 돌려준다.
// 대상: 주인이 있고, 이용 중(paid)이고, 자동 갱신이 켜져 있고, 만료일(다음 결제일)이 앞으로 days일 안이고, 요금제 주기가 연인 구독.
// 월 구독은 보내지 않는다(L9). 주기를 모르는 요금제(iap_plans에 줄이 없음)도 보내지 않는다.
// 유일 키에 만료일이 들어 있어서 갱신될 때마다 한 번씩 쓰인다. 해지했다가 다시 켜도 같은 갱신이면 다시 쓰지 않는다.
func iapNoteRenewals(ctx context.Context, q dbtx, now time.Time, days int) (int, error) {
	tag, err := q.Exec(ctx, `INSERT INTO iap_notices (user_id, kind, template, params, env, dedupe_key)
		SELECT s.user_id, $1, 'T4',
			jsonb_build_object('route', s.route, 'productId', s.product_id, 'period', 'year',
				'expiresAt', to_char(s.expires_at AT TIME ZONE 'UTC', `+iapStampSQL+`)),
			s.env,
			$1 || ':' || s.route || ':' || s.original_id || ':' || to_char(s.expires_at AT TIME ZONE 'UTC', `+iapStampSQL+`)
		FROM iap_subscriptions s
		JOIN iap_plans pl ON pl.route=s.route AND pl.product_id=s.product_id AND pl.plan_id=s.plan_id AND pl.period='year'
		WHERE s.user_id IS NOT NULL AND s.state='paid' AND s.auto_renew AND s.grace_until IS NULL
			AND s.expires_at > $2 AND s.expires_at <= $2 + make_interval(days => $3)
		ON CONFLICT (user_id, dedupe_key) DO NOTHING`, noticeRenewalUpcoming, now, days)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// iapRecentlyRefunded는 이 구독(경로:원래 거래 ID)의 환불을 하루 안에 이미 알렸는지 본다.
// 환불 키는 "subscription_refunded:<경로>:<원래 거래 ID>:<거래 번호>"라 앞부분으로 찾는다
// iapStillEntitled는 이 구독 말고도 같은 권한을 주는 유효한 구독이 유저에게 있는지 본다.
func iapStillEntitled(ctx context.Context, q dbtx, user userID, s iapSubscription) (bool, error) {
	var covered bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM iap_subscriptions o
		JOIN iap_products p ON p.route=o.route AND p.product_id=o.product_id
		WHERE o.user_id=$1 AND NOT (o.route=$2 AND o.original_id=$3) AND o.state='paid' AND coalesce(o.grace_until, o.expires_at) > now()
		  AND p.entitlement = (SELECT entitlement FROM iap_products WHERE route=$2 AND product_id=$4))`,
		user, string(s.Route), s.OriginalID, s.ProductID).Scan(&covered)
	return covered, err
}

func iapRecentlyRefunded(ctx context.Context, q dbtx, user userID, line string) (bool, error) {
	var refunded bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM iap_notices WHERE user_id=$1
		AND starts_with(dedupe_key, $2) AND created_at > now() - interval '1 day')`,
		user, "subscription_refunded:"+line+":").Scan(&refunded)
	return refunded, err
}
