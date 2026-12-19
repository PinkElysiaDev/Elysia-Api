import { ArrowDown, ArrowUp, Copy, Plus, Trash2 } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { FormSection } from '@/components/ui/form-section'
import { Input } from '@/components/ui/input'
import { Seg } from '@/components/ui/seg'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { SecretInput } from '@/components/secret-input'
import { customPlatformValue, customProtocolID, isCustomPlatform, protocolLabel } from '@/lib/protocol'
import type { EnabledProtocol } from '@/lib/protocol-v2'
import type { Platform, SourceAPIKey, SourceKeyStrategy, SourceProtocolStrategy } from '@/lib/types'
import { KEY_STRATEGIES, PROTOCOL_STRATEGIES, type SourceProtocolFormRow } from './helpers'

interface ProtocolSelectOption {
  value: Platform
  label: string
}

function buildProtocolOptionsForRow(
  currentPlatform: Platform,
  allRows: SourceProtocolFormRow[],
  registeredProtocols: EnabledProtocol[],
): ProtocolSelectOption[] {
  const usedByOthers = new Set(
    allRows.filter((row) => row.platform !== currentPlatform).map((row) => row.platform),
  )
  const options: ProtocolSelectOption[] = registeredProtocols
    .map((protocol) => ({
      value: customPlatformValue(protocol.id) as Platform,
      label: protocol.name?.trim() || protocol.id,
    }))
    .filter((opt) => opt.value === currentPlatform || !usedByOthers.has(opt.value))

  if (currentPlatform && !options.some((opt) => opt.value === currentPlatform)) {
    options.unshift({
      value: currentPlatform,
      label: isCustomPlatform(currentPlatform)
        ? `未注册 · ${customProtocolID(currentPlatform)}`
        : `当前值 · ${protocolLabel(currentPlatform)}`,
    })
  }
  return options
}

export interface ProtocolSectionProps {
  protocols: SourceProtocolFormRow[]
  protocolStrategy: SourceProtocolStrategy
  keyStrategy: SourceKeyStrategy
  registeredProtocols: EnabledProtocol[]
  canAddProtocol: boolean
  onProtocolStrategyChange: (strategy: SourceProtocolStrategy) => void
  onKeyStrategyChange: (strategy: SourceKeyStrategy) => void
  onAddProtocol: () => void
  onChangePlatform: (protoIndex: number, platform: Platform) => void
  onToggleOverride: (protoIndex: number, enabled: boolean) => void
  onChangeOverrideUrl: (protoIndex: number, baseUrl: string) => void
  onMoveProtocol: (protoIndex: number, delta: -1 | 1) => void
  onRemoveProtocol: (protoIndex: number) => void
  onAddKey: (protoIndex: number) => void
  onCopyKeysFromOther: (protoIndex: number) => void
  onUpdateKey: (protoIndex: number, keyIndex: number, patch: Partial<SourceAPIKey>) => void
  onMoveKey: (protoIndex: number, keyIndex: number, delta: -1 | 1) => void
  onRemoveKey: (protoIndex: number, keyIndex: number) => void
}

/** 源表单「API 协议」小节：列表新增协议，每条独立开关地址覆写并配置专属 API Keys。 */
export function ProtocolSection({
  protocols,
  protocolStrategy,
  keyStrategy,
  registeredProtocols,
  canAddProtocol,
  onProtocolStrategyChange,
  onKeyStrategyChange,
  onAddProtocol,
  onChangePlatform,
  onToggleOverride,
  onChangeOverrideUrl,
  onMoveProtocol,
  onRemoveProtocol,
  onAddKey,
  onCopyKeysFromOther,
  onUpdateKey,
  onMoveKey,
  onRemoveKey,
}: ProtocolSectionProps) {
  const hasAnyKeyAcrossProtocols = protocols.some((row) => row.apiKeys.some((k) => k.data.value.trim()))
  const hasMultiKeyProtocol = protocols.some((row) => row.apiKeys.length >= 2)

  return (
    <FormSection
      title="API 协议"
      hint={
        protocols.length === 0
          ? '未绑定协议 · 点击右侧「添加协议」新增启用于该 Base URL 的协议'
          : '每条协议可独立覆写地址并配置多个 API Key'
      }
      action={
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={!canAddProtocol}
          title={canAddProtocol ? undefined : '所有已启用协议均已添加'}
          onClick={onAddProtocol}
        >
          <Plus className="h-4 w-4" /> 添加协议
        </Button>
      }
    >
      {protocols.length >= 2 && (
        <div className="flex flex-wrap items-center gap-3 pb-0.5">
          <span className="text-2xs text-muted-foreground">协议路由</span>
          <Seg
            size="sm"
            aria-label="协议路由策略"
            options={PROTOCOL_STRATEGIES.map((item) => ({ value: item.value, label: item.label }))}
            value={protocolStrategy}
            onChange={(v) => onProtocolStrategyChange(v as SourceProtocolStrategy)}
          />
          <span className="text-2xs text-muted-foreground">
            {PROTOCOL_STRATEGIES.find((item) => item.value === protocolStrategy)?.hint}
          </span>
        </div>
      )}

      <div className="divide-y divide-border/40">
        {protocols.map((entry, protoIndex) => {
          const options = buildProtocolOptionsForRow(entry.platform, protocols, registeredProtocols)
          const hasOtherKeys = protocols.some(
            (other, idx) => idx !== protoIndex && other.apiKeys.some((k) => k.data.value.trim()),
          )
          return (
            <div key={entry.rowId} className="space-y-2.5 py-3 first:pt-1 last:pb-0">
              <div className="flex flex-wrap items-center gap-2">
                <span className="w-6 shrink-0 text-center font-mono text-xs text-muted-foreground">
                  {protoIndex + 1}
                </span>
                <Select
                  value={entry.platform || '__empty__'}
                  onValueChange={(value) =>
                    onChangePlatform(protoIndex, (value === '__empty__' ? '' : value) as Platform)
                  }
                >
                  <SelectTrigger className="w-52 shrink-0" aria-label={`协议 ${protoIndex + 1}`}>
                    <SelectValue placeholder="选择协议" />
                  </SelectTrigger>
                  <SelectContent>
                    {options.map((opt) => (
                      <SelectItem key={opt.value} value={opt.value}>
                        {opt.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                <label className="flex shrink-0 items-center gap-1.5 text-xs text-muted-foreground">
                  <Switch
                    checked={entry.overrideBaseUrl}
                    onCheckedChange={(checked) => onToggleOverride(protoIndex, checked)}
                    aria-label={`覆写协议 ${protoIndex + 1} 地址`}
                  />
                  覆写地址
                </label>
                <div className="ml-auto flex shrink-0 items-center">
                  {protocols.length >= 2 && (
                    <>
                      <Button
                        type="button"
                        variant="ghost"
                        size="iconSm"
                        title="协议上移"
                        aria-label="协议上移"
                        disabled={protoIndex === 0}
                        onClick={() => onMoveProtocol(protoIndex, -1)}
                      >
                        <ArrowUp className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="iconSm"
                        title="协议下移"
                        aria-label="协议下移"
                        disabled={protoIndex === protocols.length - 1}
                        onClick={() => onMoveProtocol(protoIndex, 1)}
                      >
                        <ArrowDown className="h-3.5 w-3.5" />
                      </Button>
                    </>
                  )}
                  <Button
                    type="button"
                    variant="ghost"
                    size="iconSm"
                    title="删除协议"
                    aria-label="删除协议"
                    onClick={() => onRemoveProtocol(protoIndex)}
                  >
                    <Trash2 className="h-3.5 w-3.5 text-destructive" />
                  </Button>
                </div>
              </div>

              {entry.overrideBaseUrl && (
                <div className="pl-8">
                  <Input
                    className="h-8 font-mono text-xs"
                    value={entry.baseUrl}
                    placeholder="覆写 Base URL，如 https://api.deepseek.com/anthropic（末尾 / 不拼接路径）"
                    aria-label={`协议 ${protoIndex + 1} 覆写地址`}
                    onChange={(e) => onChangeOverrideUrl(protoIndex, e.target.value)}
                  />
                </div>
              )}

              <div className="ml-3 space-y-1.5 border-l border-border/50 pl-4">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-xs font-medium text-muted-foreground">API Keys</span>
                  {keyStrategy === 'priority' && entry.apiKeys.length >= 2 && (
                    <span className="text-2xs text-muted-foreground">按优先级从上到下</span>
                  )}
                  {entry.apiKeys.length === 0 && (
                    <span className="text-2xs text-muted-foreground">
                      {hasAnyKeyAcrossProtocols ? '未配置 Key（此协议暂不参与调度）' : '留空 = 无鉴权'}
                    </span>
                  )}
                  <div className="ml-auto flex items-center gap-1.5">
                    {entry.apiKeys.length === 0 && hasOtherKeys && (
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        onClick={() => onCopyKeysFromOther(protoIndex)}
                      >
                        <Copy className="h-3.5 w-3.5" /> 复用其他协议 Key
                      </Button>
                    )}
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      onClick={() => onAddKey(protoIndex)}
                    >
                      <Plus className="h-3.5 w-3.5" /> 添加 Key
                    </Button>
                  </div>
                </div>

                {entry.apiKeys.length > 0 && (
                  <div className="divide-y divide-border/30">
                    {entry.apiKeys.map((keyRow, keyIndex) => (
                      <div
                        key={keyRow.rowId}
                        className="flex flex-wrap items-center gap-2 py-2 first:pt-1 last:pb-0"
                      >
                        <span className="w-5 shrink-0 text-center font-mono text-2xs text-muted-foreground">
                          {keyIndex + 1}
                        </span>
                        <SecretInput
                          className="min-w-[150px] flex-1"
                          value={keyRow.data.value}
                          placeholder={`sk-key-${keyIndex + 1}`}
                          onChange={(e) => onUpdateKey(protoIndex, keyIndex, { value: e.target.value })}
                        />
                        <Input
                          className="w-24 shrink-0"
                          value={keyRow.data.note ?? ''}
                          placeholder="备注"
                          onChange={(e) => onUpdateKey(protoIndex, keyIndex, { note: e.target.value })}
                        />
                        <label className="flex shrink-0 items-center gap-1.5 text-xs text-muted-foreground">
                          <Switch
                            checked={!keyRow.data.disabled}
                            onCheckedChange={(v) => onUpdateKey(protoIndex, keyIndex, { disabled: !v })}
                          />
                          启用
                        </label>
                        <div className="flex shrink-0 items-center">
                          <Button
                            type="button"
                            variant="ghost"
                            size="iconSm"
                            title="上移"
                            aria-label="上移"
                            disabled={keyIndex === 0}
                            onClick={() => onMoveKey(protoIndex, keyIndex, -1)}
                          >
                            <ArrowUp className="h-3.5 w-3.5" />
                          </Button>
                          <Button
                            type="button"
                            variant="ghost"
                            size="iconSm"
                            title="下移"
                            aria-label="下移"
                            disabled={keyIndex === entry.apiKeys.length - 1}
                            onClick={() => onMoveKey(protoIndex, keyIndex, 1)}
                          >
                            <ArrowDown className="h-3.5 w-3.5" />
                          </Button>
                          <Button
                            type="button"
                            variant="ghost"
                            size="iconSm"
                            title="删除"
                            aria-label="删除"
                            onClick={() => onRemoveKey(protoIndex, keyIndex)}
                          >
                            <Trash2 className="h-3.5 w-3.5 text-destructive" />
                          </Button>
                        </div>
                      </div>
                    ))}
                  </div>
                )}
              </div>
            </div>
          )
        })}

        {protocols.length === 0 && (
          <p className="py-2 text-xs text-muted-foreground">
            暂无已启用协议，点击右上角「添加协议」后选择具体协议并配置对应 API Key。
          </p>
        )}
      </div>

      {hasMultiKeyProtocol && (
        <div className="flex flex-wrap items-center gap-3 border-t border-border/40 pt-2.5">
          <span className="text-2xs text-muted-foreground">Key 调度策略</span>
          <Seg
            size="sm"
            aria-label="Key 调度策略"
            options={KEY_STRATEGIES.map((k) => ({ value: k.value, label: k.label }))}
            value={keyStrategy}
            onChange={(v) => onKeyStrategyChange(v as SourceKeyStrategy)}
          />
          <span className="text-2xs text-muted-foreground">
            {KEY_STRATEGIES.find((k) => k.value === keyStrategy)?.hint}
          </span>
        </div>
      )}
    </FormSection>
  )
}
