import { expect, test, type Page } from '@playwright/test'
import { cliCommandOf, type AgentMessage, type AgentStreamEvent, type AgentPendingAction } from '../src/lib/agent/types'

const agentPollIntervalMs = 15_000
const agentClockStart = new Date('2026-09-27T12:00:00Z')
// pauseAt 的目标必须严格晚于 install 后已经流逝的假时间：install 与 pauseAt
// 是两次独立 await，中间真实时间在走，同刻 pauseAt 会抛「不能快进到过去」。
// 用例不依赖绝对时刻（所有夹具日期都是常量），预留 1 小时余量让它不可能抛。
const agentClockPause = new Date(agentClockStart.getTime() + 3_600_000)

type StreamWindow = Window & {
  pushAgentEvent: (event: AgentStreamEvent) => void
  finishAgentStream: () => void
  agentTestStreams: { push: (event: AgentStreamEvent) => void; finish: () => void; fail: () => void; signal?: AbortSignal | null }[]
}

const chart = '```chart\n' + JSON.stringify({
  type: 'bar', title: '模型用量', x: ['模型 A', '模型 B'],
  series: [{ name: '请求数', data: [100, 50] }],
}) + '\n```'
const message = (seq: number, role: AgentMessage['role'], content: unknown): AgentMessage => ({
  seq, role, content, createdAt: '2026-09-27T12:00:00Z',
})

async function openAgent(page: Page, messages: AgentMessage[] = [], pendingAction?: AgentPendingAction, hasSecondSession = false, detailFailure?: { status: number; message: string }) {
  const session = {
    id: 'regression', title: '流式与图表回归检查', mode: 'create', status: pendingAction ? 'waiting_approval' : 'idle', pendingAction,
    createdAt: '2026-09-27T12:00:00Z', updatedAt: '2026-09-27T12:00:00Z',
    plan: [{ title: '查看用量', status: 'done' }],
    settings: { modelSourceId: 'test', modelName: 'test-model', thinkingEnabled: false },
  }
  await page.addInitScript(() => {
    localStorage.setItem('elysia-webui.panel-token', 'test-only-token')
    localStorage.setItem('elysia-webui.theme', 'light')
    const originalFetch = window.fetch
    window.fetch = (input, init) => {
      if (String(input).endsWith('/agent/sessions/regression/messages') && init?.method === 'POST') {
        return Promise.resolve(new Response(new ReadableStream({
          start(controller) {
            const streamWindow = window as StreamWindow
            streamWindow.pushAgentEvent = (event) => controller.enqueue(new TextEncoder().encode(
              `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`,
            ))
            streamWindow.finishAgentStream = () => controller.close()
            streamWindow.agentTestStreams ??= []
            streamWindow.agentTestStreams.push({ push: streamWindow.pushAgentEvent, finish: streamWindow.finishAgentStream, fail: () => controller.error(new Error('late old stream error')), signal: init?.signal })
          },
        }), { headers: { 'Content-Type': 'text/event-stream' } }))
      }
      return originalFetch(input, init)
    }
  })
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    if (detailFailure && path.endsWith('/sessions/regression')) {
      return route.fulfill({ status: detailFailure.status, json: { ok: false, error: { code: 'session_read_failed', message: detailFailure.message } } })
    }
    const data = path.endsWith('/seq') ? { seq: 1 }
      : path.endsWith('/agent/sessions') ? { items: hasSecondSession ? [session, { ...session, id: 'next-session', title: 'Second selected session' }] : [session] }
        : path.endsWith('/sessions/regression') ? { session, messages }
          : path.endsWith('/agent/models') ? { items: [{ modelId: 'test', sourceId: 'test', modelName: 'test-model', available: true, canRepair: false }] }
            : path.endsWith('/models') ? { items: [{ id: 'test', sourceId: 'test', name: 'test-model', enabled: true, type: 'llm', maxTokens: 100000 }] }
            : path.endsWith('/model-sources') ? { items: [{ id: 'test', name: 'Test', enabled: true }] }
              : { items: [], total: 0 }
    await route.fulfill({ json: { ok: true, data } })
  })
  await page.goto('/#/agent')
  await page.locator('[role="button"]').filter({ has: page.getByText(session.title, { exact: true }) }).press('Enter')
  if (!pendingAction && !detailFailure) await expect(page.getByPlaceholder('请描述你的任务')).toBeVisible()
  return session
}

for (const status of [404, 500]) {
  test(`session load ${status} ends loading and can recover without losing history`, async ({ page }) => {
    const session = await openAgent(page, [], undefined, false, { status, message: 'Synthetic session failure' })
    await expect(page.getByRole('alert')).toContainText(status === 404 ? '会话不存在' : 'Synthetic session failure')
    await expect(page.getByText('正在加载会话…', { exact: true })).not.toBeVisible()
    await page.route('**/api/admin/agent/sessions/regression', (route) => route.fulfill({ json: { ok: true, data: { session, messages: [message(1, 'assistant', { text: 'Recovered session history' })] } } }))
    await page.getByRole('button', { name: '重试加载' }).click()
    await expect(page.getByText('Recovered session history', { exact: true })).toBeVisible()
    await expect(page.getByRole('alert')).not.toBeVisible()
  })
}

for (const recovery of ['retry', 'poll'] as const) {
  test(`a failed background refresh keeps messages and recovers after ${recovery}`, async ({ page }) => {
    await page.clock.install({ time: agentClockStart })
    await page.clock.pauseAt(agentClockPause)
    const messages = [message(1, 'assistant', { text: 'Keep existing history' })]
    const session = await openAgent(page, messages)
    let reads = 0
    await page.route('**/api/admin/agent/sessions/regression', (route) => {
      reads++
      return route.fulfill({ status: 500, json: { ok: false, error: { code: 'session_read_failed', message: 'Synthetic refresh failure' } } })
    })
    await page.clock.runFor(agentPollIntervalMs)
    await expect(page.getByRole('alert')).toContainText('Synthetic refresh failure')
    await expect(page.getByText('Keep existing history', { exact: true })).toBeVisible()
    expect(reads).toBe(1)
    await page.route('**/api/admin/agent/sessions/regression', (route) => {
      reads++
      return route.fulfill({ json: { ok: true, data: { session, messages } } })
    })
    if (recovery === 'retry') {
      // Paused polling makes this request attributable to the user's click.
      await page.getByRole('button', { name: '重试加载' }).click()
    } else {
      await page.clock.runFor(agentPollIntervalMs)
    }
    await expect(page.getByRole('alert')).not.toBeVisible()
    await expect(page.getByText('Keep existing history', { exact: true })).toBeVisible()
    expect(reads).toBe(2)
  })
}

for (const operation of ['rename', 'settings', 'clear', 'delete', 'create'] as const) {
  test(`a delayed session ${operation} cannot replace a newer selection`, async ({ page }) => {
    const session = await openAgent(page, [message(1, 'assistant', { text: 'first session history' })], undefined, true)
    const nextSession = { ...session, id: 'next-session', title: 'Second selected session' }
    let release!: () => void
    const pending = new Promise<void>((resolve) => { release = resolve })
    let delivered!: () => void
    const delivery = new Promise<void>((resolve) => { delivered = resolve })
    let hasRequested = false
    await page.route('**/api/admin/agent/sessions', async (route) => {
      if (route.request().method() === 'POST') {
        hasRequested = true
        await pending
        await route.fulfill({ json: { ok: true, data: { ...session, id: 'created-late' } } })
        delivered()
        return
      }
      await route.fulfill({ json: { ok: true, data: { items: [session, nextSession] } } })
    })
    await page.route('**/api/admin/agent/sessions/next-session', async (route) => {
      await route.fulfill({ json: { ok: true, data: { session: nextSession, messages: [message(1, 'assistant', { text: 'second session history' })] } } })
    })
    await page.route('**/api/admin/agent/sessions/regression{,/messages?*}', async (route) => {
      if (route.request().method() === 'GET') return route.fallback()
      hasRequested = true
      await pending
      await route.fulfill({ json: { ok: true, data: { ...session, title: 'Renamed first session', settings: { ...session.settings, planMode: true } } } })
      delivered()
    })
    if (operation === 'clear') await page.getByTitle('清空本会话消息（保留草稿与设置）').click()
    if (operation === 'settings') {
      await page.getByTitle('权限控制：审批频繁程度与计划模式').click()
      await page.getByRole('menuitemradio', { name: /^计划模式/ }).click()
    }
    await page.getByTitle('返回会话总览').click()
    const firstCard = page.locator('[role="button"]').filter({ has: page.getByText(session.title, { exact: true }) })
    if (operation === 'rename') {
      await firstCard.getByRole('button', { name: '重命名会话', exact: true }).click()
      await page.locator('[role="button"] input').fill('Renamed first session')
      await page.locator('[role="button"] input').press('Enter')
    }
    if (operation === 'delete') {
      await firstCard.getByRole('button', { name: '删除会话', exact: true }).click()
      await page.getByRole('button', { name: '删除', exact: true }).click()
    }
    if (operation === 'create') await page.getByRole('button', { name: '新建任务', exact: true }).click()
    await expect.poll(() => hasRequested).toBe(true)
    await page.locator('[role="button"]').filter({ has: page.getByText(nextSession.title, { exact: true }) }).press('Enter')
    await expect(page.getByText('second session history', { exact: true })).toBeVisible()
    release()
    await delivery
    await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
    await expect(page.getByText(nextSession.title, { exact: true })).toBeVisible()
    await expect(page.getByText('second session history', { exact: true })).toBeVisible()
    await expect(page.getByText('计划模式', { exact: true })).not.toBeVisible()
    await expect(page.getByPlaceholder('请描述你的任务')).toBeVisible()
  })
}

for (const isFailure of [false, true]) {
  test(`settings save owns same-session interaction until ${isFailure ? 'failure' : 'success'}`, async ({ page }) => {
    const history = [message(1, 'user', { text: 'first question' }), message(2, 'assistant', { text: 'first answer' }), message(3, 'user', { text: 'last question' }), message(4, 'assistant', { text: 'last answer' })]
    const session = await openAgent(page, history)
    let release!: () => void
    const pending = new Promise<void>((resolve) => { release = resolve })
    let mutations = 0
    await page.route('**/api/admin/agent/sessions/regression', async (route) => {
      if (route.request().method() === 'GET') return route.fulfill({ json: { ok: true, data: { session, messages: history } } })
      mutations++
      await pending
      if (isFailure) {
        await route.fulfill({ status: 500, json: { ok: false, error: { code: 'save_failed', message: 'Synthetic settings failure' } } })
      } else {
        Object.assign(session.settings, route.request().postDataJSON().settings)
        await route.fulfill({ json: { ok: true, data: session } })
      }
    })
    await page.getByPlaceholder('请描述你的任务').fill('keep this draft')
    await page.getByTitle('权限控制：审批频繁程度与计划模式').click()
    const automatic = page.getByRole('menuitemradio', { name: /^自动编辑/ })
    const full = page.getByRole('menuitemradio', { name: /^完全控制/ })
    await automatic.click()
    await expect.poll(() => mutations).toBe(1)
    await expect(full).toBeDisabled()
    await expect(page.getByTitle('思考开关与推理强度')).toBeDisabled()
    await expect(page.getByRole('button', { name: /^发送（/ })).toBeDisabled()
    const historyActions = page.getByRole('button', { name: /^(重试本轮|编辑后重发)$/ })
    await expect(historyActions).toHaveCount(4)
    for (const button of await historyActions.all()) await expect(button).toBeDisabled()
    await page.getByPlaceholder('请描述你的任务').press('Enter')
    expect(await page.evaluate(() => (window as StreamWindow).agentTestStreams?.length ?? 0)).toBe(0)
    release()
    await expect(full).toBeEnabled()
    for (const button of await historyActions.all()) await expect(button).toBeEnabled()
    await expect(automatic).toHaveAttribute('aria-checked', isFailure ? 'false' : 'true')
    await expect(page.getByPlaceholder('请描述你的任务')).toHaveValue('keep this draft')
    if (isFailure) await expect(page.getByText('Synthetic settings failure', { exact: true })).toBeVisible()
    expect(mutations).toBe(1)
  })
}

test('an open model picker disables its options during a settings save', async ({ page }) => {
  const session = await openAgent(page)
  let release!: () => void
  const pending = new Promise<void>((resolve) => { release = resolve })
  let mutations = 0
  await page.route('**/api/admin/agent/sessions/regression', async (route) => {
    if (route.request().method() === 'GET') return route.fulfill({ json: { ok: true, data: { session, messages: [] } } })
    mutations++
    await pending
    Object.assign(session.settings, route.request().postDataJSON().settings)
    await route.fulfill({ json: { ok: true, data: session } })
  })
  await page.getByRole('button', { name: 'test-model', exact: true }).click()
  const option = page.getByRole('option', { name: 'test-model', exact: true })
  await expect(option).toBeEnabled()
  // Keyboard activation leaves the model picker open (only pointer/Escape dismisses it).
  await page.getByTitle('权限控制：审批频繁程度与计划模式').press('Enter')
  await page.getByRole('menuitemradio', { name: /^自动编辑/ }).press('Enter')
  await expect.poll(() => mutations).toBe(1)
  await expect(option).toBeVisible()
  await expect(option).toBeDisabled()
  await page.getByPlaceholder('搜索模型或源名…').press('Enter')
  await expect(page.getByRole('dialog', { name: '选择模型', exact: true })).toBeVisible()
  expect(mutations).toBe(1)
  release()
  await expect(option).toBeEnabled()
})

test('settings save invalidates an older poll and suspends new detail reads', async ({ page }) => {
  await page.addInitScript(() => {
    const schedule = window.setInterval
    window.setInterval = (handler, timeout, ...args) => schedule(handler, timeout === 15000 ? 100 : timeout, ...args)
  })
  const session = await openAgent(page)
  const oldSession = structuredClone(session)
  let releasePoll!: () => void
  let releaseSave!: () => void
  const poll = new Promise<void>((resolve) => { releasePoll = resolve })
  const save = new Promise<void>((resolve) => { releaseSave = resolve })
  let reads = 0, readsDuringSave = 0, hasSave = false, hasSaved = false
  await page.route('**/api/admin/agent/sessions/regression', async (route) => {
    if (route.request().method() === 'PATCH') {
      hasSave = true
      await save
      Object.assign(session.settings, route.request().postDataJSON().settings)
      hasSaved = true
      return route.fulfill({ json: { ok: true, data: session } })
    }
    if (hasSave && !hasSaved) readsDuringSave++
    if (++reads === 1) {
      await poll
      return route.fulfill({ json: { ok: true, data: { session: oldSession, messages: [] } } })
    }
    return route.fulfill({ json: { ok: true, data: { session, messages: [] } } })
  })
  await expect.poll(() => reads).toBeGreaterThan(0)
  await page.getByTitle('权限控制：审批频繁程度与计划模式').click()
  await page.getByRole('menuitemradio', { name: /^完全控制/ }).click()
  await expect.poll(() => hasSave).toBe(true)
  await page.waitForTimeout(250) // More than two accelerated polling intervals.
  expect(readsDuringSave).toBe(0)
  releaseSave()
  await expect(page.getByRole('menuitemradio', { name: /^完全控制/ })).toHaveAttribute('aria-checked', 'true')
  releasePoll()
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  await expect(page.getByRole('menuitemradio', { name: /^完全控制/ })).toHaveAttribute('aria-checked', 'true')
})

test('external approval replacement and completion refresh the interaction area', async ({ page }) => {
  await page.addInitScript(() => {
    const schedule = window.setInterval
    window.setInterval = (handler, timeout, ...args) => schedule(handler, timeout === 15000 ? 100 : timeout, ...args)
  })
  const session = await openAgent(page, [], { kind: 'question', calls: [], question: { question: 'First external question' } })
  await expect(page.getByText('First external question', { exact: true })).toBeVisible()
  session.pendingAction = { kind: 'question', calls: [], question: { question: 'Second external question' } }
  await expect(page.getByText('Second external question', { exact: true })).toBeVisible()
  session.status = 'idle'; session.pendingAction = undefined
  await expect(page.getByPlaceholder('请描述你的任务')).toBeVisible()
  await expect(page.getByText('Second external question', { exact: true })).not.toBeVisible()
})

test('another session can save while a pending edit survives an A B A selection', async ({ page }) => {
  const session = await openAgent(page, [], undefined, true)
  const nextSession = { ...structuredClone(session), id: 'next-session', title: 'Second selected session' }
  let release!: () => void
  const pending = new Promise<void>((resolve) => { release = resolve })
  let firstWrites = 0, secondWrites = 0
  await page.route('**/api/admin/agent/sessions/regression', async (route) => {
    if (route.request().method() === 'PATCH') {
      firstWrites++
      await pending
      Object.assign(session.settings, route.request().postDataJSON().settings)
      return route.fulfill({ json: { ok: true, data: session } })
    }
    return route.fulfill({ json: { ok: true, data: { session, messages: [] } } })
  })
  await page.route('**/api/admin/agent/sessions/next-session', async (route) => {
    if (route.request().method() === 'PATCH') {
      secondWrites++
      Object.assign(nextSession.settings, route.request().postDataJSON().settings)
      return route.fulfill({ json: { ok: true, data: nextSession } })
    }
    return route.fulfill({ json: { ok: true, data: { session: nextSession, messages: [] } } })
  })
  await page.getByTitle('权限控制：审批频繁程度与计划模式').click()
  await page.getByRole('menuitemradio', { name: /^自动编辑/ }).click()
  await expect.poll(() => firstWrites).toBe(1)
  await page.getByTitle('返回会话总览').click()
  await page.locator('[role="button"]').filter({ has: page.getByText(nextSession.title, { exact: true }) }).press('Enter')
  await page.getByTitle('权限控制：审批频繁程度与计划模式').click()
  await page.getByRole('menuitemradio', { name: /^完全控制/ }).click()
  await expect.poll(() => secondWrites).toBe(1)
  await expect(page.getByRole('menuitemradio', { name: /^完全控制/ })).toHaveAttribute('aria-checked', 'true')
  await page.getByTitle('返回会话总览').click()
  await page.locator('[role="button"]').filter({ has: page.getByText(session.title, { exact: true }) }).press('Enter')
  release()
  await expect(page.getByPlaceholder('请描述你的任务')).toBeVisible()
  await page.getByTitle('权限控制：审批频繁程度与计划模式').click()
  await expect(page.getByRole('menuitemradio', { name: /^自动编辑/ })).toHaveAttribute('aria-checked', 'true')
  expect(firstWrites).toBe(1)
})

test('an obsolete failed detail request cannot report an error in a new session', async ({ page }) => {
  await page.addInitScript(() => {
    const schedule = window.setInterval
    window.setInterval = (handler, timeout, ...args) => schedule(handler, timeout === 15000 ? 100 : timeout, ...args)
  })
  const session = await openAgent(page, [], undefined, true)
  let release!: () => void
  const pending = new Promise<void>((resolve) => { release = resolve })
  let hasRequested = false
  await page.route('**/api/admin/agent/sessions/regression', async (route) => {
    hasRequested = true
    await pending
    await route.fulfill({ status: 500, json: { ok: false, error: { code: 'session_read_failed', message: 'Obsolete read failure' } } })
  })
  await expect.poll(() => hasRequested).toBe(true)
  const nextSession = { ...session, id: 'next-session', title: 'Second selected session' }
  await page.route('**/api/admin/agent/sessions/next-session', (route) => route.fulfill({ json: { ok: true, data: { session: nextSession, messages: [message(1, 'assistant', { text: 'New selection history' })] } } }))
  await page.getByTitle('返回会话总览').click()
  await page.locator('[role="button"]').filter({ has: page.getByText(nextSession.title, { exact: true }) }).press('Enter')
  await expect(page.getByText('New selection history', { exact: true })).toBeVisible()
  release()
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  await expect(page.getByRole('alert')).not.toBeVisible()
})

test('a stale same-session poll cannot restore an externally completed approval', async ({ page }) => {
  await page.addInitScript(() => {
    const schedule = window.setInterval
    window.setInterval = (handler, timeout, ...args) => schedule(handler, timeout === 15000 ? 100 : timeout, ...args)
  })
  const session = await openAgent(page, [], { kind: 'question', calls: [], question: { question: 'Pending external question' } })
  await expect(page.getByText('Pending external question', { exact: true })).toBeVisible()
  let release!: () => void
  const pending = new Promise<void>((resolve) => { release = resolve })
  let delivered!: () => void
  const delivery = new Promise<void>((resolve) => { delivered = resolve })
  let requests = 0
  await page.route('**/api/admin/agent/sessions/regression', async (route) => {
    if (++requests === 1) {
      await pending
      await route.fulfill({ json: { ok: true, data: { session, messages: [] } } })
      delivered()
      return
    }
    await route.fulfill({ json: { ok: true, data: { session: { ...session, status: 'idle', pendingAction: null }, messages: [] } } })
  })
  await expect(page.getByPlaceholder('请描述你的任务')).toBeVisible()
  release()
  await delivery
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  await expect(page.getByText('Pending external question', { exact: true })).not.toBeVisible()
  await expect(page.getByPlaceholder('请描述你的任务')).toBeVisible()
})

test('a refresh started during streaming cannot erase a newer message', async ({ page }) => {
  const session = await openAgent(page)
  let release!: () => void
  const pending = new Promise<void>((resolve) => { release = resolve })
  let delivered!: () => void
  const delivery = new Promise<void>((resolve) => { delivered = resolve })
  let hasRequested = false
  await page.route('**/api/admin/agent/sessions/regression', async (route) => {
    hasRequested = true
    await pending
    await route.fulfill({ json: { ok: true, data: { session, messages: [] } } })
    delivered()
  })
  const composer = page.getByPlaceholder('请描述你的任务')
  await composer.fill('stream and refresh')
  await composer.press('Enter')
  await page.waitForFunction(() => Boolean((window as StreamWindow).pushAgentEvent))
  await push(page, { type: 'plan_updated', plan: [{ title: 'refresh during stream', status: 'done' }] })
  await expect.poll(() => hasRequested).toBe(true)
  await push(page, { type: 'message', message: message(1, 'assistant', { text: 'newly persisted streamed answer' }) })
  await expect(page.getByText('newly persisted streamed answer', { exact: true })).toBeVisible()
  release()
  await delivery
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  await expect(page.getByText('newly persisted streamed answer', { exact: true })).toBeVisible()
})

test('a streamed message already present in history is updated once by sequence', async ({ page }) => {
  await openAgent(page, [message(1, 'assistant', { text: 'saved assistant message' })])
  const composer = page.getByPlaceholder('请描述你的任务')
  await composer.fill('continue')
  await composer.press('Enter')
  await page.waitForFunction(() => Boolean((window as StreamWindow).pushAgentEvent))
  await push(page, { type: 'message', message: message(1, 'assistant', { text: 'saved assistant message' }) })
  await expect(page.locator('[data-seq="1"]')).toHaveCount(1)
  await expect(page.getByText('saved assistant message', { exact: true })).toBeVisible()
})

for (const ending of ['finish', 'fail'] as const) {
  test(`an old stream ${ending} cannot end a newer turn in the same session`, async ({ page }) => {
    await openAgent(page)
    const composer = page.getByPlaceholder('请描述你的任务')
    await composer.fill('first')
    await composer.press('Enter')
    await page.waitForFunction(() => (window as StreamWindow).agentTestStreams?.length === 1)
    await push(page, { type: 'turn_done' })
    await expect(page.getByTitle('停止本轮')).not.toBeVisible()
    await composer.fill('second')
    await composer.press('Enter')
    await page.waitForFunction(() => (window as StreamWindow).agentTestStreams?.length === 2)
    await page.evaluate((ending) => (window as StreamWindow).agentTestStreams[0][ending](), ending)
    await push(page, { type: 'text_delta', delta: 'new turn remains active' })
    await expect(page.getByText('new turn remains active', { exact: true })).toBeVisible()
    await expect(page.getByTitle('停止本轮')).toBeVisible()
    await expect(page.getByText('late old stream error', { exact: true })).not.toBeVisible()
  })
}

test('a delayed stop response cannot abort the next turn', async ({ page }) => {
  await openAgent(page)
  let release!: () => void
  const pending = new Promise<void>((resolve) => { release = resolve })
  let didStop = false
  await page.route('**/api/admin/agent/sessions/regression/stop', async (route) => {
    didStop = true
    await pending
    await route.fulfill({ json: { ok: true, data: {} } })
  })
  const composer = page.getByPlaceholder('请描述你的任务')
  await composer.fill('first')
  await composer.press('Enter')
  await page.getByTitle('停止本轮').click()
  await expect.poll(() => didStop).toBe(true)
  await push(page, { type: 'turn_done' })
  await expect(page.getByTitle('停止本轮')).not.toBeVisible()
  await composer.fill('next')
  await composer.press('Enter')
  await page.waitForFunction(() => (window as StreamWindow).agentTestStreams?.length === 2)
  release()
  await push(page, { type: 'text_delta', delta: 'next turn' })
  await expect(page.getByText('next turn', { exact: true })).toBeVisible()
  await expect(page.getByTitle('停止本轮')).toBeVisible()
  expect(await page.evaluate(() => (window as StreamWindow).agentTestStreams[1].signal?.aborted)).toBe(false)
})

async function push(page: Page, ...events: AgentStreamEvent[]) {
  await page.evaluate((events) => events.forEach((event) => (window as StreamWindow).pushAgentEvent(event)), events)
}

for (const dismissal of ['close', 'reload'] as const) {
  test(`one-time tool result survives turn completion and clears on ${dismissal}`, async ({ page }) => {
    const persisted: AgentMessage[] = []
    await openAgent(page, persisted)
    const composer = page.getByPlaceholder('请描述你的任务')
    await composer.fill('create a test key')
    await composer.press('Enter')
    await page.waitForFunction(() => Boolean((window as StreamWindow).pushAgentEvent))
    const secret = 'synthetic-one-time-secret'
    const stored = { callId: 'key', name: 'elysia_cli', ok: true, data: { output: '***' } }
    persisted.push(message(1, 'user', { text: 'create a test key' }), message(2, 'tool_result', stored))
    await push(page, { type: 'message', message: persisted[0] },
      { type: 'tool_call', callId: 'key', name: 'elysia_cli' },
      { type: 'tool_result', callId: 'key', result: { ...stored, data: { output: secret } }, message: persisted[1] },
      { type: 'turn_done' })
    await page.evaluate(() => (window as StreamWindow).finishAgentStream())
    const group = page.getByRole('button', { name: /^调用工具/ })
    const row = page.getByRole('button', { name: '查看 elysia_cli 调用详情' })
    await group.click(); await row.click()
    await expect(page.locator('[data-seq="2"] pre')).toHaveText(secret)
    expect(await page.evaluate(() => JSON.stringify(localStorage))).not.toContain(secret)
    if (dismissal === 'close') { await row.click(); await row.click() }
    else {
      await page.reload()
      await page.locator('[role="button"]').filter({ has: page.getByText('流式与图表回归检查', { exact: true }) }).press('Enter')
      await group.click(); await row.click()
    }
    await expect(page.locator('[data-seq="2"] pre')).toHaveText('***')
  })
}

const bars = '.recharts-bar-rectangle path.recharts-rectangle'

test('only elysia_cli exposes a CLI command preview', () => {
  const input = { command: 'elysia source ls' }
  expect(cliCommandOf('elysia_cli', input)).toBe(input.command)
  expect(cliCommandOf('bash', input)).toBeUndefined()
  expect(cliCommandOf('ask_user', input)).toBeUndefined()
  expect(cliCommandOf('elysia_cli', undefined)).toBeUndefined()
})

async function readyChart(page: Page) {
  await openAgent(page, [message(1, 'user', { text: '显示用量' }), message(2, 'assistant', { text: chart })])
  await expect(page.locator(bars)).toHaveCount(2)
  // Recharts' first entrance takes 1500 ms; measure only after it has settled.
  await expect.poll(() => page.locator(bars).first().evaluate((el) => (el as SVGGraphicsElement).getBBox().height)).toBeGreaterThan(180)
  await page.waitForTimeout(200)
}

test('tool_result embedded messages stay between assistant replies during the stream', async ({ page }) => {
  const persisted: AgentMessage[] = []
  await openAgent(page, persisted)
  await page.getByPlaceholder('请描述你的任务').fill('分析用量')
  await page.getByPlaceholder('请描述你的任务').press('Enter')
  await page.waitForFunction(() => Boolean((window as StreamWindow).pushAgentEvent))
  persisted.push(message(1, 'user', { text: '分析用量' }), message(2, 'assistant', {
    text: '先读取日志。', reasoning: '第一阶段思考',
    toolCalls: [{ id: 'a', name: 'elysia_cli', arguments: { command: 'elysia usage logs --days 1 --status failed --limit 10' } }],
  }))
  await push(page, ...persisted.map((message): AgentStreamEvent => ({ type: 'message', message })),
    { type: 'tool_call', callId: 'a', name: 'elysia_cli', input: { command: 'elysia usage logs --days 1 --status failed --limit 10' } })
  const groups = page.getByRole('button', { name: /^调用工具/ })
  await groups.first().click()
  const firstTool = page.getByRole('button', { name: '查看 elysia_cli 调用详情' }).first()
  await expect(firstTool).toContainText('elysia usage logs --days 1 --status failed --limit 10')
  await expect(firstTool).not.toContainText('command=')
  await firstTool.click()
  const result = { callId: 'a', name: 'elysia_cli', ok: true, input: { command: 'elysia usage logs --days 1 --status failed --limit 10' }, data: { output: '日志结果', exitCode: 0 } }
  persisted.push(message(3, 'tool_result', result))
  // This matches Engine.persistToolResult: there is no separate `message` event.
  await push(page, { type: 'tool_result', callId: 'a', result, message: persisted[2] },
    { type: 'text_delta', delta: '接着按模型汇总。' })
  await expect(firstTool).toHaveAttribute('aria-expanded', 'true')
  await expect(page.locator('[data-seq="3"] pre')).toContainText('日志结果')
  const liveText = page.getByText('接着按模型汇总。', { exact: true })
  expect(await groups.first().evaluate((tool, text) => !!(tool.compareDocumentPosition(text!) & Node.DOCUMENT_POSITION_FOLLOWING), await liveText.elementHandle())).toBe(true)
  persisted.push(message(4, 'assistant', { text: '接着按模型汇总。', reasoning: '第二阶段思考' }))
  await push(page, { type: 'message', message: persisted[3] },
    { type: 'tool_call', callId: 'b', name: 'elysia_cli', input: { command: 'elysia usage stats --days 1' } })
  await expect(groups).toHaveCount(2)
  await expect(groups.first()).toHaveAttribute('aria-expanded', 'true')
  await expect(groups.nth(1)).toContainText('执行中')
  const secondResult = { callId: 'b', name: 'elysia_cli', ok: true, input: { command: 'elysia usage stats --days 1' }, data: { requests: 100 } }
  persisted.push(message(5, 'tool_result', secondResult))
  await push(page, { type: 'tool_result', callId: 'b', result: secondResult, message: persisted[4] },
    { type: 'tool_call', callId: 'c', name: 'elysia_cli', input: { command: 'elysia model ls' } })
  await expect(groups.nth(1)).toContainText('2 次')
  const thirdResult = { callId: 'c', name: 'elysia_cli', ok: true, input: { command: 'elysia model ls' }, data: ['test-model'] }
  persisted.push(message(6, 'tool_result', thirdResult), message(7, 'assistant', { text: '分析完毕。' }))
  await push(page, { type: 'tool_result', callId: 'c', result: thirdResult, message: persisted[5] },
    { type: 'message', message: persisted[6] })
  await expect(groups).toHaveCount(2)
  await expect(page.getByRole('button', { name: '复制本轮正文' })).toHaveCount(0)
  await push(page, { type: 'turn_done' })
  await page.evaluate(() => (window as StreamWindow).finishAgentStream())
  await expect(page.getByRole('button', { name: '复制本轮正文' })).toHaveCount(1)
  await expect(groups).toHaveCount(2)
  await expect(groups.first()).toHaveAttribute('aria-expanded', 'true')
  await expect(firstTool).toHaveAttribute('aria-expanded', 'true')
  // Reload from stored messages to exercise history replay independently of SSE.
  await page.reload()
  await page.locator('[role="button"]').filter({ has: page.getByText('流式与图表回归检查', { exact: true }) }).press('Enter')
  await expect(groups).toHaveCount(2)
  await groups.first().click()
  await expect(firstTool).toContainText('elysia usage logs --days 1 --status failed --limit 10')
  await expect(firstTool).not.toContainText('command=')
  await firstTool.click()
  await expect(page.locator('[data-seq="3"] pre')).toContainText('日志结果')
})

test('typing in the composer preserves the existing chart and its bars', async ({ page }) => {
  await readyChart(page)
  const original = await page.locator('.recharts-wrapper').elementHandle()
  await page.getByPlaceholder('请描述你的任务').fill('准备下一条消息')
  expect(await original!.evaluate((el) => el.isConnected)).toBe(true)
  expect(await page.locator(bars).first().evaluate((el) => (el as SVGGraphicsElement).getBBox().height)).toBeGreaterThan(180)
})

test('streaming text after a chart preserves that chart instance', async ({ page }) => {
  await openAgent(page)
  const composer = page.getByPlaceholder('请描述你的任务')
  await composer.fill('显示用量')
  await composer.press('Enter')
  await page.waitForFunction(() => Boolean((window as StreamWindow).pushAgentEvent))
  await push(page, { type: 'message', message: message(1, 'user', { text: '显示用量' }) },
    { type: 'text_delta', delta: chart })
  await expect(page.locator(bars)).toHaveCount(2)
  const original = await page.locator('.recharts-wrapper').elementHandle()
  await push(page, { type: 'text_delta', delta: '\n\n这是按模型分组的用量统计。' })
  await expect(page.getByText('这是按模型分组的用量统计。', { exact: true })).toBeVisible()
  expect(await original!.evaluate((el) => el.isConnected)).toBe(true)
})

test('resizing changes chart width without replaying its entrance animation', async ({ page }) => {
  await readyChart(page)
  const original = await page.locator('.recharts-wrapper').elementHandle()
  await page.getByRole('button', { name: '任务方案', exact: true }).click()
  expect(await original!.evaluate((el) => el.isConnected)).toBe(true)
  const originalWidth = (await page.locator('.recharts-wrapper').boundingBox())!.width
  const samples = page.evaluate(async (selector) => {
    const heights: number[] = []
    const start = performance.now()
    while (performance.now() - start < 1800) {
      await new Promise(requestAnimationFrame)
      heights.push((document.querySelector(selector) as SVGGraphicsElement | null)?.getBBox().height ?? 0)
    }
    return heights
  }, bars)
  const handle = await page.getByRole('separator', { name: '拖拽调整侧栏宽度' }).boundingBox()
  await page.mouse.move(handle!.x + 3, handle!.y + 100)
  await page.mouse.down()
  await page.mouse.move(handle!.x - 100, handle!.y + 100, { steps: 12 })
  await page.mouse.up()
  expect(await original!.evaluate((el) => el.isConnected)).toBe(true)
  await page.getByRole('button', { name: '收起任务资料', exact: true }).click()
  await page.setViewportSize({ width: 850, height: 900 })
  const heights = await samples
  expect((await page.locator('.recharts-wrapper').boundingBox())!.width).toBeLessThan(originalWidth)
  expect(Math.min(...heights)).toBeGreaterThan(180)
})

test('agent list and chat enter directly without a page fade or slide', async ({ page }) => {
  await openAgent(page)
  const animationsOnParents = (element: Element) => {
    const animations: string[] = []
    for (let parent: Element | null = element; parent; parent = parent.parentElement) {
      const name = getComputedStyle(parent).animationName
      if (name !== 'none') animations.push(name)
    }
    return animations
  }
  expect(await page.getByPlaceholder('请描述你的任务').evaluate(animationsOnParents)).toEqual([])
  await page.goto('/#/logs')
  await page.getByRole('link', { name: 'AI 助手', exact: true }).click()
  expect(await page.getByRole('heading', { name: 'AI 助手', exact: true }).evaluate(animationsOnParents)).toEqual([])
})
