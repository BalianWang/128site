import { beforeEach, describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useAdminAuthStore } from './auth'

/**
 * 缺陷 N21：充值后台入口要同时服务"订单查询"与"库存只读"两个岗位，
 * 菜单与路由守卫按"任一命中"放行。这里钉住 hasAnyPermission 的三条边界：
 * 空 → 放行（与原 hasPermission(undefined) 行为一致）、任一命中 → 放行、无命中 → 拦。
 */
describe('admin auth store · hasAnyPermission', () => {
  const ordersRead = 'GET:/admin/gpt-recharge/orders'
  const inventoryRead = 'GET:/admin/gpt-recharge/inventory'

  beforeEach(() => {
    localStorage.clear()
    setActivePinia(createPinia())
  })

  it('没有声明任何权限键时放行，与 hasPermission(undefined) 保持一致', () => {
    const store = useAdminAuthStore()
    store.permissions = []
    expect(store.hasPermission(undefined)).toBe(true)
    expect(store.hasAnyPermission([])).toBe(true)
    expect(store.hasAnyPermission([undefined])).toBe(true)
  })

  it('运营只持库存只读权限时，入口按任一放行但单独要订单权限仍被拦', () => {
    const store = useAdminAuthStore()
    store.isSuper = false
    store.permissions = [inventoryRead]
    expect(store.hasAnyPermission([ordersRead, inventoryRead])).toBe(true)
    expect(store.hasAnyPermission([ordersRead])).toBe(false)
  })

  it('持订单查询权限的岗位同样命中入口，且没有相关权限时被拦', () => {
    const store = useAdminAuthStore()
    store.isSuper = false
    store.permissions = [ordersRead]
    expect(store.hasAnyPermission([ordersRead, inventoryRead])).toBe(true)

    store.permissions = ['GET:/admin/orders']
    expect(store.hasAnyPermission([ordersRead, inventoryRead])).toBe(false)
  })
})