import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'

/** 与 codemod 共用同一份排除规则，避免测试放行、脚本改到 reseller / templates */
export const CLASSIC_EXCLUDE = /(^|\/)(templates|reseller|reseller-console)(\/|$)/

export function walkVue(dir: string, out: string[] = []): string[] {
  for (const name of readdirSync(dir)) {
    const full = join(dir, name)
    if (statSync(full).isDirectory()) {
      if (!CLASSIC_EXCLUDE.test(full)) walkVue(full, out)
    } else if (full.endsWith('.vue')) {
      out.push(full)
    }
  }
  return out
}

export const readSource = (url: URL | string) => readFileSync(url, 'utf8')