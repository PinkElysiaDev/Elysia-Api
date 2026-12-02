package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/elysia-api/backend/protocol"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- mcp_cli_tool.go ---

func mcpCLITool() *mcp.Tool {
	return &mcp.Tool{
		Name:        agentToolCLI,
		Title:       "执行 Elysia API 网关运维命令",
		Description: cliToolDescription + "每次调用无状态，草稿和测试目标仅在同一次批处理中复用。",
		InputSchema: objectSchema(map[string]any{
			"command": map[string]any{"type": "string", "description": "要执行的 elysia 命令（可多行批处理）"},
		}, "command"),
		Annotations: &mcp.ToolAnnotations{Title: "执行 Elysia API 网关运维命令"},
	}
}

func (s *Server) callMCPCLI(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	token := req.Params.GetProgressToken()
	step := 0
	progress := func(message string) {
		if token == nil || message == "" {
			return
		}
		step++
		if err := req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
			ProgressToken: token, Progress: float64(step), Message: message,
		}); err != nil {
			cancel()
		}
	}
	result, err := s.runMCPCLI(ctx, req.Params.Arguments, progress)
	// A business failure must retain completed commands and diagnostics. Returning
	// an SDK handler error would instead turn it into a protocol-level error.
	return mcpToolCallResult(result, err), nil
}

func mcpToolCallResult(result any, err error) *mcp.CallToolResult {
	payload := &mcp.CallToolResult{}
	if result != nil {
		encoded, encodeErr := sonic.ConfigStd.Marshal(result)
		if encodeErr != nil {
			err = fmt.Errorf("encode tool result: %w", encodeErr)
		} else {
			payload.StructuredContent = result
			payload.Content = append(payload.Content, &mcp.TextContent{Text: string(encoded)})
		}
	}
	if err != nil {
		payload.IsError = true
		payload.Content = append(payload.Content, &mcp.TextContent{Text: err.Error()})
	}
	if len(payload.Content) == 0 {
		payload.Content = []mcp.Content{&mcp.TextContent{Text: "done"}}
	}
	return payload
}

func (s *Server) runMCPCLI(ctx context.Context, args json.RawMessage, progress func(string)) (any, error) {
	var raw map[string]json.RawMessage
	if err := sonic.ConfigStd.Unmarshal(args, &raw); err != nil {
		return nil, fmt.Errorf("参数解析失败: %w", err)
	}
	if _, exists := raw["sessionId"]; exists {
		return nil, fmt.Errorf("MCP elysia_cli 是无状态工具，不支持 sessionId；请把需要复用草稿或测试目标的命令放在同一次 command 批处理中")
	}
	var params struct {
		Command string `json:"command"`
	}
	if err := sonic.ConfigStd.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("参数解析失败: %w", err)
	}
	if strings.TrimSpace(params.Command) == "" {
		return nil, fmt.Errorf("command 不能为空（运行 elysia help 查看可用命令）")
	}

	execCtx, cancel := context.WithTimeout(ctx, cliBatchTimeout)
	defer cancel()
	result := s.runCLI(execCtx, &mcpCLIContext{progress: progress}, params.Command)
	executionErr := execCtx.Err()
	view := map[string]any{}
	encoded, err := result.MarshalData()
	if err != nil {
		return nil, fmt.Errorf("invalid CLI result: %w", err)
	}
	decoder := sonic.ConfigStd.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&view); err != nil {
		return nil, fmt.Errorf("invalid CLI result object: %w", err)
	}
	view["ok"], view["summary"] = result.OK, result.Summary
	if executionErr != nil {
		view["ok"], view["exitCode"] = false, 1
		return view, fmt.Errorf("执行已取消或超时；部分命令可能已经完成，请按返回结果核对：%w", executionErr)
	}
	if !result.OK {
		return view, fmt.Errorf("%s", result.Summary)
	}
	return view, nil
}

// mcpCLIContext holds state only for one tools/call invocation. It deliberately
// has no storage or Agent session identity.
type mcpCLIContext struct {
	draft    json.RawMessage
	baseURL  string
	apiKey   string
	progress func(string)
}

func (c *mcpCLIContext) Draft() json.RawMessage {
	return append(json.RawMessage(nil), c.draft...)
}
func (c *mcpCLIContext) SetDraft(draft json.RawMessage) error {
	c.draft = append(json.RawMessage(nil), draft...)
	return nil
}
func (c *mcpCLIContext) TestTarget() (string, string) { return c.baseURL, c.apiKey }
func (c *mcpCLIContext) SetTestTarget(baseURL, apiKey string) error {
	if strings.TrimSpace(baseURL) != "" {
		c.baseURL = strings.TrimSpace(baseURL)
	}
	if strings.TrimSpace(apiKey) != "" {
		c.apiKey = apiKey
	}
	return nil
}
func (*mcpCLIContext) EditProtocolID() string { return "" }
func (c *mcpCLIContext) ReportProgress(message string) {
	if c.progress != nil {
		c.progress(message)
	}
}

// --- mcp_server.go ---

const (
	mcpServerName            = "elysia-api-agent"
	mcpServerVersion         = "1.0.0"
	mcpModernProtocolVersion = "2026-07-28"
	mcpInstructions          = "MCP 只提供 elysia_cli，用于执行 Elysia API 网关运维命令。首次使用先查 elysia help。每次调用无状态；需要复用协议草稿或测试目标时，请把相关命令放在同一次 command 批处理中。"
)

// Hertz owns HTTP validation and SSE delivery; the SDK owns message dispatch,
// discovery and tools. Authentication is applied by the native router.
func (s *Server) handleMCP(ctx context.Context, c *app.RequestContext) {
	if origin := strings.TrimSpace(c.Request.Header.Get("Origin")); origin != "" && !s.mcpOriginAllowed(ctx, c, origin) {
		c.AbortWithStatusJSON(http.StatusForbidden, utils.H{"error": "origin not allowed"})
		return
	}
	// The SDK also supports legacy handshakes with an absent version header.
	// This endpoint deliberately exposes only the explicit 2026-07-28 contract.
	if string(c.Method()) == http.MethodPost && string(c.GetHeader("MCP-Protocol-Version")) == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, utils.H{"error": "MCP-Protocol-Version header is required"})
		return
	}
	s.mcpOnce.Do(func() { s.mcpHandler = s.newMCPHandler() })
	c.Header("X-Accel-Buffering", "no")
	s.serveMCPRequest(ctx, c)
}

func (s *Server) newMCPHandler() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{
		Name: mcpServerName, Title: "Elysia API Gateway Agent", Version: mcpServerVersion,
	}, &mcp.ServerOptions{
		Instructions:              mcpInstructions,
		SupportedProtocolVersions: []string{mcpModernProtocolVersion},
		Capabilities:              &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		SetCacheable: func(_ context.Context, req mcp.Request, cache *mcp.Cacheable) {
			cache.CacheScope = "private"
			if _, ok := req.(*mcp.ListToolsRequest); ok {
				cache.TTLMs = 300_000
			}
		},
	})
	server.AddTool(mcpCLITool(), s.callMCPCLI)
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			parent, ok := ctx.Value(mcpRequestContextKey{}).(context.Context)
			if !ok {
				return next(ctx, method, req)
			}
			ctx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(parent, cancel)
			defer stop()
			defer cancel()
			if parent.Err() != nil {
				cancel()
			}
			return next(ctx, method, req)
		}
	})
	return server
}

// mcpOriginAllowed 校验浏览器 Origin（同源或本机回环）。非浏览器客户端
// 不带 Origin，天然放行。回环按解析后的主机名判断，不看字符串前缀。
func (s *Server) mcpOriginAllowed(ctx context.Context, c *app.RequestContext, origin string) bool {
	if parsed, err := url.Parse(origin); err == nil && parsed.User == nil {
		if parsed.Scheme == "http" && loopbackHost(parsed.Host) {
			return true
		}
	}
	if publicURL := strings.TrimSpace(s.publicBaseURL(ctx, c)); publicURL != "" && origin == publicURL {
		return true
	}
	if at := strings.Index(origin, "://"); at > 0 {
		if host := origin[at+3:]; host == string(c.Host()) {
			return true
		}
	}
	return false
}

// publicBaseURL 从配置或请求推导对外基础地址（Agent Card / Origin 校验共用）。
func (s *Server) publicBaseURL(ctx context.Context, c *app.RequestContext) string {
	if configured := strings.TrimSpace(s.config.GetAgentRemote().PublicURL); configured != "" {
		return configured
	}
	scheme := "http"
	if string(c.URI().Scheme()) == "https" || strings.EqualFold(c.Request.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + string(c.Host())
}

// --- mcp_transport.go ---

type mcpRequestContextKey struct{}

// One native Hertz POST owns one SDK connection. SDK workers exchange messages
// through bounded channels; only the HTTP handler touches the Hertz context.
type mcpHTTPConnection struct {
	in   chan jsonrpc.Message
	out  chan jsonrpc.Message
	done chan struct{}
	once sync.Once
}

func (c *mcpHTTPConnection) Connect(context.Context) (mcp.Connection, error) { return c, nil }
func (c *mcpHTTPConnection) SupportsProtocolVersion(v string) bool {
	return v == mcpModernProtocolVersion
}
func (c *mcpHTTPConnection) SessionID() string { return "" }
func (c *mcpHTTPConnection) Close() error      { c.once.Do(func() { close(c.done) }); return nil }
func (c *mcpHTTPConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, io.EOF
	case msg := <-c.in:
		return msg, nil
	}
}
func (c *mcpHTTPConnection) Write(ctx context.Context, msg jsonrpc.Message) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return io.ErrClosedPipe
	case c.out <- msg:
		return nil
	}
}

func (s *Server) serveMCPRequest(ctx context.Context, c *app.RequestContext) {
	if conn := c.GetConn(); conn != nil {
		if address := conn.LocalAddr(); address != nil && loopbackHost(address.String()) && !loopbackHost(string(c.Host())) {
			c.String(http.StatusForbidden, "invalid Host header")
			return
		}
	}
	if !c.IsPost() {
		c.Header("Allow", "POST")
		c.Status(http.StatusMethodNotAllowed)
		return
	}
	contentType, _, err := mime.ParseMediaType(string(c.Request.Header.ContentType()))
	if err != nil || contentType != "application/json" {
		c.String(415, "Content-Type must be application/json")
		return
	}
	jsonOK, streamOK := false, false
	for _, value := range c.Request.Header.GetAll("Accept") {
		for _, token := range strings.Split(value, ",") {
			base, _, _ := strings.Cut(token, ";")
			switch strings.ToLower(strings.TrimSpace(base)) {
			case "application/json", "application/*":
				jsonOK = true
			case "text/event-stream", "text/*":
				streamOK = true
			case "*/*":
				jsonOK, streamOK = true, true
			}
		}
	}
	if !jsonOK || !streamOK {
		c.String(400, "Accept must include application/json and text/event-stream")
		return
	}
	body, err := protocol.ReadBoundedBody(requestBody(c), agentMaxBodyBytes)
	if err != nil {
		status := http.StatusBadRequest
		var limit *protocol.ResourceLimitError
		if errors.As(err, &limit) {
			status = http.StatusRequestEntityTooLarge
		}
		c.String(status, "%s", err)
		return
	}
	msg, err := jsonrpc.DecodeMessage(body)
	if err != nil {
		c.Data(400, "application/json", []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"invalid JSON-RPC request"}}`))
		return
	}
	req, ok := msg.(*jsonrpc.Request)
	if !ok {
		c.Status(202)
		return
	}
	var params struct {
		Meta map[string]any `json:"_meta"`
		Name string         `json:"name"`
		URI  string         `json:"uri"`
	}
	if len(req.Params) > 0 && json.Unmarshal(req.Params, &params) != nil {
		c.String(400, "invalid params")
		return
	}
	version, _ := params.Meta[mcp.MetaKeyProtocolVersion].(string)
	if version == "" {
		writeMCPTransportError(c, req.ID, jsonrpc.CodeInvalidParams, "missing protocol version metadata", nil)
		return
	}
	if version != string(c.GetHeader("MCP-Protocol-Version")) {
		writeMCPTransportError(c, req.ID, mcp.CodeHeaderMismatch, "protocol version metadata must match the HTTP header", nil)
		return
	}
	if version != mcpModernProtocolVersion {
		data, _ := json.Marshal(mcp.UnsupportedProtocolVersionData{Supported: []string{mcpModernProtocolVersion}, Requested: version})
		writeMCPTransportError(c, req.ID, mcp.CodeUnsupportedProtocolVersion, "unsupported protocol version", data)
		return
	}
	if method := string(c.GetHeader("MCP-Method")); method != req.Method {
		writeMCPTransportError(c, req.ID, mcp.CodeHeaderMismatch, "MCP-Method does not match request", nil)
		return
	}
	if req.Method == "tools/call" || req.Method == "prompts/get" || req.Method == "resources/read" {
		name := params.Name
		if req.Method == "resources/read" {
			name = params.URI
		}
		if name == "" || string(c.GetHeader("MCP-Name")) != name {
			writeMCPTransportError(c, req.ID, mcp.CodeHeaderMismatch, "MCP-Name must match the request", nil)
			return
		}
	}
	if !req.ID.IsValid() {
		c.Status(202)
		return
	}
	conn := &mcpHTTPConnection{in: make(chan jsonrpc.Message, 1), out: make(chan jsonrpc.Message), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx = context.WithValue(ctx, mcpRequestContextKey{}, ctx)
	session, err := s.mcpHandler.Connect(ctx, conn, nil)
	if err != nil {
		c.String(500, "%s", err)
		return
	}
	defer func() { cancel(); _ = conn.Close(); _ = session.Close() }()
	conn.in <- req
	writer := startSSE(c)
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.done:
			return
		case output := <-conn.out:
			encoded, err := jsonrpc.EncodeMessage(output)
			if err != nil {
				return
			}
			if writer.WriteEvent("", "message", encoded) != nil {
				return
			}
			if _, complete := output.(*jsonrpc.Response); complete {
				return
			}
		}
	}
}

func loopbackHost(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = strings.Trim(address, "[]")
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

func writeMCPTransportError(c *app.RequestContext, id jsonrpc.ID, code int, message string, data json.RawMessage) {
	body, err := jsonrpc.EncodeMessage(&jsonrpc.Response{ID: id, Error: &jsonrpc.Error{Code: int64(code), Message: message, Data: data}})
	if err != nil {
		c.String(500, "%s", err)
		return
	}
	c.Data(400, "application/json", body)
}
