# Agent Note: PR #101 与后续分支多批次加固（协议原生编解码器、跨协议转换、安全隔离与差分防线）

Status: implemented

## Problem

基于 `fix/dsl3-followup-2026-11-30` 对 PR #101（DSL 3 与原生编解码器快路径）及其后续修复提交做全仓逐层审计后，确认了 30 类跨协议、存储、鉴权、Agent、WebUI 与构建链路的遗留问题（`ISS-01`–`ISS-30`），核心集中于以下几类：

- **P0 协议安全与隔离**：原生 AOT/运行时扁平编解码器存在跨协议包绑定错误、非法控制字符 JSON 放行、跨 Scope 重放跳过边界校验、自定义协议误命中快路径以及同协议请求 `DefaultIncludeUsage` 漏注入。
- **P0 存储/关停/前端阻断**：SQLite 日志与业务库在优雅关停、WebUI 三态思考开关语义（`null`/省略/`false`）与 Docker 入口信号处理（`wait` 遭 trap 中断提前退出 143）存在数据与可用性缺陷。
- **真实渠道 4×4 转换闭环**：Gemini 缺少续传载体声明导致 Responses → Gemini 续传失败；Anthropic 空思考块与工具多轮转换异常；跨协议上游错误体字段缺失映射；SSE 流式响应返回上游模型 ID 而非客户端请求的模型组别名。
- **原生编解码器与 VM 契约/限额/状态漂移**：OpenAI Chat 与 Anthropic 原生编解码器在 `stop_reason`、`usage.Details`、`developer` 角色、重复 null 键、节点/深度计量与流式重放状态同步上偏离 VM；`finalCheck` 空跳过可被 `\uXXXX` 绕过，多载体续传提取依赖共享字节码表，`CheckRoute` 快路径漏检能力与限额；`wire_contract` 编译期守卫短路了严格 VM 错误语义。
- **服务端鉴权、出站安全、缓存与并发**：`panel_access_token` Cookie 遮蔽网关 `?key=` 鉴权；自定义 query-auth 协议访问 `/_jobs/` 401；取消上下文在 `agentRemoteAuth` 误报 401；`serveModelCatalog` 未按 `AllowedGroups` 过滤；出站 `generate` 允许重定向可能跨源泄密；动态收紧 `deniedIpRanges` 不关闭既有空闲连接且 `IsDeniedIP` 漏拦 `::/96` 与 `::ffff:0:0:0/96`；`GetDBEncryptionKey` 冷启动竞态与切片共享；`gatewayCandidateCache` 留存明文 key 且 `snapshot == nil` 空指针；续传统计刷新窗口漏计/惊群，`PruneLogBatchWithState` 事务提交前改写 `*state`；`ReplaceSourceModels` 未级联清理组引用与模型绑定；WebSocket 多响应共享 `assetSink`、`affinityCache` 无界、时钟回拨与 A2A `singleflight` 取消传播。
- **Agent/WebUI/审计/构建文档**：`emitTerminal` 阻塞期取消丢终态、`ResumeApproval` 锁前校验旧工具、`maybeSummarize` 吞取消、`MaskSecretInputs` 漏脱敏嵌套数组/对象；`ProtocolV2Editor` 异步到达的 `draft.hash` 未同步导致 `If-Match` 409、旧草稿表单未禁用、隐藏标签页轮询未停、`useAgentStream` 出错/静默 EOF 残留 `toolCards`；`conversion.mjs` `onExchange` 签名不匹配导致失败展开漏采网关证据、`regressions.mjs` 仍断言旧规则 ID 且 `protocol-audit` 单测未接入 CI；发版脚本版本前缀、`-trimpath`、`$BUILDPLATFORM`、Windows `npm` 与三份文档漂移。

## Decision

按 7 个顺序批次拆分 30+ 原子提交依次收口，并在所有改动中贯彻统一代码风格约束（提取复用、消除冗余兜底、常量置顶、单一职责拆分）：

1. **P0 安全与协议快路径（批次 1）**：收紧原生编解码器准入不变量、严格拒绝控制字符 JSON、修复跨 Scope 重放与 `DefaultIncludeUsage`，消除自定义协议误命中。
2. **P0 存储/停机/WebUI（批次 2）**：修复 Docker entrypoint `while` 循环 `wait` 优雅排空、三态思考开关与存储/并发阻断缺陷。
3. **真实渠道 4×4 转换（批次 3）**：按决策为 Gemini 新增 `thoughtSignature` 续传载体并重新生成编解码器；修复 Anthropic 空思考工具多轮、4×4 跨协议错误体映射及 SSE 流式客户端模型别名（含同协议 O(1) 零解析替换）。
4. **原生契约/限额/守卫与 VM 对齐（批次 4）**：逐项对齐 OpenAI Chat/Anthropic 原生契约与 `valueTokenMeter` 节点/深度计量；同步流式重放状态与 `nativeWhen` 门控；改用编译期 AST 扫描 `extractContinuationMarkerFromPlan`、收紧 `finalCheck` Unicode 转义与 `CheckRoute` 快路径；收紧 `wire_contract` 守卫并给内置包剩余 4 处 `all` 补齐守卫。
5. **服务端鉴权、出站、缓存与存储并发（批次 5）**：隔离 `extractGatewayAccessToken` 与面板 Cookie、覆盖 `/_jobs/` 自定义查询鉴权、统一取消短路、在 `serveModelCatalog` 过滤 `AllowedGroups`（保持 `agent-key` 访问推理路由返回 401）；对所有操作禁用出站重定向，用弱引用注册表 + 代际号在 `SetDeniedIPRanges` 立即 `CloseIdleConnections()`，解包拦截 `::/96` 与 `::ffff:0:0:0/96`；串行化并克隆 `GetDBEncryptionKey`、擦除 `cachedCandidate` 明文 key 与 `RegistryView`、流式计算续传父摘要并按 `continuationHistory` 跨候选复用；以 `continuationFlushMu` + CAS 保证 `ContinuationStats` 严格单调，后置提交 `PruneLogBatchWithState` 状态并级联 `ReplaceSourceModels`；隔离 WebSocket `assetSink`、按决策为 `affinityCache` 设置宽松上限 `131072`、修复时钟回拨/任务模型 ID/A2A `DoChan` 取消隔离与非 debug 日志 `request_id` 透传。
6. **Agent/WebUI/审计/构建文档（批次 6）**：加固 `emitTerminal`/`ResumeApproval`/`maybeSummarize`/嵌套 `maskAllStringLeaves`；提取 `useIsPageVisible()` 统一门控隐藏页轮询，修复 `ProtocolV2Editor` 异步 `draftHash` 同步、旧草稿只读禁用、`copyPreset` 错误提示与 `useAgentStream` 清理；修复 `conversion.mjs` `onExchange`、对齐 `regressions.mjs`/`suite.mjs` 至 DSL 3 并接入 `.github/workflows/protocol.yml`；统一 `release.yml`/`build-standalone.mjs`/`Dockerfile`/`publish-npm-binaries.mjs` 与部署/开发/存储文档。
7. **长效差分防线（批次 7）**：新增 `CloneWithoutNativeCodec()` 与 `backend/protocol/builtin/native_vm_parity_test.go`，常驻对比 4 预置、未改/已改克隆与扁平自定义协议在 Native vs Forced VM 下的语义输出、线输出、错误类、资源限额与流式行为，并同步 `scripts/source-snapshot.json`。

## Testing

全量门禁覆盖：
- `gofmt -l backend` 为空、`go vet ./...`、`./internal/architecture`、`TestNativeCodecsAreUpToDate` 与 3 项代码生成器 `--check`；
- 全量常规 Go 单测（`./protocol/...`、`./storage/...`、`./agent/...`、`./config/...`、`./relay/...`、`./logging/...`、`./internal/...`、`./server/...`）与 `-race -shuffle=on` 及 `node scripts/verify-protocol.mjs race`；
- 全量脚本单测（`source-snapshot`、`verification`、`sdk-audit`、`protocol-audit` 227 项）；
- WebUI `eslint --max-warnings 0`、`tsc --noEmit`、`npm run build:webui` 与 `node scripts/test-protocol-e2e.mjs --all-specs`。

## Alternatives considered

- **Gemini 续传采用拒绝而非新增载体**：用户明确选择新增 `thoughtSignature` 续传载体以保持 4×4 转换完整。
- **`affinityCache` 不设上限**：用户选择保留上限但放宽至较大值（`131072`），兼顾大流量命中率与内存有界性。
- **`agent-key` 访问推理路由改返回 403**：遵循默认建议保持现有 `401 Unauthorized` 契约，避免破坏既有的 `TestAuthDomainsAreIsolated` 行为。

## Consequences

Native 快路径与 VM 的长期语义漂移风险被常驻差分测试锁住；服务端鉴权、出站 SSRF/重定向、加密密钥缓存与存储批刷均达到 `-race` 零竞争；4×4 转换链路的已知缺陷、WebUI 异步草稿冲突与隐藏页轮询、以及 CI 审计覆盖缺口全部闭环。
