# Server Specification (Language-Independent)

[한국어](spec.md) · The Korean version is authoritative; this translation may lag behind it.

The HTTP paths, tables, concurrency, and payout decision rules that a server implementation (Go, Java, or any other language) must follow. The app-side packages (Flutter, React Native) interlock with the server by reading only this specification.

- Baseline: `22315f3` on `main` (2026-12-10). When the open PRs #38 (per-Kit user table settings), #39 (Java version fixes), and #40 (UUID support for user IDs) are merged, sections 2, 5, and 11 may change. This document does not reflect those PRs
- Source: the Go version. `docs/server.md`, `purchase.go`, `notify.go`, `store.go`, `kit.go`, `rules.go`, `migrate.go`, `iap/`, `migrations/*.sql`
- This document was written by reading the files above directly. The files are listed under "Basis" at the end of each section. It is the result of reading the code, not of running it
- Differences from the Java version (`java/`) are collected in section 11 (Differences Between Implementations)
- App-side rules are in [`client-spec.md`](client-spec.md) (Korean)

## Table of Contents

1. [Terms](#1-terms)
2. [Common Conventions](#2-common-conventions)
3. [HTTP Paths](#3-http-paths)
4. [Error Codes](#4-error-codes)
5. [Tables](#5-tables)
6. [Migrations and the Applied-Migration History](#6-migrations-and-the-applied-migration-history)
7. [Concurrency Rules](#7-concurrency-rules)
8. [Entitlement Decision Rules](#8-entitlement-decision-rules)
9. [Notification Processing and Periodic Reconciliation](#9-notification-processing-and-periodic-reconciliation)
10. [Notice (Inbox) Records](#10-notice-inbox-records)
11. [Differences Between Implementations](#11-differences-between-implementations)
12. [Unverified Items](#12-unverified-items)
13. [Operational Metrics](#13-operational-metrics)
14. [Entitlement Change Events (015)](#14-entitlement-change-events-015)
15. [Account Deletion](#15-account-deletion)
16. [Payments Outside the Stores](#16-payments-outside-the-stores)

## 1. Terms

| Term | Meaning |
|---|---|
| route | Payment route. The strings `apple`, `google`. Stored in the DB as-is |
| subscription | A product that grants an entitlement name. Even across renewals, the same lineage is tied together by `original_id` |
| one-time product (product) | A product that grants a quantity (units) |
| target | The slot a one-time product attaches to. A string whose meaning the app decides. Apps with no target use an empty string |
| cap | The maximum quantity that can be bought with money for a single target. 0 means no cap |
| payment intent, reservation | One row in `iap_reservations`. It does two jobs: a payment-in-progress reservation (holds the quantity until `expires_at`), and a payment intent (remembers until `keep_until` that "this user tried to buy this quantity for this target") |
| account token | A UUID the server issues per user. It is the value passed to the store (Apple `appAccountToken`, Google `obfuscatedAccountId`), and the value returned is used to see whose purchase it is |
| proof | The purchase evidence the app submits to the server. For Apple, a store-signed transaction (JWS); for Google, a purchase token |
| confirm | Telling the store "payout is done". For Google, acknowledge (subscriptions, non-consumable products) or consume (consumable products). For Apple there is nothing for the server to do; the app finishes the transaction |
| transaction key | The value put in the ledger's `transaction_id`. See section 8.5 |

## 2. Common Conventions

### 2.1 Requests and Responses

- Bodies are JSON, and responses are JSON too (`Content-Type: application/json`). Notification receipt and `204` have no body
- Request bodies are up to 1 MiB (1<<20). If exceeded or not JSON, `400 bad_request`
- Error response: `{"error":{"code":"…","message":"…"}}`. Some errors add more fields at the top level (`retryAfter` for `iap_target_busy`)
- `message` is the text the app set (`Rules.Messages`), or the default text if none. The app branches on `code`. It does not branch on `message`
- Times are UTC RFC 3339, to the second (`2026-12-10T01:02:03Z`)
- Amount fields are integers where 1 unit of currency = 1000 (`price_milli`). The server does not set prices (the store does)

### 2.2 Authentication

- App paths (`/iap/*`) obtain the user ID (BIGINT) from the app's login. The response for an authentication failure is produced by the app's authentication (the kit does not produce it). If there is no authentication function, `401 unauthorized`
- Operator paths (`/admin/iap/*`) return `404 not_found` (as if the path did not exist) when the operator check function returns `false` or is absent
- Store notification paths have no user authentication. Apple is verified by signature, Google by an OIDC token (section 3.7)

### 2.3 When the Paths Exist

- If no store (route) is enabled, none of the paths below exist
- `POST /iap/notifications/apple`: only when the Apple store is enabled
- `POST /iap/notifications/google`: only when the Google store is enabled and the Google notification authentication settings (audience, service account email) are present

### 2.4 Submission Rate Limit

- 30 per user per minute. `POST /iap/purchases` and `POST /iap/intent` share the same count
- Counted in the DB (`iap_rate`, 017). Even with several servers, or with Go and Java versions mixed, one user has one count (#100). If exceeded, `429 iap_too_many`
  - The window is a fixed 1 minute. It starts at the first request, and the first request arriving after the minute has passed opens a new window. The time is the DB's `now()`
  - Counting is one statement: `INSERT … ON CONFLICT (user_key) DO UPDATE SET …(1 if the window has passed, otherwise +1) RETURNING hits`. The key is the user ID as text (decimal for BIGINT, lowercase for UUID)
  - Blocked requests are counted too. If requests keep coming within that window, they stay blocked
  - If the DB errors while counting, that request fails (the limit is not lifted to let it through)
  - The table is `UNLOGGED`. If the DB shuts down abnormally the counts are emptied, and they are not on the replica. Losing them only lifts the limit for one window
  - Rows unused for more than a day are deleted by the retention cleanup
- Order: request format validation (`400`) comes first, and only then is the count taken. A malformed request does not use up a count

### 2.5 Responses to DB Errors

| DB error | Response |
|---|---|
| SQLSTATE `22xxx`, `23xxx` (data format, constraint violation) | `400 bad_request` |
| Row not found (e.g., a user with no row to lock) | `404 not_found` |
| `55P03` (lock wait timeout), `57014` (statement timeout), `40P01` (deadlock) | `503 iap_busy` |
| Anything else | `500 internal_error` |

Basis: `kit.go` (`Rules.fail`), `store.go` (`iapDBBusy`), `purchase.go` (`iapAllow`)

### 2.6 Request ID

Finds one request that crosses services by the same value in logs and events (#102). It is the minimal form of distributed tracing.

- Header: `X-Request-Id`. Every path of the kit (Go version) and every path of the standalone server accepts it
- Order of selection
  1. If `X-Request-Id` fits the format, that value. Format: `[A-Za-z0-9._:/+=@-]`, 1 to 128 characters (leading and trailing whitespace is trimmed). Whitespace, newlines, and quotation marks are not accepted, so log lines cannot be forged
  2. If absent or invalid, the trace-id of the W3C `traceparent` (32 hexadecimal digits; all zeros is invalid)
  3. If neither exists, generate a new one (UUID v4)
- Response: the same value is returned in the `X-Request-Id` header. Error responses (including authentication failures) do the same
- Logs: `req=<ID>` at the end of the error logs the kit writes
- Events: planted in the payment transaction the kit opens with `set_config('iapkit.request_id', <ID>, true)`. It is carried in the `request_id` (018) of the events the trigger inserts in this transaction (14.1 `requestId`)
  - Changes made by periodic jobs (expiry, periodic reconciliation) and by transactions opened outside the kit are empty. When the app calls a kit function inside a transaction it opened, it plants the ID with `iapkit.TagTx(ctx, tx)`
  - Because it is a transaction-scoped setting, it disappears when the transaction ends. It does not remain for the next transaction on the same connection (an empty string is inserted as `NULL`)
- When passing along: an app server or other service passes the ID it received as-is in the `X-Request-Id` of its next call
- Java version: the servlet filter `IapRequestIdFilter` decides it by the same rules for `/iap/**` and `/admin/iap/**`, and the kit's `inTx` plants it in the transaction. In an app-opened transaction use `IapRequestId.tag(jdbcTemplate)` (`TagTx`). Pass a value decided by an outer filter with `IapRequestId.with(id)`. As in Go, error logs from request handling (`iap request busy`, `iap request failed`) end with `req=<ID>`

Basis: `requestid.go`, `store.go` (`iapBegin`), `migrations/018_event_request_id.sql`, `requestid_test.go`

## 3. HTTP Paths

Notation: a `?` in the request column means optional. A field absent from the response has no key at all (omitted, not `null`). Exceptions are noted in each section.

| Method and path | Authentication | Required |
|---|---|---|
| `GET /iap/me` | user | required |
| `POST /iap/intent` | user | required |
| `POST /iap/intent/release` | user | required |
| `POST /iap/purchases` | user | required |
| `GET /iap/purchases` | user | if the app uses a purchase history screen |
| `GET /iap/notices` | user | if the app uses the notice inbox |
| `POST /iap/notices/read` | user | if the app uses the notice inbox |
| `POST /iap/notifications/apple` | store | if Apple is enabled |
| `POST /iap/notifications/google` | store | if Google is enabled |
| `GET /admin/iap/stats` and other operator paths | operator | optional |

### 3.1 `GET /iap/me`

Returns the current state and the account token to pass to the store. The app calls it before starting a payment.

- Request: no body
- Processing: in a transaction, lock the user row → look up the account token (create it if absent) → commit. Then read the state
- Response `200`

```json
{
  "entitlements": ["pro"],
  "unitsByTarget": {"2026": 2},
  "capPerTarget": 3,
  "subscription": {"route":"apple","productId":"…","planId":"","state":"paid","active":true,
                   "expiresAt":"…","autoRenew":true,"graceUntil":"…","period":"month"},
  "accountToken": "uuid",
  "unreadNotices": 0,
  "products": [{"route":"apple","productId":"…","kind":"subscription","entitlement":"pro"},
               {"route":"apple","productId":"…","kind":"product","units":1}],
  "routes": ["apple","google"],
  "sales": true,
  "seller": {"name":"…"},
  "grants": [{"entitlement":"pro","expiresAt":"…","grantedAt":"…"}]
}
```

| Field | Rule |
|---|---|
| `entitlements` | Entitlement names currently granted by valid subscriptions and operator grants. Sorted by name, no duplicates, `[]` if none. Valid: for a subscription, `state='paid'` and (`expires_at > now()` or `grace_until > now()`); for a grant (`iap_grants`), `revoked_at IS NULL` and (`expires_at IS NULL` or `expires_at > now()`). The clock is the DB server clock. Sandbox transactions are counted only when the server allows the sandbox |
| `unitsByTarget` | For each target, the sum of `units` of transactions with `kind='product'`, `state='paid'`, `over_cap=false`, `target IS NOT NULL`. If the cap is greater than 0, the sum is clamped to the cap. A target with nothing bought has no key. Products with no target have the key `""`. A partially refunded transaction (`state='revoked'` with `refund_milli_percent`) adds `units × (100000 − percentage) ÷ 100000`, rounded down (a 40% refund of 3 units = 1 unit; a single unit becomes 0) |
| `capPerTarget` | The cap. 0 means no cap |
| `subscription` | `null` if there is no subscription. Otherwise only one: a valid one (`active`) first, then the one with the later `expires_at`. Fields: `route`, `productId`, `planId`, `state`, `active`, `expiresAt`, `autoRenew`, `graceUntil` if in a grace period, `period` (`month`/`year`) if the plan period is known, `billingRetry: true` if payment is being retried without entitlement (Apple billing retry, Google account hold), and `nextProductId` if auto-renew is on and the subscription changes to a different product from the next billing date (an Apple plan change scheduled). `active` = `state='paid'` and (`expires_at > now()` or `grace_until > now()`) |
| `accountToken` | The user's account token. If there are several, the one created first (by `created_at`, then `token`) |
| `unreadNotices` | Number of unread notices. Notices from sandbox transactions are counted only when the server allows the sandbox |
| `products` | Products of enabled routes with `active=true`. Subscriptions carry `entitlement`, one-time products carry `units`. Sorted by `route`, `kind`, `product_id` |
| `routes` | Names of enabled routes, sorted by name |
| `sales` | Whether new purchases are accepted. False if sales are paused (`IAP_SALES_PAUSED`). If false, the app does not start a payment |
| `seller` | Only when business information is configured. Fields: `name`, `owner`, `address`, `phone`, `email`, `bizNo`, `saleNo`, `host` (only fields that have a value) |
| `grants` | (v0.12.0, same in the Java version) Operator grants valid now. `[]` if none. Fields: `entitlement`, `expiresAt` (`null` means no expiry), `grantedAt`. Sorted by `entitlement`, most recent first. Reason and grantor are not included. The entitlement is already in `entitlements`. The app uses this to show "given by the operator" and to set the validity period of an offline copy |

Basis: `purchase.go` (`iapMe`, `iapStatus`), `store.go` (`iapEntitlements`, `iapCurrentSubscription`, `iapProductList`, `iapAccountToken`), `history.go` (`iapSeller`)

### 3.2 `POST /iap/intent`

Called right before starting the payment for a one-time product. It records a payment intent (and holds the quantity if there is a cap) and returns the account token to pass to the store.

- Request: `{"target"?: string, "units"?: int}`
  - If `units` is 0 or absent, 1
  - `400`: `units < 1`, `units > cap` (when cap is greater than 0), `target` validation failure
  - `target` validation: an empty value passes. If not empty, the app must be configured to use targets (`TargetRequired`), it must be 64 bytes or less, and the app's `ValidTarget` must be true. If `TargetRequired` and `target` is empty, also `400`
- Processing (one transaction): lock the user row → compute `paid` (sum of `units` of that target's transactions with `over_cap=false`, `state='paid'`) → cap check → record the intent → account token → commit
  1. `cap > 0` and `paid >= cap`: `409 iap_cap_full` (message key `iap_cap_full`)
  2. `cap > 0` and `paid + units > cap`: `409 iap_cap_full` (message key `iap_cap_too_many`)
  3. If `cap > 0` or `target != ""`, record the intent. Otherwise do not record it (an app with neither target nor cap)
     - First delete this user's rows with `keep_until <= now()`
     - If `cap > 0`, compute `held`, the sum of quantities of live reservations (`expires_at > now()`); if `paid + held + units > cap`, do not record and return `409 iap_target_busy`. `retryAfter` = the time remaining until the soonest-ending reservation (seconds, rounded up, minimum 1). The same value goes in the `Retry-After` header
     - Otherwise one row in `iap_reservations`: `expires_at = now() + Hold`, `keep_until = now() + Keep`. If `cap <= 0`, `Hold` is set to 0 (the quantity is not held, only the intent is recorded)
- Response `200`: `{"token": account token, "target": the target received, "units": quantity already bought for that target, "reservation"?: uuid, "expiresAt"?: time}`
  - If no intent was recorded, `reservation` and `expiresAt` are absent
  - `Hold` defaults to 5 minutes (if 0 or less), `Keep` defaults to 8 days (if 0 or less), and if `Keep` is shorter than `Hold`, `Hold`
- If sales are paused (`IAP_SALES_PAUSED`), after input validation and before the rate limit and DB work, `409 iap_sales_paused`. No reservation is created. `POST /iap/purchases` and notification handling do not look at this switch
- Errors: `400 bad_request`, `409 iap_cap_full`, `409 iap_target_busy`, `409 iap_sales_paused`, `429 iap_too_many`, `503 iap_busy`, `404 not_found` (no user row)

Basis: `purchase.go` (`iapIntent`), `store.go` (`iapReserve`, `iapCheckHold`, `iapTargetPaid`), `rules.go`

### 3.3 `POST /iap/intent/release`

Deletes the intent when a payment is canceled or fails.

- Request: `{"reservation": uuid}`
- Processing: delete this user's row with that ID (compared with `lower()`). It is the same whether the row does not exist, belongs to someone else, or the value is not in UUID format
- Response: always `204` (`400` if not JSON)
- It is not called for pending payments (Google cash payments, Apple parental approval). It is used to find the target of a payment that will finish later

Basis: `purchase.go` (`iapRelease`), `store.go` (`iapReleaseReservation`)

### 3.4 `POST /iap/purchases`

Asks the store again about the purchase the app submitted, verifies it, and pays out. It is the most important path. The decision rules are in section 8.

- Request

```json
{"route":"apple|google", "productId":"…", "proof":"…", "restore":false,
 "target":"2026", "reservation":"uuid"}
```

  - `route`, `productId`, and `proof` are required. `proof` is 16384 bytes or less. If `route` is not an enabled store, `400`
  - `restore`: `true` for a purchase restore. It allows moving a subscription that was on another account to this account
  - `target`, `reservation`: used only for one-time products. `target` validation is the same as in 3.2 (an empty value passes), and `400` on failure
- Processing order

| Step | Content | Failure response |
|---|---|---|
| 0 | Parse the body, validate the format | `400 bad_request` |
| 1 | Submission rate limit | `429 iap_too_many` |
| 2 | Look up that route's `productId` in `iap_products` (a product with `active=false`, no longer sold, passes if it exists). Reject if absent. This row's `kind` determines the type of query | `422 iap_unknown_product` |
| 3 | Verify the proof (Apple: verify the signature and certificate chain, then extract the transaction ID; Google: the token as-is). No payout is made from this step's values | A transaction of another app: `422 iap_purchase_rejected`. Otherwise: `422 iap_bad_proof` |
| 4 | Ask the store again (outside the transaction). For a subscription, ask once more for the current state of one subscription (`current`). Store calls are limited to 15 seconds | Store says "not found": `404 iap_purchase_not_found`. Any other failure (communication, including rate limit 429): `503 iap_store_unavailable` |
| 5 | Decision (section 8.1). Whether this is a transaction that may be paid out for this request | The table in 8.1 |
| 6 | Reject if the product the store reported has a different `kind` from the product asked about. Reject a Google quantity purchase with `quantity > 1` | `422 iap_purchase_rejected` |
| 7 | Short transaction: lock → check owner → ledger → commit (sections 8.3, 8.4) | Section 8 |
| 8 | Store confirm after commit. The payout stays even if it fails | No effect on the response |
| 9 | If it is an over-bought transaction, request a refund (Google only) | Reflected in the response as `autoRefund` |

- Response `200`: the `entitlements`, `unitsByTarget`, `capPerTarget`, and `subscription` of section 3.1, plus the following

| Field | Rule |
|---|---|
| `status` | `granted` (newly paid out), `already` (a transaction paid out before), `inactive` (the subscription is expired or on hold, so there is no entitlement) |
| `target` | Only when it is a one-time product and the target is determined |
| `overCap` | `true` if the transaction was bought over the cap (not granted, refunded). Otherwise the field is absent |
| `autoRefund` | Only when `overCap`. `true` if the server requested a refund from the store (Google). If `false`, the user must request a refund from the store (Apple) |

- Response `202`: `{"status":"pending"}`. The payment has not finished yet (Google pending payment, etc.). Nothing was paid out
- Responses `409`, `422`, `4xx`, `5xx`: section 4
- Submitting the same transaction again answers with success (`already`). If an error were returned, the app could not finish the transaction and would keep submitting it

Basis: `purchase.go` (`iapSubmit`, `iapStoreError`, `iapRefundOverCap`, `iapOwnerGoneReply`), `iap/check.go`

### 3.5 `GET /iap/purchases`

My purchase history. Ledger rows as they are, and refunded rows are visible too.

- Response `200`: `{"purchases":[{…}]}`. Newest first (`purchased_at DESC, id DESC`), 200 rows. Sandbox transactions only when the server allows the sandbox
- One row: `route`, `productId`, `kind`, `state` (`paid`/`revoked`), `purchasedAt`, and `revokedAt` if refunded. If only part was refunded, `refundMilliPercent` (thousandths of a percent, 40% = 40000) and the remaining quantity `unitsKept` (one-time products only)
  - For a one-time product (`kind='product'` and the product's `units > 0`), `units`; `target` if there is one; `overCap: true` for a transaction over the cap
  - If the amount is known, `currency` and `priceMilli` (only when both are present)
- Basis: `history.go` (`iapPurchases`)

### 3.6 Notice Inbox

`GET /iap/notices`

- Response `200`: `{"notices":[{"id":1,"kind":"payment_failed","template":"T7","templateVersion":1,"createdAt":"…","readAt":"…","params":{…}}]}`
- Newest first (`created_at DESC, id DESC`), 100 rows. `readAt` only for those read. Notices from sandbox transactions only when the server allows the sandbox. Notice kinds and `params` are in section 10

`POST /iap/notices/read`

- Request: `{"ids":[1,2]}` or `{"all":true}`. `ids` up to 500 (`400` if exceeded)
- Processing: set `read_at = now()` only on this user's unread rows. Other people's IDs are silently skipped. The time of rows already read is not changed. If both are empty, nothing happens
- Response `200`: `{"unread": n}`
- Basis: `notices.go` (`iapNotices`, `iapNoticesRead`)

### 3.7 Receiving Store Notifications

Both paths are called by the store. A received notification is only stored, and processing happens later (section 9). The state is not decided from the notification content; it is used only as a signal to "ask about this transaction again".

| Situation | Apple | Google |
|---|---|---|
| Authentication | The library verifies the signature and certificate chain | First verify `Authorization: Bearer <OIDC token>` (before reading the body). The token must be Google-signed, the audience must equal the configuration, and the email must be verified and equal the configured service account. On failure, `401 unauthorized` |
| Notification for another app | `200` (reply that it was received and discard it) | `200` |
| Malformed body | `400 bad_request` | `200` (because Pub/Sub keeps resending unless it gets 2xx) |
| Signature verification failure | `500 iap_notification_unverified` | `500 iap_notification_unverified` |
| Storage failure | Return an error response (5xx) so the store resends | Same |
| Normal, already-received notification | `200` (if 5xx is returned, Apple restarts its retries from the beginning) | `200` |

- Notification ID: Apple `notificationUUID`, Google Pub/Sub `messageId`. `(route, notification_id)` is unique, so it is stored only once even if it arrives again
- A connection-test notification (`test`) is stored and immediately closed with `result='ignored'`
- If a notification is newly stored, the periodic processing is woken (to process without waiting)
- Rejected requests are counted by kind (`auth`, `otherApp`, `malformed`, `unverified`). The notification address is public, so wrong requests always arrive. They are not raised as alerts
- Basis: `notify.go` (`routeIAPNotify`, `iapNotify`, `iapGooglePushAuth`), `iap/apple.go` and `iap/google.go` (`ParseNotice`)

### 3.8 Operator Paths (Optional)

Opened only when `Kit.Admin` is true. Mostly read-only, and there is no way to grant or take away entitlements by hand. All paths also exist in the Java version.

| Path | What it does |
|---|---|
| `GET /admin/iap/stats` | Operational numbers and alert state |
| `GET /admin/iap/users/{id}` | One user's transactions, subscriptions, received notifications (latest 50), and sent notices (latest 100). Purchase tokens and transaction IDs are not exposed; rows are referred to by row number (`id`) |
| `GET /admin/iap/lookup?order=` | Row number and user ID of transactions that exactly match a store order number (transaction ID, Apple original transaction ID, `order_id`). Latest 20. `404` if none. Input is visible ASCII only, 256 characters or fewer |
| `GET /admin/iap/monthly?month=2027-01[&env=sandbox]` | Counts transactions bought and transactions refunded in that month (UTC), per product and currency. Transactions in the archive table are added too. `partially_refunded` is the number of `refunded` transactions that were refunded only in part |
| `GET /admin/iap/purchases` | The full transaction ledger. Filter by conditions (`env`, `route`, `state`, `kind`, `product`, `from`·`to`, `issue`, `archived=1`) and see the next page by passing `next` as `beforeAt` and `beforeId`. The count for the whole condition (`total`) and totals per currency (`sums`) come along |
| `GET /admin/iap/daily` | Number of purchases and refunds per date, and the consumer price total. Without `from`·`to`, the whole period; dates are cut by `tz` (e.g., `Asia/Seoul`) |
| `GET /admin/iap/subscriptions` | Subscription status (`summary`, `byProduct`, `monthly`) and the subscription list (`show=active\|cancelling\|grace\|retry\|ended\|revoked`, next page with `before`) |
| `GET /admin/iap/notifications` | List of received store notifications (`result`, `route`, `from`·`to`, `before`) and counts by result. No raw body or error text |
| `POST /admin/iap/extend?request=&days=[&user=][&dry=1]` | Extends the period of currently valid subscriptions (`state='paid'`, before expiry, with an owner) by `days` days (1 to 90) at the store. For each subscription it first writes one row `(request_id, route, original_id)` in `iap_extensions`, then calls the store. Finished rows are skipped; for a row attempted before, it asks again for the expiry date and, if it has reached `expires_before + days`, ends it without calling. After 5 failures it tries no more. Response `{"request","days","targets","extended","already","failed","remaining"}` |
| `POST /admin/iap/users/{id}/grants` | (Same in the Java version) Operator grant. Body `{"entitlement","expiresAt"(RFC 3339; absent or `null` means no expiry),"reason"(1 to 200 characters)}`. `entitlement` must be a name in `iap_products` (otherwise `422 iap_grant_unknown`). The expiry must be later than now and within 10 years (otherwise `400`). In a transaction, lock the user row (`404` if absent), close the valid grant of the same person and same entitlement (`revoked_at`, `revoked_by`), then insert a new row. `granted_by` is `Kit.AdminName` (`admin` if absent; the `IapAdminName` bean in the Java version). Response `201 {"grant": {…, "active"}, "replaced": [closed IDs]}` |
| `POST /admin/iap/grants/{id}/revoke` | (Same in the Java version) Revoke a grant. Closes only rows with `revoked_at IS NULL`. Response `200 {"grant": {…}}`, with `"already": true` if already closed. `404` for a nonexistent ID |
| `GET /admin/iap/grants` | (Same in the Java version) List of grants valid now (latest first, 500 rows). Fields: `id`, `user_id`, `entitlement`, `expires_at`, `reason`, `granted_by`, `created_at`, `revoked_at`, `revoked_by`. The `grants` in `GET /admin/iap/users/{id}` includes even that person's closed grants (latest 100, with an `active` field) |
| `POST /admin/iap/purchases/{id}/resync` | Asks the store again about one transaction row in the ledger and reconciles it with the same function used for notification handling. For an Apple subscription transaction it asks about both the subscription and that transaction. Response `{"result": memo, "purchase": {…}}`. A store lookup failure is `502 iap_store_unavailable`, `409 iap_store_off` if that route is disabled, and `404` if the row does not exist |

Accounting ledger and settlement reconciliation (v0.7.0; per-account ledger and general ledger in v0.8.0; fee VAT account and archive deletion hold in v0.9.0; Go and Java versions). Amounts are in 1/1000 units, separate per currency. Transaction IDs, purchase tokens, and journal idempotency keys are not exposed; rows are referred to by ledger row number (`purchaseId`). Paging goes from the largest ID down, with `next` passed as `before`, and `limit` 1 to 500 (default 100). Only the per-account ledger is ascending (below). Paths that record a name use `Kit.AdminName` (`admin` if absent). Usage and limits are in the ledger section of [`server.en.md`](server.en.md) (see the section "Accounting ledger and settlement reconciliation").

| Path | What it does |
|---|---|
| `GET /admin/iap/ledger/health` | Completeness check. `{ok, journals, missingPurchases(Stale), missingRefunds(Stale), missingReversals, unbalanced, totals, skippedFree, skippedNoPrice, noCountry, recognitionDue(Stale), recognitionUnknown, lastRunAt, lastPosted, lastError, config}` |
| `GET /admin/iap/ledger/journal` | List of journal entries (with lines). Conditions: `period` (YYYY-MM), `kind`, `account`, `route`, `product`, `purchase` (ledger row number), `basis`, `from`·`to` (occurrence time). Response `{items[{id, kind, period, originPeriod, occurredAt, postedAt, route, productId, purchaseKind, country, currency, basis, memo, actor, reversesId, reversedBy, purchaseId, debitMilli, lines[{account, debitMilli, creditMilli}]}], next}` |
| `GET /admin/iap/ledger/journal/{id}` | One journal entry. Adds `related` (other journal entries of the same transaction) to a list row |
| `GET /admin/iap/ledger/trial-balance?period=YYYY-MM[&snapshot=1]` | Trial balance. `{period, rows[{currency, account, openingMilli, debitMilli, creditMilli, closingMilli}], totals[{currency, debitMilli, creditMilli, openingMilli, closingMilli, balanced}], balanced, journals}`. Balance is debit − credit. `snapshot=1` is the one saved at close (`404` if none) |
| `GET /admin/iap/ledger/accounts/{account}?period=YYYY-MM&currency=XXX[&limit=&after=]` | Per-account ledger. `account` is one of the ledger accounts, and `period` and `currency` are required (`400` if wrong). Response `{account, period, currency, normal(debit\|credit), openingMilli, debitMilli, creditMilli, closingMilli, lines[{journalId, lineId, occurredAt, postedAt, kind, originPeriod, memo, route, productId, purchaseId, basis, reversesId, counter[counterpart account], debitMilli, creditMilli, balanceMilli}], next}`. Balance is debit − credit as in the trial balance, and `closingMilli` equals the closing balance in the trial balance. Lines are in order of journal ID, then line ID. Paging is ascending for this path only: `next` (line ID) is passed as `after`, with `limit` 1 to 500 (default 200). The `balanceMilli` of the next page continues from the previous page |
| `GET /admin/iap/ledger/general?year=YYYY&currency=XXX` | General ledger. `{year, currency, accounts[{account, normal, openingMilli(before that year), months[{period, debitMilli, creditMilli, closingMilli, closed}]}]}`. All months 1 to 12 are included; an account with no lines through the end of that year is omitted. `closed` is a closed month (an empty month with no month row counts as closed if a later month is closed) |
| `GET /admin/iap/ledger/summary?[from=&to=]` | For each month × currency: `billingsMilli, vatMilli, inputVatMilli, feeMilli, revenueMilli, refundsMilli, deferredChangeMilli, deferredEndMilli, receivableEndMilli, gross{revenueMilli, feeMilli, resultMilli}, net{revenueMilli}, basis{estimated, confirmed}`. `inputVatMilli` (fee VAT, v0.9.0) is not included in `feeMilli`. `basis` (v0.9.0) splits `vatMilli, inputVatMilli, feeMilli, revenueMilli, refundsMilli, deferredChangeMilli` by the journal's `basis`, and the sum of the two fields is the value above. Default is 12 months up to the current month, maximum 120 months |
| `GET /admin/iap/ledger/deferred` | Deferred revenue table. `{timezone, asOf, booked[{currency, purchasePeriod, month, amountMilli}], schedule(future recognition schedule), remaining[{currency, balanceMilli, scheduledMilli, unscheduledMilli, otherMilli, unknownCount}]}` |
| `GET /admin/iap/ledger/periods` | `{timezone, current, firstOpen, items[{period, state, closedAt, closedBy, reviewedAt, reviewedBy, journals, hasSnapshot, holdUntil}], log[{period, action, actor, reason, holdUntil, at}], closeCheck}`. `holdUntil` (v0.9.0) is the archive deletion hold date (`YYYY-MM-DD`, null if none). `closeCheck` (v0.9.0) is `{period, ended, missing{purchases, refunds, reversals, recognitions}}` for the next month to close (the earliest open month; if none, the month after the latest closed month). `missing` is the number of journal entries not yet recorded among the events that occurred through the end of that month, equal to the number that blocks closing, and null if the month has not ended. If there is no month to close, `closeCheck` is null |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/close` | Body `{reason}` optional. Only when that month has ended, all earlier months are closed, and no journal entries are missing. Response `{period, state, closedBy, trialBalance}`. Errors `409 ledger_period_not_ended`, `ledger_previous_open`, `ledger_period_closed`, `ledger_not_ready` (+`missing{purchases, refunds, reversals, recognitions}`) |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/reopen` | Body `{reason}` required (`400 ledger_reason_required`). Opens that month and all closed months after it. Response `{reopened: [YYYY-MM…]}`. If it is not a closed month, `409 ledger_period_open` |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/hold` | (v0.9.0) Archive deletion hold. Body `{until: "YYYY-MM-DD" \| null, reason}`. Reason required (`400 ledger_reason_required`), `until` must be later than today (UTC) (otherwise `400 bad_request`), and null releases it. Until that date (inclusive), that month's journal entries and settlement reports are not deleted even after the retention period. A month with no month row is `404`. Response `{period, holdUntil}`. Recorded in the log as `action=hold` |
| `POST /admin/iap/ledger/periods/{YYYY-MM}/review` | Once for a closed month. If an operator name exists, `409 ledger_same_reviewer` when it equals the person who closed it. If there is no name or it is the reserved `admin`, that condition cannot be checked. Response `{period, reviewedBy, separationChecked}`. The second time is `409 ledger_already_reviewed` |
| `GET /admin/iap/ledger/export?period=YYYY-MM&kind=totals\|lines\|account[&account=&currency=]` | CSV (UTF-8 BOM, formula injection prevented). `totals`: opening, debit, credit, and closing per currency × account. `lines`: one row per journal line. `account`: the per-account ledger (`account` and `currency` required). An opening balance row, one row per line (counterpart account, balance), and a closing row |
| `POST /admin/iap/ledger/adjustments` | Journal entry adjustments written by a person. `{period, currency, reason, basis?, requestId?, lines[{account, debitMilli\|creditMilli}]}`. `period` is required from v0.9.0 (`400 bad_request` if absent or wrong). Reason required, 2 to 50 lines, amounts must be multiples of that currency's minimum unit (1000 for KRW, multiples of 10 for USD; otherwise `400 ledger_amount_unit`, v0.9.0), sum 0 (`400 ledger_unbalanced`), accounts from the defined list, future months forbidden, and `409 ledger_period_closed` if the month is closed. A new entry returns `201 {id, period, posted: true}`, and the same `requestId` returns `200 posted: false` |
| `POST /admin/iap/recon/reports?kind=&period=YYYY-MM&name=[&timezone=]` | Upload a settlement report. The body is the file bytes as-is (32 MiB, 256 MiB when decompressed, up to 1 million lines and 500 columns per line). `kind`: `google_earnings`, `google_sales`, `apple_financial`, `apple_financial_detail`. Response `201 {report, counts, superseded}`, and for the same file `200 {report, counts, duplicate: true}`. Errors `400 recon_bad_file`, `recon_missing_columns`, `recon_period_mismatch`, `413 recon_too_large` |
| `GET /admin/iap/recon/reports?[kind=&period=]` | `{items[{id, kind, period, fileName, sha256, sizeBytes, rawBytes, rawNote, timezone, lines, skipped, rangeStart, rangeEnd, supersededBy, uploadedBy, uploadedAt, counts}], next}` |
| `GET /admin/iap/recon/reports/{id}?[status=]` | The report and the reconciliation results for its (kind, month). `status` is one of the five statuses or `open` (not yet handled). Response `{report, counts{matched, mismatch, only_store, only_ledger, pending, unresolved}, items[{id, key, status, reasons, reportId, productId, country, currency, storeQuantity, storeAmountMilli, storeRefunded, storeFeeMilli, storeNetMilli, storeNetCurrency, ledgerQuantity, ledgerAmountMilli, ledgerRefunded, purchaseId, checkedAt, resolvedAt, resolvedBy, resolution}], next}` |
| `GET /admin/iap/recon/reports/{id}/raw` | The stored raw body (gzip). For Google, a CSV with the buyer location and device columns removed |
| `POST /admin/iap/recon/reconcile` | Re-reconciles `{kind, period}`. Response `{kind, period, counts}`. `404` if no report was uploaded |
| `POST /admin/iap/recon/items/{id}/resolve` | `{reason}` required. Response `{id, resolvedBy, resolvedAt}`. `409 recon_nothing_to_resolve` (a matched result), `recon_already_resolved` |
| `GET /admin/iap/recon/confirm?kind=&period=` | Fee difference. `{kind, period, counts, currencies[{currency, items, reportFeeMilli, ledgerFeeMilli, ledgerFeeVatMilli, confirmedMilli, diffMilli, lines}], skipped{noLedger, crossCurrency[{currency, netCurrency, feeMilli, items}]}}`. `diffMilli = reportFeeMilli − ledgerFeeMilli − ledgerFeeVatMilli − confirmedMilli` (`ledgerFeeVatMilli` is the ledger's fee VAT `input_vat`, v0.9.0). The difference is recorded only in `store_fee`. Only for Google Earnings and the Apple financial report (`400 recon_no_fee`) |
| `POST /admin/iap/recon/confirm` | `{kind, period, currency}`. If there are unhandled results, `409 recon_unresolved` (+`counts`). Records the difference as an adjustment journal entry (`kind=adjustment`, `basis=confirmed`, key `recon:fee:<kind>:<YYYY-MM>:<currency>:<n>`). Response `201 {id, period, posted: true, diffMilli}`, and if the difference is 0, `200 posted: false` |

Basis: `admin.go`, `history.go` (`iapAdminStats`), `journal.go`, `recognize.go`, `period.go`, `admin_journal.go`, `admin_accounts.go`, `recon.go`, `recon_parse.go`

## 4. Error Codes

"Finish" = whether the app may finish the store transaction. The app decides by `status` and `code` (`iapShouldFinish`, [client-spec](client-spec.md) (Korean), section 7). The server chooses status codes on the assumption that the app acts by this rule.

### 4.1 `POST /iap/purchases`

| Status | Code | Finish | When |
|---|---|---|---|
| 200 | | finish | Paid out or paid out before (`status`); bought over the cap but accepted (`overCap`) |
| 202 | | do not finish | Payment pending |
| 400 | `bad_request` | do not finish | Format error, unknown route |
| 404 | `iap_purchase_not_found` | do not finish | Not yet in the store |
| 409 | `iap_purchase_refunded` | finish | Refunded transaction |
| 409 | `iap_other_account` | finish | A purchase of another account. A subscription can be moved by submitting again with `restore=true`. For a one-time product, if the account that paid is known, it is put into that account, and then this code is returned (message key `iap_granted_owner`) |
| 409 | `iap_owner_gone` | finish | The account that paid has withdrawn. Not granted, refunded (message keys `iap_owner_refunded`, `iap_owner_later`, `iap_owner_apple`) |
| 409 | `iap_too_old` | finish | A one-time product not in the ledger that was paid for longer ago than one day short of 5 years |
| 422 | `iap_purchase_rejected` | finish | A transaction of another app, kind mismatch, quantity purchase (2 or more) |
| 422 | `iap_sandbox_not_allowed` | finish | A sandbox transaction but the server does not allow it |
| 422 | `iap_bad_proof` | do not finish | The proof could not be verified |
| 422 | `iap_unknown_product` | do not finish | Not in the product table (including cases where the store knows it but we do not). It is a configuration problem, so submit again after fixing it |
| 422 | `iap_target_missing` | do not finish | Target unknown. It was not consumed, so it can be submitted again with a target attached |
| 429 | `iap_too_many` | do not finish | More than 30 per minute |
| 503 | `iap_store_unavailable` | do not finish | Store lookup failed, or resting because of the store's rate limit (429) |
| 503 | `iap_busy` | do not finish | Lock wait over 5 seconds, statement over 10 seconds, deadlock |
| 401 | `unauthorized` | do not finish | Login required |
| 404 | `not_found` | do not finish | No user row |
| 500 | `internal_error` | do not finish | Anything else |

The app's decision rule: if the status is 200, finish. If the code is `iap_bad_proof`, `iap_target_missing`, or `iap_unknown_product`, do not finish. Otherwise, finish only when the status is 409 or 422.

### 4.2 `POST /iap/intent`

| Status | Code | Meaning |
|---|---|---|
| 409 | `iap_cap_full` | Bought up to the cap, or tried to buy more than the remaining quantity. The payment is not started |
| 409 | `iap_target_busy` | Another device is paying for that target. After `retryAfter` seconds |
| 409 | `iap_sales_paused` | The server has paused new sales. The payment is not started |
| 400, 401, 404, 429, 503, 500 | Same as the table above | |

### 4.3 Message Keys and Response Codes

Message keys are kept separately so that the same response code can carry different text for different situations. The app uses the message key when it changes the text via `Rules.Messages`.

| Message key | Response code |
|---|---|
| `iap_cap_full`, `iap_cap_too_many` | `iap_cap_full` |
| `iap_target_busy` | `iap_target_busy` |
| `iap_target_missing` | `iap_target_missing` |
| `iap_sales_paused` | `iap_sales_paused` |
| `iap_granted_owner` | `iap_other_account` |
| `iap_owner_refunded`, `iap_owner_later`, `iap_owner_apple` | `iap_owner_gone` |
| `bad_request`, `unauthorized`, `not_found`, `iap_busy`, `internal_error`, `iap_store_off` | the same name |
| `iap_resync_failed` | `iap_store_unavailable` (operator re-query failed) |

The default texts are `DefaultMessages` (Korean) and `DefaultMessagesEN` (English) in `rules.go`. An implementation must keep the same keys in both sets (a test enforces this).
- The set is chosen by server configuration: Go `Rules.Locale`, Java `iapkit.messages.locale` or `IapRules.builder().locale(...)`. The value is `ko` (default) or `en`, and an unknown value is `ko`
- Order: the `Messages` the app gave → the chosen set. The request's `Accept-Language` is not read (one server, one language)
- Response codes, message keys, and response shapes are the same regardless of language. The app branches on `code`
- The app-side packages' `defaultMessages` are the same: Flutter `IapKit.configure(locale: 'en')` and React Native `createIap({ locale: 'en' })` use `defaultMessagesEn`

Basis: `purchase.go`, `kit.go`, `rules.go`, and the app-side `flutter/lib/src/kit.dart` (`iapShouldFinish`)

## 5. Tables

Every kit table name starts with `iap_`. Timestamps are `TIMESTAMPTZ` (UTC). `route` is a string, so there is no CHECK on it (a new route does not require changing the tables). The source of truth is `migrations/*.sql` (the comments there give the reasons).

The column that points to the app's user table (`user_id`) is an FK to `{{users}}` (default `users(id)`, `BIGINT`).

### 5.1 `iap_products` products for sale

| Column | Meaning |
|---|---|
| `route`, `product_id` | Primary key |
| `kind` | `subscription` or `product` |
| `entitlement` | Name of the entitlement a subscription grants. Subscriptions only |
| `units` | Quantity a one-time product grants. One-time products only |
| `consume` | Whether to consume the purchase on Google (default true). If true, the same product can be bought again. Has no meaning for subscriptions |
| `active` | If false, the product is no longer sold. Existing purchases are still honored |

- CHECK: (subscription, has `entitlement`, no `units`) or (one-time product, `units > 0`, no `entitlement`)
- There is no price column. The operator inserts products (`Seed` inserts only the rows that are missing). `Migrate` does not insert products

### 5.2 `iap_plans` billing period of a subscription plan

- Primary key `(route, product_id, plan_id)`, `period` is `month` or `year`, and `(route, product_id)` references `iap_products`
- On Apple the product ID is the plan, so `plan_id` is an empty value. On Google it is the base plan ID
- A plan with no row has an unknown period: no upcoming-renewal notice is sent and `period` is left out of `/iap/me`

### 5.3 `iap_account_tokens` account link values

| Column | Meaning |
|---|---|
| `token` | UUID primary key. The server generates it randomly (v4) |
| `user_id` | `ON DELETE CASCADE`. Deleting the account deletes the link value |
| `created_at` | |

- One value is used per account. Several may remain (values issued per target before 2026-11-27). Those values are kept as that user's values and used for finding the owner; when a new one is issued, the earliest-created one is handed out
- Index: `(user_id, created_at)`

### 5.4 `iap_reservations` payment intents and in-progress payment reservations

| Column | Meaning |
|---|---|
| `id` | UUID primary key. The server generates it |
| `user_id` | `ON DELETE CASCADE` |
| `target` | `NOT NULL`, at most 64 characters |
| `units` | `> 0` |
| `created_at` | Baseline for comparing with the payment time |
| `expires_at` | Deadline until which an in-progress payment reservation counts toward the cap |
| `keep_until` | Deadline until which the payment intent is remembered |

- Not a ledger. Rows may be deleted
- Index: `(user_id, units, created_at)`

### 5.5 `iap_purchases` transaction ledger

One row per transaction. Rows are never deleted. A refund is recorded with `state` and `revoked_at`. The exception is that rows past the retention period in section 5.9 are deleted.

| Column | Meaning |
|---|---|
| `id` | `BIGSERIAL` primary key |
| `route`, `transaction_id` | **Unique (`UNIQUE`)**. Submitting the same transaction twice inserts it only once. For the value, see section 8.5 |
| `original_id` | Value that groups one subscription. Apple's original transaction ID, Google's purchase token |
| `user_id` | The owner. `ON DELETE SET NULL` (the transaction stays even if the account is deleted) |
| `account_token` | The account link value the store returned (only if it looks like a UUID). Some purchases have none |
| `target` | The target a one-time product is attached to. `NULL` = target unknown (not granted), `''` = a product with no target, anything else = that target. `NULL` for subscriptions |
| `over_cap` | A transaction that was bought beyond that target's cap. Once true, it is never set back to false |
| `refund_requested_at` | When the server asked the store for a refund (Google) |
| `refund_attempts` | Number of refund request attempts |
| `product_id`, `kind` | `kind` is `subscription` or `product` |
| `env` | `production` or `sandbox`. Sandbox transactions are accepted but excluded from revenue totals |
| `state` | `paid` or `revoked` |
| `purchased_at`, `revoked_at` | |
| `refund_milli_percent` | The percentage of a refund in which the store returned only part of the price (023, Apple only). Thousandths of a percent, 1–99999. `NULL` means not refunded or fully refunded. Becomes `NULL` when the refund is reversed |
| `confirmed_at` | When the store confirmation (acknowledge, consume) finished. If no confirmation is needed (Apple, an already-confirmed transaction), it is filled in at insert time |
| `currency`, `price_milli`, `country` | `currency` matches `^[A-Z]{3}$`, `country` matches `^[A-Z]{2}$` (ISO 3166-1 two letters; Apple's three-letter `KOR` is converted by the server). `NULL` if unknown. Not used for entitlement decisions |
| `offer_kind` | The offer applied to that transaction's billing cycle (006). `free_trial`, `intro_price`, `promotion`, or `NULL` if none. This column separates the trial cycle from the first paid cycle after it. Not used for entitlement decisions |
| `service_period_start`, `service_period_end` | The service period the store recorded for that transaction (013). For Apple, the purchase and expiry times of the subscription transaction; for Google, the service period of the order (orders.get). Filled only when both are present and the start is before the end; otherwise both are `NULL`. Revenue recognition uses these values first for the service period (`docs/server.md`). Not used for entitlement decisions or subscription expiry. When a transaction that had no period is re-verified, it is filled once, and a filled value is never changed |
| `order_id` | Used only for lookup (005). The receipt number (GPA.…) of a Google one-time product. The unique key and entitlement decisions are handled by `transaction_id` |
| `created_at`, `updated_at` | |

- Indexes: `(user_id, kind)`, `(route, original_id)`, `(created_at) WHERE over_cap AND refund_requested_at IS NULL AND state='paid'`, `(created_at) WHERE confirmed_at IS NULL AND state='paid'`, `(order_id) WHERE order_id IS NOT NULL`
- On insert: do not "look up first, then insert if missing". Run `INSERT … ON CONFLICT (route, transaction_id) DO NOTHING` and use the number of rows inserted to decide whether the transaction is new. If the transaction already existed, fill `order_id` when it is empty, and fill the amount when it is empty (`price_milli IS NULL`). Once an amount is filled it is never changed
- Only `state='paid'` transactions are inserted (a transaction whose payment has not completed is not put in the ledger)

### 5.6 `iap_subscriptions` current state of one subscription

| Column | Meaning |
|---|---|
| `route`, `original_id` | **Unique**. One subscription |
| `user_id` | Current owner. `ON DELETE SET NULL`. It can change to the account that pressed restore purchases. Only one account holds it at a time |
| `product_id`, `plan_id` | `plan_id` is the Google plan; on Apple it is an empty value (`NOT NULL DEFAULT ''`) |
| `env` | |
| `state` | `paid`, `inactive`, `revoked` |
| `expires_at` | Expiry time |
| `grace_until` | When the payment-failure grace period ends. `NULL` when not in a grace period |
| `auto_renew` | If false, cancellation is scheduled (valid until the expiry date) |
| `latest_transaction_id` | |
| `billing_retry` | Payment is being retried (006). True for Apple billing retry (state 3) and Google account hold (`ON_HOLD`). `state` is then `inactive`, so there is no entitlement. It goes back to false when the subscription recovers. `NULL` is a row from before this column existed (treated as false) |
| `offer_kind` | The offer of the current cycle (006). Values are the same as `iap_purchases.offer_kind`. During a trial or discount, `state` is still `paid`, so the entitlement is granted |
| `price_change`, `price_change_deadline` | Price change consent state (006). `pending` (an increase that needs consent, not yet agreed), `agreed` (agreed), `notified` (an increase that needs no consent), or `NULL` if none. `price_change_deadline` is the consent deadline or the time the new price is due to apply, and is `NULL` if the store does not provide it. The entitlement is unchanged |
| `created_at`, `updated_at` | `updated_at` is also used by reconciliation to mark "just verified" |

- Index: `(user_id)`
- Entitlements are not stored. `/iap/me` computes them each time from this table and `iap_products`

### 5.7 `iap_notifications` received notifications

| Column | Meaning |
|---|---|
| `route`, `notification_id` | **Unique**. If the same notification arrives again, it is stored only once |
| `kind` | The type value from the store, as is (Google refund and cancellation types start with `voided/…`) |
| `payload` | The raw body. For off-store payment providers only `{kind, providerKey, orderId, subscriptionId}` is recorded instead (16.14) |
| `target_kind`, `target_id`, `original_id`, `order_id` | The subject to query again. Recorded on receipt. The state is not stored here |
| `result` | `received`, `processed`, `ignored`, `failed`. Default `received` |
| `error`, `attempts`, `received_at`, `processed_at` | |

- Index: `(received_at) WHERE result IN ('received','failed')`

### 5.8 `iap_notices` notices sent

- Columns: `id`, `user_id` (`ON DELETE SET NULL`), `kind`, `template`, `template_version` (default 1), `params` (JSONB), `env`, `dedupe_key`, `created_at`, `read_at`
- **Unique** `(user_id, dedupe_key)`: the same event is never announced twice. Rows with `user_id` `NULL` do not conflict with each other (in a unique key, `NULL`s are distinct values). No new notice is written for a row with no owner
- The wording is not stored. Only the template number and the values to fill in (`params`) are kept. `params` holds no amounts
- Index: `(user_id, created_at DESC)`
- For kinds and keys, see section 10

### 5.9 Retention periods and separate archive

- Rows detached from an account (`user_id IS NULL`) are moved to archive tables (`iap_withdrawn_purchases`, `iap_withdrawn_subscriptions`, `iap_withdrawn_notices`). Once a day, up to 1000 rows per table per run. The columns are those of the original table without `user_id`, plus `archived_at`
  - Transactions: rows 5 days past insertion (`created_at`)
  - Subscriptions: rows with `state <> 'paid'` whose expiry (the end of the grace period, if in one) is 5 days past. If an archived subscription comes back to life and ends again, the archive row is overwritten
  - Notices: all
  - Moving is a single SQL statement (delete and insert)
- Places that read the archive tables: one-time product submission (`409 iap_other_account` if found; the ledger is checked first, the archive tables after), transaction insert (after inserting, if the archive tables have it, the row just inserted is deleted), applying refunds and refund reversals, `GET /admin/iap/monthly` (the sum of the two tables), `GET /admin/iap/lookup` (`archived: true`), and retention deletion. Nothing else reads them
- Rows are deleted after 5 years. Once a day, up to 1000 rows per table per run. The same conditions apply to the archive tables and to the original tables (rows with no owner that have not been moved yet)
  - Transactions: 5 years since payment, and for refunded transactions, 5 years since the refund as well
  - Subscriptions: `state <> 'paid'` and both expiry and the last renewal 5 years ago
  - Notices: 5 years since written
  - Received notifications: 5 years since received and `result <> 'received'` (these rows carry no account ID, so they are deleted even if the account is alive)
- Transactions, subscriptions, and notices of people whose accounts are alive are not deleted (they are the evidence of what was bought)
- To prevent a deleted transaction from coming back, the submission path uses `iap_too_old` (section 8.4)

  - Extension records (`iap_extensions`): 5 years since written

Source: `migrations/001~008`, `store.go`, `retention.go`, `notices.go`

### 5.10 Accounting ledger (009)

- `iap_journal`: journal entry header. `event_key` (idempotency key, UNIQUE: `purchase:<route>:<transaction>`, `fee:…`, `refund:<route>:<transaction>:<n>`, `reversal:<journal number>`, `recognition:<route>:<transaction>:<YYYY-MM>`, `adjustment:<request number>`, `recon:fee:…`), `kind` (purchase, fee, recognition, refund, settlement, adjustment, reversal), `route`, `transaction_id`, `product_id`, `purchase_kind`, `env` (production or NULL), `country`, `currency`, `occurred_at`, `posted_at`, `period` (the 1st of the month in the accounting time zone), `origin_period` (the original month when the entry was booked into a different month because the original was closed), `reverses_id` (UNIQUE, an entry can be reversed only once), `basis` (estimated, confirmed), `memo`, `actor`. It has no user number and no FK to the ledger
- Partial refund (023, Apple `REFUND_PRORATED`): the refund entry is recorded for that percentage only. The store reports only a percentage, so the amounts are estimates; confirm the actual amounts with the settlement report
  - For each account of the transaction, balance × percentage is reversed, rounded to the currency's smallest unit. `store_receivable` takes the rounding remainder. Without a percentage the refund is full
  - A subscription ends with the refund. The deferred revenue that was not returned moves to `revenue` in the same entry
  - `memo` holds `partial refund <percentage>/100000`. When the percentage in the ledger differs from the memo, the entry is reversed and recorded again in the same pass. `reversals` in the close check counts these transactions too
- `iap_journal_lines`: `journal_id`, `account` (10 accounts: `store_receivable`, `deferred_revenue`, `vat_payable`, `revenue`, `refunds`, `store_fee`, `cash`, `fx_difference`, `adjustment`, and `input_vat`, added by 011), `debit_milli`, `credit_milli` (only one of the two is positive)
- `iap_periods`: one row per month. `state` (open, closed), `closed_at/by`, `reviewed_at/by`, `snapshot` (closing trial balance), `purge_hold_until` (011, the date until which retention deletion is held; NULL means no hold). `iap_period_log`: records of closing, reopening, review, and hold (a reason is required for reopening and hold; the `hold_until` of a hold record is the date set at that time, and NULL for a release record)
- Invariants: in every entry, total debits = total credits (a DEFERRABLE constraint trigger checks at commit), no header without lines, no inserts into a closed month (an insert takes the month row `FOR SHARE`, and closing modifies that row), no UPDATE, DELETE, or TRUNCATE on entries, lines, or logs (`ENABLE ALWAYS` triggers). Entries past the retention period are deleted only through `iap_ledger_purge(p_before, p_limit)` (SECURITY DEFINER). This function rejects a date more recent than 5 years (42501) and deletes only closed months. From 011, months on hold (`purge_hold_until` is today (UTC) or later) are skipped, and the entry that a reversing entry in a held month points to is kept as well. The pinned search_path and the revoked PUBLIC execute privilege are unchanged
- Retention: `Accounting.JournalKeepYears` (default 10 years, minimum 5 years), counted from January 1 of the year after the year containing the month. A month on hold is kept for additional time until its hold date

### 5.11 Settlement reconciliation (010)

- `iap_recon_reports`: uploaded reports. `kind`, `period`, `file_name`, `sha256` (UNIQUE, prevents uploading the same file twice), `size_bytes`, `raw` (gzip, 32 MiB limit), `raw_note` (the column left behind when `raw` is deleted), `timezone`, `line_count`, `skipped`, `range_start`, `range_end`, `superseded_by`, `uploaded_by`, `uploaded_at`
- `iap_recon_lines`: parsed lines. Order number, transaction type, time or period, product, country, currency, amount, quantity, tax, settlement currency and amount
- `iap_recon_items`: one row per (kind, month, matched key) (UNIQUE). `status` (matched, mismatch, only_store, only_ledger, pending), `reasons`, the values on the report side and the ledger side, `purchase_id`, `fingerprint` (if a re-run produces the same result, `resolved_*` is kept), `resolved_at/by`, `resolution`
- Retention: the same period as the ledger. Reports and results for a month with a ledger hold (`iap_periods.purge_hold_until`) are kept until that date as well

Source: `migrations/009_ledger.sql`, `migrations/010_recon.sql`, `migrations/011_ledger_fees.sql`, `journal.go`, `period.go`, `recon.go`

## 6. Migrations and the Applied-Migration History

- Files: `migrations/<number>_<description>.sql`. Numbers run from 1 with no gaps. If a name does not have this form or a number has a gap, startup is refused
- A file that has already shipped is never modified (the history looks only at the number)
- `{{users}}` in a file is replaced with the app's user table (`table(id)`). Default `users(id)`. The name may contain only lowercase letters, digits, and `_`, and the table may carry a schema (`app.members`). The ID column must be `BIGINT`
- History table

```sql
CREATE TABLE IF NOT EXISTS iapkit_schema_history (
  version integer PRIMARY KEY,
  name text NOT NULL,
  installed_at timestamptz NOT NULL DEFAULT now()
);
```

- Procedure: within one transaction
  1. `SELECT pg_advisory_xact_lock(hashtextextended('iapkit.migrate', 0))` (even if several servers call it at once, it is applied only once)
  2. Create the history table if it does not exist
  3. If the history contains a `version` greater than the number of files, fail with `iapkit schema has newer migrations; review before starting this server` (so an old server does not start on a new DB)
  4. In number order, run only the files to apply (6.1) among those whose `version` is not in the history, and record `(version, name)`
  5. Commit
- Whether a file has been applied is decided by the number (`version`) alone. The name is for the record
- To let a different implementation use the same DB, follow this history shape and lock key

Current files: `001_iap` (ledger, subscriptions, notifications, products, account link values, reservations), `002_notices` (notices), `003_plans` (plan billing periods), `004_intents` (payment intents: `keep_until`, and removes the target column from account link values), `005_order_id` (receipt number column), `006_subscription_edge_cases` (columns for subscription edge cases: payment retry, trial and discount, price increase consent. All new columns accept NULL), `007_withdrawn_archive` (archive of records of withdrawn accounts), `008_extensions` (subscription period extension records), `009_ledger` (accounting ledger, 5.10), `010_recon` (settlement reconciliation, 5.11), `011_ledger_fees` (ledger account `input_vat`, retention deletion hold column, replacement of the retention deletion function, 5.10), `012_next_product`, `013_service_period`, `014_grants` (operator grants), `015_events` (entitlement change events, section 14. Two tables, three triggers, five functions), `016_webhooks` (webhook state and give-up records, 14.7), `017_rate` (submission counts, 2.4), `018_event_request_id` (request ID of events, 2.6), `019_web_payments` (seven tables for payments outside the store, section 16). 009 to 011 are also used by the Java version. The Java version does use 019 (chapter 11, item 19). 009 to 011, 015, 016, 018, and 019 are optional modules (6.1).

Source: `migrate.go`, `users.go`, `migrations/`

### 6.1 Optional modules

- The core tables (14) are always created: products, plans, account link values, reservations, ledger, subscriptions, notifications, notices, the three archive tables, extensions, operator grants, and submission counts
- The rest are created only when the app turns them on. The numbers belonging to each module are in `migrations/modules.txt`

| Module | Numbers | Tables | What needs it on |
|---|---|---|---|
| `ledger` | 009, 010, 011 | 7 | Accounting ledger (5.10), settlement reconciliation (5.11), `/admin/iap/ledger/*`, `/admin/iap/recon/*` |
| `events` | 015, 016, 018 | 4 | Entitlement change events (section 14), webhooks, `EventPublisher`, `/admin/iap/webhooks` |
| `web` | 019, 020, 021, 022 | 12 | Payments outside the store (section 16), Apple external purchase reporting (16.20), Google external transaction reporting (16.21) |

- How to turn them on: Go `Migrate(ctx, db, WithModules(ModuleEvents, ...))`, Java `iapkit.modules=events,...`, standalone server `IAPKIT_MODULES=events,...` (`events` if empty)
- Files to apply: the core files not yet applied, plus the files of the enabled modules and of the **already installed modules** (a module with at least one of its numbers in the history). An installed module keeps receiving new files even if it is removed from the configuration. There is no way to turn a module off
  - A DB that ran `Migrate` before v0.12.0 has all modules installed, so it follows them as is
- A module turned on later is applied after core files with larger numbers. To make the result the same anyway:
  - Core files never reference module tables. A module file references only core tables and tables of its own module (tests enforce this)
  - Test: the columns, indexes, triggers, and functions are the same between a DB that turned modules on in the order core only, then events, then ledger and web, and a DB that had all of them on from the start
- When a module is absent, the kit
  - skips that module's steps in periodic processing and retention cleanup (for the ledger, it leaves one record only when `WithAccounting` was given)
  - answers that module's operator paths with `404 iap_module_off` to an operator and `404 not_found` to anyone else
  - Go `Kit.Events` and `RunPublisher` return `ErrModuleOff`. `Kit.UserDeleted` has nothing to do and simply finishes. Webhooks raise an alert once when turned on and do not run
  - Whether a module is installed is determined by whether its representative table (`iap_journal`, `iap_events`, `iap_payments`) exists. Only installed modules are remembered, so even if another server turns on a module while this server is running, it is seen from the next call

### 6.2 If you do not want to use the kit tables

The kit guarantees "never grant twice" with constraints inside the DB (unique keys, partial unique indexes, triggers, advisory locks). So it does not let each app change the table shapes. Instead, these paths are available:

- Add app tables: keep the app's payment information, such as orders, coupons, and referrals, in app tables and link it to kit rows by their numbers (`iap_purchases.id`, `iap_payments.order_id`). Do not add columns to kit tables (they would collide with the next version's migrations)
- Read in a different shape: turn on the events module (section 14), receive the events, and copy them into tables shaped the way the app wants (a read model). The kit tables stay as the write-side record
- Keep the tables out of the app DB: the standalone server (`standalone`) has its own DB, and the app uses it only through HTTP and events
- Do the storage yourself: use only the `iap` package (store verification, notification parsing, signature verification; no tables) and build storage, granting, and reconciliation in the app. Then the app is also responsible for the guarantees above

## 7. Concurrency Rules

Principle: the sum against a cap (N slots per target) is correct only under the user row lock. Under READ COMMITTED, if writes that change the count against the cap run without a lock, two transactions cannot see each other's changes when they count.

### 7.1 Lock types

| Name | How to take it | Where it is taken |
|---|---|---|
| User row lock | `SELECT <id> FROM <users> WHERE <id>=$1 FOR NO KEY UPDATE`. If the row does not exist, "no row" (404). It is not `FOR UPDATE`: an INSERT into another table that references the user row by FK (the FK check takes `FOR KEY SHARE`) does not wait | Submission, intent, account link value issue, applying refunds and refund reversals, processing a purchase that arrived first by notification, cap decision |
| Per-subscription advisory lock A | `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, `$1 = "iap:" + route + ":" + original_id` | Subscription submission, subscription notification processing (`iapSyncSubscription`). Prevents a race while the row does not exist yet |
| Per-subscription advisory lock B | `SELECT pg_advisory_xact_lock(hashtextextended($1 \|\| '/' \|\| $2, 0))`, `$1 = route`, `$2 = original_id`, that is, the key string is `route + "/" + original_id` | Functions that read and modify the subscription row (`iapSubscriptionOwner`, `iapUpsertSubscription`). `FOR UPDATE` cannot lock a row that does not exist, so this is used |
| Periodic processing lock | Session lock `SELECT pg_try_advisory_lock(hashtextextended('iapkit.sweep', 0))`. If it cannot be taken, that round is skipped. After finishing, `pg_advisory_unlock`. It is not a transaction lock (a connection must be held) | Periodic reconciliation |
| Migration lock | Transaction lock `hashtextextended('iapkit.migrate', 0)` | `Migrate` |
| Transaction row | `SELECT … FOR UPDATE` (setting the target, `iapSetTarget`) | Filling in the target |

If the key string is built differently in each implementation, servers sharing the same DB cannot block each other. A and B are different keys (the strings differ). The code does not say whether this is intended.

### 7.2 Lock order

- Subscription submission: A → user row → B (B is first taken in `iapSubscriptionOwner`)
- Subscription notification processing: A → B → (the FK check of the subscription row INSERT takes `FOR KEY SHARE` on the user row)
- One-time product submission, processing a purchase that arrived first by notification, applying refunds and reversals, intents: the one user row (and, if needed, the transaction row `FOR UPDATE` inside it)
- `LockUser`, used in the app's transactions: take it first. If the app locks another of its rows first and then locks the user row, it can deadlock with a kit transaction
- Do not make external calls (HTTP and so on) in a transaction that holds the user row lock
- Reason (from a code comment): the per-subscription lock must be taken before the user row. If the order is crossed, a deadlock occurs when a submission right after a new subscription and a `SUBSCRIBED` notification arrive together

### 7.3 Transaction time limits

A payment transaction sets the following right at the start with `set_config(…, true)` (applies only to the transaction and does not remain when the connection returns to the pool).

| Setting | Value |
|---|---|
| `lock_timeout` | 5 seconds |
| `statement_timeout` | 10 seconds |
| `idle_in_transaction_session_timeout` | 30 seconds |

If a limit is exceeded, PostgreSQL cancels the statement and the transaction is rolled back. The request gets `503 iap_busy`.

### 7.4 Where store calls and confirmation happen

- Store calls (lookup, refund) are made outside the transaction. The transaction does only "check the owner → ledger → commit"
- Store confirmation (Google acknowledge, consume) is done **after commit**. Even if it fails, the grant is kept, and periodic reconciliation re-confirms rows whose `confirmed_at` is empty. Google refunds automatically if a purchase is not confirmed within 3 days
- Confirmation and refund requests run to completion even if the request is cut off (even if the client closes the connection). The reason is that if the store has refunded but the record is lost, the next round tries to refund the same order again. Each store call uses its own time limit (15 seconds)
- When submitting a subscription, the time at which reading from the store started is remembered. A subscription row that notification processing modified after that (`updated_at` later than the start of the read) is not overwritten in its state columns with the old state this request read; only the owner is changed. The time is measured backward from the DB's `clock_timestamp()` (so it does not depend on clock skew between the server and the DB)

### 7.5 Idempotency

- Transactions: `(route, transaction_id)` unique + `ON CONFLICT DO NOTHING`
- Notifications: `(route, notification_id)` unique + `ON CONFLICT DO NOTHING`
- Notices: `(user_id, dedupe_key)` unique + `ON CONFLICT DO NOTHING`
- If different accounts submit the same transaction at the same time, the loser cannot insert because of `ON CONFLICT`, looks at the owner again, and if it differs, gets `409 iap_other_account`

Source: `store.go` (`iapBegin`, `iapLockUser`, `iapLockLine`, `iapLockSubscription`, `iapUpsertSubscription`), `purchase.go`, `notify.go` (`iapSweepLocked`, `iapSyncSubscription`, `iapApplyPurchaseState`, `iapSyncPurchase`), `ledger.go`, `migrate.go`

## 8. Entitlement Decision Rules

### 8.1 Decision order

The transaction the store answered with (`current`; for a subscription, the current state of the one subscription) is examined with `Check`. Only the store's answer is looked at, not values the app sent. The first check that matches, from the top, is the result. The account check goes last: "another account" is a case where a subscription can be taken over by restore purchases, so it is judged after confirming that the transaction itself is sound.

| Order | Check | If it matches |
|---|---|---|
| 1 | Is the transaction's app ID (Apple bundle ID, Google package name) the same as our app's? | `422 iap_purchase_rejected` |
| 2 | Is the product ID in `iap_products` (including products no longer sold)? | `422 iap_unknown_product` |
| 3 | Is the environment `production`, or does the server allow sandbox? | `422 iap_sandbox_not_allowed` |
| 4 | Is the transaction not refunded or cancelled (`revoked`)? | `409 iap_purchase_refunded`. A notification may have been missed, so the server first reflects the state by the same path as notification processing (asks the store again and updates the ledger and subscription rows), then answers. Even if reflecting fails, the 409 is still returned |
| 5 | Has payment completed (`paid`)? | If not, `202 pending`. This bucket holds both awaiting payment and one-time products that are `inactive` |
| 6 | Is the transaction's account link value empty or one of this user's values (case-insensitive comparison)? | If different, it is marked "another account" (`wrongAccount`) and processing continues. The owner check decides it |

- A transaction with an empty account link value passes. Purchases that did not go through the app (offer codes, subscriptions made directly in the store) have no value, and in that case the transaction is attached to the user who submitted it
- If a subscription is `inactive` (expired, on hold), it is treated as `paid` and checked through step 5. It is recorded, but the response `status` is `inactive`

### 8.2 "Is this the transaction of this app and this account?"

- App: step 1 (app ID). Apple's evidence is a signed transaction, so if the bundle ID differs, it is already `iap_purchase_rejected` at the evidence verification stage
- Account: step 6 and the owner check. The transaction's account link value is compared against the UUID we issued per user. A value that does not look like a UUID (a value another app put in, and so on) is treated like an empty value and is not put in the ledger's `account_token` column
- Sandbox: if the server switch is off, it is rejected; if on, it is accepted but recorded as `env='sandbox'` and excluded from revenue. If the switch is turned off, sandbox entitlements granted earlier also disappear from `/iap/me` (they are filtered out when read)

### 8.3 Subscription submission

In order, inside a transaction (the lock order of 7.2):

1. Per-subscription advisory lock A, user row lock
2. Read the owner of the subscription row (B lock + `FOR UPDATE`): `mine` (the owner is this user), `taken` (another user is the owner), none, or no owner (`user_id IS NULL`)
3. If `!mine` and (`taken` or `wrongAccount`) and `restore=false`: `409 iap_other_account`
4. If `mine`, set the response `status` to `already`. If `!mine && taken`, change the owner (only a log is written)
5. Read the row before modification (`FOR UPDATE`) and insert or update the subscription row (overwrite with the store's current state). A notice is written only at the moment the state changes
6. If it is a newly granted subscription (`!mine`, `restore=false`, not `inactive`, `paid`), a payment-complete notice (`purchase_done`)
7. Google: if this subscription replaced an old one (`linked`), end the old chain with `inactive` and `auto_renew=false` (if not ended, two rows would grant the entitlement for one purchase)
8. If the submitted transaction is `paid`, put it in the ledger. If it is a transaction seen for the first time, and `mine`, and `restore=false`, a payment-complete notice (renewal payment)
9. If `inactive`, set the response `status` to `inactive`
10. Commit → confirm (confirm; subscriptions are not consumed)

### 8.4 One-time product submission

Inside a transaction (after the user row lock):

1. Read the owner of this transaction (`route`, transaction key) from the ledger
2. **A transaction with no owner** (the row exists and `user_id IS NULL`): if the target (`target`) is also `NULL`, it is a transaction that was never granted (the account that paid withdrew). Submitting it again gets the same answer and a refund (→ "The account that paid withdrew" below). If it has a target, the account withdrew after receiving it, so go to step 3
3. The row exists and the owner is a different user (or a row with no owner that came here from step 2): `409 iap_other_account` (a one-time product does not move between accounts)
4. The row does not exist and the payment is old (`purchased_at` is earlier than `now - 5 years + 1 day`): `409 iap_too_old`. This prevents a transaction that was deleted after the retention period from coming back. For the grant criterion, a missing time is treated as old
5. The row does not exist and `wrongAccount` (the account was switched between paying and submitting): find the account that paid (`grantee`) from the transaction's account link value
   - If found: put it in the paying account (`grantee`). Confirm (consume) as well, and answer with `409 iap_other_account` (message key `iap_granted_owner`). Simply rejecting would make the app finish the transaction, and the user would pay and not receive
   - A value that does not look like a UUID: not a value we issued. It is not treated as a withdrawal; it is another party's value, so `409 iap_other_account` (no refund)
   - Looks like a UUID but is an unknown value: the account that paid withdrew, and its link value row was deleted too (→ "The account that paid withdrew" below)
6. Put it in the ledger (under `grantee`). If it could not be inserted (someone inserted it in the meantime), look at the owner again. If the owner differs from `grantee`, `409 iap_other_account`. If it is the same and that row is `revoked`, `409 iap_purchase_refunded`. Otherwise `status = already`
7. Determine the target: section 8.6. If `grantee` is not the submitting user, the `reservation` and `target` the app sent are not used (only that account's intents are looked at)
8. If the target is determined (`known`): cap decision (8.7). If it was inserted for the first time or the target was filled this time, and `restore=false`, a notice (`purchase_done` if granted, `product_over_cap` if the cap was exceeded)
9. Delete the payment intent that was used: an intent that matches the number the app attached is always deleted. An intent found by quantity is deleted only when the transaction was inserted for the first time or had its target filled (so that a resubmitted old transaction does not delete another payment's intent). If the number the app attached did not match (a number left after the payment), it is left and not deleted
10. Commit. Then the post-commit steps

After commit:
- A transaction with an unknown target (`known=false`) is **not** confirmed or consumed. If it were consumed and then sent back, the app would finish the transaction and the user would have paid and received nothing. If it is not consumed, the app can attach the target and resubmit, and if it never can, the server refunds after 2 days (backed by Google's automatic 3-day refund). The response is `422 iap_target_missing`
- Any other `paid` transaction that the store has not confirmed is confirmed (`consume` = the product's `consume`). On success, `confirmed_at` is filled
- A transaction bought beyond the cap (`over_cap`) is consumed and then a refund is requested (Google only). The response is `200` with `overCap: true`, `autoRefund`
- If `grantee` is not the submitting user, `409 iap_other_account` (`iap_granted_owner`)

The account that paid withdrew (handling a transaction with no owner):
- It is not granted. It is left in the ledger with no owner (`user_id NULL`, `target NULL`). If it were rejected without a record, iOS would finish the transaction and the money would be gone with nothing left behind
- It is refunded after commit. It is not confirmed (consumed). Even if the Google refund fails, periodic reconciliation refunds again after 2 days, and if that also fails, the automatic 3-day refund backs it up
- Response `409 iap_owner_gone`. Message key: `iap_owner_apple` if the store does not do the refund (Apple), `iap_owner_refunded` if the refund request succeeds, `iap_owner_later` if it fails

### 8.5 Transaction key

The value put in the ledger's `transaction_id`.

| Transaction | Key |
|---|---|
| Apple (all kinds) | Transaction ID. If absent, the original transaction ID |
| Google one-time product | Purchase token. Google says not to use the order ID as a unique key (a purchase made with a promotion code has no order ID). The order number (GPA.…) is put separately in `order_id` (only when it differs from the transaction ID) |
| Google subscription | Order ID. On each renewal the purchase token stays the same and a new order ID is created. If there is no order ID, the purchase token |

`original_id` of a subscription: Apple's original transaction ID, Google's purchase token.

### 8.6 Determining the target

Which target a one-time product transaction is a purchase for (when `Rules.TargetRequired`) is found from the payment intent saved on the server. It is not carried in a store value (Apple says to use the same `appAccountToken` for all purchases of one account, and Google treats this value as an account identifier).

`target` when inserting into the ledger: if the app requires a target, `NULL` (unknown), otherwise `''`. For a transaction inserted with no owner (a withdrawn account), `NULL`.

Search order:

1. `reservation`: the number the app received just before payment and attached to the submission. It is used only if it is this user's row and `created_at <= payment time + 1 minute` (it was recorded before the payment). This prevents an old transaction submitted together with the current number from taking the current payment's intent
2. If there is no number or it does not match (a notification came first, the number was lost, a payment finished late): among this user's rows with `keep_until > now()`, look at those created between 72 hours before the payment time and the payment time + 1 minute, up to 20, most recent first
   - If some have the same quantity, only that group is considered; if none do, all of them are treated as one group
   - If all the targets in the group are the same, use the newest
   - If intents with different targets are mixed, it is **unknown** (different targets were paid for at the same time on two devices). The target decided by a notification is not changed afterward, so the server does not guess and leaves it until the app submits with a number or a target
3. If neither of the above determines the target, the `target` the app sent (a purchase made outside the app, and so on). If empty, it is unknown

Once determined, it is written to the ledger: if a target already exists (not `NULL`), it is left as is. It is filled only when empty (`filled`). `''` (an app with no targets) and `NULL` (unknown) are distinguished.

### 8.7 Exceeding the cap

- The cap (`cap > 0`) is enforced in two layers
  - Before payment: in-progress payment reservations (3.2) stop two devices from buying beyond the cap at the same time
  - After payment: a transaction that still exceeds it is marked `over_cap`, not granted, and refunded. When counting quantities, the count is also clipped at the cap once more
- Decision (inside the user row lock): when the transaction's target is determined, if `sum of quantities of other transactions + this transaction's quantity > cap`, then `over_cap = true`. Other transactions = same user, same target, `kind='product'`, `state='paid'`, `over_cap=false`, not this transaction, and the environment condition (sandbox allowed, or `production`)
- The transaction is treated as exceeding as a whole (a bundle product is not partially honored)
- Once true, it is never set back to false (so that a refund of an earlier transaction later does not grant a transaction that already had a refund requested)
- If a refunded transaction is reversed (Apple), the cap is decided again. If the same target was bought again while it was refunded, the reversed transaction becomes the one that exceeds (a `product_over_cap` notice)
- If `cap = 0`, there is no cap (no reservation, no refund for exceeding)

### 8.8 Refunds (what the server requests)

- Only Google works (`orders.refund`, requires the order ID). Apple does not let the developer refund (the user asks Apple). The notice explains this
- Targets: transactions over the cap, transactions whose target is never learned (after 2 days), transactions with no owner (a refund was already tried at submission, so no waiting)
- If already requested (`refund_requested_at` is set), it is not requested again and is treated as success
- If there is no order ID (promotion code and so on), it cannot be requested. `refund_attempts` is raised to 20, the row is excluded from reconciliation, and the operator handles it
- 24-hour limit: if the number of rows with `refund_requested_at` in the last 24 hours has reached the limit (default 20, changeable by an environment variable; if 0, no refunds are made and only counting is done), no request is made. If the count cannot be obtained, no request is made either. The attempt count is not spent in this case
- On failure, the attempt count is raised and periodic reconciliation tries again. The interval is immediate if `refund_attempts` is 0; otherwise `min(1 minute × 2^attempts, 6 hours)` after `updated_at`. After more than 20 attempts, it stops
- If the store hits its rate limit (429), that is not a failure of this transaction, so the attempt count is not spent

Source: `purchase.go`, `store.go`, `iap/check.go`, `iap/apple.go`, `iap/google.go`

### 8.9 Rules that turn a store transaction into a "grantable state" (adapters)

Rules that reduce the store's answer to our `state` (`paid`, `pending`, `inactive`, `revoked`). These decide step 5 of 8.1 and family sharing.

Apple

- Environment: anything other than `Production` is sandbox (an unknown value goes to the side that is excluded from revenue)
- Default `paid`. If `revocationDate` is present, `revoked`
- **Family sharing**: a non-consumable-type (not `Consumable`) transaction is treated as the user's own only when `inAppOwnershipType` is `PURCHASED` or empty. `FAMILY_SHARED` (shared from a family member's purchase), `ASSIGNED` (multi-seat), and any other unknown value are set to `inactive` and not granted. Consumables cannot be family-shared, so the ownership type is not checked (so that the person who paid does not fail to receive because of an unknown value and keep getting redelivery)
- Subscription state: among the entries (lineages) in the subscription status response, pick the one for the original transaction ID that was asked about. Statuses `Active` and `GracePeriod` alone are `paid`, `Revoked` is `revoked`, anything else is `inactive`. If the transaction side is `revoked`, `revoked` wins. Even if the status is `paid`, if it fails the ownership type check it is lowered back to `inactive`
- `autoRenew`: when `autoRenewStatus` in the renewal info is on. `graceUntil`: the grace period expiry time in the renewal info
- `billingRetry`: true only when the subscription status is `BillingRetry` (3). Apple also retries payment during the grace period (4), but the entitlement exists then, so it is not set to true
- `nextProductId`: when `autoRenewProductId` in the renewal info differs from the current product and auto-renew is on, that value (DB `next_product_id`, 012). When the plan is changed within the same group, Apple leaves the current subscription and changes it from the next renewal. Until then, the transaction and product ID are the old ones. Google gives the deferred new plan as a separate item, and that item is read as the current subscription, so this value is not used there
- `offerKind`: `free_trial` if the transaction's `offerDiscountType` is `FREE_TRIAL`; otherwise `offerType` 1 is `intro_price`, and any other non-zero value (promotional offer 2, offer code 3, win-back 4) is `promotion`. If there is no offer, an empty value
- `priceChange`: empty if `priceIncreaseStatus` in the renewal info is absent, 0 is `pending`, 1 is `agreed`. The notification `PRICE_INCREASE` (subtypes `PENDING`, `ACCEPTED`) is, like other notifications, only a signal to "ask again", and the value is read from the answer to the new query
- Confirmation (confirm) is nothing for the server to do (the app finishes the transaction). `acknowledged` is always true

Google

- Subscription state: `ACTIVE`, `IN_GRACE_PERIOD`, and `CANCELED` (cancelled but time remains) are `paid`, `PENDING` is `pending`, anything else is `inactive`. In a grace period, `graceUntil` = the expiry time (Google extends the expiry time during the grace period)
- `billingRetry`: true when the subscription state is `ON_HOLD` (account hold). The state is `inactive`. Paused (`PAUSED`) is not a retry
- `offerKind`: `free_trial` if the subscription item's `offerPhase` is `freeTrial`, `intro_price` if `introductoryPrice`. Otherwise, `promotion` if `signupPromotion` is present. In the base price phase, an empty value
- `priceChange`: look first at `priceStepUpConsentDetails.state` of the auto-renewing plan (`PENDING` → `pending`, `CONFIRMED` → `agreed`), and if absent, at `priceChangeDetails` (mode `PRICE_INCREASE` with `OUTSTANDING` → `pending`, `CONFIRMED` → `agreed`; mode `OPT_OUT_PRICE_INCREASE` with `OUTSTANDING` or `CONFIRMED` → `notified`. `APPLIED`, `CANCELED`, and `PRICE_DECREASE` are not recorded). The deadline is `consentDeadlineTime`, or `expectedNewPriceChargeTime` if absent
- One-time product `purchaseState`: `PURCHASED` → `paid`, `PENDING` → `pending`, `CANCELLED` → `revoked`, anything else `inactive`. There must be exactly one product line item
- A test purchase (`testPurchase`) is sandbox. Anything else is production
- A consumed one-time product (`CONSUMPTION_STATE_CONSUMED`) is treated as already confirmed (if you ask again to confirm an already consumed purchase, Google rejects it with 400)
- Quantity purchases: if `quantity > 1`, it is not accepted (so that only one slot's worth is not granted). Since it is not consumed, Google refunds after 3 days
- In subscription notifications, Google treats the refund notification (`voided`) as the basis for a refund (section 9)

## 9. Notification Processing and Periodic Reconciliation

### 9.1 Processing a single notification

Targets: notifications with `result IN ('received','failed')`, received within the last 30 days, and either never processed or last processed before `1 minute × 2^min(attempts,10)` ago. Up to 100 are taken, oldest first. The outcome is recorded as `processed`, `ignored`, or `failed`, and `attempts` is incremented. A panic or exception is recorded as `failed` so that it does not block other notifications.

| Notification | Handling |
|---|---|
| No transaction to re-query (`target_id`) | `ignored` |
| The store for that route is turned off | `failed` |
| Google refund or cancellation (`kind` starts with `voided/`) | A notification that passed authentication is itself the evidence of the refund. Do not decide from a lookup result (a Google purchase lookup does not guarantee that a refund is reflected, and old tokens cannot be looked up). Use `target_id` and `order_id` as the transaction key and reflect the refund in the ledger. If a one-time product is not in the ledger (refunded before submission), leave it as `failed` and retry. This prevents a late submission from opening the entitlement based only on a lookup. For a subscription, also align the subscription state with the store's answer |
| Subscription notification | Re-query the store for the one subscription, align the subscription row, then align the latest transaction as well |
| Anything else | Re-query the transaction and align the refund state in the ledger. If a one-time product is not in the ledger (the notification came first), find the owner by the account link value and grant it |

Aligning a subscription: if the row exists, only the state is fixed and the owner stays as is (the owner is decided by our table; the store's account link value remains the old value even after a transfer). If the row does not exist, find the owner by the account link value, or failing that by the owner of the old lineage this subscription replaced, and create the row; if no owner is found, do not create it ("linked when the app submits"). If the store no longer has it, finalize it as no entitlement (`inactive`) (Google stops reporting 60 days after expiry), and send an expiry notice if it was `paid`. If payment is pending, record only "just checked" (`updated_at`). The same applies to transactions that are not accepted (another app, an unknown product, sandbox switch off), so that reconciliation does not repeat only this row.

Applying a refund (`iapApplyPurchaseState`): read the transaction's owner, lock the user row (do not lock if there is no owner), and change `paid` → `revoked` (with a notice) or `revoked` → `paid` (Apple only). If Apple's refund percentage differs from the recorded one, the row goes back to `paid` and then to `revoked` again (the events `purchase` and `refund` are sent again; the notice is written once per transaction). Google does not reflect a refund reversal: a Google lookup only says "is it valid now", so the next lookup would revive a row that a refund notification marked.

### 9.2 Periodic reconciliation

Even with multiple servers, only the one holding the periodic-processing lock (7.1) runs. It runs every minute, and immediately when a notification arrives.

1. Transactions whose store confirmation is not finished: `confirmed_at IS NULL`, `state='paid'`, created 1 minute to 4 days ago, excluding one-time products whose target is unknown (`target IS NULL`). If already confirmed (including consumption, for Google products that must be consumed), only record it; otherwise confirm and record it
2. Fill in missed notifications and refunds from store lists (Apple notification history, Google voided purchases for 30 days). Every 6 hours, and 15 minutes later if it fails (optional)
3. Process the backlog of notifications (9.1)
4. Re-request refunds for transactions over the cap, and refund transactions whose target is never learned (after 2 days, within 3 days) and transactions with no owner (Google only)
5. Re-query subscriptions: those that are valid and whose expiry (the end of the grace period, if in grace) is within 5 minutes and whose last refresh was 10 minutes ago; those that are `inactive` with expiry within 60 days and last refresh 24 hours ago; those that are `paid` or `revoked` with expiry in the future and last refresh 24 hours ago (to catch missed refunds and reversals)
6. Renewal-upcoming notice for annual subscriptions (optional, every 6 hours)

7. Fill the accounting ledger (optional): missing journal entries; every 10 minutes, revenue recognition and completeness checks for the closed month; once a day, deletion of journal entries and settlement reports past their retention period. A failure here does not affect the results of steps 1 to 6

The retry interval for failed refunds is in 8.8, and for failed notifications in 9.1. Per-step deadlines, backing off on store rate limits (429), alerts, notification connectivity tests, and the ledger are operational features, not required by the spec.

Basis: `notify.go`, `store.go` (`iapPendingNotifications`, `iapUnconfirmedPurchases`, `iapDueSubscriptions`, `iapUngrantedToRefund`)

## 10. Notice (Inbox) Records

A notice is written once, "at the moment the state changes". Read the previous value of the row to be modified first (`FOR UPDATE`) and compare it with the new value. Write it in the same transaction (or the same SQL statement) that changes the state. If there is no owner (`user_id` 0), do not write it.

| `kind` | `template` | `dedupe_key` | When |
|---|---|---|---|
| `purchase_done` | `T3` | `purchase_done:<route>:<transaction key>` | A newly granted subscription, a renewal transaction of a subscription seen for the first time, a one-time product when it is granted |
| `billing_retry` | `T16` | `billing_retry:<route>:<original_id>:<expiry time>` | Billing retry newly started (`inactive` and `billing_retry` goes from false to true). Once per retry period (same expiry time). Do not write the expiry (`expired`) notice at this time. Do not write it if another valid subscription for the same entitlement exists. `params.expiresAt` |
| `payment_failed` | `T7` | `payment_failed:<route>:<original_id>:<grace end time>` | A grace period newly started (grace end time differs from before) |
| `expired` | `T8` | `expired:<route>:<original_id>:<expiry time>` | It was `paid` and became `inactive` (when not a retry). Or a subscription that was in billing retry became `inactive` without retry (the retry ended and the subscription ended). Do not write it if a refund was just announced (within a day), or if another valid subscription for the same entitlement exists |
| `cancel_scheduled` | `T10` | `cancel_scheduled:<route>:<original_id>:<expiry time>` | Auto-renewal was on and was turned off, and usage time remains |
| `subscription_refunded` | `T9` | `subscription_refunded:<route>:<original_id>:<transaction number or expiry time>` | A subscription became `revoked`. Once per transaction |
| `product_refunded` | `T9` | `product_refunded:<route>:<transaction key>` | A one-time product became `revoked`. Do not write it for a transaction bought over the cap (it was announced by the over-cap notice) |
| `renewal_upcoming` | `T4` | `renewal_upcoming:<route>:<original_id>:<expiry time>` | Annual subscription, in use, auto-renewal on, not in grace, expiry within the next N days (default 14, 2 to 60). Not used for monthly subscriptions or plans with an unknown period |
| `product_over_cap` | `T15` | `product_over_cap:<route>:<transaction key>` | Bought over the cap, not granted and refunded. `params.autoRefund` is initially `false` and is changed to `true` when the server requests the refund |

- Times are written as UTC RFC 3339 at second precision (`2026-12-10T01:02:03Z`). They must match the SQL-side format (`YYYY-MM-DD"T"HH24:MI:SS"Z"`) so that the same event collapses into one row
- A refund is written by `iapRevokePurchase` in the same SQL statement as the state change. If a refund of the same subscription was already announced within a day, it is not written
- `params`: common `route`, `productId`, `kind`. For subscriptions `expiresAt`; for one-time products `units` and `target` (`units` in a refund notice is the quantity taken back). If only part was refunded, `refundMilliPercent`. `purchase_done` also has the payment time `purchasedAt` (absent when the order lookup of a Google subscription fails; the app then uses `createdAt`). For the refund notice of a transaction that was not granted because the target was unknown, `opened: false`. No amounts are included

Basis: `notices.go`, `store.go` (`iapRevokePurchase`)

## 11. Differences Between Implementations

Open PR #39 (Java version: family-sharing subscription defense, refund order ID) is titled as addressing items 1 and 5. Its contents have not been read.

The Go version and the Java version (`java/`) were compared by reading the code. They were not verified by running them (the Java tests were not run either). Same in both: paths, request and response JSON, status codes and error codes, lock order and key strings (A, B, `iapkit.sweep`, `iapkit.migrate`), transaction timeout, `set_config`, handling of payment intent, over-cap, withdrawn account, transaction paid by a different account, and unknown target, and notification response codes.

| # | Difference | Go | Java | Impact |
|---|---|---|---|---|
| 1 | Re-check of family sharing for Apple subscriptions | In `Subscription`, after setting the state to `paid`, it checks the ownership type once more and lowers it to `inactive` (`iap/apple.go`) | Only `fromApple` checks the ownership type. `subscription()` re-decides the state with `appleStatus` and overwrites it to `PAID` if `Active`. There is no ownership type re-check (`AppleIapStore.java`) | Found by reading: if a subscription received through family sharing has the state `Active`, the Java version may grant it. The test only covers `fromApple` (`AppleOwnershipTest`). Not verified by running |
| 2 | Purchase history, seller information, operator paths | Present (`GET /iap/purchases`, `seller`, `/admin/iap/*`) | Same | Row times are UTC to the second (the Go version emits microseconds in the DB connection time zone). `next.at` in `purchases` keeps microseconds |
| 3 | A new notification wakes the periodic processing | It wakes it | Same. When a new notification (other than a connectivity test) is stored, that server's periodic processing runs at once. The first run is also immediately after start | None |
| 4 | Scope of periodic reconciliation | Per-step deadlines, backing off on store rate limits (429), filling missed notifications and refunds from store lists, renewal-upcoming notices, deleting records past retention, alerts, notification connectivity tests, notification silence detection | All of these exist. Remaining differences: a step deadline is checked only between items and does not cancel a store call in progress (each call has the 15-second limit of item 6). There is no limit that keeps the log of rejected notification requests to a few lines per minute. There is no ledger step (item 16). The off-store payment step exists (item 19, without PG settlement reconciliation) | A round can run past a deadline by up to one call. A burst of badly signed notifications writes one log line per request |
| 5 | Order ID for refund re-requests | During reconciliation, it asks the store again with the purchase token to get the order ID | Uses the ledger's `coalesce(order_id, transaction_id)`. If `order_id` is empty (a row whose order number was not received, or a row from before 005), the purchase token is used as the order ID | Found by reading: refund requests for such rows may fail repeatedly (stops at attempt 20). Not run |
| 6 | Store call timeout | 15 seconds per request; confirmation and refund are detached from request cancellation and get a separate 15 seconds | Same (15 seconds; 30 for list calls). The call runs on a separate thread and the caller waits only until the limit. Confirmation, refund and extension are detached from the caller thread's interrupt | A call past the limit that is reading a socket can continue in the background until the adapter's connect/read timeout |
| 7 | Unit of length limits | `proof` 16384 and `target` 64 are counted in bytes (Go `len`) | Counted in characters (`String.length()`, UTF-16 units) | Values containing multi-byte characters such as Korean are judged differently at the boundary |
| 8 | Request JSON parsing | `encoding/json`. `1.0` in a numeric field is rejected | Jackson. `1.0` is accepted (Java README) | The format is looser |
| 9 | UUID check for account link values | When inserting into the ledger, a regular expression; for owner lookup and rejection decisions (`iapTokenOwner`, `iapSubmit`), `uuid.Parse` (also accepts braces, `urn:uuid:`, and 32 digits without dashes) | All use a regular expression (36 characters with dashes) | Store values that supply a UUID in another shape may be judged differently. It was not verified whether the stores supply such values |
| 10 | Authentication failure response | The app's authentication function writes the response | If `IapUserResolver` (for UUID apps, `IapUserIdResolver`) returns empty, the kit writes `401 unauthorized` | The shape of the error body depends on the app code (Go) |
| 11 | When the path does not exist | `404` from the standard library router (body is a string) | Spring `404` (empty body), or an empty `404` for notification paths | The app only looks at the status code |
| 12 | Operations settings | Environment variables `IAP_*` | Spring settings `iapkit.*` | The names differ |
| 13 | Apps whose user ID is a UUID (issues #6, #45) | `Users{IDType: "UUID"}`, `Kit.AuthID`. The internal `userID` has three kinds: integer, UUID, none; the argument is `any`. Integer ID 0 is also a valid ID | `iapkit.users.id-type=UUID`, `IapUserIdResolver` (`Optional<?>`). Internal IDs are `Long` or `UUID`, and none is `null`. The `lockUser`, `units`, and `entitlements` that the app calls have both a `long` argument (existing) and an `Object` argument (`Long`, `UUID`, UUID string) | Same table shape (`user_id` is `uuid`), same records, and same HTTP spec, so each can attach to the other's DB. If the ID kind differs from the setting, both reject it (Go returns 500; Java returns `IllegalArgumentException` and HTTP 500). Differences: under the default (BIGINT), when inserting a transaction, Java keeps the old SQL that treats ID 0 as "no owner" (Go treats 0 as an ID). Under the UUID setting it uses NULL as is. Java also accepts `Integer` and `Short` as integer IDs |
| 14 | Subscription edge-case columns (006, issue #49) | The Apple and Google adapters read `billing_retry`, `offer_kind`, `price_change`, `price_change_deadline` and record them in the subscription row and transaction row. It writes the payment method check notice (`T16`), the post-retry expiry notice, and two statistics (`priceIncreasePending`, `billingRetrySubscriptions`) | Fills the same columns with the same rules as the Go version (`AppleIapStore`, `GoogleIapStore`, `IapNotices`, `IapBacklog`). The tests `EdgeCasesTest` and `EdgeAdaptersTest` port the cases from Go `edge_test.go` and `iap/edge_test.go` | Two implementations using the same DB produce the same result. Two differences: the whole Apple subscription status query (`subscription()`) needs the library client and could not be tested, so only the renewal information reading inside it (`applyRenewal`) is tested. If the Google price-change deadline time cannot be read, Go gives zero and Java gives `null` (both are stored as NULL). As with the Go version, the shape of store responses was not actually verified (the `확인 필요:` comments in the code) |
| 15 | Subscription period extension (008) | `POST /admin/iap/extend`, `iap.Extender` (Apple renewal date extension, Google `subscriptionsv2.defer`) | Present (`IapExtend`, `IapExtender`). Request, response, and `iap_extensions` records are the same. Difference: while a store is resting after a rate limit, it is not called and no attempt is used (Go uses an attempt). Real Apple/Google calls have not been tested | None |
| 17 | Operator grants (014) | `POST /admin/iap/users/{id}/grants`, `POST /admin/iap/grants/{id}/revoke`, `GET /admin/iap/grants`, `grants` in `/iap/me` | Same. The Java version also serves the three grant paths, `grants` in `/iap/me`, and `grants` in `GET /admin/iap/users/{id}`. `granted_by` and `revoked_by` are the name given by the `IapAdminName` bean, like `Kit.AdminName` in the Go version (`admin` if absent). The request ID of grant and revoke events is carried as in the Go version (row 18) | None |
| 18 | Entitlement change events (015, 016, 018) | Writing (trigger), `Kit.Events`, `Kit.UserDeleted`, expiry (periodic reconciliation), cleanup (`Kit.EventKeep`), webhooks (`Kit.Webhooks`, `Kit.ResendWebhook`, two operator paths), `EventPublisher` and `Kit.RunPublisher`, request ID (2.6, `TagTx`) | Same. Writing (trigger) and expiry/cleanup (the periodic job calls the same DB functions; retention is `iapkit.events.keep`), plus the pull API `IapEvents#events` (`Kit.Events`), `IapEvents#userDeleted` (`Kit.UserDeleted`), webhooks `iapkit.webhooks[]` (`IapWebhooks`: same headers, signature, retry schedule, give-up archive and alert; operator paths `GET /admin/iap/webhooks` and `POST /admin/iap/webhooks/failed/{id}/resend`), the outlet `IapEventPublisher` with `IapPublishers#run` (`Kit.RunPublisher`), and the request ID (filter `IapRequestIdFilter`; `IapRequestId#tag` is `TagTx`). Differences: there is no HTTP route that serves the pull API (the app builds one on `IapEvents`; nothing corresponds to the Go standalone server's `GET /v1/events`), and webhooks and outlets are sent by one thread per receiver (every 1 second), not by the 1-minute periodic job. The Java version also has a Kafka outlet in a separate Gradle module `iapkit-kafka` (`IapKafkaPublisher`, `kafka-clients`), with the same message key, value and headers, `acks=all` and an idempotent producer | Apps on the Java version can pull events and receive webhooks just like the Go version. When sharing a DB with the Go version, keep receiver names from colliding (the lock and cursor live in the same table) |
| 19 | Payments outside the store (019, chapter 16) | One-off payments, billing-key and provider-renewed subscriptions, operator paths, seven adapters (Toss, PortOne, Stripe, PayPal, NicePay, Inicis, KCP), PG settlement reconciliation, external purchase reporting (16.20, 16.21) | One-off payments, billing-key and provider-renewed subscriptions and operator paths exist with the same tables, idempotency keys, lock names and billing key encryption. The seven adapters are turned on by the same environment variables (or `iapkit.{provider}.*`), and the app can also supply its own `PaymentProvider` bean. PG settlement reconciliation is built in for Toss, Stripe and PayPal; other providers use an `IapSettler` bean (row 16). External purchase reporting (16.20, 16.21) exists with the same tables, body formats, paths and environment variables (tested against fake servers only) | Neither version has been checked against real PG accounts |
| 16 | Accounting ledger and settlement reconciliation (009, 010) | The ledger step in periodic reconciliation, `/admin/iap/ledger/*`, `/admin/iap/recon/*`, `WithAccounting`, `Kit.AdminName` | Present (`IapBooks`, the `IapAccounting` bean, the `IapAdminName` bean). Journal keys, accounts, amounts and rounding, response JSON, error codes, and advisory locks are the same. Checked by porting the Go test cases with their expected values. Differences: times in ledger and reconciliation responses are UTC to the second (the Go version can emit nanoseconds). For PG settlement reconciliation the app supplies an `IapSettler` bean (the Java adapters do not read settlements). | Keys and locks match so that both implementations can use one DB. With the same 600 transactions fed to both, every journal line was identical through refunds, reversals and month-end close (2026-12-23). The two processes have not been run at the same time |

### What the Java version states directly in its README (not overlapping with the table above)

- If there is no user row, `lockUser` throws an exception and returns `404` (Go: row-not-found error → `404`, the same result)
- Periodic reconciliation is sequential processing, and step deadlines are checked only between items
- Grant events (callbacks) are not built (Go has none either)

## 12. Unverified Items

- Every item in this document was written by reading the code. The Go tests (which need a DB) and the Java tests were not run this time
- The response shapes of the real Apple and Google stores. The adapter rules are transcribed as written in the code
- The split of required and optional in the spec (the table in chapter 3, steps 2 and 6 of 9.2, operational features) is the judgment of whoever writes the document. It must be decided in issue #21
- Whether it is intentional that the two subscription-level lock keys A and B differ: the code comments describe the role of each, but do not separately explain why the two differ
- The case where the Java version runs on the same DB mixed with a Go process (the Java README also says it was not tested)
- Accounting ledger and settlement reconciliation (5.10, 5.11, 2026-12-12): not verified with real store settlement files (before launch). The signs of `Tax` and `Google fee` in Google Earnings and the date time zone, the month in which a refund is captured, the sign of Apple return rows and the trailing rows, the time zone of the accounting calendar, whether `Vendor Identifier` equals the product ID. The `expiryTime` after a Google account hold, and whether an Apple renewal date extension changes that transaction's `expiresDate`. Permissions in a deployment where the app role is separated from the owner (the test DB user was a superuser)

## 13. Operational Metrics

Numbers the kit emits to the outside (issue #52). The kit does not use a specific metrics library. They are not required; they are operational features (present in the Go and Java versions).

- Go: the app fills `Kit.Metrics` (the `iapkit.Metrics` interface: `Inc`, `Observe`, `Gauge`). If nil, nothing happens. No dependency is added to `go.mod`
- Java: emitted under the same names only when the app has a Micrometer `MeterRegistry` bean (Micrometer is an optional dependency). If the app supplies an `IapMetrics` bean directly, that is used
- The flow of the grant decision and the transaction boundaries are unchanged. Metrics are emitted only after the decision is finished (submission), after route handling is finished (notification receipt), after one notification is processed, and after counting the backlog. Panics and exceptions in the receiver are swallowed
- Reconciliation metrics (notification processing results, pending count) are called while holding the reconciliation lock (`iapkit.sweep`). It is not a grant-decision lock (user row, subscription level). If the receiver is slow, reconciliation can be delayed, so the receiver must return immediately

Names are written in Go (Prometheus text format). Micrometer names replace underscores with dots and drop `_total` and `_seconds` (for example, `iapkit_verify_requests_total` becomes `iapkit.verify.requests`). With a Prometheus registry, Java also produces the same strings as Go.

| Name | Type | Labels | Meaning |
|---|---|---|---|
| `iapkit_verify_requests_total` | counter | `route`, `result` | Number of purchase submission (`POST /iap/purchases`) requests. `result` is `ok` (200), `pending` (202, payment pending), or `failed` (error response) |
| `iapkit_verify_failures_total` | counter | `route`, `reason` | Number of failed submissions. `reason` is the response's error code (`iap_unknown_product`, `iap_purchase_not_found`, `iap_store_unavailable`, `unauthorized`, `internal_error`, etc.) |
| `iapkit_verify_duration_seconds` | duration | `route`, `result` | Time from the start of a submission request to the response (including the store lookup). For Go, emitting `_count` and `_sum` is the minimum commitment |
| `iapkit_notifications_received_total` | counter | `route`, `result` | Number of notification requests. `result` is `accepted` (newly stored), `duplicate` (already received), `test` (connectivity check), or `rejected` (not accepted) |
| `iapkit_notifications_rejected_total` | counter | `route`, `reason` | Number of notifications not accepted. `reason` is `auth`, `otherApp`, `malformed`, or `unverified` (same classification as `rejected` in `/admin/iap/stats`) |
| `iapkit_notifications_processed_total` | counter | `route`, `result` | Result of periodic reconciliation processing one notification: `processed`, `ignored`, `failed`. Notifications skipped due to store rate limits (429) and those cut off by the reconciliation deadline are not counted |
| `iapkit_notification_retries_total` | counter | `route` | Number of notifications left to be retried after a processing failure (one processing that ended as `failed` is one retry reservation). If a retry succeeds, it is counted in `processed` |
| `iapkit_notifications_pending` | gauge | none | Number of notifications received but not yet processed (`result='received'`) |
| `iapkit_notifications_failed` | gauge | none | Number of notifications that failed processing and are waiting for retry (within 30 days) |
| `iapkit_purchases_unconfirmed` | gauge | none | Number of transactions whose store confirmation (acknowledge, consume) is not finished |
| `iapkit_oldest_pending_notification_age_seconds` | gauge | none | Age in seconds of the oldest unprocessed notification. 0 if none |
| `iapkit_oldest_unconfirmed_purchase_age_seconds` | gauge | none | Age in seconds of the oldest unconfirmed transaction. 0 if none. Google refunds if not confirmed within 3 days |

- `route` is `apple` or `google`. Submissions rejected before the route is read (authentication failure, body error) and unknown route values are `unknown` (so that the number of labels does not grow with request values)
- Gauges are refreshed on every periodic reconciliation cycle (1 minute). With multiple servers, only the one holding the reconciliation lock emits. The value is counted from the DB, so it is the same on every server
- Counters belong to that server process. They start from 0 on restart, and with multiple servers they are viewed summed
- Metrics count the same things as `/admin/iap/stats`. stats is the DB numbers at that moment (JSON); metrics are for seeing change over time
- The Java version attaches the unit `seconds` to `iapkit.oldest.*.age` so that `_seconds` appears at the end of the Prometheus name

Basis: `metrics.go`, `purchase.go` (`iapSubmitMetered`), `notify.go`, `history.go` (`iapLogSweep`), Java `IapMetrics`, `IapMicrometerMetrics`

Verified by tests: submission success, failure (by reason), and duration; the four notification receipt results; processing failure and retry; the pending-count gauge; that grants are unchanged even if the collector panics or throws (Go `metrics_test.go`, Java `MetricsTest`); the example server's `/metrics` (Go `example/app_test.go`). Not verified: how it looks when connected to a real Prometheus or Micrometer backend, and reconciliation delay when the receiver is slow while many notifications arrive at once.

## 14. Entitlement Change Events (015)

- Status: writing (trigger), pulling (Go `Kit.Events`, standalone server `GET /v1/events`), expiry, retention cleanup (#95), webhooks (14.7, #96), and the Kafka outlet (`EventPublisher`, a separate module, [`msa.en.md`](msa.en.md) section 4.3, #97) exist
- Basis: `migrations/015_events.sql`, `events.go`, `events_test.go`
- Purpose: let other services know about refunds, expiries, and revocations even if they cache entitlements. What the receiving side must do is in [`msa.en.md`](msa.en.md) chapter 4

### 14.1 A single event

```json
{"id":"8f0c…","type":"entitlements.changed","userId":"7","reason":"refund","at":"2026-12-18T09:00:00Z","cursor":"812345.1042"}
```

| Field | Meaning |
|---|---|
| `id` | Event ID (UUID v4, created by the server). The same even if the same event is sent again. The receiver uses it to filter duplicates |
| `type` | Currently only `entitlements.changed`. Payment kinds may be added in stages 4 and 5 |
| `userId` | The user whose entitlements changed. A string (a BIGINT ID is also carried as a string, to use the same shape as UUID users) |
| `reason` | The table below. The receiver treats an unknown value as "re-read" |
| `at` | The time of the transaction that changed the state (DB clock) |
| `cursor` | The position from which to continue reading when pulling (14.3). The receiver returns it unchanged without interpreting it |
| `requestId` | If present: the `X-Request-Id` (2.6) of the request that changed the entitlement. The field is absent if a periodic job changed it or if the writer did not plant it. In Kafka it is also carried as the header `request-id` |

- The entitlement list and expiry times are not carried. The receiver reads the current state with an entitlement lookup (`GET /v1/users/{id}/entitlements`, `Kit.Entitlements`)
  - Reason: even if events arrive out of order, re-reading is always correct. If state were carried in the body, a late old event could overwrite the new state

| `reason` | When |
|---|---|
| `purchase` | A transaction became `paid` and an entitlement arose (by any path: submission, notification, reconciliation) |
| `renew` | A subscription's expiry time or grace period was extended (renewal, billing retry success, period extension) |
| `refund` | A transaction or subscription became `revoked` through a refund or cancellation. If it becomes `paid` again through a refund reversal, `purchase` |
| `expire` | A subscription became `inactive`, or the expiry (end of grace) time or a grant deadline passed (14.4) |
| `grant` | Operator grant |
| `grant_revoke` | Operator revocation |
| `transfer` | The subscription owner changed through purchase restore. One event each for the old owner and the new owner |
| `delete` | Account deletion (section 15.4) |

- When written: in the **same transaction** that changes the state above (outbox). A write that does not change the state (re-fixing to the same state, `already`) is not written
- Within one transaction, only one event is written for the same user and the same `reason`
- Rows without an owner (`user_id` NULL) are not written
- The writer is a DB trigger (AFTER INSERT and UPDATE on `iap_subscriptions`, `iap_purchases`, and `iap_grants`). It is not put into each implementation's functions
  - Reason: there are 9 places in the Go version and over 8 in the Java version that write to change entitlements, and some run outside a transaction. If it were put into each function, missing even one place would lose events. A trigger runs in the same transaction as that write, whichever implementation writes it with whichever function
  - It is decided by looking at one row
    - Subscription: if the new row is `paid`, `purchase`. If the owner changed, `transfer` to the old owner and the new owner (if there was no old owner, `purchase` to the new owner). If the owner is the same: became `revoked` → `refund`; left `paid` → `expire`; `revoked` to `paid` → `purchase`; `inactive` to `paid` → `renew`; while staying `paid`, if the end (the later of expiry and grace) increased, `renew`, and if it decreased, `expire`
    - Transaction of a one-time product: if "counted" (`paid`, has a target, and not over the cap) goes false → true, `purchase`; true → false, `refund`. Subscription transaction rows are not written
    - Operator grant: inserting a valid grant gives `grant`; closing a valid grant gives `grant_revoke`
  - It can also be written when something changed and changed back within one transaction (for example, if a transaction is inserted and then marked as over the cap in the same transaction, `purchase` and `refund`). The receiver re-reads, so the result is the same

### 14.2 Table `iap_events`

| Column | Type | Meaning |
|---|---|---|
| `seq` | `BIGINT` PK, sequence `iap_events_seq` | Insertion order. Not commit order |
| `tx_id` | `BIGINT NOT NULL DEFAULT txid_current()` | The writing transaction's ID (64-bit with epoch). This is used instead of `xid8` so that it also works on PostgreSQL 11 |
| `event_id` | `UUID NOT NULL UNIQUE` | The `id` in 14.1. v4 shape. Since PostgreSQL 11 has no `gen_random_uuid()`, the DB function `iap_event` builds it from the md5 of the sequence number and a random value (the number is part of the input so two rows never get the same value) |
| `user_id` | `TEXT NOT NULL` | No foreign key (the user table's name and type differ per app). It remains even if the account is deleted (section 15.1) |
| `reason` | `TEXT NOT NULL` | The table in 14.1. No CHECK (so that kinds can be added without altering the table) |
| `created_at` | `TIMESTAMPTZ NOT NULL DEFAULT now()` | The `at` in 14.1 |

- Indexes: `(tx_id, seq)` (pull order), unique `(tx_id, user_id, reason)` (one event per user and reason within a transaction; insertion uses `ON CONFLICT DO NOTHING`)
- Baseline table `iap_event_marks`: `expire` (how far expiry events have been searched, `at`), `purged` (how far cleanup has deleted, `tx_id`, `seq`)
- DB functions: `iap_event(user, reason)` (insert one row; does nothing if there is no owner), `iap_events_expire()` (14.4), `iap_events_purge(keep, limit)` (14.5). The Go and Java versions call the same functions

### 14.3 Pulling and cursors

- The order is `(tx_id, seq)`. `cursor` is `"<tx_id>.<seq>"`
- Rows handed out: only those with `tx_id < txid_snapshot_xmin(txid_current_snapshot())`
  - All transactions below that have finished. So rows in that range no longer grow
  - A new transaction always gets an ID at or above the current xmin. So a row that becomes visible later is always after a cursor already handed out
- Continuing to read by `seq` alone is not allowed. If the transaction that got a number first commits late, the receiver skips that number. Adding only `tx_id < xmin` is also not enough. A transaction that wrote another row first and got its ID early may commit first with a larger number
- Delay: if there is an unfinished transaction anywhere in the database cluster, events after it are not released until it finishes. They are not lost. Payment transactions have a time limit (7.3), but in configuration A, a long transaction in the app also causes delay. A prepared transaction (`PREPARE TRANSACTION`) does too
- Library: `Kit.Events(ctx, after string, limit int)` → list of events and the next cursor
- Standalone server: `GET /v1/events?after=<cursor>&limit=<1 to 500, default 100>`
  - Response `200 {"events":[…], "next":"<cursor>", "hasMore":bool}`. If there is nothing to hand out, `events` is `[]` and `next` is the received `after` unchanged
  - If there is no `after`, start from the earliest retained
  - If the position of `after` has disappeared through retention cleanup, `410 iap_events_expired`. The receiver discards all its cache and re-reads from the earliest
  - A malformed `after` is `400`
  - Authentication is the same as other `/v1` paths (service key, #94)

### 14.4 Expiry events

- Subscription expiry and grant deadlines occur when the time passes. The DB rows do not change
- Periodic reconciliation (9.2) calls `iap_events_expire()` on every cycle. It writes `expire` to the owners of "`paid` subscriptions that ended (including the end of grace) and grants whose deadline passed between the last baseline and now", and moves the baseline to now
  - It does not mark each row. Adding a column to the subscription table would require also changing the archive table (`iap_withdrawn_subscriptions`) and the archive code
  - If renewed before the end passes, the row does not fall into the interval. If renewed after it passes, `renew` follows `expire`
  - If a store notification makes the state `inactive` after the time has passed, the trigger writes `expire` once more (the same reason can arrive twice)
- So `expire` can be later than the actual time by up to the reconciliation interval (1 minute). A receiver that needs to know immediately should compute it directly from `expiresAt` in the entitlement lookup

### 14.5 Retention and cleanup

- Default 30 days. The Go version changes it with `Kit.EventKeep` (minimum 1 day; the DB function also rejects less than 1 day). The Java version uses `iapkit.events.keep` (default 30 days, same minimum)
- Periodic reconciliation deletes old rows once a day (at the same time as archive-period deletion). It goes from the front in `(tx_id, seq)` order, deletes only rows of finished transactions, and stops when it first meets a row still to be retained. So the deleted range is always one block at the front
- The end of the deleted range is recorded in `purged` of `iap_event_marks`. A cursor earlier than that gets `410` (Go `ErrEventsExpired`). The cursor check and the read happen in one snapshot (REPEATABLE READ)

### 14.6 What to include in spec tests

- Even if two transactions commit their numbers in reverse order (both cases in 14.3), the receiver gets every event at least once
- Reading twice with the same cursor gives the same result
- A write that does not change the state (`already`) writes no event
- If the transaction that changed the state is rolled back, there is no event either
- A cursor past the retention period gets `410`

### 14.7 Webhooks

- Status: Go version (`Kit.Webhooks`, standalone server `IAPKIT_WEBHOOK_URL`) and Java version (`iapkit.webhooks[]`, `IapWebhooks`, chapter 11, item 18). Basis: `webhook.go`, `webhook_test.go`, `migrations/016_webhooks.sql`
- It is only an outlet. The truth is `iap_events`, and for each receiver the server runs the pull in 14.3 on its behalf
  - One cursor per receiver (`iap_webhook_state`). No delivery state per event
  - Events are sent one at a time in order, and when a 2xx is received the cursor advances. On failure it stops at that event and sends again (later events wait)
  - Reason: events carry only "re-read" (14.1), so the receiver's result is the same even if the order shifts. If a receiver is down, everything fails anyway
- A receiver that is newly turned on starts from the end visible at that time. Past events are not sent all at once. The receiver reads all entitlements once when it first connects
- Request
  - `POST <URL>`, `Content-Type: application/json`, body `{"type":"entitlements.changed","timestamp":"<event time>","data":<the event in 14.1>}`
  - Headers follow [Standard Webhooks](https://www.standardwebhooks.com/): `webhook-id` (the event `id`), `webhook-timestamp` (Unix seconds at send time), `webhook-signature` (`v1,<base64(HMAC-SHA256(key, id.timestamp.body))>`)
  - The signing key is `whsec_<base64>` (24 bytes or more). If there are several keys, sign with all and carry them side by side separated by spaces (while rotating keys)
  - Each attempt is re-signed with the current time. The receiver may reject a `webhook-timestamp` older than 5 minutes
  - Redirects (3xx) are not followed and are treated as failure. 15 seconds per attempt
- Retry intervals: 5 seconds, 5 minutes, 30 minutes, 2 hours, 5 hours, 10 hours, 10 hours (8 attempts including the first, about 27 hours)
  - One alert (`OnAlert`) on the 4th failure
  - If all 8 fail, give up: move it with the body as sent into `iap_webhook_failed`, leave an alert, and go on to the next event
  - The operator resends with `POST /admin/iap/webhooks/failed/{id}/resend` (same body, same `webhook-id`, new signature). Status and the list of given-up items are at `GET /admin/iap/webhooks`
  - Given-up records are deleted after 90 days
- If the event retention period (14.5) passes while unsent, skip to the end visible at that time and leave an alert. The receiver must re-read all entitlements
- Even with multiple servers, only one server sends per receiver
  - On one connection, take a session advisory lock (`iapkit.webhook:<schema>:<name>`) with `pg_try_advisory_lock`. A server that cannot take it skips that cycle
  - Do not wait for HTTP while holding a transaction open. An open transaction holds the snapshot xmin and delays the entire pull in 14.3 by that much
- Delivery is at least once. If the server dies before the state is written, the same event goes again. The receiver filters by `webhook-id` ([`msa.en.md`](msa.en.md) section 4.2)
- Tests: the signature test values from the Standard Webhooks repository, in-order delivery, events before turn-on are not sent, resend after failure, not sent before the wait time, giving up and operator resend, 20 events delivered exactly once each even with 6 servers running at the same time (without the lock the same event is received 4 to 6 times and the test fails), a cursor past the retention period


## 15. Account Deletion

- Status: the standalone server `DELETE /v1/users/{id}` and Go `Kit.UserDeleted` exist (#98). The Java version has no `UserDeleted` (chapter 11, item 18)
- Basis: `standalone/users.go`, `standalone/users_test.go` (the four items in 15.5, fixing old-version tables, the 5-year cleanup)
- Configurations A and B: the app deletes its own user row. The kit tables follow the foreign key rules (`ON DELETE`). There is no separate function for the kit to call (section 15.4 only when writing an event)
- Configuration C: the standalone server owns the user table, so it provides a deletion path (section 15.3)

### 15.1 What is deleted and what is kept

| Table | When the account is deleted | Reason |
|---|---|---|
| `iap_account_tokens` | Deleted (`CASCADE`) | The value linking an account to store purchases. Once deleted, whose purchase it was cannot be found from store records alone |
| `iap_reservations` | Deleted (`CASCADE`) | Not a ledger |
| `iap_grants` | Deleted (`CASCADE`, 014) | Entitlements given by an operator. Not a transaction record |
| `iap_purchases`, `iap_subscriptions` | Kept. Only `user_id` becomes `NULL` (`SET NULL`) | Payment records are retained for 5 years. Moved to the archive table as in section 5.9 and deleted after 5 years |
| `iap_notices` | Same | Record that a notice was sent |
| `iap_notifications` | Unchanged (there is no account ID column) | The raw payload contains the account link value, but the link value row was deleted, so the person cannot be found. Deleted after 5 years |
| `iap_extensions`, `iap_journal*`, `iap_periods`, `iap_recon_*` | Unchanged (there is no account ID column) | |
| `iap_events` | Unchanged. Deleted after the retention period (14.5, default 30 days) | If events that other services have not yet read were deleted, the receiver's cursor would be thrown off. All that remains is the user ID and the reason |
| Standalone server `iapsrv_spends` | Kept. Only `user_id` becomes `NULL` (`SET NULL`); deleted 5 years after being spent | A record of spending purchased quantity. It is evidence in refunds and disputes. Tables created up to v0.12 had no rule on the foreign key, so users could not be deleted. The standalone server fixes the rule at startup |

- User IDs are not reused. If a deleted ID were given to a new person, retained records and events would look like the new person's
  - A and B: it is enough that the primary key of the app's user table does not reuse IDs (`BIGSERIAL`, UUID)
  - C: the app server decides user IDs, so the standalone server blocks reuse with a deletion mark (section 15.3)

### 15.2 Store subscriptions and future payments

- Deleting the account does not cancel the store subscription. For Apple there is no way for the server to cancel it, and the user cancels in the device settings
- Before deletion, the app tells the user "the subscription must be cancelled separately". It does not block deletion ([`LEGAL.md`](LEGAL.md) (Korean) L4, T12)
- Renewal and refund notifications that arrive after deletion are processed as rows without an owner (section 9.1). If a different app account does a purchase restore with the same store account, it attaches to that account (section 8.3)
- If a transaction whose payment completed under a deleted account is submitted late, do not grant it and refund, as in "the paying account withdrew" in section 8.4
- Recurring payments outside the store are different. If left, billing continues
  - Billing key (16.6): the billing key is deleted together with the account, so the kit can no longer charge
  - Subscriptions renewed by the provider (16.6.1): if the owner of the subscription row becomes empty, periodic processing requests cancellation from the provider

### 15.3 Standalone server (C): `DELETE /v1/users/{id}`

- Authentication: same as other `/v1` paths (service key, `X-Iapkit-Secret`)
- In one transaction it does the following
  1. User advisory lock: `pg_advisory_xact_lock(hashtextextended('iapsrv.user:' || id, 0))`
  2. Insert into the deletion mark `iapsrv_deleted_users(id BIGINT PRIMARY KEY, deleted_at TIMESTAMPTZ)` (`ON CONFLICT DO NOTHING`)
  3. Delete from `users`. The rest is handled by the foreign key rules in 15.1
  4. If a row was deleted in 3, one event (`reason: "delete"`, section 15.4)
- The response is always `204` (no body). The first deletion, an already-deleted user, and a never-seen ID are all the same
  - The sender can resend the same request until it receives `204` (idempotent)
  - A deletion mark is also left for a never-seen ID. This also blocks the case where the payment side first meets that ID after it was deleted in the user service (a late request)
- There is no in-progress or failed state. Being one transaction, it either finished entirely or nothing changed
  - On a DB error, it is `500` or `503 iap_busy` as in section 2.5 and nothing changed. The sender resends
  - Moving to the archive table (5.9) runs separately once a day. It is unrelated to the deletion response
- An ID with a deletion mark
  - Requests that create a user (kit paths that use the user header) and `POST /v1/users/{id}/spend` are rejected with `410 iap_user_deleted`. No user row is created
  - Reads (`GET /v1/users/{id}/entitlements`, `units`) return the same empty value as for a never-seen ID
  - The deletion mark is deleted after 5 years (same as the retention period). The columns are only the ID and the time
- Creating a user also takes the same advisory lock, checks the deletion mark inside it, and then inserts. For an existing user it does not lock, and ends with one read (almost every request)
  - Reason: if "insert if there is no deletion mark" is done without a lock, the insert cannot see the mark before the deleting transaction commits, and waits for the user row's commit. When the deletion commits, the insert goes in without conflict and the deleted ID comes back to life
- When a deletion and that user's submission overlap
  - If the submission takes the user row lock (section 7.1) first, the deletion (the row lock of `DELETE`) waits. The submission commits and then the user is deleted, and the transaction just inserted remains through `SET NULL`
  - If the deletion commits first, the submission's user row lock finds no row and returns `404 not_found`. The case where the deletion commits right after checking the user row is the same (it appears in the test `TestDeleteRacesCreate`). The transaction does not enter the ledger. A store notification or periodic reconciliation inserts it as a transaction without an owner and refunds it

### 15.4 Deletion event

- `delete` is added to `reason` in 14.1. It means "this user was deleted"
- The receiver clears that user's cache. Re-reading returns empty entitlements
- Where it is written
  - C: the deletion transaction in 15.3
  - A and B: the app calls `Kit.UserDeleted(ctx, tx, user)` in the transaction in which it deletes its own user row (only for apps that write events). If not called, there is no event. Other services learn of it through the user service's deletion event
- Other events (`refund`, `expire`, etc.) are not written for rows whose owner was removed through the foreign key's `SET NULL` (the "rows without an owner" in 14.1)

### 15.5 What to include in spec tests

- Sending `DELETE` twice for the same ID returns `204` both times, and there is 1 event
- `DELETE` for a never-seen ID also returns `204`, and sending a user-header request for that ID returns `410 iap_user_deleted`
- After deletion, ledger, subscription, and notice rows remain with `user_id IS NULL`, and account link values, reservations, and operator grants are gone
- Even if deletion and user creation run at the same time, no user row for the deleted ID reappears

## 16. Payments Outside the Stores

- Status: the one-time payment (16.5) and the webhook and reconciliation (16.9, 16.14) are implemented in the Go version (#106, Toss). Recurring payments, disputes, the cancel API, and the evidence records are not done yet (#107 to #110). Anything that changes during implementation is fixed in this section first
- Scope: web payments outside the app and domestic PGs (the first provider is Toss Payments). Overseas providers (stage 5) use the same framework. Choosing the provider is the stage 5 decision gate in [`roadmap.md`](roadmap.md) (Korean)
- Basis: the #53 investigation, overseas and domestic payment technical material and a legal review (2026-12-18), and the public documentation of Toss Payments, Stripe, and PortOne

### 16.1 Principles

- Products, entitlements, quantities, the ledger, events, and the accounting ledger are the same ones the store payments use. Only the route (`route`) differs (`toss`, `portone`, `stripe`, and so on. The `route` in 5.5 has no CHECK)
- The ledger (`iap_purchases`) holds **only completed transactions**, as it does today (5.5). The states between opening the checkout window and completion belong to the payment attempt table (`iap_payments`, 16.3)
- The server decides the amount. The amount the app sends is used only for comparison (unlike store payments, where the store decides the amount)
- A notification (webhook) from a provider is used only as a signal to "look it up again". State is decided by the response of the provider's lookup API (the same as the store notifications in section 9)
- The kit builds no path, field, or log that receives a card number or CVC. The checkout window is handed to the provider's screen (redirect). The kit handles only the order number, the provider payment key, and the billing key
- No DB transaction is open during a provider call. The writes and events that apply the result of the call are one transaction (section 7)
- Which countries see what (whether to open web payments) is the app's decision. The kit only provides a hook that receives an allowed-country list (16.12)

### 16.2 Terms

| Term | Meaning |
|---|---|
| Provider | The PG or payment service that processes the payment. Same as the `route` value |
| Payment attempt | The unit of opening the checkout window once. One row of `iap_payments`. One order number |
| Order number (`order_id`) | Created by the server. Passed to the provider and returned, to find the payment attempt. 6 to 64 characters of `[A-Za-z0-9_-]`. Contains no user number or email |
| Provider payment key | The ID the provider attaches to one payment (Toss `paymentKey`, Stripe PaymentIntent ID). Becomes the `transaction_id` in the ledger |
| Billing key | The provider-side reference to a payment method used for recurring payments (Toss `billingKey`). It is not a card number |
| State owner (`state_owner`) | Who initiates subscription renewal. `library`: the kit charges the renewal (Toss billing). `provider`: the provider renews and the kit only applies the result (Stripe, Apple, Google) |

### 16.3 Payment Attempts `iap_payments` (migration #105)

| Column | Meaning |
|---|---|
| `id` | `BIGSERIAL` |
| `route`, `order_id` | Unique |
| `user_id` | The user who started the payment. `ON DELETE SET NULL` |
| `product_id`, `kind`, `target`, `units` | The product fixed when the checkout window was opened. The target and quantity of a one-time product follow the same rule as 8.6 |
| `amount`, `currency` | The amount the server decided. An integer in the smallest unit (won, cents). Conversion to the provider's unit happens in one place only, the adapter (16.11) |
| `state` | 16.4 |
| `provider_key` | The provider payment key. It may not exist before approval |
| `provider_state` | The provider's original state string (`DONE`, `WAITING_FOR_DEPOSIT`, and so on). Not used for decisions; used for lookup |
| `canceled_amount` | The sum of canceled amounts (16.7) |
| `deposit_due` | The deposit deadline (virtual account) |
| `check_after` | After this time, the reconciliation job asks the provider again (16.9) |
| `expires_at` | The time at which waiting or unknown ends. After it, the state is `expired` |
| `purchase_id` | The ledger row (`iap_purchases.id`) inserted when the payment completed. There is no foreign key (ledger rows are moved by separate retention and retention cleanup). It is always present when the state is `paid`, `partial_canceled`, or `disputed` (CHECK) |
| `method` | The kind of payment method (card, virtual account, and so on). The provider's value as is |
| `subscription_id`, `attempt` | For a recurring payment cycle, the subscription number (`iap_subscriptions.original_id`) and which attempt this is |
| `fee_amount`, `settled_amount`, `settled_currency`, `fx_rate`, `fx_source`, `fx_at`, `settled_at` | Fees and settlement. Filled in by settlement reconciliation (#108) |
| Tax and location columns | 16.12. Used in stage 5, but created in this migration |
| `raw` | The raw response (JSON) of the last lookup. Payment method identifiers are removed before storing |
| `created_at`, `updated_at` | |

- Indexes: `(user_id, created_at)`, `(check_after) WHERE state IN ('pending','unknown','waiting_deposit')`, `(provider_key) WHERE provider_key IS NOT NULL`
- Partial unique: for one user, one product, and one target, only one row may be `pending` or `unknown` (so that pressing the checkout button twice does not start two payments)
- Cancel records `iap_payment_cancels`: multiple rows per payment. `(payment_id, provider_cancel_key)` is unique. Amount, tax amount, reason, who requested it (operator name or `provider`), and time. Even with several partial cancels, the sum equals `canceled_amount`. `canceled_amount` is at least 0 and at most `amount` (CHECK)
- The provider payment key is unique per route (`(route, provider_key)`). The webhook, the return path, and reconciliation all find the same row
- Web price table `iap_web_prices`: primary key `(route, product_id, currency)`, the amount (integer in the smallest unit), and whether it is on sale. The product must be the same `(route, product_id)` in `iap_products` (foreign key). Products for a PG route are also inserted into `iap_products` with that `route`
- The schedule `iap_web_subscriptions` for subscriptions whose renewal the kit initiates: `(route, original_id)` points to `iap_subscriptions`. The billing key, the period (`period`), the cycle number, the next charge time, and the retry count. It is deleted together with the subscription row
- When an account is deleted: the payment attempts and evidence remain with `user_id` set to `NULL`, the billing keys are deleted, and the renewal schedule stops because it loses its billing key. Separate retention and retention-period cleanup of ownerless payment attempts and evidence will be added together with the code that uses them (#106)

### 16.4 Payment States

| State | Meaning | Entitlement | Next |
|---|---|---|---|
| `pending` | The checkout window was opened. Before approval | None | `paid`, `waiting_deposit`, `failed`, `unknown`, `expired`, `conflicted` |
| `unknown` | Approval was called but the result is unknown (timeout, connection dropped) | None | Reconciliation asks again and decides |
| `waiting_deposit` | A virtual account was issued, before deposit | None | `paid`, `expired`, `canceled` |
| `paid` | Payment complete. A ledger row exists | Yes | `partial_canceled`, `canceled`, `disputed` |
| `partial_canceled` | Only part of the amount was canceled | Yes (16.7) | `partial_canceled`, `canceled`, `disputed` |
| `canceled` | Full cancel or refund | Revoked | None |
| `disputed` | Under dispute (chargeback) | Suspended (16.8) | `paid` (won), `canceled` (lost) |
| `failed` | Approval was declined | None | None |
| `expired` | Waiting, the deposit deadline, or unknown did not finish within the time limit | None | None (if `paid` is confirmed late, see 16.9) |
| `conflicted` | The provider's amount or currency differs from what the server decided | None | The operator looks at it. It is not approved automatically |

- There is no transition from `unknown` to `pending`. The approval simply has not been reflected yet, so reconciliation calls approval again with the same idempotency key
- If the amount, currency, order number, or payment key in the provider's response differs from the row, nothing is granted and the row is set to `conflicted` (if the payment was already granted, the state stays and only an alert is raised)
- A payment that was not granted (cap exceeded, account deleted during payment) is left in the ledger without an owner or as `over_cap`, and fully canceled with the provider (idempotency key `cancel:<payment_id>:auto`). It follows the daily refund cap (`IAP_REFUND_DAILY_CAP`), and on failure reconciliation retries with growing intervals up to 20 times
- Transitions are made by a single function (`transition`, Go: `iapPayApply`). The return path from the app, the webhook, and the reconciliation job all call the same function, and inside the user row lock (section 7) it changes "to Y only if the current state is X". The result is the same even if events arrive out of order
- The write that changes the state to `paid` inserts the ledger row (`INSERT … ON CONFLICT (route, transaction_id) DO NOTHING`, 5.5). Events go out from the ledger row (the trigger in section 14)
- Toss state mapping: `READY` and `IN_PROGRESS` → `pending`, `WAITING_FOR_DEPOSIT` → `waiting_deposit`, `DONE` → `paid`, `PARTIAL_CANCELED` → `partial_canceled`, `CANCELED` → `canceled`, `ABORTED` → `failed`, `EXPIRED` → `expired`

### 16.5 One-Time Payment Flow

1. `POST /iap/web/checkout` `{route, productId, target?, currency?, method?}` (login required)
   - The server decides the amount from the web price table (`iap_web_prices`, `(route, product_id, currency)` → amount) and inserts a `pending` row into `iap_payments`. The quantity is the product's `units`. If the price has several currencies, `currency` is required
   - Response `{orderId, amount, currency, orderName, expiresAt, checkout?}`. The default `orderName` is the product ID (the app may change the name shown in the checkout window. It is not compared at approval)
   - If the provider is an `iap.Preparer` (Stripe Checkout Session, PayPal order, PortOne, INICIS checkout window signature, and so on), `Prepare` is called after the row is inserted and committed. The `checkout` in the response is `{providerKey?, url?, params?, expiresAt?}`. If a session key is received, it is written to the row's `provider_key`. The provider's session deadline is aligned with our deadline (`expiresAt`). If `Prepare` fails, that row is closed as `expired` (there is no payment key, so no path for money to move). If the result is unknown, `502 iap_provider_unavailable`
   - `method` is the payment method to open directly in the checkout window (`card`, `transfer`, `virtual_account`, `easy_pay`, `mobile`). If empty, the user chooses on the provider's screen. If that provider cannot open the method, 400. Card numbers are not received by the server (16.17)
   - If there is a pre-approval payment (`pending`) for the same product and target, that row is closed as `expired` and a new one is opened. Without a payment key, there is no path for money to move. If `Prepare` created a session key, a payment could still complete in the old checkout window, so reconciliation asks once more 5 minutes after the original deadline (if it has completed, it is granted as a late payment, 16.9). If approval has been called (`unknown`), `409 iap_payment_in_progress`
   - Errors: if the product does not exist or there is no web price, `422 iap_unknown_product`; if the cap is full, `409 iap_cap_full`; if sales are paused, `409 iap_sales_paused`; and the submission rate limit (2.4). Subscription products are opened through recurring payments (16.6). The check for an entitlement already held (`409 iap_already_entitled`) belongs to recurring payments
2. The app opens the checkout window. When payment completes, the provider sends the user to the app's return address (Toss: `paymentKey`, `orderId`, `amount`). The return address is set in the provider settings. It does not send to an address the app supplies
3. `POST /iap/web/confirm` `{route, orderId, providerKey?, amount?, params?}` (login required)
   - If the owner of the order number is not this user, `404`
   - `providerKey`: the payment key the checkout window gave. It may be empty if `Prepare` created one. It is also empty for PGs where the key exists only after approval (INICIS `tid`, KCP `tno`)
   - `amount`: the value the provider returned, as is (an integer in won; for decimal currencies `"10.50"` is also allowed). If sent, it is first compared with the stored amount, and if different, approval is not called and the row becomes `conflicted` with `409 iap_amount_mismatch`. Even if not sent, the amount the provider gives after approval is compared again (16.4, mismatch)
   - `params`: other values the checkout window returned (INICIS `authToken` and `authUrl`, KCP `enc_data` and `enc_info`, PortOne `paymentToken`, and so on). Up to 16 entries, values up to 4096 characters. They are not stored. The adapter takes out only the keys it uses, and checks that address values are on that PG's domain (SSRF)
   - Before calling, the row is changed to `unknown` and the payment key is written (so that if the server dies mid-call, reconciliation closes it). If the payment key was used for another order, 400
   - Approval is called. The idempotency key is `confirm:<order_id>` (16.13). On decline, the provider is asked once more to confirm (the case where the earlier call was approved but only this answer is a decline)
   - Result: if `paid`, the entitlement is granted and the response has the same shape as `/iap/purchases` (`status: granted`). If `waiting_deposit`, `202 {status: "waiting_deposit", depositDue}`. On timeout, the row stays `unknown` and `202 {status: "pending"}` (the app reads `/iap/me` again). On decline, `failed` and `402 iap_payment_failed`
   - Calling confirm again on an order that is already `paid` does not call approval and returns the same response (`status: already`)
4. The webhook and the reconciliation job can also see the same payment. Whichever arrives first, it is granted only once (16.4 transitions, 5.5 unique key)
   - For PGs where the payer only authorizes in the checkout window and the money leaves on our approval (PayPal: capture after approval), the lookup result carries `NeedsConfirm`. Even if the app could not come back, the webhook and reconciliation call approval when they see it
   - For PGs where payment completes inside the checkout window (Stripe Checkout, PortOne auto approval), `Confirm` only looks up. If the payment is not yet done, the row stays `unknown` and reconciliation keeps watching

### 16.6 Recurring Payments (Billing Key, `state_owner = library`)

- How to turn it on: `Kit.BillingKeys` and `Kit.BillingKeyID` (`BillingKeysFromEnv`, `IAP_BILLING_KEYS`) and a provider that implements `iap.Biller` (currently Toss Payments). If either is missing, the paths below return `404 iap_billing_off`
- Registration: `POST /iap/web/billing/start` `{route, productId, planId?}` → `{customerRef, params, productId, planId, period, amount, currency}`. The app opens the provider's card registration window with `params` (Toss `requestBillingAuth`)
  - With the returned values, `POST /iap/web/billing/confirm` `{route, productId, planId?, customerRef, params, termsVersion}` → the server obtains and stores the billing key and immediately charges the first cycle. The response is the same as the one-time payment confirm (200 `granted`, 202 `pending`, 402 `iap_payment_failed`)
  - To subscribe again with an already registered card, give `billingKeyId` instead of `customerRef` and `params`
  - Billing keys are kept in `iap_billing_keys` (user, provider, customer reference, encrypted billing key, key ID, last 4 digits of the card and issuer for display, created and deleted times). They are encrypted with AES-256-GCM, with the route and customer reference in the additional authenticated data (AAD) (ciphertext moved to another row cannot be decrypted). The key ID is stored alongside so that rows locked with the old key can still be read while the key is rotated. The billing key is not put in logs or responses
  - Terms agreement is received as `termsVersion` and recorded in the evidence records (`iap_consents`, kind `terms`). If missing, 400
- The customer reference (Toss `customerKey`) is an HMAC (route + user) made with the current encryption key. The user number is not used as is. If the `customerRef` in `confirm` differs from this value, `400 iap_billing_customer` (a card registered under someone else's customer reference is not attached)
- If the same entitlement is already valid (through any route, including in-app payment), `409 iap_already_entitled`. It is checked once more inside the user lock
- Subscription row: in `iap_subscriptions`, `route=<provider>` and `original_id=ws_<random>`. The renewal schedule is `iap_web_subscriptions` (period, cycle number, next charge time, decline count). Each cycle produces one `iap_payments` row (order number `b_…`, `subscription_id`, `attempt`) and one ledger row. A cycle payment goes through the same transition function as a one-time payment
- If the first cycle is declined, the subscription is not opened (`auto_renew=false`, not charged again). The card remains
- Renewal: a periodic job charges subscriptions with `auto_renew` whose `next_charge_at` (expiry minus 1 day) has passed. If a cycle payment is in progress, it is not charged. Idempotency key `renew:<original_id>:<cycle>:<attempt>`
  - Success: a ledger row, `expires_at` extended by one period (from the payment time if already past), the grace and retry markers cleared, the payment-complete notice (T3), and the event `renew` (trigger)
  - Decline: the next round counts it. During the grace period (`grace_until` = expiry + 3 days) the entitlement is kept and the payment-failure notice (T7) is used once. Two more attempts are made at one-day intervals (three in all). When grace ends, `inactive`, the expiry notice (T8), and the event `expire`
  - Declines such as a suspended, lost, or stolen card (`PaymentError.Permanent`, the payment record's `provider_state` is `permanent:<code>`) are not charged again. If the user cancels the cancellation (`resume`), charging resumes
  - Unknown result: the cycle payment is left `unknown` and reconciliation (16.9) asks again by `orderId`. Automatic payments get no webhook (Toss). If it cannot be closed within 24 hours, it is set to `expired` and only an alert is raised. That cycle is not charged again (it may actually have been paid, so a person looks at it)
- Cancellation: `POST /iap/web/billing/cancel` `{originalId}` → `auto_renew=false`, no next charge. The entitlement lasts until the expiry date. The evidence record (kind `cancel`) and the cancellation-received notice (T10). The cancellation path is not hidden ([`LEGAL.md`](LEGAL.md) (Korean))
  - Undo cancellation: `POST /iap/web/billing/resume` `{originalId}`. Only `paid` before expiry (`409 iap_subscription_ended`)
- Cards: `GET /iap/web/billing` → `{cards: [{id, route, cardLast4, cardIssuer, createdAt, inUse}], subscriptions: [...]}`. `DELETE /iap/web/billing/cards/{id}` returns `409 iap_billing_in_use` if a subscription that is auto-renewing uses it. The provider-side billing key is deleted first (502 on failure), then the ciphertext is cleared and `deleted_at` is set
- Account deletion: `iap_billing_keys` is deleted along with the account (019). The provider-side billing key remains, but the kit no longer has the key, so it cannot charge
- Refunds: if the current cycle's payment is fully canceled, the subscription is also `revoked` and auto renewal is turned off (16.7). A refund of a past cycle does not change the subscription
- Renewal notice: the same T4 as store subscriptions is used (annual subscriptions, `IAP_RENEWAL_NOTICE_DAYS`; monthly subscriptions are not sent one, L9), and for web subscriptions it is also recorded in the evidence records (kind `recurring_notice`, `channel=server`). Notices that the law specifies separately, such as free trial to paid conversion and price increases, are recorded by the app through `POST /iap/web/consents` (16.15)

### 16.6.1 Subscriptions the Provider Renews (Stripe Billing, `state_owner = provider`)

- How to turn it on: it is enough for the provider to implement `iap.SubscriptionProvider` (`GetSubscription`, `SetAutoRenew`) and `iap.Preparer`. Currently that is Stripe. The product is `kind='subscription'` in `iap_products`, the period is `iap_plans.period` (`month`, `year`), and the amount is in `iap_web_prices` (the same table as billing key recurring payments)
- Start: `POST /iap/web/checkout` `{route, productId, planId?}`. The same path as a one-time payment. The target (`target`) is not used. If the same entitlement is already valid, `409 iap_already_entitled` (checked once more inside the user lock)
  - Stripe: Checkout Session `mode=subscription`, `price_data.recurring.interval`, and the order number in the subscription metadata. When the checkout window finishes, the session's `subscription` and `invoice` give the subscription and the first invoice
  - The chosen plan has no column in the payment row, so it is carried in the provider session metadata (`plan_id`) and read back through the payment lookup (`Payment.PlanID`)
  - When the first payment completes (whichever of confirmation, webhook, or reconciliation comes first), in the same transaction the kit writes the ledger row (`transaction_id` = the first invoice ID), the subscription row (`original_id` = the provider subscription ID, expiry estimated from that plan's period), and the payment row's `subscription_id`. Provider values are re-read and reconciled by notifications and the periodic job (the provider is not called inside the transaction)
  - Cases that are not granted and are left as errors (reconciliation retries and the operator looks at them): a subscription product where the provider did not give a subscription ID (so it does not become an entitlement without a period), no first invoice ID, or several plans and it is unknown which one
  - If the account was deleted during payment, an ownerless subscription row is created (auto renewal on). It is canceled by the account deletion rule below
  - If two checkout windows are opened and both pay, both are inserted and an alert is raised. The operator cancels and refunds one on the provider's screen
- No renewal schedule (`iap_web_subscriptions`) is kept. The kit does not charge
- Applying state: provider notifications (Stripe `invoice.*`, `customer.subscription.*`) take out only the subscription ID and insert it into the notification table (`target_kind=subscription`), and the subscription is re-read at processing time. Even if a notification is missed, the periodic job re-reads from 1 hour before expiry (the same subscription once every 30 minutes, until 30 days after grace ends)
  - In use (Stripe `active`, `trialing`): `paid`, expiry = the provider's period end. One ledger row for each recently paid invoice (once only, by invoice ID), and the payment-complete notice
  - Retrying (Stripe `past_due`): expiry unchanged, `grace_until` = expiry + 3 days, `billing_retry`. The payment-failure notice
  - Ended (Stripe `canceled`, `unpaid`, `incomplete_expired`) or paused: `inactive`, and the remaining period is cut off at the current time
  - A subscription revoked (`revoked`) by a refund is not revived
  - API versions: for the period end, it reads both the subscription (old shape) and the subscription item (`items.data[].current_period_end`, 2025-03-31 basil); for the invoice's subscription, it reads both `subscription` (old shape) and `parent.subscription_details.subscription` (basil). For a scheduled cancellation, it looks at both `cancel_at_period_end` and `cancel_at`
- Cancel and undo cancel: the same `POST /iap/web/billing/cancel` and `resume` `{originalId}` as billing keys. It sets or clears cancellation at period end with the provider (Stripe `cancel_at_period_end`) and reconciles with the returned subscription. If the provider cannot be called, `502 iap_provider_unavailable`. The cancellation evidence record (kind `cancel`) and the cancellation-received notice are the same as for billing keys
  - A subscription that has ended in the kit (not `paid`, or expiry or grace has passed) does not call the provider and returns `409 iap_subscription_ended` (so the renewal of a revoked subscription is not turned back on). Even if the provider definitively declines (Stripe: an ended subscription cannot be modified), the subscription is re-read and 409 is returned
- List: it also appears in `subscriptions` of `GET /iap/web/billing`. `renewedBy` is `provider` (`kit` is for billing keys). The card is changed on the provider's screen (Stripe Customer Portal)
- Account deletion: when the subscription row's owner becomes empty (`ON DELETE SET NULL`), the periodic job sets cancellation with the provider and turns off `auto_renew`. On failure, it raises an alert and retries in the next round (15.2)
- What is not done: reflecting refunds and disputes of subscription payments (including the first payment), free trials, changing plans, quantities
  - A Stripe subscription checkout window has no PaymentIntent, so the kit's cancel (16.7) is rejected. The operator refunds on the Stripe screen and cancels the subscription immediately. When the cancellation is applied, the entitlement ends. The ledger row remains `paid` (it shows as a difference in the accounting ledger and settlement reconciliation)

### 16.7 Cancel and Partial Cancel

- Operator: `POST /admin/iap/web/payments/{id}/cancel` `{amount?, reason}`. `amount` is an integer in the smallest unit; if absent, the full remaining amount. The reason is required, up to 200 characters
  - Idempotency key `cancel:<payment_id>:<amount canceled so far>:<this amount>`. Pressing the same button twice (even without knowing the result of the earlier request) uses the same key, so only one goes out. A new partial cancel after the earlier cancel has been applied has a new key
  - Only `paid` and `partial_canceled` can be canceled (`409 iap_not_cancelable`). If more than the remaining amount, `400 iap_cancel_over_balance`. If the provider declines, `422 iap_cancel_rejected`; if the result is unknown, `502 iap_provider_unavailable` (pressing again is fine)
  - In the cancel record (`iap_payment_cancels`), `requested_by` is `admin` or `admin:<name>`, and `reason` is the reason the operator wrote
  - List `GET /admin/iap/web/payments` (`?user&state&route&order&before`, 100 rows, newest first, `next`), single item `GET /admin/iap/web/payments/{id}` (including the cancel records)
- Cancellations made on the provider side (provider admin screen, virtual account refund) are re-queried and applied by the webhook and reconciliation
- Entitlements
  - Full cancel (`canceled_amount = amount`): the ledger row becomes `state='revoked'` (5.5). Event `refund`. If it is a subscription cycle, the subscription is also revoked, the same as a store refund (section 9)
  - Partial cancel: only the amount decreases. The entitlement and quantity stay (the same rule as a Google partial refund). To take back the quantity, the operator cancels the full remaining amount and sells again
- A payment under dispute is not canceled (`409 iap_disputed`)

### 16.8 Disputes (Chargebacks)

- State: `disputed`. Dispute record `iap_payment_disputes` (payment, provider dispute ID unique, state `open`, `won`, `lost`, `withdrawn`, amount, response deadline, opened and closed times). A payment can have several disputes. An early fraud warning does not change the state and only records and raises an alert
- Entitlement: when opened, suspended (ledger row `state='disputed'`, excluded from the entitlement calculation. Currently the CHECK on the ledger `state` allows only `paid` and `revoked`. `disputed` will be added together with the event trigger (015) and the accounting ledger (009) when disputes are implemented (it is not in 019). It can be kept with `Rules.KeepDuringDispute`) → if lost, `revoked` → if won or withdrawn, back to `paid`. Because there are cases of winning late, the transition from `revoked` to `paid` is not closed
- Events: opened `dispute`, won or withdrawn `dispute_won`, lost `refund`
- Evidence submission is done on the provider's screen. The kit only raises an alert for the response deadline

### 16.9 Reconciliation and Closing Calls with Unknown Results

- The periodic job (the same lock as the periodic reconciliation in section 9) asks the provider again about `pending`, `unknown`, and `waiting_deposit` payments whose `check_after` has passed, 100 at a time in `id` order. For `unknown`, instead of a lookup it calls approval again with the same idempotency key (if it was processed, the same answer; if not, it is processed now). The checkout window values (`params`) were not stored, so the call is made without them. An `unknown` that also has no payment key (a PG where the key exists only after approval) is looked up by order number if the provider is an `iap.OrderLookup`; otherwise it is closed after 24 hours with an alert. A `pending` without a payment key (approval was never called) does not call the provider and is closed as `expired` when its deadline passes. Intervals: for unknown results, starting at 1 minute up to a maximum of 1 hour; for deposit waiting, 1 hour (if the deposit deadline is earlier, 5 minutes after the deadline). An unknown result that is not closed within 24 hours raises an alert and is set to `expired`. The adapter decides the `check_after` interval for each method (card approval unknown: 1 minute, virtual account: 1 hour, and so on)
- The 16.4 transition is made from the answer. If it is still undecided when `expires_at` passes, `expired` (deposit deadline, abandoned checkout window)
- If a payment is `expired` or `failed` and the provider later reports `DONE`, it is granted (if the money was received, the entitlement is given). An operations alert is raised as well
- An abandoned session (an `expired` with a session key, 16.5) is looked up once when `check_after` arrives. If the payment has completed, it is granted as a late payment as above; otherwise `check_after` is cleared and it is not asked again
- Settlement reconciliation (#108, both the `ledger` and `web_payments` modules must be present): receives one month of records from the provider's settlement API (`iap.Settler`) and matches them with the ledger. The received records are not retained. The result is left in the same `iap_recon_items` as store reconciliation with `kind = "pg:<route>"`, and the processing mark takes the same path (`POST /admin/iap/recon/items/{id}/resolve`)
  - `POST /admin/iap/recon/pg/{route}/sync {period: "YYYY-MM", timezone?}` (default `Asia/Seoul`), `GET /admin/iap/recon/pg/{route}?period&status[&limit&before]`
  - One row per order number. On the report side, the payment total, cancel total, fee, and settlement amount in that month's settlement records; on the ledger side, the payment amount if approved in that month and the sum of the cancel records made in that month
  - States: `matched`, `mismatch` (`amount`, `refund`, `currency`, `dispute`, `period` = the amount matches but the approval time is across the month boundary), `only_store` (a row whose order number could not be found uses the `?<provider number>` key), `only_ledger`, `pending` (only in the ledger and less than 3 days old. Settlement records appear from the next day)
  - For orders with a payment row, it writes `fee_amount`, `settled_amount`, `settled_currency`, and `settled_at` (if the payout date is known). Other ledger and accounting values are not fixed. If the amounts differ, first suspect a unit mix-up
  - It works only where a per-transaction settlement API exists: Toss (`/v1/settlements`, settlement sales date), Stripe (`/v1/balance_transactions`, transaction time), PayPal (`/v1/reporting/transactions`, called in 31-day slices). PortOne V2 has no per-transaction fee API (console Excel) and NICEPAY Start's settlement API documentation is "under development", so `422 recon_pg_unsupported`
  - Not confirmed against real responses: the sign of the amount on Toss cancel rows (taken as an absolute value), whether `custom_field` arrives on PayPal refund rows (if not, it is inherited from the original transaction in the same response), and `metadata` on Stripe payment rows (if absent, the Checkout Session is found through the PaymentIntent). The Toss settlement API reportedly takes up to 60 seconds per call, so the timeout of `TossConfig.Client` must be set longer than that

### 16.10 Linking App Users and Purchases Through Both Routes

- A payment attempt is tied to the user who was logged in at the start. Approval and the webhook find that user by the order number. The user does not change inside the checkout window
- Entitlements are the union across routes: a store subscription, a web subscription, a one-time product, or an operator grant, any of which being valid means the entitlement exists (3.1 `entitlements`)
- When the checkout window is opened, if the same entitlement is already valid (through any route), it is blocked with `409 iap_already_entitled`. Even so, if subscriptions on two routes overlap (simultaneously on different devices), an operator alert (`duplicate web subscription paid`) is raised when the later one is renewed by the provider (16.6.1), and the operator cancels or refunds one side. It is not canceled automatically
- A web subscription does not appear in the Apple or Google subscription management screens. For cancellation, the app guides the user to `/iap/web/billing/cancel` or the provider's customer screen (Stripe Customer Portal)
- If the expiry time has passed but there is no renewal result yet, it is not revoked immediately; it is re-queried and confirmed (the case where the provider's renewal confirmation arrives late)

### 16.11 Amounts and Currencies

- Internally: a pair of an integer and a currency code (ISO 4217, uppercase). No floating point is used. Values in different currencies are never added
- Conversion to the provider's unit happens only at one point, the adapter's exit: Toss integer won, Stripe smallest unit (with exceptions such as ISK), Google reporting micros
- The ledger `price_milli` is filled as `amount × 1000 / 10^exponent` (the same meaning as the existing column). Micros (one millionth) are finer than milli, so loss can occur; therefore the amount for reporting is rebuilt from the integer in the original unit
- The conformance tests include round-trip cases for KRW, JPY, USD, ISK, and a three-decimal currency (KWD)
- Tax amounts are written as the provider's value and are not recalculated

### 16.12 Tax, Location, and Exchange Rate Columns (for Stage 5, created in #105)

- The seller `merchant_of_record` (`self`, `store`, MoR name) and the tax collector `tax_collected_by` (`self`, `store`, `mor`, `none`)
- `gross_amount`, `net_amount`, `tax_amount`, `tax_rate_bp`, `tax_type`, `tax_jurisdiction`, `price_includes_tax`
- The customer country `customer_country` and an array of evidence (`billing_address`, `ip`, `card_country`, value, source, time); if the evidence disagrees, `evidence_conflict`
- The amount and currency the customer saw (presentment), and the settlement amount, currency, exchange rate, exchange rate source, and time (settlement). The kit does not convert; it writes the values the provider gives
- Allowed-country hook: `Rules.WebCountryAllowed(ctx, evidence) bool`. If absent, all countries are accepted. The kit does not judge

### 16.13 Idempotency Keys

- The idempotency key of a provider call is built from stable values: `confirm:<order_id>`, `renew:<original_id>:<cycle>:<attempt>`, `cancel:<payment_id>:<amount canceled so far>:<this amount>`. No time, user number, or email is included
- Key lifetimes differ by provider (Toss 15 days, Stripe 24 hours). Jobs that retry a call finish within the shorter one (24 hours). After that, confirm by lookup and then call anew
- Toss `409 IDEMPOTENT_REQUEST_PROCESSING` is treated as "try again later with the same key" (unknown result, `unknown`)
- For app requests on the web payment paths (`/iap/web/*`), the order number provides idempotency (confirming the same order again grants only once)

### 16.14 Receiving Webhooks

- Path: `POST /iap/notifications/{route}` (the same place as 3.7). The raw bytes are preserved before parsing the body (the signature covers the raw bytes)
- Order
  1. Verify the signature. Keys are a list (two while rotating), up to a 5-minute time difference, constant-time comparison
  2. Insert into `iap_notifications` (5.7) with `(route, notification_id)` unique. If the provider has no event ID (Toss `PAYMENT_STATUS_CHANGED`; the `transmission-id` that changes with every delivery is not used), use a hash of `(payment key, state, provider time)`
  3. Respond 2xx immediately (limit of 10 seconds for Toss, 30 seconds for PortOne)
  4. Process: find the payment by order number, user lock → provider lookup → 16.4 transition → ledger and event in the same transaction
- Unknown event types and fields are ignored (providers add them without notice)
- The virtual account deposit notification (Toss `DEPOSIT_CALLBACK`) is not a payment object. On receipt, the payment key is found by order number and looked up with the provider, and the `secret` in the body is compared in constant time with the `secret` of the looked-up payment before inserting (if wrong, 401). The `secret` is not stored (it is also removed from `raw`)
- The raw webhook body is not stored. It can contain the deposit `secret`, a virtual account number, and buyer contact details. Only which payment it is about is recorded, and the state is decided by lookup
- If the environment (test or live) of the looked-up payment differs from the order, nothing is granted and the payment becomes `conflicted`. PortOne reads both channels with one API Secret, so `channel.type` is checked
- If the payment key sent by the app does not exist at the provider or belongs to another order, `provider_key` of that order is cleared. Otherwise the real order of that key could not be confirmed
- If no signature key is given (Toss `IAP_TOSS_WEBHOOK_KEYS`), the signature is not checked. The body is not trusted and the state is decided by lookup, so a forged body cannot cause a grant. If the signature is wrong, 401 (the provider resends); a body that cannot be decoded is accepted with 200 and discarded

### 16.15 Payment Evidence

- `iap_consents`: user, kind (`terms`, `recurring_notice`, `cancel`, `withdrawal`), wording version, channel (app, web), time, and payment or subscription reference. Rows are not deleted (they follow the retention period in 5.9)
- The kit only records. Which wording is shown when, the withdrawal period, and the refund amount calculation are decided by the app and [`LEGAL.md`](LEGAL.md) (Korean)
- `POST /iap/web/consents` `{kind, version, ref?, channel?}` (channel `app` or `web`, default `app`) → `201 {id}`, left by the app. Terms agreement (`termsVersion` of `/iap/web/billing/confirm`), cancellation (`/iap/web/billing/cancel`), and the advance notice of recurring payment (16.6) are recorded by the kit itself

### 16.16 Additions to Events (Section 14)

- The existing `reason` values are used as is: grant `purchase`, renewal `renew`, revocation `refund`, expiry `expire`
- Added `reason` values: `dispute` (suspended by a dispute), `dispute_won` (restored after a dispute). The receiving side treats an unknown `reason` as "read again" (section 14), so this is not a breaking change
- Waiting, unknown results, and deposit waiting do not change entitlements, so no event is emitted

### 16.17 What Is Not Done

- Any path, column, or log that receives a card number or CVC. The documentation states that using a widget (iframe) embedded in the checkout window makes the script management of that page the app's responsibility (the PCI SAQ A determination is a matter for the card brands and assessors)
- Weighted distribution across several providers, automatic failover, split settlement, multiple merchants
- Collecting a refund account for virtual accounts, handling short or excess deposits (state and deadline only)
- Deciding the checkout screen per region, tax calculation, exchange rate conversion (the tax and exchange rate for Apple and Google external transaction reports are also supplied by the app, 16.20 and 16.21)

### 16.19 Differences by Provider

| Provider (`route`) | Payment key | Checkout preparation (`Prepare`) | Approval (`Confirm`) | Idempotency | Webhook verification | Currency |
|---|---|---|---|---|---|---|
| Toss `toss` | `paymentKey` (given by the checkout window) | Not called. Only the method, through the SDK `method` | `POST /v1/payments/confirm` | `Idempotency-Key` | HMAC (optional), deposit notification compares `secret` | KRW |
| PortOne V2 `portone` | Payment ID = order number | Not called. SDK values (`storeId`, `channelKey`, `paymentId`, `payMethod`) | Lookup. For a manual approval channel, `/confirm` with `params.paymentToken` | None. The same payment ID succeeds only once; cancel uses `currentCancellableAmount` | Standard Webhooks (optional) | Integer in the smallest unit |
| Stripe `stripe` | Checkout Session ID (`cs_…`) | Create a session, redirect to `url` | Lookup (`payment_status=paid`) | `Idempotency-Key` | `Stripe-Signature` (optional) | Integer in the smallest unit (for three-decimal currencies the last digit is 0) |
| PayPal `paypal` | PayPal order ID | Create an order, redirect to the approval `url` | Capture only approved orders (`NeedsConfirm`) | `PayPal-Request-Id` | Verification API (optional; on failure, 401 so it is received again) | Decimal string. No KRW |
| NICEPAY `nicepay` | `tid` (created after authentication) | Not called. SDK values (`clientId`, `orderId`, `amount`, `method`, `returnUrl`) | After verifying the authentication signature, `POST /v1/payments/{tid}`. Calling again only looks up. An unknown result without a key is looked up by order number (today and yesterday, KST) | None. Cancel uses an `orderId` unique per request | Body `signature` (required), reply `OK` | KRW |
| KG INICIS `inicis` | `tid` (created only after approval; `providerKey` is empty in the confirm request) | Not called. Signed checkout window values (`mid`, `oid`, `price`, `timestamp`, `signature`, `verification`, `mKey`, and so on) and the script address `stdjsUrl` | Approve at `authUrl` using the authentication result (`resultCode`, `authToken`, `authUrl`, `netCancelUrl`, `idc_name`). Only `{fc,ks,stg}stdpay.inicis.com` (https, the same center as `idc_name`) with the exact paths `/api/payAuth` and `/api/netCancel` and no query is accepted. An unknown result or an amount mismatch is net-cancelled (`netCancelUrl`); an approval that belongs to another order is rejected with an alert, not net-cancelled; an unknown result without a key is looked up through INIAPI (`oid`) | None. Cancel first looks up the remaining amount and, if the result is unknown, looks up again to see whether it dropped | Virtual account deposit notices carry no signature (the body is not trusted and the payment is looked up; check the sender IP at the edge). Reply `OK` | KRW |
| NHN KCP `kcp` | `tno` (first appears in the approval response; empty in the confirm request) | Not called. PC checkout values (`site_cd`, `ordr_idxx`, `good_mny`, `good_name`, `pay_method`, `Ret_URL`). With `IAP_KCP_MOBILE`, it calls the trade registration (`/trade/register.do`) and also returns `approval_key` and `PayUrl` | `POST /gw/enc/v1/payment` with `params` `enc_data`, `enc_info`, `tran_cd`, `pay_type` (service certificate `kcp_cert_info`; KCP matches amount, method and order against `ordr_mony`, `pay_type`, `ordr_no`). There is no transaction inquiry API, so an unknown result cannot be closed (`Get` is always unknown; an unknown without a key is closed after 24 hours with an alert) | None. A partial cancel also sends the remaining amount (`rem_mny`) so KCP rejects a mismatched retry | No notices for card, transfer and mobile. Virtual account and escrow notices carry no signature and are not accepted; reply `result=0000` | KRW |

- KCP cancels with `POST /gw/mod/v1/cancel`, putting a SHA256withRSA (PKCS#1 v1.5) signature of `site_cd^tno^mod_type` with the merchant private key, Base64-encoded, in `kcp_sign_data` (`STSC` full, `STPC` partial). KCP has no payment inquiry, so the adapter cannot learn the remaining amount or the cancel total. The kit therefore fills `CancelRequest.Payment` (order number, approved amount, cancels already applied), and the adapter returns that payment with this cancel added. Providers with an inquiry do not use it
- KCP results: `res_cd` `0000` is success and anything else is a definitive rejection. A timeout, 5xx, an unreadable reply, or a 4xx without `res_cd` (including a certificate setup mistake) is an unknown result. If the approved amount differs from the order (KCP normally rejects this through `ordr_mony`), the approved payment is canceled in full at once and closed as a rejection
- KCP setup: the service certificate (`IAP_KCP_CERT`) goes on every server call, and the private key (`IAP_KCP_PRIVATE_KEY`) is used only to sign cancels. If the certificate or key is wrong, only that provider stays off and an `iap alert:` log line is written
- If a webhook points to a number that is not our payment key (the PaymentIntent of a Stripe refund or dispute, a PayPal capture), the provider is asked with that number to find the order
- Key errors (401, 403) are treated as unknown results. They are our own configuration mistakes and give the same answer until fixed, and closing them as failures would miss money that was actually paid

### 16.18 Decisions (2026-12-18)

- The web price table is kept in a kit table (`iap_web_prices`). It is changed on the operator screen, and the Go and Java versions read the same values
- Billing keys are encrypted with a key the app provides (16.6)
- The default Toss checkout is the redirect checkout window. The app may choose the payment widget (the method of embedding UI in the page), but the script management of that page is the app's responsibility (16.17)
- The Go version is built first, and the Java version follows after it passes the conformance tests. Meanwhile the table in section 11 says "none". Migrations are shared from the start

### 16.20 Apple External Purchase Reporting (External Purchase Server API, #113)

- Target: apps that guide users to web payment from inside the app using the StoreKit external purchase API (notice sheet, opening a link, custom link) and so receive external purchase tokens (EU, Japan, Brazil, and so on). For every token, the transactions that happened with that token are reported to Apple. Tokens with no transactions are also reported
  - The South Korea external payment entitlement is used only in a Korea-only app and cannot be in the same app as Apple in-app purchase. The reporting is also a form Apple specifies, not this API. The kit does not handle it
  - Deadline: within 15 days after the month ends (EU support documentation). The kit sends right away in each periodic run
- How to turn it on: `Kit.AppleExternal` (`iap.AppleExternalFromEnv`, `IAP_APPLE_EXTERNAL_REPORTS=on`, using the Apple store key as is) and `Kit.ExternalTax`. The web module (020) is required
  - Without `ExternalTax`, no transaction rows are created (the kit does not know the tax rates and exchange rates). Only no-transaction and unknown-token reports are made
  - Java: `IAP_APPLE_EXTERNAL_REPORTS=on` or `iapkit.apple.external-reports=on`, with tax from an `IapExternalTax` bean. Alerts carry only the request ID and the error code (the Go version also carries the token ID and Apple's message)
- Token: unsigned base64url JSON (`externalPurchaseId`, `bundleId`, `appAppleId`, `tokenCreationDate`; for custom links only, `tokenType` and `tokenExpirationDate`). If `externalPurchaseId` starts with `SANDBOX`, it is sandbox and is sent only to the sandbox address
  - App: `POST /iap/web/apple/tokens` `{token}` → `{externalPurchaseId, tokenType, expiresAt?}`. Only tokens of our app (bundle ID) are accepted. Sending the same token again is allowed. If it is another account's token, `409 iap_external_token_taken`. An ownerless token (known first from a notification, or the account was deleted) is attached to the sender
  - The token has no signature and there is no API to look it up with Apple. So it is bounded so that made-up tokens cannot flood rejected reports and alerts: submission rate (30 per minute), up to 20 tokens per user waiting for a report without a payment (beyond that, `429 iap_external_too_many`), and 400 if the creation time is more than an hour in the future
  - Apple notification `EXTERNAL_PURCHASE_TOKEN` (signed): the token is inserted without an owner (`source=notification`) and the notification is closed
- Payment: `externalPurchaseId` in `POST /iap/web/checkout`. It must be this user's token, match the payment environment, be unexpired, and not yet reported as no-transaction or unknown-token (otherwise 400 or 409). It is written to the payment row's `external_purchase_id`. A subscription cycle (Stripe invoice, billing key cycle) follows the token of that subscription's first payment
- Transaction rows (`iap_external_lines`, periodic job)
  - BUY: one for each ledger row that happened with the token. A one-time product is `ONE_TIME_BUY` (quantity 1), and a subscription is `SUBSCRIPTION`. The first row of a subscription is `SUBSCRIPTION_START` (paid days 0), and the following rows are `RENEWAL` (pointing to the subscription start row, with paid days from the start to the beginning of this period). The period is the ledger's service period
  - REFUND: one for each cancel record of a payment that has a BUY row. The amount and tax are split from the original row by the cancel ratio, and `netAmountTaxExclusive` is the original tax-exclusive amount minus what has been refunded so far (including this one)
  - Amount: milli-units of the reporting currency (1 = 1/1000). Tax-inclusive = ledger amount, tax = the value `ExternalTax` gives, exclusive = inclusive minus tax. If the payment currency is in Apple's reporting currency list, that currency is used (no exchange rate); if not, EUR or USD with an exchange rate. On violation, no row is created and an alert is raised
  - One row is created only once (unique per ledger row and cancel record)
  - A BUY row records the ledger row number and the subscription (route, original transaction ID) without foreign keys (022, #146). A cancellation or renewal that arrives after account deletion has moved the ledger row to the archive still finds the BUY row and the subscription start row. BUY rows whose ledger row was already moved before 022 cannot be restored
- Reports (`iap_external_reports`): the body is written first, and the attempt count is committed before sending. From the second attempt, it first looks up the same `requestIdentifier`; if received, done, and if not, it sends again. So even if it goes down right after sending, an already received report is not sent again and does not hit a duplicate 400
  - If the result is unknown (401, 429, 5xx, connection dropped), it waits (growing from 1 minute to 6 hours) and tries again
  - 400 means Apple accepted none of it. It looks up once more, and if absent, sets it to `rejected` and raises an alert
  - Operator: view with `GET /admin/iap/web/apple/reports?state=rejected`, resolve with `POST /admin/iap/web/apple/reports/{id}/requeue`. The report is closed as `requeued`, and the next periodic run bundles the rows again with a new request ID. With `{rebuild: true}`, the rows are deleted and rebuilt with the current `ExternalTax` (after fixing tax or exchange rates. 409 if a row is pointed to by another report's row). For a no-transaction or unknown-token report, the token is judged again
  - `LINE_ITEM`: rows not yet sent are bundled per token (up to 100 rows per request)
  - `NO_LINE_ITEM`: a token the app sent, with no rows and no in-progress or completed payment, whose deadline has passed (for a custom link, expiry; otherwise 7 days after creation). Apple sends an `UNREPORTED` notification 10 days later
  - `UNRECOGNIZED_TOKEN`: known only from a notification, and the app did not send it even after a day
- What is not done: restatement reports (`restatement`, `erroneouslySubmitted`), `DUPLICATE_TOKEN` (ACQUISITION and SERVICES tokens in the same active period), linking tokens on the billing key card registration path, counting payments within 7 days after a custom link is tapped, and fee calculation
- Basis (confirmed 2026-12-19): developer.apple.com's External Purchase Server API (reporting, lookup, row fields, errors), the StoreKit token documentation, and the EU and South Korea support documentation

### 16.21 Google Alternative Billing and External Offers Transaction Reporting (Play Developer API `externaltransactions`, #114)

- Target: transactions completed outside the app through Google Play's user choice billing, alternative billing only, and external offers. They are reported to Google within 24 hours after the purchase completes, and refunds are reported too. Google charges a fee on reported transactions (not on license tester transactions)
  - Program enrollment, regional fee rates, and the choice screen shown to users are matters for the Play Console and the app. The kit only reports
- How to turn it on: `Kit.GoogleExternal` (`iap.GoogleExternalFromEnv`, `IAP_GOOGLE_EXTERNAL_REPORTS=on`, using the Google store key as is. Play Console permission "Manage orders and subscriptions") and `Kit.ExternalTax` (when `Store` is `google`, `TaxCountry` is the two-letter code of the user's tax address, and for India `AdministrativeArea` as well. The reporting currency and exchange rate are not used). The web module (021) is required
  - Java: `IAP_GOOGLE_EXTERNAL_REPORTS=on` or `iapkit.google.external-reports=on`, with tax from an `IapExternalTax` bean. Alerts carry only the transaction ID, status and reason code (the Go version also carries Google's message)
- Payment: the app passes the `externalTransactionToken` received from the Play Billing Library as `googleExternalToken` of `POST /iap/web/checkout`. It is written to the payment row's `google_external_token`. It cannot be given together with an Apple token. A subscription cycle follows the token of that subscription's first payment
- Transactions (`iap_google_external_txns`, periodic job): one for each ledger row that happened with the token. The ID is a random `iapkit-t…` (no personal information, `[a-zA-Z0-9_-]`, 63 characters or fewer. If built from a DB number, development and production DBs reporting to the same package would collide). The ledger row number and subscription are written without foreign keys, so that even if a ledger row is cleaned up after account withdrawal, a later cancel or renewal can still find the transaction
  - One-time purchase: `oneTimeTransaction.externalTransactionToken`
  - Subscription: the first transaction uses `recurringTransaction.externalTransactionToken`, and renewals use `initialExternalTransactionId` (the first transaction's ID). Both use `externalSubscription.subscriptionType = RECURRING`. A renewal is sent after the first transaction has been reported
  - Amount: micros of the transaction currency. Pre-tax = ledger amount minus tax, tax = the value `ExternalTax` gives. `transactionTime` is the ledger's purchase time, and `userTaxAddress.regionCode` is `TaxCountry`
- Refunds (`iap_google_external_refunds`): one for each cancel record of a payment that has a transaction. The pre-tax amount is split from the original pre-tax amount by the cancel ratio. Refunds of the same transaction are sent in order after the earlier one has been reported
  - A partial refund is `partialRefund{refundId = random iapkit-r…, refundPreTaxAmount}`. Google requires a partial refund to be smaller than the remaining pre-tax amount, so a refund that returns the whole payment (or one whose split value is at least the remainder) is sent as `fullRefund`
- Sending: the body is written first, and the attempt count is committed before sending. If the result is unknown (401, 429, 5xx, connection dropped), it waits (growing from 1 minute to 6 hours) and tries again, and from the second attempt it looks up first
  - Transaction: look up, and if it exists, done; if not, create it. If the create returns 409 (same ID exists) or 400, it confirms once more by lookup
  - Refund: a refund cannot be looked up by ID. So it looks up the transaction and checks whether it has arrived by whether the remaining pre-tax amount is at most the value after subtracting up to this refund (for a full refund, whether it is `TRANSACTION_CANCELED`). Refunds of the same transaction are sent one at a time, so it can be counted this way
  - 400 and 403 (unsupported country, and so on. A 403 for a quota reason is an unknown result) mean Google did not accept it. It is set to `rejected` and an alert is raised. An alert is also raised if unknown results continue five times (24-hour deadline)
  - Operator: `GET /admin/iap/web/google/reports?state=rejected`, `POST /admin/iap/web/google/reports/{id}/requeue` (`{rebuild?}`. With `rebuild`, it deletes and rebuilds with the current `ExternalTax`. 409 for a transaction pointed to by a renewal transaction or a refund)
- What is not done: the app install information of external offers (`externalOfferDetails`), external content links (`externalContentLinkDetails`), migration from manual reporting (`migratedTransactionProgram`), prepaid subscriptions (`PREPAID`) and products paid in several installments (`otherRecurringProduct`), partner program codes, fee calculation, and linking tokens on the billing key card registration path
- Basis (confirmed 2026-12-19): developers.google.com's `externaltransactions` reference (create, lookup, refund, fields, ID rules), and developer.android.com's "outside-gpb-backend" (24-hour deadline, subscription cycles, refunds)

### 16.22 App SDK: Hook for the Per-Region Payment Path (#115)

- Which of in-app payment and payment outside the store to show is the app's decision. Store rules (Apple external purchase entitlement, Google alternative billing and external offers) and laws differ by country and change often, so the kit keeps no region table
- Paths: `store` (in-app payment), `web` (web payment), `appleExternal` (iOS, 16.20), `googleExternal` (Android, 16.21). For paths outside the store, it also chooses which PG (`route`) to sell through
- The app supplies a decision function (Flutter `IapPayments.instance.chooser`, RN `iap.payments.chooser`). `choose(productId)` passes the following to this function
  - `platform`: `ios`, `android`, `other`
  - `storefront`: the country of the store account (uppercase). Three letters on iOS (KOR), two letters on Android (KR), empty if unknown. Flutter uses `InAppPurchase.countryCode()`, and RN uses `getStorefront` of `react-native-iap` (only in versions that have it)
  - `webOffers`: the PG and amount for selling this product on the web (`web` of `/iap/me`)
- The kit turns an answer it cannot honor into in-app payment: a product or PG not sold on the web, `appleExternal` on a non-iOS device, `googleExternal` on a non-Android device. If there is no decision function, it is always in-app payment
- The app builds the screen. This hook must not be used to pre-decide the user's choice or to show the same notice again to a person who declined (each store's notice screen rules, the Korean E-Commerce Act dark pattern regulation). The store country can differ from where the user is, so it may be insufficient as evidence for a regional decision the law requires
