import { expect, vi } from 'vitest'

/**
 * 宿主方法探针：把浏览器宿主 API 换成**校验接收者(this)**的桩。
 *
 * 背景（2026-12-27 真付事故）：浏览器里 `setInterval` 是 window 的方法，代码若把它
 * 存进普通对象再以 `obj.setInterval()` 调用，`this` 就是那个对象，浏览器抛
 * `TypeError: Illegal invocation`；node --test 不校验 `this`，所以这类缺陷长期假绿。
 * 凡是挂载级用例会触碰轮询/倒计时/宿主动作的，起手先调 `stubHostTimers()`。
 *
 * 口径：
 * - `setInterval/clearInterval` 用合成 id 且不真正调度（轮询用例要可控），接收者必须
 *   严格等于 `globalThis`，否则立刻失败。
 * - `setTimeout/clearTimeout` 委托给真实实现（保持页面行为），接收者允许 `globalThis`
 *   或 `undefined`——Vue/Vitest 内部在严格模式下会裸调 `setTimeout(...)`，`this` 是
 *   undefined，属正常；而「存进对象再 `obj.setTimeout()`」时 `this` 是那个对象，仍会被抓。
 */

const realSetTimeout = globalThis.setTimeout
const realClearTimeout = globalThis.clearTimeout

export interface HostTimerStubs {
  /** setInterval 的调用间隔（毫秒），按调用顺序。 */
  intervals: number[]
  /** clearInterval 收到的定时器 id。 */
  cleared: unknown[]
  /** setTimeout 的调用延迟（毫秒），按调用顺序。 */
  timeouts: number[]
}

export function stubHostTimers(): HostTimerStubs {
  const stubs: HostTimerStubs = { intervals: [], cleared: [], timeouts: [] }

  vi.stubGlobal('setInterval', function (this: unknown, _handler: unknown, ms?: number) {
    expect(this, 'setInterval 必须以 window(globalThis) 为主调，否则浏览器抛 Illegal invocation').toBe(globalThis)
    stubs.intervals.push(Number(ms ?? 0))
    return stubs.intervals.length
  })

  vi.stubGlobal('clearInterval', function (this: unknown, id?: unknown) {
    expect(this, 'clearInterval 必须以 window(globalThis) 为主调').toBe(globalThis)
    stubs.cleared.push(id)
    return undefined
  })

  vi.stubGlobal('setTimeout', function (this: unknown, handler: unknown, ms?: number, ...rest: unknown[]) {
    expect(
      this === globalThis || this === undefined,
      'setTimeout 不能挂在别的对象上调用，否则浏览器抛 Illegal invocation',
    ).toBe(true)
    stubs.timeouts.push(Number(ms ?? 0))
    return realSetTimeout(handler as never, ms, ...(rest as never[]))
  })

  vi.stubGlobal('clearTimeout', function (this: unknown, id?: unknown) {
    expect(this === globalThis || this === undefined, 'clearTimeout 不能挂在别的对象上调用').toBe(true)
    return realClearTimeout(id as never)
  })

  return stubs
}

/** 收尾：恢复被 stub 的宿主方法（配合 afterEach 使用）。 */
export function restoreHostTimers() {
  vi.unstubAllGlobals()
}
