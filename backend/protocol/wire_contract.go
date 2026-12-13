package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"weak"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

// --- wire_contract.go ---

type contextualWireValidator interface {
	validate(context.Context, Direction, Value, Limits) error
}

// compiledWireContract is pinned independently of the execution mapping. Its
// validators check the delivered wire independently of the Mapping program.
type compiledWireContract struct {
	validator        WireOutputValidator
	contextValidator contextualWireValidator
	packageStream    *compiledPackageStreamContract
}

// --- wire_constraint.go ---

type wireConstraintCompiler struct {
	definitions map[string][]WireAssertion
	references  map[string][]WireAssertion
	used        map[string]bool
	resolving   map[string]bool
	instances   map[referenceContext][]compiledWireConstraint
}

type compiledWireConstraint struct {
	scope        compiledReference
	checks       []compiledWireAssertion
	dependencies []string
}

func newWireConstraintCompiler(definitions map[string][]WireAssertion) *wireConstraintCompiler {
	return &wireConstraintCompiler{definitions: definitions, used: map[string]bool{},
		resolving: map[string]bool{}, instances: map[referenceContext][]compiledWireConstraint{}}
}

func (expressions *expressionCompiler) compileWireConstraint(assertion WireAssertion, path string, scope expressionScope, depth int) ([]compiledWireAssertion, error) {
	if assertion.Schema != nil || assertion.Code != "" ||
		assertion.Reason != "" || assertion.Check != nil || assertion.Each != nil || assertion.ReasonExpression != nil || assertion.Diagnostic != nil {
		return nil, fmt.Errorf("%s/ref: a constraint call cannot override its declaration", path)
	}
	compiler, name := expressions.constraints, assertion.Ref
	if compiler == nil || !definitionIdentifier.MatchString(name) || len(compiler.definitions[name]) == 0 || compiler.resolving[name] {
		return nil, fmt.Errorf("%s/ref: requires a nonempty, nonrecursive Spec constraint %q", path, name)
	}
	compiler.used[name] = true
	key := referenceKey(name, scope)
	for _, cached := range compiler.instances[key] {
		if !cached.scope.matches(scope) {
			continue
		}
		maximumDepth := depth + cached.scope.expansionDepth
		if maximumDepth > expressions.limits.Depth {
			return nil, fmt.Errorf("%s/ref: constraint call exceeds the depth limit", path)
		}
		expressions.maximumDepth = max(expressions.maximumDepth, maximumDepth)
		expressions.includeReferences(cached.scope.dependencies)
		compiler.include(cached.dependencies)
		return cached.checks, nil
	}

	parentExpressions, parentConstraints := expressions.mappingReferences, compiler.references
	expressionDependencies := map[string]Expression{}
	constraintDependencies := map[string][]WireAssertion{name: compiler.definitions[name]}
	expressions.mappingReferences, compiler.references = expressionDependencies, constraintDependencies
	compiler.resolving[name] = true
	parentDepth := expressions.maximumDepth
	expressions.maximumDepth = depth
	checks, err := compileWireAssertionsInScope(compiler.definitions[name], "/spec/constraints/"+escapePointer(name), scope, expressions, depth+1)
	expansionDepth := expressions.maximumDepth - depth
	expressions.maximumDepth = max(parentDepth, expressions.maximumDepth)
	delete(compiler.resolving, name)
	expressions.mappingReferences, compiler.references = parentExpressions, parentConstraints
	if err != nil {
		return nil, err
	}
	context := captureReferenceScope(scope)
	context.expansionDepth, context.dependencies = expansionDepth, sortedKeys(expressionDependencies)
	compiled := compiledWireConstraint{scope: context, checks: checks, dependencies: sortedKeys(constraintDependencies)}
	compiler.instances[key] = append(compiler.instances[key], compiled)
	expressions.includeReferences(compiled.scope.dependencies)
	compiler.include(compiled.dependencies)
	return checks, nil
}

func (compiler *wireConstraintCompiler) include(names []string) {
	if compiler.references != nil {
		for _, name := range names {
			compiler.references[name] = compiler.definitions[name]
		}
	}
}

// --- wire_contract_spec.go ---

type WireContractSpec struct {
	Base       string              `json:"base,omitempty"`
	Schema     *ValueSchema        `json:"schema,omitempty"`
	Assertions []WireAssertion     `json:"assertions,omitempty"`
	Stream     *ProtocolStreamSpec `json:"stream,omitempty"`
}

// WireAssertion checks one wire location when its optional condition is true.
// An empty path selects the document; a declared schema rejects missing values.
// When observes the containing document, Check observes the selected value,
// and root always observes the original document. Each checks array members in
// source order, keeping diagnostic paths tied to the wire rather than output
// positions. Optional fields use an explicit exists condition. Schema may be
// omitted for a check-only assertion; each always requires an array schema.
type WireAssertion struct {
	// Ref calls a named Spec constraint at Path, preserving the document root.
	// When gates the call in its containing scope; shared checks cannot be overridden.
	Ref    string          `json:"ref,omitempty"`
	Path   string          `json:"path,omitempty"`
	When   *Expression     `json:"when,omitempty"`
	Schema *ValueSchema    `json:"schema,omitempty"`
	Code   IssueCode       `json:"code,omitempty"`
	Reason string          `json:"reason,omitempty"`
	Check  *Expression     `json:"check,omitempty"`
	Each   []WireAssertion `json:"each,omitempty"`
	// ReasonExpression replaces Reason and reads the same current container and
	// root as When. It runs only after this assertion fails, under its budget.
	ReasonExpression *Expression `json:"reasonExpression,omitempty"`
	// Diagnostic preserves the declared boundary's classification. A Check
	// branch using reject supplies its own diagnostic instead. A non-nil
	// diagnostic may explicitly retain an unspecified stage from that boundary.
	Diagnostic *RejectDiagnostic `json:"diagnostic,omitempty"`
}

type wireAssertionGuardKind uint8

const (
	wireGuardNone wireAssertionGuardKind = iota
	wireGuardExists
	wireGuardPresent
	wireGuardNotExists
	wireGuardNotPresent
	wireGuardEqualRaw
	wireGuardNotEqualRaw
	wireGuardType
	wireGuardNotType
)

type wireAssertionGuardItem struct {
	kind wireAssertionGuardKind
	key  string
	path []string
	raw  string
}

type wireAssertionGuard struct {
	items []wireAssertionGuardItem
	exact bool
	isAny bool
}

type wireCheckGuardKind uint8

const (
	wireCheckGuardNone wireCheckGuardKind = iota
	wireCheckGuardNotIfFalse
	wireCheckGuardSelfEqualRaw
	wireCheckGuardSelfNotEqualRaw
	wireCheckGuardSelfIntGTE0
	wireCheckGuardSelfType
)

type wireCheckGuard struct {
	kind  wireCheckGuardKind
	guard wireAssertionGuard
	raw   string
}

type compiledWireAssertion struct {
	group         []compiledWireAssertion
	groupAnyKey   []string
	groupSteps    int
	path          string
	pointer       []string
	when          runtimeExpression
	guard         wireAssertionGuard
	checkGuard    wireCheckGuard
	schema        *wireSchemaPlan
	code          IssueCode
	reason        string
	reasonProgram runtimeExpression
	check         runtimeExpression
	each          []compiledWireAssertion
	diagnostic    *RejectDiagnostic
}

type specWireValidator struct {
	schema            *wireSchemaPlan
	assertions        []compiledWireAssertion
	byType            map[string][]compiledWireAssertion
	defaultAssertions []compiledWireAssertion
	projection        wireAssertionProjection
	limits            Limits
}

func isSingleRootKeyGuard(guard wireAssertionGuard) bool {
	if !guard.exact || len(guard.items) == 0 {
		return false
	}
	for _, item := range guard.items {
		if len(item.path) != 0 {
			return false
		}
	}
	return true
}

func compileTypePartitionedAssertions(assertions []compiledWireAssertion) (map[string][]compiledWireAssertion, []compiledWireAssertion) {
	// Identify assertions gated solely on pure root-key predicates containing equal(/type, "<literal>").
	var typeValues []string
	seen := map[string]bool{}
	gatedCount := 0
	for i := range assertions {
		a := &assertions[i]
		if !a.when.isBound() || a.guard.isAny || !isSingleRootKeyGuard(a.guard) {
			continue
		}
		for _, item := range a.guard.items {
			if item.kind == wireGuardEqualRaw && item.key == "type" && vmPlainQuotedString(item.raw) {
				gatedCount++
				if !seen[item.raw] {
					seen[item.raw] = true
					typeValues = append(typeValues, item.raw)
				}
				break
			}
		}
	}
	if gatedCount < 3 || len(typeValues) == 0 {
		return nil, nil
	}
	matchesType := func(a *compiledWireAssertion, rawType string) bool {
		if !a.when.isBound() || a.guard.isAny || !isSingleRootKeyGuard(a.guard) {
			return true
		}
		for _, item := range a.guard.items {
			if item.kind == wireGuardEqualRaw && item.key == "type" && vmPlainQuotedString(item.raw) {
				if item.raw != rawType {
					return false
				}
			}
		}
		return true
	}
	byType := make(map[string][]compiledWireAssertion, len(typeValues))
	for _, rawType := range typeValues {
		var list []compiledWireAssertion
		for i := range assertions {
			if matchesType(&assertions[i], rawType) {
				list = append(list, assertions[i])
			}
		}
		byType[rawType] = list
	}
	var defaults []compiledWireAssertion
	for i := range assertions {
		if matchesType(&assertions[i], "") {
			defaults = append(defaults, assertions[i])
		}
	}
	return byType, defaults
}

func (expressions *expressionCompiler) compileWireContractSpec(spec WireContractSpec, path string) (compiledWireContract, error) {
	limits := expressions.limits
	if spec.Schema == nil {
		return compiledWireContract{}, fmt.Errorf("%s/schema: wire schema is required", path)
	}
	schema, err := expressions.compileWireSchemaPlan(spec.Schema)
	if err != nil {
		return compiledWireContract{}, locateMappingError(path+"/schema", err)
	}
	validator := &specWireValidator{schema: schema, limits: limits}
	validator.assertions, err = compileWireAssertions(spec.Assertions, path+"/assertions", spec.Schema, spec.Schema, expressions, 1)
	if err != nil {
		return compiledWireContract{}, err
	}
	validator.byType, validator.defaultAssertions = compileTypePartitionedAssertions(validator.assertions)
	validator.projection = compileWireAssertionProjection(validator.assertions)
	stream, err := expressions.compilePackageStreamContract(spec.Stream, path+"/stream")
	if err != nil {
		return compiledWireContract{}, err
	}
	return compiledWireContract{validator: validator, contextValidator: validator, packageStream: stream}, nil
}

func compileWireAssertions(assertions []WireAssertion, path string, input, root *ValueSchema, expressions *expressionCompiler, depth int) ([]compiledWireAssertion, error) {
	return compileWireAssertionsInScope(assertions, path, expressionScope{input: input, root: root, isWireContract: true}, expressions, depth)
}

func compileWireAssertionsInScope(assertions []WireAssertion, path string, scope expressionScope, expressions *expressionCompiler, depth int) ([]compiledWireAssertion, error) {
	if len(assertions) == 0 {
		return nil, nil
	}
	if depth > expressions.limits.Depth || len(assertions) > definitionLimits(expressions.limits).Nodes-expressions.nodes {
		return nil, fmt.Errorf("%s: exceeds assertion depth or node limit", path)
	}
	expressions.nodes += len(assertions)
	expressions.maximumDepth = max(expressions.maximumDepth, depth)
	checks := make([]compiledWireAssertion, 0, len(assertions))
	for index, assertion := range assertions {
		at := fmt.Sprintf("%s/%d", path, index)
		pointer, err := parsePointer(assertion.Path)
		if err != nil {
			return nil, locateMappingError(at+"/path", err)
		}
		if assertion.Ref != "" {
			whenPlan, err := compileWirePredicateInScope(assertion.When, at+"/when", scope, expressions, depth)
			if err != nil {
				return nil, err
			}
			when, err := expressions.compileRuntimeExpression(whenPlan)
			if err != nil {
				return nil, err
			}
			selected := scope
			selected.input, err = schemaAtPointer(scope.input, pointer)
			if err != nil {
				return nil, locateMappingError(at+"/path", err)
			}
			group, err := expressions.compileWireConstraint(assertion, at, selected, depth)
			if err != nil {
				return nil, err
			}
			guard := extractWirePlanGuard(whenPlan)
			if len(guard.items) == 0 {
				guard = extractWireAssertionGuard(assertion.When)
			}
			var groupAnyKey []string
			var groupSteps int
			if len(pointer) == 0 {
				groupAnyKey, groupSteps = summarizeWireAssertionGroupKeys(group)
			}
			checks = append(checks, compiledWireAssertion{group: group, groupAnyKey: groupAnyKey, groupSteps: groupSteps, path: assertion.Path, pointer: pointer, when: when, guard: guard})
			continue
		}
		if assertion.Code != "" && !slices.Contains([]IssueCode{InvalidInput, UnsupportedCapability, UpstreamContractViolation, InvalidAssociation, ConversionRejected}, assertion.Code) {
			return nil, fmt.Errorf("%s/code: expected an input, capability, association or wire-contract diagnostic", at)
		}
		check := compiledWireAssertion{path: assertion.Path, pointer: pointer, code: assertion.Code, reason: assertion.Reason, guard: extractWireAssertionGuard(assertion.When), checkGuard: extractWireCheckGuard(assertion.Check, len(pointer) == 0)}
		reason, err := compileWireReasonInScope(assertion, at, scope, expressions, depth)
		if err != nil {
			return nil, err
		}
		check.reasonProgram, err = expressions.compileRuntimeExpression(reason)
		if err != nil {
			return nil, err
		}
		if assertion.Diagnostic != nil {
			if err := validateBoundaryDiagnostic(*assertion.Diagnostic, at+"/diagnostic"); err != nil {
				return nil, err
			}
			classification := *assertion.Diagnostic
			check.diagnostic = &classification
		}
		whenPlan, err := compileWirePredicateInScope(assertion.When, at+"/when", scope, expressions, depth)
		if err != nil {
			return nil, err
		}
		if planGuard := extractWirePlanGuard(whenPlan); len(planGuard.items) != 0 && (planGuard.exact || !check.guard.exact) {
			check.guard = planGuard
		}
		check.when, err = expressions.compileRuntimeExpression(whenPlan)
		if err != nil {
			return nil, err
		}
		selected := scope
		if assertion.Schema == nil {
			if assertion.Check == nil || len(assertion.Each) != 0 {
				return nil, fmt.Errorf("%s: an assertion without schema requires check and cannot use each", at)
			}
			selected.input, err = schemaAtPointer(scope.input, pointer)
			if err != nil {
				return nil, locateMappingError(at+"/path", err)
			}
		} else {
			schema, schemaErr := expressions.compileWireSchemaPlan(assertion.Schema)
			if schemaErr != nil {
				return nil, locateMappingError(at+"/schema", schemaErr)
			}
			check.schema = schema
			selected.input = assertion.Schema
		}
		checkPlan, err := compileWirePredicateInScope(assertion.Check, at+"/check", selected, expressions, depth)
		if err != nil {
			return nil, err
		}
		if check.checkGuard.kind == wireCheckGuardNone && checkPlan != nil {
			check.checkGuard = extractWirePlanCheckGuard(checkPlan, len(pointer) == 0)
		}
		check.check, err = expressions.compileRuntimeExpression(checkPlan)
		if err != nil {
			return nil, err
		}
		if len(assertion.Each) != 0 {
			if assertion.Schema.Type != ArrayType || assertion.Schema.Nullable {
				return nil, fmt.Errorf("%s/each: requires a non-nullable array schema", at)
			}
			selected.input = assertion.Schema.Items
			check.each, err = compileWireAssertionsInScope(assertion.Each, at+"/each", selected, expressions, depth+1)
			if err != nil {
				return nil, err
			}
		}
		checks = append(checks, check)
	}
	return checks, nil
}

func compileWireRuntimePredicate(expression *Expression, path string, scope expressionScope, compiler *expressionCompiler, depth int) (runtimeExpression, error) {
	plan, err := compileWirePredicateInScope(expression, path, scope, compiler, depth)
	if err != nil {
		return runtimeExpression{}, err
	}
	return compiler.compileRuntimeExpression(plan)
}

func compileWirePredicateInScope(expression *Expression, path string, scope expressionScope, compiler *expressionCompiler, depth int) (*compiledOutputPlan, error) {
	if expression == nil {
		return nil, nil
	}
	plan, err := compiler.compilePlan(*expression, path, scope, depth)
	if err != nil {
		return nil, err
	}
	if !isAssignable(plan.expression.result, BooleanType) {
		return nil, fmt.Errorf("%s: condition must produce a boolean", path)
	}
	return plan, nil
}

func compileWireReasonInScope(assertion WireAssertion, path string, scope expressionScope, compiler *expressionCompiler, depth int) (*compiledOutputPlan, error) {
	if assertion.ReasonExpression == nil {
		if strings.TrimSpace(assertion.Reason) == "" {
			return nil, fmt.Errorf("%s/reason: diagnostic text or reasonExpression is required", path)
		}
		return nil, nil
	}
	if assertion.Reason != "" {
		return nil, fmt.Errorf("%s/reasonExpression: cannot be combined with reason", path)
	}
	path += "/reasonExpression"
	plan, err := compiler.compilePlan(*assertion.ReasonExpression, path, scope, depth)
	if err != nil {
		return nil, err
	}
	if plan.expression.result != StringType || !localProjectionCondition(plan) {
		return nil, fmt.Errorf("%s: diagnostic must produce a string using only the current wire input or root", path)
	}
	return plan, nil
}

func (validator *specWireValidator) ValidateWireOutput(direction Direction, value Value) error {
	return validator.validate(context.Background(), direction, value, validator.limits)
}

func (validator *specWireValidator) validate(ctx context.Context, direction Direction, value Value, effectiveLimits Limits) error {
	return validator.validateInputView(ctx, direction, newInputView(value), effectiveLimits)
}

func extractWireAssertionGuard(expr *Expression) wireAssertionGuard {
	if expr == nil {
		return wireAssertionGuard{}
	}
	if expr.Op == "any" && len(expr.Items) > 0 {
		var items []wireAssertionGuardItem
		allExact := true
		for index := range expr.Items {
			var sub []wireAssertionGuardItem
			if !collectWireAssertionGuard(&expr.Items[index], &sub) || len(sub) != 1 {
				allExact = false
				break
			}
			items = append(items, sub[0])
		}
		if allExact && len(items) > 0 {
			return wireAssertionGuard{items: items, exact: true, isAny: true}
		}
		return wireAssertionGuard{}
	}
	var guard wireAssertionGuard
	guard.exact = collectWireAssertionGuard(expr, &guard.items)
	if len(guard.items) == 0 {
		guard.exact = false
	}
	return guard
}

func isWireGuardSelfRead(expr *Expression) bool {
	return expr != nil && expr.Op == "read" && !expr.Required && (expr.From == "" || expr.From == "input") && expr.Path == ""
}

func extractWireCheckGuard(expr *Expression, isRoot bool) wireCheckGuard {
	if expr == nil {
		return wireCheckGuard{}
	}
	switch expr.Op {
	case "not":
		src := expr.Source
		if src == nil {
			return wireCheckGuard{}
		}
		if isRoot && src.Op == "if" && src.Otherwise != nil && src.Otherwise.Op == "literal" && src.Otherwise.Value.raw == "false" {
			guard := extractWireAssertionGuard(src.When)
			if guard.exact && len(guard.items) != 0 {
				return wireCheckGuard{kind: wireCheckGuardNotIfFalse, guard: guard}
			}
		}
		if src.Op == "equal" && len(src.Items) == 2 {
			if isWireGuardSelfRead(&src.Items[0]) {
				if raw, ok := isWireGuardPlainLiteral(&src.Items[1]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfNotEqualRaw, raw: raw}
				}
			}
			if isWireGuardSelfRead(&src.Items[1]) {
				if raw, ok := isWireGuardPlainLiteral(&src.Items[0]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfNotEqualRaw, raw: raw}
				}
			}
		}
	case "integer":
		if expr.Operation == "gte" && len(expr.Items) == 2 && isWireGuardSelfRead(&expr.Items[0]) &&
			expr.Items[1].Op == "literal" && expr.Items[1].Value.raw == "0" {
			return wireCheckGuard{kind: wireCheckGuardSelfIntGTE0}
		}
	case "if":
		if expr.When != nil && expr.When.Op == "is_integer" && isWireGuardSelfRead(expr.When.Source) &&
			expr.Then != nil && expr.Then.Op == "integer" && expr.Then.Operation == "gte" &&
			len(expr.Then.Items) == 2 && isWireGuardSelfRead(&expr.Then.Items[0]) &&
			expr.Then.Items[1].Op == "literal" && expr.Then.Items[1].Value.raw == "0" {
			return wireCheckGuard{kind: wireCheckGuardSelfIntGTE0}
		}
	}
	return wireCheckGuard{}
}

func (check wireCheckGuard) eval(input Value, fields *objectFieldView, objects *planObjectReader, reader *valueReader, selected Value) wireGuardVerdict {
	switch check.kind {
	case wireCheckGuardNotIfFalse:
		if fields != nil && check.guard.eval(input, fields, objects, reader) == wireGuardFalse {
			return wireGuardTrue
		}
	case wireCheckGuardSelfEqualRaw:
		if selected.raw == check.raw {
			return wireGuardTrue
		}
	case wireCheckGuardSelfNotEqualRaw:
		raw := selected.raw
		if raw == check.raw {
			return wireGuardUnknown // fall through to evalBool for exact failure
		}
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && strings.IndexByte(raw, '\\') < 0 {
			return wireGuardTrue
		}
		if check.raw[0] == '"' && len(raw) > 0 && raw[0] != '"' && raw[0] != ' ' && raw[0] != '\t' && raw[0] != '\r' && raw[0] != '\n' {
			return wireGuardTrue
		}
	case wireCheckGuardSelfIntGTE0:
		raw := selected.raw
		if len(raw) > 0 && len(raw) <= 18 {
			ok := true
			for i := 0; i < len(raw); i++ {
				if raw[i] < '0' || raw[i] > '9' {
					ok = false
					break
				}
			}
			if ok && (len(raw) == 1 || raw[0] != '0') {
				return wireGuardTrue
			}
		}
	case wireCheckGuardSelfType:
		if jsonValueKind(selected) == check.raw {
			return wireGuardTrue
		}
	}
	return wireGuardUnknown
}

func isWirePlanSelfRead(plan *compiledOutputPlan) bool {
	return plan != nil && plan.expression != nil && plan.expression.op == "read" && !plan.expression.isRequired &&
		(plan.expression.from == "" || plan.expression.from == "input") && len(plan.expression.pointer) == 0
}

func isWirePlanTypeLiteral(plan *compiledOutputPlan) (string, bool) {
	raw, ok := isWirePlanPlainLiteral(plan)
	if !ok || len(raw) < 3 || raw[0] != '"' {
		return "", false
	}
	kind := raw[1 : len(raw)-1]
	switch kind {
	case "object", "array", "string", "number", "boolean", "null", "missing":
		return kind, true
	}
	return "", false
}

func extractWirePlanCheckGuard(plan *compiledOutputPlan, isRoot bool) wireCheckGuard {
	if plan == nil || plan.expression == nil {
		return wireCheckGuard{}
	}
	expr := plan.expression
	switch expr.op {
	case "equal":
		if len(plan.items) == 2 {
			if isWirePlanSelfRead(plan.items[0]) {
				if raw, ok := isWirePlanPlainLiteral(plan.items[1]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfEqualRaw, raw: raw}
				}
			}
			if isWirePlanSelfRead(plan.items[1]) {
				if raw, ok := isWirePlanPlainLiteral(plan.items[0]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfEqualRaw, raw: raw}
				}
			}
			if plan.items[0] != nil && plan.items[0].expression != nil && plan.items[0].expression.op == "type" && isWirePlanSelfRead(plan.items[0].source) {
				if kind, ok := isWirePlanTypeLiteral(plan.items[1]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfType, raw: kind}
				}
			}
			if plan.items[1] != nil && plan.items[1].expression != nil && plan.items[1].expression.op == "type" && isWirePlanSelfRead(plan.items[1].source) {
				if kind, ok := isWirePlanTypeLiteral(plan.items[0]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfType, raw: kind}
				}
			}
		}
	case "not":
		src := plan.source
		if src == nil || src.expression == nil {
			return wireCheckGuard{}
		}
		if isRoot && src.expression.op == "if" && src.otherwise != nil && src.otherwise.expression != nil &&
			src.otherwise.expression.op == "literal" && src.otherwise.expression.value.raw == "false" {
			guard := extractWirePlanGuard(src.when)
			if guard.exact && len(guard.items) != 0 {
				return wireCheckGuard{kind: wireCheckGuardNotIfFalse, guard: guard}
			}
		}
		if src.expression.op == "equal" && len(src.items) == 2 {
			if isWirePlanSelfRead(src.items[0]) {
				if raw, ok := isWirePlanPlainLiteral(src.items[1]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfNotEqualRaw, raw: raw}
				}
			}
			if isWirePlanSelfRead(src.items[1]) {
				if raw, ok := isWirePlanPlainLiteral(src.items[0]); ok {
					return wireCheckGuard{kind: wireCheckGuardSelfNotEqualRaw, raw: raw}
				}
			}
		}
	case "integer":
		if expr.operation == "gte" && len(plan.items) == 2 && isWirePlanSelfRead(plan.items[0]) &&
			plan.items[1] != nil && plan.items[1].expression != nil && plan.items[1].expression.op == "literal" && plan.items[1].expression.value.raw == "0" {
			return wireCheckGuard{kind: wireCheckGuardSelfIntGTE0}
		}
	case "if":
		if plan.when != nil && plan.when.expression != nil && plan.when.expression.op == "is_integer" && isWirePlanSelfRead(plan.when.source) &&
			plan.then != nil && plan.then.expression != nil && plan.then.expression.op == "integer" && plan.then.expression.operation == "gte" &&
			len(plan.then.items) == 2 && isWirePlanSelfRead(plan.then.items[0]) &&
			plan.then.items[1] != nil && plan.then.items[1].expression != nil && plan.then.items[1].expression.op == "literal" && plan.then.items[1].expression.value.raw == "0" {
			return wireCheckGuard{kind: wireCheckGuardSelfIntGTE0}
		}
	}
	return wireCheckGuard{}
}

func isWireGuardRootRead(expr *Expression) (string, bool) {
	if expr == nil || expr.Op != "read" || expr.Required || (expr.From != "" && expr.From != "input") {
		return "", false
	}
	parts, err := parsePointer(expr.Path)
	if err != nil || len(parts) != 1 {
		return "", false
	}
	return parts[0], true
}

func isWireGuardPlainLiteral(expr *Expression) (string, bool) {
	if expr == nil || expr.Op != "literal" || expr.Value.IsZero() {
		return "", false
	}
	raw := expr.Value.raw
	if raw == "true" || raw == "false" || raw == "null" {
		return raw, true
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && strings.IndexByte(raw, '\\') < 0 {
		return raw, true
	}
	return "", false
}

func collectWireAssertionGuard(expr *Expression, items *[]wireAssertionGuardItem) bool {
	if expr == nil {
		return false
	}
	switch expr.Op {
	case "exists":
		if key, ok := isWireGuardRootRead(expr.Source); ok {
			*items = append(*items, wireAssertionGuardItem{kind: wireGuardExists, key: key})
			return true
		}
	case "present":
		if key, ok := isWireGuardRootRead(expr.Source); ok {
			*items = append(*items, wireAssertionGuardItem{kind: wireGuardPresent, key: key})
			return true
		}
	case "equal":
		if len(expr.Items) == 2 {
			if key, ok := isWireGuardRootRead(&expr.Items[0]); ok {
				if raw, ok := isWireGuardPlainLiteral(&expr.Items[1]); ok {
					*items = append(*items, wireAssertionGuardItem{kind: wireGuardEqualRaw, key: key, raw: raw})
					return true
				}
			}
			if key, ok := isWireGuardRootRead(&expr.Items[1]); ok {
				if raw, ok := isWireGuardPlainLiteral(&expr.Items[0]); ok {
					*items = append(*items, wireAssertionGuardItem{kind: wireGuardEqualRaw, key: key, raw: raw})
					return true
				}
			}
		}
	case "not":
		if src := expr.Source; src != nil && src.Op == "equal" && len(src.Items) == 2 {
			if key, ok := isWireGuardRootRead(&src.Items[0]); ok {
				if raw, ok := isWireGuardPlainLiteral(&src.Items[1]); ok {
					*items = append(*items, wireAssertionGuardItem{kind: wireGuardNotEqualRaw, key: key, raw: raw})
					return true
				}
			}
			if key, ok := isWireGuardRootRead(&src.Items[1]); ok {
				if raw, ok := isWireGuardPlainLiteral(&src.Items[0]); ok {
					*items = append(*items, wireAssertionGuardItem{kind: wireGuardNotEqualRaw, key: key, raw: raw})
					return true
				}
			}
		}
	case "all":
		if len(expr.Items) == 0 {
			return false
		}
		var sub []wireAssertionGuardItem
		for index := range expr.Items {
			if !collectWireAssertionGuard(&expr.Items[index], &sub) {
				return false
			}
		}
		*items = append(*items, sub...)
		return true
	case "if":
		if expr.Otherwise != nil && expr.Otherwise.Op == "literal" && expr.Otherwise.Value.raw == "false" {
			var whenItems []wireAssertionGuardItem
			if collectWireAssertionGuard(expr.When, &whenItems) {
				*items = append(*items, whenItems...)
			}
			return false
		}
	}
	return false
}

func isWirePlanInputPath(plan *compiledOutputPlan) (string, []string, bool) {
	if plan == nil || plan.expression == nil {
		return "", nil, false
	}
	expr := plan.expression
	if expr.op != "read" || expr.isRequired || (expr.from != "" && expr.from != "input") || len(expr.pointer) > 3 {
		return "", nil, false
	}
	switch len(expr.pointer) {
	case 0:
		return "", nil, true
	case 1:
		return expr.pointer[0], nil, true
	default:
		return "", expr.pointer, true
	}
}

func isTypedCoreSubfield(pointer []string) bool {
	if len(pointer) != 2 {
		return false
	}
	switch pointer[0] {
	case "parameters", "response", "reasoning":
		return true
	}
	return false
}

// isPureGuardExpression reports whether plan is statically guaranteed never to
// raise a VM runtime error (no required reads, no missing-otherwise if, no
// scalar traversal on dynamic paths, no type-throwing operators). When
// allowCoreSubfields is true, known typed Core2 two-segment paths such as
// /parameters/<k> or /response/<k> are also treated as error-free.
func isPureGuardExpression(plan *compiledOutputPlan, allowCoreSubfields bool) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	switch expr.op {
	case "literal":
		return !expr.value.IsZero()
	case "read":
		if expr.isRequired || (expr.from != "" && expr.from != "input" && expr.from != "root") {
			return false
		}
		return len(expr.pointer) <= 1 || (allowCoreSubfields && isTypedCoreSubfield(expr.pointer))
	case "exists", "present", "type":
		return isPureGuardExpression(plan.source, allowCoreSubfields)
	case "equal":
		return len(plan.items) == 2 &&
			isPureGuardExpression(plan.items[0], allowCoreSubfields) &&
			isPureGuardExpression(plan.items[1], allowCoreSubfields)
	case "not":
		return isPureBoolGuardExpression(plan.source, allowCoreSubfields)
	case "all", "any":
		if len(plan.items) == 0 {
			return false
		}
		for _, item := range plan.items {
			if !isPureBoolGuardExpression(item, allowCoreSubfields) {
				return false
			}
		}
		return true
	case "if":
		return plan.otherwise != nil &&
			isPureBoolGuardExpression(plan.when, allowCoreSubfields) &&
			isPureGuardExpression(plan.then, allowCoreSubfields) &&
			isPureGuardExpression(plan.otherwise, allowCoreSubfields)
	default:
		return false
	}
}

func isPureBoolGuardExpression(plan *compiledOutputPlan, allowCoreSubfields bool) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	switch plan.expression.op {
	case "literal":
		return plan.expression.value.raw == "true" || plan.expression.value.raw == "false"
	case "exists", "present", "equal", "not", "all", "any":
		return isPureGuardExpression(plan, allowCoreSubfields)
	case "if":
		return plan.otherwise != nil &&
			isPureBoolGuardExpression(plan.when, allowCoreSubfields) &&
			isPureBoolGuardExpression(plan.then, allowCoreSubfields) &&
			isPureBoolGuardExpression(plan.otherwise, allowCoreSubfields)
	case "read":
		return plan.expression.result == BooleanType && isPureGuardExpression(plan, allowCoreSubfields)
	default:
		return false
	}
}

func isWirePlanPlainLiteral(plan *compiledOutputPlan) (string, bool) {
	if plan == nil || plan.expression == nil || plan.expression.op != "literal" || plan.expression.value.IsZero() {
		return "", false
	}
	raw := plan.expression.value.raw
	if raw == "true" || raw == "false" || raw == "null" {
		return raw, true
	}
	if vmPlainQuotedString(raw) {
		return raw, true
	}
	return "", false
}

func isWirePlanLiteralBool(plan *compiledOutputPlan, want bool) bool {
	if plan == nil || plan.expression == nil || plan.expression.op != "literal" {
		return false
	}
	if want {
		return plan.expression.value.raw == "true"
	}
	return plan.expression.value.raw == "false"
}

func negateWireGuardItem(item wireAssertionGuardItem) (wireAssertionGuardItem, bool) {
	switch item.kind {
	case wireGuardExists:
		item.kind = wireGuardNotExists
		return item, true
	case wireGuardNotExists:
		item.kind = wireGuardExists
		return item, true
	case wireGuardPresent:
		item.kind = wireGuardNotPresent
		return item, true
	case wireGuardNotPresent:
		item.kind = wireGuardPresent
		return item, true
	case wireGuardEqualRaw:
		item.kind = wireGuardNotEqualRaw
		return item, true
	case wireGuardNotEqualRaw:
		item.kind = wireGuardEqualRaw
		return item, true
	case wireGuardType:
		item.kind = wireGuardNotType
		return item, true
	case wireGuardNotType:
		item.kind = wireGuardType
		return item, true
	}
	return wireAssertionGuardItem{}, false
}

func collectWirePlanEqualGuard(left, right *compiledOutputPlan, negated bool, items *[]wireAssertionGuardItem) bool {
	tryEqual := func(target, lit *compiledOutputPlan) bool {
		if key, path, ok := isWirePlanInputPath(target); ok && (key != "" || len(path) != 0) {
			if raw, ok := isWirePlanPlainLiteral(lit); ok {
				kind := wireGuardEqualRaw
				if negated {
					kind = wireGuardNotEqualRaw
				}
				*items = append(*items, wireAssertionGuardItem{kind: kind, key: key, path: path, raw: raw})
				return true
			}
		}
		if target != nil && target.expression != nil && target.expression.op == "type" {
			if key, path, ok := isWirePlanInputPath(target.source); ok {
				if kindName, ok := isWirePlanTypeLiteral(lit); ok {
					kind := wireGuardType
					if negated {
						kind = wireGuardNotType
					}
					*items = append(*items, wireAssertionGuardItem{kind: kind, key: key, path: path, raw: kindName})
					return true
				}
			}
		}
		return false
	}
	return tryEqual(left, right) || tryEqual(right, left)
}

func collectWirePlanGuard(plan *compiledOutputPlan, items *[]wireAssertionGuardItem) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	expr := plan.expression
	switch expr.op {
	case "exists":
		if key, path, ok := isWirePlanInputPath(plan.source); ok {
			*items = append(*items, wireAssertionGuardItem{kind: wireGuardExists, key: key, path: path})
			return true
		}
	case "present":
		if key, path, ok := isWirePlanInputPath(plan.source); ok {
			*items = append(*items, wireAssertionGuardItem{kind: wireGuardPresent, key: key, path: path})
			return true
		}
	case "equal":
		if len(plan.items) == 2 {
			return collectWirePlanEqualGuard(plan.items[0], plan.items[1], false, items)
		}
	case "not":
		src := plan.source
		if src == nil || src.expression == nil {
			return false
		}
		switch src.expression.op {
		case "exists":
			if key, path, ok := isWirePlanInputPath(src.source); ok {
				*items = append(*items, wireAssertionGuardItem{kind: wireGuardNotExists, key: key, path: path})
				return true
			}
		case "present":
			if key, path, ok := isWirePlanInputPath(src.source); ok {
				*items = append(*items, wireAssertionGuardItem{kind: wireGuardNotPresent, key: key, path: path})
				return true
			}
		case "equal":
			if len(src.items) == 2 {
				return collectWirePlanEqualGuard(src.items[0], src.items[1], true, items)
			}
		case "any":
			// De Morgan: not(any(A, B, ...)) == all(not(A), not(B), ...).
			// VM any() is strict, so every child must be cleanly extractable.
			if len(src.items) > 0 {
				negs := make([]wireAssertionGuardItem, 0, len(src.items))
				for _, child := range src.items {
					var sub []wireAssertionGuardItem
					if !collectWirePlanGuard(child, &sub) || len(sub) != 1 {
						return false
					}
					neg, ok := negateWireGuardItem(sub[0])
					if !ok {
						return false
					}
					negs = append(negs, neg)
				}
				*items = append(*items, negs...)
				return true
			}
		}
	case "all":
		// VM all() is strict: every operand must be cleanly extractable so
		// short-circuiting never swallows an error from a sibling operand.
		if len(plan.items) == 0 {
			return false
		}
		var sub []wireAssertionGuardItem
		for _, item := range plan.items {
			if !collectWirePlanGuard(item, &sub) {
				return false
			}
		}
		*items = append(*items, sub...)
		return true
	case "if":
		if plan.otherwise == nil {
			// Missing otherwise yields omit, which fails boolean evaluation in VM.
			return false
		}
		if isWirePlanLiteralBool(plan.otherwise, false) {
			var whenItems []wireAssertionGuardItem
			if !collectWirePlanGuard(plan.when, &whenItems) {
				return false
			}
			*items = append(*items, whenItems...)
			var thenItems []wireAssertionGuardItem
			if collectWirePlanGuard(plan.then, &thenItems) {
				*items = append(*items, thenItems...)
				return true
			}
			return false
		}
		if isWirePlanLiteralBool(plan.then, false) {
			var whenItems []wireAssertionGuardItem
			if !collectWirePlanGuard(plan.when, &whenItems) || len(whenItems) != 1 {
				return false
			}
			neg, ok := negateWireGuardItem(whenItems[0])
			if !ok {
				return false
			}
			*items = append(*items, neg)
			var otherItems []wireAssertionGuardItem
			if collectWirePlanGuard(plan.otherwise, &otherItems) {
				*items = append(*items, otherItems...)
				return true
			}
			return false
		}
	}
	return false
}

func collectWirePlanDisjuncts(plan *compiledOutputPlan, items *[]wireAssertionGuardItem) bool {
	if plan == nil || plan.expression == nil {
		return false
	}
	if plan.expression.op == "any" && len(plan.items) > 0 {
		for _, item := range plan.items {
			if !collectWirePlanDisjuncts(item, items) {
				return false
			}
		}
		return true
	}
	var sub []wireAssertionGuardItem
	if !collectWirePlanGuard(plan, &sub) || len(sub) != 1 {
		return false
	}
	*items = append(*items, sub[0])
	return true
}

func extractWirePlanGuard(plan *compiledOutputPlan) wireAssertionGuard {
	if plan == nil || plan.expression == nil {
		return wireAssertionGuard{}
	}
	if plan.expression.op == "any" && len(plan.items) > 0 {
		var items []wireAssertionGuardItem
		if collectWirePlanDisjuncts(plan, &items) && len(items) > 0 {
			return wireAssertionGuard{items: items, exact: true, isAny: true}
		}
		return wireAssertionGuard{}
	}
	if plan.expression.op == "not" && plan.source != nil && plan.source.expression != nil &&
		plan.source.expression.op == "all" && len(plan.source.items) > 0 {
		// De Morgan: not(all(A, B, ...)) == any(not(A), not(B), ...)
		var items []wireAssertionGuardItem
		allExact := true
		for _, child := range plan.source.items {
			var sub []wireAssertionGuardItem
			if !collectWirePlanGuard(child, &sub) || len(sub) != 1 {
				allExact = false
				break
			}
			neg, ok := negateWireGuardItem(sub[0])
			if !ok {
				allExact = false
				break
			}
			items = append(items, neg)
		}
		if allExact && len(items) > 0 {
			return wireAssertionGuard{items: items, exact: true, isAny: true}
		}
	}
	var guard wireAssertionGuard
	guard.exact = collectWirePlanGuard(plan, &guard.items)
	if len(guard.items) == 0 {
		guard.exact = false
	}
	return guard
}

func wireGuardItemRootKey(item wireAssertionGuardItem) (string, bool) {
	switch item.kind {
	case wireGuardExists, wireGuardPresent, wireGuardEqualRaw:
	case wireGuardType:
		if item.raw == "missing" {
			return "", false
		}
	default:
		return "", false
	}
	if item.key != "" {
		return item.key, true
	}
	if len(item.path) > 0 {
		return item.path[0], true
	}
	return "", false
}

func countWireAssertionSteps(group []compiledWireAssertion) int {
	total := 0
	for i := range group {
		total++
		if group[i].group != nil {
			total += countWireAssertionSteps(group[i].group)
		}
	}
	return total
}

func summarizeWireAssertionGroupKeys(group []compiledWireAssertion) ([]string, int) {
	if len(group) == 0 {
		return nil, 0
	}
	seen := map[string]struct{}{}
	var keys []string
	totalSteps := 0
	addKey := func(k string) {
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	// Every guard item is safe to skip when root key k is absent iff it reads
	// either a single top-level key or a nested path rooted at that same key k
	// (an absent root key can never trigger a nested scalar-traversal error).
	allItemsSafeForKey := func(items []wireAssertionGuardItem, rootKey string) bool {
		for _, item := range items {
			if len(item.path) != 0 && item.path[0] != rootKey {
				return false
			}
		}
		return true
	}
	for i := range group {
		child := &group[i]
		totalSteps++
		if child.group != nil {
			if len(child.pointer) != 0 {
				return nil, 0
			}
			if len(child.groupAnyKey) == 0 {
				// Still may have a pure root-key guard on the group itself.
				if !child.guard.isAny && len(child.guard.items) > 0 {
					found := false
					for _, item := range child.guard.items {
						if k, ok := wireGuardItemRootKey(item); ok && allItemsSafeForKey(child.guard.items, k) {
							addKey(k)
							found = true
							break
						}
					}
					if found {
						totalSteps += countWireAssertionSteps(child.group)
						continue
					}
				}
				return nil, 0
			}
			for _, k := range child.groupAnyKey {
				addKey(k)
			}
			totalSteps += child.groupSteps
			continue
		}
		if !child.when.isBound() || len(child.guard.items) == 0 {
			return nil, 0
		}
		if child.guard.isAny {
			if !child.guard.exact {
				return nil, 0
			}
			for _, item := range child.guard.items {
				k, ok := wireGuardItemRootKey(item)
				if !ok || len(item.path) != 0 {
					return nil, 0
				}
				addKey(k)
			}
			continue
		}
		found := false
		for _, item := range child.guard.items {
			if k, ok := wireGuardItemRootKey(item); ok && allItemsSafeForKey(child.guard.items, k) {
				addKey(k)
				found = true
				break
			}
		}
		if !found {
			return nil, 0
		}
	}
	return keys, totalSteps
}

type wireGuardVerdict uint8

const (
	wireGuardUnknown wireGuardVerdict = iota
	wireGuardTrue
	wireGuardFalse
)

func resolveWireGuardTarget(item wireAssertionGuardItem, input Value, fields *objectFieldView, objects *planObjectReader, reader *valueReader) (Value, bool, bool) {
	if len(item.path) == 0 {
		if item.key == "" {
			return input, !input.IsZero(), true
		}
		val, exists := fields.readMember(item.key)
		return val, exists, true
	}
	val, exists := fields.readMember(item.path[0])
	if !exists {
		return Value{}, false, true
	}
	for _, seg := range item.path[1:] {
		if !val.IsObject() {
			return Value{}, false, false
		}
		if objects == nil {
			return Value{}, false, false
		}
		sub := objects.fieldsFor(val)
		if sub == nil {
			var err error
			sub, err = objects.readFields(val, reader)
			if err != nil || sub == nil {
				return Value{}, false, false
			}
		}
		val, exists = sub.readMember(seg)
		if !exists {
			return Value{}, false, true
		}
	}
	return val, true, true
}

func isWireNullRaw(raw string) bool {
	return raw == "null" || (len(raw) > 0 && (raw[0] == ' ' || raw[0] == '\t' || raw[0] == '\r' || raw[0] == '\n') && strings.TrimSpace(raw) == "null")
}

func evalWireGuardItem(item wireAssertionGuardItem, input Value, fields *objectFieldView, objects *planObjectReader, reader *valueReader) wireGuardVerdict {
	value, exists, resolved := resolveWireGuardTarget(item, input, fields, objects, reader)
	if !resolved {
		return wireGuardUnknown
	}
	switch item.kind {
	case wireGuardExists:
		if exists {
			return wireGuardTrue
		}
		return wireGuardFalse
	case wireGuardNotExists:
		if !exists {
			return wireGuardTrue
		}
		return wireGuardFalse
	case wireGuardPresent:
		if !exists || isWireNullRaw(value.raw) {
			return wireGuardFalse
		}
		return wireGuardTrue
	case wireGuardNotPresent:
		if !exists || isWireNullRaw(value.raw) {
			return wireGuardTrue
		}
		return wireGuardFalse
	case wireGuardEqualRaw:
		if !exists {
			return wireGuardFalse
		}
		raw := value.raw
		if raw == item.raw {
			return wireGuardTrue
		}
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && strings.IndexByte(raw, '\\') < 0 {
			return wireGuardFalse
		}
		if item.raw[0] == '"' && len(raw) > 0 && raw[0] != '"' && raw[0] != ' ' && raw[0] != '\t' && raw[0] != '\r' && raw[0] != '\n' {
			return wireGuardFalse
		}
		return wireGuardUnknown
	case wireGuardNotEqualRaw:
		if !exists {
			return wireGuardTrue
		}
		raw := value.raw
		if raw == item.raw {
			return wireGuardFalse
		}
		if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' && strings.IndexByte(raw, '\\') < 0 {
			return wireGuardTrue
		}
		if item.raw[0] == '"' && len(raw) > 0 && raw[0] != '"' && raw[0] != ' ' && raw[0] != '\t' && raw[0] != '\r' && raw[0] != '\n' {
			return wireGuardTrue
		}
		return wireGuardUnknown
	case wireGuardType:
		actual := "missing"
		if exists {
			actual = jsonValueKind(value)
		}
		if actual == item.raw {
			return wireGuardTrue
		}
		return wireGuardFalse
	case wireGuardNotType:
		actual := "missing"
		if exists {
			actual = jsonValueKind(value)
		}
		if actual != item.raw {
			return wireGuardTrue
		}
		return wireGuardFalse
	}
	return wireGuardUnknown
}

func (guard wireAssertionGuard) eval(input Value, fields *objectFieldView, objects *planObjectReader, reader *valueReader) wireGuardVerdict {
	// VM all()/any() are strict: evaluate every item so a later scalar-traversal
	// or unresolved target returns wireGuardUnknown and falls through to the VM.
	if guard.isAny {
		hasTrue := false
		for _, item := range guard.items {
			switch evalWireGuardItem(item, input, fields, objects, reader) {
			case wireGuardTrue:
				hasTrue = true
			case wireGuardUnknown:
				return wireGuardUnknown
			}
		}
		if hasTrue {
			return wireGuardTrue
		}
		return wireGuardFalse
	}
	hasFalse := false
	for _, item := range guard.items {
		switch evalWireGuardItem(item, input, fields, objects, reader) {
		case wireGuardFalse:
			hasFalse = true
		case wireGuardUnknown:
			return wireGuardUnknown
		}
	}
	if hasFalse {
		return wireGuardFalse
	}
	return wireGuardTrue
}

func (validator *specWireValidator) validateInputView(ctx context.Context, direction Direction, view *inputView, effectiveLimits Limits) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if view.validator == validator && view.direction == direction && view.specLimits == effectiveLimits {
		return nil
	}
	view.observe(ctx, direction, "wire")
	value := view.value
	if view.checkedShape != validator.schema || view.shapeLimits != effectiveLimits {
		if view.trace == nil && !view.hasRootCheck {
			view.primeWireShapeAny(ctx, validator.schema, effectiveLimits, false)
		}
	}
	if view.checkedShape != validator.schema || view.shapeLimits != effectiveLimits {
		if err := validator.schema.validateWithin(ctx, value, "", effectiveLimits, view); err != nil {
			return wireAssertionError(wireBoundaryCode(direction), mappingErrorPath("", err), "wire document does not match its declared schema", err)
		}
		view.checkedShape, view.shapeLimits = validator.schema, effectiveLimits
	}
	return validator.validateAssertions(ctx, direction, view, effectiveLimits)
}

func (validator *specWireValidator) validateAssertions(ctx context.Context, direction Direction, view *inputView, effectiveLimits Limits) error {
	value := view.value
	state := evaluation{ctx: ctx, input: value, root: value, context: view.context, inputView: view, valueReader: &view.borrowed, objectReader: view.objectReader(), budget: &evaluationBudget{limits: effectiveLimits, stepLimit: effectiveLimits.Nodes}}
	state.observeDocument(ctx, direction)
	assertions := validator.assertions
	if validator.byType != nil && state.documentTrace == nil &&
		state.budget.stepLimit-state.budget.steps >= len(assertions)+64 && state.objectReader != nil && value.IsObject() {
		fields := state.objectReader.fieldsFor(value)
		if fields == nil {
			fields, _ = state.objectReader.readFields(value, state.valueReader)
		}
		if fields != nil {
			if typeVal, exists := fields.readMember("type"); exists {
				if vmPlainQuotedString(typeVal.raw) {
					if selected, ok := validator.byType[typeVal.raw]; ok {
						assertions = selected
					} else {
						assertions = validator.defaultAssertions
					}
				}
			} else {
				assertions = validator.defaultAssertions
			}
		}
	}
	if err := validateWireAssertions(assertions, state, "", direction); err != nil {
		return err
	}
	view.validator, view.direction, view.specLimits = validator, direction, effectiveLimits
	return nil
}

var emptyObjectFieldView objectFieldView

func validateWireAssertions(assertions []compiledWireAssertion, state evaluation, parentPath string, direction Direction) error {
	var rt *vmRuntime
	defer func() {
		if rt != nil {
			vmRuntimePool.Put(rt)
		}
	}()
	return validateWireAssertionsWithRuntime(assertions, state, parentPath, direction, &rt)
}

func validateWireAssertionsWithRuntime(assertions []compiledWireAssertion, state evaluation, parentPath string, direction Direction, rtSlot **vmRuntime) error {
	return validateWireAssertionsWithFields(assertions, state, nil, parentPath, direction, rtSlot)
}

func validateWireAssertionsWithFields(assertions []compiledWireAssertion, state evaluation, inheritedFields *objectFieldView, parentPath string, direction Direction, rtSlot **vmRuntime) error {
	fields := inheritedFields
	canGuard := state.documentTrace == nil && state.budget.stepLimit-state.budget.steps >= 64
	if canGuard && fields == nil {
		if state.input.IsZero() {
			fields = &emptyObjectFieldView
		} else if state.objectReader != nil {
			fields = state.objectReader.fieldsFor(state.input)
			if fields == nil && state.input.IsObject() {
				fields, _ = state.objectReader.readFields(state.input, state.valueReader)
			}
		}
	}
	for index := range assertions {
		assertion := &assertions[index]
		path := assertion.path
		if parentPath != "" {
			path = parentPath + assertion.path
		}
		ctx := state.ctx
		if err := state.advance(); err != nil {
			return err
		}
		if assertion.when.isBound() {
			skipWhen := false
			if fields != nil && len(assertion.guard.items) != 0 && state.budget.stepLimit-state.budget.steps >= 64 {
				verdict := assertion.guard.eval(state.input, fields, state.objectReader, state.valueReader)
				if verdict == wireGuardFalse {
					continue
				}
				if verdict == wireGuardTrue && assertion.guard.exact {
					skipWhen = true
				}
			}
			if !skipWhen {
				if *rtSlot == nil && state.documentTrace == nil && state.capture == nil {
					*rtSlot = vmRuntimePool.Get().(*vmRuntime)
				}
				isApplicable, err := assertion.when.evalBoolWithRuntime(*rtSlot, state)
				if err != nil {
					if _, isTypeErr := err.(evalBoolTypeError); isTypeErr {
						return wireAssertionError(InvalidInput, path, "wire assertion condition must produce a boolean", err.(evalBoolTypeError).err)
					}
					return err
				}
				if !isApplicable {
					continue
				}
			}
		}
		if assertion.group != nil {
			if len(assertion.pointer) == 0 {
				if fields != nil && len(assertion.groupAnyKey) != 0 && canGuard &&
					state.budget.stepLimit-state.budget.steps >= assertion.groupSteps+64 {
					anyPresent := false
					for _, key := range assertion.groupAnyKey {
						if _, ok := fields.readMember(key); ok {
							anyPresent = true
							break
						}
					}
					if !anyPresent {
						continue
					}
				}
				if err := validateWireAssertionsWithFields(assertion.group, state, fields, path, direction, rtSlot); err != nil {
					return err
				}
				continue
			}
			selected := state
			var err error
			selected.input, err = readValuePointerWithObjectReader(state.input, assertion.pointer, state.valueReader, state.objectReader)
			if err != nil {
				return wireAssertionError(wireBoundaryCode(direction), path, "constraint cannot select its declared input", err)
			}
			if err := validateWireAssertionsWithFields(assertion.group, selected, nil, path, direction, rtSlot); err != nil {
				return err
			}
			continue
		}
		selected, err := readValuePointerWithObjectReader(state.input, assertion.pointer, state.valueReader, state.objectReader)
		if err == nil && assertion.schema != nil {
			err = assertion.schema.validateWithin(ctx, selected, path, state.budget.limits, state.inputView)
		}
		if err != nil {
			return assertion.failure(state, path, err, direction)
		}
		if assertion.check.isBound() {
			if canGuard && assertion.checkGuard.kind != wireCheckGuardNone && state.budget.stepLimit-state.budget.steps >= 64 &&
				assertion.checkGuard.eval(state.input, fields, state.objectReader, state.valueReader, selected) == wireGuardTrue {
				// Proven true without VM entry.
			} else {
				if *rtSlot == nil && state.documentTrace == nil && state.capture == nil {
					*rtSlot = vmRuntimePool.Get().(*vmRuntime)
				}
				selection := state
				selection.input = selected
				isValid, err := assertion.check.evalBoolWithRuntime(*rtSlot, selection)
				if err != nil || !isValid {
					if te, ok := err.(evalBoolTypeError); ok {
						err = te.err
					}
					var checked *declaredCheckError
					if errors.As(err, &checked) {
						return err
					}
					var rejection *declaredRejectionError
					if errors.As(err, &rejection) {
						return &ConversionError{Cause: err, Issues: []ConversionIssue{rejection.issue(Identity{}, "")}}
					}
					var unknown *unknownObjectFieldError
					if errors.As(err, &unknown) {
						issue := unknown.issue(Identity{}, direction)
						issue.Path = path + issue.Path
						return &ConversionError{Cause: err, Issues: []ConversionIssue{issue}}
					}
					return assertion.failure(state, path, err, direction)
				}
			}
		}
		if len(assertion.each) != 0 {
			items, err := selected.readArrayWithin(state.valueReader)
			if err != nil {
				return err
			}
			for index, item := range items {
				child := state
				child.input = item
				if err := validateWireAssertionsWithRuntime(assertion.each, child, path+"/"+strconv.Itoa(index), direction, rtSlot); err != nil {
					return err
				}
			}
		}
	}
	return state.ctx.Err()
}

func wireAssertionError(code IssueCode, path, reason string, cause error) error {
	return classifiedWireAssertionError(code, "", "wire", path, reason, "", cause)
}

func (assertion compiledWireAssertion) failure(state evaluation, path string, cause error, direction Direction) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	reason := assertion.reason
	if assertion.reasonProgram.isBound() {
		value, err := assertion.reasonProgram.evaluate(state)
		if err == nil {
			reason, err = readString(value)
		}
		if err != nil {
			return errors.Join(cause, err)
		}
	}
	if diagnostic := assertion.diagnostic; diagnostic != nil {
		if diagnostic.Path != "" {
			path = diagnostic.Path
		}
		return classifiedWireAssertionError(diagnostic.Code, diagnostic.Direction, diagnostic.Stage, path, reason, diagnostic.Suggestion, cause)
	}
	code := assertion.code
	if code == "" {
		code = wireBoundaryCode(direction)
	}
	return wireAssertionError(code, path, reason, cause)
}

func wireBoundaryCode(direction Direction) IssueCode {
	switch direction {
	case DecodeResponse, DecodeEvent:
		return UpstreamContractViolation
	case EncodeRequest, EncodeResponse, EncodeEvent, EncodeUpstreamEvent:
		return ConversionRejected
	default:
		return InvalidInput
	}
}

func classifiedWireAssertionError(code IssueCode, direction Direction, stage, path, reason, suggestion string, cause error) error {
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		return cause
	}
	return &ConversionError{Cause: cause, Issues: []ConversionIssue{{Code: code, Direction: direction, Severity: SeverityError, Stage: stage, Path: path, Reason: reason, Suggestion: suggestion}}}
}

// --- wire_emission.go ---

type compiledWireEmission struct {
	frameBatch bool
	native     nativeWireRangePlan
}

const wireEmissionInstructionLimit = 128

func compileWireEmissionMode(plan *compiledOutputPlan, frameBatch bool) *compiledWireEmission {
	visited := 0
	hasWriter := false
	var lower func(*compiledOutputPlan) bool
	lower = func(node *compiledOutputPlan) bool {
		if visited == wireEmissionInstructionLimit {
			return false
		}
		visited++
		if node == nil {
			return true
		}
		switch node.expression.op {
		case "if":
			return lower(node.then) && lower(node.otherwise)
		case "choose":
			for _, branch := range node.collections.cases {
				if !lower(branch) {
					return false
				}
			}
			return node.otherwise == nil || lower(node.otherwise)
		case "let":
			return lower(node.body)
		case "object":
			hasWriter = hasWriter || !frameBatch && node.hasCanonicalFields
		case "merge", "merge_deep":
			hasWriter = hasWriter || !frameBatch
		case "array", "concat":
			hasWriter = hasWriter || frameBatch
		}
		return true
	}
	if !lower(plan) || !hasWriter {
		return nil
	}
	emission := &compiledWireEmission{frameBatch: frameBatch}
	if !frameBatch {
		emission.native = compileNativeWireRanges(plan)
	}
	return emission
}

type pendingWireEmission struct {
	parts         *jsonOutputParts
	direct        Value
	output        plannedOutput
	cache         *semanticCache
	joinErr       error
	frameSequence *jsonOutputNode
	frameBytes    int
	trace         *MaterializationTrace
	region        EngineRegion
}

func (pending pendingWireEmission) materialize(ctx context.Context) (Value, error) {
	return pending.materializeMatching(ctx, Value{})
}

func (pending pendingWireEmission) materializeBounded(ctx context.Context, candidate Value, limits Limits) (Value, error) {
	if pending.joinErr != nil {
		return Value{}, pending.joinErr
	}
	if pending.parts != nil && pending.parts.meter != nil && pending.parts.meter.limits == limits && pending.parts.bytes > limits.BufferBytes {
		return Value{}, resourceFailure("mapping_output", "bytes", limits.BufferBytes, pending.parts.bytes)
	}
	if pending.parts == nil && pending.frameSequence == nil && pending.output.output.node != nil {
		parts := jsonOutputParts{cache: pending.cache, trace: pending.trace, region: pending.region}
		ctx = context.WithoutCancel(ctx)
		if err := parts.prepare(ctx, pending.output.output); err != nil {
			return Value{}, err
		}
		if parts.bytes > limits.BufferBytes {
			return Value{}, resourceFailure("mapping_output", "bytes", limits.BufferBytes, parts.bytes)
		}
		return parts.encode(ctx)
	}
	return pending.materializeMatching(ctx, candidate)
}

func (pending pendingWireEmission) materializeMatching(ctx context.Context, candidate Value) (Value, error) {
	if pending.joinErr != nil {
		return Value{}, pending.joinErr
	}
	if !pending.direct.IsZero() {
		return pending.direct, nil
	}
	if pending.parts != nil {
		if raw := pending.output.output.value; !raw.IsZero() {
			pending.parts.emitted = spanIdentity(raw.raw)
			return raw, nil
		}
		if !candidate.IsZero() && pending.parts.matches(candidate.raw) {
			pending.parts.emitted = spanIdentity(candidate.raw)
			return candidate, nil
		}
		return pending.parts.encode(context.WithoutCancel(ctx))
	}
	if pending.frameSequence != nil {
		return pending.materializeOutput(ctx, JSONOutput{node: pending.frameSequence})
	}
	return pending.materializeOutput(ctx, pending.output.output)
}

func buildSlotWireEmission(mapping compiledMapping, state evaluation, meter *valueTokenMeter, schema *wireSchemaPlan, owner *EvaluationState, reserve int) (pendingWireEmission, error) {
	root := bindRuntimeExpression(mapping.executable, 0)
	if !root.isBound() {
		return pendingWireEmission{}, fmt.Errorf("wire mapping has no admitted instruction root")
	}
	tape, arena := borrowVMTape(owner)
	defer releaseVMTape(tape, arena)
	tape.initBindings(root.executable, root.root, &state)
	tape.direct = vmDirectWriter{}
	direct := &tape.direct
	direct.initSingle(state.ctx, tape.buffer, reserve, meter, schema, state.cache)
	output, err := root.executable.execRegistersDirect(root.root, &state, false, nil, direct, tape)
	if err != nil {
		if direct.reusable && cap(direct.buf) <= vmDirectScratch {
			tape.buffer = direct.buf[:0]
		}
		return pendingWireEmission{}, err
	}
	if output.tag() == vmDirect {
		if err := state.ctx.Err(); err != nil {
			if direct.reusable && cap(direct.buf) <= vmDirectScratch {
				tape.buffer = direct.buf[:0]
			}
			return pendingWireEmission{}, err
		}
		var forward *wireForwardCheck
		if direct.forward != nil {
			// The tape returns to its owner the moment this function returns,
			// while the emission is validated afterwards. The writer's forward
			// lives inside the tape, so the parts take a heap copy of it.
			forward = new(wireForwardCheck)
			*forward = *direct.forward
		}
		parts := &jsonOutputParts{cache: state.cache, meter: meter, meterErr: direct.meterErr, forward: forward, bytes: direct.bytes, frameStable: direct.frameStable, writerLimit: meter.limits.BufferBytes}
		if direct.overflowed || direct.bytes > meter.limits.BufferBytes {
			if direct.reusable && cap(direct.buf) <= vmDirectScratch {
				tape.buffer = direct.buf[:0]
			}
			return pendingWireEmission{parts: parts, joinErr: resourceFailure("mapping_output", "bytes", meter.limits.BufferBytes, direct.bytes), cache: state.cache}, nil
		}
		value := Value{raw: direct.finishString(tape)}
		state.nativeRegions.materializeDirect(value.raw)
		parts.emitted = spanIdentity(value.raw)
		return pendingWireEmission{direct: value, parts: parts, cache: state.cache}, nil
	}
	if direct.reusable && cap(direct.buf) <= vmDirectScratch {
		tape.buffer = direct.buf[:0]
	}
	if !output.isContainer() {
		writer := documentWireOutput{meter: meter, schema: schema}
		return writer.finish(mapping, state, meter, schema, Value{}, plannedOutput{tape.output(output), output.bytes()}), nil
	}
	parts := &jsonOutputParts{cache: state.cache, meter: meter, forward: newWireForwardCheck(state.ctx, schema), writerLimit: meter.limits.BufferBytes}
	value, err := tape.write(context.WithoutCancel(state.ctx), output, parts, schema)
	if err == nil && parts.bytes > meter.limits.BufferBytes {
		err = resourceFailure("mapping_output", "bytes", meter.limits.BufferBytes, parts.bytes)
	}
	return pendingWireEmission{direct: value, parts: parts, joinErr: err, cache: state.cache}, nil
}

func (pending pendingWireEmission) materializeOutput(ctx context.Context, output JSONOutput) (Value, error) {
	if pending.trace == nil || output.node == nil {
		return (plannedOutput{output: output}).materializeWithin(ctx, pending.cache)
	}
	parts := jsonOutputParts{cache: pending.cache, trace: pending.trace, region: pending.region}
	ctx = context.WithoutCancel(ctx)
	if err := parts.prepare(ctx, output); err != nil {
		return Value{}, err
	}
	return parts.encode(ctx)
}

func (pending pendingWireEmission) checkMappingOutput(value Value, limits Limits) error {
	if pending.parts == nil || pending.parts.meter == nil || pending.parts.meter.limits != limits || pending.parts.emitted != spanIdentity(value.raw) {
		return checkResourceValueObserved(value, limits, "mapping_output", pending.trace, pending.region)
	}
	return checkOutputResourceBudget(value.Len(), limits, "mapping_output", func(meter *valueTokenMeter) error {
		*meter = *pending.parts.meter
		return pending.parts.meterErr
	})
}

func buildWireEmission(mapping compiledMapping, state evaluation) (pendingWireEmission, error) {
	return buildMeteredWireEmission(mapping, state, nil)
}

func buildMeteredWireEmission(mapping compiledMapping, state evaluation, meter *valueTokenMeter) (pendingWireEmission, error) {
	return buildCheckedWireEmission(mapping, state, meter, nil, Value{})
}

func buildCheckedWireEmission(mapping compiledMapping, state evaluation, meter *valueTokenMeter, schema *wireSchemaPlan, matching Value) (pendingWireEmission, error) {
	root := bindRuntimeExpression(mapping.executable, 0)
	if !root.isBound() {
		return pendingWireEmission{}, fmt.Errorf("wire mapping has no admitted instruction root")
	}
	writer := documentWireOutput{meter: meter, schema: schema, matching: matching.raw, captureFields: state.nativeRegions != nil && state.nativeRegions.isBaseline}
	var direct *documentWireOutput
	if mapping.wireEmission != nil && !mapping.wireEmission.frameBatch {
		direct = &writer
	}
	if state.acceptsVMTape() && direct != nil {
		tape, arena := borrowVMTape(nil)
		defer releaseVMTape(tape, arena)
		tape.initBindings(root.executable, root.root, &state)
		out, err := root.executable.execRegisters(root.root, &state, false, direct, tape)
		if err != nil {
			return pendingWireEmission{}, err
		}
		if writer.parts != nil {
			return writer.finish(mapping, state, meter, schema, matching, plannedOutput{bytes: out.bytes()}), nil
		}
		return writer.finish(mapping, state, meter, schema, matching, plannedOutput{output: tape.output(out), bytes: out.bytes()}), nil
	}
	root.executable.initializeRoot(root.root, &state)
	output, err := root.executable.executeBytecode(root.root, &state, false, direct)
	if err != nil {
		return pendingWireEmission{}, err
	}
	return writer.finish(mapping, state, meter, schema, matching, output), nil
}

func (writer *documentWireOutput) finish(mapping compiledMapping, state evaluation, meter *valueTokenMeter, schema *wireSchemaPlan, matching Value, output plannedOutput) pendingWireEmission {
	region := EngineRegion{Direction: state.documentDirection, Stage: "wire"}
	if writer.parts == nil && schema != nil && !mapping.frameBatch && !output.output.IsZero() {
		writer.parts = &jsonOutputParts{cache: state.cache, meter: meter, forward: newWireForwardCheck(state.ctx, schema), matching: matching.raw, trace: state.documentTrace, region: region}
		if writer.captureFields && output.output.node != nil && output.output.node.object && output.output.node.hasCanonicalKeys && output.output.node.hasSortedFields {
			writer.parts.nativeFields = make([]nativeWireField, 0, min(output.output.node.fieldCount(), maxNativeWireFields))
		}
		if output.output.node == nil {
			raw := output.output.value.raw
			writer.parts.checkSpan(raw, schema)
			writer.err = writer.parts.add(raw)
		} else {
			writer.err = writer.parts.collectSchema(context.WithoutCancel(state.ctx), output.output, schema)
		}
	}
	pending := pendingWireEmission{parts: writer.parts, cache: state.cache, joinErr: writer.err, output: output, trace: state.documentTrace, region: region}
	if mapping.wireEmission != nil && mapping.wireEmission.frameBatch && output.output.node != nil && !output.output.node.object {
		pending.frameSequence, pending.frameBytes = output.output.node, output.bytes
	}
	return pending
}

type documentWireOutput struct {
	parts         *jsonOutputParts
	partsStorage  jsonOutputParts
	meter         *valueTokenMeter
	ctx           context.Context
	err           error
	bytes         int
	count         int
	schema        *wireSchemaPlan
	shape         wireForwardObject
	matching      string
	captureFields bool
}

func (writer *documentWireOutput) add(raw string) {
	if writer.err == nil {
		writer.err = writer.parts.add(raw)
	}
}

func (writer *documentWireOutput) beginParts(state *evaluation) {
	writer.partsStorage = jsonOutputParts{cache: state.cache, meter: writer.meter, forward: newWireForwardCheck(state.ctx, writer.schema), matching: writer.matching, trace: state.documentTrace, region: EngineRegion{Direction: state.documentDirection, Stage: "wire"}}
	writer.parts = &writer.partsStorage
	if writer.captureFields {
		writer.parts.nativeFields = make([]nativeWireField, 0, 8)
	}
	writer.ctx = context.WithoutCancel(state.ctx)
}

func (writer *documentWireOutput) begin(state *evaluation) {
	writer.beginParts(state)
	writer.shape = writer.parts.forward.container(writer.schema, ObjectType)
	writer.bytes = 2
	writer.add("{")
	writer.parts.meterToken(1)
}

func (writer *documentWireOutput) field(field documentFieldOperands, value plannedOutput, state *evaluation) {
	if value.output.node == nil {
		raw, _ := state.cache.normalizeObserved(value.output.value, writer.parts.trace, writer.parts.region)
		value.output.value, value.bytes = Value{raw: raw}, len(raw)
	}
	if writer.count != 0 {
		writer.bytes++
		writer.add(",")
	}
	writer.count++
	writer.bytes += field.keyBytes + 1 + value.bytes
	writer.parts.meterToken(0)
	if field.quotedKeyColon != "" {
		writer.add(field.quotedKeyColon)
	} else if field.keyBytes == len(field.key)+2 {
		writer.add(`"`)
		writer.add(field.key)
		writer.add(`":`)
	} else {
		writer.add(StringValue(field.key).raw + ":")
	}
	if writer.err == nil {
		child := writer.parts.forward.member(&writer.shape, field.key)
		first := writer.parts.count
		writer.err = writer.parts.collectSchema(writer.ctx, value.output, child)
		writer.parts.rememberNativeField(field.key, first)
	}
}

func (writer *documentWireOutput) fieldTape(field documentFieldOperands, value vmVal, tape *vmTape) {
	if writer.count != 0 {
		writer.bytes++
		writer.add(",")
	}
	writer.count++
	writer.bytes += field.keyBytes + 1 + value.bytes()
	writer.parts.meterToken(0)
	if field.quotedKeyColon != "" {
		writer.add(field.quotedKeyColon)
	} else if field.keyBytes == len(field.key)+2 {
		writer.add(`"`)
		writer.add(field.key)
		writer.add(`":`)
	} else {
		writer.add(StringValue(field.key).raw + ":")
	}
	if writer.err == nil {
		child := writer.parts.forward.member(&writer.shape, field.key)
		first := writer.parts.count
		writer.err = tape.collect(writer.ctx, writer.parts, value, child)
		writer.parts.rememberNativeField(field.key, first)
	}
}

func (writer *documentWireOutput) end() {
	writer.parts.forward.closeObject(writer.shape)
	writer.parts.meterToken(-1)
	writer.add("}")
}

// --- wire_forward.go ---

type wireEmissionProof struct {
	schema    *wireSchemaPlan
	limits    Limits
	shape     bool
	resources *valueTokenMeter
	bytes     int
	emitted   immutableSpan
}

type wireForwardCheck struct {
	schema    *wireSchemaPlan
	traversal wireSchemaTraversal
	valid     bool
}

func newWireForwardCheck(ctx context.Context, schema *wireSchemaPlan) *wireForwardCheck {
	if schema == nil {
		return nil
	}
	return &wireForwardCheck{schema: schema, traversal: wireSchemaTraversal{ctx: ctx}, valid: true}
}

type wireForwardObject struct {
	schema *wireSchemaPlan
	seen   uint64
	extra  []uint64
}

func (check *wireForwardCheck) container(schema *wireSchemaPlan, kind JSONType) wireForwardObject {
	if check == nil || !check.valid || schema == nil {
		return wireForwardObject{}
	}
	if len(schema.enum) != 0 || (schema.kind != AnyType && schema.kind != kind) {
		check.valid = false
		return wireForwardObject{}
	}
	object := wireForwardObject{schema: schema}
	if kind == ObjectType && len(schema.required) > 64 {
		object.extra = make([]uint64, (len(schema.required)-1)/64)
	}
	return object
}

func (check *wireForwardCheck) member(object *wireForwardObject, key string) *wireSchemaPlan {
	if check == nil || !check.valid || object.schema == nil {
		return nil
	}
	schema := object.schema
	property := schema.property(key)
	if property.requiredSlot != 0 {
		index := (property.requiredSlot - 1)
		if index < 64 {
			object.seen |= uint64(1) << index
		} else {
			object.extra[index/64-1] |= uint64(1) << (index % 64)
		}
	}
	child := property.shape
	if schema.kind == ObjectType && child == nil && !schema.allowUnknown {
		check.valid = false
	}
	return child
}

func (check *wireForwardCheck) closeObject(object wireForwardObject) {
	if check == nil || !check.valid || object.schema == nil {
		return
	}
	count := len(object.schema.required)
	check.valid = object.seen == (uint64(1)<<min(64, count))-1
	for index, mask := range object.extra {
		check.valid = check.valid && mask == (uint64(1)<<min(64, count-64*(index+1)))-1
	}
}

func (check *wireForwardCheck) value(schema *wireSchemaPlan, raw string, trace *MaterializationTrace, region EngineRegion) {
	if check == nil || !check.valid {
		return
	}
	if !utf8.ValidString(raw) {
		check.valid = false
		return
	}
	value := Value{raw: raw}
	reader := &scalarInputReader
	if trace != nil {
		reader = &valueReader{isBorrowed: true, trace: trace, region: region}
	}
	accepted, err := schema.acceptsValue(&check.traversal, value, reader, nil)
	check.valid = accepted && err == nil
}

type wireForwardSpanFrame struct {
	object            wireForwardObject
	child             *wireSchemaPlan
	start             int
	isObject, nextKey bool
}

func (parts *jsonOutputParts) checkSpan(raw string, schema *wireSchemaPlan) {
	if parts.meterErr == nil && parts.trace == nil && parts.cache != nil && len(raw) >= semanticCacheMinBytes {
		if entry, ok := parts.cache.lookup(Value{raw: raw}); ok && entry.hasMetrics && entry.stable {
			if entry.metrics.nodes == 1 && entry.metrics.depth == 0 && len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
				parts.meterToken(0)
				if parts.meterErr != nil {
					return
				}
				if check := parts.forward; check != nil && check.valid {
					if schema != nil && (len(schema.enum) != 0 || (schema.kind != AnyType && schema.kind != StringType)) {
						check.value(schema, raw, parts.trace, parts.region)
					}
					if check.valid && check.traversal.advance() != nil {
						check.valid = false
					}
				}
				return
			}
			if parts.meter != nil && (parts.forward == nil || !parts.forward.valid || (entry.hasVerifiedForward && entry.verifiedSchema == schema)) {
				if parts.meter.nodes+entry.metrics.nodes > parts.meter.limits.Nodes {
					parts.meterErr = resourceFailure(parts.meter.domain, "nodes", parts.meter.limits.Nodes, parts.meter.nodes+entry.metrics.nodes)
				} else if parts.meter.depth+entry.metrics.depth > parts.meter.limits.Depth {
					parts.meterErr = resourceFailure(parts.meter.domain, "depth", parts.meter.limits.Depth, parts.meter.depth+entry.metrics.depth)
				} else {
					parts.meter.nodes += entry.metrics.nodes
					if parts.meter.depth+entry.metrics.depth > parts.meter.maxDepth {
						parts.meter.maxDepth = parts.meter.depth + entry.metrics.depth
					}
					if check := parts.forward; check != nil && check.valid {
						check.traversal.steps += entry.verifiedForwardSteps
						if check.traversal.ctx != nil && check.traversal.ctx.Err() != nil {
							check.valid = false
						}
					}
				}
				return
			}
		}
	}
	parts.scanSpan(raw, schema, nil)
}

func (parts *jsonOutputParts) scanSpan(raw string, schema *wireSchemaPlan, input *wireInputIndexer) {
	if parts.meterErr != nil {
		return
	}
	check := parts.forward
	if check == nil || !check.valid || parts.meter == nil {
		if parts.meter != nil {
			parts.meterErr = parts.meter.scanObserved(raw, parts.trace, parts.region)
		}
		return
	}
	var scanned int
	if parts.trace != nil {
		defer func() {
		}()
	}
	var local [8]wireForwardSpanFrame
	frames := local[:0]
	for offset := 0; offset < len(raw); offset++ {
		scanned++
		var parent *wireForwardSpanFrame
		selected := schema
		if len(frames) != 0 {
			parent = &frames[len(frames)-1]
			selected = parent.child
		}
		token := raw[offset]
		switch token {
		case ' ', '\t', '\r', '\n':
			if input != nil {
				input.rootClean = false
			}
			continue
		case ':':
			continue
		case ',':
			parent.nextKey = parent.isObject
			continue
		case '{', '[':
			parts.meterToken(1)
			if parts.meterErr != nil {
				return
			}
			child := wireForwardSpanFrame{start: offset, isObject: token == '{', nextKey: token == '{'}
			if child.isObject {
				child.object = check.container(selected, ObjectType)
			} else {
				check.container(selected, ArrayType)
				if selected != nil {
					child.child = selected.items
				}
			}
			frames = append(frames, child)
		case '}', ']':
			if input != nil {
				input.add(parent.start, offset+1, len(frames) == 2)
			}
			parts.meterToken(-1)
			if token == '}' {
				check.closeObject(parent.object)
			}
			frames = frames[:len(frames)-1]
		case '"':
			var end int
			var unchanged bool
			if parts.trace == nil {
				end, unchanged = scanJSONStringUnchanged(raw, offset)
			} else {
				end = jsonStringEnd(raw, offset)
			}
			parts.meterToken(0)
			if parts.meterErr != nil {
				return
			}
			if !unchanged && input != nil {
				input.rootClean = false
			}
			if parent != nil && parent.nextKey {
				key := raw[offset+1 : end-1]
				if (check.valid || input != nil && len(frames) == 1) && (strings.IndexByte(key, '\\') >= 0 || (!unchanged && !utf8.ValidString(key))) {
					var err error
					key, err = decodeObjectKey(raw[offset:end])
					check.valid = check.valid && err == nil
					if err != nil && input != nil && len(frames) == 1 {
						input.rootValid = false
					}
				}
				if input != nil && len(frames) == 1 {
					input.key = key
				}
				parent.nextKey, parent.child = false, check.member(&parent.object, key)
			} else {
				span := raw[offset:end]
				if input != nil {
					input.add(offset, end, len(frames) == 1 && parent.isObject)
					if unchanged && len(span) >= semanticCacheMinBytes && len(input.cleanStrings) < 16 {
						input.cleanStrings = append(input.cleanStrings, span)
					}
				}
				if unchanged {
					if check.valid && selected != nil && (len(selected.enum) != 0 || (selected.kind != AnyType && selected.kind != StringType)) {
						check.value(selected, span, parts.trace, parts.region)
					}
				} else {
					check.value(selected, span, parts.trace, parts.region)
				}
			}
			offset = end - 1
		default:
			end := jsonValueEnd(raw, offset)
			parts.meterToken(0)
			if parts.meterErr != nil {
				return
			}
			if parent != nil && parent.nextKey {
				key := raw[offset+1 : end-1]
				if (check.valid || input != nil && len(frames) == 1) && (strings.ContainsRune(key, '\\') || !utf8.ValidString(key)) {
					var err error
					key, err = decodeObjectKey(raw[offset:end])
					check.valid = check.valid && err == nil
					if err != nil && input != nil && len(frames) == 1 {
						input.rootValid = false
					}
				}
				if input != nil && len(frames) == 1 {
					input.key = key
				}
				parent.nextKey, parent.child = false, check.member(&parent.object, key)
			} else {
				if input != nil {
					input.add(offset, end, len(frames) == 1 && parent.isObject)
				}
				check.value(selected, raw[offset:end], parts.trace, parts.region)
			}
			offset = end - 1
		}
		if parts.meterErr != nil {
			return
		}
		if check.valid && check.traversal.advance() != nil {
			check.valid = false
		}
	}
}

func (parts *jsonOutputParts) wireProof(limits Limits) wireEmissionProof {
	if parts == nil || parts.forward == nil {
		return wireEmissionProof{}
	}
	proof := wireEmissionProof{schema: parts.forward.schema, limits: limits, shape: parts.forward.valid, bytes: parts.bytes, emitted: parts.emitted}
	if parts.meter != nil && parts.meter.limits == limits && parts.meterErr == nil {
		proof.resources = parts.meter
	}
	return proof
}

func (proof wireEmissionProof) checkWireResources(ctx context.Context, limits Limits) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if proof.bytes > limits.BufferBytes {
		return resourceFailure("wire", "bytes", limits.BufferBytes, proof.bytes)
	}
	if proof.resources.maxDepth > limits.Depth {
		return resourceFailure("wire", "depth", limits.Depth, proof.resources.maxDepth)
	}
	if proof.resources.nodes > limits.Nodes {
		return resourceFailure("wire", "nodes", limits.Nodes, proof.resources.nodes)
	}
	return nil
}

func (compiled *Compiled) wireOutputSchema(direction Direction) *wireSchemaPlan {
	validator, _ := compiled.wireContracts[direction].contextValidator.(*specWireValidator)
	if validator == nil {
		return nil
	}
	return validator.schema
}

func (compiled *Compiled) finishWrittenPackage(ctx context.Context, direction Direction, value Value, limits Limits, proof wireEmissionProof) error {
	if compiled.mappings[direction].frameBatch || isPackageDecodeDirection(direction) {
		return compiled.finishPackageExecution(ctx, direction, value, limits)
	}
	if err := compiled.validateWrittenWire(ctx, direction, newInputView(value), limits, proof); err != nil {
		return err
	}
	return ctx.Err()
}

func (compiled *Compiled) validateWrittenWire(ctx context.Context, direction Direction, view *inputView, limits Limits, proof wireEmissionProof) error {
	contract := compiled.wireContracts[direction]
	validator, _ := contract.contextValidator.(*specWireValidator)
	if validator == nil {
		return compiled.validateSelectedWireContract(ctx, direction, view.value, nil, limits, contract)
	}
	if !proof.matches(validator.schema, view.value, limits) {
		return compiled.validateWireInputView(ctx, direction, view, limits, contract)
	}
	if err := ctx.Err(); err != nil {
		return compiled.runtimeError(direction, err)
	}
	if err := proof.checkWireResources(ctx, limits); err != nil {
		return compiled.runtimeError(direction, wireAssertionError(wireBoundaryCode(direction), mappingErrorPath("", err), "wire document does not match its declared schema", err))
	}
	if err := ctx.Err(); err != nil {
		return compiled.runtimeError(direction, err)
	}
	view.rootLimits, view.hasRootCheck, view.rootUTF8 = limits, true, true
	view.observe(ctx, direction, "wire")
	scope, receipt := compiled.prepareWireValidation(ctx, direction, view, limits, validator)
	scope.rememberRoot(spanIdentity(view.value.raw), limits, true, view)
	if view.validator == validator && view.direction == direction && view.specLimits == limits {
		return compiled.runtimeError(direction, ctx.Err())
	}
	err := validator.validateAssertions(ctx, direction, view, limits)
	if err == nil {
		scope.rememberSpec(receipt)
	}
	return compiled.runtimeError(direction, err)
}

func (proof wireEmissionProof) matches(schema *wireSchemaPlan, value Value, limits Limits) bool {
	return proof.schema == schema && proof.shape && proof.resources != nil && proof.limits == limits && !value.IsZero() && proof.emitted == spanIdentity(value.raw)
}

// --- wire_output.go ---

type WireOutputValidator interface{ ValidateWireOutput(Direction, Value) error }

func (c *Compiled) ValidateWireOutput(direction Direction, value Value) error {
	return c.ValidateWireOutputContext(context.Background(), direction, value)
}

// ValidateWireOutputContext checks the final wire under this request's effective
// budget. Declarative contracts observe cancellation.
func (c *Compiled) ValidateWireOutputContext(ctx context.Context, direction Direction, value Value) error {
	return c.validateSelectedWireContract(ctx, direction, value, nil, c.wireLimits(ctx, direction), c.selectFinalWireContract(direction))
}

func (c *Compiled) validateWireContract(ctx context.Context, direction Direction, value Value, fields Object, effectiveLimits Limits) error {
	return c.validateSelectedWireContract(ctx, direction, value, fields, effectiveLimits, c.wireContracts[direction])
}

func (c *Compiled) validateSelectedWireContract(ctx context.Context, direction Direction, value Value, fields Object, effectiveLimits Limits, contract compiledWireContract) error {
	if _, ok := contract.contextValidator.(*specWireValidator); ok && scopedWireValidation(ctx) != nil {
		return c.validateWireInputView(ctx, direction, newInputView(value), effectiveLimits, contract)
	}
	if contract.contextValidator != nil {
		return c.runtimeError(direction, contract.contextValidator.validate(ctx, direction, value, effectiveLimits))
	}
	if contract.validator != nil {
		if err := contract.validator.ValidateWireOutput(direction, value); err != nil {
			return c.runtimeError(direction, err)
		}
	}
	return nil
}

// --- wire_schema_plan.go ---

type wireSchemaPlan struct {
	kind         JSONType
	nullable     bool
	allowUnknown bool
	required     []string
	properties   []wireSchemaProperty
	items        *wireSchemaPlan
	enum         []Value
	diagnostic   *wireSchemaDiagnostic
}

type wireSchemaProperty struct {
	name         string
	shape        *wireSchemaPlan
	requiredSlot uint32
}

type wireSchemaDiagnostic struct {
	definition Value
	memo       wireSchemaDiagnosticMemo
}

type wireSchemaDiagnosticMemo struct {
	mu     sync.Mutex
	schema weak.Pointer[jsonschema.Schema]
}

func (diagnostic *wireSchemaDiagnostic) compile() (*runtimeValueSchema, error) {
	diagnostic.memo.mu.Lock()
	defer diagnostic.memo.mu.Unlock()
	if existing := diagnostic.memo.schema.Value(); existing != nil {
		return &runtimeValueSchema{schema: existing}, nil
	}
	var schema ValueSchema
	if err := diagnostic.definition.Decode(&schema); err != nil {
		return nil, err
	}
	document, err := runtimeSchemaDocument(&schema, func(value Value) (any, error) {
		return decodeSchemaJSON(value, "/schema/enum")
	})
	if err != nil {
		return nil, err
	}
	compiled, err := compileRuntimeSchemaDocument(document)
	if err != nil {
		return nil, err
	}
	diagnostic.memo.schema = weak.Make(compiled.schema)
	return compiled, nil
}

func (diagnostic *wireSchemaDiagnostic) validate(value Value, path string, limits Limits) error {
	if value.IsZero() {
		return fmt.Errorf("%s is missing", path)
	}
	decoded, err := decodeSchemaValue(value, path, limits)
	if err != nil {
		return err
	}
	compiled, err := diagnostic.compile()
	if err != nil {
		return locateMappingError(path, err)
	}
	return compiled.validateDecoded(decoded, path)
}

func compileWireSchemaPlan(schema *ValueSchema, limits Limits) (*wireSchemaPlan, error) {
	return newExpressionCompiler(limits, nil).compileWireSchemaPlan(schema)
}

// Plans contain no expression scope or site diagnostics. Their only inputs are
// the complete schema and this expression compiler's fixed limits; failures are
// deliberately not memoized so each caller adds its own authored location.
func (compiler *expressionCompiler) compileWireSchemaPlan(schema *ValueSchema) (*wireSchemaPlan, error) {
	if schema == nil {
		return nil, nil
	}
	canonical, err := EncodeValue(schema)
	if err != nil {
		return nil, err
	}
	if plan := compiler.schemaPlans[canonical.raw]; plan != nil {
		return plan, nil
	}
	if err := validateSchema(schema, "/schema", 1, compiler.limits); err != nil {
		return nil, err
	}
	if !wireShapeProvesDraftAdmission(schema) {
		if _, err := compileValueSchema(schema, compiler.limits); err != nil {
			return nil, err
		}
	}
	if compiler.schemaPlans == nil {
		compiler.schemaPlans = make(map[string]*wireSchemaPlan)
	}
	shape, err := buildWireSchemaPlan(schema, canonical.raw, compiler.schemaPlans)
	if err != nil {
		return nil, err
	}
	plan := *shape
	plan.diagnostic = &wireSchemaDiagnostic{definition: canonical}
	compiler.schemaPlans[canonical.raw] = &plan
	return &plan, nil
}

// With no enum values and only URI-safe member names, validateSchema proves
// all keywords emitted by runtimeSchemaDocument. Other shapes still pass
// through the original Draft 2020 compiler, including its enum number bounds.
func wireShapeProvesDraftAdmission(schema *ValueSchema) bool {
	for _, value := range schema.Enum {
		if len(value.raw) == 0 {
			return false
		}
		c := value.raw[0]
		if c != '"' && value.raw != "true" && value.raw != "false" && value.raw != "null" {
			return false
		}
	}
	for name, child := range schema.Properties {
		if name == "" {
			return false
		}
		for index := range len(name) {
			unit := name[index]
			if !(unit >= 'a' && unit <= 'z' || unit >= 'A' && unit <= 'Z' || unit >= '0' && unit <= '9' || unit == '-' || unit == '_') {
				return false
			}
		}
		if !wireShapeProvesDraftAdmission(&child) {
			return false
		}
	}
	return schema.Items == nil || wireShapeProvesDraftAdmission(schema.Items)
}

func buildWireSchemaPlan(schema *ValueSchema, canonical string, known map[string]*wireSchemaPlan) (*wireSchemaPlan, error) {
	key := "\x00" + canonical
	if plan := known[key]; plan != nil {
		return plan, nil
	}
	plan := &wireSchemaPlan{kind: schema.Type, nullable: schema.Nullable, allowUnknown: schema.AllowUnknown, required: slices.Clone(schema.Required), enum: slices.Clone(schema.Enum)}
	childPlan := func(child *ValueSchema) (*wireSchemaPlan, error) {
		canonical, err := EncodeValue(child)
		if err != nil {
			return nil, err
		}
		return buildWireSchemaPlan(child, canonical.raw, known)
	}
	if len(schema.Properties) > 0 {
		plan.properties = make([]wireSchemaProperty, 0, len(schema.Properties))
		for _, name := range sortedKeys(schema.Properties) {
			child := schema.Properties[name]
			shape, err := childPlan(&child)
			if err != nil {
				return nil, err
			}
			plan.properties = append(plan.properties, wireSchemaProperty{
				name: name, shape: shape, requiredSlot: uint32(slices.Index(plan.required, name) + 1),
			})
		}
	}
	if schema.Items != nil {
		var err error
		plan.items, err = childPlan(schema.Items)
		if err != nil {
			return nil, err
		}
	}
	known[key] = plan
	return plan, nil
}

func (plan *wireSchemaPlan) property(name string) wireSchemaProperty {
	index, found := slices.BinarySearchFunc(plan.properties, name, func(property wireSchemaProperty, target string) int {
		return strings.Compare(property.name, target)
	})
	if !found {
		return wireSchemaProperty{}
	}
	return plan.properties[index]
}

func (plan *wireSchemaPlan) validate(ctx context.Context, value Value, path string, limits Limits) error {
	return plan.validateWithin(ctx, value, path, limits, nil)
}

func (plan *wireSchemaPlan) validateWithin(ctx context.Context, value Value, path string, limits Limits, view *inputView) error {
	if plan == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if value.IsZero() {
		return fmt.Errorf("%s is missing", path)
	}
	if err := view.checkResources(ctx, value, limits, "wire"); err != nil {
		return err
	}
	// No selected value escapes validation. Borrow small fragments as well as
	// large payloads, retaining the existing structural index for nested values.
	var reader *valueReader
	if view != nil {
		reader = &view.borrowed
	} else {
		reader = newNativeComparisonReader(value)
	}
	var objects *planObjectReader
	if view != nil {
		objects = view.objectReader()
	}
	return plan.validateShapeWithin(ctx, value, path, limits, reader, objects)
}

func (plan *wireSchemaPlan) validateShape(ctx context.Context, value Value, path string, limits Limits, reader *valueReader) error {
	return plan.validateShapeWithin(ctx, value, path, limits, reader, nil)
}

func (plan *wireSchemaPlan) validateShapeWithin(ctx context.Context, value Value, path string, limits Limits, reader *valueReader, objects *planObjectReader) error {
	isValid, err := plan.accepts(ctx, value, reader, objects)
	if err != nil {
		return err
	}
	if isValid {
		return ctx.Err()
	}
	if err := plan.diagnostic.validate(value, path, limits); err != nil {
		return err
	}
	return locateMappingError(path, fmt.Errorf("wire schema plan rejected a value without a matching schema diagnostic"))
}

func (plan *wireSchemaPlan) accepts(ctx context.Context, value Value, reader *valueReader, objects *planObjectReader) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	traversal := wireSchemaTraversal{ctx: ctx}
	return plan.acceptsValue(&traversal, value, reader, objects)
}

type wireSchemaTraversal struct {
	ctx             context.Context
	steps           uint
	numbersVerified bool
}

func (traversal *wireSchemaTraversal) advance() error {
	traversal.steps++
	if traversal.steps%cancellationCheckInterval == 0 {
		return traversal.ctx.Err()
	}
	return nil
}

func (plan *wireSchemaPlan) acceptsValue(traversal *wireSchemaTraversal, value Value, reader *valueReader, objects *planObjectReader) (bool, error) {
	if plan == nil && traversal.numbersVerified {
		return true, nil
	}
	raw := value.raw
	if len(raw) > 0 && (raw[0] <= ' ' || raw[len(raw)-1] <= ' ') {
		raw = strings.TrimSpace(raw)
	}
	kind := wireSchemaValueType(raw)
	if kind == NumberType && !traversal.numbersVerified {
		reader.opaque(len(raw))
		if _, exceeded := schemaNumberLimitPath(json.Number(raw)); exceeded {
			return false, nil
		}
	}
	if plan != nil {
		if plan.nullable && kind == NullType {
			return true, nil
		}
		if plan.kind == IntegerType && kind == NumberType {
			reader.opaque(len(raw))
			number, ok := exactNumber(raw)
			if !ok || !number.IsInt() {
				return false, nil
			}
		} else if plan.kind != AnyType && plan.kind != kind {
			return false, nil
		}
	}
	switch kind {
	case ObjectType:
		fields, err := objects.readFields(value, reader)
		if err != nil {
			return false, err
		}
		if isValid, err := plan.acceptsObjectFields(traversal, fields, reader, objects); !isValid || err != nil {
			return isValid, err
		}
	case ArrayType:
		var itemPlan *wireSchemaPlan
		if plan != nil {
			itemPlan = plan.items
		}
		for offset := reader.spaceEnd(raw, 1); raw[offset] != ']'; {
			if err := traversal.advance(); err != nil {
				return false, err
			}
			end := reader.valueEnd(raw, offset)
			item := Value{raw: raw[offset:end]}
			if isValid, err := itemPlan.acceptsValue(traversal, item, reader, objects); !isValid || err != nil {
				return isValid, err
			}
			offset = reader.spaceEnd(raw, end)
			if raw[offset] == ',' {
				offset = reader.spaceEnd(raw, offset+1)
			}
		}
	}
	if plan != nil && len(plan.enum) > 0 {
		plainStr := kind == StringType && vmPlainQuotedString(raw)
		for _, allowed := range plan.enum {
			if err := traversal.advance(); err != nil {
				return false, err
			}
			if plainStr && allowed.raw == raw {
				return true, nil
			}
			if equalNativeValuesWithin(value, allowed, reader, newNativeComparisonReader(allowed)) {
				return true, nil
			}
		}
		return false, nil
	}
	return true, nil
}

func (plan *wireSchemaPlan) acceptsObjectFields(traversal *wireSchemaTraversal, fields *objectFieldView, reader *valueReader, objects *planObjectReader) (bool, error) {
	if plan != nil {
		for _, key := range plan.required {
			if err := traversal.advance(); err != nil {
				return false, err
			}
			if _, exists := fields.readMember(key); !exists {
				return false, nil
			}
		}
	}
	if fields.mapped != nil {
		for key, child := range fields.mapped {
			if isValid, err := plan.acceptsObjectField(traversal, key, child, reader, objects); !isValid || err != nil {
				return isValid, err
			}
		}
	} else {
		for _, field := range fields.fields {
			if isValid, err := plan.acceptsObjectField(traversal, field.key, field.value, reader, objects); !isValid || err != nil {
				return isValid, err
			}
		}
	}
	return true, nil
}

func (plan *wireSchemaPlan) acceptsObjectField(traversal *wireSchemaTraversal, key string, child Value, reader *valueReader, objects *planObjectReader) (bool, error) {
	var childPlan *wireSchemaPlan
	if plan != nil {
		childPlan = plan.property(key).shape
		if plan.kind == ObjectType && childPlan == nil && !plan.allowUnknown {
			return false, nil
		}
	}
	if err := traversal.advance(); err != nil {
		return false, err
	}
	return childPlan.acceptsValue(traversal, child, reader, objects)
}

// Defer rational-number work until an integer or enum constraint needs it.
func wireSchemaValueType(raw string) JSONType {
	switch raw[0] {
	case '{':
		return ObjectType
	case '[':
		return ArrayType
	case '"':
		return StringType
	case 't', 'f':
		return BooleanType
	case 'n':
		return NullType
	default:
		return NumberType
	}
}

// --- wire_stream_validation.go ---

type WireStreamValidation struct {
	compiled        *Compiled
	direction       Direction
	packageStream   *packageStreamValidation
	options         EvaluationContext
	deliveryAborted bool
	deliveryRanges  *deliveryRangeStream
	view            inputView
}

// NewWireStreamValidation checks final event bytes against their output contract.
func (c *Compiled) NewWireStreamValidation(scope Scope) (*WireStreamValidation, error) {
	return c.newWireStreamValidation(EncodeEvent, scope)
}

// NewWireInputStreamValidation checks source frames independently of the decode
// mapping, so a mapping cannot hide an invalid sequence or missing terminal.
// It requires the independent Spec stream contract.
func (c *Compiled) NewWireInputStreamValidation(scope Scope) (*WireStreamValidation, error) {
	if c.wireContracts[DecodeEvent].packageStream == nil {
		return nil, fmt.Errorf("source wire validation requires an independent package stream contract")
	}
	return c.newWireStreamValidation(DecodeEvent, scope)
}

func (c *Compiled) newWireStreamValidation(direction Direction, scope Scope) (*WireStreamValidation, error) {
	v := &WireStreamValidation{compiled: c, direction: direction, options: EvaluationContext{Scope: scope, identity: c.identity}}
	contract := c.selectFinalWireContract(direction)
	if contract.packageStream != nil {
		var err error
		v.packageStream, err = newPackageStreamValidation(contract.packageStream, c.target(direction, v.options), c.limits)
		return v, err
	}
	return v, nil
}

func (v *WireStreamValidation) Consume(ctx context.Context, frame Value) error {
	if v.direction == EncodeEvent && len(v.compiled.mappings[EncodeEvent].deliveryRanges) != 0 {
		return v.ConsumeTransformed(ctx, frame, frame, v.options)
	}
	var view *inputView
	if v.packageStream != nil {
		view = newInputView(frame)
	}
	return v.consume(ctx, frame, view)
}

// DecodeFrame validates and decodes one source frame using shared immutable
// reads. Wire lifecycle and mapping state remain independent of each other.
func (v *WireStreamValidation) DecodeFrame(ctx context.Context, frame Value, options EvaluationContext) (*EventFrame, error) {
	if v.direction != DecodeEvent {
		return nil, fmt.Errorf("provider frame decoding requires a provider source validator")
	}
	return v.decodeFrame(ctx, frame, options)
}

func (v *WireStreamValidation) decodeFrame(ctx context.Context, frame Value, options EvaluationContext) (*EventFrame, error) {
	if v.compiled.nativeCodec != nil && v.compiled.nativeCodec.DecodeStreamFrame != nil {
		if decoded, handled, err := v.compiled.nativeCodec.DecodeStreamFrame(ctx, v, frame, options); handled {
			if err != nil {
				return nil, v.compiled.runtimeError(v.direction, err)
			}
			return decoded, nil
		}
	}
	options, arena := options.borrowStreamInput()
	defer releaseStreamInput(arena)
	options, err := v.prepareFrameDecode(ctx, frame, options)
	if err != nil {
		return nil, err
	}
	return v.compiled.decodeFrame(ctx, v.direction, frame, options)
}

func (v *WireStreamValidation) prepareFrameDecode(ctx context.Context, frame Value, options EvaluationContext) (EvaluationContext, error) {
	if !isEventDecoder(v.direction) || v.packageStream == nil {
		return options, fmt.Errorf("frame decoding requires source wire stream validation")
	}
	if options.Scope != v.options.Scope {
		return options, v.compiled.runtimeError(v.direction, streamIssue(ResourceScopeMismatch, "/state", "frame scope does not match source wire stream validation"))
	}
	options, err := options.withSourceFrameView(frame)
	if err != nil {
		return options, v.compiled.runtimeError(v.direction, err)
	}
	return options, v.consume(ctx, frame, options.inputView)
}

func (v *WireStreamValidation) consume(ctx context.Context, frame Value, view *inputView) (err error) {
	defer func() {
		if err != nil && v.direction == DecodeEvent {
			err = v.compiled.observeRejectedFrame(ctx, frame, err)
		}
	}()
	if v.deliveryAborted {
		return v.compiled.runtimeError(v.direction, operationMetadataError("/delivery", "aborted output cannot accept another frame"))
	}
	if v.packageStream != nil {
		v.packageStream.hasPendingDelivery = false
	}
	contract := v.compiled.selectFinalWireContract(v.direction)
	if view != nil {
		err = v.compiled.validateWireInputView(ctx, v.direction, view, v.compiled.wireLimits(ctx, v.direction), contract)
	} else {
		err = v.compiled.validateSelectedWireContract(ctx, v.direction, frame, nil, v.compiled.wireLimits(ctx, v.direction), contract)
	}
	if err != nil {
		return v.rejectPackageFrame(err)
	}
	if v.packageStream != nil {
		err := v.packageStream.consumeInputView(ctx, view)
		if err != nil {
			return v.annotatePackageFailure(v.rejectPackageFrame(err))
		}
		if isEventDecoder(v.direction) {
			state := v.packageStream
			view.sourceReceipt = sourceFrameReceipt{compiled: v.compiled, contract: state.contract, direction: v.direction, scope: v.options.Scope, frame: frame, limits: v.compiled.wireLimits(ctx, v.direction), class: state.frameClass,
				responseID: state.frameResponseID, hadResponse: state.frameHadResponse, hasSequence: state.frameHasSequence, sequence: state.frameSequence, frameNumber: state.frameNumber}
		}
		return nil
	}
	return nil
}

func (v *WireStreamValidation) annotatePackageFailure(err error) error {
	var failure *ConversionError
	if errors.As(err, &failure) {
		for _, issue := range failure.Issues {
			if issue.Protocol.DefinitionID == "" || issue.Direction == "" {
				return v.compiled.runtimeError(v.direction, err)
			}
		}
		// Already attributed boundaries may intentionally wrap a resource cause.
		// Preserve that outer classification instead of reclassifying the cause.
		return err
	}
	return v.compiled.runtimeError(v.direction, err)
}

func (v *WireStreamValidation) rejectPackageFrame(err error) error {
	if v.packageStream != nil {
		v.packageStream.hasRejectedFrame = true
	}
	return err
}

func (v *WireStreamValidation) Finish() error {
	if v.deliveryAborted {
		return operationMetadataError("/delivery", "aborted output cannot finish successfully")
	}
	if v.packageStream != nil {
		err := v.packageStream.finish()
		if err != nil {
			v.packageStream.hasPendingDelivery = false
		}
		return err
	}
	return nil
}

// --- wire_validation_scope.go ---

type wireValidationScopeKey struct{}

type wireValidationScope struct {
	mu               sync.Mutex
	spec             wireValidationReceipt
	operation        wireValidationReceipt
	rootSpan         immutableSpan
	rootLimits       Limits
	rootUTF8         bool
	rootChecked      bool
	noResponseRanges bool
	rootView         *inputView
	receipt          NativeEventDeliveryReceipt
}

type wireValidationReceipt struct {
	compiled  *Compiled
	span      immutableSpan
	context   Value
	direction Direction
	limits    Limits
	validator *specWireValidator
	operation string
}

// WireValidationScope shares successful validation within a single frame or
// preparation boundary and can be Reset between sequential stream frames.
type WireValidationScope = wireValidationScope

func NewWireValidationScope() *WireValidationScope {
	return &wireValidationScope{}
}

func (scope *wireValidationScope) Reset() {
	if scope == nil {
		return
	}
	scope.mu.Lock()
	scope.spec = wireValidationReceipt{}
	scope.operation = wireValidationReceipt{}
	scope.rootSpan = immutableSpan{}
	scope.rootLimits = Limits{}
	scope.rootUTF8 = false
	scope.rootChecked = false
	scope.noResponseRanges = false
	scope.rootView = nil
	scope.receipt = NativeEventDeliveryReceipt{}
	scope.mu.Unlock()
}

// WithSharedWireValidationScope attaches a caller-owned reusable validation scope.
func (options EvaluationContext) WithSharedWireValidationScope(scope *WireValidationScope) EvaluationContext {
	options.wireValidation = scope
	return options
}

// WithWireValidationScope shares successful validation only within one
// preparation/delivery boundary. Edited documents still validate independently.
func (options EvaluationContext) WithWireValidationScope() EvaluationContext {
	options.wireValidation = &wireValidationScope{}
	return options
}

// WithoutWireValidationScope drops any validation storage before handing off
// options to a retry, provider response, or unrelated operation.
func (options EvaluationContext) WithoutWireValidationScope() EvaluationContext {
	options.wireValidation = nil
	return options
}

func (options EvaluationContext) withWireValidationContext(ctx context.Context) context.Context {
	if options.wireValidation == nil {
		return ctx
	}
	if existing, _ := ctx.Value(wireValidationScopeKey{}).(*wireValidationScope); existing == options.wireValidation {
		return ctx
	}
	return context.WithValue(ctx, wireValidationScopeKey{}, options.wireValidation)
}

func scopedWireValidation(ctx context.Context) *wireValidationScope {
	scope, _ := ctx.Value(wireValidationScopeKey{}).(*wireValidationScope)
	return scope
}

func (compiled *Compiled) prepareWireValidation(ctx context.Context, direction Direction, view *inputView, limits Limits, validator *specWireValidator) (*wireValidationScope, wireValidationReceipt) {
	scope := scopedWireValidation(ctx)
	if scope == nil {
		return nil, wireValidationReceipt{}
	}
	key := wireValidationReceipt{compiled: compiled, span: spanIdentity(view.value.raw), context: view.context, direction: direction, limits: limits, validator: validator}
	scope.mu.Lock()
	previous := scope.spec
	scope.mu.Unlock()
	if previous == key {
		view.validator, view.direction, view.specLimits = validator, direction, limits
	} else if previous.validator != nil && previous.validator.schema != nil && validator.schema == previous.validator.schema {
		previous.validator = validator
		if previous == key {
			view.checkedShape, view.shapeLimits = validator.schema, limits
		}
	}
	return scope, key
}

func (scope *wireValidationScope) rememberSpec(key wireValidationReceipt) {
	if scope != nil {
		scope.mu.Lock()
		scope.spec = key
		scope.mu.Unlock()
	}
}

func (scope *wireValidationScope) rememberRoot(span immutableSpan, limits Limits, validUTF8 bool, view *inputView) {
	if scope == nil {
		return
	}
	scope.mu.Lock()
	scope.rootSpan, scope.rootLimits, scope.rootUTF8, scope.rootChecked, scope.rootView = span, limits, validUTF8, true, view
	scope.mu.Unlock()
}

func (scope *wireValidationScope) hasRootProof(span immutableSpan, limits Limits) (checked bool, validUTF8 bool, view *inputView) {
	if scope == nil {
		return false, false, nil
	}
	scope.mu.Lock()
	if scope.rootChecked && scope.rootSpan == span && scope.rootLimits == limits {
		checked, validUTF8, view = true, scope.rootUTF8, scope.rootView
	}
	scope.mu.Unlock()
	return checked, validUTF8, view
}

// isSpecSchemaProved reports whether a prior validated wire spec in this scope
// already walked and accepted every UTF-8 byte and numeric limit of span.
func (scope *wireValidationScope) isSpecSchemaProved(span immutableSpan, limits Limits) bool {
	if scope == nil {
		return false
	}
	scope.mu.Lock()
	ok := scope.rootChecked && scope.rootSpan == span && scope.rootLimits == limits && scope.rootUTF8
	scope.mu.Unlock()
	return ok
}
