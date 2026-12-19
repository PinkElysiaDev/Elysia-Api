import { BindingConversionEditor } from './binding-conversion'
import { useEffect, useMemo, useState } from 'react'
import { ArrowDown, ArrowUp, Link2, Plus, Trash2 } from 'lucide-react'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { SecretInput } from '@/components/secret-input'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Seg } from '@/components/ui/seg'
import { FormSection } from '@/components/ui/form-section'
import { ToggleChip } from '@/components/ui/toggle-chip'
import { useToast } from '@/components/ui/use-toast'
import { customPlatformValue, customProtocolID, isCustomPlatform, protocolLabel } from '@/lib/protocol'
import { api } from '@/lib/api'
import { protocolAPI, type EnabledProtocol } from '@/lib/protocol-v2'
import { revalidate } from '@/lib/hooks'
import { useApiAction } from '@/lib/use-api-action'
import {
  KEY_STRATEGIES,
  PROTOCOL_DEFAULTS,
  PROTOCOL_STRATEGIES,
  buildSourcePayload,
  compileApiKeysPayload,
  emptySource,
  formatFetchUrlPreview,
  initializeSourceForm,
  isProtocolDefaultField,
  remapKeySelection,
  type ManualKeySelection,
  type SourceForm,
} from './source-form/helpers'
import type {
  ManualModel,
  ModelSource,
  Platform,
  SourceAPIKey,
  SourceFetchEndpoint,
  SourceKeyStrategy,
  SourceProtocolStrategy,
} from '@/lib/types'

export function SourceFormDialog({
  open,
  onOpenChange,
  source,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  source: ModelSource | null
}) {
  const toast = useToast()
  const { run, isBusy } = useApiAction()
  const isSaving = isBusy('save')
  const isEdit = !!source
  const [form, setForm] = useState<SourceForm>(emptySource())
  // 「自定义模型拉取地址」开关：关闭 = 按源已启用协议自动推导拉取地址。
  const [fetchUrlEnabled, setFetchUrlEnabled] = useState(false)
  // 按需展开的按协议覆写 Base URL 配置框（默认折叠，编辑源若已有覆写则自动展开）。
  const [overrideUrlsOpen, setOverrideUrlsOpen] = useState(false)
  const [manualKeySelection, setManualKeySelection] = useState<ManualKeySelection>({})
  const [registeredProtocols, setRegisteredProtocols] = useState<EnabledProtocol[]>([])
  const [protocolError, setProtocolError] = useState('')

  const keyCount = form.apiKeys.filter((k) => k.value.trim()).length

  useEffect(() => {
    if (!open) return
    const initial = initializeSourceForm(source)
    setForm(initial.form)
    setFetchUrlEnabled(initial.fetchUrlEnabled)
    setOverrideUrlsOpen(initial.hasProtocolBaseUrlOverride)
    setManualKeySelection(initial.manualKeySelection)
  }, [open, source])

  function update<K extends keyof SourceForm>(key: K, value: SourceForm[K]) {
    setForm((prev) => ({ ...prev, [key]: value }))
  }

  // ---- 多协议管理 ----

  function hasDiscovery(platform: string): boolean {
    if (!isCustomPlatform(platform)) return false
    return !!registeredProtocols.find((item) => item.id === customProtocolID(platform))?.hasModelDiscovery
  }

  const discoveryProtocols = useMemo(
    () => registeredProtocols.filter((item) => item.hasModelDiscovery),
    [registeredProtocols],
  )

  const hasSourceDiscovery = form.protocols.some((entry) => hasDiscovery(entry.platform))
  const canAutoFetch = form.protocols.length > 0 && (hasSourceDiscovery || (fetchUrlEnabled && discoveryProtocols.length > 0))

  function toggleProtocol(platform: Platform) {
    setForm((prev) => {
      const exists = prev.protocols.some((entry) => entry.platform === platform)
      const nextProtocols = exists
        ? prev.protocols.filter((entry) => entry.platform !== platform)
        : [...prev.protocols, { platform, baseUrl: '' }]
      const enabledSet = new Set(nextProtocols.map((entry) => entry.platform))
      const nextKeys = prev.apiKeys.map((key) => {
        if (!key.protocols?.length) return key
        const kept = key.protocols.filter((p) => enabledSet.has(p as Platform))
        const copy = { ...key }
        if (kept.length > 0) copy.protocols = kept
        else delete copy.protocols
        return copy
      })
      const primary = nextProtocols[0]?.platform ?? ('' as Platform)
      const nextHasDiscovery = nextProtocols.some((entry) => hasDiscovery(entry.platform))
      const shouldDisableAutoFetch = nextProtocols.length === 0 || (!nextHasDiscovery && !fetchUrlEnabled)
      const defaults = !isEdit && nextProtocols.length === 1 ? PROTOCOL_DEFAULTS[primary] : undefined
      return {
        ...prev,
        platform: primary,
        protocols: nextProtocols,
        apiKeys: nextKeys,
        ...(shouldDisableAutoFetch ? { autoFetchModels: false } : {}),
        ...(defaults
          ? {
              name: isProtocolDefaultField(prev.name, 'name') ? defaults.name : prev.name,
              baseUrl: isProtocolDefaultField(prev.baseUrl, 'baseUrl') ? defaults.baseUrl : prev.baseUrl,
            }
          : {}),
      }
    })
  }

  function moveProtocol(index: number, delta: -1 | 1) {
    const target = index + delta
    setForm((prev) => {
      if (target < 0 || target >= prev.protocols.length) return prev
      const next = [...prev.protocols]
      ;[next[index], next[target]] = [next[target], next[index]]
      return { ...prev, protocols: next, platform: next[0]?.platform ?? ('' as Platform) }
    })
  }

  function updateProtocolBaseUrl(index: number, baseUrl: string) {
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((entry, i) => (i === index ? { ...entry, baseUrl } : entry)),
    }))
  }

  // ---- 自定义模型拉取地址编辑器 ----

  function defaultFetchPlatform(): Platform {
    const fromSelected = form.protocols.find((entry) => hasDiscovery(entry.platform))?.platform
    if (fromSelected) return fromSelected
    const firstRegistered = discoveryProtocols[0]
    return (firstRegistered ? customPlatformValue(firstRegistered.id) : '') as Platform
  }

  function handleToggleCustomFetch(checked: boolean) {
    setFetchUrlEnabled(checked)
    if (checked && form.fetchEndpoints.length === 0) {
      const platform = defaultFetchPlatform()
      if (platform) {
        update('fetchEndpoints', [
          { id: 'fetch-1', platform, url: form.baseUrl.trim(), enabled: true, note: '' },
        ])
      }
    }
  }

  function addFetchEndpoint() {
    const nextIndex = form.fetchEndpoints.length + 1
    update('fetchEndpoints', [
      ...form.fetchEndpoints,
      { id: `fetch-${nextIndex}`, platform: defaultFetchPlatform(), url: '', enabled: true, note: '' },
    ])
  }

  function seedFetchEndpointsFromProtocols() {
    const derived: SourceFetchEndpoint[] = form.protocols
      .filter((entry) => hasDiscovery(entry.platform))
      .map((entry, index) => ({
        id: `fetch-${index + 1}`,
        platform: entry.platform,
        url: entry.baseUrl?.trim() || form.baseUrl.trim(),
        enabled: true,
        note: '',
      }))
    if (derived.length === 0) {
      toast.error('当前已选协议均未声明模型发现接口')
      return
    }
    update('fetchEndpoints', derived)
  }

  function updateFetchEndpoint(index: number, patch: Partial<SourceFetchEndpoint>) {
    setForm((prev) => ({
      ...prev,
      fetchEndpoints: prev.fetchEndpoints.map((ep, i) => (i === index ? { ...ep, ...patch } : ep)),
    }))
  }

  function removeFetchEndpoint(index: number) {
    setForm((prev) => ({
      ...prev,
      fetchEndpoints: prev.fetchEndpoints.filter((_, i) => i !== index),
    }))
  }

  // ---- 多 key 编辑器 ----

  function updateApiKey(index: number, patch: Partial<SourceAPIKey>) {
    setForm((prev) => ({
      ...prev,
      apiKeys: prev.apiKeys.map((k, i) => (i === index ? { ...k, ...patch } : k)),
    }))
  }

  function toggleKeyProtocol(keyIndex: number, platform: string) {
    setForm((prev) => ({
      ...prev,
      apiKeys: prev.apiKeys.map((key, idx) => {
        if (idx !== keyIndex) return key
        const current = key.protocols ?? []
        const next = current.includes(platform)
          ? current.filter((p) => p !== platform)
          : [...current, platform]
        const copy = { ...key }
        if (next.length > 0) copy.protocols = next
        else delete copy.protocols
        return copy
      }),
    }))
  }

  function addApiKey() {
    setForm((prev) => ({ ...prev, apiKeys: [...prev.apiKeys, { value: '' }] }))
  }

  function removeApiKey(index: number) {
    setForm((prev) => ({ ...prev, apiKeys: prev.apiKeys.filter((_, i) => i !== index) }))
    setManualKeySelection((prev) => remapKeySelection(prev, (i) => (i === index ? undefined : i > index ? i - 1 : i)))
  }

  function moveApiKey(index: number, delta: -1 | 1) {
    const target = index + delta
    setForm((prev) => {
      const keys = [...prev.apiKeys]
      ;[keys[index], keys[target]] = [keys[target], keys[index]]
      return { ...prev, apiKeys: keys }
    })
    setManualKeySelection((prev) => remapKeySelection(prev, (i) => (i === index ? target : i === target ? index : i)))
  }

  function setKeyStrategy(strategy: SourceKeyStrategy) {
    setForm((prev) => ({ ...prev, keyStrategy: strategy }))
  }

  // ---- 手动模型 ----

  function addManualModel() {
    update('manualModels', [
      ...form.manualModels,
      { id: '', name: '', type: 'llm', available: true },
    ])
    const allKeyIndexes = form.apiKeys
      .map((k, i) => (k.value.trim() ? i : -1))
      .filter((i) => i >= 0)
    setManualKeySelection((prev) => ({
      ...prev,
      [form.manualModels.length]: allKeyIndexes,
    }))
  }

  function updateManualModel(index: number, patch: Partial<ManualModel>) {
    const next = [...form.manualModels]
    next[index] = { ...next[index], ...patch }
    update('manualModels', next)
  }

  function toggleManualKeySelection(modelIndex: number, keyIndex: number) {
    setManualKeySelection((prev) => {
      const current = prev[modelIndex] ?? []
      const next = current.includes(keyIndex)
        ? current.filter((i) => i !== keyIndex)
        : [...current, keyIndex]
      return { ...prev, [modelIndex]: next }
    })
  }

  function removeManualModel(index: number) {
    update('manualModels', form.manualModels.filter((_, i) => i !== index))
    setManualKeySelection((prev) => {
      const next: Record<number, number[]> = {}
      for (const [key, value] of Object.entries(prev)) {
        const i = Number(key)
        if (i === index) continue
        next[i > index ? i - 1 : i] = value
      }
      return next
    })
  }

  async function handleSave() {
    if (!form.name.trim() || !form.baseUrl.trim()) {
      toast.error('请完善必填项', '名称与 Base URL 不能为空')
      return
    }
    const autoFetch = canAutoFetch ? form.autoFetchModels : false
    if (autoFetch && fetchUrlEnabled) {
      const enabledFetches = form.fetchEndpoints.filter((ep) => ep.enabled && ep.url.trim())
      if (enabledFetches.length === 0) {
        toast.error('请至少启用一条拉取地址', '或关闭「自定义模型拉取地址」开关以自动推导')
        return
      }
      if (enabledFetches.some((ep) => !ep.platform)) {
        toast.error('请为每条拉取地址选择解析协议')
        return
      }
    }
    const enabledPlatforms = new Set<string>(form.protocols.map((entry) => entry.platform))
    const apiKeys = compileApiKeysPayload(form, manualKeySelection, autoFetch, enabledPlatforms)
    await run(
      'save',
      async () => {
        const payload = buildSourcePayload(form, { autoFetch, fetchUrlEnabled, apiKeys })
        if (isEdit && !payload.apiKey) delete payload.apiKey
        if (isEdit && source) {
          await api.updateSource(source.id, payload)
          await revalidate.sources()
          await revalidate.models()
          toast.success('模型源已更新')
        } else {
          const created = await api.createSource(payload)
          await revalidate.sources()
          let backgroundFetch = false
          if (created.autoFetchModels && created.enabled) {
            try {
              const result = await api.fetchSource(created.id)
              backgroundFetch = result.started || !!result.alreadyRunning
            } catch (fetchErr) {
              console.error('Auto fetch models failed:', fetchErr)
            }
          }
          await revalidate.models()
          toast.success('模型源已创建', backgroundFetch ? '已在后台开始拉取模型' : undefined)
        }
        onOpenChange(false)
      },
      { errorTitle: '保存失败' },
    )
  }

  // 弹窗打开即拉取已注册协议。
  useEffect(() => {
    if (!open) return
    let cancelled = false
    setProtocolError('')
    setRegisteredProtocols([])
    protocolAPI
      .enabled()
      .then((items) => {
        if (!cancelled) setRegisteredProtocols(items.filter((item) => item.canGenerate))
      })
      .catch((error: unknown) => {
        if (!cancelled) setProtocolError(String(error))
      })
    return () => {
      cancelled = true
    }
  }, [open])

  // 新建源：协议列表就绪后把占位默认值切到预置 openai-chat-completions 并联动名称与地址。
  useEffect(() => {
    if (!open || isEdit || registeredProtocols.length === 0) return
    setForm((previous) => {
      if (previous.platform !== 'chat_completions') return previous
      const preset = registeredProtocols.find((item) => item.id === 'openai-chat-completions')
      if (!preset) return previous
      const platform = customPlatformValue('openai-chat-completions') as Platform
      const defaults = PROTOCOL_DEFAULTS[platform]
      return {
        ...previous,
        platform,
        protocols: [{ platform, baseUrl: '' }],
        ...(defaults
          ? {
              name: isProtocolDefaultField(previous.name, 'name') ? defaults.name : previous.name,
              baseUrl: isProtocolDefaultField(previous.baseUrl, 'baseUrl') ? defaults.baseUrl : previous.baseUrl,
            }
          : {}),
      }
    })
  }, [open, isEdit, registeredProtocols])

  const protocolChips = useMemo(() => {
    const items: { value: Platform; label: string; unregistered?: boolean }[] = registeredProtocols.map((protocol) => ({
      value: customPlatformValue(protocol.id) as Platform,
      label: protocol.name?.trim() || protocol.id,
    }))
    for (const entry of form.protocols) {
      if (!entry.platform || items.some((item) => item.value === entry.platform)) continue
      items.push({
        value: entry.platform,
        label: isCustomPlatform(entry.platform)
          ? `未注册 · ${customProtocolID(entry.platform)}`
          : `当前值 · ${protocolLabel(entry.platform)}`,
        unregistered: true,
      })
    }
    return items
  }, [registeredProtocols, form.protocols])

  const savedProtocolIds = useMemo(() => {
    if (!source) return []
    const list = source.protocols?.length
      ? source.protocols.map((entry) => entry.platform)
      : source.platform
        ? [source.platform]
        : []
    return list.map((p) => (isCustomPlatform(p) ? customProtocolID(p) : '')).filter(Boolean)
  }, [source])

  const autoDiscoveryLabels = form.protocols
    .filter((entry) => hasDiscovery(entry.platform))
    .map((entry) => protocolLabel(entry.platform, 'long', registeredProtocols))

  const selectedStrategy = form.keyStrategy
  const primaryPlatform = form.protocols[0]?.platform ?? ''

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{isEdit ? '编辑模型源' : '新增模型源'}</DialogTitle>
          <DialogDescription>
            配置上游供应商。同一模型源可启用多种 API 协议、为不同 Key 限定协议，并配置多个模型拉取地址。
          </DialogDescription>
        </DialogHeader>

        <div className="grid gap-4">
          {protocolError && (
            <p role="alert" className="text-sm text-destructive">
              无法读取已启用协议：{protocolError}
            </p>
          )}
          {!protocolError && registeredProtocols.length === 0 && (
            <p className="text-sm text-muted-foreground">尚无可用上游协议，请在协议编辑器中验证并启用。</p>
          )}

          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-2">
              <Label required>名称</Label>
              <Input
                value={form.name}
                placeholder={PROTOCOL_DEFAULTS[primaryPlatform]?.name ?? '自定义名称'}
                onChange={(e) => update('name', e.target.value)}
              />
            </div>
            <div className="space-y-2">
              <Label required>Base URL</Label>
              <Input
                value={form.baseUrl}
                placeholder={PROTOCOL_DEFAULTS[primaryPlatform]?.baseUrl ?? 'https://api.example.com'}
                onChange={(e) => update('baseUrl', e.target.value)}
              />
              <p className="text-2xs text-muted-foreground">末尾以 / 结尾时不拼接协议路径</p>
            </div>
          </div>

          <FormSection
            title="API 协议"
            hint={form.protocols.length === 0 ? '未绑定协议（可点击下方芯片多选启用）' : undefined}
            action={
              form.protocols.length > 0 ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={() => setOverrideUrlsOpen((openState) => !openState)}
                >
                  <Link2 className="h-3.5 w-3.5" />
                  {overrideUrlsOpen ? '收起地址覆写' : '按协议覆写地址'}
                </Button>
              ) : undefined
            }
          >
            <div className="flex flex-wrap items-center gap-1.5">
              {protocolChips.map((chip) => {
                const selected = form.protocols.some((entry) => entry.platform === chip.value)
                return (
                  <ToggleChip
                    key={chip.value}
                    selected={selected}
                    onToggle={() => toggleProtocol(chip.value)}
                    title={chip.unregistered ? '该协议未启用或已移除，取消勾选即可解绑' : undefined}
                  >
                    {chip.label}
                  </ToggleChip>
                )
              })}
            </div>

            {form.protocols.length >= 2 && (
              <div className="flex flex-wrap items-center gap-3 pt-1">
                <span className="text-2xs text-muted-foreground">协议路由</span>
                <Seg
                  size="sm"
                  aria-label="协议路由策略"
                  options={PROTOCOL_STRATEGIES.map((item) => ({ value: item.value, label: item.label }))}
                  value={form.protocolStrategy}
                  onChange={(v) => update('protocolStrategy', v as SourceProtocolStrategy)}
                />
                <span className="text-2xs text-muted-foreground">
                  {PROTOCOL_STRATEGIES.find((item) => item.value === form.protocolStrategy)?.hint}
                </span>
              </div>
            )}

            {(form.protocols.length >= 2 || overrideUrlsOpen) && form.protocols.length > 0 && (
              <div className="divide-y divide-border/40 pt-1">
                {form.protocols.map((entry, index) => (
                  <div key={entry.platform} className="flex flex-wrap items-center gap-2 py-2 first:pt-1 last:pb-0">
                    <span className="w-6 shrink-0 text-center font-mono text-xs text-muted-foreground">
                      {index + 1}
                    </span>
                    <span className="min-w-[140px] shrink-0 text-xs font-medium text-foreground">
                      {protocolLabel(entry.platform, 'long', registeredProtocols)}
                    </span>
                    {overrideUrlsOpen && (
                      <Input
                        className="h-8 min-w-[200px] flex-1 font-mono text-xs"
                        value={entry.baseUrl ?? ''}
                        placeholder="留空共用主 Base URL（末尾 / 不拼接路径）"
                        onChange={(e) => updateProtocolBaseUrl(index, e.target.value)}
                      />
                    )}
                    {form.protocols.length >= 2 && (
                      <div className="ml-auto flex shrink-0 items-center">
                        <Button
                          type="button"
                          variant="ghost"
                          size="iconSm"
                          title="协议上移"
                          aria-label="协议上移"
                          disabled={index === 0}
                          onClick={() => moveProtocol(index, -1)}
                        >
                          <ArrowUp className="h-3.5 w-3.5" />
                        </Button>
                        <Button
                          type="button"
                          variant="ghost"
                          size="iconSm"
                          title="协议下移"
                          aria-label="协议下移"
                          disabled={index === form.protocols.length - 1}
                          onClick={() => moveProtocol(index, 1)}
                        >
                          <ArrowDown className="h-3.5 w-3.5" />
                        </Button>
                      </div>
                    )}
                  </div>
                ))}
              </div>
            )}
          </FormSection>

          <div className="space-y-2">
            <Label>Key 调度策略</Label>
            <div className="flex flex-wrap items-center gap-3">
              <Seg
                aria-label="Key 调度策略"
                options={KEY_STRATEGIES.map((k) => ({ value: k.value, label: k.label }))}
                value={selectedStrategy}
                onChange={(v) => setKeyStrategy(v as SourceKeyStrategy)}
              />
              <p className="text-2xs text-muted-foreground">
                {KEY_STRATEGIES.find((k) => k.value === selectedStrategy)?.hint}
              </p>
            </div>
          </div>

          <FormSection
            title={`API Keys${selectedStrategy === 'priority' ? '（按优先级从上到下）' : ''}`}
            hint={form.apiKeys.length === 0 ? '尚无 Key · 留空 = 无鉴权源' : undefined}
            action={
              <Button type="button" variant="outline" size="sm" onClick={addApiKey}>
                <Plus className="h-4 w-4" /> 添加 Key
              </Button>
            }
          >
            <div className="divide-y divide-border/40">
              {form.apiKeys.map((key, index) => (
                <div key={index} className="space-y-2 py-2.5 first:pt-1 last:pb-0">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="w-6 shrink-0 text-center font-mono text-xs text-muted-foreground">
                      {index + 1}
                    </span>
                    <SecretInput
                      className="min-w-[160px] flex-1"
                      value={key.value}
                      placeholder={`sk-key-${index + 1}`}
                      onChange={(e) => updateApiKey(index, { value: e.target.value })}
                    />
                    <Input
                      className="w-28 shrink-0"
                      value={key.note ?? ''}
                      placeholder="备注"
                      onChange={(e) => updateApiKey(index, { note: e.target.value })}
                    />
                    <label className="flex shrink-0 items-center gap-1.5 text-xs text-muted-foreground">
                      <Switch
                        checked={!key.disabled}
                        onCheckedChange={(v) => updateApiKey(index, { disabled: !v })}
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
                        disabled={index === 0}
                        onClick={() => moveApiKey(index, -1)}
                      >
                        <ArrowUp className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="iconSm"
                        title="下移"
                        aria-label="下移"
                        disabled={index === form.apiKeys.length - 1}
                        onClick={() => moveApiKey(index, 1)}
                      >
                        <ArrowDown className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="iconSm"
                        title="删除"
                        aria-label="删除"
                        onClick={() => removeApiKey(index)}
                      >
                        <Trash2 className="h-3.5 w-3.5 text-destructive" />
                      </Button>
                    </div>
                  </div>
                  {form.protocols.length >= 2 && (
                    <div className="flex flex-wrap items-center gap-1.5 pl-8">
                      <span className="text-2xs text-muted-foreground">可用协议</span>
                      {form.protocols.map((entry) => (
                        <ToggleChip
                          key={entry.platform}
                          selected={(key.protocols ?? []).includes(entry.platform)}
                          onToggle={() => toggleKeyProtocol(index, entry.platform)}
                        >
                          {protocolLabel(entry.platform, 'short', registeredProtocols)}
                        </ToggleChip>
                      ))}
                      <span className="text-2xs text-muted-foreground">
                        {key.protocols?.length ? '仅限已选协议' : '未选 = 全部已启用协议'}
                      </span>
                    </div>
                  )}
                </div>
              ))}
            </div>
          </FormSection>

          <FormSection title="行为">
            <div className="flex flex-wrap gap-x-6 gap-y-3">
              <label className="flex items-center gap-3">
                <Switch checked={form.enabled} onCheckedChange={(v) => update('enabled', v)} />
                <span className="text-sm font-medium">启用此源</span>
              </label>
              <label className="flex items-center gap-3">
                <Switch
                  checked={form.autoFetchModels}
                  disabled={!canAutoFetch}
                  onCheckedChange={(v) => update('autoFetchModels', v)}
                />
                <span className="text-sm font-medium">自动拉取模型</span>
              </label>
              <label className="flex items-center gap-3">
                <Switch
                  checked={fetchUrlEnabled}
                  disabled={!form.autoFetchModels}
                  onCheckedChange={handleToggleCustomFetch}
                />
                <span className="text-sm font-medium">自定义模型拉取地址</span>
              </label>
              <label className="flex items-center gap-3">
                <Switch
                  checked={form.cacheSynthesis ?? false}
                  onCheckedChange={(v) => update('cacheSynthesis', v)}
                />
                <span className="text-sm font-medium">补缓存断点</span>
              </label>
            </div>
            {form.autoFetchModels && !fetchUrlEnabled && autoDiscoveryLabels.length > 0 && (
              <p className="text-2xs text-muted-foreground">
                默认按已启用协议自动拉取：{autoDiscoveryLabels.join('、')}（同地址与鉴权请求自动去重，部分失败时合并成功项并告警）。
              </p>
            )}
          </FormSection>

          {form.autoFetchModels && fetchUrlEnabled && (
            <FormSection
              title="模型拉取地址"
              hint="将从下方启用的地址并发拉取并合并去重；URL 末尾以 / 结尾时不拼接协议路径。"
              action={
                <div className="flex items-center gap-1.5">
                  {hasSourceDiscovery && (
                    <Button type="button" variant="ghost" size="sm" onClick={seedFetchEndpointsFromProtocols}>
                      从协议填入
                    </Button>
                  )}
                  <Button type="button" variant="outline" size="sm" onClick={addFetchEndpoint}>
                    <Plus className="h-4 w-4" /> 添加地址
                  </Button>
                </div>
              }
            >
              <div className="divide-y divide-border/40">
                {form.fetchEndpoints.map((ep, index) => {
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
                            updateFetchEndpoint(index, { platform: (value === '__empty__' ? '' : value) as Platform })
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
                          onChange={(e) => updateFetchEndpoint(index, { url: e.target.value })}
                        />
                        <Input
                          className="w-24 shrink-0"
                          value={ep.note ?? ''}
                          placeholder="备注"
                          onChange={(e) => updateFetchEndpoint(index, { note: e.target.value })}
                        />
                        <Switch
                          checked={ep.enabled}
                          onCheckedChange={(v) => updateFetchEndpoint(index, { enabled: v })}
                          aria-label={`启用拉取地址 ${index + 1}`}
                        />
                        <Button
                          type="button"
                          variant="ghost"
                          size="iconSm"
                          title="删除拉取地址"
                          aria-label="删除拉取地址"
                          onClick={() => removeFetchEndpoint(index)}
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
                {form.fetchEndpoints.length === 0 && (
                  <p className="py-2 text-xs text-muted-foreground">暂无自定义拉取地址，点击右上角「添加地址」或「从协议填入」。</p>
                )}
              </div>
            </FormSection>
          )}

          {!form.autoFetchModels && (
            <FormSection
              title="手动模型"
              hint={form.manualModels.length === 0 ? '尚无手动模型' : undefined}
              action={
                <Button type="button" variant="outline" size="sm" onClick={addManualModel}>
                  <Plus className="h-4 w-4" /> 添加
                </Button>
              }
            >
              <div className="divide-y divide-border/40">
                {form.manualModels.map((model, index) => (
                  <div key={index} className="space-y-2 py-3 first:pt-1 last:pb-0">
                    <div className="flex items-center gap-2">
                      <Input
                        className="min-w-[140px] flex-1"
                        value={model.id}
                        placeholder="模型 ID"
                        onChange={(e) => updateManualModel(index, { id: e.target.value })}
                      />
                      <Input
                        className="min-w-[140px] flex-1"
                        value={model.name}
                        placeholder="显示名称"
                        onChange={(e) => updateManualModel(index, { name: e.target.value })}
                      />
                      <Button
                        type="button"
                        variant="ghost"
                        size="iconSm"
                        title="删除模型"
                        aria-label="删除模型"
                        onClick={() => removeManualModel(index)}
                      >
                        <Trash2 className="h-4 w-4 text-destructive" />
                      </Button>
                    </div>
                    <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
                      <Seg
                        size="sm"
                        aria-label="模型类型"
                        options={[
                          { value: 'llm', label: 'LLM' },
                          { value: 'embedding', label: 'Embedding' },
                          { value: 'reranker', label: 'Reranker' },
                        ]}
                        value={model.type ?? 'llm'}
                        onChange={(v) => updateManualModel(index, { type: v as ManualModel['type'] })}
                      />
                      <Input
                        className="h-7 w-24 text-xs"
                        type="number"
                        min={0}
                        value={model.maxTokens ?? 0}
                        placeholder="MaxTokens"
                        title="最大上下文 tokens（0 = 未设置）"
                        onChange={(e) =>
                          updateManualModel(index, { maxTokens: Math.max(0, Number(e.target.value) || 0) })
                        }
                      />
                    </div>
                    <div className="flex flex-wrap items-center gap-1.5">
                      <ToggleChip
                        selected={!!model.visionCapable}
                        onToggle={() => updateManualModel(index, { visionCapable: !model.visionCapable })}
                      >
                        视觉
                      </ToggleChip>
                      <ToggleChip
                        selected={!!model.toolsCapable}
                        onToggle={() => updateManualModel(index, { toolsCapable: !model.toolsCapable })}
                      >
                        工具
                      </ToggleChip>
                      <ToggleChip
                        selected={!!model.structuredOutput}
                        onToggle={() => updateManualModel(index, { structuredOutput: !model.structuredOutput })}
                      >
                        结构化输出
                      </ToggleChip>
                    </div>
                    {keyCount > 0 && (
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-2xs text-muted-foreground">可用 Key</span>
                        {form.apiKeys.map((sourceKey, keyIndex) =>
                          sourceKey.value.trim() ? (
                            <ToggleChip
                              key={keyIndex}
                              selected={(manualKeySelection[index] ?? []).includes(keyIndex)}
                              onToggle={() => toggleManualKeySelection(index, keyIndex)}
                            >
                              Key {keyIndex + 1}
                              {sourceKey.note ? ` · ${sourceKey.note}` : ''}
                            </ToggleChip>
                          ) : null,
                        )}
                        <span className="text-2xs text-muted-foreground">不选则此模型没有可用 Key</span>
                      </div>
                    )}
                  </div>
                ))}
              </div>
            </FormSection>
          )}
        </div>

        {source && (
          <BindingConversionEditor sourceId={source.id} protocolIds={savedProtocolIds} disabled={isSaving} />
        )}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)} disabled={isSaving}>
            取消
          </Button>
          <Button onClick={handleSave} disabled={isSaving}>
            {isSaving ? '保存中…' : '保存'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
