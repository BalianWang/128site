import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '../stores/app'

/**
 * 验证码有效期提示。
 *
 * 分钟数只认后端公开配置下发的 `verify_code_ttl_minutes`（与后端落库/发信同一个
 * resolver，≤0 后端已经兜底成 10），这里**不留任何自己的默认值**：
 * 字段缺失、不是数字、非正数时一律返回 null → 页面不渲染提示，
 * 绝不会出现「undefined 分钟内有效」或「0 分钟内有效」。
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
        if (!Number.isFinite(value)) return null
        const minutes = Math.floor(value)
        return minutes > 0 ? minutes : null
    })

    const codeTtlHint = computed(() => {
        if (ttlMinutes.value === null) return ''
        return t('auth.common.codeTtlHint', { minutes: ttlMinutes.value })
    })

    return { ttlMinutes, codeTtlHint }
}