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

// CloneWithoutNativeCodec returns a copy of compiled with its attached nativeCodec
// cleared so differential tests can compare native fast paths against the VM on
// the exact same compiled revision.
func (compiled *Compiled) CloneWithoutNativeCodec() *Compiled {
	if compiled == nil {
		return nil
	}
	clone := *compiled
	clone.nativeCodec = nil
	return &clone
}

// CloneWithLimits returns a copy of compiled overriding its runtime resource
// limits while preserving the compiled programs and native codec.
func (compiled *Compiled) CloneWithLimits(limits Limits) *Compiled {
	if compiled == nil {
		return nil
	}
	clone := *compiled
	clone.limits = limits
	clone.explicitLimits = true
	return &clone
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
	modelKey := extractRootModelKey(compiled)
	if isStructurallyOpenAIChat(compiled, meta, modelKey) && canVouchPresetKernel(native.KernelOpenAIChat, document) {
		if cfg, ok := lookupOpenAIChatStreamConfig(meta); ok {
			ir.Kernel = native.KernelOpenAIChat
			ir.SameProtocolPassthrough = true
			ir.OpenAIChatStream = cfg
		}
	} else if isStructurallyAnthropic(compiled, meta, modelKey) && canVouchPresetKernel(native.KernelAnthropic, document) {
		if cfg, ok := lookupAnthropicStreamConfig(meta); ok {
			ir.Kernel = native.KernelAnthropic
			ir.SameProtocolPassthrough = true
			ir.AnthropicStream = cfg
		}
	}
	return ir
}

func extractRootModelKey(compiled *Compiled) string {
	decPlan := compiled.mappings[DecodeRequest].outputPlan
	modelField := findPlanField(decPlan, "model")
	if ptr, ok := extractStrictRootRead(modelField); ok && len(ptr) == 1 {
		return ptr[0]
	}
	return ""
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

var knownContinuationAllowedSegments = map[string]map[string]bool{
	"elysia_continuation": {"messages": true, "role": true, "elysia_continuation": true, "token": true},
	"signature":           {"messages": true, "content": true, "role": true, "signature": true, "type": true, "thinking": true},
	"encrypted_content":   {"input": true, "type": true, "encrypted_content": true, "summary": true, "content": true},
	"thoughtSignature":    {"contents": true, "parts": true, "role": true, "thoughtSignature": true, "thought": true, "text": true},
}

func extractContinuationMarkerFromPlan(plan *compiledOutputPlan) string {
	if plan == nil {
		return ""
	}
	// Walk only continuation.extract's own compiled AST so unrelated package
	// expressions in the shared runtime program table never pollute marker detection.
	var (
		wireSegments = make(map[string]struct{}, 8)
		foundMarkers = make(map[string]struct{}, 2)
		dynamicWire  bool
	)
	var walk func(*compiledOutputPlan)
	walk = func(node *compiledOutputPlan) {
		if node == nil || dynamicWire {
			return
		}
		if expr := node.expression; expr != nil {
			switch expr.op {
			case "keys", "entries":
				dynamicWire = true
				return
			case "read":
				switch expr.from {
				case "", "input", "root", "item":
					for _, seg := range expr.pointer {
						wireSegments[seg] = struct{}{}
						if _, isKnown := knownContinuationAllowedSegments[seg]; isKnown {
							foundMarkers[seg] = struct{}{}
						}
					}
				}
			}
		}
		walk(node.source)
		walk(node.body)
		walk(node.when)
		walk(node.then)
		walk(node.otherwise)
		for _, item := range node.items {
			walk(item)
		}
		if node.collections != nil {
			for _, f := range node.collections.fields {
				walk(f.expression)
			}
			for _, c := range node.collections.cases {
				walk(c)
			}
		}
	}
	walk(plan)
	if dynamicWire || len(foundMarkers) != 1 {
		return ""
	}
	var marker string
	for m := range foundMarkers {
		marker = m
	}
	allowed := knownContinuationAllowedSegments[marker]
	for seg := range wireSegments {
		if !allowed[seg] {
			return ""
		}
	}
	return marker
}

func extractContinuationMarker(compiled *Compiled) string {
	if compiled.packagePlan == nil || compiled.packagePlan.continuation == nil || !compiled.packagePlan.continuation.extract.isBound() {
		return ""
	}
	return compiled.packagePlan.continuation.marker
}

func isStructurallyOpenAIChat(compiled *Compiled, meta native.PackageMetadata, modelKey string) bool {
	if meta.RequiresMaxTokens || modelKey != "model" {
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

func isStructurallyAnthropic(compiled *Compiled, meta native.PackageMetadata, modelKey string) bool {
	if !meta.RequiresMaxTokens || modelKey != "model" {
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

// extractStrictRootRead returns the input pointer only when plan is a direct
// root read expression without conditional or fallback combinators.
func extractStrictRootRead(plan *compiledOutputPlan) ([]string, bool) {
	if plan == nil || plan.expression == nil {
		return nil, false
	}
	if plan.expression.op != "read" || (plan.expression.from != "" && plan.expression.from != "input") || len(plan.expression.pointer) == 0 {
		return nil, false
	}
	return plan.expression.pointer, true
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

func isSafeFlatEmitEffect(direction Direction, effect compiledSemanticEffect) bool {
	if effect.kind != "emit" || effect.scope != "" {
		return false
	}
	targetPointer := effect.corePointer
	if isPackageDecodeDirection(direction) {
		targetPointer = effect.wirePointer
	}
	if len(targetPointer) == 0 || effect.when == nil || effect.when.expression == nil {
		return false
	}
	// An emit effect is a guaranteed no-op on the fast path only when its guard
	// directly verifies the exact same input pointer is present.
	op := effect.when.expression.op
	if op != "exists" && op != "present" {
		return false
	}
	ptr, ok := extractStrictRootRead(effect.when.source)
	return ok && slices.Equal(ptr, targetPointer)
}

func hasUnsupportedDirectionFeatures(compiled *Compiled, direction Direction) bool {
	if validator, ok := compiled.wireContracts[direction].contextValidator.(*specWireValidator); ok && validator != nil && len(validator.assertions) > 0 {
		return true
	}
	finalContract := compiled.selectFinalWireContract(direction)
	if validator, ok := finalContract.contextValidator.(*specWireValidator); ok && validator != nil && len(validator.assertions) > 0 {
		return true
	}
	if compiled.mappings[direction].finalCheck.isBound() {
		return true
	}
	if compiled.packagePlan == nil {
		return false
	}
	if _, hasSeparateFinal := compiled.packagePlan.finalContracts[direction]; hasSeparateFinal {
		return true
	}
	if compiled.packagePlan.continuation != nil {
		return true
	}
	if direction == EncodeRequest && (compiled.packagePlan.hasCacheProjection || compiled.packagePlan.hasFieldProjection) {
		return true
	}
	for _, effect := range compiled.packagePlan.effects[direction] {
		if !isSafeFlatEmitEffect(direction, effect) {
			return true
		}
	}
	return false
}

type flatSchemaConstraints struct {
	types        map[string]native.FieldType
	required     map[string]bool
	allowUnknown bool
	hasSchema    bool
	msgItemOK    map[string]*wireSchemaPlan
}

func collectFlatSchemaConstraints(compiled *Compiled, directions ...Direction) (flatSchemaConstraints, bool) {
	out := flatSchemaConstraints{
		types:        map[string]native.FieldType{},
		required:     map[string]bool{},
		allowUnknown: true,
		msgItemOK:    map[string]*wireSchemaPlan{},
	}
	var plans []*wireSchemaPlan
	for _, dir := range directions {
		if v, ok := compiled.wireContracts[dir].contextValidator.(*specWireValidator); ok && v != nil && v.schema != nil {
			plans = append(plans, v.schema)
		}
		if dir == DecodeRequest || dir == EncodeRequest {
			if opSchema := compiled.operationSchemas["generate"]; opSchema != nil {
				plans = append(plans, opSchema)
			}
		}
	}
	for _, schema := range plans {
		out.hasSchema = true
		if schema.kind != ObjectType || schema.nullable || len(schema.enum) > 0 {
			return flatSchemaConstraints{}, false
		}
		if !schema.allowUnknown {
			out.allowUnknown = false
		}
		for _, reqKey := range schema.required {
			out.required[reqKey] = true
		}
		for _, prop := range schema.properties {
			if prop.shape == nil || prop.shape.nullable || len(prop.shape.enum) > 0 {
				return flatSchemaConstraints{}, false
			}
			ft := wireSchemaFieldType(prop.shape)
			if existing, seen := out.types[prop.name]; seen && existing != ft {
				return flatSchemaConstraints{}, false
			}
			if prop.shape.kind == ObjectType && (len(prop.shape.properties) > 0 || len(prop.shape.required) > 0 || !prop.shape.allowUnknown) {
				return flatSchemaConstraints{}, false
			}
			if prop.shape.kind == ArrayType && prop.shape.items != nil {
				out.msgItemOK[prop.name] = prop.shape.items
			}
			out.types[prop.name] = ft
		}
	}
	return out, true
}

func isSimpleMessagesItemSchema(item *wireSchemaPlan, roleKey, textKey string) bool {
	if item == nil {
		return true
	}
	if item.kind != ObjectType || item.nullable || len(item.enum) > 0 {
		return false
	}
	for _, reqKey := range item.required {
		if reqKey != roleKey && reqKey != textKey {
			return false
		}
	}
	for _, prop := range item.properties {
		if prop.shape == nil || prop.shape.nullable || len(prop.shape.enum) > 0 {
			return false
		}
		if prop.name != roleKey && prop.name != textKey {
			continue
		}
		if prop.shape.kind != StringType {
			return false
		}
	}
	return true
}

func isLiteralString(plan *compiledOutputPlan, wantRaw string) bool {
	return plan != nil && plan.expression != nil && plan.expression.op == "literal" && plan.expression.value.raw == wantRaw
}

func hasExactObjectFields(plan *compiledOutputPlan, allowed ...string) bool {
	if plan == nil || plan.collections == nil {
		return false
	}
	for _, field := range plan.collections.fields {
		if !slices.Contains(allowed, field.key) {
			return false
		}
	}
	return true
}

func isSymmetricFlatRequestEncodePlan(encPlan *compiledOutputPlan, ir *native.RequestIR, fieldMap map[string]native.RequestFieldSpec) bool {
	if encPlan == nil || encPlan.expression == nil || encPlan.expression.op != "object" || encPlan.collections == nil {
		return false
	}
	covered := make(map[string]bool, len(fieldMap))
	for _, ef := range encPlan.collections.fields {
		if ef.expression == nil || ef.expression.expression == nil {
			return false
		}
		if ef.expression.expression.op == "literal" && !ef.expression.expression.value.IsZero() {
			if ir.StaticLiterals == nil {
				ir.StaticLiterals = map[string]string{}
			}
			ir.StaticLiterals[ef.key] = ef.expression.expression.value.raw
			continue
		}
		spec, exists := fieldMap[ef.key]
		if !exists {
			return false
		}
		switch spec.TargetSlot {
		case "model":
			ptr, ok := extractStrictRootRead(ef.expression)
			if !ok || !slices.Equal(ptr, []string{"model"}) {
				return false
			}
		case "prompt":
			ptr, ok := extractStrictRootRead(ef.expression)
			if !ok || !slices.Equal(ptr, []string{"content", "0", "children", "0", "payload"}) {
				return false
			}
		case "param":
			ptr, ok := extractStrictRootRead(ef.expression)
			if !ok || !slices.Equal(ptr, []string{"parameters", spec.ParamName}) {
				return false
			}
		case "messages":
			if !isSymmetricMessagesEncodeField(ef.expression, ir.MsgRoleKey, ir.MsgTextKey) {
				return false
			}
		default:
			return false
		}
		covered[ef.key] = true
	}
	return len(covered) == len(fieldMap)
}

func isSymmetricMessagesEncodeField(plan *compiledOutputPlan, roleKey, textKey string) bool {
	if plan.expression.op != "map" || plan.source == nil || plan.body == nil {
		return false
	}
	srcPtr, ok := extractStrictRootRead(plan.source)
	if !ok || !slices.Equal(srcPtr, []string{"content"}) || !hasExactObjectFields(plan.body, roleKey, textKey) {
		return false
	}
	roleF := findPlanField(plan.body, roleKey)
	textF := findPlanField(plan.body, textKey)
	if roleF == nil || roleF.expression == nil || roleF.expression.op != "read" || roleF.expression.from != "item" || !slices.Equal(roleF.expression.pointer, []string{"role"}) {
		return false
	}
	if textF == nil || textF.expression == nil || textF.expression.op != "read" || textF.expression.from != "item" || !slices.Equal(textF.expression.pointer, []string{"children", "0", "payload"}) {
		return false
	}
	return true
}

func analyzeGenericRequestIR(compiled *Compiled) native.RequestIR {
	ir := native.RequestIR{
		PreserveNative: compiled.native.Preserve,
	}
	if hasUnsupportedDirectionFeatures(compiled, DecodeRequest) {
		return ir
	}
	decPlan := compiled.mappings[DecodeRequest].outputPlan
	encPlan := compiled.mappings[EncodeRequest].outputPlan
	if decPlan == nil || decPlan.expression == nil || decPlan.expression.op != "object" || decPlan.collections == nil || !compiled.mappings[DecodeRequest].hasCoreOutputPlan {
		return ir
	}
	if !hasExactObjectFields(decPlan, "schemaVersion", "model", "content", "parameters") {
		return ir
	}
	if verField := findPlanField(decPlan, "schemaVersion"); verField != nil && !isLiteralString(verField, "2") {
		return ir
	}

	modelPtr, ok := extractStrictRootRead(findPlanField(decPlan, "model"))
	if !ok || len(modelPtr) != 1 {
		return ir
	}
	ir.ModelKey = modelPtr[0]

	schema, schemaOK := collectFlatSchemaConstraints(compiled, DecodeRequest, EncodeRequest)
	if !schemaOK {
		return ir
	}
	if schema.hasSchema {
		ir.AllowUnknown = schema.allowUnknown
		ir.RequiredKeys = make([]string, 0, len(schema.required))
		for reqKey := range schema.required {
			ir.RequiredKeys = append(ir.RequiredKeys, reqKey)
		}
		slices.Sort(ir.RequiredKeys)
	}
	if modelType, hasModelType := schema.types[ir.ModelKey]; hasModelType && modelType != native.FieldString {
		return ir
	}

	fieldMap := map[string]native.RequestFieldSpec{
		ir.ModelKey: {
			WireKey:    ir.ModelKey,
			Type:       native.FieldString,
			Required:   true,
			TargetSlot: "model",
		},
	}

	if !extractFlatRequestContent(findPlanField(decPlan, "content"), schema, fieldMap, &ir) {
		return ir
	}
	if !extractFlatRequestParams(findPlanField(decPlan, "parameters"), schema, fieldMap, &ir) {
		return ir
	}

	// Ensure no schema-constrained array property is left unvalidated on a param slot.
	for wireKey, itemSchema := range schema.msgItemOK {
		if wireKey == ir.MessagesKey {
			if !isSimpleMessagesItemSchema(itemSchema, ir.MsgRoleKey, ir.MsgTextKey) {
				return ir
			}
			continue
		}
		if _, mapped := fieldMap[wireKey]; mapped {
			return ir
		}
	}
	// Every schema-required key must be mapped so flat decode never drops required fields.
	for _, reqKey := range ir.RequiredKeys {
		if _, mapped := fieldMap[reqKey]; !mapped {
			return ir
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

	encSymmetric := !hasUnsupportedDirectionFeatures(compiled, EncodeRequest) && isSymmetricFlatRequestEncodePlan(encPlan, &ir, fieldMap)
	ir.Supported = true
	ir.EncodeDisabled = !encSymmetric
	ir.CanSpliceModel = ir.PreserveNative && encSymmetric
	return ir
}

func extractFlatRequestContent(contentField *compiledOutputPlan, schema flatSchemaConstraints, fieldMap map[string]native.RequestFieldSpec, ir *native.RequestIR) bool {
	if contentField == nil || contentField.expression == nil {
		return false
	}
	if contentField.expression.op == "array" && len(contentField.items) == 1 {
		msg := contentField.items[0]
		if !hasExactObjectFields(msg, "kind", "role", "children") || !isLiteralString(findPlanField(msg, "kind"), `"message"`) {
			return false
		}
		roleF := findPlanField(msg, "role")
		childrenF := findPlanField(msg, "children")
		if roleF == nil || roleF.expression == nil || roleF.expression.op != "literal" || childrenF == nil || childrenF.expression == nil || childrenF.expression.op != "array" || len(childrenF.items) != 1 {
			return false
		}
		child := childrenF.items[0]
		if !hasExactObjectFields(child, "kind", "payload") || !isLiteralString(findPlanField(child, "kind"), `"text"`) {
			return false
		}
		cp := findPlanField(child, "payload")
		ptr, ok := extractStrictRootRead(cp)
		if !ok || len(ptr) != 1 {
			return false
		}
		if _, exists := fieldMap[ptr[0]]; exists {
			return false
		}
		ft := schema.types[ptr[0]]
		if ft == native.FieldAny {
			ft = native.FieldString
		} else if ft != native.FieldString {
			return false
		}
		ir.PromptKey = ptr[0]
		ir.PromptRole = roleF.expression.value.raw
		fieldMap[ir.PromptKey] = native.RequestFieldSpec{
			WireKey:    ir.PromptKey,
			Type:       ft,
			Required:   schema.required[ir.PromptKey] || cp.expression.isRequired,
			TargetSlot: "prompt",
		}
		return true
	}
	if contentField.expression.op == "map" && contentField.source != nil && contentField.body != nil {
		srcPtr, ok := extractStrictRootRead(contentField.source)
		if !ok || len(srcPtr) != 1 {
			return false
		}
		if _, exists := fieldMap[srcPtr[0]]; exists {
			return false
		}
		body := contentField.body
		if !hasExactObjectFields(body, "kind", "role", "children") || !isLiteralString(findPlanField(body, "kind"), `"message"`) {
			return false
		}
		roleF := findPlanField(body, "role")
		childrenF := findPlanField(body, "children")
		if roleF == nil || roleF.expression == nil || roleF.expression.op != "read" || roleF.expression.from != "item" || len(roleF.expression.pointer) != 1 ||
			childrenF == nil || childrenF.expression == nil || childrenF.expression.op != "array" || len(childrenF.items) != 1 {
			return false
		}
		child := childrenF.items[0]
		if !hasExactObjectFields(child, "kind", "payload") || !isLiteralString(findPlanField(child, "kind"), `"text"`) {
			return false
		}
		cp := findPlanField(child, "payload")
		if cp == nil || cp.expression == nil || cp.expression.op != "read" || cp.expression.from != "item" || len(cp.expression.pointer) != 1 {
			return false
		}
		ir.MessagesKey = srcPtr[0]
		ir.MsgRoleKey = roleF.expression.pointer[0]
		ir.MsgTextKey = cp.expression.pointer[0]
		fieldMap[ir.MessagesKey] = native.RequestFieldSpec{
			WireKey:    ir.MessagesKey,
			Type:       native.FieldArray,
			Required:   schema.required[ir.MessagesKey] || contentField.source.expression.isRequired,
			TargetSlot: "messages",
		}
		return true
	}
	return false
}

func extractFlatRequestParams(paramsField *compiledOutputPlan, schema flatSchemaConstraints, fieldMap map[string]native.RequestFieldSpec, ir *native.RequestIR) bool {
	if paramsField == nil {
		return true
	}
	if paramsField.expression == nil || paramsField.expression.op != "object" || paramsField.collections == nil {
		return false
	}
	for _, pf := range paramsField.collections.fields {
		ptr, ok := extractStrictRootRead(pf.expression)
		if !ok || len(ptr) != 1 {
			return false
		}
		wireKey := ptr[0]
		if _, exists := fieldMap[wireKey]; exists {
			return false
		}
		ft := schema.types[wireKey]
		if ft == native.FieldAny && pf.key == "stream" {
			ft = native.FieldBool
		}
		if pf.key == "stream" {
			ir.StreamKey = wireKey
		}
		fieldMap[wireKey] = native.RequestFieldSpec{
			WireKey:    wireKey,
			Type:       ft,
			Required:   schema.required[wireKey] || pf.expression.expression.isRequired,
			TargetSlot: "param",
			ParamName:  pf.key,
		}
	}
	return true
}

func isSymmetricFlatResponseEncodePlan(encPlan *compiledOutputPlan, ir *native.ResponseIR) bool {
	if encPlan == nil || encPlan.expression == nil || encPlan.expression.op != "object" || encPlan.collections == nil {
		return false
	}
	expectedCount := 1 // TextKey
	if ir.IDKey != "" {
		expectedCount++
	}
	if ir.ModelKey != "" {
		expectedCount++
	}
	covered := make(map[string]bool, expectedCount)
	for _, ef := range encPlan.collections.fields {
		if ef.expression == nil || ef.expression.expression == nil {
			return false
		}
		if ef.expression.expression.op == "literal" && !ef.expression.expression.value.IsZero() {
			if ir.StaticLiterals == nil {
				ir.StaticLiterals = map[string]string{}
			}
			ir.StaticLiterals[ef.key] = ef.expression.expression.value.raw
			continue
		}
		ptr, ok := extractStrictRootRead(ef.expression)
		if !ok {
			return false
		}
		switch {
		case ir.IDKey != "" && ef.key == ir.IDKey && slices.Equal(ptr, []string{"id"}):
			covered[ef.key] = true
		case ir.ModelKey != "" && ef.key == ir.ModelKey && slices.Equal(ptr, []string{"model"}):
			covered[ef.key] = true
		case ef.key == ir.TextKey && slices.Equal(ptr, []string{"content", "0", "payload"}):
			covered[ef.key] = true
		default:
			return false
		}
	}
	return len(covered) == expectedCount
}

func analyzeGenericResponseIR(compiled *Compiled) native.ResponseIR {
	ir := native.ResponseIR{
		PreserveNative: compiled.native.Preserve,
	}
	if hasUnsupportedDirectionFeatures(compiled, DecodeResponse) {
		return ir
	}
	decPlan := compiled.mappings[DecodeResponse].outputPlan
	encPlan := compiled.mappings[EncodeResponse].outputPlan
	if decPlan == nil || decPlan.expression == nil || decPlan.expression.op != "object" || decPlan.collections == nil || !compiled.mappings[DecodeResponse].hasCoreOutputPlan {
		return ir
	}
	if !hasExactObjectFields(decPlan, "schemaVersion", "id", "model", "status", "content") {
		return ir
	}
	if verField := findPlanField(decPlan, "schemaVersion"); verField != nil && !isLiteralString(verField, "2") {
		return ir
	}
	if idF := findPlanField(decPlan, "id"); idF != nil {
		ptr, ok := extractStrictRootRead(idF)
		if !ok || len(ptr) != 1 {
			return ir
		}
		ir.IDKey = ptr[0]
	}
	if modelF := findPlanField(decPlan, "model"); modelF != nil {
		ptr, ok := extractStrictRootRead(modelF)
		if !ok || len(ptr) != 1 {
			return ir
		}
		ir.ModelKey = ptr[0]
	}
	statusF := findPlanField(decPlan, "status")
	if statusF == nil || statusF.expression == nil || statusF.expression.op != "literal" || statusF.expression.value.IsZero() {
		return ir
	}
	ir.StatusStatic = statusF.expression.value.raw

	contentF := findPlanField(decPlan, "content")
	if contentF == nil || contentF.expression == nil || contentF.expression.op != "array" || len(contentF.items) != 1 {
		return ir
	}
	item := contentF.items[0]
	if !hasExactObjectFields(item, "kind", "payload") || !isLiteralString(findPlanField(item, "kind"), `"text"`) {
		return ir
	}
	textPtr, ok := extractStrictRootRead(findPlanField(item, "payload"))
	if !ok || len(textPtr) != 1 {
		return ir
	}
	ir.TextKey = textPtr[0]

	schema, schemaOK := collectFlatSchemaConstraints(compiled, DecodeResponse, EncodeResponse)
	if !schemaOK {
		return ir
	}
	if schema.hasSchema {
		ir.AllowUnknown = schema.allowUnknown
		ir.RequiredKeys = make([]string, 0, len(schema.required))
		for reqKey := range schema.required {
			if reqKey != ir.IDKey && reqKey != ir.ModelKey && reqKey != ir.TextKey {
				return ir
			}
			ir.RequiredKeys = append(ir.RequiredKeys, reqKey)
		}
		slices.Sort(ir.RequiredKeys)
		for _, wireKey := range []string{ir.IDKey, ir.ModelKey, ir.TextKey} {
			if wireKey == "" {
				continue
			}
			if ft, has := schema.types[wireKey]; has && ft != native.FieldString {
				return ir
			}
		}
	}

	encSymmetric := !hasUnsupportedDirectionFeatures(compiled, EncodeResponse) && isSymmetricFlatResponseEncodePlan(encPlan, &ir)
	ir.Supported = true
	ir.EncodeDisabled = !encSymmetric
	ir.CanSpliceModel = ir.PreserveNative && ir.ModelKey != "" && encSymmetric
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
			codec.DecodeRequest = func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Request, bool, error) {
				return NativeDecodeGenericRequest(ctx, c, input, options, reqIR, reqDispatch)
			}
			if !reqIR.EncodeDisabled {
				codec.EncodeRequest = func(ctx context.Context, c *Compiled, req *Request, options EvaluationContext) (Value, bool, error) {
					return NativeEncodeGenericRequest(ctx, c, req, options, reqIR)
				}
			}
		}
		if respIR.Supported {
			codec.DecodeResponse = func(ctx context.Context, c *Compiled, input Value, options EvaluationContext) (*Response, bool, error) {
				return NativeDecodeGenericResponse(ctx, c, input, options, respIR)
			}
			if !respIR.EncodeDisabled {
				codec.EncodeResponse = func(ctx context.Context, c *Compiled, resp *Response, options EvaluationContext) (Value, bool, error) {
					return NativeEncodeGenericResponse(ctx, c, resp, options, respIR)
				}
			}
		}
		return codec
	}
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
	nodes := 0
	if !checkNodeAndDepth(&nodes, 1, limits) {
		return nil, false, nil
	}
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
		if !consumeNativeNode(&nodes, limits) || seen[key] {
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
			if _, ok := wire.UnwrapPlainString(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case "prompt":
			if raw[vs] != '"' {
				return false
			}
			se, plain, ok := wire.ScanStringStrict(raw, vs)
			if !ok || !plain || se != ve || !consumeNativeNode(&nodes, limits) {
				return false
			}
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
	if !ok || wire.SkipSpace(raw, endPos) != len(raw) || !consumeNativeNode(&nodes, limits) || !hasModel {
		return nil, false, nil
	}
	for _, rk := range ir.RequiredKeys {
		if !seen[rk] {
			return nil, false, nil
		}
	}
	for _, field := range ir.Fields {
		if field.Required && !seen[field.WireKey] {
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
	origParamCopy := maps.Clone(params)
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
	if options.ResolveRequestScope == nil || options.readOnlyScopeResolver {
		req.nativeProof = &nativeRequestProof{
			sourceHash:   compiled.hash,
			limits:       limits,
			origNodes:    nodes,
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
		end, ok := wire.ScanValueStrict(raw, vs, 1, limits.Depth, limits.Nodes, nodes)
		return ok && end == ve
	default:
		end, ok := wire.ScanValueStrict(raw, vs, 1, limits.Depth, limits.Nodes, nodes)
		return ok && end == ve
	}
}

func nativeDecodeGenericMessages(raw string, start, end int, roleKey, textKey string, limits Limits, nodes *int, identity Identity) ([]Node, bool) {
	if !checkNodeAndDepth(nodes, 2, limits) {
		return nil, false
	}
	i := wire.SkipSpace(raw, start+1)
	if i >= end {
		return nil, false
	}
	if raw[i] == ']' {
		return []Node{}, i+1 == end && consumeNativeNode(nodes, limits)
	}
	result := make([]Node, 0, 4)
	for {
		if i >= end || raw[i] != '{' || !checkNodeAndDepth(nodes, 3, limits) {
			return nil, false
		}
		var roleVal, textVal Value
		var hasRole, hasText bool
		msgEnd, ok := wire.ScanObjectFields(raw, i, func(mk string, mvs, mve int) bool {
			if !consumeNativeNode(nodes, limits) {
				return false
			}
			mv := raw[mvs:mve]
			switch mk {
			case roleKey:
				if hasRole {
					return false
				}
				if _, ok := wire.UnwrapPlainString(mv); !ok || !consumeNativeNode(nodes, limits) {
					return false
				}
				roleVal = Value{raw: mv}
				hasRole = true
			case textKey:
				if hasText || raw[mvs] != '"' {
					return false
				}
				se, plain, ok := wire.ScanStringStrict(raw, mvs)
				if !ok || !plain || se != mve || !consumeNativeNode(nodes, limits) {
					return false
				}
				textVal = Value{raw: mv}
				hasText = true
			default:
				return false
			}
			return true
		})
		if !ok || !hasRole || !hasText || !consumeNativeNode(nodes, limits) { // message '}'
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
			return result, i+1 == end && consumeNativeNode(nodes, limits)
		}
		if raw[i] != ',' {
			return nil, false
		}
		i = wire.SkipSpace(raw, i+1)
	}
}

func appendQuotedJSONKey(buf []byte, key string) []byte {
	if wire.PlainJSONString(key) {
		buf = append(buf, '"')
		buf = append(buf, key...)
		return append(buf, '"')
	}
	quoted, err := json.Marshal(key)
	if err != nil {
		return buf
	}
	return append(buf, quoted...)
}

func hasExtraFlatNodeMeta(node Node, isMessage bool) bool {
	if !node.ID.IsZero() || !node.Status.IsZero() || !node.Name.IsZero() || !node.CallID.IsZero() ||
		node.Input != nil || len(node.Cache) != 0 || len(node.Resources) != 0 ||
		len(node.Attributes) != 0 || len(node.Metadata) != 0 || len(node.ReasoningContent) != 0 {
		return true
	}
	if !isMessage && (!node.Role.IsZero() || len(node.Children) != 0) {
		return true
	}
	if isMessage && !node.Payload.IsZero() {
		return true
	}
	return false
}

// NativeEncodeGenericRequest executes O(1) same-protocol model splice for any
// custom protocol matching ir, or directly encodes flat prompt/message requests
// to a linear []byte buffer without vmTape or intermediate AST nodes.
func NativeEncodeGenericRequest(ctx context.Context, compiled *Compiled, request *Request, options EvaluationContext, ir native.RequestIR) (Value, bool, error) {
	if !NativeCanFastPath(ctx, options) || !ir.Supported || ir.EncodeDisabled {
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
	if ir.PromptKey == "" || len(ir.StaticLiterals) != 0 || request == nil ||
		request.SchemaVersion != ProtocolCoreVersion || request.OutputLimitDefault ||
		!request.Model.IsStringValue() || len(request.Tools) != 0 || !request.ToolChoice.IsZero() ||
		request.Reasoning != nil || len(request.Cache) != 0 || len(request.Resources) != 0 ||
		request.ClientOutput != nil || len(request.Content) != 1 {
		return Value{}, false, nil
	}
	msg := request.Content[0]
	if msg.Kind != MessageNode || msg.Role.raw != ir.PromptRole || hasExtraFlatNodeMeta(msg, true) || len(msg.Children) != 1 {
		return Value{}, false, nil
	}
	textNode := msg.Children[0]
	if textNode.Kind != TextNode || !textNode.Payload.IsStringValue() || hasExtraFlatNodeMeta(textNode, false) {
		return Value{}, false, nil
	}
	type kv struct{ k, v string }
	fields := make([]kv, 0, len(ir.Fields))
	fields = append(fields, kv{ir.ModelKey, request.Model.raw})
	fields = append(fields, kv{ir.PromptKey, textNode.Payload.raw})
	matchedParams := 0
	nodes := 0
	if !checkNodeAndDepth(&nodes, 1, limits) { // '{'
		return Value{}, false, nil
	}
	nodes += 4 // model k+v, prompt k+v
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
		if !consumeNativeNode(&nodes, limits) || !nativeValidateTypedScalar(val.raw, 0, len(val.raw), f.Type, limits, &nodes) {
			return Value{}, false, nil
		}
		fields = append(fields, kv{f.WireKey, val.raw})
		matchedParams++
	}
	if matchedParams != len(request.Parameters) || !consumeNativeNode(&nodes, limits) { // '}'
		return Value{}, false, nil
	}
	for i := 1; i < len(fields); i++ {
		for j := i; j > 0 && fields[j].k < fields[j-1].k; j-- {
			fields[j], fields[j-1] = fields[j-1], fields[j]
		}
	}
	est := 2 + len(fields)*8
	for _, f := range fields {
		est += len(f.k) + len(f.v)
	}
	if est > limits.BufferBytes {
		return Value{}, false, nil
	}
	buf := make([]byte, 0, est)
	buf = append(buf, '{')
	for i, f := range fields {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendQuotedJSONKey(buf, f.k)
		buf = append(buf, ':')
		buf = append(buf, f.v...)
	}
	buf = append(buf, '}')
	if len(buf) > limits.BufferBytes {
		return Value{}, false, nil
	}
	out := Value{raw: unsafe.String(unsafe.SliceData(buf), len(buf))}
	stampNativeWireProof(ctx, compiled, EncodeRequest, "generate", out, limits, options)
	return out, true, nil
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
	nodes := 0
	if !checkNodeAndDepth(&nodes, 1, limits) {
		return nil, false, nil
	}
	var (
		idVal, modelVal, textVal Value
		modelSpan                [2]int
		hasID, hasModel, hasText bool
	)
	endPos, ok := wire.ScanObjectFields(raw, 0, func(key string, vs, ve int) bool {
		if !consumeNativeNode(&nodes, limits) {
			return false
		}
		vraw := raw[vs:ve]
		switch {
		case ir.IDKey != "" && key == ir.IDKey:
			if hasID {
				return false
			}
			if _, ok := wire.UnwrapPlainString(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			idVal = Value{raw: vraw}
			hasID = true
		case ir.ModelKey != "" && key == ir.ModelKey:
			if hasModel {
				return false
			}
			if _, ok := wire.UnwrapPlainString(vraw); !ok || !consumeNativeNode(&nodes, limits) {
				return false
			}
			modelVal = Value{raw: vraw}
			modelSpan = [2]int{vs, ve}
			hasModel = true
		case key == ir.TextKey:
			if hasText || raw[vs] != '"' {
				return false
			}
			se, plain, ok := wire.ScanStringStrict(raw, vs)
			if !ok || !plain || se != ve || !consumeNativeNode(&nodes, limits) {
				return false
			}
			textVal = Value{raw: vraw}
			hasText = true
		default:
			return false
		}
		return true
	})
	if !ok || wire.SkipSpace(raw, endPos) != len(raw) || !consumeNativeNode(&nodes, limits) || !hasText {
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
	if !NativeCanFastPath(ctx, options) || !ir.Supported || ir.EncodeDisabled || response == nil {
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
	// Linear []byte direct encoder for single-text-node flat custom response.
	if response.SchemaVersion != ProtocolCoreVersion || response.Status.raw != ir.StatusStatic ||
		!response.Error.IsZero() || len(response.Metadata) != 0 || len(response.Attributes) != 0 ||
		len(ir.StaticLiterals) != 0 || response.Usage != nil || len(response.Content) != 1 {
		return Value{}, false, nil
	}
	textNode := response.Content[0]
	if textNode.Kind != TextNode || !textNode.Payload.IsStringValue() || hasExtraFlatNodeMeta(textNode, false) {
		return Value{}, false, nil
	}
	if ir.IDKey != "" && !response.ID.IsStringValue() {
		return Value{}, false, nil
	}
	if ir.ModelKey != "" && !response.Model.IsStringValue() {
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
	fields[n] = kv{ir.TextKey, textNode.Payload.raw}
	n++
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
		buf = appendQuotedJSONKey(buf, fields[i].k)
		buf = append(buf, ':')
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
