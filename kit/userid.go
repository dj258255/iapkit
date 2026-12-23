package iapkit

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// 사용자 번호는 키트 안에서 userID로 다룬다. 정수(BIGINT) 또는 UUID 한 가지이고, "주인 없음"을 따로 나타낸다.
// 예전에는 int64였고 0이 "주인 없음"이었다. 0도 정상 번호일 수 있고 UUID에는 0이 없으므로, 없음을 값이 아니라 종류로 둔다.
//
// 0값(userID{})이 "주인 없음"이다. 비교는 ==로 한다(종류와 값이 모두 같아야 같다).
// DB에는 없음이 NULL로 들어가고 NULL이 없음으로 읽힌다(pgx의 Int64Valuer, UUIDValuer, Int64Scanner, UUIDScanner).
type userID struct {
	kind userKind
	n    int64
	u    uuid.UUID
}

type userKind uint8

const (
	userNone userKind = iota // 주인 없음(0값)
	userInt
	userUUID
)

func intUser(n int64) userID      { return userID{kind: userInt, n: n} }
func uuidUser(u uuid.UUID) userID { return userID{kind: userUUID, u: u} }

// none은 주인이 없는지다(탈퇴한 계정의 거래, 주인을 모르는 구독 등).
func (u userID) none() bool { return u.kind == userNone }

func (u userID) String() string {
	switch u.kind {
	case userInt:
		return strconv.FormatInt(u.n, 10)
	case userUUID:
		return u.u.String()
	}
	return "-"
}

// jsonValue는 JSON 응답에 싣는 값이다. 정수 번호는 숫자, UUID는 문자열이다.
func (u userID) jsonValue() any {
	switch u.kind {
	case userInt:
		return u.n
	case userUUID:
		return u.u.String()
	}
	return nil
}

// Int64Value는 pgx가 정수 칸에 넣을 값을 읽는 길이다. 없음은 NULL이다.
func (u userID) Int64Value() (pgtype.Int8, error) {
	switch u.kind {
	case userNone:
		return pgtype.Int8{}, nil
	case userInt:
		return pgtype.Int8{Int64: u.n, Valid: true}, nil
	}
	return pgtype.Int8{}, errors.New("iapkit: UUID user number used for an integer column")
}

// UUIDValue는 pgx가 UUID 칸에 넣을 값을 읽는 길이다. 없음은 NULL이다.
func (u userID) UUIDValue() (pgtype.UUID, error) {
	switch u.kind {
	case userNone:
		return pgtype.UUID{}, nil
	case userUUID:
		return pgtype.UUID{Bytes: u.u, Valid: true}, nil
	}
	return pgtype.UUID{}, errors.New("iapkit: integer user number used for a UUID column")
}

// Value는 pgx가 위 둘로 못 넣는 자리(문자열로 변환하는 길)를 위한 것이다.
func (u userID) Value() (driver.Value, error) {
	switch u.kind {
	case userInt:
		return u.n, nil
	case userUUID:
		return u.u.String(), nil
	}
	return nil, nil
}

// ScanInt64는 정수 칸에서 읽는다. NULL은 없음이다.
func (u *userID) ScanInt64(v pgtype.Int8) error {
	if !v.Valid {
		*u = userID{}
		return nil
	}
	*u = intUser(v.Int64)
	return nil
}

// ScanUUID는 UUID 칸에서 읽는다. NULL은 없음이다.
func (u *userID) ScanUUID(v pgtype.UUID) error {
	if !v.Valid {
		*u = userID{}
		return nil
	}
	*u = uuidUser(v.Bytes)
	return nil
}

// userIDKind는 사용자 테이블의 ID 칸 종류다.
type userIDKind uint8

const (
	idBigint userIDKind = iota // 기본
	idUUID
)

// userOf는 앱이 넘긴 사용자 번호(LockUser, Units, Entitlements의 인자, AuthID의 결과)를 키트 안의 값으로 바꾼다.
// 이 Kit의 ID 칸 종류와 맞아야 한다. 정수 칸이면 int64·int·int32, UUID 칸이면 UUID 문자열이나 uuid.UUID다.
// 종류가 안 맞으면 오류다(조용히 변환하지 않는다. 엉뚱한 사용자에게 지급하지 않게).
func (s *Kit) userOf(v any) (userID, error) {
	cfg, err := s.usersConfig()
	if err != nil {
		return userID{}, err
	}
	return cfg.userOf(v)
}

func (c *usersSQL) userOf(v any) (userID, error) {
	switch c.idKind {
	case idUUID:
		switch x := v.(type) {
		case string:
			u, err := uuid.Parse(x)
			if err != nil {
				return userID{}, fmt.Errorf("iapkit: user number %q is not a UUID", x)
			}
			return uuidUser(u), nil
		case uuid.UUID:
			return uuidUser(x), nil
		case [16]byte:
			return uuidUser(x), nil
		}
		return userID{}, fmt.Errorf("iapkit: user number of type %T used with a UUID users table (use string or uuid.UUID)", v)
	default:
		switch x := v.(type) {
		case int64:
			return intUser(x), nil
		case int:
			return intUser(int64(x)), nil
		case int32:
			return intUser(int64(x)), nil
		}
		return userID{}, fmt.Errorf("iapkit: user number of type %T used with a BIGINT users table (use int64)", v)
	}
}

// parseUser는 운영자 주소의 사용자 번호 글자를 읽는다. 정수는 양수만, UUID는 8-4-4-4-12 모양만 받는다.
func (c *usersSQL) parseUser(raw string) (userID, bool) {
	if c.idKind == idUUID {
		if len(raw) != 36 {
			return userID{}, false
		}
		u, err := uuid.Parse(raw)
		if err != nil {
			return userID{}, false
		}
		return uuidUser(u), true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return userID{}, false
	}
	return intUser(n), true
}
