package iapkit

import (
	"context"
	"errors"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dj258255/iapkit/migrations"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 선택 모듈(spec.md 6.1): 핵심만 깐 DB에서 키트가 돌고, 모듈을 나중에 켜도 되고, 이미 깔린 모듈은 따라간다.

func TestMigrationModulesFile(t *testing.T) {
	got, err := migrationModules()
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]Module{9: ModuleLedger, 10: ModuleLedger, 11: ModuleLedger, 15: ModuleEvents, 16: ModuleEvents, 18: ModuleEvents, 19: ModuleWebPayments, 20: ModuleWebPayments, 21: ModuleWebPayments, 22: ModuleWebPayments}
	if len(got) != len(want) {
		t.Fatalf("modules.txt: %v", got)
	}
	for v, m := range want {
		if got[v] != m {
			t.Errorf("%d: %q, %q여야 한다", v, got[v], m)
		}
	}
}

func TestMigrationPlan(t *testing.T) {
	modOf := map[int]Module{2: ModuleLedger, 4: ModuleEvents, 5: ModuleEvents}
	set := func(v ...int) map[int]bool {
		m := map[int]bool{}
		for _, x := range v {
			m[x] = true
		}
		return m
	}
	cases := []struct {
		name string
		done map[int]bool
		want map[Module]bool
		plan []int
	}{
		{"새 DB, 핵심만", set(), nil, []int{1, 3, 6}},
		{"새 DB, 이벤트 켬", set(), map[Module]bool{ModuleEvents: true}, []int{1, 3, 4, 5, 6}},
		{"핵심만 깐 DB에 나중에 장부를 켬", set(1, 3, 6), map[Module]bool{ModuleLedger: true}, []int{2}},
		// 이벤트 파일 하나(4)가 깔린 DB: 설정에 없어도 새 이벤트 파일(5)을 받는다
		{"깔린 모듈은 따라간다", set(1, 2, 3, 4), nil, []int{5, 6}},
		{"다 깔림", set(1, 2, 3, 4, 5, 6), nil, nil},
	}
	for _, c := range cases {
		if got := migrationPlan(6, modOf, c.done, c.want); !slices.Equal(got, c.plan) {
			t.Errorf("%s: %v, %v여야 한다", c.name, got, c.plan)
		}
	}
}

// 핵심 파일은 모듈 테이블을 가리키지 않고, 모듈 파일은 다른 모듈 테이블을 가리키지 않는다.
// 그래야 모듈을 나중에(번호가 더 큰 핵심 파일 뒤에) 적용해도 결과가 같다
func TestMigrationModuleBoundaries(t *testing.T) {
	modOf, err := migrationModules()
	if err != nil {
		t.Fatal(err)
	}
	files, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	// 모듈마다 그 모듈이 만드는 테이블 이름
	created := regexp.MustCompile(`(?m)^CREATE (?:UNLOGGED )?TABLE (iap_[a-z_]+)`)
	tables := map[Module][]string{}
	sqls := map[int]string{}
	comment := regexp.MustCompile(`--[^\n]*`)
	for i, name := range files {
		data, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		sqls[i+1] = comment.ReplaceAllString(string(data), "")
		if m, ok := modOf[i+1]; ok {
			for _, c := range created.FindAllStringSubmatch(string(data), -1) {
				tables[m] = append(tables[m], c[1])
			}
		}
	}
	for v, sql := range sqls {
		mine := modOf[v] // 핵심이면 ""
		for m, list := range tables {
			if m == mine {
				continue
			}
			for _, tbl := range list {
				if regexp.MustCompile(`\b` + tbl + `\b`).MatchString(sql) {
					t.Errorf("%s(%q)가 모듈 %s의 테이블 %s를 가리킨다", files[v-1], mine, m, tbl)
				}
			}
		}
	}
	if len(tables[ModuleLedger]) == 0 || len(tables[ModuleEvents]) == 0 || len(tables[ModuleWebPayments]) == 0 {
		t.Fatalf("모듈 테이블을 못 찾음: %v", tables)
	}
}

// coreDB는 핵심 테이블만 깐 새 스키마다(WithModules 없이 Migrate).
func coreDB(t *testing.T) (context.Context, *pgxpool.Pool) {
	ctx, db := iapSchemaDB(t, "core")
	if _, err := db.Exec(ctx, "CREATE TABLE users (id BIGSERIAL PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	return ctx, db
}

func iapTables(t *testing.T, ctx context.Context, db *pgxpool.Pool) []string {
	t.Helper()
	rows, err := db.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema=current_schema() AND table_name LIKE 'iap\_%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestCoreOnlyKit(t *testing.T) {
	ctx, db := coreDB(t)
	tables := iapTables(t, ctx, db)
	if len(tables) != 14 {
		t.Fatalf("핵심 테이블 %d개, 14개여야 한다: %v", len(tables), tables)
	}
	for _, off := range []string{"iap_journal", "iap_events", "iap_payments", "iap_recon_reports", "iap_webhook_state"} {
		if slices.Contains(tables, off) {
			t.Errorf("켜지 않은 모듈의 %s가 생겼다", off)
		}
	}

	// 핵심 기능(구독 제출 → 권한)은 그대로 돈다
	e := newIAPEnvOn(t, ctx, db)
	token, user := e.user()
	orig, txn := iapTestID(t, "orig"), iapTestID(t, "txn")
	e.apple.Purchases[txn] = e.subscription(orig, txn, e.accountToken(token), time.Now().UTC().Add(10*24*time.Hour).Truncate(time.Second))
	if code, body := e.submit(token, "apple", e.plus, txn, false); code != 200 {
		t.Fatalf("제출: %d %v", code, body)
	}
	if !hasEntitlement(e.me(token), "plus") {
		t.Fatal("핵심만 깐 DB에서 권한이 없다")
	}

	// 정기 처리 한 바퀴와 보관 정리가 모듈 테이블 없이 돈다(장부 · 이벤트 단계는 건너뛴다)
	if _, err := e.srv.iapSweep(ctx); err != nil {
		t.Fatalf("정기 처리: %v", err)
	}
	if _, err := e.srv.iapPurgeOldRecords(ctx, true); err != nil {
		t.Fatalf("보관 정리: %v", err)
	}
	// 이벤트: 꺼내 가기는 ErrModuleOff, 계정 삭제 알림은 할 일이 없다
	if _, err := e.srv.Events(ctx, "", 10); !errors.Is(err, ErrModuleOff) {
		t.Fatalf("Events: %v", err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.srv.UserDeleted(ctx, tx, user); err != nil {
		t.Fatalf("UserDeleted: %v", err)
	}
	_ = tx.Rollback(ctx)
	if err := e.srv.RunPublisher(ctx, Publisher{Name: "p", Out: nopPublisher{}}); !errors.Is(err, ErrModuleOff) {
		t.Fatalf("RunPublisher: %v", err)
	}

	// 운영자 장부 경로: 운영자에게는 iap_module_off, 아닌 사람에게는 그냥 없는 경로
	t.Setenv("ADMIN_TOKEN", "test-admin-token")
	for _, path := range []string{"/admin/iap/ledger/health", "/admin/iap/ledger/journal", "/admin/iap/recon/reports", "/admin/iap/webhooks"} {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Admin-Token", "test-admin-token")
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		if rec.Code != 404 || !strings.Contains(rec.Body.String(), "iap_module_off") {
			t.Errorf("운영자 %s: %d %s", path, rec.Code, rec.Body.String())
		}
		rec = httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 404 || strings.Contains(rec.Body.String(), "iap_module_off") {
			t.Errorf("운영자 아님 %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}

	// 나중에 이벤트 모듈을 켠다: 같은 Kit이 다음 호출부터 이벤트를 본다(켜지지 않음은 기억하지 않는다)
	if err := Migrate(ctx, db, WithModules(ModuleEvents)); err != nil {
		t.Fatalf("이벤트 켜기: %v", err)
	}
	orig2, txn2 := iapTestID(t, "orig2"), iapTestID(t, "txn2")
	token2, _ := e.user()
	e.apple.Purchases[txn2] = e.subscription(orig2, txn2, e.accountToken(token2), time.Now().UTC().Add(10*24*time.Hour).Truncate(time.Second))
	if code, body := e.submit(token2, "apple", e.plus, txn2, false); code != 200 {
		t.Fatalf("켠 뒤 제출: %d %v", code, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		page, err := e.srv.Events(ctx, "", 10)
		if err != nil {
			t.Fatalf("켠 뒤 Events: %v", err)
		}
		if len(page.Events) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("켠 뒤 구매 이벤트가 안 보인다")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 다시 WithModules 없이 Migrate해도 이벤트 모듈은 그대로고, 장부 · 웹 결제는 여전히 없다
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	tables = iapTables(t, ctx, db)
	if !slices.Contains(tables, "iap_events") || slices.Contains(tables, "iap_journal") || slices.Contains(tables, "iap_payments") {
		t.Fatalf("이벤트만 켠 뒤 테이블: %v", tables)
	}
	if len(tables) != 18 {
		t.Fatalf("핵심 14 + 이벤트 4 = 18이어야 하는데 %d", len(tables))
	}
}

// 이벤트를 켠 DB에 나중에 장부와 웹 결제를 켜면, 번호가 더 큰 핵심 파일 뒤에 적용돼도 모두 켠 DB와 같은 모양이다
func TestModulesLaterMatchAllAtOnce(t *testing.T) {
	ctx, later := coreDB(t)
	if err := Migrate(ctx, later, WithModules(ModuleEvents)); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, later, WithModules(ModuleLedger, ModuleWebPayments)); err != nil {
		t.Fatal(err)
	}
	ctx2, all := iapSchemaDB(t, "all")
	if _, err := all.Exec(ctx2, "CREATE TABLE users (id BIGSERIAL PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx2, all, WithModules(AllModules...)); err != nil {
		t.Fatal(err)
	}
	shape := func(ctx context.Context, db *pgxpool.Pool) string {
		var s string
		if err := db.QueryRow(ctx, `SELECT
			(SELECT string_agg(table_name||'.'||column_name||':'||data_type||':'||is_nullable||':'||coalesce(column_default,''), ',' ORDER BY table_name, column_name)
			   FROM information_schema.columns WHERE table_schema=current_schema() AND table_name LIKE 'iap\_%')
			||'|'||(SELECT string_agg(indexname, ',' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema())
			||'|'||(SELECT string_agg(tgname, ',' ORDER BY tgname) FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
			   JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND NOT t.tgisinternal)
			||'|'||(SELECT string_agg(p.proname||md5(p.prosrc), ',' ORDER BY p.proname) FROM pg_proc p
			   JOIN pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname=current_schema())`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if a, b := shape(ctx, later), shape(ctx2, all); a != b {
		t.Fatalf("나중에 켠 DB와 한 번에 켠 DB의 모양이 다르다\n나중: %.400s\n한번: %.400s", a, b)
	}
}

type nopPublisher struct{}

func (nopPublisher) Publish(context.Context, []Event) error { return nil }
