import test from 'node:test'
import assert from 'node:assert/strict'
import { existsSync, readFileSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

import {
  buyerPayment,
  buyerStage,
  normalizeRechargePayment,
  normalizeRechargeStage,
  isGptRechargeBizType,
  resolveRechargeLookup,
  rechargeIntentFingerprint,
  resolveCheckoutRequestKey,
  isTerminalRechargeStatus,
  GPT_RECHARGE_BIZ_TYPE,
  WALLET_RECHARGE_BIZ_TYPE,
} from '../src/utils/rechargeStage.ts'
import { createGptRechargeAPI, type RechargeHttp, type RechargeHttpOptions } from '../src/api/gptRecharge.ts'
import { useRechargeOrder } from '../src/composables/useRechargeOrder.ts'

const srcRoot = fileURLToPath(new URL('../src', import.meta.url))

// ---------------------------------------------------------------------------
// 纯函数：充值阶段聚合
// ---------------------------------------------------------------------------

const stageCases: Array<[string, string]> = [
  ['pending_payment', 'pending_payment'],
  ['awaiting_auth', 'awaiting_auth'],
  ['queued', 'queued'],
  ['submitting', 'submitting'],
  ['processing', 'processing'],
  ['manual_review', 'manual_review'],
  ['refund_pending', 'refund_pending'],
  ['success', 'success'],
  ['closed', 'closed'],
  ['refunded', 'refunded'],
  ['unknown', 'unknown'],
]

test('阶段归一：服务端 stage 原样落地，越界或缺失一律 unknown，绝不落到 success', () => {
  for (const [stage, want] of stageCases) {
    assert.equal(normalizeRechargeStage(stage), want, `stage mismatch for ${stage}`)
    assert.equal(buyerStage(stage), `gptRecharge.stage.${want}`, `i18n key mismatch for ${stage}`)
  }
  // 服务端已经聚合过：父单原始状态（paid/completed）不是阶段键，必须降级为 unknown，
  // 而不是被前端二次翻译（缺陷 25 的根因就是这层二次翻译）。
  for (const notAStage of ['paid', 'completed', 'fulfilling', 'verification', 'succeeded', 'weird_status', '', '  ']) {
    assert.equal(normalizeRechargeStage(notAStage), 'unknown', `${notAStage} is not a stage key`)
    assert.notEqual(buyerStage(notAStage), 'gptRecharge.stage.success')
  }
})

test('支付态归一：unpaid / paid / refunded / canceled 独立表达，未知不猜已付', () => {
  const cases: Array<[string, string]> = [
    ['unpaid', 'unpaid'],
    ['paid', 'paid'],
    ['refunded', 'refunded'],
    ['canceled', 'canceled'],
    ['unknown', 'unknown'],
    ['weird_status', 'unknown'],
    ['', 'unknown'],
  ]
  for (const [raw, want] of cases) {
    assert.equal(normalizeRechargePayment(raw), want, `payment mismatch for ${raw}`)
    assert.equal(buyerPayment(raw), `gptRecharge.payment.${want}`)
  }
})

test('biz_type 分流：仅 gpt_recharge 进入充值链路，钱包 recharge 不得被误判', () => {
  assert.equal(GPT_RECHARGE_BIZ_TYPE, 'gpt_recharge')
  assert.equal(WALLET_RECHARGE_BIZ_TYPE, 'recharge')
  assert.equal(isGptRechargeBizType('gpt_recharge'), true)
  assert.equal(isGptRechargeBizType('recharge'), false)
  assert.equal(isGptRechargeBizType(''), false)
  assert.equal(isGptRechargeBizType(null), false)
  assert.equal(isGptRechargeBizType(undefined), false)
})

// ---------------------------------------------------------------------------
// 纯函数：回跳情形解析（无参数 / 带 biz_type+order_no / 跨设备找回）
// ---------------------------------------------------------------------------

test('回跳①：无任何参数时落到找回路径，不直查订单', () => {
  const lookup = resolveRechargeLookup({}, {})
  assert.equal(lookup.kind, 'recover')
  assert.equal(lookup.orderNo, '')
})

test('回跳②：带 biz_type=gpt_recharge 与 order_no 时直达该充值单', () => {
  const lookup = resolveRechargeLookup(
    { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    {},
  )
  assert.equal(lookup.kind, 'direct')
  assert.equal(lookup.orderNo, 'R2026001')
})

test('回跳②：路径参数 order_no 同样可直达', () => {
  const lookup = resolveRechargeLookup({}, { order_no: 'R2026002' })
  assert.equal(lookup.kind, 'direct')
  assert.equal(lookup.orderNo, 'R2026002')
})

test('回跳③：跨设备（无参数）走联系方式 + 找回码找回，不依赖 return_url 携带单号', () => {
  const lookup = resolveRechargeLookup({ biz_type: '', order_no: '' }, {})
  assert.equal(lookup.kind, 'recover')
  assert.equal(lookup.orderNo, '')
})

test('钱包 recharge 单号不得分流到充值直达', () => {
  const lookup = resolveRechargeLookup(
    { biz_type: 'recharge', order_no: 'WALLET-1' },
    {},
  )
  assert.equal(lookup.kind, 'recover')
  assert.equal(lookup.orderNo, '')
})

test('购买意图指纹：套餐或联系方式变化都必须换一个', () => {
  const base = rechargeIntentFingerprint('7', 'Buyer@Example.com')
  assert.equal(base, rechargeIntentFingerprint(7, ' buyer@example.com '))
  assert.notEqual(base, rechargeIntentFingerprint('8', 'buyer@example.com'))
  assert.notEqual(base, rechargeIntentFingerprint('7', 'other@example.com'))
  assert.notEqual(rechargeIntentFingerprint(null, 'buyer@example.com'), base)
})

test('下单请求键按意图复用：同意图双击沿用，换套餐/换联系各自新键，成功后不再复用', () => {
  let seq = 0
  const generate = () => {
    seq += 1
    return `key-${seq}`
  }
  const plusIntent = rechargeIntentFingerprint('7', 'buyer@example.com')

  const first = resolveCheckoutRequestKey(null, plusIntent, generate)
  assert.equal(first.requestKey, 'key-1')
  // 双击 / 网络重试：同一意图必须沿用同一个键，服务端才能回放同一张单、只占一次卡。
  const retry = resolveCheckoutRequestKey(first, plusIntent, generate)
  assert.equal(retry.requestKey, 'key-1')
  // 换联系方式：新意图必须换键，否则服务端按另一笔意图拒绝。
  const otherContactIntent = rechargeIntentFingerprint('7', 'other@example.com')
  const switched = resolveCheckoutRequestKey(retry, otherContactIntent, generate)
  assert.equal(switched.requestKey, 'key-2')
  // 换套餐同理。
  const otherPlanIntent = rechargeIntentFingerprint('8', 'other@example.com')
  assert.equal(resolveCheckoutRequestKey(switched, otherPlanIntent, generate).requestKey, 'key-3')
  // 下单成功后清空：再买同套餐同联系方式属于新订单，不得回放旧单。
  const again = resolveCheckoutRequestKey(null, otherPlanIntent, generate)
  assert.equal(again.requestKey, 'key-4')
})

// ---------------------------------------------------------------------------
// API 调用参数断言（伪传输记录方法 / 路径 / 凭据 / 头 / 体）
// ---------------------------------------------------------------------------

interface RecordedCall {
  method: string
  path: string
  credentials: string | undefined
  headers: Record<string, string>
  body: any
  /** 透传给 http.get 的完整 options（断言 plan 已被剥离时用）。 */
  options?: RechargeHttpOptions
}

interface FakeHttpOptions {
  orderData?: any
  /** 订单详情 GET 的失败脚本：设置后该端点抛错，用于"找回成功但详情拉不到"。 */
  orderError?: any
  recoverData?: any
  recoverError?: any
  /** 依次作用于写请求的失败脚本：每项为 undefined（成功）或待抛出的错误。 */
  writeFailures?: Array<Error | undefined>
  /** 浏览器会话令牌；缺省按调用序号签发，模拟服务端重签。 */
  csrfTokens?: string[]
  /** 发起支付接口 POST /gpt-recharge/orders/:order_no/pay 的响应 data。 */
  payData?: any
  /**
   * 按端点注入写失败（缺陷 N21）：传入的对象按引用读取，
   * 用例中途 delete 某个键即可模拟"重试时后端恢复"。
   */
  pathWriteErrors?: Record<string, any>
}

const makeFakeHttp = (opts: FakeHttpOptions = {}) => {
  const calls: RecordedCall[] = []
  let browserSessions = 0
  let writeAttempts = 0
  // browserSessions 已自增，故 scripted 取上一号、缺省令牌用当前会话序号。
  const issueToken = () => {
    const scripted = opts.csrfTokens?.[browserSessions - 1]
    return scripted ?? `csrf-token-${browserSessions}`
  }
  const http: RechargeHttp = {
    async get(path, options) {
      calls.push({
        method: 'GET',
        path,
        credentials: options?.credentials,
        headers: options?.headers || {},
        body: undefined,
        options,
      })
      if (opts.orderError && path.startsWith('/gpt-recharge/orders/')) {
        throw opts.orderError
      }
      return { data: { data: opts.orderData ?? {} } }
    },
    async delete(path, options) {
      calls.push({
        method: 'DELETE',
        path,
        credentials: options?.credentials,
        headers: options?.headers || {},
        body: undefined,
      })
      return { data: { data: {} } }
    },
    async post(path, body, options) {
      calls.push({
        method: 'POST',
        path,
        credentials: options?.credentials,
        headers: options?.headers || {},
        body,
      })
      if (path === '/gpt-recharge/browser') {
        browserSessions += 1
        return { data: { data: { csrf_token: issueToken() } } }
      }
      const failure = opts.writeFailures?.[writeAttempts]
      writeAttempts += 1
      if (failure) throw failure
      const pathFailure = opts.pathWriteErrors?.[path]
      if (pathFailure) throw pathFailure
      if (opts.recoverError && path === '/gpt-recharge/recover') throw opts.recoverError
      if (path === '/gpt-recharge/recover') return { data: { data: opts.recoverData ?? {} } }
      if (path.endsWith('/pay')) return { data: { data: opts.payData ?? {} } }
      if (path.endsWith('/recovery-code')) return { data: { data: { recovery_code: 'RC-128' } } }
      if (path === '/gpt-recharge/sessions') return { data: { data: { session_ref: 'sess-1', expires_at: '2026-12-26T09:00:00Z', email: 'a***@example.com', account_id: 'acc***', account: { email: 'a***@example.com', name: 'A', plan_type: 'free', plan_label: 'Free', subscription_status: 'none', check_status: 'ok', checked_at: '2026-12-26T08:55:00Z' } } } }
      return { data: { data: {} } }
    },
  }
  return { api: createGptRechargeAPI(http), calls }
}

test('API：读取充值单走 GET /gpt-recharge/orders/:order_no，携带同站凭据 Cookie', async () => {
  const { api, calls } = makeFakeHttp()
  await api.getOrder('R2026001')
  assert.equal(calls.length, 1)
  const call = calls[0]
  assert.equal(call.method, 'GET')
  assert.equal(call.path, '/gpt-recharge/orders/R2026001')
  assert.equal(call.credentials, 'same-origin')
})

test('API：下单 POST /gpt-recharge/orders，body 为 sku_id+contact+session_ref，Idempotency-Key 头透传请求键', async () => {
  const { api, calls } = makeFakeHttp()
  await api.createOrder(
    { sku_id: 'PLUS', contact: 'buyer@example.com', session_ref: 'sess-1' },
    'idem-key-001',
  )
  const writes = calls.filter((c) => c.path === '/gpt-recharge/orders')
  assert.equal(writes.length, 1)
  const call = writes[0]
  assert.equal(call.method, 'POST')
  assert.equal(call.path, '/gpt-recharge/orders')
  assert.deepEqual(call.body, { sku_id: 'PLUS', contact: 'buyer@example.com', session_ref: 'sess-1' })
  assert.equal(call.headers['Idempotency-Key'], 'idem-key-001')
  assert.equal(call.credentials, 'same-origin')
})

test('API：找回 POST /gpt-recharge/recover，body 为联系方式 + 一次性找回码', async () => {
  const { api, calls } = makeFakeHttp()
  await api.recover({ contact: 'buyer@example.com', code: 'recovery-code-128' })
  const writes = calls.filter((c) => c.path === '/gpt-recharge/recover')
  assert.equal(writes.length, 1)
  const call = writes[0]
  assert.equal(call.method, 'POST')
  assert.equal(call.path, '/gpt-recharge/recover')
  assert.deepEqual(call.body, { contact: 'buyer@example.com', code: 'recovery-code-128' })
  assert.equal(call.credentials, 'same-origin')
})

test('API：发起支付 POST /gpt-recharge/orders/:order_no/pay，不接收客户端金额或成功状态', async () => {
  const { api, calls } = makeFakeHttp()
  await api.pay('R2026001')
  const writes = calls.filter((c) => c.path === '/gpt-recharge/orders/R2026001/pay')
  assert.equal(writes.length, 1)
  const call = writes[0]
  assert.equal(call.method, 'POST')
  assert.equal(call.path, '/gpt-recharge/orders/R2026001/pay')
  assert.deepEqual(call.body, {})
  assert.equal(call.credentials, 'same-origin')
})

test('API：套餐列表与浏览器凭证建立的方法/路径/凭据', async () => {
  const { api, calls } = makeFakeHttp()
  await api.plans()
  await api.establishBrowser()
  assert.equal(calls.length, 2)
  assert.deepEqual(calls.map((c) => `${c.method} ${c.path}`), [
    'GET /gpt-recharge/plans',
    'POST /gpt-recharge/browser',
  ])
  assert.deepEqual(calls[1].body, {})
  assert.ok(calls.every((c) => c.credentials === 'same-origin'))
})

test('API：套餐目录的 plan 过滤编码进 query，且 plan 不会作为 http options 透传', async () => {
  const { api, calls } = makeFakeHttp()
  await api.plans({ plan: 'mock001', credentials: 'same-origin' })
  const call = calls[0]
  assert.equal(call.path, '/gpt-recharge/plans?plan=mock001')
  assert.equal(call.credentials, 'same-origin')
  assert.ok(call.options, '必须保留完整 options 以断言剥离结果')
  assert.equal(
    Object.prototype.hasOwnProperty.call(call.options, 'plan'),
    false,
    'plan 只能出现在 URL query 上，不能再透传给 http.get',
  )
  assert.deepEqual(call.options, { credentials: 'same-origin' })
})

test('API：plan 含特殊字符时走 encodeURIComponent；空白/缺失 plan 不拼 query，其它选项保留', async () => {
  const { api, calls } = makeFakeHttp()
  await api.plans({ plan: 'a&b=c', credentials: 'same-origin' })
  assert.equal(calls[0].path, '/gpt-recharge/plans?plan=a%26b%3Dc')

  await api.plans({ plan: '   ', headers: { 'Cache-Control': 'no-store' } })
  assert.equal(calls[1].path, '/gpt-recharge/plans', '纯空白 plan 视为无过滤条件')
  assert.deepEqual(calls[1].options, { headers: { 'Cache-Control': 'no-store' } })
  assert.equal(calls[1].credentials, undefined)
  assert.equal(calls[1].headers['Cache-Control'], 'no-store')

  await api.plans({ credentials: 'same-origin' })
  assert.equal(calls[2].path, '/gpt-recharge/plans')
  assert.deepEqual(calls[2].options, { credentials: 'same-origin' })

  await api.plans()
  assert.equal(calls[3].path, '/gpt-recharge/plans')
  // 无参调用仍走原有 SAME_ORIGIN 缺省对象（credentials 同站），不是 undefined。
  assert.deepEqual(calls[3].options, { credentials: 'same-origin' })
})

test('API：查单 / 找回码的方法与路径；均为空体', async () => {
  const { api, calls } = makeFakeHttp()
  await api.recheck('R2026001')
  await api.issueRecoveryCode('R2026001')
  const business = calls.filter((c) => c.path !== '/gpt-recharge/browser')
  assert.deepEqual(business.map((c) => `${c.method} ${c.path}`), [
    'POST /gpt-recharge/orders/R2026001/recheck',
    'POST /gpt-recharge/orders/R2026001/recovery-code',
  ])
  assert.ok(calls.every((c) => c.credentials === 'same-origin'))
  const byPath = Object.fromEntries(business.map((c) => [c.path, c]))
  assert.deepEqual(byPath['/gpt-recharge/orders/R2026001/recheck'].body, {})
  assert.deepEqual(byPath['/gpt-recharge/orders/R2026001/recovery-code'].body, {})
})

test('API：提交会话 POST /gpt-recharge/sessions，body 为 { session }，回执只回掩码与引用', async () => {
  const { api, calls } = makeFakeHttp()
  const response = await api.submitSession('{"accessToken":"ey x"}')
  const writes = calls.filter((c) => c.path === '/gpt-recharge/sessions')
  assert.equal(writes.length, 1)
  assert.deepEqual(writes[0].body, { session: '{"accessToken":"ey x"}' })
  const data = response.data.data
  assert.equal(data.session_ref, 'sess-1')
  // 掩码账号串改名 account_id 后继续回；account 是受控账号快照（无 token、无原始 JSON）。
  assert.ok(data.email && data.account_id)
  assert.equal(data.account.check_status, 'ok')
  assert.equal(data.account.subscription_status, 'none')
  const serialized = JSON.stringify(data)
  assert.ok(!serialized.includes('accessToken') && !serialized.includes('"session"'), '回执不得回显凭据原文')
})

test('API：销毁会话 DELETE /gpt-recharge/sessions/:ref，携带同站凭据', async () => {
  const { api, calls } = makeFakeHttp()
  await api.destroySession('sess-1')
  const writes = calls.filter((c) => c.path === '/gpt-recharge/sessions/sess-1')
  assert.equal(writes.length, 1)
  assert.equal(writes[0].method, 'DELETE')
  assert.equal(writes[0].credentials, 'same-origin')
})

test('API：补交会话 POST /gpt-recharge/orders/:order_no/session，body 为 session_ref', async () => {
  const { api, calls } = makeFakeHttp()
  await api.attachOrderSession('R2026001', 'sess-1')
  const writes = calls.filter((c) => c.path === '/gpt-recharge/orders/R2026001/session')
  assert.equal(writes.length, 1)
  const call = writes[0]
  assert.equal(call.method, 'POST')
  assert.deepEqual(call.body, { session_ref: 'sess-1' })
  assert.equal(call.credentials, 'same-origin')
})

test('终态判定：成功 / 关闭 / 已退款停止轮询，在途与未知阶段继续轮询', () => {
  for (const stage of ['success', 'closed', 'refunded']) {
    assert.equal(isTerminalRechargeStatus(stage), true, `${stage} 应为终态`)
  }
  for (const stage of ['pending_payment', 'awaiting_auth', 'queued', 'submitting', 'processing', 'manual_review', 'refund_pending', 'unknown', '']) {
    assert.equal(isTerminalRechargeStatus(stage), false, `${stage} 不应为终态`)
  }
})

// ---------------------------------------------------------------------------
// 视图级落地：回跳分流、找回、轮询与静默刷新（composable 状态机 + 伪传输）
// ---------------------------------------------------------------------------

const tick = () => new Promise((resolve) => setImmediate(resolve))

const SUMMARY = {
  order_no: 'R2026001',
  sku_code: 'PLUS',
  amount: '100.00',
  currency: 'CNY',
  // 服务端聚合阶段 + 独立支付态（缺陷 25）；父单原始状态不再出现在契约里。
  stage: 'queued',
  payment_status: 'paid',
  expires_at: null,
  allowed_actions: ['recheck'],
}

/** 待授权态夹具：找回码 / 重查动作全开。 */
const AUTH_SUMMARY = {
  ...SUMMARY,
  stage: 'awaiting_auth',
  allowed_actions: ['issue_recovery_code', 'recheck'],
}

const makeOrderStore = (opts: {
  query?: Record<string, unknown>
  params?: Record<string, unknown>
  orderData?: any
  orderError?: any
  recoverData?: any
  recoverError?: any
  pathWriteErrors?: Record<string, any>
  payData?: any
  deviceKind?: 'desktop' | 'mobile'
} = {}) => {
  const intervalCalls: Array<{ ms: number }> = []
  const { api, calls } = makeFakeHttp({
    orderData: opts.orderData,
    orderError: opts.orderError,
    recoverData: opts.recoverData,
    recoverError: opts.recoverError,
    pathWriteErrors: opts.pathWriteErrors,
    payData: opts.payData,
  })
  const timers = {
    setInterval: (cb: () => void, ms: number) => {
      intervalCalls.push({ ms })
      return 1 as unknown as ReturnType<typeof setInterval>
    },
    clearInterval: () => undefined,
  }
  const replaced: string[] = []
  const opened: string[] = []
  const store = useRechargeOrder({
    api,
    t: (key: string) => key,
    query: opts.query ?? {},
    params: opts.params ?? {},
    timers,
    replaceUrl: (orderNo: string) => replaced.push(orderNo),
    openUrl: (url: string) => opened.push(url),
    deviceKind: () => opts.deviceKind ?? 'desktop',
  })
  return { store, calls, intervalCalls, replaced, opened }
}

test('回跳①：无参数落到找回入口，不发起无凭据的订单查询', async () => {
  const { store, calls } = makeOrderStore()
  store.init()
  await tick()
  assert.equal(store.viewState.value, 'recover')
  assert.equal(store.order.value, null)
  assert.equal(calls.length, 0)
})

test('回跳②：带 biz_type+order_no 调 getOrder 并渲染订单摘要', async () => {
  const { store, calls } = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: SUMMARY,
  })
  store.init()
  await tick()
  assert.equal(calls.length, 1)
  assert.equal(calls[0].method, 'GET')
  assert.equal(calls[0].path, '/gpt-recharge/orders/R2026001')
  assert.equal(store.viewState.value, 'detail')
  assert.equal(store.order.value?.order_no, 'R2026001')
  assert.equal(store.order.value?.sku_code, 'PLUS')
})

test('回跳③：跨设备找回成功，按返回单号再查订单（order_no 字段）', async () => {
  const { store, calls } = makeOrderStore({
    recoverData: { order_no: 'R2026002' },
    orderData: { ...SUMMARY, order_no: 'R2026002' },
  })
  store.recoverForm.value.contact = 'buyer@example.com'
  store.recoverForm.value.code = 'recovery-code-128'
  await store.handleRecover()
  // 写请求会先补发会话（缺陷 10），业务调用口径只看业务端点。
  const business = calls.filter((c) => c.path !== '/gpt-recharge/browser')
  assert.equal(business.length, 2)
  assert.equal(business[0].method, 'POST')
  assert.equal(business[0].path, '/gpt-recharge/recover')
  assert.deepEqual(business[0].body, { contact: 'buyer@example.com', code: 'recovery-code-128' })
  assert.equal(business[1].method, 'GET')
  assert.equal(business[1].path, '/gpt-recharge/orders/R2026002')
  assert.equal(store.viewState.value, 'detail')
  assert.equal(store.order.value?.order_no, 'R2026002')
})

test('回跳③：找回响应只有内部 order_id 时按失败处理，绝不拿它去查订单', async () => {
  const { store, calls } = makeOrderStore({
    recoverData: { order_id: '77' },
    orderData: { ...SUMMARY, order_no: 'R2026001' },
  })
  store.recoverForm.value.contact = 'buyer@example.com'
  store.recoverForm.value.code = 'recovery-code-128'
  await store.handleRecover()
  // 内部 ID 不是查单标识：不能发起 GET，也不能悄悄进详情态。
  assert.equal(calls.filter((c) => c.method === 'GET').length, 0)
  assert.notEqual(store.viewState.value, 'detail')
  assert.ok(store.recoverError.value.length > 0)
  assert.equal(store.order.value, null)
})

test('回跳④：找回失败（码过期/不存在）落到错误态，不展示订单、不调 getOrder', async () => {
  const { store, calls } = makeOrderStore({
    recoverError: { status: 403 },
  })
  store.init()
  store.recoverForm.value.contact = 'buyer@example.com'
  store.recoverForm.value.code = 'bad-code'
  await store.handleRecover()
  assert.equal(store.viewState.value, 'recover')
  assert.ok(store.recoverError.value.length > 0)
  assert.equal(store.order.value, null)
  assert.equal(calls.filter((c) => c.method === 'GET').length, 0)
})

test('缺陷 25：付款后未推进的订单显示"待授权"而非"状态未知"，支付态独立可见', async () => {
  const { store } = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: { ...SUMMARY, stage: 'awaiting_auth', payment_status: 'paid' },
  })
  store.init()
  await tick()
  assert.equal(store.stageKey.value, 'gptRecharge.stage.awaiting_auth')
  assert.equal(store.paymentKey.value, 'gptRecharge.payment.paid')
  assert.equal(store.isPaid.value, true)
})

test('缺陷 25：冻结转人工与已退款各自成阶段，支付态不被阶段吞掉', async () => {
  const frozen = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: { ...SUMMARY, stage: 'manual_review', payment_status: 'paid' },
  })
  frozen.store.init()
  await tick()
  assert.equal(frozen.store.stageKey.value, 'gptRecharge.stage.manual_review')
  assert.equal(frozen.store.paymentKey.value, 'gptRecharge.payment.paid')

  const refunded = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: { ...SUMMARY, stage: 'refunded', payment_status: 'refunded' },
  })
  refunded.store.init()
  await tick()
  assert.equal(refunded.store.stageKey.value, 'gptRecharge.stage.refunded')
  assert.equal(refunded.store.paymentKey.value, 'gptRecharge.payment.refunded')
  assert.equal(refunded.store.isClosed.value, true)
})

test('缺陷 25：载荷仍只带父单 status 时阶段降级为 unknown，绝不冒充成功', async () => {
  const { store } = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: { order_no: 'R2026001', sku_code: 'PLUS', amount: '1.00', currency: 'CNY', status: 'paid', allowed_actions: [] },
  })
  store.init()
  await tick()
  assert.equal(store.stageKey.value, 'gptRecharge.stage.unknown')
  assert.equal(store.paymentKey.value, 'gptRecharge.payment.unknown')
  // 未知支付态不得被当成已付款
  assert.equal(store.isPaid.value, false)
})

test('在途订单建立轮询；终态订单不建定时器、不再发请求', async () => {
  const ongoing = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: { ...SUMMARY, stage: 'queued' },
  })
  ongoing.store.init()
  await tick()
  assert.equal(ongoing.intervalCalls.length, 1)

  const terminal = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: { ...SUMMARY, stage: 'success' },
  })
  terminal.store.init()
  await tick()
  assert.equal(terminal.intervalCalls.length, 0)
  assert.equal(terminal.calls.filter((c) => c.method === 'GET').length, 1)
})

test('已有订单数据静默刷新：第二次加载不进入 loading 骨架态', async () => {
  const { store } = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: SUMMARY,
  })
  store.init()
  await tick()
  assert.equal(store.viewState.value, 'detail')
  await store.loadOrder('R2026001', { silent: true })
  assert.equal(store.viewState.value, 'detail')
})

test('再次签发找回码覆盖上一次性找回码，不残留旧码', async () => {
  const { store } = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: AUTH_SUMMARY,
  })
  store.init()
  await tick()
  await store.handleIssueRecoveryCode()
  assert.equal(store.recoveryCode.value, 'RC-128')
})

// ---------------------------------------------------------------------------
// 缺陷 N21：详情态下买家动作失败必须有可见回执 + 重试出口
// ---------------------------------------------------------------------------

const DETAIL_QUERY = { biz_type: 'gpt_recharge', order_no: 'R2026001' }

test('支付失败：详情态给出动作级提示并可原动作重试，不吞成整页错误', async () => {
  const payPath = '/gpt-recharge/orders/R2026001/pay'
  const failures: Record<string, any> = { [payPath]: Object.assign(new Error('upstream down'), { status: 502 }) }
  const payable = { ...SUMMARY, allowed_actions: ['pay', 'recheck'] }
  const { store, calls } = makeOrderStore({ query: DETAIL_QUERY, orderData: payable, pathWriteErrors: failures })
  store.init()
  await tick()
  assert.equal(store.viewState.value, 'detail')

  await store.handlePay()
  // 详情仍可见（不退回 error 整页），失败原因落在动作级字段上
  assert.equal(store.viewState.value, 'detail')
  assert.equal(store.error.value, '')
  assert.equal(store.actionError.value, 'upstream down')
  assert.equal(store.lastFailedAction.value, 'pay')

  // 后端恢复后重试同一条动作：提示清空、请求再次发出
  delete failures[payPath]
  const before = calls.filter((c) => c.path === payPath).length
  await store.retryLastAction()
  assert.equal(store.actionError.value, '')
  assert.equal(store.lastFailedAction.value, '')
  assert.equal(calls.filter((c) => c.path === payPath).length, before + 1)
})

test('重试前重查授权：动作已撤销时给出"不可用"而不是再打一次无效写请求', async () => {
  const payPath = '/gpt-recharge/orders/R2026001/pay'
  const failures: Record<string, any> = { [payPath]: Object.assign(new Error('upstream down'), { status: 502 }) }
  const { store, calls } = makeOrderStore({
    query: DETAIL_QUERY,
    orderData: { ...SUMMARY, allowed_actions: ['pay', 'recheck'] },
    pathWriteErrors: failures,
  })
  store.init()
  await tick()
  await store.handlePay()
  assert.equal(store.lastFailedAction.value, 'pay')

  // 模拟后端在两次尝试之间撤销了 pay 动作（轮询刷新把 allowed_actions 换掉）
  store.order.value = { ...store.order.value, allowed_actions: ['recheck'] } as any
  delete failures[payPath]
  const before = calls.filter((c) => c.path === payPath).length
  await store.retryLastAction()
  assert.equal(calls.filter((c) => c.path === payPath).length, before)
  assert.equal(store.actionError.value, 'gptRecharge.actionUnavailable')
  assert.equal(store.lastFailedAction.value, '')
})

test('重新查询 / 发找回码失败同样落到动作级提示', async () => {
  const paths = {
    recheck: '/gpt-recharge/orders/R2026001/recheck',
    issue_recovery_code: '/gpt-recharge/orders/R2026001/recovery-code',
  }
  const failures: Record<string, any> = {
    [paths.recheck]: Object.assign(new Error('recheck failed'), { status: 503 }),
    [paths.issue_recovery_code]: Object.assign(new Error('code failed'), { status: 429 }),
  }
  const { store } = makeOrderStore({ query: DETAIL_QUERY, orderData: AUTH_SUMMARY, pathWriteErrors: failures })
  store.init()
  await tick()

  await store.handleRecheck()
  assert.equal(store.actionError.value, 'recheck failed')
  assert.equal(store.lastFailedAction.value, 'recheck')
  assert.equal(store.error.value, '')

  await store.handleIssueRecoveryCode()
  // 429 走统一错误话术，说明动作级提示复用了同一套错误解析
  assert.equal(store.actionError.value, 'gptRecharge.errors.rateLimited')
  assert.equal(store.lastFailedAction.value, 'issue_recovery_code')
})

test('补交：提交新会话后绑定到当前订单，成功清空本地粘贴内容与引用', async () => {
  const attachSummary = { ...AUTH_SUMMARY, allowed_actions: ['attach_session', 'recheck'] }
  const { store, calls } = makeOrderStore({ query: DETAIL_QUERY, orderData: attachSummary })
  store.init()
  await tick()

  store.sessionText.value = '{"accessToken":"ey x"}'
  await store.handleAttach()

  const sessionCalls = calls.filter((c) => c.path === '/gpt-recharge/sessions')
  const attachCalls = calls.filter((c) => c.path === '/gpt-recharge/orders/R2026001/session')
  const destroyCalls = calls.filter((c) => c.path.startsWith('/gpt-recharge/sessions/'))
  assert.equal(sessionCalls.length, 1)
  assert.equal(attachCalls.length, 1)
  assert.deepEqual(attachCalls[0].body, { session_ref: 'sess-1' })
  assert.equal(store.sessionText.value, '')
  assert.equal(store.sessionRef.value, '')
  assert.equal(destroyCalls.length, 0, '成功后不得销毁刚绑定的凭据')
})

test('补交失败：主动销毁本次新提交的会话，清空引用并落到 attach_session', async () => {
  const failures: Record<string, any> = {
    '/gpt-recharge/orders/R2026001/session': Object.assign(new Error('attach rejected'), { status: 400 }),
  }
  const attachSummary = { ...AUTH_SUMMARY, allowed_actions: ['attach_session', 'recheck'] }
  const { store, calls } = makeOrderStore({ query: DETAIL_QUERY, orderData: attachSummary, pathWriteErrors: failures })
  store.init()
  await tick()

  store.sessionText.value = '{"accessToken":"ey x"}'
  await store.handleAttach()
  assert.equal(store.actionError.value, 'attach rejected')
  assert.equal(store.lastFailedAction.value, 'attach_session')
  assert.equal(store.sessionRef.value, '')
  const destroyCalls = calls.filter((c) => c.path === '/gpt-recharge/sessions/sess-1')
  assert.equal(destroyCalls.length, 1, '补交失败须 best-effort 销毁新会话')
})

test('补交：空粘贴走必填提示，不提交会话', async () => {
  const attachSummary = { ...AUTH_SUMMARY, allowed_actions: ['attach_session', 'recheck'] }
  const { store, calls } = makeOrderStore({ query: DETAIL_QUERY, orderData: attachSummary })
  store.init()
  await tick()

  store.sessionText.value = '   '
  await store.handleAttach()
  assert.equal(store.lastFailedAction.value, 'attach_session')
  assert.equal(store.actionError.value, 'gptRecharge.sessionRequired')
  assert.equal(calls.filter((c) => c.path === '/gpt-recharge/sessions').length, 0)
  assert.equal(calls.filter((c) => c.path.endsWith('/session')).length, 0)
})

test('销毁：销毁本页持有的会话引用，成功后清空本地引用', async () => {
  const destroySummary = { ...AUTH_SUMMARY, allowed_actions: ['destroy_session', 'recheck'] }
  const { store, calls } = makeOrderStore({ query: DETAIL_QUERY, orderData: destroySummary })
  store.init()
  await tick()

  store.sessionRef.value = 'sess-1'
  await store.handleDestroy()

  const destroyCalls = calls.filter((c) => c.path === '/gpt-recharge/sessions/sess-1')
  assert.equal(destroyCalls.length, 1)
  assert.equal(store.sessionRef.value, '')
})

test('销毁入口：本页未持有会话引用时不可点；后端未授权时 can 为 false', () => {
  const plain = { ...AUTH_SUMMARY, allowed_actions: ['recheck'] }
  const { store } = makeOrderStore({ query: DETAIL_QUERY, orderData: plain })
  store.init()
  return tick().then(() => {
    assert.equal(store.can('attach_session'), false)
    assert.equal(store.can('destroy_session'), false)
    assert.equal(store.canDestroy.value, false)
    store.sessionRef.value = 'sess-1'
    assert.equal(store.canDestroy.value, false)
  })
})

test('订单详情页把动作级提示渲染出来并接重试出口', () => {
  const pageSrc = readFileSync(join(srcRoot, 'views/RechargeOrder.vue'), 'utf8')
  assert.match(pageSrc, /v-if="actionError"/)
  assert.match(pageSrc, /@click="retryLastAction"/)
  // 动作已撤销时（lastFailedAction 被清空）不渲染重试按钮，避免点了没反应
  assert.match(pageSrc, /v-if="lastFailedAction"/)
  assert.match(pageSrc, /t\('gptRecharge\.actionRetry'\)/)
})

// ---------------------------------------------------------------------------
// 路由与模板共用：classic / vault / atelier 共用 views 下同一对页面
// ---------------------------------------------------------------------------

const routerSrc = readFileSync(join(srcRoot, 'router/index.ts'), 'utf8')

test('路由：/recharge 与 /recharge/orders/:order_no 注册到 views 下共享页面', () => {
  assert.match(routerSrc, /path:\s*'\/recharge'/)
  assert.match(routerSrc, /path:\s*'\/recharge\/orders\/:order_no'/)
  assert.match(
    routerSrc,
    /templateView\('Recharge',\s*\(\)\s*=>\s*import\('\.\.\/views\/Recharge\.vue'\)\)/,
  )
  assert.match(
    routerSrc,
    /templateView\('RechargeOrder',\s*\(\)\s*=>\s*import\('\.\.\/views\/RechargeOrder\.vue'\)\)/,
  )
})

const themedViewFiles = readdirSync(join(srcRoot, 'templates'), { recursive: true })
  .filter((name) => /Recharge(Order)?\.vue$/.test(String(name)))

test('三模板不复制充值页面：vault / atelier 下无 Recharge / RechargeOrder 副本', () => {
  assert.deepEqual(themedViewFiles, [])
})

const rechargeViewNames = ['Recharge.vue', 'RechargeOrder.vue'] as const

for (const name of rechargeViewNames) {
  const viewPath = join(srcRoot, 'views', name)
  test(`页面 ${name} 存在、noindex 且走 i18n，不接入游客单/钱包单分流`, () => {
    assert.ok(existsSync(viewPath), `${name} 应位于 src/views 共享目录`)
    const source = readFileSync(viewPath, 'utf8')
    const template = source.match(/<template>([\s\S]*?)<\/template>/)?.[1] ?? ''

    // 两页都必须声明 noindex（沿用 usePageSeo 既有约定）
    assert.match(source, /noindex:\s*\(\)\s*=>\s*true/, `${name} 应声明 noindex`)

    // 分流：充值页面不得引入普通游客订单或钱包充值 API
    assert.doesNotMatch(source, /guestOrderAPI|walletAPI|useGuestOrders|useGuestOrderDetail/, `${name} 不得接入游客/钱包链路`)

    // 文案走 i18n，不在模板硬编码
    assert.match(source, /t\('gptRecharge\./, `${name} 应通过 i18n 取文案`)

    // 模板不得直出原始支付链接；成功状态不得来自跳转参数
    assert.doesNotMatch(template, /pay_url/, `${name} 模板不得渲染原始支付链接`)
  })
}

test('主链路开窗：不预开空白页；桌面临时扫码留在本页，redirect 回退被拦截走面板；手机维持 location.assign', () => {
  const rechargeSrc = readFileSync(join(srcRoot, 'views/Recharge.vue'), 'utf8')
  // 手机 / 触屏：维持旧行为，当前标签页跳转
  assert.match(rechargeSrc, /window\.location\.assign\(payUrl\)/)
  // 不得在下单/支付前预开 about:blank：失败时会留下“新标签闪一下又关闭”的坏体验。
  assert.doesNotMatch(rechargeSrc, /about:blank/)
  assert.doesNotMatch(rechargeSrc, /dropWindow|blankWindow/)
  // redirect 回退只拿句柄判断是否被拦截，成功后手动断开 opener。
  assert.match(rechargeSrc, /window\.open\(payUrl, '_blank'\)/)
  assert.match(rechargeSrc, /opened\.opener = null/)
  // 新标签页 vs 当前标签页的判定收在一处，别在调用点散落魔法值
  assert.match(rechargeSrc, /const NEW_TAB_MIN_WIDTH = 768/)
  assert.match(rechargeSrc, /matchMedia\('\(pointer: coarse\)'\)/)

  const orderSrc = readFileSync(join(srcRoot, 'views/RechargeOrder.vue'), 'utf8')
  assert.match(orderSrc, /v-if="payFailedNotice"/)
  assert.match(orderSrc, /window\.location\.assign\(url\)/)
})

// ---------------------------------------------------------------------------
// 三语完整性：gptRecharge 命名空间三套语言包键集合一致
// ---------------------------------------------------------------------------

const localeNames = ['zh-CN', 'zh-TW', 'en-US'] as const

function dottedKeys(value: unknown, prefix = ''): string[] {
  if (value && typeof value === 'object' && !Array.isArray(value)) {
    return Object.entries(value as Record<string, unknown>).flatMap(([key, child]) =>
      dottedKeys(child, prefix ? `${prefix}.${key}` : key),
    )
  }
  return [prefix]
}

test('三语：gptRecharge 命名空间在 zh-CN / zh-TW / en-US 中键集合一致', () => {
  const messages = localeNames.map((locale) =>
    JSON.parse(readFileSync(join(srcRoot, 'i18n/locales', `${locale}.json`), 'utf8')),
  )
  for (const [index, locale] of localeNames.entries()) {
    assert.ok(messages[index].gptRecharge, `${locale} 缺少 gptRecharge 命名空间`)
  }
  const keySets = messages.map((msg) => dottedKeys(msg.gptRecharge).sort())
  assert.deepEqual(keySets[0], keySets[1])
  assert.deepEqual(keySets[0], keySets[2])

  const zh = messages[0].gptRecharge
  for (const stage of [
    'pending_payment',
    'awaiting_auth',
    'queued',
    'submitting',
    'processing',
    'manual_review',
    'refund_pending',
    'success',
    'closed',
    'refunded',
    'unknown',
  ]) {
    assert.ok(zh.stage?.[stage], `缺少阶段文案 gptRecharge.stage.${stage}`)
  }
  // 支付态独立成键：三语都必须有，否则买家看到裸 key（缺陷 25）。
  for (const payment of ['unpaid', 'paid', 'refunded', 'canceled', 'unknown']) {
    assert.ok(zh.payment?.[payment], `缺少支付态文案 gptRecharge.payment.${payment}`)
  }
})

// ---------------------------------------------------------------------------
// 缺陷 10：受保护写请求必须携带 CSRF 令牌，并在身份失效时安全恢复
// ---------------------------------------------------------------------------

test('缺陷10：首次写请求先安全补发会话，再携带 X-CSRF-Token 提交', async () => {
  const { api, calls } = makeFakeHttp()
  await api.pay('R2026001')
  assert.deepEqual(
    calls.map((c) => `${c.method} ${c.path}`),
    ['POST /gpt-recharge/browser', 'POST /gpt-recharge/orders/R2026001/pay'],
  )
  assert.equal(calls[1].headers['X-CSRF-Token'], 'csrf-token-1')
  assert.equal(calls[1].credentials, 'same-origin')
})

test('缺陷10：令牌建立后复用，不重复补发会话（刷新/多标签不轮换身份）', async () => {
  const { api, calls } = makeFakeHttp()
  await api.pay('R2026001')
  await api.recheck('R2026001')
  await api.issueRecoveryCode('R2026001')
  const browserCalls = calls.filter((c) => c.path === '/gpt-recharge/browser')
  assert.equal(browserCalls.length, 1, '同一会话只补发一次')
  const writes = calls.filter((c) => c.path !== '/gpt-recharge/browser')
  assert.equal(writes.length, 3)
  assert.ok(writes.every((c) => c.headers['X-CSRF-Token'] === 'csrf-token-1'))
})

test('缺陷10：显式 establishBrowser 同样缓存令牌，后续写请求直接复用', async () => {
  const { api, calls } = makeFakeHttp()
  await api.establishBrowser()
  await api.createOrder({ sku_id: 'PLUS', contact: 'buyer@example.com', session_ref: 'sess-1' }, 'idem-1')
  const browserCalls = calls.filter((c) => c.path === '/gpt-recharge/browser')
  assert.equal(browserCalls.length, 1)
  const order = calls.find((c) => c.path === '/gpt-recharge/orders')
  assert.ok(order)
  assert.equal(order.headers['X-CSRF-Token'], 'csrf-token-1')
  assert.equal(order.headers['Idempotency-Key'], 'idem-1')
})

test('缺陷10：403 时重建会话并只重试一次，成功后返回业务响应', async () => {
  const forbidden = Object.assign(new Error('forbidden'), { status: 403 })
  const { api, calls } = makeFakeHttp({ writeFailures: [forbidden, undefined] })
  const response = await api.pay('R2026001')
  assert.ok(response)
  const pays = calls.filter((c) => c.path === '/gpt-recharge/orders/R2026001/pay')
  assert.equal(pays.length, 2, '403 后只重试一次')
  assert.equal(pays[0].headers['X-CSRF-Token'], 'csrf-token-1')
  assert.equal(pays[1].headers['X-CSRF-Token'], 'csrf-token-2', '重试必须使用重建会话后的新令牌')
  const browserCalls = calls.filter((c) => c.path === '/gpt-recharge/browser')
  assert.equal(browserCalls.length, 2)
})

test('缺陷10：连续 403 不得无限重试，最终抛出错误', async () => {
  const forbidden = Object.assign(new Error('forbidden'), { status: 403 })
  const { api, calls } = makeFakeHttp({ writeFailures: [forbidden, forbidden, forbidden] })
  await assert.rejects(() => api.pay('R2026001'))
  const pays = calls.filter((c) => c.path === '/gpt-recharge/orders/R2026001/pay')
  assert.equal(pays.length, 2, '最多两次尝试')
})

test('缺陷10：非 403 失败直接抛出，不做会话重建', async () => {
  const failure = Object.assign(new Error('rate limited'), { status: 429 })
  const { api, calls } = makeFakeHttp({ writeFailures: [failure] })
  await assert.rejects(() => api.pay('R2026001'))
  const browserCalls = calls.filter((c) => c.path === '/gpt-recharge/browser')
  assert.equal(browserCalls.length, 1)
})

test('缺陷10：所有受保护写端点都带令牌（下单/支付/查单/找回码/提交会话/销毁会话/找回）', async () => {
  const { api, calls } = makeFakeHttp()
  await api.createOrder({ sku_id: 'PLUS', contact: 'a@b.com', session_ref: 'sess-1' }, 'k1')
  await api.pay('R1')
  await api.recheck('R1')
  await api.issueRecoveryCode('R1')
  await api.recover({ contact: 'a@b.com', code: 'rc' })
  await api.submitSession('{"accessToken":"x"}')
  await api.destroySession('sess-1')
  const writes = calls.filter((c) => c.path !== '/gpt-recharge/browser')
  assert.equal(writes.length, 7)
  assert.ok(
    writes.every((c) => c.headers['X-CSRF-Token'] === 'csrf-token-1'),
    '每个受保护写请求都必须携带令牌',
  )
  // 读请求不得携带令牌头
  await api.plans()
  assert.equal(calls[calls.length - 1].headers['X-CSRF-Token'], undefined)
  await api.getOrder('R1')
  assert.equal(calls[calls.length - 1].headers['X-CSRF-Token'], undefined)
})

test('缺陷10：CSRF 令牌可写入本地存储，403 重建时清除旧令牌并写入新令牌', async () => {
  const storage = new Map<string, string>()
  const originalDescriptor = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  const localStorageMock = {
    getItem: (key: string) => (storage.has(key) ? storage.get(key)! : null),
    setItem: (key: string, value: string) => storage.set(key, String(value)),
    removeItem: (key: string) => storage.delete(key),
  }
  Object.defineProperty(globalThis, 'localStorage', {
    value: localStorageMock,
    configurable: true,
    writable: true,
  })

  try {
    const forbidden = Object.assign(new Error('forbidden'), { status: 403 })
    let browserSessions = 0
    let payAttempts = 0
    const http: RechargeHttp = {
      async get() {
        return { data: { data: {} } }
      },
      async post(path) {
        if (path === '/gpt-recharge/browser') {
          browserSessions += 1
          return { data: { data: { csrf_token: `csrf-token-${browserSessions}` } } }
        }
        payAttempts += 1
        if (payAttempts === 1) throw forbidden
        return { data: { data: {} } }
      },
      async delete() {
        return { data: { data: {} } }
      },
    }

    const api = createGptRechargeAPI(http)
    await api.pay('R1')

    assert.equal(storage.get('gpt_recharge_csrf_token'), 'csrf-token-2')
    assert.equal(browserSessions, 2)
  } finally {
    if (originalDescriptor) {
      Object.defineProperty(globalThis, 'localStorage', originalDescriptor)
    } else {
      delete (globalThis as { localStorage?: Storage }).localStorage
    }
  }
})

test('缺陷10：localStorage 读取或写入失败时仍保留内存中的 CSRF 令牌', async () => {
  const originalDescriptor = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  const brokenStorage = {
    getItem() {
      throw new Error('storage denied')
    },
    setItem() {
      throw new Error('storage denied')
    },
    removeItem() {
      throw new Error('storage denied')
    },
  }
  Object.defineProperty(globalThis, 'localStorage', {
    value: brokenStorage,
    configurable: true,
    writable: true,
  })

  try {
    const http: RechargeHttp = {
      async get() {
        return { data: { data: {} } }
      },
      async post(path) {
        if (path !== '/gpt-recharge/browser') throw new Error('unexpected write')
        return { data: { data: { csrf_token: 'memory-only-token' } } }
      },
      async delete() {
        return { data: { data: {} } }
      },
    }

    const api = createGptRechargeAPI(http)
    const token = await api.establishBrowser()
    assert.equal(token, 'memory-only-token')
  } finally {
    if (originalDescriptor) {
      Object.defineProperty(globalThis, 'localStorage', originalDescriptor)
    } else {
      delete (globalThis as { localStorage?: Storage }).localStorage
    }
  }
})

test('缺陷10：浏览器会话缺少 CSRF 令牌时明确失败，不把空令牌当作可用凭据', async () => {
  const http: RechargeHttp = {
    async get() {
      return { data: { data: {} } }
    },
    async post(path) {
      if (path === '/gpt-recharge/browser') return { data: { data: {} } }
      throw new Error('unexpected write')
    },
    async delete() {
      return { data: { data: {} } }
    },
  }

  const api = createGptRechargeAPI(http)
  await assert.rejects(
    () => api.establishBrowser(),
    /browser session response missing csrf_token/,
  )
})

test('缺陷10：DELETE 写请求遇到 403 时同样重建会话并重试一次', async () => {
  const forbidden = Object.assign(new Error('forbidden'), { status: 403 })
  const calls: Array<{ method: string; path: string; token?: string }> = []
  let browserSessions = 0
  let deleteAttempts = 0

  const http: RechargeHttp = {
    async get() {
      return { data: { data: {} } }
    },
    async post(path) {
      if (path !== '/gpt-recharge/browser') throw new Error('unexpected POST')
      browserSessions += 1
      return { data: { data: { csrf_token: `delete-csrf-${browserSessions}` } } }
    },
    async delete(path, options) {
      deleteAttempts += 1
      calls.push({
        method: 'DELETE',
        path,
        token: options?.headers?.['X-CSRF-Token'],
      })
      if (deleteAttempts === 1) throw forbidden
      return { data: { data: {} } }
    },
  }

  const api = createGptRechargeAPI(http)
  await api.destroySession('sess-1')

  assert.equal(deleteAttempts, 2)
  assert.equal(browserSessions, 2)
  assert.deepEqual(calls, [
    { method: 'DELETE', path: '/gpt-recharge/sessions/sess-1', token: 'delete-csrf-1' },
    { method: 'DELETE', path: '/gpt-recharge/sessions/sess-1', token: 'delete-csrf-2' },
  ])
})

test('缺陷10：DELETE 遇到非 403 错误时直接抛出，不重建浏览器会话', async () => {
  const failure = Object.assign(new Error('rate limited'), { status: 429 })
  let browserSessions = 0
  const http: RechargeHttp = {
    async get() {
      return { data: { data: {} } }
    },
    async post(path) {
      if (path !== '/gpt-recharge/browser') throw new Error('unexpected POST')
      browserSessions += 1
      return { data: { data: { csrf_token: 'delete-csrf-1' } } }
    },
    async delete() {
      throw failure
    },
  }

  const api = createGptRechargeAPI(http)
  await assert.rejects(() => api.destroySession('sess-1'), /rate limited/)
  assert.equal(browserSessions, 1)
})

test('支付发起失败回落：?pay_failed=1 展示提示文案，不带参不展示；不自动重发支付', async () => {
  const failed = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001', pay_failed: '1' },
    orderData: SUMMARY,
  })
  failed.store.init()
  await tick()
  assert.equal(failed.store.payFailedNotice.value, 'gptRecharge.payFailedNotice')

  const plain = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: SUMMARY,
  })
  plain.store.init()
  await tick()
  assert.equal(plain.store.payFailedNotice.value, '')
})

test('缺陷 N17：找回成功后地址换成正式详情地址，刷新不会退回找回表单', async () => {
  const { store, replaced } = makeOrderStore({
    recoverData: { order_no: 'R2026002' },
    orderData: { ...SUMMARY, order_no: 'R2026002' },
  })
  store.init()
  store.recoverForm.value.contact = 'buyer@example.com'
  store.recoverForm.value.code = 'recovery-code-128'
  await store.handleRecover()
  assert.equal(store.viewState.value, 'detail')
  // 不换地址的话，买家刷新会回到找回页，而一次性找回码此时已被消费，再也进不去。
  assert.deepEqual(replaced, ['R2026002'])
})

test('缺陷 N17：找回成功但详情拉取失败时不换地址，留在找回页', async () => {
  const { store, replaced } = makeOrderStore({
    recoverData: { order_no: 'R2026009' },
    orderError: { status: 500 },
  })
  store.init()
  store.recoverForm.value.contact = 'buyer@example.com'
  store.recoverForm.value.code = 'recovery-code-128'
  await store.handleRecover()
  // 详情没拉到：地址不能换成一个打不开的详情页。
  assert.deepEqual(replaced, [])
  assert.equal(store.order.value, null)
})

test('缺陷 N17：找回失败不换地址（失败仍停在找回表单）', async () => {
  const { store, replaced } = makeOrderStore({ recoverError: { status: 403 } })
  store.init()
  store.recoverForm.value.contact = 'buyer@example.com'
  store.recoverForm.value.code = 'bad-code'
  await store.handleRecover()
  assert.equal(store.viewState.value, 'recover')
  assert.deepEqual(replaced, [])
})

test('缺陷 N17：响应只有内部 order_id 时既不查单也不换地址', async () => {
  const { store, replaced } = makeOrderStore({
    recoverData: { order_id: '77' },
    orderData: { ...SUMMARY, order_no: 'R2026001' },
  })
  store.init()
  store.recoverForm.value.contact = 'buyer@example.com'
  store.recoverForm.value.code = 'recovery-code-128'
  await store.handleRecover()
  assert.deepEqual(replaced, [])
  assert.equal(store.order.value, null)
})

test('充值单详情：桌面发起支付选择 qr 模式并本页展示二维码，不自动打开收银台', async () => {
  const payData = {
    interaction_mode: 'qr',
    qr_code: 'https://qr.example/abc',
    pay_url: 'https://cashier.example/pay',
    created_at: '2026-12-29T04:34:55Z',
  }
  const { store, calls } = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: { ...SUMMARY, stage: 'pending_payment', allowed_actions: ['pay'] },
    payData,
  })
  store.init()
  await tick()
  await store.handlePay()
  const payCall = calls.find((c) => c.path === '/gpt-recharge/orders/R2026001/pay')
  assert.ok(payCall)
  assert.deepEqual(payCall!.body, { interaction_mode: 'qr' })
  assert.equal(store.payQRCode.value, 'https://qr.example/abc')
  assert.equal(store.payCreatedAt.value, '2026-12-29T04:34:55Z')
  assert.equal(store.payPayUrl.value, 'https://cashier.example/pay')

  await store.handleRefreshQR()
  const payCalls = calls.filter((c) => c.path === '/gpt-recharge/orders/R2026001/pay')
  assert.equal(payCalls.length, 2)
  assert.deepEqual(payCalls[1].body, { interaction_mode: 'qr', force_new: true })
})

test('充值单详情：移动端不请求扫码模式，保持跳转收银台', async () => {
  const { store, calls, opened } = makeOrderStore({
    query: { biz_type: 'gpt_recharge', order_no: 'R2026001' },
    orderData: SUMMARY,
    payData: { pay_url: 'https://cashier.example/pay' },
    deviceKind: 'mobile',
  })
  store.init()
  await tick()
  await store.handlePay()
  const payCall = calls.find((c) => c.path === '/gpt-recharge/orders/R2026001/pay')
  assert.ok(payCall)
  assert.deepEqual(payCall!.body, {})
  assert.deepEqual(opened, ['https://cashier.example/pay'])
  assert.equal(store.payQRCode.value, '')
})
