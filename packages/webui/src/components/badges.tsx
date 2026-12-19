import { Zap, type LucideIcon } from 'lucide-react'
import type { Platform, GroupStrategy, ModelSource, SourceProtocol } from '@/lib/types'
import { protocolLabel } from '@/lib/protocol'
import { cn, isSuccessStatus } from '@/lib/utils'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

/* ---------- 状态点 ---------- */

/** 色调胶囊：以任意前景色生成「边框 28% / 底色 9% / 文字原色」的统一
 * pill 外观（LevelPill、健康态徽标等动态配色场景共用）。 */
export function TonePill({ color, className, children }: { color: string; className?: string; children: React.ReactNode }) {
  return (
    <span
      className={cn('inline-flex items-center rounded-full border px-[7px] py-0.5 font-mono text-xs font-medium', className)}
      style={{
        color,
        borderColor: `color-mix(in srgb, ${color} 28%, transparent)`,
        background: `color-mix(in srgb, ${color} 9%, transparent)`,
      }}
    >
      {children}
    </span>
  )
}

/* ---------- 状态码胶囊 ---------- */

export function CodePill({ code, className }: { code: number; className?: string }) {
  if (code === 0) return <span className={cn('font-mono text-xs text-muted-foreground', className)}>—</span>
  const isSuccess = isSuccessStatus(code)
  return (
    <span
      className={cn(
        'tnum inline-flex items-center whitespace-nowrap rounded-full border px-[7px] py-0.5 font-mono text-xs font-medium',
        isSuccess
          ? 'border-[color-mix(in_srgb,var(--jade)_26%,transparent)] bg-[color-mix(in_srgb,var(--jade)_9%,transparent)] text-jade'
          : 'border-[color-mix(in_srgb,var(--ember)_28%,transparent)] bg-[color-mix(in_srgb,var(--ember)_9%,transparent)] text-ember',
        className,
      )}
    >
      {code}
    </span>
  )
}

export function PlatformBadge({ platform }: { platform: Platform | string }) {
  return (
    <span className="inline-flex whitespace-nowrap font-mono text-2xs text-muted-foreground">
      {protocolLabel(platform, 'short') || '未绑定协议'}
    </span>
  )
}

/** 列表/卡片中的多协议徽标：单协议保持单徽标原样，多协议展示主协议 + 数量胶囊并在悬停列出全部协议。 */
export function PlatformBadgeGroup({
  source,
  className,
}: {
  source: Pick<ModelSource, 'platform' | 'protocols' | 'protocolStrategy'>
  className?: string
}) {
  const protocols: SourceProtocol[] = source.protocols?.length
    ? source.protocols
    : source.platform
      ? [{ platform: source.platform }]
      : []

  if (protocols.length <= 1) {
    return <PlatformBadge platform={protocols[0]?.platform ?? ''} />
  }

  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className={cn('inline-flex items-center gap-1 cursor-default', className)}>
          <PlatformBadge platform={protocols[0].platform} />
          <CapChip className="px-1.5 font-mono">+{protocols.length - 1}</CapChip>
        </span>
      </TooltipTrigger>
      <TooltipContent className="max-w-xs space-y-1">
        <p className="text-2xs font-medium text-foreground">
          已启用 {protocols.length} 种协议（{source.protocolStrategy === 'priority' ? '按列表顺序' : '同协议优先'}）
        </p>
        <ul className="space-y-0.5 font-mono text-2xs text-muted-foreground">
          {protocols.map((entry, idx) => (
            <li key={entry.platform}>
              {idx + 1}. {protocolLabel(entry.platform, 'short')}
              {entry.baseUrl ? ` · ${entry.baseUrl}` : ''}
            </li>
          ))}
        </ul>
      </TooltipContent>
    </Tooltip>
  )
}

/* ---------- 能力 / 策略 chip ---------- */

export function CapChip({
  icon: Icon,
  children,
  className,
  title,
}: {
  icon?: LucideIcon
  children: React.ReactNode
  className?: string
  title?: string
}) {
  return (
    <span
      title={title}
      className={cn(
        'inline-flex items-center gap-1 rounded-full border border-border px-2 py-px text-2xs text-muted-foreground',
        className,
      )}
    >
      {Icon && <Icon className="h-[11px] w-[11px]" aria-hidden />}
      {children}
    </span>
  )
}

/* ---------- 流式图标态 ---------- */

export function StreamIcon({
  streaming,
  className,
}: {
  streaming?: boolean
  className?: string
}) {
  return (
    <span
      className={cn(
        'inline-flex items-center gap-1 text-2xs',
        streaming ? 'text-jade' : 'text-muted-foreground',
        className,
      )}
      title={streaming ? '流式' : '非流式'}
    >
      <Zap className="h-[11px] w-[11px]" aria-hidden strokeWidth={2} />
    </span>
  )
}

const STRATEGY_LABEL: Record<GroupStrategy, string> = {
  'round-robin': '轮询',
  sequential: '顺序',
  random: '随机',
}

export function StrategyBadge({ strategy }: { strategy: GroupStrategy | string }) {
  return <CapChip>{STRATEGY_LABEL[strategy as GroupStrategy] ?? strategy}</CapChip>
}
