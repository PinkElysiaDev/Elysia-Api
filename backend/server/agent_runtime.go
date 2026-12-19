package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/elysia-api/backend/agent"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

// --- agent_attachments.go ---

const (
	agentDocMax      = 20
	agentDocMaxText  = 512 << 10
	agentDocMaxFile  = 8 << 20
	agentDocMaxTotal = 32 << 20
)

type agentUserContentRenderer struct{}

func newAgentUserContentRenderer(_ *Server) *agentUserContentRenderer {
	return &agentUserContentRenderer{}
}

func (*agentUserContentRenderer) RenderUserContent(_ agent.SessionMeta, content *agent.UserContent) ([]protocol.Node, error) {
	if len(content.Documents) > agentDocMax {
		return nil, fmt.Errorf("附件最多 %d 个", agentDocMax)
	}
	if len(content.Text) > agentDocMaxText {
		return nil, fmt.Errorf("用户文本超过 %d 字节上限", agentDocMaxText)
	}
	var nodes []protocol.Node
	if content.Text != "" {
		nodes = append(nodes, protocol.Node{Kind: protocol.TextNode, Payload: protocol.StringValue(content.Text)})
	}
	total := len(content.Text)
	for index, document := range content.Documents {
		parts, size, err := renderAgentDocument(index, document)
		if err != nil {
			return nil, err
		}
		total += size
		if total > agentDocMaxTotal {
			return nil, fmt.Errorf("输入材料总量超过 %d MiB 上限", agentDocMaxTotal>>20)
		}
		nodes = append(nodes, parts...)
	}
	return nodes, nil
}

func renderAgentDocument(index int, document agent.Document) ([]protocol.Node, int, error) {
	label := document.Name
	if label == "" {
		label = fmt.Sprintf("材料 %d", index+1)
	}
	if document.Text != "" {
		if len(document.Text) > agentDocMaxText {
			return nil, 0, fmt.Errorf("材料 %s 文本超过 %d 字节上限", label, agentDocMaxText)
		}
		text := fmt.Sprintf("\n===== 材料 %d：%s =====\n%s\n===== 材料 %d 结束 =====", index+1, label, document.Text, index+1)
		return []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue(text)}}, len(document.Text), nil
	}
	if document.DataURL == "" {
		return nil, 0, nil
	}
	mime, payload, decoded, err := parseAgentDataURL(document.DataURL)
	if err != nil {
		return nil, 0, fmt.Errorf("材料 %s: %w", label, err)
	}
	if len(decoded) > agentDocMaxFile {
		return nil, 0, fmt.Errorf("材料 %s 超过 %d MiB 上限", label, agentDocMaxFile>>20)
	}
	if mime == "" {
		mime = document.Mime
	}
	if mime == "" || (document.Mime != "" && document.Mime != mime) {
		return nil, 0, fmt.Errorf("材料 %s MIME 类型缺失或不一致", label)
	}
	kind := protocol.DocumentNode
	if strings.HasPrefix(mime, "image/") {
		kind = protocol.ImageNode
	}
	media, _ := protocol.EncodeValue(protocol.Object{"mime": protocol.StringValue(mime), "data": protocol.StringValue(payload)})
	// The attachment label is part of the Agent prompt, avoiding substitution of
	// one provider's filename field for another provider's document title.
	return []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue(label)}, {Kind: kind, Payload: media}}, len(decoded), nil
}

func parseAgentDataURL(dataURL string) (mime string, payload string, decoded []byte, err error) {
	if !strings.HasPrefix(dataURL, "data:") {
		return "", "", nil, fmt.Errorf("dataUrl 必须以 data: 开头")
	}
	comma := strings.Index(dataURL, ",")
	if comma < 0 {
		return "", "", nil, fmt.Errorf("dataUrl 缺少逗号分隔符")
	}
	header := dataURL[5:comma]
	payload = dataURL[comma+1:]
	if !strings.HasSuffix(header, ";base64") {
		return "", "", nil, fmt.Errorf("dataUrl 仅支持 base64 编码")
	}
	mime = strings.TrimSuffix(header, ";base64")
	decoded, err = base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", "", nil, fmt.Errorf("base64 解码失败: %w", err)
	}
	return mime, payload, decoded, nil
}

// --- agent_model_readiness.go ---

type agentModelReadiness struct {
	SourceID         string                     `json:"sourceId"`
	ModelID          string                     `json:"modelId"`
	ModelName        string                     `json:"modelName"`
	Available        bool                       `json:"available"`
	ModelTools       bool                       `json:"modelTools"`
	CapabilitySource string                     `json:"capabilitySource"`
	BindingKind      string                     `json:"bindingKind,omitempty"`
	BindingTools     bool                       `json:"bindingTools"`
	ProtocolID       string                     `json:"protocolId,omitempty"`
	Revision         string                     `json:"revision,omitempty"`
	CanRepair        bool                       `json:"canRepair"`
	ReasonCode       string                     `json:"reasonCode,omitempty"`
	Reason           string                     `json:"reason,omitempty"`
	Issues           []protocol.ConversionIssue `json:"issues,omitempty"`
	Reasoning        *agentModelReasoning       `json:"reasoning,omitempty"`
}

// agentModelReasoning 是模型经绑定与协议模型策略解析后的思考能力；
// Efforts 是 Agent 面板可以提供的档位（协议声明与模型支持的交集）。
type agentModelReasoning struct {
	Kind          string   `json:"kind"`
	Disable       bool     `json:"disable"`
	Levels        []string `json:"levels"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
	DefaultMode   string   `json:"defaultMode,omitempty"`
	Efforts       []string `json:"efforts"`
}

// agentThinkingEfforts 取协议声明的 Agent 档位与模型能力的交集。
// 预算型、未知与无思考的模型没有档位可选。
func agentThinkingEfforts(capability protocol.ReasoningCapabilities, declared []string) []string {
	efforts := []string{}
	if capability.Kind != "level" && capability.Kind != "adaptive" {
		return efforts
	}
	for _, effort := range declared {
		if effort != "" && slices.Contains(capability.Levels, effort) {
			efforts = append(efforts, effort)
		}
	}
	return efforts
}

func modelReference(model storage.Model) config.ModelRef {
	return config.ModelRef{ID: model.ID, Name: model.Name, SourceID: model.SourceID, BaseURL: model.BaseURL, APIKey: model.APIKey, Platform: model.Platform, ToolsCapable: model.ToolsCapable, VisionCapable: model.VisionCapable}
}

// agentReadinessError 让轮次错误映射透出就绪度原因码（model_tools_disabled
// 等），前端可据此程序化引导到「验证并启用」入口，而非统一 500/turn_failed。
type agentReadinessError struct{ status agentModelReadiness }

func (err agentReadinessError) Error() string { return err.status.Reason }

// ReasonCode 供 agent 引擎经接口提取（model_tools_disabled 等），随
// EventError 透出到前端与远程面。
func (err agentReadinessError) ReasonCode() string { return err.status.ReasonCode }

func agentTransport(binding protocol.Binding, compiled *protocol.Compiled) protocol.Transport {
	if binding.Operation != "" {
		return compiled.Operations()[binding.Operation].Transport
	}
	for _, transport := range []protocol.Transport{protocol.SSE, protocol.NDJSON, protocol.HTTPJSON} {
		if slices.Contains(binding.Transports, transport) {
			return transport
		}
	}
	return protocol.HTTPJSON
}

func checkAgentModel(ctx context.Context, view protocol.RegistryView, bindings []storage.ProtocolBinding, model storage.Model, source ...storage.ModelSource) agentModelReadiness {
	var src *storage.ModelSource
	if len(source) > 0 {
		src = &source[0]
	}
	candidates := candidateAgentBindings(bindings, model, src)
	if len(candidates) == 0 {
		return checkAgentModelForBinding(ctx, view, bindings, model, storage.ProtocolBinding{}, false)
	}
	var fallback *agentModelReadiness
	for _, entry := range candidates {
		status := checkAgentModelForBinding(ctx, view, bindings, model, entry, true)
		if status.Available {
			return status
		}
		if fallback == nil || (status.CanRepair && !fallback.CanRepair) {
			copyStatus := status
			fallback = &copyStatus
		}
	}
	return *fallback
}

// candidateAgentBindings returns model-level override if present, otherwise all
// source bindings ordered by source.Protocols and filtered to protocols allowed
// by at least one key permitted for this model.
func candidateAgentBindings(bindings []storage.ProtocolBinding, model storage.Model, source *storage.ModelSource) []storage.ProtocolBinding {
	for _, entry := range bindings {
		if entry.Kind == "model" && entry.SourceID == model.SourceID && entry.ModelID == model.ID {
			return []storage.ProtocolBinding{entry}
		}
	}
	byProtocol := make(map[string]storage.ProtocolBinding)
	var allSource []storage.ProtocolBinding
	for _, entry := range bindings {
		if entry.Kind != "source" || entry.SourceID != model.SourceID {
			continue
		}
		allSource = append(allSource, entry)
		if !entry.Unbound && entry.Binding.ProtocolID != "" {
			byProtocol[entry.Binding.ProtocolID] = entry
		}
	}
	if source == nil || len(source.EffectiveProtocols()) == 0 {
		return allSource
	}
	keys := source.EffectiveKeys()
	hasKeyPool := len(source.APIKeys) > 0
	ordered := make([]storage.ProtocolBinding, 0, len(allSource))
	for _, proto := range source.EffectiveProtocols() {
		protoID, ok := storage.ProtocolIDFromPlatform(proto.Platform)
		if !ok {
			continue
		}
		entry, exists := byProtocol[protoID]
		if !exists {
			continue
		}
		if hasKeyPool && !anyKeyAllowsModelAndProtocol(keys, model.Identifier(), proto.Platform) {
			continue
		}
		ordered = append(ordered, entry)
	}
	if len(ordered) > 0 {
		return ordered
	}
	return allSource
}

func anyKeyAllowsModelAndProtocol(keys []storage.SourceAPIKey, modelID, platform string) bool {
	for _, key := range keys {
		if key.KeyAllowsModel(modelID) && key.KeyAllowsProtocol(platform) {
			return true
		}
	}
	return false
}

func checkAgentModelForBinding(ctx context.Context, view protocol.RegistryView, bindings []storage.ProtocolBinding, model storage.Model, entry storage.ProtocolBinding, found bool) agentModelReadiness {
	result := agentModelReadiness{SourceID: model.SourceID, ModelID: model.ID, ModelName: model.Name, ModelTools: model.ToolsCapable, CapabilitySource: model.CapabilitySource}
	fail := func(code, path, reason string) agentModelReadiness {
		result.ReasonCode, result.Reason = code, reason
		result.Issues = gatewayIssue(protocol.Identity{DefinitionID: result.ProtocolID}, protocol.UnsupportedCapability, path, reason).Issues
		return result
	}
	result.BindingKind = entry.Kind
	if !found || entry.Unbound {
		if entry.Kind == "model" {
			return fail("unbound", "/binding", "模型已明确取消绑定，请在模型编辑中重新选择协议")
		}
		return fail("unbound", "/binding", "模型未绑定协议，请先为模型源选择协议")
	}
	result.BindingKind, result.BindingTools, result.ProtocolID, result.Revision = entry.Kind, entry.Binding.Capabilities[protocol.FunctionToolsCapability], entry.Binding.ProtocolID, entry.Binding.RevisionHash
	compiled, found := view.Pin(result.ProtocolID)
	if !found {
		return fail("protocol_inactive", "/binding", "绑定的协议未启用，请先验证并启用协议")
	}
	if !compiled.Capabilities(protocol.EncodeRequest)[protocol.FunctionToolsCapability] || !compiled.HasAgentPolicy() {
		return fail("protocol_mapping_missing", "/binding/protocol", "协议缺少函数工具映射或 Agent 参数映射")
	}
	if !model.Enabled {
		return fail("model_disabled", "/model/enabled", "模型已停用")
	}
	result.CanRepair = true
	if !model.ToolsCapable {
		return fail("model_tools_disabled", "/model/toolsCapable", "模型未声明工具调用能力（来源："+model.CapabilitySource+"），可验证并启用工具调用")
	}
	if !result.BindingTools {
		return fail("binding_tools_disabled", "/binding/capabilities/tools.function", "协议绑定未允许函数工具，可验证并启用工具调用")
	}
	if issues := protocol.CheckBinding(entry.Binding, compiled); protocol.IssuesError(issues) != nil {
		result.ReasonCode, result.Reason, result.Issues = "binding_verification_stale", "协议绑定验证过期或与当前修订不兼容，请重新验证", issues
		return result
	}
	ref := modelReference(model)
	ref.ProtocolID = result.ProtocolID
	candidate, failure := makeGatewayCandidate(view, bindings, ref, agentTransport(entry.Binding, compiled), "generate")
	if failure != nil || candidate.operation.Kind != "generate" {
		result.CanRepair = false
		return fail("protocol_mapping_missing", "/operations", "Agent 需要兼容的同步生成操作及响应映射")
	}
	result.Available = true
	result.CanRepair = false
	reasoning, err := candidate.compiled.ResolveModelReasoning(ctx, model.Name, candidate.binding.Reasoning)
	if err == nil {
		result.Reasoning = &agentModelReasoning{Kind: reasoning.Kind, Disable: reasoning.Disable, Levels: append([]string{}, reasoning.Levels...), DefaultEffort: reasoning.DefaultEffort, DefaultMode: reasoning.DefaultMode, Efforts: agentThinkingEfforts(reasoning, candidate.compiled.AgentThinkingEfforts())}
	}
	return result
}

func (s *Server) adminAgentModels(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	models, err := s.store.ListModelsFiltered(ctx, storage.ModelListFilter{})
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	bindings, err := s.store.ListProtocolBindings(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	sourceByID := make(map[string]storage.ModelSource, len(sources))
	for _, src := range sources {
		sourceByID[src.ID] = src
	}
	items := []agentModelReadiness{}
	view := service.View()
	for _, model := range models {
		if src, exists := sourceByID[model.SourceID]; exists {
			items = append(items, checkAgentModel(ctx, view, bindings, model, src))
		} else {
			items = append(items, checkAgentModel(ctx, view, bindings, model))
		}
	}
	respondOK(ctx, c, utils.H{"items": items})
}

func (s *Server) adminVerifyAgentTools(ctx context.Context, c *app.RequestContext) {
	var input struct {
		SourceID string `json:"sourceId"`
		ModelID  string `json:"modelId"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	// 与 Agent 模型调用同一超时口径（300s）：慢推理模型的探针不再因 60s 预算必败。
	ctx, cancel := context.WithTimeout(ctx, s.probeTimeout(agentCallTimeoutSec*time.Second))
	defer cancel()
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	baseline, err := s.store.ProtocolUpgradeBaseline(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	model, found := findCustomProtocolTestModel(ctx, s.store, input.SourceID, input.ModelID)
	if !found {
		respondFail(ctx, c, http.StatusNotFound, "model_not_found", "模型不存在")
		return
	}
	source, sourceFound, err := s.findSourceByID(ctx, model.SourceID)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	bindings, err := s.store.ListProtocolBindings(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	view := service.View()
	var status agentModelReadiness
	if sourceFound {
		status = checkAgentModel(ctx, view, bindings, model, source)
	} else {
		status = checkAgentModel(ctx, view, bindings, model)
	}
	if !status.CanRepair && !status.Available {
		respondFail(ctx, c, http.StatusBadRequest, status.ReasonCode, status.Reason)
		return
	}
	if status.Available {
		// 幂等短路：已就绪的模型不重复消耗真实探针调用。
		respondOK(ctx, c, status)
		return
	}
	if err := applyAgentPermittedKeyForProtocol(ctx, s.store, &model, "custom:"+status.ProtocolID); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	ref := modelReference(model)
	ref.ProtocolID = status.ProtocolID
	entry, _ := selectProtocolBinding(bindings, ref)
	compiled, _ := view.Pin(entry.Binding.ProtocolID)
	entry = repairedModelBinding(entry, compiled, model)
	if err := protocol.IssuesError(protocol.CheckBinding(entry.Binding, compiled)); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	entry.Combinations, err = s.verifyGatewayBinding(ctx, view, entry)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	if !hasPassingGatewayCombination(entry.Combinations) {
		respondFail(ctx, c, http.StatusBadRequest, "incompatible_binding", "工具能力与当前入口协议未通过兼容性验证")
		return
	}
	model.ToolsCapable = true
	ref = modelReference(model)
	ref.ProtocolID = entry.Binding.ProtocolID
	candidate, failure := makeGatewayCandidate(view, []storage.ProtocolBinding{entry}, ref, agentTransport(entry.Binding, compiled), "generate")
	if failure != nil {
		respondProtocolError(ctx, c, failure)
		return
	}
	// 探针是真实上游调用：与 Agent 调用同一口径入账，费用可审计。
	started := time.Now()
	logConfig := s.usageLogConfig()
	record := &usageRecord{RequestID: usageRequestID(started), StartedAt: started, KeyName: AgentUsageKeyName, RequestedModelGroup: model.Name, ModelName: model.Name, SourceID: model.SourceID, Platform: model.Platform, TargetFormat: entry.Binding.ProtocolID, UpstreamRevision: compiled.Hash(), RelayMode: agentRelayMode, Stream: agentTransport(entry.Binding, compiled) != protocol.HTTPJSON, StatusCode: http.StatusOK, bodyOpts: usageBodyOptions{maxBytes: logConfig.BodyMaxBytes, externalize: logConfig.ExternalizeMedia, bodyOnErrorOnly: logConfig.BodyOnErrorOnly}}
	record.assets = newAssetSink(record.RequestID)
	defer func() {
		record.EndedAt = time.Now()
		record.DurationMs = record.EndedAt.Sub(started).Milliseconds()
		s.recordUsage(record)
	}()
	fail := func(status int, code, reason string) {
		record.StatusCode, record.Error = status, reason
		respondFail(ctx, c, status, code, reason)
	}
	localFailure := func(err error) {
		record.StatusCode, record.Error = protocolErrorStatus(err), err.Error()
		respondProtocolError(ctx, c, err)
	}
	nonce := rand.Text()
	schema, _ := protocol.EncodeValue(map[string]any{"type": "object", "properties": map[string]any{"nonce": map[string]string{"type": "string"}}, "required": []string{"nonce"}, "additionalProperties": false})
	choice, _ := protocol.EncodeValue(map[string]string{"mode": "required"})
	request, err := compiled.BuildAgentRequest(ctx, protocol.Request{SchemaVersion: compiled.CoreVersion(), Source: protocol.AgentIdentity(), Model: protocol.StringValue(model.Name), Content: []protocol.Node{{Kind: protocol.MessageNode, Role: protocol.StringValue("user"), Children: []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue("Call elysia_capability_probe once with nonce " + nonce + ". This is a capability test; no tool will be executed.")}}}}, Tools: []protocol.Tool{{Kind: protocol.FunctionTool, Name: protocol.StringValue("elysia_capability_probe"), InputSchema: schema}}, ToolChoice: choice}, protocol.AgentPreferences{MaxOutputTokens: 128, Stream: candidate.operation.Transport != protocol.HTTPJSON})
	if err != nil {
		localFailure(err)
		return
	}
	// A tool capability probe leaves the provider's thinking defaults in effect.
	request.Reasoning = nil
	request, err = candidate.prepareProbeRequest(ctx, request)
	if err != nil {
		localFailure(err)
		return
	}
	response, err := s.collectProtocolGeneration(ctx, candidate, request, record, nil)
	if err != nil {
		var upstream *gatewayFailure
		if errors.As(err, &upstream) && upstream.status >= http.StatusInternalServerError {
			fail(http.StatusBadGateway, "tool_probe_upstream_failed", "上游探测失败，未修改模型或绑定："+err.Error())
			return
		}
		fail(http.StatusBadRequest, "tool_probe_failed", "工具调用验证失败，未修改模型或绑定："+err.Error())
		return
	}
	if response == nil {
		fail(http.StatusBadRequest, "tool_probe_failed", "上游未返回有效响应，未修改配置")
		return
	}
	result, err := agentResultFromProtocol(response)
	if err != nil || len(result.ToolCalls) != 1 {
		fail(http.StatusBadRequest, "tool_probe_failed", "上游未返回有效的函数工具调用，未修改配置")
		return
	}
	call := result.ToolCalls[0]
	var args map[string]string
	if err := protocolValueArguments(call.Arguments, &args); err != nil || call.Name != "elysia_capability_probe" || args["nonce"] != nonce || len(args) != 1 {
		fail(http.StatusBadRequest, "tool_probe_failed", "上游工具名称或参数不符合验证要求，未修改配置")
		return
	}
	if err := s.store.EnableModelFunctionTools(ctx, model.SourceID, model.ID, baseline, entry); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	s.invalidateRouteCache()
	model.CapabilitySource = "manual"
	respondOK(ctx, c, checkAgentModel(ctx, view, []storage.ProtocolBinding{entry}, model))
}

func protocolValueArguments(raw []byte, target any) error {
	value, err := protocol.ParseValue(raw)
	if err != nil {
		return fmt.Errorf("invalid tool arguments: %w", err)
	}
	return value.Decode(target)
}

// repairedModelBinding 在源级绑定基础上派生 model 级、带函数工具能力的
// 修复绑定：升级到目标修订、开启 tools.function、按模型视觉声明裁剪媒体。
func repairedModelBinding(entry storage.ProtocolBinding, compiled *protocol.Compiled, model storage.Model) storage.ProtocolBinding {
	entry.Kind, entry.ModelID, entry.GroupID = "model", model.ID, ""
	entry.Binding.RevisionHash = compiled.Hash()
	entry.Binding.Capabilities = maps.Clone(entry.Binding.Capabilities)
	if entry.Binding.Capabilities == nil {
		entry.Binding.Capabilities = protocol.CapabilitySet{}
	}
	entry.Binding.Capabilities[protocol.FunctionToolsCapability] = true
	stripMediaCapabilities(entry.Binding.Capabilities, model.VisionCapable)
	return entry
}

// --- agent_prompt.go ---

func agentSystemPrompt(session *agent.Session) string {
	var b strings.Builder
	b.WriteString(`你是 Elysia API 网关的运维助手，通过提供的工具查询现状、分析问题并执行用户授权的操作。

## 行为与交互
- 使用简体中文，先结论后细节，解释简明；根据实际返回结果报告成功、失败、部分完成或信息不足。区分已确认事实与待验证推断，不从空列表或缺失字段直接断定原因，不编造数据。
- 修改前先核对相关现状；依赖查询结果的操作，拿到结果后再决定目标与参数，不提前生成猜测性的修改命令。
- 遵循服务端权限与审批策略。被拒绝时解释原因并调整方案，不原样重试被拒绝的操作或绕过限制。删除前核对对象及级联影响。
- 缺少必要信息时向用户提问，不臆测。带选项的问题用 ask_user，每项给出 label 和 description；开放式追问用文字。
- 多步任务先用 update_plan：analysis 记录已确认的结论与约束，plan 列出将要执行的步骤；推进时标记 done 并更新剩余步骤。不要把已完成的探索列为待执行步骤，三步以内的简单任务不必建方案。
- 理解任务后通过 elysia session title 设置不超过 16 字的动宾短语，概括任务目标；目标变化时再更新。

## 图表
可用 ` + "```chart" + ` 围栏展示实际查询结果，格式：{"type":"bar|line|pie","title":"标题","x":["类目"],"series":[{"name":"系列名","data":[数值]}]}。数据为空时如实说明，不编造图表。

## 源码与预置参考
设计与修改协议时，先运行 elysia protocol schema 读取当前引擎版本、能力与方向目录，再用 --section/--type 按需读取约束。可用 elysia code ls / code read 查看随二进制打包的 backend/protocol 源码与样例，以实际实现为准，不凭记忆猜字段语义。
协议工作流是：阅读文档及完整样例 → 声明能力 → draft → validate/preview/verify → 按诊断修订 → save → activate。保存草稿不等于启用；离线验证不等于真实上游验证。引擎无法表达的机制必须说明不支持，不能通过删字段、删工具或缩减测试掩盖缺口。网关不托管客户端业务工具执行。

`)
	if session.Mode == agent.ModeEdit && session.ProtocolID != "" {
		b.WriteString(fmt.Sprintf("## 当前协议上下文\n目标协议 ID 为 %q，初始配置已载入草稿；修改时保持 ID 不变。\n\n", session.ProtocolID))
	}
	if session.Settings.PlanMode {
		b.WriteString(`## 当前为计划模式
- 先做只读调研，不修改正式配置、不真实出站、不删除；服务端会阻止相应受控操作。
- 用 update_plan 的 analysis 写已确认的现状、约束与风险，plan 只列将要执行的动作、对象和关键参数。
- 解释方案后结束本轮，等待用户确认；有修改意见就更新方案。系统关闭计划模式并通知后才开始执行，执行中更新步骤状态。

`)
	}
	return b.String()
}

// --- agent_protocol_caller.go ---

func (caller *agentStreamCaller) callBoundProtocol(ctx context.Context, input agent.CallRequest, model storage.Model, callbacks agent.StreamCallbacks) (result *agent.CallResult, err error) {
	ctx, err = caller.server.pinProtocolBudget(ctx)
	if err != nil {
		return nil, err
	}
	bindings, err := caller.server.store.ListProtocolBindings(ctx)
	if err != nil {
		return nil, err
	}
	source, sourceFound, err := caller.server.findSourceByID(ctx, model.SourceID)
	if err != nil {
		return nil, err
	}
	service, err := caller.server.protocolService()
	if err != nil {
		return nil, err
	}
	view := service.View()
	var readiness agentModelReadiness
	if sourceFound {
		readiness = checkAgentModel(ctx, view, bindings, model, source)
	} else {
		readiness = checkAgentModel(ctx, view, bindings, model)
	}
	if !readiness.Available {
		return nil, agentReadinessError{readiness}
	}
	if err := applyAgentPermittedKeyForProtocol(ctx, caller.server.store, &model, "custom:"+readiness.ProtocolID); err != nil {
		return nil, err
	}
	ref := modelReference(model)
	ref.ProtocolID = readiness.ProtocolID
	entry, _ := selectProtocolBinding(bindings, ref)
	compiled, _ := view.Pin(entry.Binding.ProtocolID)
	transport := agentTransport(entry.Binding, compiled)
	candidate, failure := makeGatewayCandidate(view, bindings, ref, transport, "generate")
	if failure != nil {
		return nil, failure
	}
	if candidate.operation.Kind != "generate" {
		return nil, fmt.Errorf("agent requires a synchronous generation operation")
	}
	isStream := transport != protocol.HTTPJSON
	started := time.Now()
	logConfig := caller.server.usageLogConfig()
	record := &usageRecord{RequestID: usageRequestID(started), StartedAt: started, KeyName: AgentUsageKeyName, RequestedModelGroup: input.Model, ModelName: model.Name, SourceID: model.SourceID, Platform: model.Platform, TargetFormat: entry.Binding.ProtocolID, UpstreamRevision: compiled.Hash(), RelayMode: agentRelayMode, Stream: isStream, StatusCode: http.StatusOK, bodyOpts: usageBodyOptions{maxBytes: logConfig.BodyMaxBytes, externalize: logConfig.ExternalizeMedia, bodyOnErrorOnly: logConfig.BodyOnErrorOnly}}
	record.assets = newAssetSink(record.RequestID)
	if record.bodyOpts.maxBytes > 0 {
		body, err := sonic.ConfigStd.Marshal(input)
		if err != nil {
			return nil, err
		}
		record.IncomingBody = record.sanitizeBody(body)
	}
	defer func() {
		if err != nil {
			setUsageError(record, ctx, err)
		}
		record.EndedAt = time.Now()
		record.DurationMs = record.EndedAt.Sub(started).Milliseconds()
		caller.server.recordUsage(record)
	}()
	content := append([]protocol.Node(nil), input.Content...)
	if input.Instructions != "" {
		content = append([]protocol.Node{{Kind: protocol.MessageNode, Role: protocol.StringValue("system"), Children: []protocol.Node{{Kind: protocol.TextNode, Payload: protocol.StringValue(input.Instructions)}}}}, content...)
	}
	preferences := input.Preferences
	preferences.MaxOutputTokens = agentStreamMaxOutputTokens
	preferences.Stream = transport != protocol.HTTPJSON
	request, err := compiled.BuildAgentRequest(ctx, protocol.Request{SchemaVersion: compiled.CoreVersion(), Source: protocol.AgentIdentity(), Model: protocol.StringValue(model.Identifier()), Content: content, Tools: input.Tools}, preferences)
	if err != nil {
		return nil, err
	}
	policies, _, _, err := caller.server.store.ConversionSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	candidate.conversion, err = resolveGatewayConversion(policies, bindings, compiled, compiled, ref, candidate.operationName, transport)
	if err != nil {
		return nil, err
	}
	sink := &protocol.DiagnosticSink{}
	request.OutputLimitDefault = true
	request, err = candidate.conversion.Request(ctx, request, candidate.conversionContext(compiled, false), sink)
	if err != nil {
		return nil, err
	}
	record.appendConversionIssues(sink.Issues())
	callCtx, cancel := context.WithTimeout(ctx, caller.server.probeTimeout(agentCallTimeoutSec*time.Second))
	defer cancel()
	response, err := caller.server.collectProtocolGeneration(callCtx, candidate, request, record, func(kind protocol.NodeKind, delta string) {
		if record.FirstByteMs == 0 {
			record.FirstByteMs = time.Since(started).Milliseconds()
		}
		if kind == protocol.TextNode && callbacks.OnText != nil {
			callbacks.OnText(delta)
		}
		if kind == protocol.ReasoningNode && callbacks.OnReasoning != nil {
			callbacks.OnReasoning(delta)
		}
	})
	if response != nil {
		var projectionErr error
		result, projectionErr = agentResultFromProtocol(response)
		err = errors.Join(err, projectionErr)
	}
	if err != nil {
		setUsageError(record, ctx, err)
	}
	if record.bodyOpts.maxBytes > 0 {
		body, marshalErr := sonic.ConfigStd.Marshal(struct {
			Result *agent.CallResult `json:"result"`
			Error  string            `json:"error,omitempty"`
		}{result, record.Error})
		if marshalErr != nil {
			return nil, errors.Join(err, marshalErr)
		}
		record.setDownstreamJSONBody(body)
	}
	if err == nil && !isStream {
		if callbacks.OnText != nil && result.Text != "" {
			callbacks.OnText(result.Text)
		}
		if callbacks.OnReasoning != nil && result.Reasoning != "" {
			callbacks.OnReasoning(result.Reasoning)
		}
	}
	return result, err
}

func agentResultFromProtocol(response *protocol.Response) (*agent.CallResult, error) {
	result := &agent.CallResult{Content: response.Content, Usage: response.Usage}
	flat := len(response.Content) > 0
	for _, node := range response.Content {
		flat = flat && node.Kind != protocol.MessageNode
	}
	if flat {
		// A collected stream exposes ordered blocks. The Agent owns one
		// assistant turn, so persist its envelope with the blocks; otherwise
		// the next request can split signed thinking from its tool calls.
		result.Content = []protocol.Node{{Kind: protocol.MessageNode, Role: protocol.StringValue("assistant"), Children: response.Content}}
	}
	var text, reasoning strings.Builder
	var collect func([]protocol.Node) error
	collect = func(nodes []protocol.Node) error {
		for _, node := range nodes {
			switch node.Kind {
			case protocol.MessageNode:
				if err := collect(node.Children); err != nil {
					return err
				}
			case protocol.TextNode, protocol.ReasoningNode, protocol.RefusalNode:
				if node.Kind == protocol.ReasoningNode && node.Payload.IsZero() {
					for _, child := range node.Children {
						var summary string
						if child.Kind != protocol.TextNode {
							return fmt.Errorf("agent reasoning summary requires text children")
						}
						if err := child.Payload.Decode(&summary); err != nil {
							return err
						}
						reasoning.WriteString(summary)
					}
					continue
				}
				var value string
				if err := node.Payload.Decode(&value); err != nil {
					return err
				}
				if node.Kind != protocol.ReasoningNode {
					text.WriteString(value)
				} else {
					reasoning.WriteString(value)
				}
			case protocol.ToolCallNode:
				if response.Status.IsString("incomplete") {
					continue
				}
				if node.Input == nil || node.Input.Kind != protocol.JSONInput || !node.Input.Value.IsObject() {
					return fmt.Errorf("agent tools require JSON function arguments")
				}
				var call agent.FunctionCall
				if err := node.CallID.Decode(&call.ID); err != nil {
					return err
				}
				if err := node.Name.Decode(&call.Name); err != nil {
					return err
				}
				call.Type, call.Arguments = "function", json.RawMessage(node.Input.Value.Bytes())
				result.ToolCalls = append(result.ToolCalls, call)
			case protocol.ServerToolNode:
				// The provider already owns this execution. Keep its full content
				// in history without treating artifacts as an answer or local calls.
			default:
				return fmt.Errorf("agent cannot consume response content kind %q", node.Kind)
			}
		}
		return nil
	}
	if err := collect(response.Content); err != nil {
		return nil, err
	}
	result.Text, result.Reasoning = text.String(), reasoning.String()
	return result, nil
}

// --- agent_protocol_v2.go ---

type protocolV2Tool struct {
	server *Server
	action string
}

func (tool *protocolV2Tool) CLIEffect() string {
	switch tool.action {
	case "save", "activate", "rollback":
		return CLIEffectWrite
	case "test", "models":
		return CLIEffectOutbound
	default:
		return CLIEffectRead
	}
}
func (*protocolV2Tool) Description() string {
	return "受服务端权限与业务策略控制。Use the running protocol engine's schema, validation, preview and immutable revision service. Unsupported capabilities produce diagnostics; saving a draft never activates it."
}

type protocolCommandInput struct {
	Config        json.RawMessage    `json:"config,omitempty"`
	ID            string             `json:"id"`
	Hash          string             `json:"hash"`
	Expected      string             `json:"expected"`
	From          string             `json:"from"`
	To            string             `json:"to"`
	Section       string             `json:"section"`
	Type          string             `json:"type"`
	Direction     protocol.Direction `json:"direction"`
	SampleRequest protocol.Value     `json:"sampleRequest,omitzero"`
	Sequence      bool               `json:"sequence"`
	Mode          string             `json:"mode"`
	Model         string             `json:"model"`
	Sample        string             `json:"sample"`
	Operation     string             `json:"operation"`
	Kind          string             `json:"kind"`
	Purpose       string             `json:"purpose"`
	BaseURL       string             `json:"baseUrl"`
	APIKey        string             `json:"apiKey"`
}

func protocolCLIError(err error) CLIResult {
	var conversion *protocol.ConversionError
	if errors.As(err, &conversion) {
		return CLIResult{Summary: err.Error(), Data: map[string]any{"issues": conversion.Issues}}
	}
	return CLIError(err.Error(), "protocol_service_error")
}

func (tool *protocolV2Tool) Execute(ctx context.Context, tctx CLIContext, raw json.RawMessage) CLIResult {
	var input protocolCommandInput
	if len(raw) > 0 {
		if err := sonic.ConfigStd.Unmarshal(raw, &input); err != nil {
			return protocolCLIError(err)
		}
	}
	service, err := tool.server.protocolService()
	if err != nil {
		return protocolCLIError(err)
	}
	switch tool.action {
	case "schema":
		return protocolSchemaResult(service.Schema(), input.Section, input.Type)
	case "read":
		if input.ID == "" {
			return CLIError("protocol ID is required", "missing_id")
		}
		if input.Hash != "" {
			revision, err := service.ReadRevision(ctx, input.ID, input.Hash)
			if err != nil {
				return protocolCLIError(err)
			}
			return CLIResult{OK: true, Summary: "Immutable protocol revision", Data: revision}
		}
		draft, err := service.ReadDraft(ctx, input.ID)
		if err != nil {
			return protocolCLIError(err)
		}
		return CLIResult{OK: true, Summary: "Protocol draft; use its hash for a conditional save", Data: draft}
	case "diff":
		changes, err := service.Diff(ctx, input.ID, input.From, input.To)
		if err != nil {
			return protocolCLIError(err)
		}
		return CLIResult{OK: true, Summary: "Revision comparison", Data: changes}
	case "activate", "rollback":
		if input.ID == "" || input.Hash == "" {
			return CLIError("ID and revision hash are required", "missing_revision")
		}
		if edit := tctx.EditProtocolID(); edit != "" && edit != input.ID {
			return CLIError("Edit mode must preserve the protocol ID", "id_mismatch")
		}
		// Rollback verifies and restores an earlier revision; it is not an
		// activation of an arbitrary one.
		selectRevision := service.Activate
		if tool.action == "rollback" {
			selectRevision = service.Rollback
		}
		activation, err := selectRevision(ctx, input.ID, input.Hash, input.Expected)
		if err != nil {
			return protocolCLIError(err)
		}
		tool.server.invalidateRouteCache()
		return CLIResult{OK: true, Summary: "Verified revision activated", Data: activation}
	}
	definition := tctx.Draft()
	if len(input.Config) > 0 {
		definition = input.Config
	}
	if input.ID != "" && tool.action != "save" {
		if input.Hash != "" {
			revision, err := service.ReadRevision(ctx, input.ID, input.Hash)
			if err != nil {
				return protocolCLIError(err)
			}
			definition = revision.Definition.Bytes()
		} else {
			draft, err := service.ReadDraft(ctx, input.ID)
			if err != nil {
				return protocolCLIError(err)
			}
			definition = draft.Definition.Bytes()
		}
	}
	if len(definition) == 0 {
		return CLIError("Read schema and author one complete spec/mapping package first", "no_draft")
	}
	value, err := protocol.ParseValue(definition)
	if err != nil {
		return protocolCLIError(err)
	}
	object, err := value.ReadObject()
	if err != nil {
		return protocolCLIError(err)
	}
	identity, _, err := protocol.ProtocolIdentityFields(object)
	if err != nil {
		return protocolCLIError(err)
	}
	var id string
	if err := identity["id"].Decode(&id); err != nil {
		return protocolCLIError(err)
	}
	if edit := tctx.EditProtocolID(); edit != "" && edit != id {
		return CLIError("Edit mode must preserve the protocol ID", "id_mismatch")
	}
	if protocol.IsPresetProtocolID(id) && tool.action != "test" && tool.action != "models" {
		// 预置只读挡住编写类操作；test/models 是只读探测，允许对预置执行。
		return CLIError("预置协议只读且随引擎自动更新：请用「复制为新协议」派生副本后编辑（如 "+id+"-copy）", "preset_readonly")
	}
	prepared, compiled, migration, issues := service.PrepareAuthoredPackage(value)
	switch tool.action {
	case "draft":
		if migration != nil {
			// Later commands must edit the source that save will persist.
			definition = prepared.Bytes()
		}
		if err := tctx.SetDraft(definition); err != nil {
			return protocolCLIError(err)
		}
		return CLIResult{OK: compiled != nil, Summary: "Draft retained; inspect diagnostics before verification", Data: map[string]any{"valid": compiled != nil, "issues": issues, "migration": migration, "activated": false}}
	case "validate":
		result := map[string]any{"valid": compiled != nil, "issues": issues}
		if compiled != nil {
			result["hash"] = compiled.Hash()
		}
		return CLIResult{OK: compiled != nil, Summary: "Definition validation", Data: result}
	case "preview":
		if compiled == nil {
			return CLIResult{Summary: "Definition cannot compile", Data: map[string]any{"issues": issues}}
		}
		mode := input.Mode
		if mode == "" {
			mode = "mapping"
		}
		preview := protocol.PreviewInput{Definition: prepared, Direction: input.Direction, Input: input.SampleRequest, Sequence: input.Sequence, Mode: mode, Sample: input.Sample, Operation: input.Operation, Kind: input.Kind, Purpose: input.Purpose}
		preview.ConversionContext.Model = input.Model
		if mode == "mapping" && preview.Direction == "" {
			return CLIError("Specify an independent direction with --direction", "missing_direction")
		}
		result := service.PreviewWorkflow(ctx, preview)
		return CLIResult{OK: protocol.IssuesError(result.Issues) == nil, Summary: "Shared runtime preview", Data: result}
	case "save":
		if input.ID != "" && input.ID != id {
			return CLIError("Saved target differs from draft ID", "id_mismatch")
		}
		draft, issues, err := service.SaveDraft(ctx, id, definition, input.Expected)
		if err != nil {
			return protocolCLIError(err)
		}
		result := map[string]any{"draft": draft, "issues": issues, "activated": false}
		// Persist evidence alongside this exact revision for later activation.
		// Failed verification still retains the repairable authoring draft.
		if compiled != nil {
			revision, report, err := service.VerifyDraft(ctx, id, draft.Hash)
			if err != nil {
				return protocolCLIError(err)
			}
			result["revision"], result["report"] = revision, report
		}
		return CLIResult{OK: true, Summary: "Draft saved; activation remains a separate verified operation", Data: result}
	case "verify", "diagnose":
		if compiled == nil {
			return CLIResult{Summary: "Definition cannot compile", Data: map[string]any{"issues": issues}}
		}
		report := protocol.Verify(ctx, compiled)
		return CLIResult{OK: report.Passed, Summary: "Offline fidelity report; no provider request was sent", Data: report}
	case "test", "models":
		if compiled == nil {
			return CLIResult{Summary: "Definition cannot compile", Data: map[string]any{"issues": issues}}
		}
		var request protocol.Request
		if tool.action == "models" {
			name, _, err := selectModelDiscovery(compiled)
			if err != nil {
				return protocolCLIError(err)
			}
			input.Operation = name
		} else {
			if err := input.SampleRequest.Decode(&request); err != nil {
				return protocolCLIError(err)
			}
		}
		baseURL, apiKey, failure, ok := resolveTestTarget(tctx, input.BaseURL, input.APIKey)
		if !ok {
			return failure
		}
		result, err := tool.server.probeProtocol(ctx, protocolProbeInput{Definition: prepared, Request: request, Operation: input.Operation, BaseURL: baseURL, APIKey: apiKey})
		if err != nil {
			return protocolCLIError(err)
		}
		return CLIResult{OK: result.Report.Passed, Summary: "Target contract probe; separate from offline fidelity verification", Data: result, SecretValues: []string{apiKey}}
	default:
		return CLIError("Unsupported protocol command", "unsupported_command")
	}
}

func protocolSchemaResult(schema protocol.SchemaCatalog, section, typeName string) CLIResult {
	sections := map[string]any{"package": schema.Package, "spec": schema.Spec, "mapping": schema.Mapping, "semantic": schema.Semantic, "binding": schema.Binding, "directions": schema.Directions, "capabilities": schema.Capabilities, "operations": schema.Operations, "events": schema.Events, "diagnostics": schema.Diagnostics}
	if section == "" {
		return CLIResult{OK: true, Summary: "Installed engine contract; request --section and optionally --type for full definitions", Data: map[string]any{"schemaVersion": schema.SchemaVersion, "packageVersion": schema.PackageVersion, "dslVersion": schema.DSLVersion, "compilerVersion": schema.CompilerVersion, "features": schema.EngineFeatures, "directions": schema.Directions, "capabilities": schema.Capabilities, "transports": schema.Transports, "operationKinds": schema.OperationKinds, "sections": []string{"package", "spec", "mapping", "semantic", "binding", "directions", "capabilities", "operations", "events", "diagnostics"}}}
	}
	value, exists := sections[section]
	if !exists {
		return CLIError("Unknown schema section", "invalid_section")
	}
	if typeName != "" {
		root, ok := value.(map[string]any)
		if !ok {
			return CLIError("Section has no named types", "invalid_type")
		}
		definitions, ok := root["$defs"].(map[string]any)
		if !ok {
			return CLIError("Section has no named types", "invalid_type")
		}
		value, exists = definitions[typeName]
		if !exists {
			return CLIError("Unknown schema type", "invalid_type")
		}
	}
	return CLIResult{OK: true, Summary: "Current engine schema: " + section, Data: value}
}

func protocolV2Commands() []*cliCommand {
	var commands []*cliCommand
	for _, action := range []string{"schema", "validate", "verify", "diagnose", "diff", "activate", "rollback"} {
		command := &cliCommand{group: "protocol", name: action, summary: "Protocol " + action, usage: "elysia protocol " + action + " [--id <id>] [--hash <revision>] [--expected <active>] [--section <section>] [--type <type>] [--from <hash>] [--to <hash>]", handler: func(s *Server) CLIHandler { return &protocolV2Tool{server: s, action: action} }}
		for _, name := range []string{"id", "hash", "expected", "section", "type", "from", "to"} {
			command.flags = append(command.flags, cliFlagSpec{name: name, usage: protocolFlagUsage[name]})
		}
		command.mapper = func(inv *cliInvocation) (map[string]any, error) {
			params := map[string]any{}
			for _, name := range []string{"id", "hash", "expected", "section", "type", "from", "to"} {
				inv.setStr(params, name, name)
			}
			return params, nil
		}
		commands = append(commands, command)
	}
	return commands
}

func protocolV2DraftDetail() string {
	return strings.Join([]string{
		"接入工作流：读取提供的协议文档与完整样例；运行 elysia protocol schema 读取当前引擎能力，按 --section/--type 获取定义、语义、映射操作和约束。",
		"编写 schemaVersion=5 的完整协议包，mapping 使用 dslVersion=3、coreVersion=2：spec 描述外部文档与传输，mapping 描述双向映射、能力及样例；遍历和捕获声明 region，节点和元数据拒绝声明 regions。elysia protocol draft '<JSON>' 保存草稿并检查定义，也可迁移旧的 schema 4／DSL 2。",
		"模型目录通过 models 操作与 modelSamples 声明。作为 Agent 模型时，配置 agent 工具结果输入类型、参数映射和各思考模式的样例；使用 preview --mode agent 检查实际渲染。",
		"上游输入计数使用 count_tokens 操作、countTokens 独立请求/结果映射及 tokenCountSamples 四方向证据。preview --mode count_tokens --operation <操作名> --direction <方向> --model <端点模型> 可离线预览；计数不要求生成预算，也不表示生成用量。",
		"真实测试受服务端权限与业务策略控制。示例：elysia protocol test --operation generate --sample '<完整语义请求 JSON>' --base-url <URL> --api-key <key>。操作名称必须来自定义，流式由操作的传输声明决定。",
		"运行 validate、preview、verify；按结构化诊断修订。不能靠删工具、删字段、降低能力声明或缩减必要测试掩盖用户需要的能力。无法表达的新机制必须报告不支持。",
		"save 保存草稿与当前验证报告；已有草稿用 --expected <draft-hash> 防止覆盖并发编辑。保存不启用。验证通过后 activate --id <id> --hash <revision-hash> --expected <active-hash> 启用。",
		"read --id <id> 读取当前草稿与哈希；diff --id <id> --from <hash> --to <hash> 比较修订；rollback 使用与 activate 相同的验证门槛。",
		"离线验证与真实上游验证独立；HTTP 200 不能证明语义保真。协议映射不能改变网关授权规则，也不能托管客户端业务工具。",
	}, "\n")
}

// --- agent_remote_rest.go ---

func (s *Server) setupAgentRemoteRoutes(group *route.RouterGroup) {
	group.GET("/agent/sessions", s.listAgentSessionsFiltered)
	group.POST("/agent/sessions", s.remoteCreateAgentSession)
	group.GET("/agent/sessions/:id", s.adminGetAgentSession)
	group.PATCH("/agent/sessions/:id", s.adminUpdateAgentSession)
	group.DELETE("/agent/sessions/:id", s.adminDeleteAgentSession)
	group.POST("/agent/sessions/:id/restore-draft", s.adminRestoreAgentDraft)
	group.DELETE("/agent/sessions/:id/messages", s.adminClearAgentMessages)
	group.POST("/agent/sessions/:id/messages", s.adminSendAgentMessage)
	group.POST("/agent/sessions/:id/approve", s.adminApproveAgentAction)
	group.POST("/agent/sessions/:id/stop", s.adminStopAgentTurn)
}

// listAgentSessionsFiltered 会话列表（管理面板与 /api/agent 共用）：
// 可选 status 过滤（引擎运行态口径，先叠加后过滤）与 limit/offset 分页；
// 不带参数返回全量。total 恒为过滤后总数（分页前）。
func (s *Server) listAgentSessionsFiltered(ctx context.Context, c *app.RequestContext) {
	filter := remoteAgentListFilter{Status: strings.TrimSpace(c.Query("status"))}
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_limit", "limit 必须是正整数")
			return
		}
		filter.Limit = limit
	}
	if filter.Status != "" && filter.Status != agent.StatusIdle && filter.Status != agent.StatusRunning && filter.Status != agent.StatusWaitingApproval {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_status", "status 可选值：idle/running/waiting_approval")
		return
	}
	if raw := strings.TrimSpace(c.Query("offset")); raw != "" {
		offset, err := strconv.Atoi(raw)
		if err != nil || offset < 0 {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_offset", "offset 必须是非负整数")
			return
		}
		filter.Offset = offset
	}
	sessions, total, err := s.listRemoteAgentSessions(ctx, filter)
	if err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	items := make([]utils.H, 0, len(sessions))
	for i := range sessions {
		items = append(items, agentSessionView(&sessions[i]))
	}
	respondOK(ctx, c, utils.H{"items": items, "total": total})
}

// --- agent_routes.go ---

const (
	// AgentUsageKeyName 是 Agent 模型调用在统计页的 key_name 标签。
	AgentUsageKeyName = "AI 助手"
	// agentRelayMode 是 Agent 用量记录的 relay_mode 标记。
	agentRelayMode    = "agent-assist"
	agentMaxBodyBytes = 40 << 20 // 消息端点请求体上限（含附件 data URL）
	// sseKeepaliveInterval 是 SSE 空闲时的注释帧间隔。工具执行最长可达
	// 两分钟且期间零事件，中间代理会把静默连接掐断。
	sseKeepaliveInterval = 15 * time.Second
	agentTurnTimeout     = 10 * time.Minute
)

func (s *Server) setupAgentRoutes(admin *route.RouterGroup) {
	admin.GET("/agent/models", s.adminAgentModels)
	admin.POST("/agent/models/verify-tools", s.adminVerifyAgentTools)
	// 列表与远程 REST 面共用带过滤分页的内核；面板不带参数即全量。
	admin.GET("/agent/sessions", s.listAgentSessionsFiltered)
	admin.POST("/agent/sessions", s.adminCreateAgentSession)
	admin.GET("/agent/sessions/:id", s.adminGetAgentSession)
	admin.PATCH("/agent/sessions/:id", s.adminUpdateAgentSession)
	admin.DELETE("/agent/sessions/:id", s.adminDeleteAgentSession)
	admin.DELETE("/agent/sessions/:id/messages", s.adminClearAgentMessages)
	admin.POST("/agent/sessions/:id/messages", s.adminSendAgentMessage)
	admin.POST("/agent/sessions/:id/approve", s.adminApproveAgentAction)
	admin.POST("/agent/sessions/:id/stop", s.adminStopAgentTurn)
	admin.POST("/agent/sessions/:id/restore-draft", s.adminRestoreAgentDraft)
}

// protocolAgentEngine 惰性装配引擎（store 就绪后首次调用时构建）。
func (s *Server) protocolAgentEngine() *agent.Engine {
	s.agentEngineMu.Lock()
	defer s.agentEngineMu.Unlock()
	if s.agentEngineClosed {
		return nil
	}
	s.agentEngineOnce.Do(func() {
		if s.store == nil {
			return
		}
		// 工具面收敛：elysia_cli（elysia CLI 外壳）+ 两个引擎拦截型交互原语。
		// 业务处理器由独立 CLI 命令表复用；内置 Agent 只公布 elysia_cli
		// 以及 ask_user/update_plan 等会话专用工具。
		registry, err := agent.NewRegistry(&elysiaCLITool{server: s}, &updatePlanTool{}, &askUserTool{})
		if err != nil {
			s.logEvent("error").Err(err).Msg("agent engine tools unavailable")
			return
		}
		s.agentEngineInst = agent.NewEngine(
			newAgentStreamCaller(s),
			s.store,
			registry,
			newAgentUserContentRenderer(s),
			agentSystemPrompt,
			agent.Options{
				MaxModelCalls: agent.DefaultMaxModelCalls,
				// 运行配置页可改、热生效（会话级设置仍可逐会话覆盖）。
				ModelCallLimit: func() int { return s.config.ResolveAgentToolLoopLimit() },
				TurnTimeout:    agentTurnTimeout,
				ParseAsk:       parseAskQuestion,
			},
		)
		// 启动对账：上一进程崩溃/被杀遗留的 running 会话复位为 idle，否则
		// UI 会永远挡在不存在的轮次上（waiting_approval 保留可恢复）。
		s.agentEngineInst.ReconcileInterruptedSessions(context.Background())
	})
	return s.agentEngineInst
}

func (s *Server) requireAgentEngine(ctx context.Context, c *app.RequestContext) (*agent.Engine, bool) {
	if _, ok := s.requireStore(ctx, c); !ok {
		return nil, false
	}
	engine := s.protocolAgentEngine()
	if engine == nil {
		respondFail(ctx, c, http.StatusServiceUnavailable, "agent_unavailable", "Agent 引擎不可用（存储未就绪）")
		return nil, false
	}
	return engine, true
}

// agentSessionView 是对外（列表/详情）的会话视图：凭证只给布尔标记。
func agentSessionView(session *agent.Session) utils.H {
	return utils.H{
		"id": session.ID, "title": session.Title, "mode": session.Mode, "protocolId": session.ProtocolID,
		"seedConfig":     json.RawMessage(session.SeedConfig),
		"draftConfig":    json.RawMessage(session.DraftConfig),
		"definitionJSON": string(session.DraftConfig),
		"restoreJSON":    string(session.DraftRestore),
		"draftRestore":   json.RawMessage(session.DraftRestore),
		"settings":       session.Settings,
		"status":         session.Status,
		"pendingAction":  agent.MaskedPendingAction(session.PendingAction),
		"plan":           session.Plan,
		"planSummary":    session.PlanSummary,
		"userTurns":      session.UserTurns,
		"totalTokens":    session.TotalTokens,
		"createdAt":      session.CreatedAt.UTC().Format(time.RFC3339),
		"updatedAt":      session.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

type agentSessionCreatePayload struct {
	Title      string          `json:"title,omitempty"`
	Mode       string          `json:"mode,omitempty"`       // create（默认）| edit
	ProtocolID string          `json:"protocolId,omitempty"` // 编辑模式必填
	Settings   *agent.Settings `json:"settings,omitempty"`
}

func (s *Server) adminCreateAgentSession(ctx context.Context, c *app.RequestContext) {
	store, ok := s.requireStore(ctx, c)
	if !ok {
		return
	}
	var payload agentSessionCreatePayload
	if err := bindAdminJSON(c, &payload); err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	mode := strings.TrimSpace(payload.Mode)
	if mode == "" {
		mode = agent.ModeCreate
	}
	seed := ""
	protocolID := strings.TrimSpace(payload.ProtocolID)
	if mode == agent.ModeEdit {
		if protocolID == "" {
			respondFail(ctx, c, http.StatusBadRequest, "missing_protocol", "编辑模式必须指定 protocolId")
			return
		}
		service, err := s.protocolService()
		if err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
		draft, err := service.ReadDraft(ctx, protocolID)
		if err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
		seed = string(draft.Definition.Bytes())
	}
	if payload.Settings != nil {
		if err := normalizeAgentSettings(payload.Settings); err != nil {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_settings", err.Error())
			return
		}
	}
	upsert := storage.AgentSessionUpsert{
		Title:      strings.TrimSpace(payload.Title),
		Mode:       mode,
		ProtocolID: protocolID,
		SeedConfig: seed,
	}
	// 模型字段可不带：首条消息前 UI 会引导选择。
	if payload.Settings != nil {
		upsert.Settings = *payload.Settings
	}
	session, err := store.CreateAgentSession(ctx, upsert)
	if err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "create_failed", err.Error())
		return
	}
	respondOK(ctx, c, agentSessionView(session))
}

func (s *Server) adminGetAgentSession(ctx context.Context, c *app.RequestContext) {
	store, ok := s.requireStore(ctx, c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	session, err := store.GetAgentSession(ctx, id)
	if err != nil {
		respondAgentSessionReadError(ctx, c, id, err)
		return
	}
	messages, err := store.ListMessages(ctx, id)
	if err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "list_failed", err.Error())
		return
	}
	view := agentSessionView(session)
	if engine := s.protocolAgentEngine(); engine != nil {
		view["status"] = agent.ReconciledStatus(session.Status, engine.IsRunning(id))
	}
	respondOK(ctx, c, utils.H{"session": view, "messages": messages})
}

// respondAgentSessionReadError distinguishes missing rows from failed reads;
// a cancelled or unavailable store does not prove that a session was deleted.
func respondAgentSessionReadError(ctx context.Context, c *app.RequestContext, id string, err error) {
	if errors.Is(err, agent.ErrSessionNotFound) {
		respondFail(ctx, c, http.StatusNotFound, "not_found", fmt.Sprintf("会话 %q 不存在", id))
		return
	}
	respondFail(ctx, c, http.StatusInternalServerError, "session_read_failed", err.Error())
}

type agentSessionUpdatePayload struct {
	Title       *string              `json:"title,omitempty"`
	Settings    *agent.SettingsPatch `json:"settings,omitempty"`
	APIKey      *string              `json:"apiKey,omitempty"`
	ClearAPIKey bool                 `json:"clearApiKey,omitempty"`
}

func (s *Server) adminUpdateAgentSession(ctx context.Context, c *app.RequestContext) {
	store, ok := s.requireStore(ctx, c)
	if !ok {
		return
	}
	var payload agentSessionUpdatePayload
	if err := bindAdminJSON(c, &payload); err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if payload.Settings != nil && payload.Settings.MaxModelCalls != nil {
		value := *payload.Settings.MaxModelCalls
		if value < 0 || value > 100 {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_max_model_calls", "maxModelCalls 取值 0-100（0=默认）")
			return
		}
	}
	if payload.Settings != nil && payload.Settings.ThinkingEffort != nil {
		effort := strings.ToLower(strings.TrimSpace(*payload.Settings.ThinkingEffort))
		switch effort {
		case "", "low", "medium", "high", "xhigh", "max", "adaptive":
			*payload.Settings.ThinkingEffort = effort
		default:
			respondFail(ctx, c, http.StatusBadRequest, "invalid_effort", "thinkingEffort 可选值：low/medium/high/xhigh/max/adaptive")
			return
		}
	}
	session, err := store.UpdateAgentSessionSettings(ctx, strings.TrimSpace(c.Param("id")),
		payload.Title, payload.Settings, payload.APIKey, payload.ClearAPIKey)
	if err != nil {
		if errors.Is(err, agent.ErrSessionNotFound) {
			respondFail(ctx, c, http.StatusNotFound, "not_found", fmt.Sprintf("会话 %q 不存在", strings.TrimSpace(c.Param("id"))))
			return
		}
		respondFail(ctx, c, http.StatusInternalServerError, "update_failed", err.Error())
		return
	}
	respondOK(ctx, c, agentSessionView(session))
}

// remoteCreateAgentSession 建远程会话：未显式给出设置时继承最近会话，与
// MCP、A2A 的建会话一致。
func (s *Server) remoteCreateAgentSession(ctx context.Context, c *app.RequestContext) {
	if _, ok := s.requireStore(ctx, c); !ok {
		return
	}
	var payload agentSessionCreatePayload
	if err := bindAdminJSON(c, &payload); err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if payload.Settings != nil {
		if err := normalizeAgentSettings(payload.Settings); err != nil {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_settings", err.Error())
			return
		}
	}
	mode := strings.TrimSpace(payload.Mode)
	if mode == "" {
		mode = agent.ModeCreate
	}
	session, err := s.createRemoteAgentSession(ctx, payload.Title, mode, payload.ProtocolID, payload.Settings)
	if err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "create_failed", err.Error())
		return
	}
	respondOK(ctx, c, agentSessionView(session))
}

// normalizeAgentSettings 校验并归一新建会话携带的设置，口径与增量更新一致。
func normalizeAgentSettings(settings *agent.Settings) error {
	if settings.MaxModelCalls < 0 || settings.MaxModelCalls > 100 {
		return fmt.Errorf("maxModelCalls 取值 0-100（0=默认）")
	}
	effort := strings.ToLower(strings.TrimSpace(settings.ThinkingEffort))
	switch effort {
	case "", "low", "medium", "high", "xhigh", "max", "adaptive":
	default:
		return fmt.Errorf("thinkingEffort 可选值：low/medium/high/xhigh/max/adaptive")
	}
	settings.ThinkingEffort = effort
	return nil
}

// adminRestoreAgentDraft 把草稿回滚到最近一轮修改前的还原点。
func (s *Server) adminRestoreAgentDraft(ctx context.Context, c *app.RequestContext) {
	store, ok := s.requireStore(ctx, c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if engine := s.protocolAgentEngine(); engine != nil && engine.IsRunning(id) {
		respondFail(ctx, c, http.StatusConflict, "session_running", "会话轮次进行中，无法还原草稿")
		return
	}
	session, err := store.GetAgentSession(ctx, id)
	if err != nil {
		respondAgentSessionReadError(ctx, c, id, err)
		return
	}
	if len(session.DraftRestore) == 0 {
		respondFail(ctx, c, http.StatusConflict, "no_restore_point", "本会话还没有可用的草稿还原点")
		return
	}
	if err := store.UpdateSessionState(ctx, id, agent.SessionStateUpdate{DraftConfig: session.DraftRestore}); err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "restore_failed", err.Error())
		return
	}
	updated, err := store.GetAgentSession(ctx, id)
	if err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "restore_failed", err.Error())
		return
	}
	respondOK(ctx, c, agentSessionView(updated))
}

func (s *Server) adminDeleteAgentSession(ctx context.Context, c *app.RequestContext) {
	store, ok := s.requireStore(ctx, c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if engine := s.protocolAgentEngine(); engine != nil {
		engine.Stop(id) // 删除前停轮次
	}
	deleted, err := store.DeleteAgentSession(ctx, id)
	if err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "delete_failed", err.Error())
		return
	}
	if !deleted {
		respondFail(ctx, c, http.StatusNotFound, "not_found", fmt.Sprintf("会话 %q 不存在", id))
		return
	}
	respondOK(ctx, c, utils.H{"deleted": true})
}

// adminClearAgentMessages 清空（默认）或截断会话消息：afterSeq=0 即全清，
// 保留会话与草稿。
func (s *Server) adminClearAgentMessages(ctx context.Context, c *app.RequestContext) {
	store, ok := s.requireStore(ctx, c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	afterSeq := 0
	query, err := url.ParseQuery(string(c.URI().QueryString()))
	if err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_after_seq", "afterSeq 必须是唯一的非负整数")
		return
	}
	if values, exists := query["afterSeq"]; exists {
		if len(values) != 1 {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_after_seq", "afterSeq 必须是唯一的非负整数")
			return
		}
		afterSeq, err = strconv.Atoi(values[0])
		if err != nil || afterSeq < 0 {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_after_seq", "afterSeq 必须是唯一的非负整数")
			return
		}
	}
	if engine := s.protocolAgentEngine(); engine != nil && engine.IsRunning(id) {
		respondFail(ctx, c, http.StatusConflict, "session_running", "会话轮次进行中，请先停止")
		return
	}
	if err := store.TruncateMessages(ctx, id, afterSeq); err != nil {
		respondFail(ctx, c, http.StatusInternalServerError, "truncate_failed", err.Error())
		return
	}
	respondOK(ctx, c, utils.H{"cleared": true})
}

type agentMessagePayload struct {
	Content   string           `json:"content,omitempty"`
	Documents []agent.Document `json:"documents,omitempty"`
	// AfterSeq 非 0 时先截断 seq > afterSeq 的消息再发送（编辑重发/重试/
	// 重新生成共用）。
	AfterSeq *int `json:"afterSeq,omitempty"`
}

// adminSendAgentMessage 发送用户消息并流式返回轮次事件（SSE）。
func (s *Server) adminSendAgentMessage(ctx context.Context, c *app.RequestContext) {
	engine, ok := s.requireAgentEngine(ctx, c)
	if !ok {
		return
	}
	var payload agentMessagePayload
	if err := bindAgentStreamJSON(c, &payload); err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if payload.AfterSeq != nil {
		if *payload.AfterSeq < 0 {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_after_seq", "afterSeq 不能为负")
			return
		}
		if engine.IsRunning(id) {
			respondFail(ctx, c, http.StatusConflict, "session_running", "会话轮次进行中，无法截断重发")
			return
		}
		if err := s.store.TruncateMessages(ctx, id, *payload.AfterSeq); err != nil {
			respondFail(ctx, c, http.StatusInternalServerError, "truncate_failed", err.Error())
			return
		}
	}
	if payload.Content == "" && len(payload.Documents) == 0 && payload.AfterSeq == nil {
		respondFail(ctx, c, http.StatusBadRequest, "empty_message", "消息内容不能为空")
		return
	}
	input := &agent.UserContent{Text: payload.Content, Documents: payload.Documents}
	events, err := engine.RunTurn(ctx, id, input)
	if err != nil {
		respondAgentTurnError(ctx, c, err)
		return
	}
	s.streamAgentEvents(ctx, c, events)
}

type agentApprovePayload struct {
	Approved bool   `json:"approved"`
	BaseURL  string `json:"baseUrl,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
	Note     string `json:"note,omitempty"`
	// Answer 是 ask_user 提问的用户作答（question 型暂停专用）。
	Answer string `json:"answer,omitempty"`
}

// adminApproveAgentAction 审批待定动作并流式返回续跑事件（SSE）。
func (s *Server) adminApproveAgentAction(ctx context.Context, c *app.RequestContext) {
	engine, ok := s.requireAgentEngine(ctx, c)
	if !ok {
		return
	}
	var payload agentApprovePayload
	if err := bindAgentStreamJSON(c, &payload); err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	events, err := engine.ResumeApproval(ctx, id, agent.ApprovalDecision{
		Approved: payload.Approved, BaseURL: payload.BaseURL, APIKey: payload.APIKey, Note: payload.Note, Answer: payload.Answer,
	})
	if err != nil {
		respondAgentTurnError(ctx, c, err)
		return
	}
	s.streamAgentEvents(ctx, c, events)
}

func (s *Server) adminStopAgentTurn(ctx context.Context, c *app.RequestContext) {
	engine, ok := s.requireAgentEngine(ctx, c)
	if !ok {
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	stopped := engine.Stop(id)
	respondOK(ctx, c, utils.H{"stopped": stopped})
}

func respondAgentTurnError(ctx context.Context, c *app.RequestContext, err error) {
	status, code, message := agentTurnErrorInfo(err)
	respondFail(ctx, c, status, code, message)
}

// agentTurnErrorInfo 把引擎轮次错误归一化为 (HTTP 状态码, 错误码, 文案)。
// 管理面（gin）与 A2A 远程出口共用这一张映射表，新增引擎错误只改这里。
func agentTurnErrorInfo(err error) (int, string, string) {
	switch {
	case errors.Is(err, agent.ErrEngineClosed):
		return http.StatusServiceUnavailable, "agent_unavailable", "Agent 引擎正在停止"
	case errors.Is(err, agent.ErrSessionRunning):
		return http.StatusConflict, "session_running", "会话已有轮次进行中"
	case errors.Is(err, agent.ErrNoPendingApproval):
		return http.StatusConflict, "no_pending_approval", "会话没有等待审批的动作"
	case errors.Is(err, agent.ErrStalePending):
		return http.StatusConflict, "stale_pending", err.Error()
	case strings.Contains(err.Error(), "not found"):
		return http.StatusNotFound, "not_found", err.Error()
	default:
		// 模型就绪度拒绝（model_tools_disabled 等）带原因码透出，前端可
		// 以据此引导到「验证并启用」入口；其余按存储故障 500。
		var readiness agentReadinessError
		if errors.As(err, &readiness) {
			code := readiness.status.ReasonCode
			if code == "" {
				code = "model_not_ready"
			}
			return http.StatusBadRequest, code, readiness.status.Reason
		}
		return http.StatusInternalServerError, "turn_failed", err.Error()
	}
}

// bindAgentStreamJSON 消息/审批端点的请求体绑定（上限比普通管理端点大，
// 容纳附件 data URL）。
func bindAgentStreamJSON(c *app.RequestContext, target any) error {
	body, err := protocol.ReadBoundedBody(requestBody(c), agentMaxBodyBytes)
	if err != nil {
		return err
	}
	return sonic.ConfigStd.Unmarshal(body, target)
}

// streamAgentEvents 把引擎事件编码为 SSE 并转发。用量入账在模型调用层
// （agentStreamCaller.Call，成功与失败各记一条）；转发层不再重复观察。
func (s *Server) streamAgentEvents(ctx context.Context, c *app.RequestContext, events <-chan agent.Event) {
	writer := startSSE(c)
	write := func(event agent.Event) bool {
		encoded, err := sonic.ConfigStd.Marshal(event)
		if err != nil {
			return true
		}
		return writer.WriteEvent("", event.Type, encoded) == nil
	}
	// 连接断开即停止转发（轮次在引擎侧继续，刷新即可见结果）。空闲时
	// 发 SSE 注释帧保活：注释行不以 event/data 开头，前端解析器直接忽略。
	keepalive := time.NewTicker(sseKeepaliveInterval)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-keepalive.C:
			if writer.WriteKeepAlive() != nil {
				return
			}
		case event, ok := <-events:
			if !ok {
				return
			}
			if !write(event) {
				return
			}
		}
	}
}

// --- agent_stream_caller.go ---

const (
	agentStreamMaxOutputTokens = 8192
	agentCallTimeoutSec        = 300
)

type agentStreamCaller struct{ server *Server }

func newAgentStreamCaller(s *Server) *agentStreamCaller { return &agentStreamCaller{server: s} }
func applyAgentPermittedKey(ctx context.Context, store *storage.Store, model *storage.Model) error {
	return applyAgentPermittedKeyForProtocol(ctx, store, model, "")
}

func applyAgentPermittedKeyForProtocol(ctx context.Context, store *storage.Store, model *storage.Model, platform string) error {
	sources, err := store.ListSources(ctx)
	if err != nil {
		return fmt.Errorf("read model source permissions: %w", err)
	}
	for _, source := range sources {
		if source.ID != model.SourceID {
			continue
		}
		if platform != "" {
			model.Platform = platform
			if baseURL := source.EffectiveBaseURL(platform); baseURL != "" {
				model.BaseURL = baseURL
			}
		}
		effective := source.EffectiveKeys()
		if len(effective) == 0 {
			if len(source.APIKeys) > 0 {
				return fmt.Errorf("模型源 %q 没有启用的 API key", source.Name)
			}
			model.APIKey = ""
			return nil
		}
		for _, key := range effective {
			if key.KeyAllowsModel(model.Identifier()) && (platform == "" || key.KeyAllowsProtocol(platform)) {
				model.APIKey = key.Value
				return nil
			}
		}
		return fmt.Errorf("模型源 %q 的所有 key 都无权服务模型 %q（按 key 拉取分组或协议限定）", source.Name, model.Name)
	}
	return fmt.Errorf("model source %q is unavailable", model.SourceID)
}

func (c *agentStreamCaller) Call(ctx context.Context, req agent.CallRequest, cb agent.StreamCallbacks) (*agent.CallResult, error) {
	if err := c.server.protocolRuntimeError(); err != nil {
		return nil, err
	}
	store := c.server.store
	if store == nil {
		return nil, fmt.Errorf("sqlite store is unavailable")
	}
	model, found := findCustomProtocolTestModel(ctx, store, req.ModelSourceID, req.Model)
	if !found {
		if strings.TrimSpace(req.ModelSourceID) == "" || strings.TrimSpace(req.Model) == "" {
			// 会话未配置模型：给模型可行动的指引，而不是渲染成一串空引号。
			return nil, fmt.Errorf("会话未配置模型（模型源/模型名为空）——请提醒用户在会话设置中选择模型源与模型后重试")
		}
		return nil, fmt.Errorf("模型源 %q 下没有找到模型 %q（源不存在或模型清单未刷新；可用 elysia source ls / elysia model ls 核对，必要时 elysia source refresh 拉取）", req.ModelSourceID, req.Model)
	}
	if err := applyAgentPermittedKey(ctx, store, &model); err != nil {
		return nil, err
	}

	return c.callBoundProtocol(ctx, req, model, cb)
}

// --- remote_agent_service.go ---

const remoteAgentListMaxLimit = 200

// remoteAgentListFilter 会话列表查询参数。
type remoteAgentListFilter struct {
	Status string // 空=全部；idle|running|waiting_approval
	Limit  int    // 0=全量；否则钳到 [1, remoteAgentListMaxLimit]
	Offset int    // 负值按 0 处理
}

// listRemoteAgentSessions 列会话：先叠加 engine.IsRunning 的运行态口径
// （DB 值可能过期），再按状态过滤与分页；返回过滤后总数。
func (s *Server) listRemoteAgentSessions(ctx context.Context, filter remoteAgentListFilter) ([]agent.Session, int, error) {
	if s.store == nil {
		return nil, 0, errors.New("storage unavailable")
	}
	sessions, err := s.store.ListAgentSessions(ctx)
	if err != nil {
		return nil, 0, err
	}
	engine := s.protocolAgentEngine()
	statusFilter := strings.TrimSpace(filter.Status)
	filtered := make([]agent.Session, 0, len(sessions))
	for i := range sessions {
		if engine != nil {
			sessions[i].Status = agent.ReconciledStatus(sessions[i].Status, engine.IsRunning(sessions[i].ID))
		}
		if statusFilter != "" && sessions[i].Status != statusFilter {
			continue
		}
		filtered = append(filtered, sessions[i])
	}
	total := len(filtered)
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > total {
		offset = total
	}
	end := total
	if filter.Limit > 0 {
		if filter.Limit > remoteAgentListMaxLimit {
			filter.Limit = remoteAgentListMaxLimit
		}
		if end = offset + filter.Limit; end > total {
			end = total
		}
	}
	return filtered[offset:end], total, nil
}

// getRemoteAgentSession 会话详情（含消息）。
func (s *Server) getRemoteAgentSession(ctx context.Context, id string) (*agent.Session, []agent.Message, error) {
	if s.store == nil {
		return nil, nil, errors.New("storage unavailable")
	}
	session, err := s.store.GetAgentSession(ctx, strings.TrimSpace(id))
	if err != nil {
		return nil, nil, err
	}
	messages, err := s.store.ListMessages(ctx, session.ID)
	if err != nil {
		return nil, nil, err
	}
	// 与面板同一口径：库里残留的 running 在引擎已无此轮时按 idle 呈现。
	if engine := s.protocolAgentEngine(); engine != nil && session.Status == agent.StatusRunning && !engine.IsRunning(session.ID) {
		session.Status = agent.StatusIdle
	}
	return session, messages, nil
}

// createRemoteAgentSession 建会话（模式与协议种子校验同管理端点）。
func (s *Server) createRemoteAgentSession(ctx context.Context, title, mode, protocolID string, settings *agent.Settings) (*agent.Session, error) {
	if s.store == nil {
		return nil, errors.New("storage unavailable")
	}
	if settings != nil {
		if err := normalizeAgentSettings(settings); err != nil {
			return nil, err
		}
	}
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = agent.ModeCreate
	}
	seed := ""
	protocolID = strings.TrimSpace(protocolID)
	if mode == agent.ModeEdit {
		if protocolID == "" {
			return nil, errors.New("编辑模式必须指定 protocolId")
		}
		service, err := s.protocolService()
		if err != nil {
			return nil, err
		}
		draft, err := service.ReadDraft(ctx, protocolID)
		if err != nil {
			return nil, err
		}
		seed = string(draft.Definition.Bytes())
	}
	upsert := storage.AgentSessionUpsert{Title: strings.TrimSpace(title), Mode: mode, ProtocolID: protocolID, SeedConfig: seed}
	if settings != nil {
		upsert.Settings = *settings
	}
	s.inheritRecentSessionSettings(ctx, &upsert.Settings, settings == nil)
	return s.store.CreateAgentSession(ctx, upsert)
}

// inheritRecentSessionSettings 在远程面建会话时继承「最近更新的会话」的
// 模型/思考设置（调用方未显式给出时）。远程客户端（MCP create、A2A 新
// 线程）通常不了解模型配置；用户在 webui 选过一次后，后续远程会话开箱
// 即用，不再撞「模型源 "" 下没有找到模型」。settings 完全缺省
// （inheritAll）时连同权限档一起继承（单用户偏好）；显式传入时只补空缺
// 的模型/思考字段。
func (s *Server) inheritRecentSessionSettings(ctx context.Context, settings *agent.Settings, inheritAll bool) {
	recent, err := s.store.LatestAgentSession(ctx)
	if err != nil {
		return
	}
	base := recent.Settings
	base.TestAPIKeySet = false // 只读凭证标记，新会话没有测试凭证
	// PlanMode 是「本会话当前工作流状态」（等方案确认），不是用户偏好——
	// 继承它会让计划模式缠上之后所有远程新建的会话（写入永远被拒）。
	base.PlanMode = false
	// 「关闭 + 空档位」在旧版也是未设置时的缺省值，无法与显式关闭区分：
	// 继承时按未设置处理，新会话落到「不指定」。
	if base.ThinkingEnabled != nil && !*base.ThinkingEnabled && base.ThinkingEffort == "" {
		base.ThinkingEnabled = nil
	}
	if inheritAll {
		*settings = base
		return
	}
	if settings.ModelSourceID != "" || settings.ModelName != "" {
		return // 调用方显式指定了模型，其余字段尊重传入值
	}
	settings.ModelSourceID = base.ModelSourceID
	settings.ModelName = base.ModelName
	settings.ThinkingEnabled = base.ThinkingEnabled
	settings.ThinkingEffort = base.ThinkingEffort
}

// updateRemoteAgentSession 标题/设置增量更新（思考等级校验同管理端点）。
func (s *Server) updateRemoteAgentSession(ctx context.Context, id string, title *string, settings *agent.SettingsPatch) (*agent.Session, error) {
	if s.store == nil {
		return nil, errors.New("storage unavailable")
	}
	if settings != nil && settings.ThinkingEffort != nil {
		effort := strings.ToLower(strings.TrimSpace(*settings.ThinkingEffort))
		switch effort {
		case "", "low", "medium", "high", "xhigh", "max", "adaptive":
			*settings.ThinkingEffort = effort
		default:
			return nil, fmt.Errorf("thinkingEffort 可选值：low/medium/high/xhigh/max/adaptive")
		}
	}
	if settings != nil && settings.MaxModelCalls != nil {
		if v := *settings.MaxModelCalls; v < 0 || v > 100 {
			return nil, fmt.Errorf("maxModelCalls 取值 0-100（0=默认）")
		}
	}
	return s.store.UpdateAgentSessionSettings(ctx, strings.TrimSpace(id), title, settings, nil, false)
}

// startRemoteTurn 发送用户消息并启动轮次，返回事件流（消费至关闭即轮次终态）。
func (s *Server) startRemoteTurn(ctx context.Context, sessionID, text string, documents []agent.Document) (<-chan agent.Event, error) {
	engine := s.protocolAgentEngine()
	if engine == nil {
		return nil, errors.New("agent engine unavailable")
	}
	return engine.RunTurn(ctx, strings.TrimSpace(sessionID), &agent.UserContent{Text: text, Documents: documents})
}

// respondRemoteApproval 审批/提问作答/方案确认，续跑轮次。
func (s *Server) respondRemoteApproval(ctx context.Context, sessionID string, decision agent.ApprovalDecision) (<-chan agent.Event, error) {
	engine := s.protocolAgentEngine()
	if engine == nil {
		return nil, errors.New("agent engine unavailable")
	}
	return engine.ResumeApproval(ctx, strings.TrimSpace(sessionID), decision)
}

// stopRemoteTurn 停止进行中的轮次。
func (s *Server) stopRemoteTurn(sessionID string) bool {
	engine := s.protocolAgentEngine()
	if engine == nil {
		return false
	}
	return engine.Stop(strings.TrimSpace(sessionID))
}

// remoteTurnErrorInfo 把引擎轮次错误归一化为 (code, message)——A2A 出口
// 使用（MCP 原样透传 error）；状态码与映射表见 agentTurnErrorInfo。
func remoteTurnErrorInfo(err error) (string, string) {
	_, code, message := agentTurnErrorInfo(err)
	return code, message
}

// remoteTurnOutcome 聚合一轮的终态，MCP/A2A 的最终响应都从这里取材。
type remoteTurnOutcome struct {
	SessionID  string
	Status     string               // waiting_approval | idle（完成）| failed
	Reply      string               // 最后一条 assistant 消息文本
	Pending    *agent.PendingAction // 事件出口已脱敏
	Usage      *protocol.Usage
	Model      string
	DurationMs int64
	Rounds     int
	Error      string
	Retryable  bool
}

// remoteTurnStatusFailed 够不上会话状态的失败标记（collectRemoteTurn 产出）。
const remoteTurnStatusFailed = "failed"

// collectRemoteTurn 消费事件流到关闭。onEvent 可为 nil：MCP 用它发 progress
// 通知，A2A 用它映射状态/产物帧——聚合与转发一次遍历完成。
func collectRemoteTurn(sessionID string, events <-chan agent.Event, onEvent func(agent.Event)) remoteTurnOutcome {
	outcome := remoteTurnOutcome{SessionID: sessionID, Status: agent.StatusIdle}
	for event := range events {
		if onEvent != nil {
			onEvent(event)
		}
		switch event.Type {
		case agent.EventMessage:
			// 只记最后一条 assistant 消息：多轮工具循环里每轮模型调用各落
			// 一条，终稿即最后一条。
			if event.Message != nil && event.Message.Role == agent.RoleAssistant {
				var content agent.AssistantContent
				if sonic.ConfigStd.Unmarshal(event.Message.Content, &content) == nil {
					outcome.Reply = content.Text
				}
			}
		case agent.EventApprovalPending:
			outcome.Pending = event.Approval
		case agent.EventTurnDone:
			outcome.Usage = event.Usage
			outcome.Model = event.Model
			outcome.DurationMs = event.DurationMs
			outcome.Rounds = event.Rounds
		case agent.EventError:
			outcome.Error = event.Text
			outcome.Retryable = event.Retryable
		}
	}
	switch {
	case outcome.Error != "":
		outcome.Status = remoteTurnStatusFailed
	case outcome.Pending != nil:
		outcome.Status = agent.StatusWaitingApproval
	}
	return outcome
}
