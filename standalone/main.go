package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/dj258255/iapkit/iap"
	"github.com/dj258255/iapkit/kit"
	"github.com/jackc/pgx/v5/pgxpool"
)

// appID는 가짜 스토어가 돌려줄 앱 ID다(IAPKIT_FAKE=1일 때만 쓴다). 진짜 스토어는 IAP_APPLE_BUNDLE_ID 등을 따른다.
const appID = "com.example.app"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL이 필요하다 (예: postgres://user:pass@db:5432/iapkit?sslmode=disable)")
	}
	// `iapkit-server keys …`: 서버를 켜지 않고 서비스 키만 다룬다(keys.go)
	if len(os.Args) > 1 && os.Args[1] == "keys" {
		db, err := pgxpool.New(ctx, dsn)
		if err != nil {
			log.Fatal(err)
		}
		defer db.Close()
		if err = runKeys(ctx, db, os.Args[2:], os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	cat, err := loadCatalog(os.Getenv("IAPKIT_CATALOG_FILE"))
	if err != nil {
		log.Fatal(err)
	}
	cfg := config{
		Secret:      os.Getenv("IAPKIT_SHARED_SECRET"),
		AdminSecret: os.Getenv("IAPKIT_ADMIN_SECRET"),
		Fake:        os.Getenv("IAPKIT_FAKE") == "1",
		WebhookURL:  os.Getenv("IAPKIT_WEBHOOK_URL"),
		Sandbox:     iapkit.SandboxFromEnv(),
		Catalog:     cat,
	}
	if cfg.IDs, err = parseIDKind(os.Getenv("IAPKIT_USER_ID_TYPE")); err != nil {
		log.Fatal(err)
	}
	if cfg.Modules, err = parseModules(os.Getenv("IAPKIT_MODULES")); err != nil {
		log.Fatal(err)
	}
	for _, sec := range strings.Split(os.Getenv("IAPKIT_WEBHOOK_SECRET"), ",") {
		if sec = strings.TrimSpace(sec); sec != "" {
			cfg.WebhookSecrets = append(cfg.WebhookSecrets, sec)
		}
	}
	var stores map[iap.Route]iap.Store
	if cfg.Fake && iapkit.EnvEnabled() {
		log.Fatal("IAPKIT_FAKE=1과 IAP_ENABLED=1을 함께 쓸 수 없다")
	}
	if cfg.Fake {
		stores = fakeStores(appID)
		log.Print("가짜 스토어로 켰다(IAPKIT_FAKE=1). 진짜 결제는 되지 않고 /dev/fake-purchase로 누구나(비밀을 가진 쪽이) 권한을 만들 수 있다. 운영에서 켜지 않는다")
	} else {
		stores = iapkit.StoresFromEnv()
	}

	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	// compose에서 DB가 늦게 뜰 수 있다. 잠깐 기다린다
	if err = waitDB(ctx, db, 30*time.Second); err != nil {
		log.Fatal(err)
	}
	h, kit, err := build(ctx, db, cfg, stores)
	if err != nil {
		log.Fatal(err)
	}
	// 정기 처리: 알림 재시도, 스토어 확인, 환불, 빠진 알림 메우기. 서버가 여러 대여도 DB 잠금으로 겹치지 않는다
	kit.StartWorker(ctx)
	// 지운 사용자의 쓴 기록과 삭제 표시를 5년 뒤 지운다(키트의 보존 정리와 따로 돈다)
	startPurge(ctx, db)

	srv := &http.Server{Addr: ":" + envOr("PORT", "8080"), Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Printf("listening on %s (iap=%v fake=%v admin=%v)", srv.Addr, kit.Enabled(), cfg.Fake, cfg.AdminSecret != "")
	if err = srv.ListenAndServe(); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func waitDB(ctx context.Context, db *pgxpool.Pool, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		err := db.Ping(ctx)
		if err == nil || time.Now().After(deadline) || ctx.Err() != nil {
			return err
		}
		time.Sleep(time.Second)
	}
}

// loadCatalog는 파는 것의 목록 파일(JSON)을 읽는다. 파일 모양은 catalog.example.json. 경로가 비면 빈 목록이다
// (이미 DB에 상품이 있는 서버를 다시 켤 때). 목록에 없는 상품의 구매는 받아도 아무것도 주지 못한다.
func loadCatalog(path string) (iapkit.Catalog, error) {
	var c iapkit.Catalog
	if path == "" {
		log.Print("IAPKIT_CATALOG_FILE이 없다. 상품을 넣지 않는다(DB에 이미 있는 상품만 판다)")
		return c, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	return c, dec.Decode(&c)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// parseModules는 IAPKIT_MODULES(쉼표로 가른 ledger, events, web)를 읽는다. 비면 기본(events)이다.
// 이미 깔린 모듈은 적지 않아도 계속 따라간다(spec.md 6.1).
func parseModules(v string) ([]iapkit.Module, error) {
	var out []iapkit.Module
	for _, f := range strings.Split(v, ",") {
		f = strings.TrimSpace(strings.ToLower(f))
		if f == "" {
			continue
		}
		m := iapkit.Module(f)
		if !slices.Contains(iapkit.AllModules, m) {
			return nil, fmt.Errorf("IAPKIT_MODULES: %q는 모르는 모듈이다(ledger, events, web)", f)
		}
		out = append(out, m)
	}
	return out, nil
}
