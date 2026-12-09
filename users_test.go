package iapkit

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 기본값은 예전과 같은 문장이어야 한다(이미 운영 중인 앱이 바뀌지 않게)
func TestUsersDefault(t *testing.T) {
	if got := userRef(); got != "users(id)" {
		t.Fatalf("ref=%q", got)
	}
	if got := userLockSQL(); got != "SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE" {
		t.Fatalf("lock=%q", got)
	}
}

// 이름은 SQL에 그대로 들어가므로 이상한 글자는 받지 않는다
func TestSetUsersRejectsBadNames(t *testing.T) {
	t.Cleanup(func() { _ = SetUsers(Users{}) })
	for _, u := range []Users{
		{Table: "users; DROP TABLE x"}, {Table: "Users"}, {Table: "a.b.c"}, {Table: "users", ID: "id)"}, {Table: "\"users\""}, {Table: "1users"},
	} {
		if err := SetUsers(u); err == nil {
			t.Errorf("%+v: 받으면 안 된다", u)
		}
	}
	if got := userRef(); got != "users(id)" {
		t.Fatalf("거절한 뒤에도 기본값이어야 한다: %q", got)
	}
	if err := SetUsers(Users{Table: "app.members", ID: "member_id"}); err != nil {
		t.Fatal(err)
	}
	if got := userRef(); got != "app.members(member_id)" {
		t.Fatalf("ref=%q", got)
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

// 이름이 다른 사용자 테이블(members.member_id)에 붙여 본다: 마이그레이션의 FK와 유저 줄 잠금이 그 테이블로 간다
func TestMigrateWithOtherUsersTable(t *testing.T) {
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
	schema := fmt.Sprintf("iapkit_users_%d_%d", os.Getpid(), time.Now().UnixNano()%1_000_000)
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
	if _, err = db.Exec(ctx, "CREATE TABLE members (member_id BIGSERIAL PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err = SetUsers(Users{Table: "members", ID: "member_id"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = SetUsers(Users{}) })
	if err = Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	// 키트 테이블의 FK 가운데 사용자 테이블을 가리키는 것이 있고, 모두 members로 간다
	var toMembers int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM pg_constraint c JOIN pg_class r ON r.oid=c.confrelid JOIN pg_namespace n ON n.oid=r.relnamespace
		WHERE c.contype='f' AND n.nspname=$1 AND r.relname='members'`, schema).Scan(&toMembers); err != nil {
		t.Fatal(err)
	}
	if toMembers < 5 {
		t.Fatalf("members를 가리키는 FK=%d, 5개 이상이어야 한다", toMembers)
	}
	var member int64
	if err = db.QueryRow(ctx, "INSERT INTO members DEFAULT VALUES RETURNING member_id").Scan(&member); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err = iapLockUser(ctx, tx, member); err != nil {
		t.Fatalf("유저 줄 잠금: %v", err)
	}
	// 계정 연결 값도 그 유저에게 만들어진다(FK가 members로 가므로 없는 유저면 여기서 실패한다)
	if _, err = iapAccountToken(ctx, tx, member); err != nil {
		t.Fatalf("계정 연결 값: %v", err)
	}
}
