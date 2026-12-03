package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// 面板令牌、推理 Key 与 Agent 远程 Key 是三个互不相通的授权域。
func TestAuthDomainsAreIsolated(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	s.config.PanelAccessToken = "panel-token"
	for _, token := range []storage.APIToken{
		{Name: "relay", Token: "relay-key", Enabled: true},
		{Name: "agent", Token: "agent-key", Enabled: true, Scopes: []string{storage.TokenScopeAgent}},
	} {
		if err := s.store.UpsertAPIToken(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}
	s.invalidateRouteCache()
	ok := func(_ context.Context, c *app.RequestContext) { c.JSON(http.StatusOK, utils.H{"ok": true}) }
	s.engine.GET("/ok/panel", s.dashboardAuthMiddleware(), ok)
	s.engine.GET("/ok/relay", s.authMiddleware(), ok)
	s.engine.GET("/ok/agent", s.agentRemoteGate(), s.agentRemoteAuth(), ok)

	tests := []struct {
		token, surface string
		want           int
	}{
		{"", "panel", http.StatusUnauthorized}, {"panel-token", "panel", http.StatusOK},
		{"relay-key", "panel", http.StatusUnauthorized}, {"agent-key", "panel", http.StatusUnauthorized},
		{"", "relay", http.StatusUnauthorized}, {"relay-key", "relay", http.StatusOK},
		{"agent-key", "relay", http.StatusUnauthorized}, {"panel-token", "relay", http.StatusUnauthorized},
		{"", "agent", http.StatusUnauthorized}, {"agent-key", "agent", http.StatusOK},
		{"relay-key", "agent", http.StatusForbidden}, {"panel-token", "agent", http.StatusUnauthorized},
	}
	for _, test := range tests {
		req := httptest.NewRequest(http.MethodGet, "/ok/"+test.surface, nil)
		if test.token != "" {
			req.Header.Set("Authorization", "Bearer "+test.token)
		}
		rec := httptest.NewRecorder()
		serveTestHTTP(s.engine, rec, req)
		if rec.Code != test.want {
			t.Fatalf("%s surface with %q answered %d, want %d: %s", test.surface, test.token, rec.Code, test.want, strings.TrimSpace(rec.Body.String()))
		}
	}
}

func TestQueryKeyAuthScopeIsolation(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	if err := s.initializeProtocolRuntime(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.config.PanelAccessToken = "panel-secret"
	for _, token := range []storage.APIToken{
		{Name: "relay-key", Token: "sk-relay-only", Enabled: true},
		{Name: "agent-key", Token: "sk-agent-only", Enabled: true, Scopes: []string{storage.TokenScopeAgent}},
	} {
		if err := s.store.UpsertAPIToken(t.Context(), token); err != nil {
			t.Fatal(err)
		}
	}
	s.invalidateRouteCache()

	runMiddleware := func(mw app.HandlerFunc, method, target string, setup func(*http.Request)) int {
		rec := httptest.NewRecorder()
		c := newTestContext(rec)
		req := httptest.NewRequest(method, target, nil)
		if setup != nil {
			setup(req)
		}
		setTestRequest(c, req)
		calledNext := false
		c.SetHandlers(app.HandlersChain{mw, func(_ context.Context, c *app.RequestContext) {
			calledNext = true
			c.Status(http.StatusOK)
		}})
		c.Next(t.Context())
		flushTestResponse(c)
		if calledNext {
			return http.StatusOK
		}
		return rec.Code
	}

	cases := []struct {
		name   string
		mw     app.HandlerFunc
		method string
		target string
		setup  func(*http.Request)
		want   int
	}{
		{"admin_query_key_rejected", s.dashboardAuthMiddleware(), http.MethodGet, "/api/admin/status?key=panel-secret", nil, http.StatusUnauthorized},
		{"admin_bearer_allowed", s.dashboardAuthMiddleware(), http.MethodGet, "/api/admin/status", func(r *http.Request) { r.Header.Set("Authorization", "Bearer panel-secret") }, http.StatusOK},
		{"admin_cookie_allowed", s.dashboardAuthMiddleware(), http.MethodGet, "/api/admin/status", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "panel_access_token", Value: "panel-secret"}) }, http.StatusOK},
		{"remote_agent_query_key_rejected", s.agentRemoteAuth(), http.MethodGet, "/api/agent/sessions?key=sk-agent-only", nil, http.StatusUnauthorized},
		{"mcp_query_key_rejected", s.agentRemoteAuth(), http.MethodPost, "/mcp?key=sk-agent-only", nil, http.StatusUnauthorized},
		{"a2a_query_key_rejected", s.agentRemoteAuth(), http.MethodPost, "/a2a?key=sk-agent-only", nil, http.StatusUnauthorized},
		{"remote_agent_bearer_allowed", s.agentRemoteAuth(), http.MethodGet, "/api/agent/sessions", func(r *http.Request) { r.Header.Set("Authorization", "Bearer sk-agent-only") }, http.StatusOK},
		{"chat_query_key_rejected", s.authMiddleware(), http.MethodPost, "/v1/chat/completions?key=sk-relay-only", nil, http.StatusUnauthorized},
		{"responses_query_key_rejected", s.authMiddleware(), http.MethodPost, "/v1/responses?key=sk-relay-only", nil, http.StatusUnauthorized},
		{"anthropic_query_key_rejected", s.authMiddleware(), http.MethodPost, "/v1/messages?key=sk-relay-only", nil, http.StatusUnauthorized},
		{"chat_bearer_allowed", s.authMiddleware(), http.MethodPost, "/v1/chat/completions", func(r *http.Request) { r.Header.Set("Authorization", "Bearer sk-relay-only") }, http.StatusOK},
		{"gemini_models_query_key_allowed", s.authMiddleware(), http.MethodGet, "/v1beta/models?key=sk-relay-only", nil, http.StatusOK},
		{"gemini_generate_query_key_allowed", s.authMiddleware(), http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent?key=sk-relay-only", nil, http.StatusOK},
		{"gemini_gateway_query_key_allowed", s.authMiddleware(), http.MethodPost, "/gateway/google-generate-content/v1beta/models/gemini-2.5-pro:generateContent?key=sk-relay-only", nil, http.StatusOK},
		{"gemini_header_allowed", s.authMiddleware(), http.MethodPost, "/v1beta/models/gemini-2.5-pro:generateContent", func(r *http.Request) { r.Header.Set("x-goog-api-key", "sk-relay-only") }, http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runMiddleware(tc.mw, tc.method, tc.target, tc.setup); got != tc.want {
				t.Fatalf("status = %d, want %d", got, tc.want)
			}
		})
	}

	// Verify spec-declared query auth parameter name on custom gateway protocols.
	doc := loadGatewayFixture(t, "text-alpha")
	doc.Spec.ID = "query-auth-custom"
	doc.Spec.Family = "query-auth-custom"
	op := doc.Spec.Operations["generate"]
	op.Auth = protocol.Credential{Location: "query", Name: "api_token"}
	doc.Spec.Operations["generate"] = op
	compiler, err := protocol.NewCompiler(protocol.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	compiled, issues := compiler.CompilePackage(mustEncodedProtocolValue(t, doc).Bytes())
	if err := protocol.IssuesError(issues); err != nil {
		t.Fatal(err)
	}
	sel := &ingressSelection{compiled: compiled, path: op.Path}
	c := newTestContext(httptest.NewRecorder())
	setTestRequest(c, httptest.NewRequest(op.Method, "/gateway/query-auth-custom"+op.Path+"?api_token=sk-custom-q", nil))
	if got := extractGatewayAccessToken(c, sel); got != "sk-custom-q" {
		t.Fatalf("spec-declared query param = %q, want sk-custom-q", got)
	}
	cWrong := newTestContext(httptest.NewRecorder())
	setTestRequest(cWrong, httptest.NewRequest(op.Method, "/gateway/query-auth-custom"+op.Path+"?key=sk-wrong", nil))
	if got := extractGatewayAccessToken(cWrong, sel); got != "" {
		t.Fatalf("undeclared ?key= on custom query-auth protocol = %q, want empty", got)
	}
}
