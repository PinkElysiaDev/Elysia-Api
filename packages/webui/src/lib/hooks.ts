import { useEffect, useMemo, useRef, useState } from 'react'
import useSWR, { mutate as globalMutate, type SWRConfiguration } from 'swr'
import { api } from './api'
import { protocolAPI } from './protocol-v2'

/** Agent 用量在统计页的 key_name 标签（与后端常量一致）。 */
const AGENT_USAGE_KEY_NAME = 'AI 助手'
import type { UsageQueryParams } from './types'
import { uniqueSorted } from './utils'

/** SWR 轮询间隔统一表（毫秒）：散落各页的轮询字面量集中命名。
 *  SEQ 是日志页变更计数的高频探测；SOURCE_FAST 是源刷新进行中的快轮。 */
export const POLL = {
  LIST: 60_000,
  USAGE: 30_000,
  /** 诊断页健康轮询：无 DB 子状态卡片，比总览页的 HEALTH_FAST 更新更慢一档。 */
  HEALTH_SLOW: 15_000,
  /** 总览页健康卡:含 DB 子状态展示,比诊断页的 HEALTH_SLOW 更新更快一档。 */
  HEALTH_FAST: 10_000,
  SEQ: 2_000,
  SOURCE_FAST: 3_000,
  /** 会话列表轻轮询：运行中轮次的状态可感知。 */
  AGENT_SESSION_FAST: 3_000,
  /** 打开中会话的外部更新轮询（远程面/插件驱动的轮次不经过 webui 的 SSE，
   *  只能靠拉取感知）；会话自身在跑时用 AGENT_SESSION_FAST 加速。 */
  AGENT_SESSION_IDLE: 15_000,
} as const

/** 全站管理端查询共用的 SWR 行为：不聚焦重拉、出错不自动重试、2s 去重。
 *  hooks 之外的零散 useSWR（如 Agent 的就绪列表）也应复用，保持行为一致。 */
export const defaultConfig: SWRConfiguration = {
  revalidateOnFocus: false,
  shouldRetryOnError: false,
  dedupingInterval: 2000,
}

const MINUTE_TICK_INTERVAL_MS = 15_000
const MILLIS_PER_MINUTE = 60_000

function currentMinuteTick(): number {
  return Math.floor(Date.now() / MILLIS_PER_MINUTE)
}

/**
 * 订阅页面可见性（Page Visibility API）。
 * 标签页隐藏时返回 `false`，用于暂停后台轮询；从隐藏恢复可见时触发可选的 `onVisible` 回调。
 */
export function useIsPageVisible(onVisible?: () => void): boolean {
  const [isVisible, setIsVisible] = useState(
    () => typeof document === 'undefined' || document.visibilityState !== 'hidden',
  )
  const onVisibleRef = useRef(onVisible)
  onVisibleRef.current = onVisible

  useEffect(() => {
    if (typeof document === 'undefined') return
    const handleVisibilityChange = () => {
      const nextVisible = document.visibilityState !== 'hidden'
      setIsVisible(nextVisible)
      if (nextVisible) onVisibleRef.current?.()
    }
    document.addEventListener('visibilitychange', handleVisibilityChange)
    return () => document.removeEventListener('visibilitychange', handleVisibilityChange)
  }, [])

  return isVisible
}

/**
 * 每分钟推进一次的计数器。usage 查询窗口的 `to` 若只放在 useMemo 里，
 * SWR 刷新时会重放同一个闭包，窗口永远冻结在挂载（或上次改过滤器）那一刻。
 * 把该计数器加进 useMemo 依赖，查询 key 每分钟更新一次，窗口随时间前进；
 * 标签页隐藏时暂停推进，切回可见时立即对齐当前分钟。
 */
export function useMinuteTick(): number {
  const [tick, setTick] = useState(currentMinuteTick)
  const isVisible = useIsPageVisible(() => {
    const next = currentMinuteTick()
    setTick((prev) => (prev === next ? prev : next))
  })
  useEffect(() => {
    if (!isVisible) return
    const id = setInterval(() => {
      const next = currentMinuteTick()
      setTick((prev) => (prev === next ? prev : next))
    }, MINUTE_TICK_INTERVAL_MS)
    return () => clearInterval(id)
  }, [isVisible])
  return tick
}

/**
 * 防抖值：输入框即时回显原始值，重活（过滤、请求）读防抖后的值，
 * 连续击键只在停顿 debounceMs 后触发一次下游计算。
 */
export function useDebouncedValue<T>(value: T, debounceMs = 160): T {
  const [debounced, setDebounced] = useState(value)
  useEffect(() => {
    const id = setTimeout(() => setDebounced(value), debounceMs)
    return () => clearTimeout(id)
  }, [value, debounceMs])
  return debounced
}

/** 网关健康状态（内存/DB），refreshInterval 毫秒轮询。 */
export function useHealth(refreshInterval = 0) {
  return useSWR('health', () => api.health(), { ...defaultConfig, refreshInterval })
}

export function useRuntimeConfig() {
  return useSWR('runtime-config', () => api.runtimeConfig(), defaultConfig)
}

/** 模型源列表（可选轮询间隔毫秒）。 */
export function useSources(refreshInterval = 0) {
  return useSWR('model-sources', () => api.listSources(), { ...defaultConfig, refreshInterval })
}

export function useEnabledProtocols(enabled = true) {
  return useSWR(enabled ? 'enabled-protocols' : null, protocolAPI.enabled, defaultConfig)
}

/** 能力目录（models.dev）状态：未加载或加载失败时模型能力不会被自动回填，
 * 供 sources 页提示用户自诊断（目录不可达 → 配置 modelCatalog.url/proxy）。 */
export function useModelCatalogStatus() {
  return useSWR(
    'model-catalog-status',
    () => api.modelCatalogStatus(),
    { ...defaultConfig, refreshInterval: POLL.LIST },
  )
}

/** 全量模型列表（可选轮询间隔毫秒）。 */
export function useModels(refreshInterval = 0) {
  return useSWR('models', () => api.listModels(), { ...defaultConfig, refreshInterval })
}

/** 模型组列表。 */
export function useGroups() {
  return useSWR('model-groups', () => api.listGroups(), defaultConfig)
}

/** API token 列表（列表值已脱敏）。 */
export function useTokens() {
  return useSWR('api-tokens', () => api.listTokens(), defaultConfig)
}

/** Usage 统计 / 调用日志共用的筛选下拉选项。 */
export function useUsageFilterOptions() {
  const { data: groups } = useGroups()
  const { data: models } = useModels()
  const { data: tokens } = useTokens()
  const groupOptions = useMemo(() => uniqueSorted((groups ?? []).map((g) => g.name)), [groups])
  const modelOptions = useMemo(() => uniqueSorted((models ?? []).map((m) => m.name)), [models])
  const keyOptions = useMemo(
    () => uniqueSorted([...(tokens ?? []).map((t) => t.name), AGENT_USAGE_KEY_NAME]),
    [tokens],
  )
  return { groupOptions, modelOptions, keyOptions }
}

const usageConfig: SWRConfiguration = {
  ...defaultConfig,
  keepPreviousData: true,
  // 有新调用时由 useUsageLive 按 seq 立刻重拉。这里只做慢兜底（脉搏窗口随时间滑动）。
  dedupingInterval: 2_000,
  refreshInterval: POLL.USAGE,
}

/** 登录后探测 usage 序号：原子计数，无 SQL。序号变化才重拉 KPI/日志/图表。
 *  标签页隐藏时暂停 2 s 轮询，切回可见时立即补刷一次。 */
export function useUsageLive() {
  const mutateRef = useRef<(() => Promise<unknown>) | undefined>()
  const isVisible = useIsPageVisible(() => void mutateRef.current?.())
  const { data, mutate } = useSWR('usage-seq', () => api.usageSeq(), {
    ...defaultConfig,
    refreshInterval: isVisible ? POLL.SEQ : 0,
    dedupingInterval: 1_000,
  })
  mutateRef.current = mutate
  const seq = data?.seq
  const prev = useRef<number | undefined>()
  useEffect(() => {
    if (seq == null) return
    if (prev.current != null && prev.current !== seq) {
      void revalidate.usage()
    }
    prev.current = seq
  }, [seq])
}

/** Usage KPI 汇总（params 见 serializeUsage）。params 为 null 时键为 null：
 *  SWR 跳过请求，隐藏/未选中的面板不再拉数据。 */
export function useUsageStats(params: UsageQueryParams | null, options?: Pick<SWRConfiguration, 'keepPreviousData'>) {
  return useSWR(params ? ['usage-stats', params] : null, () => api.usageStats(params!), options ? { ...usageConfig, ...options } : usageConfig)
}

/** 不可变历史窗口（昨日对比等固定区间）：键不参与 usage-seq 的批量重拉，
 *  只保留 usageConfig 的常规间隔轮询——序号每变一次不必重拉恒定历史桶。 */
export function useUsageStatsFixedDay(params: UsageQueryParams | null) {
  return useSWR(params ? ['usage-stats-fixed-day', params] : null, () => api.usageStats(params!), usageConfig)
}

/** 按日趋势聚合（后端按固定 UTC offset 换算为本地日，不受明细 limit 钳制影响）。
 *  查询参数只有 from（日内内容稳定，SWR 键全天不变），由 usageConfig 轮询刷新当日桶。
 *  params 为 null 时键为 null：SWR 跳过请求（未选中的透视页不拉数据）。 */
export function useUsageTrend(params: (UsageQueryParams & { utcOffsetMinutes: number }) | null) {
  return useSWR(params ? ['usage-trend', params] : null, () => api.usageTrend(params!), usageConfig)
}

/** 按模型聚合（热门模型 / 明细表）。 */
export function useUsageByModel(params: UsageQueryParams) {
  return useSWR(['usage-by-model', params], () => api.usageByModel(params), usageConfig)
}

/** Retained chart data carries its own window, including while another query loads or fails. */
export function useUsagePulse(params: UsageQueryParams & { from: string; to: string; utcOffsetMinutes: number; bucketMinutes: number }) {
  return useSWR(['usage-pulse', params], async () => ({ query: params, result: await api.usagePulse(params) }), usageConfig)
}

export function useUsageByModelDaily(params: (UsageQueryParams & { utcOffsetMinutes: number; top?: number }) | null) {
  return useSWR(params ? ['usage-by-model-daily', params] : null, () => api.usageByModelDaily(params!), usageConfig)
}

/** Usage 调用日志分页（params 含 limit/offset）。 */
export function useUsageLogs(params: UsageQueryParams) {
  return useSWR(['usage-logs', params], () => api.usageLogs(params), usageConfig)
}

/** Maintenance progress is deliberately separate from disk/accounting scans. */
export function useLogMaintenance() {
  return useSWR('log-maintenance', api.logMaintenance, { ...defaultConfig, refreshInterval: POLL.SOURCE_FAST })
}

export function useUsageStorage() {
  return useSWR('usage-storage', api.usageStorage, { ...defaultConfig, refreshInterval: POLL.USAGE })
}

/** 系统日志分页。 */
export function useSystemLogs(params: { limit?: number; offset?: number; level?: string }) {
  return useSWR(['system-logs', params], () => api.systemLogs(params), {
    ...defaultConfig,
    keepPreviousData: true,
    // 日志裁剪后可能立即回到刚访问过的页，必须重新获取该页总数。
    dedupingInterval: 0,
  })
}

/** 数据变更后批量刷新缓存。 */
export const revalidate = {
  sources: () => globalMutate('model-sources'),
  models: () => globalMutate('models'),
  groups: () => globalMutate('model-groups'),
  runtimeConfig: () => globalMutate('runtime-config'),
  usageStorage: () => globalMutate('usage-storage'),
  modelCatalogStatus: () => globalMutate('model-catalog-status'),
  usage: () =>
    globalMutate(
      (key) =>
        Array.isArray(key) &&
        (key[0] === 'usage-stats' ||
          key[0] === 'usage-logs' ||
          key[0] === 'usage-trend' ||
          key[0] === 'usage-by-model' ||
          key[0] === 'usage-pulse' ||
          key[0] === 'usage-by-model-daily'),
      undefined,
      { revalidate: true },
    ),
}
