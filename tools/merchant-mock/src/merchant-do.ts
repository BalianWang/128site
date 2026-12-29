import { DurableObject } from "cloudflare:workers";
import type { Env } from "./worker";
import { hmacHex } from "./redact";
import {
  categoryForCode,
  createRejectionFor,
  derivePlanType,
  errorMessage,
  formatBeijingTime,
  generateOrderNo,
  HMAC_DOMAINS,
  httpStatusFor,
  maskEmail,
  nextStateVersion,
  normalizeRequestHash,
  ORDER_TYPE_CARD_KEY,
  parseJsonColumn,
  parseScenarioQueue,
  scenarioFromCdk,
  sha256Hex,
  validateCreateBody,
  validateIdempotencyKey,
  validateQueryBody,
} from "./contract";
import type {
  QueryStateFields,
  QueryStatePatch,
  ScenarioSelection,
} from "./contract";

export const SCHEMA_VERSION = 1;
export const REQUEST_LOG_LIMIT = 500;

const DIRECT_PATH = "/api/v1/third-party/orders/direct";
const QUERY_PATH = "/api/v1/third-party/orders/query";

/** Orders that never advance again via normal polling queries. */
const TERMINAL_ORDER_STATUSES = new Set(["success", "failed"]);

/**
 * Raw `orders` row selected by the query handler. Column names are the
 * physical snake_case names; `step_index`/`state_version`/`manual_override`
 * are used for the advancement rule but are not part of the merchant-facing
 * response (see design §8.2).
 */
type QueryOrderRow = {
  order_no: string;
  order_type: string;
  country: string | null;
  plan_type: string | null;
  card_key: string | null;
  email: string | null;
  pay_link: string | null;
  payment_amount: string | null;
  payment_currency: string | null;
  is_subscription_cancelled: number;
  retry_batch_no: string | null;
  retry_attempt: number;
  status: string;
  failure_reason: string | null;
  payment_confirmed: number;
  verification_state: string | null;
  verification_reason: string | null;
  payment_result_json: string | null;
  finished_at: string | null;
  created_at: string;
  updated_at: string;
  step_index: number;
  state_version: number;
  manual_override: number;
};

const QUERY_SELECT_COLUMNS = `
  order_no, order_type, country, plan_type, card_key, email, pay_link,
  payment_amount, payment_currency, is_subscription_cancelled,
  retry_batch_no, retry_attempt, status, failure_reason,
  payment_confirmed, verification_state, verification_reason,
  payment_result_json, finished_at, created_at, updated_at,
  step_index, state_version, manual_override
`;

/** Map a physical order row to the §8.2 query response shape. */
function serializeQueryOrder(row: QueryOrderRow): Record<string, unknown> {
  return {
    order_no: row.order_no,
    order_type: row.order_type,
    country: row.country,
    plan_type: row.plan_type,
    card_key: row.card_key,
    email: row.email,
    pay_link: row.pay_link,
    payment_amount: row.payment_amount,
    payment_currency: row.payment_currency,
    is_subscription_cancelled: Number(row.is_subscription_cancelled) === 1,
    retry_batch_no: row.retry_batch_no,
    retry_attempt: Number(row.retry_attempt),
    status: row.status,
    failure_reason: row.failure_reason,
    payment_confirmed: Number(row.payment_confirmed) === 1,
    // The physical column is `verification_state`; the merchant contract
    // exposes it as `subscription_verification_state`. The stored value is
    // returned verbatim (including the scenario-only `succeeded` marker);
    // local Go clients decide whether a value is trusted.
    subscription_verification_state: row.verification_state,
    subscription_verification_reason: row.verification_reason,
    payment_result: parseJsonColumn(row.payment_result_json),
    finished_at: formatBeijingTime(row.finished_at),
    created_at: formatBeijingTime(row.created_at),
    updated_at: formatBeijingTime(row.updated_at),
  };
}

function queryStateFields(row: QueryOrderRow): QueryStateFields {
  return {
    status: row.status,
    verificationState: row.verification_state,
    verificationReason: row.verification_reason,
    paymentConfirmed: Number(row.payment_confirmed),
    manualOverride: Number(row.manual_override),
    finishedAt: row.finished_at,
  };
}

/**
 * v1 schema. Every statement is idempotent so a DO that was created by an
 * earlier revision, or a cold start after a deploy, converges safely.
 */
const SCHEMA_STATEMENTS: readonly string[] = [
  `CREATE TABLE IF NOT EXISTS mock_meta (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
  )`,

  `CREATE TABLE IF NOT EXISTS mock_config (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    default_scenario TEXT NOT NULL DEFAULT 'manual',
    next_scenario_queue TEXT NOT NULL DEFAULT '[]',
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
  )`,

  `CREATE TABLE IF NOT EXISTS orders (
    order_no TEXT PRIMARY KEY,
    idempotency_key TEXT,
    request_hash TEXT,
    order_type TEXT NOT NULL CHECK (order_type = 'card_key'),
    card_key TEXT,
    plan_type TEXT CHECK (plan_type IN ('plus', 'pro5', 'pro20', 'pro50', 'mock001')),
    email TEXT,
    email_masked TEXT,
    account_id_hmac TEXT,
    access_token_hmac TEXT,
    session_token_hmac TEXT,
    token_field_names TEXT,
    token_meta_json TEXT,
    country TEXT,
    pay_link TEXT,
    payment_amount TEXT,
    payment_currency TEXT NOT NULL DEFAULT 'USD',
    is_subscription_cancelled INTEGER NOT NULL DEFAULT 0 CHECK (is_subscription_cancelled IN (0, 1)),
    status TEXT NOT NULL CHECK (status IN ('pending', 'processing', 'checking', 'pending_verification', 'success', 'failed')),
    payment_confirmed INTEGER NOT NULL DEFAULT 0 CHECK (payment_confirmed IN (0, 1)),
    verification_state TEXT CHECK (verification_state IS NULL OR verification_state IN ('pending', 'checking', 'needs_attention', 'succeeded', 'failed')),
    verification_reason TEXT,
    failure_reason TEXT,
    payment_result_json TEXT,
    scenario TEXT,
    scenario_params_json TEXT,
    step_index INTEGER NOT NULL DEFAULT 0,
    manual_override INTEGER NOT NULL DEFAULT 0 CHECK (manual_override IN (0, 1)),
    retry_batch_no TEXT,
    retry_attempt INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    finished_at TEXT,
    state_version INTEGER NOT NULL DEFAULT 0
  )`,

  `CREATE TABLE IF NOT EXISTS idempotency_records (
    api_key_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    order_no TEXT NOT NULL,
    first_status_code INTEGER NOT NULL,
    first_response_json TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (api_key_id, idempotency_key)
  )`,

  `CREATE TABLE IF NOT EXISTS cdk_claims (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    card_key TEXT NOT NULL,
    order_no TEXT,
    claimed_at TEXT NOT NULL,
    released_at TEXT
  )`,
  `CREATE UNIQUE INDEX IF NOT EXISTS idx_cdk_active
    ON cdk_claims (card_key)
    WHERE released_at IS NULL`,

  `CREATE TABLE IF NOT EXISTS request_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT,
    route_name TEXT,
    http_status INTEGER,
    biz_code INTEGER,
    duration_ms INTEGER,
    order_no TEXT,
    order_count INTEGER,
    first_order_no TEXT,
    order_nos_hash TEXT,
    scenario TEXT,
    step_index INTEGER,
    error_category TEXT,
    created_at TEXT NOT NULL
  )`,
  `CREATE INDEX IF NOT EXISTS idx_request_logs_created_at
    ON request_logs (created_at)`,
  `CREATE INDEX IF NOT EXISTS idx_request_logs_order_no
    ON request_logs (order_no)`,

  `CREATE TABLE IF NOT EXISTS admin_actions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    action TEXT NOT NULL,
    actor TEXT NOT NULL,
    request_id TEXT,
    order_no TEXT,
    before_json TEXT,
    after_json TEXT,
    result TEXT,
    at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
  )`,
];

export type PragmaColumn = {
  cid: number;
  name: string;
  type: string;
  notnull: number;
  dflt_value: string | number | null;
  pk: number;
};

export interface SchemaIndex {
  table: string;
  name: string;
  unique: boolean;
  partial: boolean;
  sql: string | null;
}

export interface SchemaInfo {
  schema_version: number;
  tables: string[];
  columns: Record<string, PragmaColumn[]>;
  indexes: SchemaIndex[];
}

export interface RequestLogInput {
  requestId: string;
  routeName: string;
  httpStatus: number;
  bizCode: number;
  durationMs: number;
  orderNo?: string | null;
  orderCount?: number | null;
  firstOrderNo?: string | null;
  orderNosHash?: string | null;
  scenario?: string | null;
  stepIndex?: number | null;
  errorCategory?: string | null;
}

/** Internal result of a create/query handler. The DO serializes `body`. */
interface RouteOutcome {
  status: number;
  code: number;
  message: string;
  data: unknown;
  headers?: Record<string, string>;
  orderNo?: string | null;
  firstOrderNo?: string | null;
  orderCount?: number | null;
  orderNosHash?: string | null;
  scenario?: string | null;
  errorCategory?: string | null;
}

interface CreateTxResult {
  status: number;
  code: number;
  message: string;
  data: unknown;
  headers?: Record<string, string>;
  orderNo: string | null;
  scenario: string | null;
  errorCategory: string | null;
}

function routeNameFromPath(pathname: string): string {
  if (pathname === DIRECT_PATH) return "create";
  if (pathname === QUERY_PATH) return "query";
  return "unknown";
}

function jsonResponse(
  status: number,
  body: unknown,
  extraHeaders: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "content-type": "application/json; charset=utf-8",
      ...extraHeaders,
    },
  });
}

/**
 * Single-instance SQLite-backed merchant mock. The production instance is
 * obtained with `idFromName("global")`.
 */
export class MerchantMockDO extends DurableObject<Env> {
  private readonly ready: Promise<void>;

  constructor(state: DurableObjectState, env: Env) {
    super(state, env);
    this.ready = state.blockConcurrencyWhile(async () => {
      this.ensureSchema();
    });
  }

  /**
   * Create every v1 table/index and record the schema version. Safe to call
   * repeatedly (the constructor and tests call it).
   */
  ensureSchema(): SchemaInfo {
    const sql = this.ctx.storage.sql;
    for (const statement of SCHEMA_STATEMENTS) {
      sql.exec(statement);
    }
    sql.exec(
      `INSERT OR IGNORE INTO mock_meta (key, value) VALUES ('schema_version', ?)`,
      String(SCHEMA_VERSION),
    );
    sql.exec(
      `INSERT OR IGNORE INTO mock_config (id) VALUES (1)`,
    );

    const tableRows = sql
      .exec<{ name: string }>(
        `SELECT name FROM sqlite_master
         WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
         ORDER BY name`,
      )
      .toArray();
    const tables = tableRows.map((row) => row.name);

    const columns: Record<string, PragmaColumn[]> = {};
    const indexes: SchemaIndex[] = [];

    for (const table of tables) {
      columns[table] = sql
        .exec<PragmaColumn>(`PRAGMA table_info("${table}")`)
        .toArray();

      const indexRows = sql
        .exec<{
          seq: number;
          name: string;
          unique: number;
          origin: string;
          partial: number;
        }>(`PRAGMA index_list("${table}")`)
        .toArray();

      for (const index of indexRows) {
        const master = sql
          .exec<{ sql: string | null }>(
            `SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?`,
            index.name,
          )
          .toArray();
        indexes.push({
          table,
          name: index.name,
          unique: index.unique === 1,
          partial: index.partial === 1,
          sql: master[0]?.sql ?? null,
        });
      }
    }

    return { schema_version: SCHEMA_VERSION, tables, columns, indexes };
  }

  /** Delete oldest request logs beyond `limit` (newest rows are kept). */
  private deleteExcessLogs(limit: number): void {
    this.ctx.storage.sql.exec(
      `DELETE FROM request_logs
       WHERE id NOT IN (
         SELECT id FROM request_logs
         ORDER BY created_at DESC, id DESC
         LIMIT ?
       )`,
      limit,
    );
  }

  appendRequestLog(input: RequestLogInput): void {
    this.ctx.storage.transactionSync(() => {
      this.ctx.storage.sql.exec(
        `INSERT INTO request_logs
           (request_id, route_name, http_status, biz_code, duration_ms,
            order_no, order_count, first_order_no, order_nos_hash,
            scenario, step_index, error_category, created_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
        input.requestId,
        input.routeName,
        input.httpStatus,
        input.bizCode,
        input.durationMs,
        input.orderNo ?? null,
        input.orderCount ?? null,
        input.firstOrderNo ?? null,
        input.orderNosHash ?? null,
        input.scenario ?? null,
        input.stepIndex ?? null,
        input.errorCategory ?? null,
        new Date().toISOString(),
      );
      this.deleteExcessLogs(REQUEST_LOG_LIMIT);
    });
  }

  /** Prune logs and return the remaining row count. */
  pruneRequestLogs(limit: number = REQUEST_LOG_LIMIT): number {
    return this.ctx.storage.transactionSync(() => {
      this.deleteExcessLogs(limit);
      const row = this.ctx.storage.sql
        .exec<{ n: number }>(`SELECT COUNT(*) AS n FROM request_logs`)
        .toArray()[0];
      return row?.n ?? 0;
    });
  }

  /**
   * Test/ops helper: run one SQL statement and return its rows. The DO owns
   * the schema and this is used by contract tests to inspect persisted
   * state and arm the one-shot scenario queue. It is not part of the HTTP API.
   */
  execSql(
    sql: string,
    ...params: unknown[]
  ): Record<string, unknown>[] {
    return this.ctx.storage.sql
      .exec(sql, ...params)
      .toArray() as Record<string, unknown>[];
  }

  private validationFailure(code: number): RouteOutcome {
    return {
      status: httpStatusFor(code),
      code,
      message: errorMessage(code),
      data: null,
      errorCategory: categoryForCode(code),
    };
  }

  /**
   * Create-order handling. All async work (body parse, JCS hash, HMACs) is
   * awaited before the single synchronous business transaction. Inside that
   * transaction we perform idempotency lookup, one-shot scenario selection,
   * CDK occupancy and the order/idempotency/claim writes atomically.
   */
  private async handleCreate(request: Request): Promise<RouteOutcome> {
    const cookieHeader = request.headers.get("cookie");

    let text: string;
    try {
      text = await request.text();
    } catch {
      return this.validationFailure(42200);
    }

    let parsed: unknown;
    try {
      parsed = text.length > 0 ? JSON.parse(text) : null;
    } catch {
      return this.validationFailure(42200);
    }

    const idempotency = validateIdempotencyKey(
      request.headers.get("idempotency-key"),
    );
    if (!idempotency.ok) return this.validationFailure(42200);

    const validation = validateCreateBody(parsed, {
      cookieHeader,
    });
    if (!validation.ok) {
      return this.validationFailure(validation.code);
    }
    const input = validation.value;

    // HMAC/SHA work happens outside the SQLite transaction (no await inside
    // transactionSync). The API-key id is a digest prefix of the configured
    // key and is not the raw key.
    const [requestHash, apiKeyDigest, accessHmac, sessionHmac, accountHmac] =
      await Promise.all([
        normalizeRequestHash(parsed),
        sha256Hex(this.env.MOCK_API_KEY ?? ""),
        hmacHex(
          this.env.HMAC_PEPPER ?? "",
          HMAC_DOMAINS.token,
          input.accessToken,
        ),
        hmacHex(
          this.env.HMAC_PEPPER ?? "",
          HMAC_DOMAINS.token,
          input.sessionToken,
        ),
        hmacHex(
          this.env.HMAC_PEPPER ?? "",
          HMAC_DOMAINS.account,
          input.accountId,
        ),
      ]);
    const apiKeyId = apiKeyDigest.slice(0, 16);

    const now = new Date().toISOString();
    const result = this.ctx.storage.transactionSync<CreateTxResult>(() => {
      const sql = this.ctx.storage.sql;

      // 1. Idempotency replay. A hit returns the stored first response without
      //    consuming the scenario queue or advancing any step.
      if (idempotency.key) {
        const existing = sql
          .exec<{
            request_hash: string;
            order_no: string;
            first_status_code: number;
            first_response_json: string;
          }>(
            `SELECT request_hash, order_no, first_status_code,
                    first_response_json
             FROM idempotency_records
             WHERE api_key_id = ? AND idempotency_key = ?`,
            apiKeyId,
            idempotency.key,
          )
          .toArray()[0];

        if (existing) {
          if (existing.request_hash !== requestHash) {
            return {
              status: 409,
              code: 40904,
              message: errorMessage(40904),
              data: null,
              orderNo: existing.order_no,
              scenario: null,
              errorCategory: categoryForCode(40904),
            };
          }
          // `first_response_json` is the complete original HTTP envelope;
          // replay it as the `data` payload of a fresh 200 response.
          const firstEnvelope = JSON.parse(
            existing.first_response_json,
          ) as { code: number; message: string; data: unknown };
          return {
            status: 200,
            code: firstEnvelope.code,
            message: firstEnvelope.message,
            data: firstEnvelope.data,
            orderNo: existing.order_no,
            scenario: null,
            errorCategory: null,
          };
        }
      }

      // 2. One-shot scenario selection. The management queue is consumed
      //    atomically with the order write; CDK markers are the fallback and
      //    the configured default is the final fallback.
      const config = sql
        .exec<{ default_scenario: string; next_scenario_queue: string }>(
          `SELECT default_scenario, next_scenario_queue
           FROM mock_config WHERE id = 1`,
        )
        .toArray()[0];
      const queue = parseScenarioQueue(
        config?.next_scenario_queue ?? "[]",
      );

      let selection: ScenarioSelection;
      if (queue.length > 0) {
        const entry = queue.shift() as (typeof queue)[number];
        sql.exec(
          `UPDATE mock_config
           SET next_scenario_queue = ?
           WHERE id = 1`,
          JSON.stringify(queue),
        );
        selection = {
          name: entry.scenario,
          params: entry.params,
          source: "queue",
        };
      } else {
        selection =
          scenarioFromCdk(input.cardKey) ?? {
            name: config?.default_scenario || "manual",
            params: {},
            source: "default",
          };
      }

      // 3. Scenario-driven create rejection. The consumed queue entry stays
      //    consumed (one-shot) and no order/idempotency/CDK row is written.
      const scenarioRejection = createRejectionFor(selection);
      if (scenarioRejection) {
        return {
          status: scenarioRejection.httpStatus,
          code: scenarioRejection.code,
          message: scenarioRejection.message,
          data: null,
          headers:
            scenarioRejection.retryAfterSeconds !== undefined
              ? {
                  "retry-after": String(
                    scenarioRejection.retryAfterSeconds,
                  ),
                }
              : undefined,
          orderNo: null,
          scenario: selection.name,
          errorCategory: scenarioRejection.category,
        };
      }

      // 4. CDK plan derivation / unknown prefix.
      const planType = derivePlanType(input.cardKey);
      if (!planType) {
        const code = 40402;
        return {
          status: httpStatusFor(code),
          code,
          message: errorMessage(code),
          data: null,
          orderNo: null,
          scenario: selection.name,
          errorCategory: categoryForCode(code),
        };
      }

      // 5. Active CDK claim conflict. The partial unique index is the
      //    concurrency authority; the pre-check gives a stable 40902.
      const activeClaim = sql
        .exec<{ n: number }>(
          `SELECT 1 AS n
           FROM cdk_claims
           WHERE card_key = ? AND released_at IS NULL
           LIMIT 1`,
          input.cardKey,
        )
        .toArray()[0];
      if (activeClaim) {
        const code = 40902;
        return {
          status: httpStatusFor(code),
          code,
          message: errorMessage(code),
          data: null,
          orderNo: null,
          scenario: selection.name,
          errorCategory: categoryForCode(code),
        };
      }

      // 6. Persist claim, order and the first-response snapshot in one tx.
      const orderNo = generateOrderNo();
      const emailMasked = maskEmail(input.email);
      const tokenFieldNamesJson = JSON.stringify(input.tokenFieldNames);
      const tokenMetaJson = JSON.stringify({
        hmac_version: "v1",
        has_access_token: true,
        has_session_token: true,
        access_token_hmac: accessHmac,
        session_token_hmac: sessionHmac,
        token_field_names: input.tokenFieldNames,
      });
      const scenarioParamsJson = JSON.stringify(selection.params ?? {});

      const responseData = {
        order_no: orderNo,
        card_key: input.cardKey,
        order_type: ORDER_TYPE_CARD_KEY,
        plan_type: planType,
        email: input.email,
        status: "pending" as const,
        message:
          "下单成功，订单已进入队列，请轮询查询最终结果",
      };
      const firstResponseJson = JSON.stringify({
        code: 0,
        message: "success",
        data: responseData,
      });

      sql.exec(
        `INSERT INTO cdk_claims (card_key, order_no, claimed_at)
         VALUES (?, ?, ?)`,
        input.cardKey,
        orderNo,
        now,
      );

      sql.exec(
        `INSERT INTO orders (
           order_no, idempotency_key, request_hash, order_type, card_key,
           plan_type, email, email_masked, account_id_hmac,
           access_token_hmac, session_token_hmac, token_field_names,
           token_meta_json, country, pay_link, payment_amount,
           payment_currency, is_subscription_cancelled, status,
           payment_confirmed, verification_state, verification_reason,
           failure_reason, payment_result_json, scenario,
           scenario_params_json, step_index, manual_override,
           retry_batch_no, retry_attempt, created_at, updated_at,
           finished_at, state_version
         ) VALUES (
           ?, ?, ?, 'card_key', ?, ?, ?, ?, ?, ?, ?, ?, ?,
           NULL, NULL, NULL, 'USD', 0, 'pending', 0,
           NULL, NULL, NULL, NULL, ?, ?, 0, 0, ?, 1, ?, ?, NULL, 0
         )`,
        orderNo,
        idempotency.key,
        requestHash,
        input.cardKey,
        planType,
        input.email,
        emailMasked,
        accountHmac,
        accessHmac,
        sessionHmac,
        tokenFieldNamesJson,
        tokenMetaJson,
        selection.name,
        scenarioParamsJson,
        orderNo,
        now,
        now,
      );

      if (idempotency.key) {
        sql.exec(
          `INSERT INTO idempotency_records (
             api_key_id, idempotency_key, request_hash, order_no,
             first_status_code, first_response_json, created_at
           ) VALUES (?, ?, ?, ?, 201, ?, ?)`,
          apiKeyId,
          idempotency.key,
          requestHash,
          orderNo,
          firstResponseJson,
          now,
        );
      }

      return {
        status: 201,
        code: 0,
        message: "success",
        data: responseData,
        orderNo,
        scenario: selection.name,
        errorCategory: null,
      };
    });

    return result;
  }

  /**
   * Query endpoint (design §8.2).
   *
   * - A scalar `order_no` returns one object; a missing order is 40403.
   * - An array returns positional records: missing UUIDs are skipped,
   *   duplicates are retained, and an all-missing batch is `[]` with 200.
   * - Within one HTTP request each distinct UUID advances `step_index` and
   *   `updated_at` at most once; duplicate positions reuse one snapshot.
   * - Terminal orders (`success`/`failed`) keep their status, finished time
   *   and `state_version` stable on repeat queries; the query counter still
   *   advances. `state_version` is unchanged by pure step advancement and is
   *   only bumped when a key state field changes (the actual transition
   *   writer is the Task 4 scenario evaluator / Task 5 admin API).
   *
   * The request hash is async and computed before the synchronous
   * transaction; no `await` happens inside `transactionSync`.
   */
  private async handleQuery(request: Request): Promise<RouteOutcome> {
    let text: string;
    try {
      text = await request.text();
    } catch {
      return this.validationFailure(42200);
    }

    let parsed: unknown;
    try {
      parsed = text.length > 0 ? JSON.parse(text) : null;
    } catch {
      return this.validationFailure(42200);
    }

    const validation = validateQueryBody(parsed);
    if (!validation.ok) {
      return this.validationFailure(42200);
    }

    const { mode, orderNos } = validation.value;

    // Hash the raw normalized input including duplicates. The digest is a
    // summary column only; request bodies are never persisted.
    const orderNosHash = await normalizeRequestHash(orderNos);
    const now = new Date().toISOString();

    interface QueryTxResult {
      rows: Map<string, QueryOrderRow>;
    }

    const { rows } = this.ctx.storage.transactionSync<QueryTxResult>(() => {
      const sql = this.ctx.storage.sql;
      const found = new Map<string, QueryOrderRow>();

      // `Set` keeps the first occurrence; duplicates advance once while the
      // assembly below still emits one record per request position.
      for (const orderNo of new Set(orderNos)) {
        const row = sql
          .exec<QueryOrderRow>(
            `SELECT ${QUERY_SELECT_COLUMNS}
             FROM orders
             WHERE order_no = ?`,
            orderNo,
          )
          .toArray()[0];

        if (!row) continue;

        // Every successful query counts as a query step, including repeats
        // of a terminal order (design §7.1/§8.2). A terminal repeat does not
        // change status/finished_at/state_version; only step_index and
        // updated_at move. The only terminal-field write here is the
        // defensive first-finalization stamp for a terminal row that is
        // still missing finished_at (the normal transition writer in
        // Task 4/5 sets it atomically with the status).
        const nextStepIndex = Number(row.step_index) + 1;
        const patch: QueryStatePatch = {
          stepIndex: nextStepIndex,
          updatedAt: now,
        };
        if (
          TERMINAL_ORDER_STATUSES.has(row.status) &&
          row.finished_at === null
        ) {
          patch.finishedAt = now;
        }

        const nextVersion = nextStateVersion(
          Number(row.state_version),
          queryStateFields(row),
          patch,
        );

        const setClauses = [
          "step_index = ?",
          "updated_at = ?",
          "state_version = ?",
        ];
        const params: unknown[] = [
          nextStepIndex,
          now,
          nextVersion,
        ];
        if (patch.finishedAt !== undefined) {
          setClauses.push("finished_at = ?");
          params.push(patch.finishedAt);
        }
        params.push(orderNo);

        sql.exec(
          `UPDATE orders
           SET ${setClauses.join(", ")}
           WHERE order_no = ?`,
          ...params,
        );

        row.step_index = nextStepIndex;
        row.updated_at = now;
        row.state_version = nextVersion;
        if (patch.finishedAt !== undefined) {
          row.finished_at = patch.finishedAt;
        }

        found.set(orderNo, row);
      }

      return { rows: found };
    });

    const firstOrderNo = orderNos[0] ?? null;
    const logSummary = {
      orderNo: firstOrderNo,
      firstOrderNo,
      orderCount: orderNos.length,
      orderNosHash,
    };

    if (mode === "single") {
      const orderNo = orderNos[0] as string;
      const row = rows.get(orderNo);
      if (!row) {
        return {
          ...this.validationFailure(40403),
          ...logSummary,
        };
      }
      return {
        status: 200,
        code: 0,
        message: "success",
        data: serializeQueryOrder(row),
        scenario: null,
        errorCategory: null,
        ...logSummary,
      };
    }

    // Batch: preserve every input position (duplicates included), skip
    // missing entries. An all-missing batch is an empty array, not 40403.
    const data = orderNos
      .map((orderNo) => rows.get(orderNo))
      .filter((row): row is QueryOrderRow => row !== undefined)
      .map(serializeQueryOrder);

    return {
      status: 200,
      code: 0,
      message: "success",
      data,
      scenario: null,
      errorCategory: null,
      ...logSummary,
    };
  }

  async fetch(request: Request): Promise<Response> {
    await this.ready;

    const startedAt = Date.now();
    const requestId = request.headers.get("x-request-id") ?? "";
    const routeName = routeNameFromPath(new URL(request.url).pathname);

    let outcome: RouteOutcome;
    try {
      if (routeName === "create") {
        outcome = await this.handleCreate(request);
      } else if (routeName === "query") {
        outcome = await this.handleQuery(request);
      } else {
        // Routing error; the worker normally rejects unknown paths first.
        outcome = this.validationFailure(40400);
      }
    } catch {
      // Never surface driver/SQL internals. The fixed envelope has data:null.
      outcome = {
        status: 500,
        code: 50001,
        message: errorMessage(50001),
        data: null,
        orderNo: null,
        scenario: null,
        errorCategory: "internal_error",
      };
    }

    // Request logs are written in a separate synchronous transaction after
    // the business transaction has committed/rolled back. Rejected requests
    // are logged too. Only the whitelisted summary columns are populated;
    // bodies, tokens, CDKs and full emails never reach this table.
    this.appendRequestLog({
      requestId,
      routeName,
      httpStatus: outcome.status,
      bizCode: outcome.code,
      durationMs: Date.now() - startedAt,
      orderNo: outcome.orderNo ?? null,
      firstOrderNo:
        outcome.firstOrderNo ?? outcome.orderNo ?? null,
      // Create responses carry one order; query outcomes carry the raw
      // requested count (including duplicates).
      orderCount:
        outcome.orderCount ?? (outcome.orderNo ? 1 : null),
      orderNosHash: outcome.orderNosHash ?? null,
      scenario: outcome.scenario,
      stepIndex: null,
      errorCategory: outcome.errorCategory,
    });

    return jsonResponse(outcome.status, {
      code: outcome.code,
      message: outcome.message,
      data: outcome.data,
    }, outcome.headers);
  }
}
