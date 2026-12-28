import { onMounted, ref } from 'vue'
import { gptRechargeAPI, parsePlanCatalog } from '../api'
import { planStockFromCatalog, type PlanStockMap } from '../constants/plans'

/**
 * 首页套餐卡的库存映射：进页面拉一次目录，之后不再轮询。
 *
 * 只解决"卡片按钮该显示订阅还是联系客服补货"，不是库存闸：
 * - 请求失败 / 目录空（开售闸未就绪后端回空数组）/ 某档没返回 → 该档 unknown，
 *   按钮退回可点的「订阅」，由充值页点击时的实时库存闸兜底；
 * - 拿到 available === 0 才算售罄，按钮变「联系客服补货」且不可点。
 * 用户切档只是就地重算（组件里按档取表），不发请求。
 */
export const usePlanStock = () => {
  const stock = ref<PlanStockMap>({})

  const loadPlanStock = async () => {
    try {
      const response = await gptRechargeAPI.plans()
      stock.value = planStockFromCatalog(parsePlanCatalog(response.data?.data))
    } catch {
      // 库存拿不到就是"未知"，不弹错、不拦住订阅入口；实时闸在充值页。
      stock.value = {}
    }
  }

  onMounted(loadPlanStock)

  return { stock }
}