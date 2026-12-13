package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/elysia-api/backend/agent"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/internal/admission"
	"github.com/elysia-api/backend/internal/outbound"
	"github.com/elysia-api/backend/internal/routing"
	"github.com/elysia-api/backend/logging"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/relay"
	"github.com/elysia-api/backend/storage"
	"github.com/maypok86/otter/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"
)

// --- server.go ---

type Server struct {
	config            *config.Config
	engine            *route.Engine
	store             *storage.Store
	logger            *logging.Logger
	protocolTransport *relay.ProtocolTransport
	startupErr        error

	// Routing components own their synchronization and mutable state.
	routes          routing.Cache
	scheduler       routing.Scheduler
	limiter         routing.Limiter
	affinity        *affinityCache
	conversionPlans gatewayConversionPlans
	preparationOnce sync.Once
	preparation     *admission.Limiter

	continuationCodecMu  sync.RWMutex
	continuationCodecKey string
	continuationCodec    *protocol.ContinuationCodec

	refreshJobs   sourceRefreshJobs
	catalog       *modelCatalog
	healthChecker *healthChecker

	// Request producers stop before usage persistence is canceled and drained.
	usageWriterMu    sync.Mutex
	usageWriter      *usageWriterState
	usageWriterPtr   atomic.Pointer[usageWriterState]
	usageWriteGen    atomic.Uint64 // Reset discards queued records from old generations.
	usageSeq         atomic.Uint64
	usageWriteCtx    context.Context
	usageWriteCancel context.CancelFunc
	usagePersistMu   sync.Mutex
	usageStatsMu     sync.Mutex
	usageStats       logging.Stats
	usageWriteErr    error
	usageCache       usageResponseCache
	usageRetention   *usageRetention
	assetsUsageMu    sync.Mutex
	assetsUsage      usageAssetsUsage
	assetsUsageAt    time.Time

	shutdownErr         error
	shutdownOnce        sync.Once
	lifecycleOnce       sync.Once
	lifecycleCtx        context.Context
	lifecycleCancel     context.CancelFunc
	shutdownRequested   chan struct{}
	shutdownRequestOnce sync.Once
	shutdownDone        chan struct{} // Closed only after the full shutdown sequence.
	httpRequests        httpRequests
	memoryDone          chan struct{}

	restartMu       sync.Mutex
	restartRequired bool
	configUpdateMu  sync.Mutex // Serializes persistence, publication and reload.

	// Test-only preflight bypass for local httptest upstreams; false in production.
	skipOutboundValidation bool

	agentEngineOnce   sync.Once
	agentEngineMu     sync.Mutex
	agentEngineClosed bool
	agentEngineInst   *agent.Engine
	a2aOnce           sync.Once
	a2aRuntime        *a2aService
	mcpOnce           sync.Once
	mcpHandler        *mcp.Server

	protocolServiceOnce       sync.Once
	protocolServiceInst       *protocol.Service
	protocolServiceErr        error
	isProtocolRuntimeRequired atomic.Bool
	protocolRuntimeReady      atomic.Bool
	protocolRuntimeFailure    atomic.Pointer[string]
	protocolStartupFailure    atomic.Pointer[protocolStartupFailure]
	protocolStartupMu         sync.Mutex
	gatewaySessions           gatewaySessionSet
	protocolUses              protocolRevisionUses
	gatewayJobs               gatewayJobService
}

// --- affinity.go ---

// affinityCacheMaxEntries sets a generous upper bound on per-(key, group) sticky
// routing entries so high-cardinality traffic cannot grow the cache unboundedly.
const affinityCacheMaxEntries = 131072

type affinityCacheKey struct {
	keyHash string
	groupID string
}

type affinityCache struct {
	entries *otter.Cache[affinityCacheKey, string]
}

func newAffinityCache() *affinityCache {
	return &affinityCache{entries: otter.Must(&otter.Options[affinityCacheKey, string]{
		MaximumSize:      affinityCacheMaxEntries,
		ExpiryCalculator: otter.ExpiryWriting[affinityCacheKey, string](AffinityTTL),
	})}
}

// get 返回未过期的粘连模型名；无或已过期返回 ""。
func (a *affinityCache) get(keyHash, groupID string) string {
	if a == nil || keyHash == "" {
		return ""
	}
	model, _ := a.entries.GetIfPresent(affinityCacheKey{keyHash, groupID})
	return model
}

// set 记录一次成功的模型，刷新 TTL。
func (a *affinityCache) set(keyHash, groupID, modelName string) {
	if a == nil || keyHash == "" || modelName == "" {
		return
	}
	a.entries.Set(affinityCacheKey{keyHash, groupID}, modelName)
}

// removeGroup 删除与指定模型组相关的全部粘滞条目，供组被删除时清理运行时状态。
func (a *affinityCache) removeGroup(groupID string) {
	if a == nil {
		return
	}
	for key := range a.entries.Keys() {
		if key.groupID == groupID {
			a.entries.Invalidate(key)
		}
	}
}

func (a *affinityCache) close() {
	if a != nil {
		a.entries.StopAllGoroutines()
	}
}

// applyAffinity 把粘连模型（若存在且仍在候选集合内）提到候选列表最前面，
// 其余顺序保持不变。返回新切片，不修改入参。
func applyAffinity(candidates []config.ModelRef, stickyModel string) []config.ModelRef {
	if stickyModel == "" || len(candidates) <= 1 {
		return candidates
	}
	idx := -1
	for i, c := range candidates {
		if c.Name == stickyModel {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return candidates // 不在候选集 或 已在最前
	}
	reordered := make([]config.ModelRef, 0, len(candidates))
	reordered = append(reordered, candidates[idx])
	reordered = append(reordered, candidates[:idx]...)
	reordered = append(reordered, candidates[idx+1:]...)
	return reordered
}

// --- bootstrap.go ---

func New(cfg *config.Config) *Server {
	engine := newHTTPEngine(cfg)
	server := &Server{
		config: cfg, engine: engine,
		protocolTransport: relay.NewProtocolTransport(time.Duration(cfg.GetHTTPTimeout()) * time.Second),
		affinity:          newAffinityCache(),
		catalog: newModelCatalog(cfg.GetModelCatalog, func() string {
			dbPath := cfg.GetDatabasePath()
			if strings.TrimSpace(dbPath) == "" {
				return ""
			}
			return filepath.Join(filepath.Dir(dbPath), "model-catalog.json")
		}),
	}
	server.initLifecycle()
	server.logger = logging.New(cfg.GetLoggingOptions(), nil)
	engine.Use(server.requestLifecycle(), server.requestLogging())
	store, err := storage.OpenWithLogPath(cfg.GetDatabasePath(), cfg.GetLogDatabasePath(), cfg.GetDBEncryptionKey())
	if err != nil {
		server.startupErr = fmt.Errorf("open sqlite store: %w", err)
		return server
	}
	server.store = store
	server.logger = logging.New(cfg.GetLoggingOptions(), logging.NewWriter(store.LogStore.WriteSystemLogBatch))
	if hasEncrypted, decryptOK, err := store.SecretIntegrityProbe(context.Background()); err != nil {
		server.logEvent("error").Err(err).Msg("secret integrity probe failed")
	} else if hasEncrypted && !decryptOK {
		server.logEvent("error").Msg("encrypted secrets cannot be decrypted; restore the original .master-key or ELYSIA_API_MASTER_KEY. Routing and token/source administration are unavailable until repaired; rows are retained")
	}
	protocolErr := server.initializeProtocolRuntime(context.Background())
	server.syncOutboundPolicy()
	if protocolErr != nil {
		server.logEvent("error").Err(protocolErr).Msg("protocol runtime requires repair; generation is disabled")
	}
	listen := cfg.GetServer()
	server.logSystemEvent("info", "server started", map[string]any{
		"version": AppVersion, "host": listen.Host, "port": listen.Port,
	})
	return server
}

func newHealthChecker(s *Server) *healthChecker {
	ctx, cancel := context.WithCancel(context.Background())
	return &healthChecker{
		store: s.store, settings: s.config.GetHealthCheckConfig,
		logEvent: s.logEvent, probe: s.probeModelHealth, invalidate: s.invalidateRouteCache,
		failures: make(map[string]int), ctx: ctx, cancel: cancel, done: make(chan struct{}),
	}
}

func newUsageRetention(s *Server) *usageRetention {
	ctx, cancel := context.WithCancel(context.Background())
	return &usageRetention{
		store: s.store, usageLogConfig: s.usageLogConfig,
		systemLogConfig: func() config.LogRetentionResolved {
			if s.config == nil {
				return config.LogRetentionResolved{}
			}
			return s.config.GetSystemLogConfig()
		},
		usageAssetsRoot: s.usageAssetsRoot, persistMu: &s.usagePersistMu,
		changed: func() { s.usageCache.flush(); s.usageSeq.Add(1) },
		ctx:     ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}),
		stats: retentionStats{State: "idle", Phase: "idle"},
	}
}

func (s *Server) sourceRefreshJobs() *sourceRefreshJobs {
	s.initLifecycle()
	j := &s.refreshJobs
	j.once.Do(func() {
		j.ctx, j.refresh = s.lifecycleCtx, s.refreshSourceByID
		j.exists = func(ctx context.Context, id string) (bool, error) {
			_, found, err := s.findSourceByID(ctx, id)
			return found, err
		}
		j.invalidate, j.log = s.invalidateRouteCache, s.logSystemEvent
	})
	return j
}

// --- browser_launch.go ---

func consoleLaunchURL(host string, port int) string {
	browserHost := strings.TrimSpace(host)
	if strings.HasPrefix(browserHost, "[") && strings.HasSuffix(browserHost, "]") {
		browserHost = browserHost[1 : len(browserHost)-1]
	}
	switch strings.ToLower(browserHost) {
	case "", "0.0.0.0", "::", "localhost":
		browserHost = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s/ui/", net.JoinHostPort(browserHost, strconv.Itoa(port)))
}

// launchBrowser 尽力打开系统默认浏览器；命令缺失（典型为无桌面服务器）
// 返回 false，调用方静默降级。
func launchBrowser(url string) bool {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		// rundll32 走 ShellExecute 路径，不会闪 cmd 窗口。
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		command = exec.Command("open", url)
	default:
		command = exec.Command("xdg-open", url)
	}
	if err := command.Start(); err != nil {
		return false
	}
	go func() { _ = command.Wait() }()
	return true
}

// launchConsoleBrowser 按配置打开控制台（nil = 默认尝试）。必须在监听
// 建立之后调用——起不来就不弹窗。打开是尽力而为（Start 成功不代表真的
// 打开了），日志措辞与失败分支都保持可排查。
func launchConsoleBrowser(openBrowser *bool, host string, port int) {
	enabled := openBrowser == nil || *openBrowser
	if value, present := os.LookupEnv("ELYSIA_API_OPEN_BROWSER"); present {
		if override, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			enabled = override
		} else {
			logging.Warn().Msg("ELYSIA_API_OPEN_BROWSER 不是有效布尔值，沿用 openBrowserOnStart 配置")
		}
	}
	if !enabled {
		return
	}
	url := consoleLaunchURL(host, port)
	if launchBrowser(url) {
		logging.Info().Msgf("已尝试在默认浏览器打开控制台: %s（config.json 可设 openBrowserOnStart: false 关闭）", url)
	} else {
		logging.Warn().Msgf("未拉起浏览器（无可用打开命令或启动失败），控制台地址: %s", url)
	}
}

// --- capability_pruning.go ---

var (
	toolCapabilityFamily  = []protocol.Capability{protocol.FunctionToolsCapability, protocol.FreeTextToolsCapability, protocol.ServerToolsCapability}
	mediaCapabilityFamily = []protocol.Capability{protocol.ImagesCapability, protocol.AudioCapability, protocol.VideoCapability}
)

// stripMediaCapabilities 就地裁剪视觉/听觉媒体能力（模型未声明 vision 时）。
func stripMediaCapabilities(capabilities protocol.CapabilitySet, visionCapable bool) {
	if visionCapable {
		return
	}
	for _, capability := range mediaCapabilityFamily {
		delete(capabilities, capability)
	}
}

// --- constants.go ---

const (
	AffinityTTL          = 5 * time.Minute
	HealthProbeMaxTokens = 1
	RetryErrorMaxLen     = 512
)

// 转发/管理响应的通用字面量（避免散落各处的魔法字符串）。
const (
	contentTypeJSON = "application/json"
	// statusClientClosedRequest 是 nginx 惯例的「客户端提前断开」哨兵码，
	// 记录在 usage 日志中标记完成前被取消的请求。
	statusClientClosedRequest = 499
	// nulSeparator 是拼接键/摘要时的部件分隔符：调用方保证各部件本身不含
	// NUL，故用它避免 "ab"+"c" 与 "a"+"bc" 撞成同一键。它只用于拼接；
	// 入参校验里拒绝控制字符的 NUL 是另一回事，不复用本常量。
	nulSeparator = "\x00"
)

// ErrorKind* 是 usage 记录 errorKind 字段的归类值（供面板筛选/展示）。
// 未归类的失败保持空串，不参与前端徽标渲染。
const (
	ErrorKindClientCanceled      = "client_canceled"
	ErrorKindUpstream            = "upstream" // 上游转发失败/候选耗尽
	ErrorKindUpstreamIdleTimeout = "upstream_idle_timeout"
)

// RelayMode / ResponsesMode 是 usage 记录的序列化字段值（统计侧按字面比对，
// 拼错即统计失真），统一在此定义。
const (
	CacheHeaderImmutable     = "public, max-age=31536000, immutable"
	UsageLogsDefaultPageSize = 50
	StreamEventsCacheMax     = 50
	RetryEventsCacheMax      = 50
)

// Gemini 列表接口未回传 token 限额时的默认回填值。
const (
	geminiDefaultInputTokenLimit  = 1048576
	geminiDefaultOutputTokenLimit = 8192
)

// --- failure_evidence.go ---

type transportFailure struct {
	Kind  string                `json:"kind"`
	Phase relay.StreamIdlePhase `json:"phase"`
}

// recordFailureEvidence keeps transport and conversion evidence independent of
// the primary provider failure. The caller retains HTTP and cancellation policy.
func recordFailureEvidence(record *usageRecord, err error) {
	var idle *relay.StreamIdleError
	if errors.As(err, &idle) {
		record.TransportFailure = &transportFailure{Kind: ErrorKindUpstreamIdleTimeout, Phase: idle.Phase}
		record.ErrorKind = ErrorKindUpstreamIdleTimeout
	}
	var resource *protocol.ResourceLimitError
	if errors.As(err, &resource) && record.TransportFailure == nil {
		record.ErrorKind = string(protocol.LimitExceeded)
	}
	var conversion *protocol.ConversionError
	if errors.As(err, &conversion) {
		record.appendConversionIssues(conversion.Issues)
		if len(conversion.Issues) > 0 && record.TransportFailure == nil {
			record.ErrorKind = string(conversion.Issues[0].Code)
		}
	}
	if issue := independentConversionIssue(err); issue != nil {
		record.appendConversionIssues([]protocol.ConversionIssue{*issue})
		if record.TransportFailure == nil {
			record.ErrorKind = string(issue.Code)
		}
	}
	if class := generationFailureClass(err); class != "" {
		record.ErrorKind = string(class)
	} else if record.UpstreamHTTPStatus >= 400 {
		record.ErrorKind = ErrorKindUpstream
	}
}

// --- lifecycle.go ---

func (s *Server) ListenAndServe() (result error) {
	s.initLifecycle()
	defer func() { s.doShutdown(); result = errors.Join(result, s.shutdownErr) }()
	if s.startupErr != nil {
		return s.startupErr
	}
	s.setupRoutes()
	// OnRun runs after Hertz initialization, before binding the listener. Any
	// hook or bind failure still goes through the deferred application shutdown.
	s.engine.OnRun = append(s.engine.OnRun, s.startServices)

	listen := s.config.GetServer()
	addr := fmt.Sprintf("%s:%d", listen.Host, listen.Port)
	s.logEvent("info").Str("address", addr).Msg("starting server")

	// main owns OS signals; all shutdown sources share RequestShutdown.
	serveDone := make(chan struct{})
	defer close(serveDone)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for !s.engine.IsRunning() {
			select {
			case <-serveDone:
				return
			case <-ticker.C:
			}
		}
		launchConsoleBrowser(s.config.OpenBrowserOnStart, listen.Host, listen.Port)
		select {
		case <-s.shutdownRequested:
			s.logEvent("info").Msg("shutdown requested; draining")
		case <-serveDone:
			return
		}
		s.doShutdown()
	}()

	return s.engine.Run()
}

func (s *Server) startServices(context.Context) error {
	s.startUsageWriter()
	if err := s.startGatewayJobs(); err != nil {
		return err
	}
	if s.store != nil {
		s.store.StartRollupBackfill()
	}
	go s.catalog.runPeriodic()
	s.healthChecker = newHealthChecker(s)
	s.healthChecker.start()
	s.usageRetention = newUsageRetention(s)
	s.usageRetention.start()
	s.memoryDone = make(chan struct{})
	go s.runMemoryReclaimer(s.lifecycleCtx)
	return nil
}

func (s *Server) initLifecycle() {
	s.lifecycleOnce.Do(func() {
		s.lifecycleCtx, s.lifecycleCancel = context.WithCancel(context.Background())
		s.usageWriteCtx, s.usageWriteCancel = context.WithCancel(context.Background())
		s.shutdownRequested = make(chan struct{})
		s.shutdownDone = make(chan struct{})
	})
}

// RequestShutdown is safe before ListenAndServe binds its listener.
func (s *Server) RequestShutdown() {
	s.initLifecycle()
	s.shutdownRequestOnce.Do(func() { close(s.shutdownRequested) })
}

func (s *Server) shutdown(ctx context.Context, c *app.RequestContext) {
	s.logSystemEvent("info", "server shutdown requested", nil)
	c.JSON(http.StatusOK, utils.H{"shuttingDown": true})
	// JSON is buffered. Signal only after Hertz has attempted to send the
	// acknowledgment; RequestShutdown must remain non-blocking inside Finish.
	onHTTPComplete(c, s.RequestShutdown)
}

func (s *Server) doShutdown() {
	s.initLifecycle()
	s.shutdownOnce.Do(func() {
		defer close(s.shutdownDone)
		defer s.closeCaches()
		deadline := time.Now().Add(12 * time.Second)
		defer s.usageWriteCancel()
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		s.httpRequests.stop()
		s.preparationLimiter().Close()
		s.lifecycleCancel()
		if s.memoryDone != nil {
			<-s.memoryDone
		}
		if s.healthChecker != nil {
			s.healthChecker.cancel()
		}
		if s.catalog != nil {
			s.catalog.cancel()
		}
		if s.usageRetention != nil {
			s.usageRetention.cancel()
		}
		s.agentEngineMu.Lock()
		s.agentEngineClosed = true
		agentEngine := s.agentEngineInst
		s.agentEngineMu.Unlock()
		storageSafe := true
		if agentEngine != nil {
			if err := agentEngine.Shutdown(ctx); err != nil {
				s.logEvent("error").Err(err).Msg("agent shutdown error")
				s.shutdownErr = errors.Join(s.shutdownErr, err)
				storageSafe = false
			}
		}
		// Sessions and jobs own long-lived connections and stop before HTTP drains.
		s.gatewaySessions.stop()
		s.gatewayJobs.stop()
		if s.engine != nil && s.engine.IsRunning() {
			httpCtx, stopHTTP := context.WithTimeout(ctx, 5*time.Second)
			if err := s.engine.Shutdown(httpCtx); err != nil || httpCtx.Err() != nil {
				s.logEvent("warn").Err(err).Msg("HTTP graceful shutdown timed out; canceling connections")
				_ = s.engine.Close()
			}
			stopHTTP()
		}
		// Also covers an engine that returned after an external listener close.
		s.httpRequests.interrupt()
		requestsDone := make(chan struct{})
		go func() { s.httpRequests.wait(); s.sourceRefreshJobs().wait(); close(requestsDone) }()
		select {
		case <-requestsDone:
		case <-ctx.Done():
			s.logEvent("error").Err(ctx.Err()).Msg("request shutdown error")
			s.shutdownErr = errors.Join(s.shutdownErr, ctx.Err())
			storageSafe = false
		}
		if s.healthChecker != nil {
			s.healthChecker.shutdown()
		}
		if s.catalog != nil {
			s.catalog.shutdown()
		}
		if s.usageRetention != nil {
			s.usageRetention.shutdown()
		}
		if s.store != nil {
			s.store.LogStore.StopBackground()
		}
		// Final persistence has its own budget after request producers stop.
		flushCtx, stopFlush := context.WithTimeout(context.Background(), 15*time.Second)
		defer stopFlush()
		cancelWrites := context.AfterFunc(flushCtx, s.usageWriteCancel)
		defer cancelWrites()
		s.stopUsageWriter()
		s.shutdownErr = errors.Join(s.shutdownErr, s.usagePersistenceError())
		if storageSafe {
			s.logSystemEvent("info", "server stopped; flushing logs", nil)
		}
		if s.logger != nil {
			s.shutdownErr = errors.Join(s.shutdownErr, s.logger.Close(flushCtx))
		}
		if s.store != nil && storageSafe {
			if err := s.store.Close(); err != nil {
				logging.Emergency("store close error", err)
				s.shutdownErr = errors.Join(s.shutdownErr, err)
			}
		} else if s.store != nil {
			logging.Emergency("shutdown deadline reached; active work still owns storage", s.shutdownErr)
		}
	})
}

func (s *Server) closeCaches() {
	s.affinity.close()
	s.usageCache.close()
	clearShortTokenHashCache()
}

// --- logging.go ---

func (s *Server) logSystemEvent(level, message string, fields map[string]any) {
	l := s.Logger().Component("server")
	l.WithLevel(logging.ParseLevel(level)).Fields(fields).Str("event_kind", "operation").Msg(message)
}

func (s *Server) Logger() *logging.Logger {
	if s.logger != nil {
		return s.logger
	}
	return logging.Default()
}

func (s *Server) logEvent(level string) *zerolog.Event {
	return s.Logger().Event(logging.ParseLevel(level)).Str("component", "server")
}

func (s *Server) requestLogging() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		started := time.Now()
		id := usageRequestID(started)
		c.Set("requestID", id)
		c.Header("X-Elysia-Request-Id", id)
		ctx = context.WithValue(ctx, requestIDContextKey{}, id)
		var logger zerolog.Logger
		debugEnabled := s.Logger().Enabled(zerolog.DebugLevel)
		if debugEnabled {
			logger = s.Logger().Component("http").With().Str("request_id", id).Logger()
			ctx = logger.WithContext(ctx)
		}
		trackHTTPDelivery(ctx, c)
		// Middleware return only ends application dispatch. Hertz still owns
		// BodyStream/hijack I/O; log from Finish before the lifecycle lease exits.
		onHTTPComplete(c, func() {
			delivery := freezeHTTPDelivery(c)
			transportErr := delivery.err
			level := zerolog.DebugLevel
			if c.Response.StatusCode() >= 500 || transportErr != nil {
				level = zerolog.ErrorLevel
			}
			if s.Logger().Enabled(level) {
				l := logger
				if !debugEnabled {
					l = s.Logger().Component("http").With().Str("request_id", id).Logger()
				}
				l.WithLevel(level).Err(transportErr).
					Interface("delivery", delivery.result).
					Str("method", string(c.Method())).Str("path", string(c.Path())).
					Int("status_code", c.Response.StatusCode()).Int64("duration_ms", time.Since(started).Milliseconds()).
					Msg("request completed")
				var failure *downstreamWriteError
				if errors.As(transportErr, &failure) {
					failure.isReported = true
				}
			}
		})
		defer func() {
			if recovered := recover(); recovered != nil {
				l := logger
				if !debugEnabled {
					l = s.Logger().Component("http").With().Str("request_id", id).Logger()
				}
				l.Error().Interface("panic", recovered).Bytes("stack", debug.Stack()).Msg("request panic")
				recoverHTTPResponse(c)
			}
		}()
		c.Next(ctx)
	}
}

// --- memory.go ---

const memoryIdleDelay = 5 * time.Second
const memoryReclaimCooldown = 30 * time.Second

// idleMemoryPolicy is driven only by the background sampler. Admissions update
// the existing request lock's epoch, not a timer, clock read or goroutine.
type idleMemoryPolicy struct {
	epoch       uint64
	quietSince  time.Time
	lastReclaim time.Time
}

func (p *idleMemoryPolicy) ready(now time.Time, epoch uint64, idle bool) bool {
	if !idle {
		p.epoch, p.quietSince = epoch, time.Time{}
		return false
	}
	if epoch != p.epoch || p.quietSince.IsZero() {
		p.epoch, p.quietSince = epoch, now
		return false
	}
	return now.Sub(p.quietSince) >= memoryIdleDelay && (p.lastReclaim.IsZero() || now.Sub(p.lastReclaim) >= memoryReclaimCooldown)
}

func reclaimableMemory(m runtime.MemStats, lastAlloc uint64) bool {
	retained := m.HeapIdle - min(m.HeapIdle, m.HeapReleased)
	// A burst can leave garbage in in-use spans until the next collection, so
	// already-idle spans alone miss exactly the post-load recovery we need.
	return m.TotalAlloc-lastAlloc >= 32<<20 || retained >= 32<<20 && retained >= m.HeapInuse/2
}

func (r *httpRequests) memorySnapshot() (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.epoch, !r.stopped && len(r.active) == 0 && r.background == 0
}

// Detached job transport must not look idle between HTTP submission and polling.
func (r *httpRequests) beginBackground() func() {
	r.mu.Lock()
	r.epoch++
	r.background++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.background--
		r.mu.Unlock()
	}
}

func (s *Server) memoryIdle() (uint64, bool) {
	epoch, idle := s.httpRequests.memorySnapshot()
	if !idle {
		return epoch, false
	}
	s.agentEngineMu.Lock()
	engine := s.agentEngineInst
	s.agentEngineMu.Unlock()
	if engine != nil && engine.HasActiveTurns() {
		return epoch, false
	}
	s.gatewaySessions.mu.Lock()
	idle = len(s.gatewaySessions.active) == 0
	s.gatewaySessions.mu.Unlock()
	s.refreshJobs.mu.Lock()
	idle = idle && len(s.refreshJobs.running) == 0
	s.refreshJobs.mu.Unlock()
	if s.catalog != nil {
		s.catalog.mu.RLock()
		idle = idle && !s.catalog.isRefreshing
		s.catalog.mu.RUnlock()
	}
	if s.usageRetention != nil {
		s.usageRetention.statsMu.Lock()
		idle = idle && s.usageRetention.stats.State != "running"
		s.usageRetention.statsMu.Unlock()
	}
	return epoch, idle
}

// Keep startup's one-time FreeOSMemory (tightenSetupGC's exit). This worker
// reclaims post-burst garbage and excess spans after a quiet window, never once per request.
// New admissions are not blocked by the collector; a request arriving just after
// the final idle snapshot can still overlap a GC pause (the limit is soft too).
func (s *Server) runMemoryReclaimer(ctx context.Context) {
	defer close(s.memoryDone)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var policy idleMemoryPolicy
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	lastAlloc := memory.TotalAlloc
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			epoch, idle := s.memoryIdle()
			if !policy.ready(now, epoch, idle) {
				continue
			}
			runtime.ReadMemStats(&memory)
			if !reclaimableMemory(memory, lastAlloc) {
				continue
			}
			latest, stillIdle := s.memoryIdle()
			if ctx.Err() != nil || !stillIdle || latest != epoch {
				continue
			}
			debug.FreeOSMemory()
			lastAlloc = memory.TotalAlloc
			policy.lastReclaim = time.Now()
		}
	}
}

// --- outbound.go ---

func (s *Server) syncOutboundPolicy() {
	policy := s.config.GetOutboundConfig()
	outbound.SetOutboundProxyURL(policy.ProxyURL)
	ranges := policy.DeniedIPRanges
	if ranges == nil {
		ranges = outbound.DefaultDeniedIPRanges
	}
	outbound.SetDeniedIPRanges(ranges)
}

func (s *Server) validateOutbound(raw string) error {
	return s.validateOutboundContext(context.Background(), raw)
}

func (s *Server) validateOutboundContext(ctx context.Context, raw string) error {
	if s.skipOutboundValidation {
		return nil
	}
	return outbound.ValidateBaseURL(ctx, raw)
}

// --- preparation.go ---

const preparationLeaseKey = "elysiaPreparationLease"

func (s *Server) preparationLimiter() *admission.Limiter {
	s.preparationOnce.Do(func() {
		cfg := s.config
		if cfg == nil {
			cfg = &config.Config{}
		}
		limits := cfg.GetPreparationLimits()
		s.preparation = admission.New(admission.Limits{Enabled: limits.Enabled, MaxConcurrent: limits.MaxConcurrent, MaxQueued: limits.MaxQueued, MaxReservedBodyBytes: limits.MaxReservedBodyBytes, QueueTimeout: limits.QueueTimeout})
	})
	return s.preparation
}

func (s *Server) acquireGatewayPreparation(ctx context.Context, c *app.RequestContext, bytes int64) error {
	if value, exists := c.Get(preparationLeaseKey); exists && value != nil {
		return nil
	}
	lease, err := s.preparationLimiter().Acquire(ctx, bytes)
	if err == nil {
		c.Set(preparationLeaseKey, lease)
	}
	return err
}

func (s *Server) releaseGatewayPreparation(c *app.RequestContext) {
	if value, exists := c.Get(preparationLeaseKey); exists && value != nil {
		value.(*admission.Lease).Release()
		c.Set(preparationLeaseKey, nil)
	}
}

func preparationStatus(err error) int {
	if errors.Is(err, admission.ErrCapacity) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusServiceUnavailable
}

func isPreparationFailure(err error) bool {
	return errors.Is(err, admission.ErrFull) || errors.Is(err, admission.ErrTimeout) || errors.Is(err, admission.ErrClosed) || errors.Is(err, admission.ErrCapacity)
}

func (s *Server) rejectPreparation(ctx context.Context, c *app.RequestContext, compiled *protocol.Compiled, err error) {
	status := preparationStatus(err)
	if status == http.StatusServiceUnavailable {
		c.Header("Retry-After", "1")
	}
	record := s.initUsageRecord(ctx, c, time.Now(), nil, builtin.FormatType(compiled.Identity().Family))
	record.IngressRevision, record.SourceFormat, record.RelayMode = compiled.Hash(), compiled.Identity().DefinitionID, "protocol_v2"
	installDownstreamCapture(c, record, downstreamCaptureLimit(s.usageLogConfig()))
	s.failGateway(ctx, c, record, status, err)
	s.recordHTTPUsage(c, record)
}

// --- route_cache.go ---

func (s *Server) invalidateRouteCache() {
	s.routes.Invalidate()
	clearShortTokenHashCache()
}

func (s *Server) forgetGroupRuntimeState(groupID string) {
	if groupID == "" {
		return
	}
	s.limiter.Forget(groupID)
	s.scheduler.ForgetGroup(groupID)
	s.affinity.removeGroup(groupID)
}

const maxRouteSnapshotRetries = 4

func (s *Server) routeSnapshot(ctx context.Context) *routing.Snapshot {
	if s.store == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for range maxRouteSnapshotRetries {
		snapshot, err := s.routes.Load(ctx, func(loadCtx context.Context) (*routing.Snapshot, error) {
			return routing.Load(loadCtx, s.store)
		})
		if snapshot != nil {
			return snapshot
		}
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				s.logEvent("error").Err(err).Msg("failed to load routes from sqlite")
			}
			return nil
		}
		if ctx.Err() != nil {
			return nil
		}
	}
	// Under continuous invalidation storms, read directly from SQLite so live
	// requests never observe a spurious nil snapshot (false 401/403/404).
	snapshot, err := routing.Load(ctx, s.store)
	if err != nil && !errors.Is(err, context.Canceled) {
		s.logEvent("error").Err(err).Msg("failed to load routes from sqlite")
	}
	return snapshot
}

func (s *Server) getGroups(ctx context.Context) []config.ModelGroupConfig {
	if snapshot := s.routeSnapshot(ctx); snapshot != nil {
		return snapshot.Groups
	}
	return nil
}

func (s *Server) findGroupByName(ctx context.Context, name string) *config.ModelGroupConfig {
	for _, group := range s.getGroups(ctx) {
		if group.Name == name {
			// Copy only the matched group; the cached snapshot remains read-only.
			groupCopy := group
			return &groupCopy
		}
	}
	return nil
}

var (
	setupGCTightenMu    sync.Mutex
	setupGCTightenDepth int
	setupGCPrevPercent  int
	setupGCPrevLimit    int64
)

// tightenSetupGC temporarily tightens GOGC and Go's soft memory limit while
// protocol runtime initialization compiles every package, so transient
// compiler/decoder graphs never permanently inflate Windows PeakWorkingSetSize.
// Measured on the shipped presets (GOMAXPROCS=2): 40 / 48 MiB keeps the peak
// working set of GOGC 10 / 24 MiB while cutting readiness by about 40%, because
// the tighter limit kept the collector running continuously (~950 cycles).
// The settings are process-wide, so serving handlers must not call it: in-flight
// gateway traffic would share them. Nested calls are reentrant and restore the
// exact prior settings on exit.
func tightenSetupGC() func() {
	setupGCTightenMu.Lock()
	if setupGCTightenDepth == 0 {
		setupGCPrevPercent = debug.SetGCPercent(40)
		setupGCPrevLimit = debug.SetMemoryLimit(48 << 20)
	}
	setupGCTightenDepth++
	setupGCTightenMu.Unlock()
	return func() {
		setupGCTightenMu.Lock()
		setupGCTightenDepth--
		if setupGCTightenDepth == 0 {
			debug.FreeOSMemory()
			debug.SetMemoryLimit(setupGCPrevLimit)
			debug.SetGCPercent(setupGCPrevPercent)
		}
		setupGCTightenMu.Unlock()
	}
}

func (s *Server) getContinuationCodec() *protocol.ContinuationCodec {
	key := s.config.GetDBEncryptionKey()
	if len(key) == 0 {
		return nil
	}
	keyStr := string(key)
	s.continuationCodecMu.RLock()
	if s.continuationCodec != nil && s.continuationCodecKey == keyStr {
		codec := s.continuationCodec
		s.continuationCodecMu.RUnlock()
		return codec
	}
	s.continuationCodecMu.RUnlock()
	codec, err := protocol.NewContinuationCodec(key)
	if err != nil {
		return nil
	}
	s.continuationCodecMu.Lock()
	s.continuationCodecKey = keyStr
	s.continuationCodec = codec
	s.continuationCodecMu.Unlock()
	return codec
}

func (s *Server) findAccessToken(ctx context.Context, token string) (config.AccessToken, bool) {
	if strings.TrimSpace(token) != "" {
		if snapshot := s.routeSnapshot(ctx); snapshot != nil {
			item, ok := snapshot.Tokens[token]
			return item, ok
		}
	}
	return config.AccessToken{}, false
}

// --- runtime_config.go ---

func (s *Server) updateRuntimeConfig(payload runtimeConfigPayload) (bool, error) {
	if err := validateRuntimeConfigPayload(&payload); err != nil {
		return false, err
	}
	s.configUpdateMu.Lock()
	defer s.configUpdateMu.Unlock()
	beforeServer := s.config.GetServer()
	beforeDatabase := s.config.GetDatabasePath()
	beforeLogDatabase := s.config.GetLogDatabasePath()
	beforePprof := s.config.GetEnablePprof()
	beforeUsage := s.config.GetUsageLogConfig()
	beforeSystem := s.config.GetSystemLogConfig()
	if err := s.config.Update(func(candidate *config.Config) error {
		applyRuntimeConfig(candidate, payload)
		return nil
	}); err != nil {
		if errors.Is(err, config.ErrDatabasePath) {
			return false, &runtimeConfigError{400, "invalid_database_path", err.Error()}
		}
		return false, err
	}
	s.Logger().Configure(s.config.GetLoggingOptions())
	if payload.HTTPTimeout != nil {
		s.protocolTransport.SetTimeout(time.Duration(s.config.GetHTTPTimeout()) * time.Second)
	}
	if payload.Outbound != nil {
		s.syncOutboundPolicy()
	}
	hasRestartChange := beforeServer != s.config.GetServer() || beforeDatabase != s.config.GetDatabasePath() || beforeLogDatabase != s.config.GetLogDatabasePath() || beforePprof != s.config.GetEnablePprof()
	if hasRestartChange {
		s.markRestartRequired()
	}
	if s.usageRetention != nil && retentionTightened(beforeUsage, s.config.GetUsageLogConfig(), beforeSystem, s.config.GetSystemLogConfig()) {
		s.usageRetention.triggerAsync()
	}
	return hasRestartChange, nil
}

func applyRuntimeConfig(candidate *config.Config, payload runtimeConfigPayload) {
	if payload.LogLevel != "" {
		candidate.SetLogLevel(payload.LogLevel)
	}
	if payload.HTTPTimeout != nil {
		candidate.SetHTTPTimeout(*payload.HTTPTimeout)
	}
	if payload.PanelAccessToken != nil {
		candidate.SetPanelAccessToken(*payload.PanelAccessToken)
	}
	if payload.DatabasePath != nil {
		candidate.SetDatabasePath(*payload.DatabasePath)
	}
	if payload.LogDatabasePath != nil {
		candidate.SetLogDatabasePath(strings.TrimSpace(*payload.LogDatabasePath))
	}
	candidate.SetLogOutput(payload.LogFormat, payload.LogPersistLevel)
	if payload.EnablePprof != nil {
		candidate.SetEnablePprof(*payload.EnablePprof)
	}
	if payload.Outbound != nil && payload.Outbound.DeniedIPRanges != nil {
		ranges := make([]string, len(payload.Outbound.DeniedIPRanges))
		for i, entry := range payload.Outbound.DeniedIPRanges {
			ranges[i] = strings.TrimSpace(entry)
		}
		candidate.SetOutboundDeniedIPRanges(ranges)
	}
	if payload.Outbound != nil && payload.Outbound.ProxyURL != nil {
		candidate.SetOutboundProxyURL(*payload.Outbound.ProxyURL)
	}
	if payload.UsageLog != nil {
		candidate.SetUsageLogConfig(*payload.UsageLog)
	}
	if payload.SystemLog != nil {
		candidate.SetSystemLogConfig(*payload.SystemLog)
	}
	if payload.ModelCatalog != nil && payload.ModelCatalog.SyncIntervalMinutes != nil {
		candidate.SetModelCatalogSyncInterval(*payload.ModelCatalog.SyncIntervalMinutes)
	}
	if payload.Agent != nil && payload.Agent.ToolLoopLimit != nil {
		candidate.SetAgentToolLoopLimit(*payload.Agent.ToolLoopLimit)
	}
	if payload.AgentRemote != nil {
		remote := candidate.GetAgentRemote()
		if payload.AgentRemote.Enabled != nil {
			remote.Enabled = payload.AgentRemote.Enabled
		}
		if payload.AgentRemote.PublicURL != nil {
			remote.PublicURL = strings.TrimSpace(*payload.AgentRemote.PublicURL)
		}
		candidate.SetAgentRemote(remote)
	}
	if payload.Host != "" {
		candidate.SetHost(payload.Host)
	}
	if payload.Port != 0 {
		candidate.SetPort(payload.Port)
	}
}

func isLimitTighter(before, after int64) bool {
	return after > 0 && (before == 0 || after < before)
}

func retentionTightened(beforeUsage, afterUsage config.UsageLogResolved, beforeSystem, afterSystem config.LogRetentionResolved) bool {
	return isLimitTighter(int64(beforeUsage.RetentionDays), int64(afterUsage.RetentionDays)) ||
		isLimitTighter(beforeUsage.MaxContentBytes, afterUsage.MaxContentBytes) ||
		isLimitTighter(int64(beforeUsage.MaxRecords), int64(afterUsage.MaxRecords)) ||
		isLimitTighter(int64(beforeSystem.RetentionDays), int64(afterSystem.RetentionDays)) ||
		isLimitTighter(int64(beforeSystem.MaxContentMB), int64(afterSystem.MaxContentMB)) ||
		isLimitTighter(int64(beforeSystem.MaxRecords), int64(afterSystem.MaxRecords))
}

// --- turn_state_redaction.go ---

var partialTurnStateKey = regexp.MustCompile(`(?i)\\*"x-codex-turn-state\\*"\s*:`)

func redactUsageTurnState(text string) string {
	return redactTurnStateText(text, 0)
}

func redactTurnStateText(text string, depth int) string {
	if depth >= protocol.DefaultLimits().Depth {
		return "[REDACTED: nested log limit]"
	}

	// Ordinary strings (notably base64 media) cannot hold a nested JSON tree.
	// Inspect structure before parsing; escaped keys inside real JSON still go
	// through the decoder and therefore cannot bypass redaction.
	trimmed := strings.TrimSpace(text)
	if len(trimmed) > 0 && strings.ContainsRune("{[\"", rune(trimmed[0])) {
		if value, ok := decodeUsageJSON(text); ok {
			if redactTurnStateValue(&value, depth+1) {
				encoded, _ := encodeUsageJSON(value)
				return encoded
			}
			return text
		}
	}

	if strings.Contains(text, "data:") {
		lines := strings.SplitAfter(text, "\n")
		hasDataLine := false
		for i, line := range lines {
			if payload, ok := strings.CutPrefix(line, "data:"); ok {
				hasDataLine = true
				ending := ""
				if strings.HasSuffix(payload, "\n") {
					payload, ending = strings.TrimSuffix(payload, "\n"), "\n"
				}
				lines[i] = "data:" + redactTurnStateText(payload, depth+1) + ending
			}
		}
		text = strings.Join(lines, "")
		if hasDataLine {
			return text
		}
	}
	return redactTruncatedTurnState(text)
}

func redactTruncatedTurnState(text string) string {
	// A literal quote is necessary for the fallback pattern to match.
	if strings.IndexByte(text, '"') < 0 {
		return text
	}
	if at := partialTurnStateKey.FindStringIndex(text); at != nil {
		return text[:at[0]] + `"x-codex-turn-state":"[REDACTED]"`
	}
	return text
}

func redactTurnStateValue(value *any, depth int) bool {
	isChanged := false
	switch node := (*value).(type) {
	case map[string]any:
		for key, child := range node {
			if strings.EqualFold(key, "x-codex-turn-state") {
				node[key], isChanged = "[REDACTED]", true
			} else if redactTurnStateValue(&child, depth) {
				node[key], isChanged = child, true
			}
		}
	case []any:
		for i := range node {
			isChanged = redactTurnStateValue(&node[i], depth) || isChanged
		}
	case string:
		redacted := redactTurnStateText(node, depth)
		if redacted != node {
			*value, isChanged = redacted, true
		}
	}
	return isChanged
}

// --- version.go ---

var AppVersion = "dev"

// AppCommit 是构建对应的 git 短哈希（同由构建脚本经 ldflags 注入）。版本号
// 在两次发版之间不变，无法区分构建新旧——缓存修复这类"刚落地就要验证"的
// 场景靠它确认二进制确实包含目标提交。未注入时为空。
var AppCommit = ""

// BuildIdentity 返回 "版本+提交" 形态的构建标识，用于启动日志与 /health。
func BuildIdentity() string {
	if AppCommit == "" {
		return AppVersion
	}
	return AppVersion + "+" + AppCommit
}
