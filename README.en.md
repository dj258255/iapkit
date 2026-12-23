# iapkit

[한국어](README.md)

A library that connects in-app purchases (App Store, Google Play) to your server and app.

The documentation of this repository is mainly written in Korean. This page is an English summary of the top-level README. The server guide, the server spec and the MSA guide have English versions (linked below); other documents are in Korean. Where a translation and the Korean original differ, the Korean original is authoritative.

## What it does
- Purchase verification: asks the store directly whether a transaction is genuine
- Granting: never grants the same transaction twice, and prevents concurrent purchases from exceeding a limit
- Subscription state: renewal, cancellation, expiry, grace period
- Receiving store notifications, and catching up on missed ones
- Reflecting refunds, and requesting refunds
- Recording user notices (purchase completed, auto-renew turned off, and so on)
- Operator statistics and monthly totals
- Accounting journal: records payments as double-entry journal entries, recognizes subscription revenue month by month in proportion to days, records store fees and VAT on fees per store, supports month-end close and review, shows the trial balance, account ledgers and the general ledger, and can hold a month back from retention deletion
- Settlement reconciliation: upload Google and Apple settlement reports and match them against the purchase records. A store fee difference is posted only after a person confirms it

## What it does not do
- Deciding what to sell: the app passes in the product list and the rules
- Storing prices: prices exist only in the stores
- Managing a balance that decreases with use: it records "purchased" and nothing more
- Tax filing: amounts in the journal are server-side estimates, and the store settlement reports are the source of truth. Tax treatment needs to be checked by a tax accountant

## Layout
| Location | Contents |
|---|---|
| `/kit` | Server side. PostgreSQL + pgx. `iapkit.go` at the top keeps the old import path (`github.com/dj258255/iapkit`) working |
| `/iap` | Store and PG adapters |
| `/migrations` | SQL for the payment tables, shared by Go and Java |
| `/flutter` | Flutter package `iap_kit` for the app side |
| `/react-native` | React Native package for the app side. Not verified on a real device |
| `/java` | Java (Spring Boot) server version. Early version. Not verified against the real stores (`java/README.md`) |
| `/docs` | How to install (`docs/server.md`), server spec (`docs/spec.md`), microservices and Kafka (`docs/msa.md`), roadmap (`docs/roadmap.md`), client rules (`docs/client-spec.md`), legal notes (`docs/LEGAL.md`), dependency licenses (`docs/licenses.md`), pre-release checklist (`docs/release-checklist.md`) |
| `/example` | The smallest server that uses the library. It goes from purchase submission to entitlement lookup with a fake store (`example/README.md`) |

## Status and limits
- This repository is the original. The Chaekjang Hankyeon (책장한켠) server takes tagged versions of it (switched over on 2026-12-10, #5)
- The code was extracted from the Chaekjang Hankyeon app. The README states that it passed sandbox tests on both stores (2026-12). This claim cannot be checked from the repository alone
- Current version: `v0.15.0` (first version `v0.1.0`). Promises for v0 and the change log are in [`CHANGELOG.md`](CHANGELOG.md)
- Not verified:
  - The Java version has never talked to the real Apple or Google stores
  - The React Native package and its `react-native-iap` adapter have not been run on a real device
  - The settlement report parsers were built from the column names in the stores' help pages and tested with made-up files. They have not been checked against real settlement files
- The legal checklist ([`docs/LEGAL.md`](docs/LEGAL.md), Korean law as of November 2026) is not legal advice and has not been reviewed by a lawyer
- Remaining work is tracked in the issues and milestones. Plans: [`docs/roadmap.md`](docs/roadmap.md); microservices and Kafka: [`docs/msa.en.md`](docs/msa.en.md)

## Installation
- Server (Go): `go get github.com/dj258255/iapkit@v0.15.0`. Import `github.com/dj258255/iapkit/kit`. See [`docs/server.en.md`](docs/server.en.md)
- App (Flutter): a git dependency. Set `url`, `path: flutter` and `ref` in `pubspec.yaml` ([`flutter/README.md`](flutter/README.md)). It is not published on pub.dev
- App (React Native): not published on npm. Copy the folder or use a `file:` dependency ([`react-native/README.md`](react-native/README.md))
- Server (Java): not published anywhere. Run `./gradlew publishToMavenLocal` locally ([`java/README.md`](java/README.md))

## Documents
- [`docs/spec.en.md`](docs/spec.en.md): language-independent server spec (HTTP routes, tables, locking, grant rules)
- [`docs/server.en.md`](docs/server.en.md): how to wire the Go server
- [`docs/msa.en.md`](docs/msa.en.md): microservices and Kafka
- [`docs/client-spec.md`](docs/client-spec.md): rules for the app-side packages (Korean)
- [`docs/LEGAL.md`](docs/LEGAL.md): legal checklist (Korea, Korean)

## License
Apache License 2.0 ([`LICENSE`](LICENSE)). Dependency licenses are listed in [`docs/licenses.md`](docs/licenses.md) (Korean).
