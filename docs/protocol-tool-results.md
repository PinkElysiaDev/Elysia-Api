# 工具结果的目标处置

[文档索引](README.md) · [三分契约](protocol-three-part-contract.md) · [工具选项的目标处置](protocol-tool-options.md)

工具结果沿用核心的 payload 与 status，不引入供应商专属类型。各协议 Mapping 负责自己的线格式与目标处置；四个预置包以 schema 5／DSL 3／Core2 执行这套配置。

## 写权限

`tool_result` 选择复用节点遍历、核心读取、资源预算和调用者隔离，写权限仅限 `payload`、`status`、显式消费 `children`，以及通过 `childrenPrefix` 插入文本前缀。不能修改名字、`callId`、资源、来源、Native 或整个节点；对 `children` 的其他写入在编译时拒绝。

## 结果包络

`status.payloadForm=result_envelope` 表示 payload 是带独立 `error`／`output` 成员及其余数据的结果包络；`isError` 与 `error` 成员是否存在一致，显式 null 仍为存在。普通 payload 中恰有同名键不自动获得包络语义，必须由来源 Mapping 声明；未知状态成员或不一致的标志被拒绝。

## tool-results 规则

四份 Mapping 声明稳定规则 `tool-results`（请求阶段，顺序 150），可按 ID 整条替换或禁用。

- Chat、Responses 把对象结果编码为 JSON 文本；错误结果使用既有的 `[Tool error] ` 文本标记。Responses 保留内容块和媒体，错误结果通过 `childrenPrefix` 前置的文本块表达。Chat 的工具结果只支持文本。
- Anthropic 保留 `is_error` 和可表达的内容块；对象结果转文本是声明的有损降级，严格模式拒绝。
- Gemini 保留对象：普通文本通过规则包装到 `result`，错误状态用 `error` 包络表达，带保留键的成功对象进入 `output`。来源的单 `error`／`output` 包络映射到独立状态和载荷，普通对象保持原形。编码不尝试 `parse_json`。
- 合并纯文本块之前要求没有缓存、资源、未知属性或其他附加语义，不能借拼接丢弃它们。

对象序列化、文本包装和有损降级都带诊断；禁用规则后，编码器拒绝未解决的表示，不重复这些取舍。

## 验证

`backend/protocol/builtin/module_test.go` 的 `TestBuiltinFourByFourTextAndFunctionHistory` 检查 Gemini 目标无法表达的文本工具结果在严格模式或 `tool-results` 规则禁用时被拒绝。涉及 Gemini `functionResponse` 的用例位于 `backend/protocol/builtin/gemini_stream_package_test.go` 和 `backend/relay/protocol_module_test.go`。没有测试覆盖对象序列化、`[Tool error] ` 标记或 `childrenPrefix` 的具体输出。
