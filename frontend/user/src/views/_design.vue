<template>
  <!-- dev-only 设计令牌目录：不进生产包，文案用英文开发标签，不走 i18n -->
  <div class="min-h-screen bg-background px-6 py-10 text-foreground">
    <header class="mx-auto mb-10 flex max-w-6xl flex-wrap items-end justify-between gap-4">
      <div>
        <h1 class="t-heading-l">Classic · Editorial</h1>
        <p class="t-body mt-1 text-muted-foreground">Design tokens and primitives. Development only.</p>
      </div>
      <Button variant="outline" size="sm" @click="toggleTheme">
        {{ theme === 'dark' ? 'Light' : 'Dark' }}
      </Button>
    </header>

    <main class="mx-auto max-w-6xl space-y-14">
      <section id="tokens">
        <h2 class="t-heading-m mb-4">Tokens</h2>
        <div class="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-4">
          <div v-for="token in colorTokens" :key="token" class="overflow-hidden rounded-[6px] border border-hairline">
            <div class="h-14" :style="{ background: `var(${token})` }"></div>
            <div class="t-caption px-2 py-1.5 text-muted-foreground">{{ token }}</div>
          </div>
        </div>
      </section>

      <section id="type">
        <h2 class="t-heading-m mb-4">Type</h2>
        <div class="space-y-5 rounded-[6px] border border-hairline p-6">
          <p class="t-display">Display 订阅，按月开始</p>
          <p class="t-heading-l">Heading L 标题层级</p>
          <p class="t-heading-m">Heading M 段落标题</p>
          <p class="t-heading-s">Heading S 卡片标题</p>
          <p class="t-body-lg">Body large：中文正文行高按汉字方块补足，英文保持原样。</p>
          <p class="t-body">Body：默认正文 16px，中英文同页不会出现两套节奏。</p>
          <p class="t-label">Label</p>
          <p class="t-caption text-muted-foreground">Caption 13px</p>
          <p class="t-num t-heading-m">¥1,299.00 / 2,400.00</p>
        </div>
      </section>

      <section id="buttons">
        <h2 class="t-heading-m mb-4">Buttons</h2>
        <div class="flex flex-wrap items-center gap-3 rounded-[6px] border border-hairline p-6">
          <Button>Default</Button>
          <Button variant="outline">Outline</Button>
          <Button variant="secondary">Secondary</Button>
          <Button variant="ghost">Ghost</Button>
          <Button variant="destructive">Destructive</Button>
          <Button variant="link">Link</Button>
          <Button disabled>Disabled</Button>
          <Button size="xl">Extra large</Button>
          <Button size="2xl">2XL</Button>
        </div>
      </section>

      <section id="inputs">
        <h2 class="t-heading-m mb-4">Inputs</h2>
        <div class="grid gap-3 rounded-[6px] border border-hairline p-6 sm:grid-cols-2">
          <Input placeholder="Default input" />
          <Input shape="pill" placeholder="Pill input" />
          <Textarea class="sm:col-span-2" placeholder="Textarea keeps the 6px field" />
        </div>
      </section>

      <section id="cards">
        <h2 class="t-heading-m mb-4">Cards</h2>
        <div class="grid gap-4 sm:grid-cols-3">
          <Card>
            <CardHeader>
              <CardTitle class="t-heading-s">Plain card</CardTitle>
              <CardDescription class="t-body text-muted-foreground">6px radius, hairline border, no shadow.</CardDescription>
            </CardHeader>
            <CardContent>
              <Badge variant="secondary">Secondary</Badge>
              <Badge variant="success" class="ml-1">Success</Badge>
            </CardContent>
          </Card>
          <Card class="theme-float">
            <CardHeader>
              <CardTitle class="t-heading-s">Floating surface</CardTitle>
              <CardDescription class="t-body text-muted-foreground">.theme-float draws a hairline instead of a blur.</CardDescription>
            </CardHeader>
          </Card>
          <Card>
            <CardHeader>
              <CardTitle class="t-heading-s">Disabled text</CardTitle>
              <CardDescription class="t-body" style="color: var(--ui-text-disabled)">Uses --ui-text-disabled.</CardDescription>
            </CardHeader>
          </Card>
        </div>
      </section>

      <section id="plans">
        <h2 class="t-heading-m mb-4">Plans</h2>
        <div class="grid gap-4 md:grid-cols-3">
          <div v-for="plan in planPlaceholders" :key="plan.name" class="rounded-[6px] border p-8"
            :class="plan.popular ? 'border-foreground' : 'border-hairline'">
            <div class="flex items-center justify-between">
              <span class="t-heading-s">{{ plan.name }}</span>
              <span v-if="plan.popular" class="t-caption uppercase text-muted-foreground">Popular</span>
            </div>
            <p class="t-body mt-1 text-muted-foreground">{{ plan.tagline }}</p>
            <p class="t-caption mt-6 text-muted-foreground">Price on product page</p>
            <Button variant="outline" size="2xl" class="mt-3 w-full">View plans</Button>
          </div>
        </div>
      </section>

      <section id="cover">
        <h2 class="t-heading-m mb-4">Cover art</h2>
        <div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
          <div class="aspect-[4/3] rounded-[6px]" :style="{ backgroundImage: coverPreview }"></div>
          <div class="aspect-[4/3] rounded-[6px]" style="background: var(--ui-bg-soft)"></div>
          <div class="aspect-[4/3] rounded-[6px]" style="background: var(--ui-bg-muted)"></div>
          <div class="aspect-[4/3] rounded-[6px]" style="background: var(--ui-art-marigold)"></div>
        </div>
      </section>
    </main>
  </div>
</template>

<script setup lang="ts">
// dev-only, not i18n. T11/T12 会把 #plans / #cover 换成真组件。
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { useTheme } from '@/utils/theme'

const { theme, toggleTheme } = useTheme()

const colorTokens = [
  '--ui-bg-page', '--ui-bg-elevated', '--ui-bg-soft', '--ui-bg-muted',
  '--ui-text-primary', '--ui-text-secondary', '--ui-text-muted', '--ui-text-disabled',
  '--ui-border', '--ui-border-strong', '--ui-border-control', '--ui-focus-ring',
  '--ui-accent', '--ui-accent-hover', '--ui-accent-soft', '--ui-accent-warm',
  '--ui-price-promotion', '--ui-success', '--ui-warning', '--ui-danger',
]

const planPlaceholders = [
  { name: 'PLUS', tagline: 'Everyday personal use', popular: false },
  { name: 'PRO20', tagline: 'Heavy daily use', popular: true },
  { name: 'PRO50', tagline: 'Teams and small studios', popular: false },
]

const coverPreview = [
  'radial-gradient(120% 120% at 26% 15%, var(--ui-art-marigold) 0%, transparent 60%)',
  'radial-gradient(90% 90% at 74% 85%, var(--ui-art-coral) 0%, transparent 65%)',
  'linear-gradient(210deg, var(--ui-bg-soft) 0%, var(--ui-bg-muted) 100%)',
].join(', ')
</script>