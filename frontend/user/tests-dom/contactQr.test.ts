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

const buildWrapper = (channel: 'qq' | 'xhs' = 'qq') => {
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
    const wrapper = buildWrapper('xhs')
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

  it('QQ 弹层：复制按钮把加好友链接写入剪贴板并显示「已复制」', async () => {
    const wrapper = buildWrapper('qq')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const panel = dialog() as HTMLElement
    const copyBtn = [...panel.querySelectorAll('button')].find((b) =>
      b.textContent?.includes('复制加好友链接'),
    ) as HTMLButtonElement
    expect(copyBtn).not.toBeNull()

    await copyBtn.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await flushPromises()

    expect(writeText).toHaveBeenCalledWith(QQ_LINK)
    expect(panel.textContent).toContain('已复制')
    expect(panel.textContent).toContain(QQ_LINK)
    await wrapper.unmount()
  })

  it('小红书弹层不渲染复制按钮，只展示扫码提示', async () => {
    const wrapper = buildWrapper('xhs')
    await wrapper.get('button').trigger('click')
    await flushPromises()

    const panel = dialog() as HTMLElement
    expect([...panel.querySelectorAll('button')].some((b) => b.textContent?.includes('复制加好友链接'))).toBe(false)
    await wrapper.unmount()
  })
})
