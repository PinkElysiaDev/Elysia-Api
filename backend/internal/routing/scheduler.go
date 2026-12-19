package routing

import (
	"math/rand"
	"strings"
	"sync"

	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/storage"
)

// Scheduler owns independent model-group and source-key cursors. Its zero value
// is ready for concurrent use; callers never manipulate cursor maps or locks.
type Scheduler struct {
	groups cursor
	keys   cursor
}

type cursor struct {
	mu        sync.Mutex
	positions map[string]int
}

func (c *cursor) next(id string, count int, wrap bool) int {
	if count <= 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.positions == nil {
		c.positions = make(map[string]int)
	}
	index := c.positions[id] % count
	c.positions[id] = index + 1
	if wrap {
		c.positions[id] %= count
	}
	return index
}

func (c *cursor) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.positions, id)
	prefix := id + "\x00"
	for key := range c.positions {
		if strings.HasPrefix(key, prefix) {
			delete(c.positions, key)
		}
	}
}

func (s *Scheduler) ForgetGroup(id string)  { s.groups.forget(id) }
func (s *Scheduler) ForgetSource(id string) { s.keys.forget(id) }

// orderedCandidates 根据模型组策略返回**完整的、有序的**候选模型列表，
// 供故障转移逐个尝试。这取代了旧的 selectModel：旧实现只返回单个模型，
// 且 round-robin 在并发下用过期索引访问 models[idx] 会越界 panic。
//
// 返回的切片长度始终等于 len(group.Models)（去重前），第 0 个元素是
// 本次请求"首选"模型，后续元素是按策略排列的备选模型：
//   - round-robin: 从原子推进的游标处开始，环绕一圈
//   - random:      随机起点，环绕一圈（等价于随机打乱的旋转）
//   - sequential:  原始顺序（models[0], models[1], ...）
//   - default:     原始顺序
//
// rrStart is obtained from the scheduler's synchronized cursor.
func orderedCandidates(group *config.ModelGroupConfig, rrStart int) []config.ModelRef {
	models := group.Models
	n := len(models)
	if n == 0 {
		return nil
	}

	var start int
	switch group.Strategy {
	case "round-robin":
		start = rrStart % n
	case "random":
		start = rand.Intn(n)
	default: // sequential / 未知策略
		start = 0
	}

	ordered := make([]config.ModelRef, 0, n)
	for i := 0; i < n; i++ {
		ordered = append(ordered, models[(start+i)%n])
	}
	return ordered
}

// Candidates returns all models in failover order without modifying the group.
func (s *Scheduler) Candidates(group *config.ModelGroupConfig) []config.ModelRef {
	if group == nil || len(group.Models) == 0 {
		return nil
	}
	rrStart := 0
	if group.Strategy == "round-robin" {
		rrStart = s.groups.next(group.ID, len(group.Models), true)
	}
	return orderedCandidates(group, rrStart)
}

// ExpandProtocolAndKeys expands each candidate model into ordered (protocol, key)
// attempts. Protocols follow model-level overrides first, then native-first (matching
// ingressProtocolID for zero-loss passthrough) or list priority. Keys are filtered to
// those permitted for each protocol, naturally coupling discovered models to the
// protocols of the key(s) that own them.
func (s *Scheduler) ExpandProtocolAndKeys(candidates []config.ModelRef, ingressProtocolID string, bindings []storage.ProtocolBinding) []config.ModelRef {
	expanded := make([]config.ModelRef, 0, len(candidates))
	for _, candidate := range candidates {
		endpoints, isUnboundModel := orderedCandidateEndpoints(candidate, ingressProtocolID, bindings)
		if isUnboundModel {
			// Keep one slot so downstream candidate construction surfaces the explicit unbound diagnostic.
			clone := candidate
			clone.APIKeys, clone.KeyCredentials, clone.ProtocolEndpoints = nil, nil, nil
			expanded = append(expanded, clone)
			continue
		}
		for _, ep := range endpoints {
			if ep.BaseURL == "" {
				continue
			}
			base := candidate
			base.BaseURL = ep.BaseURL
			if ep.Platform != "" {
				base.Platform = ep.Platform
			}
			if ep.ProtocolID != "" {
				base.ProtocolID = ep.ProtocolID
			}
			base.APIKeys, base.KeyCredentials, base.ProtocolEndpoints = nil, nil, nil

			if len(candidate.KeyCredentials) > 0 {
				permittedKeys := filterCredentialsByProtocol(candidate.KeyCredentials, ep.Platform)
				if len(permittedKeys) == 0 {
					continue
				}
				cursorKey := candidate.SourceID
				if ep.ProtocolID != "" {
					cursorKey = candidate.SourceID + "\x00" + ep.ProtocolID
				}
				expanded = append(expanded, s.expandKeysForCandidate(base, permittedKeys, cursorKey)...)
				continue
			}
			if len(candidate.APIKeys) > 0 {
				cursorKey := candidate.SourceID
				if ep.ProtocolID != "" {
					cursorKey = candidate.SourceID + "\x00" + ep.ProtocolID
				}
				expanded = append(expanded, s.expandKeysForCandidate(base, candidate.APIKeys, cursorKey)...)
				continue
			}
			expanded = append(expanded, base)
		}
	}
	return expanded
}

func orderedCandidateEndpoints(candidate config.ModelRef, ingressProtocolID string, bindings []storage.ProtocolBinding) ([]config.ProtocolEndpointRef, bool) {
	if override, hasOverride := findModelProtocolBinding(bindings, candidate.SourceID, candidate.ID); hasOverride {
		if override.Unbound {
			return nil, true
		}
		protoID := override.Binding.ProtocolID
		platform := "custom:" + protoID
		baseURL := candidate.BaseURL
		for _, ep := range candidate.ProtocolEndpoints {
			if ep.ProtocolID == protoID && ep.BaseURL != "" {
				baseURL = ep.BaseURL
				break
			}
		}
		return []config.ProtocolEndpointRef{{Platform: platform, ProtocolID: protoID, BaseURL: baseURL}}, false
	}

	endpoints := candidate.ProtocolEndpoints
	if len(endpoints) == 0 {
		protoID := candidate.ProtocolID
		if protoID == "" {
			protoID, _ = storage.ProtocolIDFromPlatform(candidate.Platform)
		}
		return []config.ProtocolEndpointRef{{
			Platform:   candidate.Platform,
			ProtocolID: protoID,
			BaseURL:    candidate.BaseURL,
		}}, false
	}
	if len(endpoints) <= 1 || candidate.ProtocolStrategy == string(storage.ProtocolStrategyPriority) || ingressProtocolID == "" {
		return endpoints, false
	}
	nativeIndex := -1
	for i, ep := range endpoints {
		if ep.ProtocolID == ingressProtocolID {
			nativeIndex = i
			break
		}
	}
	if nativeIndex <= 0 {
		return endpoints, false
	}
	reordered := make([]config.ProtocolEndpointRef, 0, len(endpoints))
	reordered = append(reordered, endpoints[nativeIndex])
	reordered = append(reordered, endpoints[:nativeIndex]...)
	reordered = append(reordered, endpoints[nativeIndex+1:]...)
	return reordered, false
}

func findModelProtocolBinding(bindings []storage.ProtocolBinding, sourceID, modelID string) (storage.ProtocolBinding, bool) {
	for _, entry := range bindings {
		if entry.Kind == "model" && entry.SourceID == sourceID && entry.ModelID == modelID {
			return entry, true
		}
	}
	return storage.ProtocolBinding{}, false
}

func filterCredentialsByProtocol(credentials []config.KeyCredentialRef, platform string) []string {
	permitted := make([]string, 0, len(credentials))
	for _, cred := range credentials {
		keyHelper := storage.SourceAPIKey{Protocols: cred.Protocols}
		if platform == "" || keyHelper.KeyAllowsProtocol(platform) {
			permitted = append(permitted, cred.Value)
		}
	}
	return permitted
}

func (s *Scheduler) expandKeysForCandidate(base config.ModelRef, keys []string, cursorKey string) []config.ModelRef {
	if len(keys) == 0 {
		return []config.ModelRef{base}
	}
	if len(keys) == 1 {
		base.APIKey = keys[0]
		return []config.ModelRef{base}
	}
	switch storage.SourceKeyStrategy(base.KeyStrategy) {
	case storage.KeyStrategyPriority:
		out := make([]config.ModelRef, 0, len(keys))
		for _, key := range keys {
			withKey := base
			withKey.APIKey = key
			out = append(out, withKey)
		}
		return out
	case storage.KeyStrategyRoundRobin:
		base.APIKey = keys[s.keys.next(cursorKey, len(keys), false)]
		return []config.ModelRef{base}
	case storage.KeyStrategyRandom:
		base.APIKey = keys[rand.Intn(len(keys))]
		return []config.ModelRef{base}
	default:
		base.APIKey = keys[0]
		return []config.ModelRef{base}
	}
}

func (s *Scheduler) ExpandKeys(candidates []config.ModelRef) []config.ModelRef {
	multi := false
	for i := range candidates {
		if len(candidates[i].APIKeys) > 1 {
			multi = true
			break
		}
	}
	if !multi {
		return candidates
	}
	expanded := make([]config.ModelRef, 0, len(candidates))
	for _, candidate := range candidates {
		clone := candidate
		clone.APIKeys = nil
		if len(candidate.APIKeys) == 0 {
			expanded = append(expanded, clone)
			continue
		}
		expanded = append(expanded, s.expandKeysForCandidate(clone, candidate.APIKeys, candidate.SourceID)...)
	}
	return expanded
}

// MaxAttempts 计算一次请求最多尝试多少个候选模型。
// 语义：MaxRetries 表示首次失败之后**额外**的重试次数，因此总尝试数
// = MaxRetries + 1，但不超过候选模型数量（每个候选最多用一次）。
// MaxRetries<0 视为 0。
func MaxAttempts(maxRetries, candidateCount int) int {
	if candidateCount <= 0 {
		return 0
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	if maxRetries >= candidateCount {
		return candidateCount
	}
	return maxRetries + 1
}
