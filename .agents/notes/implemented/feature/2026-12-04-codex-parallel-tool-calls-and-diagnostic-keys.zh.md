# Agent Note: Codex `responses → anthropic` 四级跨协议参数处置与动态未映射键名诊断

Status: implemented

## Problem

Codex CLI 形态的 `openai-responses → anthropic-messages` 请求在网关返回 400（`request parameter has no declared target mapping`），导致 96 场景端到端冒烟出现 4 处失败。实测负载排查表明 `store: false`、空 `include: []` 与 `reasoning` 已正常处置，唯一被拒的 Codex 字段是 `parallel_tool_calls: false`。此外，四个预置包的 `unmapped-parameters` 拒绝效果都使用静态 `reason`，只报 `/parameters`，排查时无法直接看出具体是哪个外族键被拒。

## Decision

**为 `ProtocolSemanticEffect` 增加 `reasonExpression`，并为请求转换控制增加 `/toolChoice` 写入器。** `ProtocolSemanticEffect` 新增可选字段 `reasonExpression`（与静态 `reason` 互斥），编译期预编译、仅在 `reject`/`warn` 实际触发时求值；请求转换默认规则支持与 `/reasoning` 并列写入 `/toolChoice`。

**在 `anthropic/mapping.json`（`conversionDefaults`，order 144）按四级语义原则处置 `parallel_tool_calls`：**

1. **能表达的值允许/映射**：有可调用工具且未显式指定 `toolChoice` 时，`parallel_tool_calls: false` 映射为 Anthropic `tool_choice: {type: "auto", disable_parallel_tool_use: true}`；已有 `toolChoice` 对象（`auto`/`any`/`tool`）时将 `disableParallel: !parallel_tool_calls` 合并写入。
2. **能合并的值合并去重**：已存在 `toolChoice.disableParallel` 且与 `!parallel_tool_calls` 一致时，归一化移除冗余参数。
3. **无实际影响的语义显式抛弃**：`parallel_tool_calls: true`（Anthropic 默认行为）或无工具 / `toolChoice.mode == "none"` 时的合法布尔值带归一化诊断显式丢弃。
4. **彻底无法表达或语义冲突严格报错**：非布尔值、`parallel_tool_calls` 与显式 `toolChoice.disableParallel` 冲突，以及 `store: true`、`previous_response_id`、非空不受支持 `include` 与未知外族键继续返回 400 拒绝。

**四个预置包的 `unmapped-parameters` 统一列出被拒键名。** 四个预置 `mapping.json` 均切换为 `reasonExpression`，在报错文案中直接输出按字典序排列的具体未映射键名（如 `request parameter has no declared target mapping (foo, bar); ...`），并通过 `go generate ./protocol/builtin` 同步重生成 AOT 编解码器。

## Alternatives considered

**在 Anthropic 侧静默忽略所有未知外族参数。** 否决：违背「兼容行为须有依据、未知语义不自动忽略」原则，会掩盖 `store: true`、`previous_response_id` 等真实语义丢失。

## Consequences

Codex CLI 形态的 `responses → anthropic` 请求可正确表达 `disable_parallel_tool_use` 语义并畅通转发；冲突或不可表达参数仍被严格拒绝；运维与客户端能从 400 诊断中直接看到被拒的参数键名。
