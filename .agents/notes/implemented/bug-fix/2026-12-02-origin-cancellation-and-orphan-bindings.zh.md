# Agent Note: MCP Origin 精确校验、取消的轮次一致收尾、远程会话接口口径统一、孤儿绑定级联清理

Status: implemented

## Problem

对 `backend/server`、`backend/agent`、`backend/storage` 做了一轮逐条复核，下面几处成立并修复；每处都先读代码确认，不成立的不改。收尾验证又暴露出两处本轮引入与既有共存的缺陷，一并修复：

- 转换记忆化的键只含**包哈希**：计数操作在同一修订内部编译自己的请求程序，与生成操作共享包哈希。生成的转换一旦进缓存，计数继承生成的参数默认值（`max_output_tokens`），计数的线校验以 `invalid_input at /max_tokens` 拒绝每个计数请求。冒烟矩阵在收尾时抓到，二分定位到记忆化提交。
- VM 直连写入器的 `forward` 校验状态**内嵌在磁带里**，而磁带的归还发生在 `buildSlotWireEmission` 返回时；发射部件在这之后才被校验，`materializeMatching` 与 `wireProof` 读写的是已归还的内存。race 探测器抓到另一个请求的解码复用同一盘磁带时的数据竞争。

- `mcpOriginAllowed` 用字符串前缀判断本机回环：`http://localhost:`、`http://127.0.0.1:`、`http://[::1]:`。`http://localhost:80.evil.com` 与 `http://localhost:80@evil.com` 都能通过。`serveMCPRequest` 不判空就读取连接的本地地址。
- WebSocket 会话的每次读写都把操作上下文的截止时间设到连接上，上下文取消后截止时间留在那里；会话引擎按帧传入带空闲超时的上下文，一次读超时之后，收尾的帧与关闭握手立即失败。`Ping` 在上下文没有截止时间时把零值时间传给控制帧写入。
- Agent：工具批次之间不检查取消，停止之后这一批里剩下的工具照常启动，并以「轮次失败」收尾；`emitTerminal` 等待的是已经取消的轮次上下文，事件缓冲区满时终态事件立即被丢弃；持久化的工具结果回放给模型时固定保留头部，而实时路径按工具声明的方向截断（`elysia_cli` 声明保留尾部）。
- `POST /api/agent/sessions` 绑的是面板的创建函数，不继承最近会话的设置，与 MCP、A2A 不一致，也与 `remote-agent-api.md` 的描述不一致。创建会话不校验 `thinkingEffort` 与 `maxModelCalls`，标题不截断。更新不存在的会话返回 500。远程列表与详情不做「库里残留的 running」对账。
- `elysia protocol rollback` 调的是 `Activate`，且 `activate`/`rollback` 之后不清路由缓存。工具能力探测失败时用量记录里没有错误，提前返回的路径记成 200。
- 删除模型、删除模型组、清扫消失的模型时，`protocol_bindings` 里对应的行留下成为孤儿，每次启动被重新核验。
- `sourceRefreshJobs.run` 在持有状态锁时查库、写日志；用量目录体积统计在缓存过期时每个调用方各走一遍目录；健康检查的定时器在首轮之前创建；一个源的多个 Key 同时各起一个协程拉模型列表。
- `updateGroupTool` 三步各自提交，中途失败时已生效的成员删除不让路由缓存失效。

## Decision

- 记忆化键改用操作级 `ExecutionHash()`：它把操作名编入哈希，计数与生成在同包哈希下各持自己的转换。非计数编译实例的执行哈希回退为包哈希，键值不变。回归测试 `TestGatewayCountTokensAfterGenerateKeepsItsOwnConversion` 先红后绿。
- 发射部件导出时把 `forward` 按值拷贝到堆：一次 88 字节的分配换掉磁带别名，校验结果不变。race 复跑不再报告该处竞争。
- Origin 按 `url.Parse` 的 scheme 与主机名判断回环，带用户信息的 URL 一律拒绝，无端口的 `http://localhost` 放行；连接判空。
- 每次会话读写先清掉上一次被取消的操作留下的截止时间（已关闭的会话保留自己的截止时间）；没有截止时间的 Ping 以十秒为上限。
- `executeCalls` 在每个工具之前检查上下文并报告取消；模型循环与审批恢复把取消按「轮次已停止 / 轮次超时」报告，与模型调用被取消时一致，轮次入口已被取消时也一样。`emitTerminal` 在上下文已取消时只受五秒上限约束。工具结果回放按工具声明的 `PreviewDirection` 截断。`ResumeApproval` 在占用轮次锁之后重读会话，检查与加锁之间完成的审批不会把同一动作再执行一次。
- REST 创建走 `createRemoteAgentSession`；面板创建保持不继承。新建与更新共用同一套设置校验；标题在创建时截断；更新不存在的会话返回 404（`UpdateSessionState` 包装 `agent.ErrSessionNotFound`）。`agent.ReconciledStatus` 是面板、远程列表与远程详情共用的状态对账规则。
- 回滚调用 `Rollback`（对 schema 5 的修订它本就委托给 `Activate`，受影响的只有旧版修订），两个动作都清路由缓存。探测失败把状态与原因写进用量记录，`protocolErrorStatus` 是协议错误到 HTTP 状态的唯一映射。
- 删除模型、删除组、清扫缺席模型时在同一事务里删除绑定。
- 状态锁只保护状态；目录体积统计在进入时加锁并持有到返回，缓存未命中的调用方排队等同一次遍历；健康检查在首轮之后起定时器；每个源最多八个并发拉取。
- 组更新在进入修改段时 `defer` 清缓存，任何出口都生效。

## Testing

修复前确认失败的测试：`TestMCPOriginValidation`（前缀判断下伪造 Origin 通过）、`TestExecuteCalls_StopsBeforeNextToolAfterCancel`、`TestEmitTerminal_SurvivesCancelledContext`、`TestToolResultTurn_FollowsToolPreviewDirection`、`TestRemoteRESTAgentSessionEndpoints`（继承、400、404、状态对账）、`TestRemovingModelsAndGroupsRemovesTheirBindings`、`TestProtocolRevisionUsesDropIdleCounters`、`TestSetupGCTighteningStaysOutsideServingHandlers`（扩展为沿调用链检查）。`TestWebsocketSessionOperationStartsFromCleanDeadline` 覆盖截止时间的清理规则。`TestUsageStorageAnswersOnColdAssetCache` 直接调用 `adminUsageStorage`，要求冷缓存与热缓存两次调用都及时应答：没有其它测试触达 `GET /api/admin/usage/storage`（Playwright 套件模拟了管理接口），资产体积缓存里的自锁只有这条测试能发现。用量缓存的 URL 解析检查没有可复现的失败：Hertz 在请求行解析阶段就拒绝了无法解析的请求目标，只加了错误检查。

## Alternatives considered

**给 `affinityCache` 加条数上限。** Owner 决定不加。

**把 `BodyOnErrorOnly` 的脱敏推迟到落库前。** 没做：成功请求在捕获期仍做完整脱敏，然后被丢弃；要省掉它需要把脱敏改成惰性，改动面大，本轮不做。

**拆小 `sweepAssets` 持锁范围、`PruneLogBatch` 批量删除。** 没做：前者要改清理与写入的设计，后者是维护路径，收益不明。

## Consequences

伪造的 Origin 进不了 MCP 端点，无端口的 `http://localhost` 页面则可以访问。停止或超时的轮次不再启动剩余工具，订阅方能收到终态事件。三大远程面的建会话口径一致，文档描述成真。绑定表不再随删除累积孤儿。回滚命令对旧版修订的行为与 REST 接口一致。
