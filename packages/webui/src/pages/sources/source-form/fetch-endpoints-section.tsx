import { Plus, Trash2 } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { FormSection } from '@/components/ui/form-section'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Switch } from '@/components/ui/switch'
import { customPlatformValue } from '@/lib/protocol'
import type { EnabledProtocol } from '@/lib/protocol-v2'
import type { Platform, SourceFetchEndpoint } from '@/lib/types'
import { formatFetchUrlPreview } from './helpers'

export interface FetchEndpointsSectionProps {
  endpoints: SourceFetchEndpoint[]
  discoveryProtocols: EnabledProtocol[]
  hasSourceDiscovery: boolean
  onSeedFromProtocols: () => void
  onAddEndpoint: () => void
  onUpdateEndpoint: (index: number, patch: Partial<SourceFetchEndpoint>) => void
  onRemoveEndpoint: (index: number) => void
}

/** 源表单「模型拉取地址」小节：支持并发拉取多个地址并实时预览尾 "/" 直连规则。 */
export function FetchEndpointsSection({
  endpoints,
  discoveryProtocols,
  hasSourceDiscovery,
  onSeedFromProtocols,
  onAddEndpoint,
  onUpdateEndpoint,
  onRemoveEndpoint,
}: FetchEndpointsSectionProps) {
  return (
    <FormSection
      title="模型拉取地址"
      hint="将从下方启用的地址并发拉取并合并去重；URL 末尾以 / 结尾时不拼接协议路径。"
      action={
        <div className="flex items-center gap-1.5">
          {hasSourceDiscovery && (
            <Button type="button" variant="ghost" size="sm" onClick={onSeedFromProtocols}>
              从协议填入
            </Button>
          )}
          <Button type="button" variant="outline" size="sm" onClick={onAddEndpoint}>
            <Plus className="h-4 w-4" /> 添加地址
          </Button>
        </div>
      }
    >
      <div className="divide-y divide-border/40">
        {endpoints.map((ep, index) => {
          const preview = formatFetchUrlPreview(ep.url, ep.platform)
          return (
            <div key={ep.id || index} className="space-y-1.5 py-2.5 first:pt-1 last:pb-0">
              <div className="flex flex-wrap items-center gap-2">
                <span className="w-6 shrink-0 text-center font-mono text-xs text-muted-foreground">
                  {index + 1}
                </span>
                <Select
                  value={ep.platform || '__empty__'}
                  onValueChange={(value) =>
                    onUpdateEndpoint(index, { platform: (value === '__empty__' ? '' : value) as Platform })
                  }
                >
                  <SelectTrigger className="w-40 shrink-0">
                    <SelectValue placeholder="解析协议" />
                  </SelectTrigger>
                  <SelectContent>
                    {discoveryProtocols.map((p) => {
                      const value = customPlatformValue(p.id)
                      return (
                        <SelectItem key={value} value={value}>
                          {p.name?.trim() || p.id}
                        </SelectItem>
                      )
                    })}
                  </SelectContent>
                </Select>
                <Input
                  className="min-w-[180px] flex-1 font-mono text-xs"
                  value={ep.url}
                  placeholder="https://api.example.com 或完整路径以 / 结尾"
                  onChange={(e) => onUpdateEndpoint(index, { url: e.target.value })}
                />
                <Input
                  className="w-24 shrink-0"
                  value={ep.note ?? ''}
                  placeholder="备注"
                  onChange={(e) => onUpdateEndpoint(index, { note: e.target.value })}
                />
                <Switch
                  checked={ep.enabled}
                  onCheckedChange={(v) => onUpdateEndpoint(index, { enabled: v })}
                  aria-label={`启用拉取地址 ${index + 1}`}
                />
                <Button
                  type="button"
                  variant="ghost"
                  size="iconSm"
                  title="删除拉取地址"
                  aria-label="删除拉取地址"
                  onClick={() => onRemoveEndpoint(index)}
                >
                  <Trash2 className="h-3.5 w-3.5 text-destructive" />
                </Button>
              </div>
              {preview && (
                <p className="pl-8 font-mono text-2xs text-muted-foreground">
                  {preview.isVerbatim ? '直接请求（尾 / 不拼接路径）：' : '拼接协议路径：'}
                  {preview.url}
                </p>
              )}
            </div>
          )
        })}
        {endpoints.length === 0 && (
          <p className="py-2 text-xs text-muted-foreground">
            暂无自定义拉取地址，点击右上角「添加地址」或「从协议填入」。
          </p>
        )}
      </div>
    </FormSection>
  )
}
