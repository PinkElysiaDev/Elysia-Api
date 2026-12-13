package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"unsafe"

	"github.com/elysia-api/backend/protocol/native"
	"github.com/elysia-api/backend/protocol/wire"
)

// InspectNativeIR returns the protocol-agnostic native IR extracted from this
// compiled package's DSL 3 AST, schemas, and stream declarations.
func (compiled *Compiled) InspectNativeIR() native.CompiledIR {
	if compiled.nativeIR != nil {
		ir := *compiled.nativeIR
		ir.Metadata = compiled.InspectNativeMetadata()
		return ir
	}
	return native.CompiledIR{Metadata: compiled.InspectNativeMetadata()}
}

// HasNativeCodec reports whether this compiled revision has either an AOT-compiled
// or runtime-specialized native codec attached.
func (compiled *Compiled) HasNativeCodec() bool {
	return compiled != nil && compiled.nativeCodec != nil &&
		(compiled.nativeCodec.DecodeRequest != nil || compiled.nativeCodec.EncodeRequest != nil ||
			compiled.nativeCodec.DecodeResponse != nil || compiled.nativeCodec.EncodeResponse != nil)
}

// analyzeNativeIR walks compiled DSL 3 output plans, operation schemas, and
// stream entity tables BEFORE releaseDirectionPlans clears the AST, deriving
// a protocol-agnostic native.CompiledIR with zero ProtocolID hardcoding.
func analyzeNativeIR(compiled *Compiled, document ProtocolPackage) *native.CompiledIR {
	meta := compiled.InspectNativeMetadata()
	ir := &native.CompiledIR{
		Metadata: meta,
		Kernel:   native.KernelGeneric,
	}

	// Derive continuation carrier marker structurally from compiled continuation plan.
	ir.ContinuationMarker = extractContinuationMarker(compiled)

	// Extract generic request/response wire shapes directly from DSL 3 AST + schema.
	ir.Request = analyzeGenericRequestIR(compiled)
	ir.Response = analyzeGenericResponseIR(compiled)

	// Bind hardcoded Chat/Anthropic kernels only when both structural shape and
	// full semantic content digest match the vouched preset (and every required
	// stream slot/index/namespace/entity exists).
	if isStructurallyOpenAIChat(compiled, meta, ir.Request) && canVouchPresetKernel(native.KernelOpenAIChat, document) {
		if cfg, ok := lookupOpenAIChatStreamConfig(meta); ok {
			ir.Kernel = native.KernelOpenAIChat
			ir.SameProtocolPassthrough = true
			ir.OpenAIChatStream = cfg
		}
	} else if isStructurallyAnthropic(compiled, meta, ir.Request) && canVouchPresetKernel(native.KernelAnthropic, document) {
		if cfg, ok := lookupAnthropicStreamConfig(meta); ok {
			ir.Kernel = native.KernelAnthropic
			ir.SameProtocolPassthrough = true
			ir.AnthropicStream = cfg
		}
	}
	return ir
}

func lookupOptionalStreamEntity(entities map[string]int, name string) int {
	if id, ok := entities[name]; ok {
		return id
	}
	return -1
}

func lookupOpenAIChatStreamConfig(meta native.PackageMetadata) (native.OpenAIChatStreamConfig, bool) {
	decResp, ok1 := meta.DecodeEventSlots["response"]
	decModel, ok2 := meta.DecodeEventSlots["model"]
	decStarted, ok3 := meta.DecodeEventSlots["started"]
	decCreated, ok4 := meta.DecodeEventSlots["created"]
	decItems, ok5 := meta.DecodeEventIndexes["items"]
	decNS, ok6 := meta.DecodeStreamNS["choice_content"]
	decEnt, ok7 := meta.DecodeStreamEntities["content"]
	encAttr, ok8 := meta.EncodeEventSlots["attributes"]
	encFail, ok9 := meta.EncodeEventSlots["hasFailed"]
	encGlobal, ok10 := meta.EncodeEventSlots["hasGlobalMetadata"]
	encStarted, ok11 := meta.EncodeEventSlots["hasStarted"]
	encModel, ok12 := meta.EncodeEventSlots["model"]
	encResp, ok13 := meta.EncodeEventSlots["response"]
	encItems, ok14 := meta.EncodeEventIndexes["targetItems"]
	encNS, ok15 := meta.EncodeStreamNS["choice_content"]
	encEnt, ok16 := meta.EncodeStreamEntities["content"]
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 && ok8 && ok9 && ok10 && ok11 && ok12 && ok13 && ok14 && ok15 && ok16) {
		return native.OpenAIChatStreamConfig{}, false
	}
	return native.OpenAIChatStreamConfig{
		DecodeSlotResponse:    decResp,
		DecodeSlotModel:       decModel,
		DecodeSlotStarted:     decStarted,
		DecodeSlotCreated:     decCreated,
		DecodeIdxItems:        decItems,
		DecodeNSChoiceContent: decNS,
		DecodeEntContent:      decEnt,
		EncodeSlotAttributes:  encAttr,
		EncodeSlotHasFailed:   encFail,
		EncodeSlotHasGlobalM:  encGlobal,
		EncodeSlotHasStarted:  encStarted,
		EncodeSlotModel:       encModel,
		EncodeSlotResponse:    encResp,
		EncodeIdxTargetItems:  encItems,
		EncodeNSChoiceContent: encNS,
		EncodeEntContent:      encEnt,
		EncodeDeliveryChannel: 0,
	}, true
}

func lookupAnthropicStreamConfig(meta native.PackageMetadata) (native.AnthropicStreamConfig, bool) {
	decResp, ok1 := meta.DecodeEventSlots["response"]
	decItems, ok2 := meta.DecodeEventIndexes["items"]
	decNS, ok3 := meta.DecodeStreamNS["content_block"]
	decText, ok4 := meta.DecodeStreamEntities["text_block"]
	encResp, ok5 := meta.EncodeEventSlots["response"]
	encModel, ok6 := meta.EncodeEventSlots["model"]
	encFail, ok7 := meta.EncodeEventSlots["hasFailed"]
	encTerm, ok8 := meta.EncodeEventSlots["terminal"]
	encMsg, ok9 := meta.EncodeEventSlots["messageContainer"]
	encItems, ok10 := meta.EncodeEventIndexes["items"]
	encNS, ok11 := meta.EncodeStreamNS["content_block"]
	encText, ok12 := meta.EncodeStreamEntities["text_block"]
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7 && ok8 && ok9 && ok10 && ok11 && ok12) {
		return native.AnthropicStreamConfig{}, false
	}
	return native.AnthropicStreamConfig{
		DecodeSlotResponse:         decResp,
		DecodeIdxItems:             decItems,
		DecodeNSContentBlk:         decNS,
		DecodeEntTextBlock:         decText,
		DecodeEntThinkingBlock:     lookupOptionalStreamEntity(meta.DecodeStreamEntities, "thinking_block"),
		DecodeEntToolUseBlock:      lookupOptionalStreamEntity(meta.DecodeStreamEntities, "tool_use_block"),
		EncodeSlotResponse:         encResp,
		EncodeSlotModel:            encModel,
		EncodeSlotHasFailed:        encFail,
		EncodeSlotTerminal:         encTerm,
		EncodeSlotMessageContainer: encMsg,
		EncodeIdxItems:             encItems,
		EncodeNSContentBlk:         encNS,
		EncodeEntTextBlock:         encText,
		EncodeEntThinkingBlock:     lookupOptionalStreamEntity(meta.EncodeStreamEntities, "thinking_block"),
		EncodeEntToolUseBlock:      lookupOptionalStreamEntity(meta.EncodeStreamEntities, "tool_use_block"),
	}, true
}

func extractContinuationMarker(compiled *Compiled) string {
	if compiled.packagePlan == nil || compiled.packagePlan.continuation == nil || !compiled.packagePlan.continuation.extract.isBound() {
		return ""
	}
	prog := compiled.packagePlan.continuation.extract.executable
	if prog == nil {
		return ""
	}
	// Inspect compiled continuation extract program literals/segments for known
	// carrier keys without inspecting ProtocolID.
	for _, seg := range prog.bytecode.Segments {
		switch seg {
		case "elysia_continuation", "signature", "encrypted_content":
			return seg
		}
	}
	for _, txt := range prog.bytecode.Texts {
		switch txt {
		case "elysia_continuation", "signature", "encrypted_content":
			return txt
		}
	}
	return ""
}

func isStructurallyOpenAIChat(compiled *Compiled, meta native.PackageMetadata, reqIR native.RequestIR) bool {
	if meta.RequiresMaxTokens || reqIR.ModelKey != "model" {
		return false
	}
	if _, ok := meta.EncodeStreamNS["choice_content"]; !ok {
		return false
	}
	if _, ok := meta.EncodeStreamEntities["content"]; !ok {
		return false
	}
	if _, ok := meta.DecodeEventSlots["started"]; !ok {
		return false
	}
	if _, ok := meta.EncodeEventIndexes["targetItems"]; !ok {
		return false
	}
	if opSchema := compiled.operationSchemas["generate"]; opSchema != nil {
		hasMessages := false
		for _, prop := range opSchema.properties {
			if prop.name == "messages" {
				hasMessages = true
				break
			}
		}
		if !hasMessages {
			return false
		}
	}
	return compiled.mappings[DecodeRequest].hasCoreOutputPlan &&
		compiled.mappings[EncodeRequest].outputPlan != nil &&
		compiled.mappings[DecodeResponse].hasCoreOutputPlan &&
		compiled.mappings[EncodeResponse].outputPlan != nil
}

func isStructurallyAnthropic(compiled *Compiled, meta native.PackageMetadata, reqIR native.RequestIR) bool {
	if !meta.RequiresMaxTokens || reqIR.ModelKey != "model" {
		return false
	}
	if _, ok := meta.DecodeStreamNS["content_block"]; !ok {
		return false
	}
	if _, ok := meta.DecodeStreamEntities["text_block"]; !ok {
		return false
	}
	if _, ok := meta.DecodeEventIndexes["items"]; !ok {
		return false
	}
	return compiled.mappings[DecodeRequest].hasCoreOutputPlan &&
		compiled.mappings[EncodeRequest].outputPlan != nil &&
		compiled.mappings[DecodeResponse].hasCoreOutputPlan &&
		compiled.mappings[EncodeResponse].outputPlan != nil
}

// findPlanField returns the direct child plan for field key inside an object plan.
func findPlanField(plan *compiledOutputPlan, key string) *compiledOutputPlan {
	if plan == nil || plan.expression == nil || plan.expression.op != "object" || plan.collections == nil {
		return nil
	}
	for _, f := range plan.collections.fields {
		if f.key == key {
			return f.expression
		}
	}
	return nil
}

// unwrapReadPointer extracts a single-segment root wire pointer `/foo` from
// either a direct `read` or `coalesce(read(/foo), ...)` / `if(..., read(/foo), ...)`.
func unwrapReadPointer(plan *compiledOutputPlan) ([]string, bool) {
	if plan == nil || plan.expression == nil {
		return nil, false
	}
	op := plan.expression.op
	if op == "read" && (plan.expression.from == "" || plan.expression.from == "input") && len(plan.expression.pointer) > 0 {
		return plan.expression.pointer, true
	}
	if op == "if" && plan.then != nil {
		if ptr, ok := unwrapReadPointer(plan.then); ok {
			return ptr, true
		}
	}
	if (op == "coalesce" || op == "first") && len(plan.items) > 0 {
		if ptr, ok := unwrapReadPointer(plan.items[0]); ok {
			return ptr, true
		}
	}
	return nil, false
}

func wireSchemaFieldType(s *wireSchemaPlan) native.FieldType {
	if s == nil {
		return native.FieldAny
	}
	switch s.kind {
	case StringType:
		return native.FieldString
	case IntegerType:
		return native.FieldInt
	case NumberType:
		return native.FieldNumber
	case BooleanType:
		return native.FieldBool
	case ObjectType:
		return native.FieldObject
	case ArrayType:
		return native.FieldArray
	default:
		return native.FieldAny
	}
}

func analyzeGenericRequestIR(compiled *Compiled) native.RequestIR {
	ir := native.RequestIR{
		PreserveNative: compiled.native.Preserve,
	}
	decPlan := compiled.mappings[DecodeRequest].outputPlan
	encPlan := compiled.mappings[EncodeRequest].outputPlan
	if decPlan == nil || decPlan.expression == nil || decPlan.expression.op != "object" {
		return ir
	}
	if !compiled.mappings[DecodeRequest].hasCoreOutputPlan {
		return ir
	}
	// Extract top-level wire key read into Core2 /model
	if modelField := findPlanField(decPlan, "model"); modelField != nil {
		if ptr, ok := unwrapReadPointer(modelField); ok && len(ptr) == 1 {
			ir.ModelKey = ptr[0]
		}
	}
	if ir.ModelKey == "" {
		return ir
	}

	// Inspect generate operation wire schema if present
	opSchema := compiled.operationSchemas["generate"]
	schemaTypes := map[string]native.FieldType{}
	requiredSet := map[string]bool{}
	if opSchema != nil {
		ir.AllowUnknown = opSchema.allowUnknown
		ir.RequiredKeys = append([]string(nil), opSchema.required...)
		slices.Sort(ir.RequiredKeys)
		for _, r := range opSchema.required {
			requiredSet[r] = true
		}
		for _, p := range opSchema.properties {
			schemaTypes[p.name] = wireSchemaFieldType(p.shape)
		}
	}

	fieldMap := map[string]native.RequestFieldSpec{
		ir.ModelKey: {
			WireKey:    ir.ModelKey,
			Type:       native.FieldString,
			Required:   true,
			TargetSlot: "model",
		},
	}

	// Inspect /content: detect single flat prompt (`[{"kind":"message","role":"user","children":[{"kind":"text","payload": read(/prompt)}]}]`)
	if contentField := findPlanField(decPlan, "content"); contentField != nil && contentField.expression != nil {
		if contentField.expression.op == "array" && len(contentField.items) == 1 {
			msg := contentField.items[0]
			if kindF := findPlanField(msg, "kind"); kindF != nil && kindF.expression.op == "literal" && kindF.expression.value.raw == `"message"` {
				roleF := findPlanField(msg, "role")
				childrenF := findPlanField(msg, "children")
				if roleF != nil && roleF.expression.op == "literal" && childrenF != nil && childrenF.expression.op == "array" && len(childrenF.items) == 1 {
					child := childrenF.items[0]
					ck := findPlanField(child, "kind")
					cp := findPlanField(child, "payload")
					if ck != nil && ck.expression.op == "literal" && ck.expression.value.raw == `"text"` && cp != nil {
						if ptr, ok := unwrapReadPointer(cp); ok && len(ptr) == 1 {
							ir.PromptKey = ptr[0]
							ir.PromptRole = roleF.expression.value.raw
							ft := schemaTypes[ir.PromptKey]
							if ft == native.FieldAny {
								ft = native.FieldString
							}
							fieldMap[ir.PromptKey] = native.RequestFieldSpec{
								WireKey:    ir.PromptKey,
								Type:       ft,
								Required:   requiredSet[ir.PromptKey] || cp.expression.isRequired,
								TargetSlot: "prompt",
							}
						}
					}
				}
			}
		} else if contentField.expression.op == "map" && contentField.source != nil && contentField.body != nil {
			if srcPtr, ok := unwrapReadPointer(contentField.source); ok && len(srcPtr) == 1 {
				body := contentField.body
				if kindF := findPlanField(body, "kind"); kindF != nil && kindF.expression.op == "literal" && kindF.expression.value.raw == `"message"` {
					roleF := findPlanField(body, "role")
					childrenF := findPlanField(body, "children")
					if roleF != nil && roleF.expression.op == "read" && roleF.expression.from == "item" && len(roleF.expression.pointer) == 1 &&
						childrenF != nil && childrenF.expression.op == "array" && len(childrenF.items) == 1 {
						child := childrenF.items[0]
						ck := findPlanField(child, "kind")
						cp := findPlanField(child, "payload")
						if ck != nil && ck.expression.op == "literal" && ck.expression.value.raw == `"text"` &&
							cp != nil && cp.expression.op == "read" && cp.expression.from == "item" && len(cp.expression.pointer) == 1 {
							ir.MessagesKey = srcPtr[0]
							ir.MsgRoleKey = roleF.expression.pointer[0]
							ir.MsgTextKey = cp.expression.pointer[0]
							fieldMap[ir.MessagesKey] = native.RequestFieldSpec{
								WireKey:    ir.MessagesKey,
								Type:       native.FieldArray,
								Required:   requiredSet[ir.MessagesKey] || contentField.source.expression.isRequired,
								TargetSlot: "messages",
							}
						}
					}
				}
			}
		}
	}

	// Inspect /parameters: any simple top-level scalar wire key -> Core2 /parameters/<name>
	if paramsField := findPlanField(decPlan, "parameters"); paramsField != nil && paramsField.expression != nil && paramsField.expression.op == "object" && paramsField.collections != nil {
		for _, pf := range paramsField.collections.fields {
			if ptr, ok := unwrapReadPointer(pf.expression); ok && len(ptr) == 1 {
				wireKey := ptr[0]
				if _, exists := fieldMap[wireKey]; exists {
					continue
				}
				ft := schemaTypes[wireKey]
				if ft == native.FieldAny {
					if pf.key == "stream" {
						ft = native.FieldBool
					}
				}
				if pf.key == "stream" {
					ir.StreamKey = wireKey
				}
				fieldMap[wireKey] = native.RequestFieldSpec{
					WireKey:    wireKey,
					Type:       ft,
					Required:   requiredSet[wireKey] || pf.expression.expression.isRequired,
					TargetSlot: "param",
					ParamName:  pf.key,
				}
			}
		}
	}

	// Check if DecodeRequest has only simple top-level Core2 fields we model cleanly
	// (no complex tools/cache/resources/reasoning/clientOutput projections in DecodeRequest).
	simpleDecode := true
	for _, f := range decPlan.collections.fields {
		switch f.key {
		case "schemaVersion", "model", "content", "parameters":
		default:
			simpleDecode = false
		}
	}
	// Check EncodeRequest symmetry: verify it writes ModelKey from /model and check static literals.
	encWritesModel := false
	if encPlan != nil && encPlan.expression != nil && encPlan.expression.op == "object" && encPlan.collections != nil {
		for _, ef := range encPlan.collections.fields {
			if ef.key == ir.ModelKey {
				if ptr, ok := unwrapReadPointer(ef.expression); ok && len(ptr) == 1 && ptr[0] == "model" {
					encWritesModel = true
				}
			} else if ef.expression != nil && ef.expression.expression != nil && ef.expression.expression.op == "literal" && !ef.expression.expression.value.IsZero() {
				if ir.StaticLiterals == nil {
					ir.StaticLiterals = map[string]string{}
				}
				ir.StaticLiterals[ef.key] = ef.expression.expression.value.raw
			}
		}
	}

	keys := make([]string, 0, len(fieldMap))
	for k := range fieldMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		ir.Fields = append(ir.Fields, fieldMap[k])
	}

	if simpleDecode && (ir.PromptKey != "" || ir.MessagesKey != "") {
		ir.Supported = true
		ir.CanSpliceModel = ir.PreserveNative && encWritesModel
	}
	return ir
}

func analyzeGenericResponseIR(compiled *Compiled) native.ResponseIR {
	ir := native.ResponseIR{
		PreserveNative: compiled.native.Preserve,
	}
	decPlan := compiled.mappings[DecodeResponse].outputPlan
	encPlan := compiled.mappings[EncodeResponse].outputPlan
	if decPlan == nil || decPlan.expression == nil || decPlan.expression.op != "object" || !compiled.mappings[DecodeResponse].hasCoreOutputPlan {
		return ir
	}
	if idF := findPlanField(decPlan, "id"); idF != nil {
		if ptr, ok := unwrapReadPointer(idF); ok && len(ptr) == 1 {
			ir.IDKey = ptr[0]
		}
	}
	if modelF := findPlanField(decPlan, "model"); modelF != nil {
		if ptr, ok := unwrapReadPointer(modelF); ok && len(ptr) == 1 {
			ir.ModelKey = ptr[0]
		}
	}
	if statusF := findPlanField(decPlan, "status"); statusF != nil && statusF.expression.op == "literal" {
		ir.StatusStatic = statusF.expression.value.raw
	}
	if contentF := findPlanField(decPlan, "content"); contentF != nil && contentF.expression != nil && contentF.expression.op == "array" && len(contentF.items) == 1 {
		item := contentF.items[0]
		if kf := findPlanField(item, "kind"); kf != nil && kf.expression.op == "literal" && kf.expression.value.raw == `"text"` {
			if pf := findPlanField(item, "payload"); pf != nil {
				if ptr, ok := unwrapReadPointer(pf); ok && len(ptr) == 1 {
					ir.TextKey = ptr[0]
				}
			}
		}
	}
	simpleDecode := true
	for _, f := range decPlan.collections.fields {
		switch f.key {
		case "schemaVersion", "id", "model", "status", "content":
		default:
			simpleDecode = false
		}
	}
	encWritesModel := false
	if encPlan != nil && encPlan.expression != nil && encPlan.expression.op == "object" && encPlan.collections != nil {
		for _, ef := range encPlan.collections.fields {
			if ir.ModelKey != "" && ef.key == ir.ModelKey {
				if ptr, ok := unwrapReadPointer(ef.expression); ok && len(ptr) == 1 && ptr[0] == "model" {
					encWritesModel = true
				}
			} else if ef.expression != nil && ef.expression.expression != nil && ef.expression.expression.op == "literal" && !ef.expression.expression.value.IsZero() {
				if ir.StaticLiterals == nil {
					ir.StaticLiterals = map[string]string{}
				}
				ir.StaticLiterals[ef.key] = ef.expression.expression.value.raw
			}
		}
	}
	if simpleDecode && ir.TextKey != "" && ir.StatusStatic != "" {
		ir.Supported = true
		ir.CanSpliceModel = ir.PreserveNative && ir.ModelKey != "" && encWritesModel
	}
	return ir
}

// ============================================================================
// Runtime Flat Native Specialization (#2 — Zero External Go Toolchain!)
// ============================================================================

type passthroughOperationSemantics struct {
	Kind      string                      `json:"kind"`
	Transport Transport                   `json:"transport"`
	Request   string                      `json:"request,omitempty"`
	Response  string                      `json:"response,omitempty"`
	Framing   *Framing                    `json:"framing,omitempty"`
	Input     *ValueSchema                `json:"input,omitempty"`
	Models    *ProtocolModelDiscoverySpec `json:"models,omitempty"`
	Task      *ProtocolTaskFlowSpec       `json:"task,omitempty"`
	Session   *ProtocolSessionSpec        `json:"session,omitempty"`
}

type passthroughSemanticContent struct {
	CoreVersion        int                                      `json:"coreVersion"`
	DSLVersion         int                                      `json:"dslVersion"`
	Documents          map[string]WireContractSpec              `json:"documents,omitempty"`
	SpecExpressions    map[string]Expression                    `json:"specExpressions,omitempty"`
	SpecConstraints    map[string][]WireAssertion               `json:"specConstraints,omitempty"`
	SpecOperations     map[string]passthroughOperationSemantics `json:"specOperations,omitempty"`
	Capabilities       CapabilitySet                            `json:"capabilities,omitempty"`
	Native             NativePolicy                             `json:"native"`
	Limits             *Limits                                  `json:"limits,omitempty"`
	Continuation       *ProtocolContinuationMapping             `json:"continuation,omitempty"`
	ConversionDefaults []ProtocolConversionDefault              `json:"conversionDefaults,omitempty"`
	FieldObservations  map[string]ProtocolFieldObservation      `json:"fieldObservations,omitempty"`
	ModelPolicy        *ProtocolModelPolicy                     `json:"modelPolicy,omitempty"`
	HeaderControls     *ProtocolHeaderControls                  `json:"headerControls,omitempty"`
	Operations         map[string]ProtocolOperationMapping      `json:"operations,omitempty"`
	Directions         map[Direction]ProtocolDirectionMapping   `json:"directions,omitempty"`
	MappingExpressions map[string]Expression                    `json:"mappingExpressions,omitempty"`
}

func extractOperationSemantics(operations map[string]ProtocolOperationSpec) map[string]passthroughOperationSemantics {
	if len(operations) == 0 {
		return nil
	}
	out := make(map[string]passthroughOperationSemantics, len(operations))
	for name, op := range operations {
		out[name] = passthroughOperationSemantics{
			Kind:      op.Kind,
			Transport: op.Transport,
			Request:   op.Request,
			Response:  op.Response,
			Framing:   op.Framing,
			Input:     op.Input,
			Models:    op.Models,
			Task:      op.Task,
			Session:   op.Session,
		}
	}
	return out
}

func canonicalizeDigestJSON(raw []byte) (Value, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var parsed any
	if err := decoder.Decode(&parsed); err != nil {
		return Value{}, false
	}
	canonical, err := json.Marshal(parsed)
	if err != nil {
		return Value{}, false
	}
	return Value{raw: string(canonical)}, true
}

func protocolPassthroughContentDigest(document ProtocolPackage) (string, bool) {
	encoded, err := EncodeValue(passthroughSemanticContent{
		CoreVersion:        document.Mapping.CoreVersion,
		DSLVersion:         document.Mapping.DSLVersion,
		Documents:          document.Spec.Documents,
		SpecExpressions:    document.Spec.Expressions,
		SpecConstraints:    document.Spec.Constraints,
		SpecOperations:     extractOperationSemantics(document.Spec.Operations),
		Capabilities:       document.Mapping.Capabilities,
		Native:             document.Mapping.Native,
		Limits:             document.Mapping.Limits,
		Continuation:       document.Mapping.Continuation,
		ConversionDefaults: document.Mapping.ConversionDefaults,
		FieldObservations:  document.Mapping.FieldObservations,
		ModelPolicy:        document.Mapping.ModelPolicy,
		HeaderControls:     document.Mapping.HeaderControls,
		Operations:         document.Mapping.Operations,
		Directions:         document.Mapping.Directions,
		MappingExpressions: document.Mapping.Expressions,
	})
	if err != nil {
		return "", false
	}
	canonical, ok := canonicalizeDigestJSON(encoded.Bytes())
	if !ok {
		return "", false
	}
	return hashValue(canonical), true
}

var vouchedPresetDigests = sync.OnceValue(func() map[native.KernelKind]string {
	digests := make(map[native.KernelKind]string, 2)
	for _, entry := range []struct {
		kernel native.KernelKind
		folder string
	}{
		{native.KernelOpenAIChat, "openai-chat"},
		{native.KernelAnthropic, "anthropic"},
	} {
		raw, err := embeddedPresetPackage(entry.folder)
		if err != nil {
			continue
		}
		var pkg ProtocolPackage
		if err := raw.Decode(&pkg); err != nil {
			continue
		}
		if digest, ok := protocolPassthroughContentDigest(pkg); ok {
			digests[entry.kernel] = digest
		}
	}
	return digests
})

func canVouchPresetKernel(kernel native.KernelKind, document ProtocolPackage) bool {
	expected, ok := vouchedPresetDigests()[kernel]
	if !ok || expected == "" {
		return false
	}
	actual, ok := protocolPassthroughContentDigest(document)
	return ok && actual == expected
}

// compileRuntimeNativeCodec attaches a specialized flat native codec to any
// compiled DSL 3 package (including arbitrary user-authored custom protocols
// activated at runtime) when no build-time AOT codec is registered for its hash.
func compileRuntimeNativeCodec(compiled *Compiled) *NativeProtocolCodec {
	if compiled == nil || compiled.nativeIR == nil {
		return nil
	}
	ir := compiled.nativeIR
	switch ir.Kernel {
	case native.KernelOpenAIChat:
		if !ir.SameProtocolPassthrough {
			return nil
		}
		reqCfg := NativeRequestCodecConfig{ProtocolID: compiled.identity.DefinitionID, RequiresMaxTokens: ir.Metadata.RequiresMaxTokens}
		respCfg := NativeResponseCodecConfig{ProtocolID: compiled.identity.DefinitionID}
		streamCfg := ir.OpenAIChatStream
		return &NativeProtocolCodec{
			PackageHash:             compiled.hash,
			ProtocolID:              compiled.identity.DefinitionID,
			ContinuationMarker:      ir.ContinuationMarker,
			SameProtocolPassthrough: true,
			DecodeRequest: func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Request, bool, error) {
				return NativeDecodeOpenAIChatRequest(ctx, c, input, options, reqCfg)
			},
			EncodeRequest: func(ctx context.Context, c *Compiled, req *Request, options EvaluationContext) (Value, bool, error) {
				return NativeEncodeOpenAIChatRequest(ctx, c, req, options, reqCfg)
			},
			DecodeResponse: func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Response, bool, error) {
				return NativeDecodeOpenAIChatResponse(ctx, c, input, options, respCfg)
			},
			EncodeResponse: func(ctx context.Context, c *Compiled, resp *Response, options EvaluationContext) (Value, bool, error) {
				return NativeEncodeOpenAIChatResponse(ctx, c, resp, options, respCfg)
			},
			DecodeStreamFrame: func(ctx context.Context, v *WireStreamValidation, frame Value, options EvaluationContext) (*EventFrame, bool, error) {
				return NativeDecodeOpenAIChatStreamFrame(ctx, v, frame, options, streamCfg)
			},
			EncodeStreamEvent: func(ctx context.Context, c *Compiled, ev *Event, options EvaluationContext) ([]Value, bool, error) {
				return NativeEncodeOpenAIChatStreamEvent(ctx, c, ev, options, streamCfg)
			},
			ConsumeStreamReceipt: func(v *WireStreamValidation, receipt *NativeEventDeliveryReceipt) (bool, error) {
				return NativeConsumeOpenAIChatReceipt(v, receipt, streamCfg)
			},
		}
	case native.KernelAnthropic:
		if !ir.SameProtocolPassthrough {
			return nil
		}
		reqCfg := NativeRequestCodecConfig{ProtocolID: compiled.identity.DefinitionID, RequiresMaxTokens: ir.Metadata.RequiresMaxTokens}
		respCfg := NativeResponseCodecConfig{ProtocolID: compiled.identity.DefinitionID}
		streamCfg := ir.AnthropicStream
		return &NativeProtocolCodec{
			PackageHash:             compiled.hash,
			ProtocolID:              compiled.identity.DefinitionID,
			ContinuationMarker:      ir.ContinuationMarker,
			SameProtocolPassthrough: true,
			DecodeRequest: func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Request, bool, error) {
				return NativeDecodeAnthropicRequest(ctx, c, input, options, reqCfg)
			},
			EncodeRequest: func(ctx context.Context, c *Compiled, req *Request, options EvaluationContext) (Value, bool, error) {
				return NativeEncodeAnthropicRequest(ctx, c, req, options, reqCfg)
			},
			DecodeResponse: func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Response, bool, error) {
				return NativeDecodeAnthropicResponse(ctx, c, input, options, respCfg)
			},
			EncodeResponse: func(ctx context.Context, c *Compiled, resp *Response, options EvaluationContext) (Value, bool, error) {
				return NativeEncodeAnthropicResponse(ctx, c, resp, options, respCfg)
			},
			DecodeStreamFrame: func(ctx context.Context, v *WireStreamValidation, frame Value, options EvaluationContext) (*EventFrame, bool, error) {
				return NativeDecodeAnthropicStreamFrame(ctx, v, frame, options, streamCfg)
			},
			EncodeStreamEvent: func(ctx context.Context, c *Compiled, ev *Event, options EvaluationContext) ([]Value, bool, error) {
				return NativeEncodeAnthropicStreamEvent(ctx, c, ev, options, streamCfg)
			},
			ConsumeStreamReceipt: func(v *WireStreamValidation, receipt *NativeEventDeliveryReceipt) (bool, error) {
				return NativeConsumeAnthropicReceipt(v, receipt, streamCfg)
			},
		}
	default:
		if !ir.Request.Supported && !ir.Response.Supported && ir.ContinuationMarker == "" {
			return nil
		}
		reqIR := ir.Request
		respIR := ir.Response
		codec := &NativeProtocolCodec{
			PackageHash:        compiled.hash,
			ProtocolID:         compiled.identity.DefinitionID,
			ContinuationMarker: ir.ContinuationMarker,
		}
		if reqIR.Supported {
			reqDispatch := make(map[string]native.RequestFieldSpec, len(reqIR.Fields))
			for _, f := range reqIR.Fields {
				reqDispatch[f.WireKey] = f
			}
			if !hasWireAssertions(compiled, DecodeRequest) {
				codec.DecodeRequest = func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Request, bool, error) {
					return NativeDecodeGenericRequest(ctx, c, input, options, reqIR, reqDispatch)
				}
			}
			if !hasWireAssertions(compiled, EncodeRequest) {
				codec.EncodeRequest = func(ctx context.Context, c *Compiled, req *Request, options EvaluationContext) (Value, bool, error) {
					return NativeEncodeGenericRequest(ctx, c, req, options, reqIR)
				}
			}
		}
		if respIR.Supported {
			if !hasWireAssertions(compiled, DecodeResponse) {
				codec.DecodeResponse = func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Response, bool, error) {
					return NativeDecodeGenericResponse(ctx, c, input, options, respIR)
				}
			}
			if !hasWireAssertions(compiled, EncodeResponse) {
				codec.EncodeResponse = func(ctx context.Context, c *Compiled, resp *Response, options EvaluationContext) (Value, bool, error) {
					return NativeEncodeGenericResponse(ctx, c, resp, options, respIR)
				}
			}
		}
		return codec
	}
}

func hasWireAssertions(compiled *Compiled, direction Direction) bool {
	if validator, ok := compiled.wireContracts[direction].contextValidator.(*specWireValidator); ok && validator != nil {
		return len(validator.assertions) > 0
	}
	return false
}

// ============================================================================
// Generic Flat SWAR Decoder & Linear []byte Encoder (Shared by AOT & Runtime)
// ============================================================================

// NativeDecodeGenericRequest decodes any custom DSL 3 protocol matching reqIR
// in a single SWAR pass directly into Core2 *Request, falling back cleanly
// (handled=false) on any unknown field, complex expression, or validation error.
func NativeDecodeGenericRequest(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext, ir native.RequestIR, dispatch map[string]native.RequestFieldSpec) (*Request, bool, error) {
	if !NativeCanFastPath(ctx, options) || options.InterleavedThinking || !ir.Supported {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, DecodeRequest)
	raw := input.raw
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	nodes := 1
	var (
		modelVal, promptVal, streamVal Value
		modelSpan, streamSpan          [2]int
		hasModel, hasPrompt, hasStream bool
		messagesStart, messagesEnd     int
		hasMessages                    bool
		params                         Object
		seen                           = make(map[string]bool, len(ir.Fields))
	)
	endPos, ok := wire.ScanObjectFields(raw, 0, func(key string, vs, ve int) bool {
		nodes++
		if nodes > limits.Nodes || seen[key] {
			return false
		}
		spec, known := dispatch[key]
		if !known {
			return false
		}
		seen[key] = true
		vraw := raw[vs:ve]
		switch spec.TargetSlot {
		case "model":
			if _, ok := wire.UnwrapPlainString(vraw); !ok {
				return false
			}
			nodes++
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case "prompt":
			if raw[vs] != '"' {
				return false
			}
			se, plain, ok := wire.ScanStringStrict(raw, vs)
			if !ok || !plain || se != ve {
				return false
			}
			nodes++
			promptVal = Value{raw: vraw}
			hasPrompt = true
		case "messages":
			if raw[vs] != '[' {
				return false
			}
			messagesStart, messagesEnd = vs, ve
			hasMessages = true
		case "param":
			if !nativeValidateTypedScalar(raw, vs, ve, spec.Type, limits, &nodes) {
				return false
			}
			if params == nil {
				params = make(Object, 4)
			}
			params[spec.ParamName] = Value{raw: vraw}
			if spec.ParamName == "stream" {
				streamVal = Value{raw: vraw}
				streamSpan = [2]int{vs, ve}
				hasStream = true
			}
		default:
			return false
		}
		return true
	})
	if !ok || wire.SkipSpace(raw, endPos) != len(raw) || !hasModel {
		return nil, false, nil
	}
	for _, rk := range ir.RequiredKeys {
		if !seen[rk] {
			return nil, false, nil
		}
	}
	var content []Node
	if ir.PromptKey != "" {
		if !hasPrompt {
			return nil, false, nil
		}
		content = []Node{{
			Kind:     MessageNode,
			Role:     Value{raw: ir.PromptRole},
			Children: []Node{{Kind: TextNode, Payload: promptVal}},
		}}
	} else if ir.MessagesKey != "" {
		if !hasMessages {
			return nil, false, nil
		}
		var okM bool
		content, okM = nativeDecodeGenericMessages(raw, messagesStart, messagesEnd, ir.MsgRoleKey, ir.MsgTextKey, limits, &nodes, compiled.identity)
		if !okM {
			return nil, false, nil
		}
	} else {
		return nil, false, nil
	}

	req := &Request{
		SchemaVersion: ProtocolCoreVersion,
		Source:        compiled.identity,
		Model:         modelVal,
		Content:       content,
		Parameters:    params,
	}
	sourceContext := &NativeRequestContext{Scope: options.Scope, Values: maps.Clone(options.Values), InterleavedThinking: options.InterleavedThinking}
	if options.ResolveRequestScope != nil {
		scope, err := options.ResolveRequestScope(req)
		if err != nil {
			return nil, true, err
		}
		options.Scope = scope
	}
	if compiled.native.Preserve {
		req.Native = &Native{
			Source:         Provenance{Protocol: compiled.identity, Direction: DecodeRequest, Scope: options.Scope},
			Value:          input,
			RequestContext: sourceContext,
		}
	}
	var origParamCopy Object
	if len(params) > 0 {
		origParamCopy = maps.Clone(params)
	}
	req.nativeProof = &nativeRequestProof{
		sourceHash:   compiled.hash,
		limits:       limits,
		origRaw:      spanIdentity(raw),
		origModel:    modelVal,
		origStream:   streamVal,
		modelSpan:    modelSpan,
		streamSpan:   streamSpan,
		hasStream:    hasStream,
		noUnknown:    true,
		origContent:  req.Content,
		origParams:   len(params),
		origParamMap: origParamCopy,
	}
	stampNativeWireProof(ctx, compiled, DecodeRequest, "generate", input, limits, options)
	return req, true, nil
}

func nativeValidateTypedScalar(raw string, vs, ve int, ft native.FieldType, limits Limits, nodes *int) bool {
	vraw := raw[vs:ve]
	switch ft {
	case native.FieldString:
		if raw[vs] != '"' {
			return false
		}
		se, plain, ok := wire.ScanStringStrict(raw, vs)
		if !ok || !plain || se != ve {
			return false
		}
		*nodes++
		return *nodes <= limits.Nodes
	case native.FieldBool:
		if vraw != "true" && vraw != "false" {
			return false
		}
		*nodes++
		return *nodes <= limits.Nodes
	case native.FieldInt:
		if _, ok := wire.ParseInt64(vraw); !ok {
			return false
		}
		*nodes++
		return *nodes <= limits.Nodes
	case native.FieldNumber:
		if raw[vs] == '"' || raw[vs] == '{' || raw[vs] == '[' || vraw == "true" || vraw == "false" || vraw == "null" {
			return false
		}
		end, ok := wire.ScanValueStrict(raw, vs, 2, limits.Depth, limits.Nodes, nodes)
		return ok && end == ve
	default:
		end, ok := wire.ScanValueStrict(raw, vs, 2, limits.Depth, limits.Nodes, nodes)
		return ok && end == ve
	}
}

func nativeDecodeGenericMessages(raw string, start, end int, roleKey, textKey string, limits Limits, nodes *int, identity Identity) ([]Node, bool) {
	*nodes++
	if *nodes > limits.Nodes || 3 > limits.Depth {
		return nil, false
	}
	i := wire.SkipSpace(raw, start+1)
	if i >= end {
		return nil, false
	}
	if raw[i] == ']' {
		return []Node{}, i+1 == end
	}
	result := make([]Node, 0, 4)
	for {
		if i >= end || raw[i] != '{' {
			return nil, false
		}
		*nodes++
		if *nodes > limits.Nodes {
			return nil, false
		}
		var roleVal, textVal Value
		var hasRole, hasText bool
		msgEnd, ok := wire.ScanObjectFields(raw, i, func(mk string, mvs, mve int) bool {
			*nodes++
			if *nodes > limits.Nodes {
				return false
			}
			mv := raw[mvs:mve]
			switch mk {
			case roleKey:
				if hasRole {
					return false
				}
				if _, ok := wire.UnwrapPlainString(mv); !ok {
					return false
				}
				*nodes++
				roleVal = Value{raw: mv}
				hasRole = true
			case textKey:
				if hasText || raw[mvs] != '"' {
					return false
				}
				se, plain, ok := wire.ScanStringStrict(raw, mvs)
				if !ok || !plain || se != mve {
					return false
				}
				*nodes++
				textVal = Value{raw: mv}
				hasText = true
			default:
				return false
			}
			return true
		})
		if !ok || !hasRole || !hasText {
			return nil, false
		}
		result = append(result, Node{
			Kind:     MessageNode,
			Role:     roleVal,
			Children: []Node{{Kind: TextNode, Payload: textVal}},
		})
		i = wire.SkipSpace(raw, msgEnd)
		if i >= end {
			return nil, false
		}
		if raw[i] == ']' {
			return result, i+1 == end
		}
		if raw[i] != ',' {
			return nil, false
		}
		i = wire.SkipSpace(raw, i+1)
	}
}

// NativeEncodeGenericRequest executes O(1) same-protocol model splice for any
// custom protocol matching ir, or directly encodes flat prompt/message requests
// to a linear []byte buffer without vmTape or intermediate AST nodes.
func NativeEncodeGenericRequest(ctx context.Context, compiled *Compiled, request *Request, options EvaluationContext, ir native.RequestIR) (Value, bool, error) {
	if !NativeCanFastPath(ctx, options) || !ir.Supported {
		return Value{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeRequest)
	// Fast Path 1: O(1) same-protocol model splice for ANY custom protocol!
	if ir.CanSpliceModel {
		if span, newModel, ok := nativeCanSpliceRequest(request, compiled, limits, options, false); ok {
			spliced := NativeSpliceStringField(request.Native.Value.raw, span, newModel.raw)
			if spliced.Len() <= limits.BufferBytes {
				stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", spliced, limits, options)
				return spliced, true, nil
			}
		}
	}
	if request != nil && request.Native != nil && CanPreserveNative(request.Native.Source, compiled.target(EncodeRequest, options)) {
		return Value{}, false, nil
	}
	// Fast Path 2: Cross-protocol linear []byte direct encoder for flat custom
	// prompt requests (no VM tape, no intermediate AST).
	if ir.PromptKey != "" && len(ir.StaticLiterals) == 0 && request != nil && !request.Model.IsZero() &&
		len(request.Tools) == 0 && request.ToolChoice.IsZero() && request.Reasoning == nil &&
		len(request.Cache) == 0 && len(request.Resources) == 0 && request.ClientOutput == nil &&
		len(request.Content) == 1 && request.Content[0].Kind == MessageNode &&
		len(request.Content[0].Children) == 1 && request.Content[0].Children[0].Kind == TextNode &&
		!request.Content[0].Children[0].Payload.IsZero() && len(request.Content[0].Attributes) == 0 &&
		len(request.Content[0].Children[0].Attributes) == 0 {
		// Verify every present Core2 parameter is mapped directly in ir.Fields.
		type kv struct{ k, v string }
		fields := make([]kv, 0, len(ir.Fields))
		fields = append(fields, kv{ir.ModelKey, request.Model.raw})
		fields = append(fields, kv{ir.PromptKey, request.Content[0].Children[0].Payload.raw})
		matchedParams := 0
		for _, f := range ir.Fields {
			if f.TargetSlot != "param" {
				continue
			}
			val, ok := request.Parameters[f.ParamName]
			if !ok || val.IsZero() {
				if f.Required {
					return Value{}, false, nil
				}
				continue
			}
			fields = append(fields, kv{f.WireKey, val.raw})
			matchedParams++
		}
		if matchedParams == len(request.Parameters) {
			for i := 1; i < len(fields); i++ {
				for j := i; j > 0 && fields[j].k < fields[j-1].k; j-- {
					fields[j], fields[j-1] = fields[j-1], fields[j]
				}
			}
			est := 2 + len(fields)*8
			for _, f := range fields {
				est += len(f.k) + len(f.v)
			}
			if est <= limits.BufferBytes {
				buf := make([]byte, 0, est)
				buf = append(buf, '{')
				for i, f := range fields {
					if i > 0 {
						buf = append(buf, ',')
					}
					buf = append(buf, '"')
					buf = append(buf, f.k...)
					buf = append(buf, '"', ':')
					buf = append(buf, f.v...)
				}
				buf = append(buf, '}')
				if len(buf) <= limits.BufferBytes {
					out := Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}
					stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", out, limits, options)
					return out, true, nil
				}
			}
		}
	}
	return Value{}, false, nil
}

// NativeDecodeGenericResponse decodes flat custom protocol responses in a
// single SWAR pass, recording modelSpan for O(1) same-protocol alias splice.
func NativeDecodeGenericResponse(ctx context.Context, compiled *Compiled, input Value, options EvaluationContext, ir native.ResponseIR) (*Response, bool, error) {
	if !NativeCanFastPath(ctx, options) || !ir.Supported {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	limits := compiled.wireLimits(ctx, DecodeResponse)
	raw := input.raw
	if len(raw) == 0 || len(raw) > limits.BufferBytes {
		return nil, false, nil
	}
	nodes := 1
	var (
		idVal, modelVal, textVal Value
		modelSpan                [2]int
		hasID, hasModel, hasText bool
	)
	endPos, ok := wire.ScanObjectFields(raw, 0, func(key string, vs, ve int) bool {
		nodes++
		if nodes > limits.Nodes {
			return false
		}
		vraw := raw[vs:ve]
		switch {
		case ir.IDKey != "" && key == ir.IDKey:
			if hasID {
				return false
			}
			if _, ok := wire.UnwrapPlainString(vraw); !ok {
				return false
			}
			nodes++
			idVal = Value{raw: vraw}
			hasID = true
		case ir.ModelKey != "" && key == ir.ModelKey:
			if hasModel {
				return false
			}
			if _, ok := wire.UnwrapPlainString(vraw); !ok {
				return false
			}
			nodes++
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case key == ir.TextKey:
			if hasText || raw[vs] != '"' {
				return false
			}
			se, plain, ok := wire.ScanStringStrict(raw, vs)
			if !ok || !plain || se != ve {
				return false
			}
			nodes++
			textVal = Value{raw: vraw}
			hasText = true
		default:
			return false
		}
		return true
	})
	if !ok || wire.SkipSpace(raw, endPos) != len(raw) || !hasText {
		return nil, false, nil
	}
	if ir.IDKey != "" && !hasID {
		return nil, false, nil
	}
	if ir.ModelKey != "" && !hasModel {
		return nil, false, nil
	}
	resp := &Response{
		SchemaVersion: ProtocolCoreVersion,
		Source:        compiled.identity,
		ID:            idVal,
		Model:         modelVal,
		Status:        Value{raw: ir.StatusStatic},
		Content:       []Node{{Kind: TextNode, Payload: textVal}},
	}
	if compiled.native.Preserve {
		resp.Native = &Native{
			Source: Provenance{Protocol: compiled.identity, Direction: DecodeResponse, Scope: options.Scope},
			Value:  input,
		}
	}
	resp.nativeProof = &nativeResponseProof{
		sourceHash:         compiled.hash,
		limits:             limits,
		origRaw:            spanIdentity(raw),
		origModel:          modelVal,
		origID:             idVal,
		origStatus:         resp.Status,
		modelSpan:          modelSpan,
		noUnknown:          true,
		cleanSameProtoConv: true,
		origContent:        resp.Content,
	}
	stampNativeWireProof(ctx, compiled, DecodeResponse, "", input, limits, options)
	return resp, true, nil
}

// NativeEncodeGenericResponse executes O(1) same-protocol model splice or
// linear []byte emission for flat custom protocol responses.
func NativeEncodeGenericResponse(ctx context.Context, compiled *Compiled, response *Response, options EvaluationContext, ir native.ResponseIR) (Value, bool, error) {
	if !NativeCanFastPath(ctx, options) || !ir.Supported || response == nil {
		return Value{}, false, nil
	}
	if err := ctx.Err(); err != nil {
		return Value{}, true, err
	}
	limits := compiled.wireLimits(ctx, EncodeResponse)
	if ir.CanSpliceModel {
		if span, newModel, ok := nativeCanSpliceResponse(response, compiled, limits, options); ok {
			spliced := NativeSpliceStringField(response.Native.Value.raw, span, newModel.raw)
			if spliced.Len() <= limits.BufferBytes {
				stampNativeWireProof(ctx, compiled, EncodeResponse, "", spliced, limits, options)
				return spliced, true, nil
			}
		}
	}
	if response.Native != nil && CanPreserveNative(response.Native.Source, compiled.target(EncodeResponse, options)) {
		return Value{}, false, nil
	}
	// Linear []byte direct encoder for single-text-node flat custom response!
	if len(response.Content) == 1 && response.Content[0].Kind == TextNode &&
		!response.Content[0].Payload.IsZero() && response.Error.IsZero() && len(response.Metadata) == 0 && len(response.Attributes) == 0 &&
		len(ir.StaticLiterals) == 0 && response.Usage == nil {
		if ir.IDKey != "" && response.ID.IsZero() {
			return Value{}, false, nil
		}
		if ir.ModelKey != "" && response.Model.IsZero() {
			return Value{}, false, nil
		}
		type kv struct{ k, v string }
		var fields [3]kv
		n := 0
		if ir.IDKey != "" {
			fields[n] = kv{ir.IDKey, response.ID.raw}
			n++
		}
		if ir.ModelKey != "" {
			fields[n] = kv{ir.ModelKey, response.Model.raw}
			n++
		}
		fields[n] = kv{ir.TextKey, response.Content[0].Payload.raw}
		n++
		// Sort small fixed slice in canonical alphabetical key order
		for i := 1; i < n; i++ {
			for j := i; j > 0 && fields[j].k < fields[j-1].k; j-- {
				fields[j], fields[j-1] = fields[j-1], fields[j]
			}
		}
		est := 2 + n*8
		for i := 0; i < n; i++ {
			est += len(fields[i].k) + len(fields[i].v)
		}
		if est > limits.BufferBytes {
			return Value{}, false, nil
		}
		buf := make([]byte, 0, est)
		buf = append(buf, '{')
		for i := 0; i < n; i++ {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, '"')
			buf = append(buf, fields[i].k...)
			buf = append(buf, '"', ':')
			buf = append(buf, fields[i].v...)
		}
		buf = append(buf, '}')
		if len(buf) > limits.BufferBytes {
			return Value{}, false, nil
		}
		out := Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}
		stampNativeWireProof(ctx, compiled, EncodeResponse, "", out, limits, options)
		return out, true, nil
	}
	return Value{}, false, nil
}
