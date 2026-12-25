/**
 * 确定性封面艺术：同一个 seed 永远得到同一组渐变。
 * 纯函数、不碰 DOM，方便 node:test 直接断言。
 */
const PALETTE = ['marigold', 'honey', 'coral', 'ember', 'plum'] as const

const fnv1a = (input: string): number => {
  let hash = 0x811c9dc5
  for (let i = 0; i < input.length; i++) {
    hash ^= input.charCodeAt(i)
    hash = Math.imul(hash, 0x01000193)
  }
  return hash >>> 0
}

export type CoverArt = {
  backgroundImage: string
  accent: string
}

/** 空 seed 归一到 `default`，避免所有无 slug 商品塌成同一块空白 */
export function coverArtStyle(seed?: string): CoverArt {
  const hash = fnv1a(seed?.trim() || 'default')
  const a = PALETTE[hash % PALETTE.length]
  const b = PALETTE[(hash >>> 8) % PALETTE.length]
  return {
    accent: `var(--ui-art-${a})`,
    backgroundImage: [
      `radial-gradient(120% 120% at ${20 + (hash % 40)}% 15%, var(--ui-art-${a}) 0%, transparent 60%)`,
      `radial-gradient(90% 90% at ${70 + (hash % 20)}% 85%, var(--ui-art-${b}) 0%, transparent 65%)`,
      `linear-gradient(${(hash >>> 16) % 360}deg, var(--ui-bg-soft) 0%, var(--ui-bg-muted) 100%)`,
    ].join(', '),
  }
}