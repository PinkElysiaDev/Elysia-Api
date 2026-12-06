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

续接在转换之前、请求还是客户端原样时取走父历史摘要（`takeParentDigest`），不保留任何节点：引擎约定调用方在转换之后不再读取被接管的输入，转换也确实可能就地改写它。只有路由在响应方向上声明了续接恢复时才计算这份摘要，因为它要遍历并对历史内容做哈希。模型组只有一个候选、不需要恢复且不涉及缓存合成时授予 `WithOwnedInput()`（`ownsConversionInput`）。

`tightenSetupGC` 只从 `initializeProtocolRuntime` 调用（2026-12-01 起 `New` 不再调用它，预算改为 40 / 48 MiB，见[启动 GC 预算](../performance/2026-11-30-startup-gc-budget-and-conversion-memo.zh.md)）。A2A 流 goroutine 改为通过 `logging.Error()` 报告 panic。

候选以 API key 的 16 字节摘要（`credentialDigest`，取其 SHA-256 的前 16 字节）而非 key 本身为键。两个转换缓存都以 1024 条为上限，沿用计划缓存已有的重置方式：表满之后，下一次插入从只含新条目的新表开始。`shortTokenHashCache` 改为互斥锁保护的表，上限 4096 条，满了整表丢弃。键仍是原始 token，因为这个缓存存在的意义就是省掉每请求一次 SHA-256。

### 有意保持不变

- 畸形 JSON 的错误文本（`invalid_input at /: invalid JSON value`）保持不变，记为已知的行为变化。
- SQLite 日志库的页缓存保持读 1 MiB、写 2 MiB（`backend/storage/log_store.go` 中的 `cache_size(-1024)` 与 `cache_size(-2048)`）。在一个 1.41 GiB、1,000,000 行的日志库上实测：用量查询相对 8 MiB 的变化为 0–18%（绝对值 1.5–4 ms），没有一项翻倍，因此不作调整。
- 审计报告称被移除的入口错误信封校验是一场虚惊：`EncodeResponseValue` 本来就会拒绝违反契约的信封（`emit input absent`、`wire document does not match its declared schema`），所以没有新增代码。

## Testing

- `TestGatewaySingleCandidateKeepsClientRequest` 覆盖 chat 与 Anthropic 入口，上游分别为同协议与跨协议。它要求响应 `model` 是所请求的模型组，用量记录的 `systemStructure.before` 是客户端的结构。
- `TestGatewaySingleCandidateConversionOwnsRequest` 锁定授予条件：带内容、启用客户端续接载波的单候选请求仍接管输入；需要恢复、要做缓存合成或存在多个候选时不接管。
- `TestGatewayContinuationParentIsTheClientHistory` 走真实网关请求（Anthropic 入口、Gemini 上游、带签名的思考块），打开响应里的续接信封，要求 `Parent` 等于客户端原始历史的摘要；把 `takeParentDigest` 改成空操作时它以 `continuation parent = ""` 失败。
- `TestSetupGCTighteningStaysOutsideServingHandlers` 解析包内每个非测试文件，要求 `tightenSetupGC` 的调用者恰好是 `initializeProtocolRuntime`：一个 `internal/architecture` 风格的源码守卫。
- `TestA2AStreamPanicIsLoggedAtDefaultLevel` 使用事件迭代器会 panic 的 handler，要求默认级别下有报告，且客户端收到 `-32603`。
- `TestShutdownFlushesQueuedUsage` 跨多个批次排入 300 条记录，要求关停时全部落库。

每一条都先在未修复的代码上确认会失败；请求测试的失败信息是 `response model = "upstream-model"`。哪些测试该补，由 [DSL 3 后续范围](../process/2026-11-30-dsl3-followup-scope.zh.md)定调。

## Alternatives considered

**恢复每次转换前对每个候选的 `Clone()`。** 否决：它把重写已经去掉的一次热路径分配又加了回来。

**转换前保留父节点切片，持有期间不授予 `WithOwnedInput()`。** 这是本 note 的第一版实现（`prepareParentNodesSlice` 与 `retainsParentNodes`），2026-12-06 否决。带内容的请求都会持有该切片，于是所有单候选请求都退回「重新做语义检查并复制输入」的路径。冻结夹具实测，五个同协议场景的吞吐比 PR #101 合入版本低 39%–58%，每请求 CPU 最高到 3.4 倍。进程内基准只量转换本身，跨协议场景的损失又被后续几轮的引擎优化抵消，所以连续几个阶段都没有暴露。

**需要时再从客户端原始正文重新解码来算摘要。** 没做：重新解码要带上会触发路由与候选收集的 scope 解析回调，摘要与首次解码不一致的风险大于它省下的哈希。大内容请求上的这份代价仍然存在，见 Consequences。

**保留管理 handler 中的 `tightenSetupGC`，只放宽参数。** 否决：无论如何放宽，都会提高在途流量的 GC 频率。

**对 `shortTokenHashCache` 的键做 hash。** 否决：这会让缓存失去意义，因为 hash 本身就是被缓存的那份工作。

## Consequences

别名、结构诊断和续接父节点摘要重新描述客户端的请求。管理端保存不再拖慢推理，A2A 流的 panic 在默认日志级别可见。每次候选查询多付出几纳秒的 hash 计算，明文 provider key 也不再长期留在 map 键里。同一代际内经历多次发布之后，转换缓存会重建而不再无限增长；重建很便宜（`makeGatewayCandidate`）。`shortTokenHashCache` 仍以原始 token 为键，最多 4096 个，写满时丢掉全部历史。

单候选请求重新被原地接管。2026-12-06 用冻结夹具对比 PR #101 合入版本，各五轮，带 `*` 的变化其 95% 区间包含 0：八个场景的吞吐差在 −13.8%* 到 +0.3%* 之间，同协议流式 CPU −14.8%*，图片 CPU +30.6%。代价是声明了响应续接恢复的路由上，每个请求都要对历史内容做一次哈希：小请求上量不出差别，2 MiB 图片每请求约 0.7–0.8 ms（关掉摘要的对照二进制回到合入版本的水平），256 KiB 历史每请求多分配约 0.42 MiB（+28%）。

同一轮测量里峰值工作集比合入版本高 27%–52%，与就地采用无关：逐提交二分中 `98839829` 的峰值与合入版本相同（129 对 131 MiB），去掉管理接口里的 `tightenSetupGC` 之后才升到 165–168 MiB。冻结夹具在负载之前经管理接口灌入模型源、模型组和绑定，合入版本因此被强制回收过；分支要等负载期间的第一次自然 GC，高水位更高。峰值不随窗口内的请求数变化（4,096 个请求的短文本与 256 个请求的历史都在 185 MiB 左右），所以这是管理操作之后、下一次自然 GC 之前的高水位，而不是随请求增长的留存；静置存活堆这一轮没有重测。

本 note 曾记录一项未决观察：以 Gemini 为后端时，Agent 默认的会话设置会被以 `invalid thinking level` 拒绝。2026-12-01 已解决，见[预置包的两处长期缺陷](2026-11-30-preset-thinking-and-system-guard.zh.md)与[Agent 思考三态](../feature/2026-11-30-agent-thinking-tri-state.zh.md)。
