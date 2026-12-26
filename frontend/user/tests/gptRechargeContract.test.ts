/**
 * 契约黄金用例：夹具字段名逐字照抄最终 Ruling（snake_case），不使用自造字段。
 * 覆盖：plans 从 data.data.plans 解包；订单摘要字段解析 / 缺失容错；空 allowed_actions
 * 不渲染任何动作；challenge / recovery-code / change-account 空体；previewGrant={ref,challenge_id}、
 * confirmGrant={challenge_id}；失败注入可见错误、可重试。无 sleep、无顺序依赖。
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
  allowed_actions: ['issue_recovery_code', 'preview_grant', 'confirm_grant', 'change_account', 'recheck'],
  contact_masked: '138****0000',
  target_masked: 'acc***',
}

/** POST .../challenge → data = { challenge_id, order_id, access_version, attempt_no, expires_at } */
const CHALLENGE_FIXTURE = {
  challenge_id: 'ch-9f2c01',
  order_id: 77,
  access_version: 3,
  attempt_no: 1,
  expires_at: '2026-12-25T09:00:00Z',
}

/** POST .../preview-grant → data = { email_masked, account_masked } */
const PREVIEW_FIXTURE = {
  email_masked: 'a***@example.com',
  account_masked: 'acc***-masked',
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

test('API: recovery-code / challenge / change-account 均为空体，preview/confirm 携带契约字段', async () => {
  const { api, calls } = makeApiHttp({ postData: { ...CHALLENGE_FIXTURE } })
  await api.issueRecoveryCode('RGP-1')
  await api.challenge('RGP-1')
  await api.changeAccount('RGP-1')
  await api.previewGrant('RGP-1', { ref: 'auth-ref-abc', challenge_id: 'ch-9f2c01' })
  await api.confirmGrant('RGP-1', { challenge_id: 'ch-9f2c01' })

  const byPath = Object.fromEntries(
    calls.filter((c) => c.path !== '/gpt-recharge/browser').map((c) => [c.path, c]),
  )
  assert.deepEqual(byPath['/gpt-recharge/orders/RGP-1/recovery-code'].body, {})
  assert.deepEqual(byPath['/gpt-recharge/orders/RGP-1/challenge'].body, {})
  assert.deepEqual(byPath['/gpt-recharge/orders/RGP-1/change-account'].body, {})
  assert.deepEqual(byPath['/gpt-recharge/orders/RGP-1/preview-grant'].body, {
    ref: 'auth-ref-abc',
    challenge_id: 'ch-9f2c01',
  })
  assert.deepEqual(byPath['/gpt-recharge/orders/RGP-1/confirm-grant'].body, {
    challenge_id: 'ch-9f2c01',
  })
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
  await api.createOrder({ sku_id: 101, contact: '138****0000' }, 'idem-key-1')
  const order = calls.find((c) => c.path === '/gpt-recharge/orders')
  assert.ok(order)
  assert.equal(order.headers['Idempotency-Key'], 'idem-key-1')
  assert.equal(order.headers['X-CSRF-Token'], 'csrf-contract')
  assert.deepEqual(order.body, { sku_id: 101, contact: '138****0000' })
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
    async post(path, body) {
      calls.push({ method: 'POST', path, body, headers: {} })
      if (path === '/gpt-recharge/browser') return { data: { data: { csrf_token: 'csrf-order' } } }
      if (opts.postError && path.includes(opts.postError.onPath)) throw opts.postError.error
      // 允许传函数：需要按调用次序返回不同响应（如重签后换挑战 ID）；
      // 函数返回 Error 实例时按请求失败抛出（模拟 400 挑战失效）。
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

test('动作词表: 空 allowed_actions 时六个动作全部不被允许', async () => {
  const { store } = makeOrderStore({
    orderData: { ...ORDER_FIXTURE, allowed_actions: [] },
  })
  store.init()
  await tick()
  for (const action of RECHARGE_ACTIONS) assert.equal(store.can(action), false, action)
})

test('授权链: 进入待授权态先 challenge 空体取 challenge_id，预览带 ref，确认带 challenge_id', async () => {
  const { store, calls } = makeOrderStore({
    orderData: ORDER_FIXTURE,
    postDataByPath: {
      challenge: CHALLENGE_FIXTURE,
      'preview-grant': PREVIEW_FIXTURE,
      'confirm-grant': { confirmed: true },
      'change-account': { submitted: true },
    },
  })
  store.init()
  await tick()

  // 进入待授权态即预签挑战
  const challengeCall = calls.find((c) => c.path.endsWith('/challenge'))
  assert.ok(challengeCall, '应已调用 challenge')
  assert.deepEqual(challengeCall.body, {})
  assert.equal(store.challengeId.value, 'ch-9f2c01')

  // 预览：必须携带授权引用 ref 与本次 challenge_id（缺陷 20：预览与挑战严格绑定）
  store.grantRef.value = 'auth-ref-abc'
  await store.handlePreviewGrant()
  const previewCall = calls.find((c) => c.path.endsWith('/preview-grant'))
  assert.ok(previewCall)
  assert.deepEqual(previewCall.body, { ref: 'auth-ref-abc', challenge_id: 'ch-9f2c01' })
  assert.equal(store.grantTarget.value, 'acc***-masked')

  // 确认：必须携带本次 challenge_id
  await store.handleConfirmGrant()
  const confirmCall = calls.find((c) => c.path.endsWith('/confirm-grant'))
  assert.ok(confirmCall)
  assert.deepEqual(confirmCall.body, { challenge_id: 'ch-9f2c01' })
})

test('缺陷20: 重签后预览必须携带新挑战 ID，不得复用旧挑战', async () => {
  let challengeCalls = 0
  const { store, calls } = makeOrderStore({
    orderData: ORDER_FIXTURE,
    postDataByPath: {
      // 首次挑战 ch-9f2c01；重签挑战换成 ch-late-02（新代次）。
      challenge: () => {
        challengeCalls += 1
        return challengeCalls === 1
          ? CHALLENGE_FIXTURE
          : { ...CHALLENGE_FIXTURE, challenge_id: 'ch-late-02', attempt_no: 2 }
      },
      'preview-grant': PREVIEW_FIXTURE,
    },
  })
  store.init()
  await tick()
  assert.equal(store.challengeId.value, 'ch-9f2c01')

  // 挑战失效（过期/撤销）：前端清空本地挑战，下一次预览必须重新签挑战。
  store.challengeId.value = ''
  store.grantRef.value = 'auth-ref-abc'
  await store.handlePreviewGrant()
  assert.equal(challengeCalls, 2, '缺少挑战时必须重新签发')
  assert.equal(store.challengeId.value, 'ch-late-02')

  const previews = calls.filter((c) => c.path.endsWith('/preview-grant'))
  assert.equal(previews.length, 1)
  assert.equal(
    (previews[0].body as { challenge_id: string }).challenge_id,
    'ch-late-02',
    '预览必须携带重签后的挑战 ID，不得复用旧挑战',
  )
})

test('缺陷20: 预览失败必须丢弃本地挑战，下次重新签发而不是复用失效 ID', async () => {
  let previewCalls = 0
  const { store } = makeOrderStore({
    orderData: ORDER_FIXTURE,
    postDataByPath: {
      challenge: CHALLENGE_FIXTURE,
      'preview-grant': () => {
        previewCalls += 1
        return previewCalls === 1 ? new Error('challenge invalid') : PREVIEW_FIXTURE
      },
    },
  })
  store.init()
  await tick()
  const firstChallenge = store.challengeId.value
  assert.equal(firstChallenge, 'ch-9f2c01')

  store.grantRef.value = 'auth-ref-abc'
  await store.handlePreviewGrant()
  assert.equal(store.grantError.value.length > 0, true, '失败必须可见')
  assert.equal(store.challengeId.value, '', '失效挑战必须被丢弃')

  // 重试：必须重新签发挑战后成功。
  await store.handlePreviewGrant()
  assert.equal(store.challengeId.value, 'ch-9f2c01')
  assert.equal(store.grantTarget.value, 'acc***-masked')
})

test('授权链: 授权引用为空时不发预览请求，错误可见', async () => {
  const { store, calls } = makeOrderStore({
    orderData: ORDER_FIXTURE,
    postDataByPath: { challenge: CHALLENGE_FIXTURE },
  })
  store.init()
  await tick()
  store.grantRef.value = '   '
  await store.handlePreviewGrant()
  assert.equal(calls.filter((c) => c.path.endsWith('/preview-grant')).length, 0)
  assert.ok(store.grantError.value.length > 0)
})

test('授权链: challenge 失败可见错误；刷新后重试成功', async () => {
  let challengeAttempts = 0
  const calls: RecordedCall[] = []
  const http: RechargeHttp = {
    async get(path) {
      calls.push({ method: 'GET', path, body: undefined, headers: {} })
      return { data: { data: ORDER_FIXTURE } }
    },
    async post(path, body) {
      calls.push({ method: 'POST', path, body, headers: {} })
      if (path === '/gpt-recharge/browser') return { data: { data: { csrf_token: 'csrf-order' } } }
      if (path.endsWith('/challenge')) {
        challengeAttempts += 1
        if (challengeAttempts === 1) throw { status: 500, message: 'challenge failed' }
        return { data: { data: CHALLENGE_FIXTURE } }
      }
      return { data: { data: {} } }
    },
  }
  const api = createGptRechargeAPI(http)
  const store = useRechargeOrder({
    api,
    t: (k: string) => k,
    query: { biz_type: 'gpt_recharge', order_no: ORDER_FIXTURE.order_no },
    params: {},
    timers: {
      setInterval: () => 1 as unknown as ReturnType<typeof setInterval>,
      clearInterval: () => undefined,
    },
  })

  store.init()
  await tick()
  assert.ok(store.grantError.value.length > 0)
  assert.equal(store.challengeId.value, '')

  // 重试：再次预签挑战成功
  const ok = await store.ensureChallenge()
  assert.equal(ok, true)
  assert.equal(store.challengeId.value, 'ch-9f2c01')
})

test('授权链: 后端未返回 confirmed=true 时不重置本地态，错误可见', async () => {
  const { store, calls } = makeOrderStore({
    orderData: ORDER_FIXTURE,
    postDataByPath: {
      challenge: CHALLENGE_FIXTURE,
      'preview-grant': PREVIEW_FIXTURE,
      'confirm-grant': { confirmed: false },
    },
  })
  store.init()
  await tick()
  store.grantRef.value = 'ref-1'
  await store.handlePreviewGrant()
  await store.handleConfirmGrant()
  assert.ok(store.grantError.value.length > 0)
  assert.equal(store.grantTarget.value, 'acc***-masked')
  assert.equal(calls.filter((c) => c.path.endsWith('/confirm-grant')).length, 1)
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
