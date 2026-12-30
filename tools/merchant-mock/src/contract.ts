/**
 * Create-order contract for the merchant mock.
 *
 * This module is intentionally free of Durable Object / SQLite dependencies so
 * the canonicalization, validation and error mapping can be unit tested. All
 * HMAC/SHA-256 work is asynchronous and must be awaited *outside* a SQLite
 * `transactionSync` callback.
 */

export type PlanType = "plus" | "pro5" | "pro20" | "pro50" | "mock001";

/** Domain-separated HMAC prefixes. The card domain is reserved for CDK
 *  fingerprinting in audit/log correlation (the CDK itself is echoed and
 *  stored for the active-claim unique index; it never reaches request logs). */
export const HMAC_DOMAINS = {
  token: "mock:token:v1:",
  account: "mock:account:v1:",
  card: "mock:card:v1:",
  adminActor: "mock:admin-actor:v1:",
} as const;

export const ORDER_TYPE_CARD_KEY = "card_key";
export const ORDER_NO_PREFIX = "00000000-0000-4000-8000-";

const EMAIL_RE = /^[^\s@]+@[^\s@]+\.[^\s@]{2,}$/;
const MAX_CARD_KEY_LENGTH = 128;
const MAX_IDEMPOTENCY_BYTES = 128;
const MAX_ACCOUNT_ID_LENGTH = 255;
const MAX_EMAIL_LENGTH = 255;

const CDK_MARKER_RE =
  /^(PLUS|PRO5|PRO20|PRO50|MOCK001)-MOCK-([A-Z0-9_]+)-(\d+)$/;

const PLAN_PREFIXES: Record<string, PlanType> = {
  PLUS: "plus",
  PRO5: "pro5",
  PRO20: "pro20",
  PRO50: "pro50",
  MOCK001: "mock001",
};

/** Stable, redacted merchant-facing error catalogue. Every message is fixed;
 *  no request value (token, email, CDK, API key) is interpolated. */
export interface ErrorSpec {
  http: number;
  message: string;
  category: string;
}

export const ERROR_CODES: Record<number, ErrorSpec> = {
  40106: {
    http: 401,
    message: "缺少或无效的 API Key；重新生成后请更新调用方配置",
    category: "unauthorized",
  },
  40107: {
    http: 401,
    message: "缺少或无效的 API Key；重新生成后请更新调用方配置",
    category: "unauthorized",
  },
  40301: {
    http: 403,
    message: "商户已停用，请联系平台管理员",
    category: "merchant_disabled",
  },
  40005: {
    http: 400,
    message: "Session 缺少有效字段，请提交完整 Session JSON",
    category: "session_expired",
  },
  40006: {
    http: 400,
    message: "Session 缺少有效字段，请提交完整 Session JSON",
    category: "session_expired",
  },
  40007: {
    http: 400,
    message: "Session 缺少有效字段，请提交完整 Session JSON",
    category: "session_expired",
  },
  40008: {
    http: 400,
    message: "Session 缺少有效字段，请提交完整 Session JSON",
    category: "session_expired",
  },
  40009: {
    http: 400,
    message: "请求的业务校验未通过，请检查卡密、套餐或账户信息",
    category: "business_rejected",
  },
  40012: {
    http: 400,
    message: "没有可用卡片，请检查商户卡池",
    category: "card_unavailable",
  },
  40020: {
    http: 400,
    message: "ChatGPT Token 无效或已过期。",
    category: "business_rejected",
  },
  40022: {
    http: 400,
    message: "积分不足，请补充积分或等待在途订单释放预留",
    category: "insufficient_balance",
  },
  40024: {
    http: 400,
    message:
      "ChatGPT accessToken 格式或有效期无效，请重新获取 Session",
    category: "session_expired",
  },
  40025: {
    http: 400,
    message:
      "ChatGPT accessToken 格式或有效期无效，请重新获取 Session",
    category: "session_expired",
  },
  40026: {
    http: 400,
    message:
      "ChatGPT accessToken 格式或有效期无效，请重新获取 Session",
    category: "session_expired",
  },
  40027: {
    http: 400,
    message:
      "ChatGPT accessToken 格式或有效期无效，请重新获取 Session",
    category: "session_expired",
  },
  40402: {
    http: 404,
    message: "卡密不存在或不属于当前商户",
    category: "card_not_found",
  },
  40400: {
    http: 404,
    message: "请求的资源不存在",
    category: "route_not_found",
  },
  40403: {
    http: 404,
    message: "订单不存在",
    category: "order_not_found",
  },
  40902: {
    http: 409,
    message: "卡密已使用，请勿重复提交",
    category: "cdk_conflict",
  },
  40903: {
    http: 409,
    message: "卡密不可用或已停用",
    category: "cdk_disabled",
  },
  40904: {
    http: 409,
    message: "同一幂等键用于不同请求；重试时应保持原内容",
    category: "idempotency_conflict",
  },
  42200: {
    http: 422,
    message: "请求字段类型、必填项或格式无效",
    category: "validation",
  },
  42902: {
    http: 429,
    message: "请求过于频繁，请降低频率并延迟重试",
    category: "rate_limited",
  },
  50300: {
    http: 503,
    message: "服务维护中，请稍后重试",
    category: "maintenance",
  },
  50001: {
    http: 500,
    message: "服务异常，请稍后重试",
    category: "internal_error",
  },
};

export function errorMessage(code: number): string {
  return ERROR_CODES[code]?.message ?? ERROR_CODES[50001].message;
}

export function httpStatusFor(code: number): number {
  return ERROR_CODES[code]?.http ?? 500;
}

export function categoryForCode(code: number): string {
  return ERROR_CODES[code]?.category ?? "business_rejected";
}

export interface IdempotencyKeyResult {
  ok: boolean;
  /** Trimmed key, or null when the header was absent (missing is legal). */
  key: string | null;
}

/**
 * A present Idempotency-Key must be 1–128 bytes after trimming. Absence is
 * legal: no idempotency record is written and duplicate orders are allowed.
 * Non-string values (only reachable from a direct programmatic caller) are
 * rejected.
 */
export function validateIdempotencyKey(
  value: unknown,
): IdempotencyKeyResult {
  if (value === null || value === undefined) {
    return { ok: true, key: null };
  }
  if (typeof value !== "string") {
    return { ok: false, key: null };
  }
  const trimmed = value.trim();
  if (trimmed.length === 0) {
    return { ok: false, key: null };
  }
  const bytes = new TextEncoder().encode(trimmed).byteLength;
  if (bytes < 1 || bytes > MAX_IDEMPOTENCY_BYTES) {
    return { ok: false, key: null };
  }
  return { ok: true, key: trimmed };
}

export interface NormalizedCreate {
  orderType: typeof ORDER_TYPE_CARD_KEY;
  cardKey: string;
  email: string;
  accountId: string;
  accessToken: string;
  sessionToken: string;
  /** Which accepted session credential carried the value. */
  sessionField: "sessionToken" | "session" | "cookie";
  tokenFieldNames: string[];
}

export type CreateValidationResult =
  | { ok: true; value: NormalizedCreate }
  | { ok: false; httpStatus: number; code: number };

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return (
    typeof value === "object" &&
    value !== null &&
    !Array.isArray(value)
  );
}

function jwtPayloadErrorCode(
  token: string,
  nowMs: number = Date.now(),
): number | null {
  const parts = token.split(".");
  if (parts.length !== 3) return 40024;

  let payload: unknown;
  try {
    const base64 = parts[1]
      .replace(/-/g, "+")
      .replace(/_/g, "/")
      .padEnd(
        parts[1].length + ((4 - (parts[1].length % 4)) % 4),
        "=",
      );
    payload = JSON.parse(atob(base64));
  } catch {
    return 40024;
  }
  if (!isPlainObject(payload)) return 40024;

  const exp = payload.exp;
  if (typeof exp !== "number" || !Number.isFinite(exp)) {
    return 40025;
  }
  if (exp * 1000 <= nowMs) return 40026;

  // iat is required by the merchant contract ("valid iat/exp"). An invalid
  // issued-at, or a token that is not yet valid via nbf, is a format/validity
  // rejection in the 40024–40027 band.
  const iat = payload.iat;
  if (typeof iat !== "number" || !Number.isFinite(iat)) {
    return 40027;
  }
  const nbf = payload.nbf;
  if (
    nbf !== undefined &&
    (typeof nbf !== "number" ||
      !Number.isFinite(nbf) ||
      nbf * 1000 > nowMs)
  ) {
    return 40027;
  }
  return null;
}

interface SessionCredential {
  value: string;
  field: "sessionToken" | "session" | "cookie";
}

function resolveSession(
  token: Record<string, unknown>,
  root: Record<string, unknown>,
  cookieHeader: string | null,
): { credential: SessionCredential | null; malformed: boolean } {
  const candidates: Array<{
    value: unknown;
    field: SessionCredential["field"];
  }> = [
    { value: token.sessionToken, field: "sessionToken" },
    { value: root.session, field: "session" },
    { value: root.cookie, field: "cookie" },
  ];

  for (const candidate of candidates) {
    if (candidate.value === null || candidate.value === undefined) continue;
    if (typeof candidate.value !== "string") {
      return { credential: null, malformed: true };
    }
    const trimmed = candidate.value.trim();
    if (trimmed.length > 0) {
      return {
        credential: { value: trimmed, field: candidate.field },
        malformed: false,
      };
    }
  }

  if (cookieHeader && cookieHeader.trim().length > 0) {
    // Only the known ChatGPT session cookie names count as a session
    // credential; unrelated cookies are ignored. Capture the cookie value
    // (never the raw header) so it can be keyed-hashed as the session
    // fingerprint; the raw value is never persisted or logged.
    const sessionCookieRe =
      /(?:^|;\s*)(?:session|session_token|next-auth\.session-token|__Secure-next-auth\.session-token)\s*=\s*([^;\s]+)/i;
    const match = cookieHeader.match(sessionCookieRe);
    if (match) {
      return {
        credential: { value: match[1], field: "cookie" },
        malformed: false,
      };
    }
  }

  return { credential: null, malformed: false };
}

/**
 * Validate a card_key create request. Structural/required-field problems use
 * 42200; missing/invalid session credentials use the merchant's 40005–40008
 * and 40024–40027 bands. The request body is the parsed JSON object.
 */
export function validateCreateBody(
  body: unknown,
  options: { cookieHeader?: string | null; nowMs?: number } = {},
): CreateValidationResult {
  const fail = (httpStatus: number, code: number) => ({
    ok: false as const,
    httpStatus,
    code,
  });

  if (!isPlainObject(body)) return fail(422, 42200);
  const root = body;

  if (root.orderType !== ORDER_TYPE_CARD_KEY) {
    return fail(422, 42200);
  }

  const cardKey = root.cardKey;
  if (
    typeof cardKey !== "string" ||
    cardKey.trim().length === 0 ||
    cardKey.trim().length > MAX_CARD_KEY_LENGTH
  ) {
    return fail(422, 42200);
  }
  const normalizedCardKey = cardKey.trim();

  const token = root.token;
  if (!isPlainObject(token)) return fail(422, 42200);
  const user = token.user;
  const account = token.account;
  if (!isPlainObject(user) || !isPlainObject(account)) {
    return fail(422, 42200);
  }

  const emailRaw = user.email;
  if (typeof emailRaw !== "string") {
    return fail(422, 42200);
  }
  const normalizedEmail = emailRaw.trim();
  if (
    normalizedEmail.length === 0 ||
    normalizedEmail.length > MAX_EMAIL_LENGTH
  ) {
    return fail(422, 42200);
  }
  const email = normalizedEmail.toLowerCase();
  if (!EMAIL_RE.test(email)) return fail(422, 42200);

  const accountRaw = account.id;
  if (
    typeof accountRaw !== "string" ||
    accountRaw.trim().length === 0 ||
    accountRaw.trim().length > MAX_ACCOUNT_ID_LENGTH
  ) {
    return fail(422, 42200);
  }
  const accountId = accountRaw.trim();

  // accessToken: absent/blank -> 40005; wrong type or malformed/expired JWT
  // -> 40024–40027.
  const accessRaw = token.accessToken;
  if (
    accessRaw === null ||
    accessRaw === undefined ||
    (typeof accessRaw === "string" && accessRaw.trim().length === 0)
  ) {
    return fail(400, 40005);
  }
  if (typeof accessRaw !== "string") return fail(400, 40024);
  const accessToken = accessRaw.trim();
  const jwtError = jwtPayloadErrorCode(accessToken, options.nowMs);
  if (jwtError !== null) return fail(400, jwtError);

  // Session credential: malformed non-string field -> 40007, entirely missing
  // -> 40006. 40008 (refresh/account inconsistency) is injected by the
  // create_session_expired scenario because this mock performs no upstream
  // account probe.
  const session = resolveSession(
    token,
    root,
    options.cookieHeader ?? null,
  );
  if (session.malformed) return fail(400, 40007);
  if (!session.credential) return fail(400, 40006);

  const tokenFieldNames = [
    "user.email",
    "account.id",
    "accessToken",
  ];
  if (session.credential.field === "sessionToken") {
    tokenFieldNames.push("sessionToken");
  } else if (session.credential.field === "session") {
    tokenFieldNames.push("session");
  } else {
    tokenFieldNames.push("cookie");
  }

  return {
    ok: true,
    value: {
      orderType: ORDER_TYPE_CARD_KEY,
      cardKey: normalizedCardKey,
      email,
      accountId,
      accessToken,
      sessionToken: session.credential.value,
      sessionField: session.credential.field,
      tokenFieldNames,
    },
  };
}

// ---------------------------------------------------------------------------
// Query contract (Task 3). `order_no` is a single UUID string or an array of
// 1–100 UUID strings. Validation is deliberately structural (the merchant
// contract does not impose a UUID regex on the query field).
// ---------------------------------------------------------------------------

export const MAX_QUERY_BATCH = 100;
export const MAX_QUERY_ORDER_NO_LENGTH = 100;

export type QueryMode = "single" | "batch";

export interface ValidatedQueryOrderNos {
  mode: QueryMode;
  /** Trimmed order numbers in request order; duplicates are preserved. */
  orderNos: string[];
}

export type QueryValidationResult =
  | { ok: true; value: ValidatedQueryOrderNos }
  | { ok: false };

function isValidOrderNoString(value: unknown): value is string {
  if (typeof value !== "string") return false;
  const trimmed = value.trim();
  return (
    trimmed.length > 0 &&
    trimmed.length <= MAX_QUERY_ORDER_NO_LENGTH
  );
}

/**
 * Validate the parsed `POST /orders/query` body. A scalar string is a
 * single-order request (the response is an object); an array is a batch
 * (the response is always an array). Empty arrays, batches over 100 entries,
 * empty/over-long/non-string values and a missing `order_no` field are all
 * 42200. Duplicates are kept in `orderNos` so the caller can hash the raw
 * request and assemble positional responses.
 */
export function validateQueryBody(body: unknown): QueryValidationResult {
  if (!isPlainObject(body)) return { ok: false };
  if (!Object.prototype.hasOwnProperty.call(body, "order_no")) {
    return { ok: false };
  }

  const raw = body.order_no;

  if (typeof raw === "string") {
    if (!isValidOrderNoString(raw)) return { ok: false };
    return {
      ok: true,
      value: { mode: "single", orderNos: [raw.trim()] },
    };
  }

  if (Array.isArray(raw)) {
    if (raw.length === 0 || raw.length > MAX_QUERY_BATCH) {
      return { ok: false };
    }
    const orderNos: string[] = [];
    for (const item of raw) {
      if (!isValidOrderNoString(item)) return { ok: false };
      orderNos.push(item.trim());
    }
    return { ok: true, value: { mode: "batch", orderNos } };
  }

  return { ok: false };
}

const BEIJING_OFFSET_MS = 8 * 60 * 60 * 1000;

/**
 * Format a stored UTC timestamp as merchant-facing Beijing time
 * `YYYY-MM-DD HH:mm:ss`. Null/undefined/empty/unparseable values become null
 * (the schema timestamps are always ISO-8601 UTC). A timezone-less value is
 * interpreted as UTC, matching the `strftime('%Y-%m-%dT%H:%M:%fZ')` default.
 */
export function formatBeijingTime(
  value: string | null | undefined,
): string | null {
  if (value === null || value === undefined || value === "") {
    return null;
  }
  let iso = value;
  if (!/[zZ]|[+-]\d{2}:?\d{2}$/.test(iso)) {
    iso = `${iso.replace(" ", "T")}Z`;
  }
  const time = Date.parse(iso);
  if (Number.isNaN(time)) return null;

  const shifted = new Date(time + BEIJING_OFFSET_MS);
  const pad = (part: number) => String(part).padStart(2, "0");
  return (
    `${shifted.getUTCFullYear()}-${pad(shifted.getUTCMonth() + 1)}-` +
    `${pad(shifted.getUTCDate())} ` +
    `${pad(shifted.getUTCHours())}:${pad(shifted.getUTCMinutes())}:` +
    `${pad(shifted.getUTCSeconds())}`
  );
}

/** Parse a JSON TEXT column; null/invalid JSON becomes null. */
export function parseJsonColumn(value: unknown): unknown {
  if (value === null || value === undefined) return null;
  if (typeof value !== "string") return value;
  try {
    return JSON.parse(value);
  } catch {
    return null;
  }
}

/**
 * The subset of an order row that participates in optimistic state
 * versioning. Pure `step_index`/`updated_at` advancement and retry metadata
 * deliberately do **not** bump `state_version`; only status, verification
 * state/reason, payment confirmation, terminal finalization and manual
 * override do.
 */
export interface QueryStateFields {
  status: string;
  verificationState: string | null;
  verificationReason: string | null;
  paymentConfirmed: boolean | number;
  manualOverride: boolean | number;
  finishedAt: string | null;
}

export interface QueryStatePatch extends Partial<QueryStateFields> {
  /** Persisted failure text; the status transition itself bumps version. */
  failureReason?: string | null;
  /** Accepted for call-site convenience but excluded from the version rule. */
  stepIndex?: number;
  updatedAt?: string;
}

const VERSIONED_STATE_KEYS: ReadonlyArray<keyof QueryStateFields> = [
  "status",
  "verificationState",
  "verificationReason",
  "paymentConfirmed",
  "manualOverride",
  "finishedAt",
];

function normalizeVersionedValue(
  value: unknown,
): string | number | null {
  if (value === true) return 1;
  if (value === false) return 0;
  if (value === undefined) return null;
  return value as string | number | null;
}

/**
 * Return `currentVersion + 1` when the patch changes a versioned key,
 * otherwise the unchanged version. `stepIndex` and `updatedAt` are ignored
 * for merchant query advancement and scenario evaluation. Explicit admin
 * step writes pass `stepChanged: true` so each optimistic-lock mutation is
 * still a new version.
 */
export function nextStateVersion(
  currentVersion: number,
  before: QueryStateFields,
  patch: QueryStatePatch,
  options: { stepChanged?: boolean } = {},
): number {
  for (const key of VERSIONED_STATE_KEYS) {
    if (!Object.prototype.hasOwnProperty.call(patch, key)) continue;
    const next = normalizeVersionedValue(patch[key]);
    const previous = normalizeVersionedValue(before[key]);
    if (next !== previous) return currentVersion + 1;
  }
  if (options.stepChanged === true) return currentVersion + 1;
  return currentVersion;
}

/** Map a CDK first segment (the plan prefix) to the internal plan code. */
export function derivePlanType(cardKey: string): PlanType | null {
  const prefix = cardKey.trim().split("-")[0]?.toUpperCase();
  if (!prefix) return null;
  return PLAN_PREFIXES[prefix] ?? null;
}

/** Mask an email the same way as the Go credential layer:
 *  `b***@e***.com`; invalid input becomes `***`. */
export function maskEmail(email: string): string {
  const value = email.trim();
  const at = value.indexOf("@");
  if (at <= 0 || at === value.length - 1) return "***";
  const local = value.slice(0, at);
  const domain = value.slice(at + 1);
  const labels = domain.split(".");
  if (
    labels.length < 2 ||
    labels[0] === "" ||
    labels[labels.length - 1] === ""
  ) {
    return "***";
  }
  const maskedDomain =
    labels[0][0] + "***." + labels[labels.length - 1];
  return local[0] + "***@" + maskedDomain;
}

/** Generate the mock order number: retained UUID prefix + 12 lowercase hex. */
export function generateOrderNo(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(6));
  const hex = Array.from(bytes, (b) =>
    b.toString(16).padStart(2, "0"),
  ).join("");
  return ORDER_NO_PREFIX + hex;
}

/** SHA-256 hex digest (used for JCS request hashes and the API-key id). */
export async function sha256Hex(value: string): Promise<string> {
  const digest = await crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(value),
  );
  return Array.from(new Uint8Array(digest), (b) =>
    b.toString(16).padStart(2, "0"),
  ).join("");
}

/**
 * RFC 8785 JSON Canonicalization Scheme serialization.
 *
 * - object members are sorted by UTF-16 code units (after NFC normalization);
 * - arrays keep their order; `null` is preserved (no key deletion);
 * - strings are NFC normalized and JSON-escaped;
 * - numbers use ECMAScript Number serialization (so `-0` becomes `0` and
 *   exponent notation matches JCS), and non-finite numbers are rejected.
 */
export function canonicalizeJcs(value: unknown): string {
  if (value === null) return "null";
  const type = typeof value;

  if (type === "string") {
    return JSON.stringify((value as string).normalize("NFC"));
  }
  if (type === "boolean") {
    return value ? "true" : "false";
  }
  if (type === "number") {
    const number = value as number;
    if (!Number.isFinite(number)) {
      throw new Error("JCS cannot serialize a non-finite number");
    }
    return JSON.stringify(number);
  }
  if (Array.isArray(value)) {
    return (
      "[" +
      value.map((item) => canonicalizeJcs(item)).join(",") +
      "]"
    );
  }
  if (type === "object") {
    const record = value as Record<string, unknown>;
    const entries = Object.keys(record).map((originalKey) => ({
      name: originalKey.normalize("NFC"),
      value: record[originalKey],
    }));
    // Default string comparison is UTF-16 code-unit order.
    entries.sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
    return (
      "{" +
      entries
        .map(
          (entry) =>
            JSON.stringify(entry.name) +
            ":" +
            canonicalizeJcs(entry.value),
        )
        .join(",") +
      "}"
    );
  }
  // bigint, function, symbol, undefined are not valid JSON data values.
  throw new Error(`JCS cannot serialize value of type ${type}`);
}

/** Canonicalize the parsed request body and return its lowercase SHA-256. */
export async function normalizeRequestHash(body: unknown): Promise<string> {
  const canonical = canonicalizeJcs(body);
  return sha256Hex(canonical);
}

// ---------------------------------------------------------------------------
// Scenario queue / CDK marker selection (minimal Task 2 surface). The full
// registry, strict parameter schema and production guard arrive in Task 4.
// ---------------------------------------------------------------------------

export interface QueueEntry {
  scenario: string;
  params: Record<string, unknown>;
}

export interface ScenarioSelection {
  name: string;
  params: Record<string, unknown>;
  source: "queue" | "cdk" | "default" | "manual";
}

export function parseScenarioQueue(raw: string | null): QueueEntry[] {
  if (!raw) return [];
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return [];
  }
  if (!Array.isArray(parsed)) return [];
  const entries: QueueEntry[] = [];
  for (const item of parsed) {
    if (!isPlainObject(item) || typeof item.scenario !== "string") continue;
    const params = isPlainObject(item.params) ? item.params : {};
    entries.push({ scenario: item.scenario, params });
  }
  return entries;
}

const MARKER_ALIASES: Record<string, string> = {
  SUCCESS: "success",
  MANUAL: "manual",
  PENDING_THEN_SUCCESS: "pending_then_success",
  CREATE_SESSION_EXPIRED: "create_session_expired",
  SESSION_EXPIRED: "create_session_expired",
  CREATE_FORBIDDEN: "create_merchant_disabled",
  FORBIDDEN: "create_merchant_disabled",
  CREATE_MERCHANT_DISABLED: "create_merchant_disabled",
  CREATE_RATE_LIMITED: "create_rate_limited",
  RATE_LIMITED: "create_rate_limited",
  CREATE_CARD_USED: "create_card_used",
  CARD_USED: "create_card_used",
  CREATE_CARD_UNAVAILABLE: "create_card_unavailable",
  CARD_UNAVAILABLE: "create_card_unavailable",
  CREATE_CARD_NOT_FOUND: "create_card_not_found",
  CARD_NOT_FOUND: "create_card_not_found",
  CREATE_BUSINESS_REJECTED: "create_business_rejected",
  BUSINESS_REJECTED: "create_business_rejected",
  CREATE_SERVER_ERROR: "create_server_error",
  SERVER_ERROR: "create_server_error",
  CREATE_MAINTENANCE: "create_maintenance",
  MAINTENANCE: "create_maintenance",
  CREATE_IDEMPOTENCY_CONFLICT: "create_idempotency_conflict",
  IDEMPOTENCY_CONFLICT: "create_idempotency_conflict",
};

/** Normalize a CDK marker token (e.g. `CREATE_RATE_LIMITED`) to a scenario id. */
export function normalizeScenarioToken(token: string): string {
  const upper = token
    .trim()
    .toUpperCase()
    .replace(/[^A-Z0-9]+/g, "_")
    .replace(/^_+|_+$/g, "");
  return MARKER_ALIASES[upper] ?? upper.toLowerCase();
}

/** CDK naming marker: `PREFIX-MOCK-<SCENARIO>-<NNNN>`. */
export function scenarioFromCdk(
  cardKey: string,
): ScenarioSelection | null {
  const match = CDK_MARKER_RE.exec(cardKey.trim());
  if (!match) return null;
  return {
    name: normalizeScenarioToken(match[2]),
    params: {},
    source: "cdk",
  };
}

export interface ScenarioRejection {
  httpStatus: number;
  code: number;
  message: string;
  category: string;
  retryAfterSeconds?: number;
  rawBody?: string;
  contentType?: string;
  delayMs?: number;
  delayAfterCommit?: boolean;
}

interface ScenarioDefault {
  code: number;
  allowedCodes?: number[];
  retryAfter?: number;
}

const CREATE_SCENARIO_DEFAULTS: Record<string, ScenarioDefault> = {
  create_session_expired: {
    code: 40005,
    allowedCodes: [40005, 40006, 40007, 40008, 40024, 40025, 40026, 40027],
  },
  create_business_rejected: {
    code: 40009,
    allowedCodes: [40009, 40020],
  },
  create_card_not_found: { code: 40402 },
  create_card_used: {
    code: 40902,
    allowedCodes: [40902, 40903],
  },
  create_card_unavailable: {
    code: 40012,
    allowedCodes: [40012, 40022],
  },
  create_rate_limited: { code: 42902, retryAfter: 30 },
  create_server_error: {
    code: 50001,
    allowedCodes: [50001, 50300],
  },
  create_maintenance: {
    code: 50300,
    allowedCodes: [50001, 50300],
  },
  create_protocol_invalid: {
    code: 42200,
    allowedCodes: [42200],
  },
  create_timeout_before_commit: {
    code: 50001,
    allowedCodes: [50001, 50300],
  },
  create_timeout_after_commit: {
    code: 50001,
    allowedCodes: [50001, 50300],
  },
  create_merchant_disabled: { code: 40301 },
  create_idempotency_conflict: { code: 40904 },
};

/**
 * Resolve a one-shot queue/CDK scenario to a create rejection. Accepted
 * create scenarios (success/pending/verification/manual families) return null
 * so the order is created in `pending` state for later query advancement.
 */
export function createRejectionFor(
  selection: ScenarioSelection,
): ScenarioRejection | null {
  const def = CREATE_SCENARIO_DEFAULTS[selection.name];
  if (!def) return null;

  let code = def.code;
  const override = selection.params?.code;
  if (
    typeof override === "number" &&
    Number.isInteger(override) &&
    def.allowedCodes?.includes(override)
  ) {
    code = override;
  }

  const spec = ERROR_CODES[code];
  if (!spec) return null;

  let retryAfterSeconds: number | undefined;
  if (code === 42902) {
    const candidate = selection.params?.retryAfterSeconds;
    if (
      typeof candidate === "number" &&
      Number.isFinite(candidate) &&
      candidate > 0
    ) {
      retryAfterSeconds = Math.min(Math.floor(candidate), 3600);
    } else {
      retryAfterSeconds = def.retryAfter ?? 30;
    }
  }

  return {
    httpStatus: spec.http,
    code,
    message: spec.message,
    category: spec.category,
    retryAfterSeconds,
  };
}
