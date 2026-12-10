package iapkit

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 키트 시험은 PostgreSQL 스키마 하나를 따로 만들어 그 안에서 돈다. 앱(호스트) 시험과 같은 DB(TEST_DATABASE_URL)를 함께 써도
// users 테이블과 키트 테이블이 부딪히지 않는다. 스키마 안에는 키트가 요구하는 가장 작은 users 테이블만 둔다(README "붙이는 법").
var iapTestDSN string

func TestMain(m *testing.M) {
	os.Exit(runWithSchema(m))
}

func runWithSchema(m *testing.M) int {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		return m.Run() // DB 시험은 각자 건너뛴다
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer admin.Close()
	schema := fmt.Sprintf("iapkit_test_%d_%d", os.Getpid(), time.Now().UnixNano()%1_000_000)
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	u, err := url.Parse(dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	iapTestDSN = u.String()
	db, err := pgxpool.New(ctx, iapTestDSN)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_, err = db.Exec(ctx, "CREATE TABLE users (id BIGSERIAL PRIMARY KEY, created_at TIMESTAMPTZ NOT NULL DEFAULT now())")
	db.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// covebookIAPRules는 시험용 규칙이다. 책장 한켠의 규칙(server/internal/server/iap.go)과 같은 값을 쓴다:
// 대상은 연도 책장("2026"), 대상마다 3칸까지. 키트가 앱 말(선반·연도)을 모르고도 그 규칙대로 도는지 본다.
var covebookIAPRules = Rules{
	TargetRequired: true,
	ValidTarget: func(s string) bool {
		y, err := strconv.Atoi(s)
		return err == nil && y >= 2000 && y <= 9999 && strconv.Itoa(y) == s
	},
	Cap:  3,
	Hold: 5 * time.Minute,
}

// iapTestKit은 시험용 호스트를 붙인 키트다. 로그인 토큰은 "u<유저 번호>", 운영자는 ADMIN_TOKEN과 같은 X-Admin-Token이다.
func iapTestKit(db *pgxpool.Pool, opts ...Option) *Kit {
	k := New(db, nil, covebookIAPRules, false, opts...)
	k.iapRefundCap = 1_000_000 // 시험들이 한 DB를 같이 써서 24시간 환불 수가 쌓인다. 상한 시험만 따로 낮춘다
	k.Auth = func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer u")
		user, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil {
			fail(w, unauthorized)
			return 0, false
		}
		return user, true
	}
	k.Admin = func(r *http.Request) bool {
		want, got := os.Getenv("ADMIN_TOKEN"), r.Header.Get("X-Admin-Token")
		return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
	}
	return k
}

// Handler는 시험에서 키트 경로만 붙인 핸들러다.
func (s *Kit) Handler() http.Handler {
	m := http.NewServeMux()
	s.Routes(m)
	return m
}

// 경보는 로그와 함께 OnAlert로도 간다. 없으면 로그만 남는다(패닉 없음)
func TestKitAlertHook(t *testing.T) {
	k := &Kit{}
	k.alert("no hook")
	var got []string
	k.OnAlert = func(m string) { got = append(got, m) }
	k.alert("google purchase unconfirmed for 49h")
	if len(got) != 1 || got[0] != "google purchase unconfirmed for 49h" {
		t.Fatalf("hook got %v", got)
	}
}

// 받지 않은 알림의 로그는 종류마다 1분에 몇 줄까지만 남기고, 다음 분의 첫 줄에 적지 않은 수를 붙인다
func TestIAPRejectLogThrottle(t *testing.T) {
	k := &Kit{}
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	logged := 0
	for i := 0; i < 1000; i++ {
		if _, ok := k.iapRejectLine("apple", "unverified", errors.New("bad signature"), now.Add(time.Duration(i)*time.Millisecond)); ok {
			logged++
		}
	}
	if logged != iapRejectLogPerMin {
		t.Fatalf("logged %d lines in one minute, want %d", logged, iapRejectLogPerMin)
	}
	// 다른 종류는 따로 센다
	if line, ok := k.iapRejectLine("google", "auth", nil, now); !ok || !strings.Contains(line, "route=google reason=auth") || strings.Contains(line, "err=") {
		t.Fatalf("other kind: %q %v", line, ok)
	}
	// 다음 분의 첫 줄에 그사이 적지 않은 수가 붙는다
	line, ok := k.iapRejectLine("apple", "unverified", errors.New("bad signature"), now.Add(time.Minute))
	if !ok || !strings.Contains(line, "err=bad signature") || !strings.Contains(line, "(995 more not logged") {
		t.Fatalf("next minute: %q %v", line, ok)
	}
	if line, ok = k.iapRejectLine("apple", "unverified", nil, now.Add(time.Minute+time.Second)); !ok || strings.Contains(line, "more not logged") {
		t.Fatalf("second line of the minute: %q %v", line, ok)
	}
}
