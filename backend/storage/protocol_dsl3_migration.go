package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/elysia-api/backend/protocol"
)

func (s *Store) LegacyProtocolCompilerVersions(ctx context.Context, id, hash string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT compiler_version FROM protocol_verification_reports
		WHERE protocol_id=? AND revision_hash=? AND kind=? ORDER BY compiler_version`, id, hash, protocol.OfflineVerification)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var versions []string
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, rows.Err()
}

func (s *Store) ActivateMigratedProtocol(ctx context.Context, source, target protocol.Revision, receipt protocol.PackageMigration, report protocol.VerificationReport, expected string) (protocol.Activation, error) {
	if protocol.IsPresetProtocolID(target.ProtocolID) || source.ProtocolID != target.ProtocolID || source.Hash == target.Hash ||
		!receipt.Verifies(source.Definition, target.Definition) || !report.Passed || report.Kind != protocol.OfflineVerification ||
		report.CompilerVersion != protocol.CompilerVersion || report.DefinitionHash != target.Hash ||
		report.SamplesHash == "" || len(report.Checks) == 0 || protocol.IssuesError(report.Issues) != nil {
		return protocol.Activation{}, fmt.Errorf("invalid migrated rollback evidence")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return protocol.Activation{}, err
	}
	defer tx.Rollback()
	old, err := scanProtocolRevision(tx.QueryRowContext(ctx, `SELECT protocol_id,content_hash,definition,created_at FROM protocol_revisions WHERE protocol_id=? AND content_hash=?`, source.ProtocolID, source.Hash))
	if err != nil {
		return protocol.Activation{}, err
	}
	if old.Definition != source.Definition {
		return protocol.Activation{}, protocol.ErrRevisionConflict
	}
	if err := archiveDSL2(ctx, tx, old.ProtocolID+"~dsl2~"+old.Hash, old.ProtocolID, old.Hash, old.Definition, old.CreatedAt, false); err != nil {
		return protocol.Activation{}, err
	}
	if err := saveProtocolRevision(ctx, tx, target); err != nil {
		return protocol.Activation{}, err
	}
	if err := checkMigratedProtocolTarget(ctx, tx, target); err != nil {
		return protocol.Activation{}, err
	}
	if err := saveProtocolReport(ctx, tx, target.ProtocolID, target.Hash, report); err != nil {
		return protocol.Activation{}, err
	}
	activation, err := setProtocolActivation(ctx, tx, target.ProtocolID, target.Hash, expected)
	if err != nil {
		return protocol.Activation{}, err
	}
	if err := tx.Commit(); err != nil {
		return protocol.Activation{}, err
	}
	return activation, nil
}

func checkMigratedProtocolTarget(ctx context.Context, tx *sql.Tx, target protocol.Revision) error {
	var persisted string
	if err := tx.QueryRowContext(ctx, `SELECT definition FROM protocol_revisions WHERE protocol_id=? AND content_hash=?`, target.ProtocolID, target.Hash).Scan(&persisted); err != nil {
		return err
	}
	if persisted != target.Definition.JSONString() {
		return fmt.Errorf("%w: protocol %s persisted revision does not match the migration target digest", ErrCorruptProtocolRecord, target.ProtocolID)
	}
	return nil
}

// ListLegacyProtocolDrafts selects only editable schema 4 packages; corrupt or
// current drafts cannot prevent unrelated protocols from being published.
func (s *Store) ListLegacyProtocolDrafts(ctx context.Context) ([]protocol.Draft, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT protocol_id,content_hash,definition,updated_at FROM protocol_drafts
		WHERE CASE WHEN json_valid(definition) THEN json_extract(definition,'$.schemaVersion')=4 ELSE 0 END
		ORDER BY protocol_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var drafts []protocol.Draft
	for rows.Next() {
		draft, err := scanProtocolDraft(rows)
		if err != nil {
			return nil, err
		}
		drafts = append(drafts, draft)
	}
	return drafts, rows.Err()
}

// ListMigratedProtocolIDs returns the protocols whose DSL 2 original the schema
// 5 migration archived, so the panel can mark them without replaying history.
func (s *Store) ListMigratedProtocolIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT protocol_id FROM protocol_history WHERE reason='dsl3_migrated' ORDER BY protocol_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func archiveMigratedRevision(ctx context.Context, tx *sql.Tx, entry ProtocolUpgradeRevision) error {
	previous := entry.Migration.PreviousHash
	revision, err := scanProtocolRevision(tx.QueryRowContext(ctx, `SELECT r.protocol_id,r.content_hash,r.definition,r.created_at
		FROM protocol_revisions r JOIN protocol_activations a ON a.protocol_id=r.protocol_id AND a.revision_hash=r.content_hash
		WHERE r.protocol_id=? AND r.content_hash=?`, entry.Revision.ProtocolID, previous))
	if err != nil {
		return err
	}
	if !entry.Migration.Receipt.Verifies(revision.Definition, entry.Revision.Definition) {
		return fmt.Errorf("protocol %s migration digest mismatch", revision.ProtocolID)
	}
	return archiveDSL2(ctx, tx, revision.ProtocolID+"~dsl2~"+previous, revision.ProtocolID, previous, revision.Definition, revision.CreatedAt, false)
}

func archiveMigratedDraft(ctx context.Context, tx *sql.Tx, draft protocol.Draft, originalTime time.Time) error {
	if draft.Migration == nil || !draft.Migration.Verifies(draft.LegacyDefinition, draft.Definition) {
		return fmt.Errorf("protocol %s draft migration digest mismatch", draft.ProtocolID)
	}
	digest := draft.Migration.SourceDigest
	return archiveDSL2(ctx, tx, draft.ProtocolID+"~dsl2~draft~"+digest, draft.ProtocolID, digest, draft.LegacyDefinition, originalTime, true)
}

func archiveDSL2(ctx context.Context, tx *sql.Tx, archiveID, protocolID, hash string, source protocol.Value, createdAt time.Time, isDraft bool) error {
	raw := source.JSONString()
	result, err := tx.ExecContext(ctx, `INSERT INTO protocol_history(id,protocol_id,content_hash,definition,reason,is_draft,created_at,archived_at)
		VALUES(?,?,?,?,'dsl3_migrated',?,?,?) ON CONFLICT(id) DO NOTHING`, archiveID, protocolID, hash,
		raw, isDraft, createdAt.UTC().Format(time.RFC3339Nano), nowString())
	if err != nil {
		return err
	}
	if written, err := result.RowsAffected(); err != nil || written != 0 {
		return err
	}
	return checkDSL2Archive(ctx, tx, archiveID, protocolID, hash, raw, isDraft)
}

func (s *Store) CheckDSL2Archive(ctx context.Context, protocolID, hash string, source protocol.Value, isDraft bool) error {
	archiveID := protocolID + "~dsl2~" + hash
	if isDraft {
		archiveID = protocolID + "~dsl2~draft~" + hash
	}
	err := checkDSL2Archive(ctx, s.db, archiveID, protocolID, hash, source.JSONString(), isDraft)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

type protocolArchiveReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func checkDSL2Archive(ctx context.Context, reader protocolArchiveReader, archiveID, protocolID, hash, raw string, isDraft bool) error {
	var match bool
	err := reader.QueryRowContext(ctx, `SELECT protocol_id=? AND content_hash=? AND definition=? AND is_draft=? AND reason='dsl3_migrated'
		FROM protocol_history WHERE id=?`, protocolID, hash, raw, isDraft, archiveID).Scan(&match)
	if err != nil {
		return err
	}
	if !match {
		return fmt.Errorf("%w: protocol %s legacy archive does not match the original package", ErrCorruptProtocolRecord, protocolID)
	}
	return nil
}

func updateMigratedDraft(ctx context.Context, tx *sql.Tx, entry ProtocolDraftMigration) error {
	current, err := scanProtocolDraft(tx.QueryRowContext(ctx, `SELECT protocol_id,content_hash,definition,updated_at FROM protocol_drafts WHERE protocol_id=?`, entry.Draft.ProtocolID))
	if err != nil {
		return err
	}
	if current.Hash != entry.PreviousHash || current.Definition != entry.Draft.LegacyDefinition {
		return protocol.ErrRevisionConflict
	}
	if err := archiveMigratedDraft(ctx, tx, entry.Draft, current.UpdatedAt); err != nil {
		return err
	}
	_, err = saveProtocolDraft(ctx, tx, entry.Draft, entry.PreviousHash)
	return err
}
