// SourceFormDialog 的纯逻辑层：表单类型、协议/策略选项、URL 预览与 payload 组装。
import { customPlatformValue, customProtocolID, isCustomPlatform } from '@/lib/protocol'
import type {
  ManualModel,
  ModelSource,
  Platform,
  SourceAPIKey,
  SourceFetchEndpoint,
  SourceKeyStrategy,
  SourceProtocol,
  SourceProtocolStrategy,
} from '@/lib/types'

// 表单态的源：数组与策略字段在空态与回填时即归一化为确定值，读取侧无需逐处兜底。
export type SourceForm = Omit<
  ModelSource,
  'apiKeys' | 'manualModels' | 'keyStrategy' | 'protocols' | 'protocolStrategy' | 'fetchEndpoints'
> & {
  protocols: SourceProtocol[]
  protocolStrategy: SourceProtocolStrategy
  fetchEndpoints: SourceFetchEndpoint[]
  apiKeys: SourceAPIKey[]
  manualModels: ManualModel[]
  keyStrategy: SourceKeyStrategy
}

export type ManualKeySelection = Record<number, number[]>

// 把历史 platform 值归一化到当前协议标识，使旧源正确回显。
export function normalizePlatform(raw: string | undefined): Platform {
  if (raw === '') return '' as Platform
  const normalized = (raw ?? '').trim().toLowerCase()
  if (normalized.startsWith('custom:')) return `custom:${(raw ?? '').trim().slice('custom:'.length).trim()}` as Platform
  switch (normalized) {
    case 'responses':
    case 'openai_responses':
      return 'responses'
    case 'anthropic':
    case 'claude':
      return 'anthropic'
    case 'gemini':
    case 'google':
      return 'gemini'
    default:
      return 'chat_completions'
  }
}

export const KEY_STRATEGIES: { value: SourceKeyStrategy; label: string; hint: string }[] = [
  { value: 'round-robin', label: '轮询 Round-robin', hint: '每次请求按顺序轮换 Key' },
  { value: 'random', label: '随机 Random', hint: '每次请求随机选取 Key' },
  { value: 'priority', label: '优先级 Priority', hint: '按列表顺序优先，失败先轮换 Key 再换模型' },
]

export const PROTOCOL_STRATEGIES: { value: SourceProtocolStrategy; label: string; hint: string }[] = [
  { value: 'native-first', label: '同协议优先', hint: '优先匹配客户端入站协议零转换透传，失败或无原生时按序回退' },
  { value: 'priority', label: '按列表顺序', hint: '严格按下方协议顺序调度与回退' },
]

/** 新建源时按协议联动的默认名称与主 Base URL（各预置协议 spec 路径均已包含 /v1 或 /v1beta）。 */
export const PROTOCOL_DEFAULTS: Record<string, { name: string; baseUrl: string }> = {
  'custom:openai-chat-completions': { name: 'OpenAI', baseUrl: 'https://api.openai.com' },
  'custom:openai-responses': { name: 'OpenAI', baseUrl: 'https://api.openai.com' },
  'custom:anthropic-messages': { name: 'Anthropic', baseUrl: 'https://api.anthropic.com' },
  'custom:google-generate-content': { name: 'Google', baseUrl: 'https://generativelanguage.googleapis.com' },
  'custom:chat-completions-api': { name: 'OpenAI', baseUrl: 'https://api.openai.com' },
  'custom:responses-api': { name: 'OpenAI', baseUrl: 'https://api.openai.com' },
  'custom:anthropic-api': { name: 'Anthropic', baseUrl: 'https://api.anthropic.com' },
  'custom:gemini-api': { name: 'Google', baseUrl: 'https://generativelanguage.googleapis.com' },
  responses: { name: 'OpenAI', baseUrl: 'https://api.openai.com' },
  chat_completions: { name: 'OpenAI', baseUrl: 'https://api.openai.com' },
  anthropic: { name: 'Anthropic', baseUrl: 'https://api.anthropic.com' },
  gemini: { name: 'Google', baseUrl: 'https://generativelanguage.googleapis.com' },
}

const DEFAULT_MODELS_PATHS: Record<string, string> = {
  'openai-chat-completions': '/v1/models',
  'openai-responses': '/v1/models',
  'anthropic-messages': '/v1/models',
  'google-generate-content': '/v1beta/models',
}

/** 预览某条拉取地址实际发出的请求 URL；末尾 "/" 表示完整路径不拼接协议后缀。 */
export function formatFetchUrlPreview(
  rawUrl: string,
  platform: string,
): { url: string; isVerbatim: boolean } | null {
  const trimmed = rawUrl.trim()
  if (!trimmed) return null
  if (trimmed.endsWith('/')) {
    try {
      const parsed = new URL(trimmed)
      if (parsed.pathname && parsed.pathname !== '/') {
        parsed.pathname = parsed.pathname.replace(/\/+$/, '')
      }
      return { url: parsed.toString(), isVerbatim: true }
    } catch {
      return { url: trimmed.replace(/\/+$/, '') || trimmed, isVerbatim: true }
    }
  }
  const id = isCustomPlatform(platform) ? customProtocolID(platform) : platform
  const suffix = DEFAULT_MODELS_PATHS[id] ?? '/<协议 models 路径>'
  return { url: `${trimmed}${suffix}`, isVerbatim: false }
}

/** 字段是否仍处于「未被用户改动」状态：为空，或值就是任一协议的联动默认值。 */
export function isProtocolDefaultField(value: string, field: 'name' | 'baseUrl'): boolean {
  if (!value.trim()) return true
  return Object.values(PROTOCOL_DEFAULTS).some((d) => d[field] === value)
}

export function emptySource(): SourceForm {
  return {
    id: '',
    name: '',
    baseUrl: '',
    apiKey: '',
    platform: 'chat_completions',
    protocols: [{ platform: 'chat_completions' }],
    protocolStrategy: 'native-first',
    enabled: true,
    autoFetchModels: true,
    manualModels: [],
    fetchEndpoints: [],
    apiKeys: [],
    keyStrategy: 'round-robin',
    cacheSynthesis: false,
  }
}

function normalizeSourceProtocolsForForm(source: ModelSource): SourceProtocol[] {
  if (source.protocols && source.protocols.length > 0) {
    const seen = new Set<string>()
    const list: SourceProtocol[] = []
    for (const entry of source.protocols) {
      const platform = normalizePlatform(entry.platform)
      if (!platform || seen.has(platform)) continue
      seen.add(platform)
      list.push({ platform, baseUrl: entry.baseUrl ?? '' })
    }
    return list
  }
  const single = normalizePlatform(source.platform)
  return single ? [{ platform: single, baseUrl: '' }] : []
}

function normalizeFetchEndpointsForForm(source: ModelSource, primaryPlatform: Platform): SourceFetchEndpoint[] {
  if (source.fetchEndpoints && source.fetchEndpoints.length > 0) {
    return source.fetchEndpoints.map((ep, index) => ({
      id: ep.id || `fetch-${index + 1}`,
      platform: normalizePlatform(ep.platform) || primaryPlatform,
      url: ep.url ?? '',
      enabled: ep.enabled ?? true,
      note: ep.note ?? '',
    }))
  }
  if (source.fetchBaseUrl?.trim()) {
    return [
      {
        id: 'fetch-1',
        platform: primaryPlatform,
        url: source.fetchBaseUrl.trim(),
        enabled: true,
        note: '',
      },
    ]
  }
  return []
}

/** 初始化一次编辑快照，区分未限制权限与显式空权限。 */
export function initializeSourceForm(source: ModelSource | null) {
  let form: SourceForm
  if (source) {
    const protocols = normalizeSourceProtocolsForForm(source)
    const primaryPlatform = protocols[0]?.platform ?? ('' as Platform)
    const fetchEndpoints = normalizeFetchEndpointsForForm(source, primaryPlatform)
    form = {
      ...source,
      platform: primaryPlatform,
      protocols,
      protocolStrategy: source.protocolStrategy === 'priority' ? 'priority' : 'native-first',
      fetchEndpoints,
      apiKey: '',
      apiKeys: source.apiKeys?.length
        ? source.apiKeys.map((key) => ({
            ...key,
            ...(key.protocols?.length ? { protocols: [...key.protocols] } : {}),
          }))
        : source.apiKey
          ? [{ value: source.apiKey }]
          : [],
      manualModels: source.manualModels ?? [],
      keyStrategy: normalizeKeyStrategy(source.keyStrategy),
    }
  } else {
    form = emptySource()
  }
  const manualKeySelection: ManualKeySelection = {}
  form.manualModels.forEach((model, index) => {
    manualKeySelection[index] = form.apiKeys.flatMap((key, keyIndex) =>
      key.value.trim() && (key.allowedModels == null || key.allowedModels.includes(model.id)) ? [keyIndex] : [],
    )
  })
  const fetchUrlEnabled = form.fetchEndpoints.length > 0
  const hasProtocolBaseUrlOverride = form.protocols.some((entry) => !!entry.baseUrl?.trim())
  return { form, manualKeySelection, fetchUrlEnabled, hasProtocolBaseUrlOverride }
}

/** Key 删行或重排时同步其模型选择，undefined 表示移除该引用。 */
export function remapKeySelection(
  selection: ManualKeySelection,
  remap: (index: number) => number | undefined,
): ManualKeySelection {
  const result: ManualKeySelection = {}
  for (const [model, indexes] of Object.entries(selection)) {
    result[Number(model)] = indexes.flatMap((index) => {
      const mapped = remap(index)
      return mapped === undefined ? [] : [mapped]
    })
  }
  return result
}

// 存量兼容：'single'/空策略归一化为「轮询」（单 Key 下三种策略行为完全等价）。
export function normalizeKeyStrategy(raw: string | undefined): SourceKeyStrategy {
  return raw === 'random' || raw === 'priority' ? raw : 'round-robin'
}

/** 自动源清除手动分配；手动源将模型与 Key 的选择编译为 allowedModels；并裁剪失效协议。 */
export function compileApiKeysPayload(
  form: SourceForm,
  manualKeySelection: ManualKeySelection,
  autoFetch: boolean,
  enabledPlatforms: Set<string>,
): SourceAPIKey[] {
  return form.apiKeys.flatMap((key, keyIndex) => {
    if (!key.value.trim()) return []
    const allowedProtocols = (key.protocols ?? []).filter((p) => enabledPlatforms.has(p))
    const nextKey: SourceAPIKey = {
      ...key,
      allowedModels: autoFetch
        ? null
        : form.manualModels
            .filter((model, index) => model.id.trim() && (manualKeySelection[index] ?? []).includes(keyIndex))
            .map((model) => model.id.trim()),
    }
    if (allowedProtocols.length > 0) {
      nextKey.protocols = allowedProtocols
    } else {
      delete nextKey.protocols
    }
    return [nextKey]
  })
}

/** 组装提交后端的源 payload：多协议规范化、自定义拉取地址列表、手动模型裁剪与兼容字段同步。 */
export function buildSourcePayload(
  form: SourceForm,
  resolved: { autoFetch: boolean; fetchUrlEnabled: boolean; apiKeys: SourceAPIKey[] },
): ModelSource {
  const protocols: SourceProtocol[] = form.protocols
    .filter((entry) => !!entry.platform)
    .map((entry) => {
      const platform = isCustomPlatform(entry.platform)
        ? (customPlatformValue(customProtocolID(entry.platform)) as Platform)
        : entry.platform
      const override = entry.baseUrl?.trim()
      return override ? { platform, baseUrl: override } : { platform }
    })

  const fetchEndpoints: SourceFetchEndpoint[] =
    resolved.autoFetch && resolved.fetchUrlEnabled
      ? form.fetchEndpoints
          .filter((ep) => ep.url.trim())
          .map((ep, index) => {
            const note = ep.note?.trim()
            return {
              id: ep.id.trim() || `fetch-${index + 1}`,
              platform: ep.platform,
              url: ep.url.trim(),
              enabled: ep.enabled,
              ...(note ? { note } : {}),
            }
          })
      : []

  const primaryPlatform = (protocols[0]?.platform ?? '') as Platform
  const firstEnabledFetch = fetchEndpoints.find((ep) => ep.enabled)?.url ?? ''

  return {
    ...form,
    baseUrl: form.baseUrl.trim(),
    platform: primaryPlatform,
    protocols,
    protocolStrategy: form.protocolStrategy,
    autoFetchModels: resolved.autoFetch,
    manualModels: resolved.autoFetch ? [] : form.manualModels.filter((m) => m.id || m.name),
    fetchEndpoints,
    fetchBaseUrl: firstEnabledFetch,
    apiKeys: resolved.apiKeys,
  }
}
