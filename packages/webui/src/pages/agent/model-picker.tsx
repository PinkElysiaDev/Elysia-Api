import { Bot, Check, ChevronDown, Eye, Search } from "lucide-react";
import { useDismissable } from "./use-dismissable";
import { useEffect, useMemo, useRef, useState } from "react";
import { Z_INDEX } from "@/lib/z-index";
import { defaultConfig, useModels, useSources } from "@/lib/hooks";
import type { Model, ModelSource } from "@/lib/types";
import { cn } from "@/lib/utils";
import { protocolLabel } from "@/lib/protocol";
import useSWR, { useSWRConfig } from 'swr';
import { agentModelAPI, type AgentModelReadiness } from '@/lib/agent/model-readiness';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle } from '@/components/ui/dialog';

/**
 * 合并式模型选择器：胶囊触发器 + 浮层面板——按模型源分组、可搜索、
 * 视觉模型标注；选中即确定 源+模型 两项设置。仿 MultiSelect 的浮层模式。
 */
export function ModelPicker({
  sourceId,
  modelName,
  disabled,
  onSelect,
}: {
  sourceId?: string;
  modelName?: string;
  disabled?: boolean;
  onSelect: (source: ModelSource, model: Model) => void;
}) {
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [cursor, setCursor] = useState(0);
  const [repair, setRepair] = useState<AgentModelReadiness>();
  const [repairing, setRepairing] = useState(false);
  const [repairError, setRepairError] = useState('');
  const { mutate: mutateCache } = useSWRConfig();
  const { data: readiness, error: readinessError, mutate: refreshReadiness } = useSWR('agent-model-readiness', agentModelAPI.list, defaultConfig);
  const statusOf = (model: Model) => readiness?.find((item) => item.sourceId === model.sourceId && item.modelId === model.id);
  const verify = async () => {
    if (disabled || !repair || repairing) return;
    setRepairing(true); setRepairError('');
    try { await agentModelAPI.verifyTools(repair.sourceId, repair.modelId); await refreshReadiness(); await mutateCache((key) => typeof key === 'string' && key.includes('models')); setRepair(undefined); }
    catch (err) { setRepairError(String(err)); }
    finally { setRepairing(false); }
  };
  const rootRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  const listRef = useRef<HTMLDivElement>(null);

  const { data: sources } = useSources();
  const { data: models } = useModels();

  const enabledSources = useMemo(
    () =>
      new Map(
        (sources ?? [])
          .filter((source) => source.enabled)
          .map((source) => [source.id, source]),
      ),
    [sources],
  );

  /** 分组视图：启用源 → 可调度的 LLM 模型，按源分组（源序）。 */
  const groups = useMemo(() => {
    const keyword = query.trim().toLowerCase();
    const result: { source: ModelSource; models: Model[] }[] = [];
    for (const source of enabledSources.values()) {
      const items = (models ?? []).filter(
        (model) =>
          model.sourceId === source.id &&
          model.enabled &&
          (model.type === "llm" || !model.type) &&
          (!keyword ||
            model.name.toLowerCase().includes(keyword) ||
            (model.sourceName ?? "").toLowerCase().includes(keyword)),
      );
      if (items.length > 0) {
        result.push({ source, models: items });
      }
    }
    return result;
  }, [enabledSources, models, query]);

  const flat = useMemo(
    () =>
      groups.flatMap((group) =>
        group.models.map((model) => ({ source: group.source, model })),
      ),
    [groups],
  );

  // 打开时聚焦搜索、光标复位到当前选中。
  useEffect(() => {
    if (!open) return;
    setQuery("");
    const index = flat.findIndex(
      (entry) => entry.source.id === sourceId && entry.model.name === modelName,
    );
    setCursor(index >= 0 ? index : 0);
    window.setTimeout(() => searchRef.current?.focus(), 0);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

  // 点击外部 / Escape 关闭。
  useDismissable(open, () => setOpen(false), rootRef);

  const pick = (index: number) => {
    const entry = flat[index];
    if (disabled || !entry || !statusOf(entry.model)?.available) return;
    onSelect(entry.source, entry.model);
    setOpen(false);
  };

  const onKeyDown = (event: React.KeyboardEvent) => {
    if (!open) return;
    if (event.key === "Escape") {
      setOpen(false);
      return;
    }
    if (flat.length === 0) return;
    if (event.key === "ArrowDown") {
      event.preventDefault();
      setCursor((current) => (current + 1) % flat.length);
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      setCursor((current) => (current - 1 + flat.length) % flat.length);
    } else if (event.key === "Enter") {
      event.preventDefault();
      pick(cursor);
    }
  };

  // 光标行滚动进可视区。
  useEffect(() => {
    const active = listRef.current?.querySelector('[data-active="true"]');
    active?.scrollIntoView({ block: "nearest" });
  }, [cursor, open, query]);

  const selected = (models ?? []).find(
    (model) => model.sourceId === sourceId && model.name === modelName,
  );
  const selectedStatus = selected && statusOf(selected);

  let flatIndex = -1;
  return (
    <div ref={rootRef} className="relative" onKeyDown={onKeyDown}>
      <button
        type="button"
        disabled={disabled}
        aria-haspopup="listbox"
        aria-expanded={open}
        onClick={() => setOpen((value) => !value)}
        className={cn(
          "inline-flex h-7 max-w-[220px] items-center gap-1.5 rounded-full border-0 bg-transparent px-2.5 text-xs text-muted-foreground transition-colors",
          "enabled:hover:bg-wash enabled:hover:text-foreground enabled:active:bg-wash outline-none focus-visible:bg-wash focus-visible:text-foreground disabled:cursor-not-allowed disabled:opacity-50",
          open && "bg-wash text-foreground",
        )}
        title={
          selected
            ? `${selected.sourceName ?? sourceId} / ${modelName}`
            : "按模型源分组选择模型"
        }
      >
        <Bot className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
        <span className={cn("truncate", !modelName && "text-muted-foreground")}>
          {modelName || "选择模型"}
        </span>
        {selected?.visionCapable ? (
          <Eye className="h-3 w-3 shrink-0 text-jade" />
        ) : null}
        <ChevronDown className="h-3.5 w-3.5 shrink-0 opacity-60" />
      </button>
      {readinessError && <p role="alert" className="text-xs text-destructive">无法检查 Agent 模型可用性。<button type="button" className="ml-1 underline" onClick={() => void refreshReadiness()}>重试</button></p>}
      {selectedStatus && !selectedStatus.available && <div className="mt-1 max-w-sm text-xs text-destructive"><span>{selectedStatus.reason}</span>{selectedStatus.canRepair && <Button disabled={disabled} size="sm" variant="ghost" onClick={() => { setRepairError(''); setRepair(selectedStatus) }}>验证并启用工具调用</Button>}</div>}
      <Dialog open={!!repair} onOpenChange={(next) => { if (!next && !repairing) setRepair(undefined) }}><DialogContent hideClose={repairing}>
        <DialogTitle>验证并启用工具调用</DialogTitle>
        <DialogDescription>向 {repair?.modelName} 发送最小工具调用验证请求，可能产生少量用量。不会执行模型返回的工具；通过后更新该模型的能力和模型级协议绑定。</DialogDescription>
        <dl className="space-y-1 text-sm"><div>模型工具能力：{repair?.modelTools ? '已开启' : '未开启'} · 来源：{repair?.capabilitySource || '未知'}</div><div>绑定工具能力：{repair?.bindingTools ? '已开启' : '未开启'} · {repair?.bindingKind === 'model' ? '模型级' : '源级'}</div><div>协议：{repair?.protocolId} · {repair?.revision?.slice(0, 12)}</div></dl>
        {repairError && <p role="alert" className="text-sm text-destructive">{repairError}</p>}
        <DialogFooter><Button disabled={repairing} variant="ghost" onClick={() => setRepair(undefined)}>取消</Button><Button disabled={disabled || repairing} variant="primary" onClick={() => void verify()}>{repairing ? '验证中…' : '开始验证并修复'}</Button></DialogFooter>
      </DialogContent></Dialog>

      {open ? (
        <div
          role="dialog"
          aria-label="选择模型"
          className={cn(
            Z_INDEX.multiSelectPanel,
            "absolute bottom-[calc(100%+6px)] left-0 flex max-h-80 w-[min(320px,86vw)] flex-col overflow-hidden rounded-xl border border-border bg-popover shadow-lg",
          )}
        >
          <div className="mx-2 mt-2 flex items-center gap-2 rounded-full bg-[var(--well)] px-3 py-1.5">
            <Search className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />
            <input
              ref={searchRef}
              value={query}
              onChange={(event) => {
                setQuery(event.target.value);
                setCursor(0);
              }}
              placeholder="搜索模型或源名…"
              className="w-full bg-transparent text-xs outline-none focus-visible:outline-none placeholder:text-muted-foreground"
            />
          </div>
          <div
            ref={listRef}
            role="listbox"
            aria-label="模型列表"
            className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-1 pt-1.5"
          >
            {flat.length === 0 ? (
              <p
                role="status"
                className="px-3 py-5 text-center text-xs text-muted-foreground"
              >
                {(models ?? []).length === 0
                  ? "暂无模型：先在「模型源」页添加并拉取"
                  : "没有匹配的模型"}
              </p>
            ) : (
              groups.map((group) => (
                <div key={group.source.id} className="mb-1">
                  <p className="flex items-baseline gap-1.5 px-2 pb-0.5 pt-1.5 text-2xs text-muted-foreground">
                    <span className="font-medium">
                      {group.source.name || group.source.id}
                    </span>
                    <span className="opacity-60">
                      {group.source.protocols?.length
                        ? group.source.protocols.map((p) => protocolLabel(p.platform, 'short')).join(' / ')
                        : protocolLabel(group.source.platform, 'short')}
                    </span>
                  </p>
                  {group.models.map((model) => {
                    flatIndex += 1;
                    const index = flatIndex;
                    const active = index === cursor;
                    const isSelected =
                      model.sourceId === sourceId && model.name === modelName;
                    const modelStatus = statusOf(model);
                    const isDisabled = disabled || !modelStatus?.available;
                    return (
                      <div key={`${model.sourceId}/${model.id}`}>
                      <button
                        type="button"
                        role="option"
                        disabled={isDisabled}
                        aria-disabled={isDisabled}
                        title={modelStatus?.reason}
                        aria-selected={isSelected}
                        data-active={active}
                        onClick={() => pick(index)}
                        onMouseEnter={() => setCursor(index)}
                        className={cn(
                          // 与全站 Select 选项行同视觉语言（左侧 checkmark 定位、pl-7 让位）。
                          "relative flex w-full items-center rounded-md py-1.5 pl-7 pr-2 text-left text-xs transition-colors focus-visible:bg-wash",
                          active ? "bg-wash" : "hover:bg-wash/60",
                          isSelected && "font-medium",
                        )}
                      >
                        <span aria-hidden className="absolute left-2 flex h-3 w-3 items-center justify-center">
                          {isSelected && <Check className="h-3 w-3" />}
                        </span>
                        <span className="min-w-0 flex-1 truncate">
                          {model.name}
                        </span>
                        {model.visionCapable ? (
                          <span className="inline-flex shrink-0 items-center gap-0.5 rounded-full border border-jade/30 bg-jade/10 px-1.5 py-px text-[10px] text-jade">
                            <Eye className="h-2.5 w-2.5" />
                            视觉
                          </span>
                        ) : null}
                      </button>
                      {!modelStatus?.available && <div className="px-7 pb-2 text-2xs text-muted-foreground">{modelStatus?.reason || '正在检查能力与协议绑定…'}{modelStatus?.canRepair && <button disabled={disabled} type="button" className="ml-2 text-rose underline" onClick={() => { setOpen(false); setRepairError(''); setRepair(modelStatus) }}>验证并启用工具调用</button>}</div>}
                      </div>
                    );
                  })}
                </div>
              ))
            )}
          </div>
        </div>
      ) : null}
    </div>
  );
}
