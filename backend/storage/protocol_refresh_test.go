package storage

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/elysia-api/backend/protocol"
)

func TestDSL2ConflictingArchiveKeepsOriginalDraft(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "migration.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	plan := protocolUpgradeFixture(t, store)
	target := plan.Revisions[0].Draft
	var legacy protocol.ProtocolPackage
	if err := target.Definition.Decode(&legacy); err != nil {
		t.Fatal(err)
	}
	legacy.SchemaVersion, legacy.Mapping.DSLVersion = 4, 2
	source, err := protocol.EncodeValue(legacy)
	if err != nil {
		t.Fatal(err)
	}
	original := target
	original.Hash, original.Definition = "draft-before-migration", source
	if _, err := store.SaveProtocolDraft(ctx, original, ""); err != nil {
		t.Fatal(err)
	}
	target.LegacyDefinition = source
	target.Migration = &protocol.PackageMigration{SourceDigest: fmt.Sprintf("%x", sha256.Sum256(source.Bytes())), TargetDigest: fmt.Sprintf("%x", sha256.Sum256(target.Definition.Bytes()))}
	archiveID := target.ProtocolID + "~dsl2~draft~" + target.Migration.SourceDigest
	if _, err := store.db.ExecContext(ctx, `INSERT INTO protocol_history(id,protocol_id,content_hash,definition,reason,is_draft,created_at,archived_at)
		VALUES(?,?,?,?,'dsl3_migrated',1,?,?)`, archiveID, target.ProtocolID, target.Migration.SourceDigest, target.Definition.JSONString(), nowString(), nowString()); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckDSL2Archive(ctx, target.ProtocolID, target.Migration.SourceDigest, source, true); !errors.Is(err, ErrCorruptProtocolRecord) {
		t.Fatalf("conflicting archive escaped preflight: %v", err)
	}
	if _, err := store.SaveProtocolDraft(ctx, target, original.Hash); !errors.Is(err, ErrCorruptProtocolRecord) {
		t.Fatalf("migration accepted an unrelated rollback point: %v", err)
	}
	persisted, err := store.ReadProtocolDraft(ctx, original.ProtocolID)
	if err != nil || persisted.Definition != source || persisted.Hash != original.Hash {
		t.Fatalf("rejected migration changed the legacy draft: %+v (%v)", persisted, err)
	}
	archive, err := store.ReadProtocolHistory(ctx, archiveID)
	if err != nil || archive.Definition != target.Definition {
		t.Fatalf("rejected migration touched existing history: %+v (%v)", archive, err)
	}
}

func TestRuntimeRefreshRejectsStaleGraphAndRollsBackWrites(t *testing.T) {
	for _, failure := range []string{"stale", "transaction"} {
		t.Run(failure, func(t *testing.T) {
			store, err := Open(filepath.Join(t.TempDir(), "refresh.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			plan := protocolUpgradeFixture(t, store)
			if failure == "stale" {
				if err := store.UpsertSource(t.Context(), ModelSource{ID: "concurrent", Name: "operator edit", BaseURL: "https://example.test", Platform: "custom:text-alpha"}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := store.db.Exec(`CREATE TRIGGER reject_refresh BEFORE INSERT ON protocol_bindings BEGIN SELECT RAISE(ABORT,'injected refresh failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			err = store.RefreshProtocolRuntime(t.Context(), plan)
			if err == nil || (failure == "stale" && !errors.Is(err, protocol.ErrRevisionConflict)) {
				t.Fatal("invalid refresh accepted", err)
			}
			for _, table := range []string{"protocol_drafts", "protocol_revisions", "protocol_verification_reports", "protocol_activations", "protocol_bindings"} {
				var count int
				if err := store.db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
					t.Fatalf("partial refresh in %s: %d %v", table, count, err)
				}
			}
			var receipts int
			if err := store.db.QueryRow(`SELECT count(*) FROM settings WHERE key='protocol_runtime_refresh'`).Scan(&receipts); err != nil || receipts != 0 {
				t.Fatal("failed refresh left a success receipt", err)
			}
		})
	}
}

func protocolUpgradeFixture(t *testing.T, store *Store) ProtocolUpgrade {
	t.Helper()
	compiler, err := protocol.NewCompiler(protocol.DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	compiled, issues := compiler.Compile(revisionFixture(t, "current"))
	if err := protocol.IssuesError(issues); err != nil {
		t.Fatal(err)
	}
	document, _ := compiled.Package()
	value, err := protocol.EncodeValue(document)
	if err != nil {
		t.Fatal(err)
	}
	report := protocol.Verify(t.Context(), compiled)
	if !report.Passed {
		t.Fatal(report.Issues)
	}
	baseline, err := store.ProtocolUpgradeBaseline(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	return ProtocolUpgrade{Baseline: baseline, Revisions: []ProtocolUpgradeRevision{{Revision: protocol.Revision{ProtocolID: "text-alpha", Hash: compiled.Hash(), Definition: value, CreatedAt: now}, Draft: protocol.Draft{ProtocolID: "text-alpha", Hash: compiled.Hash(), Definition: value, UpdatedAt: now}, Report: report}}, Bindings: []ProtocolBinding{{Kind: "source", SourceID: "source", Binding: protocol.Binding{ProtocolID: "text-alpha", RevisionHash: compiled.Hash(), Capabilities: protocol.CapabilitySet{protocol.TextCapability: true}, Transports: []protocol.Transport{protocol.HTTPJSON}}}}}
}
