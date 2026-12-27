<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { gptRechargeAPI, type RechargeInventoryRow, type RechargeReceiptItem, type RechargeRequeryConclusion, type RechargeSessionReveal, type RechargeTaskItem } from '@/api/gptRecharge'
import { adminAPI } from '@/api/admin'
import type { AdminProduct } from '@/api/types'
import { useAdminAuthStore } from '@/stores/auth'
import { confirmAction } from '@/utils/confirm'
import { formatDate, formatMoney } from '@/utils/format'
import { RECHARGE_FULFILLMENT_TYPE, usesRechargeCardSecrets } from '@/utils/fulfillment'
import {
  buildOrderListParams,
  buildReceiptListParams,
  canBeginRefund,
  canConfirmRefund,
  canRefundDecision,
  canResolveUnpaid,
  canReverseReceipt,
  isRechargeAdminTabVisible,
  hasReceiptEvidenceConflict,
  isSettleEligible,
  permissionKeys,
  requeryOutcomeLabelKey,
  resolveRechargeAdminTab,
  toRfc3339,
  validateRefundDecision,
  validateRechargeProof,
  validateReversalAmount,
  validateUnpaidResolution,
  type RechargeAdminTab,
} from '@/utils/gptRecharge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import TableSkeleton from '@/components/TableSkeleton.vue'
import ListPagination from '@/components/ListPagination.vue'
import { Dialog, DialogHeader, DialogTitle, DialogScrollContent } from '@/components/ui/dialog'
import { Textarea } from '@/components/ui/textarea'
import { Checkbox } from '@/components/ui/checkbox'
import { Label } from '@/components/ui/label'

const auth = useAdminAuthStore()
const { t } = useI18n()
const router = useRouter()

const can = (key: string) => auth.hasPermission(key)

const orderFrozen = (order: RechargeTaskItem | null | undefined) => Boolean(order?.frozen_reason)
// 冻结只约束"已归属正常款"：异常实收 / 待核流水没有订单归属，后端给它们也不挂
// 父单任务。这里再显式按本行处置判定一次，避免父单任务被误挂时把正常款的冻结原因
// 连带套到独立收款行，让退款与冲正按钮一起变灰（缺陷 N15 残留）。
const receiptFrozen = (receipt: RechargeReceiptItem | null | undefined) =>
  receipt?.disposition === 'attributed' && Boolean(receipt?.task?.frozen_reason)

const loadingOrders = ref(true)
const loadingReceipts = ref(true)
const orders = ref<RechargeTaskItem[]>([])
const receipts = ref<RechargeReceiptItem[]>([])
const ordersPagination = ref({ page: 1, page_size: 20, total: 0, total_page: 1 })
const receiptsPagination = ref({ page: 1, page_size: 20, total: 0, total_page: 1 })
// 运营只持库存只读权限时，页面直接落在库存视图：默认停在无权限的订单页只会
// 让运营看到一串 403（缺陷 N21）。判据与菜单/路由守卫共用同一组权限键。
const canReadOrders = isRechargeAdminTabVisible('orders', can)
const canReadReceipts = isRechargeAdminTabVisible('receipts', can)
const canReadInventory = isRechargeAdminTabVisible('inventory', can)
const initialTab = resolveRechargeAdminTab(can)
const activeTab = ref<RechargeAdminTab | null>(initialTab)
const pageError = ref('')

const orderFilters = reactive({ status: '', contact: '', created_from: '', created_to: '' })
const receiptFilters = reactive({ disposition: '', trade_no: '', created_from: '', created_to: '' })

const busyAction = ref<string | null>(null)
const actionError = ref('')

// ── 列表加载 ────────────────────────────────────────────────────────────────

const fetchOrders = async (page = 1) => {
  loadingOrders.value = true
  pageError.value = ''
  try {
    const response = await gptRechargeAPI.listOrders(
      buildOrderListParams(
        { ...orderFilters, status: orderFilters.status === '__all__' ? '' : orderFilters.status },
        page,
        ordersPagination.value.page_size,
      ),
    )
    orders.value = response.data.data || []
    ordersPagination.value = response.data.pagination || ordersPagination.value
  } catch (error) {
    pageError.value = error instanceof Error ? error.message : String(error)
    orders.value = []
  } finally {
    loadingOrders.value = false
  }
}

const fetchReceipts = async (page = 1) => {
  loadingReceipts.value = true
  try {
    const response = await gptRechargeAPI.listReceipts(
      buildReceiptListParams(
        { ...receiptFilters, disposition: receiptFilters.disposition === '__all__' ? '' : receiptFilters.disposition },
        page,
        receiptsPagination.value.page_size,
      ),
    )
    receipts.value = response.data.data || []
    receiptsPagination.value = response.data.pagination || receiptsPagination.value
  } catch (error) {
    pageError.value = error instanceof Error ? error.message : String(error)
    receipts.value = []
  } finally {
    loadingReceipts.value = false
  }
}

const handleOrderSearch = () => fetchOrders(1)
const handleReceiptSearch = () => fetchReceipts(1)

const changeOrderPage = (page: number) => fetchOrders(page)
const changeReceiptPage = (page: number) => fetchReceipts(page)


// 最近一次只读补查的结论：只在本次页面会话内提示，刷新后以详情页 last_requery 为准。
const queryConclusion = ref<RechargeRequeryConclusion | null>(null)

// ── 任务详情（时间线 + 脱敏联系方式审计查看）──────────────────────────────────

const detailOrder = ref<RechargeTaskItem | null>(null)
const detailContact = ref('')
const detailSession = ref<RechargeSessionReveal | null>(null)

const openDetail = async (order: RechargeTaskItem) => {
  detailOrder.value = order
  detailContact.value = ''
  detailSession.value = null
  actionError.value = ''
  try {
    const response = await gptRechargeAPI.getOrder(order.id)
    detailOrder.value = response.data.data || order
  } catch (error) {
    actionError.value = error instanceof Error ? error.message : String(error)
  }
}

const handleRevealContact = async (order: RechargeTaskItem) => {
  if (busyAction.value) return
  busyAction.value = `contact:${order.id}`
  actionError.value = ''
  try {
    const response = await gptRechargeAPI.revealContact(order.id)
    detailContact.value = response.data.data?.contact || ''
  } catch (error) {
    actionError.value = error instanceof Error ? error.message : String(error)
  } finally {
    busyAction.value = null
  }
}

// 会话脱敏查看：先弹二次确认，再带确认头请求；后端只回受控邮箱与掩码账号 / 指纹，
// 令牌与密文原文不下发，每次查看都在后端留审计记录。
const handleRevealSession = async (order: RechargeTaskItem) => {
  if (busyAction.value) return
  let confirmed = false
  try {
    confirmed = await confirmAction({
      title: t('admin.gptRecharge.revealSession.title'),
      description: [{ text: t('admin.gptRecharge.revealSession.warning'), tone: 'danger' }],
      confirmText: t('admin.gptRecharge.revealSession.confirm'),
      variant: 'destructive',
    })
  } catch {
    return
  }
  if (!confirmed) return
  busyAction.value = `session:${order.id}`
  actionError.value = ''
  try {
    const response = await gptRechargeAPI.revealSession(order.id)
    detailSession.value = response.data.data || null
  } catch (error) {
    actionError.value = error instanceof Error ? error.message : String(error)
  } finally {
    busyAction.value = null
  }
}

// ── 任务级动作：人工查单 / 复核登记证据 ──────────────────────────────────────

const reviewTarget = ref<RechargeTaskItem | null>(null)
const reviewReason = ref('')
const reviewEvidence = ref('')
const reviewBusy = ref(false)

const openReview = (order: RechargeTaskItem) => {
  reviewTarget.value = order
  reviewReason.value = ''
  reviewEvidence.value = ''
  actionError.value = ''
}

const reviewValidation = () => reviewReason.value.trim().length > 0

const submitReview = async () => {
  if (!reviewTarget.value || reviewBusy.value || orderFrozen(reviewTarget.value)) return
  if (!reviewValidation()) return
  reviewBusy.value = true
  actionError.value = ''
  try {
    await gptRechargeAPI.reviewOrder(reviewTarget.value.id, {
      reason: reviewReason.value.trim(),
      evidence_ref: reviewEvidence.value.trim() || undefined,
    })
    reviewTarget.value = null
    await fetchOrders(ordersPagination.value.page)
  } catch (error) {
    actionError.value = error instanceof Error ? error.message : String(error)
  } finally {
    reviewBusy.value = false
  }
}

// 补查是只读动作（只查原请求、绝不落账），冻结任务恰恰最需要它：冲正或收款冲突抢先
// 冻结时受理回执只落成迟到证据，这里必须让财务还能查到"上游到底建没建单"（缺陷 N08）。
const handleQuery = async (order: RechargeTaskItem) => {
  if (busyAction.value) return
  busyAction.value = `query:${order.id}`
  actionError.value = ''
  try {
    const response = await gptRechargeAPI.queryOrder(order.id)
    // 后端把本次只读补查的脱敏结论直接回给后台（未查到 / 结果冲突 / 上游称成功）。
    // 只展示，不据此核销任何东西——裁决仍走人工复核（缺陷 5 / S04）。
    queryConclusion.value = response.data.data?.conclusion || null
    await fetchOrders(ordersPagination.value.page)
  } catch (error) {
    actionError.value = error instanceof Error ? error.message : String(error)
  } finally {
    busyAction.value = null
  }
}

// ── 收款行资金动作 ───────────────────────────────────────────────────────────

type ProofMode = 'confirm' | 'reversal' | 'resolve'

const proofTarget = ref<RechargeReceiptItem | null>(null)
const proofMode = ref<ProofMode>('confirm')
const proofForm = reactive({
  original_trade_no: '',
  amount: '',
  currency: '',
  verified_at: '',
  evidence_ref: '',
  channel_refund_no: '',
  channel_terminated: false,
  termination_ref: '',
})
const proofBusy = ref(false)

const resetProofForm = (receipt: RechargeReceiptItem, mode: ProofMode) => {
  proofForm.original_trade_no = receipt.channel_trade_no || ''
  proofForm.amount = receipt.amount || ''
  proofForm.currency = receipt.currency || ''
  proofForm.verified_at = ''
  proofForm.evidence_ref = ''
  proofForm.channel_refund_no = ''
  proofForm.channel_terminated = false
  proofForm.termination_ref = ''
  proofMode.value = mode
  proofTarget.value = receipt
  actionError.value = ''
}

const openProofWithConfirm = async (receipt: RechargeReceiptItem, mode: ProofMode) => {
  // 解冻是异常款唯一的出口：任务被冻结（往往正是这条钱引起的）时仍要能进去处理这条
  // 收款行；落账与冲正直接改变资金归属，冻结期间继续关闭（缺陷 N15）。
  if (busyAction.value) return
  if (mode !== 'resolve' && receiptFrozen(receipt)) return
  busyAction.value = `proof:${mode}:${receipt.id}`
  actionError.value = ''
  const title =
    mode === 'confirm'
      ? t('admin.gptRecharge.refund.confirmTitle')
      : mode === 'resolve'
        ? t('admin.gptRecharge.resolve.title')
        : t('admin.gptRecharge.actions.reversal')
  const warning =
    mode === 'confirm'
      ? t('admin.gptRecharge.refund.confirmWarning')
      : mode === 'resolve'
        ? t('admin.gptRecharge.resolve.warning')
        : t('admin.gptRecharge.reversal.warning')
  const confirmText =
    mode === 'confirm'
      ? t('admin.gptRecharge.actions.confirmRefund')
      : mode === 'resolve'
        ? t('admin.gptRecharge.actions.resolve')
        : t('admin.gptRecharge.actions.reversal')
  let confirmed = false
  try {
    confirmed = await confirmAction({
      title,
      description: [{ text: warning, tone: 'danger' }],
      confirmText,
      variant: 'destructive',
    })
  } catch {
    busyAction.value = null
    return
  }
  busyAction.value = null
  if (!confirmed) return
  resetProofForm(receipt, mode)
}

const openConfirmRefund = (receipt: RechargeReceiptItem) => openProofWithConfirm(receipt, 'confirm')
const openReversal = (receipt: RechargeReceiptItem) => openProofWithConfirm(receipt, 'reversal')
const openResolve = (receipt: RechargeReceiptItem) => openProofWithConfirm(receipt, 'resolve')

const proofValidation = () => {
  const proof = validateRechargeProof({
    original_trade_no: proofForm.original_trade_no,
    amount: proofForm.amount,
    currency: proofForm.currency,
    verified_at: proofForm.verified_at,
    evidence_ref: proofForm.evidence_ref,
  })
  const missing = [...proof.missing]
  const invalid = [...proof.invalid]
  if (proofMode.value === 'reversal') {
    // 冲正必须按渠道真实扣回金额登记：等于原实收是全额冲正，小于原实收是部分冲正。
    const reversal = validateReversalAmount({ amount: proofForm.amount, original: proofTarget.value?.amount })
    invalid.push(...reversal.invalid)
  }
  if (proofMode.value === 'resolve') {
    const unpaid = validateUnpaidResolution({
      channel_terminated: proofForm.channel_terminated,
      termination_ref: proofForm.termination_ref,
    })
    missing.push(...unpaid.missing)
  }
  return { ok: missing.length === 0 && invalid.length === 0, missing, invalid }
}

const submitProof = async () => {
  if (!proofTarget.value || proofBusy.value) return
  const validation = proofValidation()
  if (!validation.ok) return
  proofBusy.value = true
  actionError.value = ''
  const verifiedAt = toRfc3339(proofForm.verified_at)
  const body = {
    refund_request_no: proofTarget.value.refund_request_no || undefined,
    original_trade_no: proofForm.original_trade_no,
    amount: proofForm.amount,
    currency: proofForm.currency,
    verified_at: verifiedAt ?? undefined,
    evidence_ref: proofForm.evidence_ref.trim(),
    channel_refund_no: proofForm.channel_refund_no.trim() || undefined,
    ...(proofMode.value === 'resolve'
      ? { channel_terminated: proofForm.channel_terminated, termination_ref: proofForm.termination_ref.trim() }
      : {}),
  }
  try {
    if (proofMode.value === 'confirm') {
      await gptRechargeAPI.confirmRefund(proofTarget.value.id, body)
    } else if (proofMode.value === 'reversal') {
      await gptRechargeAPI.reverseReceipt(proofTarget.value.id, body)
    } else {
      await gptRechargeAPI.resolveUnpaidRefund(proofTarget.value.id, body)
    }
    proofTarget.value = null
    await fetchReceipts(receiptsPagination.value.page)
  } catch (error) {
    actionError.value = error instanceof Error ? error.message : String(error)
  } finally {
    proofBusy.value = false
  }
}

const handleBeginRefund = async (receipt: RechargeReceiptItem) => {
  if (busyAction.value || receiptFrozen(receipt)) return
  busyAction.value = `begin-refund:${receipt.id}`
  actionError.value = ''
  let confirmed = false
  try {
    confirmed = await confirmAction({
      title: t('admin.gptRecharge.refund.beginTitle'),
      description: [
        { text: t('admin.gptRecharge.refund.beginWarning'), tone: 'danger' },
        { text: t('admin.gptRecharge.refund.fullOnly'), tone: 'muted' },
      ],
      confirmText: t('admin.gptRecharge.refund.beginConfirm'),
      variant: 'destructive',
    })
  } catch {
    busyAction.value = null
    return
  }
  if (!confirmed) {
    busyAction.value = null
    return
  }
  try {
    await gptRechargeAPI.beginRefund(receipt.id)
    await fetchReceipts(receiptsPagination.value.page)
  } catch (error) {
    actionError.value = error instanceof Error ? error.message : String(error)
    pageError.value = actionError.value
  } finally {
    busyAction.value = null
  }
}

// 财务退款裁决（独立于普通复核弹窗）：登记绑定目标收款行 + 独立核实证据；裁决后认领
// （申请退款 / 确认到账）仍是后续独立动作。资格由后端复核，冲突 / 过期返回 400。
const decisionTarget = ref<RechargeReceiptItem | null>(null)
const decisionEvidence = ref('')
const decisionBusy = ref(false)

const openDecision = (receipt: RechargeReceiptItem) => {
  decisionTarget.value = receipt
  decisionEvidence.value = ''
  actionError.value = ''
}

const decisionValidation = () => validateRefundDecision({ evidence_ref: decisionEvidence.value })

const submitDecision = async () => {
  if (!decisionTarget.value || decisionBusy.value) return
  if (!decisionValidation().ok) return
  const taskID = decisionTarget.value.task?.id
  if (!taskID) {
    actionError.value = t('admin.gptRecharge.decision.missingTask')
    return
  }
  decisionBusy.value = true
  actionError.value = ''
  try {
    await gptRechargeAPI.refundDecision(taskID, {
      receipt_id: decisionTarget.value.id,
      evidence_ref: decisionEvidence.value.trim(),
    })
    decisionTarget.value = null
    await fetchReceipts(receiptsPagination.value.page)
  } catch {
    // 后端复核未通过 / 快照冲突过期：提示重新读取，不自动发起退款认领。
    actionError.value = t('admin.gptRecharge.decision.stale')
  } finally {
    decisionBusy.value = false
  }
}

// ── 内部卡只读库存汇总（缺陷 29：运营确认四档可发量）──────────────────────────
// 只取计数：不提供编辑、导出、下载入口，普通卡由后端按用途隔离，前端也不展示。
const inventoryProductId = ref<number>(0)
const inventoryProductOptions = ref<AdminProduct[]>([])
const inventoryProductLoading = ref(false)
const inventoryRows = ref<RechargeInventoryRow[]>([])
const inventoryTotals = ref({ available: 0, reserved: 0, used: 0, quarantined: 0 })
const loadingInventory = ref(false)
const inventoryError = ref('')

const productTitle = (item: AdminProduct) => {
  const title = item?.title as unknown
  if (typeof title === 'string') return title
  if (title && typeof title === 'object') {
    const localized = title as Record<string, string>
    return localized['zh-CN'] || localized['zh-TW'] || localized['en-US'] || `#${item.id}`
  }
  return `#${item.id}`
}

const loadInventoryProducts = async () => {
  inventoryProductLoading.value = true
  try {
    const rows: AdminProduct[] = []
    let page = 1
    let totalPage = 1
    do {
      // 只列充值用途商品：与建品下拉、卡密导入选择器同一口径（usesRechargeCardSecrets）。
      const response = await adminAPI.getProducts({
        page,
        page_size: 100,
        fulfillment_type: RECHARGE_FULFILLMENT_TYPE,
      })
      const list = Array.isArray(response.data.data) ? response.data.data : []
      rows.push(...list.filter((item: AdminProduct) => usesRechargeCardSecrets(item?.fulfillment_type)))
      totalPage = Number(response.data?.pagination?.total_page || 1)
      page += 1
    } while (page <= totalPage && page <= 20)
    inventoryProductOptions.value = rows
    if (!inventoryProductId.value && rows.length > 0) {
      inventoryProductId.value = Number(rows[0]?.id || 0)
    }
  } catch (error) {
    inventoryProductOptions.value = []
    inventoryError.value = error instanceof Error ? error.message : String(error)
  } finally {
    inventoryProductLoading.value = false
  }
}

const loadInventory = async () => {
  if (!inventoryProductId.value) {
    inventoryRows.value = []
    inventoryTotals.value = { available: 0, reserved: 0, used: 0, quarantined: 0 }
    return
  }
  loadingInventory.value = true
  inventoryError.value = ''
  try {
    const response = await gptRechargeAPI.inventory(inventoryProductId.value)
    const data = response.data?.data
    inventoryRows.value = Array.isArray(data?.rows) ? data.rows : []
    inventoryTotals.value = {
      available: Number(data?.totals?.available || 0),
      reserved: Number(data?.totals?.reserved || 0),
      used: Number(data?.totals?.used || 0),
      quarantined: Number(data?.totals?.quarantined || 0),
    }
  } catch (error) {
    inventoryRows.value = []
    inventoryTotals.value = { available: 0, reserved: 0, used: 0, quarantined: 0 }
    inventoryError.value = error instanceof Error ? error.message : String(error)
  } finally {
    loadingInventory.value = false
  }
}

const handleInventoryProductChange = async (value: unknown) => {
  inventoryProductId.value = Number(String(value ?? '') || 0)
  await loadInventory()
}

const openInventoryTab = async () => {
  activeTab.value = 'inventory'
  if (inventoryProductOptions.value.length === 0) {
    await loadInventoryProducts()
  }
  await loadInventory()
}

// ── 展示辅助 ────────────────────────────────────────────────────────────────

const statusLabel = (status: string) =>
  status ? t(`admin.gptRecharge.status.${status}`) : t('admin.gptRecharge.status.unknown')
const dispositionLabel = (disposition: string) =>
  t(`admin.gptRecharge.disposition.${disposition}`)

onMounted(() => {
  // 三个视图权限全无：路由守卫本应拦住，这里兜底回到 /forbidden，
  // 避免停在一个没有任何 tab 的空页面上（复审 O1）。
  if (!initialTab) {
    void router.replace('/forbidden')
    return
  }
  // 只拉有权限的数据：无权限的列表请求会 403，把无关错误顶到页面顶部。
  if (canReadOrders) {
    fetchOrders()
  } else {
    loadingOrders.value = false
  }
  if (canReadReceipts) {
    fetchReceipts()
  } else {
    loadingReceipts.value = false
  }
  if (activeTab.value === 'inventory' && canReadInventory) {
    void openInventoryTab()
  }
})
</script>

<template>
  <div class="space-y-6">
    <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
      <div>
        <h1 class="text-2xl font-semibold">{{ t('admin.gptRecharge.title') }}</h1>
        <p class="mt-1 text-sm text-muted-foreground">{{ t('admin.gptRecharge.refund.fullOnly') }}</p>
      </div>
    </div>

    <div class="flex gap-2 border-b border-border">
      <button
        v-if="canReadOrders"
        type="button"
        class="border-b-2 px-3 py-2 text-sm"
        :class="activeTab === 'orders' ? 'border-primary text-foreground' : 'border-transparent text-muted-foreground'"
        @click="activeTab = 'orders'"
      >
        {{ t('admin.gptRecharge.tabs.orders') }}
      </button>
      <button
        v-if="canReadReceipts"
        type="button"
        class="border-b-2 px-3 py-2 text-sm"
        :class="activeTab === 'receipts' ? 'border-primary text-foreground' : 'border-transparent text-muted-foreground'"
        @click="activeTab = 'receipts'"
      >
        {{ t('admin.gptRecharge.tabs.receipts') }}
      </button>
      <button
        v-if="canReadInventory"
        type="button"
        class="border-b-2 px-3 py-2 text-sm"
        :class="activeTab === 'inventory' ? 'border-primary text-foreground' : 'border-transparent text-muted-foreground'"
        @click="openInventoryTab"
      >
        {{ t('admin.gptRecharge.tabs.inventory') }}
      </button>
    </div>

    <div v-if="pageError" role="alert" class="rounded-xl border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive">
      {{ pageError }}
    </div>

    <!-- 任务列表 -->
    <div v-if="activeTab === 'orders'" class="space-y-4">
      <div class="rounded-xl border border-border bg-card p-4 shadow-sm">
        <div class="flex flex-col gap-3 sm:flex-row sm:flex-wrap sm:items-center">
          <div class="w-full md:w-48">
            <Select v-model="orderFilters.status" @update:modelValue="handleOrderSearch">
              <SelectTrigger class="h-9 w-full">
                <SelectValue :placeholder="t('admin.gptRecharge.filter.statusAll')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="__all__">{{ t('admin.gptRecharge.filter.statusAll') }}</SelectItem>
                <SelectItem v-for="status in [
                  'pending_payment', 'awaiting_auth', 'queued', 'submitting', 'processing',
                  'verification', 'manual_review', 'refund_pending', 'succeeded', 'closed',
                ]" :key="status" :value="status">
                  {{ statusLabel(status) }}
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div class="w-full md:w-56">
            <Input
              id="gpt-order-contact-filter"
              v-model="orderFilters.contact"
              :placeholder="t('admin.gptRecharge.filter.contact')"
              @update:modelValue="handleOrderSearch"
            />
          </div>
          <div class="flex w-full flex-col gap-2 md:w-auto md:flex-row md:flex-wrap md:items-center">
            <span class="text-xs text-muted-foreground whitespace-nowrap">{{ t('admin.gptRecharge.filter.createdRange') }}</span>
            <Input v-model="orderFilters.created_from" type="datetime-local" class="h-9 w-full md:w-auto" @update:modelValue="handleOrderSearch" />
            <span class="hidden text-muted-foreground md:inline">-</span>
            <Input v-model="orderFilters.created_to" type="datetime-local" class="h-9 w-full md:w-auto" @update:modelValue="handleOrderSearch" />
          </div>
        </div>
      </div>

      <div v-if="queryConclusion" class="flex items-start justify-between gap-3 rounded-xl border border-border bg-muted/30 p-3 text-sm">
        <div>
          <div class="text-xs uppercase text-muted-foreground">{{ t('admin.gptRecharge.requery.title') }}</div>
          <div>{{ t(requeryOutcomeLabelKey(queryConclusion.outcome)) }}</div>
          <div v-if="queryConclusion.status" class="font-mono text-xs text-muted-foreground">{{ queryConclusion.status }}</div>
        </div>
        <Button size="xs" variant="ghost" @click="queryConclusion = null">{{ t('admin.gptRecharge.requery.dismiss') }}</Button>
      </div>

      <div class="rounded-xl border border-border bg-card overflow-x-auto relative">
        <Table class="min-w-[880px]">
          <TableHeader class="bg-muted/40 text-xs uppercase text-muted-foreground">
            <TableRow>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.id') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.orderNo') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.sku') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.contact') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.status') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.attempt') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.uuid') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.amount') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.createdAt') }}</TableHead>
              <TableHead class="px-4 py-3 text-right sticky right-0 bg-muted/40 z-10">{{ t('admin.gptRecharge.table.action') }}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody class="divide-y divide-border">
            <TableRow v-if="loadingOrders">
              <TableCell :colspan="10" class="p-0"><TableSkeleton :columns="10" :rows="5" /></TableCell>
            </TableRow>
            <TableRow v-else-if="orders.length === 0">
              <TableCell colspan="10" class="px-4 py-8 text-center text-muted-foreground">{{ t('admin.gptRecharge.empty') }}</TableCell>
            </TableRow>
            <TableRow v-for="order in orders" :key="order.id" class="hover:bg-muted/30">
              <TableCell class="px-4 py-3">{{ order.id }}</TableCell>
              <TableCell class="px-4 py-3 text-xs break-all">{{ order.order_no || '-' }}</TableCell>
              <TableCell class="px-4 py-3 text-xs">{{ order.sku || '-' }}</TableCell>
              <TableCell class="px-4 py-3 text-xs">{{ order.contact || '-' }}</TableCell>
              <TableCell class="px-4 py-3">
                <span class="inline-flex rounded-full border px-2 py-0.5 text-xs">{{ statusLabel(order.status) }}</span>
              </TableCell>
              <TableCell class="px-4 py-3 text-xs">{{ order.attempt_no }}</TableCell>
              <TableCell class="px-4 py-3 text-xs font-mono">{{ order.upstream_uuid || '-' }}</TableCell>
              <TableCell class="px-4 py-3 font-mono text-xs">{{ formatMoney(order.amount, order.currency) }}</TableCell>
              <TableCell class="px-4 py-3 text-xs whitespace-nowrap">{{ formatDate(order.created_at) }}</TableCell>
              <TableCell class="px-4 py-3 sticky right-0 bg-card z-10">
                <div class="flex flex-wrap items-center justify-end gap-1.5">
                  <Button
                    v-if="can(permissionKeys.orderRead)"
                    size="xs"
                    variant="ghost"
                    @click="openDetail(order)"
                  >
                    {{ t('admin.gptRecharge.actions.detail') }}
                  </Button>
                  <Button
                    v-if="can(permissionKeys.orderQuery)"
                    size="xs"
                    variant="outline"
                    :disabled="busyAction !== null"
                    @click="handleQuery(order)"
                  >
                    {{ t('admin.gptRecharge.actions.query') }}
                  </Button>
                  <Button
                    v-if="can(permissionKeys.orderReview) && isSettleEligible(order.status)"
                    size="xs"
                    variant="secondary"
                    :disabled="orderFrozen(order)"
                    @click="openReview(order)"
                  >
                    {{ t('admin.gptRecharge.actions.review') }}
                  </Button>
                </div>
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>
        <ListPagination
          :page="ordersPagination.page"
          :total-page="ordersPagination.total_page"
          :total="ordersPagination.total"
          :page-size="ordersPagination.page_size"
          @change-page="changeOrderPage"
        />
      </div>
    </div>

    <!-- 收款行列表 -->
    <div v-else-if="activeTab === 'receipts'" class="space-y-4">
      <div class="rounded-xl border border-border bg-card p-4 shadow-sm">
        <div class="flex flex-col gap-3 sm:flex-row sm:flex-wrap sm:items-center">
          <div class="w-full md:w-48">
            <Select v-model="receiptFilters.disposition" @update:modelValue="handleReceiptSearch">
              <SelectTrigger class="h-9 w-full">
                <SelectValue :placeholder="t('admin.gptRecharge.filter.dispositionAll')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="__all__">{{ t('admin.gptRecharge.filter.dispositionAll') }}</SelectItem>
                <SelectItem value="attributed">{{ dispositionLabel('attributed') }}</SelectItem>
                <SelectItem value="exception">{{ dispositionLabel('exception') }}</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div class="w-full md:w-56">
            <Input
              id="gpt-receipt-trade-no"
              v-model="receiptFilters.trade_no"
              :placeholder="t('admin.gptRecharge.filter.tradeNo')"
              @update:modelValue="handleReceiptSearch"
            />
          </div>
          <div class="flex w-full flex-col gap-2 md:w-auto md:flex-row md:flex-wrap md:items-center">
            <span class="text-xs text-muted-foreground whitespace-nowrap">{{ t('admin.gptRecharge.filter.createdRange') }}</span>
            <Input id="gpt-receipt-created-from" v-model="receiptFilters.created_from" type="datetime-local" class="h-9 w-full md:w-auto" @update:modelValue="handleReceiptSearch" />
            <span class="hidden text-muted-foreground md:inline">-</span>
            <Input id="gpt-receipt-created-to" v-model="receiptFilters.created_to" type="datetime-local" class="h-9 w-full md:w-auto" @update:modelValue="handleReceiptSearch" />
          </div>
        </div>
      </div>

      <div class="rounded-xl border border-border bg-card overflow-x-auto relative">
        <Table class="min-w-[920px]">
          <TableHeader class="bg-muted/40 text-xs uppercase text-muted-foreground">
            <TableRow>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.id') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.tradeNo') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.gatewayNo') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.disposition') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.amount') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.refundRequestNo') }}</TableHead>
              <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.table.createdAt') }}</TableHead>
              <TableHead class="px-4 py-3 text-right sticky right-0 bg-muted/40 z-10">{{ t('admin.gptRecharge.table.action') }}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody class="divide-y divide-border">
            <TableRow v-if="loadingReceipts">
              <TableCell :colspan="8" class="p-0"><TableSkeleton :columns="8" :rows="5" /></TableCell>
            </TableRow>
            <TableRow v-else-if="receipts.length === 0">
              <TableCell colspan="8" class="px-4 py-8 text-center text-muted-foreground">{{ t('admin.gptRecharge.empty') }}</TableCell>
            </TableRow>
            <TableRow v-for="receipt in receipts" :key="receipt.id" class="hover:bg-muted/30">
              <TableCell class="px-4 py-3">{{ receipt.id }}</TableCell>
              <TableCell class="px-4 py-3 text-xs font-mono">{{ receipt.channel_trade_no }}</TableCell>
              <TableCell class="px-4 py-3 text-xs font-mono">{{ receipt.gateway_order_no || '-' }}</TableCell>
              <TableCell class="px-4 py-3">
                <span class="inline-flex rounded-full border px-2 py-0.5 text-xs">{{ dispositionLabel(receipt.disposition) }}</span>
                <span
                  v-if="hasReceiptEvidenceConflict(receipt)"
                  class="ml-1 inline-flex rounded-full border border-destructive/40 px-2 py-0.5 text-xs text-destructive"
                >{{ t('admin.gptRecharge.disposition.evidenceConflict') }}</span>
              </TableCell>
              <TableCell class="px-4 py-3 font-mono text-xs">{{ formatMoney(receipt.amount, receipt.currency) }}</TableCell>
              <TableCell class="px-4 py-3 text-xs font-mono">{{ receipt.refund_request_no || '-' }}</TableCell>
              <TableCell class="px-4 py-3 text-xs whitespace-nowrap">{{ formatDate(receipt.created_at) }}</TableCell>
              <TableCell class="px-4 py-3 sticky right-0 bg-card z-10">
                <div class="flex flex-wrap items-center justify-end gap-1.5">
                  <Button
                    v-if="can(permissionKeys.refundBegin) && canBeginRefund(receipt)"
                    size="xs"
                    variant="outline"
                    :disabled="busyAction !== null || receiptFrozen(receipt)"
                    @click="handleBeginRefund(receipt)"
                  >
                    {{ t('admin.gptRecharge.actions.beginRefund') }}
                  </Button>
                  <Button
                    v-if="can(permissionKeys.refundConfirm) && canConfirmRefund(receipt)"
                    size="xs"
                    variant="secondary"
                    :disabled="receiptFrozen(receipt)"
                    @click="openConfirmRefund(receipt)"
                  >
                    {{ t('admin.gptRecharge.actions.confirmRefund') }}
                  </Button>
                  <Button
                    v-if="can(permissionKeys.reversal) && canReverseReceipt(receipt)"
                    size="xs"
                    variant="outline"
                    :disabled="busyAction !== null || receiptFrozen(receipt)"
                    @click="openReversal(receipt)"
                  >
                    {{ t('admin.gptRecharge.actions.reversal') }}
                  </Button>
                  <Button
                    v-if="can(permissionKeys.resolveUnpaid) && canResolveUnpaid(receipt)"
                    size="xs"
                    variant="outline"
                    :disabled="busyAction !== null"
                    @click="openResolve(receipt)"
                  >
                    {{ t('admin.gptRecharge.actions.resolve') }}
                  </Button>
                  <Button
                    v-if="can(permissionKeys.refundDecision) && canRefundDecision(receipt)"
                    size="xs"
                    variant="secondary"
                    :disabled="busyAction !== null || decisionBusy"
                    @click="openDecision(receipt)"
                  >
                    {{ t('admin.gptRecharge.actions.refundDecision') }}
                  </Button>
                </div>
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>
        <ListPagination
          :page="receiptsPagination.page"
          :total-page="receiptsPagination.total_page"
          :total="receiptsPagination.total"
          :page-size="receiptsPagination.page_size"
          @change-page="changeReceiptPage"
        />
      </div>
    </div>

    <!-- 内部卡只读库存汇总（只有计数：无编辑、导出、下载入口） -->
    <div v-else-if="activeTab === 'inventory'" class="space-y-4">
      <div class="rounded-xl border border-border bg-card p-4 shadow-sm">
        <div class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div class="w-full sm:w-72">
            <Select
              :model-value="String(inventoryProductId || '')"
              :disabled="inventoryProductLoading"
              @update:modelValue="handleInventoryProductChange"
            >
              <SelectTrigger class="h-9 w-full">
                <SelectValue :placeholder="t('admin.gptRecharge.inventory.productPlaceholder')" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem
                  v-for="item in inventoryProductOptions"
                  :key="item.id"
                  :value="String(item.id)"
                >
                  {{ productTitle(item) }}
                </SelectItem>
              </SelectContent>
            </Select>
          </div>
          <Button variant="outline" size="sm" :disabled="loadingInventory || !inventoryProductId" @click="loadInventory">
            {{ t('admin.gptRecharge.inventory.refresh') }}
          </Button>
        </div>
        <p class="mt-3 text-xs text-muted-foreground">{{ t('admin.gptRecharge.inventory.readonlyHint') }}</p>
      </div>

      <div v-if="inventoryError" role="alert" class="rounded-xl border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive">
        {{ inventoryError }}
      </div>

      <div v-if="!inventoryProductLoading && inventoryProductOptions.length === 0" class="rounded-xl border border-border bg-card p-6 text-sm text-muted-foreground">
        {{ t('admin.gptRecharge.inventory.empty') }}
      </div>

      <template v-else>
        <div class="grid gap-3 sm:grid-cols-4">
          <div class="rounded-xl border border-border bg-card p-4">
            <p class="text-xs text-muted-foreground">{{ t('admin.gptRecharge.inventory.available') }}</p>
            <p class="mt-1 text-2xl font-semibold">{{ inventoryTotals.available }}</p>
          </div>
          <div class="rounded-xl border border-border bg-card p-4">
            <p class="text-xs text-muted-foreground">{{ t('admin.gptRecharge.inventory.reserved') }}</p>
            <p class="mt-1 text-2xl font-semibold">{{ inventoryTotals.reserved }}</p>
          </div>
          <div class="rounded-xl border border-border bg-card p-4">
            <p class="text-xs text-muted-foreground">{{ t('admin.gptRecharge.inventory.used') }}</p>
            <p class="mt-1 text-2xl font-semibold">{{ inventoryTotals.used }}</p>
          </div>
          <div class="rounded-xl border border-border bg-card p-4">
            <p class="text-xs text-muted-foreground">{{ t('admin.gptRecharge.inventory.quarantined') }}</p>
            <p class="mt-1 text-2xl font-semibold">{{ inventoryTotals.quarantined }}</p>
          </div>
        </div>

        <div class="overflow-hidden rounded-xl border border-border bg-card shadow-sm">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead class="px-4 py-3">{{ t('admin.gptRecharge.inventory.sku') }}</TableHead>
                <TableHead class="px-4 py-3 text-right">{{ t('admin.gptRecharge.inventory.available') }}</TableHead>
                <TableHead class="px-4 py-3 text-right">{{ t('admin.gptRecharge.inventory.reserved') }}</TableHead>
                <TableHead class="px-4 py-3 text-right">{{ t('admin.gptRecharge.inventory.used') }}</TableHead>
                <TableHead class="px-4 py-3 text-right">{{ t('admin.gptRecharge.inventory.quarantined') }}</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              <TableRow v-for="row in inventoryRows" :key="row.sku_id">
                <TableCell class="px-4 py-3 font-mono text-xs">{{ row.sku_code }}</TableCell>
                <TableCell class="px-4 py-3 text-right">{{ row.available }}</TableCell>
                <TableCell class="px-4 py-3 text-right">{{ row.reserved }}</TableCell>
                <TableCell class="px-4 py-3 text-right">{{ row.used }}</TableCell>
                <TableCell class="px-4 py-3 text-right">{{ row.quarantined }}</TableCell>
              </TableRow>
              <TableRow v-if="inventoryRows.length === 0">
                <TableCell colspan="5" class="px-4 py-6 text-center text-sm text-muted-foreground">
                  {{ loadingInventory ? t('admin.gptRecharge.inventory.loading') : t('admin.gptRecharge.inventory.none') }}
                </TableCell>
              </TableRow>
            </TableBody>
          </Table>
        </div>
      </template>
    </div>

    <!-- 任务详情对话框 -->
    <Dialog :open="detailOrder !== null" @update:open="(value) => { if (!value) detailOrder = null }">
      <DialogScrollContent class="w-[calc(100vw-1rem)] max-w-lg p-4 sm:p-6">
        <DialogHeader>
          <DialogTitle>{{ t('admin.gptRecharge.actions.detail') }}</DialogTitle>
        </DialogHeader>
        <div v-if="detailOrder" class="space-y-3">
          <div v-if="detailOrder.frozen_reason" role="alert" class="rounded-xl border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive">
            {{ t('admin.gptRecharge.detail.frozenReason') }}: {{ detailOrder.frozen_reason }}
          </div>
          <div v-if="detailOrder.last_requery" class="rounded-xl border border-border bg-muted/30 p-3 text-sm">
            <div class="text-xs uppercase text-muted-foreground">{{ t('admin.gptRecharge.requery.title') }}</div>
            <div>{{ t(requeryOutcomeLabelKey(detailOrder.last_requery.outcome)) }}</div>
            <div class="text-xs text-muted-foreground">
              {{ t('admin.gptRecharge.requery.attempt') }} #{{ detailOrder.last_requery.attempt_no }} ·
              {{ formatDate(detailOrder.last_requery.at) }}
            </div>
            <div v-if="detailOrder.last_requery.status" class="font-mono text-xs text-muted-foreground">
              {{ detailOrder.last_requery.status }}
            </div>
          </div>
          <div class="grid grid-cols-2 gap-3 text-sm">
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.table.orderNo') }}</span>
              <div>{{ detailOrder.order_no || '-' }}</div>
            </div>
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.table.sku') }}</span>
              <div>{{ detailOrder.sku || '-' }}</div>
            </div>
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.table.status') }}</span>
              <div>{{ statusLabel(detailOrder.status) }}</div>
            </div>
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.table.attempt') }}</span>
              <div>{{ detailOrder.attempt_no }}</div>
            </div>
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.table.amount') }}</span>
              <div>{{ formatMoney(detailOrder.amount, detailOrder.currency) }}</div>
            </div>
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.table.contact') }}</span>
              <div class="flex items-center gap-2">
                <span>{{ detailContact || detailOrder.contact || '-' }}</span>
                <Button
                  v-if="can(permissionKeys.contactReveal)"
                  size="xs"
                  variant="outline"
                  :disabled="busyAction !== null"
                  @click="handleRevealContact(detailOrder)"
                >
                  {{ t('admin.gptRecharge.actions.reveal') }}
                </Button>
              </div>
            </div>
            <div class="col-span-2">
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.detail.session') }}</span>
              <div class="flex flex-wrap items-center gap-2">
                <span>{{ detailSession?.email || detailOrder.session_email_masked || '-' }}</span>
                <Button
                  v-if="can(permissionKeys.sessionReveal)"
                  size="xs"
                  variant="outline"
                  :disabled="busyAction !== null"
                  @click="handleRevealSession(detailOrder)"
                >
                  {{ t('admin.gptRecharge.actions.revealSession') }}
                </Button>
              </div>
              <div v-if="detailSession" class="mt-1 space-y-1 text-xs text-muted-foreground">
                <div>{{ t('admin.gptRecharge.detail.sessionState') }}: {{ detailSession.session_state || '-' }}</div>
                <div>{{ t('admin.gptRecharge.detail.sessionAccount') }}: {{ detailSession.account || '-' }}</div>
                <div>{{ t('admin.gptRecharge.detail.sessionFingerprint') }}: {{ detailSession.evidence_fingerprint || '-' }}</div>
              </div>
              <div v-else-if="detailOrder.session_erased_at" class="mt-1 text-xs text-muted-foreground">
                {{ t('admin.gptRecharge.detail.sessionErased') }}: {{ formatDate(detailOrder.session_erased_at) }}
              </div>
            </div>
          </div>
          <div v-if="detailOrder.events?.length" class="space-y-2">
            <div class="text-xs uppercase text-muted-foreground">{{ t('admin.gptRecharge.detail.timeline') }}</div>
            <div v-for="event in detailOrder.events" :key="event.id" class="rounded-lg border border-border p-2 text-xs">
              <div class="flex justify-between">
                <span>{{ event.event }}</span>
                <span class="text-muted-foreground">#{{ event.attempt_no }}</span>
              </div>
              <div class="text-muted-foreground">{{ event.from_status || '-' }} → {{ event.to_status || '-' }}</div>
              <div v-if="event.evidence_ref" class="font-mono">{{ event.evidence_ref }}</div>
              <div v-if="event.at" class="text-muted-foreground">{{ formatDate(event.at) }}</div>
            </div>
          </div>
          <div v-if="actionError" role="alert" class="text-sm text-destructive">{{ actionError }}</div>
        </div>
      </DialogScrollContent>
    </Dialog>

    <!-- 复核登记证据对话框 -->
    <Dialog :open="reviewTarget !== null" @update:open="(value) => { if (!value) reviewTarget = null }">
      <DialogScrollContent class="w-[calc(100vw-1rem)] max-w-lg p-4 sm:p-6">
        <DialogHeader>
          <DialogTitle>{{ t('admin.gptRecharge.actions.review') }}</DialogTitle>
        </DialogHeader>
        <div class="space-y-3">
          <div class="text-sm text-muted-foreground">
            {{ t('admin.gptRecharge.review.attempt') }}: {{ reviewTarget?.attempt_no }}
          </div>
          <div class="text-xs text-muted-foreground">
            {{ t('admin.gptRecharge.table.orderNo') }}: {{ reviewTarget?.order_no || '-' }}
          </div>
          <div>
            <Label for="gpt-review-reason">{{ t('admin.gptRecharge.review.reason') }}</Label>
            <Textarea
              id="gpt-review-reason"
              v-model="reviewReason"
              rows="2"
              :placeholder="t('admin.gptRecharge.review.reasonRequired')"
            />
          </div>
          <div>
            <Label for="gpt-review-evidence">{{ t('admin.gptRecharge.review.evidenceRef') }}</Label>
            <Textarea id="gpt-review-evidence" v-model="reviewEvidence" rows="3" />
          </div>
          <div v-if="actionError" role="alert" class="text-sm text-destructive">{{ actionError }}</div>
          <div class="flex justify-end gap-2">
            <Button variant="outline" :disabled="reviewBusy" @click="reviewTarget = null">{{ t('admin.common.cancel') }}</Button>
            <Button :disabled="reviewBusy || !reviewValidation()" @click="submitReview">{{ t('admin.common.confirm') }}</Button>
          </div>
        </div>
      </DialogScrollContent>
    </Dialog>

    <!-- 退款凭证 / 冲正 / 解冻对话框 -->
    <Dialog :open="proofTarget !== null" @update:open="(value) => { if (!value) proofTarget = null }">
      <DialogScrollContent class="w-[calc(100vw-1rem)] max-w-lg p-4 sm:p-6">
        <DialogHeader>
          <DialogTitle>{{ t(`admin.gptRecharge.actions.${proofMode}`) }}</DialogTitle>
        </DialogHeader>
        <div class="space-y-3">
          <div class="grid grid-cols-2 gap-3">
            <div>
              <Label>{{ t('admin.gptRecharge.proof.originalTradeNo') }}</Label>
              <Input v-model="proofForm.original_trade_no" />
            </div>
            <div>
              <Label>{{ t('admin.gptRecharge.proof.amount') }}</Label>
              <Input v-model="proofForm.amount" :disabled="proofMode !== 'reversal'" />
            </div>
          </div>
          <div class="grid grid-cols-2 gap-3">
            <div>
              <Label>{{ t('admin.gptRecharge.proof.verifiedAt') }}</Label>
              <Input v-model="proofForm.verified_at" type="datetime-local" />
            </div>
            <div>
              <Label>{{ t('admin.gptRecharge.proof.channelRefundNo') }}</Label>
              <Input v-model="proofForm.channel_refund_no" />
            </div>
          </div>
          <p v-if="proofMode === 'reversal'" class="text-xs text-muted-foreground">
            {{ t('admin.gptRecharge.reversal.amountHint') }}
          </p>
          <div>
            <Label for="gpt-proof-evidence">{{ t('admin.gptRecharge.proof.evidenceRef') }}</Label>
            <Textarea id="gpt-proof-evidence" v-model="proofForm.evidence_ref" rows="2" />
          </div>
          <div v-if="proofMode === 'resolve'" class="space-y-3 rounded-xl border border-border p-3">
            <div class="flex items-center gap-2">
              <Checkbox v-model="proofForm.channel_terminated" />
              <Label>{{ t('admin.gptRecharge.proof.channelTerminated') }}</Label>
            </div>
            <div>
              <Label for="gpt-proof-termination-ref">{{ t('admin.gptRecharge.proof.terminationRef') }}</Label>
              <Input id="gpt-proof-termination-ref" v-model="proofForm.termination_ref" />
            </div>
          </div>
          <div v-if="actionError" role="alert" class="text-sm text-destructive">{{ actionError }}</div>
          <div class="flex justify-end gap-2">
            <Button variant="outline" :disabled="proofBusy" @click="proofTarget = null">{{ t('admin.common.cancel') }}</Button>
            <Button
              :disabled="proofBusy || !proofValidation().ok"
              variant="destructive"
              @click="submitProof"
            >
              {{ t('admin.common.confirm') }}
            </Button>
          </div>
        </div>
      </DialogScrollContent>
    </Dialog>

    <!-- 退款裁决对话框（财务登记；独立于普通复核，不直接发起退款认领） -->
    <Dialog :open="decisionTarget !== null" @update:open="(value) => { if (!value) decisionTarget = null }">
      <DialogScrollContent class="w-[calc(100vw-1rem)] max-w-lg p-4 sm:p-6">
        <DialogHeader>
          <DialogTitle>{{ t('admin.gptRecharge.decision.title') }}</DialogTitle>
        </DialogHeader>
        <div class="space-y-3">
          <div class="space-y-1 rounded-xl border border-border p-3 text-sm">
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.decision.frozenReason') }}: </span>
              {{ decisionTarget?.task?.frozen_reason || '-' }}
            </div>
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.decision.targetReceipt') }}: </span>
              {{ decisionTarget?.channel_trade_no }}{{ decisionTarget?.gateway_order_no ? ` / ${decisionTarget.gateway_order_no}` : '' }}
            </div>
            <div>
              <span class="text-muted-foreground">{{ t('admin.gptRecharge.decision.paidAmount') }}: </span>
              {{ formatMoney(decisionTarget?.amount, decisionTarget?.currency) }}
            </div>
          </div>
          <div>
            <Label for="gpt-decision-evidence">{{ t('admin.gptRecharge.decision.evidenceRef') }}</Label>
            <Textarea
              id="gpt-decision-evidence"
              v-model="decisionEvidence"
              rows="2"
              :placeholder="t('admin.gptRecharge.decision.evidencePlaceholder')"
            />
          </div>
          <p class="text-xs text-muted-foreground">{{ t('admin.gptRecharge.decision.note') }}</p>
          <div v-if="actionError" role="alert" class="text-sm text-destructive">{{ actionError }}</div>
          <div class="flex justify-end gap-2">
            <Button variant="outline" :disabled="decisionBusy" @click="decisionTarget = null">{{ t('admin.common.cancel') }}</Button>
            <Button :disabled="decisionBusy || !decisionValidation().ok" @click="submitDecision">
              {{ t('admin.common.confirm') }}
            </Button>
          </div>
        </div>
      </DialogScrollContent>
    </Dialog>
  </div>
</template>
