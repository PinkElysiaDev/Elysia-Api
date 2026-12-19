import { expect, test, type Page } from '@playwright/test'
import type { ModelSource } from '../src/lib/types'

async function mockDiscovery(page: Page, apiKeys: ModelSource['apiKeys'], manual = false, models: string[] = []) {
  let source: ModelSource = {
    id: 'discovery', name: 'Discovery source', baseUrl: 'https://upstream.example/v1',
    platform: 'custom:openai-chat-completions', enabled: true, autoFetchModels: !manual,
    manualModels: manual ? [{ id: 'alpha', name: 'alpha' }] : [],
    apiKeys, keyStrategy: 'round-robin',
  }
  await page.addInitScript(() => localStorage.setItem('elysia-webui.panel-token', 'test-token'))
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    let data: unknown = { items: [], total: 0 }
    if (path.endsWith('/protocols/enabled')) {
      data = { items: [{ id: 'openai-chat-completions', name: 'OpenAI', canGenerate: true, hasModelDiscovery: true }] }
    } else if (path.endsWith('/model-sources/discovery') && route.request().method() === 'PUT') {
      source = route.request().postDataJSON()
      data = source
    } else if (path.endsWith('/model-sources/discovery/fetch')) {
      source.refreshState = {
        refreshing: false, lastError: '1/2 keys failed to fetch models', lastFinishedAt: '2026-10-08T08:00:00.123Z',
        lastKeys: [{ index: 0, count: 2 }, { index: 1, note: 'backup', count: 0, error: 'HTTP 503' }],
      }
      data = { started: true }
    } else if (path.endsWith('/model-sources')) {
      data = { items: [source] }
    } else if (path.endsWith('/models')) {
      data = { items: models.map((id) => ({ id, name: id, sourceId: source.id, platform: source.platform, type: 'llm', enabled: true, available: true, maxTokens: 0 })) }
    }
    await route.fulfill({ json: { ok: true, data } })
  })
  await page.goto('/#/sources')
  await expect(page.getByText('Discovery source', { exact: true })).toBeVisible()
  return { saved: () => source }
}

for (const count of [1, 2]) {
  test(`automatic source with ${count} keys saves discovery metadata`, async ({ page }) => {
    const keys = Array.from({ length: count }, (_, index) => ({
      value: `key-${index}`, fetchedModels: ['alpha', 'beta'], allowedModels: ['alpha'],
    }))
    const state = await mockDiscovery(page, keys)
    await page.getByTitle('编辑', { exact: true }).click()
    const dialog = page.getByRole('dialog', { name: '编辑模型源' })
    await expect(dialog.getByText('API Keys', { exact: true })).toBeVisible()
    await dialog.getByRole('button', { name: '保存', exact: true }).click()
    await expect(dialog).not.toBeVisible()
    expect(state.saved().autoFetchModels).toBe(true)
    expect(state.saved().apiKeys).toEqual(keys.map((key) => ({ ...key, allowedModels: null })))
  })
}

test('manual source retains model key assignment', async ({ page }) => {
  const state = await mockDiscovery(page, [
    { value: 'a', allowedModels: ['alpha'] },
    { value: 'b', allowedModels: [] },
  ], true)
  await page.getByTitle('编辑', { exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '编辑模型源' })
  await expect(dialog.getByText('可用 Key', { exact: true })).toBeVisible()
  const first = dialog.getByRole('button', { name: 'Key 1', exact: true })
  const second = dialog.getByRole('button', { name: 'Key 2', exact: true })
  await expect(first).toHaveAttribute('aria-pressed', 'true')
  await expect(second).toHaveAttribute('aria-pressed', 'false')
  await second.click()
  await first.click()
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(dialog).not.toBeVisible()
  expect(state.saved().apiKeys?.map((key) => key.allowedModels)).toEqual([[], ['alpha']])
})

for (const count of [1, 2]) {
  test(`manual source preserves explicit empty permissions with ${count} keys`, async ({ page }) => {
    const keys = Array.from({ length: count }, (_, index) => ({ value: `key-${index}`, allowedModels: [] }))
    const state = await mockDiscovery(page, keys, true)
    await page.getByTitle('编辑', { exact: true }).click()
    const dialog = page.getByRole('dialog', { name: '编辑模型源' })
    for (let index = 0; index < count; index++) {
      await expect(dialog.getByRole('button', { name: `Key ${index + 1}`, exact: true })).toHaveAttribute('aria-pressed', 'false')
    }
    await dialog.getByRole('button', { name: '保存', exact: true }).click()
    await expect(dialog).not.toBeVisible()
    expect(state.saved().apiKeys).toEqual(keys)
    await page.getByTitle('编辑', { exact: true }).click()
    await expect(dialog.getByRole('button', { name: 'Key 1', exact: true })).toHaveAttribute('aria-pressed', 'false')
  })
}

test('unrestricted and explicitly restricted keys initialize independently', async ({ page }) => {
  await mockDiscovery(page, [
    { value: 'unrestricted', allowedModels: null },
    { value: 'denied', allowedModels: [] },
    { value: 'allowed', allowedModels: ['alpha'] },
  ], true)
  await page.getByTitle('编辑', { exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '编辑模型源' })
  for (const [index, selected] of [true, false, true].entries()) {
    await expect(dialog.getByRole('button', { name: `Key ${index + 1}`, exact: true })).toHaveAttribute('aria-pressed', String(selected))
  }
})

test('key reordering and blank row removal keep permissions with their credentials', async ({ page }) => {
  const state = await mockDiscovery(page, [
    { value: 'selected', allowedModels: ['alpha'] },
    { value: '', allowedModels: [] },
    { value: 'denied', allowedModels: [] },
  ], true)
  await page.getByTitle('编辑', { exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '编辑模型源' })
  await dialog.getByTitle('下移', { exact: true }).first().click()
  await expect(dialog.getByRole('button', { name: 'Key 2', exact: true })).toHaveAttribute('aria-pressed', 'true')
  await dialog.getByTitle('删除', { exact: true }).first().click()
  await dialog.getByTitle('下移', { exact: true }).first().click()
  await expect(dialog.getByRole('button', { name: 'Key 1', exact: true })).toHaveAttribute('aria-pressed', 'false')
  await expect(dialog.getByRole('button', { name: 'Key 2', exact: true })).toHaveAttribute('aria-pressed', 'true')
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(dialog).not.toBeVisible()
  expect(state.saved().apiKeys).toEqual([
    { value: 'denied', allowedModels: [] },
    { value: 'selected', allowedModels: ['alpha'] },
  ])
})

test('removing the selected key does not authorize the remaining key', async ({ page }) => {
  const state = await mockDiscovery(page, [
    { value: 'selected', allowedModels: ['alpha'] },
    { value: 'denied', allowedModels: [] },
  ], true)
  await page.getByTitle('编辑', { exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '编辑模型源' })
  await dialog.getByTitle('删除', { exact: true }).first().click()
  await expect(dialog.getByRole('button', { name: 'Key 1', exact: true })).toHaveAttribute('aria-pressed', 'false')
  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(dialog).not.toBeVisible()
  expect(state.saved().apiKeys).toEqual([{ value: 'denied', allowedModels: [] }])
})

test('failed refresh reports the failing key and retained data', async ({ page }) => {
  await mockDiscovery(page, [{ value: 'a' }, { value: 'b', note: 'backup' }])
  await page.getByTitle('拉取模型', { exact: true }).click()
  await expect(page.getByText('拉取失败，保留原数据', { exact: true })).toBeVisible()
  await expect(page.getByText("Discovery source：1/2 keys failed to fetch models；Key 2（backup）：HTTP 503", { exact: true })).toBeVisible()
  await expect(page.getByText('拉取完成', { exact: true })).not.toBeVisible()
})

test('source selection uses the same visible models as both key-group filters', async ({ page }) => {
  await mockDiscovery(page, [
    { value: 'one', fetchedModels: ['alpha', 'shared'] },
    { value: 'two', fetchedModels: ['beta', 'shared'] },
  ], false, ['alpha', 'beta', 'shared'])
  await page.getByRole('button', { name: '展开', exact: true }).click()
  const groupSearch = page.getByPlaceholder('组内搜索…')
  await groupSearch.first().fill('alpha')
  await page.getByPlaceholder('跨组搜索全部模型…').fill('shared')
  await expect(page.getByRole('button', { name: 'shared', exact: true })).toHaveCount(1)
  await expect(page.getByText('没有匹配的模型', { exact: true })).toBeVisible()
  await page.getByRole('button', { name: '全选', exact: true }).click()
  await expect(page.getByText('已选 1', { exact: true })).toBeVisible()
  await page.getByPlaceholder('跨组搜索全部模型…').fill('')
  await groupSearch.first().fill('')
  await expect(page.getByRole('button', { name: 'shared', exact: true })).toHaveCount(2)
  await page.getByRole('button', { name: '全选', exact: true }).click()
  await expect(page.getByText('已选 3', { exact: true })).toBeVisible()
})

test('multi-protocol source adds protocol rows with independent URL overrides, per-protocol keys, and multi-fetch URLs', async ({ page }) => {
  let savedSource: ModelSource | null = null
  let source: ModelSource = {
    id: 'multi',
    name: 'Multi source',
    baseUrl: 'https://api.deepseek.com',
    platform: 'custom:openai-chat-completions',
    protocols: [{ platform: 'custom:openai-chat-completions' }],
    protocolStrategy: 'native-first',
    enabled: true,
    autoFetchModels: true,
    apiKeys: [{ value: 'sk-openai' }],
    keyStrategy: 'priority',
  }
  await page.addInitScript(() => localStorage.setItem('elysia-webui.panel-token', 'test-token'))
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    let data: unknown = { items: [], total: 0 }
    if (path.endsWith('/protocols/enabled')) {
      data = {
        items: [
          { id: 'openai-chat-completions', name: 'OpenAI Chat', canGenerate: true, hasModelDiscovery: true },
          { id: 'openai-responses', name: 'OpenAI Responses', canGenerate: true, hasModelDiscovery: true },
          { id: 'anthropic-messages', name: 'Anthropic Messages', canGenerate: true, hasModelDiscovery: true },
        ],
      }
    } else if (path.endsWith('/protocols/bindings')) {
      data = []
    } else if (path.endsWith('/model-sources/multi') && route.request().method() === 'PUT') {
      savedSource = route.request().postDataJSON()
      source = savedSource!
      data = source
    } else if (path.endsWith('/model-sources')) {
      data = { items: [source] }
    }
    await route.fulfill({ json: { ok: true, data } })
  })

  await page.goto('/#/sources')
  await page.getByTitle('编辑', { exact: true }).click()
  const dialog = page.getByRole('dialog', { name: '编辑模型源' })

  // 点击「添加协议」新增第 2 条协议，并在条目内下拉切换到 Anthropic Messages。
  await dialog.getByRole('button', { name: '添加协议', exact: true }).click()
  await expect(dialog.getByText('同协议优先', { exact: true })).toBeVisible()
  await dialog.getByRole('combobox', { name: '协议 2', exact: true }).click()
  await page.getByRole('option', { name: 'Anthropic Messages', exact: true }).click()

  // 仅对第 2 条协议独立开启「覆写地址」，第 1 条协议仍共用主 Base URL。
  await expect(dialog.getByLabel('协议 1 覆写地址')).toHaveCount(0)
  await dialog.getByRole('switch', { name: '覆写协议 2 地址', exact: true }).click()
  await dialog.getByLabel('协议 2 覆写地址').fill('https://api.deepseek.com/anthropic')

  // 在第 2 条协议条目内配置多个专属 API Key（无独立全局 API Keys 区）。
  await dialog.getByRole('button', { name: '添加 Key', exact: true }).nth(1).click()
  await dialog.getByRole('button', { name: '添加 Key', exact: true }).nth(1).click()
  const secretInputs = dialog.locator('input[placeholder^="sk-key-"]')
  await expect(secretInputs).toHaveCount(3)
  await secretInputs.nth(1).fill('sk-claude-1')
  await secretInputs.nth(2).fill('sk-claude-2')
  // 多 Key 时自动出现 Key 调度策略。
  await expect(dialog.getByText('Key 调度策略', { exact: true })).toBeVisible()

  await dialog.getByText('自定义模型拉取地址', { exact: true }).click()
  const fetchInputs = dialog.getByPlaceholder('https://api.example.com 或完整路径以 / 结尾')
  await fetchInputs.first().fill('https://api.deepseek.com/custom/models/')
  await expect(dialog.getByText('直接请求（尾 / 不拼接路径）：https://api.deepseek.com/custom/models')).toBeVisible()

  await dialog.getByRole('button', { name: '添加地址', exact: true }).click()
  await fetchInputs.nth(1).fill('https://api.deepseek.com/anthropic')

  await dialog.getByRole('button', { name: '保存', exact: true }).click()
  await expect(dialog).not.toBeVisible()

  expect(savedSource).not.toBeNull()
  expect(savedSource!.protocols).toEqual([
    { platform: 'custom:openai-chat-completions' },
    { platform: 'custom:anthropic-messages', baseUrl: 'https://api.deepseek.com/anthropic' },
  ])
  expect(savedSource!.apiKeys).toEqual([
    { value: 'sk-openai', allowedModels: null, protocols: ['custom:openai-chat-completions'] },
    { value: 'sk-claude-1', allowedModels: null, protocols: ['custom:anthropic-messages'] },
    { value: 'sk-claude-2', allowedModels: null, protocols: ['custom:anthropic-messages'] },
  ])
  expect(savedSource!.fetchEndpoints?.map((e) => e.url)).toEqual([
    'https://api.deepseek.com/custom/models/',
    'https://api.deepseek.com/anthropic',
  ])

  // 重新打开弹窗，验证协议条目、覆写开关状态与各自 Key 正确回显。
  await page.getByTitle('编辑', { exact: true }).click()
  await expect(dialog.getByLabel('协议 1 覆写地址')).toHaveCount(0)
  await expect(dialog.getByLabel('协议 2 覆写地址')).toHaveValue('https://api.deepseek.com/anthropic')
  await expect(dialog.locator('input[placeholder^="sk-key-"]')).toHaveCount(3)
})

test('partial-success refresh surfaces warning toast and expanded warning details', async ({ page }) => {
  const source: ModelSource = {
    id: 'partial',
    name: 'Partial source',
    baseUrl: 'https://api.example.com',
    platform: 'custom:openai-chat-completions',
    enabled: true,
    autoFetchModels: true,
    apiKeys: [{ value: 'sk-1' }],
  }
  await page.addInitScript(() => localStorage.setItem('elysia-webui.panel-token', 'test-token'))
  await page.route('**/api/admin/**', async (route) => {
    const path = new URL(route.request().url()).pathname
    let data: unknown = { items: [], total: 0 }
    if (path.endsWith('/model-sources/partial/fetch')) {
      source.refreshState = {
        refreshing: false,
        lastCount: 2,
        lastWarnings: ['拉取地址 https://broken.example 部分或全部失败：HTTP 502'],
        lastFinishedAt: '2026-10-08T09:00:00.123Z',
      }
      data = { started: true }
    } else if (path.endsWith('/model-sources')) {
      data = { items: [source] }
    } else if (path.endsWith('/models')) {
      data = {
        items: [
          { id: 'm1', name: 'm1', sourceId: 'partial', platform: source.platform, type: 'llm', enabled: true, available: true, maxTokens: 0 },
        ],
      }
    }
    await route.fulfill({ json: { ok: true, data } })
  })

  await page.goto('/#/sources')
  await page.getByTitle('拉取模型', { exact: true }).click()
  await expect(page.getByText('拉取部分完成（含告警）', { exact: true })).toBeVisible()
  await expect(page.getByText('最近一次拉取部分成功（已合并可用项）', { exact: true })).toBeVisible()
})
