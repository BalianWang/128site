import assert from 'node:assert/strict'
import test from 'node:test'
import { readSource as read } from './helpers/fsWalk.ts'

test('inter is self-hosted through the variable weight entry', () => {
  const pkg = JSON.parse(read(new URL('../package.json', import.meta.url)))
  assert.match(pkg.dependencies['@fontsource-variable/inter'] ?? '', /^\^?5\.3\.2$/)
  const main = read(new URL('../src/main.ts', import.meta.url))
  // 变量包没有 latin.css，子集靠 unicode-range；wght.css 只带字重轴，体积最小
  assert.match(main, /import ['"]@fontsource-variable\/inter\/wght\.css['"]/)
  assert.doesNotMatch(main, /@fontsource-variable\/inter(\/index\.css)?['"]/)
})

test('atelier keeps the system stack it renders today', () => {
  const css = read(new URL('../src/style.css', import.meta.url))
  assert.match(css, /body\.atelier-tokens\s*\{[^}]*font-family:\s*system-ui,\s*Avenir,\s*Helvetica,\s*Arial,\s*sans-serif;/)
})

test('font-sans is not pushed into the global theme', () => {
  const css = read(new URL('../src/style.css', import.meta.url))
  const theme = css.slice(css.indexOf('@theme inline {'), css.indexOf(':root {'))
  assert.doesNotMatch(theme, /--font-sans/)
})