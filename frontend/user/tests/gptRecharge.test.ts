import test from 'node:test'
import assert from 'node:assert/strict'
import { existsSync, readFileSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

import {
  buyerStage,
  resolveRechargeStage,
  isGptRechargeBizType,
  resolveRechargeLookup,
  reuseOrCreateRequestKey,
  GPT_RECHARGE_BIZ_TYPE,
  WALLET_RECHARGE_BIZ_TYPE,
} from '../src/utils/rechargeStage.ts'
import { createGptRechargeAPI, type RechargeHttp } from '../src/api/gptRecharge.ts'

const srcRoot = fileURLToPath(new URL('../src', import.meta.url))

// ---------------------------------------------------------------------------
// 纯函数：充值阶段聚合
// ---------------------------------------------------------------------------

const stageCases: Array<[string, boolean, string]> = [
  ['pending_payment', false, 'pending_payment'],
  ['awaiting_auth', true, 'awaiting_auth'],
  ['queued', true, 'queued'],
  ['submitting', true, 'submitting'],
  ['processing', true, 'processing'],
  ['verification', true, 'processing'],
  ['manual_review', true, 'manual_review'],
  ['refund_pending', true, 'refund_pending'],
  ['succeeded', true, 'success'],
  ['closed', true, 'closed'],
  ['refunded', true, 'refunded'],
  ['unknown_status', true, 'unknown'],
]

test('buyerStage: 后端枚举聚合为买家可读阶段，未知状态不得落到成功', () => {
  for (const [status, paid, stage] of stageCases) {
    assert.equal(
      resolveRechargeStage(status, paid),
      stage,
      `stage mismatch for ${status}`,
    )
    assert.equal(
      buyerStage(status, paid),
      `gptRecharge.stage.${stage}`,
      `i18n key mismatch for ${status}`,
    )
  }
  // 未知状态绝不展示成功
  assert.notEqual(buyerStage('unknown_status', true), 'gptRecharge.stage.success')
  assert.notEqual(buyerStage('', false), 'gptRecharge.stage.success')
})

test('buyerStage: manual_review / closed / refunded 三类终局或人工阶段都有独立文案键', () => {
  for (const stage of ['manual_review', 'closed', 'refunded']) {
    const key = buyerStage(stage, true)
    assert.equal(key, `gptRecharge.stage.${stage}`)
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

test('下单请求键：已存在则复用（双击/重试不换键），缺省才生成', () => {
  assert.equal(reuseOrCreateRequestKey('existing-key', () => 'new-key'), 'existing-key')
  let calls = 0
  const generated = reuseOrCreateRequestKey(null, () => {
    calls += 1
    return 'fresh-key'
  })
  assert.equal(generated, 'fresh-key')
  assert.equal(calls, 1)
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
}

const makeFakeHttp = () => {
  const calls: RecordedCall[] = []
  const http: RechargeHttp = {
    async get(path, options) {
      calls.push({
        method: 'GET',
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

test('API：下单 POST /gpt-recharge/orders，body 为 sku_id+contact，Idempotency-Key 头透传请求键', async () => {
  const { api, calls } = makeFakeHttp()
  await api.createOrder(
    { sku_id: 'PLUS', contact: 'buyer@example.com' },
    'idem-key-001',
  )
  assert.equal(calls.length, 1)
  const call = calls[0]
  assert.equal(call.method, 'POST')
  assert.equal(call.path, '/gpt-recharge/orders')
  assert.deepEqual(call.body, { sku_id: 'PLUS', contact: 'buyer@example.com' })
  assert.equal(call.headers['Idempotency-Key'], 'idem-key-001')
  assert.equal(call.credentials, 'same-origin')
})

test('API：找回 POST /gpt-recharge/recover，body 为联系方式 + 一次性找回码', async () => {
  const { api, calls } = makeFakeHttp()
  await api.recover({ contact: 'buyer@example.com', code: 'recovery-code-128' })
  assert.equal(calls.length, 1)
  const call = calls[0]
  assert.equal(call.method, 'POST')
  assert.equal(call.path, '/gpt-recharge/recover')
  assert.deepEqual(call.body, { contact: 'buyer@example.com', code: 'recovery-code-128' })
  assert.equal(call.credentials, 'same-origin')
})

test('API：发起支付 POST /gpt-recharge/orders/:order_no/pay，不接收客户端金额或成功状态', async () => {
  const { api, calls } = makeFakeHttp()
  await api.pay('R2026001')
  assert.equal(calls.length, 1)
  const call = calls[0]
  assert.equal(call.method, 'POST')
  assert.equal(call.path, '/gpt-recharge/orders/R2026001/pay')
  assert.deepEqual(call.body, {})
  assert.equal(call.credentials, 'same-origin')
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
})
