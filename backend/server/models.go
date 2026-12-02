package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/internal/atomicfile"
	"github.com/elysia-api/backend/internal/outbound"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// --- model_catalog.go ---

//go:embed model_catalog_snapshot.json
var modelCatalogSnapshotJSON []byte

// modelCatalog 提供模型能力元数据目录：默认拉取 https://models.dev/api.json，
// 模型刷新入库时按模型 id 匹配目录条目并回填能力字段
// （vision/tools/structured/thinking/maxTokens/type）。
//
// 数据链路（借鉴 axonhub 的三级数据源设计）：
//
//	远端 JSON → 24h 内存缓存（拉取失败保留上次成功数据）→ 未命中或目录不可达时
//	优雅降级（不改动模型任何字段，保持手动配置）。
//
// URL 与出站代理可在 config.json 的 modelCatalog 段覆盖；未配置代理时使用全局出站代理。
type modelCatalog struct {
	getter func() config.ModelCatalogConfig
	// cachePathGetter 返回落盘缓存文件路径（数据库同目录下 model-catalog.json）；
	// 返回空串表示禁用落盘（如测试场景）。
	cachePathGetter func() string

	mu           sync.RWMutex
	entries      map[string]*catalogEntry // 规范化 key → 条目（含 provider/id 与裸 id 两种键）
	count        int                      // 目录内模型条目数（按 provider/model 计，不含裸 id 重复键）
	lastSync     time.Time
	lastTry      time.Time
	lastError    string
	isRefreshing bool
	// The lifecycle context owns both the periodic loop and in-flight fetches.
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	fetchWG   sync.WaitGroup
	startOnce sync.Once
	// origin 记录当前数据来源：snapshot（内置快照）/ cache（落盘缓存）/ network
	// （在线更新）/ empty，供状态接口诊断。
	origin string
	// sourceURL 记录最近一次在线更新命中的数据源。
	sourceURL string
	loadOnce  sync.Once
}

type catalogEntry struct {
	provider   string
	id         string
	name       string
	vision     bool
	tools      bool
	structured bool
	reasoning  bool
	maxTokens  int
	modelType  string
}

const (
	modelCatalogDefaultURL   = "https://models.dev/api.json"
	modelCatalogCDNURL       = "https://cdn.jsdelivr.net/gh/ThinkInAIXYZ/PublicProviderConf@dev/dist/all.json"
	modelCatalogFastlyURL    = "https://fastly.jsdelivr.net/gh/ThinkInAIXYZ/PublicProviderConf@dev/dist/all.json"
	modelCatalogMaxBytes     = 64 << 20
	modelCatalogRetryBackoff = 10 * time.Minute
	// 在线拉取不阻塞模型刷新，超时只约束目录任务自身。
	modelCatalogFetchTimeout   = 15 * time.Second
	modelCatalogRefreshTimeout = modelCatalogFetchTimeout + 5*time.Second
	modelCatalogWaitTimeout    = modelCatalogFetchTimeout + 10*time.Second
	modelCatalogWaitTick       = 100 * time.Millisecond
	// 定期循环的检查粒度：周期配置可运行时修改，按此间隔动态重算是否到期。
	modelCatalogPeriodicTick = 30 * time.Second
)

func (m *modelCatalog) currentConfig() config.ModelCatalogConfig {
	if m.getter != nil {
		return m.getter()
	}
	return config.ModelCatalogConfig{}
}

func newModelCatalog(getter func() config.ModelCatalogConfig, cachePathGetter func() string) *modelCatalog {
	ctx, cancel := context.WithCancel(context.Background())
	return &modelCatalog{getter: getter, cachePathGetter: cachePathGetter, entries: map[string]*catalogEntry{}, origin: "empty", done: make(chan struct{}), ctx: ctx, cancel: cancel}
}

func (m *modelCatalog) ensureLoaded() {
	if m == nil {
		return
	}
	m.loadOnce.Do(func() {
		m.loadFromSnapshot()
		m.loadFromCache()
	})
}

// loadFromSnapshot 恢复内置快照（快照生成时间作为 lastSync，供与缓存比新旧）。
func (m *modelCatalog) loadFromSnapshot() {
	if len(modelCatalogSnapshotJSON) == 0 {
		return
	}
	var snapshot catalogCacheFile
	if err := sonic.ConfigStd.Unmarshal(modelCatalogSnapshotJSON, &snapshot); err != nil || len(snapshot.Body) == 0 {
		return
	}
	dataset, err := parseCatalogDataset(snapshot.Body)
	if err != nil || dataset.count == 0 {
		return
	}
	m.mu.Lock()
	m.entries = dataset.entries
	m.count = dataset.count
	m.lastSync = snapshot.FetchedAt
	m.origin = "snapshot"
	m.mu.Unlock()
}

// catalogCacheFile 是落盘缓存的包装结构：原始目录 JSON + 拉取时间。
type catalogCacheFile struct {
	FetchedAt time.Time       `json:"fetchedAt"`
	Body      json.RawMessage `json:"body"`
}

// loadFromCache 启动时从落盘缓存恢复目录数据——重启后无需等网络即可用。
// 与内置快照取 fetchedAt 较新者：防止旧缓存倒灌覆盖新版本二进制自带的更新快照。
func (m *modelCatalog) loadFromCache() {
	if m.cachePathGetter == nil {
		return
	}
	path := m.cachePathGetter()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var cached catalogCacheFile
	if err := sonic.ConfigStd.Unmarshal(raw, &cached); err != nil || len(cached.Body) == 0 {
		return
	}
	dataset, err := parseCatalogDataset(cached.Body)
	if err != nil || dataset.count == 0 {
		return
	}
	m.mu.Lock()
	if cached.FetchedAt.After(m.lastSync) {
		m.entries = dataset.entries
		m.count = dataset.count
		m.lastSync = cached.FetchedAt
		m.origin = "cache"
	}
	m.mu.Unlock()
}

// saveToCache 把成功的拉取结果原子落盘（临时文件 + 重命名），失败仅记为状态错误
// 不影响内存数据。
func (m *modelCatalog) saveToCache(body []byte, fetchedAt time.Time) {
	if m.cachePathGetter == nil {
		return
	}
	path := m.cachePathGetter()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		m.mu.Lock()
		m.lastError = fmt.Sprintf("cache write: %v", err)
		m.mu.Unlock()
		return
	}
	payload, err := sonic.ConfigStd.Marshal(catalogCacheFile{FetchedAt: fetchedAt, Body: body})
	if err != nil {
		return
	}
	if err := atomicfile.WriteFile(path, payload, 0o644); err != nil {
		m.mu.Lock()
		m.lastError = fmt.Sprintf("cache write: %v", err)
		m.mu.Unlock()
		return
	}
}

func modelCatalogEnabled(cfg config.ModelCatalogConfig) bool {
	return cfg.Enabled == nil || *cfg.Enabled
}

// catalogResolveURL 返回生效的目录地址（配置覆盖或默认 models.dev）。
func catalogResolveURL(cfg config.ModelCatalogConfig) string {
	if url := strings.TrimSpace(cfg.URL); url != "" {
		return url
	}
	return modelCatalogDefaultURL
}

// catalogHTTPClient uses the catalog override when set, otherwise the global proxy.
func catalogHTTPClient(proxy string) *http.Client {
	return &http.Client{Timeout: modelCatalogFetchTimeout, Transport: outbound.NewSecureTransport(proxy)}
}

// runPeriodic 后台定期循环：按 tick 粒度检查目录是否超过配置周期，到期则触发
// 后台更新。周期动态读取配置，管理页修改后无需重启即生效。
func (m *modelCatalog) runPeriodic() {
	if m == nil {
		return
	}
	m.startOnce.Do(func() {
		defer close(m.done)
		ticker := time.NewTicker(modelCatalogPeriodicTick)
		defer ticker.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-ticker.C:
				m.triggerRefreshIfNeeded(false)
			}
		}
	})
}

// shutdown 停止周期循环并等待退出（幂等）。
func (m *modelCatalog) shutdown() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	go m.runPeriodic()
	m.fetchWG.Wait()
	<-m.done
}

// triggerRefreshIfNeeded 判定是否需要刷新（force=true 绕过周期与退避）并按需启动
// 后台（异步）拉取。返回是否已启动。
func (m *modelCatalog) triggerRefreshIfNeeded(force bool) bool {
	if m == nil {
		return false
	}
	cfg := m.currentConfig()
	if !modelCatalogEnabled(cfg) || !m.beginRefresh(cfg, force) {
		return false
	}
	go m.runRefresh(cfg)
	return true
}

// Refresh 立即同步刷新目录（管理端点用）：绕过周期/退避判定；已有拉取进行中时
// 等待其完成后返回最新状态。返回状态 map 与是否发生了实际拉取。
func (m *modelCatalog) Refresh() (map[string]any, bool) {
	if m == nil {
		return map[string]any{"enabled": false}, false
	}
	cfg := m.currentConfig()
	if !modelCatalogEnabled(cfg) {
		return map[string]any{"enabled": false, "lastError": "model catalog is disabled"}, false
	}
	if !m.beginRefresh(cfg, true) {
		m.waitForRefresh()
		return m.Status(), false
	}
	m.runRefresh(cfg)
	return m.Status(), true
}

// The same lock owns admission and shutdown, including WaitGroup.Add.
func (m *modelCatalog) beginRefresh(cfg config.ModelCatalogConfig, force bool) bool {
	m.ensureLoaded()
	interval, isPeriodicEnabled := cfg.ModelCatalogSyncInterval()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isRefreshing || m.ctx.Err() != nil || !force && (!isPeriodicEnabled || time.Since(m.lastSync) < interval || time.Since(m.lastTry) < modelCatalogRetryBackoff) {
		return false
	}
	m.isRefreshing = true
	m.fetchWG.Add(1)
	return true
}

func (m *modelCatalog) waitForRefresh() {
	ctx, cancel := context.WithTimeout(m.ctx, modelCatalogWaitTimeout)
	defer cancel()
	ticker := time.NewTicker(modelCatalogWaitTick)
	defer ticker.Stop()
	for {
		m.mu.RLock()
		isRefreshing := m.isRefreshing
		m.mu.RUnlock()
		if !isRefreshing {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Refresh work belongs to the catalog lifecycle, not the requesting HTTP client.
func (m *modelCatalog) runRefresh(cfg config.ModelCatalogConfig) {
	defer m.fetchWG.Done()
	ctx, cancel := context.WithTimeout(m.ctx, modelCatalogRefreshTimeout)
	defer cancel()
	m.performRefresh(ctx, cfg)
}

// performRefresh 执行一次实际拉取并交换内存数据（调用方已取得刷新所有权）。
func (m *modelCatalog) performRefresh(ctx context.Context, cfg config.ModelCatalogConfig) {
	defer func() {
		m.mu.Lock()
		m.isRefreshing = false
		m.mu.Unlock()
	}()
	dataset, body, sourceURL, err := m.fetch(ctx, cfg)
	fetchedAt := time.Now()

	m.mu.Lock()
	m.lastTry = fetchedAt
	if err != nil {
		// 失败保留既有 entries（内置快照/缓存继续可用）。
		m.lastError = err.Error()
	} else {
		m.entries = dataset.entries
		m.count = dataset.count
		m.lastSync = fetchedAt
		m.lastError = ""
		m.origin = "network"
		m.sourceURL = sourceURL
	}
	m.mu.Unlock()

	if err == nil {
		m.saveToCache(body, fetchedAt)
	}
}

// catalogDataset 是一次成功拉取的解析结果。
type catalogDataset struct {
	entries map[string]*catalogEntry
	count   int
}

// catalogModelJSON 对应 models.dev 条目模型字段的宽容子集（字段缺失按零值处理）。
type catalogModelJSON struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Type             string `json:"type"`
	ToolCall         *bool  `json:"tool_call"`
	StructuredOutput *bool  `json:"structured_output"`
	Modalities       *struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	} `json:"modalities"`
	Reasoning *struct {
		Supported *bool `json:"supported"`
	} `json:"reasoning"`
	Limit *struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
}

// catalogSourceURLs 返回在线更新的候选数据源（按序尝试直到成功）：
// 配置的 URL（如有）→ models.dev 官方 → jsDelivr 镜像（国内通常直连可达，
// 实测 cdn/fastly 均可；镜像与官方同数据格式，models 数组形态由解析器兼容）。
func catalogSourceURLs(cfg config.ModelCatalogConfig) []string {
	urls := make([]string, 0, 4)
	if custom := strings.TrimSpace(cfg.URL); custom != "" && custom != modelCatalogDefaultURL {
		urls = append(urls, custom)
	}
	urls = append(urls,
		modelCatalogDefaultURL,
		modelCatalogCDNURL,
		modelCatalogFastlyURL,
	)
	return urls
}

// fetch 依次尝试候选数据源拉取并解析目录，返回原始 body（供落盘缓存）与命中的
// 数据源。全部失败时返回最后一个错误。
func (m *modelCatalog) fetch(ctx context.Context, cfg config.ModelCatalogConfig) (*catalogDataset, []byte, string, error) {
	client := catalogHTTPClient(cfg.Proxy)
	defer client.CloseIdleConnections()
	var lastErr error
	for _, sourceURL := range catalogSourceURLs(cfg) {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, modelCatalogMaxBytes))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("%s: %s", sourceURL, resp.Status)
			continue
		}
		if readErr != nil {
			lastErr = readErr
			continue
		}
		dataset, err := parseCatalogDataset(body)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", sourceURL, err)
			continue
		}
		if dataset.count == 0 {
			lastErr = fmt.Errorf("%s: response contained no model entries", sourceURL)
			continue
		}
		return dataset, body, sourceURL, nil
	}
	return nil, nil, "", lastErr
}

// parseCatalogDataset 解析 models.dev api.json。兼容两种 providers 形态：
//   - 对象：{ "openai": { "models": { "gpt-4o": {...} } } }（models.dev api.json）
//   - 数组：{ "openai": { "models": [ { "id": "gpt-4o", ... } ] } }（镜像快照）
//
// 以及镜像常见的顶层 "providers" 包裹：{ "providers": { ... } }。
func parseCatalogDataset(body []byte) (*catalogDataset, error) {
	var providers map[string]json.RawMessage
	if err := sonic.ConfigStd.Unmarshal(body, &providers); err != nil {
		return nil, fmt.Errorf("model catalog JSON decode failed: %w", err)
	}
	// 镜像包裹：顶层只有 providers 一个有效节点时下钻一层。
	if wrapped, ok := providers["providers"]; ok {
		var inner map[string]json.RawMessage
		if err := sonic.ConfigStd.Unmarshal(wrapped, &inner); err == nil {
			providers = inner
		}
	}
	dataset := &catalogDataset{entries: map[string]*catalogEntry{}}
	slugs := make([]string, 0, len(providers))
	for slug := range providers {
		slugs = append(slugs, slug)
	}
	// 排序保证同名模型跨 provider 冲突时的裸 id 归属是确定性的。
	sort.Strings(slugs)
	for _, slug := range slugs {
		var providerObj struct {
			Models json.RawMessage `json:"models"`
		}
		if err := sonic.ConfigStd.Unmarshal(providers[slug], &providerObj); err != nil {
			continue // 跳过无法解析的 provider 节点
		}
		if len(providerObj.Models) == 0 {
			continue
		}
		register := func(raw json.RawMessage, fallbackID string) {
			var model catalogModelJSON
			if err := sonic.ConfigStd.Unmarshal(raw, &model); err != nil {
				return
			}
			if model.ID == "" {
				model.ID = fallbackID
			}
			if model.ID == "" {
				return
			}
			dataset.register(newCatalogEntry(slug, model))
		}
		var asObject map[string]json.RawMessage
		if err := sonic.ConfigStd.Unmarshal(providerObj.Models, &asObject); err == nil {
			for id, raw := range asObject {
				register(raw, id)
			}
			continue
		}
		var asArray []json.RawMessage
		if err := sonic.ConfigStd.Unmarshal(providerObj.Models, &asArray); err == nil {
			for _, raw := range asArray {
				register(raw, "")
			}
		}
	}
	return dataset, nil
}

func newCatalogEntry(provider string, model catalogModelJSON) *catalogEntry {
	entry := &catalogEntry{
		provider:   provider,
		id:         model.ID,
		name:       model.Name,
		tools:      model.ToolCall != nil && *model.ToolCall,
		structured: model.StructuredOutput != nil && *model.StructuredOutput,
		reasoning:  model.Reasoning != nil && model.Reasoning.Supported != nil && *model.Reasoning.Supported,
	}
	if model.Modalities != nil {
		for _, modality := range model.Modalities.Input {
			if modality == "image" {
				entry.vision = true
				break
			}
		}
	}
	if model.Limit != nil && model.Limit.Context > 0 {
		entry.maxTokens = model.Limit.Context
	}
	entry.modelType = catalogTypeToStorageType(model.Type)
	return entry
}

// catalogTypeToStorageType 把目录 type 归一到项目内模型 type 枚举。
func catalogTypeToStorageType(catalogType string) string {
	switch strings.ToLower(strings.TrimSpace(catalogType)) {
	case "embedding":
		return "embedding"
	case "rerank", "reranker":
		return "reranker"
	default:
		// 空串/chat/llm 与未知类型都归 LLM（历史行为）。
		return "llm"
	}
}

// register 把条目登记进索引：provider/id 全键（后者覆盖同名）与裸 id 键（不覆盖，
// 保证确定性）。count 只按全键计。
func (d *catalogDataset) register(entry *catalogEntry) {
	fullKey := catalogKey(entry.provider, entry.id)
	if _, exists := d.entries[fullKey]; !exists {
		d.count++
	}
	d.entries[fullKey] = entry
	bareKey := catalogNormalizeID(entry.id)
	if _, exists := d.entries[bareKey]; !exists {
		d.entries[bareKey] = entry
	}
}

func catalogKey(provider, id string) string {
	return catalogNormalizeID(provider) + "/" + catalogNormalizeID(id)
}

func catalogNormalizeID(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

var (
	// 日期后缀：-2024-11-20 / -20241120（Claude、OpenAI 的快照命名）。
	catalogDateDashSuffix    = regexp.MustCompile(`-(20\d{2})-(\d{2})-(\d{2})$`)
	catalogDateCompactSuffix = regexp.MustCompile(`-(20\d{6})$`)
)

// catalogLookupVariants 生成逐步宽松的匹配变体：精确 id → 去 provider 前缀 →
// 去 -latest → 去日期后缀。调用方按序尝试，首个命中即用。
func catalogLookupVariants(id string) []string {
	normalized := catalogNormalizeID(id)
	if normalized == "" {
		return nil
	}
	variants := []string{normalized}
	if idx := strings.LastIndex(normalized, "/"); idx >= 0 && idx+1 < len(normalized) {
		variants = append(variants, normalized[idx+1:])
	}
	if trimmed := strings.TrimSuffix(normalized, "-latest"); trimmed != normalized {
		variants = append(variants, trimmed)
	}
	if loc := catalogDateDashSuffix.FindStringIndex(normalized); loc != nil {
		variants = append(variants, normalized[:loc[0]])
	}
	if loc := catalogDateCompactSuffix.FindStringIndex(normalized); loc != nil {
		variants = append(variants, normalized[:loc[0]])
	}
	return variants
}

// lookup 按模型 id 查目录条目，支持精确/去前缀/去日期后缀的渐进匹配。
func (m *modelCatalog) lookup(modelID string) (*catalogEntry, bool) {
	m.ensureLoaded()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, variant := range catalogLookupVariants(modelID) {
		if entry, ok := m.entries[variant]; ok {
			return entry, true
		}
	}
	return nil, false
}

// Enrich 用目录条目回填模型的能力字段，返回是否命中。
// 字段映射：vision←modalities.input 含 image；tools←tool_call；
// structured←structured_output；thinking←reasoning.supported；
// maxTokens←limit.context；type←type（归一）。
// 目录覆盖能力标记；已知上下文容量和专用模型类型保留上游信息。
func (m *modelCatalog) Enrich(model *storage.Model) bool {
	if m == nil || model == nil {
		return false
	}
	entry, ok := m.lookup(model.ID)
	if !ok {
		return false
	}
	model.VisionCapable = entry.vision
	model.ToolsCapable = entry.tools
	model.StructuredOutput = entry.structured
	if entry.reasoning {
		model.ThinkingMode = "both"
	} else if model.ThinkingMode == "" || model.ThinkingMode == "both" {
		model.ThinkingMode = "non-thinking-only"
	}
	if entry.maxTokens > 0 && model.MaxTokens <= 0 {
		model.MaxTokens = entry.maxTokens
	}
	if model.Type == "llm" {
		model.Type = entry.modelType
	}
	model.CapabilitySource = "catalog"
	return true
}

// Status 返回目录运行状态，供 GET /api/admin/model-catalog/status。
func (m *modelCatalog) Status() map[string]any {
	if m == nil {
		return map[string]any{"enabled": false}
	}
	m.ensureLoaded()
	cfg := m.currentConfig()
	enabled := modelCatalogEnabled(cfg)
	interval, syncEnabled := cfg.ModelCatalogSyncInterval()
	m.mu.RLock()
	defer m.mu.RUnlock()
	status := map[string]any{
		"enabled":             enabled,
		"url":                 catalogResolveURL(cfg),
		"entries":             m.count,
		"syncIntervalMinutes": int(interval.Minutes()),
		// syncEnabled=false 表示显式配置 0（不启用定期同步），前端区分展示。
		"periodicSyncEnabled": syncEnabled,
		"source":              m.origin,
		"sourceURL":           m.sourceURL,
		"lastSync":            nil,
	}
	if !m.lastSync.IsZero() {
		status["lastSync"] = m.lastSync.UTC().Format(time.RFC3339)
	}
	if m.lastError != "" {
		status["lastError"] = m.lastError
	}
	return status
}

// --- model_discovery.go ---

const maxModelDiscoveryPages = 100

func (s *Server) sourceProtocol(source storage.ModelSource) (*protocol.Compiled, error) {
	if source.Platform == "" {
		return nil, gatewayIssue(protocol.Identity{}, protocol.VerificationRequired, "/binding", "模型源未绑定协议，请先选择协议")
	}
	id, err := protocolIDForPlatform(source.Platform)
	if err != nil {
		return nil, err
	}
	service, err := s.protocolService()
	if err != nil {
		return nil, err
	}
	compiled, isActive := service.Pin(id)
	if !isActive {
		return nil, gatewayIssue(protocol.Identity{}, protocol.VerificationRequired, "/platform", "model source requires an active verified protocol: "+id)
	}
	return compiled, nil
}

func selectModelDiscovery(compiled *protocol.Compiled) (string, protocol.Operation, error) {
	var name string
	var selected protocol.Operation
	for key, operation := range compiled.Operations() {
		if operation.Kind != "models" {
			continue
		}
		if name != "" {
			return "", selected, fmt.Errorf("model discovery requires one unambiguous models operation")
		}
		name, selected = key, operation
	}
	if name == "" {
		return "", selected, fmt.Errorf("protocol %q does not define model discovery; declare a models operation or use manual models", compiled.Identity().DefinitionID)
	}
	return name, selected, nil
}

func (s *Server) fetchModelsFromSource(ctx context.Context, source storage.ModelSource, apiKey string) ([]storage.Model, error) {
	compiled, err := s.sourceProtocol(source)
	if err != nil {
		return nil, err
	}
	entries, err := s.discoverProtocolModels(ctx, compiled, sourceFetchBase(source), apiKey)
	if err != nil {
		return nil, err
	}
	models := make([]storage.Model, 0, len(entries))
	for _, entry := range entries {
		model := inferredModel(source, entry.ID, entry.ID)
		model.MaxTokens = entry.MaxTokens
		s.enrichModelFromCatalog(&model)
		models = append(models, model)
	}
	return models, nil
}

func (s *Server) discoverProtocolModels(ctx context.Context, compiled *protocol.Compiled, baseURL, apiKey string) ([]protocol.DiscoveredModel, error) {
	if err := s.validateOutbound(baseURL); err != nil {
		return nil, err
	}
	name, operation, err := selectModelDiscovery(compiled)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, modelFetchTimeout)
	defer cancel()
	models := []protocol.DiscoveredModel{}
	seenIDs, seenCursors := map[string]bool{}, map[string]bool{}
	limits := compiled.ResourceLimits()
	for range maxModelDiscoveryPages {
		response, err := s.protocolTransport.SendProtocolRequest(ctx, baseURL, apiKey, operation, nil, nil)
		if err != nil {
			return nil, err
		}
		body, err := protocol.ReadBoundedBody(response.Body, limits.BufferBytes)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
			// Provider bodies may echo credentials; keep them out of refresh logs.
			return nil, fmt.Errorf("model discovery failed: HTTP %d", response.StatusCode)
		}
		value, err := protocol.ParseValue(body)
		if err != nil {
			return nil, err
		}
		page, err := compiled.DecodeModelPage(ctx, name, value)
		if err != nil {
			return nil, err
		}
		if len(models)+len(page.Models) > limits.StateItems {
			return nil, fmt.Errorf("model discovery exceeded catalog item limit")
		}
		for _, entry := range page.Models {
			if seenIDs[entry.ID] {
				return nil, fmt.Errorf("model discovery returned a duplicate identity across pages")
			}
			seenIDs[entry.ID] = true
			models = append(models, entry)
		}
		if page.Next == "" {
			return models, nil
		}
		if seenCursors[page.Next] {
			return nil, fmt.Errorf("model discovery repeated a pagination cursor")
		}
		seenCursors[page.Next] = true
		if operation.Query == nil {
			operation.Query = map[string]string{}
		}
		operation.Query[operation.Models.CursorParameter] = page.Next
	}
	return nil, fmt.Errorf("model discovery exceeded pagination limit")
}

// --- model_refresh.go ---

const modelFetchTimeout = 30 * time.Second

// refreshSummary 汇总一次源刷新的结果：模型总数、新增/移除清单与逐 key 拉取结果
// （多 key 源的权限发现，供前端按 key 展示与 toast 提示）。
type refreshSummary struct {
	Count   int               `json:"count"`
	Added   []string          `json:"added"`
	Removed []string          `json:"removed"`
	Keys    []keyFetchOutcome `json:"keys,omitempty"`
}

// keyFetchOutcome 记录多 key 源中单个 key 的拉取结果。Index 对应该 key 在
// 源 key 列表（含停用项）中的下标，前端按行号对应。
type keyFetchOutcome struct {
	Index int    `json:"index"`
	Note  string `json:"note,omitempty"`
	Count int    `json:"count"`
	Error string `json:"error,omitempty"`
}

func (s *Server) refreshSourceByID(ctx context.Context, sourceID string) (refreshSummary, error) {
	summary := refreshSummary{Added: []string{}, Removed: []string{}}
	source, found, err := s.findSourceByID(ctx, sourceID)
	if err != nil {
		return summary, err
	}
	if !found {
		return summary, fmt.Errorf("model source %q not found", sourceID)
	}
	models := make([]storage.Model, 0)
	if !source.AutoFetchModels {
		for _, model := range source.ManualModels {
			if strings.TrimSpace(model.ID) == "" {
				continue
			}
			if model.Name == "" {
				model.Name = model.ID
			}
			// 手动模型走 manual 来源：刷新合并永不触碰/删除（用户数据不随上游变动丢失）。
			// 能力字段不做目录自动回填——手动模型是用户显式配置，布尔零值无法区分
			// 「未设置」与「显式 false」，自动覆盖会破坏用户意图（UI 提供单独的目录填充入口）。
			model.Origin = "manual"
			model.Enabled = true
			models = append(models, model)
		}
		// 手动集即权威:用户在源编辑里删除的手动模型随之从表中删除(空集
		// 合法——清空全部手动模型也必须落库生效,不再提前返回)。
		result, err := s.store.SyncManualSourceModels(ctx, source, models)
		if err == nil {
			err = s.refreshModelProtocolEvidence(ctx)
		}
		return refreshSummary{Count: len(models), Added: result.Added, Removed: result.Removed}, err
	}

	fetched, err := s.fetchSourceModelsByKey(ctx, source)
	summary.Keys = fetched.outcomes
	if err != nil {
		return summary, err
	}
	if len(fetched.models) == 0 {
		return summary, fmt.Errorf("source %q returned no models; kept existing data", source.Name)
	}
	result, err := s.store.CommitSourceRefresh(ctx, source, fetched.models, fetched.keyModels)
	if err != nil {
		return summary, err
	}
	if err := s.refreshModelProtocolEvidence(ctx); err != nil {
		return summary, err
	}
	summary.Count, summary.Added, summary.Removed = len(fetched.models), result.Added, result.Removed
	return summary, nil
}

type keyFetchJob struct {
	fetched []storage.Model
	err     error
}

type modelFetchResult struct {
	models    []storage.Model
	keyModels map[int][]string
	outcomes  []keyFetchOutcome
}

// keyFetchConcurrency bounds the upstream requests a single source refresh
// makes at once when it fetches the model list through every enabled key.
const keyFetchConcurrency = 8

func (s *Server) fetchSourceModelsByKey(ctx context.Context, source storage.ModelSource) (modelFetchResult, error) {
	result := modelFetchResult{keyModels: make(map[int][]string)}
	if len(source.APIKeys) == 0 {
		models, err := s.fetchModelsFromSource(ctx, source, source.APIKey)
		result.models = models
		return result, err
	}
	jobs := make(map[int]*keyFetchJob)
	var wg sync.WaitGroup
	// Every enabled key is fetched, at most keyFetchConcurrency at a time.
	semaphore := make(chan struct{}, keyFetchConcurrency)
	for index, entry := range source.APIKeys {
		if entry.Disabled || strings.TrimSpace(entry.Value) == "" {
			continue
		}
		job := &keyFetchJob{}
		jobs[index] = job
		wg.Add(1)
		go func() {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			job.fetched, job.err = s.fetchModelsFromSource(ctx, source, entry.Value)
		}()
	}
	wg.Wait()
	if len(jobs) == 0 {
		return result, fmt.Errorf("source %q has no enabled API keys", source.Name)
	}
	seen := make(map[string]bool)
	failed := 0
	for index, entry := range source.APIKeys {
		job, attempted := jobs[index]
		if !attempted {
			continue
		}
		outcome := keyFetchOutcome{Index: index, Note: entry.Note, Count: len(job.fetched)}
		if job.err != nil {
			failed++
			outcome.Error = job.err.Error()
		}
		result.outcomes = append(result.outcomes, outcome)
		ids := make([]string, 0, len(job.fetched))
		for _, model := range job.fetched {
			ids = append(ids, model.ID)
			if !seen[model.ID] {
				seen[model.ID] = true
				result.models = append(result.models, model)
			}
		}
		result.keyModels[index] = ids
	}
	if failed > 0 {
		return result, fmt.Errorf("%d/%d keys failed to fetch models; kept existing data", failed, len(jobs))
	}
	return result, nil
}

// enrichModelFromCatalog 用已有目录回填能力，目录更新在后台执行。
// 目录未命中时保持原值；上游已知的上下文容量由 Enrich 保留。
func (s *Server) enrichModelFromCatalog(model *storage.Model) {
	if s.catalog == nil || model == nil {
		return
	}
	s.catalog.triggerRefreshIfNeeded(false)
	s.catalog.Enrich(model)
}

// sourceFetchBase 解析模型列表拉取用的 base（方向5）：fetch_base_url 显式配置时
// 优先，否则与请求转发的 base_url 一致（现状）。各协议的路径拼接约定不变。
func sourceFetchBase(source storage.ModelSource) string {
	if base := strings.TrimSpace(source.FetchBaseURL); base != "" {
		return strings.TrimRight(base, "/")
	}
	return strings.TrimRight(source.BaseURL, "/")
}

func inferredModel(source storage.ModelSource, id, name string) storage.Model {
	if strings.TrimSpace(name) == "" {
		name = id
	}
	// 原则：API 返回了字段就解析（见各 fetch 函数对 maxTokens 等的赋值），
	// 没返回的才留空，由用户在模型缓存里手动填写——不再硬编码猜测（旧实现一律
	// 给 128000 会对 1M 上下文等新模型造成明显错误）。此处只设可靠的默认：
	// type 轻量推断（embedding/reranker/llm），MaxTokens/能力默认留空。
	return storage.Model{
		ID:           id,
		Name:         name,
		Platform:     source.Platform,
		Type:         inferModelType(id),
		MaxTokens:    0,
		ThinkingMode: "both",
		Available:    true,
	}
}

func inferModelType(modelID string) string {
	id := strings.ToLower(modelID)
	if strings.Contains(id, "embed") {
		return "embedding"
	}
	if strings.Contains(id, "rerank") {
		return "reranker"
	}
	return "llm"
}

func (s *Server) refreshModelProtocolEvidence(ctx context.Context) error {
	service, err := s.protocolService()
	if err != nil {
		return err
	}
	return s.refreshProtocolRuntime(ctx, service)
}

// --- source_protocol.go ---

func (s *Server) validateSourceProtocol(source *storage.ModelSource) error {
	platform := strings.TrimSpace(source.Platform)
	if platform == "" {
		source.Platform = ""
		source.AutoFetchModels = false
		return nil
	}
	if len(platform) >= len("custom:") && strings.EqualFold(platform[:len("custom:")], "custom:") {
		source.Platform = "custom:" + platform[len("custom:"):]
	} else {
		source.Platform = strings.ToLower(platform)
	}
	compiled, err := s.sourceProtocol(*source)
	if err != nil {
		return err
	}
	if source.AutoFetchModels {
		_, _, err = selectModelDiscovery(compiled)
	}
	return err
}

// saveSource installs a verified source contract once. Subsequent metadata
// edits preserve the operator's capabilities, operation and waiting policy.
func (s *Server) saveSource(ctx context.Context, source storage.ModelSource) error {
	return s.saveSourceChanges(ctx, storage.BoundSourceUpdate{Source: source})
}

func (s *Server) saveSourceChanges(ctx context.Context, update storage.BoundSourceUpdate) (err error) {
	source := update.Source
	defer func() {
		if err == nil {
			s.noteSourceSaved(source.ID, source.AutoFetchModels && source.Platform != "")
		}
	}()
	policies, bindings, generation, err := s.store.ConversionSnapshot(ctx)
	if err != nil {
		return err
	}
	binding := storage.ProtocolBinding{Kind: "source", SourceID: source.ID, Unbound: true}
	if source.Platform == "" {
		source.AutoFetchModels = false
	} else {
		compiled, err := s.sourceProtocol(source)
		if err != nil {
			return err
		}
		binding = makeProtocolBinding(binding.Key(), compiled)
		for _, current := range bindings {
			if current.Key() == binding.Key() && !current.Unbound && current.Binding.ProtocolID == compiled.Identity().DefinitionID {
				binding = current
				break
			}
		}
		if err := protocol.IssuesError(protocol.CheckBinding(binding.Binding, compiled)); err != nil {
			return err
		}
	}
	service, err := s.protocolService()
	if err != nil {
		return err
	}
	updates, err := s.prepareBindingUpdate(ctx, service.View(), policies, bindings, binding)
	if err != nil {
		return err
	}
	update.Source, update.Bindings = source, updates
	return s.store.SaveBoundSource(ctx, update, generation)
}

// --- source_service.go ---

func (s *Server) launchSourceRefresh(sourceID string) bool {
	j := s.sourceRefreshJobs()
	if !j.begin(sourceID) {
		return false
	}
	go j.run(j.ctx, sourceID)
	return true
}

func (s *Server) noteSourceSaved(sourceID string, autoFetch bool) {
	s.sourceRefreshJobs().noteSaved(sourceID, autoFetch)
}

func (s *Server) sourceRefreshStateOf(sourceID string) sourceRefreshState {
	return s.sourceRefreshJobs().state(sourceID)
}

func (s *Server) startSourceRefreshByID(ctx context.Context, sourceID string) (bool, bool, error) {
	_, found, err := s.findSourceByID(ctx, sourceID)
	if err != nil {
		return false, false, err
	}
	if !found {
		return false, false, fmt.Errorf("model source %q not found", sourceID)
	}
	started := s.launchSourceRefresh(sourceID)
	return started, !started, nil
}

func (s *Server) refreshSourceSync(ctx context.Context, sourceID string) (refreshSummary, error) {
	j := s.sourceRefreshJobs()
	if !j.begin(sourceID) {
		return refreshSummary{Added: []string{}, Removed: []string{}}, fmt.Errorf("model source %q is already refreshing or server is stopping", sourceID)
	}
	return j.run(ctx, sourceID)
}

// Lookup failures are not absence: callers preserving credentials must not
// overwrite an existing secret when persistence is temporarily unavailable.
func (s *Server) findSourceByID(ctx context.Context, id string) (storage.ModelSource, bool, error) {
	if s.store == nil || id == "" {
		return storage.ModelSource{}, false, nil
	}
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		return storage.ModelSource{}, false, err
	}
	for _, src := range sources {
		if src.ID == id {
			return src, true, nil
		}
	}
	return storage.ModelSource{}, false, nil
}

// HTTP and CLI deletion share persistence and runtime cleanup semantics.
func (s *Server) deleteSourceCascade(ctx context.Context, store *storage.Store, id string) error {
	if err := store.DeleteSource(ctx, id); err != nil {
		return err
	}
	s.sourceRefreshJobs().forget(id)
	s.logSystemEvent("warn", "model source deleted", map[string]any{"sourceId": id})
	s.scheduler.ForgetSource(id)
	s.invalidateRouteCache()
	return nil
}

func preserveSourceCredentials(item *storage.ModelSource, existing storage.ModelSource) {
	if strings.TrimSpace(item.APIKey) != "" {
		return
	}
	item.APIKey = existing.APIKey
	if len(item.APIKeys) == 0 {
		item.APIKeys = existing.APIKeys
	}
}

func (s *Server) validateSourceURLs(item storage.ModelSource) error {
	for _, raw := range []string{item.BaseURL, item.FetchBaseURL} {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		if err := s.validateOutbound(raw); err != nil {
			return fmt.Errorf("base url rejected: %w", err)
		}
	}
	return nil
}
