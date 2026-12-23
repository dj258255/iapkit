# Using iapkit with MSA and Kafka

[한국어](msa.md) · The Korean version is authoritative; this translation may lag behind it.

- As of: 2026-12-18, `v0.12.0`
- What this document answers
  - How to attach iapkit (monolith or MSA)
  - What already works, and what does not yet, with multiple servers and services in other languages
  - How to tell other services (including Kafka) that an entitlement has changed
- The build order is in [`roadmap.md`](roadmap.md) (Korean), how to attach is in [`server.en.md`](server.en.md), and the standalone server is in [`standalone.md`](standalone.md) (Korean)

## 1. Setups you can use now

| | A. Inside the app server (default) | B. Inside a Go payment service | C. Standalone server |
|---|---|---|---|
| Fits | Monolith | Building a separate payment service in Go within an MSA | MSA or monolith where the app server is not Go or Java |
| How to attach | Library in the app server | Library in the payment service code | Run the `standalone/` image as is |
| DB | Shares the app DB | Dedicated DB for the payment service | Dedicated DB for the standalone server |
| User table | The app's `users` | The payment service keeps a table holding only IDs (name set with `WithUsers`) | The standalone server's `users` (IDs only) |
| How other services read entitlements | Same-process function call (`Kit.Entitlements`) | An API the payment service builds itself | `GET /v1/users/{id}/entitlements` |
| Same transaction as the app's writes | Yes | Only inside the payment service | No (deduction uses an idempotency key) |
| UUID user IDs | Yes | Yes | Yes (`IAPKIT_USER_ID_TYPE=UUID`) |
| Operator path | The app's operator check | The payment service's operator check | `X-Iapkit-Admin-Secret` |

- B is the same code as A. Only the "app server" has become the payment service
  - The payment service must build the APIs it offers to other services (entitlement lookup, etc.) itself
  - `standalone/server.go` in C is an example that builds those APIs
- C is B prebuilt. In exchange, C keeps its own constraints (BIGINT, no target or cap). Service authentication gives each service its own key and rotates it without downtime ([`standalone.md`](standalone.md) (Korean), section on rotating service keys)

## 2. What already works in MSA

- **Multiple servers**
  - Only one server runs the periodic reconciliation, using `pg_try_advisory_lock`. The others skip that round
  - Migrations also run under a lock (`iapkit.migrate`). Even if several servers start at once, they are applied only once
  - Grants do not collide, thanks to the user row lock (`FOR NO KEY UPDATE`) and the per-subscription lock ([`spec.en.md`](spec.en.md) section 7)
- **Store notifications**
  - Apple is verified by signature and Google by OIDC token. They can be received without a shared secret
  - If a notification is missed, the periodic reconciliation fills the gap from the store's list (Go version)
- **Idempotency**
  - Submitting the same transaction again returns `already` (transaction key UNIQUE)
  - A deduction on the standalone server is applied only once per `key`. The same `key` with a different amount is rejected with `422`
- **Preventing missed purchases on the app side** ([`client-spec.md`](client-spec.md) (Korean), sections 3, 7 and 8)
  - Before showing the payment sheet, a record is left on the device (`iap-buying:v1`)
  - The store transaction is finished only after the server has confirmed it
  - Unfinished transactions are submitted again when the app restarts
- **When an operator grant and a store subscription overlap**
  - Both go into the entitlement calculation. A grant does not override a subscription, and a subscription does not erase a grant (`entitlements` in [`spec.en.md`](spec.en.md) section 3.1)
- **Metrics**
  - The `Kit.Metrics` interface (Go) and Micrometer (Java). Not tied to a specific metrics library
- **Services in other languages**
  - The standalone server only needs HTTP calls, so Node, Python and Kotlin services can use it too

## 3. What does not yet work in MSA

| Gap | Impact | Workaround available now |
|---|---|---|
| No user deletion path (C) | The payment records and account link values of an account deleted in the user service remain | Build with B, and have the payment service receive the deletion event and delete its own `users` row (CASCADE) |
| No deduction cancel (C) | If the app's write fails after a deduction, it cannot be rolled back (the saga has no compensation step) | Build flows where the app's write can fail with A or B |
| Cannot host multiple apps on one server | One server and one DB must run per app (bundle ID) | Run a separate C for each app |
| PostgreSQL only | Organizations using another DB such as MySQL must keep a separate PostgreSQL just for payments | A dedicated PostgreSQL for the payment service |
| C has never been run against a real store | Notification URL wiring and the TLS front end are unverified | Check with the sandbox first |
| No distributed tracing integration | It does not create spans. A single request is correlated only by `X-Request-Id` (logs, response header, event `requestId`, [`spec.en.md`](spec.en.md) section 2.6). If `traceparent` arrives, its trace-id is used as the request ID | Create spans with OpenTelemetry in the front layer (gateway, app server) and pass on the same trace-id |


## 4. Telling other services about entitlement changes

- There are pull (DB 015, Go `Kit.Events`, standalone server `GET /v1/events`), webhooks (DB 016, `Kit.Webhooks`, standalone server `IAPKIT_WEBHOOK_URL`, [`spec.en.md`](spec.en.md) section 14.7), and Kafka (separate module `iapkit/kafka`, 4.3) ([`roadmap.md`](roadmap.md) (Korean), stage 2)
- The source of truth is a single table in the payment DB, `iap_events`. A DB trigger writes one row in the same transaction that decides a grant, revoke, refund or expiry (outbox)
- There are three exits from that table, and the consumer picks one

| Exit | Fits | What the receiver does |
|---|---|---|
| HTTP pull `GET /v1/events?after=<cursor>` | Few services and no broker | Records the last processed `cursor` in its own DB and continues reading from there |
| Webhook (Standard Webhooks signature) | The receiver is an HTTP server and wants to know right away | Verifies the signature and timestamp, and replies 2xx quickly. Processing happens afterwards |
| Kafka (separate module) | Organizations already using Kafka | Reads with a consumer group. The message key is the user ID |

### 4.1 Event shape (draft)

```json
{"id": "8f0c…", "type": "entitlements.changed", "userId": "7", "reason": "refund", "at": "2026-12-18T09:00:00Z", "cursor": "812345.1042"}
```

- The entitlement list is not included. It only says "this user's entitlements have changed"
- `reason`: `purchase`, `renew`, `refund`, `expire`, `grant`, `grant_revoke`, `transfer` (the owner changed through a purchase restore). More may be added in stages 4 and 5
- The fields, kinds and cursor rules are in [`spec.en.md`](spec.en.md) section 14

### 4.2 Receiver rules (the same for every exit)

- Delivery is at-least-once. The same event can arrive twice
  - Record the processed event `id` in your own DB. Record it in the same transaction as the write that handles the event
- Do not rely on ordering
  - When you receive an event, re-read the current entitlements with `GET /v1/users/{id}/entitlements` (C) or `Kit.Entitlements` (A, B). Do not decide state from the event body
- A service that caches entitlements clears that user's cache when it receives an event
  - Also set a short TTL so that the cache is not wrong forever if events stop arriving
- Do not skip an unknown `reason`; handle it as "re-read". The receiver does not need to change when kinds are added

### 4.3 Publishing to Kafka

- The core library does not know Kafka. A Kafka implementation is plugged into the `EventPublisher` interface (`Publish(ctx, []Event) error`)
  - Go apps (A, B): separate module `github.com/dj258255/iapkit/kafka` (its own go.mod, franz-go). Apps that do not use Kafka do not pull in this dependency

    ```go
    pub, err := kafka.New([]string{"kafka:9092"}, "iapkit.entitlements")
    kit.Publishers = []iapkit.Publisher{{Name: "kafka", Out: pub}}
    kit.StartWorker(ctx)
    ```

  - Java apps (A, B): separate Gradle module `java/iapkit-kafka` (coordinates `io.github.dj258255:iapkit-kafka`, not published yet, `kafka-clients`). The core starter has no Kafka dependency

    ```java
    @Bean IapKafkaPublisher kafkaOut() { return new IapKafkaPublisher(List.of("kafka:9092"), "iapkit.entitlements"); }
    @Bean IapPublisher kafka(IapKafkaPublisher out) { return new IapPublisher("kafka", out); }
    ```

  - Standalone server (C): run the relay `iapkit-kafka-relay` alongside (`docker build -f kafka/Dockerfile .`). It connects only to the payment DB and opens no HTTP. Environment variables: `DATABASE_URL`, `IAPKIT_KAFKA_BROKERS`, `IAPKIT_KAFKA_TOPIC`, `IAPKIT_KAFKA_NAME` (default `kafka`)
- Message: the key is the user ID (the same user goes to the same partition, in order), the value is the event JSON from 14.1, and the headers are `event-id`, `event-type` and, if present, `request-id`. The producer is idempotent (franz-go default in Go, `enable.idempotence=true` in Java) with `acks=all`. Create the topic in advance
- The publishing job runs on only one of the multiple servers per name (`pg_try_advisory_lock`). It reads `iap_events` in cursor order, 100 rows at a time, publishes them, and once all are accepted it records the cursor in the DB (`iap_webhook_state`, the same table as webhooks)
  - A cursor name must not collide with a webhook name
  - An exit that is switched on for the first time starts from the end visible at that moment. A consumer reads all entitlements once when it first attaches
- If it dies after publishing but before recording the cursor, the same batch is published again. That is why it is at-least-once. Consumers filter by `event-id`
- If the broker is down, it does not give up and retries at intervals from 1 second to 5 minutes. It raises an alert for every 8 consecutive failures
- Test (`kafka/kafka_test.go`, CI `kafka` job, real broker): while 300 events were fed in for 7 users, the relays were killed and restarted 10 times, some of them right after publishing and before recording the cursor. All 300 events were in the topic (410 to 440 including re-published ones), and the order within each user matched the cursor order
  - The same cases for the Java version: `IapKafkaRelayTest` (same CI job)
- If you already use a change data capture tool such as Debezium, you can read `iap_events` directly. In that case, turn off the publishing job

## 5. Telling the payment side about account deletion

The rules are in [`spec.en.md`](spec.en.md) section 15. Here we only cover what to do between services.

- A, B: the payment service receives the user service's deletion event and deletes its own `users` row. The iapkit tables follow the foreign key rules (the transaction ledger stays, with `SET NULL`)
- C: the user service calls `DELETE /v1/users/{id}`
  - The response is always `204`, whether it is the first call or a resend
  - A deleted ID is never created again (`410 iap_user_deleted`)
  - Payment records are kept separately, as in [`spec.en.md`](spec.en.md) section 5.9. Only the account link values, reservations and operator grants are deleted
- The user service resends until it receives `204`. Keep failed items in a list (if you use an outbox, that list is the outbox itself)
- The fact that the payment side has deleted goes out as the event `reason: "delete"`. A service that caches entitlements receives it and clears the cache
- Account deletion does not cancel the store subscription. The app tells the user on the deletion screen

## 6. Example and test (`examples/msa`)

A compose example that actually runs chapters 4 and 5 above. The services do not use the kit library; they attach only through HTTP and Kafka (a service that is not Go attaches the same way).

| Service | What it does |
|---|---|
| `appserver` | The user service. It forwards the app's `/iap/*` requests to the standalone server and overwrites `X-Iapkit-User` and `X-Iapkit-Secret` (values sent by the app are discarded). When an account is deleted, it resends `DELETE /v1/users/{id}` until `204` arrives. It sets the request ID and passes it on |
| `orders-pull`, `orders-webhook`, `orders-kafka` | One order service run three times, differing only in the exit. It caches entitlements and clears that user's cache when it receives an event. It filters by event `id`. Pull records the cursor in a file (volume), and Kafka records it in the consumer group offset. The webhook verifies the signature |
| `server`, `relay`, `db`, `kafka` | The standalone server (fake store, webhook on), the Kafka relay, PostgreSQL, and Kafka (KRaft) |

Test (`examples/msa/e2e_test.go`, CI `msa` job, about 50 seconds from a fresh start)

1. A user signs up and all three order services cache empty entitlements
2. A purchase goes through the app server (the `X-Iapkit-User` sent by the app is ignored)
3. All three receive the `purchase` event (with the request ID exactly as sent by the app server), clear the cache, and re-read `pro`
4. With all three stopped, the operator grants and then revokes. Confirm that the webhook failed once
5. When they are started again, all three receive the `grant` and `grant_revoke` that happened while they were down. The `purchase` they already received does not come again (they continue reading rather than starting over)
6. The user service deletes the account. The app's `/iap/me` returns `410`, and all three receive the `delete` event and clear the cache

What this test found: the operator revoke was a single statement outside the transaction, so the request ID was missing from the `grant_revoke` event (fixed, `TestRequestIDOnGrantAndRevoke`)

```sh
cd examples/msa
export IAPKIT_SHARED_SECRET=$(openssl rand -hex 32) IAPKIT_ADMIN_SECRET=$(openssl rand -hex 32) WEBHOOK_SECRET=whsec_$(openssl rand -base64 32)
docker compose up --build -d
MSA_E2E=1 go test -count=1 -v .
docker compose down -v
```
