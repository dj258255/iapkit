package kafka

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dj258255/iapkit/kit"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
)

// 진짜 PostgreSQL과 Kafka가 있어야 한다: TEST_DATABASE_URL, TEST_KAFKA_BROKERS(쉼표). CI의 kafka 작업이 둘 다 띄운다.

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL이 없다")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("iapkit_kafka_%d_%d", os.Getpid(), time.Now().UnixNano()%1_000_000)
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	u, _ := url.Parse(dsn)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if _, err = db.Exec(ctx, `CREATE TABLE users (id BIGINT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err = iapkit.Migrate(ctx, db, iapkit.WithModules(iapkit.ModuleEvents)); err != nil {
		t.Fatal(err)
	}
	return db
}

func testBrokers(t *testing.T) []string {
	b := os.Getenv("TEST_KAFKA_BROKERS")
	if b == "" {
		t.Skip("TEST_KAFKA_BROKERS가 없다")
	}
	return strings.Split(b, ",")
}

func newTopic(t *testing.T, brokers []string) string {
	t.Helper()
	c, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	topic := fmt.Sprintf("iapkit-test-%d", time.Now().UnixNano())
	resp, err := kadm.NewClient(c).CreateTopics(context.Background(), 3, 1, nil, topic)
	if err == nil {
		err = resp.Error()
	}
	if err != nil {
		t.Fatal(err)
	}
	return topic
}

// crashing은 진짜 Publisher를 감싸 n번에 한 번, 낸 직후 ctx를 끊는다(커서를 적기 전에 죽기)
type crashing struct {
	inner  *Publisher
	every  int64
	calls  atomic.Int64
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (c *crashing) Publish(ctx context.Context, evs []iapkit.Event) error {
	err := c.inner.Publish(ctx, evs)
	if c.calls.Add(1)%c.every == 0 {
		c.mu.Lock()
		if c.cancel != nil {
			c.cancel()
		}
		c.mu.Unlock()
	}
	return err
}

// 끝 기준(이슈 #97): 이벤트를 넣는 동안 중계기를 계속 죽였다 살려도 모든 이벤트가 토픽에 있다.
// 같은 사용자의 이벤트는 처음 나타난 차례가 커서 차례와 같다(같은 키 → 같은 파티션)
func TestRelaySurvivesRestarts(t *testing.T) {
	brokers := testBrokers(t)
	db := testDB(t)
	topic := newTopic(t, brokers)
	ctx := context.Background()
	pub, err := New(brokers, topic)
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	kit := iapkit.New(db, nil, iapkit.Rules{}, false)
	out := &crashing{inner: pub, every: 3}

	// 처음 켠 출구는 그때 보이는 끝에서 시작한다(spec.md 14.7). 커서 줄을 먼저 만들고 이벤트를 넣는다
	{
		sctx, cancel := context.WithCancel(ctx)
		go func() {
			for {
				var n int
				_ = db.QueryRow(ctx, `SELECT count(*) FROM iap_webhook_state WHERE name='kafka'`).Scan(&n)
				if n == 1 {
					cancel()
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		_ = kit.RunPublisher(sctx, iapkit.Publisher{Name: "kafka", Out: pub})
	}

	// 이벤트를 넣는 쪽: 사용자 7명에게 300건
	const users, total = 7, 300
	var wrote sync.WaitGroup
	wrote.Add(1)
	go func() {
		defer wrote.Done()
		for i := 0; i < total; i++ {
			if _, err := db.Exec(ctx, `SELECT iap_event($1, 'grant')`, strconv.Itoa(1+i%users)); err != nil {
				t.Error(err)
				return
			}
			if i%25 == 0 {
				time.Sleep(20 * time.Millisecond)
			}
		}
	}()

	// 중계기: 켜고, 잠깐 돌리고, 죽이기를 되풀이한다. 둘을 함께 돌려 한 대만 내는지도 본다
	restarts := 0
	deadline := time.Now().Add(60 * time.Second)
	for {
		rctx, cancel := context.WithCancel(ctx)
		out.mu.Lock()
		out.cancel = cancel
		out.mu.Unlock()
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _ = kit.RunPublisher(rctx, iapkit.Publisher{Name: "kafka", Out: out}) }()
		}
		time.Sleep(time.Duration(50+restarts%4*40) * time.Millisecond)
		cancel()
		wg.Wait()
		restarts++
		var delivered int
		_ = db.QueryRow(ctx, `SELECT COALESCE((SELECT delivered FROM iap_webhook_state WHERE name='kafka'), 0)`).Scan(&delivered)
		if restarts >= 10 && delivered >= total {
			break
		}
		if time.Now().After(deadline) {
			var attempts int
			var lastErr *string
			var next time.Time
			_ = db.QueryRow(ctx, `SELECT attempts, last_error, next_at FROM iap_webhook_state WHERE name='kafka'`).Scan(&attempts, &lastErr, &next)
			t.Fatalf("60초 안에 다 내지 못함: %d/%d, 다시 켜기 %d번, 시도 %d, 오류 %v, 다음 %s", delivered, total, restarts, attempts, deref(lastErr), time.Until(next))
		}
	}
	wrote.Wait()

	// 토픽을 처음부터 읽는다
	type rec struct{ id, user, cursor string }
	var got []rec
	c, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	seen := map[string]bool{}
	for end := time.Now().Add(30 * time.Second); len(seen) < total && time.Now().Before(end); {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		fs := c.PollFetches(pctx)
		cancel()
		fs.EachRecord(func(r *kgo.Record) {
			var id string
			for _, h := range r.Headers {
				if h.Key == "event-id" {
					id = string(h.Value)
				}
			}
			var cur string
			if i := strings.Index(string(r.Value), `"cursor":"`); i >= 0 {
				cur = strings.SplitN(string(r.Value)[i+10:], `"`, 2)[0]
			}
			got = append(got, rec{id, string(r.Key), cur})
			seen[id] = true
		})
	}
	var rows int
	if err = db.QueryRow(ctx, `SELECT count(*) FROM iap_events`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != total || len(seen) != total {
		t.Fatalf("DB 이벤트 %d건, 토픽의 서로 다른 이벤트 %d건(기대 %d)", rows, len(seen), total)
	}
	// 같은 사용자 안에서 처음 나타난 차례 = 커서 차례
	first := map[string]bool{}
	last := map[string][2]int64{}
	for _, r := range got {
		if first[r.id] {
			continue
		}
		first[r.id] = true
		a, b, _ := strings.Cut(r.cursor, ".")
		tx, _ := strconv.ParseInt(a, 10, 64)
		seq, _ := strconv.ParseInt(b, 10, 64)
		prev := last[r.user]
		if tx < prev[0] || (tx == prev[0] && seq < prev[1]) {
			t.Fatalf("사용자 %s의 차례가 뒤집힘: %v 다음 %s", r.user, prev, r.cursor)
		}
		last[r.user] = [2]int64{tx, seq}
	}
	t.Logf("다시 켜기 %d번, 낸 직후 죽이기 %d번, 토픽 메시지 %d건(서로 다른 것 %d건)", restarts, out.calls.Load()/out.every, len(got), len(seen))
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}
