# Agent Note: Agent 思考设置改为三态，并按模型能力呈现菜单

Status: implemented

## Problem

Agent 会话的思考设置只有两态：开启（带档位）或关闭，未设置时取零值「关闭」。两个后果：

- 不能关闭思考的模型（按 Gemini 预置包的能力表：2.5 Pro 与 3.x 系列）会直接拒绝默认会话的请求。用户第一次使用 Agent 就撞上 `model X cannot disable thinking with the confirmed target capabilities`，而且没有任何界面线索告诉他们该选一个档位。
- 面板的「思考与推理强度」菜单对所有模型列出同一组档位，不区分模型；空档位显示为「默认」，实际被四个协议的映射都翻译成 `medium`，与「不指定」混在一起。

各协议支持的档位并不相同：Gemini 声明到 `high`，Anthropic 多一个 `adaptive`，Chat 与 Responses 到 `xhigh`。

## Decision

**三态。** `agent.Settings.ThinkingEnabled` 是可空布尔：`nil` 表示不指定，请求不带推理意图，由协议的模型策略取模型默认档位。补丁载荷里 `thinkingEnabled: null` 表示改为不指定，字段缺省仍表示不改（`agent.ThinkingPatch` 自定义解码）。

**存储不改 schema。** 存储层只接受当前版本的库（`store.go` 的 `checkSchema`），所以复用既有列：`agent_sessions.thinking_enabled` 写 `1` 开启、`0` 关闭、`-1` 不指定。旧库里的 `0` 读回仍是「关闭」。

**继承规则。** 远程面（MCP、A2A、远程 REST）新建会话且未带设置时，继承最近更新的会话的模型与思考设置；最近会话是「关闭 + 空档位」时按未设置继承，新会话落到不指定。面板的新建会话路径不做继承，所以面板里新建的会话一律是「跟随模型」。

**引擎侧的兼容。** 未指定的偏好被编码为 JSON `null`。为两态开关编写的参数策略用 `required` 读取它，`null` 仍落入关闭分支，自定义协议的行为不变。四个预置包改为 `equal(read /thinkingEnabled, true)` 才走开启分支，`false` 走关闭分支，其余 `omit`。

**能力数据。** `/api/admin/agent/models` 的每一项带 `reasoning`：模型经绑定与协议模型策略解析出的思考能力（`ResolveModelReasoning`），以及 `efforts`——协议声明的 `agent.thinkingEfforts` 与模型能力 `levels` 的交集。预算型、未知与无思考的模型没有档位。

**菜单按能力呈现，并自动纠正设置。** `ThinkingMenu` 列出「跟随模型」；「关闭思考」只在模型能关闭时出现；档位只列 `efforts`。`reconcileThinkingSetting` 在会话加载与切换模型时运行一次：存储值不被模型支持时改为替代值（关闭 → 跟随模型；档位 → 最接近的可用档位，没有档位 → 跟随模型），并发 PATCH 与一条提示。旧的空档位「默认」项去掉，存量「开启 + 空档位」按「中」显示。

## Testing

- `TestAgentTurnAcrossPresetBackends`：四个预置 × {不指定, 开启中档}，外加 Gemini 显式关闭一行；断言首次模型调用的请求体含或不含推理字段。
- `TestBuiltinAgentLeavesUnspecifiedThinkingToTheModel`：四个预置在不指定时不产生 `reasoning` 参数，显式关闭仍是 `{mode: disabled}`。
- `TestAgentSessionThinkingRoundtrip`：列值 `-1/1/0` 与补丁 `null/true/false` 的往返；`TestRemoteAgentSessionInheritsThinkingSetting`：继承规则五种情形。
- `TestAgentModelsExposeThinkingCapabilities`：预算型可关闭、档位型不可关闭、未知模型三行的精确 `reasoning`。
- Playwright：只支持低/高且不能关闭的模型，把会话里存的「最高」改为「高」并提示；菜单只有「跟随模型 / 低 / 高」。

## Alternatives considered

**保持默认关闭，只改进报错提示。** 否决：默认会话仍然服务不了一整类模型，提示只是把问题交还给用户。

**目标不能关闭思考时由网关自动回退到默认档位。** 否决：实际行为与设置不一致，排查时困惑。

**把旧库里的 `0` 一律改判为不指定。** 否决：「从未设置」与「显式关闭」在旧库里都是 `0`，无法区分；改判会让显式关闭思考的用户在不知情下开始产生思考 token。owner 选择只在继承时切换。

**给四个预置包各加一条「不指定」的验证样例。** 否决于实测：`openai-responses` 的包文档在重写前就有 99,833 个节点，线协议上限是 100,000；每包 45 个节点的最小改写之后只剩 122 个节点余量，加样例会让既有的 `TestResponsesContextSemanticValidationAndEvidence` 越界。改为在 `builtin/agent_test.go` 里对四个预置断言。

**把 `thinkingEnabled` 的三态放在 `thinkingEffort` 的一个哨兵值里。** 否决：档位有各协议自己的枚举，哨兵会与它们冲突。

## Consequences

新会话默认跟随模型：思考型模型的耗时与费用上升，Agent 默认不再是最快档；想要旧行为的用户选「关闭思考」。升级后旧会话保持「关闭」，只有远程面新建的会话经继承得到新默认。四个预置包的修订哈希改变，各自离预算上限约 120 个节点——以后给 Responses 包加表达式前要先量节点数。自定义协议无需改动即可继续工作，但要支持「跟随模型」必须采用新的分支写法（见 `docs/protocol-definition-reference.md`）。
