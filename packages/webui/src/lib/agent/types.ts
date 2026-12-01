/** 协议 Agent 的前端类型（与后端 backend/agent 包及 /api/admin/agent/* 对齐）。 */

import type { PackageMigration } from "@/lib/protocol-v2";

export type AgentSessionMode = "create" | "edit";
export type AgentSessionStatus = "idle" | "running" | "waiting_approval";
export type AgentPermission = "ask" | "always" | "never";
export type AgentThinkingEffort =
  "low" | "medium" | "high" | "xhigh" | "max" | "adaptive";

/** 可按需查看的任务资料；工具调用详情留在对话中。 */
export type AgentContextTab = "plan" | "draft";

export interface AgentSettings {
  modelSourceId: string;
  modelName: string;
  /** null = 不指定：请求不带推理意图，由协议取模型的默认档位。 */
  thinkingEnabled: boolean | null;
  /** 旧会话可能存着空串，语义等同于 medium（各协议都这样映射）。 */
  thinkingEffort?: AgentThinkingEffort | "";
  /** 单轮工具循环的模型调用上限;0=默认(30)。 */
  maxModelCalls?: number;
  /** 计划模式：先产出方案，用户确认后才放行修改与出站。 */
  planMode?: boolean;
  allowLiveTest?: AgentPermission;
  allowSave?: AgentPermission;
  /** 删除类工具单独一档：不可逆操作即便放行保存也默认逐次确认。 */
  allowDelete?: AgentPermission;
  testBaseUrl?: string;
  testApiKeySet?: boolean;
}

export interface AgentToolCall {
  id?: string;
  type: string;
  name?: string;
  arguments?: unknown;
  arguments_text?: string;
}

export interface AgentPlanStep {
  title: string;
  status: "pending" | "in_progress" | "done";
}

export interface AgentSession {
  id: string;
  title: string;
  mode: AgentSessionMode;
  protocolId?: string;
  seedConfig?: unknown;
  draftConfig?: unknown;
  /** Exact draft JSON; editing must not round long JSON numbers through Number. */
  definitionJSON?: string;
  restoreJSON?: string;
  /** 草稿还原点：最近一轮修改前的副本（单槽覆盖，每轮更新）。 */
  draftRestore?: unknown;
  plan?: AgentPlanStep[];
  settings: AgentSettings;
  status: AgentSessionStatus;
  pendingAction?: AgentPendingAction | null;
  /** 工作方案的分析摘要（已做工作的结论归纳，与步骤清单分离）。 */
  planSummary?: string;
  /** 列表视图才有：用户消息条数与累计 token。 */
  userTurns?: number;
  totalTokens?: number;
  createdAt: string;
  updatedAt: string;
}

export interface AgentAskOption {
  label: string;
  description?: string;
}

export interface AgentAskQuestion {
  callId: string;
  question: string;
  options?: AgentAskOption[];
  allowCustom?: boolean;
}

export interface AgentPendingAction {
  kind?: "approval" | "question" | "plan" | "";
  calls: AgentToolCall[];
  reason?: string;
  question?: AgentAskQuestion;
  plan?: AgentPlanStep[];
  /** plan 型：方案的分析摘要（已做工作的结论归纳）。 */
  planSummary?: string;
}

export type AgentMessageRole =
  "user" | "assistant" | "tool_result" | "approval" | "system";

export interface AgentDocument {
  name?: string;
  mime?: string;
  text?: string;
  dataUrl?: string;
}

/** 是否为可预览的图片附件（与后端 renderAgentDocument 的 image/* 判定一致；
 *  同时带 text 的文档后端按文本材料发给模型，前端同样不当图片渲染）。 */
export function isImageDocument(doc: AgentDocument): boolean {
  return !doc.text && !!doc.dataUrl && (doc.mime ?? "").startsWith("image/");
}

export interface AgentUserContent {
  text?: string;
  documents?: AgentDocument[];
}

export interface AgentAssistantContent {
	/** Interrupted output is retained for display and excluded from model replay. */
	incomplete?: boolean;
	/** Ordered semantic nodes, retained verbatim by persistence. */
	content?: unknown[];
  text?: string;
  reasoning?: string;
  toolCalls?: AgentToolCall[];
}

export interface AgentToolResultContent {
  callId: string;
  name: string;
  input?: unknown;
  ok: boolean;
  summary?: string;
  data?: unknown;
  durationMs?: number;
}

export interface AgentApprovalContent {
  decision: "approved" | "denied";
  names: string[];
  note?: string;
}

export interface AgentSystemContent {
  text: string;
  kind?: string;
}

export interface AgentUsage {
	input?: AgentCounter;
	output?: AgentCounter;
	total?: AgentCounter;
	cacheRead?: AgentCounter;
	cacheCreation?: AgentCounter;
	details?: Record<string, AgentCounter>;
	/** Historical persisted counters; new calls use the semantic fields above. */
  input_tokens?: number;
  output_tokens?: number;
  total_tokens?: number;
  reasoning_tokens?: number;
  cached_input_tokens?: number;
  cache_creation_input_tokens?: number;
}

/** A present counter retains explicit zero and observed/inferred provenance. */
export interface AgentCounter {
  count: number;
  origin: "observed" | "inferred";
}

export interface AgentMessage {
  seq: number;
  role: AgentMessageRole;
  content: unknown;
  model?: string;
  usage?: AgentUsage;
  createdAt: string;
}

export interface AgentSessionDetail {
  session: AgentSession;
  messages: AgentMessage[];
}

/** SSE 事件（与后端 agent.Event 对齐；未列的镜像字段前端不读，仅保持协议形状）。 */
export interface AgentStreamEvent {
  type:
    | "status"
    | "text_delta"
    | "reasoning_delta"
    | "tool_call"
    | "tool_progress"
    | "tool_result"
    | "context_updated"
    | "context_compacted"
    | "draft_updated"
    | "plan_updated"
    | "approval_required"
    | "message"
    | "turn_done"
    | "error";
  text?: string;
  retryable?: boolean;
  /** 机器可读原因码（如 model_tools_disabled），服务端就绪度拒绝时携带。 */
  reasonCode?: string;
  delta?: string;
  callId?: string;
  name?: string;
  input?: unknown;
  result?: AgentToolResultContent;
  draft?: unknown;
  plan?: AgentPlanStep[];
  planSummary?: string;
  approval?: AgentPendingAction;
  message?: AgentMessage;
  usage?: AgentUsage;
  model?: string;
  durationMs?: number;
  rounds?: number;
  elapsedMs?: number;
  context?: AgentContextUsage;
  compaction?: AgentCompaction;
}

export interface AgentContextUsage {
  inputTokens: number;
  windowTokens: number;
  ratio: number;
}

export interface AgentCompaction {
  kind: "micro" | "summary";
  summarized: number;
  kept: number;
  beforeTokens?: number;
  afterTokens?: number;
}

export interface AgentTurnUsage {
  inputTokens?: number;
  outputTokens?: number;
  totalTokens?: number;
  cachedInputTokens?: number;
  cacheCreationTokens?: number;
}

/** 工具名 → 工作过程里的中文动作名。门控工具用审批卡能看懂的完整说法。 */
export const AGENT_TOOL_LABELS: Record<string, string> = {
  elysia_cli: "执行 elysia 命令",
  update_protocol_draft: "更新协议草稿",
  preview_request: "预览请求",
  test_upstream: "向真实上游发送测试请求",
  test_model_list: "向真实上游请求模型列表",
  save_protocol: "把当前草稿保存为正式协议",
  read_protocol: "读取协议",
  list_sources: "列出模型源",
  list_model_groups: "列出模型组",
  query_usage_stats: "查询用量汇总",
  query_usage_trend: "查询用量趋势",
  query_usage_logs: "查询调用日志",
  get_usage_log_detail: "查看日志详情",
  query_system_logs: "查询系统日志",
  create_model_source: "创建模型源",
  update_model_source: "修改模型源",
  delete_model_source: "删除模型源",
  create_model_group: "创建模型组",
  update_model_group: "修改模型组",
  delete_model_group: "删除模型组",
  list_models: "查询模型列表",
  update_model: "修改模型",
  delete_model: "删除模型",
  list_api_keys: "列出 API Key",
  create_api_key: "创建 API Key",
  update_api_key: "修改 API Key",
  delete_api_key: "删除 API Key",
  refresh_model_source: "从上游拉取模型列表",
  update_outbound_policy: "更新出站策略",
  update_plan: "更新方案",
  update_title: "更新会话标题",
  ask_user: "向你提问",
};

export function agentToolLabel(name: string): string {
  return AGENT_TOOL_LABELS[name] ?? name;
}

/** elysia_cli 调用的命令行（工具行 `$ 命令` 回显；流式 live 卡与历史回放共用）。
 *  input 可能缺省：后端 input 是 omitempty，且旧版本落库的 tool_result
 *  没有该字段——保持 unknown 入参 + 可选链。 */
export function cliCommandOf(
  name: string | undefined,
  input: unknown,
): string | undefined {
  if (name !== "elysia_cli") return undefined;
  const parsed = input as { command?: unknown } | null | undefined;
  return typeof parsed?.command === "string" ? parsed.command : undefined;
}

/** `elysia protocol draft` 的迁移回执（工具行「已迁移」标记）：结果数据带非空
 *  migration 对象，即这份草稿由 schema 4 迁移而来；null 或缺省返回 undefined。
 *  批量 CLI 把逐命令的结构化数据渲染进 output 文本，每条命令的结果独占一行 JSON，
 *  同样识别——只有 draft 的结果带 valid 字段，read 返回的已迁移草稿不算。 */
export function draftMigrationOf(
  result: unknown,
): PackageMigration | undefined {
  const migrationOf = (
    value: Record<string, unknown>,
  ): PackageMigration | undefined => {
    const migration = value.migration;
    return typeof migration === "object" && migration != null && !Array.isArray(migration)
      ? (migration as PackageMigration)
      : undefined;
  };
  if (typeof result !== "object" || result == null || Array.isArray(result)) {
    return undefined;
  }
  const data = result as Record<string, unknown>;
  const direct = migrationOf(data);
  if (direct) return direct;
  if (typeof data.output !== "string") return undefined;
  for (const line of data.output.split("\n")) {
    if (!line.startsWith("{")) continue;
    let parsed: unknown;
    try {
      parsed = JSON.parse(line);
    } catch {
      continue;
    }
    if (
      typeof parsed === "object" && parsed != null && !Array.isArray(parsed) &&
      "valid" in parsed
    ) {
      const migration = migrationOf(parsed as Record<string, unknown>);
      if (migration) return migration;
    }
  }
  return undefined;
}

/** Normalize current and historical usage without treating missing counters as zero. */
export function agentUsageToTurn(u: AgentUsage): AgentTurnUsage {
  const input = u.input?.count ?? u.input_tokens;
  const output = u.output?.count ?? u.output_tokens;
  return {
    inputTokens: input,
    outputTokens: output,
    totalTokens: u.total?.count ?? u.total_tokens ??
      (input !== undefined && output !== undefined ? input + output : undefined),
    cachedInputTokens: u.cacheRead?.count ?? u.cached_input_tokens,
    cacheCreationTokens: u.cacheCreation?.count ?? u.cache_creation_input_tokens,
  };
}
