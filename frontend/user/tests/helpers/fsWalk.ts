import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

/**
 * 与 codemod 共用同一份排除规则，避免测试放行、脚本改到 reseller / templates。
 * node_modules / dist 也必须排除：它们不是源码，遍历它们只会拖慢并误报。
 */
export const CLASSIC_EXCLUDE = /(^|\/)(templates|reseller|reseller-console|node_modules|dist)(\/|$)/

export function walkByExt(dir: string, exts: string[], out: string[] = []): string[] {
  for (const name of readdirSync(dir)) {
    const full = join(dir, name)
    if (statSync(full).isDirectory()) {
      if (!CLASSIC_EXCLUDE.test(full)) walkByExt(full, exts, out)
    } else if (exts.some((ext) => full.endsWith(ext))) {
      out.push(full)
    }
  }
  return out
}

export function walkVue(dir: string, out: string[] = []): string[] {
  return walkByExt(dir, ['.vue'], out)
}

/** composables / utils 等纯 TS 源码：颜色、金额守卫必须覆盖到它们，不能只扫 .vue */
export function walkTs(dir: string, out: string[] = []): string[] {
  return walkByExt(dir, ['.ts'], out)
}

/** src 根目录的绝对路径：用 fileURLToPath，URL.pathname 在含空格/中文的路径下会挂 */
export const srcDir = (): string => fileURLToPath(new URL('../../src/', import.meta.url))

/** 遍历 classic surface：views + components（调用方可再追加 composables / utils） */
export function classicVue(root: string = srcDir()): string[] {
  return [...walkVue(join(root, 'views')), ...walkVue(join(root, 'components'))]
}

export const readSource = (url: URL | string) =>
  readFileSync(typeof url === 'string' ? url : fileURLToPath(url), 'utf8')