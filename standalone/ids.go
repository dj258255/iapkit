package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/dj258255/iapkit/kit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// idKind는 사용자 번호 종류다(IAPKIT_USER_ID_TYPE). 기본은 BIGINT(1 이상의 정수), UUID면 8-4-4-4-12 글자.
// 번호는 앱 서버가 정한다. 사용자 서비스가 UUID를 쓰면 UUID로 켠다(spec.md 2.4, 이슈 #99).
type idKind struct{ uuid bool }

func parseIDKind(s string) (idKind, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "", "BIGINT":
		return idKind{}, nil
	case "UUID":
		return idKind{uuid: true}, nil
	}
	return idKind{}, fmt.Errorf("IAPKIT_USER_ID_TYPE은 BIGINT 또는 UUID(%q)", s)
}

func (k idKind) sqlType() string {
	if k.uuid {
		return "UUID"
	}
	return "BIGINT"
}

// users는 키트에 넘길 사용자 테이블 설정이다.
func (k idKind) users() iapkit.Option {
	return iapkit.WithUsers(iapkit.Users{Table: "users", ID: "id", IDType: k.sqlType()})
}

// parse는 헤더·경로의 번호 글자를 읽는다. 정수는 1 이상, UUID는 대시가 있는 36자(소문자로 맞춘다)이고 0만으로 된 값은 받지 않는다.
// 돌려주는 값은 int64 또는 UUID 글자다(키트와 SQL 인자로 그대로 쓴다).
func (k idKind) parse(s string) (any, bool) {
	if k.uuid {
		u, err := uuid.Parse(s)
		if err != nil || len(s) != 36 || u == uuid.Nil {
			return nil, false
		}
		return u.String(), true
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return nil, false
	}
	return n, true
}

func (k idKind) want() string {
	if k.uuid {
		return "UUID(8-4-4-4-12)"
	}
	return "1 이상의 정수"
}

// path는 경로의 {id}를 읽는다. 틀리면 400을 쓰고 false다.
func (k idKind) path(w http.ResponseWriter, r *http.Request) (any, bool) {
	id, ok := k.parse(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "사용자 번호는 " + k.want()})
	}
	return id, ok
}

// checkUsersTable은 이미 만든 users.id의 타입이 설정과 같은지 본다. 다르면 켜지 않는다
// (BIGINT로 쌓은 DB를 UUID 설정으로 켜면 키트 테이블과 번호가 맞지 않는다. 옮기는 길은 없다).
func (k idKind) checkUsersTable(ctx context.Context, db *pgxpool.Pool) error {
	var got string
	if err := db.QueryRow(ctx, `SELECT data_type FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'users' AND column_name = 'id'`).Scan(&got); err != nil {
		return err
	}
	if !strings.EqualFold(got, k.sqlType()) {
		return fmt.Errorf("users.id가 %s인데 IAPKIT_USER_ID_TYPE은 %s다. 이미 만든 DB의 번호 종류는 바꿀 수 없다", got, k.sqlType())
	}
	return nil
}
