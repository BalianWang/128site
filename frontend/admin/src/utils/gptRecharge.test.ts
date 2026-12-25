import { describe, expect, it } from 'vitest'
import { permissionKeys } from './gptRecharge'

describe('gptRecharge 权限键（缺陷 29：内部卡只读库存汇总）', () => {
  it('库存汇总权限键必须与后端 Casbin object 完全一致', () => {
    // 后端 internal/authz/bootstrap.go 运营角色种子：/admin/gpt-recharge/inventory + GET。
    expect(permissionKeys.inventoryRead).toBe('GET:/admin/gpt-recharge/inventory')
  })

  it('全部权限键都是 METHOD:/admin/gpt-recharge/... 形式，避免拼错路径导致入口恒隐藏', () => {
    Object.values(permissionKeys).forEach((key) => {
      expect(key).toMatch(/^(GET|POST|PUT|PATCH|DELETE):\/admin\/gpt-recharge\//)
    })
  })
})