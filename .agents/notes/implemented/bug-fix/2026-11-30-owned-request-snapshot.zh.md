# Agent Note: 单候选网关请求的对象别名

Status: implemented

## Problem

交付[编译期融合协议对](../architecture/2026-11-25-fused-pair-executor.zh.md)的 PR #101（合并提交 `b5ff1778`）引入了 `WithOwnedInput()`。模型组恰好只有一个候选、且既不需要续接恢复也不需要缓存合成时，`backend/server/gateway_core.go` 中的 `prepareGatewayCandidate` 允许转换原地接管客户端已解码的请求对象，随后转换把上游模型标识写入 `projected.Model`。服务器在转换之后仍从 `plan.request` 读取四项面向客户端的事实：响应模型别名（`responsePlan()`）、用量记录的 `systemStructure.before`、续接父节点以及候选记录。结果，非流式 chat-completions 与 anthropic-messages 客户端拿到的响应 `model` 是上游模型名而不是所请求的模型组（2026-11-29 的 96 个冒烟场景中有 17 个），用量结构诊断的 “before” 与 “after” 相同，续接父节点摘要取自被改写后的内容。

同一 PR 还带来三处缺陷：

- `tightenSetupGC` 把 GOGC 降到 10，为整个进程设置 24 MiB 软内存上限，并在退出时调用 `debug.FreeOSMemory()`。九处线上调用点用它包裹自己——管理 handler `adminUpsertSource`、`adminUpsertGroup`、`adminUpsertToken`、`adminProtocolBindings`、`adminSaveProtocolBinding`、`adminProtocolDrafts`、`adminProtocolSchemaV2`、`adminProtocolRevision`，加上 `verifyConversionBindings`——协议刷新还会执行 `runtime.GC()`。保存源、模型组或令牌，甚至只是列出绑定，都会拖慢所有在途网关请求。
- A2A 流 goroutine 通过 `zerolog.Ctx(ctx)` 记录 panic，而它只在 debug 级别才有值，默认级别下这份报告被直接丢弃。
- 转换快照中按发布划分的候选缓存与 context hash 缓存在整个代际内持续增长，map 键里带着明文的 provider API key；`shortTokenHashCache`（以原始 token 为键的 `sync.Map`）从不驱逐。

## Decision

`gatewayPlan` 在 `prepareGatewayRequest` 中、任何候选准备之前保存 `clientModel` 与 `clientStructure` 快照。转换之后的一切只读这份快照：响应别名（`responsePlan()`）、用量记录的 `systemStructure.before`、候选记录以及会话适配器，覆盖 HTTP、WebSocket 与记录三条路径。

续接在转换之前取得父节点切片（`prepareParentNodesSlice`）。只有当模型组只有一个候选、该切片未被保留（`retainsParentNodes()`）、不需要恢复且不涉及缓存合成时，才授予 `WithOwnedInput()`；历史仍在持有期间，转换拿到的是一份不得改写的请求。

`tightenSetupGC` 只从 `initializeProtocolRuntime` 调用（2026-12-01 起 `New` 不再调用它，预算改为 40 / 48 MiB，见[启动 GC 预算](../performance/2026-11-30-startup-gc-budget-and-conversion-memo.zh.md)）。A2A 流 goroutine 改为通过 `logging.Error()` 报告 panic。

候选以 API key 的 16 字节摘要（`credentialDigest`，取其 SHA-256 的前 16 字节）而非 key 本身为键。两个转换缓存都以 1024 条为上限，沿用计划缓存已有的重置方式：表满之后，下一次插入从只含新条目的新表开始。`shortTokenHashCache` 改为互斥锁保护的表，上限 4096 条，满了整表丢弃。键仍是原始 token，因为这个缓存存在的意义就是省掉每请求一次 SHA-256。

### 有意保持不变

- 畸形 JSON 的错误文本（`invalid_input at /: invalid JSON value`）保持不变，记为已知的行为变化。
- SQLite 日志库的页缓存保持读 1 MiB、写 2 MiB（`backend/storage/log_store.go` 中的 `cache_size(-1024)` 与 `cache_size(-2048)`）。在一个 1.41 GiB、1,000,000 行的日志库上实测：用量查询相对 8 MiB 的变化为 0–18%（绝对值 1.5–4 ms），没有一项翻倍，因此不作调整。
- 审计报告称被移除的入口错误信封校验是一场虚惊：`EncodeResponseValue` 本来就会拒绝违反契约的信封（`emit input absent`、`wire document does not match its declared schema`），所以没有新增代码。

## Testing

- `TestGatewaySingleCandidateKeepsClientRequest` 覆盖 chat 与 Anthropic 入口，上游分别为同协议与跨协议。它要求响应 `model` 是所请求的模型组，用量记录的 `systemStructure.before` 是客户端的结构。
- `TestSetupGCTighteningStaysOutsideServingHandlers` 解析包内每个非测试文件，要求 `tightenSetupGC` 的调用者恰好是 `initializeProtocolRuntime`：一个 `internal/architecture` 风格的源码守卫。
- `TestA2AStreamPanicIsLoggedAtDefaultLevel` 使用事件迭代器会 panic 的 handler，要求默认级别下有报告，且客户端收到 `-32603`。
- `TestShutdownFlushesQueuedUsage` 跨多个批次排入 300 条记录，要求关停时全部落库。

每一条都先在未修复的代码上确认会失败；请求测试的失败信息是 `response model = "upstream-model"`。哪些测试该补，由 [DSL 3 后续范围](../process/2026-11-30-dsl3-followup-scope.zh.md)定调。

## Alternatives considered

**恢复每次转换前对每个候选的 `Clone()`。** 否决：它把重写已经去掉的一次热路径分配又加了回来。

**保留管理 handler 中的 `tightenSetupGC`，只放宽参数。** 否决：无论如何放宽，都会提高在途流量的 GC 频率。

**对 `shortTokenHashCache` 的键做 hash。** 否决：这会让缓存失去意义，因为 hash 本身就是被缓存的那份工作。

## Consequences

别名、结构诊断和续接父节点摘要重新描述客户端的请求。管理端保存不再拖慢推理，A2A 流的 panic 在默认日志级别可见。每次候选查询多付出几纳秒的 hash 计算，明文 provider key 也不再长期留在 map 键里。同一代际内经历多次发布之后，转换缓存会重建而不再无限增长；重建很便宜（`makeGatewayCandidate`）。`shortTokenHashCache` 仍以原始 token 为键，最多 4096 个，写满时丢掉全部历史。

本 note 曾记录一项未决观察：以 Gemini 为后端时，Agent 默认的会话设置会被以 `invalid thinking level` 拒绝。2026-12-01 已解决，见[预置包的两处长期缺陷](2026-11-30-preset-thinking-and-system-guard.zh.md)与[Agent 思考三态](../feature/2026-11-30-agent-thinking-tri-state.zh.md)。
