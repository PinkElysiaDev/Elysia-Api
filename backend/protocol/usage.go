package protocol

import (
	"math"
	"strconv"
	"strings"
)

// --- usage.go ---

func CloneUsage(usage *Usage) *Usage {
	return cloneCoreUsagePointer(usage)
}

// MergeUsage merges counter snapshots, never treating an observed zero as an
// absent value. Inferred totals cannot replace a provider's observed total.
// The result owns its counters and does not mutate either input.
func MergeUsage(current, update *Usage) *Usage {
	if current == nil && update == nil {
		return nil
	}
	merged := &Usage{}
	for _, source := range []*Usage{current, update} {
		if source == nil {
			continue
		}
		if !source.ExecutionSpeed.IsZero() {
			merged.ExecutionSpeed = source.ExecutionSpeed
		}
		if !source.Executions.IsZero() {
			merged.Executions = source.Executions
		}
		if !source.Attribution.IsZero() {
			merged.Attribution = source.Attribution
		}
		if !source.CacheBilling.IsZero() {
			merged.CacheBilling = source.CacheBilling
		}
		mergeCounter(&merged.Input, source.Input)
		mergeCounter(&merged.Output, source.Output)
		mergeCounter(&merged.CacheRead, source.CacheRead)
		mergeCounter(&merged.CacheCreation, source.CacheCreation)
		mergeCounter(&merged.Total, source.Total)
		if len(source.Details) > 0 && merged.Details == nil {
			merged.Details = make(map[string]Counter)
		}
		for name, counter := range source.Details {
			before, exists := merged.Details[name]
			if !exists || before.Origin != ObservedCount || counter.Origin == ObservedCount {
				merged.Details[name] = counter
			}
		}
	}
	if merged.Total == nil || merged.Total.Origin == InferredCount || merged.Total.Origin == PlaceholderCount {
		merged.Total = nil
		if merged.Input != nil && merged.Output != nil && merged.Input.Count <= math.MaxInt64-merged.Output.Count {
			origin := InferredCount
			if merged.Input.Origin == PlaceholderCount || merged.Output.Origin == PlaceholderCount {
				origin = PlaceholderCount
			}
			merged.Total = &Counter{Count: merged.Input.Count + merged.Output.Count, Origin: origin}
		}
	}
	return merged
}

func mergeCounter(target **Counter, update *Counter) {
	if update == nil || (*target != nil && update.Origin == PlaceholderCount && (*target).Origin != PlaceholderCount) || (*target != nil && (*target).Origin == ObservedCount && update.Origin == InferredCount) {
		return
	}
	copy := *update
	*target = &copy
}

// --- usage_accounting.go ---

const (
	usageAttributionPath = "/usage/attribution"
	cacheBillingPath     = "/usage/cacheBilling"
	cacheAllocationBasis = "cache-allocation"
)

// ParseUsageAttribution validates canonical accounting buckets. Bucket names
// identify accounting entries, never history references or tool associations.
// It returns false for an absent ledger or an unrecognized semantic field.
func ParseUsageAttribution(value Value) (bool, error) {
	return parseUsageAttribution(JSONLeaf(value))
}

func parseUsageAttribution(value JSONOutput) (bool, error) {
	if value.IsZero() || coreOutputIsNull(value) {
		return coreOutputIsNull(value), nil
	}
	groups, err := usageObjectFields(value)
	if err != nil {
		return false, streamIssue(InvalidInput, usageAttributionPath, "attribution must be an object or null")
	}
	isKnown := true
	for _, group := range sortedKeys(groups) {
		if group != "items" && group != "requestFields" {
			isKnown = false
			continue
		}
		path := usageAttributionPath + "/" + group
		buckets, err := usageObjectFields(groups[group])
		if err != nil {
			return false, streamIssue(InvalidInput, path, "attribution group must be an object")
		}
		for _, name := range sortedKeys(buckets) {
			if name == "" {
				return false, streamIssue(InvalidInput, path, "attribution bucket name must not be empty")
			}
			_, isBucketKnown, err := readAttributionBucket(buckets[name], path+"/"+escapePointer(name), group == "items")
			if err != nil {
				return false, err
			}
			isKnown = isKnown && isBucketKnown
		}
	}
	return isKnown, nil
}

func readAttributionBucket(value JSONOutput, path string, canHaveContent bool) (map[string]int64, bool, error) {
	fields, err := usageObjectFields(value)
	if err != nil {
		return nil, false, streamIssue(InvalidInput, path, "attribution bucket must be an object")
	}
	counts := map[string]int64{}
	isKnown := true
	for _, name := range sortedKeys(fields) {
		switch name {
		case "input", "output", "cacheRead", "cacheCreation":
			count, err := readAccountingInteger(fields[name], path+"/"+name)
			if err != nil {
				return nil, false, err
			}
			counts[name] = count
		case "content":
			isKnown = isKnown && canHaveContent
		default:
			isKnown = false
		}
	}
	if input, hasInput := counts["input"]; hasInput {
		for _, name := range []string{"cacheRead", "cacheCreation"} {
			if counts[name] > input {
				return nil, false, streamIssue(InvalidInput, path+"/"+name, "attributed cache exceeds bucket input")
			}
			input -= counts[name]
		}
	}
	if content := fields["content"]; canHaveContent && !content.IsZero() {
		isContentKnown, err := checkAttributionContent(content, counts, path+"/content")
		if err != nil {
			return nil, false, err
		}
		isKnown = isKnown && isContentKnown
	}
	return counts, isKnown, nil
}

func checkAttributionContent(value JSONOutput, totals map[string]int64, path string) (bool, error) {
	parts, err := newScalarArrayReader(value)
	if err != nil {
		return false, streamIssue(InvalidInput, path, "attribution content must be an array")
	}
	remaining := make(map[string]int64, len(totals))
	for name, count := range totals {
		remaining[name] = count
	}
	isKnown := true
	for index := 0; ; index++ {
		part, exists := parts.next()
		if !exists {
			break
		}
		partPath := path + "/" + strconv.Itoa(index)
		counts, isPartKnown, err := readAttributionBucket(part, partPath, false)
		if err != nil {
			return false, err
		}
		isKnown = isKnown && isPartKnown
		for _, name := range sortedKeys(counts) {
			count := counts[name]
			if subtotal, hasSubtotal := remaining[name]; hasSubtotal {
				if count > subtotal {
					return false, streamIssue(InvalidInput, partPath+"/"+name, "attributed content exceeds bucket subtotal")
				}
				remaining[name] -= count
			}
		}
	}
	return isKnown, nil
}

// ParseCacheBilling validates a canonical cache allocation disclosure. Billed
// and observed counts are independent evidence; neither replaces model usage.
// It returns false for an absent ledger or an unrecognized allocation contract.
func ParseCacheBilling(value Value) (bool, error) {
	return parseCacheBilling(JSONLeaf(value))
}

func parseCacheBilling(value JSONOutput) (bool, error) {
	if value.IsZero() || coreOutputIsNull(value) {
		return coreOutputIsNull(value), nil
	}
	fields, err := usageObjectFields(value)
	if err != nil {
		return false, streamIssue(InvalidInput, cacheBillingPath, "cache billing disclosure must be an object or null")
	}
	if len(fields) == 0 {
		return true, nil
	}
	isKnown := true
	for _, name := range sortedKeys(fields) {
		path := cacheBillingPath + "/" + name
		switch name {
		case "billed", "observed", "policyRevision":
			if _, err := readAccountingInteger(fields[name], path); err != nil {
				return false, err
			}
		case "ruleId", "basis":
			var text string
			if field := fields[name]; field.node != nil || field.value.Decode(&text) != nil || text == "" {
				return false, streamIssue(InvalidInput, path, "billing rule and basis must be nonempty strings")
			}
		default:
			isKnown = false
		}
	}
	for _, name := range []string{"basis", "billed", "observed", "policyRevision", "ruleId"} {
		isKnown = isKnown && !fields[name].IsZero()
	}
	return isKnown && fields["basis"].value.IsString(cacheAllocationBasis), nil
}

func readAccountingInteger(value JSONOutput, path string) (int64, error) {
	var count int64
	if value.node != nil || value.value.IsNull() || value.value.Decode(&count) != nil || count < 0 {
		return 0, streamIssue(InvalidInput, path, "accounting value must be a nonnegative int64")
	}
	return count, nil
}

func usageObjectFields(value JSONOutput) (map[string]JSONOutput, error) {
	if value.node == nil {
		fields, err := value.value.ReadObject()
		if err != nil {
			return nil, err
		}
		result := make(map[string]JSONOutput, len(fields))
		for key, field := range fields {
			result[key] = JSONLeaf(field)
		}
		return result, nil
	}
	fields, err := coreObjectFields(value)
	if err != nil {
		return nil, err
	}
	result := make(map[string]JSONOutput, len(fields))
	for _, field := range fields {
		result[coreJSONKey(field.key)] = field.value
	}
	return result, nil
}

// --- usage_execution.go ---

const (
	executionSpeedPath = "/usage/executionSpeed"
	executionUsagePath = "/usage/executions"
)

func validateExecutionUsage(usage *Usage, speed, executions JSONOutput) error {
	if err := validateExecutionSpeed(speed); err != nil {
		return err
	}
	if executions.IsZero() || coreOutputIsNull(executions) {
		return nil
	}
	entries, err := newScalarArrayReader(executions)
	if err != nil {
		return streamIssue(InvalidInput, executionUsagePath, "execution usage must be an ordered snapshot array or null")
	}
	remaining := map[string]int64{}
	for name, counter := range map[string]*Counter{"input": usage.Input, "output": usage.Output, "cacheRead": usage.CacheRead, "cacheCreation": usage.CacheCreation} {
		if counter != nil {
			remaining[name] = counter.Count
		}
	}
	for index := 0; ; index++ {
		entry, exists := entries.next()
		if !exists {
			break
		}
		path := executionUsagePath + "/" + strconv.Itoa(index)
		fields, counts, err := readExecutionUsage(entry, path)
		if err != nil {
			return err
		}
		if !fields["topLevelRelation"].value.IsString("included") {
			continue
		}
		for _, name := range sortedKeys(counts) {
			count := counts[name]
			if total, hasTotal := remaining[name]; hasTotal {
				if count > total {
					return streamIssue(InvalidInput, path+"/"+name, "included executions exceed the corresponding parent count")
				}
				remaining[name] -= count
			}
		}
	}
	return nil
}

func validateExecutionSpeed(value JSONOutput) error {
	if value.IsZero() || coreOutputIsNull(value) || value.value.IsString("standard") || value.value.IsString("fast") {
		return nil
	}
	return streamIssue(InvalidInput, executionSpeedPath, "execution speed must be standard, fast or null")
}

func readExecutionUsage(value JSONOutput, path string) (map[string]JSONOutput, map[string]int64, error) {
	fields, err := usageObjectFields(value)
	if err != nil {
		return nil, nil, streamIssue(InvalidInput, path, "execution usage entry must be an object")
	}
	for _, name := range sortedKeys(fields) {
		switch name {
		case "purpose", "model", "topLevelRelation", "input", "output", "cacheRead", "cacheCreation", "cacheCreationByRetention":
		default:
			return nil, nil, streamIssue(InvalidInput, path+"/"+escapePointer(name), "unknown execution usage field")
		}
	}
	purpose := fields["purpose"].value
	if !purpose.IsString("sampling") && !purpose.IsString("context-compaction") && !purpose.IsString("advisor") && !purpose.IsString("fallback-result") {
		return nil, nil, streamIssue(InvalidInput, path+"/purpose", "unknown execution purpose")
	}
	relation := fields["topLevelRelation"].value
	if !relation.IsString("included") && !relation.IsString("excluded") && !relation.IsString("unknown") {
		return nil, nil, streamIssue(InvalidInput, path+"/topLevelRelation", "execution relationship must be included, excluded or unknown")
	}
	model := fields["model"]
	if !model.IsZero() && !coreOutputIsNull(model) && (!model.value.IsStringValue() || model.value.IsString("")) {
		return nil, nil, streamIssue(InvalidInput, path+"/model", "execution model must be a reported nonempty string or null")
	}
	counts := make(map[string]int64, 4)
	for _, name := range []string{"input", "output", "cacheRead", "cacheCreation"} {
		count, err := readExecutionCounter(fields[name], path+"/"+name)
		if err != nil {
			return nil, nil, err
		}
		counts[name] = count
	}
	remainingInput := counts["input"]
	for _, name := range []string{"cacheRead", "cacheCreation"} {
		if counts[name] > remainingInput {
			return nil, nil, streamIssue(InvalidInput, path+"/"+name, "execution cache counts exceed inclusive input")
		}
		remainingInput -= counts[name]
	}
	if err := validateExecutionRetention(fields["cacheCreationByRetention"], counts["cacheCreation"], path+"/cacheCreationByRetention"); err != nil {
		return nil, nil, err
	}
	return fields, counts, nil
}

func readExecutionCounter(value JSONOutput, path string) (int64, error) {
	fields, err := usageObjectFields(value)
	if err != nil || len(fields) != 2 || !fields["origin"].value.IsString(string(ObservedCount)) {
		return 0, streamIssue(InvalidInput, path, "execution counter requires only count and observed origin")
	}
	return readAccountingInteger(fields["count"], path+"/count")
}

func validateExecutionRetention(value JSONOutput, total int64, path string) error {
	if value.IsZero() || coreOutputIsNull(value) {
		return nil
	}
	fields, err := usageObjectFields(value)
	if err != nil {
		return streamIssue(InvalidInput, path, "execution cache retention must be an object or null")
	}
	remaining := total
	for _, name := range sortedKeys(fields) {
		if name != "5m" && name != "1h" {
			return streamIssue(InvalidInput, path+"/"+escapePointer(name), "unknown execution cache retention")
		}
		count, err := readExecutionCounter(fields[name], path+"/"+name)
		if err != nil {
			return err
		}
		if count > remaining {
			return streamIssue(InvalidInput, path+"/"+name, "execution cache retention exceeds cache creation")
		}
		remaining -= count
	}
	if len(fields) == 2 && remaining != 0 {
		return streamIssue(InvalidInput, path, "complete retention breakdown must equal cache creation")
	}
	return nil
}

// --- usage_modality.go ---

func ModalityUsageDetail(name string) (bucket, modality string) {
	bucket, name, _ = strings.Cut(name, ".")
	switch bucket {
	case "input", "output", "cache", "tool_input":
	default:
		return "", ""
	}
	switch name {
	case "text_tokens", "image_tokens", "audio_tokens", "video_tokens", "document_tokens":
		return bucket, strings.ToUpper(strings.TrimSuffix(name, "_tokens"))
	}
	return "", ""
}

func validateModalityUsage(usage *Usage) error {
	remaining := map[string]int64{}
	toolInput, hasToolInput := usage.Details["toolUsePromptTokenCount"]
	for bucket, total := range map[string]*Counter{"input": usage.Input, "output": usage.Output, "cache": usage.CacheRead, "tool_input": nil} {
		remaining[bucket] = math.MaxInt64
		if total != nil {
			remaining[bucket] = total.Count
		}
	}
	if hasToolInput {
		remaining["tool_input"] = toolInput.Count
	}
	for _, name := range sortedKeys(usage.Details) {
		bucket, _ := ModalityUsageDetail(name)
		if bucket == "" {
			continue
		}
		count := usage.Details[name].Count
		if count < 0 || count > remaining[bucket] {
			return streamIssue(InvalidInput, "/usage/details/"+name, "modality breakdown exceeds its total or supported integer range")
		}
		remaining[bucket] -= count
	}
	return nil
}

// --- usage_retention.go ---

const (
	cacheCreation30Minutes = "cache_creation.30m_tokens"
	cacheCreation12Hours   = "cache_creation.12h_tokens"
	cacheRetentionBuckets  = 2
)

// Retention buckets partition cache creation; they never add tokens to input
// or total. A sparse snapshot does not imply a zero in the missing bucket.
func validateCacheWriteRetention(usage *Usage) error {
	remaining, count := int64(0), 0
	if usage.CacheCreation != nil {
		remaining = usage.CacheCreation.Count
	}
	for _, name := range [...]string{cacheCreation30Minutes, cacheCreation12Hours} {
		counter, hasCounter := usage.Details[name]
		if !hasCounter {
			continue
		}
		count++
		if counter.Count < 0 {
			return streamIssue(InvalidInput, "/usage/details/"+name, "cache retention count must be nonnegative")
		}
		if usage.CacheCreation == nil {
			continue
		}
		if counter.Count > remaining {
			return streamIssue(InvalidInput, "/usage/details/"+name, "cache retention breakdown exceeds cache creation")
		}
		remaining -= counter.Count
	}
	if usage.CacheCreation != nil && count == cacheRetentionBuckets && remaining != 0 {
		return streamIssue(InvalidInput, "/usage/cacheCreation", "complete cache retention breakdown disagrees with cache creation")
	}
	if count != 0 && usage.Input != nil && usage.CacheCreation != nil {
		if usage.CacheCreation.Count > usage.Input.Count || usage.CacheRead != nil && usage.CacheRead.Count > usage.Input.Count-usage.CacheCreation.Count {
			return streamIssue(InvalidInput, "/usage/input", "cache reads and writes must remain within total input")
		}
	}
	return nil
}
