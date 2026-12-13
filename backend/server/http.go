package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	hserver "github.com/cloudwego/hertz/pkg/app/server"
	hconfig "github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/cloudwego/hertz/pkg/common/tracer/stats"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/cloudwego/hertz/pkg/network/standard"
	hprotocol "github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/protocol/http1/ext"
	"github.com/cloudwego/hertz/pkg/protocol/http1/resp"
	"github.com/cloudwego/hertz/pkg/protocol/sse"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/logging"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/relay"
	"github.com/elysia-api/backend/storage"
	"github.com/elysia-api/backend/webui"
	"github.com/rs/zerolog"
)

// --- http.go ---

func (s *Server) setupRoutes() {
	if s.config.GetMaxBodyBytes() > 0 {
		s.engine.Use(func(ctx context.Context, c *app.RequestContext) {
			var budgetOK bool
			ctx, budgetOK = s.pinProtocolRequest(ctx, c)
			if !budgetOK {
				c.Abort()
				return
			}
			c.Next(ctx)
		})
	}
	handlers := [...]app.HandlerFunc{
		ingressGeneration:      s.chatCompletions,
		ingressTokenCount:      s.countTokens,
		ingressModelList:       s.listModels,
		ingressGeminiModelList: s.listGeminiModels,
	}
	for _, endpoint := range publicIngressEndpoints {
		s.engine.Handle(endpoint.method, endpoint.path, s.authMiddleware(), handlers[endpoint.handler])
	}
	s.engine.Any("/gateway/:protocolId/*path", s.authMiddleware(), s.gatewayProtocol)

	s.mountWebUI()
	if s.config.EnablePprof {
		debug := s.engine.Group("/debug/pprof")
		debug.Use(s.dashboardAuthMiddleware())
		debug.GET("/", serveProfileIndex)
		debug.GET("/:profile", serveProfile)
	}

	admin := s.engine.Group("/api/admin")
	admin.Use(s.dashboardAuthMiddleware())
	{
		s.setupAdminRoutes(admin)
		s.setupAgentRoutes(admin)
	}

	// AI 助手远程面：REST + MCP + A2A，共用 Bearer API key（agent 作用域）
	// 鉴权与 config.agentRemote 总开关。
	remote := s.engine.Group("/api")
	remote.Use(s.agentRemoteGate(), s.agentRemoteAuth())
	{
		s.setupAgentRemoteRoutes(remote)
	}
	s.engine.Any("/mcp", s.agentRemoteGate(), s.agentRemoteAuth(), s.handleMCP)
	s.engine.GET("/.well-known/agent-card.json", s.agentRemoteGate(), s.handleAgentCard)
	s.engine.POST("/a2a", s.agentRemoteGate(), s.agentRemoteAuth(), s.handleA2A)

	s.engine.GET("/health", s.healthCheck)
	s.engine.POST("/__reload", s.loopbackOnly(), s.reloadConfig)
	s.engine.POST("/__shutdown", s.loopbackOnly(), s.shutdown)
}

// mountWebUI 在 /ui 提供控制台静态资源，优先级：
//  1. 配置了 webuiDir 且目录存在 → 用外部目录（开发期 / 自定义覆盖）；
//  2. 否则使用内嵌资源（//go:embed，开箱即用、零配置）；
//  3. 两者都没有 → 记日志说明 WebUI 未启用，不静默 404。
func (s *Server) mountWebUI() {
	if dir := strings.TrimSpace(s.config.WebUIDir); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			s.engine.Static("/ui", dir)
			s.logEvent("info").Str("path", dir).Msg("WebUI mounted from external directory")
			return
		}
		s.logEvent("warn").Str("path", dir).Msg("configured webuiDir not found; falling back to embedded WebUI")
	}

	if sub, ok := webui.FS(); ok {
		// hashed 文件名的静态资源可永久强缓存；其余（index.html）必须每次
		// 重新校验，避免升级二进制后旧 index 引用新 hash 资源 404 白屏。
		// 原生资源 handler 只读取文件，子目录返回 404。
		ui := s.engine.Group("/ui", func(ctx context.Context, c *app.RequestContext) {
			if strings.HasPrefix(string(c.Path()), "/ui/assets/") {
				c.Header("Cache-Control", CacheHeaderImmutable)
			} else {
				c.Header("Cache-Control", "no-cache")
			}
		})
		assets := serveEmbeddedUI(sub)
		ui.GET("/*filepath", assets)
		ui.HEAD("/*filepath", assets)
		s.logEvent("info").Msg("WebUI mounted from embedded assets at /ui")
		return
	}

	s.logEvent("warn").Msg("WebUI is not available; /ui is disabled")
}

func (s *Server) reloadConfig(ctx context.Context, c *app.RequestContext) {
	s.configUpdateMu.Lock()
	defer s.configUpdateMu.Unlock()
	oldServer := s.config.GetServer()
	oldHost := oldServer.Host
	oldPort := oldServer.Port
	oldHTTPTimeout := s.config.GetHTTPTimeout()
	oldDatabase, oldLogDatabase := s.config.GetDatabasePath(), s.config.GetLogDatabasePath()
	oldUsage, oldSystem := s.config.GetUsageLogConfig(), s.config.GetSystemLogConfig()

	if err := s.config.Reload(); err != nil {
		s.logSystemEvent("warn", "config reload failed", map[string]any{"error": err.Error()})
		c.JSON(http.StatusInternalServerError, utils.H{
			"reloaded": false,
			"error":    err.Error(),
		})
		return
	}
	s.Logger().Configure(s.config.GetLoggingOptions())
	if oldDatabase != s.config.GetDatabasePath() || oldLogDatabase != s.config.GetLogDatabasePath() {
		s.markRestartRequired()
	}
	if s.usageRetention != nil && retentionTightened(oldUsage, s.config.GetUsageLogConfig(), oldSystem, s.config.GetSystemLogConfig()) {
		s.usageRetention.triggerAsync()
	}
	s.logSystemEvent("info", "config reloaded", nil)

	newServer := s.config.GetServer()
	serverChanged := oldHost != newServer.Host || oldPort != newServer.Port
	// httpTimeout 属于 adapter 客户端参数,config.json 路径的热重载也要下发
	//(此前只有管理端 PUT 会 SetTimeout,文件路径改超时静默不生效直到重启)。
	if timeout := s.config.GetHTTPTimeout(); timeout != oldHTTPTimeout {
		s.logEvent("info").Int("old_timeout", oldHTTPTimeout).Int("timeout", timeout).Msg("HTTP timeout hot-reloaded")
		duration := time.Duration(timeout) * time.Second
		s.protocolTransport.SetTimeout(duration)
	}
	// 配置热更新后失效路由缓存，下次请求按新配置重建（借鉴 SyncOptions）。
	s.invalidateRouteCache()
	// 出站禁止 IP 段可能随配置变更，同步到 outbound 包（即时生效）。
	// 自定义协议存 SQLite，不随 config.json 热重载：管理端点写入时即时同步。
	s.syncOutboundPolicy()
	if serverChanged {
		s.markRestartRequired()
		s.logEvent("info").Msgf(
			"Config hot-reloaded successfully, but server listen address change requires restart (old=%s:%d new=%s:%d)",
			oldHost,
			oldPort,
			newServer.Host,
			newServer.Port,
		)
	} else {
		s.logEvent("info").Msg("config hot-reloaded successfully")
	}

	c.JSON(http.StatusOK, utils.H{
		"reloaded":                     true,
		"debugMode":                    s.config.IsDebugMode(),
		"verboseLog":                   s.config.IsVerboseLog(),
		"serverChangedRequiresRestart": serverChanged,
		"server": utils.H{
			"oldHost": oldHost,
			"oldPort": oldPort,
			"newHost": newServer.Host,
			"newPort": newServer.Port,
		},
	})
}

func (s *Server) chatCompletions(ctx context.Context, c *app.RequestContext) {
	s.serveVersionedPublicIngress(ctx, c)
}
func (s *Server) responses(ctx context.Context, c *app.RequestContext) {
	s.serveVersionedPublicIngress(ctx, c)
}

// validateModelGroup 验证模型组配置,失败返回按稳定错误分类组织的核心错误
// (各线制的状态码/type/code 由分类派生;消息不暴露内部「组」概念)。
func (s *Server) validateModelGroup(ctx context.Context, groupName string) (*config.ModelGroupConfig, *builtin.GatewayError) {
	if groupName == "" {
		return nil, &builtin.GatewayError{Class: builtin.ErrorClassInvalidRequest, Message: "model name is required"}
	}
	group := s.findGroupByName(ctx, groupName)
	if group == nil || len(group.Models) == 0 {
		// 组不存在与组内无可用模型对客户端同义:该模型不可用。
		// 4xx 让 SDK/Codex 停止自动重试并正确提示。
		return nil, &builtin.GatewayError{
			Class:   builtin.ErrorClassModelNotFound,
			Message: fmt.Sprintf("The model '%s' does not exist or is not available", groupName),
		}
	}
	if !group.Enabled {
		return nil, &builtin.GatewayError{
			Class:   builtin.ErrorClassPermission,
			Message: fmt.Sprintf("The model '%s' is disabled by the administrator", groupName),
		}
	}
	return group, nil
}

func (s *Server) listModels(ctx context.Context, c *app.RequestContext) {
	s.servePublicModelCatalog(ctx, c)
}

func (s *Server) listGeminiModels(ctx context.Context, c *app.RequestContext) {
	s.servePublicModelCatalog(ctx, c)
}

func (s *Server) countTokens(ctx context.Context, c *app.RequestContext) {
	selection, ok := s.requireIngress(c)
	if !ok {
		return
	}
	if !s.serveTokenCounting(ctx, c, selection) {
		s.writeTokenCountError(ctx, c, http.StatusNotFound, gatewayIssue(selection.compiled.Identity(), protocol.UnsupportedCapability, "/operations", "protocol has no declared token counting operation"))
	}
}

func (s *Server) healthCheck(ctx context.Context, c *app.RequestContext) {
	// 公开（无鉴权）健康端点，供负载均衡 / k8s 探针使用。
	// 深入探测数据库依赖：store 不可用或 Ping 失败时返回 503，
	// 这样探针能据此摘除不健康实例。
	dbOK, logDBOK := false, false
	if s.store != nil {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		dbOK = s.store.Ping(ctx) == nil
		logDBOK = s.store.LogStore.Ping(ctx) == nil
	}

	status := "ok"
	code := http.StatusOK
	if !dbOK {
		status = "degraded"
		code = http.StatusServiceUnavailable
	}
	c.JSON(code, utils.H{"status": status, "database": dbOK, "logDatabase": logDBOK, "version": AppVersion, "commit": AppCommit})
}

// --- downstream_capture.go ---

type downstreamCapture struct {
	response  *hprotocol.Response
	streaming bool
	buf       []byte
	limit     int
	truncated bool
}

func (w *downstreamCapture) capture(data []byte) {
	if w.limit <= 0 || w.truncated {
		return
	}
	remaining := w.limit - len(w.buf)
	if remaining <= 0 {
		w.truncated = true
		return
	}
	if len(data) > remaining {
		w.buf = append(w.buf, data[:remaining]...)
		w.truncated = true
		return
	}
	w.buf = append(w.buf, data...)
}

// downstreamBody 返回已捕获的下游响应体，作为 usageBody（content 已是最终写出的
// 原始字节；这里不做 JSON 脱敏，因为下游响应通常不含上游密钥，且需保留原文供导出。
// 媒体外置与最终截断在 recordUsage 物化后经 finalizeDownstreamBody 统一处理）。
func (w *downstreamCapture) downstreamBody() usageBody {
	if w.response != nil && !w.streaming {
		w.buf, w.truncated = nil, false
		body := w.response.Body()
		if w.limit <= 0 {
			return usageBody{}
		}
		w.truncated = len(body) > w.limit
		return usageBody{Content: string(body[:min(len(body), w.limit)]), Truncated: w.truncated}
	}
	return usageBody{Content: string(w.buf), Truncated: w.truncated}
}

// downstreamMediaHeadroom 是外置开启时 tee 缓冲在请求体上限之上的媒体余量：
// 大图/音频的 base64 在截断前必须先完整进入 buffer 才能被提取出来。
const downstreamMediaHeadroom = 8 * 1024 * 1024

// downstreamCaptureLimit 由日志配置推导 tee 缓冲上限：不保存请求体（0）时
// 完全不捕获；外置开启时放宽到 max(上限, 8MiB)。
func downstreamCaptureLimit(cfg config.UsageLogResolved) int {
	if cfg.BodyMaxBytes <= 0 {
		return 0
	}
	limit := cfg.BodyMaxBytes
	if cfg.ExternalizeMedia && limit < downstreamMediaHeadroom {
		limit = downstreamMediaHeadroom
	}
	return limit
}

// installDownstreamCapture registers the request's capture with its usage record.
func installDownstreamCapture(c *app.RequestContext, record *usageRecord, limit int) *downstreamCapture {
	if record == nil {
		return nil
	}
	if existing, ok := c.Get("downstreamCapture"); ok {
		record.downstream = existing.(*downstreamCapture)
		return record.downstream
	}
	capture := &downstreamCapture{response: &c.Response, limit: limit}
	c.Set("downstreamCapture", capture)
	if stream := currentResponseStream(c); stream != nil {
		stream.capture = capture
		capture.streaming = true
	}
	record.downstream = capture
	return capture
}

// --- hertz_disconnect.go ---

const (
	httpDisconnectInterval       = 100 * time.Millisecond
	standardUnlimitedIdleTimeout = -time.Nanosecond
)

type httpDisconnectWatch struct {
	raw        syscall.RawConn
	cancel     context.CancelCauseFunc
	isDisabled bool // protected by the monitor lock
}

// The monitor owns only connection observations and cancellation functions. It
// never reads HTTP data or retains a pooled Hertz RequestContext.
type httpDisconnectMonitor struct {
	mu          sync.Mutex
	watches     map[*httpDisconnectWatch]struct{}
	isRunning   bool
	isClosed    bool
	probeFailed bool
	wake        chan struct{}
	stop        chan struct{}
	workers     sync.WaitGroup
	probe       func(syscall.RawConn) (bool, error)
}

func newHTTPDisconnectMonitor(probe func(syscall.RawConn) (bool, error)) *httpDisconnectMonitor {
	return &httpDisconnectMonitor{
		watches: make(map[*httpDisconnectWatch]struct{}),
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		probe:   probe,
	}
}

type httpSocketInfo struct {
	conn   net.Conn
	raw    syscall.RawConn
	rawErr error
}

func (monitor *httpDisconnectMonitor) middleware() app.HandlerFunc {
	return func(ctx context.Context, request *app.RequestContext) {
		info, ok := ctx.Value(httpSocketKey{}).(httpSocketInfo)
		if !ok || info.conn == nil {
			// In-memory handler calls have no transport to observe.
			request.Next(ctx)
			return
		}
		ctx, finish := monitor.watch(ctx, info)
		onHTTPComplete(request, finish)
		request.Next(ctx)
	}
}

func (monitor *httpDisconnectMonitor) watch(ctx context.Context, info httpSocketInfo) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	watch := &httpDisconnectWatch{cancel: cancel, raw: info.raw}
	err := info.rawErr
	if err != nil {
		watch.isDisabled = true
	}
	monitor.mu.Lock()
	if monitor.isClosed {
		monitor.mu.Unlock()
		cancel(errHTTPServerShutdown)
		return ctx, func() {}
	}
	monitor.watches[watch] = struct{}{}
	if !monitor.isRunning {
		monitor.isRunning = true
		monitor.workers.Add(1)
		go monitor.run()
	}
	monitor.mu.Unlock()
	if err != nil {
		if errors.Is(err, net.ErrClosed) {
			cancel(&downstreamObservationError{cause: err})
		} else {
			monitor.reportProbeFailure(err)
		}
	}
	return ctx, func() {
		cancel(nil)
		monitor.mu.Lock()
		delete(monitor.watches, watch)
		monitor.mu.Unlock()
	}
}

func (monitor *httpDisconnectMonitor) run() {
	defer monitor.workers.Done()
	ticker := time.NewTicker(httpDisconnectInterval)
	defer ticker.Stop()
	idleTicks := 0
	for {
		monitor.mu.Lock()
		if monitor.isClosed {
			monitor.isRunning = false
			monitor.mu.Unlock()
			return
		}
		if len(monitor.watches) == 0 {
			idleTicks++
			if idleTicks >= 3 {
				// Registration and idle exit share the lock: a new request either
				// belongs to this loop or starts its replacement.
				monitor.isRunning = false
				monitor.mu.Unlock()
				return
			}
			monitor.mu.Unlock()
			select {
			case <-ticker.C:
			case <-monitor.stop:
			}
			continue
		}
		idleTicks = 0
		watches := make([]*httpDisconnectWatch, 0, len(monitor.watches))
		for watch := range monitor.watches {
			if !watch.isDisabled {
				watches = append(watches, watch)
			}
		}
		monitor.mu.Unlock()
		for _, watch := range watches {
			isDisconnected, err := monitor.probe(watch.raw)
			if !isDisconnected && err == nil {
				continue
			}
			monitor.mu.Lock()
			_, isActive := monitor.watches[watch]
			if isActive {
				watch.isDisabled = true
			}
			monitor.mu.Unlock()
			if !isActive {
				continue
			}
			if isDisconnected {
				cause := err
				if cause == nil {
					cause = errDownstreamDisconnected
				}
				watch.cancel(cause)
			} else {
				monitor.reportProbeFailure(err)
			}
		}
		select {
		case <-ticker.C:
		case <-monitor.wake:
		case <-monitor.stop:
		}
	}
}

func (monitor *httpDisconnectMonitor) reportProbeFailure(err error) {
	monitor.mu.Lock()
	shouldReport := !monitor.probeFailed
	monitor.probeFailed = true
	monitor.mu.Unlock()
	if shouldReport {
		hlog.SystemLogger().Warnf("Windows client disconnect observation is unavailable: %v; waiting requests may continue after the client disconnects", err)
	}
}

func (monitor *httpDisconnectMonitor) close() {
	monitor.mu.Lock()
	if !monitor.isClosed {
		monitor.isClosed = true
		close(monitor.stop)
	}
	cancels := make([]context.CancelCauseFunc, 0, len(monitor.watches))
	for watch := range monitor.watches {
		cancels = append(cancels, watch.cancel)
	}
	clear(monitor.watches)
	monitor.mu.Unlock()
	for _, cancel := range cancels {
		cancel(errHTTPServerShutdown)
	}
	monitor.workers.Wait()
}

type httpDisconnectTransport struct {
	network.Transporter
	monitor           *httpDisconnectMonitor
	mu                sync.Mutex
	isGracefulClosing bool
}

func (monitor *httpDisconnectMonitor) transport(options *hconfig.Options) network.Transporter {
	// Hertz applies this sentinel by the concrete transport's package name.
	// The wrapper must preserve standard's unlimited keep-alive behavior.
	if options.IdleTimeout == 0 {
		options.IdleTimeout = standardUnlimitedIdleTimeout
	}
	return &httpDisconnectTransport{Transporter: standard.NewTransporter(options), monitor: monitor}
}

func (transport *httpDisconnectTransport) ListenAndServe(onData network.OnData) error {
	defer func() {
		transport.mu.Lock()
		isGracefulClosing := transport.isGracefulClosing
		transport.mu.Unlock()
		if !isGracefulClosing && transport.monitor != nil {
			transport.monitor.close()
		}
	}()
	return transport.Transporter.ListenAndServe(func(ctx context.Context, conn interface{}) error {
		return onData(ctx, observeHTTPConnection(conn))
	})
}

func (transport *httpDisconnectTransport) Shutdown(ctx context.Context) error {
	transport.mu.Lock()
	transport.isGracefulClosing = true
	transport.mu.Unlock()
	// Closing the listener makes ListenAndServe return before active handlers
	// finish. Keep observing them until the graceful shutdown budget ends.
	if transport.monitor != nil {
		defer transport.monitor.close()
	}
	return transport.Transporter.Shutdown(ctx)
}

func (transport *httpDisconnectTransport) Close() error {
	// Hertz's standard Close closes its listener, not all accepted sockets.
	// Cancel handlers before delegating, including engines used without Server.
	if transport.monitor != nil {
		transport.monitor.close()
	}
	return transport.Transporter.Close()
}

// --- hertz_http.go ---

func newHTTPEngine(cfg *config.Config, extra ...hconfig.Option) *route.Engine {
	hertzLoggingOnce.Do(func() { hlog.SetLogger(&hertzLogger{}) })
	disconnect := newPlatformDisconnectMonitor()
	maxPreRead := 64 << 10
	if cfg != nil {
		if mb := cfg.GetMaxBodyBytes(); mb > 0 && mb < int64(maxPreRead) {
			maxPreRead = int(mb)
		}
	}
	options := []hconfig.Option{
		// Large multimodal bodies need bounded streaming reads. Windows supplies
		// its own socket observation because connstate does not support it.
		hserver.WithTransport(disconnect.transport),
		hserver.WithOnAccept(func(conn net.Conn) context.Context {
			info := httpSocketInfo{conn: conn}
			if socket, ok := conn.(syscall.Conn); ok {
				info.raw, info.rawErr = socket.SyscallConn()
			} else if conn != nil {
				info.rawErr = fmt.Errorf("accepted connection %T does not expose a native socket", conn)
			}
			return context.WithValue(context.Background(), httpSocketKey{}, info)
		}),
		hserver.WithTracer(httpCompletionTracer{}),
		hserver.WithTraceLevel(stats.LevelDisabled),
		hserver.WithStreamBody(true),
		// Enter the handler after a bounded prefix, before buffering large uploads.
		// Small JSON bodies (<= 64 KiB) avoid streaming-body pool overhead while
		// still enforcing per-protocol body budgets and preparation admission.
		hserver.WithMaxRequestBodySize(maxPreRead),
		hserver.WithMaxKeepBodySize(64 << 10),
		hserver.WithDisablePreParseMultipartForm(true),
		hserver.WithSenseClientDisconnection(disconnect == nil),
		hserver.WithDisablePrintRoute(true),
	}
	if cfg != nil {
		listen := cfg.GetServer()
		options = append(options, hserver.WithHostPorts(net.JoinHostPort(listen.Host, strconv.Itoa(listen.Port))))
	}
	engine := hserver.New(append(options, extra...)...).Engine
	if disconnect != nil {
		engine.Use(disconnect.middleware())
	}
	engine.Use(func(ctx context.Context, c *app.RequestContext) {
		trackHTTPDelivery(ctx, c)
		defer func() {
			if !c.Request.IsBodyStream() || c.Hijacked() {
				return
			}
			if value, ok := c.Get("requestBodyReader"); ok && value.(*requestBodyReader).done {
				return
			}
			// Rejected/unused uploads must not be drained after admission ends.
			// Closing the connection also prevents leftover bytes being parsed as
			// a subsequent keep-alive request.
			c.SetConnectionClose()
			// Release the native body-stream pool entry without waiting for the
			// rest of an abandoned upload. Only reads expire; the error response
			// can still be written. Detaching alone would bypass Hertz's recycler.
			_ = c.GetConn().SetReadDeadline(time.Now())
			_ = ext.ReleaseBodyStream(c.RequestBodyStream())
			_ = c.Request.CloseBodyStream()
		}()
		c.Next(ctx)
	})
	return engine
}

type requestBodyReader struct {
	reader    io.Reader
	remaining int64
	done      bool
}

func (r *requestBodyReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if r.remaining >= 0 {
		r.remaining -= int64(n)
		r.done = r.remaining == 0
	}
	if err == io.EOF {
		r.done = true
	}
	return n, err
}

func requestBody(c *app.RequestContext) io.Reader {
	if c.Request.IsBodyStream() {
		if value, ok := c.Get("requestBodyReader"); ok {
			return value.(*requestBodyReader)
		}
		reader := &requestBodyReader{reader: c.RequestBodyStream(), remaining: int64(c.Request.Header.ContentLength())}
		c.Set("requestBodyReader", reader)
		return reader
	}
	return bytes.NewReader(c.Request.Body())
}

func queryValues(c *app.RequestContext, key string) []string {
	values := c.QueryArgs().PeekAll(key)
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = string(value)
	}
	return result
}

func bindJSON(ctx context.Context, c *app.RequestContext, target any) error {
	body, err := protocol.ReadBoundedBody(requestBody(c), protocol.RequestBodyLimit(ctx))
	if err != nil {
		return err
	}
	return sonic.ConfigStd.Unmarshal(body, target)
}

// --- hertz_logging.go ---

var hertzLoggingOnce sync.Once

// Framework diagnostics follow the process logger configured by main. Resolve
// it at emission time so constructing test servers never replaces global output
// with a request-specific logger or a store that may already have been closed.
type requestIDContextKey struct{}

func requestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDContextKey{}).(string)
	return id
}

type hertzLogger struct{ level atomic.Int32 }

func (l *hertzLogger) SetLevel(level hlog.Level) { l.level.Store(int32(level)) }
func (l *hertzLogger) SetOutput(w io.Writer)     { logging.Default().SetOutput(w) }
func (l *hertzLogger) emit(ctx context.Context, level hlog.Level, format string, args ...any) {
	if int32(level) < l.level.Load() {
		return
	}
	severity := zerolog.InfoLevel
	switch level {
	case hlog.LevelTrace:
		severity = zerolog.TraceLevel
	case hlog.LevelDebug:
		severity = zerolog.DebugLevel
	case hlog.LevelWarn:
		severity = zerolog.WarnLevel
	case hlog.LevelError, hlog.LevelFatal:
		severity = zerolog.ErrorLevel
	}
	logger := logging.Default()
	if !logger.Enabled(severity) {
		return
	}
	message := fmt.Sprintf(format, args...)
	event := logger.Event(severity)
	if requestLogger := zerolog.Ctx(ctx); requestLogger.GetLevel() != zerolog.Disabled {
		event = requestLogger.WithLevel(severity)
	} else if reqID := requestIDFromContext(ctx); reqID != "" {
		event = event.Str("request_id", reqID)
	}
	event.Str("component", "hertz").Msg(message)
}

func (l *hertzLogger) Trace(v ...any) {
	l.emit(context.Background(), hlog.LevelTrace, "%s", fmt.Sprint(v...))
}
func (l *hertzLogger) Debug(v ...any) {
	l.emit(context.Background(), hlog.LevelDebug, "%s", fmt.Sprint(v...))
}
func (l *hertzLogger) Info(v ...any) {
	l.emit(context.Background(), hlog.LevelInfo, "%s", fmt.Sprint(v...))
}
func (l *hertzLogger) Notice(v ...any) {
	l.emit(context.Background(), hlog.LevelNotice, "%s", fmt.Sprint(v...))
}
func (l *hertzLogger) Warn(v ...any) {
	l.emit(context.Background(), hlog.LevelWarn, "%s", fmt.Sprint(v...))
}
func (l *hertzLogger) Error(v ...any) {
	l.emit(context.Background(), hlog.LevelError, "%s", fmt.Sprint(v...))
}
func (l *hertzLogger) Fatal(v ...any) {
	l.emit(context.Background(), hlog.LevelFatal, "%s", fmt.Sprint(v...))
}
func (l *hertzLogger) Tracef(f string, v ...any) {
	l.emit(context.Background(), hlog.LevelTrace, f, v...)
}
func (l *hertzLogger) Debugf(f string, v ...any) {
	l.emit(context.Background(), hlog.LevelDebug, f, v...)
}
func (l *hertzLogger) Infof(f string, v ...any) {
	l.emit(context.Background(), hlog.LevelInfo, f, v...)
}
func (l *hertzLogger) Noticef(f string, v ...any) {
	l.emit(context.Background(), hlog.LevelNotice, f, v...)
}
func (l *hertzLogger) Warnf(f string, v ...any) {
	l.emit(context.Background(), hlog.LevelWarn, f, v...)
}
func (l *hertzLogger) Errorf(f string, v ...any) {
	l.emit(context.Background(), hlog.LevelError, f, v...)
}
func (l *hertzLogger) Fatalf(f string, v ...any) {
	l.emit(context.Background(), hlog.LevelFatal, f, v...)
}
func (l *hertzLogger) CtxTracef(c context.Context, f string, v ...any) {
	l.emit(c, hlog.LevelTrace, f, v...)
}
func (l *hertzLogger) CtxDebugf(c context.Context, f string, v ...any) {
	l.emit(c, hlog.LevelDebug, f, v...)
}
func (l *hertzLogger) CtxInfof(c context.Context, f string, v ...any) {
	l.emit(c, hlog.LevelInfo, f, v...)
}
func (l *hertzLogger) CtxNoticef(c context.Context, f string, v ...any) {
	l.emit(c, hlog.LevelNotice, f, v...)
}
func (l *hertzLogger) CtxWarnf(c context.Context, f string, v ...any) {
	l.emit(c, hlog.LevelWarn, f, v...)
}
func (l *hertzLogger) CtxErrorf(c context.Context, f string, v ...any) {
	l.emit(c, hlog.LevelError, f, v...)
}
func (l *hertzLogger) CtxFatalf(c context.Context, f string, v ...any) {
	l.emit(c, hlog.LevelFatal, f, v...)
}

// --- http_assets.go ---

func serveEmbeddedUI(files fs.FS) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		name := strings.TrimPrefix(c.Param("filepath"), "/")
		if name == "" {
			name = "index.html"
		}
		if !fs.ValidPath(name) {
			c.Status(http.StatusNotFound)
			return
		}
		file, err := files.Open(name)
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		transferred := false
		defer func() {
			if !transferred {
				_ = file.Close()
			}
		}()
		stat, err := file.Stat()
		if err != nil || stat.IsDir() {
			c.Status(http.StatusNotFound)
			return
		}
		size := int(stat.Size())
		contentType := mime.TypeByExtension(path.Ext(name))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		c.Header("Accept-Ranges", "bytes")
		status := http.StatusOK
		start, length := 0, size
		// HEAD describes the full representation. Multiple ranges are ignored;
		// this endpoint supports a single byte range, not multipart assembly.
		if value := string(c.GetHeader("Range")); !c.IsHead() && strings.HasPrefix(value, "bytes=") && !strings.Contains(value, ",") {
			first, end, err := app.ParseByteRange([]byte(value), size)
			// Hertz v0.10.6 accepts a zero suffix (bytes=-0) and empty files.
			// Neither identifies a satisfiable byte range.
			if err != nil || first > end {
				c.Header("Content-Range", fmt.Sprintf("bytes */%d", size))
				c.Status(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			c.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, end, size))
			start, length, status = first, end-first+1, http.StatusPartialContent
		}
		c.Status(status)
		c.Header("Content-Type", contentType)
		if c.IsHead() {
			c.Response.Header.SetContentLength(size)
			c.Response.SkipBody = true
			return
		}
		if start > 0 {
			if seeker, ok := file.(io.Seeker); ok {
				_, err = seeker.Seek(int64(start), io.SeekStart)
			} else {
				_, err = io.CopyN(io.Discard, file, int64(start))
			}
			if err != nil {
				c.String(500, "could not read asset")
				return
			}
		}
		// Hertz streams and closes this reader after the handler returns. Assets
		// never need to be copied into a large pooled response buffer.
		c.SetBodyStream(&assetBody{Reader: io.LimitReader(file, int64(length)), Closer: file}, length)
		transferred = true
	}
}

type assetBody struct {
	io.Reader
	io.Closer
}

// --- http_auth.go ---

const (
	defaultQueryAuthParam     = "key"
	reservedJobsPathPrefix    = "/_jobs/"
	panelAccessTokenCookie    = "panel_access_token"
	ingressErrorEncodeTimeout = 2 * time.Second
)

var (
	authHeaderKeys        = [...]string{"x-api-key", "x-goog-api-key"}
	jobAuthOperationOrder = [...]string{"submit", "generate", "status", "result", "cancel"}
)

func canceledRequestStatus(ctx context.Context) (int, bool) {
	err := ctx.Err()
	if err == nil {
		return 0, false
	}
	status, _ := deliveryFailureStatus(deliveryFailureCause(context.Cause(ctx), err))
	return status, true
}

func (s *Server) abortCanceledIngressAuth(ctx context.Context, c *app.RequestContext) bool {
	status, isCanceled := canceledRequestStatus(ctx)
	if !isCanceled {
		return false
	}
	if status == statusClientClosedRequest {
		c.AbortWithStatus(status)
		return true
	}
	c.Abort()
	encodeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ingressErrorEncodeTimeout)
	defer cancel()
	s.writeIngressError(encodeCtx, c, &builtin.GatewayError{
		Class: builtin.ErrorClassServer, Status: status, Message: ctx.Err().Error(),
	})
	return true
}

func abortCanceledAgentAuth(ctx context.Context, c *app.RequestContext) bool {
	status, isCanceled := canceledRequestStatus(ctx)
	if !isCanceled {
		return false
	}
	if status == statusClientClosedRequest {
		c.AbortWithStatus(status)
		return true
	}
	c.AbortWithStatusJSON(status, utils.H{"error": ctx.Err().Error()})
	return true
}

func (s *Server) authMiddleware() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		selection := s.pinIngress(c)
		if s.abortCanceledIngressAuth(ctx, c) {
			return
		}
		token := extractGatewayAccessToken(c, selection)
		accessToken, ok := s.findAccessToken(ctx, token)
		if !ok && s.abortCanceledIngressAuth(ctx, c) {
			return
		}
		message := ""
		if !ok {
			message = "Incorrect API key provided"
		} else if accessTokenHasScope(accessToken, storage.TokenScopeAgent) {
			message = "This API key is reserved for AI assistant remote control"
		}
		if message != "" {
			c.Abort()
			// Inference authentication errors use the caller's wire protocol.
			s.writeIngressError(ctx, c, &builtin.GatewayError{
				Class: builtin.ErrorClassAuthentication, Message: message,
			})
			return
		}
		c.Set("elysiaKeyName", accessToken.Name)
		c.Set("elysiaKeyHash", shortTokenHash(token))
		c.Set("elysiaAllowedGroups", accessToken.AllowedGroups)
		c.Next(ctx)
	}
}

func (s *Server) dashboardAuthMiddleware() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if !s.config.IsValidPanelAccessToken(extractAccessToken(c)) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, utils.H{
				"error": "panel access token is not configured or invalid",
			})
			return
		}
		c.Next(ctx)
	}
}

// All remote Agent surfaces share scope checks and WWW-Authenticate responses.
func (s *Server) agentRemoteAuth() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if abortCanceledAgentAuth(ctx, c) {
			return
		}
		accessToken, ok := s.findAccessToken(ctx, extractHeaderAccessToken(c))
		if !ok && abortCanceledAgentAuth(ctx, c) {
			return
		}
		if !ok {
			c.Header("WWW-Authenticate", `Bearer realm="elysia-agent"`)
			c.AbortWithStatusJSON(http.StatusUnauthorized, utils.H{"error": "invalid or missing API key"})
			return
		}
		if !accessTokenHasScope(accessToken, storage.TokenScopeAgent) {
			c.Header("WWW-Authenticate", `Bearer realm="elysia-agent", scope="agent"`)
			c.AbortWithStatusJSON(http.StatusForbidden, utils.H{"error": "this API key does not carry the agent scope"})
			return
		}
		c.Set("elysiaKeyName", accessToken.Name)
		c.Next(ctx)
	}
}

func (s *Server) agentRemoteGate() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if !s.config.GetAgentRemote().AgentRemoteEnabled() {
			c.AbortWithStatusJSON(http.StatusNotFound, utils.H{"error": "agent remote surface is disabled"})
			return
		}
		c.Next(ctx)
	}
}

func accessTokenHasScope(token config.AccessToken, scope string) bool {
	return slices.Contains(token.Scopes, scope)
}

func extractHeaderAccessToken(c *app.RequestContext) string {
	r := &c.Request
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHeader), "bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	for _, header := range authHeaderKeys {
		if key := strings.TrimSpace(r.Header.Get(header)); key != "" {
			return key
		}
	}
	return ""
}

func extractPanelCookieToken(c *app.RequestContext) string {
	// The WebUI writes encodeURIComponent values.
	cookie := string(c.Request.Header.Cookie(panelAccessTokenCookie))
	if cookie == "" {
		return ""
	}
	if decoded, err := url.QueryUnescape(cookie); err == nil {
		return strings.TrimSpace(decoded)
	}
	return strings.TrimSpace(cookie)
}

func extractAccessToken(c *app.RequestContext) string {
	if token := extractHeaderAccessToken(c); token != "" {
		return token
	}
	return extractPanelCookieToken(c)
}

// extractGatewayAccessToken accepts header credentials everywhere, and permits
// query-string credentials only on Gemini-family routes (?key=), operations
// whose protocol spec explicitly declares auth.location == "query", or reserved
// /_jobs/ endpoints for query-auth protocols. Panel cookies are never accepted.
func extractGatewayAccessToken(c *app.RequestContext, selection *ingressSelection) string {
	if token := extractHeaderAccessToken(c); token != "" {
		return token
	}
	if param, ok := gatewayQueryAuthParam(c, selection); ok {
		return strings.TrimSpace(c.Query(param))
	}
	return ""
}

func operationQueryAuthParam(compiled *protocol.Compiled, opName string) (string, bool) {
	op, ok := compiled.OperationReadOnly(opName)
	if !ok || !strings.EqualFold(op.Auth.Location, "query") {
		return "", false
	}
	if param := strings.TrimSpace(op.Auth.Name); param != "" {
		return param, true
	}
	return defaultQueryAuthParam, true
}

func matchedOperationQueryAuthParam(compiled *protocol.Compiled, method, requestPath string) (string, bool) {
	for name, route := range compiled.OperationRoutes() {
		if route.Method != method {
			continue
		}
		if _, matches := protocol.MatchOperationPath(route.Path, requestPath); !matches {
			continue
		}
		if param, ok := operationQueryAuthParam(compiled, name); ok {
			return param, true
		}
	}
	return "", false
}

func declaredQueryAuthParam(compiled *protocol.Compiled) (string, bool) {
	for _, name := range jobAuthOperationOrder {
		if param, ok := operationQueryAuthParam(compiled, name); ok {
			return param, true
		}
	}
	var names []string
	for name := range compiled.OperationRoutes() {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if param, ok := operationQueryAuthParam(compiled, name); ok {
			return param, true
		}
	}
	return "", false
}

func gatewayQueryAuthParam(c *app.RequestContext, selection *ingressSelection) (string, bool) {
	if selection != nil && selection.compiled != nil {
		if param, ok := matchedOperationQueryAuthParam(selection.compiled, string(c.Method()), selection.path); ok {
			return param, true
		}
		if strings.HasPrefix(selection.path, reservedJobsPathPrefix) {
			if param, ok := declaredQueryAuthParam(selection.compiled); ok {
				return param, true
			}
		}
		if selection.compiled.Identity().Family == string(builtin.FormatGemini) {
			return defaultQueryAuthParam, true
		}
		return "", false
	}
	requestPath := string(c.Path())
	if requestPath == "/v1beta/models" || strings.HasPrefix(requestPath, "/v1beta/models/") {
		return defaultQueryAuthParam, true
	}
	return "", false
}

func (s *Server) loopbackOnly() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if !isLoopbackRequest(c) {
			c.AbortWithStatusJSON(http.StatusForbidden, utils.H{
				"error": "endpoint is only available from loopback",
			})
			return
		}
		c.Next(ctx)
	}
}

func isLoopbackRequest(c *app.RequestContext) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(c.RemoteAddr().String()))
	if err != nil {
		host = strings.TrimSpace(c.RemoteAddr().String())
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) tokenAllowsGroup(ctx context.Context, c *app.RequestContext, groupName string) bool {
	allowed := c.GetStringSlice("elysiaAllowedGroups")
	return len(allowed) == 0 || slices.Contains(allowed, groupName)
}

// --- http_delivery.go ---

const (
	httpDeliveryKey      = "elysia.httpDelivery"
	deliveryCompleted    = "completed"
	deliveryFailed       = "failed"
	deliveryWrite        = "response_write"
	deliveryFlush        = "response_flush"
	deliveryFinalize     = "response_finalize"
	deliveryAbort        = "response_abort"
	deliveryDisconnected = "downstream_disconnected"
	deliveryShutdown     = "server_shutdown"
	deliveryDeadline     = "deadline"
	deliveryCanceled     = "request_canceled"
	deliveryTransport    = "downstream_transport"
)

var (
	errDownstreamDisconnected = errors.New("downstream connection disconnected")
	errHTTPServerShutdown     = errors.New("HTTP server is shutting down")
)

// httpDelivery describes the server's observed delivery, not an acknowledgement
// that a remote application consumed the response. HTTPStatus is the selected
// wire status; usageRecord.StatusCode remains the logical call result.
type httpDelivery struct {
	HTTPStatus int    `json:"httpStatus,omitempty"`
	Outcome    string `json:"outcome"`
	Phase      string `json:"phase,omitempty"`
	Cause      string `json:"cause,omitempty"`
	Error      string `json:"error,omitempty"`
}

// The completion owner freezes evidence before any cleanup cancels contexts.
// This state never holds a request body, route plan or a pooled context.
type httpDeliveryState struct {
	ctx               context.Context
	result            *httpDelivery
	err               error
	applicationError  error
	bufferedErrorBody string
}

func ensureHTTPDeliveryState(c *app.RequestContext) *httpDeliveryState {
	if value, ok := c.Get(httpDeliveryKey); ok {
		return value.(*httpDeliveryState)
	}
	state := &httpDeliveryState{}
	c.Set(httpDeliveryKey, state)
	return state
}

func trackHTTPDelivery(ctx context.Context, c *app.RequestContext) *httpDeliveryState {
	state := ensureHTTPDeliveryState(c)
	if state.result == nil {
		state.ctx = ctx
	}
	return state
}

func freezeHTTPDelivery(c *app.RequestContext) *httpDeliveryState {
	state := ensureHTTPDeliveryState(c)
	if state.result != nil {
		return state
	}
	result := &httpDelivery{HTTPStatus: c.Response.StatusCode(), Outcome: deliveryCompleted}
	var cause error
	if state.ctx != nil {
		cause = context.Cause(state.ctx)
	}
	state.ctx = nil
	if trace := c.GetTraceInfo(); trace != nil {
		state.err = trace.Stats().Error()
	}
	if state.err == nil {
		if stream := currentResponseStream(c); stream != nil {
			state.err = stream.err
		}
	}
	if cause != nil {
		result.Cause = deliveryFailureCause(cause, nil)
	}
	if state.applicationError != nil {
		result.Cause = "server_panic"
	}
	if state.err != nil {
		result.Outcome = deliveryFailed
		result.Cause = deliveryFailureCause(cause, state.err)
		result.Phase = "response"
		var failure *downstreamWriteError
		if errors.As(state.err, &failure) {
			result.Phase = failure.phase
		}
		result.Error = truncateForDisplay(state.err.Error(), errorDetailTruncateBytes)
	}
	state.result = result
	return state
}

// reported is only accessed by Hertz's connection owner: Finish emits the
// request log before Engine.Serve asks HandleSpecificError about the same error.
type downstreamWriteError struct {
	cause      error
	phase      string
	isReported bool
}

// Socket unavailability stops outstanding work but does not establish who
// closed the connection. Preserve this distinction across the polling race.
type downstreamObservationError struct{ cause error }

func (failure *downstreamObservationError) Error() string { return failure.cause.Error() }
func (failure *downstreamObservationError) Unwrap() error { return failure.cause }

func (failure *downstreamWriteError) Error() string { return failure.cause.Error() }
func (failure *downstreamWriteError) Unwrap() error { return failure.cause }

func wrapDownstreamError(err error, phase string) error {
	if err == nil {
		return nil
	}
	var failure *downstreamWriteError
	if errors.As(err, &failure) {
		if phase == deliveryFinalize {
			failure.phase = phase
		}
		return err
	}
	return &downstreamWriteError{cause: err, phase: phase}
}

func deliveryFailureCause(cause, err error) string {
	switch {
	case errors.Is(err, errResponseAborted):
		return "server_panic"
	case errors.Is(cause, errHTTPServerShutdown):
		return deliveryShutdown
	case errors.Is(cause, context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return deliveryDeadline
	case errors.Is(cause, errDownstreamDisconnected):
		return deliveryDisconnected
	case isDownstreamReset(err):
		return deliveryDisconnected
	case errors.Is(cause, context.Canceled):
		return deliveryCanceled
	}
	var observation *downstreamObservationError
	if errors.As(cause, &observation) {
		return deliveryTransport
	}
	if cause != nil || errors.Is(err, context.Canceled) {
		return deliveryCanceled
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return deliveryDeadline
	}
	return deliveryTransport
}

// Only the delivery owner may tag a write as downstream. The same socket
// error on an upstream reader must not become evidence about our client.
func isDownstreamReset(err error) bool {
	var failure *downstreamWriteError
	return errors.As(err, &failure) && isPeerReset(failure.cause)
}

func deliveryFailureStatus(cause string) (int, string) {
	switch cause {
	case deliveryDisconnected:
		return statusClientClosedRequest, ErrorKindClientCanceled
	case deliveryCanceled:
		return http.StatusServiceUnavailable, deliveryCanceled
	case deliveryShutdown:
		return http.StatusServiceUnavailable, deliveryShutdown
	case deliveryDeadline:
		return http.StatusGatewayTimeout, "request_timeout"
	case "server_panic":
		return http.StatusInternalServerError, "server_error"
	default:
		return http.StatusBadGateway, deliveryTransport
	}
}

func hasObservedPrimaryFailure(record *usageRecord, err error) bool {
	var httpFailure *upstreamHTTPFailure
	var generation *protocol.GenerationFailure
	var resource *protocol.ResourceLimitError
	var idle *relay.StreamIdleError
	return record.UpstreamHTTPStatus >= http.StatusBadRequest || record.TransportFailure != nil || errors.As(err, &idle) ||
		errors.As(err, &httpFailure) || errors.As(err, &generation) ||
		independentConversionIssue(err) != nil || errors.As(err, &resource)
}

func independentConversionIssue(err error) *protocol.ConversionIssue {
	if failure, ok := err.(*protocol.ConversionError); ok {
		for index := range failure.Issues {
			issue := &failure.Issues[index]
			if issue.Severity == protocol.SeverityError && issue.Code != protocol.ExecutionCancelled && issue.Code != protocol.ExecutionTimeout {
				return issue
			}
		}
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, child := range wrapped.Unwrap() {
			if issue := independentConversionIssue(child); issue != nil {
				return issue
			}
		}
	case interface{ Unwrap() error }:
		return independentConversionIssue(wrapped.Unwrap())
	}
	return nil
}

// Request cancellation and downstream delivery must not replace an already
// observed provider, HTTP or protocol failure.
func classifyRequestInterruption(record *usageRecord, ctx context.Context, err error) {
	if hasObservedPrimaryFailure(record, err) {
		return
	}
	var downstream *downstreamWriteError
	if ctx.Err() == nil && !errors.As(err, &downstream) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return
	}
	record.StatusCode, record.ErrorKind = deliveryFailureStatus(deliveryFailureCause(context.Cause(ctx), err))
}

// --- http_delivery_transport.go ---

type deliveryConn struct{ *standard.Conn }
type deliveryTLSConn struct{ *standard.TLSConn }

func observeHTTPConnection(conn interface{}) interface{} {
	switch conn := conn.(type) {
	case *standard.Conn:
		return &deliveryConn{conn}
	case *standard.TLSConn:
		return &deliveryTLSConn{conn}
	default:
		return conn
	}
}

func (conn *deliveryConn) Flush() error {
	return wrapDownstreamError(conn.Conn.Flush(), deliveryFlush)
}

func (conn *deliveryTLSConn) Flush() error {
	return wrapDownstreamError(conn.TLSConn.Flush(), deliveryFlush)
}

func (conn *deliveryConn) HandleSpecificError(err error, remote string) bool {
	return isReportedDeliveryError(err) || conn.Conn.HandleSpecificError(err, remote)
}

func (conn *deliveryTLSConn) HandleSpecificError(err error, remote string) bool {
	return isReportedDeliveryError(err) || conn.TLSConn.HandleSpecificError(err, remote)
}

func isReportedDeliveryError(err error) bool {
	var failure *downstreamWriteError
	return errors.As(err, &failure) && failure.isReported
}

var (
	_ network.Conn               = (*deliveryConn)(nil)
	_ network.ConnTLSer          = (*deliveryTLSConn)(nil)
	_ network.ErrorNormalization = (*deliveryConn)(nil)
	_ network.ErrorNormalization = (*deliveryTLSConn)(nil)
)

// --- http_lifecycle.go ---

type httpRequests struct {
	mu         sync.Mutex
	workers    sync.WaitGroup
	active     map[*app.RequestContext]net.Conn
	stopped    bool
	epoch      uint64 // Admissions, sampled by the idle scavenger under mu.
	background int
}

func (r *httpRequests) enter(c *app.RequestContext, conn net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return false
	}
	if r.active == nil {
		r.active = make(map[*app.RequestContext]net.Conn)
	}
	r.active[c] = conn
	r.epoch++
	r.workers.Add(1)
	return true
}

func (r *httpRequests) leave(c *app.RequestContext) {
	r.mu.Lock()
	delete(r.active, c)
	r.mu.Unlock()
	r.workers.Done()
}

func (r *httpRequests) stop() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
}

func (r *httpRequests) interrupt() {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Close the raw net.Conn supplied by OnAccept, not Hertz's buffered Conn.
	// net.Conn supports concurrent methods; Hertz alone releases its I/O buffers
	// and disconnect monitor after the response/hijack has finished.
	for _, conn := range r.active {
		if conn != nil {
			_ = conn.Close()
		}
	}
}

func (r *httpRequests) wait() { r.workers.Wait() }

func (s *Server) requestLifecycle() app.HandlerFunc {
	s.initLifecycle()
	return func(ctx context.Context, c *app.RequestContext) {
		var conn net.Conn
		if info, ok := ctx.Value(httpSocketKey{}).(httpSocketInfo); ok {
			conn = info.conn
		} else {
			conn, _ = ctx.Value(httpSocketKey{}).(net.Conn)
		}
		if !s.httpRequests.enter(c, conn) {
			c.AbortWithMsg("server is shutting down", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithCancelCause(ctx)
		stop := context.AfterFunc(s.lifecycleCtx, func() { cancel(errHTTPServerShutdown) })
		trackHTTPDelivery(ctx, c)
		onHTTPComplete(c, func() { stop(); cancel(nil); s.httpRequests.leave(c) })
		if s.lifecycleCtx.Err() != nil {
			cancel(errHTTPServerShutdown)
		}
		c.Next(ctx)
	}
}

type httpSocketKey struct{}

const httpCompletionKey = "elysia.httpCompletion"

// Hertz invokes Finish after response serialization (including SetBodyStream
// and hijacked handlers), before returning RequestContext to its pool. Do not
// model this lifetime with middleware defers or a goroutine per request.
type httpCompletionTracer struct{}

func (httpCompletionTracer) Start(ctx context.Context, _ *app.RequestContext) context.Context {
	return ctx
}
func (httpCompletionTracer) Finish(_ context.Context, c *app.RequestContext) { finishHTTPRequest(c) }

func onHTTPComplete(c *app.RequestContext, done func()) {
	callbacks, _ := c.Get(httpCompletionKey)
	if callbacks == nil {
		c.Set(httpCompletionKey, []func(){done})
		return
	}
	c.Set(httpCompletionKey, append(callbacks.([]func()), done))
}

func finishHTTPRequest(c *app.RequestContext) {
	freezeHTTPDelivery(c)
	value, ok := c.Get(httpCompletionKey)
	if !ok || value == nil {
		return
	}
	c.Set(httpCompletionKey, nil)
	// Defer preserves reverse registration order and unwinds every release even
	// if another callback panics. Hertz's tracer controller reports the panic
	// after our lifecycle lease and other request resources have been released.
	for _, callback := range value.([]func()) {
		defer callback()
	}
}

// --- http_profile.go ---

func serveProfileIndex(ctx context.Context, c *app.RequestContext) {
	var body strings.Builder
	body.WriteString("<html><body><h1>Profiles</h1>")
	for _, p := range pprof.Profiles() {
		fmt.Fprintf(&body, "<a href=\"%s?debug=1\">%s</a> %d<br>\n", p.Name(), p.Name(), p.Count())
	}
	body.WriteString("</body></html>")
	c.Data(200, "text/html; charset=utf-8", []byte(body.String()))
}

func serveProfile(ctx context.Context, c *app.RequestContext) {
	name := c.Param("profile")
	if name == "cmdline" {
		c.Data(200, "text/plain", []byte(strings.Join(os.Args, "\x00")))
		return
	}
	if name == "symbol" {
		var body strings.Builder
		body.WriteString("num_symbols: 1\n")
		for _, pc := range strings.Split(string(c.URI().QueryString()), "+") {
			address, err := strconv.ParseUint(pc, 0, 64)
			if err == nil {
				if fn := runtime.FuncForPC(uintptr(address)); fn != nil {
					fmt.Fprintf(&body, "%s %s\n", pc, fn.Name())
				}
			}
		}
		c.Data(200, "text/plain", []byte(body.String()))
		return
	}
	var output bytes.Buffer
	if name == "profile" || name == "trace" {
		seconds, _ := strconv.ParseFloat(c.Query("seconds"), 64)
		if seconds <= 0 {
			if name == "trace" {
				seconds = 1
			} else {
				seconds = 30
			}
		}
		var err error
		if name == "trace" {
			err = trace.Start(&output)
		} else {
			err = pprof.StartCPUProfile(&output)
		}
		if err != nil {
			c.String(500, "%s", err)
			return
		}
		timer := time.NewTimer(time.Duration(seconds * float64(time.Second)))
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		if name == "trace" {
			trace.Stop()
		} else {
			pprof.StopCPUProfile()
		}
	} else {
		p := pprof.Lookup(name)
		if p == nil {
			c.Status(404)
			return
		}
		if name == "heap" && c.Query("gc") == "1" {
			runtime.GC()
		}
		debug, _ := strconv.Atoi(c.Query("debug"))
		if err := p.WriteTo(&output, debug); err != nil {
			c.String(500, "%s", err)
			return
		}
		if debug > 0 {
			c.Data(200, "text/plain; charset=utf-8", output.Bytes())
			return
		}
	}
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	c.Data(200, "application/octet-stream", output.Bytes())
}

// --- http_response.go ---

const responseStreamKey = "elysia.responseStream"

const httpPanicResponse = "internal server error"

var errResponseAborted = errors.New("response aborted by request panic")

// responseStream owns the native chunk writer and its commit boundary. All
// methods run on the handler goroutine; Hertz finalizes it after the handler.
type responseStream struct {
	network.ExtWriter
	capture   *downstreamCapture
	committed bool
	err       error
}

func (w *responseStream) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	// Hertz writes the headers even for an empty Write. Conservatively prevent
	// retries as soon as a write is attempted, including a partial socket error.
	w.committed = true
	n, err := w.ExtWriter.Write(p)
	if w.capture != nil {
		w.capture.capture(p[:n])
	}
	w.err = wrapDownstreamError(err, deliveryWrite)
	return n, w.err
}

func (w *responseStream) Flush() error {
	if w.err != nil {
		return w.err
	}
	// Native chunkWriter.Flush only flushes the socket; write the headers first
	// so an explicit Flush has a well-defined commitment boundary.
	if !w.committed {
		if _, err := w.Write(nil); err != nil {
			return err
		}
	}
	w.err = wrapDownstreamError(w.ExtWriter.Flush(), deliveryFlush)
	return w.err
}

func (w *responseStream) Finalize() error {
	if w.err != nil {
		return w.err
	}
	w.err = wrapDownstreamError(w.ExtWriter.Finalize(), deliveryFinalize)
	return w.err
}

func currentResponseStream(c *app.RequestContext) *responseStream {
	if value, ok := c.Get(responseStreamKey); ok {
		return value.(*responseStream)
	}
	return nil
}

func responseCommitted(c *app.RequestContext) bool {
	w := currentResponseStream(c)
	return w != nil && w.committed
}

func startStream(c *app.RequestContext) network.ExtWriter {
	if writer := c.Response.GetHijackWriter(); writer != nil {
		return writer
	}
	w := &responseStream{ExtWriter: resp.NewChunkedBodyWriter(&c.Response, c.GetWriter())}
	if capture, ok := c.Get("downstreamCapture"); ok {
		w.capture = capture.(*downstreamCapture)
		w.capture.streaming = true
	}
	c.Set(responseStreamKey, w)
	c.Response.HijackWriter(w)
	return w
}

// The native SSE writer reuses our installed ExtWriter, so event formatting and
// flushing belong to Hertz while capture, panic and retry boundaries stay shared
// with other streams. Hertz finalizes the writer when the handler returns.
func startSSE(c *app.RequestContext) *sse.Writer {
	startStream(c)
	c.Header("X-Accel-Buffering", "no")
	return sse.NewWriter(c)
}

// An unused stream can still become a buffered HTTP error. Detach both the
// writer and its bookkeeping so a later stream cannot inherit stale state.
func discardUncommittedStream(c *app.RequestContext) {
	if responseCommitted(c) {
		return
	}
	c.Response.HijackWriter(nil)
	c.Set(responseStreamKey, (*responseStream)(nil))
	c.Response.Header.Del("Trailer")
	c.Response.Header.Trailer().Reset()
	if value, ok := c.Get("downstreamCapture"); ok {
		value.(*downstreamCapture).streaming = false
	}
}

func recoverHTTPResponse(c *app.RequestContext) {
	c.Abort()
	state := ensureHTTPDeliveryState(c)
	state.applicationError = errResponseAborted
	if w := currentResponseStream(c); w != nil && w.committed {
		// Do not append a successful zero chunk after a panic or rewrite headers
		// that are already on the wire. Returning an error closes the connection.
		w.err = wrapDownstreamError(errResponseAborted, deliveryAbort)
		c.SetConnectionClose()
		return
	}
	discardUncommittedStream(c)
	c.Response.ResetBody()
	c.Response.Header.Del("Content-Type")
	c.String(500, httpPanicResponse)
	state.bufferedErrorBody = httpPanicResponse
}

// --- http_usage.go ---

func (s *Server) recordHTTPUsage(c *app.RequestContext, record *usageRecord) {
	shouldPersist := s.prepareUsageWriteMetadata(record)
	if shouldPersist {
		record.captureDownstreamSnapshot()
	}
	releaseHTTPUsageCapture(c, record)
	if !shouldPersist {
		return
	}
	state := ensureHTTPDeliveryState(c)
	onHTTPComplete(c, func() {
		applyHTTPDelivery(record, state)
		s.finalizeUsageWrite(record)
		s.writePreparedUsage(record)
	})
}

func releaseHTTPUsageCapture(c *app.RequestContext, record *usageRecord) {
	if record == nil {
		return
	}
	if capture := record.downstream; capture != nil {
		capture.buf, capture.response = nil, nil
		if stream := currentResponseStream(c); stream != nil && stream.capture == capture {
			stream.capture = nil
		}
		record.downstream = nil
	}
}

func applyHTTPDelivery(record *usageRecord, state *httpDeliveryState) {
	record.Delivery = state.result
	if record.Error != "" || record.StatusCode >= 400 {
		return
	}
	if state.applicationError != nil {
		record.StatusCode, record.ErrorKind = deliveryFailureStatus("server_panic")
		record.Error = state.applicationError.Error()
		if state.bufferedErrorBody != "" && record.bodyOpts.maxBytes > 0 {
			record.DownstreamResponse = truncateUsageBody(state.bufferedErrorBody, record.bodyOpts.maxBytes)
		}
		return
	}
	if state.result.Outcome != deliveryFailed {
		return
	}
	record.StatusCode, record.ErrorKind = deliveryFailureStatus(state.result.Cause)
	record.Error = state.result.Error
}

// --- ingress.go ---

type ingressHandler uint8

const (
	ingressGeneration ingressHandler = iota
	ingressTokenCount
	ingressModelList
	ingressGeminiModelList
)

var publicIngressEndpoints = []struct {
	method, path, protocolID string
	handler                  ingressHandler
}{
	{http.MethodPost, "/v1/chat/completions", protocol.PresetChatCompletionsID, ingressGeneration},
	{http.MethodPost, "/v1/responses", protocol.PresetResponsesID, ingressGeneration},
	{http.MethodPost, "/v1/messages", protocol.PresetAnthropicID, ingressGeneration},
	{http.MethodPost, "/v1/messages/count_tokens", protocol.PresetAnthropicID, ingressTokenCount},
	{http.MethodGet, "/v1/models", protocol.PresetChatCompletionsID, ingressModelList},
	{http.MethodGet, "/v1beta/models", protocol.PresetGeminiID, ingressGeminiModelList},
	{http.MethodPost, "/v1beta/models/*action", protocol.PresetGeminiID, ingressGeneration},
}

const ingressSelectionKey = "elysiaProtocolIngress"

type ingressSelection struct {
	service  *protocol.Service
	view     protocol.RegistryView
	compiled *protocol.Compiled
	path     string
	err      error
}

// pinIngress reads only registered endpoint metadata and the active registry.
// It runs before authentication or body access. Every later entry reuses the
// same snapshot, including a failed selection, across concurrent activation.
func (s *Server) pinIngress(c *app.RequestContext) *ingressSelection {
	if value, exists := c.Get(ingressSelectionKey); exists {
		return value.(*ingressSelection)
	}
	selection := &ingressSelection{path: string(c.Path())}
	c.Set(ingressSelectionKey, selection)
	var id string
	if suffix, found := strings.CutPrefix(selection.path, "/gateway/"); found {
		var path string
		id, path, _ = strings.Cut(suffix, "/")
		selection.path = "/" + path
	} else {
		for _, endpoint := range publicIngressEndpoints {
			prefix, _, wildcard := strings.Cut(endpoint.path, "*")
			if endpoint.method == string(c.Method()) && (endpoint.path == selection.path || wildcard && strings.HasPrefix(selection.path, prefix) && len(selection.path) > len(prefix)) {
				id = endpoint.protocolID
				break
			}
		}
	}
	if id == "" {
		selection.err = &gatewayFailure{http.StatusNotFound, fmt.Errorf("endpoint has no registered ingress protocol")}
		return selection
	}
	if err := s.protocolRuntimeError(); err != nil {
		selection.err = &gatewayFailure{http.StatusServiceUnavailable, err}
		return selection
	}
	service, err := s.protocolService()
	if err != nil {
		selection.err = &gatewayFailure{http.StatusServiceUnavailable, err}
		return selection
	}
	selection.service, selection.view = service, service.View()
	compiled, exists := selection.view.Pin(id)
	if !exists {
		selection.err = &gatewayFailure{http.StatusServiceUnavailable, fmt.Errorf("endpoint requires a verified active protocol revision")}
		return selection
	}
	selection.compiled = compiled
	return selection
}

func (s *Server) requireIngress(c *app.RequestContext) (*ingressSelection, bool) {
	selection := s.pinIngress(c)
	if selection.err == nil {
		return selection, true
	}
	failure := selection.err.(*gatewayFailure)
	writeGatewayError(c, failure.status, failure.cause.Error())
	return selection, false
}

// --- ingress_error.go ---

func (s *Server) writeIngressError(ctx context.Context, c *app.RequestContext, failure *builtin.GatewayError) error {
	selection := s.pinIngress(c)
	status := failure.EffectiveStatus()
	err := selection.err
	if err == nil {
		payload, encodeErr := protocol.EncodeValue(struct {
			Category string `json:"category"`
			Message  string `json:"message"`
			Code     string `json:"code,omitempty"`
			Param    string `json:"param,omitempty"`
		}{string(failure.Class.OrDefault()), failure.Message, failure.Code, failure.Param})
		if encodeErr != nil {
			panic(encodeErr) // This fixed string-only object is always encodable.
		}
		statusValue, encodeErr := protocol.EncodeValue(status)
		if encodeErr != nil {
			panic(encodeErr)
		}
		options := protocol.EvaluationContext{Values: protocol.Object{"httpStatus": statusValue}}
		var wire protocol.Value
		if err = selection.view.CheckDocumentRevision(ctx, selection.compiled, protocol.EncodeResponse); err == nil {
			wire, err = selection.compiled.EncodeResponseValue(ctx, &protocol.Response{SchemaVersion: protocol.ProtocolCoreVersion, Error: payload}, options)
		}
		if err == nil {
			c.Data(status, contentTypeJSON, wire.Bytes())
			return nil
		}
	}
	s.logEvent("warn").Err(err).Int("status", status).Msg("ingress error mapping unavailable")
	writeGatewayError(c, status, failure.Message)
	return err
}

func writeGatewayError(c *app.RequestContext, status int, message string) {
	c.JSON(status, struct {
		Error adminError `json:"error"`
	}{Error: adminError{Code: "protocol_gateway_error", Message: message}})
}

// --- request_helpers.go ---

const errorDetailTruncateBytes = 2048

// setUsageError 区分调用方取消与上游失败。已成功结束的调用不经过此入口。
func setUsageError(record *usageRecord, ctx context.Context, err error) {
	record.Error = truncateForDisplay(err.Error(), errorDetailTruncateBytes)
	record.ErrorKind = ErrorKindUpstream
	recordFailureEvidence(record, err)
	if record.StatusCode > 0 && record.StatusCode < 400 {
		record.StatusCode = http.StatusBadGateway
	}
	if localStatus := localResourceStatus(record, err); localStatus != 0 {
		record.StatusCode = localStatus
	}
	if failure := (*upstreamHTTPFailure)(nil); errors.As(err, &failure) {
		// A timeout while decoding an already rejected HTTP response is
		// secondary evidence; retain the observed upstream status.
		record.StatusCode = failure.status
	}
	classifyRequestInterruption(record, ctx, err)
}

// waitForRetryOrCancel 等待重试间隔；客户端在等待期断开时返回 false
// （调用方负责落库并终止，见 abortRetryOnClientCancel）。
func waitForRetryOrCancel(ctx context.Context, retryIntervalMs int) bool {
	timer := time.NewTimer(time.Duration(retryIntervalMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// usageDayKey 把时刻归一为日配额的日期键(acquire/adjust 的跨日守卫共用)。
func usageDayKey(t time.Time) string {
	return t.Format("2006-01-02")
}
