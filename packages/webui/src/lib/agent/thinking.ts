import type { AgentReasoningCapability } from './model-readiness'
import type { AgentSettings, AgentThinkingEffort } from './types'

export const THINKING_EFFORT_LABELS: Record<AgentThinkingEffort, string> = {
  low: '低',
  medium: '中',
  high: '高',
  xhigh: '极高',
  max: '最高',
  adaptive: '自适应',
}
export const THINKING_UNSET_LABEL = '跟随模型'
export const THINKING_OFF_LABEL = '关闭思考'

/** 档位由低到高；取最接近的可用档位时用，自适应只认精确匹配。 */
const EFFORT_ORDER: AgentThinkingEffort[] = ['low', 'medium', 'high', 'xhigh', 'max']
const ALL_EFFORTS: AgentThinkingEffort[] = [...EFFORT_ORDER, 'adaptive']

export type ThinkingOption =
  | { kind: 'unset' }
  | { kind: 'off' }
  | { kind: 'effort'; effort: AgentThinkingEffort }

const isEffort = (value: string): value is AgentThinkingEffort =>
  (ALL_EFFORTS as string[]).includes(value)

/**
 * 判断思考开关是否处于“未指定（跟随模型）”状态。
 * 同时兼容显式 `null` 与旧响应省略该字段时的 `undefined`。
 */
export function isThinkingUnset(enabled: boolean | null | undefined): boolean {
  return enabled === null || enabled === undefined
}

/**
 * 返回当前设置对应的推理强度档位；存量「开启 + 空档位」按 `medium` 兜底，
 * 与各协议的映射约定保持一致。
 */
export function currentEffort(settings: AgentSettings): AgentThinkingEffort {
  return settings.thinkingEffort && isEffort(settings.thinkingEffort)
    ? settings.thinkingEffort
    : 'medium'
}

/** 返回思考按钮展示的当前文案（跟随模型 / 关闭思考 / 具体档位）。 */
export function thinkingLabel(settings: AgentSettings): string {
  if (isThinkingUnset(settings.thinkingEnabled)) return THINKING_UNSET_LABEL
  if (!settings.thinkingEnabled) return THINKING_OFF_LABEL
  return THINKING_EFFORT_LABELS[currentEffort(settings)]
}

/**
 * 按模型思考能力生成菜单可选项：跟随模型常驻，关闭思考仅在模型允许关闭时出现，
 * 档位按模型支持列表过滤；能力未知时回退展示全部档位。
 */
export function thinkingOptions(reasoning?: AgentReasoningCapability): ThinkingOption[] {
  const canDisable =
    !reasoning || reasoning.kind === 'none' || reasoning.kind === 'unknown' || reasoning.disable
  const efforts = reasoning ? reasoning.efforts.filter(isEffort) : ALL_EFFORTS
  const options: ThinkingOption[] = [{ kind: 'unset' }]
  if (canDisable) options.push({ kind: 'off' })
  return [...options, ...efforts.map((effort) => ({ kind: 'effort' as const, effort }))]
}

export interface ThinkingReconcile {
  settings: Partial<AgentSettings>
  from: string
  to: string
}

/**
 * 当会话的思考设置不被目标模型支持时计算替代设置：
 * 关闭 → 跟随模型；档位 → 最接近的可用档位，无可用档位则回退跟随模型。
 */
export function reconcileThinkingSetting(
  settings: AgentSettings,
  reasoning?: AgentReasoningCapability,
): ThinkingReconcile | undefined {
  if (!reasoning || isThinkingUnset(settings.thinkingEnabled)) return undefined
  const options = thinkingOptions(reasoning)
  const from = thinkingLabel(settings)
  const follow = { settings: { thinkingEnabled: null }, from, to: THINKING_UNSET_LABEL }
  if (!settings.thinkingEnabled) {
    return options.some((option) => option.kind === 'off') ? undefined : follow
  }
  const effort = currentEffort(settings)
  if (options.some((option) => option.kind === 'effort' && option.effort === effort)) {
    return undefined
  }
  const target = nearestEffort(effort, reasoning.efforts.filter(isEffort))
  return target
    ? {
        settings: { thinkingEnabled: true, thinkingEffort: target },
        from,
        to: THINKING_EFFORT_LABELS[target],
      }
    : follow
}

/** 生成思考设置自动改档后的提示文案。 */
export function thinkingReconcileNotice(modelName: string, change: ThinkingReconcile): string {
  return `已按 ${modelName} 的思考能力把设置从「${change.from}」改为「${change.to}」`
}

function nearestEffort(
  effort: AgentThinkingEffort,
  efforts: AgentThinkingEffort[],
): AgentThinkingEffort | undefined {
  if (effort === 'adaptive') return efforts.includes('adaptive') ? 'adaptive' : undefined
  const rank = EFFORT_ORDER.indexOf(effort)
  if (rank < 0) return undefined
  const distance = (candidate: AgentThinkingEffort) => Math.abs(EFFORT_ORDER.indexOf(candidate) - rank)
  return EFFORT_ORDER.filter((candidate) => efforts.includes(candidate)).sort(
    (left, right) => distance(left) - distance(right) || EFFORT_ORDER.indexOf(left) - EFFORT_ORDER.indexOf(right),
  )[0]
}
