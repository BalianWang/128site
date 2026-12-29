import { DurableObject } from "cloudflare:workers";
import type { Env } from "./worker";

export const SCHEMA_VERSION = 1;
export const REQUEST_LOG_LIMIT = 500;

const DIRECT_PATH = "/api/v1/third-party/orders/direct";
const QUERY_PATH = "/api/v1/third-party/orders/query";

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
  bizCode: number | null;
  durationMs: number;
}

function routeNameFromPath(pathname: string): string {
  if (pathname === DIRECT_PATH) return "create";
  if (pathname === QUERY_PATH) return "query";
  return "unknown";
}

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json; charset=utf-8" },
  });
}

function errorEnvelope(code: number, message: string): {
  code: number;
  message: string;
  data: null;
} {
  return { code, message, data: null };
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
           (request_id, route_name, http_status, biz_code, duration_ms, created_at)
         VALUES (?, ?, ?, ?, ?, ?)`,
        input.requestId,
        input.routeName,
        input.httpStatus,
        input.bizCode,
        input.durationMs,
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

  async fetch(request: Request): Promise<Response> {
    await this.ready;

    const startedAt = Date.now();
    const requestId = request.headers.get("x-request-id") ?? "";
    const routeName = routeNameFromPath(new URL(request.url).pathname);

    let httpStatus = 200;
    let bizCode = 0;
    let payload: unknown = {
      code: 0,
      message: "success",
      data: { schema_version: SCHEMA_VERSION },
    };

    try {
      const text = await request.text();
      const parsed: unknown = text ? JSON.parse(text) : null;
      if (
        typeof parsed !== "object" ||
        parsed === null ||
        Array.isArray(parsed)
      ) {
        throw new Error("request body must be a JSON object");
      }
      // Field/format/idempotency validation is implemented in the next task.
    } catch {
      httpStatus = 422;
      bizCode = 42200;
      payload = errorEnvelope(
        42200,
        "请求字段类型、必填项或格式无效",
      );
    }

    this.appendRequestLog({
      requestId,
      routeName,
      httpStatus,
      bizCode,
      durationMs: Date.now() - startedAt,
    });

    return jsonResponse(httpStatus, payload);
  }
}
