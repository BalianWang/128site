import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import {
  SELF,
  createExecutionContext,
  env,
  runInDurableObject,
} from "cloudflare:test";
import worker, { isValidRequestId } from "../src/worker";
import type { Env } from "../src/worker";
import { hmacHex } from "../src/redact";
import {
  canonicalizeJcs,
  categoryForCode,
  createRejectionFor,
  derivePlanType,
  ERROR_CODES,
  formatBeijingTime,
  generateOrderNo,
  HMAC_DOMAINS,
  maskEmail,
  nextStateVersion,
  normalizeRequestHash,
  parseJsonColumn,
  parseScenarioQueue,
  scenarioFromCdk,
  validateIdempotencyKey,
  validateCreateBody,
  validateQueryBody,
} from "../src/contract";
import wranglerConfigRaw from "../wrangler.jsonc?raw";
import vitestConfigRaw from "../vitest.config.ts?raw";
import packageJsonRaw from "../package.json?raw";

const API_KEY = env.MOCK_API_KEY;
const DIRECT_PATH = "/api/v1/third-party/orders/direct";
const QUERY_PATH = "/api/v1/third-party/orders/query";
const HEALTH_PATH = "/__health";
const MAX_BODY_BYTES = 2 * 1024 * 1024;
const REQUEST_ID_RE = /^[A-Za-z0-9._:-]{1,64}$/;

// Clearly non-placeholder production-looking secrets used only in tests.
const PROD_API_KEY = "sk-prod-real-looking-0123456789abcdef";
const PROD_PEPPER = "pepper-prod-real-looking-fedcba9876543210";

function productionEnv(
  overrides: Partial<Pick<Env, "MOCK_API_KEY" | "HMAC_PEPPER">> = {},
): Env {
  const prodEnv = Object.create(env) as Env;
  prodEnv.ENVIRONMENT = "production";
  prodEnv.MOCK_API_KEY = PROD_API_KEY;
  prodEnv.HMAC_PEPPER = PROD_PEPPER;
  return Object.assign(prodEnv, overrides);
}

const wranglerConfig = JSON.parse(wranglerConfigRaw) as {
  name: string;
  main: string;
  compatibility_date: string;
  workers_dev: boolean;
  preview_urls: boolean;
  routes: Array<{ pattern: string; custom_domain?: boolean }>;
  migrations: Array<{ tag: string; new_sqlite_classes?: string[] }>;
  vars: Record<string, string>;
};

const packageJson = JSON.parse(packageJsonRaw) as {
  devDependencies: Record<string, string>;
};

function request(path: string, init: RequestInit = {}): Request {
  const headers = new Headers(init.headers);
  if (init.body !== undefined && !headers.has("content-type")) {
    headers.set("content-type", "application/json");
  }
  return new Request(`https://merchant-mock.test${path}`, { ...init, headers });
}

async function callWorker(
  req: Request,
  envOverride: Env,
): Promise<Response> {
  // The constructed request uses the generic Cloudflare `cf` shape; the
  // handler expects the parsed inbound shape. Runtime behavior is identical.
  return worker.fetch(req as never, envOverride, createExecutionContext());
}

function post(
  path: string,
  body: unknown,
  headers: Record<string, string> = {},
): Request {
  const init: RequestInit = { method: "POST", headers: { ...headers } };
  if (body !== undefined) {
    init.body =
      typeof body === "string" ||
      body instanceof Uint8Array ||
      body instanceof ReadableStream
        ? (body as BodyInit)
        : JSON.stringify(body);
  }
  return request(path, init);
}

async function jsonBody(res: Response): Promise<{
  code: number;
  message: string;
  data: unknown;
}> {
  return res.json() as Promise<{
    code: number;
    message: string;
    data: unknown;
  }>;
}

let t2Counter = 0;
function t2UniqueCdk(prefix = "MOCK001"): string {
  t2Counter += 1;
  const rand = Math.random().toString(36).slice(2, 8).toUpperCase();
  return `${prefix}-T2${t2Counter.toString(36).toUpperCase()}${rand}`;
}

function t2MarkerCdk(scenario: string): string {
  t2Counter += 1;
  return `MOCK001-MOCK-${scenario}-${String(1000 + t2Counter)}`;
}

function t2Jwt(overrides: Record<string, unknown> = {}): string {
  const b64 = (value: unknown) =>
    btoa(JSON.stringify(value))
      .replace(/\+/g, "-")
      .replace(/\//g, "_")
      .replace(/=+$/, "");
  const header = b64({ alg: "HS256", typ: "JWT" });
  const payload = b64({
    iat: 1700000000,
    exp: 4000000000,
    ...overrides,
  });
  return `${header}.${payload}.signature`;
}

function t2ValidBody(
  overrides: Record<string, unknown> = {},
): Record<string, unknown> {
  const { token: tokenOverrides, ...rest } = overrides as {
    token?: Record<string, unknown>;
  };
  return {
    orderType: "card_key",
    cardKey: t2UniqueCdk(),
    token: {
      user: { email: "t2buyer@example.com" },
      account: { id: "acct-t2-0001" },
      accessToken: t2Jwt(),
      sessionToken: "sess-t2-secret-value-0001",
      ...(tokenOverrides ?? {}),
    },
    ...rest,
  };
}

async function t2Create(
  body: unknown,
  options: {
    idempotencyKey?: string | null;
    requestId?: string;
    headers?: Record<string, string>;
    raw?: boolean;
  } = {},
): Promise<Response> {
  const headers: Record<string, string> = {
    "x-api-key": API_KEY,
    "content-type": "application/json",
    ...(options.headers ?? {}),
  };
  if (options.idempotencyKey !== undefined) {
    if (options.idempotencyKey !== null) {
      headers["idempotency-key"] = options.idempotencyKey;
    }
  }
  if (options.requestId) headers["x-request-id"] = options.requestId;
  return SELF.fetch(
    new Request(`https://merchant-mock.test${DIRECT_PATH}`, {
      method: "POST",
      headers,
      body: options.raw ? (body as BodyInit) : JSON.stringify(body),
    }),
  );
}

async function t2GlobalSql<T = Record<string, unknown>>(
  sql: string,
  ...params: unknown[]
): Promise<T[]> {
  const stub = env.MERCHANT_MOCK.get(
    env.MERCHANT_MOCK.idFromName("global"),
  );
  return runInDurableObject(stub, (instance) =>
    instance.execSql(sql, ...params),
  ) as Promise<T[]>;
}

async function t2SetQueue(entries: unknown[]): Promise<void> {
  await t2GlobalSql(
    `UPDATE mock_config SET next_scenario_queue = ? WHERE id = 1`,
    JSON.stringify(entries),
  );
}

async function t2DrainQueue(): Promise<void> {
  await t2GlobalSql(
    `UPDATE mock_config
     SET next_scenario_queue = '[]', default_scenario = 'manual'
     WHERE id = 1`,
  );
}

function t2RequestId(label: string): string {
  return `t2-${label}-${t2Counter++}`;
}

describe("health route", () => {
  it("returns 200 fixed JSON with no sensitive headers", async () => {
    const res = await SELF.fetch(request(HEALTH_PATH));
    expect(res.status).toBe(200);
    expect(res.headers.get("content-type")).toContain("application/json");
    expect(res.headers.get("cache-control")).toBe("no-store");
    expect(res.headers.get("x-request-id")).toMatch(REQUEST_ID_RE);

    await expect(res.json()).resolves.toEqual({ status: "ok" });

    for (const sensitive of [
      "x-api-key",
      "authorization",
      "cookie",
      "set-cookie",
    ]) {
      expect(res.headers.get(sensitive)).toBeNull();
    }
  });
});

describe("API key authentication", () => {
  it("returns 40106 when X-API-Key is missing", async () => {
    const res = await SELF.fetch(post(DIRECT_PATH, {}));
    expect(res.status).toBe(401);
    const body = await jsonBody(res);
    expect(body.code).toBe(40106);
    expect(body.data).toBeNull();
    expect(body.message).toBeTruthy();
    expect(res.headers.get("x-request-id")).toMatch(REQUEST_ID_RE);
  });

  it("returns 40107 when X-API-Key is wrong and never echoes the key", async () => {
    const secret = "wrong-secret-value-9f3a";
    const res = await SELF.fetch(
      post(DIRECT_PATH, {}, { "x-api-key": secret }),
    );
    expect(res.status).toBe(401);
    const text = await res.text();
    const body = JSON.parse(text) as {
      code: number;
      message: string;
      data: null;
    };
    expect(body.code).toBe(40107);
    expect(body.data).toBeNull();
    expect(text).not.toContain(secret);
  });

  it("authenticates before enforcing the request body size limit", async () => {
    const oversized = new Uint8Array(MAX_BODY_BYTES + 1);
    const missing = await SELF.fetch(post(DIRECT_PATH, oversized));
    expect(missing.status).toBe(401);
    expect((await jsonBody(missing)).code).toBe(40106);

    const wrong = await SELF.fetch(
      post(DIRECT_PATH, oversized, { "x-api-key": "wrong-secret-value" }),
    );
    expect(wrong.status).toBe(401);
    expect((await jsonBody(wrong)).code).toBe(40107);
  });
});

describe("request body and content type guards", () => {
  it("returns 413 when Content-Length exceeds 2 MiB", async () => {
    const res = await SELF.fetch(
      post(DIRECT_PATH, new Uint8Array(MAX_BODY_BYTES + 1), {
        "x-api-key": API_KEY,
      }),
    );
    expect(res.status).toBe(413);
    const body = await jsonBody(res);
    expect(body.code).toBe(41300);
    expect(body.data).toBeNull();
  });

  it("returns 413 for a chunked stream that exceeds 2 MiB", async () => {
    const stream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new Uint8Array(MAX_BODY_BYTES + 1));
        controller.close();
      },
    });
    const res = await SELF.fetch(
      post(DIRECT_PATH, stream, { "x-api-key": API_KEY }),
    );
    expect(res.status).toBe(413);
  });

  it("accepts a body of exactly 2 MiB", async () => {
    const prefix = '{"d":"';
    const suffix = '"}';
    const padding = "a".repeat(MAX_BODY_BYTES - prefix.length - suffix.length);
    const exactBody = prefix + padding + suffix;
    expect(new TextEncoder().encode(exactBody).byteLength).toBe(MAX_BODY_BYTES);

    const res = await SELF.fetch(
      post(DIRECT_PATH, exactBody, { "x-api-key": API_KEY }),
    );
    expect(res.status).not.toBe(413);
  });

  it("returns 415 for an unsupported Content-Type", async () => {
    const res = await SELF.fetch(
      post(DIRECT_PATH, "plain text", {
        "x-api-key": API_KEY,
        "content-type": "text/plain",
      }),
    );
    expect(res.status).toBe(415);
    expect((await jsonBody(res)).code).toBe(41500);
  });

  it("returns 415 when Content-Type is missing", async () => {
    // A Uint8Array body does not get an automatic text Content-Type.
    const req = new Request(
      `https://merchant-mock.test${DIRECT_PATH}`,
      {
        method: "POST",
        headers: { "x-api-key": API_KEY },
        body: new TextEncoder().encode("{}"),
      },
    );
    const res = await SELF.fetch(req);
    expect(res.status).toBe(415);
  });

  it("accepts application/json with a charset parameter", async () => {
    const res = await SELF.fetch(
      post(DIRECT_PATH, {}, {
        "x-api-key": API_KEY,
        "content-type": "application/json; charset=utf-8",
      }),
    );
    expect(res.status).not.toBe(415);
  });
});

describe("routing and methods", () => {
  it("returns 40400 for an unknown route", async () => {
    const res = await SELF.fetch(
      post("/api/v1/third-party/orders/unknown", {}, {
        "x-api-key": API_KEY,
      }),
    );
    expect(res.status).toBe(404);
    const body = await jsonBody(res);
    expect(body.code).toBe(40400);
    expect(body.data).toBeNull();
  });

  it("returns 405 with Allow: POST for GET on an order route", async () => {
    const res = await SELF.fetch(
      request(DIRECT_PATH, { method: "GET" }),
    );
    expect(res.status).toBe(405);
    expect(res.headers.get("allow")).toBe("POST");
    expect((await jsonBody(res)).code).toBe(40500);
  });

  it("returns 405 with Allow: GET for POST on the health route", async () => {
    const res = await SELF.fetch(
      request(HEALTH_PATH, { method: "POST" }),
    );
    expect(res.status).toBe(405);
    expect(res.headers.get("allow")).toBe("GET");
  });

  it("rejects an empty query body with 42200 once Task 3 validation lands", async () => {
    // Task 1's placeholder returned a schema-version envelope for `{}`.
    // Task 3 makes `order_no` mandatory, so the same request is now a
    // field-validation failure (no order advancement).
    const res = await SELF.fetch(
      post(QUERY_PATH, {}, { "x-api-key": API_KEY }),
    );
    expect(res.status).toBe(422);
    const body = await jsonBody(res);
    expect(body.code).toBe(42200);
    expect(body.data).toBeNull();
  });
});

describe("request id handling", () => {
  it("echoes a valid X-Request-Id", async () => {
    const id = "abc_DEF-123.:_";
    const res = await SELF.fetch(
      request(HEALTH_PATH, { headers: { "x-request-id": id } }),
    );
    expect(res.headers.get("x-request-id")).toBe(id);
  });

  it("generates an id when the header is too long or contains invalid chars", async () => {
    const tooLong = "a".repeat(65);
    const invalidChars = "bad id!+";

    for (const bad of [tooLong, invalidChars, ""]) {
      const res = await SELF.fetch(
        request(HEALTH_PATH, { headers: { "x-request-id": bad } }),
      );
      const generated = res.headers.get("x-request-id");
      expect(generated).toBeTruthy();
      expect(generated).toMatch(REQUEST_ID_RE);
      expect(generated).not.toBe(bad);
    }
  });

  it("rejects CRLF and other illegal request ids at the validator", () => {
    // The Fetch Headers guard rejects CRLF at the client boundary; the
    // worker-side validator must also never accept it (e.g. raw sockets).
    expect(isValidRequestId("abc\r\nX-Injected: yes")).toBe(false);
    expect(isValidRequestId("bad id!")).toBe(false);
    expect(isValidRequestId("a".repeat(65))).toBe(false);
    expect(isValidRequestId("abc_DEF-123.:")).toBe(true);
  });
});

describe("environment validation", () => {
  it("fails closed with a fixed 50001 envelope for an invalid ENVIRONMENT", async () => {
    const badEnv = Object.create(env) as Env;
    (badEnv as { ENVIRONMENT: string }).ENVIRONMENT = "staging";
    const res = await callWorker(
      post(DIRECT_PATH, {}, { "x-api-key": API_KEY }),
      badEnv,
    );
    expect(res.status).toBe(500);
    const body = await jsonBody(res);
    expect(body.code).toBe(50001);
    expect(body.data).toBeNull();
  });

  it("accepts production ENVIRONMENT with real secrets for authenticated routing", async () => {
    const prodEnv = productionEnv();
    const res = await callWorker(
      post(DIRECT_PATH, {}, { "x-api-key": PROD_API_KEY }),
      prodEnv,
    );
    // Task 2 replaces the placeholder DO success envelope: an empty body is
    // now a field-validation rejection (42200), proving auth/routing reached
    // the real create handler rather than the old schema-version stub.
    expect(res.status).toBe(422);
    const body = await jsonBody(res);
    expect(body.code).toBe(42200);
    expect(body.data).toBeNull();
  });

  it("refuses all routes (including health) in production with the committed placeholder API key", async () => {
    const prodEnv = productionEnv({
      MOCK_API_KEY: "local-test-only-key-not-a-secret",
    });
    const res = await callWorker(request(HEALTH_PATH), prodEnv);
    expect(res.status).toBe(500);
    const body = await jsonBody(res);
    expect(body.code).toBe(50001);
    expect(body.data).toBeNull();
    // The fixed envelope must not echo the placeholder or any secret value.
    expect(JSON.stringify(body)).not.toContain("local-test-only");
    expect(JSON.stringify(body)).not.toContain(
      "local-test-only-key-not-a-secret",
    );
  });

  it("refuses production when the HMAC pepper is empty or missing", async () => {
    for (const pepper of ["", undefined] as const) {
      const prodEnv = productionEnv();
      if (pepper === undefined) {
        delete (prodEnv as { HMAC_PEPPER?: string }).HMAC_PEPPER;
      } else {
        prodEnv.HMAC_PEPPER = pepper;
      }
      const res = await callWorker(request(HEALTH_PATH), prodEnv);
      expect(res.status).toBe(500);
      const body = await jsonBody(res);
      expect(body.code).toBe(50001);
      expect(body.data).toBeNull();
      expect(JSON.stringify(body)).not.toContain("local-test-only");
    }
  });

  it("allows production with non-placeholder secrets", async () => {
    const prodEnv = productionEnv();
    const res = await callWorker(request(HEALTH_PATH), prodEnv);
    expect(res.status).toBe(200);
    expect(await res.json()).toEqual({ status: "ok" });
  });

  it("allows local ENVIRONMENT with the committed placeholder secrets", async () => {
    const localEnv = Object.create(env) as Env;
    localEnv.ENVIRONMENT = "local";
    expect(localEnv.MOCK_API_KEY).toContain("local-test-only");
    expect(localEnv.HMAC_PEPPER).toContain("local-test-only");

    const res = await callWorker(request(HEALTH_PATH), localEnv);
    expect(res.status).toBe(200);
    expect(await res.json()).toEqual({ status: "ok" });
  });
});

describe("structured logs", () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it("logs only event/request_id/route/status/duration_ms and never secrets", async () => {
    const logSpy = vi
      .spyOn(console, "log")
      .mockImplementation(() => undefined);

    const secretKey = "super-secret-api-key-value";
    const secretBody = "super-secret-body-token-value";
    await SELF.fetch(
      post(
        DIRECT_PATH,
        { accessToken: secretBody, sessionToken: secretBody },
        { "x-api-key": secretKey },
      ),
    );

    const lines = logSpy.mock.calls
      .map((call) => String(call[0]))
      .filter((line) => line.includes('"event":"http_request"'));
    expect(lines).toHaveLength(1);

    const logged = JSON.parse(lines[0]) as Record<string, unknown>;
    expect(Object.keys(logged).sort()).toEqual([
      "duration_ms",
      "event",
      "request_id",
      "route",
      "status",
    ]);
    expect(logged.event).toBe("http_request");
    expect(logged.route).toBe("create");
    expect(logged.status).toBe(401);
    expect(typeof logged.duration_ms).toBe("number");

    const raw = lines[0];
    expect(raw).not.toContain(secretKey);
    expect(raw).not.toContain(secretBody);
  });
});

describe("redact.hmacHex", () => {
  it("produces the RFC 4231 HMAC-SHA256 vector as 64 lowercase hex chars", async () => {
    const hex = await hmacHex(
      "key",
      "",
      "The quick brown fox jumps over the lazy dog",
    );
    expect(hex).toBe(
      "f7bc83f430538424b13298e6aa6fb143ef4d59a14946175997479dbc2d1a3cd8",
    );
    expect(hex).toMatch(/^[0-9a-f]{64}$/);
  });

  it("is deterministic and separates domains", async () => {
    const pepper = "test-pepper";
    const value = "user@example.com";
    const token = await hmacHex(pepper, "mock:token:v1:", value);
    const account = await hmacHex(pepper, "mock:account:v1:", value);
    const repeat = await hmacHex(pepper, "mock:token:v1:", value);

    expect(token).toBe(repeat);
    expect(token).not.toBe(account);
  });
});

describe("DO schema and runtime", () => {
  it("creates all tables, columns, indexes and is idempotent", async () => {
    const id = env.MERCHANT_MOCK.idFromName("global");
    const stub = env.MERCHANT_MOCK.get(id);

    const first = await runInDurableObject(stub, (instance) =>
      instance.ensureSchema(),
    );
    const second = await runInDurableObject(stub, (instance) =>
      instance.ensureSchema(),
    );

    // Task 4 rebuilds orders once to remove the verification-state CHECK,
    // allowing controlled scenario values such as "" and misspelled markers.
    expect(first.schema_version).toBe(2);
    expect(second).toEqual(first);

    expect(first.tables).toEqual(
      [
        "admin_actions",
        "cdk_claims",
        "idempotency_records",
        "mock_config",
        "mock_meta",
        "orders",
        "request_logs",
      ].sort(),
    );

    const orderColumns = first.columns.orders.map((c) => c.name);
    for (const column of [
      "order_no",
      "idempotency_key",
      "request_hash",
      "order_type",
      "card_key",
      "plan_type",
      "email",
      "email_masked",
      "account_id_hmac",
      "access_token_hmac",
      "session_token_hmac",
      "token_field_names",
      "token_meta_json",
      "country",
      "pay_link",
      "payment_amount",
      "payment_currency",
      "is_subscription_cancelled",
      "status",
      "payment_confirmed",
      "verification_state",
      "verification_reason",
      "failure_reason",
      "payment_result_json",
      "scenario",
      "scenario_params_json",
      "step_index",
      "manual_override",
      "retry_batch_no",
      "retry_attempt",
      "created_at",
      "updated_at",
      "finished_at",
      "state_version",
    ]) {
      expect(orderColumns).toContain(column);
    }

    const idemPk = first.columns.idempotency_records
      .filter((c) => c.pk > 0)
      .map((c) => c.name)
      .sort();
    expect(idemPk).toEqual(["api_key_id", "idempotency_key"]);

    for (const table of [
      "cdk_claims",
      "request_logs",
      "admin_actions",
      "mock_config",
    ]) {
      expect(first.columns[table].length).toBeGreaterThan(0);
    }
    for (const column of [
      "action",
      "before_json",
      "after_json",
      "actor",
      "created_at",
    ]) {
      expect(first.columns.admin_actions.map((c) => c.name)).toContain(column);
    }

    const activeCdk = first.indexes.find(
      (i) => i.table === "cdk_claims" && i.name === "idx_cdk_active",
    );
    expect(activeCdk).toBeDefined();
    expect(activeCdk?.unique).toBe(true);
    expect(activeCdk?.partial).toBe(true);
    expect(activeCdk?.sql).toMatch(
      /CREATE\s+UNIQUE\s+INDEX[\s\S]*?ON\s+cdk_claims\s*\(\s*card_key\s*\)[\s\S]*?WHERE\s+released_at\s+IS\s+NULL/i,
    );

    expect(
      first.indexes.some(
        (i) =>
          i.table === "request_logs" &&
          i.name === "idx_request_logs_created_at",
      ),
    ).toBe(true);
    expect(
      first.indexes.some(
        (i) =>
          i.table === "request_logs" && i.name === "idx_request_logs_order_no",
      ),
    ).toBe(true);
  });

  it("rolls back a failed v2 copy and resumes an existing orders_v1 migration", async () => {
    const id = env.MERCHANT_MOCK.idFromName("global");
    const stub = env.MERCHANT_MOCK.get(id);
    const rowCount = async (): Promise<number> =>
      Number(
        (
          await t2GlobalSql<{ n: number }>(
            `SELECT COUNT(*) AS n FROM orders`,
          )
        )[0]!.n,
      );
    const version = async (): Promise<string> =>
      (
        await t2GlobalSql<{ value: string }>(
          `SELECT value FROM mock_meta WHERE key = 'schema_version'`,
        )
      )[0]!.value;
    const tableExists = async (name: string): Promise<boolean> =>
      (
        await t2GlobalSql<{ n: number }>(
          `SELECT 1 AS n FROM sqlite_master
           WHERE type = 'table' AND name = ?`,
          name,
        )
      ).length > 0;
    const columnNames = async (): Promise<string[]> =>
      (
        await t2GlobalSql<{ name: string }>(`PRAGMA table_info(orders)`)
      ).map((column) => column.name);

    const beforeCount = await rowCount();

    // Force the INSERT...SELECT copy to fail after the rename inside the
    // migration transaction. The externally dropped column represents a
    // v1 schema missing the newly added failure_reason column.
    await t2GlobalSql(
      `UPDATE mock_meta SET value = '1' WHERE key = 'schema_version'`,
    );
    await t2GlobalSql(`ALTER TABLE orders DROP COLUMN failure_reason`);

    await expect(
      runInDurableObject(stub, (instance) => instance.ensureSchema()),
    ).rejects.toThrow(/failure_reason|no such column/i);

    expect(await tableExists("orders_v1")).toBe(false);
    expect(await tableExists("orders")).toBe(true);
    expect(await version()).toBe("1");
    expect(await rowCount()).toBe(beforeCount);
    expect(await columnNames()).not.toContain("failure_reason");

    // Repair the injected fault and retry. The version update and table
    // drop are part of the same successful migration transaction.
    await t2GlobalSql(
      `ALTER TABLE orders ADD COLUMN failure_reason TEXT`,
    );
    const recovered = await runInDurableObject(stub, (instance) =>
      instance.ensureSchema(),
    );
    expect(recovered.schema_version).toBe(2);
    expect(await tableExists("orders_v1")).toBe(false);
    expect(await version()).toBe("2");
    expect(await rowCount()).toBe(beforeCount);
    expect(await columnNames()).toContain("failure_reason");

    // Simulate the non-atomic pre-fix failure state: an old table remains
    // after rename and a fresh target table was created by ensureSchema.
    await t2GlobalSql(`ALTER TABLE orders RENAME TO orders_v1`);
    await t2GlobalSql(
      `UPDATE mock_meta SET value = '1' WHERE key = 'schema_version'`,
    );
    const resumed = await runInDurableObject(stub, (instance) =>
      instance.ensureSchema(),
    );
    expect(resumed.schema_version).toBe(2);
    expect(await tableExists("orders_v1")).toBe(false);
    expect(await tableExists("orders")).toBe(true);
    expect(await version()).toBe("2");
    expect(await rowCount()).toBe(beforeCount);
  });

  it("runs a synchronous transaction and rolls request_logs to the limit", async () => {
    const id = env.MERCHANT_MOCK.newUniqueId();
    const stub = env.MERCHANT_MOCK.get(id);

    for (let i = 0; i < 3; i += 1) {
      const res = await stub.fetch(
        new Request(
          `https://merchant-mock.test${DIRECT_PATH}`,
          {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({}),
          },
        ),
      );
      // Task 2 turns the old placeholder 200 into a 422 field error, but each
      // rejected request still writes exactly one request_log row.
      expect(res.status).toBe(422);
      const body = (await res.json()) as {
        code: number;
        data: null;
      };
      expect(body.code).toBe(42200);
      expect(body.data).toBeNull();
    }

    const remaining = await runInDurableObject(stub, (instance) =>
      instance.pruneRequestLogs(1),
    );
    expect(remaining).toBe(1);
  });

  it("rejects malformed JSON with the fixed 422 envelope inside the DO", async () => {
    const id = env.MERCHANT_MOCK.newUniqueId();
    const res = await env.MERCHANT_MOCK
      .get(id)
      .fetch(
        new Request(`https://merchant-mock.test${DIRECT_PATH}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: "{not json",
        }),
      );
    expect(res.status).toBe(422);
    const body = await jsonBody(res);
    expect(body.code).toBe(42200);
    expect(body.data).toBeNull();
  });

  it("rejects valid JSON that is not an object with 42200", async () => {
    const id = env.MERCHANT_MOCK.newUniqueId();
    for (const raw of ["[]", '"string"', "null", "123", ""]) {
      const res = await env.MERCHANT_MOCK.get(id).fetch(
        new Request(`https://merchant-mock.test${DIRECT_PATH}`, {
          method: "POST",
          headers: { "content-type": "application/json" },
          body: raw,
        }),
      );
      expect(res.status).toBe(422);
      const body = await jsonBody(res);
      expect(body.code).toBe(42200);
      expect(body.message).toBe(
        "请求字段类型、必填项或格式无效",
      );
    }
  });
});

describe("create order contract (Task 2)", () => {
  beforeAll(async () => {
    await t2DrainQueue();
  });

  afterEach(async () => {
    await t2DrainQueue();
  });

  function key(label: string): string {
    return `k-${label}-${t2Counter++}-${Math.random().toString(36).slice(2, 8)}`;
  }

  it("returns 201 with the retained UUID prefix and the exact success data shape", async () => {
    const idemKey = key("success");
    const requestId = t2RequestId("success");
    const cdk = t2MarkerCdk("SUCCESS");
    const body = t2ValidBody({ cardKey: cdk });

    const res = await t2Create(body, {
      idempotencyKey: idemKey,
      requestId,
    });

    expect(res.status).toBe(201);
    const envelope = await jsonBody(res);
    expect(envelope.code).toBe(0);
    expect(envelope.message).toBe("success");
    expect(envelope.data).toEqual({
      order_no: expect.stringMatching(
        /^00000000-0000-4000-8000-[0-9a-f]{12}$/,
      ),
      card_key: cdk,
      order_type: "card_key",
      plan_type: "mock001",
      email: "t2buyer@example.com",
      status: "pending",
      message:
        "下单成功，订单已进入队列，请轮询查询最终结果",
    });

    const orderNo = (envelope.data as { order_no: string }).order_no;
    const rows = await t2GlobalSql<Record<string, unknown>>(
      `SELECT plan_type, status, scenario, step_index, retry_batch_no,
              retry_attempt, payment_confirmed, country, pay_link,
              payment_amount, payment_currency
       FROM orders WHERE order_no = ?`,
      orderNo,
    );
    expect(rows).toHaveLength(1);
    expect(rows[0]).toMatchObject({
      plan_type: "mock001",
      status: "pending",
      scenario: "success",
      step_index: 0,
      retry_batch_no: orderNo,
      retry_attempt: 1,
      payment_confirmed: 0,
      country: null,
      pay_link: null,
      payment_amount: null,
      payment_currency: "USD",
    });
  });

  it("derives plan_type from every CDK prefix and rejects unknown prefixes", () => {
    expect(derivePlanType("PLUS-EXAMPLE-0001")).toBe("plus");
    expect(derivePlanType("PRO5-EXAMPLE-0001")).toBe("pro5");
    expect(derivePlanType("PRO20-EXAMPLE-0001")).toBe("pro20");
    expect(derivePlanType("PRO50-EXAMPLE-0001")).toBe("pro50");
    expect(derivePlanType("MOCK001-MOCK-SUCCESS-0001")).toBe("mock001");
    expect(derivePlanType("UNKNOWN-1")).toBeNull();
    // PRO50 must not be mis-prefixed as PRO5.
    expect(derivePlanType("PRO50-X")).not.toBe("pro5");
  });

  it("maps an unknown CDK prefix to 40402 without an order or CDK claim", async () => {
    const cdk = `UNKNOWN-${t2Counter++}-${Math.random().toString(36).slice(2, 8)}`;
    const requestId = t2RequestId("unknown-card");
    const res = await t2Create(t2ValidBody({ cardKey: cdk }), {
      idempotencyKey: key("unknown-card"),
      requestId,
    });
    expect(res.status).toBe(404);
    const body = await jsonBody(res);
    expect(body.code).toBe(40402);
    expect(body.data).toBeNull();

    const claims = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM cdk_claims WHERE card_key = ?`,
      cdk,
    );
    expect(Number(claims[0].n)).toBe(0);
  });

  it("returns the fixed 404/40400 envelope for an unknown DO route", async () => {
    // The worker normally rejects unknown paths before reaching the DO, but
    // the DO must still emit the correct envelope if invoked directly.
    const stub = env.MERCHANT_MOCK.get(
      env.MERCHANT_MOCK.idFromName("global"),
    );
    const res = await runInDurableObject(stub, (instance) =>
      instance.fetch(
        new Request(
          "https://mock.invalid/api/v1/third-party/orders/not-a-route",
          {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: "{}",
          },
        ),
      ),
    );
    expect(res.status).toBe(404);
    const body = await jsonBody(res);
    expect(body.code).toBe(40400);
    expect(body.data).toBeNull();
  });

  it("masks the email and persists only HMAC fingerprints and existence metadata", async () => {
    const rawAccessToken = t2Jwt();
    const rawSessionToken = "sess-raw-secret-" + Math.random().toString(36);
    const cdk = t2UniqueCdk("MOCK001");
    const email = "t2redact@example.com";
    const requestId = t2RequestId("redact");

    const res = await t2Create(
      t2ValidBody({
        cardKey: cdk,
        token: {
          user: { email },
          account: { id: "acct-redact-0001" },
          accessToken: rawAccessToken,
          sessionToken: rawSessionToken,
        },
      }),
      { idempotencyKey: key("redact"), requestId },
    );
    expect(res.status).toBe(201);
    const { order_no: orderNo } = (await jsonBody(res))
      .data as { order_no: string };

    const rows = await t2GlobalSql<Record<string, unknown>>(
      `SELECT * FROM orders WHERE order_no = ?`,
      orderNo,
    );
    expect(rows).toHaveLength(1);
    const row = rows[0];
    const serialized = JSON.stringify(row);
    expect(serialized).not.toContain(rawAccessToken);
    expect(serialized).not.toContain(rawSessionToken);

    expect(row.email).toBe(email);
    expect(row.email_masked).toBe("t***@e***.com");
    expect(row.account_id_hmac).toMatch(/^[0-9a-f]{64}$/);
    expect(row.access_token_hmac).toMatch(/^[0-9a-f]{64}$/);
    expect(row.session_token_hmac).toMatch(/^[0-9a-f]{64}$/);
    expect(row.access_token_hmac).not.toBe(rawAccessToken);

    const meta = JSON.parse(row.token_meta_json as string) as Record<
      string,
      unknown
    >;
    expect(Object.keys(meta).sort()).toEqual([
      "access_token_hmac",
      "has_access_token",
      "has_session_token",
      "hmac_version",
      "session_token_hmac",
      "token_field_names",
    ]);
    expect(meta.hmac_version).toBe("v1");
    expect(meta.has_access_token).toBe(true);
    expect(meta.has_session_token).toBe(true);
    expect(meta.access_token_hmac).toBe(row.access_token_hmac);
    expect(meta.session_token_hmac).toBe(row.session_token_hmac);
    expect(meta.token_field_names).toEqual([
      "user.email",
      "account.id",
      "accessToken",
      "sessionToken",
    ]);
    expect(row.token_field_names).toBe(
      JSON.stringify(meta.token_field_names),
    );

    const logs = await t2GlobalSql<Record<string, unknown>>(
      `SELECT * FROM request_logs WHERE request_id = ?`,
      requestId,
    );
    expect(logs).toHaveLength(1);
    const logText = JSON.stringify(logs[0]);
    expect(logText).not.toContain(rawAccessToken);
    expect(logText).not.toContain(rawSessionToken);
    expect(logText).not.toContain(cdk);
    expect(logText).not.toContain(email);
    expect(logs[0].route_name).toBe("create");
    expect(logs[0].http_status).toBe(201);
    expect(logs[0].biz_code).toBe(0);
    expect(logs[0].order_no).toBe(orderNo);
    expect(logs[0].first_order_no).toBe(orderNo);
  });

  it("replays the original 201 snapshot with HTTP 200 and does not consume a newly armed queue", async () => {
    const idemKey = key("replay");
    const cdk = t2UniqueCdk();
    const body = t2ValidBody({ cardKey: cdk });

    const first = await t2Create(body, {
      idempotencyKey: idemKey,
      requestId: t2RequestId("replay-1"),
    });
    expect(first.status).toBe(201);
    const firstBody = await jsonBody(first);
    const orderNo = (firstBody.data as { order_no: string }).order_no;

    await t2SetQueue([{ scenario: "create_rate_limited" }]);

    const second = await t2Create(body, {
      idempotencyKey: idemKey,
      requestId: t2RequestId("replay-2"),
    });
    expect(second.status).toBe(200);
    const secondBody = await jsonBody(second);
    expect(secondBody).toEqual(firstBody);
    expect(
      (secondBody.data as { order_no: string }).order_no,
    ).toBe(orderNo);

    const queueRows = await t2GlobalSql<{ next_scenario_queue: string }>(
      `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
    );
    expect(JSON.parse(queueRows[0].next_scenario_queue)).toHaveLength(1);

    const idemRows = await t2GlobalSql<{
      first_status_code: number;
      order_no: string;
    }>(
      `SELECT first_status_code, order_no FROM idempotency_records
       WHERE idempotency_key = ?`,
      idemKey,
    );
    expect(idemRows).toHaveLength(1);
    expect(idemRows[0].first_status_code).toBe(201);
    expect(idemRows[0].order_no).toBe(orderNo);
  });

  it("returns 40904 for the same key with a different body and writes a log but no new order/claim", async () => {
    const idemKey = key("conflict");
    const cdk = t2UniqueCdk();
    const firstBody = t2ValidBody({
      cardKey: cdk,
      country: "PH",
    });
    const first = await t2Create(firstBody, {
      idempotencyKey: idemKey,
      requestId: t2RequestId("conflict-1"),
    });
    expect(first.status).toBe(201);
    const orderNo = (await jsonBody(first)).data as { order_no: string };

    const conflictRequestId = t2RequestId("conflict-2");
    const second = await t2Create(
      { ...firstBody, country: "US" },
      { idempotencyKey: idemKey, requestId: conflictRequestId },
    );
    expect(second.status).toBe(409);
    const envelope = await jsonBody(second);
    expect(envelope.code).toBe(40904);
    expect(envelope.data).toBeNull();

    const orderRows = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM orders WHERE idempotency_key = ?`,
      idemKey,
    );
    expect(Number(orderRows[0].n)).toBe(1);

    const claimRows = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM cdk_claims WHERE card_key = ?`,
      cdk,
    );
    expect(Number(claimRows[0].n)).toBe(1);

    const logs = await t2GlobalSql<{
      biz_code: number;
      http_status: number;
      error_category: string;
      order_no: string | null;
    }>(
      `SELECT biz_code, http_status, error_category, order_no
       FROM request_logs WHERE request_id = ?`,
      conflictRequestId,
    );
    expect(logs).toHaveLength(1);
    expect(logs[0].biz_code).toBe(40904);
    expect(logs[0].http_status).toBe(409);
    expect(logs[0].error_category).toBe("idempotency_conflict");
    expect(logs[0].order_no).toBe(orderNo.order_no);
  });

  it("allows a missing Idempotency-Key and creates separate orders on repeated submissions", async () => {
    const firstCdk = t2UniqueCdk();
    const secondCdk = t2UniqueCdk();
    const first = await t2Create(t2ValidBody({ cardKey: firstCdk }), {
      idempotencyKey: null,
      requestId: t2RequestId("nokey-1"),
    });
    const second = await t2Create(t2ValidBody({ cardKey: secondCdk }), {
      idempotencyKey: null,
      requestId: t2RequestId("nokey-2"),
    });
    expect(first.status).toBe(201);
    expect(second.status).toBe(201);

    const firstNo = ((await jsonBody(first)).data as { order_no: string })
      .order_no;
    const secondNo = ((await jsonBody(second)).data as { order_no: string })
      .order_no;
    expect(firstNo).not.toBe(secondNo);

    const idemRows = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM idempotency_records
       WHERE order_no IN (?, ?)`,
      firstNo,
      secondNo,
    );
    expect(Number(idemRows[0].n)).toBe(0);
  });

  it("rejects empty, whitespace-only, non-string and over-long Idempotency-Keys with 42200", async () => {
    const longKey = "a".repeat(129);
    for (const bad of ["", "   ", longKey]) {
      const res = await t2Create(t2ValidBody(), {
        idempotencyKey: bad,
        requestId: t2RequestId("badkey"),
      });
      expect(res.status).toBe(422);
      expect((await jsonBody(res)).code).toBe(42200);
    }

    expect(validateIdempotencyKey(undefined).ok).toBe(true);
    expect(validateIdempotencyKey(null).ok).toBe(true);
    expect(validateIdempotencyKey("  valid-key ").ok).toBe(true);
    expect(validateIdempotencyKey("").ok).toBe(false);
    expect(validateIdempotencyKey("   ").ok).toBe(false);
    expect(validateIdempotencyKey("a".repeat(128)).ok).toBe(true);
    expect(validateIdempotencyKey("a".repeat(129)).ok).toBe(false);
    expect(validateIdempotencyKey(123).ok).toBe(false);
    expect(validateIdempotencyKey({ key: "x" }).ok).toBe(false);
  });

  it("does not consume an armed scenario queue when field validation fails", async () => {
    await t2SetQueue([{ scenario: "create_rate_limited" }]);
    const idemKey = key("invalid-email");

    const res = await t2Create(
      t2ValidBody({ token: { user: {} } }),
      { idempotencyKey: idemKey, requestId: t2RequestId("invalid-email") },
    );
    expect(res.status).toBe(422);
    expect((await jsonBody(res)).code).toBe(42200);

    const queueRows = await t2GlobalSql<{ next_scenario_queue: string }>(
      `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
    );
    expect(JSON.parse(queueRows[0].next_scenario_queue)).toHaveLength(1);

    const idemRows = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM idempotency_records WHERE idempotency_key = ?`,
      idemKey,
    );
    expect(Number(idemRows[0].n)).toBe(0);
  });

  it("returns 42200 for missing or invalid email/account id and bad orderType/cardKey", async () => {
    const cases: Array<[Record<string, unknown>, number]> = [
      [t2ValidBody({ token: { user: {} } }), 42200],
      [t2ValidBody({ token: { user: { email: "not-an-email" } } }), 42200],
      [t2ValidBody({ token: { user: { email: "   " } } }), 42200],
      [
        t2ValidBody({
          token: {
            user: { email: `${"a".repeat(244)}@example.com` },
          },
        }),
        42200,
      ],
      [t2ValidBody({ token: { account: {} } }), 42200],
      [t2ValidBody({ orderType: "direct" }), 42200],
      [t2ValidBody({ orderType: undefined }), 42200],
      [t2ValidBody({ cardKey: "" }), 42200],
      [t2ValidBody({ cardKey: "x".repeat(129) }), 42200],
    ];

    for (const [body, code] of cases) {
      const res = await t2Create(body, {
        idempotencyKey: key("field"),
        requestId: t2RequestId("field"),
      });
      expect(res.status).toBe(422);
      const envelope = await jsonBody(res);
      expect(envelope.code).toBe(code);
      expect(envelope.data).toBeNull();
    }
  });

  it("accepts a 255-character email after trimming whitespace", () => {
    const email = ` ${"a".repeat(243)}@example.com `;
    expect(email.trim()).toHaveLength(255);
    const result = validateCreateBody({
      orderType: "card_key",
      cardKey: "MOCK001-EMAIL-LENGTH",
      token: {
        user: { email },
        account: { id: "acct-email-length" },
        accessToken: t2Jwt(),
        sessionToken: "sess-email-length",
      },
    });
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.value.email).toHaveLength(255);
    }
  });

  it("normalizes trimmed/lowercased identity values", () => {
    const result = validateCreateBody({
      orderType: "card_key",
      cardKey: "  MOCK001-X  ",
      token: {
        user: { email: "  Buyer@Example.COM " },
        account: { id: " acct-1 " },
        accessToken: t2Jwt(),
        sessionToken: "sess",
      },
    });
    expect(result.ok).toBe(true);
    if (!result.ok) return;
    expect(result.value.email).toBe("buyer@example.com");
    expect(result.value.accountId).toBe("acct-1");
    expect(result.value.cardKey).toBe("MOCK001-X");
  });

  it("maps missing access/session credentials to 40005-40008", async () => {
    const accessMissing = await t2Create(
      t2ValidBody({ token: { accessToken: "" } }),
      { idempotencyKey: key("no-access") },
    );
    expect(accessMissing.status).toBe(400);
    expect((await jsonBody(accessMissing)).code).toBe(40005);

    const sessionMissing = await t2Create(
      t2ValidBody({ token: { sessionToken: "" } }),
      { idempotencyKey: key("no-session") },
    );
    expect(sessionMissing.status).toBe(400);
    expect((await jsonBody(sessionMissing)).code).toBe(40006);

    const sessionWrongType = await t2Create(
      t2ValidBody({ token: { sessionToken: 123 } }),
      { idempotencyKey: key("bad-session-type") },
    );
    expect(sessionWrongType.status).toBe(400);
    expect((await jsonBody(sessionWrongType)).code).toBe(40007);

    // 40008 (refresh/account inconsistency) is injected by the one-shot
    // create_session_expired scenario.
    await t2SetQueue([
      { scenario: "create_session_expired", params: { code: 40008 } },
    ]);
    const injected = await t2Create(t2ValidBody(), {
      idempotencyKey: key("session-40008"),
    });
    expect(injected.status).toBe(400);
    expect((await jsonBody(injected)).code).toBe(40008);
  });

  it("accepts a known session cookie and hashes its value without persisting it", async () => {
    const rawCookieValue = "raw-cookie-secret-9f3a";
    const cookieHeader = `session=${rawCookieValue}; other=ignore`;
    const cdk = t2UniqueCdk("MOCK001");
    const body = t2ValidBody({
      cardKey: cdk,
      // No sessionToken / root session / root cookie: the Cookie header is
      // the accepted session credential.
      token: { sessionToken: undefined },
    });

    const res = await t2Create(body, {
      idempotencyKey: key("session-cookie"),
      requestId: t2RequestId("session-cookie"),
      headers: { cookie: cookieHeader },
    });
    expect(res.status).toBe(201);
    const { order_no: orderNo } = (await jsonBody(res)).data as {
      order_no: string;
    };

    const rows = await t2GlobalSql<Record<string, unknown>>(
      `SELECT * FROM orders WHERE order_no = ?`,
      orderNo,
    );
    const serialized = JSON.stringify(rows[0]);
    expect(serialized).not.toContain(rawCookieValue);
    expect(serialized).not.toContain("raw-cookie-secret");

    const meta = JSON.parse(rows[0].token_meta_json as string) as {
      session_token_hmac: string;
      token_field_names: string[];
    };
    expect(meta.token_field_names).toEqual([
      "user.email",
      "account.id",
      "accessToken",
      "cookie",
    ]);
    expect(meta.session_token_hmac).toBe(
      await hmacHex(
        env.HMAC_PEPPER,
        HMAC_DOMAINS.token,
        rawCookieValue,
      ),
    );

    const logs = await t2GlobalSql<Record<string, unknown>>(
      `SELECT * FROM request_logs WHERE order_no = ?`,
      orderNo,
    );
    expect(JSON.stringify(logs)).not.toContain(rawCookieValue);
  });

  it("maps malformed, invalid and expired access tokens to 40024-40027", async () => {
    const cases: Array<[string, number]> = [
      ["not-a-jwt", 40024],
      [t2Jwt({ exp: "not-a-number" }), 40025],
      [t2Jwt({ exp: 1000000000 }), 40026],
      [t2Jwt({ iat: undefined, exp: 4000000000 }), 40027],
    ];

    for (const [accessToken, code] of cases) {
      const res = await t2Create(
        t2ValidBody({ token: { accessToken } }),
        { idempotencyKey: key("jwt") },
      );
      expect(res.status).toBe(400);
      const body = await jsonBody(res);
      expect(body.code).toBe(code);
      expect(body.data).toBeNull();
    }
  });

  it("rejects an active CDK reused under a different key with 40902 and no second claim", async () => {
    const cdk = t2UniqueCdk();
    const body = t2ValidBody({ cardKey: cdk });

    const first = await t2Create(body, {
      idempotencyKey: key("cdk-first"),
      requestId: t2RequestId("cdk-1"),
    });
    expect(first.status).toBe(201);

    const second = await t2Create(body, {
      idempotencyKey: key("cdk-second"),
      requestId: t2RequestId("cdk-2"),
    });
    expect(second.status).toBe(409);
    expect((await jsonBody(second)).code).toBe(40902);

    const orders = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM orders WHERE card_key = ?`,
      cdk,
    );
    expect(Number(orders[0].n)).toBe(1);
    const claims = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM cdk_claims WHERE card_key = ?`,
      cdk,
    );
    expect(Number(claims[0].n)).toBe(1);
  });

  it("supports 40903 (disabled/unavailable CDK) through the card-used scenario", async () => {
    const cdk = t2UniqueCdk();
    await t2SetQueue([
      { scenario: "create_card_used", params: { code: 40903 } },
    ]);
    const res = await t2Create(t2ValidBody({ cardKey: cdk }), {
      idempotencyKey: key("cdk-40903"),
    });
    expect(res.status).toBe(409);
    expect((await jsonBody(res)).code).toBe(40903);

    const claims = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM cdk_claims WHERE card_key = ?`,
      cdk,
    );
    expect(Number(claims[0].n)).toBe(0);
  });

  it("maps merchant-disabled rejection to 40301 without persisting an order", async () => {
    const idemKey = key("disabled");
    const cdk = t2UniqueCdk();
    await t2SetQueue([{ scenario: "create_merchant_disabled" }]);

    const res = await t2Create(t2ValidBody({ cardKey: cdk }), {
      idempotencyKey: idemKey,
      requestId: t2RequestId("disabled"),
    });
    expect(res.status).toBe(403);
    const envelope = await jsonBody(res);
    expect(envelope.code).toBe(40301);
    expect(envelope.data).toBeNull();

    const orders = await t2GlobalSql(
      `SELECT COUNT(*) AS n FROM orders WHERE idempotency_key = ?`,
      idemKey,
    );
    expect(Number(orders[0].n)).toBe(0);
    const queue = await t2GlobalSql<{ next_scenario_queue: string }>(
      `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
    );
    expect(JSON.parse(queue[0].next_scenario_queue)).toHaveLength(0);
  });

  it("returns 42902 with a Retry-After header for the rate-limit scenario", async () => {
    await t2SetQueue([
      {
        scenario: "create_rate_limited",
        params: { retryAfterSeconds: 42 },
      },
    ]);
    const res = await t2Create(t2ValidBody(), {
      idempotencyKey: key("rate"),
    });
    expect(res.status).toBe(429);
    expect(res.headers.get("retry-after")).toBe("42");
    const envelope = await jsonBody(res);
    expect(envelope.code).toBe(42902);
    expect(envelope.data).toBeNull();

    // Default retry delay when the scenario omits a value.
    const defaultSpec = createRejectionFor({
      name: "create_rate_limited",
      params: {},
      source: "queue",
    });
    expect(defaultSpec?.code).toBe(42902);
    expect(defaultSpec?.retryAfterSeconds).toBe(30);
  });

  it("maps the remaining configured create rejection scenarios", async () => {
    const expectations: Array<[string, number, number]> = [
      ["create_business_rejected", 400, 40009],
      ["create_card_not_found", 404, 40402],
      ["create_card_unavailable", 400, 40012],
      ["create_maintenance", 503, 50300],
      ["create_server_error", 500, 50001],
    ];

    for (const [scenario, http, code] of expectations) {
      const cdk = t2UniqueCdk();
      await t2SetQueue([{ scenario }]);
      const res = await t2Create(t2ValidBody({ cardKey: cdk }), {
        idempotencyKey: key(scenario),
      });
      expect(res.status).toBe(http);
      expect((await jsonBody(res)).code).toBe(code);
    }

    // Code overrides allowed for the business/card-unavailable scenarios.
    expect(
      createRejectionFor({
        name: "create_business_rejected",
        params: { code: 40020 },
        source: "queue",
      })?.code,
    ).toBe(40020);
    expect(
      createRejectionFor({
        name: "create_card_unavailable",
        params: { code: 40022 },
        source: "queue",
      })?.code,
    ).toBe(40022);
    // Unknown override codes are ignored in favor of the default.
    expect(
      createRejectionFor({
        name: "create_card_used",
        params: { code: 99999 },
        source: "queue",
      })?.code,
    ).toBe(40902);
  });

  it("validates the JCS canonical form and SHA-256 request hash", async () => {
    expect(canonicalizeJcs({ a: null })).toBe('{"a":null}');
    expect(canonicalizeJcs({})).toBe("{}");
    expect(await normalizeRequestHash({ a: null })).toBe(
      "d091f9c83c091f79652fe8786375b3fe4ce0861a56f5bfbafedbe431877ff0e8",
    );
    expect(await normalizeRequestHash({})).toBe(
      "44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a",
    );
    expect(
      await normalizeRequestHash({ a: null }),
    ).not.toBe(await normalizeRequestHash({}));

    // Object key order is sorted and arrays preserve order.
    expect(canonicalizeJcs({ b: 1, a: 2 })).toBe('{"a":2,"b":1}');
    expect(canonicalizeJcs([1, { b: 2, a: 1 }, null])).toBe(
      '[1,{"a":1,"b":2},null]',
    );

    // NFC normalization makes decomposed/composed é identical.
    expect(canonicalizeJcs({ x: "e\u0301" })).toBe(
      canonicalizeJcs({ x: "\u00e9" }),
    );

    // Escaping of quote, backslash and control characters.
    expect(canonicalizeJcs({ a: 'b"c\\d\ne' })).toBe(
      '{"a":"b\\"c\\\\d\\ne"}',
    );

    // Number serialization: integers, decimals, exponent notation and -0.
    expect(
      canonicalizeJcs({
        i: 1,
        d: 1.5,
        e: 1e21,
        z: -0,
        tiny: 1e-7,
      }),
    ).toBe(
      '{"d":1.5,"e":1e+21,"i":1,"tiny":1e-7,"z":0}',
    );

    // Non-finite numbers are rejected (JSON.parse can never produce them).
    expect(() => canonicalizeJcs({ x: Number.NaN })).toThrow();
    expect(() => canonicalizeJcs({ x: Number.POSITIVE_INFINITY })).toThrow();

    const hash = await normalizeRequestHash({ a: 1 });
    expect(hash).toMatch(/^[0-9a-f]{64}$/);
    expect(hash).toBe(await normalizeRequestHash({ a: 1 }));
  });

  it("derives a retained-prefix UUID and a masked email", () => {
    expect(generateOrderNo()).toMatch(
      /^00000000-0000-4000-8000-[0-9a-f]{12}$/,
    );
    expect(maskEmail("buyer@example.com")).toBe("b***@e***.com");
    expect(maskEmail("not-an-email")).toBe("***");
  });

  it("parses one-shot scenario queues and CDK markers", () => {
    expect(parseScenarioQueue("[]")).toEqual([]);
    expect(
      parseScenarioQueue(
        JSON.stringify([
          { scenario: "success" },
          { scenario: "create_rate_limited", params: { x: 1 } },
        ]),
      ),
    ).toHaveLength(2);
    expect(parseScenarioQueue("not json")).toEqual([]);
    expect(
      parseScenarioQueue(JSON.stringify([{ params: {} }])),
    ).toEqual([]);

    expect(
      scenarioFromCdk("MOCK001-MOCK-SUCCESS-0001")?.name,
    ).toBe("success");
    expect(
      scenarioFromCdk("MOCK001-MOCK-CREATE_RATE_LIMITED-0009")?.name,
    ).toBe("create_rate_limited");
    expect(scenarioFromCdk("MOCK001-PLAIN-0001")).toBeNull();
  });

  it("keeps every mapped error code on the fixed envelope and logs a category", () => {
    const required = [
      40106, 40107, 40301, 40005, 40006, 40007, 40008, 40009, 40012,
      40020, 40022, 40024, 40025, 40026, 40027, 40402, 40403, 40902,
      40903, 40904, 42200, 42902, 50300, 50001,
    ];
    for (const code of required) {
      const spec = ERROR_CODES[code];
      expect(spec, `missing error mapping for ${code}`).toBeDefined();
      expect(spec.http).toBeGreaterThanOrEqual(400);
      expect(typeof spec.message).toBe("string");
      expect(spec.message.length).toBeGreaterThan(0);
      expect(categoryForCode(code)).toBeTruthy();
    }
  });
});

describe("configuration files", () => {
  it("wrangler.jsonc declares the production route, disabled dev URLs and SQLite migration", () => {
    expect(wranglerConfig.name).toBe("dujiao-merchant-mock");
    expect(wranglerConfig.main).toBe("src/worker.ts");
    expect(wranglerConfig.compatibility_date).toMatch(/^\d{4}-\d{2}-\d{2}$/);
    expect(wranglerConfig.workers_dev).toBe(false);
    expect(wranglerConfig.preview_urls).toBe(false);
    expect(wranglerConfig.routes.length).toBeGreaterThan(0);
    expect(wranglerConfig.routes[0].pattern).toContain("merchant-mock");
    expect(wranglerConfig.routes[0].custom_domain).toBe(true);

    const migration = wranglerConfig.migrations.find(
      (m) => m.tag === "v1",
    );
    expect(migration).toBeDefined();
    expect(migration?.new_sqlite_classes).toContain("MerchantMockDO");
    expect(wranglerConfig.vars.ENVIRONMENT).toBe("local");
  });

  it("vitest.config.ts uses the Workers pool and enforces 90% line coverage", () => {
    expect(vitestConfigRaw).toContain("defineWorkersConfig");
    expect(vitestConfigRaw).toContain('configPath: "./wrangler.jsonc"');
    expect(vitestConfigRaw).toMatch(/lines:\s*90/);
    // workerd lacks node:inspector, so the Workers pool uses istanbul.
    expect(vitestConfigRaw).toContain('provider: "istanbul"');
    // The contract still pins the requested v8 provider (same 3.x line).
    expect(packageJson.devDependencies["@vitest/coverage-v8"]).toBe("3.2.7");
    expect(packageJson.devDependencies["@vitest/coverage-istanbul"]).toBe(
      "3.2.7",
    );
  });
});

describe("query order contract (Task 3)", () => {
  beforeAll(async () => {
    await t2DrainQueue();
  });

  afterEach(async () => {
    await t2DrainQueue();
  });

  const FIXED_CREATED = "2026-09-27T04:00:00.000Z";
  const FIXED_UPDATED = "2026-09-27T04:01:00.000Z";
  const FIXED_FINISHED = "2026-09-27T04:01:30.000Z";
  const OLD_UPDATED = "2026-01-01T00:00:00.000Z";
  const BEIJING_TIME_RE =
    /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/;

  interface CreatedOrder {
    orderNo: string;
    cdk: string;
    email: string;
    accessToken: string;
    sessionToken: string;
  }

  async function t3Create(
    options: { email?: string; cdk?: string } = {},
  ): Promise<CreatedOrder> {
    const email = options.email ?? "t3buyer@example.com";
    const cdk = options.cdk ?? t2UniqueCdk("MOCK001");
    const accessToken = t2Jwt();
    const sessionToken = `t3-session-secret-${t2Counter++}`;
    const idempotencyKey = `t3-k-${t2Counter++}-${Math.random()
      .toString(36)
      .slice(2, 8)}`;

    const res = await t2Create(
      t2ValidBody({
        cardKey: cdk,
        token: {
          user: { email },
          accessToken,
          sessionToken,
        },
      }),
      {
        idempotencyKey,
        requestId: t2RequestId("create"),
      },
    );
    expect(res.status).toBe(201);
    const envelope = await jsonBody(res);
    return {
      orderNo: (envelope.data as { order_no: string }).order_no,
      cdk,
      email,
      accessToken,
      sessionToken,
    };
  }

  async function t3Query(
    body: unknown,
    requestId?: string,
  ): Promise<Response> {
    const headers: Record<string, string> = {
      "x-api-key": API_KEY,
    };
    if (requestId) headers["x-request-id"] = requestId;
    return SELF.fetch(post(QUERY_PATH, body, headers));
  }

  async function t3OrderRow(
    orderNo: string,
  ): Promise<Record<string, unknown>> {
    const rows = await t2GlobalSql<Record<string, unknown>>(
      `SELECT * FROM orders WHERE order_no = ?`,
      orderNo,
    );
    expect(rows).toHaveLength(1);
    return rows[0];
  }

  /** Apply a simulated upstream/admin key-state transition. The writer
   *  (Task 4 evaluator / Task 5 admin API) is responsible for bumping
   *  state_version; the query endpoint itself never changes status. */
  async function t3Transition(
    orderNo: string,
    columns: Record<string, unknown>,
  ): Promise<void> {
    const entries = Object.entries(columns);
    const setClause = entries.map(([key]) => `${key} = ?`).join(", ");
    await t2GlobalSql(
      `UPDATE orders
       SET ${setClause}, state_version = state_version + 1
       WHERE order_no = ?`,
      ...entries.map(([, value]) => value),
      orderNo,
    );
  }

  async function t3Logs(
    requestId: string,
  ): Promise<Record<string, unknown>[]> {
    return t2GlobalSql<Record<string, unknown>>(
      `SELECT * FROM request_logs WHERE request_id = ?`,
      requestId,
    );
  }

  it("validates missing/empty/over-long/non-string orders and batches with 42200", async () => {
    const badBodies: unknown[] = [
      {},
      { order_no: null },
      { order_no: undefined },
      { order_no: "" },
      { order_no: "   " },
      { order_no: 123 },
      { order_no: true },
      { order_no: { value: "x" } },
      { order_no: ["ok", 123] },
      { order_no: ["ok", null] },
      { order_no: ["ok", {}] },
      { order_no: [] },
      { order_no: [""] },
      { order_no: ["   "] },
      { order_no: "a".repeat(101) },
      { order_no: ["a".repeat(101)] },
      { order_no: Array.from({ length: 101 }, () => "00000000-0000-4000-8000-000000000000") },
    ];

    for (const body of badBodies) {
      const res = await t3Query(body, t2RequestId("bad-query"));
      expect(res.status, JSON.stringify(body)).toBe(422);
      const envelope = await jsonBody(res);
      expect(envelope.code).toBe(42200);
      expect(envelope.data).toBeNull();
      expect(envelope.message).toBe(
        "请求字段类型、必填项或格式无效",
      );
    }

    // Boundary values are accepted by validation (a 100-char scalar is a
    // lookup miss -> 40403; a 100-item batch of unknown UUIDs -> []).
    const longScalar = "a".repeat(100);
    const singleMiss = await t3Query({ order_no: longScalar });
    expect(singleMiss.status).toBe(404);
    expect((await jsonBody(singleMiss)).code).toBe(40403);

    const batch100 = Array.from(
      { length: 100 },
      (_, i) =>
        `00000000-0000-4000-8000-${String(i).padStart(12, "0")}`,
    );
    const batchRes = await t3Query({ order_no: batch100 });
    expect(batchRes.status).toBe(200);
    const batchBody = await jsonBody(batchRes);
    expect(batchBody.code).toBe(0);
    expect(batchBody.data).toEqual([]);
  });

  it("accepts a whitespace-padded UUID and returns the single object shape", async () => {
    const order = await t3Create();
    const res = await t3Query({ order_no: `  ${order.orderNo}  ` });
    expect(res.status).toBe(200);
    const envelope = await jsonBody(res);
    expect(envelope.code).toBe(0);
    expect(Array.isArray(envelope.data)).toBe(false);
    expect(
      (envelope.data as { order_no: string }).order_no,
    ).toBe(order.orderNo);
  });

  it("returns every §8.2 response field with booleans, parsed payment_result and Beijing times", async () => {
    const order = await t3Create({ email: "t3fields@example.com" });
    await t3Transition(order.orderNo, {
      status: "success",
      payment_confirmed: 1,
      country: "PH",
      pay_link: null,
      payment_amount: "15.75",
      payment_currency: "USD",
      is_subscription_cancelled: 1,
      failure_reason: null,
      verification_state: null,
      verification_reason: null,
      payment_result_json: JSON.stringify({
        success: true,
        failure_detail: null,
      }),
      created_at: FIXED_CREATED,
      updated_at: FIXED_UPDATED,
      finished_at: FIXED_FINISHED,
    });

    const res = await t3Query(
      { order_no: order.orderNo },
      t2RequestId("fields"),
    );
    expect(res.status).toBe(200);
    const envelope = await jsonBody(res);
    expect(envelope.code).toBe(0);
    expect(envelope.message).toBe("success");
    const responseData = envelope.data as {
      is_subscription_cancelled: unknown;
      payment_confirmed: unknown;
    };
    expect(responseData.is_subscription_cancelled).toBe(1);
    expect(typeof responseData.is_subscription_cancelled).toBe("number");
    expect(responseData.payment_confirmed).toBe(true);
    expect(typeof responseData.payment_confirmed).toBe("boolean");
    expect(envelope.data).toEqual({
      order_no: order.orderNo,
      order_type: "card_key",
      country: "PH",
      plan_type: "mock001",
      card_key: order.cdk,
      email: "t3fields@example.com",
      pay_link: null,
      payment_amount: "15.75",
      payment_currency: "USD",
      is_subscription_cancelled: 1,
      retry_batch_no: order.orderNo,
      retry_attempt: 1,
      status: "success",
      failure_reason: null,
      payment_confirmed: true,
      subscription_verification_state: null,
      subscription_verification_reason: null,
      payment_result: { success: true, failure_detail: null },
      finished_at: "2026-09-27 12:01:30",
      created_at: "2026-09-27 12:00:00",
      // A successful query is a normal step and refreshes updated_at even
      // for a terminal order; only finished_at stays fixed.
      updated_at: expect.stringMatching(BEIJING_TIME_RE),
    });

    await t3Transition(order.orderNo, {
      is_subscription_cancelled: 0,
    });
    const cancelledZero = await t3Query({ order_no: order.orderNo });
    const zeroData = (await jsonBody(cancelledZero)).data as {
      is_subscription_cancelled: unknown;
    };
    expect(zeroData.is_subscription_cancelled).toBe(0);
    expect(typeof zeroData.is_subscription_cancelled).toBe("number");
  });

  it("returns null payment_result for malformed JSON instead of failing the query", async () => {
    const order = await t3Create();
    await t3Transition(order.orderNo, {
      payment_result_json: "not-valid-json",
      updated_at: FIXED_UPDATED,
    });

    const res = await t3Query({ order_no: order.orderNo });
    expect(res.status).toBe(200);
    const data = (await jsonBody(res)).data as {
      payment_result: unknown;
    };
    expect(data.payment_result).toBeNull();
  });

  it("preserves batch order and duplicates, and advances each distinct order only once", async () => {
    const a = await t3Create();
    const b = await t3Create();
    await t2GlobalSql(
      `UPDATE orders SET updated_at = ? WHERE order_no IN (?, ?)`,
      OLD_UPDATED,
      a.orderNo,
      b.orderNo,
    );

    const res = await t3Query(
      { order_no: [a.orderNo, b.orderNo, a.orderNo] },
      t2RequestId("batch-dup"),
    );
    expect(res.status).toBe(200);
    const envelope = await jsonBody(res);
    expect(envelope.code).toBe(0);
    const data = envelope.data as Array<{
      order_no: string;
      updated_at: string;
      step_index?: number;
    }>;
    expect(data).toHaveLength(3);
    expect(data.map((row) => row.order_no)).toEqual([
      a.orderNo,
      b.orderNo,
      a.orderNo,
    ]);
    // The two duplicate positions reuse the same post-advance snapshot.
    expect(data[0]).toEqual(data[2]);
    expect(data[0].updated_at).not.toBe(OLD_UPDATED);

    const rows = await t2GlobalSql<{
      order_no: string;
      step_index: number;
      state_version: number;
    }>(
      `SELECT order_no, step_index, state_version FROM orders
       WHERE order_no IN (?, ?) ORDER BY order_no`,
      a.orderNo,
      b.orderNo,
    );
    const byNo = new Map(rows.map((row) => [row.order_no ?? "", row]));
    expect(byNo.get(a.orderNo)?.step_index).toBe(1);
    expect(byNo.get(b.orderNo)?.step_index).toBe(1);
    // Pure pending advancement does not increment state_version.
    expect(byNo.get(a.orderNo)?.state_version).toBe(0);
    expect(byNo.get(b.orderNo)?.state_version).toBe(0);
  });

  it("skips missing batch entries, returns [] when none match, and 40403 for a single miss", async () => {
    const a = await t3Create();
    const b = await t3Create();
    const missingOne =
      "00000000-0000-4000-8000-000000000001";
    const missingTwo =
      "00000000-0000-4000-8000-000000000002";

    const mixed = await t3Query({
      order_no: [a.orderNo, missingOne, b.orderNo, a.orderNo],
    });
    expect(mixed.status).toBe(200);
    const mixedData = (await jsonBody(mixed)).data as Array<{
      order_no: string;
    }>;
    expect(mixedData.map((row) => row.order_no)).toEqual([
      a.orderNo,
      b.orderNo,
      a.orderNo,
    ]);

    const allMissing = await t3Query({
      order_no: [missingOne, missingTwo],
    });
    expect(allMissing.status).toBe(200);
    const allBody = await jsonBody(allMissing);
    expect(allBody.code).toBe(0);
    expect(allBody.data).toEqual([]);

    const singleMissing = await t3Query({ order_no: missingOne });
    expect(singleMissing.status).toBe(404);
    const singleBody = await jsonBody(singleMissing);
    expect(singleBody.code).toBe(40403);
    expect(singleBody.data).toBeNull();
    expect(singleBody.message).toBe("订单不存在");

    // Missing UUIDs never advance any real order.
    const aRow = await t3OrderRow(a.orderNo);
    expect(aRow.step_index).toBe(1);
  });

  it("advances step_index/updated_at for pending queries without bumping state_version", async () => {
    const order = await t3Create();
    await t2GlobalSql(
      `UPDATE orders
       SET updated_at = ?, state_version = 0, step_index = 0
       WHERE order_no = ?`,
      OLD_UPDATED,
      order.orderNo,
    );

    for (const expectedStep of [1, 2]) {
      const res = await t3Query({ order_no: order.orderNo });
      expect(res.status).toBe(200);
      const data = (await jsonBody(res)).data as {
        updated_at: string;
      };
      expect(data.updated_at).not.toBe(OLD_UPDATED);

      const row = await t3OrderRow(order.orderNo);
      expect(row.step_index).toBe(expectedStep);
      expect(row.state_version).toBe(0);
      expect(row.updated_at).not.toBe(OLD_UPDATED);
    }
  });

  it("increments state_version when a key state transition is applied and stays stable at terminal", async () => {
    const cases = [
      {
        name: "success",
        columns: {
          status: "success",
          payment_confirmed: 1,
          finished_at: FIXED_FINISHED,
        },
        expectedStatus: "success",
        expectedVerification: null,
      },
      {
        name: "failed",
        columns: {
          status: "failed",
          failure_reason: "upstream_failed:unclassified:deadbeef",
          finished_at: FIXED_FINISHED,
        },
        expectedStatus: "failed",
        expectedVerification: null,
      },
      {
        name: "verification",
        columns: {
          status: "pending_verification",
          payment_confirmed: 1,
          verification_state: "needs_attention",
          verification_reason: "支付已成功，首次核验未确认目标订阅，请人工核实。",
        },
        expectedStatus: "pending_verification",
        expectedVerification: "needs_attention",
      },
    ] as const;

    for (const testCase of cases) {
      const order = await t3Create();
      await t3Transition(order.orderNo, {
        ...testCase.columns,
        created_at: FIXED_CREATED,
        updated_at: FIXED_UPDATED,
      });
      const before = await t3OrderRow(order.orderNo);
      expect(before.state_version).toBe(1);
      const stepBefore = Number(before.step_index);

      const first = await t3Query({ order_no: order.orderNo });
      expect(first.status).toBe(200);
      const data = (await jsonBody(first)).data as Record<string, unknown>;
      expect(data.status).toBe(testCase.expectedStatus);
      expect(data.subscription_verification_state).toBe(
        testCase.expectedVerification,
      );

      const afterFirst = await t3OrderRow(order.orderNo);
      expect(afterFirst.state_version).toBe(1);

      const second = await t3Query({ order_no: order.orderNo });
      expect(second.status).toBe(200);
      const afterSecond = await t3OrderRow(order.orderNo);
      expect(afterSecond.state_version).toBe(1);

      // Every normal query counts a step and refreshes updated_at, including
      // repeated terminal queries; state_version never moves without a key
      // transition (asserted above).
      expect(Number(afterSecond.step_index)).toBe(stepBefore + 2);
      expect(afterSecond.updated_at).not.toBe(FIXED_UPDATED);

      if (testCase.name === "verification") {
        // Verification polling is still active and has no finished timestamp.
        expect(afterSecond.finished_at).toBeNull();
      } else {
        // Terminal business state is stable: finished_at does not change on
        // repeated queries even though the query step counter advances.
        expect(afterSecond.finished_at).toBe(FIXED_FINISHED);
      }
    }
  });

  it("stamps finished_at and increments version once if a terminal row lacks it", async () => {
    const order = await t3Create();
    // Simulate a terminal status transition whose finished timestamp was
    // missing (the Task 4/5 writers normally set both atomically).
    await t3Transition(order.orderNo, {
      status: "success",
      payment_confirmed: 1,
      created_at: FIXED_CREATED,
      updated_at: FIXED_UPDATED,
    });
    const before = await t3OrderRow(order.orderNo);
    expect(before.finished_at).toBeNull();
    expect(before.state_version).toBe(1);

    const res = await t3Query({ order_no: order.orderNo });
    expect(res.status).toBe(200);
    const data = (await jsonBody(res)).data as {
      finished_at: string | null;
      updated_at: string;
    };
    expect(data.finished_at).toMatch(BEIJING_TIME_RE);
    expect(data.updated_at).toMatch(BEIJING_TIME_RE);

    const after = await t3OrderRow(order.orderNo);
    expect(formatBeijingTime(after.finished_at as string)).toBe(
      data.finished_at,
    );
    expect(after.state_version).toBe(2);

    // A second terminal query does not stamp again or bump version.
    await t3Query({ order_no: order.orderNo });
    const second = await t3OrderRow(order.orderNo);
    expect(second.finished_at).toBe(after.finished_at);
    expect(second.state_version).toBe(2);
  });

  it("returns stored verification values verbatim, including the scenario-only succeeded state", async () => {
    const order = await t3Create();
    await t3Transition(order.orderNo, {
      status: "pending_verification",
      verification_state: "succeeded",
      verification_reason: null,
    });

    const res = await t3Query({ order_no: order.orderNo });
    expect(res.status).toBe(200);
    const data = (await jsonBody(res)).data as {
      status: string;
      subscription_verification_state: string | null;
      subscription_verification_reason: string | null;
    };
    // The Worker does not map/filter verification states: `succeeded` is a
    // scenario-injected value and the local Go client treats it as
    // unrecognized. It must be returned exactly as stored.
    expect(data.status).toBe("pending_verification");
    expect(data.subscription_verification_state).toBe("succeeded");
    expect(data.subscription_verification_reason).toBeNull();
  });

  it("writes raw duplicate count, first order and duplicate-inclusive hash to request_logs", async () => {
    const a = await t3Create({
      email: "t3log@example.com",
    });
    const b = await t3Create();
    const failureSentinel =
      "failure-reason-secret-sentinel-9f3a2b";
    await t3Transition(a.orderNo, {
      status: "failed",
      failure_reason: failureSentinel,
      finished_at: FIXED_FINISHED,
    });

    const requestId = t2RequestId("batch-log");
    const res = await t3Query(
      { order_no: [a.orderNo, a.orderNo, b.orderNo] },
      requestId,
    );
    expect(res.status).toBe(200);

    const logs = await t3Logs(requestId);
    expect(logs).toHaveLength(1);
    const log = logs[0];
    expect(log.route_name).toBe("query");
    expect(log.http_status).toBe(200);
    expect(log.biz_code).toBe(0);
    expect(log.order_no).toBe(a.orderNo);
    expect(log.first_order_no).toBe(a.orderNo);
    expect(log.order_count).toBe(3);
    expect(log.order_nos_hash).toBe(
      await normalizeRequestHash([
        a.orderNo,
        a.orderNo,
        b.orderNo,
      ]),
    );
    expect(log.order_nos_hash).toMatch(/^[0-9a-f]{64}$/);
    // The hash includes duplicates: it differs from the deduplicated list.
    expect(log.order_nos_hash).not.toBe(
      await normalizeRequestHash([a.orderNo, b.orderNo]),
    );

    const serialized = JSON.stringify(log);
    expect(serialized).not.toContain(a.cdk);
    expect(serialized).not.toContain(a.email);
    expect(serialized).not.toContain(a.accessToken);
    expect(serialized).not.toContain(a.sessionToken);
    expect(serialized).not.toContain(failureSentinel);
  });

  it("logs single-miss and batch-empty summaries and validation categories without order values", async () => {
    const missing =
      "00000000-0000-4000-8000-000000000077";
    const missId = t2RequestId("single-miss-log");
    const missRes = await t3Query({ order_no: missing }, missId);
    expect(missRes.status).toBe(404);
    const missLogs = await t3Logs(missId);
    expect(missLogs).toHaveLength(1);
    expect(missLogs[0].http_status).toBe(404);
    expect(missLogs[0].biz_code).toBe(40403);
    expect(missLogs[0].error_category).toBe("order_not_found");
    expect(missLogs[0].order_count).toBe(1);
    expect(missLogs[0].first_order_no).toBe(missing);
    expect(missLogs[0].order_nos_hash).toBe(
      await normalizeRequestHash([missing]),
    );

    const batchId = t2RequestId("empty-batch-log");
    const batchRes = await t3Query(
      { order_no: [missing, "00000000-0000-4000-8000-000000000088"] },
      batchId,
    );
    expect(batchRes.status).toBe(200);
    const batchLogs = await t3Logs(batchId);
    expect(batchLogs[0].order_count).toBe(2);
    expect(batchLogs[0].first_order_no).toBe(missing);

    const invalidId = t2RequestId("invalid-query-log");
    const invalidRes = await t3Query({ order_no: [] }, invalidId);
    expect(invalidRes.status).toBe(422);
    const invalidLogs = await t3Logs(invalidId);
    expect(invalidLogs).toHaveLength(1);
    expect(invalidLogs[0].http_status).toBe(422);
    expect(invalidLogs[0].biz_code).toBe(42200);
    expect(invalidLogs[0].error_category).toBe("validation");
    expect(invalidLogs[0].order_count).toBeNull();
    expect(invalidLogs[0].first_order_no).toBeNull();
    expect(invalidLogs[0].order_nos_hash).toBeNull();
  });

  it("does not write request summaries from a malformed JSON body", async () => {
    const requestId = t2RequestId("malformed-query");
    const res = await SELF.fetch(
      new Request(
        `https://merchant-mock.test${QUERY_PATH}`,
        {
          method: "POST",
          headers: {
            "x-api-key": API_KEY,
            "content-type": "application/json",
            "x-request-id": requestId,
          },
          body: "{not json",
        },
      ),
    );
    expect(res.status).toBe(422);
    const logs = await t3Logs(requestId);
    expect(logs).toHaveLength(1);
    expect(logs[0].biz_code).toBe(42200);
    expect(logs[0].order_count).toBeNull();
    expect(logs[0].order_nos_hash).toBeNull();
  });
});

describe("query contract pure helpers (Task 3)", () => {
  it("validates scalar and array order_no shapes, trimming and preserving duplicates", () => {
    const scalar = validateQueryBody({ order_no: "  abc-123  " });
    expect(scalar.ok).toBe(true);
    if (scalar.ok) {
      expect(scalar.value.mode).toBe("single");
      expect(scalar.value.orderNos).toEqual(["abc-123"]);
    }

    const batch = validateQueryBody({
      order_no: ["a", "b", "a"],
    });
    expect(batch.ok).toBe(true);
    if (batch.ok) {
      expect(batch.value.mode).toBe("batch");
      expect(batch.value.orderNos).toEqual(["a", "b", "a"]);
    }

    for (const bad of [
      undefined,
      null,
      {},
      { order_no: "" },
      { order_no: "   " },
      { order_no: 1 },
      { order_no: true },
      { order_no: {} },
      { order_no: [] },
      { order_no: [""] },
      { order_no: [1] },
      { order_no: "x".repeat(101) },
      { order_no: ["x".repeat(101)] },
      { order_no: Array(101).fill("x") },
    ]) {
      expect(validateQueryBody(bad).ok, JSON.stringify(bad)).toBe(false);
    }

    expect(
      validateQueryBody({ order_no: "x".repeat(100) }).ok,
    ).toBe(true);
    expect(
      validateQueryBody({ order_no: Array(100).fill("x") }).ok,
    ).toBe(true);
  });

  it("formats UTC ISO timestamps as Beijing time YYYY-MM-DD HH:mm:ss", () => {
    expect(formatBeijingTime("2026-09-27T04:00:00.000Z")).toBe(
      "2026-09-27 12:00:00",
    );
    expect(formatBeijingTime("2026-09-27T04:01:30Z")).toBe(
      "2026-09-27 12:01:30",
    );
    expect(formatBeijingTime("2026-01-01T23:59:59.999Z")).toBe(
      "2026-01-02 07:59:59",
    );
    expect(formatBeijingTime(null)).toBeNull();
    expect(formatBeijingTime(undefined)).toBeNull();
    expect(formatBeijingTime("not-a-date")).toBeNull();
  });

  it("parses JSON text columns defensively and preserves structured values", () => {
    expect(parseJsonColumn('{"success":true}')).toEqual({
      success: true,
    });
    expect(parseJsonColumn(null)).toBeNull();
    expect(parseJsonColumn(undefined)).toBeNull();
    expect(parseJsonColumn("not-json")).toBeNull();
    expect(parseJsonColumn({ already: "an object" })).toEqual({
      already: "an object",
    });
  });

  it("bumps state_version only for key state changes, not step/updated_at advances", () => {
    const before = {
      status: "pending",
      verificationState: null as string | null,
      verificationReason: null as string | null,
      paymentConfirmed: 0,
      manualOverride: 0,
      finishedAt: null as string | null,
      stepIndex: 0,
      updatedAt: "2026-09-27T04:00:00.000Z",
    };

    // Pure query advancement.
    expect(
      nextStateVersion(0, before, {
        stepIndex: 1,
        updatedAt: "2026-09-27T04:00:01.000Z",
      }),
    ).toBe(0);

    // Pending -> success (terminal finalization).
    expect(
      nextStateVersion(0, before, {
        status: "success",
        paymentConfirmed: true,
        finishedAt: "2026-09-27T04:01:00.000Z",
      }),
    ).toBe(1);

    // Pending -> failed.
    expect(
      nextStateVersion(0, before, {
        status: "failed",
        finishedAt: "2026-09-27T04:01:00.000Z",
      }),
    ).toBe(1);

    // Pending -> pending_verification with verification fields.
    expect(
      nextStateVersion(0, before, {
        status: "pending_verification",
        verificationState: "needs_attention",
        verificationReason: "请人工核实",
      }),
    ).toBe(1);

    // Manual override / payment confirmation are key changes too.
    expect(
      nextStateVersion(0, before, { manualOverride: 1 }),
    ).toBe(1);
    expect(
      nextStateVersion(0, before, { paymentConfirmed: 1 }),
    ).toBe(1);

    // Same values (including a terminal row queried repeatedly) do not bump.
    expect(
      nextStateVersion(1, { ...before, status: "success" }, {
        stepIndex: 3,
        updatedAt: "2026-09-27T04:05:00.000Z",
      }),
    ).toBe(1);
    expect(
      nextStateVersion(2, before, { status: "pending" }),
    ).toBe(2);

    // Admin step writes are optimistic-lock mutations even when manual
    // override was already set; merchant query step advancement remains
    // read-only and does not pass this option.
    expect(
      nextStateVersion(1, { ...before, manualOverride: 1 }, {
        stepIndex: 2,
        updatedAt: "2026-09-27T04:06:00.000Z",
      }),
    ).toBe(1);
    expect(
      nextStateVersion(
        1,
        { ...before, manualOverride: 1 },
        {
          stepIndex: 2,
          updatedAt: "2026-09-27T04:06:00.000Z",
        },
        { stepChanged: true },
      ),
    ).toBe(2);
  });
});
