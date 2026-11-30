# Agent 待审批轮次被新指令替代

[文档索引](README.md) · [Agent 工具与权限](agent-tools-catalog.md)

新用户指令替代待审批轮次时，旧工具调用没有对应结果，Chat 上游会收到关联不完整的历史。Agent 只处理会话快照中仍为 `waiting_approval` 的待执行尾批：先清除审批，再为每个未执行的调用追加标明“未执行”的取消结果，最后加入新的用户消息。这些工具不会被执行，已经执行过的工具结果也不会重复。空闲会话中残留的 pending 数据不被视为未执行调用。

清除审批失败时停止新轮次，不调用模型；工具结果写入失败时沿用现有的脱敏内存历史并保留失败提示，不把该结果发布为已持久化。正常轮次的历史读取和摘要时点不变；新分支复用原有的工具结果构造和用户消息渲染。

实现位于 `backend/agent/history.go` 的 `prepareTurnHistory`。`backend/agent/turn_completion_test.go` 的 `TestSupersededApprovalPersistence` 覆盖正常替代、清除失败和结果写入失败。这是请求历史完整性的行为，不改变工具权限、模型调用重试或协议转换规则。
