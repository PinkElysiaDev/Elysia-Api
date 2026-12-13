package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/bytedance/sonic/decoder"
	"github.com/bytedance/sonic/encoder"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/internal/atomicfile"
	"github.com/elysia-api/backend/internal/jsonutil"
	"github.com/elysia-api/backend/logging"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/storage"
	"github.com/maypok86/otter/v2"
	"golang.org/x/sync/singleflight"
)

// --- usage.go ---

const deferredRawBodyMaxBytes = 2 << 20

type usageBody struct {
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
}

type usageTokenUsage struct {
	InputTokens    *int `json:"inputTokens,omitempty"`
	OutputTokens   *int `json:"outputTokens,omitempty"`
	TotalTokens    *int `json:"totalTokens,omitempty"`
	CacheHitTokens *int `json:"cacheHitTokens,omitempty"`
	// CacheCreationTokens 是缓存创建 token 数。指针语义保留「上游未上报」
	// （nil）与「上报为零」（指向 0）之别，落库时据此置位 UsageReportMask。
	CacheCreationTokens *int `json:"cacheCreationTokens,omitempty"`
	EstimatedTokens     int  `json:"estimatedTokens,omitempty"`
	Estimated           bool `json:"estimated,omitempty"`
}

type usageDetail struct {
	InputTokens              *int `json:"inputTokens,omitempty"`
	OutputTokens             *int `json:"outputTokens,omitempty"`
	TotalTokens              *int `json:"totalTokens,omitempty"`
	CachedInputTokens        *int `json:"cachedInputTokens,omitempty"`
	CacheCreationInputTokens *int `json:"cacheCreationInputTokens,omitempty"`
	ReasoningTokens          *int `json:"reasoningTokens,omitempty"`
	TextInputTokens          *int `json:"textInputTokens,omitempty"`
	TextOutputTokens         *int `json:"textOutputTokens,omitempty"`
	ImageInputTokens         *int `json:"imageInputTokens,omitempty"`
	ImageOutputTokens        *int `json:"imageOutputTokens,omitempty"`
	AudioInputTokens         *int `json:"audioInputTokens,omitempty"`
	AudioOutputTokens        *int `json:"audioOutputTokens,omitempty"`
	ToolUseTokens            *int `json:"toolUseTokens,omitempty"`
	Estimated                bool `json:"estimated,omitempty"`
}

type builtinToolUsage struct {
	WebSearchCalls       int `json:"webSearchCalls,omitempty"`
	FileSearchCalls      int `json:"fileSearchCalls,omitempty"`
	ImageGenerationCalls int `json:"imageGenerationCalls,omitempty"`
	CodeInterpreterCalls int `json:"codeInterpreterCalls,omitempty"`
	ComputerUseCalls     int `json:"computerUseCalls,omitempty"`
}

type retryEvent struct {
	Attempt int    `json:"attempt"`
	Model   string `json:"model"`
	Error   string `json:"error,omitempty"`
}

type usageRecord struct {
	RequestExecution     string                     `json:"requestExecution,omitempty"`
	ResponseExecution    string                     `json:"responseExecution,omitempty"`
	IngressRevision      string                     `json:"ingressRevision,omitempty"`
	UpstreamRevision     string                     `json:"upstreamRevision,omitempty"`
	ConversionPolicyHash string                     `json:"conversionPolicyHash,omitempty"`
	CacheSynthesis       bool                       `json:"cacheSynthesis"`
	SystemStructure      *systemStructureDiagnostic `json:"systemStructure,omitempty"`
	ProtocolUsage        *protocol.Usage            `json:"protocolUsage,omitempty"`
	ProtocolResponseID   string                     `json:"protocolResponseId,omitempty"`
	ConversionIssues     []protocol.ConversionIssue `json:"conversionIssues,omitempty"`
	RequestID            string                     `json:"requestId"`
	StartedAt            time.Time                  `json:"startedAt"`
	EndedAt              time.Time                  `json:"endedAt"`
	KeyName              string                     `json:"keyName"`
	KeyHash              string                     `json:"keyHash"`
	RequestedModelGroup  string                     `json:"requestedModelGroup"`
	GroupID              string                     `json:"groupId"`
	GroupName            string                     `json:"groupName"`
	ModelID              string                     `json:"modelId"`
	ModelName            string                     `json:"modelName"`
	SourceID             string                     `json:"sourceId,omitempty"`
	Platform             string                     `json:"platform"`
	InputFormat          string                     `json:"inputFormat"`
	TargetPlatform       string                     `json:"targetPlatform"`
	SourceFormat         string                     `json:"sourceFormat,omitempty"`
	TargetFormat         string                     `json:"targetFormat,omitempty"`
	SourceEndpoint       string                     `json:"sourceEndpoint,omitempty"`
	TargetEndpoint       string                     `json:"targetEndpoint,omitempty"`
	RelayMode            string                     `json:"relayMode,omitempty"`
	ResponsesMode        string                     `json:"responsesMode,omitempty"`
	ConversionChain      []string                   `json:"conversionChain,omitempty"`
	UsageSource          string                     `json:"usageSource,omitempty"`
	RequestWarnings      []string                   `json:"requestWarnings,omitempty"`
	Stream               bool                       `json:"stream"`
	StatusCode           int                        `json:"statusCode"`
	// UpstreamHTTPStatus is the observed status of the final attempt, independent
	// of a logical generation failure carried inside a successful HTTP stream.
	UpstreamHTTPStatus int               `json:"upstreamHttpStatus,omitempty"`
	TransportFailure   *transportFailure `json:"transportFailure,omitempty"`
	Delivery           *httpDelivery     `json:"delivery,omitempty"`
	Error              string            `json:"error,omitempty"`
	// ErrorKind 是错误归类（ErrorKind* 常量），供面板筛选/展示；空表示未归类。
	ErrorKind          string           `json:"errorKind,omitempty"`
	FirstByteMs        int64            `json:"firstByteMs"`
	DurationMs         int64            `json:"durationMs"`
	Usage              usageTokenUsage  `json:"usage"`
	UsageDetail        usageDetail      `json:"usageDetail,omitempty"`
	BuiltinToolUsage   builtinToolUsage `json:"builtinToolUsage,omitempty"`
	RetryCount         int              `json:"retryCount"`
	RetryEvents        []retryEvent     `json:"retryEvents"`
	IncomingBody       usageBody        `json:"incomingBody"`
	OutgoingBody       usageBody        `json:"outgoingBody"`
	ProviderResponse   usageBody        `json:"providerResponse"`
	DownstreamResponse usageBody        `json:"downstreamResponse"`

	// downstream 是请求内的下游正文捕获状态，运行期内部使用，
	// 不参与 JSON 序列化。recordUsage 会从它回读 DownstreamResponse。
	downstream *downstreamCapture `json:"-"`
	// writeGen 与 Server.usageWriteGen 对齐；reset 递增后丢弃更早的写入。
	writeGen           uint64 `json:"-"`
	queuedPayloadBytes int64  `json:"-"`
	// bodyOpts 是本条请求生效的日志内容策略（initUsageRecord 从配置快照一次，
	// 四段 body 共用，避免热更新导致同一请求各段口径不一致）。
	bodyOpts usageBodyOptions `json:"-"`
	// assets 收集四段 body 中外置的 base64 媒体（捕获期登记、落库期写盘）。
	assets assetSink `json:"-"`
	// pendingStreamEvents 是流式请求捕获的上游事件（环形保留最后
	// StreamEventsCacheMax 条），recordUsage 物化为 ProviderResponse。
	pendingStreamEvents    []json.RawMessage `json:"-"`
	pendingStreamTruncated bool              `json:"-"`
	// deferredSanitize 为 true 表示 bodyOnErrorOnly 开启期间仅保留了原始正文，
	// 尚未执行 JSON 脱敏与媒体外置；确认落库正文前必须统一补做。
	deferredSanitize bool `json:"-"`
	// hasSanitizedDownstream 标记 DownstreamResponse 来自内部结构化载荷（如 Agent），
	// 延迟结算时必须走完整 redactJSON 而非仅做 turn-state 脱敏。
	hasSanitizedDownstream bool `json:"-"`
	// pendingDownstreamBody 暂存 handler 退出前从 Hertz 捕获的下游原始快照，
	// 延迟至 onHTTPComplete 确认最终交付状态后再决定丢弃或脱敏落盘。
	pendingDownstreamBody usageBody `json:"-"`
}

// usageBodyOptions snapshots capture policy once per request; zero disables capture.
type usageBodyOptions struct {
	maxBytes        int
	externalize     bool
	bodyOnErrorOnly bool
}

const shortTokenHashCacheCapacity = 4096

var (
	shortTokenHashMu    sync.RWMutex
	shortTokenHashCache = map[string]string{}
)

func shortTokenHash(token string) string {
	shortTokenHashMu.RLock()
	h, cached := shortTokenHashCache[token]
	shortTokenHashMu.RUnlock()
	if cached {
		return h
	}
	sum := sha256.Sum256([]byte(token))
	h = hex.EncodeToString(sum[:])[:8]
	shortTokenHashMu.Lock()
	if len(shortTokenHashCache) >= shortTokenHashCacheCapacity {
		// An entry only saves one digest, so dropping the table beats tracking age.
		shortTokenHashCache = map[string]string{}
	}
	shortTokenHashCache[token] = h
	shortTokenHashMu.Unlock()
	return h
}

func clearShortTokenHashCache() {
	shortTokenHashMu.Lock()
	shortTokenHashCache = map[string]string{}
	shortTokenHashMu.Unlock()
}

func (s *Server) initUsageRecord(ctx context.Context, c *app.RequestContext, start time.Time, body []byte, inputFormat builtin.FormatType) *usageRecord {
	record := s.newUsageRecord(c, start, inputFormat)
	record.IncomingBody = record.sanitizeBody(body)
	return record
}

func (s *Server) newUsageRecord(c *app.RequestContext, start time.Time, inputFormat builtin.FormatType) *usageRecord {
	cfg := s.usageLogConfig()
	requestID := c.GetString("requestID")
	if requestID == "" {
		requestID = usageRequestID(start)
	}
	// Correlate the delivered response with its persisted call, including local
	// conversion failures and SSE. Never reuse an untrusted client request ID.
	c.Header("X-Elysia-Request-Id", requestID)
	record := &usageRecord{
		RequestID:   requestID,
		StartedAt:   start,
		KeyName:     c.GetString("elysiaKeyName"),
		KeyHash:     c.GetString("elysiaKeyHash"),
		InputFormat: string(inputFormat),
		StatusCode:  http.StatusOK,
		bodyOpts:    usageBodyOptions{maxBytes: cfg.BodyMaxBytes, externalize: cfg.ExternalizeMedia, bodyOnErrorOnly: cfg.BodyOnErrorOnly},
		assets:      newAssetSink(requestID),
	}
	return record
}

// usageRequestID 生成带随机后缀的请求 ID：并发请求可能拿到相同的 UnixNano
// （Windows 时钟粒度下概率可观），裸纳秒时间戳会与 INSERT OR REPLACE 相互覆盖。
func usageRequestID(start time.Time) string {
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	return fmt.Sprintf("req_%d_%x", start.UnixNano(), suffix)
}

// sanitizeBody 是四段链路共用的请求体清洗入口：解析 → 脱敏 → 媒体外置 → 截断。
// 顺序关键：外置必须先于截断，否则大请求体会被拦腰截成非法 JSON，其中的
// base64 媒体也永远提不出来。maxBytes 显式为 0（不保存请求体）时返回空体；
// JSON 不可解析（非 JSON body）时退化为字节截断，保持历史语义。
func (r *usageRecord) sanitizeBody(data []byte) usageBody {
	if r.bodyOpts.maxBytes == 0 || len(data) == 0 {
		return usageBody{}
	}
	return r.sanitizeBodyText(string(data))
}

// setDownstreamJSONBody records an internally marshaled JSON downstream body
// (e.g. Agent call result) that must undergo full secret redaction when persisted.
func (r *usageRecord) setDownstreamJSONBody(data []byte) {
	r.hasSanitizedDownstream = true
	r.DownstreamResponse = r.sanitizeBody(data)
}

// sanitizeBodyText borrows immutable input only while cleaning; retained log
// text and asset metadata own their storage before this call returns.
// Under bodyOnErrorOnly, capture defers JSON parsing, redaction, and media
// extraction up to deferredRawBodyMaxBytes until settlement confirms failure.
func (r *usageRecord) sanitizeBodyText(input string) usageBody {
	if r.bodyOpts.maxBytes == 0 || input == "" {
		return usageBody{}
	}
	if r.bodyOpts.bodyOnErrorOnly && len(input) <= deferredRawBodyMaxBytes {
		r.deferredSanitize = true
		return usageBody{Content: input}
	}
	return r.sanitizeBodyTextNow(input)
}

func (r *usageRecord) sanitizeBodyTextNow(input string) usageBody {
	maxBytes := r.bodyOpts.maxBytes
	if maxBytes == 0 || input == "" {
		return usageBody{}
	}
	if value, ok := decodeUsageJSONBorrowed(input); ok {
		redactTurnStateValue(&value, 1)
		redactJSON(value)
		if r.bodyOpts.externalize {
			r.assets.extractFromValue(value)
		}
		if sanitized, err := encodeBorrowedUsageJSON(value); err == nil {
			return truncateUsageBody(sanitized, maxBytes)
		}
	}
	body := truncateUsageBody(redactUsageTurnState(input), maxBytes)
	if !body.Truncated {
		// A non-JSON fragment can be a small view into a larger input as well.
		body.Content = strings.Clone(body.Content)
	}
	return body
}

func (r *usageRecord) captureDownstreamSnapshot() {
	if r.downstream == nil || r.DownstreamResponse.Content != "" {
		return
	}
	r.pendingDownstreamBody = r.downstream.downstreamBody()
}

func (r *usageRecord) sanitizeDeferredBody(body usageBody) usageBody {
	if body.Content == "" {
		return body
	}
	sanitized := r.sanitizeBodyTextNow(body.Content)
	sanitized.Truncated = sanitized.Truncated || body.Truncated
	return sanitized
}

// finalizeDeferredBodies either discards all four bodies and pending capture
// state (successful bodyOnErrorOnly requests) or runs any deferred redaction,
// downstream body finalization, and stream event materialization.
func (r *usageRecord) finalizeDeferredBodies(dropBodies bool) {
	if dropBodies {
		r.IncomingBody = usageBody{}
		r.OutgoingBody = usageBody{}
		r.ProviderResponse = usageBody{}
		r.DownstreamResponse = usageBody{}
		r.pendingDownstreamBody = usageBody{}
		r.pendingStreamEvents = nil
		r.pendingStreamTruncated = false
		r.assets = assetSink{}
		r.deferredSanitize = false
		return
	}
	if r.assets.requestID == "" {
		r.assets.requestID = r.RequestID
	}
	if r.deferredSanitize {
		r.deferredSanitize = false
		r.IncomingBody = r.sanitizeDeferredBody(r.IncomingBody)
		r.OutgoingBody = r.sanitizeDeferredBody(r.OutgoingBody)
		r.ProviderResponse = r.sanitizeDeferredBody(r.ProviderResponse)
		if r.DownstreamResponse.Content != "" {
			if r.hasSanitizedDownstream {
				r.DownstreamResponse = r.sanitizeDeferredBody(r.DownstreamResponse)
			} else {
				r.DownstreamResponse = r.finalizeDownstreamBody(r.DownstreamResponse)
			}
		}
	}
	// 回读「返回下游」内容（第四段链路）：缓冲响应或流式写入的有界副本。
	// 仅在还没显式设置过时回填，避免覆盖特殊路径手动赋的值。
	if r.DownstreamResponse.Content == "" {
		if r.pendingDownstreamBody.Content != "" {
			r.DownstreamResponse = r.finalizeDownstreamBody(r.pendingDownstreamBody)
			r.pendingDownstreamBody = usageBody{}
		} else if r.downstream != nil {
			r.DownstreamResponse = r.finalizeDownstreamBody(r.downstream.downstreamBody())
		}
	}
	// 流式路径的 ProviderResponse 在此一次性物化（捕获期只登记事件）。
	r.materializeStreamEvents()
}

// finalizeDownstreamBody 处理第四段「返回下游」：tee 捕获的是流式原始字节，
// 这里按「整体 JSON → SSE 逐行 → 字节截断」三级降级做外置与截断。
// Only the log copy loses opaque turn state; delivery retains the original bytes.
func (r *usageRecord) finalizeDownstreamBody(body usageBody) (result usageBody) {
	maxBytes := r.bodyOpts.maxBytes
	if maxBytes == 0 || body.Content == "" {
		return usageBody{}
	}
	defer func() { result.Truncated = result.Truncated || body.Truncated }()

	if value, ok := decodeUsageJSONBorrowed(body.Content); ok {
		isChanged := redactTurnStateValue(&value, 1)
		if r.bodyOpts.externalize {
			r.assets.extractFromValue(value)
		}
		if isChanged || r.bodyOpts.externalize {
			if sanitized, err := encodeBorrowedUsageJSON(value); err == nil {
				return truncateUsageBody(sanitized, maxBytes)
			}
		}
		return truncateUsageBody(body.Content, maxBytes)
	}
	body.Content = redactUsageTurnState(body.Content)
	if !r.bodyOpts.externalize {
		return truncateUsageBody(body.Content, maxBytes)
	}

	// SSE 流：逐行 best-effort，仅解析 data: 前缀且含媒体标记的行。
	externalized := r.assets.extractFromSSE(body.Content)
	return truncateUsageBody(externalized, maxBytes)
}

// truncateUsageBody 按上限截断序列化后的文本。
func truncateUsageBody(content string, maxBytes int) usageBody {
	if len(content) <= maxBytes {
		return usageBody{Content: content}
	}
	return usageBody{Content: strings.Clone(content[:maxBytes]), Truncated: true}
}

// appendStreamEvent 登记一条上游流事件：环形保留最后 StreamEventsCacheMax 条
// （终态事件——最终 usage、finish 原因——在流尾部，保尾不保头），非法 JSON
// 直接丢弃（坏片段混进数组会让整个事件数组的序列化永远失败）。
// 序列化推迟到 recordUsage 一次性物化：旧实现每事件重编组整个数组并完整
// 清洗，CPU 随事件数平方增长。
func (r *usageRecord) appendStreamEvent(payload string) {
	if r.bodyOpts.maxBytes == 0 {
		return
	}
	if !jsonutil.Valid([]byte(payload)) {
		r.pendingStreamTruncated = true
		return
	}
	if len(r.pendingStreamEvents) >= StreamEventsCacheMax {
		r.pendingStreamTruncated = true
		r.pendingStreamEvents = append(r.pendingStreamEvents[:0], r.pendingStreamEvents[1:]...)
	}
	r.pendingStreamEvents = append(r.pendingStreamEvents, json.RawMessage(payload))
}

// materializeStreamEvents 把捕获的流事件物化为 ProviderResponse（该记录
// 未显式赋值过时）。非流式路径不受影响。
func (r *usageRecord) materializeStreamEvents() {
	defer func() { r.pendingStreamEvents = nil; r.pendingStreamTruncated = false }()
	if r.ProviderResponse.Content != "" {
		return
	}
	if len(r.pendingStreamEvents) == 0 {
		r.ProviderResponse.Truncated = r.ProviderResponse.Truncated || r.pendingStreamTruncated
		return
	}
	if eventBytes, err := marshalUsageJSON(r.pendingStreamEvents); err == nil {
		r.ProviderResponse = r.sanitizeBodyTextNow(string(eventBytes))
		r.ProviderResponse.Truncated = r.ProviderResponse.Truncated || r.pendingStreamTruncated
	}
}

func redactJSON(value interface{}) {
	switch v := value.(type) {
	case map[string]interface{}:
		for key, child := range v {
			if isSensitiveUsageKey(key) {
				v[key] = "[REDACTED]"
				continue
			}
			redactJSON(child)
		}
	case []interface{}:
		for _, child := range v {
			redactJSON(child)
		}
	}
}

func isSensitiveUsageKey(key string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", ""))
	switch normalized {
	case "authorization", "apikey", "xapikey", "xgoogapikey", "token", "accesstoken", "key", "xcodexturnstate":
		return true
	default:
		return strings.Contains(normalized, "secret") || strings.Contains(normalized, "credential")
	}
}

func derefInt(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// reportMask 把「上游是否上报了该计数」编码为 storage.UsageReport* 位。指针
// 语义在此兑现：nil（上游未上报）不置位，非 nil（含显式零）置位。record.Usage
// 的 Input/CacheHit/CacheCreation 只会被 updateRecordProtocolUsage 从协议观测
// 结果赋值（估算路径只写 EstimatedTokens，不碰这些指针），且 MergeUsage 唯一
// 合成的 Inferred 计数是 Total（不参与掩码），因此「非 nil」等价于「上游确实
// 上报」。命中率的可比性依赖此位：未上报不得当作零参与聚合。
func reportMask(usage usageTokenUsage) int {
	mask := 0
	if usage.InputTokens != nil {
		mask |= storage.UsageReportInput
	}
	if usage.CacheHitTokens != nil {
		mask |= storage.UsageReportCacheHit
	}
	if usage.CacheCreationTokens != nil {
		mask |= storage.UsageReportCreation
	}
	return mask
}
func (s *Server) recordUsage(record *usageRecord) {
	if s.prepareUsageWrite(record) {
		s.writePreparedUsage(record)
	}
}

func shouldDropUsageBodies(bodyOnErrorOnly bool, record *usageRecord) bool {
	return bodyOnErrorOnly && record.Error == "" && record.StatusCode < http.StatusBadRequest
}

// prepareUsageWriteMetadata pins timing and write generation at handler exit,
// without discarding BodyOnErrorOnly bodies before final HTTP delivery completes.
func (s *Server) prepareUsageWriteMetadata(record *usageRecord) bool {
	if record == nil {
		return false
	}
	cfg := s.usageLogConfig()
	// 日志持久化总开关（usageLog.persistEnabled，默认 true）：关闭后完全不落库。
	if !cfg.PersistEnabled || s.store == nil {
		record.pendingStreamEvents = nil
		record.pendingStreamTruncated = false
		record.pendingDownstreamBody = usageBody{}
		return false
	}
	if record.EndedAt.IsZero() {
		record.EndedAt = time.Now()
	}
	if record.DurationMs == 0 {
		record.DurationMs = record.EndedAt.Sub(record.StartedAt).Milliseconds()
	}
	record.writeGen = s.usageWriteGen.Load()
	return true
}

func (s *Server) finalizeUsageWrite(record *usageRecord) {
	cfg := s.usageLogConfig()
	record.finalizeDeferredBodies(shouldDropUsageBodies(cfg.BodyOnErrorOnly, record))
	record.assets = record.assets.snapshotForPersistence()
}

// Prepare at the original settlement boundary. In particular, a later HTTP
// completion cannot adopt a generation created by reset in the meantime.
func (s *Server) prepareUsageWrite(record *usageRecord) bool {
	if !s.prepareUsageWriteMetadata(record) {
		return false
	}
	s.finalizeUsageWrite(record)
	return true
}

func (s *Server) writePreparedUsage(record *usageRecord) {
	// 优先异步落库，避免请求路径阻塞在 SQLite 写入上；
	// 队列满或未启动时降级为同步写，保证不丢记录。
	if s.enqueueUsageRecord(record) {
		return
	}
	s.persistUsageRecord(record)
}

// resetUsage 清空全部 usage 数据并失效响应缓存。仅由 admin 端点调用；
// 面板下线后不再有无 store 的内存态分支。
func (s *Server) resetUsage(ctx context.Context, c *app.RequestContext) {
	if s.store == nil {
		respondFail(ctx, c, http.StatusServiceUnavailable, "store_unavailable", "sqlite store is unavailable")
		return
	}
	// 先挡住 enqueue（w.mu），再拿 persist 锁清库/切 generation。
	// 顺序必须是 writer mu → persist mu：stopUsageWriter 持 writer mu 后 Wait
	// writer，而 writer 落库要 persist mu；若此处反序会与 stop 死锁。
	w := s.usageWriterSnapshot()
	if w != nil {
		w.mu.Lock()
	}
	s.usagePersistMu.Lock()
	if err := s.store.ClearUsage(ctx); err != nil {
		s.usagePersistMu.Unlock()
		if w != nil {
			w.mu.Unlock()
		}
		// 回填进行中：绝不在此排队等锁（调用方已持有 writer/persist 锁，
		// 排队会卡住全部请求的 usage 落库），转 409 让用户稍后重试。
		if errors.Is(err, storage.ErrRollupBackfillInProgress) {
			respondFail(ctx, c, http.StatusConflict, "backfill_in_progress",
				"rollup backfill is running; retry after it completes")
			return
		}
		respondFail(ctx, c, http.StatusInternalServerError, "clear_usage_failed", err.Error())
		return
	}
	// 清库成功后，在 enqueue 仍被挡住时排空旧队列并递增 generation，
	// 避免「先加 generation 再 drain」把 reset 之后、drain 之前入队的新记录丢掉。
	s.drainUsageQueueFrom(w)
	s.usageWriteGen.Add(1)
	s.usagePersistMu.Unlock()
	if w != nil {
		w.mu.Unlock()
	}
	s.usageCache.flush()
	s.usageSeq.Add(1)
	s.logSystemEvent("warn", "usage statistics and logs reset", nil)
	// 与失败路径同用 admin 封套（respondFail），客户端按 ok 字段统一判读。
	reclaimQueued := false
	if s.usageRetention != nil {
		reclaimQueued = s.usageRetention.triggerAsync()
	}
	respondOK(ctx, c, utils.H{"reset": true, "reclaimQueued": reclaimQueued})
}

func usageTimeRange(ctx context.Context, c *app.RequestContext) (time.Time, time.Time) {
	var from time.Time
	to := time.Now()
	if raw := strings.TrimSpace(c.Query("to")); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			to = parsed
		}
	}
	if raw := strings.TrimSpace(c.Query("from")); raw != "" {
		if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
			from = parsed
		}
	}
	return from, to
}

func parsePositiveInt(raw string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 0 {
		return fallback
	}
	return value
}

func setRecordGroup(record *usageRecord, group *config.ModelGroupConfig) {
	record.GroupID = group.ID
	record.GroupName = group.Name
}

func setRecordModel(record *usageRecord, model config.ModelRef, platform builtin.Platform) {
	record.ModelID = model.ID
	record.ModelName = model.Name
	record.SourceID = model.SourceID
	record.Platform = model.Platform
	record.TargetPlatform = string(platform)
}

// --- usage_assets.go ---

const AssetPlaceholderPrefix = "__ELYSIA_ASSET__:"

// mediaAssetMinBase64Len 是外置的最小 base64 长度（约 384B 解码后）。
// 低于该长度的 base64 串（小图标、短哈希等）视为普通字段原样保留，
// 避免误伤普通业务数据。
const mediaAssetMinBase64Len = 512

// mediaAsset 是一条待外置媒体。
type mediaAsset struct {
	Hash    string // sha256(解码字节) 十六进制前 16 位，兼作文件名主干
	Ext     string // 由 mime/format 映射；未知 bin
	Mime    string
	payload *mediaPayload
}

// mediaPayload takes ownership of freshly decoded bytes. It offers no mutable
// byte accessor; queue snapshots may share it until persistence has finished.
type mediaPayload struct{ content []byte }

func (payload *mediaPayload) size() int { return len(payload.content) }
func (payload *mediaPayload) writeFile(path string) error {
	return atomicfile.WriteFile(path, payload.content, 0600)
}

// assetSink 挂在 usageRecord 上收集外置媒体；按 Hash 去重，同一图片出现在
// incoming/outgoing/downstream 多段时只落一份文件、共用同一占位符。
type assetSink struct {
	requestID string
	items     []mediaAsset
	byHash    map[string]int
	// memo 缓存「原始字符串指纹 → 占位符」，流式场景同一媒体会随 events
	// 数组反复重清洗，避免每次重新解码+哈希。
	memo map[string]string
}

func newAssetSink(requestID string) assetSink {
	return assetSink{requestID: requestID}
}

// cloneForRequest creates an independent assetSink copy bound to requestID so
// multi-response WebSocket sessions never share mutable maps or parent IDs.
func (a *assetSink) cloneForRequest(requestID string) assetSink {
	cloned := assetSink{
		requestID: requestID,
		items:     cloneSlice(a.items),
	}
	if len(a.byHash) > 0 {
		cloned.byHash = maps.Clone(a.byHash)
	}
	if len(a.memo) > 0 {
		cloned.memo = maps.Clone(a.memo)
	}
	return cloned
}

// Persistence owns asset metadata and shares immutable payloads. Capture-only
// indexes and the placeholder context have no consumer after enqueue.
func (a *assetSink) snapshotForPersistence() assetSink {
	return assetSink{items: cloneSlice(a.items)}
}

// count 返回已登记（去重后）的媒体数。
func (a *assetSink) count() int {
	return len(a.items)
}

// extractFromValue 递归遍历已解析的 JSON 值，把命中的 base64 媒体字符串原地
// 替换为占位符并登记资产。识别规则见 shouldExtractKey/dataURI 帮助函数。
func (a *assetSink) extractFromValue(value interface{}) {
	switch v := value.(type) {
	case map[string]interface{}:
		for key, child := range v {
			if childStr, ok := child.(string); ok {
				if replaced, hit := a.extractString(key, v, childStr); hit {
					v[key] = replaced
					continue
				}
			}
			a.extractFromValue(child)
		}
	case []interface{}:
		for _, child := range v {
			a.extractFromValue(child)
		}
	}
}

// extractFromSSE 对 SSE 流做逐行 best-effort 外置：仅处理 data: 前缀且含媒体
// 标记的行，单行 JSON 解析失败则原样保留。返回处理后的完整文本。
func (a *assetSink) extractFromSSE(content string) string {
	if !strings.Contains(content, ";base64,") && !strings.Contains(content, "b64_json") {
		return content
	}
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		payload, ok := sseDataPayload(line)
		if !ok {
			continue
		}
		if !strings.Contains(payload, ";base64,") && !strings.Contains(payload, "b64_json") {
			continue
		}
		var value interface{}
		if err := sonic.ConfigStd.Unmarshal([]byte(payload), &value); err != nil {
			continue
		}
		a.extractFromValue(value)
		if replaced, err := encodeUsageJSON(value); err == nil {
			// 用定位而非 TrimSuffix 重建：payload 已经 TrimSpace，CRLF/尾空白行
			// 不以 payload 结尾，TrimSuffix 不匹配会把原文与替换体拼在同一行
			// （原文 base64 未外置 + 追加了第二份 JSON）。行尾的 \r 随替换丢弃，
			// 对存储的日志内容无害。
			index := strings.LastIndex(line, payload)
			lines[i] = line[:index] + replaced
		}
	}
	return strings.Join(lines, "\n")
}

// A successful payload is a nonempty substring of the original line.
func sseDataPayload(line string) (string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(trimmed, "data:") {
		return "", false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if payload == "" || payload == "[DONE]" {
		return "", false
	}
	return payload, true
}

// extractString 判断 map 中 key 处的字符串值是否为可外置媒体；命中则返回占位符。
func (a *assetSink) extractString(key string, parent map[string]interface{}, raw string) (string, bool) {
	if len(raw) < mediaAssetMinBase64Len {
		return raw, false
	}
	// 情形一：data URI（data:<mime>;base64,<payload>）——任意键下的字符串
	// 都可能是媒体（OpenAI image_url.url、Responses input_image 等）。
	if mime, payload, ok := parseMediaDataURL(raw); ok {
		return a.registerMemo(raw, mime, "", payload), true
	}
	// 情形二：裸 base64 + 兄弟字段携带类型信息。
	switch normalizedKey(key) {
	case "data":
		// Claude source:{type:"base64",media_type}、OpenAI input_audio:{format}、
		// Gemini inlineData/inline_data:{mimeType|mime_type}——data 键配合
		// 兄弟类型字段（键名归一匹配，兼容驼峰/下划线两种线格式）。
		if mime, ok := siblingMediaHint(parent); ok {
			return a.registerMemo(raw, mime, "", raw), true
		}
	case "b64json":
		// OpenAI 图像响应无 mime 兄弟字段，按 png 处理（官方默认格式）。
		return a.registerMemo(raw, "image/png", "", raw), true
	}
	return raw, false
}

// registerMemo 带指纹缓存的登记：解码失败时返回原文（不外置）。
func (a *assetSink) registerMemo(raw, mime, ext, base64Payload string) string {
	fp := fingerprint(raw)
	if placeholder, ok := a.memo[fp]; ok {
		return placeholder
	}
	placeholder, ok := a.register(mime, ext, base64Payload)
	if !ok {
		return raw
	}
	if a.memo == nil {
		a.memo = make(map[string]string)
	}
	a.memo[fp] = placeholder
	return placeholder
}

// register 解码、登记（按哈希去重）并返回占位符。解码失败返回 ok=false。
func (a *assetSink) register(mime, ext, base64Payload string) (string, bool) {
	data, err := base64.StdEncoding.DecodeString(base64Payload)
	if err != nil || len(data) == 0 {
		return "", false
	}
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])[:16]
	if ext == "" {
		ext = mediaExtFromMime(mime)
	}
	if idx, ok := a.byHash[hash]; ok {
		item := a.items[idx]
		return assetPlaceholder(a.requestID, item.Hash, item.Ext), true
	}
	if a.byHash == nil {
		a.byHash = make(map[string]int)
	}
	a.byHash[hash] = len(a.items)
	// MIME/extension can be short slices of a complete data URL. Retained
	// metadata must not keep that base64 string alive beside decoded media.
	a.items = append(a.items, mediaAsset{Hash: hash, Ext: strings.Clone(ext), Mime: strings.Clone(mime), payload: &mediaPayload{content: data}})
	return assetPlaceholder(a.requestID, hash, ext), true
}

func assetPlaceholder(requestID, hash, ext string) string {
	return AssetPlaceholderPrefix + requestID + "/" + hash + "." + ext
}

// parseMediaDataURL 解析 data:<mime>;base64,<payload>，mime 限定为媒体大类
// （image/audio/video/application）。
func parseMediaDataURL(raw string) (mime, payload string, ok bool) {
	if !strings.HasPrefix(raw, "data:") {
		return "", "", false
	}
	rest := raw[len("data:"):]
	semi := strings.Index(rest, ",")
	if semi < 0 {
		return "", "", false
	}
	meta := rest[:semi]
	if !strings.HasSuffix(meta, ";base64") {
		return "", "", false
	}
	mime = strings.TrimSuffix(meta, ";base64")
	if !isMediaMime(mime) {
		return "", "", false
	}
	payload = rest[semi+1:]
	if len(payload) < mediaAssetMinBase64Len {
		return "", "", false
	}
	return mime, payload, true
}

func isMediaMime(mime string) bool {
	return strings.HasPrefix(mime, "image/") ||
		strings.HasPrefix(mime, "audio/") ||
		strings.HasPrefix(mime, "video/") ||
		strings.HasPrefix(mime, "application/")
}

// mediaExtFromMime 由 mime 推断扩展名；未知类型一律 bin。
func mediaExtFromMime(mime string) string {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "image/png":
		return "png"
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/wav", "audio/x-wav":
		return "wav"
	case "audio/ogg":
		return "ogg"
	case "video/mp4":
		return "mp4"
	case "video/webm":
		return "webm"
	case "application/pdf":
		return "pdf"
	default:
		return "bin"
	}
}

func normalizedKey(key string) string {
	return strings.ToLower(strings.ReplaceAll(key, "_", ""))
}

// siblingMediaHint 在同级字段中寻找媒体类型提示：media_type/mime_type/
// mimeType → mime；format（OpenAI input_audio 的 wav/mp3）→ 映射为
// audio/<format>。键名归一（小写、去下划线）后匹配，兼容两种线格式。
func siblingMediaHint(parent map[string]interface{}) (string, bool) {
	for k, v := range parent {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		switch normalizedKey(k) {
		case "mediatype", "mimetype":
			return s, true
		case "format":
			return "audio/" + s, true
		}
	}
	return "", false
}

// fingerprint 生成原始字符串的轻量指纹（长度 + 首尾片段），供 memo 命中。
// 长度必须参与：只比首尾两段时，同生成器的两张图（头部/尾部结构相同、
// 中段不同）会撞指纹，后者的占位符会指向前者——是内容替换而非良性复用。
// 加入长度后碰撞概率可忽略；仍限定同一请求内使用。
func fingerprint(s string) string {
	const seg = 48
	if len(s) <= seg*2 {
		return s
	}
	var b strings.Builder
	b.Grow(seg*2 + 12)
	b.WriteString(strconv.Itoa(len(s)))
	b.WriteByte('|')
	b.WriteString(s[:seg])
	b.WriteByte('|')
	b.WriteString(s[len(s)-seg:])
	return b.String()
}

// parseAssetFileName 校验资产文件名并拆分 (hash, ext)；管理端资产路由用。
func parseAssetFileName(name string) (hash, ext string, ok bool) {
	dot := strings.LastIndex(name, ".")
	if dot <= 0 || dot == len(name)-1 {
		return "", "", false
	}
	hash, ext = name[:dot], name[dot+1:]
	if len(hash) != 16 {
		return "", "", false
	}
	for _, c := range hash {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return "", "", false
		}
	}
	for _, c := range ext {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return "", "", false
		}
	}
	return hash, ext, true
}

// writeUsageAssets 把登记的媒体写入 <logDatabasePath>-assets/（扁平内容寻址：
// 文件名即内容哈希）。同名文件已存在则跳过——同一图片无论出现在多少个
// 请求里（多轮对话每轮重发全部历史是常态）都只占一份磁盘；能否删除由
// usage_asset_refs 引用计数决定（由外键级联删除引用）。
func writeUsageAssets(root string, items []mediaAsset) ([]storage.UsageAsset, error) {
	if root == "" || len(items) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	var saved []storage.UsageAsset
	for _, item := range items {
		name := item.Hash + "." + item.Ext
		if _, _, ok := parseAssetFileName(name); !ok {
			return saved, fmt.Errorf("invalid asset name %q", name)
		}
		path := filepath.Join(root, name)
		info, err := os.Lstat(path)
		if err == nil && !info.Mode().IsRegular() {
			return saved, fmt.Errorf("asset is not a regular file: %s", name)
		}
		if err != nil && !os.IsNotExist(err) {
			return saved, err
		}
		if os.IsNotExist(err) || info.Size() != int64(item.payload.size()) {
			if err := item.payload.writeFile(path); err != nil {
				return saved, err
			}
		}
		saved = append(saved, storage.UsageAsset{File: name, SizeBytes: int64(item.payload.size())})
	}
	return saved, nil
}

// --- usage_cache.go ---

const (
	usageCacheTTL = 15 * time.Second
	// Otter maintains this target asynchronously; it is not a hard memory bound.
	usageCacheMaxEntries = 256
)

type usageCacheEntry struct {
	body        []byte
	contentType string
	statusCode  int
}

// usageResponseCache 缓存 usage 只读端点的响应字节，并把并发同 key 请求
// 合并为一次回源。失效代际同时隔离缓存写回与 singleflight 调用。
type usageResponseCache struct {
	mu      sync.Mutex // Serializes publication with invalidation and initialization.
	gen     atomic.Uint64
	entries atomic.Pointer[otter.Cache[string, *usageCacheEntry]]
	closed  bool
	flights singleflight.Group
}

// Keep the zero value usable by lightweight servers and initialize only when a
// read endpoint is used. Cache hits do not acquire the publication mutex.
func (c *usageResponseCache) cache() *otter.Cache[string, *usageCacheEntry] {
	if entries := c.entries.Load(); entries != nil {
		return entries
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if c.entries.Load() == nil {
		c.entries.Store(otter.Must(&otter.Options[string, *usageCacheEntry]{
			MaximumSize:      usageCacheMaxEntries,
			ExpiryCalculator: otter.ExpiryWriting[string, *usageCacheEntry](usageCacheTTL),
		}))
	}
	return c.entries.Load()
}

func (c *usageResponseCache) middleware() app.HandlerFunc {
	return c.handle
}

func (c *usageResponseCache) handle(ctx context.Context, gc *app.RequestContext) {
	if string(gc.Method()) != http.MethodGet {
		gc.Next(ctx)
		return
	}
	u, err := url.Parse(string(gc.Request.URI().RequestURI()))
	if err != nil {
		gc.Next(ctx)
		return
	}
	key := usageCacheKey(u)
	entries := c.cache()
	if entries == nil {
		gc.Next(ctx)
		return
	}
	gen := c.gen.Load()
	if e, ok := entries.GetIfPresent(key); ok {
		serveUsageCacheEntry(gc, e)
		gc.Abort()
		return
	}

	// Run the leader inline; the request context stays on its owning goroutine.
	handled := false
	value, _, _ := c.flights.Do(strconv.FormatUint(gen, 10)+":"+key, func() (any, error) {
		if c.gen.Load() != gen {
			return nil, nil
		}
		// Another flight may have populated the cache since our initial lookup.
		if e, ok := entries.GetIfPresent(key); ok {
			return e, nil
		}

		handled = true
		gc.Next(ctx)

		entry := &usageCacheEntry{
			body:        bytes.Clone(gc.Response.Body()),
			contentType: string(gc.Response.Header.ContentType()),
			statusCode:  gc.Response.StatusCode(),
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if entry.statusCode == http.StatusOK && len(entry.body) > 0 && c.gen.Load() == gen && !c.closed {
			entries.Set(key, entry)
			return entry, nil
		}
		return nil, nil
	})
	if handled {
		return // The leader has already written its own response.
	}
	if entry, ok := value.(*usageCacheEntry); ok && c.gen.Load() == gen {
		serveUsageCacheEntry(gc, entry)
		gc.Abort()
		return
	}
	// Failed or invalidated flights are not replayed to other requests.
	gc.Next(ctx)
}

func serveUsageCacheEntry(gc *app.RequestContext, e *usageCacheEntry) {
	gc.Data(e.statusCode, e.contentType, e.body)
}

// flush 清空全部缓存条目并递增 generation，使进行中的回源无法把旧响应写回。
func (c *usageResponseCache) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entries := c.entries.Load(); entries != nil {
		entries.InvalidateAll()
	}
	// Publish the new generation only after old entries have been removed.
	c.gen.Add(1)
}

func (c *usageResponseCache) close() {
	c.mu.Lock()
	c.closed = true
	entries := c.entries.Load()
	c.mu.Unlock()
	if entries != nil {
		entries.StopAllGoroutines()
	}
}

// usageCacheKey 以 path + 排序后的 query 生成缓存键：参数顺序不同
// 但语义相同的请求共享同一条缓存。值经转义，防止 "b&keyName=a" 这类含分隔
// 符的筛选拼接出与多参数组合相同的键。
func usageCacheKey(u *url.URL) string {
	values := u.Query()
	for _, items := range values {
		slices.Sort(items)
	}
	return u.Path + "?" + values.Encode()
}

// --- usage_json.go ---

var usageJSONEncoder = sonic.Config{
	SortMapKeys:      true,
	CompactMarshaler: true,
	CopyString:       true,
	ValidateString:   true,
}.Froze()

// Preserve ConfigStd's bytes without its second full-size buffer when no HTML
// escaping is needed. UTF-8 repair inserts only ASCII \ufffd, so it commutes
// with escaping the five HTML-sensitive characters in Sonic's native encoder.
func marshalUsageJSON(value any) ([]byte, error) {
	if sonic.APIKind == sonic.UseStdJSON {
		return sonic.ConfigStd.Marshal(value)
	}
	encoded, err := usageJSONEncoder.Marshal(value)
	if err != nil {
		return encoded, err
	}
	if bytes.IndexByte(encoded, '<') >= 0 || bytes.IndexByte(encoded, '>') >= 0 || bytes.IndexByte(encoded, '&') >= 0 ||
		bytes.Contains(encoded, []byte("\u2028")) || bytes.Contains(encoded, []byte("\u2029")) {
		encoded = encoder.HTMLEscape(nil, encoded)
	}
	return encoded, nil
}

// Retained log text needs exact-sized storage: Sonic's zero-copy string result
// can otherwise keep the larger HTML-escaping buffer alive in the log queue.
func encodeUsageJSON(value any) (string, error) {
	encoded, err := marshalUsageJSON(value)
	return string(encoded), err
}

// Sonic's sorted-map iterator pool retains key strings and map element slots.
// Detach its keys and empty the private cleaning tree before returning, so that
// pooled iterators cannot extend the lifetime of a borrowed request body.
func encodeBorrowedUsageJSON(value any) (string, error) {
	detachUsageJSONKeys(value)
	defer clearUsageJSON(value)
	return encodeUsageJSON(value)
}

func detachUsageJSONKeys(value any) {
	switch node := value.(type) {
	case map[string]any:
		keys := make([]string, 0, len(node))
		for key := range node {
			keys = append(keys, key)
		}
		for _, key := range keys {
			child := node[key]
			delete(node, key)
			node[strings.Clone(key)] = child
			detachUsageJSONKeys(child)
		}
	case []any:
		for _, child := range node {
			detachUsageJSONKeys(child)
		}
	}
}

func clearUsageJSON(value any) {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			clearUsageJSON(child)
			// Clear the slots that pooled iterators can still address before the
			// map itself is reset; do not depend on a runtime's map-clear strategy.
			node[key] = nil
		}
		clear(node)
	case []any:
		for _, child := range node {
			clearUsageJSON(child)
		}
		clear(node)
	}
}

// decodeUsageJSON constructs the sole mutable log tree without copying through
// protocol.Value. Require EOF so a valid prefix never hides a trailing secret.
func decodeUsageJSON(input string) (any, bool) {
	return decodeUsageJSONStrings(input, true)
}

// Borrowed fields are confined to synchronous cleaning. Only re-encoded text
// and independently owned asset metadata may escape to the usage record.
func decodeUsageJSONBorrowed(input string) (any, bool) {
	return decodeUsageJSONStrings(input, false)
}

func decodeUsageJSONStrings(input string, shouldCopyStrings bool) (any, bool) {
	trimmed := strings.TrimSpace(input)
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		reader := decoder.NewDecoder(input)
		reader.UseNumber()
		if shouldCopyStrings {
			reader.CopyString()
		}
		reader.ValidateString()
		var value any
		if reader.Decode(&value) == nil && reader.CheckTrailings() == nil {
			return value, true
		}
	}
	// Preserve the reader's existing handling of scalars and nonstandard
	// fragments (such as 0000 or a trailing NUL) outside the direct path.
	return decodeUsageJSONStream(input)
}

func decodeUsageJSONStream(input string) (any, bool) {
	reader := sonic.ConfigStd.NewDecoder(strings.NewReader(input))
	reader.UseNumber()
	var value any
	if reader.Decode(&value) != nil {
		return nil, false
	}
	var trailing any
	if reader.Decode(&trailing) != io.EOF {
		return nil, false
	}
	return value, true
}

// --- usage_retry.go ---

func (s *Server) appendRetryEvent(record *usageRecord, attempt int, model, errMsg string) {
	if record == nil {
		return
	}
	record.RetryCount = max(record.RetryCount, attempt)
	if len(record.RetryEvents) >= RetryEventsCacheMax {
		record.RetryEvents = append(record.RetryEvents[:0], record.RetryEvents[1:]...)
	}
	record.RetryEvents = append(record.RetryEvents, retryEvent{
		Attempt: attempt, Model: model, Error: truncateRetryError(errMsg),
	})
}

func truncateRetryError(msg string) string {
	if len(msg) > RetryErrorMaxLen {
		return msg[:RetryErrorMaxLen] + "...(truncated)"
	}
	return msg
}

// --- usage_sqlite.go ---

func (s *Server) saveUsageRecordToStore(record *usageRecord) error {
	s.usagePersistMu.Lock()
	defer s.usagePersistMu.Unlock()
	// A synchronous settlement belongs to the current generation. Pin it under
	// the reset lock so a skipped stale record cannot acknowledge the job outbox.
	record.writeGen = s.usageWriteGen.Load()
	return s.saveUsageBatchToStore([]*usageRecord{record})
}

func (s *Server) prepareUsageRecord(record *usageRecord) (storage.UsageRecordInput, error) {
	cfg := s.usageLogConfig()
	var assets []storage.UsageAsset
	// bodyOnErrorOnly：成功请求的请求体没有排查价值，四段 body 与外置媒体
	// 全部不落。捕获期只保留原始文本，确认失败或策略关闭后再惰性脱敏与外置。
	if shouldDropUsageBodies(cfg.BodyOnErrorOnly, record) {
		record.finalizeDeferredBodies(true)
	} else {
		if record.deferredSanitize || record.pendingDownstreamBody.Content != "" {
			record.finalizeDeferredBodies(false)
		}
		if record.assets.count() > 0 {
			var err error
			assets, err = writeUsageAssets(s.usageAssetsRoot(), record.assets.items)
			if err != nil {
				record.RequestWarnings = append(record.RequestWarnings, "media attachment missing: "+err.Error())
				s.logEvent("error").Str("request_id", record.RequestID).Err(err).Msg("failed to write usage assets")
			}
			if len(assets) > 0 {
				record.RequestWarnings = append(record.RequestWarnings, fmt.Sprintf("%d media assets externalized", len(assets)))
			}
		}
	}
	payload, err := marshalUsageJSON(record)
	if err != nil {
		return storage.UsageRecordInput{}, err
	}
	summary := storage.UsageLogItem{
		RequestID:           record.RequestID,
		StartedAt:           record.StartedAt,
		KeyName:             record.KeyName,
		KeyHash:             record.KeyHash,
		RequestedModelGroup: record.RequestedModelGroup,
		GroupName:           record.GroupName,
		ModelName:           record.ModelName,
		SourceID:            record.SourceID,
		Platform:            record.Platform,
		SourceFormat:        record.SourceFormat,
		TargetFormat:        record.TargetFormat,
		RelayMode:           record.RelayMode,
		ResponsesMode:       record.ResponsesMode,
		UsageSource:         record.UsageSource,
		Stream:              record.Stream,
		StatusCode:          record.StatusCode,
		Error:               record.Error,
		FirstByteMs:         record.FirstByteMs,
		DurationMs:          record.DurationMs,
		InputTokens:         derefInt(record.Usage.InputTokens),
		OutputTokens:        derefInt(record.Usage.OutputTokens),
		TotalTokens:         derefInt(record.Usage.TotalTokens),
		CacheHitTokens:      derefInt(record.Usage.CacheHitTokens),
		CacheCreationTokens: derefInt(record.Usage.CacheCreationTokens),
		// 只有指针非 nil（上游确实上报了该计数，含显式零）才置位；nil 表示
		// 上游未报告，聚合不得把它当作零参与命中率。
		UsageReportMask:   reportMask(record.Usage),
		RequestTruncated:  record.IncomingBody.Truncated,
		ResponseTruncated: record.ProviderResponse.Truncated,
	}
	return storage.UsageRecordInput{Payload: payload, Summary: summary, EndedAt: record.EndedAt, Assets: assets}, nil
}

// usageLogConfig 返回本服务生效的日志策略；无 config 的裸 Server（测试）
// 走全默认，仅保存元数据。
func (s *Server) usageLogConfig() config.UsageLogResolved {
	if s.config == nil {
		return config.DefaultUsageLogResolved()
	}
	return s.config.GetUsageLogConfig()
}

// usageAssetsRoot follows the log database, including separately mounted paths.
func (s *Server) usageAssetsRoot() string {
	if s.store != nil {
		return s.store.UsageAssetsRoot()
	}
	if s.config == nil {
		return ""
	}
	dbPath := s.config.GetLogDatabasePath()
	if dbPath == "" {
		return ""
	}
	return dbPath + "-assets"
}

// --- usage_writer.go ---

const usageQueueCapacity = 1024

// Payloads count while queued and while the writer persists them. This bounds
// asynchronous retention, not active request memory or generation concurrency.
const usageQueuePayloadBytes int64 = 128 << 20

const (
	protocolUsageBytes   = int(unsafe.Sizeof(protocol.Usage{}))
	protocolCounterBytes = int(unsafe.Sizeof(protocol.Counter{}))
	// Reserve spare map slots as well as the retained key and counter headers.
	protocolDetailEntryBytes = 2 * int(unsafe.Sizeof(struct {
		name    string
		counter protocol.Counter
	}{}))
)

const (
	usageBatchCapacity = 256
	usageFlushInterval = 50 * time.Millisecond
	usageWriteTimeout  = 5 * time.Second
	usageWriteAttempts = 3
	usageRetryInterval = 50 * time.Millisecond
)

// Admission and close share a lock. Shutdown first stops producers, then drains
// the queue with a separate persistence budget before closing the database.
type usageWriterState struct {
	mu            sync.Mutex
	queue         chan *usageRecord
	closed        bool
	wg            sync.WaitGroup
	retainedBytes int64
}

// startUsageWriter 在 store 模式下启动单个后台 writer goroutine，
// 从队列取记录落库。生产环境在 Hertz OnRun 启动阶段调用。
func (s *Server) startUsageWriter() {
	if s.store == nil {
		return
	}
	s.usageWriterMu.Lock()
	defer s.usageWriterMu.Unlock()
	if s.usageWriter != nil {
		return
	}
	writer := &usageWriterState{queue: make(chan *usageRecord, usageQueueCapacity)}
	s.usageWriter = writer
	s.usageWriterPtr.Store(writer)
	s.usageStatsMu.Lock()
	s.usageStats.Closed = false
	s.usageStatsMu.Unlock()
	writer.wg.Add(1)
	go writer.run(s.persistUsageBatch)
}

// The queue owns batching and payload lifetime; persistence is an application
// callback shared with synchronous writes and job settlement.
func (writer *usageWriterState) run(persist func([]*usageRecord)) {
	defer writer.wg.Done()
	var batchStorage [usageBatchCapacity]*usageRecord
	timer := time.NewTimer(0)
	timer.Stop()
	defer timer.Stop()
	for record := range writer.queue {
		batch := append(batchStorage[:0], record)
		timer.Reset(usageFlushInterval)
	collect:
		for len(batch) < len(batchStorage) {
			select {
			case next, ok := <-writer.queue:
				if !ok {
					break collect
				}
				batch = append(batch, next)
			case <-timer.C:
				break collect
			}
		}
		timer.Stop()
		persist(batch)
		writer.mu.Lock()
		for _, item := range batch {
			writer.retainedBytes -= item.queuedPayloadBytes
		}
		writer.mu.Unlock()
		// Release references before waiting, including after persistence failures.
		clear(batch)
	}
}

func (s *Server) usageWriterSnapshot() *usageWriterState {
	return s.usageWriterPtr.Load()
}

// stopUsageWriter 关闭队列并等待 writer 把剩余记录冲刷落库。幂等；
// 关停后的入队请求由 enqueueUsageRecord 降级为同步写盘。
func (s *Server) stopUsageWriter() {
	w := s.usageWriterSnapshot()
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.queue)
	}
	w.mu.Unlock()
	w.wg.Wait()
	s.usageStatsMu.Lock()
	s.usageStats.Closed = true
	s.usageStatsMu.Unlock()
	s.usageWriterMu.Lock()
	if s.usageWriter == w {
		s.usageWriter = nil
		s.usageWriterPtr.Store(nil)
	}
	s.usageWriterMu.Unlock()
}

// drainUsageQueueFrom 丢弃队列里尚未落库的记录。
// reset 调用方应已持有 w.mu（若 w 非 nil）和 usagePersistMu，这样 enqueue
// 无法在 drain 与 generation 递增之间把新记录塞进队列。
func (s *Server) drainUsageQueueFrom(w *usageWriterState) {
	if w == nil {
		return
	}
	for {
		select {
		case record, ok := <-w.queue:
			if !ok {
				return
			}
			w.retainedBytes -= record.queuedPayloadBytes
		default:
			return
		}
	}
}

// persistUsageRecord 在 persist 锁下核对 generation 后落库。reset 持同一把锁，
// 避免清库后旧写入写回。
func (s *Server) persistUsageRecord(record *usageRecord) {
	s.persistUsageBatch([]*usageRecord{record})
}

func (s *Server) persistUsageBatch(records []*usageRecord) {
	if s.store == nil {
		return
	}
	s.usagePersistMu.Lock()
	defer s.usagePersistMu.Unlock()
	// The shared commit path reports failures even when no caller can retry.
	_ = s.saveUsageBatchToStore(records)
}

// saveUsageBatchToStore shares preparation, retries and accounting between the
// queue and synchronous job settlements. The caller holds usagePersistMu so
// generation checks, asset writes and commits stay atomic with reset and GC.
func (s *Server) saveUsageBatchToStore(records []*usageRecord) (result error) {
	s.initLifecycle()
	started := time.Now()
	ctx, cancel := context.WithTimeout(s.usageWriteCtx, usageWriteTimeout)
	defer cancel()
	batch := make([]storage.UsageRecordInput, 0, len(records))
	var canceled int
	for _, record := range records {
		if record == nil || record.writeGen != s.usageWriteGen.Load() {
			continue
		}
		if ctx.Err() != nil {
			canceled++
			continue
		}
		input, err := s.prepareUsageRecord(record)
		if err != nil {
			s.recordUsageFailure(err, 1)
			result = errors.Join(result, err)
			continue
		}
		batch = append(batch, input)
	}
	if canceled > 0 {
		s.recordUsageFailure(ctx.Err(), canceled)
		result = errors.Join(result, ctx.Err())
	}
	if len(batch) == 0 {
		return result
	}
	// Request IDs make retry idempotent, including rollup and asset references.
	var err error
	for remaining := usageWriteAttempts; remaining > 0; remaining-- {
		err = s.store.LogStore.SaveUsageBatch(ctx, batch)
		if err == nil || ctx.Err() != nil || remaining == 1 {
			break
		}
		timer := time.NewTimer(usageRetryInterval)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	s.usageStatsMu.Lock()
	s.usageStats.LastBatchDurationMS = time.Since(started).Milliseconds()
	if err == nil {
		s.usageStats.Written += uint64(len(batch))
		s.usageStats.LastWriteAt = time.Now().UTC()
	}
	s.usageStatsMu.Unlock()
	if err != nil {
		s.recordUsageFailure(err, len(batch))
		return errors.Join(result, err)
	}
	// 只读缓存按 TTL 活着，不随写入失效的话，KPI/日志会再吃一整轮旧响应。
	s.usageCache.flush()
	s.usageSeq.Add(uint64(len(batch)))
	return result
}

func (s *Server) recordUsageFailure(err error, count int) {
	s.usageStatsMu.Lock()
	s.usageStats.Failures += uint64(count)
	s.usageStats.LastError = err.Error()
	s.usageWriteErr = err
	s.usageStatsMu.Unlock()
	logging.Emergency("usage records could not be committed", err)
}

func (s *Server) usagePersistenceError() error {
	s.usageStatsMu.Lock()
	defer s.usageStatsMu.Unlock()
	return s.usageWriteErr
}

func (s *Server) usageWriterStats() logging.Stats {
	s.usageStatsMu.Lock()
	st := s.usageStats
	s.usageStatsMu.Unlock()
	if w := s.usageWriterSnapshot(); w != nil {
		w.mu.Lock()
		st.Queued, st.RetainedBytes, st.Closed = len(w.queue), w.retainedBytes, w.closed
		w.mu.Unlock()
	}
	return st
}

// enqueueUsageRecord 尝试把记录投递到异步队列。队列已满或已关停时返回
// false，调用方据此降级为同步写入；落盘错误计数并影响退出状态。
func (s *Server) enqueueUsageRecord(record *usageRecord) bool {
	w := s.usageWriterSnapshot()
	if w == nil {
		return false
	}
	payloadBytes := usageRetainedPayloadBytes(record)
	// Deep-copy outside w.mu so concurrent workers never stall on allocation while holding the queue lock.
	copied := *record
	copied.ProtocolUsage = protocol.CloneUsage(record.ProtocolUsage)
	if record.Delivery != nil {
		delivery := *record.Delivery
		copied.Delivery = &delivery
	}
	copied.queuedPayloadBytes = payloadBytes
	copied.RetryEvents = cloneSlice(record.RetryEvents)
	copied.ConversionChain = cloneSlice(record.ConversionChain)
	copied.RequestWarnings = cloneSlice(record.RequestWarnings)
	copied.pendingStreamEvents = cloneSlice(record.pendingStreamEvents)
	copied.assets = record.assets.snapshotForPersistence()
	copied.downstream = nil

	w.mu.Lock()
	if w.closed || len(w.queue) == cap(w.queue) || payloadBytes > usageQueuePayloadBytes-w.retainedBytes {
		w.mu.Unlock()
		s.usageStatsMu.Lock()
		s.usageStats.Synchronous++
		s.usageStatsMu.Unlock()
		return false
	}
	w.retainedBytes += payloadBytes
	// All senders and close hold w.mu; the checked slot cannot disappear.
	w.queue <- &copied
	w.mu.Unlock()
	return true
}

// cloneSlice 返回切片的浅副本（元素为值类型，足以断开底层数组别名）。nil 仍返回 nil。
func cloneSlice[T any](src []T) []T {
	if src == nil {
		return nil
	}
	dst := make([]T, len(src))
	copy(dst, src)
	return dst
}

// Account payloads without materializing JSON. Counts saturate just above the
// queue budget so exceptionally large records cannot overflow the reservation.
func usageRetainedPayloadBytes(record *usageRecord) int64 {
	var total int64
	add := func(size int) {
		if total <= usageQueuePayloadBytes {
			total += min(int64(size), usageQueuePayloadBytes+1-total)
		}
	}
	for _, body := range []usageBody{record.IncomingBody, record.OutgoingBody, record.ProviderResponse, record.DownstreamResponse} {
		add(len(body.Content))
	}
	if usage := record.ProtocolUsage; usage != nil {
		add(protocolUsageBytes)
		for _, value := range []protocol.Value{usage.ExecutionSpeed, usage.Executions, usage.Attribution, usage.CacheBilling} {
			add(value.Len())
		}
		for _, counter := range []*protocol.Counter{usage.Input, usage.Output, usage.Total, usage.CacheRead, usage.CacheCreation} {
			if counter != nil {
				add(protocolCounterBytes)
				add(len(counter.Origin))
			}
		}
		for name, counter := range usage.Details {
			add(protocolDetailEntryBytes)
			add(len(name))
			add(len(counter.Origin))
		}
	}
	for _, event := range record.pendingStreamEvents {
		add(len(event))
	}
	seen := make(map[*mediaPayload]struct{}, len(record.assets.items))
	for _, item := range record.assets.items {
		if _, exists := seen[item.payload]; exists {
			continue
		}
		seen[item.payload] = struct{}{}
		add(item.payload.size())
	}
	return total
}
