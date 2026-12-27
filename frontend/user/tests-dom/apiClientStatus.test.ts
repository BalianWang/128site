import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

/**
 * 传输层用例：账号核验不可用时下单接口回**真实 HTTP 503**（而不是全站惯例的 HTTP 200 + body
 * status_code）。前端必须能把这种非 2xx 吃下来：解析 body 拿业务码与后端本地化文案，
 * 页面上给买家看的是人话 + 可重试，而不是"网络错误"或原始英文。
 */

const jsonResponse = (status: number, body: unknown) =>
    ({
        ok: status >= 200 && status < 300,
        status,
        json: async () => body,
        blob: async () => new Blob(),
    }) as unknown as Response

const loadClient = async () => {
    vi.resetModules()
    const mod = await import('../src/api/client')
    return mod.api
}

describe('HTTP 传输：非 2xx + JSON body', () => {
    let fetchMock: ReturnType<typeof vi.fn>

    beforeEach(() => {
        fetchMock = vi.fn()
        vi.stubGlobal('fetch', fetchMock)
        // 传输层会把非 2xx 打进 console.error；用例只关心降级结果，不刷屏。
        vi.spyOn(console, 'error').mockImplementation(() => {})
    })

    afterEach(() => {
        vi.unstubAllGlobals()
    })

    it('下单遇到核验不可用（HTTP 503）：抛出带 status/statusCode 的错误，message 用后端本地化文案', async () => {
        const msg = '暂时无法核验账号订阅状态，请稍后重试。'
        fetchMock.mockResolvedValue(jsonResponse(503, { status_code: 503, msg, data: null }))
        const api = await loadClient()

        await expect(api.post('/gpt-recharge/orders', { sku: 'PLUS' })).rejects.toMatchObject({
            message: msg,
            status: 503,
            statusCode: 503,
        })
    })

    it('503 但 body 缺 msg：回落到通用服务不可用文案，不退化成"网络错误"', async () => {
        fetchMock.mockResolvedValue(jsonResponse(503, { status_code: 503, data: null }))
        const api = await loadClient()

        const err = await api.post('/gpt-recharge/orders', {}).catch((e: any) => e)
        expect(err.status).toBe(503)
        expect(err.message).not.toBe('')
        expect(err.message).not.toMatch(/network/i)
    })

    it('免费账号的正常下单仍是 2xx：直接返回 body，不抛错', async () => {
        fetchMock.mockResolvedValue(
            jsonResponse(200, { status_code: 0, msg: 'success', data: { order_no: 'DJ1' } }),
        )
        const api = await loadClient()

        const res = await api.post('/gpt-recharge/orders', {})
        expect(res.data.data.order_no).toBe('DJ1')
    })

    it('已订阅账号被拒（HTTP 200 + status_code 400）：仍按业务错误抛出，带本地化文案', async () => {
        const msg = '该账号已有未到期的订阅，暂时不能充值；请等到期后再来或联系客服。'
        fetchMock.mockResolvedValue(jsonResponse(200, { status_code: 400, msg, data: null }))
        const api = await loadClient()

        await expect(api.post('/gpt-recharge/orders', {})).rejects.toMatchObject({
            message: msg,
            statusCode: 400,
        })
    })
})