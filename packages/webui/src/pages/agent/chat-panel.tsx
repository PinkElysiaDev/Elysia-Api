import { AlertTriangle, ArrowDown, X } from "lucide-react";
import { useEffect, useMemo, useRef, useState } from "react";
import { useToast } from "@/components/ui/use-toast";
import { defaultConfig, useModels } from "@/lib/hooks";
import { agentModelAPI } from "@/lib/agent/model-readiness";
import { reconcileThinkingSetting, thinkingReconcileNotice } from "@/lib/agent/thinking";
import type { Model, ModelSource } from "@/lib/types";
import {
  agentUsageToTurn,
  AgentContextTab,
  AgentDocument,
  AgentMessage,
  AgentSession,
  AgentSettings,
} from "@/lib/agent/types";
import type { AgentLiveState } from "@/lib/agent/use-agent-stream";
import { cn } from "@/lib/utils";
import useSWR from "swr";
import { useComposerAttachments } from "./use-composer-attachments";
import { MessageStream } from "./message-stream";
import { ApprovalCard, PlanConfirmCard, QuestionCard } from "./approval-cards";
import { useChatScroll } from "./use-chat-scroll";
import { ComposerDock } from "./composer-dock";

/** 本文件的时限与阈值锚点。 */
const DRAFT_DEBOUNCE_MS = 300; // 草稿回写防抖（附件可达数 MB）

export interface ChatPanelProps {
  session: AgentSession;
  /** 本会话未发送的文本与附件（本机缓存，进入时回填）。 */
  initialDraft?: { text: string; documents: AgentDocument[] } | null;
  /** 文本或附件变化时回写本机缓存。 */
  onDraftChange?: (draft: { text: string; documents: AgentDocument[] }) => void;
  messages: AgentMessage[];
  live: AgentLiveState;
  isSavingSettings: boolean;
  /** Checks the synchronous mutation guard before draft or history changes. */
  canSend: () => boolean;
  onDismissResult?: (seq: number) => void;
  onSend: (input: {
    content?: string;
    documents?: AgentDocument[];
    afterSeq?: number;
  }) => void;
  onApprove: (decision: {
    approved: boolean;
    baseUrl?: string;
    apiKey?: string;
    note?: string;
    answer?: string;
  }) => void;
  onStop: () => void;
  onOpenContextTab: (tab: AgentContextTab) => void;
  onSettingsChange: (patch: {
    settings?: Partial<AgentSettings>;
  }) => Promise<boolean | void> | void;
  /** 关闭现场报错横幅（关闭后被抑制的落库红卡自然回归）。 */
  onDismissError: () => void;
  /** 轮数条跳转目标：变化时滚动定位到对应消息（nonce 保证重复点击也生效）。 */
  jumpTarget?: { seq: number; nonce: number } | null;
  /** 滚动时上报当前视口所在的轮（最近一条用户消息 seq）。 */
  onActiveTurn?: (seq: number | null) => void;
  turnRail?: React.ReactNode;
}

/**
 * 聊天面板：扁平消息流 + ComposerDock（输入与全部会话设置一体）。
 * 输入容器是页面唯一刻意抬升的元素；消息直接浮在背景上。
 */
export function ChatPanel({
  session,
  initialDraft,
  onDraftChange,
  messages,
  live,
  isSavingSettings,
  canSend,
  onSend,
  onApprove,
  onStop,
  onOpenContextTab,
  onSettingsChange,
  onDismissError,
  onDismissResult,
  jumpTarget,
  onActiveTurn,
  turnRail,
}: ChatPanelProps) {
  const { toast } = useToast();
  const [text, setText] = useState(initialDraft?.text ?? "");
  const notify = (description: string) => toast({ description });
  const { documents, setDocuments, addFiles } = useComposerAttachments(
    notify,
    initialDraft?.documents,
  );
  const [dragOver, setDragOver] = useState(false);
  const [editingMessage, setEditingMessage] = useState<{
    seq: number;
    text: string;
  } | null>(null);
  // 编辑重发期间的草稿附件备份（取消编辑时恢复）。
  const editDraftBackupRef = useRef<AgentDocument[] | null>(null);
  const lastSentRef = useRef<{
    content: string;
    documents: AgentDocument[];
    priorLastUserSeq: number;
  } | null>(null);

  const busy = live.running;
  const turnPending = busy || Boolean(live.approvalPending) || session.status === "running" || session.status === "waiting_approval";
  const approval = live.approvalPending;
  const settings = session.settings;
  const needsModel = !settings.modelSourceId || !settings.modelName;

  const { data: models } = useModels();
  const selectedModel = (models ?? []).find(
    (model) =>
      model.sourceId === settings.modelSourceId &&
      model.name === settings.modelName,
  );
  const contextLimit = selectedModel?.maxTokens ?? 0;
  const { data: readiness } = useSWR("agent-model-readiness", agentModelAPI.list, defaultConfig);
  // 与 ModelPicker 相同按 modelId 查就绪状态：modelName 只是展示名，可能重名。
  const selectedStatus = selectedModel
    ? readiness?.find(
        (item) =>
          item.sourceId === selectedModel.sourceId &&
          item.modelId === selectedModel.id,
      )
    : undefined;
  const reasoning = selectedStatus?.reasoning;
  // 就绪列表未到或缺失该项时不禁发：只有模型明确不可用才挡住发送。
  const modelUnavailable = selectedStatus ? !selectedStatus.available : false;

  // 所选模型的思考能力到达后，会话里不被支持的思考设置自动改一次。只有
  // PATCH 成功才记 reconciledKeyRef 并提示；失败或被挂起更新跳过时保留
  // 重试资格（换设置/重开会话即可再试）。attemptedKeyRef 挡住同一 key 的
  // 立即重试：保存失败后的会话刷新会换 settings 引用重跑本 effect，不挡
  // 会变成失败↔刷新的死循环。
  const buildReconcileKey = (
    sessionId: string,
    targetSettings: Pick<
      AgentSettings,
      "modelSourceId" | "modelName" | "thinkingEnabled" | "thinkingEffort"
    >,
  ) =>
    `${sessionId}|${targetSettings.modelSourceId}|${targetSettings.modelName}|${String(targetSettings.thinkingEnabled ?? null)}|${targetSettings.thinkingEffort ?? ""}`;

  const reconciledKeyRef = useRef("");
  const attemptedKeyRef = useRef("");
  const reconcileInFlightRef = useRef(false);
  const notifyRef = useRef(notify);
  notifyRef.current = notify;
  useEffect(() => {
    if (turnPending || !reasoning) return;
    const reconcile = reconcileThinkingSetting(settings, reasoning);
    if (!reconcile) return;
    const key = buildReconcileKey(session.id, settings);
    if (reconciledKeyRef.current === key || attemptedKeyRef.current === key || reconcileInFlightRef.current) return;
    attemptedKeyRef.current = key;
    reconcileInFlightRef.current = true;
    void Promise.resolve(onSettingsChange({ settings: reconcile.settings }))
      .then((saved) => {
        if (saved === false) return;
        reconciledKeyRef.current = key;
        notifyRef.current(thinkingReconcileNotice(settings.modelName, reconcile));
      })
      .catch(() => undefined)
      .finally(() => {
        reconcileInFlightRef.current = false;
      });
  }, [onSettingsChange, reasoning, session.id, settings, turnPending]);

  // 未发送内容回写本机缓存：300ms 尾随防抖（附件可达数 MB，逐键全量
  // structured clone + 写盘太重）。首次渲染跳过：那时的值就是刚读出的草稿。
  const draftReady = useRef(false);
  const draftTimer = useRef<number | null>(null);
  const draftLatest = useRef({ text, documents });
  draftLatest.current = { text, documents };
  const clearDraftTimer = () => {
    if (draftTimer.current != null) {
      window.clearTimeout(draftTimer.current);
      draftTimer.current = null;
    }
  };
  useEffect(() => {
    if (!draftReady.current) {
      draftReady.current = true;
      return;
    }
    clearDraftTimer();
    draftTimer.current = window.setTimeout(() => {
      draftTimer.current = null;
      onDraftChange?.(draftLatest.current);
    }, DRAFT_DEBOUNCE_MS);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [text, documents]);
  // 卸载时把挂起的最后一次变更落盘。
  useEffect(
    () => () => {
      if (draftTimer.current != null) onDraftChange?.(draftLatest.current);
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [],
  );

  const {
    regionRef,
    scrollRef,
    bottomRef,
    stickToBottomRef,
    showJumpBottom,
    setShowJumpBottom,
    jumpToBottom,
  } = useChatScroll({ messages, live, jumpTarget, onActiveTurn });

  /** 会话累计用量（含缓存命中），随助手消息持久化逐步累加。 */
  const usageStat = useMemo(() => {
    let input: number | undefined = 0;
    let output: number | undefined = 0;
    let total: number | undefined = 0;
    let cached: number | undefined = 0;
    let created: number | undefined = 0;
    let hasCalls = false;
    const addKnown = (left: number | undefined, right: number | undefined) =>
      left !== undefined && right !== undefined ? left + right : undefined;
    let contextTokens: number | undefined;
    for (const message of messages) {
      if (message.role !== "assistant") continue;
      hasCalls = true;
      const turn = agentUsageToTurn(message.usage ?? {});
      input = addKnown(input, turn.inputTokens);
      output = addKnown(output, turn.outputTokens);
      total = addKnown(total, turn.totalTokens);
      cached = addKnown(cached, turn.cachedInputTokens);
      created = addKnown(created, turn.cacheCreationTokens);
      if (message.model === settings.modelName) contextTokens = turn.inputTokens;
    }
    if (!hasCalls) return null;
    return {
      input,
      output,
      cached,
      created,
      total,
      hitRate: input !== undefined && input > 0 && cached !== undefined ? cached / input : null,
      contextTokens: live.running ? live.context?.inputTokens ?? contextTokens : contextTokens,
    };
  }, [messages, live.context, live.running, settings.modelName]);

  /** 发送失败恢复草稿：仅当错误来自预检阶段（没有新的用户消息落库）——
   * 轮内模型错误时用户消息已持久化，恢复会造成内容双份。 */
  useEffect(() => {
    if (!live.error) {
      if (!live.running) lastSentRef.current = null;
      return;
    }
    const last = lastSentRef.current;
    if (!last) return;
    const lastUserSeq = messages.reduce(
      (seq, message) => (message.role === "user" ? message.seq : seq),
      0,
    );
    if (lastUserSeq === last.priorLastUserSeq) {
      setText(last.content);
      setDocuments(last.documents);
    }
    lastSentRef.current = null;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [live.error, live.running]);

  const handleModelSelect = (source: ModelSource, model: Model) => {
    const target = readiness?.find(
      (item) => item.sourceId === source.id && item.modelId === model.id,
    )?.reasoning;
    const reconcile = reconcileThinkingSetting(settings, target);
    const pendingKey = reconcile
      ? buildReconcileKey(session.id, {
          ...settings,
          modelSourceId: source.id,
          modelName: model.name,
        })
      : "";
    if (pendingKey) {
      attemptedKeyRef.current = pendingKey;
      reconcileInFlightRef.current = true;
    }
    // 与思考自动改档一致：提示等保存真正成功后再弹，并同步登记防重键避免副作用二次发 PATCH。
    void Promise.resolve(
      onSettingsChange({
        settings: {
          modelSourceId: source.id,
          modelName: model.name,
          ...reconcile?.settings,
        },
      }),
    )
      .then((saved) => {
        if (saved === false || !reconcile) return;
        reconciledKeyRef.current = pendingKey;
        notify(thinkingReconcileNotice(model.name, reconcile));
      })
      .catch(() => undefined)
      .finally(() => {
        if (pendingKey) reconcileInFlightRef.current = false;
      });
  };

  const handleSubmit = () => {
    const content = text.trim();
    if ((!content && documents.length === 0) || busy || !canSend()) return;
    // 记录发送前最后一条用户消息 seq：错误回来时若没有新的用户消息落库，
    // 说明是预检失败（400 超限/409 占用），恢复草稿避免用户重打全稿。
    const priorLastUserSeq = messages.reduce(
      (seq, message) => (message.role === "user" ? message.seq : seq),
      0,
    );
    lastSentRef.current = { content, documents, priorLastUserSeq };
    onSend({ content, documents });
    setText("");
    setDocuments([]);
    // 发送成功：取消挂起的防抖写并立即清空缓存（总览徽标即时消失）。
    clearDraftTimer();
    onDraftChange?.({ text: "", documents: [] });
    // 发送即回到跟随模式：新一轮输出应该跟着滚，否则用户上翻后发出的消息
    // 不会自动滚入视野。
    stickToBottomRef.current = true;
    setShowJumpBottom(false);
  };

  // 取消编辑：恢复进入编辑前暂存的草稿附件。
  const handleEditMessageChange = (next: {
    seq: number;
    text: string;
  } | null) => {
    if (next == null && editDraftBackupRef.current != null) {
      setDocuments(editDraftBackupRef.current);
      editDraftBackupRef.current = null;
    }
    setEditingMessage(next);
  };

  // 编辑重发：附件随消息一起重发（原消息附件已在进入编辑时灌入 composer）。
  const handleEditSend = (payload: {
    content?: string;
    documents?: AgentDocument[];
    afterSeq?: number;
  }) => {
    if (!canSend()) return;
    onSend({ ...payload, documents });
    editDraftBackupRef.current = null;
    setDocuments([]);
  };

  const messageActions = useMemo(
    () => ({
      isDisabled: busy || isSavingSettings,
      onRetry: (message: AgentMessage) => {
        if (turnPending || !canSend()) return;
        const content = message.content as {
          text?: string;
          documents?: AgentDocument[];
        };
        onSend({
          content: content.text ?? "",
          documents: content.documents ?? [],
          afterSeq: message.seq - 1,
        });
      },
      onEditResend: (message: AgentMessage) => {
        if (busy || !canSend()) return;
        const content = message.content as {
          text?: string;
          documents?: AgentDocument[];
        };
        // 暂存当前草稿附件：编辑态把原消息的附件灌进 composer 供增删，
        // 取消编辑时恢复，避免静默丢掉未发送的草稿。
        editDraftBackupRef.current = documents;
        setDocuments(content.documents ?? []);
        setEditingMessage({ seq: message.seq, text: content.text ?? "" });
      },
    }),
    [busy, isSavingSettings, turnPending, canSend, onSend, documents, setDocuments],
  );

  // 与 live.error 同文案的最后一条系统错误消息 seq（渲染抑制用，见消息流注释）。
  let suppressedErrorSeq: number | undefined;
  if (live.error) {
    for (let i = messages.length - 1; i >= 0; i -= 1) {
      const message = messages[i];
      if (message.role !== "system") continue;
      const content = message.content as {
        kind?: string;
        text?: string;
      } | null;
      if (content?.kind === "error" && content.text === live.error.text) {
        suppressedErrorSeq = message.seq;
        break;
      }
    }
  }

  return (
    <div
      ref={regionRef}
      className="flex min-h-0 min-w-0 flex-1 flex-col"
      onDragOver={(event) => {
        event.preventDefault();
        setDragOver(true);
      }}
      onDragLeave={() => setDragOver(false)}
      onDrop={(event) => {
        event.preventDefault();
        setDragOver(false);
        if (event.dataTransfer.files.length > 0)
          void addFiles(event.dataTransfer.files);
      }}
    >
      {/* 扁平消息流：直接浮在页面背景上。跳底浮标是滚动容器的兄弟节点——
          放在滚动内容里会随内容滚走（absolute 的包含块是滚动区的内容坐标）。 */}
      <div className="relative flex min-h-0 flex-1">
        <div
          ref={scrollRef}
          aria-label="对话消息"
          className={cn(
            "no-scrollbar relative min-h-0 flex-1 overflow-y-auto overflow-x-hidden overscroll-y-contain",
            dragOver && "bg-wash/40",
          )}
        >
          <div className="mx-auto min-h-full w-[calc(100%-3.5rem)] space-y-3 px-4 py-5 md:w-4/5">
            {dragOver ? (
              <div className="pointer-events-none absolute inset-3 z-10 flex items-center justify-center rounded-xl border-2 border-dashed border-rose/40 text-sm text-muted-foreground">
                松开以添加附件（文档 / 图片 / PDF）
              </div>
            ) : null}
            {/* 报错去重：引擎对失败既落库系统错误消息又发 error 事件，turn_done
              刷新会把落库红卡拉回列表与 live 横幅同文案并排。live 横幅（带重试）
              存在时跳过最后一条同文案的落库红卡；关闭横幅或刷新后红卡自然回归。 */}
            {messages.length === 0 && !live.running ? (
              <div className="flex h-full flex-col items-center justify-center gap-3 text-center">
                <p className="text-sm text-foreground">
                  描述一个任务，助手会调用工具完成
                </p>
                <div className="flex flex-wrap justify-center gap-2">
                  {[
                    "帮我设计一个 Chat Completions 兼容协议",
                    "汇总今天的用量趋势",
                    "检查出站策略是否放行了内网",
                  ].map((example) => (
                    <button
                      key={example}
                      type="button"
                      className="rounded-full border border-border px-3 py-1 text-2xs text-muted-foreground transition-colors hover:bg-wash hover:text-foreground"
                      onClick={() => setText(example)}
                    >
                      {example}
                    </button>
                  ))}
                </div>
              </div>
            ) : null}
            <MessageStream
              messages={messages}
              live={live}
              onDismissResult={onDismissResult}
              actions={messageActions}
              suppressedErrorSeq={suppressedErrorSeq}
              turnPending={turnPending}
            >
              {live.planNotice ? (
                <button
                  type="button"
                  className="self-start rounded-full border border-border px-3 py-1 text-2xs text-muted-foreground hover:bg-wash hover:text-foreground"
                  onClick={() => onOpenContextTab("plan")}
                >
                  方案已更新 · {live.planNotice.done}/{live.planNotice.total}
                </button>
              ) : null}
              {live.compaction ? (
                <div className="self-start rounded-full bg-muted/60 px-3 py-1 text-2xs text-muted-foreground">
                  {live.compaction.kind === "summary"
                    ? "上下文已自动压缩"
                    : "较早的工具结果已压缩"}
                  {live.compaction.summarized
                    ? ` · 处理 ${live.compaction.summarized} 条`
                    : ""}
                </div>
              ) : null}
              {live.error ? (
                <div role="alert" className="tone-ember flex items-center gap-2 rounded-lg border px-3 py-2 text-xs">
                  <AlertTriangle className="h-4 w-4 shrink-0" />
                  <span className="min-w-0 flex-1">{live.error.text}</span>
                  <button
                    type="button"
                    aria-label="关闭错误提示"
                    className="rounded p-0.5 text-ember/70 transition-colors hover:bg-[color-mix(in_srgb,var(--ember)_12%,transparent)] hover:text-ember"
                    onClick={onDismissError}
                  >
                    <X className="h-3.5 w-3.5" />
                  </button>
                </div>
              ) : null}
            </MessageStream>
            <div ref={bottomRef} />
          </div>
        </div>
        {turnRail ? (
          <div className="absolute inset-y-0 left-1 flex w-11 md:left-[calc(10%-3.25rem)]">
            {turnRail}
          </div>
        ) : null}
        {showJumpBottom ? (
          <button
            type="button"
            className="absolute bottom-3 left-1/2 inline-flex -translate-x-1/2 items-center gap-1 rounded-full border border-border bg-card px-3 py-1 text-2xs text-muted-foreground shadow-sm hover:text-foreground"
            onClick={jumpToBottom}
          >
            <ArrowDown className="h-3 w-3" /> 回到底部
          </button>
        ) : null}
      </div>

      {/* 待审批/提问/方案确认时输入框整块让位给确认卡——交互发生在输入位置。 */}
      <div className="mx-auto w-[calc(100%-3.5rem)] px-4 pb-2 md:w-4/5">
        {approval ? (
          approval.kind === "question" && approval.question ? (
            <QuestionCard
              question={approval.question}
              busy={busy}
              onAnswer={(answer) => onApprove({ approved: true, answer })}
            />
          ) : approval.kind === "plan" ? (
            <PlanConfirmCard
              plan={approval.plan ?? []}
              summary={approval.planSummary}
              busy={busy}
              onConfirm={() => onApprove({ approved: true })}
              onRevise={(note) => onApprove({ approved: false, note })}
            />
          ) : (
            <ApprovalCard
              approval={approval}
              busy={busy}
              onApprove={(extra) => onApprove({ approved: true, ...extra })}
              onDeny={(note) => onApprove({ approved: false, note })}
            />
          )
        ) : (
          <ComposerDock
            text={text}
            onTextChange={setText}
            documents={documents}
            setDocuments={setDocuments}
            addFiles={addFiles}
            busy={busy}
            needsModel={needsModel}
            modelUnavailable={modelUnavailable}
            saving={isSavingSettings}
            settings={settings}
            reasoning={reasoning}
            usage={usageStat}
            contextLimit={contextLimit}
            editingMessage={editingMessage}
            onEditMessageChange={handleEditMessageChange}
            onSubmit={handleSubmit}
            onStop={onStop}
            onSend={handleEditSend}
            onSettingsSave={onSettingsChange}
            onModelSelect={handleModelSelect}
          />
        )}
      </div>
    </div>
  );
}
