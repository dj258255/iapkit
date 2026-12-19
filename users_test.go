package iapkit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 기본값은 예전과 같은 문장이어야 한다(이미 운영 중인 앱이 바뀌지 않게)
func TestUsersDefault(t *testing.T) {
	u, err := (&Kit{}).usersConfig()
	if err != nil {
		t.Fatal(err)
	}
	if u.ref != "users(id)" {
		t.Fatalf("ref=%q", u.ref)
	}
	if u.lock != "SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE" {
		t.Fatalf("lock=%q", u.lock)
	}
	// New에 옵션을 안 주어도 같다
	if u, err = New(nil, nil, Rules{}, false).usersConfig(); err != nil || u.ref != "users(id)" {
		t.Fatalf("New 기본값: %v %v", u, err)
	}
}

// 이름은 SQL에 그대로 들어가므로 이상한 글자는 받지 않는다
func TestUsersRejectsBadNames(t *testing.T) {
	for _, u := range []Users{
		{Table: "users; DROP TABLE x"}, {Table: "Users"}, {Table: "a.b.c"}, {Table: "users", ID: "id)"}, {Table: "\"users\""}, {Table: "1users"},
	} {
		if err := u.Validate(); err == nil {
			t.Errorf("%+v: 받으면 안 된다", u)
		}
		if err := Migrate(context.Background(), nil, WithUsers(u)); err == nil {
			t.Errorf("%+v: Migrate가 받으면 안 된다", u)
		}
		// 틀린 이름으로 만든 Kit은 유저 줄 잠금이 실패한다(결제를 지급하지 않는다). 기본값으로 되돌아가지 않는다
		k := New(nil, nil, Rules{}, false, WithUsers(u))
		if _, err := k.usersConfig(); err == nil {
			t.Errorf("%+v: Kit이 틀린 이름을 기본값으로 덮으면 안 된다", u)
		}
		if err := k.iapLockUser(context.Background(), nil, intUser(1)); err == nil {
			t.Errorf("%+v: 잠금이 실패해야 한다", u)
		}
	}
	if err := (Users{Table: "app.members", ID: "member_id"}).Validate(); err != nil {
		t.Fatal(err)
	}
	k := New(nil, nil, Rules{}, false, WithUsers(Users{Table: "app.members", ID: "member_id"}))
	u, err := k.usersConfig()
	if err != nil || u.ref != "app.members(member_id)" || u.lock != "SELECT member_id FROM app.members WHERE member_id=$1 FOR NO KEY UPDATE" {
		t.Fatalf("설정=%+v err=%v", u, err)
	}
}

// Kit마다 설정이 따로다. 한쪽을 만들어도 다른 쪽(기본값)이 바뀌지 않는다
func TestUsersConfigIsPerKit(t *testing.T) {
	a := New(nil, nil, Rules{}, false, WithUsers(Users{Table: "members", ID: "member_id"}))
	b := New(nil, nil, Rules{}, false)
	c := New(nil, nil, Rules{}, false, WithUsers(Users{Table: "accounts", ID: "account_id"}))
	for k, want := range map[*Kit]string{a: "members(member_id)", b: "users(id)", c: "accounts(account_id)"} {
		if u, err := k.usersConfig(); err != nil || u.ref != want {
			t.Errorf("ref=%v err=%v 기대 %s", u, err, want)
		}
	}
}

// 모든 마이그레이션 파일이 사용자 테이블을 자리 표시({{users}})로만 가리킨다
func TestMigrationsUsePlaceholder(t *testing.T) {
	files, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, name := range files {
		data, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			code, _, _ := strings.Cut(line, "--")
			if strings.Contains(code, "REFERENCES users") || strings.Contains(code, " users(") {
				t.Errorf("%s: users를 직접 가리킨다: %s", name, strings.TrimSpace(line))
			}
			seen += strings.Count(code, "{{users}}")
		}
	}
	if seen == 0 {
		t.Fatal("자리 표시가 하나도 없다")
	}
}

// 마이그레이션 파일을 기본 설정으로 채운 SQL이 예전(자리 표시가 users(id)로만 바뀌던 때)과 글자 단위로 같다.
// 이미 적용한 DB와 새로 만드는 DB의 테이블이 같아야 하므로, 이 값이 바뀌면 이미 나간 파일을 건드렸다는 뜻이다
func TestMigrationsRenderSameAsBefore(t *testing.T) {
	want := map[string]string{
		"001_iap.sql":      "0633f02bcff65a029e47a81f9c407414115b7b0fd5051f0cb3540ecfe919f0e3",
		"002_notices.sql":  "e34c35d7d48e74d7c32326dab46d878b192a32b564f15a78493d711473830100",
		"003_plans.sql":    "de7a9409752fe7d274b139ed2374d2394a7466a11b1dd7737a2351ededc28898",
		"004_intents.sql":  "56b94254e08dadef3bef030ffb5a9f52388eeb52325029e1920056ba2f41c00c",
		"005_order_id.sql": "78f3c42f769245ac6501e0c377ce7b3d143080ad5fb1ce10d859b8f40c5b2b0b",
	}
	files, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	u, _ := buildUsers(Users{})
	for _, name := range files {
		w, ok := want[name]
		if !ok {
			continue // 새 파일은 이 시험이 지키는 대상이 아니다
		}
		data, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(renderMigration(string(data), u)))
		if got := hex.EncodeToString(sum[:]); got != w {
			t.Errorf("%s: 기본 설정으로 채운 SQL이 예전과 다르다(%s)", name, got)
		}
	}
	for name := range want {
		if _, err := migrations.ReadFile("migrations/" + name); err != nil {
			t.Errorf("%s: 이미 나간 마이그레이션 파일이 없다", name)
		}
	}
}

// user_id 칸 정의는 모두 BIGINT로 적혀 있어야 한다(UUID 설정이면 렌더링이 그 줄만 UUID로 바꾼다).
// 다른 타입으로 적힌 user_id 칸이 생기면 UUID 설정에서 FK 타입이 맞지 않으므로 여기서 잡는다
func TestMigrationsUserIDColumnsRender(t *testing.T) {
	files, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	def := regexp.MustCompile(`(?m)^\s+user_id\s+(\w+)`)
	bigint, _ := buildUsers(Users{})
	uuidCfg, _ := buildUsers(Users{IDType: "UUID"})
	total := 0
	for _, name := range files {
		data, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, m := range def.FindAllStringSubmatch(src, -1) {
			// iap_events.user_id(015)는 일부러 TEXT다. 외래 키가 없고 BIGINT·UUID 사용자를 모두 글자로 담는다
			if m[1] == "TEXT" && name == "015_events.sql" {
				continue
			}
			total++
			if m[1] != "BIGINT" {
				t.Errorf("%s: user_id 칸이 %s로 적혀 있다(BIGINT여야 UUID 설정에서 바뀐다)", name, m[1])
			}
		}
		// 기본 설정은 user_id 칸을 건드리지 않는다
		if got := renderMigration(src, bigint); !strings.Contains(got, "user_id") && def.MatchString(src) {
			t.Errorf("%s: 기본 설정 렌더링에서 user_id 칸이 사라졌다", name)
		}
		// UUID 설정은 모든 user_id 칸 정의를 UUID로 바꾼다
		for _, m := range def.FindAllStringSubmatch(renderMigration(src, uuidCfg), -1) {
			if m[1] != "UUID" && !(m[1] == "TEXT" && name == "015_events.sql") {
				t.Errorf("%s: UUID 설정인데 user_id 칸이 %s다", name, m[1])
			}
		}
	}
	if total != 10 { // 019가 iap_payments, iap_billing_keys, iap_consents를, 020이 iap_external_tokens를 더함
		t.Errorf("user_id 칸 정의 %d개, 10개여야 한다(칸을 늘렸으면 이 숫자와 TestMigrateUserIDColumnType을 함께 고친다)", total)
	}
}

// 스키마 하나를 만들어 그 안에서만 도는 연결을 준다(키트 테이블이 서로 부딪히지 않게)
func iapSchemaDB(t *testing.T, label string) (context.Context, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("iapkit_%s_%d_%d", label, os.Getpid(), time.Now().UnixNano()%1_000_000)
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return ctx, db
}

// 이름이 다른 사용자 테이블(members.member_id)에 붙여 본다: 마이그레이션의 FK와 유저 줄 잠금이 그 테이블로 간다
func TestMigrateWithOtherUsersTable(t *testing.T) {
	ctx, db := iapSchemaDB(t, "users")
	if _, err := db.Exec(ctx, "CREATE TABLE members (member_id BIGSERIAL PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	opt := WithUsers(Users{Table: "members", ID: "member_id"})
	if err := Migrate(ctx, db, opt, WithModules(AllModules...)); err != nil {
		t.Fatal(err)
	}
	// 키트 테이블의 FK 가운데 사용자 테이블을 가리키는 것이 있고, 모두 members로 간다
	var toMembers int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM pg_constraint c JOIN pg_class r ON r.oid=c.confrelid JOIN pg_namespace n ON n.oid=r.relnamespace
		WHERE c.contype='f' AND n.nspname=current_schema() AND r.relname='members'`).Scan(&toMembers); err != nil {
		t.Fatal(err)
	}
	if toMembers < 5 {
		t.Fatalf("members를 가리키는 FK=%d, 5개 이상이어야 한다", toMembers)
	}
	var member int64
	if err := db.QueryRow(ctx, "INSERT INTO members DEFAULT VALUES RETURNING member_id").Scan(&member); err != nil {
		t.Fatal(err)
	}
	k := New(db, nil, Rules{}, false, opt)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err = k.iapLockUser(ctx, tx, intUser(member)); err != nil {
		t.Fatalf("유저 줄 잠금: %v", err)
	}
	// 계정 연결 값도 그 유저에게 만들어진다(FK가 members로 가므로 없는 유저면 여기서 실패한다)
	if _, err = k.iapAccountToken(ctx, tx, intUser(member)); err != nil {
		t.Fatalf("계정 연결 값: %v", err)
	}
}

// 한 프로세스에서 사용자 테이블이 다른 Kit 두 개가 각자의 테이블 줄을 잠근다.
// (이전에는 SetUsers가 프로세스 전체 설정이라 둘째 설정이 첫째를 덮어썼다)
func TestTwoKitsLockTheirOwnUsersTables(t *testing.T) {
	ctxA, dbA := iapSchemaDB(t, "kita")
	ctxB, dbB := iapSchemaDB(t, "kitb")
	optA := WithUsers(Users{Table: "members", ID: "member_id"})
	optB := WithUsers(Users{Table: "accounts", ID: "account_id"})
	for _, c := range []struct {
		ctx context.Context
		db  *pgxpool.Pool
		ddl string
		opt Option
	}{
		{ctxA, dbA, "CREATE TABLE members (member_id BIGSERIAL PRIMARY KEY)", optA},
		{ctxB, dbB, "CREATE TABLE accounts (account_id BIGSERIAL PRIMARY KEY)", optB},
	} {
		if _, err := c.db.Exec(c.ctx, c.ddl); err != nil {
			t.Fatal(err)
		}
		if err := Migrate(c.ctx, c.db, c.opt); err != nil {
			t.Fatal(err)
		}
	}
	kitA, kitB := New(dbA, nil, Rules{}, false, optA), New(dbB, nil, Rules{}, false, optB)
	var idA, idB int64
	if err := dbA.QueryRow(ctxA, "INSERT INTO members DEFAULT VALUES RETURNING member_id").Scan(&idA); err != nil {
		t.Fatal(err)
	}
	if err := dbB.QueryRow(ctxB, "INSERT INTO accounts DEFAULT VALUES RETURNING account_id").Scan(&idB); err != nil {
		t.Fatal(err)
	}
	txA, err := dbA.Begin(ctxA)
	if err != nil {
		t.Fatal(err)
	}
	defer txA.Rollback(ctxA)
	txB, err := dbB.Begin(ctxB)
	if err != nil {
		t.Fatal(err)
	}
	defer txB.Rollback(ctxB)
	// 두 Kit이 동시에 각자의 줄을 잡는다. 서로의 설정이 섞이면 없는 테이블이라 여기서 실패한다
	if err = kitA.LockUser(ctxA, txA, idA); err != nil {
		t.Fatalf("A: %v", err)
	}
	if err = kitB.LockUser(ctxB, txB, idB); err != nil {
		t.Fatalf("B: %v", err)
	}
	// 정말 그 테이블의 줄이 잠겼는지: 다른 연결이 NOWAIT로 잡으면 막힌다
	held := func(ctx context.Context, db *pgxpool.Pool, q string, id int64) bool {
		t.Helper()
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var got int64
		err = tx.QueryRow(ctx, q, id).Scan(&got)
		var pe *pgconn.PgError
		return errors.As(err, &pe) && pe.Code == "55P03"
	}
	if !held(ctxA, dbA, "SELECT member_id FROM members WHERE member_id=$1 FOR NO KEY UPDATE NOWAIT", idA) {
		t.Fatal("A의 members 줄이 잠기지 않았다")
	}
	if !held(ctxB, dbB, "SELECT account_id FROM accounts WHERE account_id=$1 FOR NO KEY UPDATE NOWAIT", idB) {
		t.Fatal("B의 accounts 줄이 잠기지 않았다")
	}
	// 각 Kit은 상대 테이블 이름을 모른다: 같은 번호를 상대 DB에서 잠그려 하면 그 DB에 그 테이블이 없어 실패한다
	if err = kitA.LockUser(ctxB, txB, idB); err == nil {
		t.Fatal("A가 B의 DB에서 members를 잠글 수 있으면 안 된다")
	}
}
