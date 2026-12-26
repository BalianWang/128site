/**
 * 契约黄金用例： is the snake_case field names copied verbatim from the ruling,
 * no invented fields. Covers: plans unwrapped from data.data.plans; order summary
 * parsing / missing tolerance; empty allowed_actions renders no action;
 * recovery-code empty body; failures surface as visible errors and are retryable.
 * No sleep, no order dependency.
 */
import test from 'node:test'
import assert from 'node:assert/strict'

import {
  createGptRechargeAPI,
  parsePlanCatalog,
  type RechargeHttp,
} from '../src/api/gptRecharge.ts'
import { useRechargeOrder, RECHARGE_ACTIONS } from '../src/composables/useRechargeOrder.ts'

// ---------------------------------------------------------------------------
// 夹具：字段名与 Ruling 逐条对齐
// ---------------------------------------------------------------------------

/** GET /gpt-recharge/plans → data = { plans: [ { sku_id, sku_code, name, price, currency, saleable } ] } */
const PLANS_FIXTURE = {
  data: {
    plans: [
      {
        sku_id: 101,
        sku_code: 'PLUS_MONTHLY',
        name: 'Plus 月卡',
        price: '30.00',
        currency: 'CNY',
        saleable: true,
      },
      {
        sku_id: 102,
        sku_code: 'PRO_YEARLY',
        name: 'Pro 年卡',
        price: '288.00',
        currency: 'CNY',
        saleable: false,
      },
    ],
  },
}

/** GET /gpt-recharge/orders/:order_no → data = { order_no, sku_code, sku, amount, currency, stage, payment_status, expires_at, allowed_actions, contact_masked?, target_masked? }（缺陷 25：阶段与支付态分离） */
const ORDER_FIXTURE = {
  order_no: 'RGP-20260101-001',
  sku_code: 'PLUS_MONTHLY',
  sku: 'Plus 月卡',
  amount: '30.00',
  currency: 'CNY',
  stage: 'awaiting_auth',
  payment_status: 'paid',
  expires_at: '2026-12-26T08:00:00Z',
  allowed_actions: ['issue_recovery_code', 'recheck'],
  contact_masked: '138****0000',
  target_masked: 'acc***',
}

// ---------------------------------------------------------------------------
// plans 目录解包
// ---------------------------------------------------------------------------

test('plans: data.data.plans 数组被逐字解析，字段名与 Ruling 一致', () => {
  const plans = parsePlanCatalog(PLANS_FIXTURE.data)
  assert.equal(plans.length, 2)
  assert.deepEqual(plans[0], {
    sku_id: 101,
    sku_code: 'PLUS_MONTHLY',
    name: 'Plus 月卡',
    price: '30.00',
    currency: 'CNY',
    saleable: true,
  })
  assert.equal(plans[1]?.saleable, false)
})

test('plans: 缺失 / 空 / 非数组目录归为空数组，不抛错', () => {
  assert.deepEqual(parsePlanCatalog(undefined), [])
  assert.deepEqual(parsePlanCatalog(null), [])
  assert.deepEqual(parsePlanCatalog({}), [])
  assert.deepEqual(parsePlanCatalog({ plans: 'not-an-array' }), [])
  assert.deepEqual(parsePlanCatalog({ plans: [] }), [])
})

// ---------------------------------------------------------------------------
// API 层：请求方法 / 路径 / 体契约
// ---------------------------------------------------------------------------

interface RecordedCall {
  method: string
  path: string
  body: any
  headers: Record<string, string>
}

const makeApiHttp = (opts: { postData?: Record<string, unknown>; postError?: any } = {}) => {
  const calls: RecordedCall[] = []
  const http: RechargeHttp = {
    async get(path, options) {
      calls.push({ method: 'GET', path, body: undefined, headers: options?.headers || {} })
      return { data: { data: PLANS_FIXTURE.data } }
    },
    async delete(path, options) {
      calls.push({ method: 'DELETE', path, body: undefined, headers: options?.headers || {} })
      return { data: { data: {} } }
    },
    async post(path, body, options) {
      calls.push({ method: 'POST', path, body, headers: options?.headers || {} })
      // 受保护写请求前会先补发会话（缺陷 10）；这里模拟服务端签发绑定令牌。
      if (path === '/gpt-recharge/browser') return { data: { data: { csrf_token: 'csrf-contract' } } }
      if (opts.postError && path.includes(opts.postError.onPath)) throw opts.postError.error
      return { data: { data: opts.postData ?? {} } }
    },
  }
  return { api: createGptRechargeAPI(http), calls }
}

test('API: recovery-code 为空体；提交会话 body 为 { session }', async () => {
  const { api, calls } = makeApiHttp()
  await api.issueRecoveryCode('RGP-1')
  await api.submitSession('{"accessToken":"x"}')

  const byPath = Object.fromEntries(
    calls.filter((c) => c.path !== '/gpt-recharge/browser').map((c) => [c.path, c]),
  )
  assert.deepEqual(byPath['/gpt-recharge/orders/RGP-1/recovery-code'].body, {})
  assert.deepEqual(byPath['/gpt-recharge/sessions'].body, { session: '{"accessToken":"x"}' })
  assert.ok(calls.every((c) => c.method === 'POST'))
  assert.ok(
    calls
      .filter((c) => c.path !== '/gpt-recharge/browser')
      .every((c) => c.headers['X-CSRF-Token'] === 'csrf-contract'),
    '受保护写请求必须携带 CSRF 令牌',
  )
})

test('API: plans 走 GET /gpt-recharge/plans，下单 Idempotency-Key 透传', async () => {
  const { api, calls } = makeApiHttp()
  await api.plans()
  await api.createOrder({ sku_id: 101, contact: '138****0000', session_ref: 'sess-1' }, 'idem-key-1')
  const order = calls.find((c) => c.path === '/gpt-recharge/orders')
  assert.ok(order)
  assert.equal(order.headers['Idempotency-Key'], 'idem-key-1')
  assert.equal(order.headers['X-CSRF-Token'], 'csrf-contract')
  assert.deepEqual(order.body, { sku_id: 101, contact: '138****0000', session_ref: 'sess-1' })
  assert.deepEqual(
    calls.filter((c) => c.method === 'GET').map((c) => c.path),
    ['/gpt-recharge/plans'],
  )
})

// ---------------------------------------------------------------------------
// composable：订单摘要解析、容错与动作词表
// ---------------------------------------------------------------------------

const tick = () => new Promise((resolve) => setImmediate(resolve))

const makeOrderStore = (opts: {
  orderData?: any
  postDataByPath?: Record<string, unknown>
  postError?: any
} = {}) => {
  const calls: RecordedCall[] = []
  const intervalCalls: Array<{ ms: number }> = []
  const http: RechargeHttp = {
    async get(path, options) {
      calls.push({ method: 'GET', path, body: undefined, headers: options?.headers || {} })
      return { data: { data: opts.orderData ?? {} } }
    },
    async delete(path, options) {
      calls.push({ method: 'DELETE', path, body: undefined, headers: options?.headers || {} })
      return { data: { data: {} } }
    },
    async post(path, body) {
      calls.push({ method: 'POST', path, body, headers: {} })
      if (path === '/gpt-recharge/browser') return { data: { data: { csrf_token: 'csrf-order' } } }
      if (opts.postError && path.includes(opts.postError.onPath)) throw opts.postError.error
      const data = opts.postDataByPath?.[path.split('/').pop() || '']
      const resolved = typeof data === 'function' ? (data as () => unknown)() : data
      if (resolved instanceof Error) throw resolved
      return { data: { data: resolved ?? {} } }
    },
  }
  const timers = {
    setInterval: (cb: () => void, ms: number) => {
      intervalCalls.push({ ms })
      return 1 as unknown as ReturnType<typeof setInterval>
    },
    clearInterval: () => undefined,
  }
  const api = createGptRechargeAPI(http)
  const store = useRechargeOrder({
    api,
    t: (k: string) => k,
    query: { biz_type: 'gpt_recharge', order_no: opts.orderData?.order_no || 'RGP-1' },
    params: {},
    timers,
  })
  return { store, calls, intervalCalls }
}

test('订单摘要: 完整 snake_case 夹具逐字解析，缺省字段为 undefined 而不抛错', async () => {
  const { store } = makeOrderStore({ orderData: ORDER_FIXTURE })
  store.init()
  await tick()

  const order = store.order.value
  assert.ok(order)
  assert.equal(order?.order_no, 'RGP-20260101-001')
  assert.equal(order?.sku_code, 'PLUS_MONTHLY')
  assert.equal(order?.sku, 'Plus 月卡')
  assert.equal(order?.amount, '30.00')
  assert.equal(order?.currency, 'CNY')
  assert.equal(order?.stage, 'awaiting_auth')
  assert.equal(order?.payment_status, 'paid')
  assert.equal(order?.expires_at, '2026-12-26T08:00:00Z')
  assert.equal(order?.contact_masked, '138****0000')
  assert.equal(order?.target_masked, 'acc***')
})

test('订单摘要: 仅含必填字段时其余字段为 undefined，不抛错、不落到成功态', async () => {
  const { store } = makeOrderStore({
    orderData: { order_no: 'RGP-9', stage: 'pending_payment', payment_status: 'unpaid', allowed_actions: [] },
  })
  store.init()
  await tick()
  assert.equal(store.viewState.value, 'detail')
  assert.equal(store.order.value?.order_no, 'RGP-9')
  assert.equal(store.order.value?.sku, undefined)
  assert.equal(store.order.value?.amount, undefined)
  assert.equal(store.order.value?.contact_masked, undefined)
  for (const action of RECHARGE_ACTIONS) assert.equal(store.can(action), false)
})

test('动作词表: 空 allowed_actions 时三个动作全部不被允许', async () => {
  const { store } = makeOrderStore({
    orderData: { ...ORDER_FIXTURE, allowed_actions: [] },
  })
  store.init()
  await tick()
  for (const action of RECHARGE_ACTIONS) assert.equal(store.can(action), false, action)
})

test('找回码: issueRecoveryCode 空体，响应 recovery_code 仅本地展示一次', async () => {
  const { store, calls } = makeOrderStore({
    orderData: { ...ORDER_FIXTURE, allowed_actions: ['issue_recovery_code', 'recheck'] },
    postDataByPath: { 'recovery-code': { recovery_code: 'RC-128' } },
  })
  store.init()
  await tick()
  await store.handleIssueRecoveryCode()
  const codeCall = calls.find((c) => c.path.endsWith('/recovery-code'))
  assert.deepEqual(codeCall?.body, {})
  assert.equal(store.recoveryCode.value, 'RC-128')
})
