package iapkit

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// Users는 앱의 사용자 테이블이다. 키트 테이블이 이 테이블을 FK로 가리키고, 유저 단위 잠금도 이 테이블의 줄에 건다.
// 빈 값은 기본값이다: Table은 "users", ID는 "id", IDType은 "BIGINT". ID 칸은 기본 키(또는 UNIQUE)여야 한다.
// Table에는 스키마를 붙일 수 있다("app.members").
// IDType은 ID 칸의 타입이다. "BIGINT"(기본) 또는 "UUID"(대소문자 무관). 키트 테이블의 user_id 칸이 이 타입으로 만들어진다.
// UUID이면 앱은 사용자 번호를 문자열(또는 uuid.UUID)로 넘긴다(AuthID, LockUser, Units, Entitlements).
//
// 설정은 Kit과 Migrate가 각자 받는다(WithUsers). 프로세스 전체 설정은 없다.
// 한 프로세스에서 사용자 테이블이 다른 Kit을 여러 개 만들 수 있다(예: DB가 둘인 서버).
type Users struct {
	Table  string
	ID     string
	IDType string
}

// usersSQL은 Users에서 만든 SQL 조각이다. 만든 뒤 바뀌지 않는다.
type usersSQL struct {
	ref    string     // 마이그레이션의 FK 대상: users(id)
	lock   string     // 유저 줄 잠금 문장
	idKind userIDKind // ID 칸 종류
	idType string     // 마이그레이션의 user_id 칸 타입: BIGINT 또는 UUID
	idOut  string     // 운영자 응답에서 user_id를 읽는 식(UUID는 글자로)
}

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
	s := &usersSQL{
		ref:    u.Table + "(" + u.ID + ")",
		lock:   "SELECT " + u.ID + " FROM " + u.Table + " WHERE " + u.ID + "=$1 FOR NO KEY UPDATE",
		idKind: idBigint,
		idType: "BIGINT",
		idOut:  "user_id",
	}
	switch strings.ToUpper(u.IDType) {
	case "", "BIGINT":
	case "UUID":
		s.idKind, s.idType, s.idOut = idUUID, "UUID", "user_id::text"
	default:
		return nil, fmt.Errorf("iapkit users id type %q: use BIGINT or UUID", u.IDType)
	}
	return s, nil
}

// Validate는 이름이 SQL에 안전하게 들어갈 수 있는지 본다. New는 오류를 돌려주지 않으므로,
// 앱이 서버를 켤 때 한 번 불러 두면 설정 실수를 켜는 순간 알 수 있다.
func (u Users) Validate() error {
	_, err := buildUsers(u)
	return err
}

// Option은 New와 Migrate에 주는 설정이다.
type Option func(*options)

type options struct {
	users      Users
	accounting *Accounting             // 장부 설정(WithAccounting, journal.go). New만 본다
	feeBasis   func(FeeInput) FeeBasis // 수수료 기준 설정(WithFeeBasis, journal.go). New만 본다
}

// WithUsers는 앱의 사용자 테이블을 알려 준다. 기본(users(id))과 다를 때만 준다.
// New와 Migrate에 같은 값을 준다. 이미 Migrate를 돌린 DB에서 이름을 바꾸면 FK는 따라 바뀌지 않는다.
// 테이블 이름을 바꾸는 것은 앱의 마이그레이션이 한다.
// 이름이 틀렸으면 Migrate는 오류를 돌려주고, New로 만든 Kit은 유저 줄 잠금이 모두 실패한다(결제를 지급하지 않는다).
func WithUsers(u Users) Option {
	return func(o *options) { o.users = u }
}

func applyOptions(opts []Option) options {
	var o options
	for _, f := range opts {
		if f != nil {
			f(&o)
		}
	}
	return o
}

// 기본 설정(users(id))의 SQL 조각. 한 번 만들면 바뀌지 않는다.
var defaultUsers = sync.OnceValue(func() *usersSQL {
	s, _ := buildUsers(Users{})
	return s
})

// usersConfig는 이 Kit의 사용자 테이블 설정이다. New 없이 만든 Kit(&Kit{})은 기본값이다.
func (s *Kit) usersConfig() (*usersSQL, error) {
	if s.usersErr != nil {
		return nil, s.usersErr
	}
	if s.users == nil {
		return defaultUsers(), nil
	}
	return s.users, nil
}
