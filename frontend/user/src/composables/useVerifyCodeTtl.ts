import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '../stores/app'

/**
 * 验证码有效期提示。
 *
 * 分钟数只认后端公开配置下发的 `verify_code_ttl_minutes`（与后端落库/发信同一个
 * resolver，≤0 后端已经兜底成 config.DefaultVerifyCodeExpireMinutes），这里
 * **不留任何自己的默认值**：字段缺失、不是数字、非正整数时一律返回 null →
 * 页面不渲染提示，绝不会出现「undefined 分钟内有效」或「0 分钟内有效」。
 *
 * 后端字段是 int，所以只接受正整数（不取整：把 "10.5" 取成 10 等于承诺一个并不存在的到期时间）。
 * 1 分钟走单数键 codeTtlHintOne，避免英文出现 "1 minutes"。
 */
export function useVerifyCodeTtl() {
    const appStore = useAppStore()
    const { t } = useI18n()

    const ttlMinutes = computed<number | null>(() => {
        const raw = (appStore.config as Record<string, unknown> | null)?.verify_code_ttl_minutes
        let value: number
        if (typeof raw === 'number') {
            value = raw
        } else if (typeof raw === 'string' && raw.trim() !== '') {
            value = Number(raw)
        } else {
            return null
        }
        if (!Number.isInteger(value) || value <= 0) return null
        return value
    })

    const codeTtlHint = computed(() => {
        const minutes = ttlMinutes.value
        if (minutes === null) return ''
        const key = minutes === 1 ? 'auth.common.codeTtlHintOne' : 'auth.common.codeTtlHint'
        return t(key, { minutes })
    })

    return { ttlMinutes, codeTtlHint }
}