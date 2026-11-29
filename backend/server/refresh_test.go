package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/storage"
)

func newRefreshTestServer(t *testing.T) *Server {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "refresh.sqlite3"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	s := newUnboundTestServer(t, nil)
	s.store = store
	activateDiscoveryPresets(t, s)
	return s
}

// #1: Claude 源走 /v1/models 拉取（OpenAI 风格响应），x-api-key 鉴权命中。
func TestFetchClaudeModelsViaV1Models(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(404)
			return
		}
		gotAuth = r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-3-5-sonnet"},{"id":"claude-3-opus"}],"has_more":false}`))
	}))
	defer srv.Close()

	s := newRefreshTestServer(t)
	models, err := s.fetchModelsFromSource(context.Background(), storage.ModelSource{
		Name: "claude-relay", BaseURL: srv.URL, Platform: "custom:anthropic-messages", Enabled: true,
	}, "sk-ant-xxx")
	if err != nil {
		t.Fatalf("fetchClaudeModels error: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}
	if gotAuth != "sk-ant-xxx" {
		t.Fatalf("expected x-api-key auth, got %q", gotAuth)
	}
	if models[0].Platform != "custom:anthropic-messages" {
		t.Fatalf("expected Anthropic protocol, got %q", models[0].Platform)
	}
}

// #1: Claude 官方鉴权失败时回退 Bearer（模拟只认 Bearer 的中转站）。
func TestModelDiscoveryDoesNotGuessAuthentication(t *testing.T) {
	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "" {
			t.Error("invented Bearer authentication")
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer upstream.Close()
	s := newRefreshTestServer(t)
	_, err := s.fetchModelsFromSource(t.Context(), storage.ModelSource{Platform: "custom:anthropic-messages", BaseURL: upstream.URL}, "secret")
	if err == nil || calls != 1 {
		t.Fatalf("expected one failed declared-auth attempt: %d %v", calls, err)
	}
}

func TestFetchGeminiModelsViaV1BetaModels(t *testing.T) {
	var gotAuth string
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("x-goog-api-key")
		if r.URL.Path != "/v1beta/models" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"name":"models/gemini-1.5-flash","inputTokenLimit":1048576,"outputTokenLimit":8192}]}`))
	}))
	defer srv.Close()

	s := newRefreshTestServer(t)
	models, err := s.fetchModelsFromSource(context.Background(), storage.ModelSource{
		Name: "gemini-relay", BaseURL: srv.URL, Platform: "custom:google-generate-content", Enabled: true,
	}, "gem-key")
	if err != nil {
		t.Fatalf("fetchGeminiModels error: %v", err)
	}
	if gotPath != "/v1beta/models" {
		t.Fatalf("expected request to /v1beta/models, got %q", gotPath)
	}
	if gotAuth != "gem-key" {
		t.Fatalf("expected x-goog-api-key auth, got %q", gotAuth)
	}
	if len(models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(models))
	}
	if models[0].Name != "gemini-1.5-flash" {
		t.Fatalf("expected name gemini-1.5-flash (models/ prefix stripped), got %q", models[0].Name)
	}
	if models[0].ID != "gemini-1.5-flash" {
		t.Fatalf("expected id gemini-1.5-flash (models/ prefix stripped), got %q", models[0].ID)
	}
	if models[0].Platform != "custom:google-generate-content" {
		t.Fatalf("expected Gemini protocol, got %q", models[0].Platform)
	}
	if models[0].MaxTokens != 1048576 {
		t.Fatalf("expected MaxTokens from inputTokenLimit, got %d", models[0].MaxTokens)
	}
}

// #1: 后台拉取任务互不阻塞：一个源上游 500 失败，不影响另一个源成功合并，
// 各自结果落在 refreshState 上。
func TestRefreshAllSourcesFaultTolerant(t *testing.T) {
	ctx := context.Background()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-4o"},{"id":"gpt-4o-mini"}]}`))
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer bad.Close()

	s := newRefreshTestServer(t)
	// 一个能拉取的 openai 源 + 一个总是 500 的源。
	if err := s.store.UpsertSource(ctx, storage.ModelSource{ID: "good", Name: "good", BaseURL: good.URL, Platform: "custom:openai-chat-completions", Enabled: true, AutoFetchModels: true}); err != nil {
		t.Fatalf("upsert good: %v", err)
	}
	if err := s.store.UpsertSource(ctx, storage.ModelSource{ID: "bad", Name: "bad", BaseURL: bad.URL, Platform: "custom:openai-chat-completions", Enabled: true, AutoFetchModels: true}); err != nil {
		t.Fatalf("upsert bad: %v", err)
	}

	if started, _, err := s.startSourceRefreshByID(ctx, "good"); !started || err != nil {
		t.Fatalf("good job should start: %v %v", started, err)
	}
	if started, _, err := s.startSourceRefreshByID(ctx, "bad"); !started || err != nil {
		t.Fatalf("bad job should start: %v %v", started, err)
	}
	waitForSourceRefreshDone(t, s, "good")
	waitForSourceRefreshDone(t, s, "bad")

	models, err := s.store.ListModels(ctx)
	if err != nil || len(models) != 2 {
		t.Fatalf("expected 2 models from good source, got %d (%v)", len(models), err)
	}
	if state := s.sourceRefreshStateOf("good"); state.LastCount != 2 || state.LastError != "" {
		t.Fatalf("good source state wrong: %+v", state)
	}
	if state := s.sourceRefreshStateOf("bad"); state.LastError == "" {
		t.Fatalf("bad source must record its error: %+v", state)
	}
}

// 回归：上游 200 但返回异常结构（解析出 0 个模型）时，不得清空该源已有的
// 模型列表——ReplaceSourceModels 是先 DELETE 全部再插入，空列表会清库。
func TestRefreshEmptyModelListKeepsExistingModels(t *testing.T) {
	ctx := context.Background()
	// 返回 200 + 无 data 字段的中转站（异常但常见）。
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"error":{"message":"upstream degraded"}}`))
	}))
	defer empty.Close()

	s := newRefreshTestServer(t)
	source := storage.ModelSource{ID: "s-empty", Name: "empty", BaseURL: empty.URL, Platform: "custom:openai-chat-completions", Enabled: true, AutoFetchModels: true}
	if err := s.store.UpsertSource(ctx, source); err != nil {
		t.Fatalf("upsert source: %v", err)
	}
	if err := s.store.ReplaceSourceModels(ctx, source, []storage.Model{{ID: "keep-me", Name: "keep-me", Available: true}}); err != nil {
		t.Fatalf("seed models: %v", err)
	}

	if _, err := s.refreshSourceByID(ctx, source.ID); err == nil {
		t.Fatal("refresh with an empty model list must surface an error")
	}
	models, err := s.store.ListModels(ctx)
	if err != nil {
		t.Fatalf("list models: %v", err)
	}
	if len(models) != 1 || models[0].Name != "keep-me" {
		t.Fatalf("existing models must be kept on empty refresh, got %+v", models)
	}
}

func activateDiscoveryPresets(t *testing.T, s *Server) {
	t.Helper()
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	// Reuse the production one-publication session, not a test-owned compiled
	// cache. Publication still rereads this store's activations and evidence.
	compilation := service.NewCompilationSession()
	defer compilation.Close()
	seedDiscoveryPresets(t, s, compilation)
	if err := compilation.ReloadAvailable(t.Context(), requiredPresetIDs...); err != nil {
		t.Fatal(err)
	}
	if failures := service.View().Failures(); len(failures) != 0 {
		t.Fatal("fixture publication left unavailable custom protocols", failures)
	}
}

// Persist proofs without publishing when runtime initialization will publish next.
func seedDiscoveryPresets(t *testing.T, s *Server, compilation ...*protocol.CompilationSession) {
	t.Helper()
	// 预置只读：测试种子绕过作者路径（SaveDraft/Activate 已拒绝预置 ID），
	// 直接持久化修订+激活+草稿，并用当前编译器重写离线证据后整体装载。
	definitions, err := builtin.Packages()
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range definitions {
		// Keep the exact embedded package bytes. Decoding/re-encoding the
		// whole package materializes omitted zero/default fields; startup then
		// has to recompile stored drafts/revisions to prove their equivalence.
		var identity struct {
			Spec struct {
				ID string `json:"id"`
			} `json:"spec"`
		}
		if err := value.Decode(&identity); err != nil {
			t.Fatal(err)
		}
		// Compile through the caller's production session when it supplies one,
		// so the admitted graph and this store's persisted proof share a key.
		seedGatewayProtocol(t, s, identity.Spec.ID, value.Bytes(), false, compilation...)
	}
}

func waitForSourceRefreshDone(t *testing.T, s *Server, sourceID string) {
	t.Helper()
	s.sourceRefreshJobs().wait()
	if state := s.sourceRefreshStateOf(sourceID); state.Refreshing {
		t.Fatalf("source %s remained refreshing after its jobs completed: %+v", sourceID, state)
	}
}
