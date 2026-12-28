// The caller supplies the same filtered channels and amount check as the checkout UI.
export function findFirstSelectableChannelId<T extends { id: number }>(
  channels: readonly T[],
  disabled: (channel: T) => boolean,
): number | null {
  const channel = channels.find(item => !disabled(item))
  return channel ? Number(channel.id) : null
}

export function resolveCheckoutChannel<T extends { id: number }>(options: {
  channels: readonly T[]
  current: number | null
  manual: boolean
  defaultId?: number | null
  fallbackId?: number | null
  online: boolean
  disabled: (channel: T) => boolean
}): number | null {
  const { channels, current, manual, defaultId, fallbackId, online, disabled } = options
  if (!online) return null

  const isUsable = (id: number | null | undefined): id is number => {
    if (id === null || id === undefined || !Number.isFinite(Number(id))) return false
    const channel = channels.find(item => Number(item.id) === Number(id))
    return Boolean(channel) && !disabled(channel as T)
  }

  // 手动选择的渠道即使被设备过滤或金额禁用，也不静默替换为其它渠道。
  if (manual) {
    return isUsable(current) ? Number(current) : null
  }

  // 非手动：优先配置默认渠道；默认渠道不可用时回落到首个可选择渠道。
  if (isUsable(defaultId)) return Number(defaultId)
  if (isUsable(fallbackId)) return Number(fallbackId)
  return null
}
