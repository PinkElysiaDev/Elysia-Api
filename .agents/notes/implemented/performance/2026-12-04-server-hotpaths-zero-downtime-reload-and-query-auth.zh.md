# Agent Note: 服务端热路径与留存优化、零中断协议重载、`?key=` 鉴权收紧与 WebUI 渲染/轮询加固

Status: implemented

## Problem

全仓勘察发现协议 VM 之外仍有六处服务端、存储与前端薄弱点：

- 开启 `BodyOnErrorOnly` 后，成功请求在捕获期仍完整解析 JSON、脱敏并解码 base64 媒体资产，直到持久化末端才将四段正文全部丢弃。
- `usageRetention.sweepAssets` 在整个 `UsageAssets`、`os.ReadDir` 和孤儿文件 `Info()` 期间持有 `persistMu`，阻塞线上用量落盘；`PruneLogBatch` 每 500 行重扫一次全表，并逐行执行资产子查询与单条 `DELETE`。
- 手动协议重载（`POST /api/admin/protocols/reload` 与 `reloadProtocolRuntime`）在编译开始前就把 `protocolRuntimeReady` 置为 `false`，尽管旧 `RegistryView` 不可变，仍在整个重载窗口向线上流量返回 503。
- 四处边界隐患：`reclaimFreePages` 在 `incremental_vacuum` 零进展时以 10 ms 忙等循环；`summarizeHead` 在 `ctx` 取消后仍继续重试；`attachSessionStats` 不限定 `session_id` 全表扫 `agent_messages` 并静默吞错；`Server.routeSnapshot` 硬编码 `context.Background()`。
- `extractAccessToken` 在所有接口（含 `/api/admin/*`、`/mcp`、`/a2a`、`/api/agent/*`、OpenAI Chat、Responses、Anthropic）都接受 URL `?key=`，存在密钥泄入代理与访问日志风险。
- WebUI 侧 `useAgentStream` 每收到一个 SSE `text_delta`/`reasoning_delta` 就触发 React 更新并重跑全量 Markdown 解析，`useUsageLive` 在后台隐藏标签页仍每 2 s 轮询 `/api/admin/usage/seq`，且 `@typescript-eslint/no-explicit-any` 未启用。

## Decision

- **`BodyOnErrorOnly` 惰性捕获（`backend/server/usage.go`、`agent_runtime.go`）**：在 `usageBodyOptions` 快照 `bodyOnErrorOnly`，捕获期仅保留不可变原始字符串，跳过 JSON 解析、脱敏与 base64 媒体外置；`assetSink` 改在首次外置媒体时惰性初始化查找表。`prepareUsageWrite` 先判 `PersistEnabled`，成功请求直接清空原始正文与事件，失败或请求中途关闭策略时惰性补做脱敏与外置。
- **缩小 `sweepAssets` 持锁与 `PruneLogBatchWithState` 增量批删（`backend/server/usage_retention.go`、`backend/storage/log_maintenance.go`）**：将 `UsageAssets`、`os.ReadDir` 与孤儿 `ModTime` 检查移出 `persistMu`，仅在逐文件「`IsAssetReferenced` 核验 → unlink → `ForgetUnusedAsset`」最小临界区持锁。引入原子写序号（`usageWriteSeq`/`systemWriteSeq`），无并发写入时单轮多批清理跳过重复全表扫描，并将逐行资产子查询和逐行 `DELETE` 合并为单批 `IN (...)` 查询。
- **零中断手动重载（`backend/server/protocol_runtime.go`）**：`loadProtocolRuntime` 与 `reloadProtocolRuntime` 统一串行于 `protocolStartupMu`，已有健康视图时不再预先置未就绪，待新视图原子发布后再失效路由缓存；仅在重载失败且不再存在含全部必选预置的健康视图时才置未就绪。
- **四处边界修复与测试轮询清理**：`reclaimFreePages` 连续 3 轮零进展即置 `CheckpointBlocked` 退出等待；`summarizeHead` 遇 `ctx.Err() != nil` 立即停止重试；`attachSessionStats` 按 `session_id IN (...)` 分块查询并向上返回错误；`routeSnapshot` 与 `routing.Cache.Load` 透传请求 `ctx` 并用 `singleflight.DoChan` 响应单个调用方取消且不误伤并发等待者；非性能服务端测试的 `time.Sleep` 轮询统一换为支持 `t.Context()` 的 `waitUntil`。
- **收紧 `?key=` 查询参数鉴权（`backend/server/http.go`、`gateway_core.go`）**：从通用 `extractAccessToken` 移除 `c.Query("key")`；新增 `extractGatewayAccessToken` / `gatewayQueryAuthParam`，仅允许 Gemini 族路由（`?key=`）及协议 Spec 显式声明 `auth.location == "query"` 的自定义网关操作使用查询参数鉴权。
- **代码格式门禁与 WebUI 加固**：独立纯排版提交用 `gofmt` 排齐 18 个存量 Go 文件并在 `.github/workflows/protocol.yml` 增加 `gofmt -l` 门禁；`useAgentStream` 按 `requestAnimationFrame`（隐藏页 50 ms 兜底）合并增量并保证在非增量/终态/切会话前同步 flush；`useUsageLive` 监听 `document.visibilityState` 隐藏停轮、可见即刷；开启 `@typescript-eslint/no-explicit-any: error`；补充管理 CRUD 无障碍、隐藏停轮与帧合并 Playwright 用例。

## Measurements

Windows 11、Go 1.27.2：

| 微基准 / 验证项 | 改前 | 改后 | 变化 |
| --- | ---: | ---: | ---: |
| `BenchmarkBodyOnErrorOnlySuccessCapture`（192 KiB 含图负载） | 428.1 µs / 1,103.5 KB / 168 allocs | 321.3 ns / 1.15 KB / 1 alloc | **CPU 与字节 −99.9%** |
| `BenchmarkPruneLogBatchMultiBatch`（3,000 → 500 行） | 55.07 ms / 2,997 KB / 90.4k allocs | 12.03 ms / 496 KB / 10.7k allocs | **4.58× 加速（−78.2%）** |
| `TestManualProtocolReloadZeroDowntime`（重载期探针） | 453 / 455 次未就绪 | 0 / N 次未就绪 | **零 503 窗口** |

## Alternatives considered

**将 12 个 Prism 语法包从 `chat-panel` 动态拆分。** 实测后放弃：12 个语法包压缩后合计仅 30.6 KB（gzip 约 10 KB），且位于本就只在打开助手页时按需加载的路由 chunk 内；强拆存在语法依赖与首次渲染闪烁并增加 12 个微请求，收益不抵代价。

## Consequences

`BodyOnErrorOnly` 下成功请求几乎不再承担正文清洗与媒体解码开销；日志留存清理提速 4.6× 且目录扫描不再阻塞线上落盘；手动协议重载实现零 503 窗口；`?key=` 凭证严格收口至 Gemini 与显式 query 鉴权规范；CI 同时锁死 Go `gofmt` 对齐与 WebUI 零 `any`。
