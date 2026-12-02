package storage

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/elysia-api/backend/protocol"
)

func TestConversionRevisionCASAndSnapshot(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "conversion.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	policy := protocol.ConversionPolicy{SchemaVersion: protocol.ConversionPolicySchemaVersion, ID: "policy", Name: "policy", Rules: []protocol.ConversionRule{}}
	draft, err := s.SaveConversionDraft(t.Context(), policy, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SaveConversionDraft(t.Context(), policy, ""); !errors.Is(err, protocol.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = s.SaveConversionRevision(t.Context(), draft); err != nil {
		t.Fatal(err)
	}
	_, bindings, generation, err := s.ConversionSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ActivateConversion(t.Context(), policy.ID, draft.Hash, "", protocol.ConversionMatch{}, bindings, bindings, generation); err != nil {
		t.Fatal(err)
	}
	policies, _, next, err := s.ConversionSnapshot(t.Context())
	if err != nil || len(policies) != 1 || next <= generation {
		t.Fatal(policies, next, err)
	}
	if err = s.ActivateConversion(t.Context(), policy.ID, draft.Hash, draft.Hash, protocol.ConversionMatch{}, bindings, bindings, generation); !errors.Is(err, protocol.ErrRevisionConflict) {
		t.Fatal("stale global generation accepted", err)
	}
	b := ProtocolBinding{Kind: "source", SourceID: "s", Unbound: true}
	if err = s.SaveProtocolBinding(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	if err = s.ActivateConversion(t.Context(), policy.ID, draft.Hash, draft.Hash, protocol.ConversionMatch{}, bindings, bindings, next); !errors.Is(err, protocol.ErrRevisionConflict) {
		t.Fatal("concurrent binding edit accepted", err)
	}
	// A malformed draft remains editable and never changes the active revision.
	policy.Mode = "unfinished"
	if _, err = s.SaveConversionDraft(t.Context(), policy, draft.Hash); err != nil {
		t.Fatal(err)
	}
	policies, _, _, err = s.ConversionSnapshot(t.Context())
	if err != nil || policies[0].Hash != draft.Hash || policies[0].Policy.Mode == "unfinished" {
		t.Fatal(policies, err)
	}
}

func TestContinuationQuotaExpiryAndSessionIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "continuations.db")
	key := []byte(strings.Repeat("k", 32))
	s, err := OpenWithKey(path, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	limits := protocol.ContinuationSettings{RetentionSeconds: 60, TurnsPerSession: 2, MaxBytes: 180, RecordBytes: 4096}
	codec, _ := protocol.NewContinuationCodec(key)
	_ = codec // Store accepts sealed envelopes; codec authenticity is checked on restore.
	for _, id := range []string{"one", "two", "three"} {
		r := StoredContinuation{ID: id, Owner: "owner", Session: "session", ScopeKey: "scope", Parent: id, Digest: "digest", Ciphertext: protocol.ContinuationPrefix + strings.Repeat("x", 50), ExpiresAt: time.Now().Unix() + 60}
		if err = s.SaveContinuation(t.Context(), r, limits); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := s.ContinuationStats(t.Context())
	if err != nil || stats["records"] != 2 || stats["bytes"] > limits.MaxBytes {
		t.Fatal(stats, err)
	}
	match := StoredContinuation{Owner: "owner", Session: "session", ScopeKey: "scope", Parent: "three", Digest: "digest"}
	found, err := s.FindContinuation(t.Context(), match)
	if err != nil || len(found) != 1 {
		t.Fatal(found, err)
	}
	match.Owner = "another"
	found, err = s.FindContinuation(t.Context(), match)
	if err != nil || len(found) != 0 {
		t.Fatal(found, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenWithKey(path, key)
	if err != nil {
		t.Fatal(err)
	}
	stats, err = s.ContinuationStats(t.Context())
	if err != nil || stats["records"] != 2 || stats["hits"] != 1 || stats["misses"] != 1 {
		t.Fatal(stats, err)
	}
	if err = s.ClearContinuations(t.Context(), ""); err == nil {
		t.Fatal("unscoped deletion accepted")
	}
	if err = s.ClearContinuations(t.Context(), "session"); err != nil {
		t.Fatal(err)
	}
	stats, err = s.ContinuationStats(t.Context())
	if err != nil || stats["records"] != 0 || stats["bytes"] != 0 {
		t.Fatal(stats, err)
	}
}

// 删除模型、模型组与清扫缺席模型时一并删除它们的协议绑定；孤儿绑定会在
// 每次启动时被重新核验。
func TestRemovingModelsAndGroupsRemovesTheirBindings(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "bindings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	source := ModelSource{ID: "s1", Name: "src", Enabled: true}
	if err := s.UpsertSource(ctx, source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SyncManualSourceModels(ctx, source, []Model{{ID: "fetched", SourceID: "s1", Name: "fetched", Enabled: true}, {ID: "manual", SourceID: "s1", Name: "manual", Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateGroup(ctx, ModelGroup{ID: "g1", Name: "group-one"}); err != nil {
		t.Fatal(err)
	}
	for _, binding := range []ProtocolBinding{
		{Kind: "model", SourceID: "s1", ModelID: "fetched"},
		{Kind: "model", SourceID: "s1", ModelID: "manual"},
		{Kind: "group", GroupID: "g1"},
		{Kind: "source", SourceID: "s1"},
	} {
		if err := s.SaveProtocolBinding(ctx, binding); err != nil {
			t.Fatal(err)
		}
	}
	remaining := func() map[BindingKey]bool {
		t.Helper()
		bindings, err := s.ListProtocolBindings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		left := map[BindingKey]bool{}
		for _, binding := range bindings {
			left[binding.Key()] = true
		}
		return left
	}
	assertLeft := func(want map[BindingKey]bool) {
		t.Helper()
		if left := remaining(); len(left) != len(want) {
			t.Fatalf("bindings left %v, want %v", left, want)
		}
		for key := range want {
			if !remaining()[key] {
				t.Fatalf("binding %v removed, want kept: %v", key, remaining())
			}
		}
	}
	sourceBinding := BindingKey{Kind: "source", SourceID: "s1"}
	manual, group := BindingKey{Kind: "model", SourceID: "s1", ModelID: "manual"}, BindingKey{Kind: "group", GroupID: "g1"}

	if removed, err := s.DeleteModel(ctx, "fetched", "s1"); err != nil || !removed {
		t.Fatalf("DeleteModel = %v, %v", removed, err)
	}
	assertLeft(map[BindingKey]bool{manual: true, group: true, sourceBinding: true})

	// 上游与手动清单里都不再出现的模型会被清扫。
	if _, err := s.SyncManualSourceModels(ctx, source, nil); err != nil {
		t.Fatal(err)
	}
	assertLeft(map[BindingKey]bool{group: true, sourceBinding: true})

	if _, err := s.DeleteGroup(ctx, "g1"); err != nil {
		t.Fatal(err)
	}
	assertLeft(map[BindingKey]bool{sourceBinding: true})

	if err := s.DeleteSource(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	assertLeft(map[BindingKey]bool{})
}

// 续接查找的命中统计在内存里累计，读取时并入；关库时落盘。
func TestContinuationLookupTotalsFlushOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "totals.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	lookup := StoredContinuation{Owner: "o", Session: "s", ScopeKey: "k", Parent: "p", Digest: "d", Ordinal: 1}
	for range 3 {
		if _, err := s.FindContinuation(t.Context(), lookup); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := s.ContinuationStats(t.Context())
	if err != nil || stats["misses"] != 3 {
		t.Fatalf("pending misses not counted: %v, %v", stats, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stats, err = s.ContinuationStats(t.Context())
	if err != nil || stats["misses"] != 3 {
		t.Fatalf("misses not flushed on close: %v, %v", stats, err)
	}
}
