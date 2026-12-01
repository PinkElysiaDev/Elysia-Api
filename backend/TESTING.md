# Go 后端测试

使用 Go 1.27.2 或更新版本。日常命令在**仓库根目录**运行，避免裸 `go test ./...` 按机器默认并发同时构建和运行重型夹具：

```sh
# 快速层：除 server 外的全部 Go 包，包含现有 fuzz 种子。
npm run test:protocol -- --suite=fast

# 完整普通层：全部包和全部 server 测试，包含现有 fuzz 种子。
npm run test:protocol -- --suite=all

# 完整 race 层：按包及 server 互斥分片分别保留证据；不再使用单个 65 分钟进程。
npm run test:protocol -- --suite=all --race
# CI 的等价入口：node scripts/verify-protocol.mjs race

# 原有定向层保持不变；不传 suite 时仍默认 conversion，而非完整层。
npm run test:protocol -- --suite=conversion
npm run test:protocol -- --suite=gemini-stream
npm run test:protocol -- --suite=output
```

Runner 固定 `GOMAXPROCS=2`、`-parallel=2 -count=1 -timeout=15m`；每个任务的外部超时为 16 分钟。
普通层使用每进程 `GOMEMLIMIT=1GiB`、`GOFLAGS=-p=1` 和 `-p=1`；race 层保留 `2GiB`、`-p=2`。
`--jobs=1..4` 仅控制 runner 的任务槽位，不随之提高 Go 的包并发。
普通完整层默认 4 个槽位，非 server 包和七个独立 server 分片均单独调度，每任务占一个槽位，空闲槽位可直接启动下一个分片，不再等待整个非 server 层；
Gateway（重矩阵单列）、管理生命周期、转换与 provider、Agent/CLI/MCP/A2A、协议与迁移，以及补集恰好分区。
`--jobs=1` 可在受限机器上串行运行；裸 `go test ./server` 仍运行完整包，不依赖分片环境变量。
race 默认 2 个槽位，`protocol`、`protocol/builtin` 和每个 server 分片占满槽位。其他 race 包任务在槽位内并行。
证据默认位置不变；`ELYSIA_VERIFICATION_DIR=.tmp-dev/check` 可把日志和报告保存到指定目录。
超时或中断会终止整个测试进程组（Windows 使用进程树），不遗留测试子进程。
GOMEMLIMIT 是 Go 软限制，并非整个进程树的 RSS 硬上限；受限机器可使用外部 RSS watchdog。

server race 分片为 Gateway、Agent/CLI/MCP/A2A、协议/迁移/转换，以及使用 `-skip` 的补集。
所有顶层 Test/Fuzz 恰好落入一个分片，包括未来新增的名称；
`scripts/verification/backend.test.mjs` 直接扫描当前声明验证这个分区，不维护易过期的测试名单。
不会删除样本、子测试或断言，也不会扩大超时或协议资源预算。

其余示例在 `backend/` 下执行；定向命令也应显式约束资源：

```sh
export GOMEMLIMIT=1GiB GOMAXPROCS=2 GOFLAGS=-p=1
go test ./server -run '^TestGatewaySingleCandidateKeepsClientRequest$' -parallel=2 -count=1 -timeout=15m
# 顺序依赖检查使用同样的限制，增加 -shuffle=on；不要并行启动多个重型测量。
```

Hertz 在支持的平台上默认使用 Sonic，测试、构建脚本、Docker 和 CI 均无需额外 JSON build tag。

## 测试原则

schema 5 / DSL 3 引擎是权威实现：没有与已删除的 DSL 2 解释器做逐字节对照，也没有差分模糊测试；不要把测试通过当作这种对照的证据。
不批量恢复随旧引擎删除的测试；只为修复和高风险路径补充少量表驱动测试，并断言精确值。
新增的守护测试先确认它在未修复的代码上会失败。

## 后端结构与组件边界

```sh
go test ./internal/architecture
go test -race -shuffle=on ./internal/routing ./internal/outbound ./config ./storage ./relay ./server
go vet ./...
```

架构测试检查包依赖方向、Hertz 的 HTTP 边界以及命令行/进程退出归属，并禁止重新引入 Gin 或 HTTP handler 兼容适配器。
路由组件测试覆盖加载失效代际、并发合并、失败重试、模型/Key 游标、跨午夜配额与幂等释放；
server 集成测试覆盖真实存储、凭据撤销、故障转移、鉴权、用量落盘与关停。
配置导入本身不创建文件；启动仍通过 `go run . --config <path>` 显式执行。

## 定向回归

```sh
export GOMEMLIMIT=1GiB GOMAXPROCS=2 GOFLAGS=-p=1
# 单候选组的客户端请求快照：响应 model、结构诊断、续接父节点
go test ./server -run '^TestGatewaySingleCandidateKeepsClientRequest$' -parallel=2 -count=1
# 启动迁移与回滚：按 schema 4 引擎的写法造库，再以当前引擎启动
go test ./server -run '^Test(StartupMigratesLegacyCustomProtocol|RollbackMigratesLegacyRevision)$' -parallel=2 -count=1
# 迁移的拒绝路径
go test ./protocol -run '^TestMigratePackageRejectsWithoutFallback$' -count=1
# 四个预置协议做后端的 Agent 一轮对话，以及 MCP 工具调用
go test ./server -run '^Test(AgentTurnAcrossPresetBackends|MCPCLIToolCall)$' -parallel=2 -count=1
# 鉴权域隔离、错误协议（四种客户端协议 × 八种类别的精确信封）、A2A panic 日志
go test ./server -run '^Test(AuthDomainsAreIsolated|GatewayErrorClassesReachEveryClientProtocol|A2AStreamPanicIsLoggedAtDefaultLevel)$' -parallel=2 -count=1
# 用量写入器在关停时落盘
go test ./server -run '^TestShutdownFlushesQueuedUsage$' -count=1
```

## 生成代码检查

```sh
go test ./protocol/builtin -run '^TestNativeCodecsAreUpToDate$' -count=1
# 修改内置包的 spec.json / mapping.json 之后重新生成 AOT 编解码器
(cd protocol/builtin && go generate .)
# 核心计划、语义计量器与 Expression 写入器；修改核心模型后用 go generate 重新生成
(cd protocol && go generate)
(cd protocol && go run -tags=coreplan_bootstrap ../internal/coreplan --check)
(cd protocol && go run -tags=semanticmeter_bootstrap ../internal/semanticmeter --check)
(cd protocol && go run ../internal/expressionencode --check)
```

CI 运行同样的四步检查。`coreplan` 与 `semanticmeter` 按包路径为类型命名：`protocol` 与 `diagnostic` 的类型使用包内别名，其余类型带限定名。

## 并行与隔离

`-parallel` 限制每个测试进程内的并行用例数，默认使用 `GOMAXPROCS`。
Runner 固定 `-parallel=2`，普通层 `-p=1`、race 层 `-p=2`；`-p` 控制包级并发，任务槽位控制进程之间的并发。
测量耗时时不要同时运行其他测试或构建，也不要把 `(cached)` 结果当作执行耗时。

## 性能基线

在仓库根目录运行 `node scripts/benchmark-performance.mjs --execution=production --expect-commit=<完整提交号> --output=.tmp-dev/performance-baseline`。
工具串行执行三进程隔离 HTTP 测量、独立 CPU/分配 profile 及取消诊断；
包含分配次数、累计字节、GC、逐请求延迟、采样峰值和自然空闲恢复曲线。
场景、参数、测量边界与证据说明见[性能基准](../docs/backend-performance.md)。
原始测量与 profile 保存到源码树外；旧轮次报告可从 Git 历史查询。后续优化应重新采集对应源码的基线。

## 已知未覆盖

- 与旧引擎的逐字节一致性、差分模糊测试。
- A2A `message/send` 到 `completed` 的完整回合、WebSocket 会话回放、资源限额的恰好达到与超出一单位边界。
- Agent 默认会话设置（思考关闭、档位为空）配 Gemini 后端时请求被映射以 `invalid thinking level` 拒绝；`TestAgentTurnAcrossPresetBackends` 显式开启思考绕开了它，是否影响真实绑定尚待确认。
