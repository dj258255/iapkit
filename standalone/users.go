package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/dj258255/iapkit/kit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 계정 삭제(spec.md 15장). 사용자 번호는 앱 서버가 정하므로, 지운 번호가 다시 만들어지지 않게 삭제 표시를 남긴다.

// errUserDeleted는 지운 번호로 사용자를 만들려 할 때다. HTTP는 410 iap_user_deleted.
var errUserDeleted = errors.New("지운 사용자")

// usersDDL은 삭제 표시 테이블과 iapsrv_spends의 외래 키 규칙이다. 서버가 켤 때마다 돌므로 여러 번 돌려도 같다.
//   - iapsrv_spends.user_id: 처음 판(v0.12까지)은 NOT NULL이고 ON DELETE 규칙이 없어 사용자를 지울 수 없었다.
//     쓴 기록은 결제 기록처럼 남기고(15.1) user_id만 NULL로 둔다. 규칙이 이미 SET NULL이면 아무것도 하지 않는다
const usersDDL = `
CREATE TABLE IF NOT EXISTS iapsrv_deleted_users (
	id         {{id}} PRIMARY KEY,
	deleted_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
DO $$
BEGIN
	IF NOT EXISTS (SELECT 1 FROM pg_constraint
	               WHERE conrelid = 'iapsrv_spends'::regclass AND contype = 'f' AND confdeltype = 'n') THEN
		ALTER TABLE iapsrv_spends ALTER COLUMN user_id DROP NOT NULL;
		ALTER TABLE iapsrv_spends DROP CONSTRAINT IF EXISTS iapsrv_spends_user_id_fkey;
		ALTER TABLE iapsrv_spends ADD CONSTRAINT iapsrv_spends_user_id_fkey
			FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE SET NULL;
	END IF;
END $$;`

// ensureUsersTables는 서버가 켤 때 부른다. 서버 여러 대가 동시에 켜도 DDL이 겹치지 않게 잠근다.
func ensureUsersTables(ctx context.Context, db *pgxpool.Pool, ids idKind) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('iapsrv.ddl', 0))`); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, strings.ReplaceAll(usersDDL, "{{id}}", ids.sqlType())); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockUserID는 사용자 번호 하나의 advisory lock이다(트랜잭션이 끝나면 풀린다).
// 사용자 줄이 아직 없어도 잡을 수 있어서, 만들기와 지우기를 차례로 세운다(spec.md 15.3).
func lockUserID(ctx context.Context, tx pgx.Tx, id any) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('iapsrv.user:' || $1, 0))`, fmt.Sprint(id))
	return err
}

// ensureUser는 처음 보는 번호면 사용자 줄을 만든다. 지운 번호면 errUserDeleted다.
//   - 이미 있는 사용자(거의 모든 요청)는 잠금 없이 한 번 읽고 끝난다
//   - 없으면 잠근 뒤 삭제 표시를 보고 넣는다. 잠그지 않으면, 커밋 전인 삭제의 표시를 못 보고 넣기가 사용자 줄을 기다렸다가
//     삭제가 커밋된 뒤 충돌 없이 들어가 지운 번호가 되살아난다
func ensureUser(ctx context.Context, db *pgxpool.Pool, id any) error {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, id).Scan(&exists); err != nil || exists {
		return err
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockUserID(ctx, tx, id); err != nil {
		return err
	}
	if deleted, err := isDeleted(ctx, tx, id); err != nil || deleted {
		if deleted {
			return errUserDeleted
		}
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO users(id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func isDeleted(ctx context.Context, q querier, id any) (bool, error) {
	var deleted bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM iapsrv_deleted_users WHERE id = $1)`, id).Scan(&deleted)
	return deleted, err
}

// deleteUser는 한 트랜잭션에서 삭제 표시를 남기고 사용자 줄을 지운다. 나머지는 외래 키 규칙(spec.md 15.1)이 처리한다.
// 처음 보는 번호도 표시를 남긴다(사용자 서비스에서 지운 뒤 결제 쪽이 그 번호를 처음 만나는 경우를 막는다).
// 지운 줄이 있을 때만 delete 이벤트를 쓴다. 그래서 같은 요청을 두 번 보내도 이벤트는 한 건이다.
func deleteUser(ctx context.Context, db *pgxpool.Pool, kit *iapkit.Kit, id any) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = iapkit.TagTx(ctx, tx); err != nil { // delete 이벤트에 요청 ID를 싣는다
		return err
	}
	if err = lockUserID(ctx, tx, id); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO iapsrv_deleted_users(id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM users WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		if err = kit.UserDeleted(ctx, tx, id); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// deleteUserHandler는 DELETE /v1/users/{id} 이다. 언제나 204(처음, 다시, 처음 보는 번호 모두). 보내는 쪽은 204를 받을 때까지 다시 보낸다.
func deleteUserHandler(db *pgxpool.Pool, kit *iapkit.Kit, ids idKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := ids.path(w, r)
		if !ok {
			return
		}
		if err := deleteUser(r.Context(), db, kit, id); err != nil {
			log.Printf("사용자 %v 삭제 실패: %v", id, err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "db"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// keepYears는 지운 사용자의 쓴 기록과 삭제 표시를 두는 햇수다(결제 기록 보존과 같다, spec.md 5.9).
const keepYears = 5

// purgeDeleted는 보존 기간이 지난 주인 없는 쓴 기록과 삭제 표시를 지운다. 하루에 한 번 돈다. 여러 서버가 같이 돌려도 결과가 같다.
func purgeDeleted(ctx context.Context, db *pgxpool.Pool) (spends, marks int64, err error) {
	tag, err := db.Exec(ctx, `DELETE FROM iapsrv_spends WHERE user_id IS NULL AND created_at < now() - make_interval(years => $1)`, keepYears)
	if err != nil {
		return 0, 0, err
	}
	spends = tag.RowsAffected()
	tag, err = db.Exec(ctx, `DELETE FROM iapsrv_deleted_users WHERE deleted_at < now() - make_interval(years => $1)`, keepYears)
	if err != nil {
		return spends, 0, err
	}
	return spends, tag.RowsAffected(), nil
}

// startPurge는 켠 지 1분 뒤, 그 뒤로 하루에 한 번 purgeDeleted를 돌린다.
func startPurge(ctx context.Context, db *pgxpool.Pool) {
	go func() {
		t := time.NewTimer(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if s, m, err := purgeDeleted(ctx, db); err != nil {
				log.Printf("지운 사용자 기록 정리 실패: %v", err)
			} else if s+m > 0 {
				log.Printf("지운 사용자 기록 정리: 쓴 기록 %d, 삭제 표시 %d", s, m)
			}
			t.Reset(24 * time.Hour)
		}
	}()
}
