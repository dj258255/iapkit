// iapkit-kafka-relay는 결제 DB의 권한 변경 이벤트(iap_events)를 Kafka로 옮기는 중계기다.
//
// 단독 서버(구성 C)나 Java판처럼 앱 안에서 Kafka 출구를 켤 수 없는 곳 옆에 띄운다. 결제 DB에만 붙고 HTTP를 열지 않는다.
// 여러 대 띄워도 이름(IAPKIT_KAFKA_NAME)마다 한 대만 낸다.
//
// 환경 변수
//
//	DATABASE_URL          결제 DB(키트 마이그레이션 015 이상). 스키마는 search_path로
//	IAPKIT_KAFKA_BROKERS  쉼표로 나눈 브로커 주소
//	IAPKIT_KAFKA_TOPIC    낼 토픽(미리 만들어 둔다)
//	IAPKIT_KAFKA_NAME     커서 이름(기본 kafka). 웹훅 이름과 겹치면 안 된다
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dj258255/iapkit"
	"github.com/dj258255/iapkit/kafka"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var brokers []string
	for _, b := range strings.Split(os.Getenv("IAPKIT_KAFKA_BROKERS"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			brokers = append(brokers, b)
		}
	}
	name := os.Getenv("IAPKIT_KAFKA_NAME")
	if name == "" {
		name = "kafka"
	}
	pub, err := kafka.New(brokers, os.Getenv("IAPKIT_KAFKA_TOPIC"))
	if err != nil {
		log.Fatal(err)
	}
	defer pub.Close()
	db, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	// DB와 브로커가 늦게 뜰 수 있다(compose). 30초까지 기다린다
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		err = db.Ping(ctx)
		if err == nil {
			err = pub.Ping(ctx)
		}
		if err == nil || time.Now().After(end) || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		log.Fatal(err)
	}
	// 스토어 설정이 없는 키트로 충분하다(꺼내 가기와 커서만 쓴다)
	kit := iapkit.New(db, nil, iapkit.Rules{}, false)
	log.Printf("relay %s → %v topic %s", name, brokers, os.Getenv("IAPKIT_KAFKA_TOPIC"))
	if err = kit.RunPublisher(ctx, iapkit.Publisher{Name: name, Out: pub}); err != nil {
		log.Fatal(err)
	}
}
