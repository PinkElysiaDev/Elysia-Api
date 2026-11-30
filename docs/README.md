# 文档

[项目首页](../README.md) · **简体中文** · [English](README.en.md)

Elysia API 的部署、协议、接口和开发参考。首次使用从[快速开始](../README.md#快速开始)进入。

## 部署与运维

| 文档 | 内容 |
| --- | --- |
| [部署指南](deployment.md) | 二进制、macOS App、Docker、配置、日志、升级与恢复 |

## 协议与接入

| 文档 | 内容 |
| --- | --- |
| [Protocol v2](protocol-guide.md) | 统一引擎、编辑器、Agent、支持矩阵与迁移 |
| [DSL 3 区域与迁移](protocol-dsl3.md) | schema 5 包格式、region 证明、旧包迁移、启动与回滚 |
| [认证续传](protocol-continuation.md) | 载体提取、恢复规则与宿主交付边界 |
| [工具选项处置](protocol-tool-options.md) | strict、strictDefault 与流式提示的目标规则 |
| [工具结果处置](protocol-tool-results.md) | 写权限、结果包络与目标规则 |
| [协议历史与诊断](protocol-history-and-diagnostics.md) | 归档恢复、引用替换、取消绑定、Claude Code 和 Agent 工具能力诊断 |
| [自定义协议](protocol-definition-reference.md) | JSON 定义、字段映射、条件、流式帧和模型发现 |
| [可配置转换](conversion-implementation.md) | 规则继承、诊断、客户端输出与签名恢复 |
| [转换能力与边界](protocol-pair-guarantees.md) | 四协议主要能力、已知降级与拒绝条件 |
| [思考与存储意图](protocol-reasoning.md) | 模型能力、预算、输出上限、候选隔离与 store 决策 |
| [缓存契约](cache-usage-contracts.md) | 缓存意图、断点合成、用量字段及验证方法 |
| [预置恢复](protocol-preset-recovery.md) | 启动恢复、自定义数据保留与故障诊断 |

## 管理接口

| 文档 | 内容 |
| --- | --- |
| [管理 API](webui-api.md) | 配置、模型源、模型组、令牌、用量与日志 |
| [数据模型](webui-data-model.md) | 字段语义、标识、秘密字段、分页和类型来源 |
| [远程 Agent](remote-agent-api.md) | REST、MCP、A2A、鉴权、会话与审批 |
| [CLI 参考](agent-cli.md) | `elysia_cli` 命令、参数、批处理与限制 |
| [Agent 工具](agent-tools-catalog.md) | 工具职责、帮助来源和权限边界 |
| [Agent 审批替代](agent-superseded-approval.md) | 新指令替代待审批轮次时的历史处理 |

## 开发与验证

| 文档 | 内容 |
| --- | --- |
| [项目架构](architecture.md) | 模块职责、转发路径、Agent、会话和任务 |
| [数据库参考](storage-schema.md) | 表结构、加密、迁移与统计约束 |
| [协议验证与发布](protocol-release-readiness.md) | 测试层次、命令、真实渠道、性能与升级检查 |
| [开发指南](development.md) | 环境、本地开发、测试、交叉编译与发布产物 |
| [后端性能基准](backend-performance.md) | 分配次数、资源复用、突发内存峰值与空闲恢复的隔离测量 |
| [WebUI 开发](../packages/webui/README.md) | 前端命令、代理、构建与交互约定 |
| [macOS 验证](macos-testing.md) | 原生工具链、自动检查与真机验收 |
| [登录素材制作](../scripts/login-trace/README.md) | 提取、审图、资产校验与性能复现 |

## 历史记录

以下文档带有历史记录横幅：它们描述 DSL 3／schema 5 之前的实现，保留作过程与测量依据，现行说明见 [DSL 3 区域与迁移](protocol-dsl3.md)。

| 文档 | 内容 |
| --- | --- |
| [DSL 迁移历史与不变量](protocol-dsl-migration.md) | dev.78–dev.101 阶段的迁移过程、基线与分批状态 |
| [DSL 流式契约迁移记录](protocol-dsl-streams.md) | 2026-10-31 阶段的 Spec 流校验、状态与索引原语 |
| [声明式缓存意图处置](protocol-cache-dispositions.md) | 2026-10-29 迁移阶段的缓存处置原型 |
| [DSL 能力状态](protocol-dsl-capability-status.md) | dev.157 时的能力快照 |
| [请求用户标识的声明迁移边界](protocol-tracking-identity.md) | `parameters.user` 声明迁移的对照记录 |
| [用户标识 JSON 表示等价修复](user-identity-equivalence-2026-10-30.md) | dev.80／dev.81 的字符串与 null 表示等价修复 |
| [真实 Responses 流的后续迁移依据](protocol-stream-identity-investigation.md) | 2026-10-30 的源码与样例调查 |
| [Anthropic → Gemini 保留思考设置修复](anthropic-thinking-retention-fix-2026-10-29.md) | dev.78 的行为修复与性能对照 |

各发布版本的变更见[更新日志](../CHANGELOG.md)。

## 阅读约定

- 文档描述当前检出版本；旧版本请切换到对应 Git tag。
- 原路径为中文，`.en.md` 为英文；字段名、命令、端点和协议标识保持原样。
- `<RELAY_TOKEN>` 等尖括号内容是需要替换的占位符；带省略号的结构标为说明性片段。
- 面板令牌、推理令牌和 Agent Key 各有用途；不要混用。详见[鉴权](remote-agent-api.md#鉴权)。
- 发现差异时以路由、类型、配置加载器和测试核对；文档维护方式见[开发指南](development.md#文档维护)。
