import assert from 'node:assert/strict'
import test from 'node:test'
import { join } from 'node:path'
import { classicVue as allClassicVue, readSource as read, srcDir, walkTs } from './helpers/fsWalk.ts'

// templates / reseller 仍在使用自己的调色板；views/Recharge* 属于另一分支
const ALLOW = [/(^|\/)(templates|reseller)(\/|$)/, /\/views\/Recharge/]
const PALETTE = /(?:text|bg|border(?:-[trblxyse])?|from|to|via|ring|divide(?:-[xy])?|decoration|fill|stroke|outline)-(?:slate|gray|zinc|neutral|stone|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose)-\d{2,3}\b/

const classicVue = () => allClassicVue().filter((f) => !ALLOW.some((re) => re.test(f)))

/**
 * 调色板也可能藏在 composables / utils 里（库存徽章就是这样漏出去的），
 * 所以颜色守卫必须扫到它们，而不只是 .vue。
 */
const classicSources = () => [
  ...classicVue(),
  ...walkTs(join(srcDir(), 'composables')),
  ...walkTs(join(srcDir(), 'utils')),
].filter((f) => !ALLOW.some((re) => re.test(f)))

test('classic surfaces speak in tokens, not the tailwind palette', () => {
  const offenders = classicSources().filter((f) => PALETTE.test(read(f)))
  assert.deepEqual(offenders, [])
})

test('the color scan really covers composables and utils', () => {
  const scanned = classicSources()
  assert.ok(scanned.some((f) => /\/composables\/useProductDetail\.ts$/.test(f)), 'composables missing from the palette sweep')
  assert.ok(scanned.some((f) => /\/utils\/money\.ts$/.test(f)), 'utils missing from the palette sweep')
})

test('no hue-derived placeholder survived the cover-art migration', () => {
  assert.match(read(new URL('../src/lib/coverArt.ts', import.meta.url)), /coverArtStyle/)
  const offenders = classicVue().filter((f) => /hsl\(var\(--h\)/.test(read(f)))
  assert.deepEqual(offenders, [])
})

test('brand palette is defined once, in the scoped token block', () => {
  const css = read(new URL('../src/style.css', import.meta.url))
  const light = css.slice(css.indexOf('/* === editorial:light:begin'), css.indexOf('/* === editorial:light:end'))
  for (const token of ['--ui-art-marigold', '--ui-art-honey', '--ui-art-coral', '--ui-art-ember', '--ui-art-plum']) {
    assert.ok(light.includes(token), `${token} missing from the classic light block`)
  }
})
