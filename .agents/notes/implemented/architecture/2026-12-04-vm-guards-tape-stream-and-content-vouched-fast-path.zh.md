# Agent Note: 通用 VM 断言守卫剪枝、vmTape 直出、自定义协议内容担保快路径与 Anthropic 流式钩子补齐

Status: implemented

## Problem

第三阶段（`2026-12-02`）之后，DSL 3 引擎仍存在四处结构性缺口：

- VM 档预置（`openai-responses`、`google-generate-content`）在短请求上仍高于 AOT 原生档（`openai-chat`、`anthropic`）：CPU 约 4.5–5.6×，分配次数约 7–7.8×。其中两处通用热点占比显著：`validateWrittenWire` 仍反复重扫已写出字节并落回 VM 执行可静态判定的线协议断言；`vmTape.output` 先逐容器物化 `jsonOutputNode` 树，再立刻展平为 `jsonOutputParts`。
- 结构与 OpenAI Chat 或 Anthropic 完全一致的自定义/克隆协议无法走 `SameProtocolPassthrough`，因为第三阶段的担保位只写在 `protocolgen` 生成的编解码器上。
- 流式转发中，`anthropic → chat` 每请求仍需约 35 ms CPU、约 24.7 MiB 分配与 59.5k 次分配（256 帧 × 4 KiB 夹具；`encodeConvertedFrame` 无条件捕获 `rangeOrigin`，且 `NativeEncodeAnthropicStreamEvent` 在 `event.continuation != nil` 时过早放弃），Anthropic 稳态 `thinking_delta` 与 `input_json_delta` 也仍回退到 VM 映射。
- 审计顺带暴露了既有缺陷：`KernelGenericFlat` 在声明了 `WireAssertion` 的方向上会绕过断言校验；同时各包存在已确认的死代码。

## Decision

**扩展编译期断言守卫与 `vmTape` 直出。** `extractWirePlanGuard` / `extractWirePlanCheckGuard` 改为在 `ref` 展开后的编译计划上提取 `not-exists`、`not-present`、`type`、多段路径（最多 3 段，非对象中间节点返回 `wireGuardUnknown` 以保留标量遍历报错）、德摩根 `not(all)` / `not(any)`、`if` 短路、`SelfEqualRaw`/`SelfType` 以及零指针 `groupAnyKey` O(1) 跳过。输出侧 `buildCheckedWireEmission` 在 `state.acceptsVMTape()` 时借用 `vmTape`，经 `fieldTape` → `tape.collect` 直接向 `documentWireOutput.parts` 写出，彻底省去 `jsonOutputNode` 树分配并在归还 tape 前脱离所有切片所有权。新增 `hasWireAssertions` 阻止 `KernelGenericFlat` 绕过带断言方向。

**按规范内容摘要为自定义协议担保 `SameProtocolPassthrough`。** `protocolPassthroughContentDigest` 对线协议文档、约束、表达式与映射语义做规范 JSON 哈希，剥离身份与端点元数据（`spec.id`/`name`/`version`/`family`/`wireVersion`/`operations`、样例、`verificationScopes`、`agent`）。运行期专化时，摘要命中嵌入式 Chat 或 Anthropic 预置的自定义协议自动置 `SameProtocolPassthrough: true`；修改任意默认规则或语义表达式即摘要不匹配并安全关闭快路径。

**打通 `anthropic → chat` 并补齐 Anthropic `thinking_delta` / `input_json_delta` 钩子。** `encodeConvertedFrame` 仅在目标声明 `semanticRanges` 时捕获 `rangeOrigin`；`NativeEncodeAnthropicStreamEvent` 移除过时的 `event.continuation != nil` 提前退出（只看 `options.continuation.HasPending()`）；`encodeFramesAfterCheck` 以 `options.packageTransaction == nil` 守卫原生流钩子，避免与跨多事件事务（如 Chat 工具分片解码出的 `[ItemSnapshot, ItemDelta]`）冲突。`NativeEncodeAnthropicStreamEvent` 与 `NativeConsumeAnthropicReceipt` 新增稳态 `thinking_delta` 与 JSON 追踪的 `input_json_delta` 支持，并经双跑字节/状态差分测试锁定。

## Measurements

Windows 11、Go 1.27.2、`GOMAXPROCS=2`，生产执行路径（`ELYSIA_CONVERSION_HTTP_EXECUTION=production`）。基线 `2f11f167` 与第四阶段末 `9d6f23a3` 各自从干净源码树构建测试二进制，背靠背交替运行；短场景每轮 4,096 个请求（`gemini-short` 与原生档二分每侧 12–18 个样本，其余每侧 9 个），流式场景每轮 512 个、每侧 9 个，取中位数。

进程 CPU 时间来自操作系统，按系统计时器量化，而且同一份代码在不同时段的读数会漂移：原生档同协议短场景（约 0.15–0.2 ms/请求）的漂移达 ±15–30%，把十个提交的二进制交替运行，在任何一处提交上都看不出台阶。所以下表只把分配次数和流式两个方向的 CPU 当作结论，短场景的 CPU 只报告「没有可辨变化」。

| 场景 | CPU ms/请求 | 分配次数/请求 | KiB/请求 |
| --- | ---: | ---: | ---: |
| `responses-short` | 0.965 → 0.992（无可辨变化） | 3,079 → 2,867（−6.9%） | 298.0 → 294.9 |
| `gemini-short` | 0.807 → 0.834（无可辨变化） | 2,785 → 2,594（−6.9%） | 262.7 → 258.6 |
| `chat-responses` | 0.534 → 0.504（无可辨变化） | 1,248 → 1,201（−3.7%） | 140.1 → 139.7 |
| `history256k` | 2.026 → 1.980（无可辨变化） | 6,399 → 6,141（−4.0%） | 1,569.5 → 1,559.9 |
| `chat-short` | 漂移之内 | 398 → 397 | 39.0 → 39.0 |
| `anthropic-short` | 漂移之内 | 420 → 418 | 43.5 → 43.5 |

流式夹具（256 帧）：

| 流方向 | CPU ms/请求 | KiB/请求 | 分配次数/请求 |
| --- | ---: | ---: | ---: |
| `anthropic → chat`，256 B 帧 | 18.10 → 7.48（−58.7%） | 6,275 → 3,081（−50.9%） | 57,924 → 20,148（−65.2%） |
| `anthropic → chat`，4 KiB 帧 | 34.70 → 21.79（−37.2%） | 25,307 → 19,091（−24.6%） | 59,542 → 21,863（−63.3%） |
| `chat → anthropic`，256 B 帧（对照） | 7.60 → 7.17（无可辨变化） | 3,141 → 3,123 | 20,971 → 20,771（−1.0%） |

## Alternatives considered

**为 Responses 与 Gemini 编写手写原生内核。** 否决：维护与边界差分成本高且只惠及两个内置协议；通用 VM 优化对所有声明式协议自动生效。

## Consequences

所有走 VM 的声明式协议均自动获得断言守卫剪枝与 tape 直出：所测场景的分配次数下降 3.7%–6.9%，短场景的 CPU 没有可辨变化；仅修改 ID 或端点的 Chat/Anthropic 自定义克隆协议可自动享受同协议快路径，改过规则语义则安全回退；`anthropic → chat` 流式的 CPU、分配次数与分配字节数都大幅下降，分配次数与 `chat → anthropic` 持平，且 Anthropic 思考/工具参数增量流全部原生化。
