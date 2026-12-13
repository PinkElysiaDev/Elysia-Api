import { expect, test, type Page } from '@playwright/test'
import type { AgentStreamEvent } from '../src/lib/agent/types'

async function mockAdmin(page: Page, onSeq?: () => void) {
  await page.addInitScript(() => {
    localStorage.setItem('elysia-webui.panel-token', 'test-only-token')
    localStorage.setItem('elysia-webui.theme', 'light')
  })
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith('/seq')) {
      onSeq?.()
      return route.fulfill({ json: { ok: true, data: { seq: 1 } } })
    }
    const data = /\/usage\/(trend|by-model|by-model-daily)$/.test(path) ? []
      : path.endsWith('/protocols/enabled') ? { items: [] }
        : path.endsWith('/model-catalog/status') ? { loaded: true, count: 0 }
          : { items: [], total: 0 }
    await route.fulfill({ json: { ok: true, data } })
  })
}

test('admin CRUD pages expose landmarks, accessible dialog focus, and Escape close', async ({ page }) => {
  await mockAdmin(page)
  const surfaces = [
    { hash: '/#/sources', heading: '模型源', createButton: '新增模型源' },
    { hash: '/#/groups', heading: '模型组', createButton: '新增模型组' },
    { hash: '/#/tokens', heading: '访问令牌', createButton: '新增令牌' },
  ]
  for (const surface of surfaces) {
    await page.goto(surface.hash)
    await expect(page.getByRole('navigation', { name: '主导航' })).toBeVisible()
    await expect(page.getByRole('main')).toBeVisible()
    await expect(page.getByRole('heading', { name: surface.heading, exact: true })).toBeVisible()

    const trigger = page.getByRole('button', { name: surface.createButton }).first()
    await trigger.focus()
    await page.keyboard.press('Enter')
    const dialog = page.getByRole('dialog')
    await expect(dialog).toBeVisible()
    await expect.poll(() => dialog.evaluate((el) => el.contains(document.activeElement))).toBe(true)

    await page.keyboard.press('Escape')
    await expect(dialog).not.toBeVisible()
  }
})

test('useUsageLive pauses seq polling while hidden and immediately refreshes on return', async ({ page }) => {
  let seqCalls = 0
  await page.addInitScript(() => {
    let state: DocumentVisibilityState = 'visible'
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => state,
    })
    ;(window as Window & { setMockVisibility?: (next: DocumentVisibilityState) => void }).setMockVisibility = (next) => {
      state = next
      document.dispatchEvent(new Event('visibilitychange'))
    }
  })
  await mockAdmin(page, () => { seqCalls += 1 })
  await page.clock.install({ time: new Date('2026-12-04T08:00:00Z') })
  await page.goto('/#/usage-logs')
  await expect.poll(() => seqCalls).toBeGreaterThanOrEqual(1)

  await page.evaluate(() => {
    (window as Window & { setMockVisibility?: (next: DocumentVisibilityState) => void }).setMockVisibility?.('hidden')
  })
  await page.clock.pauseAt(new Date('2026-12-04T08:10:00Z'))
  const callsWhileHiddenStart = seqCalls
  await page.clock.fastForward(6_500)
  expect(seqCalls).toBe(callsWhileHiddenStart)

  await page.evaluate(() => {
    (window as Window & { setMockVisibility?: (next: DocumentVisibilityState) => void }).setMockVisibility?.('visible')
  })
  await expect.poll(() => seqCalls).toBeGreaterThan(callsWhileHiddenStart)
})

test('agent stream coalesces bursty deltas per animation frame and flushes cleanly before turn_done', async ({ page }) => {
  type StreamWindow = Window & {
    pushAgentEvent?: (event: AgentStreamEvent) => void
    finishAgentStream?: () => void
  }
  const session = {
    id: 'coalesce-1',
    title: '帧合并流式测试',
    mode: 'create',
    status: 'idle',
    createdAt: '2026-12-04T08:00:00Z',
    updatedAt: '2026-12-04T08:00:00Z',
    settings: { modelSourceId: 'test', modelName: 'test-model', thinkingEnabled: true },
  }
  let persistedAssistantText = ''
  await page.addInitScript(() => {
    localStorage.setItem('elysia-webui.panel-token', 'test-only-token')
    localStorage.setItem('elysia-webui.theme', 'light')
    const originalFetch = window.fetch
    window.fetch = (input, init) => {
      if (String(input).endsWith('/agent/sessions/coalesce-1/messages') && init?.method === 'POST') {
        return Promise.resolve(new Response(new ReadableStream({
          start(controller) {
            const w = window as StreamWindow
            w.pushAgentEvent = (event) => controller.enqueue(new TextEncoder().encode(
              `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`,
            ))
            w.finishAgentStream = () => controller.close()
          },
        }), { headers: { 'Content-Type': 'text/event-stream' } }))
      }
      return originalFetch(input, init)
    }
  })
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    const data = path.endsWith('/seq') ? { seq: 1 }
      : path.endsWith('/agent/sessions') ? { items: [session] }
        : path.endsWith('/sessions/coalesce-1') ? {
            session,
            messages: persistedAssistantText
              ? [{ seq: 1, role: 'assistant', content: { text: persistedAssistantText }, createdAt: '2026-12-04T08:00:01Z' }]
              : [],
          }
          : path.endsWith('/agent/models') ? { items: [{ modelId: 'test', sourceId: 'test', modelName: 'test-model', available: true, canRepair: false }] }
            : path.endsWith('/models') ? { items: [{ id: 'test', sourceId: 'test', name: 'test-model', enabled: true, type: 'llm', maxTokens: 100000 }] }
              : path.endsWith('/model-sources') ? { items: [{ id: 'test', name: 'Test', enabled: true }] }
                : { items: [], total: 0 }
    await route.fulfill({ json: { ok: true, data } })
  })

  await page.goto('/#/agent')
  await page.locator('[role="button"]').filter({ has: page.getByText(session.title, { exact: true }) }).press('Enter')
  const input = page.getByPlaceholder('请描述你的任务')
  await expect(input).toBeVisible()
  await input.fill('测试流式帧合并')
  await input.press('Enter')
  await expect.poll(() => page.evaluate(() => Boolean((window as StreamWindow).pushAgentEvent))).toBe(true)

  await page.evaluate(() => {
    const w = window as StreamWindow
    const chunks = ['Hel', 'lo ', 'rAF ', 'co', 'ales', 'ced ', 'world!']
    for (const delta of chunks) {
      w.pushAgentEvent?.({ type: 'text_delta', delta })
    }
  })
  await expect(page.getByText('Hello rAF coalesced world!')).toBeVisible()

  persistedAssistantText = 'Hello rAF coalesced world!'
  await page.evaluate(() => {
    const w = window as StreamWindow
    w.pushAgentEvent?.({ type: 'turn_done' })
    w.finishAgentStream?.()
  })
  await expect(page.getByText('Hello rAF coalesced world!')).toBeVisible()
})

test('agent session polling and overview minute tick pause while tab is hidden and refresh on return', async ({ page }) => {
  let detailCalls = 0
  const session = {
    id: 'poll-1',
    title: '隐藏页停轮询测试',
    mode: 'create',
    status: 'idle',
    createdAt: '2026-12-04T08:00:00Z',
    updatedAt: '2026-12-04T08:00:00Z',
    settings: { modelSourceId: 'test', modelName: 'test-model' },
  }
  await page.addInitScript(() => {
    localStorage.setItem('elysia-webui.panel-token', 'test-only-token')
    localStorage.setItem('elysia-webui.theme', 'light')
    let state: DocumentVisibilityState = 'visible'
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => state,
    })
    ;(window as Window & { setMockVisibility?: (next: DocumentVisibilityState) => void }).setMockVisibility = (next) => {
      state = next
      document.dispatchEvent(new Event('visibilitychange'))
    }
  })
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    if (path.endsWith('/sessions/poll-1')) {
      detailCalls += 1
      await route.fulfill({ json: { ok: true, data: { session, messages: [] } } })
      return
    }
    const data = path.endsWith('/seq') ? { seq: 1 }
      : path.endsWith('/agent/sessions') ? { items: [session] }
        : path.endsWith('/agent/models') ? { items: [] }
          : { items: [], total: 0 }
    await route.fulfill({ json: { ok: true, data } })
  })

  await page.clock.install({ time: new Date('2026-12-04T08:00:00Z') })
  await page.goto('/#/agent')
  await page.locator('[role="button"]').filter({ has: page.getByText(session.title, { exact: true }) }).press('Enter')
  await expect.poll(() => detailCalls).toBeGreaterThanOrEqual(1)

  await page.evaluate(() => {
    (window as Window & { setMockVisibility?: (next: DocumentVisibilityState) => void }).setMockVisibility?.('hidden')
  })
  const callsWhileHiddenStart = detailCalls
  await page.clock.fastForward(45_000)
  expect(detailCalls).toBe(callsWhileHiddenStart)

  await page.evaluate(() => {
    (window as Window & { setMockVisibility?: (next: DocumentVisibilityState) => void }).setMockVisibility?.('visible')
  })
  await expect.poll(() => detailCalls).toBeGreaterThan(callsWhileHiddenStart)
})
