# 请求用户标识的声明迁移边界

> 历史记录：本文描述的是 DSL 3 / schema 5 之前的实现，现行说明见 [protocol-dsl3.md](protocol-dsl3.md)。

Chat和Responses的Mapping以JSON表达`parameters.user`与`parameters.anthropic_metadata.user_id`
到线格式`user`的对应关系，没有新增Go供应商分支或原语。下文的“草案”和对照结果记录的是迁移阶段的状态。

- 已有`user`（包括null）优先；缺失时才取metadata中的user_id。
- metadata为对象时只允许user_id。两标识同时存在时必须一致，不能覆盖真实冲突。
- 双方字符串使用解码后的值相等；其它raw值直接读取叶子后stringify再比较，保留数字拼写、
  对象顺序和空白差异。不得先装入新容器导致这些表示被规范化。
- 旧raw入口忽略非对象metadata的行为继续保留；公开typed入口的既有hint校验不变。

字符串等价的独立正确性修复是`f3a5fafa / dev.80`，其接受边界记录见
[用户身份修复](user-identity-equivalence-2026-10-30.md)。这里的声明迁移不再扩大该授权。

## 差分结果及未闭合项

首次采集两草案共50项新增比较：34项成功输出字节完全相等；14项均拒绝但诊断仍不同；
2项明确保留typed空白null的接受差异。当时的共享测试入口和旧编码器对照已随DSL 3重写删除，
这些比较无法重跑。

旧直接编码的冲突为`unsupported_capability / wire`，声明effects为
`conversion_rejected / mapping.effects`。未知metadata的旧路径还包含实际成员名，
新effect目前固定到metadata对象。新两个guard按unknown→conflict排列，已有effects相对
顺序不变；尚未闭合旧renderer跨阶段、多故障的完整首错顺序。

另有一个已实测的合法typed输入：`user`的Value保存` null `，metadata的user_id保存`null`。
旧编码器对非字符串仍比较原JSON字节，因而拒绝；typed DSL读取已去掉外围空白，草案接受并
输出`user:null`。两个目标均复现。此差异没有通过更新旧期望或增加raw读取框架隐藏，也不能
因为其只涉及空白就当成行为相等。

用户随后批准独立修复，dev.81使两个null按空值比较，关闭上述2项接受差异；当前50项中
36项成功输出字节相等，14项诊断仍未闭合。原数据与旧拒绝日志保留，详见
[独立null修复](user-identity-equivalence-2026-10-30.md)。这不代表全部协议迁移已经完成。

证据位于`.tmp-dev/tracking-user-migration-2026-10-30/`，包括50个子场景的输出与错误记录、
完整迁移定向日志。全部标识为合成数据；未运行真实供应商或本切片的性能测量。
