import assert from 'node:assert/strict'
import test from 'node:test'
import { join } from 'node:path'
import { readSource as read, walkVue } from './helpers/fsWalk.ts'

// templates / reseller 仍在使用自己的调色板；views/Recharge* 属于另一分支
const ALLOW = [/(^|\/)(templates|reseller)(\/|$)/, /\/views\/Recharge/]
const PALETTE = /(?:text|bg|border|from|to|via|ring|divide|decoration|fill|stroke|outline)-(?:slate|gray|zinc|neutral|stone|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose)-\d{2,3}\b/

const classicVue = () => {
  const root = new URL('../src/', import.meta.url).pathname
  return [...walkVue(join(root, 'views')), ...walkVue(join(root, 'components'))]
    .filter((f) => !ALLOW.some((re) => re.test(f)))
}

test('classic surfaces speak in tokens, not the tailwind palette', () => {
  const offenders = classicVue().filter((f) => PALETTE.test(read(f)))
  assert.deepEqual(offenders, [])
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
