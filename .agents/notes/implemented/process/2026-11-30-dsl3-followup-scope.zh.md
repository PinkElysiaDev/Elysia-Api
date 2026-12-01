# Agent Note: DSL 3 后续范围：不做对等性 oracle、精简测试、跳过旧草稿

Status: implemented

## Problem

交付[编译期融合协议对](../architecture/2026-11-25-fused-pair-executor.zh.md)的 PR #101 删除了 DSL 2 解释器、约 92% 的协议测试（≈1500 → 120）和 87% 的 server 测试（643 → 89），还合入了一套无法运行的“冻结语料”测试脚手架：数据文件被 gitignore 且并不存在，生成器与差分 harness 从未提交，四个 `conversion_supplement*_test.go` 引用的符号本该由一个并不存在的 overlay 工具注入。文档、CI 深度检查和验证脚本仍指向已删除的测试与基准。新引擎相对旧引擎要验证到什么程度，需要 owner 决定。

## Decision

Owner 于 2026-11-30 决定：schema 5 / DSL 3 引擎是权威实现。

### 不做对等性 oracle

不对旧引擎做逐字节比较，也不做差分 fuzz。语料脚手架（十个 Go 测试文件、两份文档以及 ignore 规则）与作者本地的 `dsl3-*` 脚本一并移除，并在 `docs/protocol-dsl3.md` 中写明不存在对等性 oracle。

### 精简测试

不批量恢复被删除的测试。只在守护一次修复或一条高风险路径的地方，补充少量带精确断言的表驱动测试。

### 旧草稿跳过

无法迁移的旧草稿不再支持。面板把它们显示为跳过且只读，并拒绝旧版导入。后端不做改动。

### 生成代码

`backend/protocol/builtin/packages.go` 中的 `//go:generate go run ../../internal/protocolgen` 重新生成预置编解码器。`protocolgen` 与 `expressionencode` 都接受 `--check` 以报告过期输出；编解码器检查与 `TestNativeCodecsAreUpToDate` 背后都是 `codegen.StaleCodecs`。CI 有四步守卫：“Generated codecs are up to date”（`go generate .` 加 `git diff --exit-code`）、“Core plan is up to date”、“Semantic meter is up to date” 与 “Expression encoder is up to date”（后三步为 `--check`）。`coreplan` 与 `semanticmeter` 曾无法复现各自的输出：它们靠字符串替换剥 `protocol.` 前缀，`diagnostic` 子包拆分后 `diagnostic.` 限定名留在了输出里，结果无法编译。2026-12-01 改为按 `PkgPath` 识别来源包并使用包内别名后，五个生成文件与已提交内容逐字节一致。

### 历史文档与 CI

过程记录已删除；仅有的五份描述当前行为的带日期文档已改写为当前文档；快照清单不再列出带日期的记录。CI 中的 `deep_checks` fuzz、benchmark 与 stress 步骤已删除：它们选择的测试已不存在。

## Testing

新增的测试，每一条都守护一次修复或一条高风险路径：

- [单候选网关请求的对象别名](../bug-fix/2026-11-30-owned-request-snapshot.zh.md)中的四个测试；
- `TestStartupMigratesLegacyCustomProtocol` 与 `TestRollbackMigratesLegacyRevision`。按 schema 4 引擎的写法播下一条旧版激活记录——其 hash 是对 `{"compilerVersion":…,"package":…}` 的 SHA-256——它被接受、迁移、以 `dsl3_migrated` 归档，绑定重新指向；迁移后形式未通过验证的修订被隔离；
- `TestMigratePackageRejectsWithoutFallback`；
- `TestNativeCodecsAreUpToDate`；
- `TestAgentTurnAcrossPresetBackends`：以全部四个预置协议分别作后端，走完一次 `elysia_cli` 工具调用直到最终回答，用量标记为 `vm`；
- `TestMCPCLIToolCall`；
- `TestAuthDomainsAreIsolated`；
- `TestGatewayErrorClassesReachEveryClientProtocol`：32 个精确信封，八个错误类别乘四个入口。

A2A `message/send` 直至 `completed`、WebSocket 会话回放、资源限制的恰好命中与 +1 边界最初因缺少廉价夹具而没有写；2026-12-01 补齐：`TestA2AMessageSendCompletes`（两种线协议版本）、`TestGatewayWebSocketSessionReplay`（真实回环上的双向帧与用量）、`TestProtocolResourceLimitBoundaries`。

## Alternatives considered

**用旧二进制在网关层建立差分基线。** 否决：owner 判断，与已删除解释器保持对等不值得维护。

**向 PR 作者索要私有语料。** 不作为阻塞项推进。

**批量恢复被删除的 174 个 server 测试文件。** 否决：约 25,000 行代码针对的是已经改变的引擎。改为精简的定向测试。

**保留旧草稿可编辑，由客户端提供“转换为当前版本”的逃生口。** owner 否决：旧草稿就是跳过。

## Consequences

测试套件小而信号强。引擎没有对等性证据，被问到时必须如实说明。为 DSL 2 编写的自定义协议若不能迁移，只能手工重写。
