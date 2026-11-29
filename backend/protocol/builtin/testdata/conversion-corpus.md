# 冻结的转换语料库

`conversion-corpus-v1.json.gz` 是转换运行时修改前，从 `88bc92375e22f4a29aa59d86953d0a0d2a3080c7` 生成的只读基准。生成环境为 Windows amd64、Go 1.27.3、编译器 `2.0.0-dev.173`。文件内含版本来源、内置定义哈希及配置：请求体 32 MiB、缓冲区 8 MiB、节点 100,000、深度 64、修改 1,024、状态项 4,096、操作 ID `verification-execution`、起始时间 `1`。文件的 SHA-256 为 `e1fb7677ce635a3509456e65789f53344b679b7c763200056d245ebaaec3e72a`。

## 重放

在执行主机的 `backend` 目录运行 `go test ./protocol/builtin -run '^TestConversionCorpus' -count=1 -pgo=off`。查询成功与尝试的矩阵时，用 `-v` 单独运行 `TestConversionCorpusCoverage`。普通重放不会写入基准文件或调用 Git。

共 264 个用例、1,720 条运行记录；包含内置六个生成方向的全部 191 条 `mapping.samples`（Anthropic 48、Gemini 45、Chat Completions 41、Responses 57）。12 个有序跨协议对和 4 个同协议对均有成功的请求、响应及 SSE 转换。内置样例的直接执行与协议对转换是独立路径；基准中的拒绝仍按拒绝记录，不算转换成功。跨协议运行分别记录直接映射和适用的默认投影。额外用例涵盖请求、响应及帧的原生重放及授权失效、结构化失败、SSE 结束与损坏尾部、写入失败、256 KiB 的 Chat → Anthropic、JSON 词法及存在性区分，以及恰好达到与超出一单位的限制。

`records` 将原始线缆 JSON 和 SSE 保存为 JSON 字符串，而不是解码后的对象，因此能准确还原键顺序、数字写法、空白及转义。按顺序拼接运行记录中的 `sse` 即为输出；没有输出的批次和失败阶段仍单独记录。JSON 计数包括字节、分隔符/键/值 token、线缆节点（基准中一个 token 即一个节点）和最大容器深度。Core 值只生成稳定的检查快照；其统计是快照计数，不是内部求值开销。各阶段分别记录有序的诊断和阻塞问题。带类型的资源错误还记录实际域、指标、观测值、限制和路径。流状态项限制只返回诊断；两项及三项的用例证明了边界，不虚构该诊断未返回的观测字段。大输入通过确定性的配方生成，不额外存一份大字面量。

## 复现与差分模糊测试

不得用候选运行时重建基准。审计复现性时，只将 `conversion_corpus*_test.go` 复制到固定提交的独立干净检出中。在其 `backend` 下把 `ELYSIA_FREEZE_CONVERSION_CORPUS` 设为**尚不存在**的绝对路径，运行 `go test ./protocol/builtin -run '^TestGenerateConversionCorpus$' -count=1 -pgo=off`。生成器拒绝不同的提交、Go/编译器版本，拒绝允许名单以外的源代码变化，且不会覆盖文件。比较新旧哈希，不应为通过重放而替换基准。

在固定的旧版检出中使用 oracle 驱动构建独立基准二进制：`go test -c -pgo=off -o <absolute-oracle-exe> ./protocol/builtin`。将 `ELYSIA_CONVERSION_ORACLE_EXE` 和 `ELYSIA_CONVERSION_ORACLE_DIR` 分别指向该二进制和旧检出的 `backend/protocol/builtin`。Windows 正确性门禁要求执行 `TestFusedCorpusDistinctMutations` 和 `FuzzFusedConversionCorpusDifferential`（`-fuzztime=12x -parallel=1`），并按 SHA-256 区分不同变异、种子及超出输入范围的样本。候选请求从生产路由观测进入选定的解码路径，对照结果仍来自旧版进程。模糊测试仅覆盖 16 KiB 内的有效 UTF-8 请求、响应及 SSE，不含原始无效 UTF-8、无界输入、WebSocket 或自定义协议包。另外的网关用例覆盖原始无效 UTF-8、转义重复键、请求体大小边界及下游写入失败和取消，不扩大模糊测试范围。

## 补充效果与计量基准

`conversion-corpus-supplement-v1.json.gz` 是独立的只读基准，固定在同一基线和 v1 压缩文件的准确摘要上。两次独立生成的 SHA-256 一致，为 `6ced518081d5887ebbe9507fef6c3462a3870e8c768500ed2149a44112ee0865`。它不改变 v1 的 `rejectSites` 或线缆计数。在**候选检出**的 `backend` 下，用候选自己的仪器化运行时重放：

```powershell
go run ./protocol/builtin/testdata/conversion-paired-overlay G:/path/to/new-overlay
go test -overlay G:/path/to/new-overlay/overlay.json -tags conversion_supplement -run '^Test(ConversionSupplementReplay|FusedHostSupplementReplay)$' -count=1 -pgo=off -v ./protocol/builtin
```

两种 overlay 生成器都只在检出之外修改副本，锚点移动或重复就报错。候选生成器记录候选 VM 自己的实际扣费和保留状态操作。未修改的 `conversion-supplement-overlay` 仅给原解释器增加探针，供历史审计及独立旧侧驱动使用。普通生产构建不包含探针。审计历史冻结时，将基线 v1 测试、四个原始 `conversion_supplement*_test.go` 文件、原 overlay 工具和 v1 gzip 复制到固定提交的新检出。使用原生成器，选择 `TestGenerateConversionSupplement`，将 `ELYSIA_FREEZE_CONVERSION_SUPPLEMENT` 设为**尚不存在**的绝对路径。生成器验证提交、Go/系统/架构/编译器身份及未跟踪文件允许名单，不覆盖已有输出。

- **效果：**197/197 个主方向拒绝（补足 v1 的 132 处空白）及 49/49 个操作拒绝（Anthropic、Gemini 的 `count_tokens` 请求程序）。见证按所有者、声明位置的完整 JSON Pointer、效果下标和 ID 选择实际编译效果。隔离探针执行原谓词、所有者遍历及拒绝分支，但移除前置效果且不走入口校验。同一输入也会在完整效果列表上执行原始 `Compiled.Execute` 和强类型协议入口。能够到达的最外层：234 个协议入口（主方向 190、计数 44 个），6 个仅声明方向，6 个仅隔离效果。不将这些叫作完整网关路由。主方向和操作中复用 ID 的 92 个位置分别记录指针及 `sameRuleId`，不以相同消息或 ID 代替见证。
- **前置守卫：**仅隔离效果的记录保留了在完整方向和协议入口上实际匹配的 `metadata-hint` 或 `user-hint` 丢弃守卫。守卫先于非法值效果，并匹配同一字段上所有存在的值；默认请求投影可先移除值，而非令其到达该效果。仅声明方向的记录保留强类型入口先产生的能力拒绝（计数的输出约束、Gemini 响应/事件媒体和 OpenAI 历史保留）。这些是已冻结输入的阻断证据，不声称任意供应商路由均不可达。
- **表达式：**v1 的 398 个无 ID 位置包含 300 个 `op: reject` 表达式和 98 个控制 `diagnostic.kind: reject` 声明。补充基准记录实际表达式拒绝及编译器保留的声明位置；64/300 个有见证，其中 80 条新增探针命中 48 个不同分支。共享静态诊断签名的 67 个表达式位置分别列出冲突，不互相代记见证。表达式可能在最终恢复成功的阶段内拒绝，阶段对外结果另行记录。其余 236 个表达式和 98 个控制诊断仍只有清单，并未证明不可达。
- **实际计量：**重新运行 264 个 v1 用例，同时要求重现原逐阶段记录。补充基准按观测边界间隔比较求值步骤（包括超限的那一步）、遍历节点、求值缓冲检查次数与峰值字节、token 计量器的节点/深度及被检查的字节、可观察的生成式和反射式强类型计量字段，以及流预算报告的预检查与提交项数/字节。推测式所有者遍历仅在计量获提交时计入；失败时的冷路径重放只记录真实失败尝试。`case_tail` 记录最后一个边界后的清理等工作。v1 有 3,479 个发生步骤扣减的阶段，其中 593 个失败。额外的恰好达到/超出一单位探针覆盖通过和拒绝两类步骤条件，以及强类型语义字节计量（包括失败后的反射回退）。计数不是根据 JSON 记录或语义快照推断的。

## 成对回放

完整源码评审后，Windows 集成方在 `88bc923…` 用 `conversion_supplement,conversion_paired_oracle` 标签编译独立对照程序。复制基线测试、`conversion_paired_observation_test.go`、`conversion_paired_supplement_contract_test.go` 和 `conversion_paired_stream_oracle_test.go`，不复制候选执行代码。从旧检出的 `backend` 先生成未修改的历史 overlay，再通过绝对路径运行候选 overlay 生成器，参数为 `--extend-pinned-overlay <旧 overlay 目录>`。编译旧侧测试程序时指定 `-overlay <旧 overlay 目录>/paired-overlay.json`。扩展探针记录实际原生重放出口，不给历史 `overlay.json` 回放增加观测。对照程序核验固定提交、编译器、运行环境、测试文件允许名单和 v1 gzip 摘要。分别以 `ELYSIA_PAIRED_SUPPLEMENT_EXE`、`ELYSIA_PAIRED_SUPPLEMENT_DIR` 指定程序和洁净 `backend/protocol/builtin` 的绝对路径。在候选 overlay 和 `conversion_supplement` 下选择 `TestFusedPairedDocumentSupplement`、`TestFusedPairedStreamSupplement`。

- 文档按冻结阶段标识核对源/目标 Mapping 和策略。旧进程提供 v1 未冻结的原始请求预检、响应源记账及最终响应校验。原生修复行为按真实输出字节比较，包括冻结的模型/作用域变更和独立的去除原生授权分支。
- 冻结的流布局先读完整源序列，再分别做目标编码。旧进程独立交错执行源读入/归一化/Mapping、源重放、目标投影/重放/Mapping、适用的线缆修改、线校验、写入/提交、收尾、可选的晚失败和资源释放。成对回放逐阶段比对，记录原生候选字节和实际原生重放、线输出/SSE、用量和保留状态；源端先失败的个别线路没有冻结的目标记录。旧分阶段 supplement 仍单独全量运行，不对其区间总量做加减或重分配来构造 paired 预期。区域流计量保留真实的域名，报告不同调用，而不是将其归一化成旧版区间。

## 未覆盖

独立的 Windows 网关补充驱动分别构建固定旧版与候选进程，使用来自固定旧版样例的同一组输入，覆盖真实双向 WebSocket 文本会话、SSE 与 NDJSON 下游 framing、已刷新部分响应后的畸形帧，以及旧入口仍处于固定状态时激活新版本。该驱动比较有序负载摘要和所选用量结算证据。它**不会**产生冻结的 WebSocket 记录，也不会将完整语料库转换为网关记录。WebSocket 终止帧的写入失败或取消仅由候选回归用例覆盖，不属于旧版 socket 对照。

- 单独 v1 仍只对 65 个主方向效果做了归因。补充基准不把合并的 `policy: reject` 算作显式拒绝位置，也不声称表达式、分支或算子全覆盖。
- 语料库覆盖生成映射，不是分支或算子覆盖报告。自定义包、模型发现、token 计数、会话、任务、Agent 样例和非生成映射不属于 `mapping.samples` 的覆盖范围。可选模糊测试不填补这些空白。
- 测试在内存中使用实际的协议 SSE 读写与提交边界，不经过整个网关。真实上游、阻塞与部分套接字写入、真实 HTTP 刷新失败与尾标、时序与取消、并发激活、经认证的续接恢复及任意路由或用户策略均未覆盖。语料库不推导吞吐或内存指标。
- 补充基准不计量所有资源路径：没有逐所有者/分配器计量，没有穷尽流式保留和缓冲位置，也没有多个限制同时触发的优先级矩阵。精确边界只由具名的恰好达到/超出一单位探针证明。
