import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createApp, nextTick, type App } from 'vue'

// ── 纯函数测试 ──────────────────────────────────────────────────────────────

import {
  canBeginRefund,
  canConfirmRefund,
  canRefundDecision,
  canResolveUnpaid,
  canReverseReceipt,
  canReview,
  buildOrderListParams,
  isRefundableTaskStatus,
  isSettleEligible,
  permissionKeys,
  toRfc3339,
  validateRefundDecision,
  validateRechargeProof,
  validateUnpaidResolution,
} from '../src/utils/gptRecharge'

describe('gpt recharge permission gate', () => {
  it('blocks review actions when the task is frozen', () => {
    expect(canReview(permissionKeys.orderQuery, [permissionKeys.orderQuery], true)).toBe(false)
  })

  it('allows exact permission match and rejects unrelated keys', () => {
    expect(canReview(permissionKeys.orderQuery, [permissionKeys.orderQuery], false)).toBe(true)
    expect(canReview(permissionKeys.orderQuery, [permissionKeys.orderReview], false)).toBe(false)
  })
})

describe('gpt refund / reversal eligibility', () => {
  const attributed = {
    id: 201,
    disposition: 'attributed',
    refund_request_no: null,
    channel_refund_no: null,
    amount: '100.00',
    currency: 'CNY',
  }
  const exception = {
    id: 202,
    disposition: 'exception',
    refund_request_no: null,
    channel_refund_no: null,
    amount: '100.00',
    currency: 'CNY',
  }
  const inFlight = {
    id: 203,
    disposition: 'attributed',
    refund_request_no: 'RGP-RFD-203-abc',
    channel_refund_no: null,
    amount: '100.00',
    currency: 'CNY',
  }
  const alreadyRefunded = {
    id: 204,
    disposition: 'refunded',
    refund_request_no: 'RGP-RFD-204-abc',
    channel_refund_no: 'R-1',
    amount: '100.00',
    currency: 'CNY',
  }

  it('begins refund on attributed/exception receipts without an in-flight claim', () => {
    expect(canBeginRefund(attributed as any)).toBe(true)
    expect(canBeginRefund(exception as any)).toBe(true)
    expect(canBeginRefund(inFlight as any)).toBe(false)
    expect(canBeginRefund(alreadyRefunded as any)).toBe(false)
  })

  it('confirms refund only when a local claim is in flight', () => {
    expect(canConfirmRefund(inFlight as any)).toBe(true)
    expect(canConfirmRefund(attributed as any)).toBe(false)
  })

  // 缺陷 N07：已归属款（attributed）同样是"渠道真实扣回"的事实来源，必须给冲正入口；
  // 本地退款在途与已冲正 / 已退款的只读，不给入口。
  it('allows reversal on attributed and exception receipts, blocks in-flight and closed rows', () => {
    expect(canReverseReceipt(exception as any)).toBe(true)
    expect(canReverseReceipt(attributed as any)).toBe(true)
    expect(canReverseReceipt(inFlight as any)).toBe(false)
    expect(canReverseReceipt(alreadyRefunded as any)).toBe(false)
  })

  it('refund eligible task statuses follow the refund whitelist', () => {
    expect(isRefundableTaskStatus('awaiting_auth')).toBe(true)
    expect(isRefundableTaskStatus('queued')).toBe(true)
    expect(isRefundableTaskStatus('manual_review')).toBe(true)
    expect(isRefundableTaskStatus('submitting')).toBe(false)
    expect(isRefundableTaskStatus('succeeded')).toBe(false)
    expect(isRefundableTaskStatus('closed')).toBe(false)
  })

  it('settle / review is gated to in-flight review states', () => {
    expect(isSettleEligible('processing')).toBe(true)
    expect(isSettleEligible('verification')).toBe(true)
    expect(isSettleEligible('manual_review')).toBe(true)
    expect(isSettleEligible('queued')).toBe(false)
    expect(isSettleEligible('succeeded')).toBe(false)
  })

  // 判定口径由"任务状态"改为"收款行自身"（缺陷 N15）：异常款独立认领，任务状态不下沉到
  // refund_pending，只看任务会让这类钱永远缺解冻入口。业务断言保持等效——只有"处置落在
  // 可认领范围、且已经有在途请求号"的收款行，才能解冻。
  it('resolves unpaid per receipt row, independent of task status', () => {
    expect(
      canResolveUnpaid({ disposition: 'attributed', refund_request_no: 'RF-1', task: { status: 'processing' } } as any),
    ).toBe(true)
    expect(
      canResolveUnpaid({ disposition: 'exception', refund_request_no: 'RF-2', task: { status: 'manual_review' } } as any),
    ).toBe(true)
    // 没有在途请求号：无可解冻
    expect(canResolveUnpaid({ disposition: 'attributed', refund_request_no: null } as any)).toBe(false)
    // 处置不在可认领范围（已退款 / 已冲正）：只读
    expect(canResolveUnpaid({ disposition: 'refunded', refund_request_no: 'RF-3' } as any)).toBe(false)
    expect(canResolveUnpaid({ disposition: 'reversed', refund_request_no: 'RF-4' } as any)).toBe(false)
    expect(canResolveUnpaid(null)).toBe(false)
  })
})

describe('refund decision eligibility', () => {
  it('shows the entry only on attributed receipts with a frozen parent task', () => {
    expect(canRefundDecision({ disposition: 'attributed', task: { frozen_reason: 'failure_upstream' } } as any)).toBe(true)
    expect(canRefundDecision({ disposition: 'exception', task: { frozen_reason: 'x' } } as any)).toBe(false)
    expect(canRefundDecision({ disposition: 'attributed' } as any)).toBe(false)
    expect(canRefundDecision(null)).toBe(false)
  })

  it('requires an independent verification reference; a plain remark cannot substitute', () => {
    expect(validateRefundDecision({ evidence_ref: '' }).ok).toBe(false)
    expect(validateRefundDecision({ evidence_ref: '   ' }).ok).toBe(false)
    expect(validateRefundDecision({ evidence_ref: 'ticket-7' }).ok).toBe(true)
  })
})

describe('unpaid resolution evidence validation', () => {
  it('blocks submission when termination evidence is missing', () => {
    const missingTerminated = validateUnpaidResolution({ channel_terminated: false, termination_ref: '' })
    expect(missingTerminated.ok).toBe(false)
    expect(missingTerminated.missing).toContain('channel_terminated')
    expect(missingTerminated.missing).toContain('termination_ref')

    const missingRef = validateUnpaidResolution({ channel_terminated: true, termination_ref: '   ' })
    expect(missingRef.ok).toBe(false)
    expect(missingRef.missing).toContain('termination_ref')
  })

  it('passes only when channel terminated flag is set and reference is non-empty', () => {
    const ok = validateUnpaidResolution({ channel_terminated: true, termination_ref: 'EPAY-REF-123' })
    expect(ok.ok).toBe(true)
    expect(ok.missing).toEqual([])
  })
})

describe('refund proof validation', () => {
  const base = {
    original_trade_no: 'T-1',
    amount: '100.00',
    currency: 'CNY',
    evidence_ref: 'EPAY-REF-1',
  }

  it('requires trade no / amount / currency / evidence ref, and treats verified_at as optional', () => {
    const ok = validateRechargeProof(base)
    expect(ok.ok).toBe(true)
    expect(ok.missing).toEqual([])
    expect(ok.invalid).toEqual([])

    const missing = validateRechargeProof({ ...base, original_trade_no: '', amount: '', currency: '', evidence_ref: '' })
    expect(missing.ok).toBe(false)
    expect(missing.missing).toEqual(['original_trade_no', 'amount', 'currency', 'evidence_ref'])
  })

  it('rejects an unparseable verified_at but accepts a valid RFC3339 value', () => {
    const invalid = validateRechargeProof({ ...base, verified_at: 'not-a-date' })
    expect(invalid.ok).toBe(false)
    expect(invalid.invalid).toContain('verified_at')

    const good = validateRechargeProof({ ...base, verified_at: '2026-12-25T08:00:00Z' })
    expect(good.ok).toBe(true)
  })

  it('toRfc3339 returns null for empty/invalid values and an ISO string otherwise', () => {
    expect(toRfc3339('')).toBeNull()
    expect(toRfc3339(null)).toBeNull()
    expect(toRfc3339(undefined)).toBeNull()
    expect(toRfc3339('not-a-date')).toBeNull()
    const iso = toRfc3339('2026-12-25T08:00:00Z')
    expect(iso).toBe('2026-12-25T08:00:00.000Z')
  })
})

describe('order list params', () => {
  it('maps filters and pagination, dropping empty values', () => {
    const params = buildOrderListParams(
      { status: 'manual_review', contact: '138****0000', created_from: '', created_to: '' },
      3,
      50,
    )
    expect(params).toEqual({
      status: 'manual_review',
      contact: '138****0000',
      created_from: undefined,
      created_to: undefined,
      page: 3,
      page_size: 50,
    })
  })
})

// ── API 契约测试（mock client 层）─────────────────────────────────────────────

vi.mock('../src/api/client', () => ({
  api: { get: vi.fn(), post: vi.fn() },
}))

import { api } from '../src/api/client'
import { gptRechargeAPI } from '../src/api/gptRecharge'
import { adminAPI } from '../src/api/admin'

describe('gpt recharge admin API contract', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(api.get).mockResolvedValue({
      data: { data: [], pagination: { page: 1, page_size: 20, total: 0, total_page: 1 } },
    })
    vi.mocked(api.post).mockResolvedValue({ data: {} })
  })

  it('lists orders and receipts on the planned admin paths', async () => {
    await gptRechargeAPI.listOrders({ page: 1, page_size: 20, status: 'manual_review', contact: 'a@b.c' })
    expect(api.get).toHaveBeenCalledWith('/admin/gpt-recharge/orders', {
      params: { page: 1, page_size: 20, status: 'manual_review', contact: 'a@b.c' },
    })
    await gptRechargeAPI.listReceipts({ page: 1, page_size: 20, disposition: 'exception' })
    expect(api.get).toHaveBeenCalledWith('/admin/gpt-recharge/receipts', {
      params: { page: 1, page_size: 20, disposition: 'exception' },
    })
  })

  it('fetches order detail by id', async () => {
    await gptRechargeAPI.getOrder(101)
    expect(api.get).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101')
  })

  it('reveals contact through the audited support endpoint with the confirmation header', async () => {
    await gptRechargeAPI.revealContact(101)
    // 后端缺 X-Confirm-Reveal 回 428 且不解密，前端必须无条件带头。
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101/contact', {}, {
      headers: { 'X-Confirm-Reveal': '1' },
    })
  })

  it('sends the confirmation header on both card secret exports', async () => {
    await adminAPI.exportCardSecrets({ ids: [1, 2], format: 'txt' })
    expect(api.post).toHaveBeenCalledWith('/admin/card-secrets/export', { ids: [1, 2], format: 'txt' }, {
      blob: true,
      headers: { 'X-Confirm-Reveal': '1' },
    })
    await adminAPI.exportAvailableCardSecrets({ product_id: 3, sku_id: 9, limit: 5, format: 'csv' })
    expect(api.post).toHaveBeenCalledWith(
      '/admin/card-secrets/export-available',
      { product_id: 3, sku_id: 9, limit: 5, format: 'csv' },
      { blob: true, headers: { 'X-Confirm-Reveal': '1' } },
    )
  })

  it('queries the original order and sends a non-empty review reason on review', async () => {
    await gptRechargeAPI.queryOrder(101)
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101/query', {})
    await gptRechargeAPI.reviewOrder(101, { reason: '渠道已核验，落账', evidence_ref: 'EPAY-REF-1' })
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101/review', {
      reason: '渠道已核验，落账',
      evidence_ref: 'EPAY-REF-1',
    })
  })

  it('registers a refund decision bound to the target receipt and independent evidence', async () => {
    await gptRechargeAPI.refundDecision(104, { receipt_id: 204, evidence_ref: 'ticket-7' })
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/orders/104/refund-decision', {
      receipt_id: 204,
      evidence_ref: 'ticket-7',
    })
  })

  it('begins refund with an empty body (full amount only, no amount submitted)', async () => {
    await gptRechargeAPI.beginRefund(201)
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/receipts/201/begin-refund', {})
    const body = api.post.mock.calls[0]![1]
    expect(body).not.toHaveProperty('amount')
    expect(body).not.toHaveProperty('partial')
  })

  it('confirm refund / reversal / resolve carry full receipt proof and termination evidence', async () => {
    const proof = {
      original_trade_no: 'T-1',
      amount: '100.00',
      currency: 'CNY',
      verified_at: '2026-12-25T08:00:00Z',
      evidence_ref: 'EPAY-REF-1',
    }
    await gptRechargeAPI.confirmRefund(203, { ...proof, refund_request_no: 'RGP-RFD-203-abc' })
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/receipts/203/confirm-refund', expect.objectContaining({
      original_trade_no: 'T-1',
      amount: '100.00',
      currency: 'CNY',
      evidence_ref: 'EPAY-REF-1',
    }))

    await gptRechargeAPI.reverseReceipt(202, proof)
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/receipts/202/reversal', expect.objectContaining(proof))

    await gptRechargeAPI.resolveUnpaidRefund(203, {
      ...proof,
      refund_request_no: 'RGP-RFD-203-abc',
      channel_terminated: true,
      termination_ref: 'EPAY-TERM-9',
    })
    expect(api.post).toHaveBeenCalledWith(
      '/admin/gpt-recharge/receipts/203/resolve-unpaid-refund',
      expect.objectContaining({ channel_terminated: true, termination_ref: 'EPAY-TERM-9' }),
    )
  })
})

// ── 组件门禁测试（挂载页面）───────────────────────────────────────────────────

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key, locale: { value: 'zh-CN' } }),
  createI18n: () => ({ global: { locale: { value: 'zh-CN' } } }),
}))

const granted = new Set<string>()

vi.mock('../src/stores/auth', () => ({
  useAdminAuthStore: () => ({
    isSuper: false,
    permissions: [...granted],
    hasPermission: (permission: string) => granted.has(permission),
  }),
}))

const routerMock = vi.hoisted(() => ({ replaced: [] as string[] }))
vi.mock('vue-router', () => ({
  useRouter: () => ({
    replace: (path: string) => {
      routerMock.replaced.push(path)
    },
  }),
}))

vi.mock('../src/utils/confirm', () => ({ confirmAction: vi.fn() }))
vi.mock('../src/utils/notify', () => ({ notifyError: vi.fn(), notifySuccess: vi.fn(), notifyInfo: vi.fn() }))

import { confirmAction } from '../src/utils/confirm'
import { messages } from '../src/i18n'
import GptRecharge from '../src/views/admin/GptRecharge.vue'

const fixtureOrders = [
  {
    id: 101,
    parent_order_id: 10,
    child_order_id: 11,
    order_no: 'RGP-101',
    sku: 'PLUS',
    contact: '138****0000',
    status: 'manual_review',
    reason: '',
    attempt_no: 2,
    upstream_uuid: 'uuid-1',
    frozen_reason: '',
    amount: '100.00',
    currency: 'CNY',
    next_action_at: null,
    created_at: '2026-12-25T07:00:00Z',
    events: [],
  },
  {
    id: 102,
    parent_order_id: 12,
    child_order_id: 13,
    order_no: 'RGP-102',
    sku: 'PRO5',
    contact: '139****1111',
    status: 'succeeded',
    reason: '',
    attempt_no: 1,
    upstream_uuid: 'uuid-2',
    frozen_reason: '',
    amount: '50.00',
    currency: 'CNY',
    next_action_at: null,
    created_at: '2026-12-25T07:05:00Z',
    events: [],
  },
  {
    id: 103,
    parent_order_id: 14,
    child_order_id: 15,
    order_no: 'RGP-103',
    sku: 'PLUS',
    contact: '137****2222',
    status: 'manual_review',
    reason: '',
    attempt_no: 1,
    upstream_uuid: 'uuid-3',
    frozen_reason: '上游风控冻结',
    amount: '100.00',
    currency: 'CNY',
    next_action_at: null,
    created_at: '2026-12-25T07:06:00Z',
    events: [],
  },
]

const fixtureReceipts = [
  {
    id: 201,
    provider: 'epay',
    merchant_account: 'M-1',
    channel_trade_no: 'T-ATT',
    gateway_order_no: 'GP-1',
    disposition: 'attributed',
    amount: '100.00',
    currency: 'CNY',
    refund_request_no: null,
    channel_refund_no: null,
    evidence_source: 'callback',
    proof_kind: 'signed',
    audit_reason: '',
    created_at: '2026-12-25T07:01:00Z',
  },
  {
    id: 202,
    provider: 'epay',
    merchant_account: 'M-1',
    channel_trade_no: 'T-EXC',
    gateway_order_no: 'GP-2',
    disposition: 'exception',
    amount: '50.00',
    currency: 'CNY',
    refund_request_no: null,
    channel_refund_no: null,
    evidence_source: 'callback',
    proof_kind: 'signed',
    audit_reason: '',
    created_at: '2026-12-25T07:02:00Z',
  },
  {
    id: 203,
    provider: 'epay',
    merchant_account: 'M-1',
    channel_trade_no: 'T-PEND',
    gateway_order_no: 'GP-3',
    disposition: 'attributed',
    amount: '100.00',
    currency: 'CNY',
    refund_request_no: 'RGP-RFD-203-abc',
    channel_refund_no: null,
    evidence_source: 'callback',
    proof_kind: 'signed',
    audit_reason: '',
    task: { status: 'refund_pending', attempt_no: 1, frozen_reason: '' },
    created_at: '2026-12-25T07:03:00Z',
  },
  {
    id: 204,
    provider: 'epay',
    merchant_account: 'M-1',
    channel_trade_no: 'T-FRZ-BEGIN',
    gateway_order_no: 'GP-4',
    disposition: 'attributed',
    amount: '100.00',
    currency: 'CNY',
    refund_request_no: null,
    channel_refund_no: null,
    evidence_source: 'callback',
    proof_kind: 'signed',
    audit_reason: '',
    task: { id: 104, status: 'manual_review', attempt_no: 1, frozen_reason: '上游风控冻结' },
    created_at: '2026-12-25T07:04:00Z',
  },
  {
    id: 205,
    provider: 'epay',
    merchant_account: 'M-1',
    channel_trade_no: 'T-FRZ-PEND',
    gateway_order_no: 'GP-5',
    disposition: 'exception',
    amount: '50.00',
    currency: 'CNY',
    refund_request_no: 'RGP-RFD-205-abc',
    channel_refund_no: null,
    evidence_source: 'callback',
    proof_kind: 'signed',
    audit_reason: '',
    task: { status: 'refund_pending', attempt_no: 1, frozen_reason: '上游风控冻结' },
    created_at: '2026-12-25T07:05:00Z',
  },
]

let app: App | undefined
let root: HTMLDivElement

function mountPage() {
  root = document.createElement('div')
  document.body.appendChild(root)
  app = createApp(GptRecharge)
  app.mount(root)
}

async function flush() {
  await nextTick()
  await vi.waitFor(() => expect(api.get).toHaveBeenCalled())
  await nextTick()
}

async function switchToReceipts() {
  const tab = [...root.querySelectorAll('button')].find((b) => b.textContent?.includes('admin.gptRecharge.tabs.receipts'))
  tab!.click()
  await nextTick()
}

function rowFor(tradeNo: string): HTMLElement | undefined {
  return [...root.querySelectorAll('tr')].find((tr) => tr.textContent?.includes(tradeNo)) as HTMLElement | undefined
}

function buttonIn(row: HTMLElement | undefined, label: string): HTMLButtonElement | undefined {
  if (!row) return undefined
  return [...row.querySelectorAll('button')].find((b) => b.textContent?.includes(label)) as HTMLButtonElement | undefined
}

async function fillProofDialog(includeTermination: boolean) {
  await vi.waitFor(() => {
    if (!document.body.querySelector('[role="dialog"]')) throw new Error('proof dialog not open')
  })
  const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
  const evidenceInput = dialog.querySelector<HTMLTextAreaElement>('#gpt-proof-evidence')!
  evidenceInput.value = 'EPAY-REF-1'
  evidenceInput.dispatchEvent(new Event('input', { bubbles: true }))
  const verifiedInput = dialog.querySelector<HTMLInputElement>('input[type="datetime-local"]')!
  verifiedInput.value = '2026-12-25T08:00'
  verifiedInput.dispatchEvent(new Event('input', { bubbles: true }))
  if (includeTermination) {
    const terminationInput = dialog.querySelector<HTMLInputElement>('#gpt-proof-termination-ref')!
    terminationInput.value = 'EPAY-TERM-9'
    terminationInput.dispatchEvent(new Event('input', { bubbles: true }))
    dialog.querySelector<HTMLElement>('[role="checkbox"]')!.click()
  }
  await nextTick()
  return dialog
}

const listOrdersCall = () =>
  [...api.get.mock.calls].filter(([path]) => path === '/admin/gpt-recharge/orders').at(-1)
const listReceiptsCall = () =>
  [...api.get.mock.calls].filter(([path]) => path === '/admin/gpt-recharge/receipts').at(-1)

beforeEach(() => {
  vi.clearAllMocks()
  granted.clear()
  // N21 起页面按权限裁剪 tab 与首屏加载：页面用例的公共前提是"读得动订单与收款行"，
  // 各用例再按需补动作权限；无权限行为由下方"只有库存权限"用例单独覆盖。
  granted.add(permissionKeys.ordersRead)
  granted.add(permissionKeys.receiptsRead)
  vi.mocked(api.get).mockImplementation(async (path: string) => {
    if (path === '/admin/gpt-recharge/orders') {
      return { data: { data: fixtureOrders, pagination: { page: 1, page_size: 20, total: 2, total_page: 1 } } }
    }
    return { data: { data: fixtureReceipts, pagination: { page: 1, page_size: 20, total: 3, total_page: 1 } } }
  })
  vi.mocked(api.post).mockResolvedValue({ data: {} })
  vi.mocked(confirmAction).mockResolvedValue(true)
})

afterEach(() => {
  app?.unmount()
  app = undefined
  root?.remove()
})

describe('gpt recharge admin page', () => {
  it('loads orders and receipts with default pagination', async () => {
    mountPage()
    await flush()
    expect(api.get).toHaveBeenCalledWith('/admin/gpt-recharge/orders', expect.objectContaining({ params: expect.objectContaining({ page: 1, page_size: 20 }) }))
    expect(api.get).toHaveBeenCalledWith('/admin/gpt-recharge/receipts', expect.objectContaining({ params: expect.objectContaining({ page: 1, page_size: 20 }) }))
  })

  it('loads only the inventory view for an operations role that has inventory read alone', async () => {
    granted.clear()
    granted.add(permissionKeys.inventoryRead)
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === '') return { data: {} }
      return { data: { data: [], pagination: { page: 1, page_size: 20, total: 0, total_page: 1 } } }
    })
    mountPage()
    await nextTick()
    await vi.waitFor(() => expect(api.get).toHaveBeenCalled())
    const paths = [...api.get.mock.calls].map(([path]) => path)
    expect(paths).not.toContain('/admin/gpt-recharge/orders')
    expect(paths).not.toContain('/admin/gpt-recharge/receipts')
    const tabLabels = [...root.querySelectorAll('button')].map((b) => b.textContent || '')
    expect(tabLabels.some((label) => label.includes('admin.gptRecharge.tabs.orders'))).toBe(false)
    expect(tabLabels.some((label) => label.includes('admin.gptRecharge.tabs.receipts'))).toBe(false)
    expect(tabLabels.some((label) => label.includes('admin.gptRecharge.tabs.inventory'))).toBe(true)
  })

  it('bounces to /forbidden without any list request when no view permission is granted', async () => {
    granted.clear()
    routerMock.replaced.length = 0
    mountPage()
    await nextTick()
    await nextTick()
    expect(routerMock.replaced).toContain('/forbidden')
    expect(api.get).not.toHaveBeenCalled()
  })

  it('passes status / contact / time filters through to the orders API', async () => {
    mountPage()
    await flush()
    const contactInput = root.querySelector<HTMLInputElement>('#gpt-order-contact-filter')!
    contactInput.value = '1380000'
    contactInput.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()
    expect(listOrdersCall()![1]).toEqual(expect.objectContaining({ params: expect.objectContaining({ contact: '1380000' }) }))
  })

  it('shows reversal for both attributed and exception receipts, hides it while a local refund claim is in flight', async () => {
    granted.add(permissionKeys.reversal)
    mountPage()
    await flush()
    await switchToReceipts()
    expect(buttonIn(rowFor('T-ATT'), 'admin.gptRecharge.actions.reversal')).toBeDefined()
    expect(buttonIn(rowFor('T-EXC'), 'admin.gptRecharge.actions.reversal')).toBeDefined()
    expect(buttonIn(rowFor('T-PEND'), 'admin.gptRecharge.actions.reversal')).toBeUndefined()
  })

  // R06（第三轮复核 N15 残留）：同一父单下正常款被冻结时，独立异常款的收款行必须
  // 按自己的处置决定可用动作。列表把父单任务挂到每一行上，后台就会把正常款的冻结
  // 原因套到异常款，退款 / 冲正按钮一起变灰，运营无法处理本该独立处置的重复实收。
  it('keeps an independent exception row actionable when the shared parent task is frozen', async () => {
    granted.add(permissionKeys.refundBegin)
    granted.add(permissionKeys.reversal)
    const frozenParentTask = { status: 'manual_review', attempt_no: 1, frozen_reason: '上游冲正冻结' }
    const sharedParentReceipts = [
      {
        id: 301,
        order_id: 900,
        provider: 'epay',
        merchant_account: 'M-1',
        channel_trade_no: 'T-FRZ-ATT',
        gateway_order_no: 'GP-301',
        disposition: 'attributed',
        amount: '100.00',
        currency: 'CNY',
        refund_request_no: null,
        channel_refund_no: null,
        evidence_source: 'callback',
        proof_kind: 'signed',
        audit_reason: '',
        task: frozenParentTask,
        created_at: '2026-12-25T07:10:00Z',
      },
      {
        id: 302,
        order_id: 900,
        provider: 'epay',
        merchant_account: 'M-1',
        channel_trade_no: 'T-FRZ-EXC',
        gateway_order_no: 'GP-302',
        disposition: 'exception',
        amount: '50.00',
        currency: 'CNY',
        refund_request_no: null,
        channel_refund_no: null,
        evidence_source: 'callback',
        proof_kind: 'signed',
        audit_reason: '',
        task: frozenParentTask,
        created_at: '2026-12-25T07:11:00Z',
      },
    ]
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === '/admin/gpt-recharge/orders') {
        return { data: { data: fixtureOrders, pagination: { page: 1, page_size: 20, total: 2, total_page: 1 } } }
      }
      return { data: { data: sharedParentReceipts, pagination: { page: 1, page_size: 20, total: 2, total_page: 1 } } }
    })
    mountPage()
    await flush()
    await switchToReceipts()

    // 正常款自己冻结：退款入口必须仍然禁用。
    expect(buttonIn(rowFor('T-FRZ-ATT'), 'admin.gptRecharge.actions.beginRefund')?.disabled).toBe(true)
    // 独立异常款：不因父单任务的冻结原因被连带禁用。
    expect(buttonIn(rowFor('T-FRZ-EXC'), 'admin.gptRecharge.actions.beginRefund')?.disabled).toBe(false)
    expect(buttonIn(rowFor('T-FRZ-EXC'), 'admin.gptRecharge.actions.reversal')?.disabled).toBe(false)
  })

  it('exposes no free amount input on the refund path (full refund only)', async () => {
    mountPage()
    await flush()
    expect(root.querySelector('#gpt-refund-amount')).toBeNull()
    expect(root.textContent).toContain('admin.gptRecharge.refund.fullOnly')
  })

  it('blocks unpaid resolution until termination evidence is provided, then submits once', async () => {
    granted.add(permissionKeys.resolveUnpaid)
    mountPage()
    await flush()
    await switchToReceipts()
    const pendingRow = rowFor('T-PEND')
    buttonIn(pendingRow, 'admin.gptRecharge.actions.resolve')!.click()
    await vi.waitFor(() => {
      if (!document.body.querySelector('[role="dialog"]')) throw new Error('proof dialog not open')
    })

    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    const submitBtn = [...dialog.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('admin.common.confirm'),
    ) as HTMLButtonElement
    expect(submitBtn.disabled).toBe(true)
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/203/resolve-unpaid-refund', expect.anything())

    const evidenceInput = dialog.querySelector<HTMLTextAreaElement>('#gpt-proof-evidence')!
    evidenceInput.value = 'EPAY-REF-1'
    evidenceInput.dispatchEvent(new Event('input', { bubbles: true }))
    const verifiedInput = dialog.querySelector<HTMLInputElement>('input[type="datetime-local"]')!
    verifiedInput.value = '2026-12-25T08:00'
    verifiedInput.dispatchEvent(new Event('input', { bubbles: true }))
    const terminationInput = dialog.querySelector<HTMLInputElement>('#gpt-proof-termination-ref')!
    terminationInput.value = 'EPAY-TERM-9'
    terminationInput.dispatchEvent(new Event('input', { bubbles: true }))
    const checkbox = dialog.querySelector<HTMLElement>('[role="checkbox"]')!
    checkbox.click()
    await nextTick()
    expect(submitBtn.disabled).toBe(false)

    submitBtn.click()
    await vi.waitFor(() =>
      expect(api.post).toHaveBeenCalledWith(
        '/admin/gpt-recharge/receipts/203/resolve-unpaid-refund',
        expect.objectContaining({ channel_terminated: true, termination_ref: 'EPAY-TERM-9' }),
      ),
    )
    expect(api.post).toHaveBeenCalledTimes(1)
  })

  it('review action shows current attempt and stays gated to eligible states', async () => {
    granted.add(permissionKeys.orderReview)
    mountPage()
    await flush()
    const reviewable = rowFor('RGP-101')
    const closed = rowFor('RGP-102')
    expect(reviewable?.textContent).toContain('2')
    expect(buttonIn(closed, 'admin.gptRecharge.actions.review')).toBeUndefined()
  })

  it('review blocks submission until a non-empty reason is provided, then sends it', async () => {
    granted.add(permissionKeys.orderReview)
    mountPage()
    await flush()
    buttonIn(rowFor('RGP-101'), 'admin.gptRecharge.actions.review')!.click()
    await vi.waitFor(() => {
      if (!document.body.querySelector('[role="dialog"]')) throw new Error('review dialog not open')
    })
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    const submitBtn = [...dialog.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('admin.common.confirm'),
    ) as HTMLButtonElement
    expect(submitBtn.disabled).toBe(true)
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/orders/101/review', expect.anything())

    const reasonInput = dialog.querySelector<HTMLTextAreaElement>('#gpt-review-reason')!
    reasonInput.value = '渠道已核验，落账'
    reasonInput.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()
    expect(submitBtn.disabled).toBe(false)
    submitBtn.click()
    await vi.waitFor(() =>
      expect(api.post).toHaveBeenCalledWith(
        '/admin/gpt-recharge/orders/101/review',
        expect.objectContaining({ reason: '渠道已核验，落账' }),
      ),
    )
  })

  it('submits a fund action only once despite repeated clicks', async () => {
    granted.add(permissionKeys.refundBegin)
    mountPage()
    await flush()
    await switchToReceipts()
    const row = rowFor('T-ATT')
    const beginBtn = buttonIn(row, 'admin.gptRecharge.actions.beginRefund')!
    beginBtn.click()
    beginBtn.click()
    await nextTick()
    expect(api.post).toHaveBeenCalledTimes(1)
  })

  it('echoes the backend rejection reason instead of failing silently', async () => {
    granted.add(permissionKeys.refundBegin)
    vi.mocked(api.post).mockRejectedValueOnce(new Error('recharge refund already in flight'))
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-ATT'), 'admin.gptRecharge.actions.beginRefund')!.click()
    await vi.waitFor(() => expect(root.textContent).toContain('recharge refund already in flight'))
  })

  // 缺陷 N08：补查（query）是只读动作——只查原请求、绝不落账，冻结任务恰恰最需要它，
  // 不得被冻结原因禁用；审阅结论仍必须在非冻结态才能登记。
  it('keeps read-only requery available for frozen orders while review stays blocked', async () => {
    granted.add(permissionKeys.orderQuery)
    granted.add(permissionKeys.orderReview)
    mountPage()
    await flush()
    const frozenRow = rowFor('RGP-103')
    const queryBtn = buttonIn(frozenRow, 'admin.gptRecharge.actions.query')!
    const reviewBtn = buttonIn(frozenRow, 'admin.gptRecharge.actions.review')!
    expect(queryBtn.disabled).toBe(false)
    expect(reviewBtn.disabled).toBe(true)
    reviewBtn.click()
    await nextTick()
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/orders/103/review', expect.anything())
  })

  it('freezes receipt fund actions: eligible buttons stay disabled and do not post', async () => {
    granted.add(permissionKeys.refundBegin)
    granted.add(permissionKeys.refundConfirm)
    granted.add(permissionKeys.reversal)
    granted.add(permissionKeys.resolveUnpaid)
    mountPage()
    await flush()
    await switchToReceipts()

    const frozenBeginRow = rowFor('T-FRZ-BEGIN')
    const beginBtn = buttonIn(frozenBeginRow, 'admin.gptRecharge.actions.beginRefund')!
    expect(beginBtn.disabled).toBe(true)
    beginBtn.click()
    await nextTick()

    const frozenPendingRow = rowFor('T-FRZ-PEND')
    // 冲正在本地退款在途时不给入口（退款与冲正互斥，与冻结无关）。
    expect(buttonIn(frozenPendingRow, 'admin.gptRecharge.actions.reversal')).toBeUndefined()
    // T-FRZ-PEND 是独立异常款：父单任务的冻结原因属于那笔正常款，不属于它。按本行自身
    // 处置（退款已在途）决定可用动作——渠道退成功后必须能落账（缺陷 N15 残留 R06）。
    // 落账仍要填渠道凭证，所以"可点"不等于"会直接发请求"。
    const confirmBtn = buttonIn(frozenPendingRow, 'admin.gptRecharge.actions.confirmRefund')!
    expect(confirmBtn.disabled).toBe(false)
    const resolveBtn = buttonIn(frozenPendingRow, 'admin.gptRecharge.actions.resolve')!
    expect(resolveBtn.disabled).toBe(false)
    // 仍然受"先确认再填终止证据"的双重拦截，点击不会直接发请求。
    resolveBtn.click()
    await flush()
    // 确认通过后必须真的打开解冻弹窗：只断言"按钮可点"守不住"守卫是否放行 resolve"，
    // 去掉 mode==='resolve' 例外时这里会因没弹窗而失败（缺陷 N15 的入口守卫）。
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement | null
    expect(dialog).not.toBeNull()
    expect(dialog!.querySelector('#gpt-proof-termination-ref')).not.toBeNull()
    expect(api.post).not.toHaveBeenCalledWith(
      '/admin/gpt-recharge/receipts/205/resolve-unpaid-refund',
      expect.anything(),
    )
    document.body.querySelectorAll('[role="dialog"]').forEach((node) => node.remove())
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/204/begin-refund', expect.anything())
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/205/confirm-refund', expect.anything())
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/205/reversal', expect.anything())
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/205/resolve-unpaid-refund', expect.anything())
  })

  it('hides the refund decision entry without the finance permission', async () => {
    mountPage()
    await flush()
    await switchToReceipts()
    expect(buttonIn(rowFor('T-FRZ-BEGIN'), 'admin.gptRecharge.actions.refundDecision')).toBeUndefined()
  })

  it('registers a decision from the frozen attributed row without posting a refund claim', async () => {
    granted.add(permissionKeys.refundDecision)
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-FRZ-BEGIN'), 'admin.gptRecharge.actions.refundDecision')!.click()
    await vi.waitFor(() => expect(document.body.querySelector('[role="dialog"]')).toBeTruthy())
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    const submitBtn = [...dialog.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('admin.common.confirm'),
    ) as HTMLButtonElement
    // 独立核实证据未填前提交按钮保持禁用；普通备注不能替代证据引用。
    expect(submitBtn.disabled).toBe(true)
    const evidenceInput = dialog.querySelector<HTMLTextAreaElement>('#gpt-decision-evidence')!
    evidenceInput.value = 'ticket-7'
    evidenceInput.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()
    expect(submitBtn.disabled).toBe(false)
    submitBtn.click()
    await vi.waitFor(() =>
      expect(api.post).toHaveBeenCalledWith(
        '/admin/gpt-recharge/orders/104/refund-decision',
        expect.objectContaining({ receipt_id: 204, evidence_ref: 'ticket-7' }),
      ),
    )
    // 裁决不是退款认领：不得自动发起 begin-refund / confirm-refund。
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/204/begin-refund', expect.anything())
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/204/confirm-refund', expect.anything())
  })

  it('shows the stale-data prompt on backend rejection without posting a refund claim', async () => {
    granted.add(permissionKeys.refundDecision)
    vi.mocked(api.post).mockRejectedValueOnce(new Error('recharge decision invalid'))
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-FRZ-BEGIN'), 'admin.gptRecharge.actions.refundDecision')!.click()
    await vi.waitFor(() => expect(document.body.querySelector('[role="dialog"]')).toBeTruthy())
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    const evidenceInput = dialog.querySelector<HTMLTextAreaElement>('#gpt-decision-evidence')!
    evidenceInput.value = 'ticket-7'
    evidenceInput.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()
    const submitBtn = [...dialog.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('admin.common.confirm'),
    ) as HTMLButtonElement
    submitBtn.click()
    await vi.waitFor(() => expect(dialog.textContent).toContain('admin.gptRecharge.decision.stale'))
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/204/begin-refund', expect.anything())
  })

  it('confirm refund declines without posting when the admin cancels the confirmation', async () => {
    granted.add(permissionKeys.refundConfirm)
    vi.mocked(confirmAction).mockResolvedValueOnce(false)
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-PEND'), 'admin.gptRecharge.actions.confirmRefund')!.click()
    await nextTick()
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/203/confirm-refund', expect.anything())
  })

  it('unfreeze declines without posting when the admin cancels the confirmation', async () => {
    granted.add(permissionKeys.resolveUnpaid)
    vi.mocked(confirmAction).mockResolvedValueOnce(false)
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-PEND'), 'admin.gptRecharge.actions.resolve')!.click()
    await nextTick()
    expect(api.post).not.toHaveBeenCalledWith('/admin/gpt-recharge/receipts/203/resolve-unpaid-refund', expect.anything())
  })

  it('confirm refund submits only once despite repeated submit clicks', async () => {
    granted.add(permissionKeys.refundConfirm)
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-PEND'), 'admin.gptRecharge.actions.confirmRefund')!.click()
    await nextTick()
    await fillProofDialog(false)
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    const submitBtn = [...dialog.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('admin.common.confirm'),
    ) as HTMLButtonElement
    submitBtn.click()
    submitBtn.click()
    await vi.waitFor(() =>
      expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/receipts/203/confirm-refund', expect.anything()),
    )
    expect(api.post.mock.calls.filter(([p]) => p === '/admin/gpt-recharge/receipts/203/confirm-refund')).toHaveLength(1)
  })

  it('reversal submits only once despite repeated submit clicks', async () => {
    granted.add(permissionKeys.reversal)
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-EXC'), 'admin.gptRecharge.actions.reversal')!.click()
    await nextTick()
    await fillProofDialog(false)
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    const submitBtn = [...dialog.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('admin.common.confirm'),
    ) as HTMLButtonElement
    submitBtn.click()
    submitBtn.click()
    await vi.waitFor(() =>
      expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/receipts/202/reversal', expect.anything()),
    )
    expect(api.post.mock.calls.filter(([p]) => p === '/admin/gpt-recharge/receipts/202/reversal')).toHaveLength(1)
  })

  it('unfreeze submits only once despite repeated submit clicks', async () => {
    granted.add(permissionKeys.resolveUnpaid)
    mountPage()
    await flush()
    await switchToReceipts()
    buttonIn(rowFor('T-PEND'), 'admin.gptRecharge.actions.resolve')!.click()
    await nextTick()
    await fillProofDialog(true)
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    const submitBtn = [...dialog.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('admin.common.confirm'),
    ) as HTMLButtonElement
    submitBtn.click()
    submitBtn.click()
    await vi.waitFor(() =>
      expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/receipts/203/resolve-unpaid-refund', expect.anything()),
    )
    expect(api.post.mock.calls.filter(([p]) => p === '/admin/gpt-recharge/receipts/203/resolve-unpaid-refund')).toHaveLength(1)
  })

  // ── 会话脱敏查看（reveal-session）：二次确认 / 确认头 / 410 擦除 / 权限门禁 ─────────────

  const revealSessionPath = '/admin/gpt-recharge/orders/101/reveal-session'

  function buttonByLabel(container: HTMLElement, label: string): HTMLButtonElement | undefined {
    return [...container.querySelectorAll('button')].find((b) => b.textContent?.includes(label)) as
      | HTMLButtonElement
      | undefined
  }

  async function openOrderDetail(): Promise<HTMLElement> {
    const row = rowFor('RGP-101')
    buttonIn(row, 'admin.gptRecharge.actions.detail')!.click()
    await vi.waitFor(() => expect(api.get).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101'))
    await nextTick()
    const dialog = document.body.querySelector('[role="dialog"]') as HTMLElement
    expect(dialog).not.toBeNull()
    return dialog
  }

  function mockOrderDetail() {
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === '/admin/gpt-recharge/orders/101') {
        return { data: { data: { ...fixtureOrders[0], session_email_masked: 'b***@e***.com' } } }
      }
      if (path === '/admin/gpt-recharge/orders') {
        return { data: { data: fixtureOrders, pagination: { page: 1, page_size: 20, total: 2, total_page: 1 } } }
      }
      return { data: { data: fixtureReceipts, pagination: { page: 1, page_size: 20, total: 3, total_page: 1 } } }
    })
  }

  it('reveal session asks for confirmation first and does not post when cancelled', async () => {
    granted.add(permissionKeys.orderRead)
    granted.add(permissionKeys.sessionReveal)
    mockOrderDetail()
    vi.mocked(confirmAction).mockResolvedValueOnce(false)
    mountPage()
    await flush()

    const dialog = await openOrderDetail()
    buttonByLabel(dialog, 'admin.gptRecharge.actions.revealSession')!.click()
    await nextTick()

    expect(confirmAction).toHaveBeenCalledTimes(1)
    expect(api.post).not.toHaveBeenCalledWith(revealSessionPath, expect.anything())
  })

  it('reveal session sends the X-Confirm-Reveal header after confirmation', async () => {
    granted.add(permissionKeys.orderRead)
    granted.add(permissionKeys.sessionReveal)
    mockOrderDetail()
    vi.mocked(api.post).mockResolvedValueOnce({
      data: {
        data: {
          session_state: 'attached',
          email: 'buyer@example.com',
          account: 'acc***',
          erased_at: null,
          evidence_fingerprint: 'fp-123',
          revealable: true,
        },
      },
    })
    mountPage()
    await flush()

    const dialog = await openOrderDetail()
    buttonByLabel(dialog, 'admin.gptRecharge.actions.revealSession')!.click()
    await vi.waitFor(() => expect(api.post).toHaveBeenCalledWith(revealSessionPath, {}, expect.objectContaining({
      headers: { 'X-Confirm-Reveal': '1' },
    })))
  })

  it('reveal session shows the erased message and never displays the email on 410', async () => {
    granted.add(permissionKeys.orderRead)
    granted.add(permissionKeys.sessionReveal)
    mockOrderDetail()
    vi.mocked(api.post).mockRejectedValueOnce(new Error('凭据已按策略擦除'))
    mountPage()
    await flush()

    const dialog = await openOrderDetail()
    buttonByLabel(dialog, 'admin.gptRecharge.actions.revealSession')!.click()
    await vi.waitFor(() => expect(dialog.textContent).toContain('凭据已按策略擦除'))

    // 410 后 detailSession 不落地，会话子块（状态 / 账号 / 指纹）不出现，也不带出完整邮箱。
    expect(dialog.textContent).not.toContain('admin.gptRecharge.detail.sessionState')
    expect(dialog.textContent).not.toContain('buyer@example.com')
  })

  it('hides the reveal-session button without the session reveal permission', async () => {
    granted.add(permissionKeys.orderRead)
    mockOrderDetail()
    mountPage()
    await flush()

    const dialog = await openOrderDetail()
    expect(buttonByLabel(dialog, 'admin.gptRecharge.actions.revealSession')).toBeUndefined()
    expect(api.post).not.toHaveBeenCalledWith(revealSessionPath, expect.anything())
  })

  it('passes receipt filters through to the receipts API', async () => {
    mountPage()
    await flush()
    await switchToReceipts()

    const card = root.querySelector('#gpt-receipt-trade-no')!.closest('.rounded-xl') as HTMLElement
    const trigger = card.querySelector('button[aria-haspopup="listbox"], [role="combobox"]') as HTMLButtonElement
    trigger.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, key: 'Enter' }))
    await nextTick()
    const option = [...document.body.querySelectorAll<HTMLElement>('[role="option"]')].find((o) =>
      o.textContent?.includes('exception'),
    ) as HTMLElement
    option.dispatchEvent(new KeyboardEvent('keydown', { bubbles: true, key: 'Enter' }))
    await nextTick()

    const tradeInput = card.querySelector<HTMLInputElement>('#gpt-receipt-trade-no')!
    tradeInput.value = 'T-EXC'
    tradeInput.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()

    const fromInput = card.querySelector<HTMLInputElement>('#gpt-receipt-created-from')!
    const toInput = card.querySelector<HTMLInputElement>('#gpt-receipt-created-to')!
    fromInput.value = '2026-12-01T00:00'
    toInput.value = '2026-12-25T23:59'
    fromInput.dispatchEvent(new Event('input', { bubbles: true }))
    toInput.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()

    expect(listReceiptsCall()![1]).toEqual(
      expect.objectContaining({
        params: expect.objectContaining({
          disposition: 'exception',
          trade_no: 'T-EXC',
          created_from: '2026-12-01T00:00',
          created_to: '2026-12-25T23:59',
        }),
      }),
    )
  })
})

function flattenKeys(node: unknown, prefix: string, acc: Set<string>): void {
  if (node && typeof node === 'object') {
    for (const [k, v] of Object.entries(node as Record<string, unknown>)) {
      flattenKeys(v, prefix ? `${prefix}.${k}` : k, acc)
    }
  } else {
    acc.add(prefix)
  }
}

describe('i18n locale parity', () => {
  it('zh-CN / zh-TW / en-US expose the same key set', () => {
    const locales = Object.keys(messages)
    const sets = locales.map((locale) => {
      const acc = new Set<string>()
      flattenKeys(messages[locale], '', acc)
      return [...acc].sort()
    })
    for (let i = 1; i < sets.length; i += 1) {
      expect(sets[i]).toEqual(sets[0])
    }
  })
})
