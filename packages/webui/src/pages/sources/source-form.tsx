import { useEffect, useMemo, useState } from 'react'
import { HelpCircle, Plus, Trash2 } from 'lucide-react'
import { BindingConversionEditor } from './binding-conversion'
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
import { Seg } from '@/components/ui/seg'
import { FormSection } from '@/components/ui/form-section'
import { ToggleChip } from '@/components/ui/toggle-chip'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { useToast } from '@/components/ui/use-toast'
import { customPlatformValue, customProtocolID, isCustomPlatform, protocolLabel } from '@/lib/protocol'
import { api } from '@/lib/api'
import { protocolAPI, type EnabledProtocol } from '@/lib/protocol-v2'
import { revalidate } from '@/lib/hooks'
import { useApiAction } from '@/lib/use-api-action'
import { ProtocolSection } from './source-form/protocol-section'
import { FetchEndpointsSection } from './source-form/fetch-endpoints-section'
import {
  PROTOCOL_DEFAULTS,
  buildSourcePayload,
  compileApiKeysPayload,
  createKeyFormRow,
  createProtocolFormRow,
  emptySource,
  flattenFormKeys,
  initializeSourceForm,
  isProtocolDefaultField,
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
  const [manualKeySelection, setManualKeySelection] = useState<ManualKeySelection>({})
  const [registeredProtocols, setRegisteredProtocols] = useState<EnabledProtocol[]>([])
  const [protocolError, setProtocolError] = useState('')

  useEffect(() => {
    if (!open) return
    const initial = initializeSourceForm(source)
    setForm(initial.form)
    setFetchUrlEnabled(initial.fetchUrlEnabled)
    setManualKeySelection(initial.manualKeySelection)
  }, [open, source])

  function update<K extends keyof SourceForm>(key: K, value: SourceForm[K]) {
    setForm((prev) => ({ ...prev, [key]: value }))
  }

  const flattenedKeys = useMemo(() => flattenFormKeys(form), [form])
  const nonEmptyKeys = useMemo(() => flattenedKeys.filter((item) => item.data.value.trim()), [flattenedKeys])

  // ---- 多协议条目与归属 Key 管理 ----

  function hasDiscovery(platform: string): boolean {
    if (!isCustomPlatform(platform)) return false
    return !!registeredProtocols.find((item) => item.id === customProtocolID(platform))?.hasModelDiscovery
  }

  const discoveryProtocols = useMemo(
    () => registeredProtocols.filter((item) => item.hasModelDiscovery),
    [registeredProtocols],
  )

  const nextUnusedPlatform = useMemo<Platform | null>(() => {
    const used = new Set(form.protocols.map((row) => row.platform))
    const found = registeredProtocols.find((p) => !used.has(customPlatformValue(p.id) as Platform))
    return found ? (customPlatformValue(found.id) as Platform) : null
  }, [form.protocols, registeredProtocols])

  const hasSourceDiscovery = form.protocols.some((entry) => hasDiscovery(entry.platform))
  const canAutoFetch =
    form.protocols.length > 0 && (hasSourceDiscovery || (fetchUrlEnabled && discoveryProtocols.length > 0))

  function applyPrimaryDefaultsIfUntouched(prev: SourceForm, primary: Platform, count: number): Partial<SourceForm> {
    if (isEdit || count !== 1) return {}
    const defaults = PROTOCOL_DEFAULTS[primary]
    if (!defaults) return {}
    return {
      name: isProtocolDefaultField(prev.name, 'name') ? defaults.name : prev.name,
      baseUrl: isProtocolDefaultField(prev.baseUrl, 'baseUrl') ? defaults.baseUrl : prev.baseUrl,
    }
  }

  function addProtocolRow() {
    if (!nextUnusedPlatform) return
    setForm((prev) => {
      const adoptedKeys = prev.protocols.length === 0 ? prev.unboundApiKeys : []
      const nextProtocols = [...prev.protocols, createProtocolFormRow(nextUnusedPlatform, '', adoptedKeys)]
      const primary = nextProtocols[0].platform
      return {
        ...prev,
        platform: primary,
        protocols: nextProtocols,
        unboundApiKeys: [],
        ...applyPrimaryDefaultsIfUntouched(prev, primary, nextProtocols.length),
      }
    })
  }

  function updateProtocolPlatform(protoIndex: number, platform: Platform) {
    setForm((prev) => {
      const nextProtocols = prev.protocols.map((entry, idx) =>
        idx === protoIndex ? { ...entry, platform } : entry,
      )
      const primary = nextProtocols[0]?.platform ?? ('' as Platform)
      const nextHasDiscovery = nextProtocols.some((entry) => hasDiscovery(entry.platform))
      const shouldDisableAutoFetch = !nextHasDiscovery && !fetchUrlEnabled
      return {
        ...prev,
        platform: primary,
        protocols: nextProtocols,
        ...(shouldDisableAutoFetch ? { autoFetchModels: false } : {}),
        ...applyPrimaryDefaultsIfUntouched(prev, primary, nextProtocols.length),
      }
    })
  }

  function toggleProtocolOverride(protoIndex: number, enabled: boolean) {
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((entry, idx) =>
        idx === protoIndex ? { ...entry, overrideBaseUrl: enabled } : entry,
      ),
    }))
  }

  function updateProtocolBaseUrl(protoIndex: number, baseUrl: string) {
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((entry, idx) => (idx === protoIndex ? { ...entry, baseUrl } : entry)),
    }))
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

  function removeProtocol(protoIndex: number) {
    const removedKeyIds = new Set(form.protocols[protoIndex]?.apiKeys.map((k) => k.rowId) ?? [])
    setForm((prev) => {
      const nextProtocols = prev.protocols.filter((_, idx) => idx !== protoIndex)
      const primary = nextProtocols[0]?.platform ?? ('' as Platform)
      const nextHasDiscovery = nextProtocols.some((entry) => hasDiscovery(entry.platform))
      const shouldDisableAutoFetch = nextProtocols.length === 0 || (!nextHasDiscovery && !fetchUrlEnabled)
      return {
        ...prev,
        platform: primary,
        protocols: nextProtocols,
        ...(shouldDisableAutoFetch ? { autoFetchModels: false } : {}),
      }
    })
    if (removedKeyIds.size > 0) {
      setManualKeySelection((prev) => pruneKeyRowIds(prev, removedKeyIds))
    }
  }

  // ---- 协议内 API Key 编辑 ----

  function addProtocolApiKey(protoIndex: number) {
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((entry, idx) =>
        idx === protoIndex ? { ...entry, apiKeys: [...entry.apiKeys, createKeyFormRow()] } : entry,
      ),
    }))
  }

  function copyKeysFromOtherProtocol(protoIndex: number) {
    const donor = form.protocols.find(
      (row, idx) => idx !== protoIndex && row.apiKeys.some((k) => k.data.value.trim()),
    )
    if (!donor) return
    const cloned = donor.apiKeys
      .filter((k) => k.data.value.trim())
      .map((k) =>
        createKeyFormRow({
          value: k.data.value,
          ...(k.data.note ? { note: k.data.note } : {}),
          ...(k.data.disabled ? { disabled: k.data.disabled } : {}),
        }),
      )
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((row, idx) => (idx === protoIndex ? { ...row, apiKeys: cloned } : row)),
    }))
    toast.success(`已复用「${protocolLabel(donor.platform, 'short', registeredProtocols)}」的 ${cloned.length} 个 Key`)
  }

  function updateProtocolApiKey(protoIndex: number, keyIndex: number, patch: Partial<SourceAPIKey>) {
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((entry, idx) =>
        idx === protoIndex
          ? {
              ...entry,
              apiKeys: entry.apiKeys.map((row, kIdx) =>
                kIdx === keyIndex ? { ...row, data: { ...row.data, ...patch } } : row,
              ),
            }
          : entry,
      ),
    }))
  }

  function moveProtocolApiKey(protoIndex: number, keyIndex: number, delta: -1 | 1) {
    const target = keyIndex + delta
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((entry, idx) => {
        if (idx !== protoIndex || target < 0 || target >= entry.apiKeys.length) return entry
        const keys = [...entry.apiKeys]
        ;[keys[keyIndex], keys[target]] = [keys[target], keys[keyIndex]]
        return { ...entry, apiKeys: keys }
      }),
    }))
  }

  function removeProtocolApiKey(protoIndex: number, keyIndex: number) {
    const removedId = form.protocols[protoIndex]?.apiKeys[keyIndex]?.rowId
    setForm((prev) => ({
      ...prev,
      protocols: prev.protocols.map((entry, idx) =>
        idx === protoIndex ? { ...entry, apiKeys: entry.apiKeys.filter((_, kIdx) => kIdx !== keyIndex) } : entry,
      ),
    }))
    if (removedId) {
      setManualKeySelection((prev) => pruneKeyRowIds(prev, new Set([removedId])))
    }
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
        url: (entry.overrideBaseUrl && entry.baseUrl.trim()) || form.baseUrl.trim(),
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

  // ---- 手动模型 ----

  function addManualModel() {
    const allKeyIds = nonEmptyKeys.map((k) => k.rowId)
    update('manualModels', [
      ...form.manualModels,
      { id: '', name: '', type: 'llm', available: true },
    ])
    setManualKeySelection((prev) => ({ ...prev, [form.manualModels.length]: allKeyIds }))
  }

  function updateManualModel(index: number, patch: Partial<ManualModel>) {
    const next = [...form.manualModels]
    next[index] = { ...next[index], ...patch }
    update('manualModels', next)
  }

  function toggleManualKeySelection(modelIndex: number, keyRowId: string) {
    setManualKeySelection((prev) => {
      const current = prev[modelIndex] ?? []
      const next = current.includes(keyRowId)
        ? current.filter((id) => id !== keyRowId)
        : [...current, keyRowId]
      return { ...prev, [modelIndex]: next }
    })
  }

  function removeManualModel(index: number) {
    update('manualModels', form.manualModels.filter((_, i) => i !== index))
    setManualKeySelection((prev) => {
      const next: ManualKeySelection = {}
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
    const apiKeys = compileApiKeysPayload(form, manualKeySelection, autoFetch)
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
        protocols: previous.protocols.map((entry, idx) => (idx === 0 ? { ...entry, platform } : entry)),
        ...(defaults
          ? {
              name: isProtocolDefaultField(previous.name, 'name') ? defaults.name : previous.name,
              baseUrl: isProtocolDefaultField(previous.baseUrl, 'baseUrl') ? defaults.baseUrl : previous.baseUrl,
            }
          : {}),
      }
    })
  }, [open, isEdit, registeredProtocols])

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

  const primaryPlatform = form.protocols[0]?.platform ?? ''
  const isMultiProtocol = form.protocols.length >= 2

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{isEdit ? '编辑模型源' : '新增模型源'}</DialogTitle>
          <DialogDescription>
            配置上游供应商。同一 Base URL 可按需添加多条协议，每条协议独立管理覆写地址与 API Keys。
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

          <ProtocolSection
            protocols={form.protocols}
            protocolStrategy={form.protocolStrategy}
            keyStrategy={form.keyStrategy}
            registeredProtocols={registeredProtocols}
            canAddProtocol={nextUnusedPlatform !== null}
            onProtocolStrategyChange={(strategy: SourceProtocolStrategy) => update('protocolStrategy', strategy)}
            onKeyStrategyChange={(strategy: SourceKeyStrategy) => update('keyStrategy', strategy)}
            onAddProtocol={addProtocolRow}
            onChangePlatform={updateProtocolPlatform}
            onToggleOverride={toggleProtocolOverride}
            onChangeOverrideUrl={updateProtocolBaseUrl}
            onMoveProtocol={moveProtocol}
            onRemoveProtocol={removeProtocol}
            onAddKey={addProtocolApiKey}
            onCopyKeysFromOther={copyKeysFromOtherProtocol}
            onUpdateKey={updateProtocolApiKey}
            onMoveKey={moveProtocolApiKey}
            onRemoveKey={removeProtocolApiKey}
          />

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
              <label className="flex items-center gap-2">
                <Switch
                  checked={form.cacheSynthesis ?? false}
                  onCheckedChange={(v) => update('cacheSynthesis', v)}
                />
                <span className="text-sm font-medium">补缓存断点</span>
                <Tooltip>
                  <TooltipTrigger asChild>
                    <span
                      className="inline-flex cursor-help items-center text-muted-foreground hover:text-foreground"
                      aria-label="补缓存断点说明"
                    >
                      <HelpCircle className="h-3.5 w-3.5" />
                    </span>
                  </TooltipTrigger>
                  <TooltipContent className="max-w-xs leading-relaxed">
                    仅为声明显式缓存断点（cache.breakpoints）的协议（如 Anthropic Messages）在工具定义、系统提示词和最后一条消息末尾自动补齐
                    ephemeral 缓存标记，减少多轮对话重复计费；OpenAI / Gemini 等自动前缀缓存协议不受影响。
                  </TooltipContent>
                </Tooltip>
              </label>
            </div>
            {form.autoFetchModels && !fetchUrlEnabled && autoDiscoveryLabels.length > 0 && (
              <p className="text-2xs text-muted-foreground">
                默认按已启用协议自动拉取：{autoDiscoveryLabels.join('、')}（同地址与凭证请求自动去重，部分失败时合并成功项并告警）。
              </p>
            )}
          </FormSection>

          {form.autoFetchModels && fetchUrlEnabled && (
            <FetchEndpointsSection
              endpoints={form.fetchEndpoints}
              discoveryProtocols={discoveryProtocols}
              hasSourceDiscovery={hasSourceDiscovery}
              onSeedFromProtocols={seedFetchEndpointsFromProtocols}
              onAddEndpoint={addFetchEndpoint}
              onUpdateEndpoint={updateFetchEndpoint}
              onRemoveEndpoint={removeFetchEndpoint}
            />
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
                    {nonEmptyKeys.length > 0 && (
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="text-2xs text-muted-foreground">可用 Key</span>
                        {nonEmptyKeys.map((item) => {
                          const prefix =
                            isMultiProtocol && item.platform
                              ? `${protocolLabel(item.platform, 'short', registeredProtocols)} · `
                              : ''
                          return (
                            <ToggleChip
                              key={item.rowId}
                              selected={(manualKeySelection[index] ?? []).includes(item.rowId)}
                              onToggle={() => toggleManualKeySelection(index, item.rowId)}
                            >
                              {prefix}Key {item.keyIndex + 1}
                              {item.data.note ? ` · ${item.data.note}` : ''}
                            </ToggleChip>
                          )
                        })}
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

function pruneKeyRowIds(selection: ManualKeySelection, removed: Set<string>): ManualKeySelection {
  const next: ManualKeySelection = {}
  for (const [model, ids] of Object.entries(selection)) {
    next[Number(model)] = ids.filter((id) => !removed.has(id))
  }
  return next
}
