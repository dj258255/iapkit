package iapkit

import (
	"fmt"
	"regexp"
	"sync/atomic"
)

// Users는 앱의 사용자 테이블이다. 키트 테이블이 이 테이블을 FK로 가리키고, 유저 단위 잠금도 이 테이블의 줄에 건다.
// 빈 값은 기본값이다: Table은 "users", ID는 "id". ID 칸은 BIGINT이고 기본 키(또는 UNIQUE)여야 한다.
// Table에는 스키마를 붙일 수 있다("app.members").
type Users struct {
	Table string
	ID    string
}

type usersSQL struct {
	ref  string // 마이그레이션의 FK 대상: users(id)
	lock string // 유저 줄 잠금 문장
}

var users atomic.Pointer[usersSQL]

// 이름은 SQL에 그대로 들어간다. 작은따옴표·세미콜론이 낄 수 없게 글자를 제한한다(따옴표로 싸야 하는 이름은 받지 않는다)
var userIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
var userTableIdent = regexp.MustCompile(`^[a-z_][a-z0-9_]*(\.[a-z_][a-z0-9_]*)?$`)

func buildUsers(u Users) (*usersSQL, error) {
	if u.Table == "" {
		u.Table = "users"
	}
	if u.ID == "" {
		u.ID = "id"
	}
	if !userTableIdent.MatchString(u.Table) || !userIdent.MatchString(u.ID) {
		return nil, fmt.Errorf("iapkit users table %q(%q): use lower-case letters, digits and _ only", u.Table, u.ID)
	}
	return &usersSQL{
		ref:  u.Table + "(" + u.ID + ")",
		lock: "SELECT " + u.ID + " FROM " + u.Table + " WHERE " + u.ID + "=$1 FOR NO KEY UPDATE",
	}, nil
}

// SetUsers는 앱의 사용자 테이블을 알려 준다. 기본(users(id))과 다를 때만, 서버를 켤 때 Migrate와 New보다 먼저 한 번 부른다.
// 프로세스 전체에 적용된다(한 프로세스는 한 DB의 한 사용자 테이블을 쓴다고 본다).
// 이미 Migrate를 돌린 DB에서 이름을 바꾸면 FK는 따라 바뀌지 않는다. 테이블 이름을 바꾸는 것은 앱의 마이그레이션이 한다.
func SetUsers(u Users) error {
	s, err := buildUsers(u)
	if err != nil {
		return err
	}
	users.Store(s)
	return nil
}

func currentUsers() *usersSQL {
	if s := users.Load(); s != nil {
		return s
	}
	s, _ := buildUsers(Users{})
	return s
}

func userRef() string     { return currentUsers().ref }
func userLockSQL() string { return currentUsers().lock }
