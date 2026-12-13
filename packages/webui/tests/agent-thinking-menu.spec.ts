import { expect, test } from '@playwright/test'

const date = '2026-10-06T12:00:00Z'

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('elysia-webui.panel-token', 'test-only')
    localStorage.setItem('elysia-webui.theme', 'light')
  })
})

// 所选模型只支持低/高且不能关闭：菜单只列「跟随模型 / 低 / 高」，
// 会话里存的「最高」被自动改成「高」并提示。
test('thinking menu follows the model capability and reconciles an unsupported effort', async ({ page }) => {
  let settings: Record<string, unknown> = { modelSourceId: 's', modelName: 'limited-model', thinkingEnabled: true, thinkingEffort: 'max' }
  const patches: unknown[] = []
  const session = () => ({ id: 'saved', title: '已有会话', status: 'idle', mode: 'create', settings, createdAt: date, updatedAt: date })
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    const patching = route.request().method() === 'PATCH'
    let data: unknown = { items: [], seq: 1 }
    if (path.endsWith('/agent/models')) {
      data = { items: [{ sourceId: 's', modelId: 'm', modelName: 'limited-model', available: true, modelTools: true, bindingTools: true, canRepair: false, capabilitySource: 'manual', protocolId: 'p', revision: 'r', reasoning: { kind: 'level', disable: false, levels: ['low', 'high'], defaultEffort: 'high', efforts: ['low', 'high'] } }] }
    } else if (path.endsWith('/models')) data = { items: [{ id: 'm', sourceId: 's', name: 'limited-model', enabled: true, type: 'llm' }] }
    else if (path.endsWith('/model-sources')) data = { items: [{ id: 's', name: '上游', enabled: true }] }
    else if (path.endsWith('/agent/sessions')) data = { items: [session()] }
    else if (path.endsWith('/agent/sessions/saved')) {
      if (patching) {
        const body = route.request().postDataJSON() as { settings?: Record<string, unknown> }
        patches.push(body)
        settings = { ...settings, ...body.settings }
      }
      data = patching ? session() : { session: session(), messages: [] }
    }
    await route.fulfill({ json: { ok: true, data } })
  })
  await page.goto('/#/agent')
  await page.getByRole('button', { name: /^已有会话/ }).click({ position: { x: 15, y: 15 } })
  await expect.poll(() => patches).toContainEqual({ settings: { thinkingEnabled: true, thinkingEffort: 'high' } })
  // 提示在无障碍播报区还有一份带「Notification」前缀的副本，exact 只取可见的那份。
  await expect(page.getByText('已按 limited-model 的思考能力把设置从「最高」改为「高」', { exact: true })).toBeVisible()
  const trigger = page.getByTitle('思考开关与推理强度')
  await expect(trigger).toContainText('高')
  await trigger.click()
  await expect(page.getByRole('menu', { name: '思考与推理强度' }).getByRole('menuitemradio')).toHaveText(['跟随模型', '低', '高'])
})

// 保存失败时不弹「已改档」提示、不标记该组合已改过：重开会话（重新挂载）
// 还能再试一次，这次 PATCH 成功后才提示并落到菜单上。
test('failed reconcile save stays silent and retries after the save succeeds', async ({ page }) => {
  let settings: Record<string, unknown> = { modelSourceId: 's', modelName: 'limited-model', thinkingEnabled: true, thinkingEffort: 'max' }
  let failPatch = true
  let patches = 0
  const session = () => ({ id: 'saved', title: '已有会话', status: 'idle', mode: 'create', settings, createdAt: date, updatedAt: date })
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    const patching = route.request().method() === 'PATCH'
    let data: unknown = { items: [], seq: 1 }
    if (path.endsWith('/agent/models')) {
      data = { items: [{ sourceId: 's', modelId: 'm', modelName: 'limited-model', available: true, modelTools: true, bindingTools: true, canRepair: false, capabilitySource: 'manual', protocolId: 'p', revision: 'r', reasoning: { kind: 'level', disable: false, levels: ['low', 'high'], defaultEffort: 'high', efforts: ['low', 'high'] } }] }
    } else if (path.endsWith('/models')) data = { items: [{ id: 'm', sourceId: 's', name: 'limited-model', enabled: true, type: 'llm' }] }
    else if (path.endsWith('/model-sources')) data = { items: [{ id: 's', name: '上游', enabled: true }] }
    else if (path.endsWith('/agent/sessions')) data = { items: [session()] }
    else if (path.endsWith('/agent/sessions/saved')) {
      if (patching) {
        patches++
        if (failPatch) {
          await route.fulfill({ status: 500, json: { ok: false, error: { code: 'save_failed', message: 'Synthetic reconcile failure' } } })
          return
        }
        const body = route.request().postDataJSON() as { settings?: Record<string, unknown> }
        settings = { ...settings, ...body.settings }
      }
      data = patching ? session() : { session: session(), messages: [] }
    }
    await route.fulfill({ json: { ok: true, data } })
  })
  await page.goto('/#/agent')
  await page.getByRole('button', { name: /^已有会话/ }).click({ position: { x: 15, y: 15 } })
  await expect(page.getByText('Synthetic reconcile failure').first()).toBeVisible()
  await expect(page.getByText('已按 limited-model 的思考能力把设置从「最高」改为「高」', { exact: true })).toHaveCount(0)
  await expect(page.getByTitle('思考开关与推理强度')).toContainText('最高')
  failPatch = false
  // 返回总览再进入：聊天面板重新挂载，自动改档重试一次。
  await page.getByTitle('返回会话总览').click()
  await page.getByRole('button', { name: /^已有会话/ }).click({ position: { x: 15, y: 15 } })
  await expect(page.getByText('已按 limited-model 的思考能力把设置从「最高」改为「高」', { exact: true })).toBeVisible()
  await expect(page.getByTitle('思考开关与推理强度')).toContainText('高')
  expect(patches).toBeGreaterThanOrEqual(2)
})

// 显式 null 与省略 thinkingEnabled 都必须显示「跟随模型」、菜单高亮正确，
// 且在不可关闭思考的模型上不得误发 PATCH 或弹出自动改档提示。
for (const variant of [
  { name: 'explicit null', settings: { modelSourceId: 's', modelName: 'always-think', thinkingEnabled: null } },
  { name: 'omitted field', settings: { modelSourceId: 's', modelName: 'always-think' } },
]) {
  test(`unset thinkingEnabled (${variant.name}) shows follow-model without reconcile PATCH`, async ({ page }) => {
    let settings: Record<string, unknown> = { ...variant.settings }
    const patches: unknown[] = []
    const session = () => ({ id: 'unset', title: '默认会话', status: 'idle', mode: 'create', settings, createdAt: date, updatedAt: date })
    await page.route('**/api/admin/**', async (route) => {
      const path = new URL(route.request().url()).pathname
      const patching = route.request().method() === 'PATCH'
      let data: unknown = { items: [], seq: 1 }
      if (path.endsWith('/agent/models')) {
        data = { items: [{ sourceId: 's', modelId: 'm', modelName: 'always-think', available: true, modelTools: true, bindingTools: true, canRepair: false, capabilitySource: 'manual', protocolId: 'p', revision: 'r', reasoning: { kind: 'level', disable: false, levels: ['low', 'high'], defaultEffort: 'high', efforts: ['low', 'high'] } }] }
      } else if (path.endsWith('/models')) data = { items: [{ id: 'm', sourceId: 's', name: 'always-think', enabled: true, type: 'llm' }] }
      else if (path.endsWith('/model-sources')) data = { items: [{ id: 's', name: '上游', enabled: true }] }
      else if (path.endsWith('/agent/sessions')) data = { items: [session()] }
      else if (path.endsWith('/agent/sessions/unset')) {
        if (patching) {
          const body = route.request().postDataJSON() as { settings?: Record<string, unknown> }
          patches.push(body)
          settings = { ...settings, ...body.settings }
        }
        data = patching ? session() : { session: session(), messages: [] }
      }
      await route.fulfill({ json: { ok: true, data } })
    })
    await page.goto('/#/agent')
    await page.getByRole('button', { name: /^默认会话/ }).click({ position: { x: 15, y: 15 } })
    const trigger = page.getByTitle('思考开关与推理强度')
    await expect(trigger).toContainText('跟随模型')
    await expect(page.getByText(/已按 always-think 的思考能力/)).toHaveCount(0)
    await trigger.click()
    await expect(page.getByRole('menuitemradio', { name: '跟随模型' })).toHaveAttribute('aria-checked', 'true')
    expect(patches).toHaveLength(0)
  })
}
