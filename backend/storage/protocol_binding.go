package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/bytedance/sonic"
	"github.com/elysia-api/backend/protocol"
)

// ProtocolBinding stores model/source contracts separately from discovered
// model metadata, so a catalog refresh cannot overwrite an operator's binding.
type ProtocolBinding struct {
	Conversion *protocol.ConversionSelection `json:"conversion,omitempty"`
	// Unbound is an explicit operator decision, not an absent inherited binding.
	Unbound      bool                         `json:"unbound,omitempty"`
	Kind         string                       `json:"kind"`
	SourceID     string                       `json:"sourceId"`
	ModelID      string                       `json:"modelId"`
	GroupID      string                       `json:"groupId"`
	ProtocolID   string                       `json:"protocolId,omitempty"`
	Binding      protocol.Binding             `json:"binding"`
	Combinations []protocol.CombinationReport `json:"combinations,omitempty"`
}

// BindingKey identifies a contract; source contracts include ProtocolID so one
// source can hold an independent verified binding per enabled protocol.
type BindingKey struct {
	Kind, SourceID, ModelID, GroupID, ProtocolID string
}

func (binding ProtocolBinding) effectiveSourceProtocolID() string {
	if binding.Kind != "source" || binding.Unbound {
		return ""
	}
	if binding.ProtocolID != "" {
		return binding.ProtocolID
	}
	return binding.Binding.ProtocolID
}

// Key returns the same identity used for persistence and inheritance.
func (binding ProtocolBinding) Key() BindingKey {
	return BindingKey{
		Kind:       binding.Kind,
		SourceID:   binding.SourceID,
		ModelID:    binding.ModelID,
		GroupID:    binding.GroupID,
		ProtocolID: binding.effectiveSourceProtocolID(),
	}
}

// Affects includes model contracts which inherit a changed source policy.
func (key BindingKey) Affects(other BindingKey) bool {
	return key == other || (key.Kind == "source" && other.Kind == "model" && key.SourceID == other.SourceID)
}

func (binding ProtocolBinding) key() (string, error) {
	switch binding.Kind {
	case "source":
		if binding.SourceID == "" || binding.ModelID != "" || binding.GroupID != "" {
			return "", fmt.Errorf("source binding requires only sourceId")
		}
		if protoID := binding.effectiveSourceProtocolID(); protoID != "" {
			key, err := sonic.ConfigStd.Marshal([]string{binding.Kind, binding.SourceID, "", "", protoID})
			return string(key), err
		}
	case "model":
		if binding.SourceID == "" || binding.ModelID == "" || binding.GroupID != "" {
			return "", fmt.Errorf("model binding requires sourceId and modelId")
		}
	case "group":
		if binding.GroupID == "" || binding.SourceID != "" || binding.ModelID != "" {
			return "", fmt.Errorf("group binding requires only groupId")
		}
	default:
		return "", fmt.Errorf("unknown protocol binding kind")
	}
	key, err := sonic.ConfigStd.Marshal([]string{binding.Kind, binding.SourceID, binding.ModelID, binding.GroupID})
	return string(key), err
}

func unboundSourceBindingKey(sourceID string) (string, error) {
	raw, err := sonic.ConfigStd.Marshal([]string{"source", sourceID, "", ""})
	return string(raw), err
}

// SaveProtocolBinding persists a contract checked by the shared protocol service.
func (store *Store) SaveProtocolBinding(ctx context.Context, binding ProtocolBinding) error {
	return store.withConversion(ctx, func(tx *sql.Tx) error {
		return saveProtocolBinding(ctx, tx, binding)
	})
}

// SaveManagedProtocolBindings commits a changed contract, all affected evidence,
// and its displayed protocol under the same generation check.
func (store *Store) SaveManagedProtocolBindings(ctx context.Context, changed BindingKey, bindings []ProtocolBinding, expectedGeneration ...int64) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := checkConversionGeneration(ctx, tx, expectedGeneration); err != nil {
		return err
	}
	binding, err := saveBindingUpdates(ctx, tx, changed, bindings)
	if err != nil {
		return err
	}
	if err := store.syncManagedBindingProjection(ctx, tx, binding); err != nil {
		return err
	}
	return store.commitConversion(ctx, tx)
}

func (store *Store) syncManagedBindingProjection(ctx context.Context, tx *sql.Tx, binding ProtocolBinding) error {
	platform := ""
	if !binding.Unbound && binding.Binding.ProtocolID != "" {
		platform = customPlatformPrefix + binding.Binding.ProtocolID
	}
	if binding.Kind == "model" {
		_, err := tx.ExecContext(ctx, `UPDATE models SET platform=? WHERE source_id=? AND id=?`, platform, binding.SourceID, binding.ModelID)
		return err
	}
	if binding.Kind != "source" {
		return nil
	}
	if err := cleanupSourceUnboundRows(ctx, tx, binding); err != nil {
		return err
	}
	return store.syncSourceProtocolsFromBinding(ctx, tx, binding, platform)
}

func cleanupSourceUnboundRows(ctx context.Context, tx *sql.Tx, binding ProtocolBinding) error {
	if !binding.Unbound {
		unboundKey, err := unboundSourceBindingKey(binding.SourceID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM protocol_bindings WHERE binding_key=?`, unboundKey)
		return err
	}
	// Whole-source unbind removes every protocol-specific source binding so only the unbound marker remains.
	if binding.ProtocolID == "" {
		unboundKey, err := unboundSourceBindingKey(binding.SourceID)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM protocol_bindings WHERE json_extract(binding, '$.kind')='source' AND json_extract(binding, '$.sourceId')=? AND binding_key != ?`, binding.SourceID, unboundKey)
		return err
	}
	return nil
}

func (store *Store) syncSourceProtocolsFromBinding(ctx context.Context, tx *sql.Tx, binding ProtocolBinding, platform string) error {
	source, err := store.scanSource(tx.QueryRowContext(ctx, `SELECT `+sourceColumns+` FROM model_sources WHERE id = ?`, binding.SourceID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if binding.Unbound {
		source.Protocols = nil
		source.Platform = ""
		source.AutoFetchModels = false
	} else if platform != "" {
		hasProtocol := false
		for _, entry := range source.Protocols {
			if entry.Platform == platform {
				hasProtocol = true
				break
			}
		}
		if !hasProtocol {
			source.Protocols = append(source.Protocols, SourceProtocol{Platform: platform})
		}
	}
	return store.saveSourceRecord(ctx, tx, source, false)
}

func saveBindingUpdates(ctx context.Context, executor protocolSQLExecutor, changed BindingKey, bindings []ProtocolBinding) (ProtocolBinding, error) {
	var primary ProtocolBinding
	seen := make(map[BindingKey]bool, len(bindings))
	for _, binding := range bindings {
		key := binding.Key()
		if !changed.Affects(key) || seen[key] {
			return primary, fmt.Errorf("unrelated or duplicate binding in update")
		}
		seen[key] = true
		if key == changed {
			primary = binding
		}
		if err := saveProtocolBinding(ctx, executor, binding); err != nil {
			return primary, err
		}
	}
	if !seen[changed] {
		return primary, fmt.Errorf("changed binding is missing from update")
	}
	return primary, nil
}

// replaceSourceBindings atomically synchronizes every kind="source" binding for sourceID
// (removing protocols removed from the source) along with any affected kind="model" bindings.
func replaceSourceBindings(ctx context.Context, tx *sql.Tx, sourceID string, bindings []ProtocolBinding) error {
	seen := make(map[BindingKey]bool, len(bindings))
	keptSourceKeys := make(map[string]bool, len(bindings))
	sourceCount := 0
	unboundCount := 0
	for _, binding := range bindings {
		if binding.SourceID != sourceID || (binding.Kind != "source" && binding.Kind != "model") {
			return fmt.Errorf("unrelated binding in source update")
		}
		key := binding.Key()
		if seen[key] {
			return fmt.Errorf("duplicate binding in source update")
		}
		seen[key] = true
		if binding.Kind == "source" {
			sourceCount++
			if binding.Unbound {
				unboundCount++
			}
			dbKey, err := binding.key()
			if err != nil {
				return err
			}
			keptSourceKeys[dbKey] = true
		}
	}
	if sourceCount == 0 {
		return fmt.Errorf("source update requires at least one source binding")
	}
	if unboundCount > 0 && sourceCount > 1 {
		return fmt.Errorf("unbound source cannot carry active protocol bindings")
	}
	staleKeys, err := listStaleSourceBindingKeys(ctx, tx, sourceID, keptSourceKeys)
	if err != nil {
		return err
	}
	for _, dbKey := range staleKeys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM protocol_bindings WHERE binding_key=?`, dbKey); err != nil {
			return err
		}
	}
	for _, binding := range bindings {
		if err := saveProtocolBinding(ctx, tx, binding); err != nil {
			return err
		}
	}
	return nil
}

func listStaleSourceBindingKeys(ctx context.Context, tx *sql.Tx, sourceID string, kept map[string]bool) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT binding_key FROM protocol_bindings WHERE json_extract(binding, '$.kind')='source' AND json_extract(binding, '$.sourceId')=?`, sourceID)
	if err != nil {
		return nil, err
	}
	var stale []string
	for rows.Next() {
		var dbKey string
		if err := rows.Scan(&dbKey); err != nil {
			rows.Close()
			return nil, err
		}
		if !kept[dbKey] {
			stale = append(stale, dbKey)
		}
	}
	err = rows.Err()
	rows.Close()
	return stale, err
}

func saveProtocolBinding(ctx context.Context, executor protocolSQLExecutor, binding ProtocolBinding) error {
	binding.ProtocolID = binding.effectiveSourceProtocolID()
	key, err := binding.key()
	if err != nil {
		return err
	}
	raw, err := sonic.ConfigStd.Marshal(binding)
	if err != nil {
		return err
	}
	_, err = executor.ExecContext(ctx, `INSERT INTO protocol_bindings(binding_key, binding) VALUES(?,?) ON CONFLICT(binding_key) DO UPDATE SET binding=excluded.binding`, key, string(raw))
	return err
}

// ListProtocolBindings loads a single immutable routing snapshot per request.
func (store *Store) ListProtocolBindings(ctx context.Context) ([]ProtocolBinding, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT binding FROM protocol_bindings ORDER BY binding_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bindings := []ProtocolBinding{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var binding ProtocolBinding
		if err := sonic.ConfigStd.Unmarshal([]byte(raw), &binding); err != nil {
			return nil, err
		}
		binding.ProtocolID = binding.effectiveSourceProtocolID()
		bindings = append(bindings, binding)
	}
	return bindings, rows.Err()
}
