package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// 会话状态。
const (
	StatusIdle            = "idle"
	StatusRunning         = "running"
	StatusWaitingApproval = "waiting_approval"
)

// ReconciledStatus 按库里的状态与引擎的运行态给出会话状态：库里残留的
// running 而引擎已无此轮（Stop 收尾曾因取消写库失败）按 idle 呈现。
func ReconciledStatus(stored string, running bool) string {
	if running {
		return StatusRunning
	}
	if stored == StatusRunning {
		return StatusIdle
	}
	return stored
}

// 权限策略值。
const (
	PermissionAsk    = "ask"
	PermissionAlways = "always"
	PermissionNever  = "never"
)

// 门控工具的权限键。工具的 PermissionKey() 与 PermissionFor 必须共用这组
// 常量：注册表在装配时校验未知键直接报错，避免新增权限键漏改 switch 后
// 静默按 ask 处理。
const (
	PermissionKeyLiveTest = "live_test"
	PermissionKeySave     = "save"
	// PermissionKeyDelete 删除类工具单独成键：删除不可逆，即便用户放行了
	// 保存（save=always）也默认逐次确认。
	PermissionKeyDelete = "delete"
)

// KnownPermissionKey 报告权限键是否属于引擎认识的集合。
func KnownPermissionKey(key string) bool {
	switch key {
	case PermissionKeyLiveTest, PermissionKeySave, PermissionKeyDelete:
		return true
	default:
		return false
	}
}

// 会话模式。
const (
	ModeCreate = "create"
	ModeEdit   = "edit"
)

// ErrSessionRunning 会话已有轮次在跑（单会话串行约束）。
var ErrSessionRunning = errors.New("agent session already has a running turn")

var ErrEngineClosed = errors.New("agent engine is shutting down")

// ErrSessionNotFound identifies an absent session without exposing the storage driver.
var ErrSessionNotFound = errors.New("agent session not found")

// ErrNoPendingApproval 会话不在等待审批状态。
var ErrNoPendingApproval = errors.New("agent session has no pending approval")

// ErrStalePending 待批动作引用了注册表中已不存在的工具（如跨版本升级把
// 旧工具面下线后的历史审批残留）——恢复只会把整批调用按未知工具拒绝。
var ErrStalePending = errors.New("agent pending action references a removed tool")

// Settings 是会话级可调设置。
type Settings struct {
	ModelSourceID string `json:"modelSourceId"`
	ModelName     string `json:"modelName"`
	// ThinkingEnabled 为 nil 时不指定思考：请求不带推理意图，由协议映射取模型的默认档位。
	// 不使用 omitempty，确保 JSON 响应显式输出 null 而非省略字段。
	ThinkingEnabled *bool  `json:"thinkingEnabled"`
	ThinkingEffort  string `json:"thinkingEffort,omitempty"` // ''|low|medium|high|xhigh|max|adaptive
	PlanMode        bool   `json:"planMode,omitempty"`       // 计划模式：先出方案，用户确认后才允许修改/出站
	AllowLiveTest   string `json:"allowLiveTest,omitempty"`  // ask|always|never
	AllowSave       string `json:"allowSave,omitempty"`      // ask|always|never
	AllowDelete     string `json:"allowDelete,omitempty"`    // ask|always|never（删除类单独一档）
	TestAPIKeySet   bool   `json:"testApiKeySet,omitempty"`  // 只读标记：是否已配置 key（不回传明文）
	// MaxModelCalls 是单轮工具循环的模型调用上限（覆盖引擎默认）;
	// 0=用默认,取值 1..100。
	MaxModelCalls int `json:"maxModelCalls,omitempty"`
}

// Session 是引擎视角的会话聚合。TestAPIKey 由存储层读出时解密。
type Session struct {
	ID              string          `json:"id"`
	Title           string          `json:"title"`
	Mode            string          `json:"mode"` // create|edit
	ProtocolID      string          `json:"protocolId,omitempty"`
	SeedConfig      json.RawMessage `json:"seedConfig,omitempty"`   // 编辑模式的初始配置
	DraftConfig     json.RawMessage `json:"draftConfig,omitempty"`  // 最新草稿
	DraftRestore    json.RawMessage `json:"draftRestore,omitempty"` // 草稿还原点：最近一轮修改前的副本（单槽覆盖）
	Plan            []PlanStep      `json:"plan,omitempty"`         // 工作方案清单（仅待执行动作）
	PlanSummary     string          `json:"planSummary,omitempty"`  // 方案的分析摘要（已做工作的结论归纳）
	UserTurns       int             `json:"userTurns,omitempty"`    // 列表视图：用户消息条数（一轮一条）
	TotalTokens     int             `json:"totalTokens,omitempty"`  // 列表视图：assistant 用量合计
	TestBaseURL     string          `json:"testBaseUrl,omitempty"`
	TestAPIKey      string          `json:"testApiKey,omitempty"` // 已解密；不出引擎
	Settings        Settings        `json:"settings"`
	Status          string          `json:"status"`
	PendingAction   *PendingAction  `json:"pendingAction,omitempty"`
	PlanReady       bool            `json:"-"` // 本轮 update_plan 声明了定稿，工具批次结束后暂停确认
	PlanStaleRounds int             `json:"-"` // 连续多少次模型调用没有更新方案
	CreatedAt       time.Time       `json:"createdAt"`
	UpdatedAt       time.Time       `json:"updatedAt"`
}

// SessionMeta 是工具可见的会话元信息子集（不含凭证）。
type SessionMeta struct {
	ID         string          `json:"id"`
	Title      string          `json:"title"`
	Mode       string          `json:"mode"`
	ProtocolID string          `json:"protocolId,omitempty"`
	SeedConfig json.RawMessage `json:"seedConfig,omitempty"`
	Draft      json.RawMessage `json:"draft,omitempty"`
	Settings   Settings        `json:"settings"`
}

// SessionStateUpdate 是引擎运行中需要写回的会话状态增量。
type SessionStateUpdate struct {
	Status           *string         `json:"status,omitempty"`
	PendingAction    *PendingAction  `json:"pendingAction,omitempty"` // nil 且 ClearPending 时清空
	ClearPending     bool            `json:"clearPending,omitempty"`
	DraftConfig      json.RawMessage `json:"draftConfig,omitempty"`
	DraftRestore     json.RawMessage `json:"draftRestore,omitempty"` // 非 nil 时覆盖草稿还原点（单槽）
	Plan             []PlanStep      `json:"plan,omitempty"`         // 非 nil 时整体替换
	PlanSummary      *string         `json:"planSummary,omitempty"`  // 非 nil 时替换（空串=清空）
	Title            string          `json:"title,omitempty"`        // 空串表示不改
	TestBaseURL      string          `json:"testBaseUrl,omitempty"`  // 非空时更新测试目标 baseUrl
	TestAPIKey       string          `json:"testApiKey,omitempty"`   // 非空时更新测试目标 API key（存储层加密）
	SettingsPlanMode *bool           `json:"settingsPlanMode,omitempty"`
}

// Store 是引擎依赖的持久化接口（由 storage 包实现）。
type Store interface {
	// GetSession 读取会话（含解密后的测试凭证）。
	GetSession(ctx context.Context, id string) (*Session, error)
	// UpdateSessionState 写回引擎产生的状态增量。
	UpdateSessionState(ctx context.Context, id string, update SessionStateUpdate) error
	// AppendMessage 追加一条消息并返回分配的 seq。
	AppendMessage(ctx context.Context, sessionID string, role string, content any, model string, usage json.RawMessage) (int, error)
	// ListMessages 按 seq 升序返回会话全部消息。
	ListMessages(ctx context.Context, sessionID string) ([]Message, error)
	// ResetRunningSessions 把遗留的 running 会话复位为 idle（进程启动对账；
	// waiting_approval 保留——待批动作仍可恢复）。
	ResetRunningSessions(ctx context.Context) error
}

// SettingsPatch 是设置的部分更新载荷：全指针字段，仅非 nil 字段生效
// （修复「只改思考等级却清空思考开关/模型选择」的整组覆盖缺陷）。
type SettingsPatch struct {
	ModelSourceID   *string       `json:"modelSourceId,omitempty"`
	ModelName       *string       `json:"modelName,omitempty"`
	ThinkingEnabled ThinkingPatch `json:"thinkingEnabled,omitempty"`
	ThinkingEffort  *string       `json:"thinkingEffort,omitempty"`
	PlanMode        *bool         `json:"planMode,omitempty"`
	AllowLiveTest   *string       `json:"allowLiveTest,omitempty"`
	AllowSave       *string       `json:"allowSave,omitempty"`
	AllowDelete     *string       `json:"allowDelete,omitempty"`
	TestBaseURL     *string       `json:"testBaseUrl,omitempty"`
	MaxModelCalls   *int          `json:"maxModelCalls,omitempty"`
}

// ThinkingPatch 是补丁里的三态布尔：字段缺省时不改，null 表示不指定，true/false 显式设置。
type ThinkingPatch struct {
	Set   bool
	Value *bool
}

func (patch *ThinkingPatch) UnmarshalJSON(raw []byte) error {
	patch.Set = true
	if strings.TrimSpace(string(raw)) == "null" {
		return nil
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	patch.Value = &value
	return nil
}

// NormalizedMaxModelCalls 归一化单轮工具循环上限:0=用默认,有效区间 1..100
// (越界取边界)。
func NormalizedMaxModelCalls(value int) int {
	if value <= 0 {
		return 0
	}
	if value > 100 {
		return 100
	}
	return value
}

// NormalizedPermission 归一化权限值（空值视为 ask）。
func NormalizedPermission(value string) string {
	switch value {
	case PermissionAlways, PermissionNever:
		return value
	default:
		return PermissionAsk
	}
}
