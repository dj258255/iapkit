package iapkit

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// 운영자 지급(grants, 2026-12-18): 스토어 결제 없이 권한(예: plus)을 준다. 운영진 · 시험 계정 · 보상에 쓴다.
//
//   - 구독 테이블이 아니라 iap_grants에 둔다(migrations/014). 거래 · 장부 · 매출 지표에는 들어가지 않는다
//   - 권한 계산(iapEntitlements)과 GET /iap/me의 entitlements에 함께 들어간다. /iap/me의 grants에 지금 유효한 것만 싣는다
//   - 같은 사람 · 같은 권한에 다시 주면 앞의 것을 닫고 새로 연다(기한 바꾸기). 회수는 revoked_at을 채운다. 줄은 지우지 않는다
//   - 스토어 구독과 겹쳐도 된다. 권한은 둘 중 하나라도 유효하면 있다
//
// 경로(운영자만, Kit.Admin):
//
//	POST /admin/iap/users/{id}/grants   {"entitlement":"plus", "expiresAt":"2027-01-17T23:59:59+09:00" | null, "reason":"운영진"}
//	                                    → 201 {"grant":{...}, "replaced":[닫은 지급 번호]}
//	POST /admin/iap/grants/{id}/revoke  → 200 {"grant":{...}} (이미 닫혔으면 "already":true)
//	GET  /admin/iap/grants              → 200 {"grants":[지금 유효한 지급, 최근 것부터 500건]}
//	GET  /admin/iap/users/{id}          → 응답의 grants에 그 사람의 지급 전부(닫힌 것 포함)
const (
	iapGrantReasonMax = 200
	iapGrantMaxYears  = 10 // 기한은 10년 안. 더 길게 주려면 기한 없음(null)으로 준다
	iapGrantListMax   = 500
)

// iapGrantActive는 지금 유효한 지급의 조건이다(별칭 g)
const iapGrantActive = `g.revoked_at IS NULL AND (g.expires_at IS NULL OR g.expires_at > now())`

const iapGrantCols = `g.id, g.user_id, g.entitlement, g.expires_at, g.reason, g.granted_by, g.created_at, g.revoked_at, g.revoked_by`

func (s *Kit) routeGrants(m *http.ServeMux) {
	m.HandleFunc("POST /admin/iap/users/{id}/grants", s.wrap(s.iapAdminGrant))
	m.HandleFunc("POST /admin/iap/grants/{id}/revoke", s.wrap(s.iapAdminRevokeGrant))
	m.HandleFunc("GET /admin/iap/grants", s.wrap(s.iapAdminGrants))
}

// iapUserGrants는 사용자에게 지금 유효한 지급이다. GET /iap/me의 grants. 사유와 준 사람은 싣지 않는다(운영자 메모다)
func iapUserGrants(ctx context.Context, q dbtx, user userID) ([]map[string]any, error) {
	rows, err := q.Query(ctx, `SELECT g.entitlement, g.expires_at, g.created_at FROM iap_grants g
		WHERE g.user_id=$1 AND `+iapGrantActive+` ORDER BY g.entitlement, g.created_at DESC`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var ent string
		var expires *time.Time
		var created time.Time
		if err = rows.Scan(&ent, &expires, &created); err != nil {
			return nil, err
		}
		g := map[string]any{"entitlement": ent, "expiresAt": nil, "grantedAt": created.UTC().Format(time.RFC3339)}
		if expires != nil {
			g["expiresAt"] = expires.UTC().Format(time.RFC3339)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// iapGrantInput은 지급 요청의 본문을 읽고 확인한다
func iapGrantInput(r *http.Request, now time.Time) (entitlement string, expires *time.Time, reason string, err error) {
	var body struct {
		Entitlement string  `json:"entitlement"`
		ExpiresAt   *string `json:"expiresAt"`
		Reason      string  `json:"reason"`
	}
	if err = decode(r, &body); err != nil {
		return
	}
	entitlement, reason = strings.TrimSpace(body.Entitlement), strings.TrimSpace(body.Reason)
	if entitlement == "" || len(entitlement) > 64 || reason == "" || utf8.RuneCountInString(reason) > iapGrantReasonMax || !utf8.ValidString(reason) {
		return "", nil, "", bad
	}
	if body.ExpiresAt != nil && *body.ExpiresAt != "" {
		t, perr := time.Parse(time.RFC3339, *body.ExpiresAt)
		if perr != nil || !t.After(now) || t.After(now.AddDate(iapGrantMaxYears, 0, 0)) {
			return "", nil, "", bad
		}
		expires = &t
	}
	return
}

func (s *Kit) iapAdminGrant(w http.ResponseWriter, r *http.Request) error {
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
	entitlement, expires, reason, err := iapGrantInput(r, time.Now())
	if err != nil {
		return err
	}
	who, _ := s.adminName(r)
	ctx := r.Context()
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// 상품 목록에 있는 권한만 준다(오타로 아무 효과 없는 지급이 생기지 않게)
	var known bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM iap_products WHERE entitlement=$1)`, entitlement).Scan(&known); err != nil {
		return err
	}
	if !known {
		return apiError{422, "iap_grant_unknown", "상품 목록에 없는 권한이에요"}
	}
	// 유저 줄을 잠근다: 같은 사람에게 두 운영자가 동시에 주어도 유효한 지급이 하나만 남는다. 없는 사용자면 404
	if err = s.iapLockUser(ctx, tx, user); err != nil {
		return err
	}
	replaced := []int64{}
	rows, err := tx.Query(ctx, `UPDATE iap_grants g SET revoked_at=now(), revoked_by=$3
		WHERE g.user_id=$1 AND g.entitlement=$2 AND `+iapGrantActive+` RETURNING g.id`, user, entitlement, who)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		replaced = append(replaced, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	var id int64
	if err = tx.QueryRow(ctx, `INSERT INTO iap_grants(user_id, entitlement, expires_at, reason, granted_by) VALUES($1,$2,$3,$4,$5) RETURNING id`,
		user, entitlement, expires, reason, who).Scan(&id); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	grant, err := s.iapGrantRow(ctx, id)
	if err != nil {
		return err
	}
	writeJSON(w, 201, map[string]any{"grant": grant, "replaced": replaced})
	return nil
}

func (s *Kit) iapAdminRevokeGrant(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return bad
	}
	who, _ := s.adminName(r)
	ctx := r.Context()
	// iapBegin으로 연다: 요청 ID를 심어 grant_revoke 이벤트에 싣는다(spec.md 2.6). 한 문장이라도 트랜잭션 밖에서 쓰면 이벤트에 ID가 빠진다
	tx, err := iapBegin(ctx, s.DB)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `UPDATE iap_grants SET revoked_at=now(), revoked_by=$2 WHERE id=$1 AND revoked_at IS NULL`, id, who)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	grant, err := s.iapGrantRow(ctx, id)
	if err != nil {
		return err // 없는 번호면 404
	}
	out := map[string]any{"grant": grant}
	if tag.RowsAffected() == 0 {
		out["already"] = true
	}
	writeJSON(w, 200, out)
	return nil
}

func (s *Kit) iapAdminGrants(w http.ResponseWriter, r *http.Request) error {
	if !s.adminOK(r) {
		return notFound
	}
	rows, err := iapAdminRows(r.Context(), s.DB, `SELECT `+iapGrantCols+` FROM iap_grants g WHERE `+iapGrantActive+`
		ORDER BY g.created_at DESC, g.id DESC LIMIT `+strconv.Itoa(iapGrantListMax))
	if err != nil {
		return err
	}
	writeJSON(w, 200, map[string]any{"grants": rows})
	return nil
}

// iapGrantRow는 지급 한 줄을 운영자 화면 모양으로 준다. 없으면 pgx.ErrNoRows(404)
func (s *Kit) iapGrantRow(ctx context.Context, id int64) (map[string]any, error) {
	rows, err := iapAdminRows(ctx, s.DB, `SELECT `+iapGrantCols+`, (`+iapGrantActive+`) AS active FROM iap_grants g WHERE g.id=$1`, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, pgx.ErrNoRows
	}
	return rows[0], nil
}
