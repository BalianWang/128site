# 128PLUS

128PLUS is a digital goods e-commerce platform. This repository contains the complete
application: the Go backend, the customer storefront, and the admin panel.

## ❤️ Brand Partners (Sponsors)

<table>
<tr>
<td width="180"><a href="https://niub.me"><img src="assets/partners/niub.png" alt="openmodel" width="150"></a></td>
<td> <a href="https://niub.me">NIUB — 数字服务，一站直达(DujiaoNext自营旗舰店)</a> 正在寻找更便捷的 AI 服务、社交账号或数字礼品卡？NIUB（niub.me）专注提供多种虚拟商品与数字服务，让不同类型的数字需求都能在一个站点完成选购。</td>
</tr>
<tr>
<td width="180"><a href="https://t.me/okktrxbot"><img src="assets/partners/okk-bot.png" alt="openmodel" width="150"></a></td>
<td> <a href="https://t.me/okktrxbot">OKK能量-能量租赁 · 转 USDT 省 80%+ 手续费 · 钱包出入账实时监听 · 群聊秒查地址</a> 转 USDT 前先租一笔能量，比直接消耗 TRX 更省手续费。能量谷峰计价制，采用全网智能比价，自动选择最低报价。</td>
</tr>



</table>

## Tech Stack

| Layer | Stack |
| --- | --- |
| Backend | Go 1.26 · Gin · GORM · SQLite / PostgreSQL |
| Auth | JWT (separate admin / user realms) · Casbin RBAC · TOTP 2FA |
| Async | asynq on Redis (optional — the server runs without it) |
| Config | Viper (`config.yml`) |
| Frontend | Vue 3 · Vite · TypeScript · Tailwind CSS v4 · pnpm 10 |
| Admin UI | shadcn-vue / reka-ui |

## Repository Layout

```
.
├── cmd/server/               # entry point; also hosts the `admin` operator subcommands
├── internal/
│   ├── app/                  # composition root
│   │   ├── container/        # dependency-injection container
│   │   ├── httpserver/       # Gin router, route groups, middleware
│   │   └── jobs/             # asynq worker service and consumers
│   ├── bootstrap/            # per-module wiring (adapters.go + wiring.go)
│   ├── modules/              # 35 business modules — one vertical slice per domain
│   ├── workflows/            # use cases that span several modules
│   ├── platform/             # framework-facing infrastructure
│   │   ├── database/gormdb/  # connection, auto-migration
│   │   └── http/             # response envelope, Gin helpers
│   ├── shared/               # dependency-free primitives (money, jsonmap, serial …)
│   ├── authz/                # Casbin RBAC: policy model, built-in role seeds
│   ├── web/                  # SPA embedding and mounting (build-tag gated)
│   ├── architecture/         # architecture guard tests — no production code
│   ├── cache/ config/ constants/ crypto/ i18n/ logger/ queue/ version/
│   └── admincmd/ htmltext/ persistence/ telegramidentity/ testkit/ upstream/
├── frontend/
│   ├── admin/                # admin panel SPA        (dev :5174)
│   └── user/                 # customer storefront SPA (dev :5173)
├── config.yml.example
├── Dockerfile                # single full-stack image
└── .goreleaser.yaml
```

Runtime directories created on first start: `db/` (SQLite), `uploads/`, `logs/`.

## Architecture

A modular monolith. Each domain under `internal/modules/<name>/` is a vertical slice with its
own layers:

| Layer | Holds | May import |
| --- | --- | --- |
| `domain/` | entities, value objects, business invariants | nothing from the other layers |
| `application/` | use cases, port interfaces | `domain`, `contract` |
| `infrastructure/` | GORM stores, gateways, queue adapters | `domain`, `application` ports |
| `transport/` | HTTP handlers, presenters | `application` contracts |
| `contract/` | port interfaces the application layer depends on, and the module's public surface for other modules | — |

**These rules are enforced by tests, not convention.** `internal/architecture/` parses every
import in the tree and fails the build on violations. The main ones:

- `domain` must not reach into `application`, `infrastructure`, or `transport`
- `application` must not import Gin or asynq — no transport libraries in use cases
- only a module's `infrastructure/gormstore` adapter may import GORM
- `transport` depends on application contracts, never on concrete stores
- `internal/shared` stays free of modules, GORM, Gin, and asynq
- `internal/platform` must not depend on business modules

Run them with the rest of the suite: `go test ./internal/architecture/...`

Modules never import each other's internals — they talk through `contract/`, and the wiring
lives in `internal/bootstrap/<module>/`.

### RBAC

Every `/api/v1/admin/...` route passes through Casbin. The permission catalog is generated
from the live route table, but the **built-in roles are hand-maintained** in
`internal/authz/bootstrap.go`. Adding an admin route without adding it to a role seed leaves
that route reachable only by the super admin. `internal/app/httpserver/rbac_coverage_test.go`
checks that every registered route is covered.

## Build Tags

| Tag | Effect |
| --- | --- |
| *(none)* | API only. No SPAs mounted — the default for local development. |
| `fullstack` | Embeds `internal/web/dist/{admin,user}` into the binary via `go:embed`. |
| `release` | Production behavior for outbound URL building. |

`go:embed all:dist/admin all:dist/user` requires **both** directories to exist, so a
`fullstack` build fails outright if the frontends were not built first. A plain `go build`
does not compile `embed_fullstack.go` — after touching `internal/web/`, verify with
`go build -tags release,fullstack ./cmd/server`.

## Run Modes

```bash
./dujiao-next                 # all    — HTTP server + background worker (default)
./dujiao-next -mode api       # HTTP server only
./dujiao-next -mode worker    # background worker only
```

Operator subcommands ship in the same binary, so a container needs no extra tooling:

```bash
./dujiao-next admin list-admins
./dujiao-next admin reset-password
./dujiao-next admin reset-2fa
```

## Frontend Notes

Two independent SPAs, both built with Vite and embedded at release time.

**Mount points.** The storefront is served at `/`; the admin panel at `web.admin_path`
(default `/admin`). `/api`, `/uploads`, `/ready`, and `/health` are reserved prefixes — an unmatched
path under them returns 404 instead of falling through to the SPA shell. Adding a new
top-level backend prefix means updating `reservedPaths` in `internal/web/handler.go`.

**The admin base path is resolved at runtime, not at build time.** Since `web.admin_path` is
configurable, `pnpm run build:fullstack` only injects a `<base href="__DJ_ADMIN_BASE__/">`
placeholder, which the server rewrites on startup. Consequences for admin code:

- native `<a href>` and `window.location` navigation must go through `adminUrl()` in
  `src/utils/adminBase.ts`
- `<router-link :to>` and `router.push()` must **not** — vue-router already carries the base,
  and prefixing again yields `/admin/admin/...`

**Storefront templates.** The customer frontend ships more than one look, selected by the
`storefront_template` site setting (`classic`, `vault`). Template pages live in
`src/templates/<name>/` and fall back to `src/views/` when a page has no template-specific
version; see `src/templates/registry.ts`. Append `?template=vault` to preview one locally.

**i18n.** Both frontends and all API responses are localized — Simplified Chinese, Traditional
Chinese, and English. Do not hard-code user-facing strings on either side.

## Quick Start (Deploy)

### Official one-click installer (Ubuntu / Debian)

On a fresh Ubuntu 22.04+ or Debian 12+ server, download and run the official
interactive installer:

```bash
curl -fsSL https://raw.githubusercontent.com/dujiao-next/dujiao-next/main/scripts/dujiao-next-manager.sh \
  -o /tmp/dujiao-next-manager.sh
sudo bash /tmp/dujiao-next-manager.sh install
```

The installer deploys the release binary with systemd, an isolated local Redis,
Nginx, SQLite, and a Let's Encrypt certificate. After installation, reopen the
management menu with:

```bash
sudo dujiao-next-manager
```

Common automation-friendly commands are also available:

```bash
sudo dujiao-next-manager status
sudo dujiao-next-manager logs app
sudo dujiao-next-manager restart
sudo dujiao-next-manager configure-domain
sudo dujiao-next-manager configure-admin-path
sudo dujiao-next-manager renew-cert
sudo dujiao-next-manager admin-reset-password
sudo dujiao-next-manager admin-reset-2fa
sudo dujiao-next-manager uninstall
```

The first release supports a single non-wildcard domain on Ubuntu/Debian only.
It does not adopt an existing manual installation. If SMTP is skipped, configure
it in the admin panel before enabling email-verification registration. Application
data lives in `/opt/dujiao-next`; installer state is stored in
`/etc/dujiao-next/install-state.json`. TLS failures leave only the ACME challenge
endpoint enabled, and `install` can be rerun after DNS or firewall repair. Safe
uninstall creates and verifies a `0600` recovery archive under
`/var/backups/dujiao-next` before deleting managed data.

### Manual binary installation

Download the latest `dujiao-next_*.tar.gz` from [Releases](https://github.com/dujiao-next/dujiao-next/releases):

```bash
tar -xzf dujiao-next_*.tar.gz
cp config.yml.example config.yml
# Set distinct app.secret_key, jwt.secret and user_jwt.secret values and choose web.admin_path.
./dujiao-next check-config -c config.yml && ./dujiao-next -c config.yml
```

Full instructions: https://dujiao-next.com/deploy/

Or with Docker:

```bash
docker run -d -p 8080:8080 -v $PWD/config.yml:/app/config.yml:ro dujiaonext/dujiao-next:latest
```

## Quick Start (Develop)

Run the backend and the two frontends separately for hot reload:

```bash
go mod tidy && go run ./cmd/server   # :8080 — API only, no SPAs mounted

cd frontend/user  && pnpm install && pnpm run dev   # :5173
cd frontend/admin && pnpm install && pnpm run dev   # :5174
```

Both dev servers proxy `/api`, `/uploads`, `/sitemap.xml`, and `/robots.txt` to
`localhost:8080`. In production everything is same-origin, so these proxies are a
development-only concern.

> Use `pnpm` via corepack. `pnpm --dir X` does not read the `packageManager` field of the
> target directory and will pick the wrong version — `cd` into the package first.

## Building the Full-Stack Binary

```bash
goreleaser build --snapshot --single-target --clean
```

This builds both frontends, embeds them, and compiles with `-tags fullstack` — the same path
CI uses for releases. The manual equivalent:

```bash
(cd frontend/admin && pnpm run build:fullstack)   # injects the <base> placeholder
(cd frontend/user  && pnpm run build)
rm -rf internal/web/dist && mkdir -p internal/web/dist
cp -r frontend/admin/dist internal/web/dist/admin
cp -r frontend/user/dist  internal/web/dist/user
go build -tags release,fullstack -o dujiao-next ./cmd/server
```

Note that admin uses `build:fullstack`, not `build`. Plain `build` produces a bundle pinned to
`/`, which silently breaks a custom `web.admin_path`.

## Testing

```bash
go test ./...                              # full suite
go test ./internal/architecture/...        # dependency and layering guards
go test ./internal/modules/order/...       # one module

cd frontend/user  && pnpm run build        # includes vue-tsc type checking
cd frontend/admin && pnpm run build
```

### Deployment checks

Run the candidate binary with `check-config -c config.yml` under the service account
with the same working directory, environment and `-mode` as the running service.
For Docker, override the image command with `./dujiao-next check-config -c /app/config.yml`
using the same mounts and environment before replacing a container. A nonzero exit stops
the deployment. Only invoke this command on releases with the preflight protocol.
Older binaries can interpret unknown commands as normal startup. The built-in updater
and installation manager check the protocol before execution. The manager uses the
generated systemd unit’s file-only configuration. If you add environment overrides,
run preflight under that same environment before restarting.
Preflight does not connect to the database, Redis or merchant services.
The API-only mode permits a disabled queue. The default and worker modes require it.

Same-origin deployments can omit `cors`. For credentialed cross-origin requests set
`cors.allowed_origins` to an explicit list such as `["https://shop.example.com"]`
and enable `cors.allow_credentials`. Omit default ports (80 for HTTP, 443 for HTTPS).
Keep recharge pages and their API on the same origin through the reverse proxy. A wildcard only works on its own with credentials
disabled. Keep request authentication and CSRF checks enabled.

The two probes have deliberately different jobs — do not swap them:

- `GET /health` is **liveness**: it answers only "the process is alive and the HTTP loop is
  turning". It touches no external dependency (database, Redis, queue, merchant APIs), so it
  is the only probe allowed to drive a restart. Its machine consumer is the container
  healthcheck. The systemd unit the manager script installs runs the binary as `Type=simple`
  with `Restart=always` and no `WatchdogSec`, so on that path the restart signal is process
  exit — it does not poll `/health`; `/ready` is used there only for startup wait and
  post-deploy verification (`probe_ready`).
- `GET /ready` is **readiness**: it answers "can this instance serve requests correctly right
  now". The primary database is a hard dependency — unavailable returns `503`. On SQLite the
  ping goes through the dedicated read-only pool (`gormdb.ProbeConn`, WAL reads do not block
  the single write connection), so a long transaction holding the writer cannot turn the probe
  into a false `503`; the trade-off is that it reports "database reachable", not "writer
  idle". PostgreSQL and in-memory databases fall back to the primary pool.
  Redis is **not** a hard dependency: the rate limiter fails open onto in-process counters when
  Redis is missing or erroring, so a Redis outage still returns `200` with
  `"degraded": ["redis"]` and a throttled warn log. Only the flows that own a Redis-backed
  gate (GPT recharge sale gate, Google OAuth redirect intent) refuse on their own; the
  site-level request path does not. A `503` therefore means "take this instance out of
  rotation and alert"; it must never be wired to a restart, and it is not used as a
  reverse-proxy upstream check (pulling traffic would surface as 502).

Both probes answer within a second or two — every dependency ping runs under its own
deadline (1s per dependency, 2s for the whole probe), and an already-exhausted budget is
recorded as `timeout` without contacting the dependency again.

### `/ready` response contract

Consumers are deploy scripts, CI smoke tests and uptime monitors, so this shape is frozen:
fields are only ever added, never removed, and existing names/values keep their meaning.

| field | type | meaning |
|---|---|---|
| `status` | string | `ready` (HTTP 200) or `unavailable` (HTTP 503) |
| `checks` | array | per dependency: `name`, `ok`, `required`, optional `detail` (`timeout` / `unavailable` — deliberately coarse, never raw errors) |
| `degraded` | array | names of non-required dependencies that are failing; `[]` when none (never `null`) |

`name` is currently `database` (the primary database, internally `gormdb`) and `redis`;
`redis` is omitted entirely when Redis is not configured. Consumers must walk `checks` by
name, never by length or index. A contract test (`internal/app/probe`) locks this shape.

### Deployment manifest and healthcheck

`docker-compose.yml.example` in the repository root is the single source of truth for the app
container (`/health`-based liveness, restart policy, limits, security options). Render it with
the current image tag when deploying:

```bash
sed 's/${APP_IMAGE_TAG}/<short-sha>/' docker-compose.yml.example > /opt/dujiao-next/docker-compose.yml
```

`healthcheck` must stay on `/health` (never `/ready`), with
`interval 30s / timeout 5s / retries 3 / start_period 60s`; `start_period` covers cold start
plus database migration/bootstrap, so slow migrations are not counted against `retries`.
Secrets never appear in the manifest — the app reads `./config.yml`, Redis reads
`./redis/redis.conf`.

### Deployment pre-flight and daily backups

Two small host scripts guard the data, both live in `scripts/` and are expected at
`/opt/dujiao-next/scripts/` on the host (re-copy them whenever they change):

- `verify-deploy-state.sh <root>` — run **before** switching the image tag. It resolves the
  effective compose (`docker compose config`), refuses to continue unless `app` has a bind
  mount for `/app/db` pointing at `<root>/data/db`, refuses when `dujiao.db` is missing or
  unreadable, and refuses when `orders` / `products` / `payment_channels` dropped below the
  baseline it recorded on the last successful run (`<root>/backups/deploy-baseline.json`).
  Every refusal is a non-zero exit — the deploy must stop there.
- `backup-sqlite-daily.sh <root>` — one online backup (`sqlite3.Connection.backup`, the app
  keeps serving) to `<root>/backups/daily/dujiao-YYYYMMDD.db`, then `PRAGMA integrity_check`;
  failure exits non-zero and removes the partial file. The newest 7 files are kept
  (`KEEP_DAYS` at the top of the script). Installed as a systemd timer from
  `scripts/systemd/dujiao-next-backup.{service,timer}` (daily 03:30, `Persistent=true`):

  ```bash
  sudo install -m 0644 scripts/systemd/dujiao-next-backup.service scripts/systemd/dujiao-next-backup.timer /etc/systemd/system/
  sudo systemctl daemon-reload && sudo systemctl enable --now dujiao-next-backup.timer
  systemctl list-timers dujiao-next-backup.timer     # next run
  ```

  Restore (stop the app first, then swap the files back and start it):

  ```bash
  cd /opt/dujiao-next && docker compose stop app
  cp backups/daily/dujiao-YYYYMMDD.db data/db/dujiao.db
  rm -f data/db/dujiao.db-wal data/db/dujiao.db-shm
  docker compose start app
  ```

### Ops: reading degraded state

There is no metrics subsystem; degraded and unavailable states surface as throttled structured
warnings (at most one per minute each), so grep the app log for:

- `readiness_redis_degraded` — Redis unreachable while the site is still serving
  (`impact: rate limit falls back to in-process counters`);
- `readiness_database_unavailable` — primary database unreachable, `/ready` is returning 503;
- `rate_limit_redis_fallback` — the rate limiter switched to its in-process fallback.

Self-update preflights the candidate before swapping.
A configuration or database initialization failure can restore the previous binary only
when matching upgrade metadata proves migration has not begun. Once migration starts,
inspect the database state before any manual rollback. Configuration failures exit with
code 78 when no restore occurs. Correct the configuration and restart the service.

## Notes on Data Access

SQLite runs with `MaxOpenConns=1`. A store opens a transaction through
`WithinTransaction(func(tx contract.Transaction) error)`, and every query inside the closure
must go through that `tx` handle or a store bound to it via `WithTx(tx)`. Reaching for the
global DB handle instead asks for a second connection that will never be granted, deadlocking
the process — including indirectly, by calling a service that queries on its own. Read any
settings you need *before* opening the transaction, and keep outbound HTTP calls (payment
gateways and the like) outside it.

## Online Documentation

- https://dujiao-next.com
