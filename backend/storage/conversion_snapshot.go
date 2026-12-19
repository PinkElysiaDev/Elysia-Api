package storage

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/protocol"
)

// ConversionRevisionKey keeps immutable revisions separate from the active
// selection of a policy ID. Bindings may continue to pin any verified revision.
type ConversionRevisionKey struct {
	ID, Hash string
}

// Key identifies a policy revision without its mutable activation metadata.
func (record ConversionPolicyRecord) Key() ConversionRevisionKey {
	return ConversionRevisionKey{record.ID, record.Hash}
}

// ConversionSnapshot reads policies and their derived binding evidence in one
// SQLite snapshot. Already running requests retain their own immutable values.
func (s *Store) ConversionSnapshot(ctx context.Context) ([]ConversionPolicyRecord, []ProtocolBinding, int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, 0, err
	}
	defer tx.Rollback()
	var generation int64
	if err = tx.QueryRowContext(ctx, "SELECT generation FROM conversion_generation WHERE id=1").Scan(&generation); err != nil {
		return nil, nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT binding FROM protocol_bindings ORDER BY binding_key")
	if err != nil {
		return nil, nil, 0, err
	}
	bindings := []ProtocolBinding{}
	for rows.Next() {
		var raw string
		var b ProtocolBinding
		if err = rows.Scan(&raw); err == nil {
			err = sonic.ConfigStd.Unmarshal([]byte(raw), &b)
		}
		if err != nil {
			rows.Close()
			return nil, nil, 0, err
		}
		b.ProtocolID = b.effectiveSourceProtocolID()
		bindings = append(bindings, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, 0, err
	}
	rows, err = tx.QueryContext(ctx, "SELECT r.id,r.hash,r.document,a.hash,a.selector FROM conversion_policy_activations a JOIN conversion_policy_revisions r ON r.id=a.id AND r.hash=a.hash ORDER BY r.id")
	if err != nil {
		return nil, nil, 0, err
	}
	policies := []ConversionPolicyRecord{}
	loaded := map[ConversionRevisionKey]bool{}
	for rows.Next() {
		var r ConversionPolicyRecord
		var raw, selector string
		if err = rows.Scan(&r.ID, &r.Hash, &raw, &r.ActiveHash, &selector); err == nil {
			err = sonic.ConfigStd.Unmarshal([]byte(raw), &r.Policy)
		}
		if err == nil {
			err = sonic.ConfigStd.Unmarshal([]byte(selector), &r.Selector)
		}
		if err != nil {
			rows.Close()
			return nil, nil, 0, err
		}
		policies = append(policies, r)
		loaded[r.Key()] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, 0, err
	}
	// Explicit pins refer to immutable verified revisions, independently of which
	// revision is currently selected by the pair-wide activation.
	for _, b := range bindings {
		if b.Conversion == nil || b.Conversion.PolicyID == "" {
			continue
		}
		selection := b.Conversion
		if loaded[ConversionRevisionKey{selection.PolicyID, selection.RevisionHash}] {
			continue
		}
		var r ConversionPolicyRecord
		r.ID, r.Hash = selection.PolicyID, selection.RevisionHash
		var raw string
		if err = tx.QueryRowContext(ctx, "SELECT document,compiler_version FROM conversion_policy_revisions WHERE id=? AND hash=?", r.ID, r.Hash).Scan(&raw, &r.CompilerVersion); err != nil {
			return nil, nil, 0, fmt.Errorf("conversion revision %s unavailable: %w", r.ID, err)
		}
		if err = sonic.ConfigStd.Unmarshal([]byte(raw), &r.Policy); err != nil {
			return nil, nil, 0, err
		}
		policies = append(policies, r)
		loaded[r.Key()] = true
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, 0, err
	}
	// The snapshot generation is committed; keep the cache at least this fresh
	// so a caller pinning this snapshot can compare against the cached value.
	s.publishConversionGeneration(generation)
	return policies, bindings, generation, nil
}

// ConversionGeneration identifies the committed policy/binding snapshot. Readers
// may reuse a previously decoded snapshot until this transaction generation changes.
func (s *Store) ConversionGeneration(ctx context.Context) (int64, error) {
	var generation int64
	err := s.db.QueryRowContext(ctx, "SELECT generation FROM conversion_generation WHERE id=1").Scan(&generation)
	return generation, err
}

// loadConversionGeneration seeds the cached generation from the committed row.
// It runs after init, so the conversion_generation table always exists here.
func (s *Store) loadConversionGeneration(ctx context.Context) error {
	var generation int64
	if err := s.db.QueryRowContext(ctx, "SELECT generation FROM conversion_generation WHERE id=1").Scan(&generation); err != nil {
		return err
	}
	s.generation.Store(generation)
	return nil
}

func checkConversionGeneration(ctx context.Context, tx *sql.Tx, expected []int64) error {
	if len(expected) == 0 {
		return nil
	}
	var actual int64
	if err := tx.QueryRowContext(ctx, "SELECT generation FROM conversion_generation WHERE id=1").Scan(&actual); err != nil {
		return err
	}
	if actual != expected[0] {
		return protocol.ErrRevisionConflict
	}
	return nil
}
