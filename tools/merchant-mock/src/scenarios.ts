/**
 * Scenario registry, strict parameter schemas, one-shot selection helpers and
 * deterministic query evaluation.
 *
 * This module is free of SQLite/Workers runtime state. The DO persists the
 * selected scenario/params and applies the returned state patch inside its
 * synchronous transaction.
 */

import {
  categoryForCode,
  createRejectionFor,
  errorMessage,
  httpStatusFor,
  normalizeScenarioToken,
  scenarioFromCdk,
  type QueueEntry,
  type QueryStatePatch,
  type ScenarioSelection,
} from "./contract";
import type { Env } from "./worker";

export type ScenarioEnvironment = Pick<Env, "ENVIRONMENT">;

export type ScenarioPhase = "create" | "query" | "both";

export interface ScenarioParamSpec {
  type: "integer" | "string" | "boolean";
  minimum?: number;
  maximum?: number;
  enum?: readonly unknown[];
}

export interface ScenarioDefinition {
  id: string;
  phase: ScenarioPhase;
  productionAllowed: boolean;
  params: Record<string, ScenarioParamSpec>;
  allowedCodes?: readonly number[];
}

const PENDING_QUERIES: ScenarioParamSpec = {
  type: "integer",
  minimum: 0,
  maximum: 100_000,
};

const RETRY_AFTER: ScenarioParamSpec = {
  type: "integer",
  minimum: 1,
  maximum: 3_600,
};

const DELAY_MS: ScenarioParamSpec = {
  type: "integer",
  minimum: 0,
  maximum: 10_000,
};

const DELAY_SECONDS: ScenarioParamSpec = {
  type: "integer",
  minimum: 0,
  maximum: 10,
};

const PROTOCOL_VARIANT: ScenarioParamSpec = {
  type: "string",
  enum: ["malformed", "missing_code", "empty_data", "disconnect"],
};

const VERIFICATION_VARIANT: ScenarioParamSpec = {
  type: "string",
  enum: ["succeeded", "empty", "misspelled"],
};

const DISCONNECT: ScenarioParamSpec = { type: "boolean" };

const CODE_FOR = (codes: readonly number[]): ScenarioParamSpec => ({
  type: "integer",
  enum: codes,
});

/**
 * Ordinary business rejections which are safe in production. The production
 * boundary intentionally excludes rate limiting, 5xx, timeouts, malformed
 * protocol responses, card-pool exhaustion and merchant-disabled injection.
 */
const PRODUCTION_ALLOWED_IDS = [
  "success",
  "pending_then_success",
  "manual",
  "pending_then_failed",
  "pending_verification_then_success",
  "verification_needs_attention",
  "verification_unpaid_attention",
  "success_unpaid",
  "verification_unknown_state",
  "query_wrong_attribution",
  "query_wrong_order_no",
  "query_missing_in_batch",
  "query_duplicate_in_batch",
  "query_result_conflict",
  "create_session_expired",
  "create_business_rejected",
  "create_card_not_found",
  "create_card_used",
  "create_idempotency_conflict",
] as const;

const DANGEROUS_IDS = [
  "create_rate_limited",
  "create_server_error",
  "create_maintenance",
  "create_card_unavailable",
  "create_protocol_invalid",
  "create_timeout_before_commit",
  "create_timeout_after_commit",
  "create_merchant_disabled",
  "query_rate_limited",
  "query_server_error",
  "query_bad_json",
  "query_timeout",
] as const;

export const PRODUCTION_ALLOWED_SCENARIOS: readonly string[] =
  PRODUCTION_ALLOWED_IDS;

export const DANGEROUS_SCENARIOS: readonly string[] = DANGEROUS_IDS;

const PRODUCTION_ALLOWED_SET = new Set<string>(
  PRODUCTION_ALLOWED_SCENARIOS,
);
const DANGEROUS_SET = new Set<string>(DANGEROUS_SCENARIOS);

function define(
  id: string,
  phase: ScenarioPhase,
  params: Record<string, ScenarioParamSpec> = {},
  allowedCodes?: readonly number[],
): ScenarioDefinition {
  return {
    id,
    phase,
    productionAllowed: PRODUCTION_ALLOWED_SET.has(id),
    params,
    allowedCodes,
  };
}

const CREATE_CODE_SPECS = {
  session: CODE_FOR([
    40005, 40006, 40007, 40008, 40024, 40025, 40026, 40027,
  ]),
  business: CODE_FOR([40009, 40020]),
  cardUsed: CODE_FOR([40902, 40903]),
  cardUnavailable: CODE_FOR([40012, 40022]),
  rate: CODE_FOR([42902]),
  server: CODE_FOR([50001, 50300]),
  merchantDisabled: CODE_FOR([40301]),
  idempotency: CODE_FOR([40904]),
} as const;

const DEFINITIONS: readonly ScenarioDefinition[] = [
  define("success", "both"),
  define("pending_then_success", "both", {
    pending_queries: PENDING_QUERIES,
    pendingQueries: PENDING_QUERIES,
  }),
  define("manual", "both"),
  define("pending_then_failed", "both", {
    pending_queries: PENDING_QUERIES,
    pendingQueries: PENDING_QUERIES,
  }),
  define("pending_verification_then_success", "both", {
    pending_queries: PENDING_QUERIES,
    pendingQueries: PENDING_QUERIES,
  }),
  define("verification_needs_attention", "both"),
  define("verification_unpaid_attention", "both"),
  define("success_unpaid", "both"),
  define("verification_unknown_state", "both", {
    variant: VERIFICATION_VARIANT,
  }),
  define("query_wrong_attribution", "query"),
  define("query_wrong_order_no", "query"),
  define("query_missing_in_batch", "query"),
  define("query_duplicate_in_batch", "query"),
  define("query_result_conflict", "query"),
  define("query_rate_limited", "query", {
    retry_after_seconds: RETRY_AFTER,
    retryAfterSeconds: RETRY_AFTER,
  }),
  define("query_server_error", "query", {
    code: CREATE_CODE_SPECS.server,
  }),
  define("query_bad_json", "query", { variant: PROTOCOL_VARIANT }),
  define("query_timeout", "query", {
    delay_ms: DELAY_MS,
    delayMs: DELAY_MS,
    delay_seconds: DELAY_SECONDS,
    delaySeconds: DELAY_SECONDS,
    disconnect: DISCONNECT,
  }),
  define("create_session_expired", "create", {
    code: CREATE_CODE_SPECS.session,
  }),
  define("create_business_rejected", "create", {
    code: CREATE_CODE_SPECS.business,
  }),
  define("create_card_not_found", "create"),
  define("create_card_used", "create", {
    code: CREATE_CODE_SPECS.cardUsed,
  }),
  define("create_card_unavailable", "create", {
    code: CREATE_CODE_SPECS.cardUnavailable,
  }),
  define("create_protocol_invalid", "create", {
    variant: PROTOCOL_VARIANT,
  }),
  define("create_rate_limited", "create", {
    code: CREATE_CODE_SPECS.rate,
    retry_after_seconds: RETRY_AFTER,
    retryAfterSeconds: RETRY_AFTER,
  }),
  define("create_server_error", "create", {
    code: CREATE_CODE_SPECS.server,
  }),
  define("create_maintenance", "create", {
    code: CREATE_CODE_SPECS.server,
  }),
  define("create_timeout_before_commit", "create", {
    code: CREATE_CODE_SPECS.server,
    delay_ms: DELAY_MS,
    delayMs: DELAY_MS,
    delay_seconds: DELAY_SECONDS,
    delaySeconds: DELAY_SECONDS,
    disconnect: DISCONNECT,
  }),
  define("create_timeout_after_commit", "create", {
    code: CREATE_CODE_SPECS.server,
    delay_ms: DELAY_MS,
    delayMs: DELAY_MS,
    delay_seconds: DELAY_SECONDS,
    delaySeconds: DELAY_SECONDS,
    disconnect: DISCONNECT,
  }),
  define("create_merchant_disabled", "create", {
    code: CREATE_CODE_SPECS.merchantDisabled,
  }),
  define("create_idempotency_conflict", "create", {
    code: CREATE_CODE_SPECS.idempotency,
  }),
  // Legacy/alias marker used by older local test data. It is safe in local
  // environments but is not a production scenario unless explicitly listed.
  define("pending", "both"),
];

export const SCENARIO_REGISTRY: Readonly<
  Record<string, ScenarioDefinition>
> = Object.fromEntries(DEFINITIONS.map((item) => [item.id, item]));

export class ScenarioValidationError extends Error {
  readonly code = 42200;
  readonly category = "validation";

  constructor(message = "invalid scenario parameters") {
    super(message);
    this.name = "ScenarioValidationError";
  }
}

export class ScenarioForbiddenError extends Error {
  readonly code = 42200;
  readonly category = "production_scenario_blocked";

  constructor(message = "production scenario is not allowed") {
    super(message);
    this.name = "ScenarioForbiddenError";
  }
}

function isPlainRecord(value: unknown): value is Record<string, unknown> {
  return (
    typeof value === "object" &&
    value !== null &&
    !Array.isArray(value) &&
    Object.getPrototypeOf(value) === Object.prototype
  );
}

function isIntegerInRange(
  value: unknown,
  spec: ScenarioParamSpec,
): value is number {
  return (
    typeof value === "number" &&
    Number.isInteger(value) &&
    (spec.minimum === undefined || value >= spec.minimum) &&
    (spec.maximum === undefined || value <= spec.maximum)
  );
}

const CANONICAL_ALIASES: Readonly<Record<string, string>> = {
  pending_queries: "pendingQueries",
  retry_after_seconds: "retryAfterSeconds",
  delay_ms: "delayMs",
  delay_seconds: "delaySeconds",
};

/**
 * Validate and canonicalize scenario parameters. Unknown keys, wrong types,
 * out-of-range numeric values and unsupported enum values are rejected. The
 * error message never contains an attacker-supplied key or value.
 */
export function validateScenarioParams(
  scenario: string,
  rawParams: unknown,
): Record<string, unknown> {
  const definition = SCENARIO_REGISTRY[scenario];
  if (!definition) {
    throw new ScenarioValidationError("unknown scenario");
  }
  if (rawParams === undefined || rawParams === null) return {};
  if (!isPlainRecord(rawParams)) {
    throw new ScenarioValidationError("invalid scenario parameters");
  }

  const normalized: Record<string, unknown> = {};
  for (const [rawKey, rawValue] of Object.entries(rawParams)) {
    const key = CANONICAL_ALIASES[rawKey] ?? rawKey;
    const spec = definition.params[key];
    if (!spec) {
      throw new ScenarioValidationError("unknown scenario parameter");
    }
    if (rawValue === undefined) continue;

    if (spec.type === "integer") {
      if (!isIntegerInRange(rawValue, spec)) {
        throw new ScenarioValidationError("invalid parameter value");
      }
      if (spec.enum && !spec.enum.includes(rawValue)) {
        throw new ScenarioValidationError("invalid parameter value");
      }
    } else if (spec.type === "boolean") {
      if (typeof rawValue !== "boolean") {
        throw new ScenarioValidationError("invalid parameter value");
      }
    } else {
      if (typeof rawValue !== "string" || rawValue.length > 100) {
        throw new ScenarioValidationError("invalid parameter value");
      }
      if (spec.enum && !spec.enum.includes(rawValue)) {
        throw new ScenarioValidationError("invalid parameter value");
      }
    }

    normalized[key] = rawValue;
  }

  if (
    normalized.delaySeconds !== undefined &&
    normalized.delayMs === undefined
  ) {
    normalized.delayMs =
      Math.round(Number(normalized.delaySeconds) * 1000);
    delete normalized.delaySeconds;
  }

  return normalized;
}

/**
 * Production guard. Local/test environments permit all registered scenarios;
 * production only permits the explicit safe list and parameter schemas.
 */
export function assertScenarioAllowed(
  env: ScenarioEnvironment,
  scenario: string,
  params: unknown = {},
): void {
  validateScenarioParams(scenario, params);
  if (
    env.ENVIRONMENT === "production" &&
    !PRODUCTION_ALLOWED_SET.has(scenario)
  ) {
    throw new ScenarioForbiddenError();
  }
}

export function isDangerousScenarioName(scenario: unknown): boolean {
  if (typeof scenario !== "string") return false;
  const normalized = normalizeScenarioToken(scenario);
  return DANGEROUS_SET.has(normalized) || DANGEROUS_SET.has(scenario.trim());
}

const DANGEROUS_INJECTED_PARAM_KEYS = new Set([
  "delayms",
  "delay_seconds",
  "delayseconds",
  "timeoutms",
  "timeout_seconds",
  "timeoutseconds",
  "disconnect",
  "dropconnection",
  "closeconnection",
]);

/**
 * Cheap Worker-entry detector. It only inspects top-level `scenario` and
 * `params` shape; it never reads or logs token/email/CDK values.
 */
export function hasDangerousRequestInjection(body: unknown): boolean {
  if (!isPlainRecord(body)) return false;
  if (isDangerousScenarioName(body.scenario)) return true;

  const params = body.params;
  if (!isPlainRecord(params)) return false;
  return Object.keys(params).some((key) =>
    DANGEROUS_INJECTED_PARAM_KEYS.has(
      key.toLowerCase().replace(/[^a-z0-9]/g, ""),
    ),
  );
}

export interface CreateSelection {
  selection: ScenarioSelection;
  remainingQueue: QueueEntry[];
}

/**
 * Priority: manual override > one-shot queue > CDK marker > configured default.
 * The queue is returned with its first entry removed so the DO can persist the
 * atomic consumption in the same transaction as the create attempt.
 */
export function selectCreateScenario(input: {
  queue: readonly QueueEntry[];
  cardKey: string;
  defaultScenario: string;
  manualOverride?: boolean;
}): CreateSelection {
  if (input.manualOverride === true) {
    return {
      selection: {
        name: "manual",
        params: {},
        source: "manual",
      },
      remainingQueue: [...input.queue],
    };
  }

  if (input.queue.length > 0) {
    const [entry, ...remaining] = input.queue;
    return {
      selection: {
        name: entry.scenario,
        params: entry.params,
        source: "queue",
      },
      remainingQueue: remaining,
    };
  }

  const cdk = scenarioFromCdk(input.cardKey);
  if (cdk) {
    return { selection: cdk, remainingQueue: [] };
  }

  return {
    selection: {
      name: input.defaultScenario || "manual",
      params: {},
      source: "default",
    },
    remainingQueue: [],
  };
}

export type CreateScenarioOutcome =
  | {
      kind: "accept";
      params: Record<string, unknown>;
    }
  | {
      kind: "error";
      reason: "validation" | "forbidden" | "rejection";
      status: number;
      code: number;
      message: string;
      category: string;
      headers?: Record<string, string>;
      rawBody?: string;
      delayMs?: number;
      delayAfterCommit?: boolean;
      params: Record<string, unknown>;
    };

function fixedError(
  reason: "validation" | "forbidden",
  params: Record<string, unknown> = {},
): CreateScenarioOutcome {
  const code = 42200;
  return {
    kind: "error",
    reason,
    status: httpStatusFor(code),
    code,
    message: errorMessage(code),
    category: categoryForCode(code),
    params,
  };
}

function protocolResponse(
  params: Record<string, unknown>,
): CreateScenarioOutcome {
  const variant =
    typeof params.variant === "string" ? params.variant : "malformed";
  const message = errorMessage(42200);

  if (variant === "missing_code") {
    return {
      kind: "error",
      reason: "rejection",
      status: 200,
      code: 0,
      message,
      category: "protocol_error",
      rawBody: JSON.stringify({ message, data: null }),
      params,
    };
  }

  if (variant === "empty_data") {
    return {
      kind: "error",
      reason: "rejection",
      status: 200,
      code: 0,
      message: "success",
      category: "protocol_error",
      rawBody: JSON.stringify({
        code: 0,
        message: "success",
        data: null,
      }),
      params,
    };
  }

  return {
    kind: "error",
    reason: "rejection",
    status: 422,
    code: 42200,
    message,
    category: "protocol_error",
    rawBody: `{"code":42200,"message":${JSON.stringify(message)},"data":`,
    params,
  };
}

/**
 * Resolve strict params, the production boundary and deterministic create
 * rejection/timeout/protocol behavior. The DO persists queue consumption and
 * audit rows before returning this outcome.
 */
export function createScenarioOutcome(
  selection: ScenarioSelection,
  env: ScenarioEnvironment,
): CreateScenarioOutcome {
  let params: Record<string, unknown>;
  try {
    params = validateScenarioParams(selection.name, selection.params);
    assertScenarioAllowed(env, selection.name, params);
  } catch (error) {
    if (error instanceof ScenarioForbiddenError) {
      return fixedError("forbidden");
    }
    return fixedError("validation");
  }

  if (selection.name === "create_protocol_invalid") {
    return protocolResponse(params);
  }

  if (
    selection.name === "create_timeout_before_commit" ||
    selection.name === "create_timeout_after_commit"
  ) {
    const code =
      typeof params.code === "number" ? params.code : 50001;
    const delayMs =
      typeof params.delayMs === "number" ? params.delayMs : 0;
    return {
      kind: "error",
      reason: "rejection",
      status: httpStatusFor(code),
      code,
      message: errorMessage(code),
      category: categoryForCode(code),
      delayMs,
      delayAfterCommit:
        selection.name === "create_timeout_after_commit",
      params,
    };
  }

  const rejection = createRejectionFor({
    ...selection,
    params,
  });
  if (rejection) {
    return {
      kind: "error",
      reason: "rejection",
      status: rejection.httpStatus,
      code: rejection.code,
      message: rejection.message,
      category: rejection.category,
      headers:
        rejection.retryAfterSeconds === undefined
          ? undefined
          : {
              "retry-after": String(rejection.retryAfterSeconds),
            },
      params,
    };
  }

  return { kind: "accept", params };
}

export interface ScenarioOrder {
  orderNo: string;
  status: string;
  paymentConfirmed: number | boolean;
  verificationState: string | null;
  verificationReason: string | null;
  failureReason: string | null;
  finishedAt: string | null;
  manualOverride: number | boolean;
  cardKey?: string | null;
  planType?: string | null;
  email?: string | null;
}

export interface QueryDisplayOverrides {
  [key: string]: unknown;
}

export type QueryScenarioEvaluation =
  | {
      kind: "advance";
      patch: QueryStatePatch;
      displayOverrides?: QueryDisplayOverrides;
      extraDisplayOverrides?: QueryDisplayOverrides[];
    }
  | { kind: "omit" }
  | {
      kind: "fault";
      status: number;
      code: number;
      message: string;
      category: string;
      headers?: Record<string, string>;
      rawBody?: string;
      delayMs?: number;
    }
  | {
      kind: "error";
      status: number;
      code: number;
      message: string;
      category: string;
      headers?: Record<string, string>;
    };

const TERMINAL_STATUSES = new Set(["success", "failed"]);
const CHECKING_REASON = "订阅核验进行中，请等待商家确认";
const PAID_ATTENTION_REASON =
  "支付已成功，首次核验未确认目标订阅，请人工核实。";
const UNPAID_ATTENTION_REASON =
  "支付已提交，首次核验未确认最终结果，请人工核实。";
const UNKNOWN_VERIFICATION_REASON =
  "订阅核验状态无法识别，请人工核实。";
const VERIFICATION_SUCCEEDED_REASON = "订阅核验已完成";

function failureFingerprint(orderNo: string): string {
  const hex = orderNo.replace(/[^0-9a-fA-F]/g, "").toLowerCase();
  if (hex.length >= 12) return hex.slice(-12);

  let hash = 0xcbf29ce484222325n;
  for (const char of orderNo) {
    hash ^= BigInt(char.charCodeAt(0));
    hash = (hash * 0x100000001bn) & 0xffffffffffffffffn;
  }
  return hash.toString(16).padStart(16, "0").slice(-12);
}

function advance(
  patch: QueryStatePatch,
  display?: QueryDisplayOverrides,
  extras?: QueryDisplayOverrides[],
): QueryScenarioEvaluation {
  return {
    kind: "advance",
    patch,
    displayOverrides: display,
    extraDisplayOverrides: extras,
  };
}

function fault(
  code: number,
  category: string,
  headers?: Record<string, string>,
  rawBody?: string,
  delayMs?: number,
): QueryScenarioEvaluation {
  return {
    kind: "fault",
    status: httpStatusFor(code),
    code,
    message: errorMessage(code),
    category,
    headers,
    rawBody,
    delayMs,
  };
}

function queryError(
  error: ScenarioValidationError | ScenarioForbiddenError,
): QueryScenarioEvaluation {
  return {
    kind: "error",
    status: httpStatusFor(error.code),
    code: error.code,
    message: errorMessage(error.code),
    category: error.category,
  };
}

function pollingThreshold(params: Record<string, unknown>): number {
  return typeof params.pendingQueries === "number"
    ? params.pendingQueries
    : 1;
}

/**
 * Evaluate one stored order against its scenario and current query step.
 *
 * `stepIndex` is the number of prior successful query polls. State patches
 * deliberately exclude `stepIndex`/`updatedAt`; the DO always advances those
 * and uses `nextStateVersion` to decide whether `state_version` changes.
 */
export function evaluateScenario(
  order: ScenarioOrder,
  scenario: string,
  stepIndex: number,
  params: unknown,
  env: ScenarioEnvironment,
  now: string = new Date().toISOString(),
): QueryScenarioEvaluation {
  let normalized: Record<string, unknown>;
  try {
    normalized = validateScenarioParams(scenario, params);
    assertScenarioAllowed(env, scenario, normalized);
  } catch (error) {
    if (
      error instanceof ScenarioValidationError ||
      error instanceof ScenarioForbiddenError
    ) {
      return queryError(error);
    }
    throw error;
  }

  if (scenario === "query_rate_limited") {
    const retryAfter =
      typeof normalized.retryAfterSeconds === "number"
        ? normalized.retryAfterSeconds
        : 30;
    return fault(
      42902,
      "rate_limited",
      { "retry-after": String(retryAfter) },
    );
  }

  if (scenario === "query_server_error") {
    const code =
      typeof normalized.code === "number" ? normalized.code : 50001;
    return fault(code, categoryForCode(code));
  }

  if (scenario === "query_bad_json") {
    const body = `{"code":0,"message":"success","data":`;
    return {
      kind: "fault",
      status: 422,
      code: 42200,
      message: errorMessage(42200),
      category: "protocol_error",
      rawBody: body,
    };
  }

  if (scenario === "query_timeout") {
    const delayMs =
      typeof normalized.delayMs === "number" ? normalized.delayMs : 0;
    return fault(50001, "timeout", undefined, undefined, delayMs);
  }

  if (scenario === "query_missing_in_batch") {
    return { kind: "omit" };
  }

  if (scenario === "query_wrong_attribution") {
    return advance(
      {},
      {
        card_key: "MOCK001-MOCK-WRONG-ATTRIBUTION-0001",
        plan_type: "pro5",
        email: "wrong-attribution@example.invalid",
      },
    );
  }

  if (scenario === "query_wrong_order_no") {
    return advance(
      {},
      { order_no: "00000000-0000-4000-8000-ffffffffffff" },
    );
  }

  if (scenario === "query_duplicate_in_batch") {
    return advance({}, undefined, [{}]);
  }

  if (scenario === "query_result_conflict") {
    const isSuccess = order.status === "success";
    return advance(
      {},
      undefined,
      [
        {
          status: isSuccess ? "processing" : "success",
          payment_confirmed: !Number(order.paymentConfirmed),
          subscription_verification_state: isSuccess
            ? "checking"
            : "succeeded",
          subscription_verification_reason: isSuccess
            ? CHECKING_REASON
            : VERIFICATION_SUCCEEDED_REASON,
          failure_reason: isSuccess
            ? null
            : `upstream_failed:unclassified:${failureFingerprint(
                order.orderNo,
              )}`,
          finished_at: isSuccess ? null : now,
        },
      ],
    );
  }

  // A terminal order never automatically moves backwards. Its query counter
  // still advances in the DO, but no versioned field is written.
  if (TERMINAL_STATUSES.has(order.status)) {
    return advance({});
  }

  const manual = Number(order.manualOverride) === 1;
  if (manual || scenario === "manual") {
    return advance({});
  }

  if (scenario === "success") {
    return advance({
      status: "success",
      paymentConfirmed: true,
      finishedAt: order.finishedAt ?? now,
    });
  }

  if (scenario === "success_unpaid") {
    return advance({
      status: "success",
      paymentConfirmed: false,
      finishedAt: order.finishedAt ?? now,
    });
  }

  if (scenario === "pending_then_success") {
    if (stepIndex < pollingThreshold(normalized)) {
      return advance({});
    }
    return advance({
      status: "success",
      paymentConfirmed: true,
      finishedAt: order.finishedAt ?? now,
    });
  }

  if (scenario === "pending_then_failed") {
    if (stepIndex < pollingThreshold(normalized)) {
      return advance({});
    }
    return advance({
      status: "failed",
      paymentConfirmed: false,
      failureReason: `upstream_failed:unclassified:${failureFingerprint(
        order.orderNo,
      )}`,
      finishedAt: order.finishedAt ?? now,
    });
  }

  if (scenario === "pending_verification_then_success") {
    if (stepIndex < pollingThreshold(normalized)) {
      return advance({
        status: "pending_verification",
        paymentConfirmed: true,
        verificationState: "checking",
        verificationReason: CHECKING_REASON,
      });
    }
    return advance({
      status: "success",
      paymentConfirmed: true,
      verificationState: "succeeded",
      verificationReason: VERIFICATION_SUCCEEDED_REASON,
      finishedAt: order.finishedAt ?? now,
    });
  }

  if (scenario === "verification_needs_attention") {
    return advance({
      status: "pending_verification",
      paymentConfirmed: true,
      verificationState: "needs_attention",
      verificationReason: PAID_ATTENTION_REASON,
    });
  }

  if (scenario === "verification_unpaid_attention") {
    return advance({
      status: "pending_verification",
      paymentConfirmed: false,
      verificationState: "needs_attention",
      verificationReason: UNPAID_ATTENTION_REASON,
    });
  }

  if (scenario === "verification_unknown_state") {
    const variant =
      typeof normalized.variant === "string"
        ? normalized.variant
        : "succeeded";
    const verificationState =
      variant === "empty"
        ? ""
        : variant === "misspelled"
          ? "checking_unrecognized"
          : "succeeded";
    return advance({
      status: "pending_verification",
      paymentConfirmed: true,
      verificationState,
      verificationReason: UNKNOWN_VERIFICATION_REASON,
    });
  }

  // Unknown registered create-only scenarios have no query transition.
  return advance({});
}

/** Short alias used by the task contract. */
export const evaluate = evaluateScenario;
