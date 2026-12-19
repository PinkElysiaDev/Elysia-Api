package storage

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const customPlatformPrefix = "custom:"

type Store struct {
	*LogStore
	db         *sql.DB
	codec      *secretCodec
	path       string
	generation atomic.Int64
	closeOnce  sync.Once
	closeErr   error
	// continuationHits and continuationMisses count lookups in memory between
	// flushes; continuationFlushMu serializes DB flushes and stats reads so
	// ContinuationStats never observes a partially flushed window.
	continuationFlushMu                                         sync.Mutex
	continuationHits, continuationMisses, continuationFlushedAt atomic.Int64
}

// LogStore owns only diagnostic and usage data, in a separate SQLite file.
type LogStore struct {
	db               *sql.DB
	readDB           *sql.DB
	usageInsert      *sql.Stmt
	usageInsertBatch *sql.Stmt
	usageRollup      *sql.Stmt
	path             string
	closeOnce        sync.Once
	closeErr         error
	// rollupReady：小时级预聚合已完成回填，聚合查询可走 rollup 路径。
	rollupReady atomic.Bool
	rollupMu    sync.Mutex // 序列化回填执行（防重复启动）
	rollupWG    sync.WaitGroup
	// rollupCtx 在 Close 时取消，让后台回填在关库前退出。
	rollupCtx      context.Context
	rollupCancel   context.CancelFunc
	usageWriteSeq  atomic.Uint64
	systemWriteSeq atomic.Uint64
}

// SourceProtocolStrategy 决定多协议模型源在路由时的协议选择优先级。
type SourceProtocolStrategy string

const (
	// ProtocolStrategyNativeFirst 优先命中与客户端入站协议相同的上游协议（零转换损耗），其余按列表顺序回退。
	ProtocolStrategyNativeFirst SourceProtocolStrategy = "native-first"
	// ProtocolStrategyPriority 严格按模型源配置的协议列表顺序路由。
	ProtocolStrategyPriority SourceProtocolStrategy = "priority"
)

// SourceProtocol 声明模型源启用的一种上游 API 协议及可选地址覆写。
type SourceProtocol struct {
	Platform string `json:"platform"`
	// BaseURL 可选：留空时共用模型源主 BaseURL；以 "/" 结尾时不拼接协议路径。
	BaseURL string `json:"baseUrl,omitempty"`
}

// SourceFetchEndpoint 声明一条自定义模型列表拉取地址。
type SourceFetchEndpoint struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	// URL 为拉取地址；以 "/" 结尾时按完整路径请求，不拼接协议 models 路径。
	URL     string `json:"url"`
	Enabled bool   `json:"enabled"`
	Note    string `json:"note,omitempty"`
}

type ModelSource struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	BaseURL         string  `json:"baseUrl"`
	APIKey          string  `json:"apiKey,omitempty"`
	Platform        string  `json:"platform"`
	Enabled         bool    `json:"enabled"`
	AutoFetchModels bool    `json:"autoFetchModels"`
	ManualModels    []Model `json:"manualModels,omitempty"`
	// FetchBaseURL 为单拉取地址兼容字段；多拉取地址由 FetchEndpoints 承载。
	FetchBaseURL string `json:"fetchBaseUrl,omitempty"`
	// APIKeys 为多 Key 配置：空列表 = 单 key 模式（用 APIKey 字段）。
	// 存储 JSON 数组整体加密；KeyStrategy 决定调度方式。
	APIKeys     []SourceAPIKey    `json:"apiKeys,omitempty"`
	KeyStrategy SourceKeyStrategy `json:"keyStrategy,omitempty"`
	// CacheSynthesis 让网关为声明 cache.breakpoints 的上游补结构断点。
	// 默认关闭：开启会改变发往上游的请求体，属显式的运维选择。
	CacheSynthesis bool `json:"cacheSynthesis,omitempty"`
	// Protocols 为源启用的有序上游协议列表；空时兼容旧单字段 Platform。
	Protocols []SourceProtocol `json:"protocols,omitempty"`
	// ProtocolStrategy 控制多协议源的路由顺序，默认 native-first。
	ProtocolStrategy SourceProtocolStrategy `json:"protocolStrategy,omitempty"`
	// FetchEndpoints 为自定义模型拉取地址列表；空时按源已启用协议自动推导。
	FetchEndpoints []SourceFetchEndpoint `json:"fetchEndpoints,omitempty"`
	CreatedAt      time.Time             `json:"createdAt"`
	UpdatedAt      time.Time             `json:"updatedAt"`
}

// NormalizePlatformString 统一规范化协议平台标识，保留 custom:<id> 的 ID 大小写。
func NormalizePlatformString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) >= len(customPlatformPrefix) && strings.EqualFold(trimmed[:len(customPlatformPrefix)], customPlatformPrefix) {
		return customPlatformPrefix + strings.TrimSpace(trimmed[len(customPlatformPrefix):])
	}
	return strings.ToLower(trimmed)
}

// ProtocolIDFromPlatform 从 custom:<id> 形式的平台标识中提取协议 ID。
func ProtocolIDFromPlatform(platform string) (string, bool) {
	normalized := NormalizePlatformString(platform)
	if !strings.HasPrefix(normalized, customPlatformPrefix) {
		return "", false
	}
	id := strings.TrimSpace(strings.TrimPrefix(normalized, customPlatformPrefix))
	return id, id != ""
}

// Normalize 统一规范化模型源的多协议、多拉取地址与按 Key 协议配置，
// 并双向同步主兼容字段（Platform、FetchBaseURL），确保上下游读取一致。
func (s *ModelSource) Normalize() {
	s.BaseURL = strings.TrimSpace(s.BaseURL)
	s.FetchBaseURL = strings.TrimSpace(s.FetchBaseURL)
	s.Platform = NormalizePlatformString(s.Platform)

	s.Protocols = normalizeSourceProtocols(s.Protocols, s.Platform)
	if len(s.Protocols) > 0 {
		s.Platform = s.Protocols[0].Platform
	} else {
		s.Platform = ""
	}

	if s.ProtocolStrategy != ProtocolStrategyPriority {
		s.ProtocolStrategy = ProtocolStrategyNativeFirst
	}

	s.FetchEndpoints = normalizeFetchEndpoints(s.FetchEndpoints, s.FetchBaseURL, s.Platform)
	s.FetchBaseURL = firstEnabledFetchURL(s.FetchEndpoints)

	for i := range s.APIKeys {
		s.APIKeys[i].Protocols = normalizePlatformList(s.APIKeys[i].Protocols)
	}
}

func normalizeSourceProtocols(entries []SourceProtocol, legacyPlatform string) []SourceProtocol {
	if len(entries) == 0 && legacyPlatform != "" {
		return []SourceProtocol{{Platform: legacyPlatform}}
	}
	normalized := make([]SourceProtocol, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		platform := NormalizePlatformString(entry.Platform)
		if platform == "" || seen[platform] {
			continue
		}
		seen[platform] = true
		normalized = append(normalized, SourceProtocol{
			Platform: platform,
			BaseURL:  strings.TrimSpace(entry.BaseURL),
		})
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func normalizeFetchEndpoints(entries []SourceFetchEndpoint, legacyFetchBaseURL, primaryPlatform string) []SourceFetchEndpoint {
	if len(entries) == 0 && legacyFetchBaseURL != "" && primaryPlatform != "" {
		return []SourceFetchEndpoint{{
			ID:       "fetch-1",
			Platform: primaryPlatform,
			URL:      legacyFetchBaseURL,
			Enabled:  true,
		}}
	}
	normalized := make([]SourceFetchEndpoint, 0, len(entries))
	seenIDs := make(map[string]bool, len(entries))
	for i, entry := range entries {
		rawURL := strings.TrimSpace(entry.URL)
		if rawURL == "" {
			continue
		}
		id := strings.TrimSpace(entry.ID)
		if id == "" || seenIDs[id] {
			id = fmt.Sprintf("fetch-%d", i+1)
		}
		seenIDs[id] = true
		normalized = append(normalized, SourceFetchEndpoint{
			ID:       id,
			Platform: NormalizePlatformString(entry.Platform),
			URL:      rawURL,
			Enabled:  entry.Enabled,
			Note:     strings.TrimSpace(entry.Note),
		})
	}
	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func firstEnabledFetchURL(entries []SourceFetchEndpoint) string {
	for _, entry := range entries {
		if entry.Enabled && entry.URL != "" {
			return entry.URL
		}
	}
	return ""
}

func normalizePlatformList(platforms []string) []string {
	if len(platforms) == 0 {
		return nil
	}
	out := make([]string, 0, len(platforms))
	seen := make(map[string]bool, len(platforms))
	for _, raw := range platforms {
		platform := NormalizePlatformString(raw)
		if platform == "" || seen[platform] {
			continue
		}
		seen[platform] = true
		out = append(out, platform)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// EffectiveProtocols 返回源当前启用的有序协议列表（兼容未先调用 Normalize 的旧构造）。
func (s ModelSource) EffectiveProtocols() []SourceProtocol {
	return normalizeSourceProtocols(s.Protocols, NormalizePlatformString(s.Platform))
}

// EffectiveBaseURL 解析某协议在当前源下的生效 BaseURL：协议有独立覆写时优先覆写，否则共用源主 BaseURL。
func (s ModelSource) EffectiveBaseURL(platform string) string {
	target := NormalizePlatformString(platform)
	for _, entry := range s.EffectiveProtocols() {
		if entry.Platform == target && entry.BaseURL != "" {
			return entry.BaseURL
		}
	}
	return strings.TrimSpace(s.BaseURL)
}

// EffectiveProtocolStrategy 返回规范化后的多协议路由策略。
func (s ModelSource) EffectiveProtocolStrategy() SourceProtocolStrategy {
	if s.ProtocolStrategy == ProtocolStrategyPriority {
		return ProtocolStrategyPriority
	}
	return ProtocolStrategyNativeFirst
}

// HasCustomFetchEndpoints 报告源是否显式配置了自定义模型拉取地址列表。
func (s ModelSource) HasCustomFetchEndpoints() bool {
	return len(s.FetchEndpoints) > 0 || strings.TrimSpace(s.FetchBaseURL) != ""
}

// EffectiveFetchEndpoints 返回已启用的自定义模型拉取地址。
func (s ModelSource) EffectiveFetchEndpoints() []SourceFetchEndpoint {
	entries := normalizeFetchEndpoints(s.FetchEndpoints, strings.TrimSpace(s.FetchBaseURL), NormalizePlatformString(s.Platform))
	enabled := make([]SourceFetchEndpoint, 0, len(entries))
	for _, entry := range entries {
		if entry.Enabled {
			enabled = append(enabled, entry)
		}
	}
	return enabled
}

// EffectiveKeys 过滤停用和空 Key；仅未配置 Key 池时回退 APIKey。
func (s ModelSource) EffectiveKeys() []SourceAPIKey {
	enabled := make([]SourceAPIKey, 0, len(s.APIKeys))
	for _, key := range s.APIKeys {
		if !key.Disabled && strings.TrimSpace(key.Value) != "" {
			if s.AutoFetchModels {
				key.AllowedModels = nil
			} else {
				key.FetchedModels = nil
			}
			key.Protocols = normalizePlatformList(key.Protocols)
			enabled = append(enabled, key)
		}
	}
	if len(s.APIKeys) > 0 {
		return enabled
	}
	if strings.TrimSpace(s.APIKey) != "" {
		return []SourceAPIKey{{Value: s.APIKey}}
	}
	return nil
}

// SourceAPIKey 是模型源多 Key 配置中的一条。
type SourceAPIKey struct {
	Value    string `json:"value"`
	Note     string `json:"note,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	// Protocols 限制该 Key 仅可用于指定协议（custom:<id>）；空切片表示允许源的全部已启用协议。
	Protocols []string `json:"protocols,omitempty"`
	// FetchedModels 是发现集；nil 表示尚未发现，空数组表示无可用模型。
	FetchedModels []string `json:"fetchedModels"`
	// AllowedModels 仅用于手动源的模型分配；nil 不限制，空数组表示全部禁用。
	AllowedModels []string `json:"allowedModels"`
}

// KeyAllowsModel 匹配 Key 的有效模型集合；nil 表示未限制。
func (k SourceAPIKey) KeyAllowsModel(modelID string) bool {
	return (k.FetchedModels == nil || slices.Contains(k.FetchedModels, modelID)) &&
		(k.AllowedModels == nil || slices.Contains(k.AllowedModels, modelID))
}

// KeyAllowsProtocol 报告 Key 是否允许用于给定协议；未限制（空）时对所有已启用协议放行。
func (k SourceAPIKey) KeyAllowsProtocol(platform string) bool {
	if len(k.Protocols) == 0 {
		return true
	}
	target := NormalizePlatformString(platform)
	for _, allowed := range k.Protocols {
		if NormalizePlatformString(allowed) == target {
			return true
		}
	}
	return false
}

// SourceKeyStrategy 是源级 key 调度策略。
//
//	single（默认）/ round-robin / random / priority（按列表顺序，失败先轮换 key）。
type SourceKeyStrategy string

const (
	KeyStrategySingle     SourceKeyStrategy = "single"
	KeyStrategyRoundRobin SourceKeyStrategy = "round-robin"
	KeyStrategyRandom     SourceKeyStrategy = "random"
	KeyStrategyPriority   SourceKeyStrategy = "priority"
)

type Model struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	SourceID         string `json:"sourceId,omitempty"`
	SourceName       string `json:"sourceName,omitempty"`
	BaseURL          string `json:"baseUrl"`
	APIKey           string `json:"apiKey,omitempty"`
	Platform         string `json:"platform"`
	Type             string `json:"type"`
	MaxTokens        int    `json:"maxTokens"`
	VisionCapable    bool   `json:"visionCapable"`
	ToolsCapable     bool   `json:"toolsCapable"`
	StructuredOutput bool   `json:"structuredOutput"`
	ThinkingMode     string `json:"thinkingMode"`
	Available        bool   `json:"available"`
	// Enabled 是用户手动启停开关（方向4），与 Available（健康检测自动翻转）分离：
	// 模型可被调度 = Enabled && Available。
	Enabled bool `json:"enabled"`
	// Origin 标记行的来源：fetched（上游拉取，随刷新合并替换）/ manual
	// （手动模型或用户显式创建，刷新永不触碰、上游消失也不删）。
	Origin string `json:"origin"`
	// CapabilitySource 标记能力字段的填充来源：''（未知/默认）、'catalog'
	// （models.dev 目录自动回填，刷新可覆盖）、'manual'（用户手改，刷新保留）。
	CapabilitySource string    `json:"capabilitySource"`
	LastCheckedAt    time.Time `json:"lastCheckedAt"`
}

// Identifier 返回上游调用 ID，Name 只用于显示。
func (m Model) Identifier() string {
	return m.ID
}

type ModelGroup struct {
	ID                    string   `json:"id"`
	Name                  string   `json:"name"`
	Enabled               bool     `json:"enabled"`
	Models                []string `json:"models"`
	Strategy              string   `json:"strategy"`
	MaxRetries            int      `json:"maxRetries"`
	RetryInterval         int      `json:"retryInterval"`
	MaxConcurrency        int      `json:"maxConcurrency,omitempty"`
	DailyLimitMaxRequests int      `json:"dailyLimitMaxRequests,omitempty"`
	DailyLimitMaxTokens   int      `json:"dailyLimitMaxTokens,omitempty"`
	Type                  string   `json:"type"`
	MaxTokens             int      `json:"maxTokens,omitempty"`
	VisionCapable         bool     `json:"visionCapable"`
	ToolsCapable          bool     `json:"toolsCapable"`
}

type APIToken struct {
	Name          string   `json:"name"`
	Token         string   `json:"token,omitempty"`
	Enabled       bool     `json:"enabled"`
	AllowedGroups []string `json:"allowedGroups"` // 允许访问的模型组名称；空表示不限制（可访问全部）
	// Scopes 是端点级作用域（如 "agent"=可控制 AI 助手）。空表示只能
	// 调用推理接口——与 allowedGroups（模型组维度）正交。
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// TokenScopeAgent 允许控制 AI 助手（REST/MCP/A2A 三个远程面）。
const TokenScopeAgent = "agent"

// NormalizeScopes 清洗作用域列表：去空白、去重、丢弃未知值——写路径统一
// 调用，保证落库的 scopes 只含认识的键。
func NormalizeScopes(scopes []string) []string {
	seen := make(map[string]bool, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		scope = strings.ToLower(strings.TrimSpace(scope))
		if scope != TokenScopeAgent || seen[scope] {
			continue
		}
		seen[scope] = true
		out = append(out, scope)
	}
	return out
}

// HasScope 报告令牌是否具备指定作用域。
func (t APIToken) HasScope(scope string) bool {
	for _, item := range t.Scopes {
		if item == scope {
			return true
		}
	}
	return false
}

type UsageQuery struct {
	From   time.Time
	To     time.Time
	Limit  int
	Offset int
	// Status 可选 success / failed；StatusCode 非零时精确状态码优先。
	Status     string
	StatusCode int
	// Canonical filters use IN clauses for both single and multiple selections.
	KeyNames   []string
	GroupNames []string
	ModelNames []string
	SourceIDs  []string
	// orphanTimestamps：只查 started_ms<=0 的坏时间戳行（内部使用，不对外暴露）。
	orphanTimestamps bool
}

// UsageDailyBucket 趋势图的单日聚合行。Date 是请求方时区的本地日（YYYY-MM-DD）。
type UsageDailyBucket struct {
	Date            string `json:"date"`
	Requests        int    `json:"requests"`
	SuccessRequests int    `json:"successRequests"`
	FailedRequests  int    `json:"failedRequests"`
	InputTokens     int    `json:"inputTokens,omitempty"`
	OutputTokens    int    `json:"outputTokens,omitempty"`
	CacheHitTokens  int    `json:"cacheHitTokens,omitempty"`
	// CacheCreationTokens 是缓存创建 token 数；未上报的行贡献 0（见 UsageReport*
	// 掩码）。与 cacheHitTokens 同口径，只累计成功记录。
	CacheCreationTokens int            `json:"cacheCreationTokens,omitempty"`
	Tokens              int            `json:"tokens"`
	ModelTokens         map[string]int `json:"modelTokens,omitempty"`
}

// UsageModelBucket 按模型的聚合行（热门模型 / 明细表）。
type UsageModelBucket struct {
	Model    string `json:"model"`
	Requests int    `json:"requests"`
	Failed   int    `json:"failed"`
	Tokens   int    `json:"tokens"`
}

// UsagePulsePoint 短窗脉搏的一个时间桶（RPM / 时延）。
// T 是该桶起始时刻的 Unix 毫秒（与 utcOffsetMinutes 对齐后再折回 UTC）。
type UsagePulsePoint struct {
	T             int64   `json:"t"`
	Requests      int     `json:"requests"`
	AvgDurationMs float64 `json:"avgDurationMs"`
	P95DurationMs float64 `json:"p95DurationMs"`
	TotalTokens   int64   `json:"totalTokens,omitempty"`
}

// UsagePulseWindow 是整段 [from, to) 窗口的汇总（请求数 / 平均耗时为全量；
// P95 在样本 ≤ 16384 时精确，超出为蓄水池估算，不是各桶 P95 的加权平均）。
type UsagePulseWindow struct {
	Requests      int     `json:"requests"`
	AvgDurationMs float64 `json:"avgDurationMs"`
	P95DurationMs float64 `json:"p95DurationMs"`
	TotalTokens   int64   `json:"totalTokens"`
}

// UsagePulseResult 短窗脉搏：分桶序列 + 窗口级汇总。
type UsagePulseResult struct {
	Points []UsagePulsePoint `json:"points"`
	Window UsagePulseWindow  `json:"window"`
}

// UsageModelDailyBucket 某本地日某个模型的请求数。
// Other 为 true 时表示 Top N 之外的合计，Model 为空，展示文案由调用方决定。
type UsageModelDailyBucket struct {
	Date     string `json:"date"`
	Model    string `json:"model"`
	Requests int    `json:"requests"`
	Other    bool   `json:"isOther,omitempty"`
}

// usage_report_mask 位含义：记录该行的计数是否来自上游真实上报。缺位 = 上游
// 未报告（不得当作零），置位 = 上游确实报告了该计数（可能是零）。命中率的
// 分子分母只有在相应位置位时才可比。
const (
	UsageReportInput    = 1 << 0 // input_tokens 来自上游上报
	UsageReportCacheHit = 1 << 1 // cache_hit_tokens 来自上游上报
	UsageReportCreation = 1 << 2 // cache_creation_tokens 来自上游上报
)

type UsageLogItem struct {
	RequestID           string    `json:"requestId"`
	StartedAt           time.Time `json:"startedAt"`
	KeyName             string    `json:"keyName"`
	KeyHash             string    `json:"keyHash"`
	RequestedModelGroup string    `json:"requestedModelGroup"`
	GroupName           string    `json:"groupName"`
	ModelName           string    `json:"modelName"`
	SourceID            string    `json:"sourceId,omitempty"`
	Platform            string    `json:"platform"`
	SourceFormat        string    `json:"sourceFormat"`
	TargetFormat        string    `json:"targetFormat"`
	RelayMode           string    `json:"relayMode"`
	ResponsesMode       string    `json:"responsesMode"`
	UsageSource         string    `json:"usageSource"`
	Stream              bool      `json:"stream"`
	StatusCode          int       `json:"statusCode"`
	Error               string    `json:"error,omitempty"`
	FirstByteMs         int64     `json:"firstByteMs"`
	DurationMs          int64     `json:"durationMs"`
	InputTokens         int       `json:"inputTokens"`
	OutputTokens        int       `json:"outputTokens"`
	TotalTokens         int       `json:"totalTokens"`
	CacheHitTokens      int       `json:"cacheHitTokens"`
	// CacheCreationTokens 是缓存创建 token 数；仅当 UsageReportMask 的
	// UsageReportCreation 位置位时才代表上游上报值。历史行保持 0 且未置位。
	CacheCreationTokens int `json:"cacheCreationTokens"`
	// UsageReportMask 见 UsageReport* 位常量：区分「上游未上报」与「上报为零」。
	UsageReportMask   int  `json:"usageReportMask"`
	RequestTruncated  bool `json:"incomingBodyTruncated"`
	ResponseTruncated bool `json:"providerResponseTruncated"`
}

type SystemLog struct {
	ID        int64     `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
	Fields    string    `json:"fields,omitempty"`
}
