package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/dj258255/iapkit/iap"
	"github.com/dj258255/iapkit/kit"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	ctx := context.Background()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL이 필요하다 (예: postgres://localhost:5432/iapkit_example?sslmode=disable)")
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	// 진짜 스토어는 환경 변수로 켠다(docs/server.md의 환경 변수 표). 키가 없으면 EXAMPLE_FAKE=1로 가짜 스토어를 쓴다
	stores, sandbox := iapkit.StoresFromEnv(), iapkit.SandboxFromEnv()
	fake := os.Getenv("EXAMPLE_FAKE") == "1"
	if fake {
		stores = fakeStores()
	}
	h, kit, err := build(ctx, db, stores, sandbox)
	if err != nil {
		log.Fatal(err)
	}
	if fake {
		mux := h.(*http.ServeMux)
		mux.HandleFunc("POST /dev/fake-purchase", devFakePurchase(stores[iap.RouteApple].(*iap.Fake)))
		log.Print("가짜 스토어로 켰다. 진짜 결제는 되지 않는다")
	}
	// 정기 처리: 알림 재시도, 스토어 확인, 환불, 빠진 알림 메우기. 서버마다 하나씩 돌아도 된다(DB 잠금으로 겹치지 않는다)
	kit.StartWorker(ctx)

	addr := ":" + envOr("PORT", "8080")
	log.Printf("listening on %s (iap=%v)", addr, kit.Enabled())
	log.Fatal(http.ListenAndServe(addr, h))
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
