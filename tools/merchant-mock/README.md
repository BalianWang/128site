# Merchant Mock Worker

Standalone Cloudflare Worker + SQLite Durable Object that mocks the merchant
third-party order API for the hidden test SKU (`MOCK001`). It is intentionally
test-only and must never receive real customer sessions, tokens, cookies,
API keys, or CDK values.

## Scripts

- `pnpm test` — run the Vitest suite in the Workers pool.
- `pnpm test:coverage` — run coverage (Istanbul provider for the Workers pool); line coverage must be >= 90%.
- `pnpm typecheck` — `tsc --noEmit`.
- `pnpm dev` — `wrangler dev --local` (reads `.dev.vars`).
- `pnpm build` — `wrangler deploy --dry-run`.

## Configuration

`wrangler.jsonc` declares the `MerchantMockDO` SQLite migration
(`new_sqlite_classes`, tag `v1`), the production route, and non-secret local
defaults. The committed `MOCK_API_KEY` and `HMAC_PEPPER` values are obvious
`local-test-only-*` placeholders for the local Workers test runtime; they are
not real credentials and must never be reused in production.

Provide real secrets at deploy time with `wrangler secret put MOCK_API_KEY`
and `wrangler secret put HMAC_PEPPER` (or the equivalent CI secret manager);
they override the local `vars`. Never commit real values to
`wrangler.jsonc`, `.dev.vars`, or git history. `.dev.vars` is git-ignored and
is only read by local `wrangler dev` (copy `.dev.vars.example` to start).

When `ENVIRONMENT=production`, the worker fails closed before any route —
including `GET /__health` — if either secret is empty/missing or still uses the
`local-test-only-` placeholder prefix. It returns a fixed `50001` JSON envelope
and never echoes a secret or its value. `ENVIRONMENT=local` intentionally allows
the committed placeholders for tests and local development.

`ENVIRONMENT` is `local` or `production`. The production value disables
dangerous scenario injection. Admin Access settings (`TEAM_DOMAIN`,
`POLICY_AUD`, `ADMIN_EMAILS`, `ADMIN_SERVICE_TOKEN_IDS`) are consumed by the
admin surface added in a later task.

## Data minimization

- The DO schema stores only HMAC fingerprints, presence flags, masked emails,
  and the minimum contract data. Raw tokens, cookies, API keys, and CDK
  secrets are never logged or persisted in plaintext.
- Structured worker logs contain exactly `event`, `request_id`, `route`,
  `status`, and `duration_ms`.
- `request_logs` is rolling-capped at 500 rows; there is no periodic cleanup
  worker.
