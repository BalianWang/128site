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

- This mock must not receive real customer sessions, tokens, cookies, API
  keys, CDK values, or other production data. Its persistence is intended
  for contract replay and idempotency testing with synthetic values only.
- Test fake emails and CDK values are persisted where the merchant contract
  requires echo/replay: `orders.email`, `orders.card_key`, claim records, and
  idempotency snapshots (`first_response_json`). The admin console and
  masked export render them through `email_masked`/`card_key_masked`;
  plaintext export requires explicit confirmation and an `export_reveal`
  audit row.
- Raw access/session tokens, Cookie values, and API keys are never logged.
  Tokens and API keys are represented by HMAC/SHA-256 fingerprints or prefix
  digests; `request_logs`, Worker access logs, and rejected-admin summaries do
  not contain request bodies, JWTs, Cookies, API keys, CDKs, or full merchant
  emails. Successful order audit snapshots use masked email and CDK fields.
- `admin_actions.actor` is the controlled audit identity required by design
  §7.6: the verified Access email, Service Token ID/common name, or the fixed
  non-PII scenario-guard label `merchant-mock-worker`. The local-only
  development bypass uses the fixed label `local-admin` and is unavailable
  in production. This column is for attribution and is not an access-log
  field.
- Worker structured access logs for authenticated admin requests store only
  the domain-separated HMAC-SHA256 `actor_hash` (`mock:admin-actor:v1:`) and
  `request_id`; they never include the raw admin email, JWT, Cookie, API key,
  or CDK. The admin console may display the current verified operator to that
  operator. Merchant `request_logs` follows the design §7.5 whitelist and has
  no admin `actor`/`actor_hash` column; merchant credentials are represented
  only by the existing fingerprint/hash metadata where applicable.
- Rejected authenticated admin writes are recorded in `admin_actions` with
  `result='rejected'` and a bounded summary containing only the error code
  and optional stable validation key. The newest 100 rejected rows are kept;
  successful and forced action history is retained according to the reset
  audit settings.
- Non-admin Worker access logs contain the five base fields `event`,
  `request_id`, `route`, `status`, and `duration_ms`; authenticated admin
  requests additionally include `actor_hash`.
- Edge rejections handled before the Durable Object (for example missing API
  key, invalid JSON body size/content type, or Access failure) are visible in
  Worker access logs but are not inserted into `request_logs`. Admin API
  requests use `admin_actions` rather than `request_logs`. The DO
  `request_logs` table records authenticated merchant create/query
  requests that reach merchant route handling, including merchant business
  validation failures; it is rolling-capped at 500 rows and has no periodic
  cleanup worker.
