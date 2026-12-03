// Attachment metadata belongs to the same transaction as its request record.
package storage

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
)

var assetNamePattern = regexp.MustCompile(`^[0-9a-f]{16}\.[a-z0-9]{1,5}$`)

type UsageAsset struct {
	File       string `json:"file"`
	SizeBytes  int64  `json:"sizeBytes"`
	Referenced bool   `json:"referenced"`
}

func saveUsageAssetTx(ctx context.Context, tx *sql.Tx, requestID string, a UsageAsset) error {
	if !assetNamePattern.MatchString(a.File) || a.SizeBytes < 0 {
		return fmt.Errorf("invalid usage asset: %q", a.File)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO usage_assets(asset_file,size_bytes) VALUES(?,?) ON CONFLICT(asset_file) DO UPDATE SET size_bytes=excluded.size_bytes`, a.File, a.SizeBytes); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO usage_asset_refs(asset_file,request_id) VALUES(?,?)`, a.File, requestID)
	return err
}

func (s *LogStore) UsageAssets(ctx context.Context) ([]UsageAsset, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT asset_file,size_bytes,EXISTS(SELECT 1 FROM usage_asset_refs r WHERE r.asset_file=a.asset_file) FROM usage_assets a`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assets []UsageAsset
	for rows.Next() {
		var a UsageAsset
		if err := rows.Scan(&a.File, &a.SizeBytes, &a.Referenced); err != nil {
			return nil, err
		}
		assets = append(assets, a)
	}
	return assets, rows.Err()
}

// The caller holds the same file-lifecycle lock as the writer until deletion and
// ForgetUnusedAsset have both completed. A failed unlink leaves metadata for retry.
func (s *LogStore) ForgetUnusedAsset(ctx context.Context, file string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM usage_assets WHERE asset_file=? AND NOT EXISTS(SELECT 1 FROM usage_asset_refs r WHERE r.asset_file=usage_assets.asset_file)`, file)
	return err
}

func (s *LogStore) UsageAssetsRoot() string { return s.path + "-assets" }
func (s *LogStore) HasUsageAsset(ctx context.Context, requestID, file string) (bool, error) {
	var exists bool
	err := s.readDB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_asset_refs WHERE request_id=? AND asset_file=?)`, requestID, file).Scan(&exists)
	return exists, err
}

// IsAssetReferenced checks the writer connection for any remaining reference
// to file. Callers hold the file-lifecycle lock while deciding whether to unlink.
func (s *LogStore) IsAssetReferenced(ctx context.Context, file string) (bool, error) {
	var referenced bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_asset_refs WHERE asset_file=?)`, file).Scan(&referenced)
	return referenced, err
}
