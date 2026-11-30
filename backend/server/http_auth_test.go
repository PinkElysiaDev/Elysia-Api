package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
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
