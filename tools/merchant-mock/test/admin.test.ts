import {
  afterAll,
  beforeAll,
  beforeEach,
  describe,
  expect,
  it,
  vi,
} from "vitest";
import {
  createExecutionContext,
  env,
  runInDurableObject,
} from "cloudflare:test";
import {
  generateKeyPair,
  exportJWK,
  SignJWT,
  type JWK,
} from "jose";
import worker from "../src/worker";
import type { Env } from "../src/worker";
import {
  __setAdminVerificationKeyForTest,
  checkAdminWriteSecurity,
  isLocalAdminRequest,
} from "../src/admin-auth";
import {
  ADMIN_ACTIONS,
  ADMIN_RESET_PRECONDITION_CONFLICT,
  ADMIN_REJECTED_AUDIT_LIMIT,
  maskCdk,
} from "../src/admin-api";
import { HMAC_DOMAINS } from "../src/contract";
import { hmacHex } from "../src/redact";
import {
  buildVerificationActionBody,
  createOrderCursorStack,
  escapeHtml,
  isOptimisticLockConflict,
  previousOrderCursor,
  renderAdminConsole,
  advanceOrderCursorStack,
} from "../src/admin-html";
import { hasValidAccessExpClaim } from "../src/admin-auth";

const API_KEY = env.MOCK_API_KEY;
const DIRECT_PATH = "/api/v1/third-party/orders/direct";
const ADMIN_PREFIX = "/__admin";
const ADMIN_API = "/__admin/api";

const TEAM_DOMAIN = "team.example.com";
const ISSUER = `https://${TEAM_DOMAIN}`;
const POLICY_AUD = "mock-admin-audience";
const ADMIN_EMAIL = "admin@example.com";
const adminActorHash = (actor: string = ADMIN_EMAIL): Promise<string> =>
  hmacHex(env.HMAC_PEPPER, HMAC_DOMAINS.adminActor, actor);
const OTHER_EMAIL = "intruder@example.com";
const SERVICE_ID = "svc-token-abc-123";
const OTHER_SERVICE_ID = "svc-token-denied-999";

let privateKey: CryptoKey;
let publicJwk: JWK;
let keyId = "test-admin-key";
let counter = 0;

const originalEnvSnapshot = { ...env };

async function signAccessJwt(
  claims: Record<string, unknown> = {},
  options: {
    alg?: string;
    exp?: number;
    iss?: string;
    aud?: string | string[];
    nbf?: number;
    kid?: string;
  } = {},
): Promise<string> {
  const now = Math.floor(Date.now() / 1000);
  const jwt = new SignJWT({
    email: ADMIN_EMAIL,
    ...claims,
  })
    .setProtectedHeader({ alg: options.alg ?? "RS256", kid: options.kid ?? keyId })
    .setIssuedAt(now)
    .setIssuer(options.iss ?? ISSUER)
    .setAudience(options.aud ?? POLICY_AUD)
    .setExpirationTime(options.exp ?? now + 3600);
  if (options.nbf !== undefined) jwt.setNotBefore(options.nbf);
  return jwt.sign(privateKey);
}

function uniqueCdk(): string {
  counter += 1;
  const rand = Math.random().toString(36).slice(2, 8).toUpperCase();
  return `MOCK001-T5${counter.toString(36).toUpperCase()}${rand}`;
}

function fakeMerchantJwt(): string {
  const b64 = (value: unknown) =>
    btoa(JSON.stringify(value))
      .replace(/\+/g, "-")
      .replace(/\//g, "_")
      .replace(/=+$/, "");
  const header = b64({ alg: "HS256", typ: "JWT" });
  const payload = b64({
    iat: 1700000000,
    exp: 4000000000,
    user: { email: "buyer@example.com" },
  });
  return `${header}.${payload}.signature`;
}

interface CreatedOrder {
  orderNo: string;
  cdk: string;
}

async function createOrder(
  overrides: Record<string, unknown> = {},
): Promise<CreatedOrder> {
  const cdk = uniqueCdk();
  const body = {
    orderType: "card_key",
    cardKey: cdk,
    token: {
      user: { email: "buyer@example.com" },
      account: { id: "acct-t5-0001" },
      accessToken: fakeMerchantJwt(),
      sessionToken: "sess-t5-secret-value",
    },
    ...overrides,
  };
  const res = await worker.fetch(
    new Request(`https://merchant-mock.test${DIRECT_PATH}`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-api-key": API_KEY,
      },
      body: JSON.stringify(body),
    }),
    env as Env,
    createExecutionContext(),
  );
  expect(res.status).toBe(201);
  const json = (await res.json()) as { data: { order_no: string } };
  return { orderNo: json.data.order_no, cdk };
}

async function sql<T = Record<string, unknown>>(
  query: string,
  ...params: unknown[]
): Promise<T[]> {
  const stub = env.MERCHANT_MOCK.get(env.MERCHANT_MOCK.idFromName("global"));
  return runInDurableObject(stub, (instance) =>
    instance.execSql(query, ...params),
  ) as Promise<T[]>;
}

interface AdminCallOptions {
  method?: "GET" | "POST" | "PUT" | "PATCH" | "DELETE";
  body?: unknown;
  headers?: Record<string, string>;
  jwt?: string | null;
  cookie?: string | null;
  host?: string;
  origin?: string | null;
  secFetchSite?: string | null;
  contentType?: string;
  rawBody?: string;
}

async function adminCall(
  path: string,
  options: AdminCallOptions = {},
): Promise<Response> {
  const method = options.method ?? "GET";
  const host = options.host ?? "merchant-mock.test";
  const url = `https://${host}${path}`;
  const headers = new Headers(options.headers ?? {});

  if (method !== "GET") {
    if (options.contentType !== null) {
      headers.set(
        "content-type",
        options.contentType ?? "application/json",
      );
    }
    if (options.origin !== undefined && options.origin !== null) {
      headers.set("origin", options.origin);
    }
    if (
      options.secFetchSite !== undefined &&
      options.secFetchSite !== null
    ) {
      headers.set("sec-fetch-site", options.secFetchSite);
    }
  }

  if (options.jwt !== undefined && options.jwt !== null) {
    headers.set("cf-access-jwt-assertion", options.jwt);
  }
  if (options.cookie !== undefined && options.cookie !== null) {
    headers.set("cookie", options.cookie);
  }

  let body: BodyInit | undefined;
  if (options.rawBody !== undefined) {
    body = options.rawBody;
  } else if (options.body !== undefined) {
    body = JSON.stringify(options.body);
  }

  return worker.fetch(
    new Request(url, { method, headers, body }),
    env as Env,
    createExecutionContext(),
  );
}

async function adminJson<T = unknown>(
  path: string,
  options: AdminCallOptions = {},
): Promise<{ status: number; json: T; res: Response }> {
  const res = await adminCall(path, options);
  const json = (await res.json()) as T;
  return { status: res.status, json, res };
}

function adminError(json: unknown): { code: number; message: string } {
  return (json as { error: { code: number; message: string } }).error;
}

const PROD_API_KEY = "sk-prod-admin-0123456789abcdef";
const PROD_PEPPER = "pepper-prod-admin-fedcba9876543210";

async function setEnvironment(
  environment: "local" | "production",
): Promise<void> {
  const workerEnv = env as unknown as Env;
  workerEnv.ENVIRONMENT = environment;
  if (environment === "production") {
    // The Worker fails closed on the committed local placeholder secrets.
    workerEnv.MOCK_API_KEY = PROD_API_KEY;
    workerEnv.HMAC_PEPPER = PROD_PEPPER;
  } else {
    workerEnv.MOCK_API_KEY = originalEnvSnapshot.MOCK_API_KEY;
    workerEnv.HMAC_PEPPER = originalEnvSnapshot.HMAC_PEPPER;
  }
  const stub = env.MERCHANT_MOCK.get(env.MERCHANT_MOCK.idFromName("global"));
  await runInDurableObject(stub, (instance) => {
    (
      instance as unknown as { env: { ENVIRONMENT: string } }
    ).env.ENVIRONMENT = environment;
  });
}

async function adminActionRows(orderNo?: string): Promise<
  Array<{
    action: string;
    actor: string;
    request_id: string | null;
    order_no: string | null;
    before_json: string | null;
    after_json: string | null;
    result: string | null;
  }>
> {
  if (orderNo) {
    return sql(
      `SELECT action, actor, request_id, order_no, before_json, after_json, result
       FROM admin_actions WHERE order_no = ? ORDER BY id`,
      orderNo,
    );
  }
  return sql(
    `SELECT action, actor, request_id, order_no, before_json, after_json, result
     FROM admin_actions ORDER BY id`,
  );
}

async function forceReset(): Promise<void> {
  const res = await adminCall(`${ADMIN_API}/reset`, {
    method: "POST",
    body: {
      confirm: true,
      force: true,
      backup_id: `backup-t5-${Date.now()}`,
    },
    jwt: await signAccessJwt(),
  });
  expect(res.status).toBe(200);
}

beforeAll(async () => {
  const pair = await generateKeyPair("RS256", { modulusLength: 2048 });
  privateKey = pair.privateKey;
  publicJwk = await exportJWK(pair.publicKey);
  publicJwk.kid = keyId;
  publicJwk.use = "sig";
  publicJwk.alg = "RS256";
  __setAdminVerificationKeyForTest(publicJwk);
});

beforeEach(async () => {
  Object.assign(env, originalEnvSnapshot, {
    ENVIRONMENT: "local",
    TEAM_DOMAIN: TEAM_DOMAIN,
    POLICY_AUD: POLICY_AUD,
    ADMIN_EMAILS: ADMIN_EMAIL,
    ADMIN_SERVICE_TOKEN_IDS: SERVICE_ID,
  });
  await setEnvironment("local");
});

afterAll(async () => {
  __setAdminVerificationKeyForTest(null);
  Object.assign(env, originalEnvSnapshot);
  await setEnvironment("local");
  try {
    await forceReset();
  } catch {
    // Best-effort cleanup; the reset tests already cover this path.
  }
});

describe("admin authentication", () => {
  it("rejects missing JWT on a non-localhost host with 401", async () => {
    const res = await adminCall(`${ADMIN_API}/config`);
    expect(res.status).toBe(401);
    const json = await res.json();
    expect(adminError(json).code).toBe(40101);
    expect(res.headers.get("cache-control")).toContain("no-store");
  });

  it("rejects a forged signature with 401", async () => {
    const jwt = await signAccessJwt();
    const parts = jwt.split(".");
    const forged = `${parts[0]}.${parts[1]}.bad-signature`;
    const { status } = await adminJson(`${ADMIN_API}/config`, {
      jwt: forged,
    });
    expect(status).toBe(401);
  });

  it("rejects wrong issuer and audience with 401", async () => {
    const wrongIss = await signAccessJwt({}, { iss: "https://evil.example" });
    const wrongAud = await signAccessJwt({}, { aud: "wrong-aud" });

    expect(
      (await adminJson(`${ADMIN_API}/config`, { jwt: wrongIss })).status,
    ).toBe(401);
    expect(
      (await adminJson(`${ADMIN_API}/config`, { jwt: wrongAud })).status,
    ).toBe(401);
  });

  it("rejects expired and not-yet-valid tokens with 401", async () => {
    const expired = await signAccessJwt({}, { exp: Math.floor(Date.now() / 1000) - 10 });
    const future = await signAccessJwt({}, {
      nbf: Math.floor(Date.now() / 1000) + 300,
      exp: Math.floor(Date.now() / 1000) + 3600,
    });
    expect(
      (await adminJson(`${ADMIN_API}/config`, { jwt: expired })).status,
    ).toBe(401);
    expect(
      (await adminJson(`${ADMIN_API}/config`, { jwt: future })).status,
    ).toBe(401);
  });

  it("accepts a valid browser JWT only for an allowlisted email", async () => {
    const allowed = await signAccessJwt({ email: ADMIN_EMAIL.toUpperCase() });
    const denied = await signAccessJwt({ email: OTHER_EMAIL });

    const ok = await adminJson<{ environment: string }>(
      `${ADMIN_API}/config`,
      { jwt: allowed },
    );
    expect(ok.status).toBe(200);
    expect(ok.json.environment).toBe("local");

    const forbidden = await adminJson(`${ADMIN_API}/config`, {
      jwt: denied,
    });
    expect(forbidden.status).toBe(403);
    expect(adminError(forbidden.json).code).toBe(40301);
  });

  it("falls back to the CF_Authorization cookie", async () => {
    const jwt = await signAccessJwt();
    const res = await adminCall(`${ADMIN_API}/config`, {
      cookie: `other=1; CF_Authorization=${jwt}; session=x`,
    });
    expect(res.status).toBe(200);
  });

  it("authenticates service tokens by common_name and denies others", async () => {
    const allowed = await signAccessJwt(
      { common_name: SERVICE_ID, email: undefined },
      { iss: ISSUER },
    );
    const denied = await signAccessJwt({
      common_name: OTHER_SERVICE_ID,
    });

    expect(
      (await adminJson(`${ADMIN_API}/config`, { jwt: allowed })).status,
    ).toBe(200);
    const forbidden = await adminJson(`${ADMIN_API}/config`, {
      jwt: denied,
    });
    expect(forbidden.status).toBe(403);
  });

  it("denies a browser token that lacks email and a service common_name", async () => {
    const jwt = await signAccessJwt({ email: undefined });
    const res = await adminJson(`${ADMIN_API}/config`, { jwt });
    expect(res.status).toBe(403);
  });

  it("allows local bypass only for local environment and loopback host", async () => {
    const localReq = new Request(
      `http://127.0.0.1:8787${ADMIN_API}/config`,
    );
    expect(isLocalAdminRequest(localReq, env as Env)).toBe(true);
    const res = await worker.fetch(
      localReq,
      env as Env,
      createExecutionContext(),
    );
    expect(res.status).toBe(200);

    const localhost = new Request(`http://localhost:8787${ADMIN_API}/config`);
    expect(
      (
        await worker.fetch(
          localhost,
          env as Env,
          createExecutionContext(),
        )
      ).status,
    ).toBe(200);

    await setEnvironment("production");
    const prodLoopback = new Request(
      `http://127.0.0.1:8787${ADMIN_API}/config`,
    );
    const prodRes = await worker.fetch(
      prodLoopback,
      env as Env,
      createExecutionContext(),
    );
    expect(prodRes.status).toBe(401);
    await setEnvironment("local");

    // A non-loopback local host still requires a token.
    const remoteHost = await adminJson(`${ADMIN_API}/config`);
    expect(remoteHost.status).toBe(401);
  });
});

describe("admin write guardrails", () => {
  it("rejects non-JSON write bodies with 400", async () => {
    const jwt = await signAccessJwt();
    const res = await adminCall(`${ADMIN_API}/reset`, {
      method: "POST",
      jwt,
      rawBody: "confirm=true",
      contentType: "application/x-www-form-urlencoded",
    });
    expect(res.status).toBe(400);
    expect(adminError(await res.json()).code).toBe(40001);
  });

  it("rejects cross-origin browser writes with 403 but allows service tokens", async () => {
    const browserJwt = await signAccessJwt();
    const cross = await adminCall(`${ADMIN_API}/orders/anything/advance`, {
      method: "POST",
      jwt: browserJwt,
      origin: "https://evil.example",
      secFetchSite: "cross-site",
      body: {},
    });
    expect(cross.status).toBe(403);

    const serviceJwt = await signAccessJwt({ common_name: SERVICE_ID });
    const allowed = await adminCall(`${ADMIN_API}/orders/does-not-exist/advance`, {
      method: "POST",
      jwt: serviceJwt,
      origin: "https://evil.example",
      secFetchSite: "cross-site",
      body: {},
    });
    // Service token is CSRF-exempt; it reaches the DO and gets 404.
    expect(allowed.status).toBe(404);

    const requestId = allowed.headers.get("x-request-id");
    const serviceAudit = await sql<{
      actor: string;
      after_json: string | null;
    }>(
      `SELECT actor, after_json FROM admin_actions WHERE request_id = ?`,
      requestId,
    );
    expect(serviceAudit).toHaveLength(1);
    expect(serviceAudit[0]!.actor).toBe(SERVICE_ID);
    expect(JSON.parse(serviceAudit[0]!.after_json!)).toEqual({
      code: 40404,
      validation_key: "order_no",
    });
    expect(serviceAudit[0]!.after_json).not.toContain(SERVICE_ID);
  });

  it("rejects a cross-site Sec-Fetch-Site request even with a same-looking Origin", async () => {
    const jwt = await signAccessJwt();
    const res = await adminCall(`${ADMIN_API}/config/default-scenario`, {
      method: "POST",
      jwt,
      origin: `https://merchant-mock.test`,
      secFetchSite: "cross-site",
      body: { scenario: "manual" },
    });
    expect(res.status).toBe(403);
  });
});

describe("configuration API", () => {
  it("returns environment, default, queue and allowed scenarios", async () => {
    const jwt = await signAccessJwt();
    const { status, json } = await adminJson<{
      environment: string;
      default_scenario: string;
      next_scenario: unknown[];
      allowed_scenarios: string[];
    }>(`${ADMIN_API}/config`, { jwt });

    expect(status).toBe(200);
    expect(json.environment).toBe("local");
    expect(json.default_scenario).toBe("manual");
    expect(Array.isArray(json.next_scenario)).toBe(true);
    expect(json.allowed_scenarios).toContain("success");
    expect(json.allowed_scenarios).toContain("create_rate_limited");
  });

  it("updates the default scenario and audits with redaction", async () => {
    const jwt = await signAccessJwt();
    const before = await adminActionRows();
    const res = await adminJson(`${ADMIN_API}/config/default-scenario`, {
      method: "POST",
      jwt,
      body: { scenario: "pending_then_success" },
    });
    expect(res.status).toBe(200);

    const config = (
      await sql<{ default_scenario: string }>(
        `SELECT default_scenario FROM mock_config WHERE id = 1`,
      )
    )[0]!;
    expect(config.default_scenario).toBe("pending_then_success");

    const rows = await adminActionRows();
    const update = rows.find((r) => r.action === ADMIN_ACTIONS.CONFIG_DEFAULT);
    expect(update).toBeDefined();
    expect(update!.actor).toBe(ADMIN_EMAIL);
    expect(JSON.parse(update!.before_json!)).toEqual({
      default_scenario: "manual",
    });
    expect(JSON.parse(update!.after_json!)).toEqual({
      default_scenario: "pending_then_success",
    });
    expect(rows.length).toBeGreaterThan(before.length);
  });

  it("enqueues a one-shot next scenario and validates parameters", async () => {
    const jwt = await signAccessJwt();
    const ok = await adminJson(`${ADMIN_API}/config/next-scenario`, {
      method: "POST",
      jwt,
      body: {
        scenario: "pending_then_success",
        params: { pendingQueries: 2 },
      },
    });
    expect(ok.status).toBe(200);
    const queue = (
      await sql<{ next_scenario_queue: string }>(
        `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
      )
    )[0]!;
    expect(JSON.parse(queue.next_scenario_queue)).toEqual([
      { scenario: "pending_then_success", params: { pendingQueries: 2 } },
    ]);

    const bad = await adminJson(`${ADMIN_API}/config/next-scenario`, {
      method: "POST",
      jwt,
      body: { scenario: "not-a-scenario" },
    });
    expect(bad.status).toBe(400);

    const invalidParam = await adminJson(
      `${ADMIN_API}/config/next-scenario`,
      {
        method: "POST",
        jwt,
        body: { scenario: "success", params: { unknown: 1 } },
      },
    );
    expect(invalidParam.status).toBe(400);

    const audit = await adminActionRows();
    expect(
      audit.some((r) => r.action === ADMIN_ACTIONS.CONFIG_QUEUE),
    ).toBe(true);
  });

  it("blocks a dangerous scenario in production", async () => {
    await setEnvironment("production");
    const jwt = await signAccessJwt();
    const res = await adminJson(`${ADMIN_API}/config/default-scenario`, {
      method: "POST",
      jwt,
      body: { scenario: "create_server_error" },
    });
    expect(res.status).toBe(403);
    expect(adminError(res.json).code).toBe(40302);
    await setEnvironment("local");
  });
});

describe("order list and detail", () => {
  it("paginates with a cursor and masks emails and CDKs", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();
    await createOrder();
    await createOrder();

    const first = await adminJson<{
      orders: Array<Record<string, unknown>>;
      next_cursor: string | null;
      has_more: boolean;
      limit: number;
    }>(`${ADMIN_API}/orders?limit=1`, { jwt });
    expect(first.status).toBe(200);
    expect(first.json.orders).toHaveLength(1);
    expect(first.json.limit).toBe(1);
    expect(first.json.next_cursor).not.toBeNull();

    const second = await adminJson<{
      orders: Array<Record<string, unknown>>;
    }>(
      `${ADMIN_API}/orders?limit=1&cursor=${encodeURIComponent(
        first.json.next_cursor!,
      )}`,
      { jwt },
    );
    expect(second.status).toBe(200);
    expect(second.json.orders).toHaveLength(1);
    expect(second.json.orders[0]!.order_no).not.toBe(
      first.json.orders[0]!.order_no,
    );

    const item = first.json.orders[0]!;
    expect(item.order_no).toBeDefined();
    expect(item.email).toBeUndefined();
    expect(item.card_key).toBeUndefined();
    expect(item.email_masked).toMatch(/^b\*\*\*@/);
    expect(item.card_key_masked).toContain("****");

    const detail = await adminJson<{
      order: Record<string, unknown>;
      logs: unknown[];
      cdk_claims: unknown[];
    }>(`${ADMIN_API}/orders/${orderNo}`, { jwt });
    expect(detail.status).toBe(200);
    expect(detail.json.order.order_no).toBe(orderNo);
    expect(detail.json.order.email).toBeUndefined();
    expect(Array.isArray(detail.json.logs)).toBe(true);
    expect(detail.json.cdk_claims.length).toBeGreaterThan(0);

    const badCursor = await adminJson(`${ADMIN_API}/orders?cursor=%%%`, {
      jwt,
    });
    expect(badCursor.status).toBe(400);

    const badLimit = await adminJson(`${ADMIN_API}/orders?limit=999`, {
      jwt,
    });
    expect(badLimit.status).toBe(400);

    const missing = await adminJson(
      `${ADMIN_API}/orders/00000000-0000-4000-8000-ffffffffffff`,
      { jwt },
    );
    expect(missing.status).toBe(404);
  });

  it("rejects an invalid order number on mutation paths", async () => {
    const jwt = await signAccessJwt();
    for (const path of [
      `${ADMIN_API}/orders/not-a-uuid/advance`,
      `${ADMIN_API}/orders/not-a-uuid/state`,
      `${ADMIN_API}/orders/not-a-uuid/unlock`,
    ]) {
      const res = await adminCall(path, {
        method: "POST",
        jwt,
        body: {},
      });
      expect(res.status).toBe(404);
    }
  });
});

describe("order state machine", () => {
  it("advances: sets manual_override and bumps state_version with optimistic lock", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();

    const before = (
      await sql<{ state_version: number; manual_override: number }>(
        `SELECT state_version, manual_override FROM orders WHERE order_no=?`,
        orderNo,
      )
    )[0]!;
    expect(before.state_version).toBe(0);
    expect(before.manual_override).toBe(0);

    const conflict = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/advance`,
      {
        method: "POST",
        jwt,
        body: { expected_version: 99 },
      },
    );
    expect(conflict.status).toBe(409);
    expect(adminError(conflict.json).code).toBe(40901);

    const ifMatchConflict = await adminCall(
      `${ADMIN_API}/orders/${orderNo}/advance`,
      {
        method: "POST",
        jwt,
        headers: { "if-match": `"99"` },
        body: {},
      },
    );
    expect(ifMatchConflict.status).toBe(409);

    const ok = await adminJson<{ order: {
      state_version: number;
      manual_override: boolean;
      step_index: number;
    } }>(`${ADMIN_API}/orders/${orderNo}/advance`, {
      method: "POST",
      jwt,
      headers: { "if-match": `"0"` },
      body: {},
    });
    expect(ok.status).toBe(200);
    expect(ok.json.order.manual_override).toBe(true);
    expect(ok.json.order.state_version).toBe(1);
    expect(ok.json.order.step_index).toBe(1);

    const second = await adminJson<{ order: {
      state_version: number;
      step_index: number;
    } }>(`${ADMIN_API}/orders/${orderNo}/advance`, {
      method: "POST",
      jwt,
      body: { expected_version: 1 },
    });
    expect(second.status).toBe(200);
    expect(second.json.order.state_version).toBe(2);
    expect(second.json.order.step_index).toBe(2);

    const rows = await adminActionRows(orderNo);
    const advance = rows.find(
      (r) =>
        r.action === ADMIN_ACTIONS.ORDER_ADVANCE &&
        r.result !== "rejected",
    );
    expect(advance).toBeDefined();
    const beforeJson = JSON.parse(advance!.before_json!);
    const afterJson = JSON.parse(advance!.after_json!);
    expect(beforeJson.manual_override).toBe(0);
    expect(afterJson.manual_override).toBe(1);
    expect(beforeJson.email).toBeUndefined();
    expect(afterJson.card_key).toBeUndefined();
    expect(afterJson.email_masked).toBeDefined();
  });

  it("sets success/failed/verification and records redacted audit", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();

    const success = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        body: { action: "set_success", expected_version: 0 },
      },
    );
    expect(success.status).toBe(200);
    const row = (
      await sql<{
        status: string;
        payment_confirmed: number;
        state_version: number;
        manual_override: number;
        verification_state: string | null;
      }>(`SELECT * FROM orders WHERE order_no=?`, orderNo)
    )[0]!;
    expect(row.status).toBe("success");
    expect(row.payment_confirmed).toBe(1);
    expect(row.state_version).toBe(1);
    expect(row.manual_override).toBe(1);
    expect(row.verification_state).toBe("succeeded");

    // An explicit admin state write is the supported forced-reopen path:
    // the automatic query engine never does this. It is recorded as forced.
    const reopen = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        body: { action: "set_verification", expected_version: 1 },
      },
    );
    expect(reopen.status).toBe(200);
    expect(
      (await sql<{ status: string; finished_at: string | null }>(
        `SELECT status, finished_at FROM orders WHERE order_no=?`,
        orderNo,
      ))[0]!,
    ).toMatchObject({
      status: "pending_verification",
      finished_at: null,
    });

    const failed = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        body: { action: "set_failed" },
      },
    );
    expect(failed.status).toBe(200);
    expect(
      (await sql<{ status: string; failure_reason: string | null }>(
        `SELECT status, failure_reason FROM orders WHERE order_no=?`,
        orderNo,
      ))[0]!.status,
    ).toBe("failed");

    const rejectedRequestId = "audit-rejected-action-0001";
    const invalidAction = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        headers: { "x-request-id": rejectedRequestId },
        body: { action: "explode" },
      },
    );
    expect(invalidAction.status).toBe(400);
    expect(adminError(invalidAction.json).code).toBe(40001);

    const audits = await adminActionRows(orderNo);
    expect(
      audits.filter((r) => r.action === ADMIN_ACTIONS.ORDER_STATE).length,
    ).toBeGreaterThanOrEqual(3);
    expect(audits.some((r) => r.result === "forced")).toBe(true);
    const rejectedAudit = audits.find(
      (r) => r.request_id === rejectedRequestId,
    );
    expect(rejectedAudit).toBeDefined();
    expect(rejectedAudit?.action).toBe(ADMIN_ACTIONS.ORDER_STATE);
    expect(rejectedAudit?.actor).toBe(ADMIN_EMAIL);
    expect(rejectedAudit?.order_no).toBe(orderNo);
    expect(rejectedAudit?.result).toBe("rejected");
    expect(rejectedAudit?.before_json).toBeNull();
    expect(JSON.parse(rejectedAudit!.after_json!)).toEqual({
      code: 40001,
      validation_key: "action",
    });
    for (const audit of audits) {
      if (audit.before_json) {
        expect(audit.before_json).not.toContain(ADMIN_EMAIL);
        expect(audit.before_json).not.toContain("buyer@example.com");
      }
      if (audit.after_json) {
        expect(audit.after_json).not.toContain(ADMIN_EMAIL);
        expect(audit.after_json).not.toContain("sess-t5-secret");
      }
    }
  });

  it("clears state fields that do not apply after explicit transitions", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();

    const unpaidVerification = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        body: {
          action: "set_verification",
          payment_confirmed: false,
        },
      },
    );
    expect(unpaidVerification.status).toBe(200);
    type StateRow = {
      status: string;
      payment_confirmed?: number;
      verification_state?: string | null;
      verification_reason?: string | null;
      failure_reason?: string | null;
    };
    let row: StateRow = (
      await sql<StateRow>(`SELECT * FROM orders WHERE order_no=?`, orderNo)
    )[0]!;
    expect(row).toMatchObject({
      status: "pending_verification",
      payment_confirmed: 0,
      verification_state: "needs_attention",
      failure_reason: null,
    });

    const failed = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      { method: "POST", jwt, body: { action: "set_failed" } },
    );
    expect(failed.status).toBe(200);
    row = (
      await sql<StateRow>(`SELECT * FROM orders WHERE order_no=?`, orderNo)
    )[0]!;
    expect(row.status).toBe("failed");
    expect(row.verification_state).toBeNull();
    expect(row.verification_reason).toBeNull();
    expect(row.failure_reason).toBeTruthy();

    const reopened = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      { method: "POST", jwt, body: { action: "set_verification" } },
    );
    expect(reopened.status).toBe(200);
    row = (
      await sql<StateRow>(`SELECT * FROM orders WHERE order_no=?`, orderNo)
    )[0]!;
    expect(row).toMatchObject({
      status: "pending_verification",
      payment_confirmed: 0,
      verification_state: "needs_attention",
      failure_reason: null,
    });

    const succeeded = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      { method: "POST", jwt, body: { action: "set_success" } },
    );
    expect(succeeded.status).toBe(200);
    row = (
      await sql<StateRow>(`SELECT * FROM orders WHERE order_no=?`, orderNo)
    )[0]!;
    expect(row.status).toBe("success");
    expect(row.verification_state).toBe("succeeded");
    expect(row.failure_reason).toBeNull();
  });

  it.each<[string, unknown, number | null, boolean]>([
    ["numeric zero", 0, 0, false],
    ["numeric one", 1, 1, false],
    ["boolean false", false, 0, false],
    ["boolean true", true, 1, false],
    ["string false", "false", null, true],
    ["explicit null", null, null, true],
    ["omitted preserves initial unpaid value", undefined, 0, false],
  ])(
    "normalizes payment_confirmed for %s without treating zero as truthy",
    async (_label, value, expectedPayment, shouldReject) => {
      const jwt = await signAccessJwt();
      const { orderNo } = await createOrder();

      const res = await adminJson(
        `${ADMIN_API}/orders/${orderNo}/state`,
        {
          method: "POST",
          jwt,
          body: { action: "set_verification", payment_confirmed: value },
        },
      );

      if (shouldReject) {
        expect(res.status).toBe(400);
        expect(adminError(res.json).code).toBe(40001);
        return;
      }

      expect(res.status).toBe(200);
      const row = (
        await sql<{ payment_confirmed: number }>(
          `SELECT payment_confirmed FROM orders WHERE order_no=?`,
          orderNo,
        )
      )[0]!;
      expect(row.payment_confirmed).toBe(expectedPayment);
    },
  );

  it("preserves a previously confirmed payment when verification is omitted", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();

    await adminCall(`${ADMIN_API}/orders/${orderNo}/state`, {
      method: "POST",
      jwt,
      body: { action: "set_success" },
    });
    const reopen = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        body: { action: "set_verification" },
      },
    );
    expect(reopen.status).toBe(200);

    const row = (
      await sql<{
        payment_confirmed: number;
        verification_reason: string;
      }>(
        `SELECT payment_confirmed, verification_reason
         FROM orders WHERE order_no=?`,
        orderNo,
      )
    )[0]!;
    expect(row.payment_confirmed).toBe(1);
    expect(row.verification_reason).toContain("支付已成功");
  });

  it("unlocks with resume and reset_to_step, validating the step range", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();

    // Advance twice to create a non-zero step and manual lock.
    await adminCall(`${ADMIN_API}/orders/${orderNo}/advance`, {
      method: "POST",
      jwt,
      body: {},
    });
    await adminCall(`${ADMIN_API}/orders/${orderNo}/advance`, {
      method: "POST",
      jwt,
      body: {},
    });

    const badMode = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/unlock`,
      { method: "POST", jwt, body: { mode: "frozen" } },
    );
    expect(badMode.status).toBe(400);

    const badStep = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/unlock`,
      {
        method: "POST",
        jwt,
        body: { mode: "reset_to_step", step: -1 },
      },
    );
    expect(badStep.status).toBe(400);

    const tooLarge = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/unlock`,
      {
        method: "POST",
        jwt,
        body: { mode: "reset_to_step", step: 100_001 },
      },
    );
    expect(tooLarge.status).toBe(400);

    const reset = await adminJson<{ order: {
      step_index: number;
      manual_override: boolean;
    } }>(`${ADMIN_API}/orders/${orderNo}/unlock`, {
      method: "POST",
      jwt,
      body: { mode: "reset_to_step", step: 0 },
    });
    expect(reset.status).toBe(200);
    expect(reset.json.order.step_index).toBe(0);
    expect(reset.json.order.manual_override).toBe(false);

    // Resume from the current script position also clears the lock.
    const resume = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/unlock`,
      { method: "POST", jwt, body: { mode: "resume" } },
    );
    expect(resume.status).toBe(200);

    const audits = await adminActionRows(orderNo);
    const unlocks = audits.filter(
      (r) =>
        r.action === ADMIN_ACTIONS.ORDER_UNLOCK &&
        r.result !== "rejected",
    );
    expect(unlocks.length).toBe(2);
  });

  it("does not auto-revert a terminal order on unlock; explicit state reopens it", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();
    await adminCall(`${ADMIN_API}/orders/${orderNo}/state`, {
      method: "POST",
      jwt,
      body: { action: "set_success" },
    });

    // Resetting the step clears the manual lock but must not move a terminal
    // status backwards or erase its finished time.
    const reset = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/unlock`,
      {
        method: "POST",
        jwt,
        body: { mode: "reset_to_step", step: 0 },
      },
    );
    expect(reset.status).toBe(200);
    const terminalRow = (
      await sql<{ status: string; finished_at: string | null }>(
        `SELECT status, finished_at FROM orders WHERE order_no=?`,
        orderNo,
      )
    )[0]!;
    expect(terminalRow.status).toBe("success");
    expect(terminalRow.finished_at).not.toBeNull();

    // A human explicit state write is the forced-reopen path and is audited.
    const reopen = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        body: { action: "set_verification" },
      },
    );
    expect(reopen.status).toBe(200);
    const reopenedRow = (
      await sql<{ status: string; finished_at: string | null }>(
        `SELECT status, finished_at FROM orders WHERE order_no=?`,
        orderNo,
      )
    )[0]!;
    expect(reopenedRow.status).toBe("pending_verification");
    expect(reopenedRow.finished_at).toBeNull();

    const audits = await adminActionRows(orderNo);
    expect(
      audits.some(
        (r) =>
          r.action === ADMIN_ACTIONS.ORDER_STATE &&
          r.result === "forced",
      ),
    ).toBe(true);
  });
});

describe("CDK release", () => {
  it("releases the active claim, masks the CDK in audit, and is idempotent-ish", async () => {
    const jwt = await signAccessJwt();
    const { cdk } = await createOrder();

    const res = await adminJson<{
      ok: boolean;
      card_key_masked: string;
      released: boolean;
    }>(`${ADMIN_API}/cdk-claims/${encodeURIComponent(cdk)}/release`, {
      method: "POST",
      jwt,
      body: {},
    });
    expect(res.status).toBe(200);
    expect(res.json.released).toBe(true);
    expect(res.json.card_key_masked).not.toContain(cdk);
    expect(res.json.card_key_masked).toContain("****");

    const claim = (
      await sql<{ released_at: string | null }>(
        `SELECT released_at FROM cdk_claims WHERE card_key=?`,
        cdk,
      )
    )[0]!;
    expect(claim.released_at).not.toBeNull();

    const audits = await adminActionRows();
    const release = audits.find(
      (r) => r.action === ADMIN_ACTIONS.CDK_RELEASE,
    );
    expect(release).toBeDefined();
    expect(release!.after_json).not.toContain(cdk);
    expect(release!.before_json).not.toContain(cdk);

    const again = await adminJson(
      `${ADMIN_API}/cdk-claims/${encodeURIComponent(cdk)}/release`,
      { method: "POST", jwt, body: {} },
    );
    expect(again.status).toBe(404);
  });

  it("rejects a stale release version without releasing the claim", async () => {
    const jwt = await signAccessJwt();
    const { cdk, orderNo } = await createOrder();

    const stale = await adminJson(
      `${ADMIN_API}/cdk-claims/${encodeURIComponent(cdk)}/release`,
      {
        method: "POST",
        jwt,
        body: { expected_version: 99 },
      },
    );
    expect(stale.status).toBe(409);
    expect(adminError(stale.json).code).toBe(40901);

    const claim = (
      await sql<{ released_at: string | null }>(
        `SELECT released_at FROM cdk_claims WHERE card_key=?`,
        cdk,
      )
    )[0]!;
    expect(claim.released_at).toBeNull();

    const current = await adminJson<{ released: boolean }>(
      `${ADMIN_API}/cdk-claims/${encodeURIComponent(cdk)}/release`,
      {
        method: "POST",
        jwt,
        body: { expected_version: 0 },
      },
    );
    expect(current.status).toBe(200);
    expect(current.json.released).toBe(true);

    const audits = await adminActionRows(orderNo);
    expect(
      audits.some(
        (row) =>
          row.action === ADMIN_ACTIONS.CDK_RELEASE &&
          row.result === "rejected" &&
          row.request_id !== null,
      ),
    ).toBe(true);
  });

  it("validates the CDK path shape", async () => {
    const jwt = await signAccessJwt();
    const res = await adminJson(
      `${ADMIN_API}/cdk-claims/${encodeURIComponent("bad cdk/value")}/release`,
      { method: "POST", jwt, body: {} },
    );
    expect(res.status).toBe(400);
  });
});

describe("logs and export", () => {
  it("lists whitelisted request logs with pagination", async () => {
    const jwt = await signAccessJwt();
    await createOrder();
    const res = await adminJson<{ logs: unknown[]; next_cursor: string | null }>(
      `${ADMIN_API}/logs?limit=5`,
      { jwt },
    );
    expect(res.status).toBe(200);
    expect(Array.isArray(res.json.logs)).toBe(true);
    for (const entry of res.json.logs as Array<Record<string, unknown>>) {
      expect(entry).not.toHaveProperty("request_headers");
      expect(entry).not.toHaveProperty("request_body");
    }

    const numericCursor = btoa("1");
    const paged = await adminJson<{ logs: unknown[] }>(
      `${ADMIN_API}/logs?limit=5&cursor=${numericCursor}`,
      { jwt },
    );
    expect(paged.status).toBe(200);
    expect(Array.isArray(paged.json.logs)).toBe(true);
  });

  it("exports masked data by default and audits an explicitly confirmed reveal", async () => {
    const jwt = await signAccessJwt();
    const { cdk, orderNo } = await createOrder();

    const masked = await adminJson<{
      reveal: boolean;
      orders: Array<Record<string, unknown>>;
      cdk_claims: Array<Record<string, unknown>>;
    }>(`${ADMIN_API}/export`, { jwt });
    expect(masked.status).toBe(200);
    expect(masked.json.reveal).toBe(false);
    const order = masked.json.orders.find((o) => o.order_no === orderNo)!;
    expect(order.email).toBeUndefined();
    expect(order.card_key).toBeUndefined();
    expect(order.email_masked).toContain("***");
    const claim = masked.json.cdk_claims.find(
      (c) => c.order_no === orderNo,
    )!;
    expect(claim.card_key).toContain("****");
    expect(JSON.stringify(masked.json)).not.toContain(cdk);
    expect(JSON.stringify(masked.json)).not.toContain("buyer@example.com");

    const unconfirmed = await adminJson(`${ADMIN_API}/export?reveal=true`, {
      jwt,
    });
    expect(unconfirmed.status).toBe(400);

    const revealed = await adminJson<{
      reveal: boolean;
      orders: Array<{ email?: string; card_key?: string }>;
      cdk_claims: Array<{ card_key?: string }>;
    }>(`${ADMIN_API}/export?reveal=true&confirm=true`, { jwt });
    expect(revealed.status).toBe(200);
    expect(revealed.json.reveal).toBe(true);
    const rawOrder = revealed.json.orders.find(
      (o) => (o as { order_no?: string }).order_no === orderNo,
    )!;
    expect(rawOrder.email).toBe("buyer@example.com");
    expect(rawOrder.card_key).toBe(cdk);

    const audits = await adminActionRows();
    const revealAudit = audits.find(
      (r) => r.action === ADMIN_ACTIONS.EXPORT_REVEAL,
    );
    expect(revealAudit).toBeDefined();
    expect(revealAudit!.after_json).not.toContain(cdk);
    expect(revealAudit!.after_json).not.toContain("buyer@example.com");
  });
});

describe("reset", () => {
  it("requires confirm and refuses while orders/active claims remain", async () => {
    const jwt = await signAccessJwt();

    const noConfirm = await adminJson(`${ADMIN_API}/reset`, {
      method: "POST",
      jwt,
      body: { confirm: false },
    });
    expect(noConfirm.status).toBe(400);

    await createOrder();
    const blocked = await adminJson(`${ADMIN_API}/reset`, {
      method: "POST",
      jwt,
      body: { confirm: true },
    });
    expect(blocked.status).toBe(409);
    expect(adminError(blocked.json).code).toBe(
      ADMIN_RESET_PRECONDITION_CONFLICT,
    );
    const counts = blocked.json as unknown as {
      error: { details?: { non_terminal_orders: number } };
    };
    // Error envelope stays {error:{code,message}}; counts are not echoed in a
    // separate details object by design.
    expect(counts.error.details).toBeUndefined();
  });

  it("requires force plus backup_id and then wipes data keeping one audit row", async () => {
    const jwt = await signAccessJwt();
    await createOrder();

    const forceWithoutBackup = await adminJson(`${ADMIN_API}/reset`, {
      method: "POST",
      jwt,
      body: { confirm: true, force: true },
    });
    expect(forceWithoutBackup.status).toBe(400);
    expect(adminError(forceWithoutBackup.json).code).toBe(40001);

    const backupId = `backup-t5-reset-${Date.now()}`;
    const reset = await adminJson<{
      ok: boolean;
      counts: Record<string, number>;
      backup_id: string;
    }>(`${ADMIN_API}/reset`, {
      method: "POST",
      jwt,
      body: {
        confirm: true,
        force: true,
        backup_id: backupId,
      },
    });
    expect(reset.status).toBe(200);
    expect(reset.json.ok).toBe(true);
    expect(reset.json.backup_id).toBe(backupId);
    expect(reset.json.counts.orders).toBeGreaterThan(0);

    const orders = await sql(`SELECT COUNT(*) AS n FROM orders`);
    const claims = await sql(`SELECT COUNT(*) AS n FROM cdk_claims`);
    const logs = await sql(`SELECT COUNT(*) AS n FROM request_logs`);
    expect(Number(orders[0]!.n)).toBe(0);
    expect(Number(claims[0]!.n)).toBe(0);
    expect(Number(logs[0]!.n)).toBe(0);

    const actions = await adminActionRows();
    expect(actions).toHaveLength(1);
    expect(actions[0]!.action).toBe(ADMIN_ACTIONS.DATA_RESET);
    expect(actions[0]!.result).toBe("forced");
    expect(actions[0]!.actor).toBe(ADMIN_EMAIL);
    const after = JSON.parse(actions[0]!.after_json!);
    expect(after.backup_id).toBe(backupId);
    expect(after.force).toBe(true);

    const config = (
      await sql<{ default_scenario: string; next_scenario_queue: string }>(
        `SELECT default_scenario, next_scenario_queue FROM mock_config WHERE id=1`,
      )
    )[0]!;
    expect(config.default_scenario).toBe("manual");
    expect(config.next_scenario_queue).toBe("[]");
  });

  it("can keep prior audit rows when explicitly requested", async () => {
    const jwt = await signAccessJwt();
    await adminCall(`${ADMIN_API}/config/default-scenario`, {
      method: "POST",
      jwt,
      body: { scenario: "success" },
    });
    const before = (await adminActionRows()).length;
    expect(before).toBeGreaterThan(1);

    const res = await adminJson(`${ADMIN_API}/reset`, {
      method: "POST",
      jwt,
      body: {
        confirm: true,
        force: true,
        backup_id: `backup-keep-${Date.now()}`,
        keep_audit: true,
      },
    });
    expect(res.status).toBe(200);
    const after = await adminActionRows();
    expect(after.length).toBe(before + 1);
    expect(after.some((r) => r.action === ADMIN_ACTIONS.DATA_RESET)).toBe(true);
  });

  it("records the pre-reset scenario configuration in audit before and normalized after", async () => {
    const jwt = await signAccessJwt();

    const setDefault = await adminJson(
      `${ADMIN_API}/config/default-scenario`,
      {
        method: "POST",
        jwt,
        body: { scenario: "success" },
      },
    );
    expect(setDefault.status).toBe(200);

    const setQueue = await adminJson(`${ADMIN_API}/config/next-scenario`, {
      method: "POST",
      jwt,
      body: {
        queue: [{ scenario: "manual", params: {} }],
      },
    });
    expect(setQueue.status).toBe(200);

    await forceReset();

    const config = (
      await sql<{ default_scenario: string; next_scenario_queue: string }>(
        `SELECT default_scenario, next_scenario_queue
         FROM mock_config WHERE id=1`,
      )
    )[0]!;
    expect(config.default_scenario).toBe("manual");
    expect(config.next_scenario_queue).toBe("[]");

    const actions = await adminActionRows();
    const resetAudit = actions.find(
      (row) => row.action === ADMIN_ACTIONS.DATA_RESET,
    );
    expect(resetAudit).toBeDefined();

    const before = JSON.parse(resetAudit!.before_json!);
    expect(before.default_scenario).toBe("success");
    expect(before.next_scenario_queue).toEqual([
      { scenario: "manual", params: {} },
    ]);

    const after = JSON.parse(resetAudit!.after_json!);
    expect(after.default_scenario).toBe("manual");
    expect(after.next_scenario_queue).toEqual([]);
  });
});

describe("admin HTML console", () => {
  it("renders the escaped console with per-request nonce and security headers", async () => {
    const jwt = await signAccessJwt();
    const res = await adminCall(`${ADMIN_PREFIX}`, { jwt });
    expect(res.status).toBe(200);
    expect(res.headers.get("content-type")).toContain("text/html");
    expect(res.headers.get("x-content-type-options")).toBe("nosniff");
    expect(res.headers.get("cache-control")).toContain("no-store");
    expect(res.headers.get("referrer-policy")).toBe("no-referrer");

    const csp = res.headers.get("content-security-policy") ?? "";
    expect(csp).toContain("script-src 'nonce-");
    expect(csp).toMatch(/style-src 'nonce-[^']+'/);
    expect(csp).not.toContain("unsafe-inline");
    const html = await res.text();
    expect(html).toContain("商户");
    expect(html).toMatch(/nonce="[A-Za-z0-9_-]{40,}"/);
    expect(html).not.toMatch(/\sstyle=/);
    expect(html).toContain('class="table-wrap"');
    expect(html).toContain('class="field-grow"');
  });

  it("uses a fresh nonce per response and escapes dynamic actor values", async () => {
    const first = renderAdminConsole({
      nonce: "nonce-one",
      actor: `<img src=x onerror=alert(1)>`,
      environment: "local",
    });
    const second = renderAdminConsole({
      nonce: "nonce-two",
      actor: ADMIN_EMAIL,
      environment: "local",
    });

    expect(first).toContain("&lt;img");
    expect(first).not.toContain("<img src=x onerror");
    expect(first).toContain(`nonce="nonce-one"`);
    expect(second).toContain(`nonce="nonce-two"`);
    expect(first).not.toBe(second);

    expect(escapeHtml(`a&b<c>"'d`)).toBe(
      "a&amp;b&lt;c&gt;&quot;&#39;d",
    );
  });

  it("returns 401 JSON for the HTML route without auth", async () => {
    const res = await adminCall(`${ADMIN_PREFIX}`);
    expect(res.status).toBe(401);
    expect(res.headers.get("content-type")).toContain("application/json");
  });
});

describe("admin API validation and routing edge cases", () => {
  it("rejects malformed cursors, non-numeric log cursors and bad versions", async () => {
    const jwt = await signAccessJwt();

    const badOrderCursor = await adminJson(
      `${ADMIN_API}/orders?cursor=@@@not-base64`,
      { jwt },
    );
    expect(badOrderCursor.status).toBe(400);
    expect(adminError(badOrderCursor.json).code).toBe(40001);

    const separatorMissing = await adminJson(
      `${ADMIN_API}/orders?cursor=${btoa("no-nul-separator")}`,
      { jwt },
    );
    expect(separatorMissing.status).toBe(400);
    expect(adminError(separatorMissing.json).code).toBe(40001);

    const badLogCursor = await adminJson(
      `${ADMIN_API}/logs?cursor=${btoa("abc")}`,
      { jwt },
    );
    expect(badLogCursor.status).toBe(400);
    expect(adminError(badLogCursor.json).code).toBe(40001);

    const { orderNo } = await createOrder();
    const badIfMatch = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/advance`,
      {
        method: "POST",
        jwt,
        headers: { "if-match": "not-a-version" },
        body: {},
      },
    );
    expect(badIfMatch.status).toBe(400);
    expect(adminError(badIfMatch.json).code).toBe(40001);
  });

  it("returns 404 for unknown orders and CDK claims, and 405 for wrong methods", async () => {
    const jwt = await signAccessJwt();

    const missingAdvance = await adminJson(
      `${ADMIN_API}/orders/ORD-DOES-NOT-EXIST/advance`,
      { method: "POST", jwt, body: {} },
    );
    expect(missingAdvance.status).toBe(404);
    expect(adminError(missingAdvance.json).code).toBe(40404);

    const missingCdk = await adminJson(
      `${ADMIN_API}/cdk-claims/MOCK001-NOPE-9999/release`,
      { method: "POST", jwt, body: {} },
    );
    expect(missingCdk.status).toBe(404);
    expect(adminError(missingCdk.json).code).toBe(40404);

    const wrongMethod = await adminJson(`${ADMIN_API}/config`, {
      method: "DELETE",
      jwt,
    });
    expect(wrongMethod.status).toBe(405);
    expect(adminError(wrongMethod.json).code).toBe(40500);

    const unknownRoute = await adminJson(`${ADMIN_API}/nonsense`, { jwt });
    expect(unknownRoute.status).toBe(404);
    expect(adminError(unknownRoute.json).code).toBe(40404);
  });

  it("requires a JSON object body and validates scenario queues", async () => {
    const jwt = await signAccessJwt();

    const arrayBody = await adminJson(`${ADMIN_API}/config/default-scenario`, {
      method: "POST",
      jwt,
      body: ["not", "an", "object"],
    });
    expect(arrayBody.status).toBe(400);
    expect(adminError(arrayBody.json).code).toBe(40001);

    const tooMany = await adminJson(`${ADMIN_API}/config/next-scenario`, {
      method: "POST",
      jwt,
      body: {
        queue: Array.from({ length: 101 }, () => ({ scenario: "manual" })),
      },
    });
    expect(tooMany.status).toBe(400);
    expect(adminError(tooMany.json).code).toBe(40001);

    const nonObjectItem = await adminJson(`${ADMIN_API}/config/next-scenario`, {
      method: "POST",
      jwt,
      body: { queue: ["not-an-object"] },
    });
    expect(nonObjectItem.status).toBe(400);
    expect(adminError(nonObjectItem.json).code).toBe(40001);

    const badScenario = await adminJson(
      `${ADMIN_API}/config/default-scenario`,
      {
        method: "POST",
        jwt,
        body: { scenario: "does-not-exist" },
      },
    );
    expect(badScenario.status).toBe(400);
    expect(adminError(badScenario.json).code).toBe(40001);
  });

  it("conflicts on a stale expected_version and on force reset without backup on clean data", async () => {
    const jwt = await signAccessJwt();
    const { orderNo } = await createOrder();

    const first = await adminCall(
      `${ADMIN_API}/orders/${orderNo}/advance`,
      { method: "POST", jwt, body: {} },
    );
    expect(first.status).toBe(200);

    const stale = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/advance`,
      {
        method: "POST",
        jwt,
        body: { expected_version: 0 },
      },
    );
    expect(stale.status).toBe(409);
    expect(adminError(stale.json).code).toBe(40901);

    // Start from a genuinely empty dataset so the reset precondition passes.
    await forceReset();
    const forceNoBackup = await adminJson(`${ADMIN_API}/reset`, {
      method: "POST",
      jwt,
      body: { confirm: true, force: true },
    });
    expect(forceNoBackup.status).toBe(400);
    expect(adminError(forceNoBackup.json).code).toBe(40001);
  });

  it("masks CDK values for every shape, including short and dashless keys", () => {
    expect(maskCdk(null)).toBe("***");
    expect(maskCdk("")).toBe("***");
    expect(maskCdk("ABC")).toBe("****");
    expect(maskCdk("ABCDEFGHIJKL")).toBe("ABCD****IJKL");
    expect(maskCdk("MOCK001-XYZ-0001")).toBe("MOCK001-****-0001");
  });
});

describe("admin authentication edge cases", () => {
  it("accepts a scheme-bearing team domain with a trailing slash", async () => {
    const jwt = await signAccessJwt();
    const previousDomain = env.TEAM_DOMAIN;
    env.TEAM_DOMAIN = "https://team.example.com/";
    try {
      const res = await adminJson(`${ADMIN_API}/config`, { jwt });
      expect(res.status).toBe(200);
    } finally {
      env.TEAM_DOMAIN = previousDomain;
    }
  });

  it("falls back to the cookie and tolerates a malformed encoded value", async () => {
    const malformed = await adminJson(`${ADMIN_API}/config`, {
      jwt: null,
      cookie: "CF_Authorization=%",
    });
    expect(malformed.status).toBe(401);
    expect(adminError(malformed.json).code).toBe(40101);
  });

  it("treats an unparseable request URL as non-loopback rather than bypassing", () => {
    const fakeRequest = { url: "not-a-valid-url" } as unknown as Request;
    expect(
      isLocalAdminRequest(fakeRequest, { ENVIRONMENT: "local" }),
    ).toBe(false);
  });

  it("enforces JSON content type and same-origin rules for browser writes", () => {
    const apiUrl = "https://merchant-mock.test/__admin/api/reset";
    const noContentType = new Request(apiUrl, { method: "POST" });
    expect(
      checkAdminWriteSecurity(noContentType, "browser")?.code,
    ).toBe(40001);

    const crossHostOrigin = new Request(apiUrl, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        origin: "https://evil.example",
      },
    });
    expect(
      checkAdminWriteSecurity(crossHostOrigin, "browser")?.code,
    ).toBe(40301);

    const malformedOrigin = new Request(apiUrl, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        origin: "://broken-origin",
      },
    });
    expect(
      checkAdminWriteSecurity(malformedOrigin, "browser")?.code,
    ).toBe(40301);

    const sameOrigin = new Request(apiUrl, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        origin: "https://merchant-mock.test",
      },
    });
    expect(checkAdminWriteSecurity(sameOrigin, "browser")).toBeNull();

    // Machine service tokens are exempt from browser origin checks.
    const serviceCrossOrigin = new Request(apiUrl, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        origin: "https://evil.example",
      },
    });
    expect(
      checkAdminWriteSecurity(serviceCrossOrigin, "service"),
    ).toBeNull();
  });
});

describe("audit rejection and admin edge contracts", () => {
  it("writes safe rejected audits, caps old rejected rows, and never stores request secrets", async () => {
    const jwt = await signAccessJwt();
    const rejectedRequestId = "audit-rejected-secret-body-0001";
    const { orderNo } = await createOrder();
    await sql(`DELETE FROM admin_actions WHERE result = 'rejected'`);

    const response = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/state`,
      {
        method: "POST",
        jwt,
        headers: { "x-request-id": rejectedRequestId },
        body: {
          action: "not-a-real-action",
          email: "secret-buyer@example.com",
          card_key: "SECRET-CDK-VALUE",
          token: { accessToken: "secret-access-token" },
        },
      },
    );

    expect(response.status).toBe(400);
    expect(adminError(response.json).code).toBe(40001);
    const rows = await sql<{
      action: string;
      actor: string;
      request_id: string | null;
      order_no: string | null;
      before_json: string | null;
      after_json: string | null;
      result: string | null;
    }>(
      `SELECT action, actor, request_id, order_no, before_json, after_json, result
       FROM admin_actions WHERE request_id = ?`,
      rejectedRequestId,
    );
    expect(rows).toHaveLength(1);
    expect(rows[0]).toMatchObject({
      action: ADMIN_ACTIONS.ORDER_STATE,
      actor: ADMIN_EMAIL,
      request_id: rejectedRequestId,
      order_no: orderNo,
      before_json: null,
      result: "rejected",
    });
    expect(JSON.parse(rows[0]!.after_json!)).toEqual({
      code: 40001,
      validation_key: "action",
    });
    const auditSummary =
      `${rows[0]!.before_json ?? ""}${rows[0]!.after_json ?? ""}`;
    expect(auditSummary).not.toContain(ADMIN_EMAIL);
    expect(auditSummary).not.toContain("secret-buyer@example.com");
    expect(auditSummary).not.toContain("SECRET-CDK-VALUE");
    expect(auditSummary).not.toContain("secret-access-token");

    for (let i = 0; i < ADMIN_REJECTED_AUDIT_LIMIT + 2; i += 1) {
      const id = `audit-cap-${i.toString().padStart(3, "0")}`;
      const res = await adminCall(
        `${ADMIN_API}/config/default-scenario`,
        {
          method: "POST",
          jwt,
          headers: { "x-request-id": id },
          body: {},
        },
      );
      expect(res.status).toBe(400);
    }

    const capRows = await sql<{ n: number }>(
      `SELECT COUNT(*) AS n FROM admin_actions WHERE result = 'rejected'`,
    );
    expect(Number(capRows[0]!.n)).toBe(ADMIN_REJECTED_AUDIT_LIMIT);
  });

  it("records 404 order rejections with known order_no and safe error metadata", async () => {
    const jwt = await signAccessJwt();
    const requestId = "audit-rejected-not-found-0001";
    const orderNo = "00000000-0000-4000-8000-000000000002";

    const res = await adminJson(
      `${ADMIN_API}/orders/${orderNo}/advance`,
      {
        method: "POST",
        jwt,
        headers: { "x-request-id": requestId },
        body: {},
      },
    );
    expect(res.status).toBe(404);

    const rows = await adminActionRows(orderNo);
    const audit = rows.find((row) => row.request_id === requestId);
    expect(audit).toBeDefined();
    expect(audit).toMatchObject({
      action: ADMIN_ACTIONS.ORDER_ADVANCE,
      result: "rejected",
      order_no: orderNo,
    });
    expect(JSON.parse(audit!.after_json!)).toEqual({
      code: 40404,
      validation_key: "order_no",
    });
  });

  it("writes the unified scenario-guard action enum value", () => {
    expect(ADMIN_ACTIONS.SCENARIO_GUARD_REJECTED).toBe(
      "scenario_guard_rejected",
    );
  });

  it("hashes authenticated admin actors in structured access logs", async () => {
    const jwt = await signAccessJwt();
    const requestId = "actor-hash-request-0001";
    const logSpy = vi
      .spyOn(console, "log")
      .mockImplementation(() => undefined);

    try {
      const first = await adminCall(`${ADMIN_API}/config`, {
        jwt,
        headers: { "x-request-id": requestId },
      });
      expect(first.status).toBe(200);
      const second = await adminCall(`${ADMIN_API}/config`, {
        jwt,
        headers: { "x-request-id": `${requestId}-2` },
      });
      expect(second.status).toBe(200);

      const firstLog = JSON.parse(
        String(logSpy.mock.calls.find((call) => {
          const value = String(call[0]);
          return value.includes(requestId) && !value.includes(`${requestId}-2`);
        })?.[0] ?? ""),
      ) as {
        event: string;
        request_id: string;
        actor_hash?: string;
      };
      const secondLog = JSON.parse(
        String(
          logSpy.mock.calls.find((call) =>
            String(call[0]).includes(`${requestId}-2`),
          )?.[0] ?? "",
        ),
      ) as { actor_hash?: string };

      expect(firstLog.event).toBe("http_request");
      expect(firstLog.request_id).toBe(requestId);
      expect(firstLog.actor_hash).toMatch(/^[0-9a-f]{64}$/);
      expect(firstLog.actor_hash).toBe(secondLog.actor_hash);
      expect(firstLog.actor_hash).toBe(
        await hmacHex(
          env.HMAC_PEPPER,
          HMAC_DOMAINS.adminActor,
          ADMIN_EMAIL,
        ),
      );
      const allLogs = logSpy.mock.calls.map((call) => String(call[0])).join("\n");
      expect(allLogs).not.toContain(ADMIN_EMAIL);
      expect(allLogs).not.toContain(jwt);

      const writeRequestId = `${requestId}-write`;
      const rejectedWrite = await adminCall(
        `${ADMIN_API}/config/default-scenario`,
        {
          method: "POST",
          jwt,
          headers: { "x-request-id": writeRequestId },
          body: {},
        },
      );
      expect(rejectedWrite.status).toBe(400);

      const writeAudit = await sql<{ actor: string }>(
        `SELECT actor FROM admin_actions WHERE request_id = ?`,
        writeRequestId,
      );
      expect(writeAudit).toHaveLength(1);
      expect(writeAudit[0]!.actor).toBe(ADMIN_EMAIL);

      const writeLog = JSON.parse(
        String(
          logSpy.mock.calls.find((call) =>
            String(call[0]).includes(writeRequestId),
          )?.[0] ?? "",
        ),
      ) as { actor_hash?: string };
      expect(writeLog.actor_hash).toBe(firstLog.actor_hash);
    } finally {
      logSpy.mockRestore();
    }
  });

  it("authenticates and envelopes every non-canonical /__admin path", async () => {
    const jwt = await signAccessJwt();
    const paths = [
      "/__admin/unknown",
      "/__admin/api/unknown/",
      "/__admin/api/orders/",
    ];

    for (const path of paths) {
      const unauthenticated = await adminJson(path, { method: "POST" });
      expect(unauthenticated.status).toBe(401);
      expect(adminError(unauthenticated.json).code).toBe(40101);

      const method = path.endsWith("/orders/") ? "GET" : "POST";
      const authenticated = await adminJson(path, {
        method,
        jwt,
        ...(method === "GET" ? {} : { body: {} }),
      });
      expect([200, 400, 404]).toContain(authenticated.status);
      const body = authenticated.json as {
        error?: { code?: number; message?: string };
        data?: unknown;
        orders?: unknown;
      };
      if (authenticated.status >= 400) {
        expect(body.error).toBeDefined();
        expect(typeof body.error?.code).toBe("number");
        expect(typeof body.error?.message).toBe("string");
        expect(body.data).toBeUndefined();
      } else {
        expect(body.error).toBeUndefined();
        expect(body.orders).toBeDefined();
      }
    }

    const methodRequestId = "admin-method-not-allowed-0001";
    const wrongMethod = await adminJson(`${ADMIN_API}/config`, {
      method: "DELETE",
      jwt,
      headers: { "x-request-id": methodRequestId },
    });
    expect(wrongMethod.status).toBe(405);
    expect(adminError(wrongMethod.json).code).toBe(40500);

    const methodAudits = await sql<{
      action: string;
      after_json: string | null;
      result: string | null;
    }>(
      `SELECT action, after_json, result
       FROM admin_actions WHERE request_id = ?`,
      methodRequestId,
    );
    expect(methodAudits).toHaveLength(1);
    expect(methodAudits[0]).toMatchObject({
      action: ADMIN_ACTIONS.METHOD_NOT_ALLOWED,
      result: "rejected",
    });
    expect(JSON.parse(methodAudits[0]!.after_json!)).toEqual({
      code: 40500,
      validation_key: "method",
    });
  });

  it("explicitly rejects an Access JWT without a finite exp claim", () => {
    expect(hasValidAccessExpClaim({ exp: 1_700_000_000 })).toBe(true);
    expect(hasValidAccessExpClaim({ exp: 0 })).toBe(true);
    expect(hasValidAccessExpClaim({ exp: NaN })).toBe(false);
    expect(hasValidAccessExpClaim({ exp: Infinity })).toBe(false);
    expect(hasValidAccessExpClaim({ exp: "1700000000" })).toBe(false);
    expect(hasValidAccessExpClaim({})).toBe(false);
  });

  it("rejects a missing exp claim through the authenticated worker", async () => {
    const now = Math.floor(Date.now() / 1000);
    const token = await new SignJWT({ email: ADMIN_EMAIL })
      .setProtectedHeader({ alg: "RS256", kid: keyId })
      .setIssuedAt(now)
      .setIssuer(ISSUER)
      .setAudience(POLICY_AUD)
      .sign(privateKey);

    const res = await adminJson(`${ADMIN_API}/config`, { jwt: token });
    expect(res.status).toBe(401);
    expect(adminError(res.json).code).toBe(40101);
  });

  it("provides cursor-stack and verification-payment UI helpers", () => {
    const first = createOrderCursorStack();
    const second = advanceOrderCursorStack(first, "cursor-page-2");
    const third = advanceOrderCursorStack(second, "cursor-page-3");

    expect(first).toEqual({ cursors: [null], index: 0 });
    expect(second).toEqual({
      cursors: [null, "cursor-page-2"],
      index: 1,
    });
    expect(third.index).toBe(2);
    expect(previousOrderCursor(third)).toEqual({
      stack: second,
      cursor: "cursor-page-2",
    });
    expect(previousOrderCursor(first)).toBeNull();

    expect(buildVerificationActionBody("true")).toEqual({
      action: "set_verification",
      payment_confirmed: true,
    });
    expect(buildVerificationActionBody("false")).toEqual({
      action: "set_verification",
      payment_confirmed: false,
    });
    expect(buildVerificationActionBody("preserve")).toEqual({
      action: "set_verification",
    });
    expect(isOptimisticLockConflict({ code: 40901 })).toBe(true);
    expect(isOptimisticLockConflict({ code: 40902 })).toBe(false);
  });

  it("renders optimistic-lock, payment choice, conflict guidance and page history", () => {
    const html = renderAdminConsole({
      nonce: "audit-nonce",
      actor: ADMIN_EMAIL,
      environment: "local",
    });

    expect(html).toContain("expected_version");
    expect(html).toContain("If-Match");
    expect(html).toContain("40901");
    expect(html).toContain("版本冲突");
    expect(html).toContain("verification-payment");
    expect(html).toContain("保持原支付确认状态");
    expect(html).toContain("已支付");
    expect(html).toContain("未支付");
    expect(html).toContain("createOrderCursorStack");
    expect(html).toContain("previousOrderCursor");
    expect(html).toContain("orders-prev");
  });
});
