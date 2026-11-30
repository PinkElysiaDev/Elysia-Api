# 认证续传

[文档索引](README.md) · [三分契约](protocol-three-part-contract.md) · [DSL 3](protocol-dsl3.md)

认证续传让客户端在后续请求中带回上一轮产生的受保护状态（思考签名、加密内容），网关认证后恢复给上游。配置由各协议 Mapping 的 `continuation` 和恢复规则声明，Go 宿主负责认证、加密、持久化和交付确认。四个预置包以 schema 5／DSL 3／Core2 执行这套配置。

## 配置与宿主边界

- `ClientOutput.RequireContinuationState` 是核心中的客户端续传要求：产生受保护状态时，客户端必须获得可继续使用的表示。Responses 的 include 选择在来源 Mapping 中转成这一布尔值，唯一已知的选择器完全由它表达；null、空数组、未知选择器和需要保留的自身布局进入自身 wire 余项。自身编码服从当前核心值，不能由原始选择器恢复已经取消的续传要求；目标协议只消费核心交付意图，未知来源选择器跨协议拒绝。
- Chat、Responses、Anthropic 的 Mapping 声明 `continuation`，包含 `extract`、`encode_response` 和 `encode_event`；Gemini 没有载体能力，不作声明。`encode_response`／`encode_event` 各含可选 `when`、`program` 和只读的 `emitted`。
- `extract` 提取 token 和真实原文位置，条目可带 `token`、`source` 和 `remove`。`is_carrier` 在原数组遍历时消费载体，不提前删除数组成员或改变后续来源下标。
- 宿主认证所有者、Scope、历史和节点摘要后才确认请求。未认证的载体不能通过移除 Native 绕过检查；已认证请求可以删除 Native 重建，但替换根 Native 原文会使认证上下文不匹配。
- 加密、Seal/Open、持久化和作用域校验归宿主。配置或普通 JSON 不能创建恢复证明；仅 Persist 不满足明确的客户端续传要求。
- 输出载体经最终 Spec 与只读 `emitted` 检查：`emitted` 观察最终输出中的 token，不能读取待发 token 集合并自报成功。JSON 在 HTTP completion 成功后确认交付，SSE 在写入及 Flush 成功后确认；没有待发 token 时不执行载体程序。写入或 Flush 失败会中止本批交付，不提交待发证明。

## 恢复规则

`conversionDefaults[].recovery` 为规则声明 `kinds`、`preserveWhen` 和 `onUnavailable`，按稳定规则 ID 整条覆盖或禁用。四个预置包为请求、响应和事件阶段分别声明：

| 规则 | 顺序 | `kinds` | `onUnavailable` |
| --- | --- | --- | --- |
| `<阶段>-encrypted-state` | 199 | `encrypted_content` | `reject` |
| `<阶段>-signatures` | 200 | `signature` | `degrade` |

缺少已认证恢复通道时，加密状态被拒绝，兼容模式也不能删除它；普通签名按各自规则声明的取舍处理，严格模式拒绝实际损失。

## 目标规则

需要输出身份的目标规则从 `/operation/id` 读取宿主绑定的一轮执行元数据，只在 ID 真正缺失时生成，并把生成的值诊断为非观测到的供应商身份；null、空字符串及已有值不改写。禁用规则后，编码器不补做这些处置。

## 验证

- `backend/protocol/builtin/conversion_projection_test.go` 的 `TestResponsesIncludeProjection` 检查 include 缺失、null、空数组、已知选择器和未知选择器的投影与跨协议拒绝。
- `backend/server/gateway_conversion_test.go` 的 `TestGatewayMessagesGeminiContinuationRoundTrip`、`TestGatewayContinuationPersistenceAndIsolation`、`TestGatewayParallelGeminiToolSignatures` 和 `TestGatewayStrictLateGeminiSignature` 通过真实本地网关检查两轮恢复、SQLite 重载后的恢复、所有者或 Scope 不匹配时的拒绝、并行工具签名和严格模式下的晚到签名。
- `backend/server/gateway_stream_test.go` 的 `TestGatewayCarrierBatchDelivery` 检查载体批次在写入、校验和 Flush 失败时的交付边界。

这些是本地模拟上游的结果，不代表真实供应商的续传行为已经验证。
