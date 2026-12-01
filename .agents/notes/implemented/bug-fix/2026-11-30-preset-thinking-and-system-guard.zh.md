# Agent Note: 预置包的两处长期缺陷：Gemini 的关闭标记与 Anthropic 的原生 role 读取

Status: implemented

## Problem

四个预置包随 PR #101 一并迁到 DSL 3，迁移是机械的：旧映射里的表达式原样保留。两处缺陷因此原样带进了新引擎，与重写前的 `mapping.json` 逐字节相同，所以不是回归，而是从未被任何样例走到的路径。

- **Gemini 的 `"none"` 标记走不通。** `google-generate-content` 的模型策略在「档位型目标 + 请求关闭思考」时把 `effort` 设为内部标记 `"none"`（步骤 `:38408`）。策略里有三处步骤认识这个标记——抑制「无法保留生成强度」的降级（`:38392`）、跳过档位调整（`:38789`）、由它反推 `mode`（`:39170`）——但最终的两道 `thinkingLevel` 校验（`:40059`、`:40539`）和 `encode-thinking` 的 `thinkingLevel` 字段（`:8540`）不认识。于是这条路径永远以 `invalid thinking level` 失败。内置模型表里没有任何模型落在它上面（`disable: true` 的只有预算型的 2.5 Flash 系列），只有绑定里手工声明了「档位型且允许关闭」才会触发；Agent 测试夹具正是这样声明的。
- **Anthropic 在 `all` 里无守卫地读取标量。** `anthropic-messages` 的 `layout-system-node` 等三处把 `type(/native/value) == "object"` 与 `read /native/value/role` 并列放在 `all` 里。`all` 先求值全部操作数、不短路（`backend/protocol/vm_runtime.go`），所以类型判断挡不住后面的读取。Responses 的 `instructions` 让系统节点的原生值成为标量，读取报 `JSON pointer traverses a scalar`，请求以 400 失败。`docs/protocol-pair-guarantees.md` 把「system 上提到 Anthropic」列为主要能力，与此矛盾。同一文件在 `:7611` 已有正确写法：把读取包进 `if type == "object"`。

## Decision

**Gemini：让剩下的消费者认识标记，而不是删掉标记。** 两道 `thinkingLevel` 校验各加一个 `not equal(effort, "none")` 合取项；`encode-thinking` 在标记出现时对 `thinkingLevel` 使用 `omit`（写法见 `:38284`）。三处既有步骤不动。语义是：档位型模型上的「关闭」等于不发送档位，由上游取默认。

**Anthropic：三处读取改用既有的守卫形式。** `:19376`、`:19562`、`:19838` 的 role 判断包进 `if type == "object" then … otherwise false`。

两处都改变预置包的修订哈希，`cd backend/protocol/builtin && go generate .` 重新生成哈希固定的编解码器。

## Testing

- `TestAgentTurnAcrossPresetBackends` 增加一行「Gemini + 显式关闭思考」，并断言首次模型调用的请求体：关闭时不含 `thinkingConfig`，开启中档时含 `"thinkingLevel":"medium"`。修复前该行以 `invalid thinking level` 失败。
- `TestBuiltinResponsesInstructionsReachEveryTarget` 把带 `instructions` 的 Responses 请求（字符串 `input` 与数组 `input` 各一）投影到四个预置，断言目标 system 载荷的精确 JSON。修复前 Anthropic 的两行报 `layout-system-node … JSON pointer traverses a scalar`。

## Alternatives considered

**把 `"none"` 调成该模型最低的可用档位。** 否决：标记的三个既有消费者都把它当作「没有档位」，改义要逐一重新核对，而且 `low` 并不等于关闭。

**档位型模型请求关闭思考时直接拒绝。** 否决：这让绑定里「允许关闭」的声明在这条路径上失去意义，错误也更难理解。

**让 VM 的 `all` 短路求值。** 否决：`all` 的求值顺序承载着诊断优先级，改它是引擎语义变更；缺陷在映射的表达式写法，修在映射里。

## Consequences

Responses 的 `instructions` 能到达 Anthropic 源；档位型 Gemini 绑定上的「关闭思考」不再失败，代价是该请求不带 `thinkingLevel`，实际思考强度由上游决定。两处修复都改变预置修订哈希，升级后四个预置按既有机制自动刷新。预置包没有任何覆盖「档位型 + 允许关闭」的验证样例，这条路径仍只由 server 层测试守护。
