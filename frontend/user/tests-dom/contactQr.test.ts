import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import zhCN from '../src/i18n/locales/zh-CN.json'
import ContactQrDialog from '../src/components/ContactQrDialog.vue'

/**
 * 挂载级用例：联系渠道二维码弹层。
 * 覆盖：入口点开弹层、Esc / 遮罩关闭、焦点进出与归还、二维码 alt/懒加载、QQ 复制兜底写入剪贴板并显示「已复制」。
 */

const QQ_LINK = 'https://qm.qq.com/q/NcvsKbyvIW'

const i18n = createI18n({
  legacy: false,
  locale: 'zh-CN',
  messages: { 'zh-CN': zhCN },
})

const buildWrapper = (channel: 'qq' | 'wechat' = 'qq') => {
  const Entry = {
    components: { ContactQrDialog },
    data: () => ({ open: false, channel }),
    template:
      '<button ref="trigger" type="button" @click="open = true">entry</button>' +
      '<ContactQrDialog v-model="open" :channel="channel" />',
  }
  return mount(Entry, { global: { plugins: [i18n] }, attachTo: document.body })
}

const dialog = () => document.querySelector('[role="dialog"]')
const overlay = () => document.querySelector('[role="dialog"]')?.parentElement?.firstElementChild

describe('ContactQrDialog 联系渠道二维码弹层', () => {
  let writeText: ReturnType<typeof vi.fn>

  beforeEach(() => {
    document.body.style.overflow = ''
    writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    })
  })

  afterEach(() => {
    document.body.innerHTML = ''
    vi.unstubAllGlobals()
  })

  it('点入口打开弹层：role=dialog、aria-modal=true', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const el = dialog()
    expect(el).not.toBeNull()
    expect(el?.getAttribute('aria-modal')).toBe('true')
    expect(el?.getAttribute('aria-labelledby')).toBe('contact-qr-dialog-title')
    await wrapper.unmount()
  })

  it('Esc 关闭弹层', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(dialog()).not.toBeNull()

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()
    expect(dialog()).toBeNull()
    await wrapper.unmount()
  })

  it('点遮罩关闭，点面板不关闭', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    overlay()?.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await flushPromises()
    expect(dialog()).toBeNull()
    await wrapper.unmount()
  })

  it('打开时焦点进入弹层，关闭后焦点归还触发按钮', async () => {
    const wrapper = buildWrapper('qq')
    const trigger = wrapper.get('button')
    trigger.element.focus()
    await trigger.trigger('click')
    await flushPromises()

    const closeBtn = dialog()?.querySelector('button[aria-label]')
    expect(document.activeElement).toBe(closeBtn)

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()
    expect(document.activeElement).toBe(trigger.element)
    await wrapper.unmount()
  })

  it('Tab 键循环时焦点始终留在弹层面板内（焦点陷阱）', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const panel = dialog() as HTMLElement
    for (let i = 0; i < 4; i++) {
      document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true }))
      await flushPromises()
      expect(panel.contains(document.activeElement)).toBe(true)
    }
    await wrapper.unmount()
  })

  it('打开时锁定 body 滚动，关闭后恢复原值', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(document.body.style.overflow).toBe('hidden')

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()
    expect(document.body.style.overflow).toBe('')
    await wrapper.unmount()
  })

  it('二维码图片带 alt 且懒加载，原图整张展示不裁剪', async () => {
    const wrapper = buildWrapper('wechat')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const img = dialog()?.querySelector('img') as HTMLImageElement
    expect(img).not.toBeNull()
    expect(img.getAttribute('alt')).toBeTruthy()
    expect(img.getAttribute('loading')).toBe('lazy')
    expect(img.getAttribute('draggable')).toBe('false')
    expect(img.className).toContain('object-contain')
    await wrapper.unmount()
  })

it('QQ 弹层底部：一行式「加好友：可点链接 + 复制图标」，旧大胶囊与裸 URL 已消失', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const panel = dialog() as HTMLElement
    const link = panel.querySelector('a[href]') as HTMLAnchorElement

    // 1) 链接本身就是入口：href / target / rel 三件套齐备
    expect(link).not.toBeNull()
    expect(link.getAttribute('href')).toBe(QQ_LINK)
    expect(link.getAttribute('target')).toBe('_blank')
    expect(link.getAttribute('rel')).toBe('noopener noreferrer')
    expect(link.textContent?.trim()).toBe(QQ_LINK)
    // 悬停看全文；窄屏只截断不换行（min-w-0 + truncate），不撑破 375px
    expect(link.getAttribute('title')).toBe(QQ_LINK)
    expect(link.className).toContain('min-w-0')
    expect(link.className).toContain('truncate')
    expect(link.className).toContain('font-mono')
    // 「加好友：」标签在链接左侧；整行是发丝边圆角容器且 hover 有反馈
    const row = link.parentElement as HTMLElement
    expect(row.firstElementChild?.textContent?.trim()).toBe(zhCN.contactQr.qqLinkLabel)
    expect(row.className).toContain('rounded-lg')
    expect(row.className).toContain('border-hairline')
    expect(row.className).toContain('hover:bg-muted/40')

    // 2) 旧结构消失：没有「复制加好友链接」大胶囊，也没有单独一行的裸 URL
    expect(panel.textContent).not.toContain('复制加好友链接')
    const rawUrlParagraphs = [...panel.querySelectorAll('p')].filter((el) => el.textContent?.includes(QQ_LINK))
    expect(rawUrlParagraphs).toHaveLength(0)

    // 3) 复制按钮：32px 热区、16px 线性图标、有 aria-label、按钮本身没有文案
    const copyBtn = panel.querySelector(`button[aria-label="${zhCN.contactQr.copyLink}"]`) as HTMLButtonElement
    expect(copyBtn).not.toBeNull()
    expect(copyBtn.className).toContain('h-8')
    expect(copyBtn.className).toContain('w-8')
    expect(copyBtn.className).toContain('focus-visible:ring-2')
    const icon = copyBtn.querySelector('svg') as SVGElement
    expect(icon.classList.contains('h-4')).toBe(true)
    expect(icon.classList.contains('lucide-copy')).toBe(true)
    expect(copyBtn.textContent?.trim()).toBe('')
    await wrapper.unmount()
  })

  it('点链接不关闭弹层（链接在面板内，不冒泡到遮罩）', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const link = dialog()!.querySelector('a[href]') as HTMLAnchorElement
    // jsdom 不支持真实导航：捕获阶段拦下默认行为，只为验证事件链不会触发关闭
    const guard = (e: Event) => e.preventDefault()
    document.addEventListener('click', guard, true)
    link.dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))
    document.removeEventListener('click', guard, true)
    await flushPromises()

    expect(dialog()).not.toBeNull()
    expect(wrapper.emitted('update:modelValue')).toBeFalsy()
    await wrapper.unmount()
  })

  it('复制后图标切成 ✓，1.6s 后复位成 copy，并播报「已复制」（不弹 toast）', async () => {
    vi.useFakeTimers()
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await vi.advanceTimersByTimeAsync(0)

    const panel = dialog() as HTMLElement
    const copyBtn = panel.querySelector(`button[aria-label="${zhCN.contactQr.copyLink}"]`) as HTMLButtonElement
    const live = panel.querySelector('[aria-live="polite"]') as HTMLElement
    expect(live).not.toBeNull()
    expect(live.getAttribute('role')).toBe('status')
    expect(live.textContent?.trim()).toBe('')

    copyBtn.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await vi.advanceTimersByTimeAsync(0)

    expect(writeText).toHaveBeenCalledWith(QQ_LINK)
    expect(copyBtn.querySelector('svg')?.classList.contains('lucide-check')).toBe(true)
    expect(live.textContent?.trim()).toBe(zhCN.contactQr.qqCopied)
    // 不再弹整块提示
    expect(document.querySelector('[role="alert"]')).toBeNull()

    await vi.advanceTimersByTimeAsync(1599)
    expect(copyBtn.querySelector('svg')?.classList.contains('lucide-check')).toBe(true)
    await vi.advanceTimersByTimeAsync(2)
    expect(copyBtn.querySelector('svg')?.classList.contains('lucide-copy')).toBe(true)
    expect(live.textContent?.trim()).toBe('')

    vi.useRealTimers()
    await wrapper.unmount()
  })

  it('复制失败时不打勾，且会撤掉上一次的成功标记', async () => {
    vi.useFakeTimers()
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await vi.advanceTimersByTimeAsync(0)

    const panel = dialog() as HTMLElement
    const copyBtn = panel.querySelector(`button[aria-label="${zhCN.contactQr.copyLink}"]`) as HTMLButtonElement
    const live = panel.querySelector('[aria-live="polite"]') as HTMLElement

    // 第一次成功 → ✓
    writeText.mockResolvedValueOnce(undefined)
    copyBtn.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await vi.advanceTimersByTimeAsync(0)
    expect(copyBtn.querySelector('svg')?.classList.contains('lucide-check')).toBe(true)

    // 第二次失败（剪贴板拒绝）→ 回到 copy，播报区不留「已复制」
    writeText.mockRejectedValueOnce(new Error('denied'))
    copyBtn.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await vi.advanceTimersByTimeAsync(0)
    expect(copyBtn.querySelector('svg')?.classList.contains('lucide-copy')).toBe(true)
    expect(live.textContent?.trim()).toBe('')

    vi.useRealTimers()
    await wrapper.unmount()
  })

  it('微信弹层没有可点链接：不渲染复制按钮，也不硬加一行链接块', async () => {
    const wrapper = buildWrapper('wechat')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const panel = dialog() as HTMLElement
    expect(panel.querySelector('a[href]')).toBeNull()
    expect(panel.querySelector(`button[aria-label="${zhCN.contactQr.copyLink}"]`)).toBeNull()
    expect(panel.textContent).not.toContain(zhCN.contactQr.qqLinkLabel)
    await wrapper.unmount()
  })
})
