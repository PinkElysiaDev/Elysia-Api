# Agent Note: 通用 VM 断言守卫剪枝、vmTape 直出、自定义协议内容担保快路径与 Anthropic 流式钩子补齐

Status: implemented

## Problem

第三阶段（`2026-12-02`）之后，DSL 3 引擎仍存在四处结构性缺口：

- VM 档预置（`openai-responses`、`google-generate-content`）在短请求上的 CPU 与分配仍高于 AOT 原生档（`openai-chat`、`anthropic`）5.5–6.7×。其中两处通用热点占比显著：`validateWrittenWire` 仍反复重扫已写出字节并落回 VM 执行可静态判定的线协议断言；`vmTape.output` 先逐容器物化 `jsonOutputNode` 树，再立刻展平为 `jsonOutputParts`。
- 结构与 OpenAI Chat 或 Anthropic 完全一致的自定义/克隆协议无法走 `SameProtocolPassthrough`，因为第三阶段的担保位只写在 `protocolgen` 生成的编解码器上。
- 流式转发中，`anthropic → chat` 每请求仍需 31–45 ms 与 59.5k 次分配（`encodeConvertedFrame` 无条件捕获 `rangeOrigin`，且 `NativeEncodeAnthropicStreamEvent` 在 `event.continuation != nil` 时过早放弃），Anthropic 稳态 `thinking_delta` 与 `input_json_delta` 也仍回退到 VM 映射。
- 审计顺带暴露了既有缺陷：`KernelGenericFlat` 在声明了 `WireAssertion` 的方向上会绕过断言校验；同时各包存在已确认的死代码。

## Decision

**扩展编译期断言守卫与 `vmTape` 直出。** `extractWirePlanGuard` / `extractWirePlanCheckGuard` 改为在 `ref` 展开后的编译计划上提取 `not-exists`、`not-present`、`type`、多段路径（最多 3 段，非对象中间节点返回 `wireGuardUnknown` 以保留标量遍历报错）、德摩根 `not(all)` / `not(any)`、`if` 短路、`SelfEqualRaw`/`SelfType` 以及零指针 `groupAnyKey` O(1) 跳过。输出侧 `buildCheckedWireEmission` 在 `state.acceptsVMTape()` 时借用 `vmTape`，经 `fieldTape` → `tape.collect` 直接向 `documentWireOutput.parts` 写出，彻底省去 `jsonOutputNode` 树分配并在归还 tape 前脱离所有切片所有权。新增 `hasWireAssertions` 阻止 `KernelGenericFlat` 绕过带断言方向。

**按规范内容摘要为自定义协议担保 `SameProtocolPassthrough`。** `protocolPassthroughContentDigest` 对线协议文档、约束、表达式与映射语义做规范 JSON 哈希，剥离身份与端点元数据（`spec.id`/`name`/`version`/`family`/`wireVersion`/`operations`、样例、`verificationScopes`、`agent`）。运行期专化时，摘要命中嵌入式 Chat 或 Anthropic 预置的自定义协议自动置 `SameProtocolPassthrough: true`；修改任意默认规则或语义表达式即摘要不匹配并安全关闭快路径。

**打通 `anthropic → chat` 并补齐 Anthropic `thinking_delta` / `input_json_delta` 钩子。** `encodeConvertedFrame` 仅在目标声明 `semanticRanges` 时捕获 `rangeOrigin`；`NativeEncodeAnthropicStreamEvent` 移除过时的 `event.continuation != nil` 提前退出（只看 `options.continuation.HasPending()`）；`encodeFramesAfterCheck` 以 `options.packageTransaction == nil` 守卫原生流钩子，避免与跨多事件事务（如 Chat 工具分片解码出的 `[ItemSnapshot, ItemDelta]`）冲突。`NativeEncodeAnthropicStreamEvent` 与 `NativeConsumeAnthropicReceipt` 新增稳态 `thinking_delta` 与 JSON 追踪的 `input_json_delta` 支持，并经双跑字节/状态差分测试锁定。

## Measurements

Windows 11、Go 1.27.2、`GOMAXPROCS=2`，`benchmark-performance.mjs --execution=production --mode=measure`（第四阶段基线 `2f11f167` → VM 两步后 `b564fc1b`）：

| 场景 | CPU ms/请求 | 分配次数/请求 | KiB/请求 |
| --- | ---: | ---: | ---: |
| `responses-short` | 1.068 → 0.824（−22.8%） | 3,078 → 2,866（−212） | 298.5 → 294.0 |
| `gemini-short` | 0.946 → 0.916（−3.2%） | 2,790 → 2,594（−196） | 263.7 → 257.2 |
| `chat-responses` | 0.824 → 0.427（−48.2%） | 1,247 → 1,202（−45） | — |
| `stream256-cross` | 8.759 → 7.904（−9.8%） | 20,973 → 20,769（−204） | — |
| `history256k` | 2.686 → 2.533（−5.7%） | 6,401 → 6,142（−259） | 1,575.3 → 1,565.8 |

网关真实路径流式火焰图（`TestConversionFlamegraph`，256 × 4 KiB SSE，`ELYSIA_CONVERSION_HTTP_EXECUTION=production`，`d8d60063`）：

| 流方向 | CPU ms/请求 | KiB/请求 | 分配次数/请求 |
| --- | ---: | ---: | ---: |
| `anthropic → chat` | 31.3 → 21.48（−31.4%） | 25,400 → 19,055（−25.0%） | 59,560 → 21,848（−63.3%） |

## Alternatives considered

**为 Responses 与 Gemini 编写手写原生内核。** 否决：维护与边界差分成本高且只惠及两个内置协议；通用 VM 优化对所有声明式协议自动生效。

## Consequences

所有走 VM 的声明式协议均自动获得断言守卫剪枝与 tape 直出收益；仅修改 ID 或端点的 Chat/Anthropic 自定义克隆协议可自动享受同协议快路径，改过规则语义则安全回退；`anthropic → chat` 流式分配次数降至与 `chat → anthropic` 持平，且 Anthropic 思考/工具参数增量流全部原生化。
