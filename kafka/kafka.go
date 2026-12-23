// Package kafka는 iapkit의 권한 변경 이벤트를 Kafka 토픽으로 낸다(docs/msa.md 4.3).
//
// 핵심 라이브러리(iapkit)는 Kafka를 모른다. 이 모듈이 iapkit.EventPublisher를 franz-go로 구현한다.
//
//	pub, err := kafka.New([]string{"kafka:9092"}, "iapkit.entitlements")
//	kit.Publishers = []iapkit.Publisher{{Name: "kafka", Out: pub}}
//	kit.StartWorker(ctx) // 이름마다 서버 한 대만 낸다
//
// 메시지
//   - 키: 사용자 번호(글자). 같은 사용자의 이벤트는 같은 파티션에 차례대로 들어간다
//   - 값: iapkit.Event JSON {"id","type","userId","reason","at","cursor"}
//   - 헤더: event-id, event-type, 있으면 request-id(권한을 바꾼 요청의 X-Request-Id)
//
// 최소 한 번이다. 내고 나서 커서를 적기 전에 죽으면 같은 이벤트가 다시 나간다. 소비자는 event-id로 거른다.
// 소비자는 순서에 기대지 않고 이벤트를 받으면 권한을 다시 읽는다(msa.md 4.2).
package kafka

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/dj258255/iapkit/kit"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Publisher는 iapkit.EventPublisher다.
type Publisher struct {
	client *kgo.Client
	topic  string
}

// New는 브로커에 붙는 Publisher를 만든다. opts로 TLS·SASL 같은 franz-go 설정을 더한다.
// 기본값: 멱등 생산자(franz-go 기본), 모든 복제본 확인(acks=all). 토픽은 미리 만들어 둔다(자동 생성에 기대지 않는다).
func New(brokers []string, topic string, opts ...kgo.Opt) (*Publisher, error) {
	if len(brokers) == 0 || topic == "" {
		return nil, errors.New("kafka: 브로커와 토픽이 있어야 한다")
	}
	base := []kgo.Opt{
		kgo.SeedBrokers(brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.DefaultProduceTopic(topic),
		// 같은 키는 같은 파티션(기본 분배기는 키 해시)
		kgo.ProducerLinger(0),
	}
	c, err := kgo.NewClient(append(base, opts...)...)
	if err != nil {
		return nil, err
	}
	return &Publisher{client: c, topic: topic}, nil
}

// Publish는 묶음을 내고 브로커가 모두 받을 때까지 기다린다. 하나라도 실패하면 오류다(키트가 묶음 전체를 다시 낸다).
func (p *Publisher) Publish(ctx context.Context, events []iapkit.Event) error {
	recs := make([]*kgo.Record, len(events))
	for i, ev := range events {
		v, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		recs[i] = &kgo.Record{
			Topic: p.topic,
			Key:   []byte(ev.UserID),
			Value: v,
			Headers: []kgo.RecordHeader{
				{Key: "event-id", Value: []byte(ev.ID)},
				{Key: "event-type", Value: []byte(ev.Type)},
			},
		}
		if ev.RequestID != "" {
			recs[i].Headers = append(recs[i].Headers, kgo.RecordHeader{Key: "request-id", Value: []byte(ev.RequestID)})
		}
	}
	return p.client.ProduceSync(ctx, recs...).FirstErr()
}

// Ping은 브로커에 닿는지 본다(켤 때 확인용).
func (p *Publisher) Ping(ctx context.Context) error { return p.client.Ping(ctx) }

// Close는 남은 요청을 보내고 연결을 닫는다.
func (p *Publisher) Close() { p.client.Close() }

var _ iapkit.EventPublisher = (*Publisher)(nil)
