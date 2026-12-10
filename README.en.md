# iapkit

[한국어](README.md)

A library that connects in-app purchases (App Store, Google Play) to your server and app.

The documentation of this repository is mainly written in Korean. This page is an English summary of the top-level README. Other documents are linked below; they are in Korean.

## What it does
- Purchase verification: asks the store directly whether a transaction is genuine
- Granting: never grants the same transaction twice, and prevents concurrent purchases from exceeding a limit
- Subscription state: renewal, cancellation, expiry, grace period
- Receiving store notifications, and catching up on missed ones
- Reflecting refunds, and requesting refunds
- Recording user notices (purchase completed, auto-renew turned off, and so on)
- Operator statistics and monthly totals

## What it does not do
- Deciding what to sell: the app passes in the product list and the rules
- Storing prices: prices exist only in the stores
- Managing a balance that decreases with use: it records "purchased" and nothing more

## Layout
| Location | Contents |
|---|---|
| `/` (Go module) | Server side. PostgreSQL + pgx |
| `/flutter` | Flutter package `iap_kit` for the app side |
| `/react-native` | React Native package for the app side. Not verified on a real device |
| `/java` | Java (Spring Boot) server version. Early version. Not verified against the real stores (`java/README.md`) |
| `/docs` | How to install (`docs/server.md`), server spec (`docs/spec.md`), client rules (`docs/client-spec.md`), legal notes (`docs/LEGAL.md`), dependency licenses (`docs/licenses.md`), pre-release checklist (`docs/release-checklist.md`) |
| `/example` | The smallest server that uses the library. It goes from purchase submission to entitlement lookup with a fake store (`example/README.md`) |

## Status and limits
- This repository is the original. The Chaekjang Hankyeon (책장한켠) server takes tagged versions of it (the switch-over PR is in progress, #5)
- The code was extracted from the Chaekjang Hankyeon app. The README states that it passed sandbox tests on both stores (2026-12). This claim cannot be checked from the repository alone
- First version: `v0.1.0`. Promises for v0 and the change log are in [`CHANGELOG.md`](CHANGELOG.md)
- Not verified:
  - The Java version has never talked to the real Apple or Google stores
  - The React Native package and its `react-native-iap` adapter have not been run on a real device
- Limits of `v0.1.0` (from the change log):
  - The user ID must be `BIGINT`
  - `SetUsers` is a process-wide setting
- The legal checklist ([`docs/LEGAL.md`](docs/LEGAL.md), Korean law as of November 2026) is not legal advice and has not been reviewed by a lawyer
- Remaining work is tracked in the issues and milestones

## Installation
- Server (Go): `go get github.com/dj258255/iapkit@v0.1.0`. Changes made after the `v0.1.0` tag (`LockUser`, `Units`, `Entitlements`, the Java version, the network-failure tests) are not in the tag. Use `@main` or a commit if you need them. See [`docs/server.md`](docs/server.md) (Korean)
- App (Flutter): a git dependency. Set `url`, `path: flutter` and `ref` in `pubspec.yaml` ([`flutter/README.md`](flutter/README.md)). It is not published on pub.dev
- App (React Native): not published on npm. Copy the folder or use a `file:` dependency ([`react-native/README.md`](react-native/README.md))
- Server (Java): not published anywhere. Run `./gradlew publishToMavenLocal` locally ([`java/README.md`](java/README.md))

## Documents (Korean)
- [`docs/spec.md`](docs/spec.md): language-independent server spec (HTTP routes, tables, locking, grant rules)
- [`docs/client-spec.md`](docs/client-spec.md): rules for the app-side packages
- [`docs/server.md`](docs/server.md): how to wire the Go server
- [`docs/LEGAL.md`](docs/LEGAL.md): legal checklist (Korea)

## License
Apache License 2.0 ([`LICENSE`](LICENSE)). Dependency licenses are listed in [`docs/licenses.md`](docs/licenses.md) (Korean).
