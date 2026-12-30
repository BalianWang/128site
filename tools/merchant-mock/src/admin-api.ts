/**
 * Admin API command layer.
 *
 * This module is free of the Durable Object class and of `Request` body
 * reading: the DO parses the JSON body outside the synchronous transaction,
 * then calls {@link executeAdminCommand} inside `transactionSync`. Every
 * successful state change writes a redacted `admin_actions` row in the same
 * transaction.
 *
 * Responses use the unified error envelope `{ error: { code, message } }`.
 * Order/CDK values are masked by default; raw values are only returned by the
 * explicitly confirmed export reveal, which is itself audited.
 */

import {
  formatBeijingTime,
  HMAC_DOMAINS,
  maskEmail,
  nextStateVersion,
  parseJsonColumn,
  parseScenarioQueue,
  type QueryStatePatch,
  type QueryStateFields,
  type QueueEntry,
} from "./contract";
import { hmacHex } from "./redact";
import {
  PRODUCTION_ALLOWED_SCENARIOS,
  SCENARIO_REGISTRY,
  assertScenarioAllowed,
  validateScenarioParams,
  ScenarioForbiddenError,
} from "./scenarios";
import type { Env } from "./worker";

export const ADMIN_CONSOLE_PATH = "/__admin";
export const ADMIN_API_PREFIX = "/__admin/api";

/** Stable `admin_actions.action` values. Do not rename once released. */
export const ADMIN_ACTIONS = {
  CONFIG_DEFAULT: "config_set_default",
  CONFIG_QUEUE: "config_set_queue",
  ORDER_ADVANCE: "order_advance",
  ORDER_STATE: "order_set_state",
  ORDER_UNLOCK: "order_unlock",
  CDK_RELEASE: "cdk_release",
  DATA_RESET: "data_reset",
  EXPORT_REVEAL: "export_reveal",
  SCENARIO_GUARD_REJECTED: "scenario_guard_rejected",
  UNKNOWN_ROUTE: "unknown_admin_route",
  METHOD_NOT_ALLOWED: "admin_method_not_allowed",
} as const;

export const ADMIN_RESET_PRECONDITION_CONFLICT = 40910;
export const ADMIN_REJECTED_AUDIT_LIMIT = 100;

/**
 * Stable pseudonymous actor identifier for structured Worker access logs.
 * `admin_actions.actor` intentionally stores the verified design identity:
 * Access email or Service Token ID, as specified by design §7.6.
 */
export async function hashAdminActor(
  pepper: string,
  actor: string,
): Promise<string> {
  return hmacHex(
    pepper,
    HMAC_DOMAINS.adminActor,
    actor.trim(),
  );
}

const DEFAULT_PAGE_LIMIT = 50;
const MAX_PAGE_LIMIT = 100;
const MAX_STEP_INDEX = 100_000;
const MAX_BACKUP_ID_LENGTH = 128;
const CDK_KEY_RE = /^[A-Za-z0-9_-]{1,128}$/;

const TERMINAL_STATUSES = new Set(["success", "failed"]);

const VERIFICATION_PAID_REASON =
  "支付已成功，首次核验未确认目标订阅，请人工核实。";
const VERIFICATION_UNPAID_REASON =
  "支付已提交，首次核验未确认最终结果，请人工核实。";
const VERIFICATION_SUCCEEDED_REASON = "订阅核验已完成";
const MANUAL_FAILURE_REASON = "admin_manual_failure";

export class AdminHttpError extends Error {
  readonly status: number;
  readonly code: number;
  readonly validationKey: string | null;
  auditAction?: string;
  orderNo?: string | null;

  constructor(
    status: number,
    code: number,
    message: string,
    validationKey: string | null = null,
  ) {
    super(message);
    this.name = "AdminHttpError";
    this.status = status;
    this.code = code;
    this.validationKey = validationKey;
  }
}

function badRequest(
  message = "请求参数无效",
  validationKey: string | null = null,
): AdminHttpError {
  return new AdminHttpError(400, 40001, message, validationKey);
}

function notFound(
  message = "请求的资源不存在",
  validationKey: string | null = null,
): AdminHttpError {
  return new AdminHttpError(404, 40404, message, validationKey);
}

function conflict(
  code: number,
  message: string,
  validationKey: string | null = null,
): AdminHttpError {
  return new AdminHttpError(409, code, message, validationKey);
}

function methodNotAllowed(
  validationKey: string | null = "method",
): AdminHttpError {
  return new AdminHttpError(
    405,
    40500,
    "请求方法不被允许",
    validationKey,
  );
}

export interface AdminCommand {
  method: string;
  pathname: string;
  query: URLSearchParams;
  body: unknown;
  actor: string;
  requestId: string;
  ifMatch: string | null;
}

type AdminOrderRow = {
  order_no: string;
  order_type: string;
  plan_type: string | null;
  card_key: string | null;
  email: string | null;
  email_masked: string | null;
  status: string;
  failure_reason: string | null;
  payment_confirmed: number;
  verification_state: string | null;
  verification_reason: string | null;
  scenario: string | null;
  scenario_params_json: string | null;
  step_index: number;
  manual_override: number;
  created_at: string;
  updated_at: string;
  finished_at: string | null;
  state_version: number;
}

type AdminClaimRow = {
  id: number;
  card_key: string;
  order_no: string | null;
  claimed_at: string;
  released_at: string | null;
}

type AdminLogRow = {
  id: number;
  request_id: string | null;
  route_name: string | null;
  http_status: number | null;
  biz_code: number | null;
  duration_ms: number | null;
  order_no: string | null;
  order_count: number | null;
  first_order_no: string | null;
  order_nos_hash: string | null;
  scenario: string | null;
  step_index: number | null;
  error_category: string | null;
  created_at: string;
}

const ORDER_SELECT_COLUMNS = `
  order_no, order_type, plan_type, card_key, email, email_masked,
  status, failure_reason, payment_confirmed, verification_state,
  verification_reason, scenario, scenario_params_json, step_index,
  manual_override, created_at, updated_at, finished_at, state_version
`;

/** Mask a CDK while preserving the plan prefix and last four characters. */
export function maskCdk(value: string | null | undefined): string {
  if (!value) return "***";
  const parts = value.split("-");
  if (parts.length >= 3) {
    return `${parts[0]}-****-${parts[parts.length - 1]}`;
  }
  if (value.length <= 8) return "****";
  return `${value.slice(0, 4)}****${value.slice(-4)}`;
}

/**
 * Safe admin representation. Raw email and CDK are never included; only the
 * masked columns are returned. Token HMACs and payment payloads are excluded
 * entirely.
 */
export function adminOrderView(
  row: AdminOrderRow,
  options: { reveal?: boolean } = {},
): Record<string, unknown> {
  const view: Record<string, unknown> = {
    order_no: row.order_no,
    order_type: row.order_type,
    plan_type: row.plan_type,
    status: row.status,
    step_index: Number(row.step_index),
    state_version: Number(row.state_version),
    manual_override: Number(row.manual_override) === 1,
    payment_confirmed: Number(row.payment_confirmed) === 1,
    verification_state: row.verification_state,
    verification_reason: row.verification_reason,
    failure_reason: row.failure_reason,
    scenario: row.scenario,
    scenario_params: parseJsonColumn(row.scenario_params_json),
    email_masked: row.email_masked ?? maskEmail(row.email ?? ""),
    card_key_masked: maskCdk(row.card_key),
    created_at: formatBeijingTime(row.created_at),
    updated_at: formatBeijingTime(row.updated_at),
    finished_at: formatBeijingTime(row.finished_at),
  };

  if (options.reveal) {
    view.email = row.email;
    view.card_key = row.card_key;
  }
  return view;
}

/**
 * Redacted before/after snapshot for `admin_actions`. Unlike the HTTP view,
 * boolean flags keep their stored 0/1 representation; raw email/CDK are never
 * included (only the masked columns).
 */
function orderAuditSnapshot(
  row: AdminOrderRow,
): Record<string, unknown> {
  return {
    order_no: row.order_no,
    status: row.status,
    step_index: Number(row.step_index),
    state_version: Number(row.state_version),
    manual_override: Number(row.manual_override),
    payment_confirmed: Number(row.payment_confirmed),
    verification_state: row.verification_state,
    verification_reason: row.verification_reason,
    failure_reason: row.failure_reason,
    scenario: row.scenario,
    email_masked: row.email_masked ?? maskEmail(row.email ?? ""),
    card_key_masked: maskCdk(row.card_key),
    created_at: row.created_at,
    updated_at: row.updated_at,
    finished_at: row.finished_at,
  };
}

function logView(row: AdminLogRow): Record<string, unknown> {
  return {
    id: row.id,
    request_id: row.request_id,
    route_name: row.route_name,
    http_status: row.http_status,
    biz_code: row.biz_code,
    duration_ms: row.duration_ms,
    order_no: row.order_no,
    order_count: row.order_count,
    first_order_no: row.first_order_no,
    order_nos_hash: row.order_nos_hash,
    scenario: row.scenario,
    step_index: row.step_index,
    error_category: row.error_category,
    created_at: formatBeijingTime(row.created_at),
  };
}

function claimView(
  row: AdminClaimRow,
  options: { reveal?: boolean } = {},
): Record<string, unknown> {
  return {
    id: row.id,
    order_no: row.order_no,
    claimed_at: formatBeijingTime(row.claimed_at),
    released_at: formatBeijingTime(row.released_at),
    card_key: options.reveal ? row.card_key : maskCdk(row.card_key),
    card_key_masked: maskCdk(row.card_key),
  };
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return (
    typeof value === "object" &&
    value !== null &&
    !Array.isArray(value) &&
    Object.getPrototypeOf(value) === Object.prototype
  );
}

function objectBody(cmd: AdminCommand): Record<string, unknown> {
  if (!isPlainObject(cmd.body)) {
    throw badRequest("请求体必须是 JSON 对象", "request_body");
  }
  return cmd.body;
}

function parseLimit(raw: string | null): number {
  if (raw === null) return DEFAULT_PAGE_LIMIT;
  const value = Number(raw);
  if (!Number.isInteger(value) || value < 1 || value > MAX_PAGE_LIMIT) {
    throw badRequest(
      `limit 必须是 1–${MAX_PAGE_LIMIT} 的整数`,
      "limit",
    );
  }
  return value;
}

function encodeCursor(value: string): string {
  return btoa(value)
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
}

function decodeCursor(cursor: string): string {
  try {
    const base64 = cursor
      .replace(/-/g, "+")
      .replace(/_/g, "/")
      .padEnd(cursor.length + ((4 - (cursor.length % 4)) % 4), "=");
    const decoded = atob(base64);
    if (!decoded) throw new Error("empty");
    return decoded;
  } catch {
    throw badRequest("cursor 无效", "cursor");
  }
}

interface OrderCursor {
  created_at: string;
  order_no: string;
}

function encodeOrderCursor(row: AdminOrderRow): string {
  return encodeCursor(`${row.created_at}\u0000${row.order_no}`);
}

function decodeOrderCursor(cursor: string): OrderCursor {
  const decoded = decodeCursor(cursor);
  const separator = decoded.indexOf("\u0000");
  if (separator <= 0) throw badRequest("cursor 无效", "cursor");
  return {
    created_at: decoded.slice(0, separator),
    order_no: decoded.slice(separator + 1),
  };
}

function parseIfMatch(header: string | null): number | "*" | undefined {
  if (header === null) return undefined;
  const value = header.trim();
  if (!value) return undefined;
  if (value === "*") return "*";
  if (value.includes(",")) {
    throw badRequest("仅支持单个 If-Match 版本", "if_match");
  }
  const match = /^\s*(?:W\/)?"?(\d+)"?\s*$/.exec(value);
  if (!match) {
    throw badRequest("If-Match 版本无效", "if_match");
  }
  return Number(match[1]);
}

function resolveExpectedVersion(
  cmd: AdminCommand,
  row: AdminOrderRow,
): void {
  let raw: unknown;
  const body = isPlainObject(cmd.body) ? cmd.body : null;
  if (body && Object.prototype.hasOwnProperty.call(body, "expected_version")) {
    raw = body.expected_version;
  } else {
    raw = parseIfMatch(cmd.ifMatch);
  }

  if (raw === undefined || raw === null || raw === "*") return;
  if (typeof raw !== "number" || !Number.isInteger(raw) || raw < 0) {
    const error = badRequest(
      "expected_version 必须是非负整数",
      "expected_version",
    );
    error.orderNo = row.order_no;
    throw error;
  }
  if (raw !== Number(row.state_version)) {
    const error = conflict(
      40901,
      "订单状态版本已变化，请刷新后使用最新版本重试",
      "expected_version",
    );
    error.orderNo = row.order_no;
    throw error;
  }
}

function findOrder(
  sql: SqlStorage,
  orderNo: string,
): AdminOrderRow | undefined {
  if (
    typeof orderNo !== "string" ||
    orderNo.length === 0 ||
    orderNo.length > 100
  ) {
    throw badRequest("订单号无效", "order_no");
  }
  return sql
    .exec<AdminOrderRow>(
      `SELECT ${ORDER_SELECT_COLUMNS}
       FROM orders WHERE order_no = ?`,
      orderNo,
    )
    .toArray()[0];
}

function requireOrder(
  sql: SqlStorage,
  orderNo: string,
): AdminOrderRow {
  const row = findOrder(sql, orderNo);
  if (!row) throw notFound("订单不存在", "order_no");
  return row;
}

function versionedBefore(row: AdminOrderRow): QueryStateFields {
  return {
    status: row.status,
    verificationState: row.verification_state,
    verificationReason: row.verification_reason,
    paymentConfirmed: Number(row.payment_confirmed),
    manualOverride: Number(row.manual_override),
    finishedAt: row.finished_at,
  };
}

interface StateWrite {
  stepIndex?: number;
  status?: string;
  paymentConfirmed?: boolean | number;
  verificationState?: string | null;
  verificationReason?: string | null;
  failureReason?: string | null;
  finishedAt?: string | null;
  manualOverride?: boolean | number;
}

const STATE_COLUMNS: ReadonlyArray<{
  key: keyof StateWrite;
  column: string;
  integer?: boolean;
}> = [
  { key: "stepIndex", column: "step_index", integer: true },
  { key: "status", column: "status" },
  { key: "paymentConfirmed", column: "payment_confirmed", integer: true },
  { key: "verificationState", column: "verification_state" },
  { key: "verificationReason", column: "verification_reason" },
  { key: "failureReason", column: "failure_reason" },
  { key: "finishedAt", column: "finished_at" },
  { key: "manualOverride", column: "manual_override", integer: true },
];

function updateOrder(
  sql: SqlStorage,
  before: AdminOrderRow,
  write: StateWrite,
  now: string,
): AdminOrderRow {
  const versionPatch: QueryStatePatch = {
    status: write.status,
    verificationState: write.verificationState,
    verificationReason: write.verificationReason,
    paymentConfirmed: write.paymentConfirmed,
    manualOverride: write.manualOverride,
    finishedAt: write.finishedAt,
    failureReason: write.failureReason,
    stepIndex: write.stepIndex,
    updatedAt: now,
  };
  const stepChanged =
    write.stepIndex !== undefined &&
    Number(write.stepIndex) !== Number(before.step_index);
  const nextVersion = nextStateVersion(
    Number(before.state_version),
    versionedBefore(before),
    versionPatch,
    { stepChanged },
  );

  const setClauses = ["updated_at = ?", "state_version = ?"];
  const values: unknown[] = [now, nextVersion];

  for (const spec of STATE_COLUMNS) {
    const value = write[spec.key];
    if (value === undefined) continue;
    setClauses.push(`${spec.column} = ?`);
    if (spec.integer) {
      values.push(value === true ? 1 : value === false ? 0 : value);
    } else {
      values.push(value ?? null);
    }
  }
  values.push(before.order_no);

  sql.exec(
    `UPDATE orders
     SET ${setClauses.join(", ")}
     WHERE order_no = ?`,
    ...values,
  );

  const after = findOrder(sql, before.order_no);
  if (!after) throw new Error("order disappeared during admin update");
  return after;
}

interface AuditInput {
  action: string;
  actor: string;
  requestId: string;
  orderNo?: string | null;
  before?: unknown;
  after?: unknown;
  result?: string;
}

function insertAudit(sql: SqlStorage, audit: AuditInput): void {
  sql.exec(
    `INSERT INTO admin_actions
       (action, actor, request_id, order_no, before_json, after_json, result)
     VALUES (?, ?, ?, ?, ?, ?, ?)`,
    audit.action,
    audit.actor,
    audit.requestId || null,
    audit.orderNo ?? null,
    audit.before === undefined ? null : JSON.stringify(audit.before),
    audit.after === undefined ? null : JSON.stringify(audit.after),
    audit.result ?? "success",
  );
}

export interface RejectedAdminActionInput {
  action: string;
  /** Verified Access email or Service Token ID per design §7.6. */
  actor: string;
  requestId: string;
  orderNo?: string | null;
  code: number;
  validationKey?: string | null;
}

/**
 * Record an authenticated write rejection. The summary deliberately contains
 * only the stable error code and optional field key; request bodies, emails,
 * CDK values, tokens and other identifiers are never copied here. Rejected
 * rows are bounded to the newest {@link ADMIN_REJECTED_AUDIT_LIMIT} entries.
 */
export function insertRejectedAdminAction(
  sql: SqlStorage,
  audit: RejectedAdminActionInput,
): void {
  sql.exec(
    `INSERT INTO admin_actions
       (action, actor, request_id, order_no, before_json, after_json, result)
     VALUES (?, ?, ?, ?, NULL, ?, 'rejected')`,
    audit.action,
    audit.actor,
    audit.requestId || null,
    audit.orderNo ?? null,
    JSON.stringify({
      code: audit.code,
      validation_key: audit.validationKey ?? null,
    }),
  );

  sql.exec(
    `DELETE FROM admin_actions
     WHERE result = 'rejected'
       AND id NOT IN (
         SELECT id
         FROM admin_actions
         WHERE result = 'rejected'
         ORDER BY id DESC
         LIMIT ?
       )`,
    ADMIN_REJECTED_AUDIT_LIMIT,
  );
}

function validateScenarioChoice(
  env: Pick<Env, "ENVIRONMENT">,
  scenario: unknown,
  params: unknown,
): { scenario: string; params: Record<string, unknown> } {  if (typeof scenario !== "string" || scenario.trim().length === 0) {
    throw badRequest(
      "scenario 必须是非空字符串",
      "scenario",
    );
  }
  try {
    const normalized = validateScenarioParams(scenario, params);
    assertScenarioAllowed(env, scenario, normalized);
    return { scenario, params: normalized };
  } catch (error) {
    if (error instanceof ScenarioForbiddenError) {
      throw new AdminHttpError(
        403,
        40302,
        "当前环境不允许使用该场景",
        "scenario",
      );
    }
    throw badRequest("场景或参数无效", "scenario_or_params");
  }
}

function countTable(
  sql: SqlStorage,
  table:
    | "orders"
    | "cdk_claims"
    | "idempotency_records"
    | "request_logs"
    | "admin_actions",
  where = "",
): number {
  const row = sql
    .exec<{ n: number }>(
      `SELECT COUNT(*) AS n FROM ${table} ${where}`,
    )
    .toArray()[0];
  return Number(row?.n ?? 0);
}

/**
 * Explicit admin payment flags are the only accepted truthy values. In
 * particular, numeric `0` and the string `"false"` must not be coerced by a
 * generic `!== false` check.
 */
function normalizePaymentConfirmed(value: unknown): 0 | 1 {
  if (value === true || value === 1) return 1;
  if (value === false || value === 0) return 0;
  throw badRequest(
    "payment_confirmed 仅支持 true/false/1/0",
    "payment_confirmed",
  );
}

// ---------------------------------------------------------------------------
// Route handlers
// ---------------------------------------------------------------------------

interface AdminContext {
  sql: SqlStorage;
  env: Pick<Env, "ENVIRONMENT">;
  cmd: AdminCommand;
  now: string;
}

function handleConfigGet(ctx: AdminContext): unknown {
  const { sql, env } = ctx;
  const config = sql
    .exec<{ default_scenario: string; next_scenario_queue: string }>(
      `SELECT default_scenario, next_scenario_queue
       FROM mock_config WHERE id = 1`,
    )
    .toArray()[0];

  const allowedScenarios =
    env.ENVIRONMENT === "production"
      ? [...PRODUCTION_ALLOWED_SCENARIOS]
      : Object.keys(SCENARIO_REGISTRY);

  return {
    environment: env.ENVIRONMENT,
    default_scenario: config?.default_scenario ?? "manual",
    next_scenario: parseScenarioQueue(
      config?.next_scenario_queue ?? "[]",
    ),
    allowed_scenarios: allowedScenarios,
  };
}

function handleDefaultScenarioSet(ctx: AdminContext): unknown {
  const { sql, cmd, now } = ctx;
  const body = objectBody(cmd);
  const { scenario } = validateScenarioChoice(
    ctx.env,
    body.scenario,
    body.params,
  );

  const before = sql
    .exec<{ default_scenario: string }>(
      `SELECT default_scenario FROM mock_config WHERE id = 1`,
    )
    .toArray()[0];
  const previous = before?.default_scenario ?? "manual";

  sql.exec(
    `UPDATE mock_config
     SET default_scenario = ?, updated_at = ?
     WHERE id = 1`,
    scenario,
    now,
  );

  insertAudit(sql, {
    action: ADMIN_ACTIONS.CONFIG_DEFAULT,
    actor: cmd.actor,
    requestId: cmd.requestId,
    before: { default_scenario: previous },
    after: { default_scenario: scenario },
  });

  return {
    ok: true,
    default_scenario: scenario,
    next_scenario: parseScenarioQueue(
      sql
        .exec<{ next_scenario_queue: string }>(
          `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
        )
        .toArray()[0]?.next_scenario_queue ?? "[]",
    ),
  };
}

function handleNextScenarioSet(ctx: AdminContext): unknown {
  const { sql, cmd, now } = ctx;
  const body = objectBody(cmd);

  const existing = parseScenarioQueue(
    sql
      .exec<{ next_scenario_queue: string }>(
        `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
      )
      .toArray()[0]?.next_scenario_queue ?? "[]",
  );

  let nextQueue: QueueEntry[];
  if (Array.isArray(body.queue)) {
    if (body.queue.length > 100) {
      throw badRequest("场景队列最多 100 项");
    }
    nextQueue = body.queue.map((item) => {
      if (!isPlainObject(item)) {
        throw badRequest("队列项必须是对象");
      }
      const choice = validateScenarioChoice(
        ctx.env,
        item.scenario,
        item.params,
      );
      return { scenario: choice.scenario, params: choice.params };
    });
  } else {
    const choice = validateScenarioChoice(
      ctx.env,
      body.scenario,
      body.params,
    );
    nextQueue = [
      ...existing,
      { scenario: choice.scenario, params: choice.params },
    ];
  }

  sql.exec(
    `UPDATE mock_config
     SET next_scenario_queue = ?, updated_at = ?
     WHERE id = 1`,
    JSON.stringify(nextQueue),
    now,
  );

  insertAudit(sql, {
    action: ADMIN_ACTIONS.CONFIG_QUEUE,
    actor: cmd.actor,
    requestId: cmd.requestId,
    before: { queue: existing },
    after: { queue: nextQueue },
  });

  return { ok: true, next_scenario: nextQueue };
}

function handleOrdersList(ctx: AdminContext): unknown {
  const { sql, cmd } = ctx;
  const limit = parseLimit(cmd.query.get("limit"));
  const cursorRaw = cmd.query.get("cursor");

  let cursorWhere = "";
  const params: unknown[] = [];
  if (cursorRaw) {
    const cursor = decodeOrderCursor(cursorRaw);
    cursorWhere = `AND (created_at, order_no) < (?, ?)`;
    params.push(cursor.created_at, cursor.order_no);
  }

  const rows = sql
    .exec<AdminOrderRow>(
      `SELECT ${ORDER_SELECT_COLUMNS}
       FROM orders
       WHERE 1 = 1 ${cursorWhere}
       ORDER BY created_at DESC, order_no DESC
       LIMIT ?`,
      ...params,
      limit + 1,
    )
    .toArray();

  const hasMore = rows.length > limit;
  if (hasMore) rows.pop();
  const last = rows[rows.length - 1];

  return {
    orders: rows.map((row) => adminOrderView(row)),
    cursor: cursorRaw ?? null,
    next_cursor:
      hasMore && last ? encodeOrderCursor(last) : null,
    has_more: hasMore,
    limit,
  };
}

function handleOrderDetail(ctx: AdminContext, orderNo: string): unknown {
  const { sql } = ctx;
  const row = requireOrder(sql, orderNo);

  const logs = sql
    .exec<AdminLogRow>(
      `SELECT id, request_id, route_name, http_status, biz_code,
              duration_ms, order_no, order_count, first_order_no,
              order_nos_hash, scenario, step_index, error_category,
              created_at
       FROM request_logs
       WHERE order_no = ?
       ORDER BY id DESC
       LIMIT 50`,
      orderNo,
    )
    .toArray();

  const claims = sql
    .exec<AdminClaimRow>(
      `SELECT id, card_key, order_no, claimed_at, released_at
       FROM cdk_claims
       WHERE order_no = ?
       ORDER BY id DESC`,
      orderNo,
    )
    .toArray();

  return {
    order: adminOrderView(row),
    logs: logs.map(logView),
    cdk_claims: claims.map((claim) => claimView(claim)),
  };
}

function handleOrderAdvance(ctx: AdminContext, orderNo: string): unknown {
  const { sql, cmd, now } = ctx;
  const before = requireOrder(sql, orderNo);
  resolveExpectedVersion(cmd, before);

  const after = updateOrder(
    sql,
    before,
    {
      stepIndex: Number(before.step_index) + 1,
      manualOverride: 1,
    },
    now,
  );

  insertAudit(sql, {
    action: ADMIN_ACTIONS.ORDER_ADVANCE,
    actor: cmd.actor,
    requestId: cmd.requestId,
    orderNo,
    before: orderAuditSnapshot(before),
    after: orderAuditSnapshot(after),
  });

  return { ok: true, order: adminOrderView(after) };
}

function handleOrderState(ctx: AdminContext, orderNo: string): unknown {
  const { sql, cmd, now } = ctx;
  const before = requireOrder(sql, orderNo);
  resolveExpectedVersion(cmd, before);
  const body = objectBody(cmd);

  const action = body.action;
  let write: StateWrite;

  if (action === "set_success") {
    write = {
      status: "success",
      paymentConfirmed: 1,
      finishedAt: before.finished_at ?? now,
      verificationState: "succeeded",
      verificationReason: VERIFICATION_SUCCEEDED_REASON,
      // A successful transition cannot retain a prior failure reason.
      failureReason: null,
    };
  } else if (action === "set_failed") {
    write = {
      status: "failed",
      paymentConfirmed: 0,
      finishedAt: before.finished_at ?? now,
      failureReason: MANUAL_FAILURE_REASON,
      // Verification fields belong to the pending-verification state.
      verificationState: null,
      verificationReason: null,
    };
  } else if (action === "set_verification") {
    // Omitting the field preserves the current payment confirmation. Explicit
    // values are normalized strictly; false/0 are not treated as confirmed.
    const paid =
      body.payment_confirmed === undefined
        ? Number(before.payment_confirmed) === 1
          ? 1
          : 0
        : normalizePaymentConfirmed(body.payment_confirmed);
    write = {
      status: "pending_verification",
      paymentConfirmed: paid,
      finishedAt: null,
      verificationState: "needs_attention",
      verificationReason: paid
        ? VERIFICATION_PAID_REASON
        : VERIFICATION_UNPAID_REASON,
      // Re-entering verification clears a stale terminal failure reason.
      failureReason: null,
    };
  } else {
    throw badRequest(
      "action 仅支持 set_success/set_failed/set_verification",
      "action",
    );
  }

  // Every explicit admin state transition takes manual control of the order.
  write.manualOverride = 1;

  const after = updateOrder(sql, before, write, now);
  const terminalBefore = TERMINAL_STATUSES.has(before.status);
  const statusChanged =
    write.status !== undefined && write.status !== before.status;
  const result =
    terminalBefore && statusChanged ? "forced" : "success";

  insertAudit(sql, {
    action: ADMIN_ACTIONS.ORDER_STATE,
    actor: cmd.actor,
    requestId: cmd.requestId,
    orderNo,
    before: orderAuditSnapshot(before),
    after: orderAuditSnapshot(after),
    result,
  });

  return { ok: true, order: adminOrderView(after), result };
}

function handleOrderUnlock(ctx: AdminContext, orderNo: string): unknown {
  const { sql, cmd, now } = ctx;
  const before = requireOrder(sql, orderNo);
  resolveExpectedVersion(cmd, before);
  const body = objectBody(cmd);

  const mode = body.mode;
  const write: StateWrite = { manualOverride: 0 };

  if (mode === "resume") {
    // Keep the current step; subsequent query polling continues the script.
  } else if (mode === "reset_to_step") {
    const step = body.step;
    if (
      typeof step !== "number" ||
      !Number.isInteger(step) ||
      step < 0 ||
      step > MAX_STEP_INDEX
    ) {
      throw badRequest(
        `step 必须是 0–${MAX_STEP_INDEX} 的整数`,
        "step",
      );
    }
    write.stepIndex = step;
  } else {
    throw badRequest("mode 仅支持 resume/reset_to_step", "mode");
  }

  const after = updateOrder(sql, before, write, now);

  insertAudit(sql, {
    action: ADMIN_ACTIONS.ORDER_UNLOCK,
    actor: cmd.actor,
    requestId: cmd.requestId,
    orderNo,
    before: orderAuditSnapshot(before),
    after: orderAuditSnapshot(after),
  });

  return { ok: true, order: adminOrderView(after) };
}

function handleCdkRelease(ctx: AdminContext, cardKey: string): unknown {
  const { sql, cmd, now } = ctx;
  if (!CDK_KEY_RE.test(cardKey)) {
    throw badRequest("卡密格式无效", "card_key");
  }

  const claim = sql
    .exec<AdminClaimRow>(
      `SELECT id, card_key, order_no, claimed_at, released_at
       FROM cdk_claims
       WHERE card_key = ? AND released_at IS NULL
       ORDER BY id DESC
       LIMIT 1`,
      cardKey,
    )
    .toArray()[0];

  if (!claim) {
    throw notFound("没有可释放的 CDK 占用记录", "card_key");
  }

  // Release is an order-detail action. An explicit order version must use
  // the same optimistic-lock check as state/step writes; omitting it keeps
  // machine callers and older console behavior compatible.
  if (
    typeof claim.order_no === "string" &&
    claim.order_no.length > 0
  ) {
    const order = findOrder(sql, claim.order_no);
    if (order) resolveExpectedVersion(cmd, order);
  }

  sql.exec(
    `UPDATE cdk_claims
     SET released_at = ?
     WHERE id = ? AND released_at IS NULL`,
    now,
    claim.id,
  );

  const masked = maskCdk(cardKey);
  insertAudit(sql, {
    action: ADMIN_ACTIONS.CDK_RELEASE,
    actor: cmd.actor,
    requestId: cmd.requestId,
    orderNo: claim.order_no,
    before: {
      card_key_masked: masked,
      order_no: claim.order_no,
      released_at: null,
    },
    after: {
      card_key_masked: masked,
      order_no: claim.order_no,
      released_at: now,
    },
  });

  return {
    ok: true,
    released: true,
    card_key_masked: masked,
    order_no: claim.order_no,
  };
}

function handleReset(ctx: AdminContext): unknown {
  const { sql, cmd, now } = ctx;
  const body = objectBody(cmd);

  if (body.confirm !== true) {
    throw badRequest("reset 必须显式确认 confirm=true", "confirm");
  }

  const force = body.force === true;
  const backupId =
    typeof body.backup_id === "string" ? body.backup_id.trim() : "";
  const hasBackup =
    backupId.length > 0 && backupId.length <= MAX_BACKUP_ID_LENGTH;

  if (force && !hasBackup) {
    throw badRequest(
      "强制 reset 必须提供长度 1–128 的 backup_id",
      "backup_id",
    );
  }

  const nonTerminalOrders = countTable(
    sql,
    "orders",
    `WHERE status NOT IN ('success', 'failed')`,
  );
  const activeClaims = countTable(
    sql,
    "cdk_claims",
    `WHERE released_at IS NULL`,
  );

  if (nonTerminalOrders > 0 || activeClaims > 0) {
    if (!force) {
      throw conflict(
        ADMIN_RESET_PRECONDITION_CONFLICT,
        "仍有未结束订单或活跃 CDK 占用；强制清理需要 force=true 与有效 backup_id",
        "active_orders_or_claims",
      );
    }
  }

  const counts = {
    orders: countTable(sql, "orders"),
    cdk_claims: countTable(sql, "cdk_claims"),
    idempotency_records: countTable(sql, "idempotency_records"),
    request_logs: countTable(sql, "request_logs"),
  };

  // Capture the live scenario configuration before the reset UPDATE so the
  // audit row records what was removed, not the post-reset defaults.
  const beforeConfigRow = sql
    .exec<{
      default_scenario: string;
      next_scenario_queue: string;
    }>(
      `SELECT default_scenario, next_scenario_queue
       FROM mock_config WHERE id = 1`,
    )
    .toArray()[0];
  const beforeConfig = {
    default_scenario: beforeConfigRow?.default_scenario ?? "manual",
    next_scenario_queue: parseScenarioQueue(
      beforeConfigRow?.next_scenario_queue ?? "[]",
    ),
  };

  const keepAudit = body.keep_audit === true;
  const beforeAuditCount = countTable(sql, "admin_actions");

  sql.exec(`DELETE FROM orders`);
  sql.exec(`DELETE FROM cdk_claims`);
  sql.exec(`DELETE FROM idempotency_records`);
  sql.exec(`DELETE FROM request_logs`);
  sql.exec(
    `UPDATE mock_config
     SET default_scenario = 'manual',
         next_scenario_queue = '[]',
         updated_at = ?
     WHERE id = 1`,
    now,
  );

  // Controller ruling (design §7.6): reset clears prior audit rows and retains
  // exactly one reset row unless keep_audit=true preserves the history.
  if (!keepAudit) {
    sql.exec(`DELETE FROM admin_actions`);
  }

  insertAudit(sql, {
    action: ADMIN_ACTIONS.DATA_RESET,
    actor: cmd.actor,
    requestId: cmd.requestId,
    result: force ? "forced" : "success",
    before: {
      ...counts,
      admin_actions: beforeAuditCount,
      ...beforeConfig,
    },
    after: {
      reset: true,
      force,
      backup_id: hasBackup ? backupId : null,
      keep_audit: keepAudit,
      cleared: counts,
      default_scenario: "manual",
      next_scenario_queue: [],
    },
  });

  return {
    ok: true,
    reset: true,
    forced: force,
    backup_id: hasBackup ? backupId : null,
    counts,
  };
}

function handleLogsList(ctx: AdminContext): unknown {
  const { sql, cmd } = ctx;
  const limit = parseLimit(cmd.query.get("limit"));
  const cursorRaw = cmd.query.get("cursor");

  let cursorWhere = "";
  const params: unknown[] = [];
  if (cursorRaw) {
    const decoded = decodeCursor(cursorRaw);
    const id = Number(decoded);
    if (!Number.isInteger(id) || id <= 0) {
      throw badRequest("cursor 无效", "cursor");
    }
    cursorWhere = `WHERE id < ?`;
    params.push(id);
  }

  const rows = sql
    .exec<AdminLogRow>(
      `SELECT id, request_id, route_name, http_status, biz_code,
              duration_ms, order_no, order_count, first_order_no,
              order_nos_hash, scenario, step_index, error_category,
              created_at
       FROM request_logs
       ${cursorWhere}
       ORDER BY id DESC
       LIMIT ?`,
      ...params,
      limit + 1,
    )
    .toArray();

  const hasMore = rows.length > limit;
  if (hasMore) rows.pop();
  const lastId = rows[rows.length - 1]?.id;

  return {
    logs: rows.map(logView),
    next_cursor:
      hasMore && lastId !== undefined ? encodeCursor(String(lastId)) : null,
    has_more: hasMore,
    limit,
  };
}

function handleExport(ctx: AdminContext): unknown {
  const { sql, cmd, now } = ctx;
  const reveal =
    cmd.query.get("reveal") === "true" ||
    cmd.query.get("reveal") === "1";
  const confirmed =
    cmd.query.get("confirm") === "true" ||
    cmd.query.get("confirm") === "1";

  if (reveal && !confirmed) {
    throw badRequest(
      "明文导出需要显式二次确认 confirm=true",
      "confirm",
    );
  }

  const orders = sql
    .exec<AdminOrderRow>(
      `SELECT ${ORDER_SELECT_COLUMNS} FROM orders ORDER BY created_at ASC, order_no ASC`,
    )
    .toArray();
  const claims = sql
    .exec<AdminClaimRow>(
      `SELECT id, card_key, order_no, claimed_at, released_at
       FROM cdk_claims ORDER BY id ASC`,
    )
    .toArray();
  const config = sql
    .exec<{ default_scenario: string; next_scenario_queue: string }>(
      `SELECT default_scenario, next_scenario_queue
       FROM mock_config WHERE id = 1`,
    )
    .toArray()[0];

  if (reveal) {
    insertAudit(sql, {
      action: ADMIN_ACTIONS.EXPORT_REVEAL,
      actor: cmd.actor,
      requestId: cmd.requestId,
      result: "success",
      before: { reveal: false },
      // Counts only: never persist the exported email/CDK values.
      after: {
        reveal: true,
        orders: orders.length,
        cdk_claims: claims.length,
        exported_at: now,
      },
    });
  }

  return {
    exported_at: now,
    environment: ctx.env.ENVIRONMENT,
    reveal,
    config: {
      default_scenario: config?.default_scenario ?? "manual",
      next_scenario: parseScenarioQueue(
        config?.next_scenario_queue ?? "[]",
      ),
    },
    orders: orders.map((row) =>
      adminOrderView(row, { reveal }),
    ),
    cdk_claims: claims.map((claim) =>
      claimView(claim, { reveal }),
    ),
  };
}

interface RouteDefinition {
  method: string;
  action: string;
  pattern: RegExp;
  handler: (ctx: AdminContext, match: RegExpMatchArray) => unknown;
}

const ROUTES: readonly RouteDefinition[] = [
  {
    method: "GET",
    action: "config_get",
    pattern: /^\/config$/,
    handler: handleConfigGet,
  },
  {
    method: "POST",
    action: ADMIN_ACTIONS.CONFIG_DEFAULT,
    pattern: /^\/config\/default-scenario$/,
    handler: handleDefaultScenarioSet,
  },
  {
    method: "POST",
    action: ADMIN_ACTIONS.CONFIG_QUEUE,
    pattern: /^\/config\/next-scenario$/,
    handler: handleNextScenarioSet,
  },
  {
    method: "GET",
    action: "order_list",
    pattern: /^\/orders$/,
    handler: handleOrdersList,
  },
  {
    method: "GET",
    action: "order_get",
    pattern: /^\/orders\/([^/]+)$/,
    handler: (ctx, match) => handleOrderDetail(ctx, match[1]!),
  },
  {
    method: "POST",
    action: ADMIN_ACTIONS.ORDER_ADVANCE,
    pattern: /^\/orders\/([^/]+)\/advance$/,
    handler: (ctx, match) => handleOrderAdvance(ctx, match[1]!),
  },
  {
    method: "POST",
    action: ADMIN_ACTIONS.ORDER_STATE,
    pattern: /^\/orders\/([^/]+)\/state$/,
    handler: (ctx, match) => handleOrderState(ctx, match[1]!),
  },
  {
    method: "POST",
    action: ADMIN_ACTIONS.ORDER_UNLOCK,
    pattern: /^\/orders\/([^/]+)\/unlock$/,
    handler: (ctx, match) => handleOrderUnlock(ctx, match[1]!),
  },
  {
    method: "POST",
    action: ADMIN_ACTIONS.CDK_RELEASE,
    pattern: /^\/cdk-claims\/([^/]+)\/release$/,
    handler: (ctx, match) => handleCdkRelease(ctx, match[1]!),
  },
  {
    method: "POST",
    action: ADMIN_ACTIONS.DATA_RESET,
    pattern: /^\/reset$/,
    handler: handleReset,
  },
  {
    method: "GET",
    action: "log_list",
    pattern: /^\/logs$/,
    handler: handleLogsList,
  },
  {
    method: "GET",
    action: "data_export",
    pattern: /^\/export$/,
    handler: handleExport,
  },
];

function normalizePath(pathname: string): string {
  let path = pathname;
  if (path.startsWith(ADMIN_API_PREFIX)) {
    path = path.slice(ADMIN_API_PREFIX.length);
  }
  if (path.length > 1) {
    path = path.replace(/\/+$/, "");
  }
  if (path === "") return "/";
  return path;
}

function safeDecodePathSegment(value: string): string {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}

function extractOrderNo(path: string): string | null {
  const match = /^\/orders\/([^/]{1,100})(?:\/|$)/.exec(path);
  if (!match) return null;
  return safeDecodePathSegment(match[1]!);
}

export interface AdminAttempt {
  action: string;
  orderNo: string | null;
}

/**
 * Resolve the stable attempted action and known order identifier from a
 * request path. This is safe for malformed bodies and unknown routes because
 * it uses only the URL path, never request input.
 */
export function resolveAdminAttempt(pathname: string): AdminAttempt {
  const path = normalizePath(pathname);
  const matched = ROUTES.find((route) => route.pattern.test(path));
  return {
    action: matched?.action ?? ADMIN_ACTIONS.UNKNOWN_ROUTE,
    orderNo: extractOrderNo(path),
  };
}

/**
 * Synchronous command execution. Must only be called inside the DO's
 * `transactionSync`; no async work (JWT/HMAC/network) happens here.
 */
export function executeAdminCommand(
  sql: SqlStorage,
  env: Pick<Env, "ENVIRONMENT">,
  cmd: AdminCommand,
): unknown {
  const path = normalizePath(cmd.pathname);
  const attempt = resolveAdminAttempt(cmd.pathname);

  let matchedPath = ROUTES.find((route) => route.pattern.test(path));
  if (!matchedPath) {
    const error = notFound("管理接口不存在");
    error.auditAction = attempt.action;
    error.orderNo = attempt.orderNo;
    throw error;
  }
  if (matchedPath.method !== cmd.method) {
    const error = methodNotAllowed();
    error.auditAction = ADMIN_ACTIONS.METHOD_NOT_ALLOWED;
    error.orderNo = attempt.orderNo;
    throw error;
  }

  const match = path.match(matchedPath.pattern);
  if (!match) {
    const error = notFound("管理接口不存在");
    error.auditAction = matchedPath.action;
    error.orderNo = attempt.orderNo;
    throw error;
  }

  const ctx: AdminContext = {
    sql,
    env,
    cmd,
    now: new Date().toISOString(),
  };
  try {
    return matchedPath.handler(ctx, match);
  } catch (error) {
    if (error instanceof AdminHttpError) {
      error.auditAction ??= matchedPath.action;
      error.orderNo ??= attempt.orderNo;
    }
    throw error;
  }
}

export function adminJsonResponse(
  status: number,
  body: unknown,
  requestId?: string,
): Response {
  const headers: Record<string, string> = {
    "content-type": "application/json; charset=utf-8",
    "cache-control": "no-store",
  };
  if (requestId) headers["x-request-id"] = requestId;
  return new Response(JSON.stringify(body), { status, headers });
}

export function adminErrorResponse(
  status: number,
  code: number,
  message: string,
  requestId?: string,
): Response {
  return adminJsonResponse(
    status,
    { error: { code, message } },
    requestId,
  );
}
