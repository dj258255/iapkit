package iapkit

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/jackc/pgx/v5"
)

// 구독 기간 무료 연장(서비스 장애 보상). POST /admin/iap/extend?request=이름&days=N[&user=번호][&dry=1]
//
// 무엇을 하나: 지금 유효한 구독의 기간을 스토어에서 N일 늘린다(애플: 갱신일 연장, 구글: 다음 결제일 미루기. iap.Extender).
// 권한 판정은 바꾸지 않는다. 스토어가 만료일을 늘리면 그 답으로 구독 줄을 맞출 뿐이다(iapSyncSubscription).
//
//   - request: 보상 1건의 이름(예: outage-2027-01-15). 같은 이름으로 다시 불러도 끝난 구독은 건너뛴다.
//     스토어 연장은 되돌릴 수 없고 구글은 두 번 보내면 두 번 늘어나서, 구독마다 iap_extensions에 한 줄을 먼저 쓰고 부른다
//   - days: 1~90(iap.ExtendMaxDays). 애플은 한 사람에게 365일 동안 2번까지만 된다
//   - user: 한 사용자만. 없으면 지금 유효한 구독 전부(주인 없는 구독은 뺀다)
//   - dry=1: 스토어를 부르지 않고 대상 수만 센다
//   - 한 번에 iapExtendBatch건만 한다. 응답의 remaining이 0이 될 때까지 같은 요청을 다시 부른다
//   - 대상은 "부르는 시점에 유효한 구독"이다. 장애가 끝난 뒤 가입한 사람이 섞이지 않게 장애 직후에 실행한다
//   - 샌드박스 구독은 샌드박스 지급을 켠 서버(IAP_ALLOW_SANDBOX)에서만 대상이다
//
// 응답: {"request", "days", "targets": 이번에 본 구독 수, "extended", "already": 전에 끝난 것, "failed", "remaining"}.
// 실패한 구독의 사유는 iap_extensions.error와 서버 로그에 남는다(무료 체험 중·결제 재시도 중인 구독은 애플이 거절한다).
// 5번 실패한 구독은 더 시도하지 않는다
const (
	iapExtendBatch       = 50
	iapExtendMaxAttempts = 5
	iapExtendRequestMax  = 64
)

// iapExtendTargets는 이 보상에서 아직 끝나지 않은 대상이다. 유효한 구독 중 이 요청의 완료 기록이 없고 시도가 남은 것
const iapExtendTargets = `FROM iap_subscriptions s
	LEFT JOIN iap_extensions e ON e.request_id=$1 AND e.route=s.route AND e.original_id=s.original_id
	WHERE s.state='paid' AND coalesce(s.grace_until, s.expires_at) > now() AND s.user_id IS NOT NULL
	  AND (s.env='production' OR $2) AND s.route = ANY($3)
	  AND e.done_at IS NULL AND coalesce(e.attempts, 0) < $4`

func (s *Kit) iapAdminExtend(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	q := r.URL.Query()
	request := q.Get("request")
	days, err := strconv.Atoi(q.Get("days"))
	if err != nil || days < 1 || days > iap.ExtendMaxDays || request == "" || len(request) > iapExtendRequestMax || !validLookupOrder(request) {
		return bad
	}
	ctx := r.Context()
	// 연장할 수 있는 스토어만
	var routes []string
	for route, store := range s.IAP {
		if _, ok := store.(iap.Extender); ok {
			routes = append(routes, string(route))
		}
	}
	if len(routes) == 0 {
		return keyedError{409, "iap_store_off", "iap_store_off"}
	}
	where, args := iapExtendTargets, []any{request, s.IAPSandbox, routes, iapExtendMaxAttempts}
	if raw := q.Get("user"); raw != "" {
		cfg, err := s.usersConfig()
		if err != nil {
			return err
		}
		user, ok := cfg.parseUser(raw)
		if !ok {
			return bad
		}
		where += " AND s.user_id=$5"
		args = append(args, user)
	}
	out := map[string]any{"request": request, "days": days}
	if q.Get("dry") == "1" {
		var n int
		if err = s.DB.QueryRow(ctx, "SELECT count(*) "+where, args...).Scan(&n); err != nil {
			return err
		}
		out["targets"], out["dry"] = n, true
		writeJSON(w, 200, out)
		return nil
	}
	rows, err := s.DB.Query(ctx, "SELECT s.route, s.original_id, s.expires_at "+where+" ORDER BY s.id LIMIT "+strconv.Itoa(iapExtendBatch), args...)
	if err != nil {
		return err
	}
	type target struct {
		route, original string
		expires         time.Time
	}
	var targets []target
	for rows.Next() {
		var t target
		if err = rows.Scan(&t.route, &t.original, &t.expires); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	var extended, already, failed int
	for _, t := range targets {
		// 운영자가 요청을 끊어도 하던 구독은 끝까지 한다(스토어만 늘고 기록이 빠지지 않게)
		res, err := s.iapExtendOne(context.WithoutCancel(ctx), request, iap.Route(t.route), t.original, days, t.expires)
		switch {
		case err != nil:
			failed++
			log.Printf("iap extend failed: request=%s route=%s original=%s err=%v", request, t.route, iapShortKey(t.original), err)
		case res == iapExtendAlready:
			already++
		default:
			extended++
		}
	}
	var remaining int
	if err = s.DB.QueryRow(ctx, "SELECT count(*) "+where, args...).Scan(&remaining); err != nil {
		return err
	}
	log.Printf("iap admin extend: request=%s days=%d targets=%d extended=%d already=%d failed=%d remaining=%d", request, days, len(targets), extended, already, failed, remaining)
	out["targets"], out["extended"], out["already"], out["failed"], out["remaining"] = len(targets), extended, already, failed, remaining
	writeJSON(w, 200, out)
	return nil
}

const (
	iapExtendDone    = "extended"
	iapExtendAlready = "already"
)

// iapExtendOne은 구독 1건을 한 번만 늘린다.
//  1. 기록 줄을 먼저 쓴다(요청 전 만료일과 함께). 이미 끝난 줄이면 아무것도 하지 않는다
//  2. 전에 시도한 적이 있으면 스토어에 만료일을 다시 묻는다. 요청 전 만료일보다 days일 가까이 늘어 있으면
//     스토어는 이미 처리한 것이다(응답만 못 받음). 부르지 않고 끝난 것으로 적는다
//  3. 시도 횟수를 올리고 스토어를 부른다. 성공하면 구독 줄을 스토어의 답으로 맞추고 끝났다고 적는다
func (s *Kit) iapExtendOne(ctx context.Context, request string, route iap.Route, originalID string, days int, expires time.Time) (string, error) {
	store, ok := s.IAP[route]
	if !ok {
		return "", errors.New("스토어가 꺼져 있음")
	}
	ext, ok := store.(iap.Extender)
	if !ok {
		return "", errors.New("연장할 수 없는 스토어")
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO iap_extensions (request_id, route, original_id, days, expires_before) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (request_id, route, original_id) DO NOTHING`, request, string(route), originalID, days, expires); err != nil {
		return "", err
	}
	var id int64
	var before time.Time
	var attempts, recorded int
	var done *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT id, expires_before, attempts, days, done_at FROM iap_extensions WHERE request_id=$1 AND route=$2 AND original_id=$3`,
		request, string(route), originalID).Scan(&id, &before, &attempts, &recorded, &done); err != nil {
		return "", err
	}
	if done != nil {
		return iapExtendAlready, nil
	}
	if recorded != days {
		return "", fmt.Errorf("같은 요청 이름으로 다른 날수(%d일로 시작한 요청)", recorded)
	}
	finish := func() (string, error) {
		_, err := s.DB.Exec(ctx, `UPDATE iap_extensions e SET done_at=now(), error=NULL,
				expires_after=(SELECT expires_at FROM iap_subscriptions WHERE route=e.route AND original_id=e.original_id)
			WHERE e.id=$1`, id)
		return iapExtendDone, err
	}
	want := before.Add(time.Duration(days)*24*time.Hour - time.Hour)
	if attempts > 0 {
		if _, err := s.iapSyncSubscription(ctx, store, originalID); err != nil {
			return "", fmt.Errorf("다시 묻기: %w", err)
		}
		var now time.Time
		err := s.DB.QueryRow(ctx, "SELECT expires_at FROM iap_subscriptions WHERE route=$1 AND original_id=$2", string(route), originalID).Scan(&now)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		if err == nil && !now.Before(want) {
			return finish()
		}
	}
	if _, err := s.DB.Exec(ctx, "UPDATE iap_extensions SET attempts=attempts+1 WHERE id=$1", id); err != nil {
		return "", err
	}
	storeCtx, cancel := context.WithTimeout(ctx, iapStoreTimeout)
	defer cancel()
	if err := ext.Extend(storeCtx, originalID, days, fmt.Sprintf("%s-%d", request, id)); err != nil {
		if _, e := s.DB.Exec(ctx, "UPDATE iap_extensions SET error=$2 WHERE id=$1", id, err.Error()); e != nil {
			log.Printf("iap extend: error not recorded: %v", e)
		}
		return "", err
	}
	// 스토어는 늘렸다. 구독 줄을 맞추지 못해도 끝난 것으로 적는다(알림과 정기 대조가 맞춘다). 다시 부르면 두 번 늘어난다
	if _, err := s.iapSyncSubscription(ctx, store, originalID); err != nil {
		log.Printf("iap extend: resync failed (store extended): route=%s err=%v", route, err)
	}
	return finish()
}
