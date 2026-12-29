import { afterEach, describe, expect, it, vi } from "vitest";
import {
  SELF,
  createExecutionContext,
  env,
  runInDurableObject,
} from "cloudflare:test";
import worker, { isValidRequestId } from "../src/worker";
import type { Env } from "../src/worker";
import { hmacHex } from "../src/redact";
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

  it("routes the query endpoint through the DO", async () => {
    const res = await SELF.fetch(
      post(QUERY_PATH, {}, { "x-api-key": API_KEY }),
    );
    expect(res.status).toBe(200);
    const body = await jsonBody(res);
    expect(body.code).toBe(0);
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
    expect(res.status).toBe(200);
    const body = await jsonBody(res);
    expect(body.code).toBe(0);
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
  it("creates all v1 tables, columns, indexes and is idempotent", async () => {
    const id = env.MERCHANT_MOCK.idFromName("global");
    const stub = env.MERCHANT_MOCK.get(id);

    const first = await runInDurableObject(stub, (instance) =>
      instance.ensureSchema(),
    );
    const second = await runInDurableObject(stub, (instance) =>
      instance.ensureSchema(),
    );

    expect(first.schema_version).toBe(1);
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
      expect(res.status).toBe(200);
      const body = (await res.json()) as {
        code: number;
        data: { schema_version: number };
      };
      expect(body.code).toBe(0);
      expect(body.data).toMatchObject({ schema_version: 1 });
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
