# 工具选项的目标处置

[文档索引](README.md) · [三分契约](protocol-three-part-contract.md) · [工具结果的目标处置](protocol-tool-results.md)

请求中的工具可以携带 `options.strict`、`options.strictDefault` 和 `options.eager_input_streaming`。核心只保存这些已解析的意图；各协议 Mapping 负责自己的线格式与目标默认值，Go 不按供应商选择 strict 或流式提示的转换策略。四个预置包以 schema 5／DSL 3／Core2 执行这套配置。

## 来源与核心表示

`tool` 选择仅用于请求，允许更新上述三个选项，不能改写工具名字、schema 或 Native。四份 Mapping 完整保留 strict 的原表示；strict 缺失或 null 时，来源解码写入 `strictDefault`：Responses 为 `automatic`，Chat、Anthropic、Gemini 为 `disabled`。这是核心表示的一部分，迁移对照与往返样例据此补充预期，不忽略整个 Options。外部类型由 Spec 检查，核心输入中的已知选项在投影前检查，目标规则不重复同一检查；未知普通 options 继续拒绝。

## tool-options 规则

稳定规则 `tool-options`（请求阶段，顺序 145）处理目标默认差异。规则可按 ID 整条替换或禁用；禁用后，编码器拒绝未解决的意图，不重新降级。

- 向 Responses 转换时，`disabled` 显式写成 `strict: false`，不落入目标的 `automatic` 默认。
- 向 Chat 或 Anthropic 转换 `automatic` 时，报告有损降级；严格模式拒绝。
- Gemini 无法表达工具级 strict：`false` 或 `disabled` 按目标默认规范化省略，`true` 或 `automatic` 报告有损降级，严格模式拒绝。
- `eager_input_streaming` 只在流式 Anthropic 目标保留。非流式或值为 null 时规范化省略；其他流式目标的省略报告有损降级，输入和 schema 保持完整。
- Responses 目标规则对来源族为 `elysia-agent` 的请求，在 strict 与 strictDefault 都缺失时写入 `strictDefault: "disabled"`，再按 disabled 显式写出 `strict: false`。

## 验证

现有测试没有专门覆盖 `tool-options` 规则；原先检查实际出站 `strict:false` 的 Agent 两轮用例已随 DSL 3 重写删除。`backend/protocol/builtin/module_test.go` 的 `TestBuiltinFourByFourTextAndFunctionHistory` 覆盖跨协议工具历史和 `tool-results` 的边界，不覆盖工具选项。
