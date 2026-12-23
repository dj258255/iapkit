# iapkit (the server-side payment kit)
[한국어](server.md) · The Korean version is authoritative; this translation may lag behind it.

A server package that handles in-app purchases (Apple App Store, Google Play). It was split out of 책장한켠 and is attached to other apps in the same way.

- The spec for building the server in another language (paths, tables, locks, grant decisions): [`spec.en.md`](spec.en.md). The rules the app-side packages follow: [`client-spec.md`](client-spec.md) (Korean)
- App-side counterparts: [`flutter/`](../flutter/README.md) (Flutter, Korean), [`react-native/`](../react-native/README.md) (React Native, Korean)
- Legal and notice checklist: [`LEGAL.md`](LEGAL.md) (Korean)
- Decision records (decisions made in 책장한켠): [`0001-iap-server-go.md`](https://github.com/covebook/covebook/blob/main/docs/adr/0001-iap-server-go.md) (Korean) (server and library), [`0002-iap-design.md`](https://github.com/covebook/covebook/blob/main/docs/adr/0002-iap-design.md) (Korean) (design, D1 to D23), [`0003-iap-compliance.md`](https://github.com/covebook/covebook/blob/main/docs/adr/0003-iap-compliance.md) (Korean) (regulatory compliance, L1 to L23)
- Operations setup (store consoles, notification URLs, keys): [`iap-store-setup.md` in 책장한켠](https://github.com/covebook/covebook/blob/main/docs/guides/iap-store-setup.md)

If your app server is not Go or Java, you can also run it as a standalone server (optional, with limitations): [`standalone.md`](standalone.md) (Korean)

## What it does

| Job | Where |
|---|---|
| Purchase verification: ask the store again using the evidence the app submitted, then grant | `purchase.go` `POST /iap/purchases` |
| Ledger: one line per transaction, never deleted. Entitlements are not stored; they are computed from the ledger | `store.go`, `migrations/001_iap.sql` |
| Target (payment intent) and cap (reservation during payment) of one-time products | `purchase.go` `POST /iap/intent` |
| Receiving store notifications (Apple App Store Server Notifications v2, Google RTDN Pub/Sub) | `notify.go` |
| Periodic reconciliation: delayed notifications, unverified transactions, refunds missed and filled in from the store list, over-cap refunds | `notify.go` `StartWorker` |
| Payment notice records (inbox): payment completed, failed, expired, refunded, upcoming renewal, over-cap | `notices.go` |
| Purchase history, seller information, operator statistics | `history.go` |
| Store API calls (signature verification, lookup, acknowledge/consume, refund) | `iap/` subpackages |
| Accounting ledger (journal entries, revenue recognition, month close) and settlement report reconciliation. The files are the Go ones; in the Java version these are the `IapBooks` and `IapRecon` classes | `journal.go`, `recognize.go`, `period.go`, `admin_journal.go`, `admin_accounts.go`, `recon.go`, `recon_parse.go`. See the section below on the accounting ledger and settlement reconciliation |

## How to attach it

### 1. Requirements

- Module: `github.com/dj258255/iapkit`; the package is in `kit/` (so are the Go files in the table above). The old top-level import path keeps working as an alias. It is an independent module with its own `go.mod` (it does not import code from the app server). A server in the same repository uses it via `replace ./iapkit`; a server in another repository uses `go get`
- Go: the version in the kit's `go.mod` (1.27). It uses the `net/http` method path patterns (`"POST /iap/purchases"`)
- PostgreSQL: CI tests against 14. It uses `hashtextextended`, so 11 or later
- A user table in the app DB. The default is `users (id BIGINT PRIMARY KEY)`. The kit tables reference this table, and the per-user lock uses `SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE` (it does not block writes to other tables that hold an FK)
  - If the name differs, pass the same option to `Migrate` and `New`: `iapkit.WithUsers(iapkit.Users{Table: "members", ID: "member_id"})`. A schema can be attached (`app.members`). Names may contain only lowercase letters, digits, and `_`
  - The setting is held separately by each Kit and each `Migrate` call (there is no process-wide setting). One process can create several Kits with different user tables. You can check at startup whether a name is wrong with `Users.Validate()`. A Kit created with a wrong name fails every user-row lock, so it grants nothing
  - An app whose ID column is `UUID` passes `Users{IDType: "UUID"}` (to both `Migrate` and `New`). The `user_id` columns of the kit tables are created as `UUID` (the migration files stay as they are, and `Migrate` changes only the column type when running them. The `java/` starter changes it by the same rule. The setting is `iapkit.users.id-type=UUID`), and the user ID the app passes is a string or a `uuid.UUID`. The default (`IDType` empty or `"BIGINT"`) is the same as before
  - **The type is fixed the first time `Migrate` runs.** Changing only `IDType` to UUID on a DB already created with BIGINT does not change the column type (the kit does not re-run migrations that were already applied). Changing the type is done by the app's own migration
  - `{{users}}` in the migration files is replaced with this table. Changing only the setting on a DB where `Migrate` has already run leaves the FK as it is
- Every table name the kit uses starts with `iap_`, and the migration history is kept separately in `iapkit_schema_history`. Names must not collide with the app's tables

### 2. Code

```go
import "github.com/dj258255/iapkit/kit" // package name is iapkit

// If the user table is not users(id BIGINT), pass the same option to Migrate and New:
//   users := iapkit.WithUsers(iapkit.Users{Table: "members", ID: "member_id"})            // different name
//   users := iapkit.WithUsers(iapkit.Users{IDType: "UUID"})                               // ID column is UUID
// After the app's migrations (including the user table). The core tables (14) are always created, and optional modules create only the ones you turn on (spec.en.md 6.1):
//   iapkit.ModuleLedger (accounting ledger and settlement reconciliation), iapkit.ModuleEvents (events, webhooks, Publisher), iapkit.ModuleWebPayments (payments outside the stores)
// Modules already installed are followed even if you do not list them
if err := iapkit.Migrate(ctx, db /*, users */, iapkit.WithModules( /* modules you use */ )); err != nil { ... }

// Tell the kit what you sell (inserts only the rows that are not in the DB. Safe to call at every startup)
if err := iapkit.Seed(ctx, db, iapkit.Catalog{
    Subscriptions: []iapkit.Subscription{{Route: "apple", ProductID: "com.example.pro.monthly", Entitlement: "pro"}},
    OneTimes:      []iapkit.OneTime{{Route: "apple", ProductID: "com.example.coins.100", Units: 100}},
    Plans:         []iapkit.Plan{{Route: "apple", ProductID: "com.example.pro.monthly", Period: "month"}},
}); err != nil { ... }

kit := iapkit.New(db, iapkit.StoresFromEnv(), myRules, iapkit.SandboxFromEnv())
kit.Auth = func(w http.ResponseWriter, r *http.Request) (int64, bool) {
    user, err := myAuth(r)              // the app's login check
    if err != nil {
        myWriteError(w, err)            // the app writes the response
        return 0, false
    }
    return user, true
}
// If user IDs are UUIDs, use AuthID instead of Auth (AuthID wins if both are set). The ID is a string or a uuid.UUID
//   kit.AuthID = func(w http.ResponseWriter, r *http.Request) (any, bool) { ... return userUUID, true }
// If the kind of ID differs from the user table (for example an int64 for a UUID table), that request gets a 500. It does not convert silently
kit.Admin = myAdminCheck                // without it, operator paths are 404
// To use payments outside the stores (PG) (on a DB with ModuleWebPayments turned on): fill in the providers. Route names must not collide with the stores
//   kit.Payments = iapkit.PaymentsFromEnv()   // IAP_TOSS_*, IAP_PORTONE_*, IAP_STRIPE_*, IAP_PAYPAL_*. Put web prices in iap_web_prices
//   kit.BillingKeys, kit.BillingKeyID, err = iapkit.BillingKeysFromEnv() // IAP_BILLING_KEYS. Only when using recurring payments (billing keys)

mux := http.NewServeMux()
kit.Routes(mux)                         // if payments are off, nothing is attached
kit.StartWorker(ctx)                    // starts a goroutine itself and reconciles every minute (do not prefix it with go, call it only once). Returns immediately if payments are off
```

Operator requests that change something (everything except `GET` and `HEAD`) are refused without asking `Kit.Admin` when they carry `Sec-Fetch-Site: cross-site`. If `Kit.Admin` checks a cookie, also set `SameSite` on it or check a CSRF token (older browsers do not send this header).

The actual wiring in 책장한켠: `server/internal/server/iap.go` (rules and auth wiring), `server/internal/server/migrate.go` (calls `iapkit.Migrate`, then `seedIAPCatalog`. The product seed is in `iap.go`)

A new app also has to insert the seed into `iap_products` and `iap_plans` itself. `Migrate` only creates the tables and does not insert the products you sell.

### 3. App rules (Rules)

The kit does not know the app's vocabulary (things like years, slots, coins). Whatever differs per app is passed in through `Rules`.

| Field | Meaning | Example for an app whose target is a year | App with no target |
|---|---|---|---|
| `TargetRequired` | Whether a one-time product must be tied to a target before it is granted | `true` | `false` |
| `ValidTarget` | Whether the target string the app sent is valid (the kit checks first that it is 64 characters or fewer) | Years 2000 to 9999, reject `"02026"` | `nil` |
| `Cap` | The maximum quantity that can be bought with money for one target. 0 means no cap | 3 (3 slots per year) | 0 |
| `Hold` | How long a reservation during payment holds the cap. 0 means 5 minutes | 5 minutes | Not used if there is no cap |
| `Keep` | How long the payment intent (which target and how much it meant to buy) is remembered. 0 means 8 days (longer than Apple's notification retransmission of about 6.5 days and Google Pub/Sub's 7-day retention) | 0 (8 days) | Not used |
| `Messages` | Error messages (message key to sentence). Missing keys use the default message chosen by `Locale` | 8 messages rewritten in the app's vocabulary | Left empty |
| `Locale` | The language of the default messages. `""` and `"ko"` are Korean (`DefaultMessages`), `"en"` is English (`DefaultMessagesEN`). Unknown values fall back to Korean. One server uses one language (it is not switched per request) | Left empty (Korean) | `"en"` |

- Target: the place a one-time product attaches to. It is a string whose meaning the app decides. An app with no target uses `''`
- Units: the amount one product adds to the target. `iap_products.units`
- Entitlement: the name a subscription grants. `iap_products.entitlement`. Only names granted by currently valid subscriptions appear in `entitlements`

The target is not carried in the store. The account link value (Apple `appAccountToken`, Google `obfuscatedAccountId`) is one per account, and which target a purchase belongs to is found through the payment intent left on the server (D1, D7, revised 2026-11-27)

1. The payment intent number (`reservation`) the app attached to the submission. Only one that belongs to this user and was left before the payment
2. Among the intents left within 72 hours before the payment (within the retention time `Keep`), those with the same quantity; if there are none, look at all of them. If they converge on one target, use the newest one; if they diverge (two devices paying for different targets at the same time), treat the target as unknown. This path is also used when the store notification arrives first. A target decided by a notification is not changed later, so the kit does not guess and waits for the app's submission
3. The `target` the app sent (purchases made outside the app, etc.)

- Why not carry it in the store: Apple recommends using the same `appAccountToken` for all purchases of one account (WWDC25 session 249), and there are reports that a new value put in with each purchase came back as the first value (Apple forum 800411). Google treats this value as an account identifier and uses it for fraud detection
- Why remember it for several days: so that the target can be found from the notification alone, even when the payment finishes late (Google cash payment pending, Apple parental approval) or the server is down and the notification arrives late (Apple resends for up to about 6.5 days, and Google Pub/Sub retains for 7 days)

Meaning of DB values (`iap_purchases.target`)

| Value | Meaning |
|---|---|
| `NULL` | The target is unknown (the transaction is only recorded, nothing is granted, refunded after 2 days) |
| `''` | A product of an app with no target |
| `'2026'` etc. | That target |

### 4. Adding products

Products live in tables, not in code (D21). The operator inserts them with SQL. No price is stored (the store decides it, D22).

```sql
-- Subscription: gives an entitlement name
INSERT INTO iap_products (route, product_id, kind, entitlement) VALUES ('apple', 'pro_monthly', 'subscription', 'pro');
-- One-time product: gives units. With consume=false it is not consumed on Google (a product that cannot be bought again)
INSERT INTO iap_products (route, product_id, kind, units) VALUES ('google', 'coins_100', 'product', 100);
-- Subscription plan period (used for the upcoming-renewal notice. Google: base plan ID, Apple: empty)
INSERT INTO iap_plans (route, product_id, plan_id, period) VALUES ('google', 'pro', 'yearly', 'year');
```

### 5. Environment variables

| Name | Meaning |
|---|---|
| `IAP_ENABLED` | Turned on when `1`. When off, there are no paths and no periodic processing (`StoresFromEnv` returns nil) |
| `IAP_APPLE_KEY_P8`, `IAP_APPLE_KEY_ID`, `IAP_APPLE_ISSUER_ID`, `IAP_APPLE_BUNDLE_ID` | App Store Server API key. All four must be present for the Apple route to exist. The .p8 content can be pasted as is, on one line without line breaks, or as base64 (Go) |
| `IAP_GOOGLE_KEY_JSON`, `IAP_GOOGLE_PACKAGE` | The Google Play Developer API service account key and the package name |
| `IAP_GOOGLE_PUSH_AUDIENCE`, `IAP_GOOGLE_PUSH_EMAIL` | Values for verifying the OIDC token of Google notifications (Pub/Sub push). If missing, the Google notification path is not opened and an alert (`configProblems`) is left |
| `IAP_SALES_PAUSED` | When `1`, only new sales are blocked. `sales` in `GET /iap/me` becomes false and payment intents are rejected with `409 iap_sales_paused`. Submission, restore, notifications, renewal, refund, and reconciliation of transactions already paid stay as they are. Subscriptions are blocked from the point the app has received `sales` |
| `IAP_ALLOW_SANDBOX` | When `1`, sandbox transactions are also granted (TestFlight, review). They are excluded from revenue totals |
| `IAP_REFUND_DAILY_CAP` | The upper limit on refunds the server requests from the stores in 24 hours. 20 if unset. With `0` it does not refund and only counts (when first turning it on, to look first at what it would refund via `overCap` and `noTarget`). Google's automatic 3-day refund is unaffected by this value |
| `IAP_SELLER_JSON` | Seller information JSON to show in the app (`name, owner, address, phone, email, bizNo, saleNo, host`). Do not write it in a public repository |
| `IAP_TOSS_SECRET_KEY` | Toss Payments secret key (`PaymentsFromEnv`). If it starts with `test_`, it is recorded as sandbox. The web module is required |
| `IAP_TOSS_WEBHOOK_KEYS` | Toss webhook signing keys (up to two, comma-separated, optional). If empty, the signature is not checked. The body is not trusted and is re-read through the lookup API, so a forged body does not cause a grant |
| `IAP_PORTONE_API_SECRET` | PortOne V2 API Secret (not the channel's PG secret). Route `portone`. Payment ID = our order ID |
| `IAP_PORTONE_STORE_ID`, `IAP_PORTONE_CHANNEL_KEY` | The store ID and channel key to pass to the checkout SDK. They are carried in the checkout response `checkout.params` |
| `IAP_PORTONE_TEST` | When `true`, the test channel (recorded as sandbox). It cannot be told apart by the secret |
| `IAP_PORTONE_WEBHOOK_SECRETS` | Webhook secrets (`whsec_…`, up to two, comma-separated, optional). Standard Webhooks signature |
| `IAP_STRIPE_SECRET_KEY` | Stripe secret key (sandbox if `sk_test_…`). Route `stripe`. A restricted key (`rk_…`) is recommended |
| `IAP_STRIPE_SUCCESS_URL`, `IAP_STRIPE_CANCEL_URL` | The URLs the checkout returns to (required). `{ORDER_ID}` is the order ID, and Stripe replaces `{CHECKOUT_SESSION_ID}` |
| `IAP_STRIPE_WEBHOOK_SECRETS` | Endpoint signing secrets (`whsec_…`, up to two, comma-separated, optional). Events to receive: `checkout.session.*`, `charge.*`, `charge.dispute.*`, and if you sell subscriptions, `invoice.paid`, `invoice.payment_failed`, `customer.subscription.updated`, `customer.subscription.deleted`. For a restricted key, add subscription read and write permissions |
| `IAP_STRIPE_API_VERSION` | The `Stripe-Version` header (optional. If empty, the account default) |
| `IAP_GOOGLE_EXTERNAL_REPORTS` | When `on`, turns on reporting of Google alternative billing and external offer transactions (`iap.GoogleExternalFromEnv` → `Kit.GoogleExternal`). It uses the `IAP_GOOGLE_*` keys as they are (the service account needs the "Manage orders and subscriptions" permission). Tax is given to `Kit.ExternalTax` in code ([spec.en.md](spec.en.md) section 16.21) |
| `IAP_APPLE_EXTERNAL_REPORTS` | When `on`, turns on Apple external purchase reporting (`iap.AppleExternalFromEnv` → `Kit.AppleExternal`). It uses the `IAP_APPLE_*` keys as they are. Tax and the reporting currency are given to `Kit.ExternalTax` in code ([spec.en.md](spec.en.md) section 16.20). Server notifications (V2) in App Store Connect must be turned on to receive `EXTERNAL_PURCHASE_TOKEN` notifications |
| `IAP_PAYPAL_CLIENT_ID`, `IAP_PAYPAL_CLIENT_SECRET` | PayPal REST app credentials. Route `paypal`. KRW is not accepted (USD, EUR, GBP, JPY) |
| `IAP_PAYPAL_SANDBOX` | When `true`, sandbox (`api-m.sandbox.paypal.com`) |
| `IAP_PAYPAL_RETURN_URL`, `IAP_PAYPAL_CANCEL_URL` | The URLs the approval screen returns to (required). `{ORDER_ID}` is the order ID |
| `IAP_PAYPAL_WEBHOOK_ID` | The registered webhook ID (optional). If set, the signature is verified with PayPal's verification API, and if it cannot be verified the kit answers 401 so that it is delivered again |
| `IAP_PAYPAL_BRAND` | The name to show on the approval screen (optional) |
| `IAP_NICEPAY_CLIENT_KEY`, `IAP_NICEPAY_SECRET_KEY` | NICE Payments Start API keys. Route `nicepay`. KRW only |
| `IAP_NICEPAY_SANDBOX` | When `true`, sandbox (`sandbox-api.nicepay.co.kr`, the keys differ from production) |
| `IAP_NICEPAY_RETURN_URL` | The URL the checkout authentication result is POSTed to. That page passes `tid` as `providerKey` and `authToken`, `signature`, `authResultCode` as `params` to confirm |
| `IAP_INICIS_MID`, `IAP_INICIS_SIGN_KEY` | KG INICIS standard payment (INIStdPay) merchant ID and web payment Sign Key (merchant admin > contract info > KEY info). Route `inicis`. KRW only |
| `IAP_INICIS_API_KEY`, `IAP_INICIS_CLIENT_IP` | INIAPI key and this server's IP (as registered with INICIS). Cancel and lookup (reconciliation) need them |
| `IAP_INICIS_SANDBOX` | When `true`, only the staging payment center (`stgstdpay.inicis.com`) is accepted. Otherwise only the production centers (`fcstdpay`, `ksstdpay`) |
| `IAP_INICIS_RETURN_URL`, `IAP_INICIS_CLOSE_URL` | The URL the checkout authentication result (`resultCode`, `authToken`, `authUrl`, `netCancelUrl`, `idc_name`) is POSTed to, and the close URL (optional). That page leaves `providerKey` empty and passes these values as `params` to confirm. Register the virtual account deposit notice URL in the INICIS merchant admin and accept only the sender IPs (`203.238.37.15`, `183.109.71.153`) at the edge |
| `IAP_KCP_SITE_CODE` | NHN KCP site code (`T0000` for tests). Route `kcp`. KRW only. The provider is on when this is set |
| `IAP_KCP_CERT`, `IAP_KCP_PRIVATE_KEY`, `IAP_KCP_PRIVATE_KEY_PASSWORD` | The service certificate (`..._CERT.pem`) and private key (`..._PRIKEY.pem`) text from the partner admin certificate center. Line breaks may be written as a literal `\n`. The key may be PKCS#8 (encrypted or not) or PKCS#1; give the password if it is locked. If wrong, only KCP stays off and an `iap alert:` log line is written |
| `IAP_KCP_SANDBOX` | When `true`, the test servers (`stg-spl.kcp.co.kr`, trade registration `testsmpay.kcp.co.kr`). Use the test certificate and key too |
| `IAP_KCP_RETURN_URL` | The https address the checkout authentication result returns to (the mobile `Ret_URL`). That page passes `enc_data`, `enc_info`, `tran_cd` as `params`, plus `pay_type` (`PACA` card, `PABK` transfer, `PAMC` mobile). Leave `providerKey` empty |
| `IAP_KCP_MOBILE` | When `true`, opening the checkout calls the trade registration and returns `approval_key` and `PayUrl` (mobile window). Otherwise only the PC window values |
| `IAP_BILLING_KEYS` | The AES-256 keys that encrypt recurring payments (billing keys). `keyID:base64(32 bytes)` joined by commas, and the first one is the key currently used to encrypt (`BillingKeysFromEnv` → `Kit.BillingKeys`, `Kit.BillingKeyID`). When rotating keys, put the new key first and leave the old key behind it. If empty, recurring payments are off (`404 iap_billing_off`). If the key is lost, the stored billing keys cannot be used, so keep it separately in a secret store |
| `IAP_RENEWAL_NOTICE_DAYS` | How many days ahead to write the upcoming-renewal notice for annual subscriptions (2 to 60, default 14) |

Do not write key values in the repository, issues, or PRs. Keep them only in the deployment environment.

Store settings are checked per store. If one store's values are only partly present or a key format is wrong, only that store fails to turn on and the rest turn on. This is because, if a redeploy with a wrong Google key also turned off Apple payments that were already running, every submission from users who had paid would fail. A wrong setting is logged as `iap alert:` at startup, re-announced once an hour each time reconciliation runs, and appears in `configProblems` of `/admin/iap/stats`. If no store is on at all (the app uses only Apple and that key is wrong), there are no payment paths and no stats path, so the same alert log is written once an hour and `iap` in `/healthz` becomes false.

## API

All responses are JSON, and errors are `{"error":{"code","message"}}`. Paths that need login are checked by `Kit.Auth`.

Every path receives `X-Request-Id`, returns it as a response header, and carries it in the entitlement events that request changes ([spec.en.md](spec.en.md) section 2.6). To make the app's other paths use the same ID, wrap the whole mux with `iapkit.RequestIDMiddleware`. When calling kit functions inside a transaction the app opened, plant it with `iapkit.TagTx(ctx, tx)`.

| Path | What it does |
|---|---|
| `GET /iap/me` | Current state: `entitlements`, `unitsByTarget`, `capPerTarget`, `subscription`, `accountToken` (the account link value), `products`, `routes`, `sales` (whether new purchases are accepted), `seller`, `unreadNotices`, `web` (products sold through PG and their amounts. Only when PG is on) |
| `POST /iap/intent` | Right before starting the payment for a one-time product. Records the payment intent and gives the account link value. Request `{target, units}`, response `{token, target, units (quantity already bought), reservation?, expiresAt?}`. An app with neither a target nor a cap has no `reservation` |
| `POST /iap/intent/release` | Delete a payment intent (payment canceled or failed). Not called for pending payments. Request `{reservation}`. Always 204 |
| `POST /iap/purchases` | Submit a purchase. Request `{route, productId, proof, restore, target?, reservation?}`, response `{status: granted\|already\|inactive, target?, overCap?, autoRefund?, ...state}` or 202 |
| `GET /iap/purchases` | Purchase history (L17) |
| `GET /iap/notices`, `POST /iap/notices/read` | Payment notice inbox (L8, L11) |
| `POST /iap/notifications/apple` | Receive Apple notifications (called by the store) |
| `POST /iap/notifications/google` | Receive Google notifications (Pub/Sub push) |
| `POST /iap/web/checkout` | Open a checkout outside the stores (web module). Request `{route, productId, target?, currency?, method?, planId?, externalPurchaseId?, googleExternalToken?}`. Subscription products are opened only on providers that do the renewal (Stripe) ([spec.en.md](spec.en.md) section 16.6.1), response `{orderId, amount, currency, orderName, expiresAt, checkout?}`. `checkout` is `{providerKey?, url?, params?}` for when the provider prepares the checkout on the server (`iap.Preparer`). If `method` (`card`, etc.) is given, it opens directly with that method. The amount is decided from the server's web price table (`iap_web_prices`). The app uses these values to open the provider's checkout ([spec.en.md](spec.en.md) section 16.5) |
| `GET /admin/iap/web/payments` | List of payments outside the stores (operator). `?user&state&route&order&before`, 100 most recent |
| `GET /admin/iap/web/payments/{id}` | One payment and its cancellation records (operator) |
| `GET /admin/iap/web/apple/reports` | List of Apple external purchase reports (operator). `?state=` (`pending`, `accepted`, `rejected`, `requeued`), 100 most recent |
| `POST /admin/iap/web/apple/reports/{id}/requeue` | Resend a report Apple rejected (operator). `{rebuild?}`. With `rebuild`, the line is rebuilt with the current `ExternalTax` ([spec.en.md](spec.en.md) section 16.20) |
| `GET /admin/iap/web/google/reports` | List of Google external transaction and refund reports (operator). `?state=` (`pending`, `reported`, `rejected`), 100 most recent |
| `POST /admin/iap/web/google/reports/{id}/requeue` | Resend a transaction or refund Google did not accept (operator). `{rebuild?}` |
| `POST /admin/iap/web/payments/{id}/cancel` | Cancel or partially cancel (operator). `{amount?, reason}`. A full cancellation reclaims the ledger line. If the result is unknown it is 502, and pressing it again sends it out only once ([spec.en.md](spec.en.md) section 16.7) |
| `POST /admin/iap/recon/pg/{route}/sync` | PG settlement reconciliation (operator). `{period, timezone?}`. Fetches that month's entries from the provider's settlement API and matches them. Toss, Stripe, and PayPal only ([spec.en.md](spec.en.md) section 16.9) |
| `GET /admin/iap/recon/pg/{route}` | PG settlement reconciliation results (operator). `?period&status`. Mark as handled with `POST /admin/iap/recon/items/{id}/resolve` |
| `POST /iap/web/confirm` | Confirm a payment that returned from the checkout. Request `{route, orderId, providerKey?, amount?, params?}` (`params` are other values the checkout returned, not stored), the response has the same shape as `/iap/purchases` (`status: granted\|already`) or 202 (`pending`, `waiting_deposit`). Errors `402 iap_payment_failed`, `409 iap_amount_mismatch`, `iap_order_closed`, `iap_payment_in_progress` |
| `POST /iap/web/billing/start` | Information for the recurring payment card registration window (web module, `IAP_BILLING_KEYS`). `{route, productId, planId?}` → `{customerRef, params, period, amount, currency}`. If the same entitlement already exists, `409 iap_already_entitled` |
| `POST /iap/web/billing/confirm` | Card registration (or an already registered card `billingKeyId`) and the first payment. `{route, productId, planId?, customerRef, params, termsVersion}`. The response is the same as `/iap/web/confirm` ([spec.en.md](spec.en.md) section 16.6) |
| `GET /iap/web/billing` | Registered cards (last 4 digits, issuer, whether in use) and web subscriptions (expiry, grace period, auto-renewal, next payment, `renewedBy` `kit`·`provider`) |
| `POST /iap/web/billing/cancel`, `/resume` | Cancel a web subscription (turn off auto-renewal, usable until the expiry date) and undo the cancellation. `{originalId}`. For a Stripe subscription, it sets cancellation at period end with the provider |
| `DELETE /iap/web/billing/cards/{id}` | Delete a card. If a subscription with auto-renewal uses it, `409 iap_billing_in_use` |
| `POST /iap/web/apple/tokens` | Register an Apple external purchase token (`IAP_APPLE_EXTERNAL_REPORTS=on`). `{token}` → `{externalPurchaseId, tokenType, expiresAt?}`. If `externalPurchaseId` is given to the checkout (`/iap/web/checkout`), that payment is reported to Apple with this token |
| `POST /iap/web/consents` | Evidence of consents and notices the app showed. `{kind, version, ref?, channel?}` (kind `terms`, `recurring_notice`, `cancel`, `withdrawal`) |
| `POST /iap/notifications/{pg}` | Receive a PG webhook (for example `toss`). The body is used only as a signal to look it up again |
| `GET /admin/iap/stats` | Operator statistics (`Kit.Admin`) |
| `GET /admin/iap/users/{id}` | For operators. One user's transactions, subscriptions, received notifications, and sent notices (for support inquiries). Purchase tokens and transaction IDs are not exposed and are referred to by row number |
| `GET /admin/iap/lookup?order=` | For operators. Given a store order number (Apple transaction ID or original transaction ID; Google subscription order ID, purchase token, or one-time product order number) that matches exactly, returns the row number and user ID of the transaction. The number is not echoed back. A transaction whose link was cut by account deletion is `linked:false`. A Google one-time product can also be found by the receipt's order number (GPA.…) (`order_id`, a column used only for lookup) |
| `GET /admin/iap/monthly?month=2027-01` | For operators. Counts the transactions bought and the transactions refunded in that month (UTC) by product and currency. Used to compare counts against the store report in monthly reconciliation. With `env=sandbox` it counts test transactions. Amounts are sums of consumer prices, so they differ from settlement amounts |
| `GET /admin/iap/purchases` | For operators. The full transaction ledger. Filter by conditions (`env`, `route`, `state`, `kind`, `product`, `from`·`to`, `issue`, `archived=1`) and pass `next` as `beforeAt`·`beforeId` to see the next page. The count for all conditions (`total`) and per-currency totals (`sums`) come with it |
| `GET /admin/iap/daily` | For operators. Per-date purchase and refund counts and consumer price totals. Without `from`·`to` it covers the whole period, and `tz` (for example `Asia/Seoul`) sets where dates are cut |
| `GET /admin/iap/subscriptions` | For operators. Subscription status (`summary`, `byProduct`, `monthly`) and the subscription list (`show=active\|cancelling\|grace\|retry\|ended\|revoked`, next page with `before`) |
| `GET /admin/iap/notifications` | For operators. The list of received store notifications (`result`, `route`, `from`·`to`, `before`) and counts by result. There is no raw body or error text |
| `POST /admin/iap/purchases/{id}/resync` | For operators. Asks the store again about one ledger transaction line and reconciles to the answer. It is the same function as notification handling, so only what the store said is applied. There is no way to grant or take away by hand |
| `POST /admin/iap/users/{id}/grants` | For operators. Gives an entitlement without a store payment (staff, test accounts, compensation). Body `{"entitlement":"plus","expiresAt":"2027-01-17T23:59:59+09:00","reason":"운영진"}`, and if `expiresAt` is `null` there is no expiry. Granting again to the same person for the same entitlement closes the earlier one and opens a new one (changing the expiry). It does not enter transactions, the ledger, or revenue metrics. The user receives it through `entitlements` and `grants` of `/iap/me` |
| `POST /admin/iap/grants/{id}/revoke` · `GET /admin/iap/grants` | For operators. Revoke a grant (the entitlement disappears immediately) and list the currently valid grants. One person's grant history is in `grants` of `GET /admin/iap/users/{id}` |
| `POST /admin/iap/extend?request=name&days=N` | For operators. Extends the period of currently valid subscriptions by N days (1 to 90) for free at the store (compensation for a service outage). With `user=ID` only one user, and with `dry=1` it only counts the targets. It handles 50 at a time, and you call the same request again until `remaining` in the response reaches 0. The same `request` name extends each subscription only once. It cannot be undone. Apple allows up to 2 times per person within 365 days |
| `/admin/iap/ledger/*` | For operators. The accounting ledger: health check, journal entries, trial balance, per-account ledger, general ledger, monthly summary, deferred revenue table, month close, reopen, and review, CSV export, adjusting entries. See the section below on the accounting ledger and settlement reconciliation; the request and response for each path are in [spec.en.md](spec.en.md) section 3.8 |
| `/admin/iap/recon/*` | For operators. Upload settlement reports, reconciliation results, handling, re-matching, confirming fee differences. They are in the same place |

The detailed rules of requests and responses are in the comments above each handler (`iapSubmit` and `iapTargetTokenFor` in `purchase.go`).

### Error codes and whether the app finishes the transaction

| Status | Code | Finish the transaction? | Meaning |
|---|---|---|---|
| 200 | | Finish | Granted, or granted before |
| 202 | | Do not finish | Payment pending (Google) |
| 404 | `iap_purchase_not_found` | Do not finish | Not yet in the store |
| 409 | `iap_purchase_refunded` | Finish | A refunded transaction |
| 409 | `iap_other_account` | Finish | A purchase of another account (a one-time product is put into the paying account first, then this code) |
| 409 | `iap_owner_gone` | Finish | The paying account has been deleted |
| 409 | `iap_too_old` | Finish | A one-time product not in the ledger that was paid nearly 5 years ago. Prevents a transaction that was deleted after its retention period from coming back (`retention.go`) |
| 409 | `iap_cap_full` | (before payment) | Bought up to the cap, or more than the remaining quantity |
| 409 | `iap_target_busy` | (before payment) | Another device is paying for that target. After `retryAfter` seconds |
| 422 | `iap_purchase_rejected`, `iap_sandbox_not_allowed` | Finish | A transaction that is not accepted |
| 422 | `iap_bad_proof`, `iap_unknown_product` | Do not finish | The evidence could not be verified, not in the product table |
| 422 | `iap_target_missing` | Do not finish | The target is unknown. Attach the target and submit again |
| 429 | `iap_too_many` | Do not finish | Exceeded the per-user submission count per minute |
| 503 | `iap_store_unavailable` | Do not finish | Store lookup failed, the store hit its limit (429) and is resting |
| 503 | `iap_busy` | Do not finish | Waited over 5 seconds for a DB lock (`lock_timeout` of the payment transaction), a statement exceeded 10 seconds, or a deadlock (40P01) |

Message keys are kept separately so that the same response code can carry different text for different situations.

| Message key (`Rules.Messages`) | Response code |
|---|---|
| `iap_cap_full`, `iap_cap_too_many` | `iap_cap_full` |
| `iap_target_busy` | `iap_target_busy` |
| `iap_target_missing` | `iap_target_missing` |
| `iap_granted_owner` | `iap_other_account` |
| `iap_owner_refunded`, `iap_owner_later`, `iap_owner_apple` | `iap_owner_gone` |
| `bad_request`, `unauthorized`, `not_found`, `iap_busy`, `internal_error`, `iap_store_off` | Same name |
| `iap_resync_failed` | `iap_store_unavailable` (operator re-query failed) |

## Using it with the app's transactions

The kit is a library that runs in the same process and uses the same PostgreSQL. The payment transaction finishes inside the kit, and a grant is a line in the kit tables (the ledger).

### Default: keep no copy

- The app does not copy what was bought into its own tables; it reads from the ledger
  - App screens: `entitlements` and `unitsByTarget` of `GET /iap/me`
  - Server code: `kit.Entitlements(ctx, user)`, `kit.Units(ctx, tx, user, target)`. `user` is `any`: `int64` for BIGINT, `string` or `uuid.UUID` for UUID (an error if the kind differs)
- With no copy, mismatches such as "a payment record exists but the grant did not happen" cannot occur. The app does not need to know about refunds, Apple's refund reversals, or over-cap handling

### When you need the same transaction as the grant (balances that decrease when spent, etc.)

The kit does not call app code at grant time. The app passes its own transaction to the kit functions.

```go
tx, _ := db.Begin(ctx)
defer tx.Rollback(ctx)
kit.LockUser(ctx, tx, user)                 // 1. Lock the user row. The same lock as the kit's grants and refunds
bought, _ := kit.Units(ctx, tx, user, "")   // 2. Quantity bought (excluding refunds and over-cap)
// 3. App table: read the amount spent, and if bought - spent >= amount, raise the amount spent
tx.Commit(ctx)
```

- The app table records only the "amount spent". Balance = `Units` − amount spent
- On a refund, `Units` decreases and the balance can go negative. How to handle that (block further spending, restrict the account, etc.) is decided by the app
- A working example: `spendCoins` in [`example/app.go`](../example/app.go), and the concurrent-request test in `example/app_test.go`

### Lock order

- Take the user row (`LockUser`) **first**. If you lock another row of the app first and then call `LockUser`, it can deadlock with the kit's transaction
- Do not make external calls (HTTP, etc.) in a transaction holding `LockUser`. Meanwhile that user's payment submissions and refunds wait (the kit's wait limit is 5 seconds; beyond it the kit answers 503 and the app submits again)
- The lock is `FOR NO KEY UPDATE`. It does not block writes to other tables that reference the user with an FK

### What it does not do

- A callback that calls app code at grant time: none. The grant path has several branches (submission, notification arriving first, target filled in later, refund, refund reversal, over-cap), which makes "exactly once" hard to guarantee, and app code would lengthen the lock time of the payment transaction
- Another DB: the user table and the kit tables must be in the same PostgreSQL

## Tables

| Table | What it holds |
|---|---|
| `iap_products` | Products for sale and what they grant (entitlement name or quantity) |
| `iap_plans` | Billing period of a subscription plan |
| `iap_account_tokens` | Account link value passed to the store (the user ID is never sent outside, D7). One per account (values issued per target before 2026-11-27 also remain as that user's values) |
| `iap_reservations` | Purchase intent (until `keep_until`) and in-payment reservation (until `expires_at`). Not a ledger, so it can be deleted |
| `iap_purchases` | Transaction ledger. Survives account deletion (`ON DELETE SET NULL`, 5-year retention L13). Rows detached from an account are deleted 5 years after the transaction (`retention.go`, once a day). Rows whose account is still alive are never deleted (they are the basis for the quantity bought per target) |
| `iap_subscriptions` | Current state of one subscription |
| `iap_notifications` | Raw store notifications received |
| `iap_notices` | Payment notices sent (L11) |
| `iap_withdrawn_purchases`, `iap_withdrawn_subscriptions`, `iap_withdrawn_notices` | Record retention for withdrawn accounts (007). Rows with no owner are moved here once a day and deleted after 5 years. There is no `user_id` column. Only submission (rejecting resubmission), refund notifications, monthly aggregation, and receipt number lookup read them |
| `iap_events`, `iap_event_marks` | Entitlement change events (015, `spec.md` section 14). A trigger inserts them in the same transaction as the write that changes a subscription, a one-time product transaction, or an operator grant. Consumed through `Kit.Events`. Deleted after 30 days by default (`Kit.EventKeep`) |
| `iap_webhook_state`, `iap_webhook_failed` | Webhook (016, `spec.md` section 14.7). One cursor per destination, and the body of events that could not be delivered in the end. Give-up records are deleted after 90 days |
| `iap_rate` | Purchase submission count (017, `spec.md` section 2.4). One row per user, 1-minute window. `UNLOGGED` (a value that may be lost). Rows unused for more than a day are deleted |
| `iap_extensions` | Subscription period extension records (008). One row per compensation and per subscription |
| `iap_journal`, `iap_journal_lines`, `iap_periods`, `iap_period_log` | Accounting ledger (009). Journal entry headers and lines, month state (open/closed, closing trial balance), and close, reopen, and review records. Journal entries, lines, and logs cannot be modified or deleted (trigger). There is no user ID |
| `iap_recon_reports`, `iap_recon_lines`, `iap_recon_items` | Settlement reconciliation (010). Uploaded reports (raw gzip), parsed lines, and the reconciliation result per (kind, month) |

## Periodic reconciliation (StartWorker)

It runs every minute and wakes immediately when a store notification arrives. When there are several servers, only the one that holds the advisory lock (`iapkit.sweep`) runs. The others skip that round.

1. Re-check transactions whose store confirmation (acknowledge, consume) was not completed. Google refunds if a purchase is not acknowledged within 3 days
2. Fill in missed notifications and refunds from store lists (Apple notification history, Google voided purchases for 30 days) (once every 6 hours, retried after 15 minutes on failure)
   - Apple notification history queries both production and sandbox. Apple does not resend sandbox notifications, and review and TestFlight payments are all sandbox
   - Before the app is released on the App Store, the production history answers 401 (the sandbox works with the same key). In that case only the sandbox history is used and the log `production answered 401` is written. If the sandbox also fails, the key is wrong
   - A 401 after the production history has succeeded even once is raised as an error (this memory is lost when the server restarts). If the `production answered 401` log keeps appearing after release, check the key's permissions
   - If either of the two environments fails, nothing from the one that succeeded is inserted either, and everything is fetched again after 15 minutes
3. Process backlogged notifications
4. Re-request refunds that could not be completed for transactions bought beyond the cap (Google)
5. Refund transactions whose target is never identified (after 2 days) and transactions with no owner
6. Write renewal-upcoming notices for annual subscriptions (once every 6 hours)
7. Fill the accounting ledger. Record missing journal entries; every 10 minutes run revenue recognition and the completeness check for ended months; once a day delete journal entries and settlement reports past their retention period. It uses at most 30 seconds within the time left by the previous steps, and even if it fails or hits a lock it does not block the other steps (it reports through logs and alerts and tries again in the next round). If revenue recognition cannot finish within 30 seconds, it remembers where it stopped and continues in the next round. Fee journal entries work the same way (v0.9.0): after scanning to the end, it looks only at new transactions after that position, and every 10 minutes it rescans from the beginning (transactions for which the rate function returned 0, and transactions whose refund was reversed so they can now be recorded). The first round after the server starts scans from the beginning

Subscription re-queries select subscriptions nearing expiry (once every 10 minutes), subscriptions within 60 days after expiry (once a day), and active or refunded subscriptions that have not yet expired (once a day). The last one is for the case where a refund or refund-reversal notification was missed. Failed notifications are retried with growing intervals up to 30 days.

One round is budgeted at 2 minutes. Each step has a deadline (`iapSweepStages`, 30, 60, 80, 95, and 115 seconds from the start), so even if a slow store holds up an earlier step, the later steps still run. Items cut off by a deadline continue in the next round. A deadline only stops new work from starting; refund requests and store confirmations that have already started, and their records, are finished (overrun of up to 15 seconds).

When a store answers with a rate limit (429, and for Google also a 403 with a rate-limit reason), that path is not called until `Retry-After` (`iap.RateLimitError`, `iap.Rester`). Items skipped during the rest and items that hit the limit mid-processing do not use up an attempt count. The limit for list queries (Apple notification history, Google voided purchases list) is counted separately from purchase lookup and confirmation (`iap.ListRester`). Even when a list is resting, payment submission is not blocked, and the fill-in skipped during the rest runs immediately in the round after the rest ends. In the summary log, `resting` is the number of skipped items and `cut` is the number of steps cut off by a deadline.

For things a person needs to look at, it writes a log starting with `iap alert:` once an hour. Attach log-based alerts to this string. The same text is also passed to `Kit.OnAlert`. If the app fills in this function, it can send the text to a messenger (it is called from inside the periodic processing, so it must return immediately).

Operational metrics: if you fill `Kit.Metrics` with an `iapkit.Metrics` (three methods: `Inc`, `Observe`, `Gauge`), the kit emits the number of submission requests, the number of failures (by reason), elapsed time, notifications received and retried, and the pending count. Wrap it thinly to fit the metrics library you use (Prometheus client, OpenTelemetry, etc.); the kit adds no dependency. If it is nil, there are no metrics. For names and meanings see [`spec.md` section 13](spec.en.md) (Operational metrics), and for an example see `example/metrics.go` (`GET /metrics`).

| Alert | Condition | What to do |
|---|---|---|
| Google purchase unconfirmed | A Google purchase left unconfirmed for more than 48 hours (Google refunds at 72 hours) | Check the Google API status and key |
| Refund given up | A refund request for a transaction that was not granted failed 20 times, or has no order ID (`refundsGaveUp`) | Refund directly in the console |
| Notification failures persist | A notification not processed for more than 8 days (`notificationsGaveUp30Days`). Notifications for Google transactions refunded before the app submitted them have nothing to do and are excluded | Fix the cause (key, permissions) before day 30. Once fixed, it is applied at the next retry |
| Notification abandoned | A notification that is no longer retried after 30 days (`notificationsAbandoned90Days`, within 90 days of receipt) | Compare that notification's transaction with the store screen and fix the entitlement by hand. After 90 days it drops out of the alert |
| Notification silence | A production subscription ended 1 to 8 days ago, but that store has had no notification at all since 1 day before it ended (`silentRoutes`) | Check the notification address (Apple server notification URL, Google Pub/Sub subscription) and the authentication values. If `auth` or `unverified` has accumulated in `rejectedNotificationsSinceStart`, it is an authentication or signature configuration problem |
| Notification connectivity test failed | A test notification was requested from Apple but did not reach our server (`notificationProbeProblems`). It is tested first 10 minutes after the server starts, then once a day, and every hour if it fails (`probe.go`) | Look at the reason. `request failed`: the production server notification URL in App Store Connect is empty, the API key is wrong, or the Apple API is down (it is recorded after two attempts). `delivery ...`: Apple sent it but our server did not receive it (address, certificate, server response code). It disappears within an hour of fixing. Before release (production API returns 401) it does not test and only writes the `iap probe skipped` log |
| Refund cap | Refunds requested in 24 hours reached the cap (`refundsRequested24Hours` >= `refundDailyCap`). Automatic refunds stop | First look at why refunds piled up (a bug or real). If real, raise `IAP_REFUND_DAILY_CAP` and redeploy. Stopped transactions remain in the ledger and are refunded afterward |
| Notification processing stalled | A notification never processed for more than 2 hours (`oldestUnprocessedSeconds`) | Check whether reconciliation is running (`iap sweep:` in the log) |
| Configuration problem | Wrong store settings, no Google notification authentication (`configProblems`) | Fix the environment variables and redeploy |

- `/admin/iap/stats` has view-only numbers that are not alerts. `priceIncreasePending` (production subscriptions waiting because the user has not consented to a price increase. Only those in use with auto-renewal on are counted. If the user never consents, the subscription ends), `billingRetrySubscriptions` (production subscriptions in payment retry. They have no entitlement, and they revive if the user fixes the payment method)
- Limits of notification silence detection
  - It only sees when there is a subscription-ended event. It cannot catch the case where only renewals continue (the daily re-query keeps moving the expiry date into the future)
  - Apple ingests the notification history every 6 hours, so if push stops but the history query works, it is not treated as silence (refunds and expirations are reflected)
  - Google notifications have no environment value, so even a test notification sent to the production server counts as "a notification arrived"
- `rejectedNotificationsSinceStart` is not an alert. The notification address is public, so bad requests always arrive. It counts from 0 when the server restarts

The log of rejected notification requests (`iap notification rejected: route=… reason=auth|otherApp|malformed|unverified`) is limited to 5 lines per minute per kind (the notification address is public, so a flood of requests would make the log grow without end). The total count is in `rejected` of `/admin/iap/stats`.

Each kind of alert is written separately, once an hour. Because they are written inside reconciliation, if reconciliation itself stops, the alerts stop too. Catch that from the outside by polling `/admin/iap/stats` periodically.

<a id="accounting-ledger-and-settlement-reconciliation-go-version-only"></a>
## Accounting ledger and settlement reconciliation

Added in v0.7.0 (per-account ledger and general ledger in v0.8.0; per-store fees, VAT on fees, and retention-deletion hold in v0.9.0). It is separate from grant decisions. The code for submission, notifications, and granting and revoking entitlements does not call the ledger; step 7 of periodic reconciliation reads the transaction ledger and records after it. So even if the accounting ledger fails or is slow, payments keep running. The Java version has it too. The configuration example below is for Go; Java configuration and differences are in [`java/README.md`](../java/README.md#회계-장부와-정산-대사) (Korean).

### What it records

- Only production transactions are recorded. Sandbox is not revenue. Transactions whose price is 0 or unknown (free trial, Google order lookup failure) are not recorded and are counted separately in the health check
- One journal entry has several lines, and for every journal entry the debit total = the credit total. The DB checks this at commit (if the totals do not match, the commit fails)
- The same event is recorded only once (a key built from the source event is UNIQUE per journal entry). On the first run it fills in all transactions to date
- A recorded journal entry is not modified. A correction is made with a reversing entry or an adjusting entry
- Amounts use the same unit as the transaction ledger (1 currency unit = 1000). Each currency is recorded separately and nothing is converted
- All journal entries recorded from prices the server received are `basis=estimated`. Only values confirmed with the settlement report are `confirmed`

| Account | Meaning |
|---|---|
| `store_receivable` | Asset. Money receivable from the store |
| `deferred_revenue` | Liability. Deferred revenue (subscription fees for periods not yet provided) |
| `vat_payable` | Liability. VAT payable |
| `revenue` | Revenue. Recognized revenue (excluding VAT) |
| `refunds` | Contra-revenue. Refunds of revenue already recognized |
| `store_fee` | Expense. Store fee |
| `input_vat` | Asset. Input VAT receivable (VAT attached to fees, to be deducted as input tax). Used only when `VATOnFeeBP` of `Fees` is given (v0.9.0) |
| `cash`, `fx_difference`, `adjustment` | Used only in manual adjusting entries (actual deposits, exchange differences, the counter account) |

### Journal entry example

A monthly subscription bought in Seoul on January 31, consumer price 11,000 KRW (made-up value), Korean VAT 10%, Apple fee set to 15% of the consumer price, VAT on the fee 10% (the rates are examples to show the calculation, not recommended values). If the store set the next renewal to February 28, the service period is 28 days, from January 31 up to (not including) February 28.

| When | Journal entry | Debit | Credit |
|---|---|---|---|
| 1/31 | Purchase | `store_receivable` 11,000 | `deferred_revenue` 10,000, `vat_payable` 1,000 |
| 1/31 | Fee (only when configured) | `store_fee` 1,650, `input_vat` 165 | `store_receivable` 1,815 |
| After January ends | Revenue recognition for January (1 day) | `deferred_revenue` 357 | `revenue` 357 |
| After February ends | Revenue recognition for February (27 days) | `deferred_revenue` 9,643 | `revenue` 9,643 |

If it is refunded on February 10, the February recognition is not recorded, and a single refund journal entry reverses the entire balance of that transaction: debit `refunds` 357 (revenue recognized), `deferred_revenue` 9,643, `vat_payable` 1,000 / credit `store_fee` 1,650, `input_vat` 165, `store_receivable` 9,185. If Apple reverses the refund, a reversing entry of that refund journal entry is recorded and recognition continues. A one-time product, by default (`RecognizeImmediate`), is recorded as `revenue` immediately at purchase.

When Apple returns only part of the price (`REFUND_PRORATED`), revenue, deferred revenue, VAT and fee are reversed for that percentage only. For a subscription, the deferred revenue that was not returned becomes revenue in the same entry. These are estimates computed from the percentage; confirm them with the settlement report. A partial refund recorded as a full refund by v0.14 or earlier is corrected at the next periodic run after you query the transaction again with `POST /admin/iap/purchases/{id}/resync`.

### Month length (February 28, March 31)

- The store decides the renewal date. The kit does not calculate the next billing date; it stores the expiry time the store gave as is
- The service period over which revenue is split is determined in this order (items 1 to 5 are estimates used when item 0 is absent)
  0. The service period the store recorded for that transaction (`iap_purchases.service_period_start`, `service_period_end`, 013). If present, both the start and the end use this value and the estimates below are not made (the source in the journal entry memo is `reported`). For Apple it is the purchase and expiry times of the subscription transaction; for Google it is the order's service period. Transactions accumulated before 013 and transactions for which the store gave no period are `NULL` and go to the steps below. This applies only to newly recorded journal entries. Already recorded journal entries are not modified
  1. The time of the next transaction of the same subscription. If the plan period is known and the next transaction is later than "end computed from the period + 4 days", it is cut at the computed end (days left empty by payment retry have no consideration)
  2. If there is no next transaction, the store expiry time (not used during a grace period. Google pushes the expiry time back during the grace period)
  3. If there is a subscription period extension (`POST /admin/iap/extend`), the expiry time before the extension (the extended days are free, so they are not recognized)
  4. Only when there is no store value, add the plan period (`iap_plans.period`, 1 month or 12 months) to the start of that transaction. It does not go past the last day of the month: 1/31 + 1 month = 2/28 (2/29 in a leap year), 3/31 + 1 month = 4/30, 2/29 + 1 year = 2/28 of the next year. Go's `AddDate(0, 1, 0)` rolls 1/31 over to 3/3, so it is not used. Each store has different rules (calculated separately since v0.9.0). According to the official documentation (Subscription lifecycle), Google Play moves to the 28th in a non-leap-year February and then keeps renewing on the 28th (1/31 -> 2/28 -> 3/28 -> 4/28; starting 3/31, after 4/30 it keeps renewing on the 30th). So for Google, it adds to the previous renewal date. Apple renews a monthly subscription started on the 31st on 2/28 and then returns to 3/31 (the example in Apple's documentation is 1/30 -> 2/28 -> 3/30). So for Apple, if the start is the last day of that month and the day of the first transaction of the same subscription is larger, it returns to that day (the last day if that month does not have it). For an Apple subscription whose first transaction cannot be found in the ledger, or whose renewal date shifted because of payment retry, this calculation can be up to 3 days early. That is why the margin in item 1 is set to 4 days. Either way, item 1 (the time of the next transaction) gives the actual period
  5. If it is still unknown, do not recognize and wait (`recognitionUnknown` in the health check. Only transactions with an ended month are counted)
- The amount is divided by the number of days. A 28-day month and a 31-day month get different amounts. Example: 59,000 KRW over 59 days gives 28,000 for February and 31,000 for March
- Fractions are rounded down to the currency's smallest unit and the remainder goes into the last month (cumulative rounding down). So the total recognized for one transaction is always exactly the amount excluding VAT
- Dates are dates in the accounting time zone (`Accounting.Timezone`). If cut in UTC, the morning of January 31 in Seoul becomes January 30
- The month in progress is not recognized. Only ended months are recorded, so closed numbers do not change every day
- If the next renewal arrives and the end of the service period changes, the months already recorded are left as they are, and the difference is recorded in the next recognition month (it can be negative)

### Configuration

```go
// The rate values are placeholders, not examples. Fill them in after checking the store contracts and with a tax accountant
kit := iapkit.New(db, stores, rules, sandbox, iapkit.WithAccounting(iapkit.Accounting{
    Timezone: "Asia/Seoul",               // Time zone that decides the month of a journal entry. UTC if empty
    VATRates: map[string]int{"KR": 1000}, // VAT rate per country (basis points, 10% = 1000). Without it there is no VAT line
    Fees: map[string]iapkit.StoreFee{     // Fee per store. A store not listed has no fee journal entry
        "apple":  {RateBP: appleFeeBP, OnNet: appleOnNet, VATOnFeeBP: appleFeeVATBP},
        "google": {RateBP: googleFeeBP, OnNet: googleOnNet, VATOnFeeBP: googleFeeVATBP},
    },
}))
kit.AdminName = func(r *http.Request) string { return myAdminName(r) } // Who did the close, review, and adjustment. "admin" if not set
```

| Field | Meaning |
|---|---|
| `Timezone` | IANA name. UTC if empty. **Set it in the very deployment that upgrades the kit to v0.7.0.** The first run fills in all transactions to date, and if you change it later, the month of already recorded journal entries stays as it is |
| `VATRates` | Assumes the consumer price includes VAT and extracts it as V = P × r ÷ (10000 + r). Transactions with unknown country and countries not in the table have no VAT line |
| `VATRounding` | `RoundDown` (default, round down) or `RoundHalfUp`. Rounded to the currency's smallest unit (won, cent) |
| `Fees` | Per store (`apple`, `google`), `StoreFee{RateBP, Rate, OnNet, VATOnFeeBP}` (v0.9.0). There is no default. See the table below |
| `FeeRate`, `FeeOnNet` | Deprecated. Read only when `Fees` is empty. The same rate function is used for both stores and there is no VAT on fees. If given together with `Fees`, only `Fees` is used, a log is written, and `config.feeLegacyIgnored` in the health check is true (a store missing from `Fees` also does not fall back to the old settings) |
| `ProductRecognition` | One-time products: `RecognizeImmediate` (default, revenue at purchase) or `RecognizeDeferred` (recorded as deferred revenue and moved by a person with an adjusting entry) |
| `JournalKeepYears` | Number of years to keep journal entries and settlement reports. 0 means 10 years (the Commercial Act's 10 years for commercial books), below 5 means 5, negative means never delete. Counted from January 1 of the year after the year containing the month |

Fields of `StoreFee`:

| Field | Meaning |
|---|---|
| `RateBP` | Fee rate (basis points, 30% = 3000). If it is 0 and `Rate` is also absent, that store has no fee journal entry |
| `Rate` | Optional. A function that sets the rate per transaction (when it differs by product or purchase date). If present, it is used instead of `RateBP`. It must always return the same value for the same transaction (a fee once recorded is not modified). If it returns 0, that transaction has no fee journal entry |
| `OnNet` | If true, the fee is applied to the consumer price minus that transaction's VAT (`vat_payable` of the purchase journal entry). Otherwise it is applied to the whole consumer price. Which is correct is confirmed with the settlement report |
| `VATOnFeeBP` | VAT rate added on top of the fee (basis points). 0 means none. VAT on fee FV = F × rate ÷ 10000, rounded to the currency's smallest unit, and the journal entry is debit `store_fee` F, `input_vat` FV / credit `store_receivable` F + FV. Include only VAT that can be deducted as input tax |

The rate range is 0 to 10000. Outside it (or a key other than `apple`, `google`) is a configuration error and the ledger is not recorded. In the health check, `config.fees` shows `{rateBP, rateFunc, onNet, vatOnFeeBP}` per store, and `config.feeSource` (`stores`, `legacy`, or empty) is shown.

If you turn on or change the fee settings later: fee journal entries already recorded stay as they are (they are not recorded again with the new rate). Past transactions with no fee journal entry are recorded with the new settings in the next periodic run. If that transaction belongs to a closed month, it is recorded in the open month after the latest closed month, together with `originPeriod`. Transactions already refunded are not recorded. Even if you close a month, the fees of that month's transactions are recorded in an open month, so if you do not want fees for past transactions, reverse them with an adjusting entry.

If the configuration is wrong (unknown time zone, etc.), the ledger is not recorded and it is left in `configProblems` and the alerts. Even if you deploy without configuration, the ledger is recorded in UTC (without VAT or fees).

If `Kit.AdminName` gives a name, only a person other than the one who closed can review. If there is no name, it is empty, or it is the reserved `admin`, everything is recorded as `admin` and it cannot be known whether it is the same person. If either the close or the review has no name, `separationChecked` in the review response is false.

### Month-end close procedure

After the month ends (in the accounting time zone), one person processes it and another person reviews.

1. Check that `GET /admin/iap/ledger/health` returns `ok: true`. If there are missing journal entries (`missingPurchases`, `missingRefunds`, `missingReversals`, `recognitionDue`, etc.), wait until periodic reconciliation fills them or fix the cause
2. Look at the trial balance with `GET /admin/iap/ledger/trial-balance?period=YYYY-MM`. `balanced` must be true (for each currency, debit total = credit total)
3. Look at revenue, refunds, fees, and the deferred revenue balance with `GET /admin/iap/ledger/summary` and `GET /admin/iap/ledger/deferred`. Both the gross method and the net method are given (which one to report is an item for the tax accountant to confirm). VAT on fees appears separately as `inputVatMilli` and is not included in `feeMilli`. `basis` splits server estimates (`estimated`) from values confirmed with the settlement report (`confirmed`) (v0.9.0)
4. If something needs fixing, record an adjusting entry in an open month with `POST /admin/iap/ledger/adjustments` (`period` required, reason required, total 0, amounts a multiple of the currency's smallest unit. The server also checks this since v0.9.0)
5. `POST /admin/iap/ledger/periods/YYYY-MM/close`. `closeCheck` of `GET /admin/iap/ledger/periods` shows in advance the next month to close and the number of missing journal entries (`missing`) as of that month (v0.9.0). It closes only when the earlier months are all closed and the journal entries up to that month are all recorded (if any are missing, `409 ledger_not_ready` with `missing`). The trial balance at the moment of closing is kept
6. After another person compares it with the source data (store reports, settlement reconciliation results), `POST /admin/iap/ledger/periods/YYYY-MM/review`
7. To move it to accounting software, use `GET /admin/iap/ledger/export?period=YYYY-MM&kind=totals|lines` (CSV, UTF-8 BOM). The ledger of one account is `kind=account&account=account&currency=currency`

The movement of one account is viewed with `GET /admin/iap/ledger/accounts/{account}?period=YYYY-MM&currency=currency` (per-account ledger: opening balance, the counter account and balance for each line, closing balance), and the account × month for a year with `GET /admin/iap/ledger/general?year=YYYY&currency=currency` (general ledger). As in the trial balance, the balance is debit − credit, so liability and revenue accounts are usually negative. `normal` in the response (`debit` or `credit`) is the account's nature. `refunds` (contra-revenue), `cash`, `fx_difference`, and `adjustment` are set to `debit` (v0.8.0)

If an event that belongs to a closed month arrives late (a late refund, etc.), it is recorded in the earliest open month after the latest closed month, and the original month is left in `originPeriod`. A month that had no month row because it had no journal entries (an empty month) is also treated as closed if a later month is closed (because recording in an empty month would change the opening balance of a closed month). If a closed month itself must be corrected, open it with `POST .../reopen` (reason required). The closed months after it are opened together.

### Retention-deletion hold (v0.9.0)

If tax audits or disputes require keeping the records of a month past its retention period, send `{"until": "YYYY-MM-DD", "reason": "reason"}` to `POST /admin/iap/ledger/periods/YYYY-MM/hold`. Until that date (inclusive, UTC date), that month's journal entries and settlement reports and reconciliation results are excluded from the retention deletion in periodic processing. To release it, send `{"until": null, "reason": "reason"}`. The reason is required, and the placing and releasing are recorded in `log` as `action: "hold"`. `holdUntil` in the month list is the date currently set. A hold cannot be placed on a month that has no month row because it never had a journal entry (`404`).

A hold only delays deletion. The 5-year floor of the retention deletion function (`iap_ledger_purge`) and the condition that only closed months are deleted remain the same.

### Settlement reconciliation procedure

1. Get the reports from the store
   - Google: `earnings/earnings_YYYYMM.zip` in the Play Console report storage (Cloud Storage) (usually by the 5th of the next month), `sales/salesreport_YYYYMM.zip` (Estimated sales, for analysis)
   - Apple: the financial report in App Store Connect (a tab-separated `.txt` inside GZIP). By default a separate file arrives per region. Upload all region files of the same month
2. Upload: `POST /admin/iap/recon/reports?kind=google_earnings|google_sales|apple_financial|apple_financial_detail&period=YYYY-MM&name=filename`, with the file as the body unchanged (up to 32 MiB). The time zone of columns that have only a date can be changed with `timezone` (default: `America/Los_Angeles` for Google Earnings and Apple, `UTC` for Estimated sales)
   - Columns are read by name. If a required column is missing, `400 recon_missing_columns` tells you what is missing. If an amount or date cannot be read, `400 recon_bad_file` tells you the line number and column name
   - Uploading the same file again returns the first one (`duplicate: true`). A new file for the same month replaces the earlier file (for Google always, for Apple when country and currency overlap)
3. Look at the result: `GET /admin/iap/recon/reports/{id}?status=open`

   | Status | Meaning |
   |---|---|
   | `matched` | Matches |
   | `mismatch` | Both exist but differ. `reasons`: `amount`, `currency`, `refund`, `product`, `quantity`, `partial_refund` |
   | `only_store` | Only in the report (a transaction not in the ledger, sold outside the kit) |
   | `only_ledger` | Only in the ledger |
   | `pending` | Only in the ledger, but the report does not yet cover that time (after the report's last transaction, and that month has not ended) |

   - For Google, items are matched one by one by order number (for subscriptions the transaction ID in the ledger, for one-time products `order_id`). Transactions in the withdrawal retention tables are also checked
   - Apple's report has no transaction number, so items are matched by the sum of quantity and amount (Customer Price × Quantity) per (product, country, currency). The ledger side is the number of transactions bought within the report period − the number of refunded transactions. For a partial refund, only that percentage of the amount is subtracted
4. For the ones that differ, look at the cause, write a reason, and close them: `POST /admin/iap/recon/items/{id}/resolve {"reason"}`. To reflect transactions that entered the ledger late, `POST /admin/iap/recon/reconcile {"kind","period"}`. If the re-matched result changes, the resolved mark is cleared
5. Look at the fee difference: `GET /admin/iap/recon/confirm?kind=&period=`. For each currency it gives the report fee, the ledger estimate, the confirming adjustments already recorded, the difference, and the lines that would be recorded. Cases where the purchase currency and the settlement currency differ need conversion and are shown only as `skipped.crossCurrency`
6. Record after a person confirms: `POST /admin/iap/recon/confirm {"kind","period","currency"}`. The ledger estimate is compared as the sum of `store_fee` and VAT on fees (`input_vat`, `ledgerFeeVatMilli` in the response), and the difference is recorded only in `store_fee` (the report's fee is assumed to include VAT. To correct VAT separately, use an adjusting entry). If there are unresolved results, it is `409 recon_unresolved`. An adjusting entry (`basis=confirmed`) is recorded in the report's month (or, if it is closed, in the open month after the latest closed month). There is no way to record automatically. The Apple financial report and the detailed financial report are the same sales, so the confirmation is counted together (if you confirm with one, the difference of the other is 0)

- The raw file is kept as gzip. Google reports are kept after removing the buyer's state, postal code, city, and device columns (so as not to create newly collected personal information. The removed columns are in `rawNote`). The original file stays on the store's side
- Reports, lines, and results are deleted after the same period as journal entries (`JournalKeepYears`). Months with a hold are kept until the hold date

### Limitations

- **The basis of accounting is the store settlement report.** Server amounts are estimates. Apple's documentation also says not to use the prices from the server API for revenue recognition or reconciliation and to use the App Store Connect reports as the basis
- **It has not been verified with real settlement files** (there are no files because it is before release). The parser was built from the column names in the store help pages, and the tests were done with files made up using those column names. What has not been verified:
  - The sign of the `Tax` and `Google fee` lines in Google Earnings (it does not trust the sign and decides from the absolute value and `Transaction Type`), whether the `Charge` amount includes tax (if the ledger price equals `Charge` or `Charge + Tax`, it is considered a match), the time zone of dates (the help pages disagree between Pacific time and UTC), which month's report a refund falls in, and the file name and encoding inside the zip
  - The sign of quantity and amount on Apple return (`R`) lines (it normalizes to negative whichever way it arrives), whether there are trailer lines, the time zone of the fiscal calendar, and whether `Vendor Identifier` equals the product ID of the in-app purchase
- **Tax treatment requires confirmation by a tax accountant.** For each store: the fee rate, whether the fee is applied to the consumer price or to the amount excluding VAT (`OnNet`), whether VAT on the fee can be deducted (`VATOnFeeBP`), VAT rounding (default round down), the gross method versus the net method, zero-rating of overseas sales, the reference date of the conversion exchange rate, and whether the "fee" in Apple's report (Customer Price − Partner Share) is mixed with taxes Apple withheld
- What the transaction ledger does not know, the accounting ledger does not know either: Google partial refunds, the prorated amount the store returned at an upgrade, and actual deposits and exchange differences (a person records these with adjusting entries)
- The prohibition on modifying accounting ledger tables is a trigger, so the table owner and superusers can bypass it (`ALTER TABLE ... DISABLE TRIGGER`, changing the trigger or function). Also, a role with `DELETE` privilege on the accounting ledger tables can pass the delete guard by turning on `SET LOCAL iap.allow_purge = 'on'` in a transaction (it is the flag the retention deletion function uses, so anyone can turn it on). We recommend a deployment where the role the app connects with is separate from the table owner and has only `INSERT, SELECT` on the accounting ledger tables. Then the only way to delete is `iap_ledger_purge` (5-year floor, closed months only) (this privilege setup has not been tested)
- Performance (local PostgreSQL 14, 50,000 subscriptions = 100,000 transaction ledger rows, about 250,000 journal entries, measured in the K4 review): first fill about 1 minute 30 seconds (periodic reconciliation continues it in 30-second chunks), a fill with nothing to do about 0.8 seconds (every minute), revenue recognition with nothing to do about 1.5 seconds (26 seconds before the fix), health check about 3.5 seconds (23 seconds before the fix. `/admin/iap/stats` also calls it), and right after a month ends, recognition is computed for every live subscription (about 1 minute 30 seconds for 50,000, continued over several rounds). The fill is a query that reads the whole transaction ledger, so it scales with the size of the ledger. If the production DB is on another machine, add the round-trip latency
- `GET /admin/iap/ledger/deferred` (the forward schedule) computes the service period for every transaction that still has something to recognize. It is slow when there are very many subscriptions

## Tests

```sh
# A disposable PostgreSQL is required. The kit tests create a fresh schema in it with only one users table and run there
TEST_DATABASE_URL=postgres://... go test -race ./iapkit/...
```

- `chaos_test.go`: network failure test (toxiproxy). Skipped normally. It cuts the connection between the server and the DB at several points during purchase submission and refund notification processing (`limit_data`, request direction and response direction separately), and checks that after the failure clears and the request is made again, it grants exactly once and revokes exactly once. The case where "the DB committed but the server thinks it failed" is included here

```sh
brew install toxiproxy
toxiproxy-server &
toxiproxy-cli create -l 127.0.0.1:55433 -u 127.0.0.1:55432 pg   # 55432 is the disposable PostgreSQL
TEST_DATABASE_URL='postgres://test@127.0.0.1:55433/test?sslmode=disable' \
TEST_TOXIPROXY='http://127.0.0.1:8474/proxies/pg' go test ./iapkit/ -run TestIAPChaos -count=1 -v
# To run the whole test over a connection with latency: toxiproxy-cli toxic add -n lat -t latency -a latency=3 -a jitter=3 pg
```

- `rules_test.go`: buy, hand over, and refund with the app rules that have no target (`Rules{}`, `Rules{Cap: 3}`)
- `testRules` in `kit_test.go`: tests year and cap with rules where the target is a year and each target has up to 3 slots
- `iap/`: store APIs are tested with fakes (`fake.go`)

## What it does not do

- The full screens and wording. The app makes them (the app checklist in LEGAL.md)
- Login. The app's authentication is received through `Kit.Auth`
- Storing and calculating prices. The store decides
- Tax filing. The transaction ledger is a record of payment facts. The accounting ledger (009) is an estimated ledger that rewrites that record as debits and credits, and the basis of accounting is the store settlement report. Tax treatment is confirmed by a tax accountant (L22, the Limitations section above)
- Account deletion. When the app deletes a `users` row, the transaction ledger stays with only its owner emptied
