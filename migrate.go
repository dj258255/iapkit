package iapkit

import (
	"context"
	"embed"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 키트의 테이블(iap_*)은 키트가 만든다. 앱의 마이그레이션과 번호를 나눠 쓰지 않는다(키트를 다른 앱에 붙여도 번호가 부딪히지 않게).
// 적용한 파일은 iapkit_schema_history에 남는다. 앱은 자기 마이그레이션(users 테이블을 만드는 것) 뒤에 Migrate를 부른다.
//
//go:embed migrations/*.sql migrations/modules.txt
var migrations embed.FS

// Module은 앱이 켤 때만 테이블을 만드는 기능 묶음이다(spec.md 6.1). 핵심 테이블(원장, 구독, 알림, 상품, 고지, 지급 등)은 늘 만든다.
type Module string

const (
	ModuleLedger      Module = "ledger" // 회계 장부와 정산 대사(009~011). WithAccounting을 쓰려면 켠다
	ModuleEvents      Module = "events" // 권한 변경 이벤트와 웹훅·Publisher(015, 016, 018)
	ModuleWebPayments Module = "web"    // 스토어 밖 결제(019, spec.md 16장)
)

// AllModules는 모든 선택 모듈이다. 시험과 "전부 켜기"에 쓴다.
var AllModules = []Module{ModuleLedger, ModuleEvents, ModuleWebPayments}

// WithModules는 Migrate가 만들 선택 모듈을 알려 준다. 핵심 테이블은 주지 않아도 만든다.
// 이미 깔린 모듈은 주지 않아도 계속 따라간다(v0.12.0 이전에 Migrate한 DB는 모든 모듈이 깔려 있다).
func WithModules(m ...Module) Option {
	return func(o *options) { o.modules = append(o.modules, m...) }
}

// migrationModules는 modules.txt를 읽어 번호 → 모듈을 준다. 없는 번호는 핵심이다.
func migrationModules() (map[int]Module, error) {
	data, err := migrations.ReadFile("migrations/modules.txt")
	if err != nil {
		return nil, err
	}
	known := map[Module]bool{}
	for _, m := range AllModules {
		known[m] = true
	}
	out := map[int]Module{}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if !known[Module(f[0])] || len(f) < 2 {
			return nil, fmt.Errorf("iapkit modules.txt: bad line %q", line)
		}
		for _, v := range f[1:] {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("iapkit modules.txt: bad version %q", v)
			}
			if _, dup := out[n]; dup {
				return nil, fmt.Errorf("iapkit modules.txt: version %d listed twice", n)
			}
			out[n] = Module(f[0])
		}
	}
	return out, nil
}

// migrationFiles는 migrations/<번호>_<설명>.sql 파일을 번호 순으로 준다. 번호는 1부터 빈틈없이 이어져야 한다.
func migrationFiles() ([]string, error) {
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	type file struct {
		version int
		name    string
	}
	var files []file
	for _, e := range entries {
		if e.Name() == "modules.txt" {
			continue // 모듈 목록(migrationModules)
		}
		head, _, ok := strings.Cut(e.Name(), "_")
		v, err := strconv.Atoi(head)
		if !ok || err != nil || !strings.HasSuffix(e.Name(), ".sql") {
			return nil, fmt.Errorf("iapkit migration %s: name must be <version>_<description>.sql", e.Name())
		}
		files = append(files, file{v, e.Name()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].version < files[j].version })
	out := make([]string, len(files))
	for i, f := range files {
		if f.version != i+1 {
			return nil, fmt.Errorf("iapkit migration %s: versions must be 1..n without gaps", f.name)
		}
		out[i] = f.name
	}
	return out, nil
}

// Migrate는 키트의 테이블을 만들거나 고친다. 여러 서버가 동시에 불러도 한 번만 적용한다(트랜잭션 잠금).
// 핵심 테이블은 늘 만들고, 선택 모듈은 WithModules로 켠 것과 이미 깔린 것만 만든다.
// 앱 DB에 사용자 테이블이 먼저 있어야 한다(키트 테이블이 유저를 가리킨다). 기본은 users(id BIGINT PRIMARY KEY)이고,
// 이름이 다르면 WithUsers로 알려 준다(New에도 같은 값을 준다).
func Migrate(ctx context.Context, db *pgxpool.Pool, opts ...Option) error {
	o := applyOptions(opts)
	users, err := buildUsers(o.users)
	if err != nil {
		return err
	}
	files, err := migrationFiles()
	if err != nil {
		return err
	}
	modOf, err := migrationModules()
	if err != nil {
		return err
	}
	for v := range modOf {
		if v > len(files) {
			return fmt.Errorf("iapkit modules.txt: version %d has no file", v)
		}
	}
	want := map[Module]bool{}
	for _, m := range o.modules {
		if !slices.Contains(AllModules, m) {
			return fmt.Errorf("iapkit: unknown module %q", m)
		}
		want[m] = true
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('iapkit.migrate', 0))"); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS iapkit_schema_history (version integer PRIMARY KEY, name text NOT NULL, installed_at timestamptz NOT NULL DEFAULT now())"); err != nil {
		return err
	}
	var newer bool
	if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM iapkit_schema_history WHERE version>$1)", len(files)).Scan(&newer); err != nil {
		return err
	}
	if newer {
		return fmt.Errorf("iapkit schema has newer migrations; review before starting this server")
	}
	rows, err := tx.Query(ctx, "SELECT version FROM iapkit_schema_history")
	if err != nil {
		return err
	}
	done := map[int]bool{}
	for rows.Next() {
		var v int
		if err = rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		done[v] = true
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, v := range migrationPlan(len(files), modOf, done, want) {
		name := files[v-1]
		data, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		// 파일 안의 {{users}}는 앱의 사용자 테이블(WithUsers, 기본 users(id))로 바뀐다
		if _, err = tx.Exec(ctx, renderMigration(string(data), users)); err != nil {
			return fmt.Errorf("iapkit migration %s: %w", name, err)
		}
		if _, err = tx.Exec(ctx, "INSERT INTO iapkit_schema_history(version, name) VALUES ($1,$2)", v, name); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// migrationPlan은 이번에 적용할 번호를 차례로 준다: 아직 적용하지 않은 핵심 파일과, 켠 모듈 · 이미 깔린 모듈의 파일.
// 파일 하나라도 적용된 모듈은 깔린 것으로 보고 계속 따라간다(설정에서 빠져도 새 파일을 받는다).
// Java판 IapMigrator.plan과 같은 규칙이다.
func migrationPlan(n int, modOf map[int]Module, done map[int]bool, want map[Module]bool) []int {
	on := map[Module]bool{}
	for m, ok := range want {
		on[m] = ok
	}
	for v := range done {
		if m, ok := modOf[v]; ok {
			on[m] = true
		}
	}
	var out []int
	for v := 1; v <= n; v++ {
		if done[v] {
			continue
		}
		if m, ok := modOf[v]; ok && !on[m] {
			continue // 켜지 않은 모듈. 나중에 켜면 그때 적용한다
		}
		out = append(out, v)
	}
	return out
}

// 마이그레이션 파일은 java/의 스타터도 같은 SQL로 읽는다(파일이 한 벌). 그래서 user_id 칸의 타입에는 자리 표시를 넣지 않고,
// 파일에는 BIGINT로 적어 둔다. UUID 사용자 테이블일 때만 Go가 user_id 칸 정의의 BIGINT를 UUID로 바꾼다.
// 기본(BIGINT)이면 {{users}}만 채우므로 예전과 글자 단위로 같다. 어느 줄이 바뀌는지는 시험이 지킨다(users_test.go).
var userIDColumn = regexp.MustCompile(`(?m)^(\s+user_id\s+)BIGINT\b`)

// renderMigration은 파일 안의 자리 표시({{users}})를 설정으로 채우고, UUID 설정이면 user_id 칸의 타입을 UUID로 바꾼다.
func renderMigration(sql string, u *usersSQL) string {
	sql = strings.ReplaceAll(sql, "{{users}}", u.ref)
	if u.idKind == idUUID {
		sql = userIDColumn.ReplaceAllString(sql, "${1}UUID")
	}
	return sql
}
