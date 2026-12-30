import { afterEach, beforeEach, describe, expect, it } from "vitest";
import {
  createExecutionContext,
  env,
  runInDurableObject,
} from "cloudflare:test";
import worker from "../src/worker";
import type { Env } from "../src/worker";
import {
  assertScenarioAllowed,
  createScenarioOutcome,
  DANGEROUS_SCENARIOS,
  evaluateScenario,
  hasDangerousRequestInjection,
  PRODUCTION_ALLOWED_SCENARIOS,
  selectCreateScenario,
  validateScenarioParams,
} from "../src/scenarios";

const API_KEY = env.MOCK_API_KEY;
const DIRECT_PATH = "/api/v1/third-party/orders/direct";
const QUERY_PATH = "/api/v1/third-party/orders/query";
const PROD_API_KEY = "sk-prod-scenario-test-0123456789abcdef";
const PROD_PEPPER = "pepper-prod-scenario-test-fedcba9876543210";
const FIXED_WRONG_ORDER_NO =
  "00000000-0000-4000-8000-ffffffffffff";

let counter = 0;
const originalEnv = { ...env };

function uniqueCdk(prefix = "MOCK001"): string {
  counter += 1;
  return `${prefix}-T4${counter.toString(36).toUpperCase()}-${Math.random()
    .toString(36)
    .slice(2, 8)
    .toUpperCase()}`;
}

function newRequestId(label: string): string {
  counter += 1;
  return `t4-${label}-${counter}`;
}

function jwt(): string {
  const b64 = (value: unknown) =>
    btoa(JSON.stringify(value))
      .replace(/\+/g, "-")
      .replace(/\//g, "_")
      .replace(/=+$/, "");
  const header = b64({ alg: "HS256", typ: "JWT" });
  const payload = b64({
    iat: 1700000000,
    exp: 4000000000,
    user: { email: "t4@example.com" },
    account: { id: "acct-t4-0001" },
  });
  return `${header}.${payload}.signature`;
}

function validBody(overrides: Record<string, unknown> = {}): Record<
  string,
  unknown
> {
  return {
    orderType: "card_key",
    cardKey: uniqueCdk(),
    token: {
      user: { email: "t4buyer@example.com" },
      account: { id: "acct-t4-0001" },
      accessToken: jwt(),
      sessionToken: "sess-t4-secret-value",
    },
    ...overrides,
  };
}

async function callWorker(
  request: Request,
  workerEnv: Env = env,
): Promise<Response> {
  return worker.fetch(
    request,
    workerEnv,
    createExecutionContext(),
  ) as Promise<Response>;
}

function postJson(
  path: string,
  body: unknown,
  headers: Record<string, string> = {},
  apiKey: string = API_KEY,
): Request {
  return new Request(`https://merchant-mock.test${path}`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      "x-api-key": apiKey,
      ...headers,
    },
    body: JSON.stringify(body),
  });
}

async function jsonBody(res: Response): Promise<Record<string, unknown>> {
  return (await res.json()) as Record<string, unknown>;
}

async function globalSql<T = Record<string, unknown>>(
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

async function setQueue(entries: unknown[]): Promise<void> {
  await globalSql(
    `UPDATE mock_config SET next_scenario_queue = ? WHERE id = 1`,
    JSON.stringify(entries),
  );
}

async function drainQueue(): Promise<void> {
  await globalSql(
    `UPDATE mock_config
     SET next_scenario_queue = '[]', default_scenario = 'manual'
     WHERE id = 1`,
  );
}

async function createOrder(
  scenario: string,
  params: Record<string, unknown> = {},
  options: {
    body?: Record<string, unknown>;
    idempotencyKey?: string;
    requestId?: string;
    workerEnv?: Env;
  } = {},
): Promise<{
  status: number;
  body: Record<string, unknown>;
  orderNo: string | null;
  cdk: string;
}> {
  const cdk =
    (options.body?.cardKey as string | undefined) ?? uniqueCdk();
  await setQueue([{ scenario, params }]);
  const body = options.body ?? validBody({ cardKey: cdk });
  const headers: Record<string, string> = {
    "x-request-id": options.requestId ?? newRequestId("create"),
  };
  if (options.idempotencyKey !== undefined) {
    headers["idempotency-key"] = options.idempotencyKey;
  }
  const res = await callWorker(
    postJson(
      DIRECT_PATH,
      body,
      headers,
      options.workerEnv?.MOCK_API_KEY ?? API_KEY,
    ),
    options.workerEnv,
  );
  const parsed = await jsonBody(res);
  const data = (parsed.data ?? {}) as { order_no?: string };
  return {
    status: res.status,
    body: parsed,
    orderNo: data.order_no ?? null,
    cdk,
  };
}

async function queryOrder(
  orderNo: string | string[],
  options: { requestId?: string; workerEnv?: Env } = {},
): Promise<Response> {
  return callWorker(
    postJson(
      QUERY_PATH,
      { order_no: orderNo },
      { "x-request-id": options.requestId ?? newRequestId("query") },
      options.workerEnv?.MOCK_API_KEY ?? API_KEY,
    ),
    options.workerEnv,
  );
}

async function orderRow(orderNo: string): Promise<{
  step_index: number;
  state_version: number;
  status: string;
  failure_reason: string | null;
  payment_confirmed: number;
  verification_state: string | null;
  verification_reason: string | null;
  finished_at: string | null;
  updated_at: string;
  manual_override: number;
  scenario: string | null;
  scenario_params_json: string | null;
  card_key: string | null;
  plan_type: string | null;
  email: string | null;
}> {
  const rows = await globalSql<{
    step_index: number;
    state_version: number;
    status: string;
    failure_reason: string | null;
    payment_confirmed: number;
    verification_state: string | null;
    verification_reason: string | null;
    finished_at: string | null;
    updated_at: string;
    manual_override: number;
    scenario: string | null;
    scenario_params_json: string | null;
    card_key: string | null;
    plan_type: string | null;
    email: string | null;
  }>(
    `SELECT step_index, state_version, status, failure_reason,
            payment_confirmed, verification_state, verification_reason,
            finished_at, updated_at, manual_override, scenario,
            scenario_params_json, card_key, plan_type, email
     FROM orders WHERE order_no = ?`,
    orderNo,
  );
  return rows[0]!;
}

function productionWorkerEnv(): Env {
  const prodEnv = Object.create(env) as Env;
  prodEnv.ENVIRONMENT = "production";
  prodEnv.MOCK_API_KEY = PROD_API_KEY;
  prodEnv.HMAC_PEPPER = PROD_PEPPER;
  return prodEnv;
}

async function setDurableEnvironment(
  environment: "local" | "production",
): Promise<void> {
  const stub = env.MERCHANT_MOCK.get(
    env.MERCHANT_MOCK.idFromName("global"),
  );
  await runInDurableObject(stub, (instance) => {
    (
      instance as unknown as {
        env: { ENVIRONMENT: "local" | "production" };
      }
    ).env.ENVIRONMENT = environment;
  });
}

async function withProductionDo(
  fn: () => Promise<void>,
): Promise<void> {
  Object.assign(env, {
    ENVIRONMENT: "production",
    MOCK_API_KEY: PROD_API_KEY,
    HMAC_PEPPER: PROD_PEPPER,
  });
  await setDurableEnvironment("production");
  try {
    await fn();
  } finally {
    Object.assign(env, originalEnv);
    await setDurableEnvironment("local");
  }
}

describe("scenario engine registry", () => {
  it("exposes disjoint production allow and dangerous lists", () => {
    expect(PRODUCTION_ALLOWED_SCENARIOS).toEqual(
      expect.arrayContaining([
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
      ]),
    );

    expect(DANGEROUS_SCENARIOS).toEqual(
      expect.arrayContaining([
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
      ]),
    );

    for (const name of DANGEROUS_SCENARIOS) {
      expect(PRODUCTION_ALLOWED_SCENARIOS).not.toContain(name);
    }
  });

  it("validates known params and rejects unknown params in every schema", () => {
    expect(
      validateScenarioParams("pending_then_success", {
        pending_queries: 2,
      }),
    ).toEqual({ pendingQueries: 2 });

    expect(
      validateScenarioParams("create_session_expired", {
        code: 40008,
      }),
    ).toEqual({ code: 40008 });

    expect(() =>
      validateScenarioParams("success", { unexpected: true }),
    ).toThrow(/unknown scenario parameter/i);

    expect(() =>
      validateScenarioParams("create_session_expired", { code: 40902 }),
    ).toThrow(/invalid parameter value/i);

    expect(() =>
      validateScenarioParams("query_rate_limited", {
        retryAfterSeconds: 0,
      }),
    ).toThrow(/invalid parameter value/i);
  });

  it("allows dangerous scenarios locally but hard-blocks them in production", () => {
    for (const name of DANGEROUS_SCENARIOS) {
      expect(() =>
        assertScenarioAllowed(
          { ENVIRONMENT: "local" } as Env,
          name,
          {},
        ),
      ).not.toThrow();

      expect(() =>
        assertScenarioAllowed(
          { ENVIRONMENT: "production" } as Env,
          name,
          {},
        ),
      ).toThrow(/42200|production/i);
    }

    for (const name of PRODUCTION_ALLOWED_SCENARIOS) {
      expect(() =>
        assertScenarioAllowed(
          { ENVIRONMENT: "production" } as Env,
          name,
          {},
        ),
      ).not.toThrow();
    }

    expect(() =>
      assertScenarioAllowed(
        { ENVIRONMENT: "production" } as Env,
        "success",
        { delayMs: 10 },
      ),
    ).toThrow();
  });
});

describe("create scenario queue", () => {
  beforeEach(async () => {
    await drainQueue();
  });

  it("consumes a session-expired queue entry and allows a token retry with the same key", async () => {
    const idempotencyKey = `t4-session-retry-${counter++}-${Math.random()
      .toString(36)
      .slice(2, 10)}`;
    const cdk = uniqueCdk();
    const firstBody = validBody({ cardKey: cdk });
    const firstRequestId = newRequestId("session-first");
    await setQueue([
      {
        scenario: "create_session_expired",
        params: { code: 40008 },
      },
    ]);

    const first = await callWorker(
      postJson(
        DIRECT_PATH,
        firstBody,
        {
          "x-api-key": API_KEY,
          "x-request-id": firstRequestId,
          "idempotency-key": idempotencyKey,
        },
      ),
    );
    expect(first.status).toBe(400);
    expect((await jsonBody(first)).code).toBe(40008);

    const queueAfterRejection = await globalSql<{
      next_scenario_queue: string;
    }>(`SELECT next_scenario_queue FROM mock_config WHERE id = 1`);
    expect(JSON.parse(queueAfterRejection[0]!.next_scenario_queue)).toEqual(
      [],
    );

    const secondBody = validBody({
      cardKey: cdk,
      token: {
        user: { email: "t4buyer@example.com" },
        account: { id: "acct-t4-0001" },
        accessToken: jwt(),
        sessionToken: "sess-t4-retried-secret",
      },
    });
    const second = await callWorker(
      postJson(
        DIRECT_PATH,
        secondBody,
        {
          "x-api-key": API_KEY,
          "x-request-id": newRequestId("session-retry"),
          "idempotency-key": idempotencyKey,
        },
      ),
    );
    expect(second.status).toBe(201);
    const secondJson = await jsonBody(second);
    expect(secondJson.code).toBe(0);
    const orderNo = (secondJson.data as { order_no: string }).order_no;

    const orders = await globalSql<{ n: number }>(
      `SELECT COUNT(*) AS n FROM orders WHERE order_no = ?`,
      orderNo,
    );
    expect(Number(orders[0]!.n)).toBe(1);
    const claims = await globalSql<{ released_at: string | null }>(
      `SELECT released_at FROM cdk_claims WHERE card_key = ?`,
      cdk,
    );
    expect(claims).toHaveLength(1);
    expect(claims[0]!.released_at).toBeNull();
  });

  it("gives an active manually overridden CDK order precedence over the queue without consuming it", async () => {
    const cdk = uniqueCdk();
    const first = await createOrder("success", {}, {
      body: validBody({ cardKey: cdk }),
      requestId: newRequestId("manual-cdk-first"),
    });
    expect(first.status).toBe(201);

    await globalSql(
      `UPDATE orders
       SET manual_override = 1, state_version = state_version + 1
       WHERE order_no = ?`,
      first.orderNo,
    );
    await setQueue([
      { scenario: "create_session_expired", params: { code: 40008 } },
    ]);

    const secondRequestId = newRequestId("manual-cdk-retry");
    const second = await callWorker(
      postJson(DIRECT_PATH, validBody({ cardKey: cdk }), {
        "x-request-id": secondRequestId,
      }),
    );

    expect(second.status).toBe(409);
    expect((await jsonBody(second)).code).toBe(40902);

    const queueRows = await globalSql<{
      next_scenario_queue: string;
    }>(`SELECT next_scenario_queue FROM mock_config WHERE id = 1`);
    const queue = JSON.parse(queueRows[0]!.next_scenario_queue) as unknown[];
    expect(queue).toHaveLength(1);
    expect(queue[0]).toMatchObject({
      scenario: "create_session_expired",
    });

    const logs = await globalSql<{ scenario: string | null }>(
      `SELECT scenario FROM request_logs WHERE request_id = ?`,
      secondRequestId,
    );
    expect(logs[0]?.scenario).toBe("manual");

    const orders = await globalSql<{ n: number }>(
      `SELECT COUNT(*) AS n FROM orders WHERE card_key = ?`,
      cdk,
    );
    const claims = await globalSql<{ n: number }>(
      `SELECT COUNT(*) AS n FROM cdk_claims WHERE card_key = ?`,
      cdk,
    );
    expect(Number(orders[0]!.n)).toBe(1);
    expect(Number(claims[0]!.n)).toBe(1);
  });

  it("consumes a queue entry for an active CDK conflict without manual override", async () => {
    const cdk = uniqueCdk();
    const first = await createOrder("success", {}, {
      body: validBody({ cardKey: cdk }),
      requestId: newRequestId("ordinary-cdk-first"),
    });
    expect(first.status).toBe(201);

    await setQueue([{ scenario: "success" }]);
    const secondRequestId = newRequestId("ordinary-cdk-retry");
    const second = await callWorker(
      postJson(DIRECT_PATH, validBody({ cardKey: cdk }), {
        "x-request-id": secondRequestId,
      }),
    );

    expect(second.status).toBe(409);
    expect((await jsonBody(second)).code).toBe(40902);

    const queueRows = await globalSql<{
      next_scenario_queue: string;
    }>(`SELECT next_scenario_queue FROM mock_config WHERE id = 1`);
    expect(JSON.parse(queueRows[0]!.next_scenario_queue)).toEqual([]);

    const logs = await globalSql<{ scenario: string | null }>(
      `SELECT scenario FROM request_logs WHERE request_id = ?`,
      secondRequestId,
    );
    expect(logs[0]?.scenario).toBe("success");
  });

  it.each([
    ["unknown scenario", "not_a_real_scenario", {}],
    ["unknown parameter", "success", { bogus: true }],
    ["wrong parameter type", "pending_then_success", { pending_queries: "2" }],
  ])(
    "rejects %s with 42200 and consumes the one-shot queue entry",
    async (_label, scenario, params) => {
      const idempotencyKey = `t4-invalid-queue-${counter++}`;
      const cdk = uniqueCdk();
      await setQueue([{ scenario, params }]);

      const res = await callWorker(
        postJson(
          DIRECT_PATH,
          validBody({ cardKey: cdk }),
          { "idempotency-key": idempotencyKey },
        ),
      );
      expect(res.status).toBe(422);
      expect((await jsonBody(res)).code).toBe(42200);

      const queueRows = await globalSql<{ next_scenario_queue: string }>(
        `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
      );
      expect(JSON.parse(queueRows[0]!.next_scenario_queue)).toEqual([]);
      const orders = await globalSql(
        `SELECT COUNT(*) AS n FROM orders WHERE idempotency_key = ?`,
        idempotencyKey,
      );
      expect(Number(orders[0]!.n)).toBe(0);
    },
  );

  it("blocks production queue scenarios before order/claim writes and audits the rejection", async () => {
    const requestId = newRequestId("prod-create-guard");
    const idempotencyKey = `t4-prod-guard-${counter++}`;
    const cdk = uniqueCdk();
    await setQueue([
      {
        scenario: "create_rate_limited",
        params: { retryAfterSeconds: 12 },
      },
    ]);

    await withProductionDo(async () => {
      const res = await callWorker(
        postJson(
          DIRECT_PATH,
          validBody({ cardKey: cdk }),
          {
            "x-api-key": PROD_API_KEY,
            "x-request-id": requestId,
            "idempotency-key": idempotencyKey,
          },
        ),
        env,
      );
      expect(res.status).toBe(422);
      expect((await jsonBody(res)).code).toBe(42200);
    });

    const queueRows = await globalSql<{ next_scenario_queue: string }>(
      `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
    );
    expect(JSON.parse(queueRows[0]!.next_scenario_queue)).toEqual([]);
    const orders = await globalSql(
      `SELECT COUNT(*) AS n FROM orders WHERE idempotency_key = ?`,
      idempotencyKey,
    );
    expect(Number(orders[0]!.n)).toBe(0);

    const audits = await globalSql<{
      action: string;
      actor: string;
      request_id: string | null;
      before_json: string | null;
      after_json: string | null;
      result: string | null;
    }>(
      `SELECT action, actor, request_id, before_json, after_json, result
       FROM admin_actions WHERE request_id = ?`,
      requestId,
    );
    expect(audits).toHaveLength(1);
    expect(audits[0]!.action).toBe("scenario_guard_rejected");
    expect(audits[0]!.actor).toBe("merchant-mock-worker");
    expect(audits[0]!.result).toBe("rejected");
    // Rejected audits intentionally store no request snapshot; the CDK is
    // therefore absent rather than merely redacted inside a JSON string.
    expect(audits[0]!.before_json).toBeNull();
    expect(audits[0]!.after_json).not.toContain(cdk);
    expect(audits[0]!.after_json).not.toContain("create_rate_limited");

    const logs = await globalSql<Record<string, unknown>>(
      `SELECT * FROM request_logs WHERE request_id = ?`,
      requestId,
    );
    expect(logs).toHaveLength(1);
    expect(logs[0]!.biz_code).toBe(42200);
    expect(JSON.stringify(logs[0])).not.toContain(cdk);
  });
});

describe("query scenario matrix", () => {
  beforeEach(async () => {
    await drainQueue();
  });

  it("advances pending polls and bumps state_version only on success", async () => {
    const { orderNo } = await createOrder("pending_then_success", {
      pending_queries: 2,
    });
    expect(orderNo).toBeTruthy();

    for (const step of [1, 2]) {
      const res = await queryOrder(orderNo!);
      expect(res.status).toBe(200);
      const data = (await jsonBody(res)).data as { status: string };
      expect(data.status).toBe("pending");
      const row = await orderRow(orderNo!);
      expect(row.step_index).toBe(step);
      expect(row.state_version).toBe(0);
      expect(row.finished_at).toBeNull();
    }

    const finalRes = await queryOrder(orderNo!);
    expect(finalRes.status).toBe(200);
    const finalData = (await jsonBody(finalRes)).data as {
      status: string;
      payment_confirmed: boolean;
    };
    expect(finalData.status).toBe("success");
    expect(finalData.payment_confirmed).toBe(true);

    const finalRow = await orderRow(orderNo!);
    expect(finalRow.step_index).toBe(3);
    expect(finalRow.state_version).toBe(1);
    expect(finalRow.finished_at).not.toBeNull();

    const repeat = await queryOrder(orderNo!);
    expect(repeat.status).toBe(200);
    const repeatRow = await orderRow(orderNo!);
    expect(repeatRow.step_index).toBe(4);
    expect(repeatRow.state_version).toBe(1);
    expect(repeatRow.finished_at).toBe(finalRow.finished_at);
  });

  it("keeps manual orders pending until admin override", async () => {
    const { orderNo } = await createOrder("manual");
    for (let i = 0; i < 2; i += 1) {
      const res = await queryOrder(orderNo!);
      expect(res.status).toBe(200);
      expect(((await jsonBody(res)).data as { status: string }).status).toBe(
        "pending",
      );
    }
    const row = await orderRow(orderNo!);
    expect(row.step_index).toBe(2);
    expect(row.state_version).toBe(0);
  });

  it("transitions pending_then_failed with a controlled 12-hex fingerprint and does not release the CDK", async () => {
    const cdk = uniqueCdk();
    const { orderNo } = await createOrder(
      "pending_then_failed",
      { pending_queries: 1 },
      { body: validBody({ cardKey: cdk }) },
    );

    const first = await queryOrder(orderNo!);
    expect(
      ((await jsonBody(first)).data as { status: string }).status,
    ).toBe("pending");

    const failedRes = await queryOrder(orderNo!);
    const failedBody = await jsonBody(failedRes);
    const data = failedBody.data as {
      status: string;
      failure_reason: string;
    };
    expect(data.status).toBe("failed");
    expect(data.failure_reason).toMatch(
      /^upstream_failed:unclassified:[0-9a-f]{12}$/,
    );

    const row = await orderRow(orderNo!);
    expect(row.state_version).toBe(1);
    expect(row.failure_reason).toBe(data.failure_reason);
    const claims = await globalSql<{ released_at: string | null }>(
      `SELECT released_at FROM cdk_claims WHERE card_key = ?`,
      cdk,
    );
    expect(claims[0]!.released_at).toBeNull();
  });

  it.each([
    [
      "checking then success",
      "pending_verification_then_success",
      {},
      (data: Record<string, unknown>) => {
        expect(data.status).toBe("pending_verification");
        expect(data.subscription_verification_state).toBe("checking");
        expect(data.payment_confirmed).toBe(true);
      },
    ],
    [
      "needs attention",
      "verification_needs_attention",
      {},
      (data: Record<string, unknown>) => {
        expect(data.status).toBe("pending_verification");
        expect(data.subscription_verification_state).toBe(
          "needs_attention",
        );
        expect(data.payment_confirmed).toBe(true);
      },
    ],
    [
      "unpaid attention",
      "verification_unpaid_attention",
      {},
      (data: Record<string, unknown>) => {
        expect(data.status).toBe("pending_verification");
        expect(data.subscription_verification_state).toBe(
          "needs_attention",
        );
        expect(data.payment_confirmed).toBe(false);
      },
    ],
  ])("evaluates %s", async (_label, scenario, params, assertData) => {
    const { orderNo } = await createOrder(scenario, params);
    const res = await queryOrder(orderNo!);
    expect(res.status).toBe(200);
    const data = (await jsonBody(res)).data as Record<string, unknown>;
    assertData(data);
    const row = await orderRow(orderNo!);
    expect(row.state_version).toBe(1);
    expect(row.verification_reason).toBeTruthy();

    const repeat = await queryOrder(orderNo!);
    expect(repeat.status).toBe(200);
    const repeatRow = await orderRow(orderNo!);
    expect(repeatRow.state_version).toBe(
      scenario === "pending_verification_then_success" ? 2 : 1,
    );
    expect(repeatRow.step_index).toBe(2);
  });

  it("supports unrecognized verification states, including empty and misspelled values", async () => {
    for (const variant of ["succeeded", "empty", "misspelled"] as const) {
      const { orderNo } = await createOrder(
        "verification_unknown_state",
        { variant },
      );
      const res = await queryOrder(orderNo!);
      expect(res.status).toBe(200);
      const data = (await jsonBody(res)).data as {
        status: string;
        subscription_verification_state: string;
      };
      expect(data.status).toBe("pending_verification");
      if (variant === "empty") {
        expect(data.subscription_verification_state).toBe("");
      } else if (variant === "succeeded") {
        expect(data.subscription_verification_state).toBe("succeeded");
      } else {
        expect(data.subscription_verification_state).not.toBe(
          "needs_attention",
        );
        expect(data.subscription_verification_state).toMatch(
          /unrecognized|unknown|checking/i,
        );
      }
    }
  });

  it("returns success with payment_confirmed=false for success_unpaid", async () => {
    const { orderNo } = await createOrder("success_unpaid");
    const res = await queryOrder(orderNo!);
    const data = (await jsonBody(res)).data as {
      status: string;
      payment_confirmed: boolean;
    };
    expect(data.status).toBe("success");
    expect(data.payment_confirmed).toBe(false);
    const row = await orderRow(orderNo!);
    expect(row.state_version).toBe(1);
    expect(row.finished_at).not.toBeNull();
  });

  it("changes attribution and order number only in query responses", async () => {
    const cdk = uniqueCdk("PRO5");
    const { orderNo } = await createOrder("query_wrong_attribution", {}, {
      body: validBody({ cardKey: cdk }),
    });
    const res = await queryOrder(orderNo!);
    const data = (await jsonBody(res)).data as {
      card_key: string;
      plan_type: string;
      email: string;
      order_no: string;
    };
    expect(data.card_key).not.toBe(cdk);
    expect(data.plan_type).toBe("pro5");
    expect(data.email).not.toBe("t4buyer@example.com");

    const row = await orderRow(orderNo!);
    expect(row.card_key).toBe(cdk);
    expect(row.plan_type).toBe("pro5");
    expect(row.email).toBe("t4buyer@example.com");

    const wrongNoOrder = await createOrder("query_wrong_order_no");
    const wrongRes = await queryOrder(wrongNoOrder.orderNo!);
    const wrongData = (await jsonBody(wrongRes)).data as {
      order_no: string;
    };
    expect(wrongData.order_no).toBe(FIXED_WRONG_ORDER_NO);
    expect(wrongData.order_no).not.toBe(wrongNoOrder.orderNo);
  });

  it("omits a batch item while retaining other positions", async () => {
    const target = await createOrder("query_missing_in_batch");
    const control = await createOrder("success");
    const res = await queryOrder([target.orderNo!, control.orderNo!]);
    expect(res.status).toBe(200);
    const data = (await jsonBody(res)).data as Array<{
      order_no: string;
    }>;
    expect(data.map((item) => item.order_no)).toEqual([
      control.orderNo,
    ]);
    const targetRow = await orderRow(target.orderNo!);
    expect(targetRow.step_index).toBe(0);
    expect(targetRow.state_version).toBe(0);
  });

  it("duplicates one batch result and produces a conflicting copy without persisting either display variant", async () => {
    const duplicate = await createOrder("query_duplicate_in_batch");
    const duplicateRes = await queryOrder([duplicate.orderNo!]);
    const duplicateData = (await jsonBody(duplicateRes)).data as Array<{
      order_no: string;
      status: string;
    }>;
    expect(duplicateData).toHaveLength(2);
    expect(duplicateData.every((x) => x.order_no === duplicate.orderNo)).toBe(
      true,
    );

    const conflict = await createOrder("query_result_conflict");
    const conflictRes = await queryOrder([conflict.orderNo!]);
    const conflictData = (await jsonBody(conflictRes)).data as Array<{
      order_no: string;
      status: string;
      payment_confirmed: boolean;
      finished_at: string | null;
    }>;
    expect(conflictData).toHaveLength(2);
    expect(conflictData[0]!.order_no).toBe(conflictData[1]!.order_no);
    expect(conflictData[0]!.status).not.toBe(conflictData[1]!.status);
    expect(
      conflictData[0]!.payment_confirmed !==
        conflictData[1]!.payment_confirmed,
    ).toBe(true);
    expect(conflictData[1]!.finished_at).toMatch(
      /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/,
    );

    const row = await orderRow(conflict.orderNo!);
    expect(row.state_version).toBe(0);
    expect(row.status).toBe("pending");
  });

  it.each([
    ["query_rate_limited", 429, 42902, { retryAfterSeconds: 9 }],
    ["query_server_error", 500, 50001, { code: 50001 }],
    ["query_bad_json", 422, 42200, {}],
  ] as const)(
    "returns %s before state advancement and honors retry headers",
    async (scenario, httpStatus, code, params) => {
      const { orderNo } = await createOrder(scenario, { ...params });
      const before = await orderRow(orderNo!);
      const res = await queryOrder(orderNo!);
      expect(res.status).toBe(httpStatus);
      if (scenario === "query_bad_json") {
        const text = await res.text();
        expect(text).toContain("{");
        expect(() => JSON.parse(text)).toThrow();
      } else {
        expect((await jsonBody(res)).code).toBe(code);
      }
      if (scenario === "query_rate_limited") {
        expect(res.headers.get("retry-after")).toBe("9");
      }
      const after = await orderRow(orderNo!);
      expect(after.step_index).toBe(before.step_index);
      expect(after.state_version).toBe(before.state_version);
      expect(after.updated_at).toBe(before.updated_at);
    },
  );
});

describe("production query and worker guards", () => {
  beforeEach(async () => {
    await drainQueue();
  });

  it("blocks dangerous stored query scenarios with 42200 and an audit row", async () => {
    for (const scenario of DANGEROUS_SCENARIOS.filter((name) =>
      name.startsWith("query_"),
    )) {
      const { orderNo } = await createOrder("success");
      await globalSql(
        `UPDATE orders
         SET scenario = ?, scenario_params_json = ?
         WHERE order_no = ?`,
        scenario,
        JSON.stringify(
          scenario === "query_rate_limited"
            ? { retryAfterSeconds: 3 }
            : scenario === "query_server_error"
              ? { code: 50300 }
              : {},
        ),
        orderNo,
      );

      const requestId = newRequestId(`prod-query-${scenario}`);
      await withProductionDo(async () => {
        const res = await queryOrder(orderNo!, {
          requestId,
          workerEnv: env,
        });
        expect(res.status).toBe(422);
        expect((await jsonBody(res)).code).toBe(42200);
      });

      const row = await orderRow(orderNo!);
      expect(row.step_index).toBe(0);
      expect(row.state_version).toBe(0);
      const audits = await globalSql<{ action: string }>(
        `SELECT action FROM admin_actions WHERE request_id = ?`,
        requestId,
      );
      expect(audits[0]?.action).toBe("scenario_guard_rejected");
    }
  });

  it("allows safe query scenarios in production", async () => {
    const queryScenarios = PRODUCTION_ALLOWED_SCENARIOS.filter((name) =>
      name.startsWith("query_"),
    );
    for (const scenario of queryScenarios) {
      const params = scenario.startsWith("pending_")
        ? { pending_queries: 1 }
        : {};
      const { orderNo } = await createOrder(scenario, params);
      await withProductionDo(async () => {
        const res = await queryOrder(orderNo!, { workerEnv: env });
        expect(res.status).not.toBe(422);
        const body = await jsonBody(res);
        expect(body.code).not.toBe(42200);
      });
    }
  });

  it("rejects dangerous JSON body scenario injection before forwarding and audits without body values", async () => {
    await setQueue([{ scenario: "manual" }]);
    const requestId = newRequestId("worker-body-guard");
    const cdk = uniqueCdk();
    const secret = "sess-t4-worker-guard-secret";
    const email = "worker-guard@example.com";

    const res = await callWorker(
      postJson(
        DIRECT_PATH,
        {
          ...validBody({ cardKey: cdk }),
          email,
          scenario: "create_rate_limited",
          params: { delayMs: 100 },
        },
        {
          "x-api-key": PROD_API_KEY,
          "x-request-id": requestId,
        },
      ),
      productionWorkerEnv(),
    );

    expect(res.status).toBe(422);
    expect((await jsonBody(res)).code).toBe(42200);

    const queue = await globalSql<{ next_scenario_queue: string }>(
      `SELECT next_scenario_queue FROM mock_config WHERE id = 1`,
    );
    expect(JSON.parse(queue[0]!.next_scenario_queue)).toHaveLength(1);

    const audits = await globalSql<Record<string, unknown>>(
      `SELECT * FROM admin_actions WHERE request_id = ?`,
      requestId,
    );
    expect(audits).toHaveLength(1);
    const auditText = JSON.stringify(audits[0]);
    expect(auditText).not.toContain(cdk);
    expect(auditText).not.toContain(secret);
    expect(auditText).not.toContain(email);
    expect(auditText).not.toContain("create_rate_limited");

    const logs = await globalSql<Record<string, unknown>>(
      `SELECT * FROM request_logs WHERE request_id = ?`,
      requestId,
    );
    expect(logs).toHaveLength(1);
    expect(JSON.stringify(logs[0])).not.toContain(cdk);
    expect(JSON.stringify(logs[0])).not.toContain(secret);
    expect(JSON.stringify(logs[0])).not.toContain(email);
  });

  it("rejects dangerous delay parameters without a scenario name", async () => {
    const requestId = newRequestId("worker-delay-guard");
    const res = await callWorker(
      postJson(
        DIRECT_PATH,
        {
          ...validBody(),
          scenario: "success",
          params: { delay_ms: 50 },
        },
        {
          "x-api-key": PROD_API_KEY,
          "x-request-id": requestId,
        },
      ),
      productionWorkerEnv(),
    );
    expect(res.status).toBe(422);
    expect((await jsonBody(res)).code).toBe(42200);
    const audits = await globalSql(
      `SELECT COUNT(*) AS n FROM admin_actions WHERE request_id = ?`,
      requestId,
    );
    expect(Number(audits[0]!.n)).toBe(1);
  });

  it("leaves malformed JSON to the DO validator without body inspection errors", async () => {
    const requestId = newRequestId("worker-malformed-json");
    const request = new Request(
      `https://merchant-mock.test${DIRECT_PATH}`,
      {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "x-api-key": PROD_API_KEY,
          "x-request-id": requestId,
        },
        body: "{not-json",
      },
    );

    const res = await callWorker(request, productionWorkerEnv());
    expect(res.status).toBe(422);
    expect((await jsonBody(res)).code).toBe(42200);
  });
});

describe("pure query evaluator", () => {
  const order = {
    orderNo: "00000000-0000-4000-8000-0123456789ab",
    status: "pending",
    paymentConfirmed: 0,
    verificationState: null,
    verificationReason: null,
    failureReason: null,
    finishedAt: null,
    manualOverride: 0,
  };

  it("returns a state patch and response overrides", () => {
    const success = evaluateScenario(
      order,
      "success",
      0,
      {},
      { ENVIRONMENT: "local" } as Env,
      "2026-01-01T00:00:00.000Z",
    );
    expect(success.kind).toBe("advance");
    if (success.kind === "advance") {
      expect(success.patch.status).toBe("success");
      expect(success.patch.paymentConfirmed).toBe(true);
      expect(success.patch.finishedAt).toBe("2026-01-01T00:00:00.000Z");
    }

    const wrong = evaluateScenario(
      order,
      "query_wrong_order_no",
      0,
      {},
      { ENVIRONMENT: "local" } as Env,
    );
    expect(wrong.kind).toBe("advance");
    if (wrong.kind === "advance") {
      expect(wrong.displayOverrides?.order_no).toBe(FIXED_WRONG_ORDER_NO);
    }
  });

  it("does not advance omitted and fault evaluations", () => {
    const omitted = evaluateScenario(
      order,
      "query_missing_in_batch",
      0,
      {},
      { ENVIRONMENT: "local" } as Env,
    );
    expect(omitted.kind).toBe("omit");

    const fault = evaluateScenario(
      order,
      "query_rate_limited",
      0,
      { retryAfterSeconds: 4 },
      { ENVIRONMENT: "local" } as Env,
    );
    expect(fault.kind).toBe("fault");
    if (fault.kind === "fault") {
      expect(fault.code).toBe(42902);
      expect(fault.headers?.["retry-after"]).toBe("4");
    }
  });

  it("freezes automated transitions when manual_override is set", () => {
    const result = evaluateScenario(
      { ...order, manualOverride: 1, status: "pending_verification" },
      "pending_then_success",
      5,
      { pendingQueries: 1 },
      { ENVIRONMENT: "local" } as Env,
    );
    expect(result.kind).toBe("advance");
    if (result.kind === "advance") {
      expect(result.patch.status).toBeUndefined();
      expect(result.patch.paymentConfirmed).toBeUndefined();
    }
  });

  it("covers parameter normalization, aliases and strict scalar branches", () => {
    expect(validateScenarioParams("success", null)).toEqual({});
    expect(validateScenarioParams("success", undefined)).toEqual({});
    expect(() => validateScenarioParams("success", [])).toThrow();
    expect(() => validateScenarioParams("missing", {})).toThrow();
    expect(
      validateScenarioParams("pending_then_success", {
        pending_queries: undefined,
      }),
    ).toEqual({});
    expect(
      validateScenarioParams("create_rate_limited", {
        retry_after_seconds: 12,
      }),
    ).toEqual({ retryAfterSeconds: 12 });
    expect(
      validateScenarioParams("create_timeout_after_commit", {
        delay_seconds: 2,
        disconnect: true,
      }),
    ).toEqual({ delayMs: 2000, disconnect: true });
    expect(() =>
      validateScenarioParams("create_session_expired", { code: 40902 }),
    ).toThrow();
    expect(() =>
      validateScenarioParams("create_timeout_before_commit", {
        disconnect: "yes",
      }),
    ).toThrow();
    expect(() =>
      validateScenarioParams("verification_unknown_state", {
        variant: "x".repeat(101),
      }),
    ).toThrow();
    expect(() =>
      validateScenarioParams("verification_unknown_state", {
        variant: "unrecognized",
      }),
    ).toThrow();
    expect(() =>
      validateScenarioParams("create_rate_limited", { code: 42903 }),
    ).toThrow();
  });

  it("detects only dangerous top-level scenario/parameter injection shapes", () => {
    expect(hasDangerousRequestInjection(null)).toBe(false);
    expect(hasDangerousRequestInjection("not-an-object")).toBe(false);
    expect(hasDangerousRequestInjection({ scenario: "success" })).toBe(
      false,
    );
    expect(
      hasDangerousRequestInjection({
        scenario: "CREATE_RATE_LIMITED",
      }),
    ).toBe(true);
    expect(
      hasDangerousRequestInjection({ params: null }),
    ).toBe(false);
    expect(
      hasDangerousRequestInjection({
        params: { "delay-ms": 1 },
      }),
    ).toBe(true);
    expect(
      hasDangerousRequestInjection({
        scenario: "success",
        params: { code: 40008, pending_queries: 2 },
      }),
    ).toBe(false);
  });

  it("selects manual, queue, CDK marker and default sources", () => {
    const queue = [{ scenario: "success", params: {} }];
    const manual = selectCreateScenario({
      queue,
      cardKey: uniqueCdk(),
      defaultScenario: "pending",
      manualOverride: true,
    });
    expect(manual.selection).toMatchObject({
      name: "manual",
      source: "manual",
    });
    expect(manual.remainingQueue).toEqual(queue);

    const queued = selectCreateScenario({
      queue,
      cardKey: uniqueCdk(),
      defaultScenario: "pending",
    });
    expect(queued.selection).toMatchObject({
      name: "success",
      source: "queue",
    });
    expect(queued.remainingQueue).toEqual([]);

    const cdk = selectCreateScenario({
      queue: [],
      cardKey: "PRO5-MOCK-SUCCESS-0001",
      defaultScenario: "pending",
    });
    expect(cdk.selection).toMatchObject({
      name: "success",
      source: "cdk",
    });

    const fallback = selectCreateScenario({
      queue: [],
      cardKey: uniqueCdk(),
      defaultScenario: "manual",
    });
    expect(fallback.selection).toMatchObject({
      name: "manual",
      source: "default",
    });
  });

  it("builds protocol, timeout, forbidden and ordinary create outcomes", () => {
    const local = { ENVIRONMENT: "local" } as Env;
    const production = { ENVIRONMENT: "production" } as Env;
    const selection = (
      name: string,
      params: Record<string, unknown> = {},
    ) => ({
      name,
      params,
      source: "queue" as const,
    });

    const missingCode = createScenarioOutcome(
      selection("create_protocol_invalid", { variant: "missing_code" }),
      local,
    );
    expect(missingCode).toMatchObject({ status: 200, code: 0 });
    expect(missingCode.kind).toBe("error");
    if (missingCode.kind === "error") {
      expect(missingCode.rawBody).toContain("message");
      expect(missingCode.rawBody).toContain('"data":null');
    }

    const emptyData = createScenarioOutcome(
      selection("create_protocol_invalid", { variant: "empty_data" }),
      local,
    );
    expect(emptyData).toMatchObject({ status: 200, code: 0 });
    expect(emptyData.kind).toBe("error");
    if (emptyData.kind === "error") {
      expect(emptyData.rawBody).toContain('"data":null');
      expect(emptyData.rawBody).not.toContain('"code":42200');
    }

    const malformed = createScenarioOutcome(
      selection("create_protocol_invalid"),
      local,
    );
    expect(malformed).toMatchObject({ status: 422, code: 42200 });
    expect(malformed.kind).toBe("error");
    if (malformed.kind === "error") {
      expect(malformed.rawBody).toContain('"data":');
    }

    const before = createScenarioOutcome(
      selection("create_timeout_before_commit", {
        code: 50300,
        delaySeconds: 2,
        disconnect: true,
      }),
      local,
    );
    expect(before).toMatchObject({
      status: 503,
      code: 50300,
      delayMs: 2000,
      delayAfterCommit: false,
    });

    const after = createScenarioOutcome(
      selection("create_timeout_after_commit"),
      local,
    );
    expect(after).toMatchObject({
      status: 500,
      code: 50001,
      delayMs: 0,
      delayAfterCommit: true,
    });

    const forbidden = createScenarioOutcome(
      selection("create_rate_limited", { retryAfterSeconds: 3 }),
      production,
    );
    expect(forbidden).toMatchObject({ status: 422, code: 42200 });
    expect(forbidden.kind).toBe("error");
    if (forbidden.kind === "error") {
      expect(forbidden.reason).toBe("forbidden");
    }

    const invalid = createScenarioOutcome(
      selection("create_session_expired", { code: 40902 }),
      local,
    );
    expect(invalid).toMatchObject({ status: 422, code: 42200 });

    const rejected = createScenarioOutcome(
      selection("create_session_expired", { code: 40008 }),
      local,
    );
    expect(rejected).toMatchObject({ status: 400, code: 40008 });

    const accepted = createScenarioOutcome(selection("success"), local);
    expect(accepted.kind).toBe("accept");
  });

  it("covers query fault defaults, short fingerprints and create-only fallback", () => {
    const local = { ENVIRONMENT: "local" } as Env;
    const server = evaluateScenario(
      order,
      "query_server_error",
      0,
      { code: 50300 },
      local,
    );
    expect(server.kind).toBe("fault");
    if (server.kind === "fault") {
      expect(server.status).toBe(503);
      expect(server.code).toBe(50300);
    }

    const timeout = evaluateScenario(
      order,
      "query_timeout",
      0,
      { delaySeconds: 1 },
      local,
    );
    expect(timeout).toMatchObject({
      kind: "fault",
      status: 500,
      code: 50001,
      delayMs: 1000,
    });

    const fingerprinted = evaluateScenario(
      { ...order, orderNo: "abc" },
      "pending_then_failed",
      1,
      {},
      local,
    );
    expect(fingerprinted.kind).toBe("advance");
    if (fingerprinted.kind === "advance") {
      expect(fingerprinted.patch.failureReason).toMatch(
        /^upstream_failed:unclassified:[0-9a-f]{12}$/,
      );
    }

    const createOnly = evaluateScenario(
      order,
      "create_session_expired",
      0,
      {},
      local,
    );
    expect(createOnly).toEqual({
      kind: "advance",
      patch: {},
      displayOverrides: undefined,
      extraDisplayOverrides: undefined,
    });

    const invalidQuery = evaluateScenario(
      order,
      "query_rate_limited",
      0,
      { unknown: true },
      local,
    );
    expect(invalidQuery).toMatchObject({
      kind: "error",
      status: 422,
      code: 42200,
    });
  });
});
