import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createApp, nextTick, type App } from 'vue'

// ── 纯函数测试 ──────────────────────────────────────────────────────────────

import {
  canBeginRefund,
  canConfirmRefund,
  canResolveUnpaid,
  canReverseReceipt,
  canReview,
  buildOrderListParams,
  isRefundableTaskStatus,
  isSettleEligible,
  permissionKeys,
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

  it('shows reversal only for exception (unattributed) receipts, never for attributed ones', () => {
    expect(canReverseReceipt(exception as any)).toBe(true)
    expect(canReverseReceipt(attributed as any)).toBe(false)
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

  it('resolves unpaid only from refund_pending state', () => {
    expect(canResolveUnpaid({ status: 'refund_pending' } as any)).toBe(true)
    expect(canResolveUnpaid({ status: 'awaiting_auth' } as any)).toBe(false)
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

  it('reveals contact through the audited support endpoint', async () => {
    await gptRechargeAPI.revealContact(101)
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101/contact', {})
  })

  it('queries the original order and sends the current attempt number on review', async () => {
    await gptRechargeAPI.queryOrder(101)
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101/query', {})
    await gptRechargeAPI.reviewOrder(101, { attempt_no: 2, evidence_ref: 'EPAY-REF-1' })
    expect(api.post).toHaveBeenCalledWith('/admin/gpt-recharge/orders/101/review', {
      attempt_no: 2,
      evidence_ref: 'EPAY-REF-1',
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
    hasPermission: (permission: string) => granted.has(permission),
  }),
}))

vi.mock('../src/utils/confirm', () => ({ confirmAction: vi.fn() }))
vi.mock('../src/utils/notify', () => ({ notifyError: vi.fn(), notifySuccess: vi.fn(), notifyInfo: vi.fn() }))

import { confirmAction } from '../src/utils/confirm'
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
    task: { status: 'refund_pending', attempt_no: 1 },
    created_at: '2026-12-25T07:03:00Z',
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

const listOrdersCall = () =>
  [...api.get.mock.calls].filter(([path]) => path === '/admin/gpt-recharge/orders').at(-1)

beforeEach(() => {
  vi.clearAllMocks()
  granted.clear()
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

  it('passes status / contact / time filters through to the orders API', async () => {
    mountPage()
    await flush()
    const contactInput = root.querySelector<HTMLInputElement>('#gpt-order-contact-filter')!
    contactInput.value = '1380000'
    contactInput.dispatchEvent(new Event('input', { bubbles: true }))
    await nextTick()
    expect(listOrdersCall()![1]).toEqual(expect.objectContaining({ params: expect.objectContaining({ contact: '1380000' }) }))
  })

  it('hides reversal for attributed receipts and shows it only for exception ones', async () => {
    granted.add(permissionKeys.reversal)
    mountPage()
    await flush()
    await switchToReceipts()
    const attributedRow = rowFor('T-ATT')
    const exceptionRow = rowFor('T-EXC')
    expect(buttonIn(attributedRow, 'admin.gptRecharge.actions.reversal')).toBeUndefined()
    expect(buttonIn(exceptionRow, 'admin.gptRecharge.actions.reversal')).toBeDefined()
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
    await nextTick()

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
})
