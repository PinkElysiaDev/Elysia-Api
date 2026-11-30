# Agent Note: 编译期融合协议对

Status: implemented

## Problem

协议转换不是硬编码的：`spec.json` + `mapping.json` 声明每个外部协议与 Core2 的关系，`backend/protocol/` 把声明编译成表达式树、输出计划、计量器和校验器，然后每个请求解释执行。四个内置 mapping 合计 81 个操作符、35,195 个节点，编译后常驻约 44.5 MiB。

2026-11-26 在 deploy 与 dev.173 上用 Instruments Time Profiler 测得：转换、它造成的分配、以及这些分配引发的 GC，**在全部八个场景中合计占网关 CPU 的 79–95%**。调度器唤醒、socket 写入与网络轮询合计只占 1–8%。转换内部的代价来自重复：

- 解释器每一步都做一次 `ctx.Err()` 检查（`backend/protocol/evaluation.go`，已随解释器删除）：除 `image2` 外各场景占 7–15%；
- 对刚构建好的输出再校验一遍：占 12–47%，流式最高，每个编码好的帧都被 `WireStreamValidation` 再解码一遍；
- 同一批输入字节被成员读取器、计量器、校验器依次扫描：`image2` 中 sonic `skip_one` 占 27%，`typedMeter.scanRaw` 约占 22%；
- 原生保留再编码一遍：非流式场景中除 `chat-anthropic`（1.5%）外占 14–23%；
- 分配量在 `history256k` 是正文字节的 30.6 倍，在 `stream256-cross` 是 124 倍。

此前两轮工作（第一轮渐进优化、第二轮 arena/epoch/COW 语义文档）分别只到 dev.173 的 1.01×–1.22×，以及 0.86×–1.11×。结论是：在一条由解释执行与重复遍历主导的流水线上，把通用树的复制与比较做便宜，并不能消除这些复制与比较。

## Decision

协议转换改为编译执行，不再解释执行。DSL 保持权威：作者仍为每个协议写一份 Spec 和一份 Mapping，`spec.json` + `mapping.json` 是一个协议唯一的来源。

- **由 VM 执行编译后的方向程序。** 每个映射方向（`decode_*` / `encode_*`）照旧编译为方向程序；`backend/protocol/vm` 定义指令集，`backend/protocol/vm_runtime.go` 负责执行。这是解释执行的定长指令，不是 JIT 生成的机器码。
- **Core2 只作为编译期的规范形式存在。** 表达式树用于类型检查源码并证明区域归属；请求路径上既不求值表达式树，也不构建 Core2 文档。流式场景下，网关绑定已固定包对的事件方向，目标 Mapping 以槽位形式读取源端区域，中间没有 Core2 `EventFrame`。
- **原生编解码器走快路径。** 四个预置包拥有按 hash 固定的 AOT Go 编解码器，即 `backend/protocol/builtin/codec_<id>_generated.go`，由 `backend/internal/protocolgen` 经 `backend/protocol/codegen` 从上述两份源文件生成；编译期按包 hash 选用。其余所有 DSL 3 包改为获得运行期扁平编解码器（`backend/protocol/native_specialize.go`）。编解码器没有接管的路径运行该方向编译后的 VM 指令：VM 是回退。
- **生成只是开发期步骤。** 从 `backend/protocol/builtin` 执行 `go generate` 写出编解码器。运行或激活一个包不需要 Go 工具链。
- **DSL 3 全域可融合。** 包声明 `schemaVersion: 5`、`mapping.dslVersion: 3` 与 `mapping.coreVersion: 2`；全文档 `visit` 与 `reject` 让位于声明区域的形式，无法证明的区域在其作者路径上失败。旧解释器已删除，新引擎从不执行 DSL 2：旧包必须先转换并作为 DSL 3 通过验证才能运行（导入、启动与回滚迁移见 `docs/protocol-dsl3.md`）。

## Evidence

**归因。** 此前“小请求由调度器唤醒主导（60%）、流式由 socket 写入主导（80%）”的结论来自 Go 的 CPU profiler，而它在这台 Apple 测量设备上会把大部分样本记到正在执行系统调用的线程上。一个已知分布的对照程序（写入约占 CPU 的 2%）在 pprof 里显示为写入 85%。Instruments Time Profiler 还原出了对照程序的真实分布，并且每次网关采集都与 `getrusage` 对得上（94.6–100.9%）。用它测得，`chat-short` 的唤醒占 1.0%（pprof 说 63.2%），`stream256-cross` 的写入占 1.6%（pprof 说 76.6%）。证据：`.tmp-dev/perf-attribution-2026-11-26.md`。

**网关侧杠杆，直接实测。** 每项都是临时补丁，先用 trace 确认目标 goroutine 已消失，再做五组交替的 `getrusage` A/B：用请求 context 代替 `http.Client.Timeout`、SQLite 用量写入用 `WithoutCancel`、Otter 同步执行器、缩短用量聚合等待、完全跳过用量持久化、在下一次上游读取前 flush。每一组配对区间都跨过零；全部合并最好也只有 1.07×。flush 合并甚至没有减少 `writev` 次数（每请求都是 261 次），因为上游每帧都 flush。

**外部调研**（八个网关源码、其 issue/PR、JSON 转码与编译执行的公开数据）的结论：

- **没有任何网关把用户编写的完整协议描述在启动期编译成专用执行器。** Portkey 最接近，但每次请求遍历 TypeScript 表；Bifrost 是类型化中枢加受控原生快路径；Helicone Rust 是预编译的函数注册表。Elysia 的设计没有可照搬的先例，也没有外部数据为 4× 背书。
- 有效机制是**减少物化与重复观察**，不是改变调度：simdjson 全量转换相对 DOM 只有 1.4×，Perry 的“专用”解析器因边界仍急切实体化而比通用 tape 慢 4 倍，LiteLLM 仅去掉一次重复序列化就省 0.8–1.0 ms/请求，Bifrost 专用 SSE 解码器的叶片收益在 handler 层被稀释。
- **调研建议与本案冲突**：它建议保留 Core2 作为运行时 ABI、不融合。理由是把目标先见字段前移需要 O(输入) 缓冲，且没有可维护 N×(N−1) 融合程序的先例。

这一决定认为那些条件在这里不成立，依据是本仓库的三个具体性质：输出键序本是编译期规范序，运行期不重排；`Value` 是 `{raw string}` 且数字保留词素，未修改的值是区间拷贝；输入是完整请求体而非真正的单向流，一次前向可以从任意位置取值。这三点都未经外部验证；实际交付的引擎取得了什么结果，见 Measurements。

## Measurements

2026-11-29 在 Windows 11（Core Ultra 7 270K Plus、Go 1.27.2、`GOMAXPROCS=2`）上用冻结的八场景夹具测得。基线是合并前的 deploy；内存另附与 v1.7.0 的对比。

| 指标 | 合并前的 deploy | 已交付引擎 |
| --- | ---: | ---: |
| 吞吐，逐场景 | 1× | 1.8–4.1× |
| 每请求 CPU | 基线 | −57…−83% |
| 峰值工作集 | 247–287 MiB | 126–146 MiB |
| 启动就绪 | 1.58 s | 2.63 s |

对照提案的验收标准——且是在这个基线而非 dev.173 上测的：吞吐只有部分场景达到 4×；峰值工作集约为合并前的一半，却是 v1.7.0 的 1.4–2.0×；与冻结语料逐字节一致从未得到证明，因为解释器是在没有对等性 oracle 的情况下被删除的。启动慢了约一秒。

## Alternatives considered

**DSL 保持权威但对每对写 Go 转换器。** 否决：要求激活期存在 Go 工具链，破坏自定义包的运行时编译，并把真源从一个变成两个——手写转换器与 DSL 会静默分歧。实际交付的 AOT 编解码器由 `protocolgen` 从那两份源文件派生，不存在第二真源，且只在开发期生成。

**先做网关侧（上一版计划）。** 否决：已实测并放弃，见 Evidence。

**只换执行器，保留运行时 Core2 文档（调研的建议）。** 否决：风险最低，但把成本最高的工作——物化、第二次编码、对刚建好的输出再校验——留在路径上。实测的 CPU 正是花在这些重复上，而不是分派上。

**只做字节级转码器，不构建语义文档。** 否决作为单独一层：只有当语义文档本身成为剩余成本时才值得尝试，而交付的程序已不再每请求构建这份文档。

**保留解释器作为永久差分 oracle。** 否决：会同时常驻两套产物，且两套引擎的维护成本会持续拖慢 DSL 演进。原计划改用冻结语料；该脚手架后来被移除，因此不存在对等性 oracle（[DSL 3 后续范围](../process/2026-11-30-dsl3-followup-scope.zh.md)）。

**为不可融合的构造保留物化慢路径。** 否决：会出现两个运行时引擎，且自定义包的不兼容永远不会在导入时暴露。改为 DSL 3 全域可融合，无法证明的包在其作者路径上失败，没有旧版执行回退。

## Consequences

网关 CPU 不再由转换主导：八场景夹具的吞吐是合并前的 1.8–4.1×，每请求 CPU 少 57–83%，峰值工作集约为一半。解释器连同绝大部分协议与 server 测试、以及 2026-11-16 各 note 引用的全部基准一起被删除，并且有意不恢复（[DSL 3 后续范围](../process/2026-11-30-dsl3-followup-scope.zh.md)），因此没有任何东西能自动证明新引擎与旧引擎一致。启动变慢。为 DSL 2 编写的自定义协议必须迁移，否则只能手工重写。

重写确实带来了行为变化与回归，它们靠定向检查而非 oracle 发现。单候选转换接管了客户端请求对象，于是响应 `model`、用量结构诊断和续接父节点摘要描述的是上游请求（[单候选网关请求的对象别名](../bug-fix/2026-11-30-owned-request-snapshot.zh.md)）。畸形 JSON 的错误文本变了（`invalid_input at /: invalid JSON value`）。以 Gemini 为后端时，Agent 默认的会话设置会被以 `invalid thinking level` 拒绝。没有差分 oracle，键序、数字格式、转义或诊断优先级上的分歧无法排除；[DSL 3 后续范围](../process/2026-11-30-dsl3-followup-scope.zh.md)列出的精确断言就是它的替代品。

全文档 `visit` / `reject` 不再是障碍：区域声明如今是编译的前提条件。本 note 没有关于嵌套 `phi` 节点增长的观察记录。归因证据来自一台 macOS 机器，Go 的 CPU profiler 在其上会把大多数样本记错；2026-11-29 的数字来自一台 Windows 机器，是进程级指标（吞吐、每请求 CPU、工作集），不是 profiler 占比。占比必须来自 Instruments Time Profiler，收益必须来自 `getrusage` A/B，否则下一轮会重复这一轮的错误。

## Deferred

没有针对旧引擎的逐字节对等性 oracle，也没有差分 fuzz；`coreplan` 与 `semanticmeter` 生成器无法复现各自的输出。为何保持未决见 [DSL 3 后续范围](../process/2026-11-30-dsl3-followup-scope.zh.md)。
