package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/agent"
	"github.com/elysia-api/backend/internal/outbound"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// --- agent_ask_tool.go ---

type askUserTool struct{}

func (t *askUserTool) Name() string          { return agent.ToolNameAskUser }
func (t *askUserTool) Description() string   { return "向用户提出一个需要选择的问题" }
func (t *askUserTool) Gated() bool           { return false }
func (t *askUserTool) PermissionKey() string { return "" }
func (t *askUserTool) Meta() agent.ToolMeta {
	return agent.ToolMeta{RiskLevel: "low"}
}

func (t *askUserTool) Definition() agent.FunctionDefinition {
	return agent.FunctionDefinition{
		Name:        agent.ToolNameAskUser,
		Description: "信息不足以继续、且有明确选项时，向用户提问并暂停本轮。用户作答后你会拿到 answer 继续。不要用它做开放式寒暄。",
		Parameters: objectSchema(map[string]any{
			"question":     map[string]any{"type": "string", "description": "要问用户的问题"},
			"options":      map[string]any{"type": "array", "description": "预设选项", "items": map[string]any{"type": "object", "properties": map[string]any{"label": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}}}},
			"allow_custom": map[string]any{"type": "boolean", "description": "是否允许用户输入选项之外的答案"},
		}),
	}
}

func (t *askUserTool) Execute(ctx context.Context, tctx agent.ToolContext, args json.RawMessage) agent.ToolResult {
	return agent.ToolResult{OK: false, Summary: "提问应由引擎暂停处理", Data: map[string]string{"error": "unhandled_question"}}
}

// parseAskQuestion 从工具参数解析提问。问题为空时返回 false。
func parseAskQuestion(call agent.FunctionCall) (agent.AskQuestion, bool) {
	var payload struct {
		Question    string            `json:"question"`
		Options     []agent.AskOption `json:"options"`
		AllowCustom bool              `json:"allow_custom"`
	}
	if err := sonic.ConfigStd.Unmarshal(call.Arguments, &payload); err != nil || payload.Question == "" {
		return agent.AskQuestion{}, false
	}
	return agent.AskQuestion{CallID: call.ID, Question: payload.Question, Options: payload.Options, AllowCustom: payload.AllowCustom}, true
}

// --- agent_code_tool.go ---

//go:embed all:_snapshot
var sourceSnapshotFS embed.FS

const sourceSnapshotRoot = "_snapshot"

// snapshotCompressed 是发布构建写入的快照文件后缀：源文件逐个 gzip，读取时解压。
const snapshotCompressed = ".gz"

// readSnapshotFile 读取快照里的一个仓库相对路径；未压缩的占位文件照常可读。
func readSnapshotFile(fsys fs.FS, name string) ([]byte, error) {
	compressed, err := fs.ReadFile(fsys, path.Join(sourceSnapshotRoot, name+snapshotCompressed))
	if errors.Is(err, fs.ErrNotExist) {
		return fs.ReadFile(fsys, path.Join(sourceSnapshotRoot, name))
	}
	if err != nil {
		return nil, err
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(reader)
}

// snapshotPlaceholderNotice 是快照未随构建打包时的提示(开发构建常态)。
const snapshotPlaceholderNotice = "本二进制未打包源码快照——快照由 scripts/build-standalone.mjs 在构建时同步;用该脚本重新构建后可查看"

// snapshotAvailable 判断快照是否包含实际内容(占位 README 不算)。
func snapshotAvailable() bool {
	entries, err := fs.ReadDir(sourceSnapshotFS, sourceSnapshotRoot)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return true
		}
		if entry.Name() != "README.md" {
			return true
		}
	}
	return false
}

// listSnapshotFiles 返回快照内的全部仓库相对路径,按字典序。
func listSnapshotFiles() ([]string, error) {
	var files []string
	err := fs.WalkDir(sourceSnapshotFS, sourceSnapshotRoot, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		files = append(files, strings.TrimSuffix(strings.TrimPrefix(p, sourceSnapshotRoot+"/"), snapshotCompressed))
		return nil
	})
	sort.Strings(files)
	return files, err
}

// ---- code ls ----

type codeListTool struct{ server *Server }

func (t *codeListTool) CLIEffect() string { return "" }

func (t *codeListTool) Description() string {
	return "列出随二进制打包的源码快照文件(仓库相对路径,可加路径前缀过滤;配合 grep/head 管道使用)。"
}

func (t *codeListTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	if !snapshotAvailable() {
		return CLIResult{OK: true, Summary: snapshotPlaceholderNotice, Data: map[string]any{"files": []string{}}}
	}
	var params struct {
		Prefix string `json:"prefix"`
	}
	if len(args) > 0 {
		_ = sonic.ConfigStd.Unmarshal(args, &params)
	}
	files, err := listSnapshotFiles()
	if err != nil {
		return CLIError("读取快照失败: "+err.Error(), "snapshot_failed")
	}
	prefix := strings.TrimSpace(params.Prefix)
	matched := make([]string, 0, len(files))
	for _, file := range files {
		if prefix == "" || strings.HasPrefix(file, prefix) {
			matched = append(matched, file)
		}
	}
	return CLIResult{OK: true,
		Summary: fmt.Sprintf("源码快照共 %d 个文件,匹配 %d 个(用 code read <路径> 查看)", len(files), len(matched)),
		Data:    map[string]any{"files": matched}}
}

// ---- code read ----

type codeReadTool struct{ server *Server }

func (t *codeReadTool) CLIEffect() string { return "" }

func (t *codeReadTool) Description() string {
	return "读取源码快照中的一个文件(仓库相对路径,如 backend/protocol/compiler.go 或 packages/webui/src/lib/protocol-v2.ts);" +
		"输出较长时配合 grep/head 管道截取。预置协议的 spec.json 与 mapping.json 在 backend/protocol/builtin/packages/ 各协议目录下；协议指南在 docs/ 下。"
}

func (t *codeReadTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	var params struct {
		Path string `json:"path"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	requested := strings.TrimSpace(params.Path)
	if requested == "" {
		return CLIError("path 必填(仓库相对路径,先用 code ls 浏览)", "missing_path")
	}
	cleaned := path.Clean(strings.TrimPrefix(strings.ReplaceAll(requested, "\\", "/"), "/"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return CLIError(fmt.Sprintf("非法路径 %q(须为仓库内相对路径)", requested), "invalid_path")
	}
	// 输入校验先于快照可用性:路径拒绝与环境状态无关。
	if !snapshotAvailable() {
		return CLIResult{OK: false, Summary: snapshotPlaceholderNotice, Data: map[string]any{"error": "snapshot_unavailable"}}
	}
	content, err := readSnapshotFile(sourceSnapshotFS, cleaned)
	if err != nil {
		// 未命中时给最接近的提示,减少模型来回试错。
		files, listErr := listSnapshotFiles()
		hint := ""
		if listErr == nil {
			base := path.Base(cleaned)
			for _, file := range files {
				if path.Base(file) == base || strings.Contains(file, cleaned) {
					if hint == "" {
						hint = file
					} else {
						hint = hint + ", " + file
					}
					if len(hint) > 200 {
						break
					}
				}
			}
		}
		message := fmt.Sprintf("快照中不存在 %q", requested)
		if hint != "" {
			message += ";相近路径: " + hint
		}
		return CLIError(message, "not_found")
	}
	lines := strings.Count(string(content), "\n") + 1
	return CLIResult{OK: true,
		Summary: fmt.Sprintf("%s(%d 行,%d 字节)", cleaned, lines, len(content)),
		Data:    map[string]any{"path": cleaned, "content": string(content)}}
}

// --- agent_ops_tools.go ---

const (
	agentToolListSources   = "list_sources"
	agentToolListGroups    = "list_model_groups"
	agentToolUsageStats    = "query_usage_stats"
	agentToolUsageTrend    = "query_usage_trend"
	agentToolUsageLogs     = "query_usage_logs"
	agentToolUsageDetail   = "get_usage_log_detail"
	agentToolSystemLogs    = "query_system_logs"
	agentToolCreateSource  = "create_model_source"
	agentToolUpdateSource  = "update_model_source"
	agentToolRefreshSource = "refresh_model_source"
	agentToolCreateGroup   = "create_model_group"
	agentToolUpdateGroup   = "update_model_group"
	agentToolOutbound      = "update_outbound_policy"
	// 删除类（门控 delete）与模型级管理。
	agentToolDeleteSource = "delete_model_source"
	agentToolDeleteGroup  = "delete_model_group"
	agentToolListModels   = "list_models"
	agentToolUpdateModel  = "update_model"
	agentToolDeleteModel  = "delete_model"
)

// sourceRefreshTimeout 是模型源拉取类 CLI 命令的语句级超时。
const sourceRefreshTimeout = 60 * time.Second

// toolStore 取存储并在不可用时返回统一的失败 CLIResult。
// 14 处工具 Execute 开头的样板由此收敛为一行守卫。
func toolStore(server *Server) (*storage.Store, CLIResult) {
	if server.store == nil {
		return nil, CLIError("存储不可用", "store_unavailable")
	}
	return server.store, CLIResult{}
}

// decodeCLIArgs 解析命令的 JSON 参数;失败时返回统一的「参数解析失败」
// CLIResult(ok=false),调用方直接透传。
func decodeCLIArgs(args json.RawMessage, target any) (CLIResult, bool) {
	if err := sonic.ConfigStd.Unmarshal(args, target); err != nil {
		return CLIError("参数解析失败", err.Error()), false
	}
	return CLIResult{}, true
}

// requireSource 按 id/名称查找模型源;未找到时返回统一的 not_found 失败结果。
func requireSource(ctx context.Context, store *storage.Store, ref string) (storage.ModelSource, CLIResult) {
	source, ok, err := findCLISource(ctx, store, ref)
	if err != nil {
		return storage.ModelSource{}, CLIError(err.Error(), "read_failed")
	}
	if !ok {
		return storage.ModelSource{}, CLIError(fmt.Sprintf("模型源 %q 不存在", ref), "not_found")
	}
	return source, CLIResult{}
}

// requireGroup 按 id/名称查找模型组;未找到时返回统一的 not_found 失败结果。
func requireGroup(ctx context.Context, store *storage.Store, ref string) (storage.ModelGroup, CLIResult) {
	group, ok, err := findCLIGroup(ctx, store, ref)
	if err != nil {
		return storage.ModelGroup{}, CLIError(err.Error(), "read_failed")
	}
	if !ok {
		return storage.ModelGroup{}, CLIError(fmt.Sprintf("模型组 %q 不存在", ref), "not_found")
	}
	return group, CLIResult{}
}

// ---- 时间窗与查找辅助 ----

// 用量查询的窗口与限额锚点。
const (
	usageDefaultDays       = 7
	usageMaxDays           = 366
	usageLogsDefaultLimit  = 20
	usageLogsMaxLimit      = 100
	systemLogsDefaultLimit = 30
	systemLogsMaxLimit     = 100
	maxUTCOffsetMinutes    = 840 // UsageDaily 允许的最大时区偏移
)

// usageQueryParams 是用量类工具共享的参数集：一次解码，时间窗与过滤器共用。
type usageQueryParams struct {
	Days       int    `json:"days"`
	From       string `json:"from"`
	To         string `json:"to"`
	ModelName  string `json:"modelName"`
	KeyName    string `json:"keyName"`
	GroupName  string `json:"groupName"`
	Status     string `json:"status"`
	StatusCode int    `json:"statusCode"`
	Limit      int    `json:"limit"`
}

func decodeUsageQueryArgs(args json.RawMessage) usageQueryParams {
	var params usageQueryParams
	if len(args) > 0 {
		_ = sonic.ConfigStd.Unmarshal(args, &params)
	}
	return params
}

// usageWindow 解析查询时间窗：days（默认 7、上限 366）或 from/to（RFC3339）。
func (p usageQueryParams) usageWindow() (from, to time.Time, err error) {
	to = time.Now()
	if strings.TrimSpace(p.To) != "" {
		parsed, perr := time.Parse(time.RFC3339, strings.TrimSpace(p.To))
		if perr != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("to 不是合法的 RFC3339 时间: %w", perr)
		}
		to = parsed
	}
	if strings.TrimSpace(p.From) != "" {
		parsed, perr := time.Parse(time.RFC3339, strings.TrimSpace(p.From))
		if perr != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("from 不是合法的 RFC3339 时间: %w", perr)
		}
		return parsed, to, nil
	}
	return to.AddDate(0, 0, -defaultInt(p.Days, usageDefaultDays, usageMaxDays)), to, nil
}

func (p usageQueryParams) usageQuery() (storage.UsageQuery, error) {
	from, to, err := p.usageWindow()
	if err != nil {
		return storage.UsageQuery{}, err
	}
	status := strings.ToLower(strings.TrimSpace(p.Status))
	if status != "success" && status != "failed" {
		status = ""
	}
	return storage.UsageQuery{
		From: from, To: to,
		ModelNames: compactQueryArray([]string{p.ModelName}),
		KeyNames:   compactQueryArray([]string{p.KeyName}),
		GroupNames: compactQueryArray([]string{p.GroupName}),
		Status:     status,
		StatusCode: p.StatusCode,
	}, nil
}

// clampInt 把 v 钳进 [min, max]（真区间钳制，如时区偏移）。
func clampInt(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// defaultInt 是「可选数值参数」语义：未传/非正（零值）取默认，超限钳到
// 上限，其余原样保留——用户明确给的小值（如 days=3、limit=5）不得抬升。
func defaultInt(v, def, max int) int {
	if v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

// agentLocalUTCOffset 本地时区偏移（分钟，钳制到 UsageDaily 允许范围）。
func agentLocalUTCOffset() int {
	_, seconds := time.Now().Zone()
	return clampInt(seconds/60, -maxUTCOffsetMinutes, maxUTCOffsetMinutes)
}

// findCLISource 按 id 或名称查找模型源。
func findCLISource(ctx context.Context, store *storage.Store, ref string) (storage.ModelSource, bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return storage.ModelSource{}, false, nil
	}
	sources, err := store.ListSources(ctx)
	if err != nil {
		return storage.ModelSource{}, false, err
	}
	for _, source := range sources {
		if source.ID == ref {
			return source, true, nil
		}
	}
	for _, source := range sources {
		if strings.EqualFold(source.Name, ref) {
			return source, true, nil
		}
	}
	return storage.ModelSource{}, false, nil
}

func findCLIGroup(ctx context.Context, store *storage.Store, ref string) (storage.ModelGroup, bool, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return storage.ModelGroup{}, false, nil
	}
	groups, err := store.ListGroups(ctx)
	if err != nil {
		return storage.ModelGroup{}, false, err
	}
	for _, group := range groups {
		if group.ID == ref || strings.EqualFold(group.Name, ref) {
			return group, true, nil
		}
	}
	return storage.ModelGroup{}, false, nil
}

// agentManualModels 把模型名列表组装为手动模型行（与手动源存储形态一致）。
func agentManualModels(source storage.ModelSource, names []string) []storage.Model {
	models := make([]storage.Model, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		models = append(models, storage.Model{
			ID: name, Name: name, SourceID: source.ID, SourceName: source.Name,
			BaseURL: source.BaseURL, Platform: source.Platform,
			Type: "llm", Enabled: true, Available: true, Origin: "manual",
		})
	}
	return models
}

// agentSourceView 源的安全视图（密钥脱敏）。
func agentSourceView(source storage.ModelSource, modelCount int) map[string]any {
	return map[string]any{
		"id": source.ID, "name": source.Name, "baseUrl": source.BaseURL,
		"platform": source.Platform, "protocols": source.EffectiveProtocols(),
		"protocolStrategy": source.EffectiveProtocolStrategy(),
		"fetchEndpoints":   source.FetchEndpoints,
		"enabled":          source.Enabled,
		"autoFetchModels":  source.AutoFetchModels,
		"keyStrategy":      source.KeyStrategy,
		"apiKeyMasked":     maskSecret(source.APIKey),
		"keyCount":         len(source.APIKeys),
		"modelCount":       modelCount,
	}
}

func countSourceModels(ctx context.Context, store *storage.Store) (map[string]int, error) {
	models, err := store.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(models))
	for _, model := range models {
		counts[model.SourceID]++
	}
	return counts, nil
}

// ---- list_sources ----

type listSourcesTool struct{ server *Server }

func (t *listSourcesTool) Name() string      { return agentToolListSources }
func (t *listSourcesTool) CLIEffect() string { return "" }

func (t *listSourcesTool) Description() string {
	return "列出全部模型源：平台、baseUrl、启停、自动拉取、密钥策略（脱敏）、模型数与最近拉取状态。不显示任何密钥明文。"
}

func (t *listSourcesTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	sources, err := store.ListSources(ctx)
	if err != nil {
		return CLIError("读取失败: "+err.Error(), "read_failed")
	}
	counts, err := countSourceModels(ctx, store)
	if err != nil {
		return CLIError(err.Error(), "read_failed")
	}
	items := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		view := agentSourceView(source, counts[source.ID])
		state := t.server.sourceRefreshStateOf(source.ID)
		if state.Refreshing {
			view["refreshing"] = true
		}
		if state.LastFinishedAt != "" {
			view["lastRefreshAt"] = state.LastFinishedAt
			view["lastRefreshCount"] = state.LastCount
			if state.LastError != "" {
				view["lastRefreshError"] = state.LastError
			}
		}
		items = append(items, view)
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("共 %d 个模型源", len(items)), Data: map[string]any{"sources": items}}
}

// ---- list_model_groups ----

type listGroupsTool struct{ server *Server }

func (t *listGroupsTool) Name() string      { return agentToolListGroups }
func (t *listGroupsTool) CLIEffect() string { return "" }

func (t *listGroupsTool) Description() string {
	return "列出全部模型组：名称、启停、策略、重试、并发/限额与成员（sourceId:modelId 引用，也可能只显示模型 id）。"
}

func (t *listGroupsTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	groups, err := store.ListGroups(ctx)
	if err != nil {
		return CLIError("读取失败: "+err.Error(), "read_failed")
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("共 %d 个模型组", len(groups)), Data: map[string]any{"groups": groups}}
}

// ---- query_usage_stats ----

type usageStatsTool struct{ server *Server }

func (t *usageStatsTool) Name() string      { return agentToolUsageStats }
func (t *usageStatsTool) CLIEffect() string { return "" }

func (t *usageStatsTool) Description() string {
	return "查询网关用量统计：请求量/成功失败/token 消耗/缓存命中/平均耗时汇总 + 按模型分布。" +
		"时间窗用 days（默认 7）或 from/to（RFC3339）；可按模型名、key 名、模型组过滤。"
}

func (t *usageStatsTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	params := decodeUsageQueryArgs(args)
	query, err := params.usageQuery()
	if err != nil {
		return CLIError(err.Error(), "invalid_args")
	}
	totals, err := store.UsageTotals(ctx, query)
	if err != nil {
		return CLIError("统计查询失败: "+err.Error(), "query_failed")
	}
	byModel, err := store.UsageByModel(ctx, query)
	if err != nil {
		return CLIError("模型分布查询失败: "+err.Error(), "query_failed")
	}
	requests, _ := totals["requests"].(int)
	summary := fmt.Sprintf("窗口内 %d 次请求", requests)
	return CLIResult{OK: true, Summary: summary, Data: map[string]any{
		"window": map[string]any{"from": query.From.Format(time.RFC3339), "to": query.To.Format(time.RFC3339)},
		"totals": totals, "byModel": byModel,
	}}
}

// ---- query_usage_trend ----

type usageTrendTool struct{ server *Server }

func (t *usageTrendTool) Name() string      { return agentToolUsageTrend }
func (t *usageTrendTool) CLIEffect() string { return "" }

func (t *usageTrendTool) Description() string {
	return "查询用量按日趋势（请求数/成功失败/token），适合生成趋势图表。窗口与过滤参数同 elysia usage stats。"
}

func (t *usageTrendTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	params := decodeUsageQueryArgs(args)
	query, err := params.usageQuery()
	if err != nil {
		return CLIError(err.Error(), "invalid_args")
	}
	buckets, err := store.UsageDaily(ctx, query, agentLocalUTCOffset())
	if err != nil {
		return CLIError("趋势查询失败: "+err.Error(), "query_failed")
	}
	// 直接给出图表 spec，模型侧可原样交给 ```chart 或自行组织。
	dates := make([]string, 0, len(buckets))
	requests := make([]int, 0, len(buckets))
	tokens := make([]int, 0, len(buckets))
	for _, bucket := range buckets {
		dates = append(dates, bucket.Date)
		requests = append(requests, bucket.Requests)
		tokens = append(tokens, bucket.Tokens)
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("%d 个自然日", len(buckets)), Data: map[string]any{
		"buckets": buckets,
		"chart": map[string]any{
			"type": "bar", "title": "每日请求量与 Token 消耗",
			"x": dates,
			"series": []map[string]any{
				{"name": "请求数", "data": requests},
				{"name": "Token", "data": tokens},
			},
		},
	}}
}

// ---- query_usage_logs ----

type usageLogsTool struct{ server *Server }

func (t *usageLogsTool) Name() string      { return agentToolUsageLogs }
func (t *usageLogsTool) CLIEffect() string { return "" }

func (t *usageLogsTool) Description() string {
	return "查询调用日志列表（新→旧）：状态码、错误与错误类别、模型、key、耗时、token。status=failed 只看失败请求；" +
		"需要深入某个请求时用 elysia usage log <requestId> 取捕获的请求/响应体。"
}

func (t *usageLogsTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	params := decodeUsageQueryArgs(args)
	query, err := params.usageQuery()
	if err != nil {
		return CLIError(err.Error(), "invalid_args")
	}
	query.Limit = defaultInt(params.Limit, usageLogsDefaultLimit, usageLogsMaxLimit)
	total, items, err := store.QueryUsageLogs(ctx, query)
	if err != nil {
		return CLIError("日志查询失败: "+err.Error(), "query_failed")
	}
	failed := 0
	for _, item := range items {
		if item.StatusCode < 200 || item.StatusCode >= 400 {
			failed++
		}
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("命中 %d 条（失败 %d），返回最新 %d 条", total, failed, len(items)), Data: map[string]any{
		"total": total, "items": items,
	}}
}

// ---- get_usage_log_detail ----

type usageLogDetailTool struct{ server *Server }

func (t *usageLogDetailTool) Name() string      { return agentToolUsageDetail }
func (t *usageLogDetailTool) CLIEffect() string { return "" }

func (t *usageLogDetailTool) Description() string {
	return "按 requestId 读取单条调用日志的完整记录：四段捕获体（入站/出站/上游响应/回给客户端的响应）、重试链、错误详情。" +
		"用于深入分析失败请求。"
}

func (t *usageLogDetailTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		RequestID string `json:"requestId"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	if strings.TrimSpace(params.RequestID) == "" {
		return CLIError("缺少 requestId", "missing_request_id")
	}
	raw, found, err := store.GetUsageRecordJSON(ctx, strings.TrimSpace(params.RequestID))
	if err != nil {
		return CLIError("读取失败: "+err.Error(), "read_failed")
	}
	if !found {
		return CLIError("记录不存在", "not_found")
	}
	var record map[string]any
	if err := sonic.ConfigStd.Unmarshal(raw, &record); err != nil {
		record = map[string]any{"raw": string(raw)}
	}
	return CLIResult{OK: true, Summary: "已读取 " + params.RequestID, Data: record}
}

// ---- query_system_logs ----

type systemLogsTool struct{ server *Server }

func (t *systemLogsTool) Name() string      { return agentToolSystemLogs }
func (t *systemLogsTool) CLIEffect() string { return "" }

func (t *systemLogsTool) Description() string {
	return "查询系统运行日志（info/warn/error 级别），排查网关自身问题时使用。"
}

func (t *systemLogsTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Level string `json:"level"`
		Limit int    `json:"limit"`
	}
	if len(args) > 0 {
		_ = sonic.ConfigStd.Unmarshal(args, &params)
	}
	switch strings.ToLower(strings.TrimSpace(params.Level)) {
	case "info", "warn", "error":
		params.Level = strings.ToLower(strings.TrimSpace(params.Level))
	default:
		params.Level = ""
	}
	params.Limit = defaultInt(params.Limit, systemLogsDefaultLimit, systemLogsMaxLimit)
	total, items, err := store.QuerySystemLogs(ctx, params.Limit, 0, params.Level)
	if err != nil {
		return CLIError("查询失败: "+err.Error(), "query_failed")
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("共 %d 条，返回 %d 条", total, len(items)), Data: map[string]any{"items": items}}
}

// ---- create_model_source（门控 save）----

type createSourceTool struct{ server *Server }

func (t *createSourceTool) Name() string      { return agentToolCreateSource }
func (t *createSourceTool) CLIEffect() string { return CLIEffectWrite }

func (t *createSourceTool) Description() string {
	return "创建模型源（受服务端权限与业务策略控制）。platform 使用 custom:<协议ID>，默认 custom:openai-chat-completions；" +
		"autoFetchModels=true 标记为自动源（模型列表仍需创建后运行 elysia source refresh 拉取，或用户在页面手动拉取）；" +
		"手动模型用手动列表或 manualModels。创建前先向用户确认 baseUrl、平台与密钥来源。"
}

func parseAgentSourceProtocols(raw json.RawMessage) ([]storage.SourceProtocol, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var objects []storage.SourceProtocol
	if err := sonic.ConfigStd.Unmarshal(raw, &objects); err == nil {
		return objects, nil
	}
	var specs []string
	if err := sonic.ConfigStd.Unmarshal(raw, &specs); err != nil {
		return nil, fmt.Errorf("protocols must be an array of strings or {platform, baseUrl} objects")
	}
	result := make([]storage.SourceProtocol, 0, len(specs))
	for _, spec := range specs {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		platform, baseURL, hasOverride := strings.Cut(spec, "=")
		entry := storage.SourceProtocol{Platform: strings.TrimSpace(platform)}
		if hasOverride {
			entry.BaseURL = strings.TrimSpace(baseURL)
		}
		result = append(result, entry)
	}
	return result, nil
}

func parseAgentFetchURLs(urls []string, defaultPlatform string) []storage.SourceFetchEndpoint {
	endpoints := make([]storage.SourceFetchEndpoint, 0, len(urls))
	for i, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		platform := defaultPlatform
		targetURL := raw
		if prefix, rest, hasSep := strings.Cut(raw, "="); hasSep && strings.HasPrefix(strings.ToLower(strings.TrimSpace(prefix)), "custom:") {
			platform = strings.TrimSpace(prefix)
			targetURL = strings.TrimSpace(rest)
		}
		endpoints = append(endpoints, storage.SourceFetchEndpoint{
			ID:       fmt.Sprintf("fetch-%d", i+1),
			Platform: platform,
			URL:      targetURL,
			Enabled:  true,
		})
	}
	return endpoints
}

func (t *createSourceTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Name             string                        `json:"name"`
		BaseURL          string                        `json:"baseUrl"`
		Platform         string                        `json:"platform"`
		Protocols        json.RawMessage               `json:"protocols"`
		ProtocolStrategy string                        `json:"protocolStrategy"`
		APIKey           string                        `json:"apiKey"`
		APIKeys          []storage.SourceAPIKey        `json:"apiKeys"`
		AutoFetchModels  *bool                         `json:"autoFetchModels"`
		ManualModels     []string                      `json:"manualModels"`
		FetchBaseURL     string                        `json:"fetchBaseUrl"`
		FetchURLs        []string                      `json:"fetchUrls"`
		FetchEndpoints   []storage.SourceFetchEndpoint `json:"fetchEndpoints"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	if strings.TrimSpace(params.Name) == "" || strings.TrimSpace(params.BaseURL) == "" {
		return CLIError("name 与 baseUrl 必填", "missing_fields")
	}
	protocols, err := parseAgentSourceProtocols(params.Protocols)
	if err != nil {
		return CLIError(err.Error(), "invalid_protocols")
	}
	platform := strings.TrimSpace(params.Platform)
	if len(protocols) == 0 && platform == "" {
		platform = "custom:" + protocol.PresetChatCompletionsID
	}
	item := storage.ModelSource{
		ID: slugID(params.Name), Name: strings.TrimSpace(params.Name),
		BaseURL: strings.TrimSpace(params.BaseURL), APIKey: params.APIKey,
		APIKeys: params.APIKeys, Platform: platform, Protocols: protocols,
		ProtocolStrategy: storage.SourceProtocolStrategy(strings.TrimSpace(params.ProtocolStrategy)),
		FetchEndpoints:   params.FetchEndpoints,
		Enabled:          true,
	}
	if existing, found, err := findCLISource(ctx, store, item.ID); err != nil {
		return CLIError(err.Error(), "read_failed")
	} else if found {
		return CLIResult{OK: false,
			Summary: fmt.Sprintf("已存在同名模型源 %q（id=%s），如需修改请用 elysia source update", existing.Name, existing.ID),
			Data:    map[string]any{"error": "duplicate_source", "id": existing.ID}}
	}
	if params.AutoFetchModels != nil {
		item.AutoFetchModels = *params.AutoFetchModels
	}
	if strings.TrimSpace(params.FetchBaseURL) != "" {
		item.FetchBaseURL = strings.TrimSpace(params.FetchBaseURL)
	}
	if len(item.FetchEndpoints) == 0 && len(params.FetchURLs) > 0 {
		item.Normalize()
		item.FetchEndpoints = parseAgentFetchURLs(params.FetchURLs, item.Platform)
	}
	if err := t.server.validateAgentSource(ctx, &item, nil); err != nil {
		return CLIError("校验失败: "+err.Error(), "validation_failed")
	}
	item.ManualModels = agentManualModels(item, params.ManualModels)
	if err := t.server.saveSourceChanges(ctx, storage.BoundSourceUpdate{Source: item, IsCreate: true, SyncManualModels: params.ManualModels != nil}); err != nil {
		if errors.Is(err, storage.ErrSourceExists) {
			return CLIError(err.Error(), "duplicate_source")
		}
		return CLIError("保存失败: "+err.Error(), "persist_failed")
	}
	created, failedRead := requireSource(ctx, store, item.ID)
	if created.ID == "" {
		return failedRead
	}
	if len(params.ManualModels) > 0 {
		err := t.server.refreshModelProtocolEvidence(ctx)
		if err != nil {
			return CLIResult{OK: true, Summary: "源已创建，但手动模型写入或协议验证失败: " + err.Error(), Data: map[string]any{"id": item.ID, "warning": err.Error()}}
		}
	}
	t.server.invalidateRouteCache()
	counts, err := countSourceModels(ctx, store)
	if err != nil {
		return CLIError(err.Error(), "read_failed")
	}
	return CLIResult{OK: true,
		Summary: fmt.Sprintf("模型源 %q 已创建（id=%s）", item.Name, item.ID),
		Data:    agentSourceView(created, counts[item.ID])}
}

// ---- update_model_source（门控 save）----

type updateSourceTool struct{ server *Server }

func (t *updateSourceTool) Name() string      { return agentToolUpdateSource }
func (t *updateSourceTool) CLIEffect() string { return CLIEffectWrite }

func (t *updateSourceTool) Description() string {
	return "修改已有模型源（受服务端权限与业务策略控制）：启停、改名、换 baseUrl/多协议/路由策略、更换 API key（留空=保留原 key）、" +
		"调整自动拉取、多拉取地址或手动模型列表。source 用源 id 或名称指定。"
}

func (t *updateSourceTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Source           string                         `json:"source"`
		Enabled          *bool                          `json:"enabled"`
		Name             string                         `json:"name"`
		BaseURL          string                         `json:"baseUrl"`
		Platform         string                         `json:"platform"`
		Protocols        json.RawMessage                `json:"protocols"`
		ProtocolStrategy string                         `json:"protocolStrategy"`
		APIKey           string                         `json:"apiKey"`
		APIKeys          []storage.SourceAPIKey         `json:"apiKeys"`
		AutoFetchModels  *bool                          `json:"autoFetchModels"`
		ManualModels     []string                       `json:"manualModels"`
		FetchURLs        []string                       `json:"fetchUrls"`
		FetchEndpoints   *[]storage.SourceFetchEndpoint `json:"fetchEndpoints"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	existing, missingSource := requireSource(ctx, store, params.Source)
	if existing.ID == "" {
		return missingSource
	}
	item := existing
	if params.Enabled != nil {
		item.Enabled = *params.Enabled
	}
	if strings.TrimSpace(params.Name) != "" {
		item.Name = strings.TrimSpace(params.Name)
	}
	if strings.TrimSpace(params.BaseURL) != "" {
		item.BaseURL = strings.TrimSpace(params.BaseURL)
	}
	if len(params.Protocols) > 0 && string(params.Protocols) != "null" {
		protocols, err := parseAgentSourceProtocols(params.Protocols)
		if err != nil {
			return CLIError(err.Error(), "invalid_protocols")
		}
		item.Protocols = protocols
		item.Platform = ""
	} else if strings.TrimSpace(params.Platform) != "" {
		item.Platform = strings.TrimSpace(params.Platform)
		item.Protocols = []storage.SourceProtocol{{Platform: item.Platform}}
	}
	if strings.TrimSpace(params.ProtocolStrategy) != "" {
		item.ProtocolStrategy = storage.SourceProtocolStrategy(strings.TrimSpace(params.ProtocolStrategy))
	}
	if len(params.APIKeys) > 0 {
		item.APIKeys = params.APIKeys
	}
	if strings.TrimSpace(params.APIKey) != "" {
		item.APIKey = params.APIKey
	}
	if params.AutoFetchModels != nil {
		item.AutoFetchModels = *params.AutoFetchModels
	}
	if params.FetchEndpoints != nil {
		item.FetchEndpoints = *params.FetchEndpoints
	} else if params.FetchURLs != nil {
		item.Normalize()
		item.FetchEndpoints = parseAgentFetchURLs(params.FetchURLs, item.Platform)
	}
	if err := t.server.validateAgentSource(ctx, &item, &existing); err != nil {
		return CLIError("校验失败: "+err.Error(), "validation_failed")
	}
	if params.ManualModels != nil {
		item.ManualModels = agentManualModels(item, params.ManualModels)
	}
	if err := t.server.saveSourceChanges(ctx, storage.BoundSourceUpdate{Source: item, SyncManualModels: params.ManualModels != nil}); err != nil {
		return CLIError("保存失败: "+err.Error(), "persist_failed")
	}
	if params.ManualModels != nil {
		err := t.server.refreshModelProtocolEvidence(ctx)
		if err != nil {
			return CLIResult{OK: true, Summary: "源已更新，但手动模型写入或协议验证失败: " + err.Error(), Data: map[string]any{"warning": err.Error()}}
		}
	}
	t.server.invalidateRouteCache()
	updated, failedRead := requireSource(ctx, store, item.ID)
	if updated.ID == "" {
		return failedRead
	}
	counts, err := countSourceModels(ctx, store)
	if err != nil {
		return CLIError(err.Error(), "read_failed")
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("模型源 %q 已更新", updated.Name), Data: agentSourceView(updated, counts[updated.ID])}
}

// validateAgentSource 源写入的统一校验（与管理端点同套）：
// 自定义协议校验 + baseUrl 出站 SSRF 校验。
func (s *Server) validateAgentSource(ctx context.Context, item *storage.ModelSource, existing *storage.ModelSource) error {
	if item.ID == "" {
		return fmt.Errorf("源 id 为空")
	}
	if err := s.validateSourceProtocol(item); err != nil {
		return err
	}
	if strings.TrimSpace(item.BaseURL) == "" {
		return fmt.Errorf("baseUrl is required")
	}
	if err := s.validateSourceURLs(*item); err != nil {
		return err
	}
	if existing != nil {
		preserveSourceCredentials(item, *existing)
	}
	return nil
}

// ---- refresh_model_source（门控 live_test）----

type refreshSourceTool struct{ server *Server }

func (t *refreshSourceTool) Name() string      { return agentToolRefreshSource }
func (t *refreshSourceTool) CLIEffect() string { return CLIEffectOutbound }
func (t *refreshSourceTool) CLIMeta() CLICommandMeta {
	return CLICommandMeta{Timeout: sourceRefreshTimeout}
}

func (t *refreshSourceTool) Description() string {
	return "从上游拉取某模型源的模型列表（受服务端权限与业务策略控制，真实出站请求）。手动源则会同步手动模型列表。" +
		"新建自动拉取源后用它（elysia source refresh）取回模型。上游返回空列表时刷新会报错并保留现有缓存；这不证明从未刷新，也不能单独确定上游为空的原因。"
}

func (t *refreshSourceTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Source string `json:"source"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	source, missingSource := requireSource(ctx, store, params.Source)
	if source.ID == "" {
		return missingSource
	}
	summary, err := t.server.refreshSourceSync(ctx, source.ID)
	t.server.invalidateRouteCache()
	if err != nil {
		return CLIResult{OK: false, Summary: "拉取失败: " + err.Error(), Data: map[string]any{"error": err.Error(), "summary": summary}}
	}
	msg := fmt.Sprintf("拉取完成，共 %d 个模型", summary.Count)
	if len(summary.Warnings) > 0 {
		msg = fmt.Sprintf("拉取部分完成，共 %d 个模型（告警：%s）", summary.Count, strings.Join(summary.Warnings, "；"))
	}
	return CLIResult{OK: true, Summary: msg, Data: summary}
}

// ---- delete_model_source（门控 delete）----

type deleteSourceTool struct{ server *Server }

func (t *deleteSourceTool) Name() string { return agentToolDeleteSource }
func (t *deleteSourceTool) CLIEffect() string {
	return CLIEffectDelete
}

func (t *deleteSourceTool) Description() string {
	return "删除模型源（受服务端权限与业务策略控制，不可逆）：源下全部模型与组内成员引用一并级联删除。source 用源 id 或名称指定。" +
		"删除前先向用户核对对象与影响面（模型数、受影响的组）。"
}

func (t *deleteSourceTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Source string `json:"source"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	source, missingSource := requireSource(ctx, store, params.Source)
	if source.ID == "" {
		return missingSource
	}
	modelCount, affectedGroups := agentSourceUsage(ctx, store, source.ID)
	if err := t.server.deleteSourceCascade(ctx, store, source.ID); err != nil {
		return CLIError("删除失败: "+err.Error(), "persist_failed")
	}
	summary := fmt.Sprintf("模型源 %q 已删除，级联移除 %d 个模型", source.Name, modelCount)
	if len(affectedGroups) > 0 {
		summary += fmt.Sprintf("，并从 %d 个模型组移除成员引用: %s", len(affectedGroups), strings.Join(affectedGroups, "、"))
	}
	return CLIResult{OK: true, Summary: summary,
		Data: map[string]any{"id": source.ID, "name": source.Name, "removedModels": modelCount, "affectedGroups": affectedGroups}}
}

// agentSourceUsage 统计源的使用面：模型数与引用了该源成员的组名清单
// （删除前的级联影响预告）。
func agentSourceUsage(ctx context.Context, store *storage.Store, sourceID string) (int, []string) {
	models, err := store.ListModelsFiltered(ctx, storage.ModelListFilter{SourceID: sourceID})
	if err != nil {
		return 0, nil
	}
	modelIDs := make(map[string]bool, len(models))
	for _, model := range models {
		modelIDs[model.ID] = true
	}
	groups, err := store.ListGroups(ctx)
	if err != nil {
		return len(models), nil
	}
	affected := []string{}
	for _, group := range groups {
		usesSource := false
		for _, ref := range group.Models {
			// 成员引用是 sourceId:modelId 复合键或裸模型 id。
			if strings.HasPrefix(ref, sourceID+":") {
				usesSource = true
				break
			}
			if id := ref; !strings.Contains(ref, ":") && modelIDs[id] {
				usesSource = true
				break
			}
		}
		if usesSource {
			affected = append(affected, group.Name)
		}
	}
	return len(models), affected
}

// ---- create_model_group（门控 save）----

type createGroupTool struct{ server *Server }

func (t *createGroupTool) Name() string      { return agentToolCreateGroup }
func (t *createGroupTool) CLIEffect() string { return CLIEffectWrite }

func (t *createGroupTool) Description() string {
	return "创建模型组（受服务端权限与业务策略控制）：模型引用列表（sourceId:modelId 或模型名）、调度策略、重试。" +
		"名称需唯一；创建前先用 elysia model ls 确认成员引用，再用 elysia group ls 核对重名。"
}

func (t *createGroupTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Name                  string   `json:"name"`
		Models                []string `json:"models"`
		Strategy              string   `json:"strategy"`
		MaxRetries            int      `json:"maxRetries"`
		Enabled               *bool    `json:"enabled"`
		MaxConcurrency        int      `json:"maxConcurrency"`
		DailyLimitMaxRequests int      `json:"dailyLimitMaxRequests"`
		DailyLimitMaxTokens   int      `json:"dailyLimitMaxTokens"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	if strings.TrimSpace(params.Name) == "" {
		return CLIError("name 必填", "missing_name")
	}
	group := storage.ModelGroup{
		ID: slugID(params.Name), Name: strings.TrimSpace(params.Name), Enabled: true,
		Models: params.Models, Strategy: strings.TrimSpace(params.Strategy),
		MaxRetries: params.MaxRetries, MaxConcurrency: params.MaxConcurrency,
		DailyLimitMaxRequests: params.DailyLimitMaxRequests, DailyLimitMaxTokens: params.DailyLimitMaxTokens,
	}
	if params.Enabled != nil {
		group.Enabled = *params.Enabled
	}
	if err := store.CreateGroup(ctx, group); err != nil {
		if errors.Is(err, storage.ErrGroupExists) {
			return CLIError(err.Error(), "duplicate_group")
		}
		return CLIError("创建失败: "+err.Error(), "persist_failed")
	}
	t.server.invalidateRouteCache()
	return CLIResult{OK: true, Summary: fmt.Sprintf("模型组 %q 已创建（%d 个成员）", group.Name, len(group.Models)), Data: map[string]any{"id": group.ID, "name": group.Name, "models": group.Models}}
}

// ---- update_model_group（门控 save）----

type updateGroupTool struct{ server *Server }

func (t *updateGroupTool) Name() string      { return agentToolUpdateGroup }
func (t *updateGroupTool) CLIEffect() string { return CLIEffectWrite }

func (t *updateGroupTool) Description() string {
	return "修改已有模型组（受服务端权限与业务策略控制）：改名、启停、策略、重试、并发/限额、成员增删。group 用组名或 id 指定。" +
		"改名注意：组名是客户端调用的模型名，改名后客户端调用名随之变化；引用旧组名的 API Key 授权（allowedGroups）不会自动迁移，改名前先向用户确认影响。"
}

// updateGroupParams 是 update_model_group 的参数集（成员增删 + 字段补丁）。
type updateGroupParams struct {
	Group                 string   `json:"group"`
	Name                  string   `json:"name"`
	AddModels             []string `json:"addModels"`
	RemoveModels          []string `json:"removeModels"`
	Enabled               *bool    `json:"enabled"`
	Strategy              string   `json:"strategy"`
	MaxRetries            *int     `json:"maxRetries"`
	MaxConcurrency        *int     `json:"maxConcurrency"`
	DailyLimitMaxRequests *int     `json:"dailyLimitMaxRequests"`
	DailyLimitMaxTokens   *int     `json:"dailyLimitMaxTokens"`
}

func (t *updateGroupTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params updateGroupParams
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	group, missingGroup := requireGroup(ctx, store, params.Group)
	if group.ID == "" {
		return missingGroup
	}
	// 成员增删走原子接口；其余字段整体覆盖。各步分别提交，中途失败时
	// 已生效的改动也要让路由缓存失效。
	defer t.server.invalidateRouteCache()
	if len(params.RemoveModels) > 0 {
		if _, err := store.RemoveGroupMembers(ctx, group.ID, params.RemoveModels); err != nil {
			return CLIError("移除成员失败: "+err.Error(), "members_update_failed")
		}
	}
	if len(params.AddModels) > 0 {
		if _, err := store.AddGroupMembers(ctx, group.ID, params.AddModels); err != nil {
			return CLIError("添加成员失败: "+err.Error(), "members_update_failed")
		}
	}
	if applyGroupPatch(&group, params) {
		// 成员以当前库内状态为准，避免用陈旧引用整体覆盖。
		fresh, failedRead := requireGroup(ctx, store, group.ID)
		if fresh.ID == "" {
			return failedRead
		}
		group.Models = fresh.Models
		if err := store.UpsertGroup(ctx, group); err != nil {
			return CLIError("保存失败: "+err.Error(), "persist_failed")
		}
	}
	updated, failedRead := requireGroup(ctx, store, group.ID)
	if updated.ID == "" {
		return failedRead
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("模型组 %q 已更新（%d 个成员）", updated.Name, len(updated.Models)), Data: updated}
}

// applyGroupPatch 把参数里的字段补丁应用到组上，报告是否有任何字段变化。
func applyGroupPatch(group *storage.ModelGroup, params updateGroupParams) bool {
	fieldsChanged := false
	applyBool := func(patch *bool, target *bool) {
		if patch != nil {
			*target = *patch
			fieldsChanged = true
		}
	}
	applyInt := func(patch *int, target *int) {
		if patch != nil {
			*target = *patch
			fieldsChanged = true
		}
	}
	applyBool(params.Enabled, &group.Enabled)
	if trimmed := strings.TrimSpace(params.Name); trimmed != "" {
		if trimmed != group.Name {
			group.Name = trimmed
			fieldsChanged = true
		}
	}
	if trimmed := strings.TrimSpace(params.Strategy); trimmed != "" {
		group.Strategy = trimmed
		fieldsChanged = true
	}
	applyInt(params.MaxRetries, &group.MaxRetries)
	applyInt(params.MaxConcurrency, &group.MaxConcurrency)
	applyInt(params.DailyLimitMaxRequests, &group.DailyLimitMaxRequests)
	applyInt(params.DailyLimitMaxTokens, &group.DailyLimitMaxTokens)
	return fieldsChanged
}

// ---- delete_model_group（门控 delete）----

type deleteGroupTool struct{ server *Server }

func (t *deleteGroupTool) Name() string { return agentToolDeleteGroup }
func (t *deleteGroupTool) CLIEffect() string {
	return CLIEffectDelete
}

func (t *deleteGroupTool) Description() string {
	return "删除模型组（受服务端权限与业务策略控制，不可逆）：客户端将无法再按该组名调用。" +
		"若某些 API Key 只授权了这一个组，会随删除级联禁用（名单在结果里返回）。group 用组名或 id 指定。"
}

func (t *deleteGroupTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Group string `json:"group"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	group, missingGroup := requireGroup(ctx, store, params.Group)
	if group.ID == "" {
		return missingGroup
	}
	disabledTokens, err := t.server.deleteGroupCascade(ctx, store, group.ID)
	if err != nil {
		return CLIError("删除失败: "+err.Error(), "persist_failed")
	}
	summary := fmt.Sprintf("模型组 %q 已删除（%d 个成员）", group.Name, len(group.Models))
	if len(disabledTokens) > 0 {
		summary += fmt.Sprintf("；%d 个仅授权该组的 API Key 已级联禁用: %s", len(disabledTokens), strings.Join(disabledTokens, "、"))
	}
	return CLIResult{OK: true, Summary: summary,
		Data: map[string]any{"id": group.ID, "name": group.Name, "disabledTokens": disabledTokens}}
}

// ---- 模型级管理：list_models / update_model / delete_model ----

// agentModelView 模型的安全视图：剔除 api key 与 baseUrl 冗余快照。
func agentModelView(model storage.Model) map[string]any {
	return map[string]any{
		"id": model.ID, "name": model.Name, "sourceId": model.SourceID, "sourceName": model.SourceName,
		"platform": model.Platform, "type": model.Type, "maxTokens": model.MaxTokens,
		"visionCapable": model.VisionCapable, "toolsCapable": model.ToolsCapable,
		"structuredOutput": model.StructuredOutput, "thinkingMode": model.ThinkingMode,
		"available": model.Available, "enabled": model.Enabled,
		"origin": model.Origin, "capabilitySource": model.CapabilitySource,
	}
}

type listModelsTool struct{ server *Server }

func (t *listModelsTool) Name() string { return agentToolListModels }
func (t *listModelsTool) CLIEffect() string {
	return ""
}

func (t *listModelsTool) Description() string {
	return "查询网关本地缓存的模型清单，不代表上游实时状态（默认全部源）。source 传源 id 或名称可按源过滤；search 按名称模糊匹配。" +
		"建模型组前用它确认可用的模型 id。只给前 limit 条（默认 50、上限 200），总量在 summary 里。" +
		"空列表不能单独证明未刷新：先检查 source/search 查询条件与 elysia source ls 返回的源状态；需要实时信息时再 elysia source refresh --source <源>，随后重新查询。"
}

func (t *listModelsTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Source string `json:"source"`
		Search string `json:"search"`
		Limit  int    `json:"limit"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	filter := storage.ModelListFilter{Search: strings.TrimSpace(params.Search)}
	if strings.TrimSpace(params.Source) != "" {
		source, failedRead := requireSource(ctx, store, params.Source)
		if source.ID == "" {
			return failedRead
		}
		filter.SourceID = source.ID
	}
	models, err := store.ListModelsFiltered(ctx, filter)
	if err != nil {
		return CLIError("查询失败: "+err.Error(), "list_failed")
	}
	limit := defaultInt(params.Limit, agentModelsDefaultLimit, agentModelsMaxLimit)
	views := make([]map[string]any, 0, min(limit, len(models)))
	for _, model := range models {
		if len(views) >= limit {
			break
		}
		views = append(views, agentModelView(model))
	}
	summary := fmt.Sprintf("共 %d 个模型，返回 %d 个", len(models), len(views))
	if filter.SourceID != "" {
		summary += "（已按源过滤）"
	}
	// 空清单 + 指定了源：本地缓存没有该源模型——给模型可行动的指引，
	// 否则「共 0 个」容易被读成「读不到模型清单」。
	if len(models) == 0 && filter.SourceID != "" {
		summary += "。当前条件下本地缓存清单为空，不能单独判断未刷新；先检查查询条件与 elysia source ls 返回的源状态，需要实时信息时再 elysia source refresh --source <源>（受权限策略控制），随后重新查询"
	}
	return CLIResult{OK: true, Summary: summary, Data: map[string]any{"items": views}}
}

// 模型清单查询的返回条数锚点。
const (
	agentModelsDefaultLimit = 50
	agentModelsMaxLimit     = 200
)

// ---- update_model（门控 save）----

type updateModelTool struct{ server *Server }

func (t *updateModelTool) Name() string      { return agentToolUpdateModel }
func (t *updateModelTool) CLIEffect() string { return CLIEffectWrite }

func (t *updateModelTool) Description() string {
	return "修改单个模型（受服务端权限与业务策略控制）：启停、改名、类型、maxTokens、能力标记（视觉/工具/结构化）、思考模式。" +
		"能力字段被修改后刷新不再覆盖（capability_source=manual）。source 用源 id 或名称，model 是模型 id（先 elysia model ls 查）。"
}

func (t *updateModelTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Source           string  `json:"source"`
		Model            string  `json:"model"`
		Name             *string `json:"name"`
		Type             *string `json:"type"`
		MaxTokens        *int    `json:"maxTokens"`
		VisionCapable    *bool   `json:"visionCapable"`
		ToolsCapable     *bool   `json:"toolsCapable"`
		StructuredOutput *bool   `json:"structuredOutput"`
		ThinkingMode     *string `json:"thinkingMode"`
		Enabled          *bool   `json:"enabled"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	source, missingSource := requireSource(ctx, store, params.Source)
	if source.ID == "" {
		return missingSource
	}
	modelID := strings.TrimSpace(params.Model)
	if modelID == "" {
		return CLIError("model 必填", "missing_model")
	}
	if params.ThinkingMode != nil && strings.TrimSpace(*params.ThinkingMode) == "" {
		return CLIError("thinkingMode 不能为空串", "invalid_thinking_mode")
	}
	if params.ToolsCapable != nil && *params.ToolsCapable {
		// 工具能力必须经实证启用（verify-tools 探针），禁止手工置真绕过。
		return CLIError("toolsCapable 不允许直接设为 true：请在 WebUI 的模型选择器使用「验证并启用工具调用」", "tools_requires_verification")
	}
	patch := storage.ModelPatch{
		Name: params.Name, Type: params.Type, MaxTokens: params.MaxTokens,
		VisionCapable: params.VisionCapable, ToolsCapable: params.ToolsCapable,
		StructuredOutput: params.StructuredOutput, ThinkingMode: params.ThinkingMode,
		Enabled: params.Enabled,
	}
	updated, err := store.UpdateModel(ctx, modelID, source.ID, patch)
	if err != nil {
		return CLIError("保存失败: "+err.Error(), "persist_failed")
	}
	if !updated {
		return CLIError(fmt.Sprintf("模型 %q 不在源 %q 下", modelID, source.Name), "not_found")
	}
	t.server.invalidateRouteCache()
	models, _ := store.ListModelsFiltered(ctx, storage.ModelListFilter{SourceID: source.ID, Search: modelID})
	data := map[string]any{"source": source.Name, "model": modelID}
	for _, model := range models {
		if model.ID == modelID {
			data = agentModelView(model)
			break
		}
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("模型 %q（源 %q）已更新", modelID, source.Name), Data: data}
}

// ---- delete_model（门控 delete）----

type deleteModelTool struct{ server *Server }

func (t *deleteModelTool) Name() string      { return agentToolDeleteModel }
func (t *deleteModelTool) CLIEffect() string { return CLIEffectDelete }

func (t *deleteModelTool) Description() string {
	return "删除单个模型（受服务端权限与业务策略控制，不可逆）：组内引用一并清理。自动拉取的模型下次刷新可能重新出现；" +
		"想临时下线优先用 elysia model set --source <源> --model <模型id> --enabled=false。source 用源 id 或名称，model 是模型 id。"
}

func (t *deleteModelTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Source string `json:"source"`
		Model  string `json:"model"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	source, missingSource := requireSource(ctx, store, params.Source)
	if source.ID == "" {
		return missingSource
	}
	modelID := strings.TrimSpace(params.Model)
	deleted, err := store.DeleteModel(ctx, modelID, source.ID)
	if err != nil {
		return CLIError("删除失败: "+err.Error(), "persist_failed")
	}
	if !deleted {
		return CLIError(fmt.Sprintf("模型 %q 不在源 %q 下", modelID, source.Name), "not_found")
	}
	t.server.invalidateRouteCache()
	return CLIResult{OK: true, Summary: fmt.Sprintf("模型 %q 已从源 %q 删除", modelID, source.Name)}
}

// ---- update_outbound_policy（门控 save）----

// outboundPolicyTool 维护出站禁止 IP 段列表（SSRF 防护策略）。典型场景：
// 上游是用户本机/内网服务（如 127.0.0.1 的本地网关）被默认禁止段拦截时，
// 先核实目标和授权，再说明策略变更及影响。省略 ranges 时仅查询当前策略。
type outboundPolicyTool struct{ server *Server }

func (t *outboundPolicyTool) Name() string      { return agentToolOutbound }
func (t *outboundPolicyTool) CLIEffect() string { return CLIEffectWrite }

func (t *outboundPolicyTool) Description() string {
	return "查询或整体替换出站禁止 IP 段列表（SSRF 防护）。不传参数 = 只读返回当前列表与预置默认；" +
		"ranges = 整体替换（CIDR 数组，空数组 = 全放行）；resetDefault = 恢复预置默认。" +
		"上游是本机/内网地址（如 127.0.0.1）被 \"refused to dial denied IP\" 拦截时，" +
		"先核实目标地址、服务归属及用户授权，再说明拟变更的具体 CIDR、影响范围和风险；不要仅因请求被拦截就放宽策略。保留无关禁止段，按授权决定是否修改。"
}

func (t *outboundPolicyTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	var params struct {
		Ranges       []string `json:"ranges"`
		ResetDefault bool     `json:"resetDefault"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}

	var ranges []string
	view := func(summary string) CLIResult {
		return CLIResult{OK: true, Summary: summary, Data: map[string]any{
			"deniedIpRanges":        t.server.config.GetOutboundConfig().DeniedIPRanges,
			"defaultDeniedIpRanges": outbound.DefaultDeniedIPRanges,
		}}
	}

	if params.ResetDefault {
		ranges = append([]string(nil), outbound.DefaultDeniedIPRanges...)
	} else if params.Ranges == nil {
		// 只读查询，不落盘。
		return view("当前出站禁止段如下（未修改）")
	} else {
		cleaned := make([]string, 0, len(params.Ranges))
		for _, entry := range params.Ranges {
			trimmed := strings.TrimSpace(entry)
			if trimmed == "" {
				continue
			}
			if _, _, err := net.ParseCIDR(trimmed); err != nil {
				return CLIResult{OK: false, Summary: fmt.Sprintf("非法 CIDR: %q", trimmed), Data: map[string]any{"error": "invalid_cidr", "entry": trimmed}}
			}
			cleaned = append(cleaned, trimmed)
		}
		ranges = cleaned
	}
	if _, err := t.server.updateRuntimeConfig(runtimeConfigPayload{Outbound: &outboundConfigPayload{DeniedIPRanges: ranges}}); err != nil {
		return CLIError("Could not persist outbound policy: "+err.Error(), "persist_failed")
	}

	if params.ResetDefault {
		return view("出站禁止段已恢复预置默认")
	}
	return view(fmt.Sprintf("出站禁止段已更新（%d 段）", len(t.server.config.GetOutboundConfig().DeniedIPRanges)))
}

// outboundPolicyViewTool 是 outbound get 的只读形态：同一个 outboundPolicyTool
// 在无参时本就只读，但它是读写合一的门控工具（CLI 探针按工具整体判权限），
// 纯查询没有理由触发审批或被计划模式拦截。
type outboundPolicyViewTool struct{ server *Server }

func (t *outboundPolicyViewTool) Name() string { return agentToolOutbound }
func (t *outboundPolicyViewTool) CLIEffect() string {
	return ""
}

func (t *outboundPolicyViewTool) Description() string {
	return "查看出站禁止 IP 段列表与预置默认（只读，不修改）。"
}

func (t *outboundPolicyViewTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	return (&outboundPolicyTool{server: t.server}).Execute(ctx, tctx, json.RawMessage("{}"))
}

// --- agent_plan_tool.go ---

type updatePlanTool struct{}

func (t *updatePlanTool) Name() string { return agent.ToolNameUpdatePlan }
func (t *updatePlanTool) Description() string {
	return "更新工作方案清单（侧边栏实时展示）"
}
func (t *updatePlanTool) Gated() bool           { return false }
func (t *updatePlanTool) PermissionKey() string { return "" }
func (t *updatePlanTool) Meta() agent.ToolMeta {
	return agent.ToolMeta{RiskLevel: "low", PreviewDirection: agent.ClampHead}
}

func (t *updatePlanTool) Definition() agent.FunctionDefinition {
	return agent.FunctionDefinition{
		Name: agent.ToolNameUpdatePlan,
		Description: "更新工作方案（analysis 摘要与步骤清单都是整体替换）。方案分两部分：" +
			"analysis 归纳已完成探索/查询/测试得到的结论与关键约束（不是步骤，执行中发现新结论就更新它）；" +
			"plan 只列**尚未执行**的动作步骤（动宾短语、到对象、关键参数），把已完成的查询/分析列为步骤是错误用法。" +
			"执行推进时把完成步骤标 done，新增发现只调整剩余步骤与 analysis。通常 3-7 条。",
		Parameters: objectSchema(map[string]any{
			"analysis": map[string]any{"type": "string", "description": "分析摘要：已做工作的结论归纳与约束（1-5 句话）"},
			"plan": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title":  map[string]any{"type": "string", "description": "步骤标题（简短动宾短语）"},
						"status": map[string]any{"type": "string", "enum": []string{"pending", "in_progress", "done"}},
					},
					"required": []string{"title", "status"},
				},
				"description": "待执行步骤列表（整体替换；已完成步骤标 done 保留）",
			},
			"ready_for_approval": map[string]any{"type": "boolean", "description": "方案已定稿、等待用户确认时置 true（仅计划模式）。定稿要求：analysis 已归纳结论，plan 全部为待执行动作"},
		}, "plan"),
	}
}

func (t *updatePlanTool) Execute(ctx context.Context, tctx agent.ToolContext, args json.RawMessage) agent.ToolResult {
	var params struct {
		Analysis         string           `json:"analysis"`
		Plan             []agent.PlanStep `json:"plan"`
		ReadyForApproval bool             `json:"ready_for_approval"`
	}
	if err := sonic.ConfigStd.Unmarshal(args, &params); err != nil {
		return agent.ToolError("参数解析失败: "+err.Error(), "invalid_arguments")
	}
	if len(params.Plan) == 0 {
		return agent.ToolError("plan 不能为空", "empty_plan")
	}
	if len(params.Plan) > 12 {
		return agent.ToolError("方案步骤过多（上限 12 条），请合并", "too_many_steps")
	}
	if len([]rune(strings.TrimSpace(params.Analysis))) > 2000 {
		return agent.ToolError("analysis 过长（上限 2000 字），请精炼为结论要点", "analysis_too_long")
	}
	seen := map[string]bool{}
	for _, step := range params.Plan {
		title := strings.TrimSpace(step.Title)
		if title == "" {
			return agent.ToolError("步骤标题不能为空", "empty_title")
		}
		switch step.Status {
		case "pending", "in_progress", "done":
		default:
			return agent.ToolError(fmt.Sprintf("步骤 %q 的 status 非法（pending/in_progress/done）", title), "invalid_status")
		}
		if seen[title] {
			return agent.ToolError(fmt.Sprintf("步骤 %q 重复", title), "duplicate_title")
		}
		seen[title] = true
	}
	if err := tctx.SetPlan(params.Plan); err != nil {
		return agent.ToolError("方案保存失败: "+err.Error(), "plan_save_failed")
	}
	if params.Analysis != "" {
		if err := tctx.SetPlanSummary(params.Analysis); err != nil {
			return agent.ToolError("分析摘要保存失败: "+err.Error(), "analysis_save_failed")
		}
	}
	done := 0
	for _, step := range params.Plan {
		if step.Status == "done" {
			done++
		}
	}
	return agent.ToolResult{OK: true, Summary: fmt.Sprintf("方案已更新（%d/%d 完成）", done, len(params.Plan)),
		Data: map[string]any{"steps": len(params.Plan), "done": done, "readyForApproval": params.ReadyForApproval}}
}

// --- agent_protocol_tools.go ---

func objectSchema(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

// 协议工具共享的取值与提示文案。
const missingTestTargetSummary = "测试目标 baseUrl 未配置：请向用户询问上游 baseUrl（以及需要鉴权时的 API key）；用户在对话中给出后作为本工具参数传入"

func resolveTestTarget(tctx CLIContext, paramBaseURL, paramAPIKey string) (baseURL, apiKey string, failure CLIResult, ok bool) {
	baseURL, apiKey = tctx.TestTarget()
	if strings.TrimSpace(paramBaseURL) != "" {
		baseURL = strings.TrimSpace(paramBaseURL)
	}
	if strings.TrimSpace(paramAPIKey) != "" {
		apiKey = paramAPIKey
	}
	if strings.TrimSpace(baseURL) == "" {
		return "", "", CLIResult{OK: false, Summary: missingTestTargetSummary, Data: map[string]any{"error": "missing_test_target"}}, false
	}
	if err := tctx.SetTestTarget(baseURL, apiKey); err != nil {
		return "", "", CLIError("Cannot retain test credentials", err.Error()), false
	}
	return baseURL, apiKey, CLIResult{}, true
}

// --- agent_title_tool.go ---

const titleRuneLimit = 16

type updateTitleTool struct{}

func (t *updateTitleTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	var params struct {
		Title string `json:"title"`
	}
	if err := sonic.ConfigStd.Unmarshal(args, &params); err != nil {
		return CLIError("参数解析失败", "invalid_args")
	}
	title := strings.TrimSpace(params.Title)
	if title == "" {
		return CLIError("标题不能为空", "empty_title")
	}
	if utf8.RuneCountInString(title) > titleRuneLimit {
		return CLIError(fmt.Sprintf("标题超过 %d 个字，请缩短到能一眼看懂任务目标", titleRuneLimit), "title_too_long")
	}
	setter, ok := tctx.(interface{ SetTitle(string) error })
	if !ok {
		return CLIError("当前 CLI 上下文不支持会话标题", "title_unavailable")
	}
	if err := setter.SetTitle(title); err != nil {
		return CLIError("标题保存失败: "+err.Error(), "save_failed")
	}
	return CLIResult{OK: true, Summary: "标题已更新为「" + title + "」"}
}

// --- agent_token_tools.go ---

const (
	agentToolListAPIKeys  = "list_api_keys"
	agentToolCreateAPIKey = "create_api_key"
	agentToolUpdateAPIKey = "update_api_key"
	agentToolDeleteAPIKey = "delete_api_key"
	agentKeySecretBytes   = 32
)

// agentTokenView 令牌的安全视图（明文脱敏）。
func agentTokenView(item storage.APIToken) map[string]any {
	return map[string]any{
		"name": item.Name, "tokenMasked": maskSecret(item.Token),
		"enabled": item.Enabled, "allowedGroups": item.AllowedGroups,
		"scopes": item.Scopes, "createdAt": item.CreatedAt,
	}
}

// generateAPIKeySecret 生成新令牌明文（32 字节 URL-safe base64）。
func generateAPIKeySecret() string {
	buf := make([]byte, agentKeySecretBytes)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

// ---- list_api_keys（只读）----

type listAPIKeysTool struct{ server *Server }

func (t *listAPIKeysTool) Name() string { return agentToolListAPIKeys }
func (t *listAPIKeysTool) CLIEffect() string {
	return ""
}

func (t *listAPIKeysTool) Description() string {
	return "查询 API Key（访问令牌）列表。token 脱敏显示；allowedGroups 为空表示可访问全部模型组。" +
		"带 agent 作用域的是远程访问 Key（驱动 AI 助手专用，不参与推理），由用户在运行配置页管理——不可对其做写操作。"
}

func (t *listAPIKeysTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	items, err := store.ListAPITokens(ctx)
	if err != nil {
		return CLIError("查询失败: "+err.Error(), "list_failed")
	}
	views := make([]map[string]any, 0, len(items))
	for _, item := range items {
		views = append(views, agentTokenView(item))
	}
	return CLIResult{OK: true, Summary: fmt.Sprintf("共 %d 个 API Key", len(views)), Data: map[string]any{"items": views}}
}

// ---- create_api_key（门控 save）----

type createAPIKeyTool struct{ server *Server }

func (t *createAPIKeyTool) Name() string      { return agentToolCreateAPIKey }
func (t *createAPIKeyTool) CLIEffect() string { return CLIEffectWrite }

func (t *createAPIKeyTool) Description() string {
	return "创建 API Key，即客户端调用 /v1 接口用的推理访问令牌（受服务端权限与业务策略控制）。用户给定 secret 明文就按给定值原样创建" +
		"（弱口令可提醒风险，但不代为拒绝）；留空则自动生成随机明文。完整明文只在本次结果里返回一次，请提醒用户立即保存。" +
		"allowedGroups 为空表示可访问全部模型组（扩权面大，创建前先向用户确认授权范围）。远程访问 Key（驱动 AI 助手的那类）由用户在运行配置页管理，elysia key 命令不能创建。"
}

func (t *createAPIKeyTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Name          string   `json:"name"`
		Secret        string   `json:"secret"`
		Enabled       *bool    `json:"enabled"`
		AllowedGroups []string `json:"allowedGroups"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return CLIError("name 必填", "missing_name")
	}
	secret := strings.TrimSpace(params.Secret)
	isGenerated := false
	if secret == "" {
		secret = generateAPIKeySecret()
		isGenerated = true
	}
	item := storage.APIToken{Name: name, Token: secret, Enabled: true, AllowedGroups: params.AllowedGroups}
	if params.Enabled != nil {
		item.Enabled = *params.Enabled
	}
	var err error
	item, err = store.SaveAPIToken(ctx, name, storage.APITokenUpdate{Token: secret, Enabled: &item.Enabled, AllowedGroups: params.AllowedGroups}, true)
	if err != nil {
		return CLIError(err.Error(), "persist_failed")
	}
	t.server.invalidateRouteCache()
	// 明文是本次操作的交付物，仅在结果里完整返回这一次；SecretValues 声明后
	// 现场事件保留原值交付，落库/回放出口按值打码（此前明文会永久存进会话
	// 历史并逐轮回传模型，与「仅此一次」的承诺矛盾）。
	origin := "用户指定"
	if isGenerated {
		origin = "自动生成"
	}
	return CLIResult{OK: true,
		Summary: fmt.Sprintf("API Key %q 已创建（%s），明文仅此一次显示：%s", name, origin, secret),
		Data: map[string]any{"name": name, "token": secret, "enabled": item.Enabled,
			"allowedGroups": item.AllowedGroups,
			"note":          "明文仅此一次显示，请立即保存"},
		SecretValues: []string{secret}}
}

// ---- update_api_key（门控 save）----

type updateAPIKeyTool struct{ server *Server }

func (t *updateAPIKeyTool) Name() string      { return agentToolUpdateAPIKey }
func (t *updateAPIKeyTool) CLIEffect() string { return CLIEffectWrite }

func (t *updateAPIKeyTool) Description() string {
	return "修改已有 API Key（受服务端权限与业务策略控制）：改名（newName，目标名被占用会报错）、启停、调整可访问的模型组、更换明文（newSecret 留空=保留原值）。" +
		"远程访问 Key（agent 作用域）由用户在运行配置页管理，elysia key 命令不可修改。allowedGroups 为空表示不限制（可访问全部模型组），调整前先向用户确认。"
}

func (t *updateAPIKeyTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Name          string   `json:"name"`
		NewName       string   `json:"newName"`
		Enabled       *bool    `json:"enabled"`
		AllowedGroups []string `json:"allowedGroups"`
		NewSecret     string   `json:"newSecret"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	item, err := store.SaveAPIToken(ctx, strings.TrimSpace(params.Name), storage.APITokenUpdate{
		NewName: params.NewName, Token: params.NewSecret, Enabled: params.Enabled, AllowedGroups: params.AllowedGroups, RequireInferenceKey: true,
	}, false)
	if err != nil {
		return CLIError(err.Error(), "persist_failed")
	}
	t.server.invalidateRouteCache()
	return CLIResult{OK: true, Summary: fmt.Sprintf("API Key %q 已更新", item.Name), Data: agentTokenView(item)}
}

// ---- delete_api_key（门控 delete）----

type deleteAPIKeyTool struct{ server *Server }

func (t *deleteAPIKeyTool) Name() string      { return agentToolDeleteAPIKey }
func (t *deleteAPIKeyTool) CLIEffect() string { return CLIEffectDelete }

func (t *deleteAPIKeyTool) Description() string {
	return "删除 API Key（受服务端权限与业务策略控制，不可逆）：使用该 Key 的客户端将立即无法调用。远程访问 Key（agent 作用域）请在运行配置页删除。删除前先向用户核对名称。"
}

func (t *deleteAPIKeyTool) Execute(ctx context.Context, tctx CLIContext, args json.RawMessage) CLIResult {
	store, unavailableResult := toolStore(t.server)
	if store == nil {
		return unavailableResult
	}
	var params struct {
		Name string `json:"name"`
	}
	if badRequest, ok := decodeCLIArgs(args, &params); !ok {
		return badRequest
	}
	name := strings.TrimSpace(params.Name)
	existing, found, err := store.FindAPITokenByName(ctx, name)
	if err != nil {
		return CLIError("查询失败: "+err.Error(), "lookup_failed")
	}
	if !found {
		return CLIError(fmt.Sprintf("API Key %q 不存在", name), "not_found")
	}
	if existing.HasScope(storage.TokenScopeAgent) {
		return CLIError(fmt.Sprintf("%q 是远程访问 Key（AI 助手专用），请在运行配置页删除", name), "agent_key_managed_elsewhere")
	}
	if err := store.DeleteAPIToken(ctx, name); err != nil {
		return CLIError("删除失败: "+err.Error(), "persist_failed")
	}
	t.server.invalidateRouteCache()
	return CLIResult{OK: true, Summary: fmt.Sprintf("API Key %q 已删除，使用它的客户端将无法再调用", name)}
}
