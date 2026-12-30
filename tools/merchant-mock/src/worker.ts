import { MerchantMockDO } from "./merchant-do";
import { hasDangerousRequestInjection } from "./scenarios";
import {
  authenticateAdmin,
  checkAdminWriteSecurity,
} from "./admin-auth";
import {
  ADMIN_API_PREFIX,
  ADMIN_CONSOLE_PATH,
  adminErrorResponse,
  hashAdminActor,
  resolveAdminAttempt,
} from "./admin-api";
import { adminConsoleHeaders, renderAdminConsole } from "./admin-html";

// Wrangler resolves the SQLite DO class from the worker entry module.
export { MerchantMockDO };

const MAX_BODY_BYTES = 2 * 1024 * 1024;
const REQUEST_ID_RE = /^[A-Za-z0-9._:-]{1,64}$/;

const DIRECT_PATH = "/api/v1/third-party/orders/direct";
const QUERY_PATH = "/api/v1/third-party/orders/query";
const HEALTH_PATH = "/__health";

const MESSAGES = {
  unauthorized:
    "缺少或无效的 API Key；重新生成后请更新调用方配置",
  tooLarge: "请求体超过大小限制",
  unsupportedMediaType: "不支持的 Content-Type",
  notFound: "请求的资源不存在",
  methodNotAllowed: "请求方法不被允许",
  invalidScenario: "请求场景或参数无效",
  internal: "服务异常，请稍后重试",
} as const;

export interface Env {
  MERCHANT_MOCK: DurableObjectNamespace<MerchantMockDO>;
  MOCK_API_KEY: string;
  HMAC_PEPPER: string;
  ENVIRONMENT: "local" | "production";
  TEAM_DOMAIN?: string;
  POLICY_AUD?: string;
  ADMIN_EMAILS?: string;
  ADMIN_SERVICE_TOKEN_IDS?: string;
}

interface RouteState {
  name: string;
  actorHash?: string;
}

export function isValidRequestId(candidate: string | null): candidate is string {
  return candidate !== null && REQUEST_ID_RE.test(candidate);
}

function resolveRequestId(request: Request): string {
  const candidate = request.headers.get("x-request-id");
  if (isValidRequestId(candidate)) {
    return candidate;
  }
  return crypto.randomUUID();
}

async function sha256Bytes(value: string): Promise<Uint8Array> {
  const digest = await crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(value),
  );
  return new Uint8Array(digest);
}

/** Compare two API keys in constant time via fixed-length SHA-256 digests. */
async function apiKeyMatches(
  provided: string,
  expected: string,
): Promise<boolean> {
  const actual = await sha256Bytes(provided);
  const wanted = await sha256Bytes(expected);
  let difference = 0;
  for (let i = 0; i < actual.length; i += 1) {
    difference |= actual[i] ^ wanted[i];
  }
  return difference === 0;
}

/**
 * Reads a cloned request body while enforcing the byte limit. The original
 * request is not consumed, so it can still be forwarded to the Durable Object.
 */
async function isWithinBodyLimit(request: Request): Promise<boolean> {
  const contentLength = request.headers.get("content-length");
  if (contentLength !== null) {
    const length = Number(contentLength);
    if (Number.isFinite(length) && length > MAX_BODY_BYTES) {
      return false;
    }
  }

  if (!request.body) return true;

  const reader = request.body.getReader();
  let total = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return true;
    total += value?.byteLength ?? 0;
    if (total > MAX_BODY_BYTES) {
      void reader.cancel().catch(() => undefined);
      return false;
    }
  }
}

function isJsonContentType(request: Request): boolean {
  const contentType = request.headers.get("content-type");
  if (!contentType) return false;
  const mediaType = contentType.split(";")[0]?.trim().toLowerCase();
  return mediaType === "application/json";
}

/** Per-response CSP nonce: 32 random bytes as unpadded base64url. */
function generateNonce(): string {
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  return btoa(String.fromCharCode(...bytes))
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
}

// The local scaffold ships obviously-fake defaults with this prefix. They
// must never be used in production, and empty/missing secrets are rejected too.
const LOCAL_TEST_SECRET_PREFIX = "local-test-only-";

function isUnsafeProductionSecret(value: string | undefined): boolean {
  if (typeof value !== "string" || value.trim().length === 0) {
    return true;
  }
  return value.trim().startsWith(LOCAL_TEST_SECRET_PREFIX);
}

function hasUnsafeProductionSecrets(env: Env): boolean {
  return (
    env.ENVIRONMENT === "production" &&
    (isUnsafeProductionSecret(env.MOCK_API_KEY) ||
      isUnsafeProductionSecret(env.HMAC_PEPPER))
  );
}

function jsonResponse(
  status: number,
  body: unknown,
  requestId: string,
  extraHeaders: Record<string, string> = {},
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "content-type": "application/json; charset=utf-8",
      "cache-control": "no-store",
      "x-request-id": requestId,
      ...extraHeaders,
    },
  });
}

function errorResponse(
  status: number,
  code: number,
  message: string,
  requestId: string,
  extraHeaders?: Record<string, string>,
): Response {
  return jsonResponse(
    status,
    { code, message, data: null },
    requestId,
    extraHeaders,
  );
}

function finalizeUpstream(response: Response, requestId: string): Response {
  const headers = new Headers(response.headers);
  headers.set("cache-control", "no-store");
  headers.set("x-request-id", requestId);
  if (!headers.has("content-type")) {
    headers.set("content-type", "application/json; charset=utf-8");
  }
  return new Response(response.body, {
    status: response.status,
    statusText: response.statusText,
    headers,
  });
}

async function recordAdminWorkerRejection(
  env: Env,
  input: {
    requestId: string;
    actor: string;
    pathname: string;
    method: string;
    code: number;
    validationKey: string | null;
  },
): Promise<void> {
  if (input.method === "GET" || input.method === "HEAD") return;
  const attempt = resolveAdminAttempt(input.pathname);
  try {
    await env.MERCHANT_MOCK.get(env.MERCHANT_MOCK.idFromName("global"))
      .recordAdminRejection({
        action: attempt.action,
        actor: input.actor,
        requestId: input.requestId,
        orderNo: attempt.orderNo,
        code: input.code,
        validationKey: input.validationKey,
      });
  } catch {
    // Audit failure must not change the deterministic client error.
  }
}

async function handleRequest(
  request: Request,
  env: Env,
  requestId: string,
  route: RouteState,
): Promise<Response> {
  const pathname = new URL(request.url).pathname;

  // Fail closed before any route (including /__health): a production deploy
  // with empty or committed local placeholder secrets must not serve traffic.
  // The response is a fixed generic envelope and never echoes a secret.
  if (hasUnsafeProductionSecrets(env)) {
    route.name = "production_config_error";
    return errorResponse(500, 50001, MESSAGES.internal, requestId);
  }

  if (pathname === HEALTH_PATH) {
    route.name = "health";
    if (request.method !== "GET") {
      return errorResponse(
        405,
        40500,
        MESSAGES.methodNotAllowed,
        requestId,
        { Allow: "GET" },
      );
    }
    return jsonResponse(200, { status: "ok" }, requestId);
  }

  if (env.ENVIRONMENT !== "local" && env.ENVIRONMENT !== "production") {
    route.name = "invalid_environment";
    return errorResponse(
      500,
      50001,
      MESSAGES.internal,
      requestId,
    );
  }

  const isConsole =
    pathname === ADMIN_CONSOLE_PATH ||
    pathname === `${ADMIN_CONSOLE_PATH}/`;
  const isAdminApi =
    pathname === ADMIN_API_PREFIX ||
    pathname.startsWith(`${ADMIN_API_PREFIX}/`);
  const isAdminNamespace =
    pathname === ADMIN_CONSOLE_PATH ||
    pathname.startsWith(`${ADMIN_CONSOLE_PATH}/`);

  if (isAdminNamespace) {
    // Authentication runs before any admin handling, body parsing or DO
    // access. Local loopback bypass is the only dev exception.
    const auth = await authenticateAdmin(request, env);
    if (!auth.ok) {
      route.name = "admin_auth_failed";
      return adminErrorResponse(
        auth.status,
        auth.code,
        auth.message,
        requestId,
      );
    }

    const actorHash = await hashAdminActor(env.HMAC_PEPPER, auth.actor);
    route.actorHash = actorHash;

    if (isConsole) {
      route.name = "admin_console";
      if (request.method !== "GET" && request.method !== "HEAD") {
        return adminErrorResponse(
          405,
          40500,
          MESSAGES.methodNotAllowed,
          requestId,
        );
      }

      const nonce = generateNonce();
      const html = renderAdminConsole({
        nonce,
        actor: auth.actor,
        environment: env.ENVIRONMENT,
      });
      const headers = adminConsoleHeaders(nonce);
      headers["x-request-id"] = requestId;
      return new Response(html, {
        status: 200,
        headers,
      });
    }

    route.name = isAdminApi ? "admin_api" : "admin_unknown_route";

    if (request.method !== "GET" && request.method !== "HEAD") {
      if (!(await isWithinBodyLimit(request.clone()))) {
        return adminErrorResponse(
          413,
          41300,
          MESSAGES.tooLarge,
          requestId,
        );
      }

      const writeGuard = checkAdminWriteSecurity(request, auth.kind);
      if (writeGuard) {
        if (writeGuard.status === 400) {
          await recordAdminWorkerRejection(env, {
            requestId,
            actor: auth.actor,
            pathname,
            method: request.method,
            code: writeGuard.code,
            validationKey:
              writeGuard.code === 40001 ? "content_type" : null,
          });
        }
        return adminErrorResponse(
          writeGuard.status,
          writeGuard.code,
          writeGuard.message,
          requestId,
        );
      }
    }

    const adminId = env.MERCHANT_MOCK.idFromName("global");
    const forwardHeaders = new Headers(request.headers);
    forwardHeaders.set("x-request-id", requestId);
    // Never trust a client-supplied identity: the Worker is the sole caller
    // of the DO and overwrites these after successful verification.
    forwardHeaders.delete("x-admin-actor");
    forwardHeaders.delete("x-admin-auth-kind");
    forwardHeaders.set("x-admin-actor", auth.actor);
    forwardHeaders.set("x-admin-auth-kind", auth.kind);

    const forward = new Request(request, {
      headers: forwardHeaders,
    });
    const upstream = await env.MERCHANT_MOCK
      .get(adminId)
      .fetch(forward);
    return finalizeUpstream(upstream, requestId);
  }

  const isDirect = pathname === DIRECT_PATH;
  const isQuery = pathname === QUERY_PATH;

  if (!isDirect && !isQuery) {
    route.name = "unknown";
    return errorResponse(404, 40400, MESSAGES.notFound, requestId);
  }

  route.name = isDirect ? "create" : "query";

  if (request.method !== "POST") {
    return errorResponse(
      405,
      40500,
      MESSAGES.methodNotAllowed,
      requestId,
      { Allow: "POST" },
    );
  }

  // Authentication runs before any body reading or size enforcement.
  const providedKey = request.headers.get("x-api-key");
  if (!providedKey) {
    return errorResponse(
      401,
      40106,
      MESSAGES.unauthorized,
      requestId,
    );
  }
  const expectedKey = env.MOCK_API_KEY ?? "";
  if (!(await apiKeyMatches(providedKey, expectedKey))) {
    return errorResponse(
      401,
      40107,
      MESSAGES.unauthorized,
      requestId,
    );
  }

  if (!(await isWithinBodyLimit(request.clone()))) {
    return errorResponse(413, 41300, MESSAGES.tooLarge, requestId);
  }

  if (!isJsonContentType(request)) {
    return errorResponse(
      415,
      41500,
      MESSAGES.unsupportedMediaType,
      requestId,
    );
  }

  const id = env.MERCHANT_MOCK.idFromName("global");

  // Cheap production entry guard for request-injected test scenarios. The
  // body is parsed only from a clone and is never logged or persisted by the
  // worker. The authoritative queue/CDK/params check remains in the DO.
  if (env.ENVIRONMENT === "production") {
    let injectionDetected = false;
    try {
      const body = await request.clone().json();
      injectionDetected = hasDangerousRequestInjection(body);
    } catch {
      // Malformed JSON is handled by the DO's ordinary 422 validation.
      injectionDetected = false;
    }

    if (injectionDetected) {
      try {
        await env.MERCHANT_MOCK.get(id).recordScenarioGuardRejection({
          requestId,
          routeName: route.name,
          reason: "request_injected_dangerous_scenario",
        });
      } catch {
        // Audit failure must not weaken the fail-closed rejection.
      }
      return errorResponse(
        422,
        42200,
        MESSAGES.invalidScenario,
        requestId,
      );
    }
  }

  const forwardHeaders = new Headers(request.headers);
  forwardHeaders.set("x-request-id", requestId);
  const forward = new Request(request, { headers: forwardHeaders });

  const upstream = await env.MERCHANT_MOCK.get(id).fetch(forward);
  return finalizeUpstream(upstream, requestId);
}

const worker = {
  async fetch(request: Request, env: Env, _ctx: ExecutionContext) {
    const startedAt = performance.now();
    const requestId = resolveRequestId(request);
    const route: RouteState = { name: "unknown" };
    let status = 500;

    try {
      const response = await handleRequest(
        request,
        env,
        requestId,
        route,
      );
      status = response.status;
      return response;
    } catch {
      status = 500;
      return errorResponse(500, 50001, MESSAGES.internal, requestId);
    } finally {
      // Structured access log: the base fields are fixed. Authenticated admin
      // requests additionally carry a domain-separated HMAC actor digest; no
      // headers, bodies, tokens, emails, CDK, or upstream free text are logged.
      const accessLog: Record<string, unknown> = {
        event: "http_request",
        request_id: requestId,
        route: route.name,
        status,
        duration_ms: Math.round(performance.now() - startedAt),
      };
      if (route.actorHash) accessLog.actor_hash = route.actorHash;
      console.log(JSON.stringify(accessLog));
    }
  },
};

export default worker;
