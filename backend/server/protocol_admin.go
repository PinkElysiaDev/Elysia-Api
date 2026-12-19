package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/internal/routing"
	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/relay"
	"github.com/elysia-api/backend/storage"
)

// --- binding_evidence.go ---

type bindingConversionKey struct {
	sourceHash, targetHash, policyHash, contextHash string
}

type bindingConversionCheck struct {
	key        bindingConversionKey
	ingress    *protocol.Compiled
	upstream   *protocol.Compiled
	conversion *protocol.CompiledConversion
}

// Evidence freshness and generation resolve the same inheritance and provider
// context. A compiler version alone cannot prove an inherited policy is current.
func (s *Server) resolveBindingConversions(ctx context.Context, view conversionRegistry, policies []storage.ConversionPolicyRecord, bindings []storage.ProtocolBinding, binding storage.ProtocolBinding, references []config.ModelRef) ([]bindingConversionCheck, error) {
	upstream, _ := view.Pin(binding.Binding.ProtocolID)
	layers := bindings
	if binding.Kind == "source" {
		layers = slices.DeleteFunc(slices.Clone(bindings), func(entry storage.ProtocolBinding) bool { return entry.Kind == "model" })
	}
	checks := []bindingConversionCheck{}
	seen := map[bindingConversionKey]bool{}
	for _, id := range view.IDs() {
		ingress, _ := view.Pin(id)
		if !ingress.Supports(protocol.DecodeRequest) || (!ingress.Supports(protocol.EncodeResponse) && !ingress.Supports(protocol.EncodeEvent)) {
			continue
		}
		for _, model := range references {
			for name, operation := range upstream.OperationRoutes() {
				if (operation.Kind != "generate" && operation.Kind != "submit" && operation.Kind != "session") || !slices.Contains(binding.Binding.Transports, operation.Transport) || (binding.Binding.Operation != "" && binding.Binding.Operation != name) {
					continue
				}
				conversion, err := resolveGatewayConversion(policies, layers, ingress, upstream, model, name, operation.Transport)
				if err != nil {
					return nil, err
				}
				if err := s.loadProviderConversionEvidence(ctx, conversion, model, upstream); err != nil {
					return nil, err
				}
				if conversion.ContextDependent() {
					fullOp, _ := upstream.OperationReadOnly(name)
					conversion = conversion.WithVerificationContext(protocol.ConversionContext{Source: ingress.Identity(), Target: upstream.Identity(), Model: model.Identifier(), Operation: name, Transport: operation.Transport, Reasoning: binding.Binding.Reasoning, InterleavedThinking: fullOp.IsInterleavedThinking})
				}
				key := bindingConversionKey{ingress.Hash(), upstream.Hash(), conversion.Hash, conversion.ContextHash()}
				if !seen[key] {
					checks = append(checks, bindingConversionCheck{key: key, ingress: ingress, upstream: upstream, conversion: conversion})
					seen[key] = true
				}
			}
		}
	}
	return checks, nil
}

func hasBindingConversionEvidence(binding storage.ProtocolBinding, checks []bindingConversionCheck) bool {
	reports := map[bindingConversionKey][]protocol.CombinationReport{}
	for _, report := range binding.Combinations {
		if report.CompilerVersion == protocol.CompilerVersion {
			key := bindingConversionKey{report.SourceHash, report.TargetHash, report.PolicyHash, report.ContextHash}
			reports[key] = append(reports[key], report)
		}
	}
	for _, check := range checks {
		if len(reports[check.key]) == 0 || !check.upstream.HasRequestScopeEvidence(check.ingress, binding.Binding.Capabilities, reports[check.key]) {
			return false
		}
	}
	return true
}

func hasCurrentBindingRejection(binding storage.ProtocolBinding, err error) bool {
	for _, report := range binding.Combinations {
		if report.CompilerVersion != protocol.CompilerVersion || report.Fidelity != "rejected" || report.SourceHash != "" || report.TargetHash != "" {
			continue
		}
		for _, issue := range report.Issues {
			if issue.Code == protocol.VerificationRequired && issue.Path == "/binding" && issue.Reason == err.Error() {
				return true
			}
		}
	}
	return false
}

// --- protocol_binding.go ---

func (s *Server) adminProtocolBindings(ctx context.Context, c *app.RequestContext) {
	bindings, err := s.store.ListProtocolBindings(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, bindings)
}

func (s *Server) adminSaveProtocolBinding(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	var binding storage.ProtocolBinding
	if err := decodeProtocolAdminBody(ctx, c, &binding); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	policies, bindings, generation, err := s.store.ConversionSnapshot(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	if binding.Conversion != nil && binding.Conversion.PolicyID != "" {
		revisions, e := s.store.ConversionRevisions(ctx, binding.Conversion.PolicyID)
		if e != nil {
			respondProtocolError(ctx, c, e)
			return
		}
		for _, r := range revisions {
			if r.Hash == binding.Conversion.RevisionHash {
				if r.CompilerVersion != protocol.CompilerVersion {
					respondFail(ctx, c, http.StatusBadRequest, "verification_required", "conversion revision requires current verification")
					return
				}
				policies = append(policies, r)
				break
			}
		}
	}
	if binding.Unbound {
		binding.Binding = protocol.Binding{}
		binding.Combinations = nil
	} else {
		compiled, _ := service.Pin(binding.Binding.ProtocolID)
		issues := protocol.CheckBinding(binding.Binding, compiled)
		if binding.Kind == "group" {
			issues = protocol.CheckIngressBinding(binding.Binding, compiled)
		}
		if err := protocol.IssuesError(issues); err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
	}
	if err := s.checkProtocolBindingTarget(ctx, binding); err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_binding", err.Error())
		return
	}
	updates, err := s.prepareBindingUpdate(ctx, service.View(), policies, bindings, binding)
	if err != nil {
		respondFail(ctx, c, http.StatusBadRequest, "incompatible_binding", err.Error())
		return
	}
	if err := s.store.SaveManagedProtocolBindings(ctx, binding.Key(), updates, generation); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	for _, updated := range updates {
		if updated.Key() == binding.Key() {
			binding = updated
			break
		}
	}
	s.invalidateRouteCache()
	respondOK(ctx, c, binding)
}

func (s *Server) checkProtocolBindingTarget(ctx context.Context, binding storage.ProtocolBinding) error {
	groups := s.getGroups(ctx)
	if binding.Kind == "group" {
		for _, group := range groups {
			if group.ID != binding.GroupID {
				continue
			}
			canUseTools := group.ToolsCapable == nil || *group.ToolsCapable
			canUseMedia := group.VisionCapable == nil || *group.VisionCapable
			return checkBindingCapabilities(binding.Binding.Capabilities, canUseTools, canUseMedia)
		}
		return fmt.Errorf("model group does not exist")
	}
	if binding.Kind == "source" {
		sources, err := s.store.ListSources(ctx)
		if err != nil {
			return err
		}
		for _, source := range sources {
			if source.ID == binding.SourceID {
				return nil
			}
		}
		return fmt.Errorf("model source does not exist")
	}
	models, err := s.store.ListModelsFiltered(ctx, storage.ModelListFilter{ShouldIncludeDisabledSources: true})
	if err != nil {
		return err
	}
	for _, model := range models {
		if model.SourceID != binding.SourceID || model.ID != binding.ModelID {
			continue
		}
		return checkBindingCapabilities(binding.Binding.Capabilities, model.ToolsCapable, model.VisionCapable)
	}
	return fmt.Errorf("model binding target does not exist")
}

func checkBindingCapabilities(capabilities protocol.CapabilitySet, canUseTools, canUseMedia bool) error {
	if !canUseTools && hasToolCapability(capabilities) {
		return fmt.Errorf("binding declares tools disabled by the model or group")
	}
	if !canUseMedia && hasMediaCapability(capabilities) {
		return fmt.Errorf("binding declares media disabled by the model or group")
	}
	return nil
}

func selectProtocolBinding(bindings []storage.ProtocolBinding, model config.ModelRef) (storage.ProtocolBinding, bool) {
	targetProtocol := model.ProtocolID
	if targetProtocol == "" {
		targetProtocol, _ = storage.ProtocolIDFromPlatform(model.Platform)
	}
	var matchedSource *storage.ProtocolBinding
	var fallbackSource *storage.ProtocolBinding
	for _, entry := range bindings {
		if entry.SourceID != model.SourceID {
			continue
		}
		if entry.Kind == "model" && entry.ModelID == model.ID {
			return entry, true
		}
		if entry.Kind == "source" {
			value := entry
			if targetProtocol != "" && (entry.ProtocolID == targetProtocol || entry.Binding.ProtocolID == targetProtocol) {
				matchedSource = &value
			} else if fallbackSource == nil {
				fallbackSource = &value
			}
		}
	}
	if matchedSource != nil {
		return *matchedSource, true
	}
	if fallbackSource != nil {
		return *fallbackSource, true
	}
	return storage.ProtocolBinding{}, false
}

func hasToolCapability(capabilities protocol.CapabilitySet) bool {
	return capabilities[protocol.FunctionToolsCapability] || capabilities[protocol.FreeTextToolsCapability] || capabilities[protocol.ServerToolsCapability]
}

func hasMediaCapability(capabilities protocol.CapabilitySet) bool {
	return capabilities[protocol.ImagesCapability] || capabilities[protocol.AudioCapability] || capabilities[protocol.VideoCapability]
}

// --- protocol_binding_defaults.go ---

func protocolIDForPlatform(platform string) (string, error) {
	if strings.HasPrefix(platform, "custom:") && len(platform) > len("custom:") {
		return strings.TrimPrefix(platform, "custom:"), nil
	}
	return "", fmt.Errorf("platform %q requires an explicit verified protocol binding", platform)
}

func makeProtocolBinding(key storage.BindingKey, compiled *protocol.Compiled) storage.ProtocolBinding {
	capabilities := compiled.DeclaredCapabilities()
	transports := []protocol.Transport{}
	hasTransport := map[protocol.Transport]bool{}
	for _, operation := range compiled.OperationRoutes() {
		if operation.Kind != "generate" || hasTransport[operation.Transport] {
			continue
		}
		hasTransport[operation.Transport] = true
		transports = append(transports, operation.Transport)
	}
	sort.Slice(transports, func(i, j int) bool { return transports[i] < transports[j] })
	protoID := key.ProtocolID
	if key.Kind == "source" && protoID == "" {
		protoID = compiled.Identity().DefinitionID
	}
	return storage.ProtocolBinding{Kind: key.Kind, SourceID: key.SourceID, ModelID: key.ModelID, GroupID: key.GroupID, ProtocolID: protoID, Binding: protocol.Binding{ProtocolID: compiled.Identity().DefinitionID, RevisionHash: compiled.Hash(), Capabilities: capabilities, Transports: transports}}
}

// --- protocol_catalog.go ---

type enabledProtocol struct {
	ID                string                 `json:"id"`
	Name              string                 `json:"name"`
	Revision          string                 `json:"revision"`
	Preset            bool                   `json:"preset"`
	Directions        []protocol.Direction   `json:"directions"`
	Capabilities      protocol.CapabilitySet `json:"capabilities"`
	CanGenerate       bool                   `json:"canGenerate"`
	HasModelDiscovery bool                   `json:"hasModelDiscovery"`
	HasAgentPolicy    bool                   `json:"hasAgentPolicy"`
}

func (s *Server) adminEnabledProtocols(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	view := service.View()
	items := make([]enabledProtocol, 0, len(view.IDs()))
	for _, id := range view.IDs() {
		compiled, _ := view.Pin(id)
		item := enabledProtocol{ID: id, Name: compiled.SpecName(), Revision: compiled.Hash(), Preset: protocol.IsPresetProtocolID(id), Capabilities: compiled.DeclaredCapabilities(), HasAgentPolicy: compiled.HasAgentPolicy(), Directions: []protocol.Direction{}}
		for _, direction := range protocol.DirectionCatalog() {
			if compiled.Supports(direction) {
				item.Directions = append(item.Directions, direction)
			}
		}
		for _, operation := range compiled.OperationRoutes() {
			item.CanGenerate = item.CanGenerate || ((operation.Kind == "generate" || operation.Kind == "submit" || operation.Kind == "session") && compiled.Supports(protocol.EncodeRequest))
			item.HasModelDiscovery = item.HasModelDiscovery || operation.Kind == "models"
		}
		items = append(items, item)
	}
	respondOK(ctx, c, utils.H{"items": items})
}

// --- protocol_cli_commands.go ---

var protocolFlagUsage = map[string]string{
	"sample":    "完整输入 JSON；真实生成探测使用语义请求",
	"direction": "映射方向，取值以 protocol schema 为准",
	"sequence":  "将输入作为有序事件序列验证",
	"mode":      "mapping、session、task、models、count_tokens 或 agent",
	"model":     "计数预览的端点模型名（例如 Gemini 路径中的模型）",
	"sample-id": "定义中已声明的会话样例 ID",
	"operation": "定义中已声明的操作名",
	"kind":      "任务映射方向：decode、encode 或 control",
	"purpose":   "任务阶段：submit、status、result 或 cancel",
	"base-url":  "真实上游地址；仍受出站地址策略限制",
	"api-key":   "真实上游凭据；不写入验证报告",
	"expected":  "保存时为当前草稿哈希；启用/回滚时为当前活动哈希，用于检测并发修改",
	"id":        "协议 ID，区分大小写",
	"hash":      "不可变修订的内容哈希；省略时读取草稿",
	"section":   "schema 目录分区；省略时返回目录摘要",
	"type":      "schema 分区中的具体类型名",
	"from":      "比较的起始修订哈希",
	"to":        "比较的目标修订哈希",
}

// protocolCommands routes every authoring command to the shared versioned
// service. Imported configurations must be migrated before they can execute.
func protocolCommands() []*cliCommand {
	commands := []*cliCommand{}
	for _, spec := range []struct {
		action, summary, usage string
		flags                  []cliFlagSpec
	}{
		{"draft", "写入协议草稿并校验定义", "elysia protocol draft '<schemaVersion=5 spec/mapping JSON>'", nil},
		{"preview", "预览请求、响应、事件或工作流", "elysia protocol preview --sample '<JSON>' [--direction <direction>] [--sequence] [--mode mapping|session|task|models|count_tokens|agent] [--model <name>]", []cliFlagSpec{{name: "sample"}, {name: "direction"}, {name: "sequence", boolean: true}, {name: "mode"}, {name: "model"}, {name: "sample-id"}, {name: "operation"}, {name: "kind"}, {name: "purpose"}}},
		{"test", "验证真实上游契约（受权限策略控制）", "elysia protocol test --operation <id> --sample '<semantic request JSON>' [--base-url <URL>] [--api-key <key>]", []cliFlagSpec{{name: "operation"}, {name: "sample"}, {name: "base-url"}, {name: "api-key"}}},
		{"models", "按声明操作验证真实上游模型目录（受权限策略控制）", "elysia protocol models [--base-url <URL>] [--api-key <key>]", []cliFlagSpec{{name: "base-url"}, {name: "api-key"}}},
		{"save", "保存草稿与离线证据，不启用", "elysia protocol save [--expected <draft-hash>]", []cliFlagSpec{{name: "expected"}}},
		{"read", "读取协议草稿或不可变修订", "elysia protocol read --id <id> [--hash <revision-hash>]", []cliFlagSpec{{name: "id"}, {name: "hash"}}},
	} {
		action := spec.action
		for index := range spec.flags {
			spec.flags[index].usage = protocolFlagUsage[spec.flags[index].name]
		}
		command := &cliCommand{group: "protocol", name: action, summary: spec.summary, usage: spec.usage, flags: spec.flags, detail: protocolV2DraftDetail,
			handler: func(s *Server) CLIHandler { return &protocolV2Tool{server: s, action: action} },
		}
		if action == "draft" {
			command.positionals = []cliPositionalSpec{{"config", "完整 spec/mapping 协议包 JSON"}}
		}
		flags := append([]cliFlagSpec(nil), spec.flags...)
		command.mapper = func(inv *cliInvocation) (map[string]any, error) {
			params := map[string]any{}
			if action == "draft" {
				if len(inv.args) != 1 {
					return nil, fmt.Errorf("protocol draft requires one complete spec/mapping JSON package")
				}
				if err := inv.setJSONText(params, "config", inv.args[0]); err != nil {
					return nil, err
				}
			}
			for _, flag := range flags {
				key := flag.name
				switch key {
				case "base-url":
					key = "baseUrl"
				case "api-key":
					key = "apiKey"
				case "sample-id":
					key = "sample"
				case "sample":
					if inv.Has("sample") {
						if err := inv.setJSONText(params, "sampleRequest", inv.Str("sample")); err != nil {
							return nil, err
						}
					}
					continue
				}
				if flag.boolean {
					inv.setBool(params, flag.name, key)
				} else {
					inv.setStr(params, flag.name, key)
				}
			}
			return params, nil
		}
		commands = append(commands, command)
	}
	return append(commands, protocolV2Commands()...)
}

// --- protocol_diagnostics.go ---

type systemNodeStructure struct {
	Path       string            `json:"path"`
	Kind       protocol.NodeKind `json:"kind"`
	Metadata   []string          `json:"metadata,omitempty"`
	CacheCount int               `json:"cacheCount"`
}
type systemStructureDiagnostic struct {
	Before []systemNodeStructure `json:"before"`
	After  []systemNodeStructure `json:"after"`
}

func systemStructure(request *protocol.Request) []systemNodeStructure {
	if request == nil {
		return []systemNodeStructure{}
	}
	return systemContentStructure(slices.Values(request.Content))
}

func systemContentStructure(nodes iter.Seq[protocol.Node]) []systemNodeStructure {
	result := []systemNodeStructure{}
	var visit func(protocol.Node, string)
	visit = func(node protocol.Node, path string) {
		if len(result) >= 64 {
			return
		}
		item := systemNodeStructure{Path: path, Kind: node.Kind, CacheCount: len(node.Cache)}
		for _, field := range []struct {
			name    string
			present bool
		}{
			{"id", !node.ID.IsZero()}, {"status", !node.Status.IsZero()},
			{"attributes", len(node.Attributes) > 0}, {"cache", len(node.Cache) > 0}, {"resources", len(node.Resources) > 0},
		} {
			if field.present {
				item.Metadata = append(item.Metadata, field.name)
			}
		}
		result = append(result, item)
		for index, child := range node.Children {
			visit(child, fmt.Sprintf("%s/children/%d", path, index))
		}
	}
	index := 0
	for node := range nodes {
		if node.Role.IsString("system") || node.Role.IsString("developer") {
			visit(node, fmt.Sprintf("/content/%d", index))
		}
		index++
	}
	return result
}

func prepareCandidateRecord(record *usageRecord, candidate gatewayCandidate, clientStructure []systemNodeStructure) {
	setRecordModel(record, candidate.model, builtin.Platform("custom:"+candidate.binding.ProtocolID))
	record.UpstreamRevision, record.TargetEndpoint, record.TargetFormat = candidate.compiled.Hash(), candidate.operation.Path, candidate.binding.ProtocolID
	record.ConversionPolicyHash = protocol.ConversionHash(candidate.conversion)
	record.CacheSynthesis = candidateSynthesizesCache(candidate)
	record.SystemStructure = &systemStructureDiagnostic{Before: clientStructure}
}

// --- protocol_history_admin.go ---

func (s *Server) adminProtocolHistory(ctx context.Context, c *app.RequestContext) {
	items, err := s.store.ListProtocolHistory(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	for index := range items {
		items[index].Definition = protocol.Value{}
		items[index].RawDefinition = ""
	}
	respondOK(ctx, c, utils.H{"items": items})
}

func (s *Server) adminProtocolHistoryDetail(ctx context.Context, c *app.RequestContext) {
	item, err := s.store.ReadProtocolHistory(ctx, c.Param("archiveId"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	references, err := s.store.ProtocolRevisionReferences(ctx, item.ProtocolID, item.Hash)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	references = append(references, s.protocolUses.references(item.ProtocolID, item.Hash)...)
	report, err := s.store.ReadProtocolReport(ctx, item.ProtocolID, item.Hash)
	if err != nil && !errors.Is(err, protocol.ErrNotFound) && !errors.Is(err, storage.ErrCorruptProtocolRecord) {
		respondProtocolError(ctx, c, err)
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	result := utils.H{"item": item, "references": references, "report": report}
	if errors.Is(err, storage.ErrCorruptProtocolRecord) {
		result["reportError"] = err.Error()
	}
	// A repaired same-hash row now has fresh evidence. It is not evidence for
	// the damaged archived bytes.
	if item.Reason == "preset_repaired" || item.Reason == "preset_draft_replaced" {
		delete(result, "report")
	}
	if active, found := service.Pin(item.ProtocolID); found {
		result["currentHash"] = active.Hash()
		if changes, err := service.Diff(ctx, item.ProtocolID, item.Hash, active.Hash()); err == nil {
			result["changes"] = changes
		}
	}
	respondOK(ctx, c, result)
}

func (s *Server) adminRestoreProtocolHistory(ctx context.Context, c *app.RequestContext) {
	var input struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	item, err := s.store.ReadProtocolHistory(ctx, c.Param("archiveId"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	if strings.TrimSpace(input.ID) == item.ProtocolID {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_restore_id", "恢复必须使用新的协议 ID")
		return
	}
	if item.ReadError != "" {
		respondFail(ctx, c, http.StatusBadRequest, "corrupt_archive", "归档保留了损坏原文，请先修正定义再验证："+item.ReadError)
		return
	}
	fields, err := item.Definition.ReadObject()
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	identity, identityPath, err := protocol.ProtocolIdentityFields(fields)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	identity["id"] = protocol.StringValue(strings.TrimSpace(input.ID))
	if strings.TrimSpace(input.Name) != "" {
		identity["name"] = protocol.StringValue(strings.TrimSpace(input.Name))
	}
	if identityPath == "/spec" {
		fields["spec"], err = protocol.EncodeValue(identity)
		if err != nil {
			respondProtocolError(ctx, c, err)
			return
		}
	}
	definition, err := protocol.EncodeValue(fields)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	draft, issues, err := service.SaveDraft(ctx, strings.TrimSpace(input.ID), definition.Bytes(), "")
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	result := utils.H{"protocolId": draft.ProtocolID, "activated": false, "issues": issues}
	if protocol.IssuesError(issues) != nil {
		respondOK(ctx, c, result)
		return
	}
	revision, report, err := service.VerifyDraft(ctx, draft.ProtocolID, draft.Hash)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	result["report"], result["issues"] = report, report.Issues
	if !report.Passed {
		respondOK(ctx, c, result)
		return
	}
	activation, err := service.Activate(ctx, draft.ProtocolID, revision.Hash, "")
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	s.invalidateRouteCache()
	result["activated"], result["activation"] = true, activation
	respondOK(ctx, c, result)
}

func (s *Server) adminDeleteProtocolHistory(ctx context.Context, c *app.RequestContext) {
	item, err := s.store.ReadProtocolHistory(ctx, c.Param("archiveId"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	// 预置只读：preset_replaced 历史行是引擎更新的审计痕迹，不提供物理删除。
	if protocol.IsPresetProtocolID(item.ProtocolID) {
		respondFail(ctx, c, http.StatusBadRequest, "preset_readonly", "预置协议只读，历史版本随引擎更新保留")
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	err = s.protocolUses.exclusive(item.ProtocolID, item.Hash, func() error {
		return service.DeleteRetained(item.ProtocolID, item.Hash, func() error { return s.store.DeleteProtocolHistory(ctx, item.ID) })
	})
	if err != nil {
		if errors.Is(err, protocol.ErrRevisionConflict) {
			refs, lookupErr := s.store.ProtocolRevisionReferences(ctx, item.ProtocolID, item.Hash)
			if lookupErr == nil {
				refs = append(refs, s.protocolUses.references(item.ProtocolID, item.Hash)...)
				c.JSON(http.StatusConflict, utils.H{"ok": false, "error": utils.H{"code": "protocol_in_use", "message": "历史版本仍被引用，请解除依赖后重试", "references": refs}})
				return
			}
		}
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"deleted": true})
}

type protocolReferenceSnapshot struct {
	Baseline       string                      `json:"baseline"`
	References     []storage.ProtocolReference `json:"references"`
	AffectedModels []storage.ProtocolReference `json:"affectedModels"`
	bindings       []storage.ProtocolBinding
	sources        []storage.ModelSource
	models         []storage.Model
}

func (s *Server) protocolReferences(ctx context.Context, id string) (protocolReferenceSnapshot, error) {
	result := protocolReferenceSnapshot{References: []storage.ProtocolReference{}, AffectedModels: []storage.ProtocolReference{}}
	var err error
	result.Baseline, err = s.store.ProtocolUpgradeBaseline(ctx)
	if err != nil {
		return result, err
	}
	result.bindings, err = s.store.ListProtocolBindings(ctx)
	if err != nil {
		return result, err
	}
	result.sources, err = s.store.ListSources(ctx)
	if err != nil {
		return result, err
	}
	result.models, err = s.store.ListModelsFiltered(ctx, storage.ModelListFilter{ShouldIncludeDisabledSources: true})
	if err != nil {
		return result, err
	}
	seen := map[string]bool{}
	add := func(ref storage.ProtocolReference) {
		key := ref.Kind + "\x00" + ref.SourceID + "\x00" + ref.ID
		if !seen[key] {
			result.References = append(result.References, ref)
			seen[key] = true
		}
	}
	for _, binding := range result.bindings {
		if !binding.Unbound && binding.Binding.ProtocolID == id {
			ref := storage.ProtocolReference{Kind: binding.Kind, SourceID: binding.SourceID, ID: binding.ModelID}
			if binding.Kind == "group" {
				ref.ID = binding.GroupID
			}
			add(ref)
		}
	}
	targetPlatform := "custom:" + id
	for _, source := range result.sources {
		if sourceReferencesPlatform(source, targetPlatform) {
			add(storage.ProtocolReference{Kind: "source", SourceID: source.ID, Name: source.Name})
		}
	}
	for _, model := range result.models {
		isModelBoundToID := false
		hasModelOverride := false
		for _, b := range result.bindings {
			if b.Kind == "model" && b.SourceID == model.SourceID && b.ModelID == model.ID {
				hasModelOverride = true
				isModelBoundToID = !b.Unbound && b.Binding.ProtocolID == id
				break
			}
		}
		if !hasModelOverride {
			for _, b := range result.bindings {
				if b.Kind == "source" && b.SourceID == model.SourceID && !b.Unbound && b.Binding.ProtocolID == id {
					isModelBoundToID = true
					break
				}
			}
		}
		if strings.EqualFold(model.Platform, targetPlatform) {
			add(storage.ProtocolReference{Kind: "model", SourceID: model.SourceID, ID: model.ID, Name: model.Name})
		}
		if isModelBoundToID || strings.EqualFold(model.Platform, targetPlatform) {
			result.AffectedModels = append(result.AffectedModels, storage.ProtocolReference{Kind: "model", SourceID: model.SourceID, ID: model.ID, Name: model.Name})
		}
	}
	return result, nil
}

func sourceReferencesPlatform(source storage.ModelSource, targetPlatform string) bool {
	if strings.EqualFold(source.Platform, targetPlatform) {
		return true
	}
	for _, entry := range source.EffectiveProtocols() {
		if strings.EqualFold(entry.Platform, targetPlatform) {
			return true
		}
	}
	for _, entry := range source.FetchEndpoints {
		if strings.EqualFold(entry.Platform, targetPlatform) {
			return true
		}
	}
	for _, key := range source.APIKeys {
		for _, proto := range key.Protocols {
			if strings.EqualFold(proto, targetPlatform) {
				return true
			}
		}
	}
	return false
}

func (s *Server) adminProtocolReferences(ctx context.Context, c *app.RequestContext) {
	result, err := s.protocolReferences(ctx, c.Param("id"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, result)
}

func (s *Server) adminArchiveProtocol(ctx context.Context, c *app.RequestContext) {
	var input struct {
		Mode             string `json:"mode"`
		TargetProtocolID string `json:"targetProtocolId"`
		Baseline         string `json:"baseline"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	if input.Mode == "" {
		input.Mode = "block"
	}
	if input.Mode != "block" && input.Mode != "replace" && input.Mode != "unbind" {
		respondFail(ctx, c, http.StatusBadRequest, "invalid_mode", "请选择替换协议或取消绑定")
		return
	}
	id := c.Param("id")
	if protocol.IsPresetProtocolID(id) {
		respondFail(ctx, c, http.StatusBadRequest, "preset_readonly", "当前预置协议不能删除")
		return
	}
	snapshot, err := s.protocolReferences(ctx, id)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	if input.Baseline == "" || input.Baseline != snapshot.Baseline {
		respondProtocolError(ctx, c, protocol.ErrRevisionConflict)
		return
	}
	if input.Mode == "block" && len(snapshot.References) > 0 {
		c.JSON(http.StatusConflict, utils.H{"ok": false, "error": utils.H{"code": "protocol_in_use", "message": "请先替换协议或取消绑定", "references": snapshot.References}})
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	view := service.View()
	var target *protocol.Compiled
	replacement := ""
	if input.Mode == "replace" {
		if input.TargetProtocolID == id {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_target", "替换目标必须是其他已启用协议")
			return
		}
		target, _ = view.Pin(input.TargetProtocolID)
		if target == nil {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_target", "替换目标协议未启用")
			return
		}
		replacement = "custom:" + input.TargetProtocolID
		for _, source := range snapshot.sources {
			if sourceReferencesPlatform(source, "custom:"+id) && source.AutoFetchModels {
				if _, _, err := selectModelDiscovery(target); err != nil {
					respondProtocolError(ctx, c, err)
					return
				}
			}
		}
	}
	sourceHasOtherProtocols := func(sourceID string) bool {
		for _, src := range snapshot.sources {
			if src.ID != sourceID {
				continue
			}
			for _, entry := range src.EffectiveProtocols() {
				if !strings.EqualFold(entry.Platform, "custom:"+id) {
					return true
				}
			}
		}
		return false
	}
	updates := []storage.ProtocolBinding{}
	for _, ref := range snapshot.References {
		var entry storage.ProtocolBinding
		found := false
		for _, b := range snapshot.bindings {
			if b.Kind != ref.Kind || b.SourceID != ref.SourceID {
				continue
			}
			if ref.Kind == "source" && b.Binding.ProtocolID == id {
				entry, found = b, true
				break
			}
			if (ref.Kind == "model" && b.ModelID == ref.ID) || (ref.Kind == "group" && b.GroupID == ref.ID) {
				entry, found = b, true
				break
			}
		}
		// A compatibility platform label may still name the old protocol even
		// while an explicit binding overrides it. Preserve that independent contract.
		if found && (entry.Unbound || entry.Binding.ProtocolID != id) {
			updates = append(updates, entry)
			continue
		}
		if ref.Kind == "source" && input.Mode == "unbind" && sourceHasOtherProtocols(ref.SourceID) {
			// Multi-protocol source still retains other active protocols; ArchiveProtocol deletes only the archived protocol binding.
			continue
		}
		if !found {
			entry = storage.ProtocolBinding{Kind: ref.Kind, SourceID: ref.SourceID}
			if ref.Kind == "model" {
				entry.ModelID = ref.ID
			}
			if ref.Kind == "group" {
				entry.GroupID = ref.ID
			}
		}
		if input.Mode == "unbind" {
			entry.Unbound = true
			entry.ProtocolID = ""
			entry.Binding = protocol.Binding{}
			entry.Combinations = nil
		} else if target != nil {
			if !found {
				entry = makeProtocolBinding(entry.Key(), target)
				if entry.Kind == "model" {
					for _, model := range snapshot.models {
						if model.SourceID == entry.SourceID && model.ID == entry.ModelID {
							entry.Binding.Capabilities = maps.Clone(entry.Binding.Capabilities)
							for cap := range entry.Binding.Capabilities {
								if (!model.ToolsCapable && strings.HasPrefix(string(cap), "tools.")) || (!model.VisionCapable && (cap == protocol.ImagesCapability || cap == protocol.AudioCapability || cap == protocol.VideoCapability)) {
									delete(entry.Binding.Capabilities, cap)
								}
							}
						}
					}
				}
			}
			entry.Binding.ProtocolID, entry.Binding.RevisionHash = input.TargetProtocolID, target.Hash()
			if entry.Kind == "source" {
				entry.ProtocolID = input.TargetProtocolID
			}
			issues := protocol.CheckBinding(entry.Binding, target)
			if entry.Kind == "group" {
				issues = protocol.CheckIngressBinding(entry.Binding, target)
			}
			if err := protocol.IssuesError(issues); err != nil {
				respondProtocolError(ctx, c, err)
				return
			}
			if err := s.checkProtocolBindingTarget(ctx, entry); err != nil {
				respondProtocolError(ctx, c, err)
				return
			}
			if entry.Kind != "group" {
				entry.Combinations, err = s.verifyGatewayBinding(ctx, view, entry, id)
				if err != nil {
					respondProtocolError(ctx, c, err)
					return
				}
				if !hasPassingGatewayCombination(entry.Combinations) {
					respondProtocolError(ctx, c, fmt.Errorf("替换协议未通过入口兼容性验证"))
					return
				}
			}
		}
		updates = append(updates, entry)
	}
	err = service.RemoveActive(id, func() error { return s.store.ArchiveProtocol(ctx, id, input.Baseline, replacement, updates) })
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	s.invalidateRouteCache()
	respondOK(ctx, c, utils.H{"archived": true})
}

// --- protocol_model_catalog.go ---

func (s *Server) serveModelCatalog(ctx context.Context, c *app.RequestContext, compiled *protocol.Compiled, path string) bool {
	for name, operation := range compiled.OperationRoutes() {
		if operation.Kind != "models" || operation.Method != string(c.Method()) {
			continue
		}
		if _, matches := protocol.MatchOperationPath(operation.Path, path); !matches {
			continue
		}
		if !compiled.CanEncodeModelPage(name) {
			s.writeIngressError(ctx, c, &builtin.GatewayError{Class: builtin.ErrorClassInvalidRequest, Status: http.StatusNotFound, Message: "protocol has no declared client catalog operation"})
			return true
		}
		groups := s.getGroups(ctx)
		page := protocol.ModelPage{Models: make([]protocol.DiscoveredModel, 0, len(groups))}
		for _, group := range groups {
			if group.Enabled && s.tokenAllowsGroup(ctx, c, group.Name) {
				page.Models = append(page.Models, protocol.DiscoveredModel{ID: group.Name, Name: group.Name, MaxTokens: group.MaxTokens})
			}
		}
		output, err := compiled.EncodeModelPage(ctx, name, page)
		if err != nil {
			s.writeIngressError(ctx, c, &builtin.GatewayError{Class: builtin.ErrorClassServer, Message: "client model catalog could not be encoded"})
			s.logEvent("error").Err(err).Str("protocol", compiled.Identity().DefinitionID).Msg("client model catalog encoding failed")
			return true
		}
		c.Data(http.StatusOK, "application/json", output.Bytes())
		return true
	}
	return false
}

func (s *Server) servePublicModelCatalog(ctx context.Context, c *app.RequestContext) {
	selection, ok := s.requireIngress(c)
	if !ok {
		return
	}
	if !s.serveModelCatalog(ctx, c, selection.compiled, selection.path) {
		s.writeIngressError(ctx, c, &builtin.GatewayError{Class: builtin.ErrorClassInvalidRequest, Status: http.StatusNotFound, Message: "protocol has no matching client catalog operation"})
	}
}

// --- protocol_probe.go ---

type protocolProbeInput struct {
	Definition protocol.Value   `json:"definition"`
	Request    protocol.Request `json:"request"`
	Operation  string           `json:"operation"`
	BaseURL    string           `json:"baseUrl"`
	APIKey     string           `json:"apiKey"`
}

type protocolProbeResult struct {
	Report   protocol.VerificationReport `json:"report"`
	Response *protocol.Response          `json:"response,omitempty"`
	Models   []protocol.DiscoveredModel  `json:"models,omitempty"`
}

func (s *Server) probeProtocol(ctx context.Context, input protocolProbeInput) (*protocolProbeResult, error) {
	service, err := s.protocolService()
	if err != nil {
		return nil, err
	}
	compiled, issues := service.Validate(input.Definition.Bytes())
	if err := protocol.IssuesError(issues); err != nil {
		return nil, err
	}
	offline := protocol.Verify(ctx, compiled)
	if !offline.Passed {
		return nil, protocol.IssuesError(offline.Issues)
	}
	operation, exists := compiled.Operations()[input.Operation]
	if !exists || (operation.Kind != "generate" && operation.Kind != "models") || operation.Transport == protocol.WebSocket {
		return nil, fmt.Errorf("select a declared HTTP generation or model discovery operation; sessions and tasks require their own workflow")
	}
	var model string
	if operation.Kind == "generate" {
		if err := input.Request.Model.Decode(&model); err != nil || model == "" {
			return nil, fmt.Errorf("generation probe requires an explicit semantic request and model")
		}
	}
	endpoint := sha256.Sum256([]byte(input.BaseURL))
	ref := config.ModelRef{ID: model, Name: model, BaseURL: input.BaseURL, APIKey: input.APIKey, SourceID: hex.EncodeToString(endpoint[:])}
	scope := modelProtocolScope(ref)
	result := &protocolProbeResult{}
	var runErr error
	if operation.Kind == "models" {
		result.Models, runErr = s.discoverProtocolModels(ctx, compiled, input.BaseURL, input.APIKey)
	} else {
		binding := protocol.Binding{ProtocolID: compiled.Identity().DefinitionID, RevisionHash: compiled.Hash(), Capabilities: compiled.Capabilities(protocol.EncodeRequest), Transports: []protocol.Transport{operation.Transport}, Operation: input.Operation}
		candidate := gatewayCandidate{model: ref, compiled: compiled, binding: binding, operation: operation, operationName: input.Operation, scope: scope}
		request, err := candidate.prepareProbeRequest(ctx, &input.Request)
		runErr = err
		if runErr == nil {
			result.Response, runErr = s.collectProtocolGeneration(ctx, candidate, request, nil, nil)
		}
	}
	report := protocol.VerificationReport{DefinitionHash: compiled.Hash(), CompilerVersion: protocol.CompilerVersion, SamplesHash: compiled.SamplesHash(), Kind: protocol.UpstreamVerification, VerifiedAt: time.Now().UTC(), Passed: runErr == nil, Target: &scope, Checks: []protocol.VerificationCheck{{SampleID: input.Operation, Direction: protocol.DecodeResponse, Passed: runErr == nil, Reason: "Observed " + operation.Kind + " contract for this target only; does not prove other operations, all capabilities or cache hits."}}}
	if runErr != nil {
		var conversion *protocol.ConversionError
		if errors.As(runErr, &conversion) {
			report.Issues = conversion.Issues
		} else {
			report.Issues = []protocol.ConversionIssue{{Code: protocol.UpstreamContractViolation, Severity: protocol.SeverityError, Protocol: compiled.Identity(), Stage: "upstream_probe", Path: "/", Reason: "Upstream request failed; verify the target, credentials and declared contract."}}
		}
	}
	// Store metadata only; credentials and captured model output stay out of reports.
	// 预置只读：探测证据只落在当前激活（shipped）修订上。旧政策遗留的预置
	// draft 不能借 test 探测把已废弃的编辑重新写回修订历史；探针结果本身
	// 仍照常返回给调用方。
	if id := compiled.Identity().DefinitionID; protocol.IsPresetProtocolID(id) {
		activated, err := s.activeRevisionHash(ctx, id)
		if err != nil {
			return nil, err
		}
		if activated != compiled.Hash() {
			result.Report = report
			return result, nil
		}
	}
	revision := protocol.Revision{ProtocolID: compiled.Identity().DefinitionID, Hash: compiled.Hash(), Definition: input.Definition, CreatedAt: report.VerifiedAt}
	if err := s.store.SaveProtocolRevision(ctx, revision); err != nil {
		return nil, err
	}
	if err := s.store.SaveProtocolReport(ctx, revision.ProtocolID, revision.Hash, report); err != nil {
		return nil, err
	}
	result.Report = report
	return result, nil
}

func (candidate *gatewayCandidate) prepareProbeRequest(ctx context.Context, request *protocol.Request) (*protocol.Request, error) {
	conversion, err := protocol.ResolveConversionForPair(candidate.compiled, candidate.compiled, protocol.DefaultConversionPolicy(candidate.compiled, candidate.compiled))
	if err != nil {
		return nil, err
	}
	candidate.conversion = conversion
	return conversion.Request(ctx, request, candidate.conversionContext(candidate.compiled, false), nil)
}

func (s *Server) activeRevisionHash(ctx context.Context, id string) (string, error) {
	activations, err := s.store.ListProtocolActivations(ctx)
	if err != nil {
		return "", err
	}
	for _, activation := range activations {
		if activation.ProtocolID == id {
			return activation.RevisionHash, nil
		}
	}
	return "", nil
}

func (s *Server) adminProtocolProbe(ctx context.Context, c *app.RequestContext) {
	var input protocolProbeInput
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	result, err := s.probeProtocol(ctx, input)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, result)
}

func (s *Server) adminProtocolUpstreamReports(ctx context.Context, c *app.RequestContext) {
	if _, ok := s.requireProtocolService(ctx, c); !ok {
		return
	}
	reports, err := s.store.ListProtocolUpstreamReports(ctx, c.Param("id"), c.Param("hash"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, reports)
}

// --- protocol_refresh.go ---

var requiredPresetIDs = []string{protocol.PresetChatCompletionsID, protocol.PresetResponsesID, protocol.PresetAnthropicID, protocol.PresetGeminiID}

func (s *Server) refreshProtocolRuntime(ctx context.Context, service *protocol.Service) error {
	return s.refreshProtocolRuntimeScope(ctx, service, false)
}

// One recovery path serves startup and reload. The first pass reads only current
// records; a changing plan is rebuilt under a baseline before it can commit.
// Healthy restarts never fingerprint historical definitions or create backups.
func (s *Server) refreshProtocolRuntimeScope(ctx context.Context, service *protocol.Service, isPresetOnly bool) error {
	compilation := service.NewCompilationSession()
	defer compilation.Close()
	return s.refreshProtocolCompilation(ctx, compilation, isPresetOnly)
}

func (s *Server) refreshAndPublishProtocols(ctx context.Context, service *protocol.Service, isPresetOnly bool) error {
	compilation := service.NewCompilationSession()
	if err := s.refreshProtocolCompilation(ctx, compilation, isPresetOnly); err != nil {
		compilation.Close()
		return err
	}
	return compilation.ReloadAvailable(ctx, requiredPresetIDs...)
}

func (s *Server) refreshProtocolCompilation(ctx context.Context, compilation *protocol.CompilationSession, isPresetOnly bool) error {
	started := time.Now()
	plan, definitions, changed, err := s.prepareProtocolRefresh(ctx, compilation, isPresetOnly)
	if err != nil || !changed {
		return err
	}
	// The baselines hash whole tables, protocol history included. A healthy
	// restart changes nothing, so they are only read when a plan will commit.
	baseline, err := s.store.ProtocolUpgradeBaseline(ctx)
	if err != nil {
		return err
	}
	evidence, err := s.store.ProtocolRefreshEvidenceBaseline(ctx)
	if err != nil {
		return err
	}
	plan.Baseline, plan.EvidenceBaseline = baseline, evidence
	if len(plan.Bindings) > 0 {
		policies, bindings, _, err := s.store.ConversionSnapshot(ctx)
		if err != nil {
			return err
		}
		// Verification needs the entire inheritance chain, even when only one
		// binding is being refreshed. Persist only the affected bindings.
		selected := map[storage.BindingKey]bool{}
		before := map[storage.BindingKey]string{}
		for _, binding := range plan.Bindings {
			selected[binding.Key()] = true
		}
		scope := conversionBindingScope{keys: selected, isolate: true}
		for i, b := range bindings {
			raw, err := sonic.ConfigStd.Marshal(b)
			if err != nil {
				return err
			}
			before[b.Key()] = string(raw)
			if scope.includes(b.Key()) {
				if compiled := definitions[b.Binding.ProtocolID]; compiled != nil && !b.Unbound {
					bindings[i].Binding.RevisionHash = compiled.Hash()
				}
			}
		}
		verified, err := s.verifyConversionBindings(ctx, conversionDefinitions(definitions), policies, bindings, scope)
		if err != nil {
			return err
		}
		plan.Bindings = nil
		for _, b := range verified {
			raw, err := sonic.ConfigStd.Marshal(b)
			if err != nil {
				return err
			}
			if scope.includes(b.Key()) && before[b.Key()] != string(raw) {
				plan.Bindings = append(plan.Bindings, b)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.store.RefreshProtocolRuntime(ctx, plan); err != nil {
		return fmt.Errorf("protocol recovery commit: %w", err)
	}
	s.logProtocolRefresh(plan, isPresetOnly, started)
	return nil
}

func (s *Server) logProtocolRefresh(plan storage.ProtocolUpgrade, presetsOnly bool, started time.Time) {
	var refreshed, definitions, reports int
	for _, entry := range plan.Revisions {
		if !entry.Refresh.Changed() {
			continue
		}
		refreshed++
		hasDefinitionChange := entry.Refresh.Revision || entry.Refresh.RepairPreset
		message := "protocol state restored"
		if entry.Refresh.Report {
			reports++
			message = "protocol evidence refreshed"
		}
		if hasDefinitionChange {
			definitions++
			message = "protocol definition restored"
		}
		if protocol.IsPresetProtocolID(entry.Revision.ProtocolID) {
			s.logEvent("info").Str("protocol_id", entry.Revision.ProtocolID).Str("compiler", protocol.CompilerVersion).
				Bool("revision", hasDefinitionChange).Bool("evidence", entry.Refresh.Report).
				Bool("activation", entry.Refresh.Activation).Bool("draft", entry.Refresh.Draft).Msg(message)
		}
	}
	stage := "runtime_refresh"
	if presetsOnly {
		stage = "preset_recovery"
	}
	s.logEvent("info").Str("stage", stage).Str("compiler", protocol.CompilerVersion).
		Int("protocol_count", refreshed).Int("definition_count", definitions).Int("evidence_count", reports).
		Int("binding_count", len(plan.Bindings)).Int("rejection_count", len(plan.Rejections)).
		Int64("duration_ms", time.Since(started).Milliseconds()).Msg("protocol refresh completed")
}

func recoverableProtocolRead(err error) bool {
	return errors.Is(err, protocol.ErrNotFound) || errors.Is(err, storage.ErrCorruptProtocolRecord)
}

type protocolRefreshPlan struct {
	store       protocolRefreshRepository
	context     context.Context
	compilation *protocol.CompilationSession
	upgrade     storage.ProtocolUpgrade
	definitions map[string]*protocol.Compiled
	activations map[string]protocol.Activation
	hasChanges  bool
}

type protocolRefreshRepository interface {
	protocol.LegacyRevisionRepository
	ReadProtocolRevision(context.Context, string, string) (protocol.Revision, error)
	ReadProtocolReport(context.Context, string, string) (protocol.VerificationReport, error)
	ReadProtocolDraft(context.Context, string) (protocol.Draft, error)
	CheckDSL2Archive(context.Context, string, string, protocol.Value, bool) error
}

func (plan *protocolRefreshPlan) ensureProtocol(id string, value protocol.Value, isPreset bool) error {
	var migration *storage.ProtocolRevisionMigration
	var compiled *protocol.Compiled
	var issues []protocol.ConversionIssue
	if isPreset {
		compiled, issues = plan.compilation.CompilePreset(id, value)
	} else {
		migrated, receipt, err := plan.compilation.MigratePackage(value)
		if err != nil {
			return err
		}
		if receipt != nil {
			previous := plan.activations[id].RevisionHash
			versions, err := plan.store.LegacyProtocolCompilerVersions(plan.context, id, previous)
			if err != nil {
				return err
			}
			if !plan.compilation.LegacyRevisionMatches(protocol.Revision{ProtocolID: id, Hash: previous, Definition: value}, versions) {
				return fmt.Errorf("%w: protocol %s legacy source does not match its stored content hash", storage.ErrCorruptProtocolRecord, id)
			}
			if err := plan.store.CheckDSL2Archive(plan.context, id, previous, value, false); err != nil {
				return err
			}
			migration = &storage.ProtocolRevisionMigration{PreviousHash: previous, Receipt: *receipt}
			value = migrated
		}
		compiled, issues = plan.compilation.Compile(value)
	}
	if err := protocol.IssuesError(issues); err != nil {
		return fmt.Errorf("protocol %s compile: %w", id, err)
	}
	if compiled.Identity().DefinitionID != id {
		return fmt.Errorf("%w: protocol %s identity mismatch", storage.ErrCorruptProtocolRecord, id)
	}
	a, isActive := plan.activations[id]
	if !isPreset && migration == nil && a.RevisionHash != compiled.Hash() {
		return fmt.Errorf("%w: protocol %s stored hash mismatch", storage.ErrCorruptProtocolRecord, id)
	}
	writes := &storage.ProtocolRefreshWrite{}
	revision, err := plan.store.ReadProtocolRevision(plan.context, id, compiled.Hash())
	if err != nil && !recoverableProtocolRead(err) {
		return err
	}
	if errors.Is(err, protocol.ErrNotFound) {
		writes.Revision = true
	} else if errors.Is(err, storage.ErrCorruptProtocolRecord) {
		if !isPreset {
			return err
		}
		writes.RepairPreset = isPreset
	} else if isPreset && revision.Definition != value && !storage.EquivalentProtocolDefinition(revision.Definition, value) {
		stored, issues := plan.compilation.Compile(revision.Definition)
		writes.RepairPreset = protocol.IssuesError(issues) != nil || stored.Identity().DefinitionID != id || stored.Hash() != compiled.Hash()
	}
	if writes.Revision || writes.RepairPreset {
		revision = protocol.Revision{ProtocolID: id, Hash: compiled.Hash(), Definition: value, CreatedAt: time.Now().UTC()}
	}
	if migration != nil {
		if revision.Definition != value {
			return fmt.Errorf("%w: protocol %s persisted revision does not match the migration target digest", storage.ErrCorruptProtocolRecord, id)
		}
	}
	writes.Activation = !isActive || a.RevisionHash != compiled.Hash() || a.Generation < 1 || a.ActivatedAt.IsZero()
	report, err := plan.store.ReadProtocolReport(plan.context, id, compiled.Hash())
	if err != nil && !recoverableProtocolRead(err) {
		return err
	}
	if err == nil && !isPreset && !report.Passed && report.IsCurrent(compiled.Hash(), protocol.CompilerVersion, compiled.SamplesHash()) {
		return protocol.IssuesError(protocol.CanActivate(compiled, report))
	}
	if err != nil || writes.RepairPreset || protocol.IssuesError(protocol.CanActivate(compiled, report)) != nil {
		report = protocol.Verify(plan.context, compiled)
		if err := plan.context.Err(); err != nil {
			return err
		}
		if err := protocol.IssuesError(protocol.CanActivate(compiled, report)); err != nil {
			if !isPreset && migration == nil {
				plan.upgrade.Rejections = append(plan.upgrade.Rejections, storage.ProtocolUpgradeRejection{ProtocolID: id, Report: report})
				plan.hasChanges = true
			}
			return fmt.Errorf("protocol %s offline verification: %w", id, err)
		}
		writes.Report = true
	}
	draft, err := plan.store.ReadProtocolDraft(plan.context, id)
	if err != nil && !recoverableProtocolRead(err) {
		return err
	}
	if err != nil && !isPreset && !errors.Is(err, protocol.ErrNotFound) {
		return err
	}
	// Preserve unrelated operator drafts. A corrupt preset draft or a draft
	// still following the replaced preset is archived before replacement.
	isDamagedDraft := false
	if err == nil && isPreset && draft.Hash == compiled.Hash() && !storage.EquivalentProtocolDefinition(draft.Definition, value) {
		// Omitted defaults and explicitly encoded defaults are both valid.
		// Only identity/hash corruption warrants replacing a current draft.
		draftCompiled, issues := plan.compilation.Compile(draft.Definition)
		isDamagedDraft = protocol.IssuesError(issues) != nil || draftCompiled.Hash() != draft.Hash || draftCompiled.Identity().DefinitionID != id
	}
	writes.Draft = err != nil || (isPreset && ((a.RevisionHash != compiled.Hash() && draft.Hash == a.RevisionHash) || isDamagedDraft))
	if writes.Draft {
		draft = protocol.Draft{ProtocolID: id, Hash: compiled.Hash(), Definition: value, UpdatedAt: time.Now().UTC()}
	}
	plan.upgrade.Revisions = append(plan.upgrade.Revisions, storage.ProtocolUpgradeRevision{Revision: revision, Report: report, Draft: draft, Refresh: writes, Migration: migration})
	plan.definitions[id] = compiled
	plan.hasChanges = plan.hasChanges || writes.Changed()
	return nil
}

func (s *Server) prepareProtocolRefresh(ctx context.Context, compilation *protocol.CompilationSession, isPresetOnly bool) (storage.ProtocolUpgrade, map[string]*protocol.Compiled, bool, error) {
	plan := &protocolRefreshPlan{store: s.store, context: ctx, compilation: compilation, definitions: map[string]*protocol.Compiled{}}
	fail := func(err error) (storage.ProtocolUpgrade, map[string]*protocol.Compiled, bool, error) {
		return plan.upgrade, plan.definitions, false, err
	}
	active, err := s.store.ListProtocolActivations(ctx)
	if err != nil {
		return fail(err)
	}
	activations := map[string]protocol.Activation{}
	for _, a := range active {
		activations[a.ProtocolID] = a
	}
	shipped, err := builtin.Packages()
	if err != nil {
		return fail(err)
	}
	plan.activations = activations
	// Presets always start from embedded content, never from damaged stored data.
	for _, value := range shipped {
		// ensureProtocol owns the full package compilation and validation.
		var identity struct {
			Spec struct {
				ID string `json:"id"`
			} `json:"spec"`
		}
		if err := value.Decode(&identity); err != nil {
			return fail(err)
		}
		if err := plan.ensureProtocol(identity.Spec.ID, value, true); err != nil {
			return fail(fmt.Errorf("preset %s recovery: %w", identity.Spec.ID, err))
		}
	}
	for _, id := range requiredPresetIDs {
		if plan.definitions[id] == nil {
			return fail(fmt.Errorf("preset %s is missing from embedded packages", id))
		}
	}
	if !isPresetOnly {
		for _, a := range active {
			if protocol.IsPresetProtocolID(a.ProtocolID) {
				continue
			}
			r, err := s.store.ReadProtocolRevision(ctx, a.ProtocolID, a.RevisionHash)
			if err != nil {
				if !recoverableProtocolRead(err) {
					return fail(err)
				}
				continue
			}
			if err := plan.ensureProtocol(a.ProtocolID, r.Definition, false); err != nil {
				if ctx.Err() != nil {
					return fail(ctx.Err())
				}
				var conversion *protocol.ConversionError
				if !errors.As(err, &conversion) && !errors.Is(err, storage.ErrCorruptProtocolRecord) {
					return fail(err)
				}
				compilation.RecordUnavailable(a.ProtocolID, a.RevisionHash, err)
				s.logEvent("error").Str("protocol_id", a.ProtocolID).Err(err).Msg("custom protocol unavailable")
			} else {
				compilation.RecordUnavailable(a.ProtocolID, a.RevisionHash, nil)
			}
		}
		legacyDrafts, err := s.store.ListLegacyProtocolDrafts(ctx)
		if err != nil {
			return fail(err)
		}
		for _, draft := range legacyDrafts {
			if protocol.IsPresetProtocolID(draft.ProtocolID) {
				continue
			}
			migrated, err := compilation.MigrateDraft(ctx, draft)
			if err != nil {
				var conversion *protocol.ConversionError
				if !errors.As(err, &conversion) {
					return fail(err)
				}
				s.logEvent("error").Str("protocol_id", draft.ProtocolID).Err(err).Msg("custom protocol draft migration rejected")
				continue
			}
			if migrated.Migration != nil {
				if err := s.store.CheckDSL2Archive(ctx, draft.ProtocolID, migrated.Migration.SourceDigest, draft.Definition, true); err != nil {
					if !errors.Is(err, storage.ErrCorruptProtocolRecord) {
						return fail(err)
					}
					s.logEvent("error").Str("protocol_id", draft.ProtocolID).Err(err).Msg("custom protocol draft archive conflicts with migration source")
					continue
				}
				plan.upgrade.DraftMigrations = append(plan.upgrade.DraftMigrations, storage.ProtocolDraftMigration{PreviousHash: draft.Hash, Draft: migrated})
				plan.hasChanges = true
			}
		}
	}
	// Missing presets can be committed independently of custom protocol bindings.
	if isPresetOnly {
		return plan.upgrade, plan.definitions, plan.hasChanges, nil
	}
	policies, bindings, _, err := s.store.ConversionSnapshot(ctx)
	if err != nil {
		return fail(err)
	}
	models, err := s.store.ListModelsFiltered(ctx, storage.ModelListFilter{ShouldIncludeDisabledSources: true})
	if err != nil {
		return fail(err)
	}
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		return fail(err)
	}
	sourceKeys := routing.IndexSources(sources)
	for _, b := range bindings {
		c := plan.definitions[b.Binding.ProtocolID]
		if b.Unbound || c == nil {
			continue
		}
		needsRefresh := bindingNeedsProtocolRefresh(b, plan.definitions)
		if !needsRefresh && b.Kind != "group" {
			checks, err := s.resolveBindingConversions(ctx, conversionDefinitions(plan.definitions), policies, bindings, b, s.bindingModelReferences(b, models, sourceKeys))
			if err != nil {
				if ctx.Err() != nil {
					return fail(ctx.Err())
				}
				// Reuse an identical current rejection, but retry when its cause changes.
				needsRefresh = !hasCurrentBindingRejection(b, err)
			} else {
				needsRefresh = !hasBindingConversionEvidence(b, checks)
			}
		}
		if !needsRefresh {
			continue
		}
		plan.hasChanges = true
		b.Binding.RevisionHash = c.Hash()
		plan.upgrade.Bindings = append(plan.upgrade.Bindings, b)
	}
	return plan.upgrade, plan.definitions, plan.hasChanges, nil
}

func bindingNeedsProtocolRefresh(b storage.ProtocolBinding, definitions map[string]*protocol.Compiled) bool {
	if b.Binding.RevisionHash != definitions[b.Binding.ProtocolID].Hash() {
		return true
	}
	if b.Kind == "group" {
		return false
	}
	if len(b.Combinations) == 0 {
		return true
	}
	covered := map[string]bool{}
	for _, r := range b.Combinations {
		if r.CompilerVersion != protocol.CompilerVersion {
			return true
		}
		// A current whole-binding rejection is itself stable evidence. A
		// capability/operation change is checked by its management write path.
		if r.SourceHash == "" && r.TargetHash == "" && r.Fidelity == "rejected" {
			return false
		}
		if r.TargetHash != definitions[b.Binding.ProtocolID].Hash() {
			return true
		}
		covered[r.SourceHash] = true
	}
	for _, c := range definitions {
		if c.Supports(protocol.DecodeRequest) && c.Supports(protocol.EncodeResponse) && !covered[c.Hash()] {
			return true
		}
	}
	return false
}

// --- protocol_revision_admin.go ---

func (s *Server) protocolService() (*protocol.Service, error) {
	return s.loadProtocolService(true)
}

func (s *Server) loadProtocolService(shouldReload bool) (*protocol.Service, error) {
	s.protocolServiceOnce.Do(func() {
		compiler, err := relay.NewProtocolCompiler(protocol.DefaultLimits())
		if err != nil {
			s.protocolServiceErr = err
			return
		}
		if s.store == nil {
			s.protocolServiceErr = fmt.Errorf("protocol revision storage is unavailable")
			return
		}
		service, err := protocol.NewService(compiler, s.store)
		if err != nil {
			s.protocolServiceErr = err
			return
		}
		s.protocolServiceInst = service
		if !shouldReload {
			return
		}
		if err := service.Reload(context.Background()); err != nil {
			// The management service remains available to repair invalid/stale
			// revisions; no invalid definition is published to the registry.
			if isMissingProtocolEvidence(err) {
				s.logEvent("info").Str("compiler", protocol.CompilerVersion).Err(err).Msg("protocol evidence refresh required")
			} else {
				s.logEvent("error").Str("compiler", protocol.CompilerVersion).Err(err).Msg("protocol registry requires repair")
			}
		}
	})
	return s.protocolServiceInst, s.protocolServiceErr
}

func isMissingProtocolEvidence(err error) bool {
	var failure *protocol.ConversionError
	return errors.Is(err, protocol.ErrNotFound) && errors.As(err, &failure) &&
		len(failure.Issues) == 1 && failure.Issues[0].Code == protocol.VerificationRequired && failure.Issues[0].Path == "/verification"
}

func (s *Server) requireProtocolService(ctx context.Context, c *app.RequestContext) (*protocol.Service, bool) {
	service, err := s.protocolService()
	if err != nil {
		respondProtocolError(ctx, c, err)
		return nil, false
	}
	return service, true
}

func (s *Server) setupProtocolRevisionRoutes(admin *route.RouterGroup) {
	group := admin.Group("/protocols")
	s.registerConversionPolicyRoutes(group)
	group.GET("", s.adminProtocolDrafts)
	group.GET("/enabled", s.adminEnabledProtocols)
	group.GET("/schema", s.adminProtocolSchemaV2)
	group.GET("/history", s.adminProtocolHistory)
	group.GET("/history/:archiveId", s.adminProtocolHistoryDetail)
	group.POST("/history/:archiveId/restore", s.adminRestoreProtocolHistory)
	group.DELETE("/history/:archiveId", s.adminDeleteProtocolHistory)
	group.GET("/:id/references", s.adminProtocolReferences)
	group.POST("/:id/archive", s.adminArchiveProtocol)
	group.POST("/validate", s.adminProtocolValidate)
	group.POST("/migrate", s.adminProtocolMigrate)
	group.POST("/preview", s.adminProtocolPreviewV2)
	group.POST("/test", s.adminProtocolProbe)
	group.POST("/reload", s.adminProtocolReload)
	group.POST("/combinations", s.adminProtocolCombination)
	group.GET("/bindings", s.adminProtocolBindings)
	group.PUT("/bindings", s.adminSaveProtocolBinding)
	group.GET("/:id/draft", s.adminProtocolDraft)
	group.PUT("/:id/draft", s.adminProtocolSaveDraft)
	group.POST("/:id/verify", s.adminProtocolVerifyDraft)
	group.GET("/:id/revisions", s.adminProtocolRevisions)
	group.GET("/:id/revisions/:hash", s.adminProtocolRevision)
	group.GET("/:id/revisions/:hash/upstream-reports", s.adminProtocolUpstreamReports)
	group.POST("/:id/revisions/:hash/verify", s.adminProtocolVerifyRevision)
	group.GET("/:id/diff", s.adminProtocolRevisionDiff)
	group.POST("/:id/activate", s.adminProtocolActivate)
	group.POST("/:id/rollback", s.adminProtocolRollback)
}

func readProtocolAdminBody(ctx context.Context, c *app.RequestContext) (result []byte, err error) {
	defer func() { err = protocolManagementInputError(err) }()
	limit := protocolAdminMaxBodyBytes
	if protocolPreviewPath(string(c.Path())) {
		limit = protocol.PreviewEnvelopeLimit(ctx)
	}
	body, err := io.ReadAll(io.LimitReader(requestBody(c), int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > limit {
		return nil, fmt.Errorf("protocol request exceeds body limit")
	}
	return body, nil
}

func decodeProtocolAdminBody(ctx context.Context, c *app.RequestContext, target any) (err error) {
	defer func() { err = protocolManagementInputError(err) }()
	body, err := readProtocolAdminBody(ctx, c)
	if err != nil {
		return err
	}
	decoder := sonic.ConfigStd.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("expected one JSON document")
	}
	return nil
}

func protocolManagementInputError(err error) error {
	if err == nil {
		return nil
	}
	var conversion *protocol.ConversionError
	if errors.As(err, &conversion) {
		return err
	}
	return protocol.IssuesError([]protocol.ConversionIssue{{Code: protocol.InvalidInput, Severity: protocol.SeverityError, Stage: "management", Path: "/", Reason: err.Error(), Suggestion: "Supply a valid request using the current protocol management schema."}})
}

func respondProtocolError(ctx context.Context, c *app.RequestContext, err error) {
	status, code := protocolErrorStatus(err), "protocol_service_error"
	if code == "protocol_service_error" {
		if errors.Is(err, protocol.ErrRevisionConflict) {
			code = "revision_conflict"
		} else if errors.Is(err, protocol.ErrNotFound) {
			code = "not_found"
		}
	}
	var conversion *protocol.ConversionError
	if errors.As(err, &conversion) {
		status, code = http.StatusBadRequest, "invalid_protocol"
		c.JSON(status, utils.H{"ok": false, "error": utils.H{"code": code, "message": err.Error(), "issues": conversion.Issues}})
		return
	}
	respondFail(ctx, c, status, code, err.Error())
}

// protocolErrorStatus is the HTTP status a protocol service error answers with.
func protocolErrorStatus(err error) int {
	var conversion *protocol.ConversionError
	switch {
	case errors.As(err, &conversion):
		return http.StatusBadRequest
	case errors.Is(err, protocol.ErrRevisionConflict):
		return http.StatusConflict
	case errors.Is(err, protocol.ErrNotFound):
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func (s *Server) adminProtocolDrafts(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	drafts, err := service.ListDrafts(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	active, err := service.Activations(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	migrated, err := s.store.ListMigratedProtocolIDs(ctx)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	loaded := make(map[string]string, len(active))
	for _, activation := range active {
		if pinned, exists := service.Pin(activation.ProtocolID); exists {
			loaded[activation.ProtocolID] = pinned.Hash()
		}
	}
	failures := service.View().Failures()
	for _, id := range requiredPresetIDs {
		if loaded[id] == "" {
			failures[id] = "预置未成功加载，请重新加载协议并检查启动日志"
		}
	}
	result := utils.H{"drafts": drafts, "active": active, "loaded": loaded, "presets": requiredPresetIDs, "runtimeFailures": failures, "runtimeReady": s.protocolRuntimeReady.Load(), "migrated": migrated}
	if failure := s.protocolStartupFailure.Load(); failure != nil {
		result["startupFailure"] = failure
	}
	if reason := s.protocolRuntimeFailure.Load(); reason != nil {
		result["runtimeError"] = *reason
	}
	respondOK(ctx, c, result)
}

func (s *Server) adminProtocolSchemaV2(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if ok {
		respondOK(ctx, c, service.Schema())
	}
}

func (s *Server) adminProtocolValidate(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	body, err := readProtocolAdminBody(ctx, c)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	compiled, issues := service.Validate(body)
	result := utils.H{"valid": compiled != nil, "issues": issues}
	if compiled != nil {
		result["hash"], result["identity"] = compiled.Hash(), compiled.Identity()
	}
	respondOK(ctx, c, result)
}

func (s *Server) adminProtocolDraft(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	draft, err := service.ReadDraft(ctx, c.Param("id"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	c.Header("ETag", `"`+draft.Hash+`"`)
	respondOK(ctx, c, draft)
}

func (s *Server) adminProtocolMigrate(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	body, err := readProtocolAdminBody(ctx, c)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	value, err := protocol.ParseValue(body)
	if err != nil {
		respondProtocolError(ctx, c, protocol.IssuesError([]protocol.ConversionIssue{{Code: protocol.InvalidDefinition, Severity: protocol.SeverityError, Stage: "compile", Path: "/", Reason: err.Error()}}))
		return
	}
	definition, _, receipt, issues := service.PrepareAuthoredPackage(value)
	valid := protocol.IssuesError(issues) == nil
	result := utils.H{"valid": valid, "issues": issues}
	if valid {
		result["definition"], result["migration"] = definition, receipt
	}
	respondOK(ctx, c, result)
}

func (s *Server) adminProtocolSaveDraft(ctx context.Context, c *app.RequestContext) {
	body, err := readProtocolAdminBody(ctx, c)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	s.saveProtocolDraft(ctx, c, c.Param("id"), body)
}

func (s *Server) saveProtocolDraft(ctx context.Context, c *app.RequestContext, id string, body []byte) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	expected := strings.Trim(string(c.GetHeader("If-Match")), `"`)
	draft, issues, err := service.SaveDraft(ctx, id, body, expected)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	c.Header("ETag", `"`+draft.Hash+`"`)
	respondOK(ctx, c, utils.H{"draft": draft, "issues": issues, "activated": false})
}

func (s *Server) adminProtocolVerifyDraft(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	var input struct {
		DraftHash string `json:"draftHash"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	revision, report, err := service.VerifyDraft(ctx, c.Param("id"), input.DraftHash)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"revision": revision, "report": report})
}

// protocolRevisionItem adds the compiler of the newest offline evidence, so the
// panel can mark a revision that must be verified again before activation.
type protocolRevisionItem struct {
	protocol.Revision
	CompilerVersion string `json:"compilerVersion,omitempty"`
}

func (s *Server) adminProtocolRevisions(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	revisions, err := service.Revisions(ctx, c.Param("id"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	compilers, err := s.store.ProtocolRevisionCompilers(ctx, c.Param("id"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	items := make([]protocolRevisionItem, 0, len(revisions))
	for _, revision := range revisions {
		items = append(items, protocolRevisionItem{Revision: revision, CompilerVersion: compilers[revision.Hash]})
	}
	respondOK(ctx, c, utils.H{"items": items})
}

func (s *Server) adminProtocolRevision(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	revision, err := service.ReadRevision(ctx, c.Param("id"), c.Param("hash"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	report, err := service.ReadReport(ctx, c.Param("id"), c.Param("hash"))
	if err != nil && !errors.Is(err, protocol.ErrNotFound) {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"revision": revision, "report": report})
}

func (s *Server) adminProtocolVerifyRevision(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	report, err := service.VerifyRevision(ctx, c.Param("id"), c.Param("hash"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, report)
}

func (s *Server) adminProtocolActivate(ctx context.Context, c *app.RequestContext) {
	s.adminProtocolSelectRevision(ctx, c, false)
}

func (s *Server) adminProtocolRollback(ctx context.Context, c *app.RequestContext) {
	s.adminProtocolSelectRevision(ctx, c, true)
}

func (s *Server) adminProtocolSelectRevision(ctx context.Context, c *app.RequestContext, rollback bool) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	var input struct {
		RevisionHash   string `json:"revisionHash"`
		ExpectedActive string `json:"expectedActive"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	selectRevision := service.Activate
	if rollback {
		selectRevision = service.Rollback
	}
	activation, err := selectRevision(ctx, c.Param("id"), input.RevisionHash, input.ExpectedActive)
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	s.invalidateRouteCache()
	respondOK(ctx, c, activation)
}

func (s *Server) adminProtocolReload(ctx context.Context, c *app.RequestContext) {
	if err := s.loadProtocolRuntime(ctx); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"reloaded": true})
}

func (s *Server) adminProtocolRevisionDiff(ctx context.Context, c *app.RequestContext) {
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	changes, err := service.Diff(ctx, c.Param("id"), c.Query("from"), c.Query("to"))
	if err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, utils.H{"changes": changes})
}

func (s *Server) adminProtocolPreviewV2(ctx context.Context, c *app.RequestContext) {
	var budgetOK bool
	ctx, budgetOK = s.pinProtocolRequest(ctx, c)
	if !budgetOK {
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	var input protocol.PreviewInput
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	respondOK(ctx, c, service.PreviewWorkflow(ctx, input))
}

func (s *Server) adminProtocolCombination(ctx context.Context, c *app.RequestContext) {
	var budgetOK bool
	ctx, budgetOK = s.pinProtocolRequest(ctx, c)
	if !budgetOK {
		return
	}
	service, ok := s.requireProtocolService(ctx, c)
	if !ok {
		return
	}
	var input struct {
		Ingress          json.RawMessage            `json:"ingress"`
		ConversionPolicy *protocol.ConversionPolicy `json:"conversionPolicy,omitempty"`
		Capabilities     protocol.CapabilitySet     `json:"capabilities,omitempty"`
		Upstream         json.RawMessage            `json:"upstream"`
	}
	if err := decodeProtocolAdminBody(ctx, c, &input); err != nil {
		respondProtocolError(ctx, c, err)
		return
	}
	ingress, first := service.Validate(input.Ingress)
	upstream, second := service.Validate(input.Upstream)
	if issues := append(first, second...); protocol.IssuesError(issues) != nil {
		respondProtocolError(ctx, c, protocol.IssuesError(issues))
		return
	}
	if input.ConversionPolicy != nil {
		conversion, err := protocol.ResolveConversionForPair(ingress, upstream, protocol.DefaultConversionPolicy(ingress, upstream), *input.ConversionPolicy)
		if err != nil {
			respondFail(ctx, c, http.StatusBadRequest, "invalid_conversion_policy", err.Error())
			return
		}
		respondOK(ctx, c, protocol.VerifyBindingCombination(ctx, ingress, upstream, input.Capabilities, conversion))
		return
	}
	respondOK(ctx, c, protocol.VerifyCombination(ctx, ingress, upstream))
}

// --- protocol_revision_uses.go ---

type protocolRevisionUses struct {
	mu     sync.RWMutex
	counts map[string]*atomic.Int64
}

func (uses *protocolRevisionUses) acquire(id, hash string) func() {
	key := id + "/" + hash
	uses.mu.RLock()
	counter := uses.counts[key]
	if counter != nil {
		counter.Add(1)
		uses.mu.RUnlock()
		return func() { uses.release(key, counter) }
	}
	uses.mu.RUnlock()

	uses.mu.Lock()
	if uses.counts == nil {
		uses.counts = map[string]*atomic.Int64{}
	}
	counter = uses.counts[key]
	if counter == nil {
		counter = &atomic.Int64{}
		uses.counts[key] = counter
	}
	counter.Add(1)
	uses.mu.Unlock()
	return func() { uses.release(key, counter) }
}

// release drops the counter once nothing uses the revision, so revisions that
// served traffic do not stay in the table for the life of the process. An
// acquire that found this counter before the drop is seen by the recheck.
func (uses *protocolRevisionUses) release(key string, counter *atomic.Int64) {
	if counter.Add(-1) != 0 {
		return
	}
	uses.mu.Lock()
	if uses.counts[key] == counter && counter.Load() == 0 {
		delete(uses.counts, key)
	}
	uses.mu.Unlock()
}
func (uses *protocolRevisionUses) references(id, hash string) []storage.ProtocolReference {
	uses.mu.RLock()
	defer uses.mu.RUnlock()
	items := []storage.ProtocolReference{}
	if counter := uses.counts[id+"/"+hash]; counter != nil {
		if count := counter.Load(); count > 0 {
			items = append(items, storage.ProtocolReference{Kind: "in_flight", ID: fmt.Sprint(count), Name: "进行中的请求或会话"})
		}
	}
	return items
}
func (uses *protocolRevisionUses) exclusive(id, hash string, commit func() error) error {
	uses.mu.Lock()
	defer uses.mu.Unlock()
	if counter := uses.counts[id+"/"+hash]; counter != nil && counter.Load() > 0 {
		return protocol.ErrRevisionConflict
	}
	return commit()
}
