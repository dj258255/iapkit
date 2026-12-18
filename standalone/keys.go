package main

// 서비스 키(#94). 앱 서버와 다른 서비스가 X-Iapkit-Secret에 싣는 값이다.
//
//   - 키는 DB 테이블 iapsrv_keys에 SHA-256 해시로만 둔다. 원문은 만들 때 한 번만 보여 준다
//   - 여러 키를 동시에 받는다. 바꾸는 순서: 새 키 만들기 → 부르는 쪽이 새 키로 바꾸기 → 옛 키 만료(docs/standalone.md)
//   - 환경 변수 IAPKIT_SHARED_SECRET은 이름이 "env"인 키로 계속 받는다(이 기능 전의 설정이 그대로 돈다)
//   - 운영자 비밀(IAPKIT_ADMIN_SECRET)은 여기에 넣지 않는다. 운영자 경로는 다른 문이다
//
// 해시에 salt를 쓰지 않는 이유: 키는 서버가 만든 32바이트 무작위 값이라 사전 공격이 통하지 않는다. 그래서 해시로 바로 찾을 수 있다.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	keyPrefix = "iapk_"
	// 환경 변수로 받은 공유 비밀의 이름
	envKeyName = "env"
)

// keyRecheck는 받아 둔 키 정보를 DB에서 다시 읽는 간격이다. 만료시키거나 지운 키는 이 시간 안에 모든 서버에서 막힌다.
// 새 키는 기다릴 필요가 없다(메모리에 없으면 바로 DB에서 찾는다). 시험에서만 바꾼다
var keyRecheck = 10 * time.Second

var keyNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

const keysDDL = `CREATE TABLE IF NOT EXISTS iapsrv_keys (
	name         TEXT PRIMARY KEY CHECK (name ~ '^[a-z0-9][a-z0-9_-]{0,31}$' AND name <> 'env'),
	key_hash     BYTEA NOT NULL UNIQUE CHECK (length(key_hash) = 32),
	created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	expires_at   TIMESTAMPTZ,
	last_used_at TIMESTAMPTZ)`

// keyring은 요청의 키가 누구 것인지 찾는다. 찾은 결과를 keyRecheck 동안 메모리에 둔다.
type keyring struct {
	db      *pgxpool.Pool
	envHash [32]byte // 환경 변수 비밀의 해시. 없으면 0
	hasEnv  bool
	recheck time.Duration
	now     func() time.Time

	mu    sync.Mutex
	cache map[[32]byte]keyEntry
}

type keyEntry struct {
	name     string
	expires  time.Time // 0이면 만료 없음
	loadedAt time.Time
}

func newKeyring(db *pgxpool.Pool, envSecret string) *keyring {
	k := &keyring{db: db, recheck: keyRecheck, now: time.Now, cache: map[[32]byte]keyEntry{}}
	if envSecret != "" {
		k.envHash, k.hasEnv = sha256.Sum256([]byte(envSecret)), true
	}
	return k
}

// lookup은 키 원문을 받아 그 키의 이름을 준다. 없거나 만료됐으면 ok=false.
// DB 오류는 err로 돌려준다(그때는 401이 아니라 503이다. 키가 맞는 요청을 401로 거절하면 부르는 쪽이 키를 의심한다).
func (k *keyring) lookup(ctx context.Context, secret string) (name string, ok bool, err error) {
	if secret == "" {
		return "", false, nil
	}
	h := sha256.Sum256([]byte(secret))
	if k.hasEnv && subtle.ConstantTimeCompare(h[:], k.envHash[:]) == 1 {
		return envKeyName, true, nil
	}
	// 우리가 만든 모양이 아니면 DB를 보지 않는다(틀린 값을 마구 보내는 요청이 DB를 두드리지 못하게)
	if k.db == nil || len(secret) != len(keyPrefix)+64 || secret[:len(keyPrefix)] != keyPrefix {
		return "", false, nil
	}
	now := k.now()
	k.mu.Lock()
	e, hit := k.cache[h]
	k.mu.Unlock()
	if !hit || now.Sub(e.loadedAt) >= k.recheck {
		// 메모리에 없거나 오래됐으면 DB에서 찾고, 찾은 김에 마지막 사용 시각을 적는다(키마다 서버마다 recheck에 한 번)
		var exp *time.Time
		err = k.db.QueryRow(ctx, `UPDATE iapsrv_keys SET last_used_at = now() WHERE key_hash = $1 RETURNING name, expires_at`, h[:]).Scan(&e.name, &exp)
		if errors.Is(err, pgx.ErrNoRows) {
			k.mu.Lock()
			delete(k.cache, h)
			k.mu.Unlock()
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		e.expires, e.loadedAt = time.Time{}, now
		if exp != nil {
			e.expires = *exp
		}
		k.mu.Lock()
		k.cache[h] = e
		k.mu.Unlock()
	}
	if !e.expires.IsZero() && !now.Before(e.expires) {
		return "", false, nil
	}
	return e.name, true, nil
}

// newKey는 새 키 원문을 만든다. iapk_ + 64자 16진수
func newKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return keyPrefix + hex.EncodeToString(b), nil
}

// ensureKeysTable은 키 테이블을 만든다(서버를 켤 때와 keys 명령 앞에서).
func ensureKeysTable(ctx context.Context, db *pgxpool.Pool) error {
	_, err := db.Exec(ctx, keysDDL)
	return err
}

// countUsableKeys는 지금 쓸 수 있는 키 수다. 환경 변수 비밀이 없을 때 서버를 켤지 정하는 데 쓴다.
func countUsableKeys(ctx context.Context, db *pgxpool.Pool) (int, error) {
	var n int
	err := db.QueryRow(ctx, `SELECT count(*) FROM iapsrv_keys WHERE expires_at IS NULL OR expires_at > now()`).Scan(&n)
	return n, err
}

// runKeys는 `iapkit-server keys …` 명령이다. 서버를 켜지 않고 키만 다룬다.
//
//	keys add <이름> [-expires 720h]   새 키를 만들고 원문을 한 번만 출력한다
//	keys list                         이름, 만든 때, 만료, 마지막 사용(원문과 해시는 보이지 않는다)
//	keys expire <이름> [-in 168h]     만료 시각을 정한다. -in 0이면 바로 막는다
//	keys delete <이름>                지운다. 다른 서버의 메모리에서는 최대 10초 뒤 막힌다
func runKeys(ctx context.Context, db *pgxpool.Pool, args []string, out io.Writer) error {
	if err := ensureKeysTable(ctx, db); err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New("사용법: keys add|list|expire|delete")
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet("keys "+cmd, flag.ContinueOnError)
	fs.SetOutput(out)
	expires := fs.Duration("expires", 0, "add: 만료까지 남은 시간(0이면 만료 없음)")
	in := fs.Duration("in", 0, "expire: 지금부터 이 시간 뒤에 만료")
	// 이름을 먼저 쓰고 옵션을 뒤에 써도 되게 한다(keys add app -expires 720h)
	var name string
	if len(rest) > 0 && len(rest[0]) > 0 && rest[0][0] != '-' {
		name, rest = rest[0], rest[1:]
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if name == "" && fs.NArg() > 0 {
		name = fs.Arg(0)
	}
	needName := func() error {
		if !keyNameRe.MatchString(name) || name == envKeyName {
			return fmt.Errorf("키 이름은 소문자·숫자·_·- 32자 이하이고 %q가 아니어야 한다: %q", envKeyName, name)
		}
		return nil
	}
	switch cmd {
	case "add":
		if err := needName(); err != nil {
			return err
		}
		if *expires < 0 {
			return errors.New("-expires는 0 이상")
		}
		key, err := newKey()
		if err != nil {
			return err
		}
		h := sha256.Sum256([]byte(key))
		var exp any
		if *expires > 0 {
			exp = time.Now().Add(*expires)
		}
		tag, err := db.Exec(ctx, `INSERT INTO iapsrv_keys(name, key_hash, expires_at) VALUES ($1, $2, $3) ON CONFLICT (name) DO NOTHING`, name, h[:], exp)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("이미 있는 이름: %s(바꾸려면 새 이름으로 만들고 옛 키를 만료한다)", name)
		}
		_, err = fmt.Fprintf(out, "%s\n", key)
		return err
	case "list":
		rows, err := db.Query(ctx, `SELECT name, created_at, expires_at, last_used_at FROM iapsrv_keys ORDER BY created_at`)
		if err != nil {
			return err
		}
		defer rows.Close()
		fmt.Fprintln(out, "이름\t만든 때\t만료\t마지막 사용")
		for rows.Next() {
			var n string
			var c time.Time
			var e, u *time.Time
			if err = rows.Scan(&n, &c, &e, &u); err != nil {
				return err
			}
			fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", n, c.UTC().Format(time.RFC3339), fmtTime(e, "없음"), fmtTime(u, "-"))
		}
		return rows.Err()
	case "expire":
		if err := needName(); err != nil {
			return err
		}
		if *in < 0 {
			return errors.New("-in은 0 이상")
		}
		tag, err := db.Exec(ctx, `UPDATE iapsrv_keys SET expires_at = now() + make_interval(secs => $2) WHERE name = $1`, name, in.Seconds())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("없는 키: %s", name)
		}
		return nil
	case "delete":
		if err := needName(); err != nil {
			return err
		}
		tag, err := db.Exec(ctx, `DELETE FROM iapsrv_keys WHERE name = $1`, name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("없는 키: %s", name)
		}
		return nil
	}
	return fmt.Errorf("모르는 명령: keys %s", cmd)
}

func fmtTime(t *time.Time, none string) string {
	if t == nil {
		return none
	}
	return t.UTC().Format(time.RFC3339)
}
