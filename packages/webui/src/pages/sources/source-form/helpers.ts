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

let formRowSequence = 1

/** 生成仅用于表单列表渲染与手动模型权限关联的稳定行 ID（不提交后端）。 */
export function createFormRowId(prefix: 'proto' | 'key'): string {
  const id = `${prefix}-${formRowSequence}`
  formRowSequence += 1
  return id
}

/** 协议条目内的单条 API Key 表单行。 */
export interface SourceProtocolKeyRow {
  rowId: string
  data: SourceAPIKey
}

/** 单条已启用协议的表单行：协议选择、独立地址覆写开关与归属该协议的 API Keys。 */
export interface SourceProtocolFormRow {
  rowId: string
  platform: Platform
  overrideBaseUrl: boolean
  baseUrl: string
  apiKeys: SourceProtocolKeyRow[]
}

/** 表单态的源：协议与归属 Key 按条目组织，空态与回填时均归一化为确定结构。 */
export type SourceForm = Omit<
  ModelSource,
  'apiKeys' | 'manualModels' | 'keyStrategy' | 'protocols' | 'protocolStrategy' | 'fetchEndpoints'
> & {
  protocols: SourceProtocolFormRow[]
  /** 仅在未绑定任何协议的存量源打开时暂存原有 Key，避免无意丢失。 */
  unboundApiKeys: SourceProtocolKeyRow[]
  protocolStrategy: SourceProtocolStrategy
  fetchEndpoints: SourceFetchEndpoint[]
  manualModels: ManualModel[]
  keyStrategy: SourceKeyStrategy
}

/** 手动模型下标 → 选中的 Key 行 rowId 列表（重排/删行无需重算索引）。 */
export type ManualKeySelection = Record<number, string[]>

/** 跨协议展平后的 Key 视图，供手动模型权限绑定与提交序列化复用。 */
export interface FlattenedFormKey {
  rowId: string
  platform: Platform
  protocolIndex: number
  keyIndex: number
  data: SourceAPIKey
}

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
  { value: 'round-robin', label: '轮询 Round-robin', hint: '每次请求按顺序轮换同协议下的 Key' },
  { value: 'random', label: '随机 Random', hint: '每次请求随机选取同协议下的 Key' },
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

export function createProtocolFormRow(
  platform: Platform,
  baseUrl = '',
  apiKeys: SourceProtocolKeyRow[] = [],
): SourceProtocolFormRow {
  const trimmedBaseUrl = baseUrl.trim()
  return {
    rowId: createFormRowId('proto'),
    platform,
    overrideBaseUrl: !!trimmedBaseUrl,
    baseUrl,
    apiKeys,
  }
}

export function createKeyFormRow(data: SourceAPIKey = { value: '' }): SourceProtocolKeyRow {
  return { rowId: createFormRowId('key'), data: { ...data } }
}

export function emptySource(): SourceForm {
  return {
    id: '',
    name: '',
    baseUrl: '',
    apiKey: '',
    platform: 'chat_completions',
    protocols: [createProtocolFormRow('chat_completions')],
    unboundApiKeys: [],
    protocolStrategy: 'native-first',
    enabled: true,
    autoFetchModels: true,
    manualModels: [],
    fetchEndpoints: [],
    keyStrategy: 'round-robin',
    cacheSynthesis: false,
  }
}

function normalizeRawProtocols(source: ModelSource): SourceProtocol[] {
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

function cloneKeyWithoutProtocols(key: SourceAPIKey): SourceAPIKey {
  const copy: SourceAPIKey = { ...key }
  delete copy.protocols
  return copy
}

function distributeKeysIntoProtocols(
  rawProtocols: SourceProtocol[],
  rawKeys: SourceAPIKey[],
): { protocols: SourceProtocolFormRow[]; unboundApiKeys: SourceProtocolKeyRow[] } {
  if (rawProtocols.length === 0) {
    return {
      protocols: [],
      unboundApiKeys: rawKeys.map((key) => createKeyFormRow(cloneKeyWithoutProtocols(key))),
    }
  }
  if (rawProtocols.length === 1) {
    const only = rawProtocols[0]
    return {
      protocols: [
        createProtocolFormRow(
          only.platform,
          only.baseUrl ?? '',
          rawKeys.map((key) => createKeyFormRow(cloneKeyWithoutProtocols(key))),
        ),
      ],
      unboundApiKeys: [],
    }
  }
  const protocols = rawProtocols.map((entry) => {
    const matchingKeys = rawKeys
      .filter((key) => !key.protocols?.length || key.protocols.includes(entry.platform))
      .map((key) => createKeyFormRow(cloneKeyWithoutProtocols(key)))
    return createProtocolFormRow(entry.platform, entry.baseUrl ?? '', matchingKeys)
  })
  return { protocols, unboundApiKeys: [] }
}

/** 展平表单内全部 Key 行（多协议时按协议顺序依次展平）。 */
export function flattenFormKeys(form: SourceForm): FlattenedFormKey[] {
  if (form.protocols.length === 0) {
    return form.unboundApiKeys.map((row, keyIndex) => ({
      rowId: row.rowId,
      platform: '' as Platform,
      protocolIndex: -1,
      keyIndex,
      data: row.data,
    }))
  }
  const result: FlattenedFormKey[] = []
  form.protocols.forEach((protoRow, protocolIndex) => {
    protoRow.apiKeys.forEach((keyRow, keyIndex) => {
      result.push({
        rowId: keyRow.rowId,
        platform: protoRow.platform,
        protocolIndex,
        keyIndex,
        data: keyRow.data,
      })
    })
  })
  return result
}

/** 初始化一次编辑快照，按协议拆分归属 Key 并区分未限制权限与显式空权限。 */
export function initializeSourceForm(source: ModelSource | null) {
  let form: SourceForm
  if (source) {
    const rawProtocols = normalizeRawProtocols(source)
    const rawKeys: SourceAPIKey[] = source.apiKeys?.length
      ? source.apiKeys.map((key) => ({
          ...key,
          ...(key.protocols?.length ? { protocols: [...key.protocols] } : {}),
        }))
      : source.apiKey
        ? [{ value: source.apiKey }]
        : []
    const { protocols, unboundApiKeys } = distributeKeysIntoProtocols(rawProtocols, rawKeys)
    const primaryPlatform = protocols[0]?.platform ?? ('' as Platform)
    const fetchEndpoints = normalizeFetchEndpointsForForm(source, primaryPlatform)
    form = {
      ...source,
      platform: primaryPlatform,
      protocols,
      unboundApiKeys,
      protocolStrategy: source.protocolStrategy === 'priority' ? 'priority' : 'native-first',
      fetchEndpoints,
      apiKey: '',
      manualModels: source.manualModels ?? [],
      keyStrategy: normalizeKeyStrategy(source.keyStrategy),
    }
  } else {
    form = emptySource()
  }

  const allKeys = flattenFormKeys(form)
  const manualKeySelection: ManualKeySelection = {}
  form.manualModels.forEach((model, index) => {
    manualKeySelection[index] = allKeys.flatMap((key) =>
      key.data.value.trim() && (key.data.allowedModels == null || key.data.allowedModels.includes(model.id))
        ? [key.rowId]
        : [],
    )
  })
  const fetchUrlEnabled = form.fetchEndpoints.length > 0
  return { form, manualKeySelection, fetchUrlEnabled }
}

// 存量兼容：'single'/空策略归一化为「轮询」（单 Key 下三种策略行为完全等价）。
export function normalizeKeyStrategy(raw: string | undefined): SourceKeyStrategy {
  return raw === 'random' || raw === 'priority' ? raw : 'round-robin'
}

/**
 * 展平各协议下的有效 API Keys 并编译权限字段：
 * - 单协议源省略 key.protocols，保持最简载荷；
 * - 多协议源为每条 Key 显式写入所属协议，严格隔离各协议的凭证与拉取结果。
 */
export function compileApiKeysPayload(
  form: SourceForm,
  manualKeySelection: ManualKeySelection,
  autoFetch: boolean,
): SourceAPIKey[] {
  const isMultiProtocol = form.protocols.length >= 2
  return flattenFormKeys(form).flatMap((item) => {
    if (!item.data.value.trim()) return []
    const nextKey: SourceAPIKey = {
      ...item.data,
      allowedModels: autoFetch
        ? null
        : form.manualModels
            .filter((model, index) => model.id.trim() && (manualKeySelection[index] ?? []).includes(item.rowId))
            .map((model) => model.id.trim()),
    }
    if (isMultiProtocol && item.platform) {
      nextKey.protocols = [item.platform]
    } else {
      delete nextKey.protocols
    }
    return [nextKey]
  })
}

/** 组装提交后端的源 payload：多协议规范化、按条目覆写地址、自定义拉取地址列表与手动模型裁剪。 */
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
      const override = entry.overrideBaseUrl ? entry.baseUrl.trim() : ''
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
  const payload: ModelSource & { unboundApiKeys?: unknown } = {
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
  delete payload.unboundApiKeys
  return payload
}
