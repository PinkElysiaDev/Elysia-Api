package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elysia-api/backend/protocol"
	"github.com/elysia-api/backend/storage"
)

const legacyCompilerVersion = "2.0.0-dev.173"

// seedLegacyRevision stores an active revision the way the schema 4 engine did:
// a content-addressed revision, its offline report and the active pointer.
func seedLegacyRevision(t *testing.T, s *Server, document protocol.ProtocolPackage) string {
	t.Helper()
	document.SchemaVersion, document.Mapping.DSLVersion = 4, 2
	raw := mustEncodedProtocolValue(t, document)
	// The legacy hash covers the compiler version and the canonical package bytes.
	sum := sha256.Sum256([]byte(`{"compilerVersion":"` + legacyCompilerVersion + `","package":` + raw.JSONString() + `}`))
	hash := hex.EncodeToString(sum[:])
	id, now := document.Spec.ID, time.Now().UTC()
	if err := s.store.SaveProtocolRevision(t.Context(), protocol.Revision{ProtocolID: id, Hash: hash, Definition: raw, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	report := protocol.VerificationReport{DefinitionHash: hash, CompilerVersion: legacyCompilerVersion, Kind: protocol.OfflineVerification, VerifiedAt: now, Passed: true}
	if err := s.store.SaveProtocolReport(t.Context(), id, hash, report); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.SetProtocolActivation(t.Context(), id, hash, ""); err != nil {
		t.Fatal(err)
	}
	return hash
}

func activeRevisionHash(t *testing.T, s *Server, id string) string {
	t.Helper()
	activations, err := s.store.ListProtocolActivations(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, activation := range activations {
		if activation.ProtocolID == id {
			return activation.RevisionHash
		}
	}
	return ""
}

// A database written by the schema 4 engine starts on the schema 5 engine: the
// active revision is migrated and archived, its binding re-points, and a
// revision whose migrated form fails verification is isolated.
func TestStartupMigratesLegacyCustomProtocol(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	migrated := loadGatewayFixture(t, "text-alpha")
	legacyHash := seedLegacyRevision(t, s, migrated)
	broken := loadGatewayFixture(t, "text-beta")
	broken.Mapping.Samples[0].Expected = mustProtocolValue(t, `{"unexpected":true}`)
	seedLegacyRevision(t, s, broken)
	source := storage.ModelSource{ID: "legacy-source", Name: "legacy-source", BaseURL: "http://127.0.0.1:9", Platform: "custom:text-alpha", Enabled: true}
	if err := s.store.UpsertSource(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ReplaceSourceModels(t.Context(), source, []storage.Model{{ID: "legacy-model", Name: "legacy-model", Available: true, Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	binding := storage.ProtocolBinding{Kind: "source", SourceID: source.ID, Binding: protocol.Binding{ProtocolID: "text-alpha", RevisionHash: legacyHash, Capabilities: migrated.Mapping.Capabilities, Transports: []protocol.Transport{protocol.HTTPJSON}}}
	if err := s.store.SaveProtocolBinding(t.Context(), binding); err != nil {
		t.Fatal(err)
	}

	if err := s.initializeProtocolRuntime(t.Context()); err != nil {
		t.Fatal(err)
	}
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	compiled, published := service.Pin("text-alpha")
	if !published || compiled.Hash() == legacyHash || compiledPackage(compiled).SchemaVersion != protocol.ProtocolPackageSchemaVersion {
		t.Fatalf("legacy revision was not migrated: published=%v hash=%s", published, compiled.Hash())
	}
	if hash := activeRevisionHash(t, s, "text-alpha"); hash != compiled.Hash() {
		t.Fatalf("active revision = %s, want the migrated %s", hash, compiled.Hash())
	}
	history, err := s.store.ListProtocolHistory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var archived bool
	for _, entry := range history {
		if entry.ID == "text-alpha~dsl2~"+legacyHash {
			archived = entry.Reason == "dsl3_migrated" && !entry.Definition.IsZero()
		}
	}
	if !archived {
		t.Fatalf("DSL 2 original was not archived: %+v", history)
	}
	bindings, err := s.store.ListProtocolBindings(t.Context())
	if err != nil || len(bindings) != 1 || bindings[0].Binding.RevisionHash != compiled.Hash() || len(bindings[0].Combinations) == 0 {
		t.Fatalf("binding was not re-pointed: %v %+v", err, bindings)
	}
	for _, report := range bindings[0].Combinations {
		if report.CompilerVersion != protocol.CompilerVersion {
			t.Fatalf("binding kept stale evidence from %s", report.CompilerVersion)
		}
	}
	if failures := service.View().Failures(); len(failures) != 1 || failures["text-beta"] == "" {
		t.Fatalf("unverifiable legacy revision was not isolated: %v", failures)
	}
	if !s.protocolRuntimeReady.Load() || s.protocolStartupFailure.Load() != nil {
		t.Fatalf("runtime did not start: ready=%v failure=%v", s.protocolRuntimeReady.Load(), s.protocolStartupFailure.Load())
	}
	if ids, err := s.store.ListMigratedProtocolIDs(t.Context()); err != nil || !reflect.DeepEqual(ids, []string{"text-alpha"}) {
		t.Fatalf("migrated protocols = %v %v", ids, err)
	}

	c, rec := adminProtocolContext(http.MethodGet, "/api/admin/protocols", "")
	s.adminProtocolDrafts(t.Context(), c)
	flushTestResponse(c)
	if listed := decodeAdminData(t, rec)["migrated"]; !reflect.DeepEqual(listed, []any{"text-alpha"}) {
		t.Fatalf("listing migrated = %#v", listed)
	}
	c, rec = adminProtocolContext(http.MethodGet, "/api/admin/protocols/text-alpha/revisions", "")
	addTestParam(c, "id", "text-alpha")
	s.adminProtocolRevisions(t.Context(), c)
	flushTestResponse(c)
	var compiler string
	for _, item := range decodeAdminData(t, rec)["items"].([]any) {
		if revision := item.(map[string]any); revision["hash"] == compiled.Hash() {
			compiler = revision["compilerVersion"].(string)
		}
	}
	if compiler != protocol.CompilerVersion {
		t.Fatalf("migrated revision reports compiler %q", compiler)
	}
}

// Rolling back to a retained schema 4 revision migrates and re-verifies it, then
// replaces the newer active revision.
func TestRollbackMigratesLegacyRevision(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	document := loadGatewayFixture(t, "text-alpha")
	legacyHash := seedLegacyRevision(t, s, document)
	if err := s.initializeProtocolRuntime(t.Context()); err != nil {
		t.Fatal(err)
	}
	service, err := s.protocolService()
	if err != nil {
		t.Fatal(err)
	}
	migrated, _ := service.Pin("text-alpha")
	document.Spec.Name = "text-alpha renamed"
	current, err := service.ReadDraft(t.Context(), "text-alpha")
	if err != nil {
		t.Fatal(err)
	}
	draft, issues, err := service.SaveDraft(t.Context(), "text-alpha", mustEncodedProtocolValue(t, document).Bytes(), current.Hash)
	if err != nil || protocol.IssuesError(issues) != nil {
		t.Fatalf("draft: %v %v", err, issues)
	}
	revision, report, err := service.VerifyDraft(t.Context(), "text-alpha", draft.Hash)
	if err != nil || !report.Passed {
		t.Fatalf("verify: %v %+v", err, report.Issues)
	}
	if _, err := service.Activate(t.Context(), "text-alpha", revision.Hash, migrated.Hash()); err != nil {
		t.Fatal(err)
	}

	activation, err := service.Rollback(t.Context(), "text-alpha", legacyHash, revision.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if activation.RevisionHash != migrated.Hash() || activeRevisionHash(t, s, "text-alpha") != migrated.Hash() {
		t.Fatalf("rollback activated %s, want the migrated %s (stored %s)", activation.RevisionHash, migrated.Hash(), activeRevisionHash(t, s, "text-alpha"))
	}
	if pinned, _ := service.Pin("text-alpha"); pinned.Hash() != migrated.Hash() {
		t.Fatalf("published revision = %s, want %s", pinned.Hash(), migrated.Hash())
	}
}

func TestManualProtocolReloadZeroDowntime(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	if err := s.initializeProtocolRuntime(t.Context()); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var notReadyCount atomic.Int64
	var probes atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			probes.Add(1)
			if !s.protocolRuntimeReady.Load() || s.protocolRuntimeError() != nil {
				notReadyCount.Add(1)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	for range 2 {
		c, rec := adminProtocolContext(http.MethodPost, "/api/admin/protocols/reload", "")
		s.adminProtocolReload(t.Context(), c)
		flushTestResponse(c)
		if rec.Code != http.StatusOK {
			close(stop)
			wg.Wait()
			t.Fatalf("adminProtocolReload status = %d: %s", rec.Code, rec.Body.String())
		}
		if err := s.reloadProtocolRuntime(t.Context()); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("reloadProtocolRuntime: %v", err)
		}
	}
	close(stop)
	wg.Wait()

	if probes.Load() == 0 {
		t.Fatal("background readiness probe did not run")
	}
	if drops := notReadyCount.Load(); drops > 0 {
		t.Fatalf("runtime became unready %d times out of %d probes during live reload", drops, probes.Load())
	}

	// A canceled manual reload while already ready must preserve the existing
	// ready view rather than flipping traffic to 503.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.reloadProtocolRuntime(canceled); err == nil {
		t.Fatal("expected canceled reload to return error")
	}
	if !s.protocolRuntimeReady.Load() || s.protocolRuntimeError() != nil {
		t.Fatalf("failed reload took healthy runtime offline: ready=%v err=%v", s.protocolRuntimeReady.Load(), s.protocolRuntimeError())
	}
}
