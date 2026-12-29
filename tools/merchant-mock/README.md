# Merchant Mock Worker

Standalone Cloudflare Worker + SQLite Durable Object that mocks the merchant
third-party order API for the hidden test SKU (`MOCK001`). It is intentionally
test-only and must never receive real customer sessions, tokens, cookies,
API keys, or CDK values.

## Scripts

- `pnpm test` — run the Vitest suite in the Workers pool.
- `pnpm test:coverage` — run with v8 coverage; line coverage must be >= 90%.
- `pnpm typecheck` — `tsc --noEmit`.
- `pnpm dev` — `wrangler dev --local` (reads `.dev.vars`).
- `pnpm build` — `wrangler deploy --dry-run`.

## Configuration

`wrangler.jsonc` declares the `MerchantMockDO` SQLite migration
(`new_sqlite_classes`, tag `v1`), the production route, and non-secret local
defaults. Real secrets are set with `wrangler secret put MOCK_API_KEY` and
`wrangler secret put HMAC_PEPPER`; they override the local `vars`.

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
