# 缓存用量契约与定向验证

[English](cache-usage-contracts.en.md) · [验证方法](protocol-release-readiness.md)

缓存是否被使用、上游是否报告计数、网关是否正确转发计数，是三个独立问题。缺失值不能当零；上游接受缓存字段不证明发生命中，更不证明某个 TTL 的时间行为。

## Responses 写缓存保留期观测

Responses 的 `usage.input_tokens_details.cache_write_tokens_details` 非 null 时必须同时提供 `ttl_30m_tokens` 与 `ttl_12h_tokens`。来源 Spec 拒绝空对象、缺少任一成员、未知成员、负数、小数及 int64 溢出。Mapping 将两者解为 `Usage.Details` 的 `cache_creation.30m_tokens` 与 `cache_creation.12h_tokens`，包括 `origin:"observed"` 的显式零；计数超过 JavaScript 安全整数范围仍保持整数精度。

这两个分项表示写入时适用保留期，不是已缓存时长或额外 token。已知 `CacheCreation` 时，两项之和必须等于创建总量，且读取与创建总量不能超过 Input；用减法检查避免溢出。Input、Output、Total 不再累加分项。纯核心的部分明细可以表示部分知识，缺少的分项不补零；编码完整 Responses 对象仍要求两项齐全。30m/12h 与其他协议的 5m/1h 不构成可改名等价关系，也不证明价格、费用或缓存实际存活时间。

字段缺失保持缺失；显式 null 不生成 Counter，并保留为来源所属的 usage 余项。同源编码将余项与已映射计数合并，叶成员冲突明确拒绝。Chat、Anthropic、Gemini 的 `response-usage-projection` / `event-usage-projection` 可在 compatible 下省略这两个已知明细，逐项报告 `conversion_degraded` 和 `/usage/details/cache_creation.30m_tokens` 等实际核心路径、规则 ID、策略哈希；strict 或关闭规则时拒绝。来源记录和计费总量不被客户端投影覆盖；null 与未知余项不能沿用已知计数的省略规则。

SSE 的两项计数为快照，重复报告不相加，最终观测零覆盖此前非零。当前支持边界采取保守规则：一旦报告非 null 完整分项，后续**明确提供 usage 的响应快照**必须继续报告完整非 null 分项；null、空 usage、仅变更总量或撤去分项均拒绝。没有 usage 更新的进度事件可以继续；completed/incomplete 终态必须保留分项。该规则避免把此前分项当作新快照的当前观测，不声称官方类型定义或现有零值样本已证明更宽泛的部分更新语义。

## 缓存意图与断点合成

断点、key、retention、最短 TTL、预热和显式资源是不同意图，不能互相替代。默认 `request_projection`（请求阶段，顺序 130）保留可映射的 key、retention 和标准 `cache_control` 断点及 TTL。目标无对应字段时，`compatible` 只省略提示并记录信息级 `conversion_degraded` / `lossy_compatible`；`strict` 在调用上游前拒绝实际损失。覆盖请求、工具、system、消息和内容块，不修改正文、工具参数或任意用户 JSON。

省略前检查类型与结构。空值按无效果规范化；未知缓存策略、附加属性或 TTL 不套用标准断点规则。同协议未知扩展保留，跨协议要求明确映射。显式资源、预热、缓存模式和最低存活期继续执行能力及作用域检查，不转换成其他缓存意图。字段被接受不证明已经创建或命中缓存，被省略的提示不保证在上游生效。

网关对所有声明 `cache.breakpoints` 的目标协议默认自动执行结构化缓存断点合成（无需源级开关）：当现有断点未满四个时，按最后一个工具、系统内容和消息内容的结构补充断点。保留调用方已有标记，不重排 TTL，不为思考块增加标记；超过上限不自动删减。默认补充策略为 `type:ephemeral`，TTL 由原标记和供应商默认决定；对未声明 `cache.breakpoints` 的目标协议不改动请求体。

## 标准计数

| 协议 | 读取 | 创建 | 输入总量 |
| --- | --- | --- | --- |
| Chat | `usage.prompt_tokens_details.cached_tokens` | `usage.prompt_tokens_details.cache_write_tokens` | `usage.prompt_tokens`，已经包含缓存部分 |
| Responses | `usage.input_tokens_details.cached_tokens` | `usage.input_tokens_details.cache_write_tokens` | `usage.input_tokens`，已经包含缓存部分 |
| Anthropic | `usage.cache_read_input_tokens` | `usage.cache_creation_input_tokens` | 原始 `input_tokens` + 读取 + 创建 |
| Gemini | `usageMetadata.cachedContentTokenCount` | 无生成响应等价字段 | `usageMetadata.promptTokenCount` |

Chat/Responses 继续接受旧顶层 `cache_creation_input_tokens`。与嵌套创建字段同时出现且数值不同会报契约错误；负数、非整数类型、null 与溢出也会被拒绝。创建值缺失保持缺失，零保持零。跨协议生成的新 usage 使用标准嵌套字段，同源未修改的原生响应保留原形。修改或删除语义计数时，已知旧别名同步协调，不允许旧 Raw 恢复已删除的计数。

Anthropic 客户端必填计数由 `response-anthropic-usage-envelope` 和 `event-anthropic-usage-envelope` 管理：同帧有值时优先使用，兼容模式缺失时只在客户端副本补 0，严格模式拒绝。占位来源为 `placeholder`，真实零值仍为 `observed`；供应商契约禁止把占位数当原始观测。内部 `ProtocolUsage`、持久记录及计费始终只接收上游事件。尾部真实计数按快照替换占位，不求和；部分旧客户端仍可能显示首帧的 0。详细限制见 [转换行为](conversion-implementation.md)。

Gemini 资源创建响应中的 token 数表示资源容量，不能充当一次生成的 `CacheCreation`。目标没有可表达的创建计数或明细字段时，转换器给出诊断并省略该细节，既不隐藏、也不为让转换通过而改动计数——见下节。

## 跨协议缓存创建分桶投影

Gemini 的模态明细（`promptTokensDetails`、`candidatesTokensDetails`、`cacheTokensDetails`、`toolUsePromptTokensDetails`）解码为用量明细，不重复计入 token 总量。文本、图像及音频的输入/输出明细映射到 Chat 和 Responses；Gemini 还保留视频、文档、缓存和工具输入分桶。目标无法表达的已知明细沿用 `response-usage-projection`／`event-usage-projection`：兼容模式仅省略明细并记录有损警告，严格模式拒绝损失。计数必须是非负整数，模态不能重复，已知分桶不能超过已有总量（包括流中先前收到的总量）。未知模态或附加属性仍作为原生扩展，跨协议要求明确映射。`usageMetadata.serviceTier` 沿用响应元数据策略，不假定其服务等级值与其他协议等价。

Anthropic 上游在每次写出缓存的响应里都附带 `cache_creation.ephemeral_5m_input_tokens` 与 `ephemeral_1h_input_tokens` 两个 TTL 分桶。这是上游的记账明细，不是调用方请求的能力，而目标协议（Chat、Responses、Gemini）没有对应字段。

- **具名兼容投影**：默认兼容策略通过 `response-usage-projection`／`event-usage-projection` 省略目标无法表达的分桶，**创建总量仍映射到 `cache_write_tokens`**（Chat/Responses）。严格模式拒绝信息损失；禁用规则后编码器也会拒绝未经投影的字段。
- **可见省略**：省略在 `/usage/details/ephemeral_5m_input_tokens`（或 `ephemeral_1h_input_tokens`）上产一条 `SeverityWarning` 诊断，随成功响应一并进入该次记录的 ConversionIssues，故是「显式省略」而非静默丢弃。
- **确定性**：明细按键名排序遍历，同一输入每次都报告同一条路径。
- **同协议保留**：Anthropic→Anthropic 的未修改往返完整保留两个分桶，工具、system 与消息位置都不重排。
- **Gemini 创建总量**：Gemini 响应只报告读取，没有创建计数字段；创建总量同样被省略并产 warning（路径 `/usage/cacheCreation`），读取仍走 `cachedContentTokenCount` 正常跨过。

组合验证比较具名规则执行后的语义，不再按协议家族跳过计数比较。Gemini 创建计数省略前先检查原始算术关系，同时从客户端副本移除依赖创建计数的未缓存子计数。`ProtocolUsage` 始终保留完整原始计数，流式客户端投影不会回写计量。

真实非零缓存读取、创建及 TTL 行为需要按账号、模型和端点独立验证；字段转发成功和本地测试不能证明线上命中。

## 声明站点别名

[映射补丁](examples/cache-usage-alias.mapping.json) 和 [离线样例](examples/cache-usage-alias.sample.json) 演示人工约定的 `usage.provider_metrics.write_tokens`。它们不是完整协议，也不是对任何供应商私有计费字段的解释；只有供应商契约及实际证据确认其含义后，才应替换路径使用。

1. 在编辑器复制 Chat v5 包，为 Spec 设置新 ID；保留两份源、能力、方向、操作、原有样例和扩展。
2. 在 `mapping.expressions` 中将 `decode-usage` 复制为 `standard-decode-usage`，将 `stream-decode-usage` 复制为 `standard-stream-decode-usage`，再合入示例的 `expressions`。两个方向复用 `cache-usage`，原方向程序和字段效果保持完整。
3. 将样例追加到 `samples`，补充实际站点的 JSON、流式、零值、缺失和冲突样例。该示例约定标准语义字段优先，包括明确零值；只有标准创建计数缺失才读取别名。
4. 执行验证、预览、保存草稿、启用确切修订，然后验证模型绑定及实际转发。

Agent 使用同一服务层：`elysia protocol draft`、`validate`、`verify`、`preview --direction decode_response --sample ...`、`save`、`activate --id ... --hash ...`。定义编辑后旧验证报告失效；编译器版本变化由现有启动重验机制处理。预置协议只读且随版本自动更新（服务层拒绝在预置 ID 上保存/激活），用户定制一律在协议设计器「复制为新协议」后编辑副本。

旧样例如果把 `cache_write_tokens` 预期为未知扩展，需要按新解析结果更新这一字段的断言：`expected.usage.cacheCreation={"count":原值,"origin":"observed"}`，包括零值；输入总量仍使用原来的总输入。只调整该已识别字段的旧扩展路径，保留其他扩展和所有样例。先用预览检查完整语义差异，再重验启用；不要删除失败样例来绕过版本验证。

Mapping 用 `let` 将原解码器的 usage 绑定为 `decoded-usage`；公共表达式 `cache-usage` 从 `root` 读取原始响应或事件帧，保留标准计数及显式零值。流式 usage 只处理当前帧。原生回放同时要求源/目标编码器和解码器兼容，包括引用表达式的实际实现。相同协议族或相同 ref 名称不足以授权回放。不同包间不能表达的扩展继续返回 `unsupported_native`，不能通过清空扩展取得成功。

该别名示例没有自动化回归：原先覆盖编辑器管理接口、Agent、预览、启用、JSON/SSE 和 SQLite 一致性的集成测试已随 DSL 3 重写删除。这不代表浏览器 E2E 或真实供应商别名已验证。

## 有限额的线上实验

仓库当前没有线上实验运行器（`node scripts/verify-protocol.mjs` 只支持 `check` 和 `race`）。下面的额度与规则来自原来的实验账本，手动或另建脚本验证真实缓存行为时应保持同样的边界。按目标设置模型及凭据环境变量名；秘密值只传给子进程，避免粘贴到命令参数或文件。实验账本最多 96 次、预留 4 次清理，观察窗口为两小时。失败调用、预检和资源操作也计数。

检查点绑定模型、编译器和协议修订。已开始但结果不确定的付费请求不重放；已预热的 TTL 组继续按原计划时间观察。

Anthropic TTL 是读取后刷新的最短生命周期；安静等待超过 TTL 后仍命中，结论是未观察到失效。Gemini 显式资源按服务端 `expireTime` 检查，创建、查询、引用、到期和清理由显式启用的测试程序执行，只清理本轮资源。接口拒绝时停止该资源实验，不改为内联全文重试。

实验报告保存原始 usage、计费扩展、选定契约、客户端与 SQLite 快照、聚合统计、请求/响应摘要和实际时间。完整后端/race、fuzz 与本地性能测试不消耗真实调用预算。
