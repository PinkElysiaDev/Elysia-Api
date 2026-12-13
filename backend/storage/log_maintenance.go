package storage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
)

const (
	logReclaimPageLimit = 256
	logPruneBatchSize   = 500
)

type CheckpointResult struct {
	Busy               bool `json:"busy"`
	LogFrames          int  `json:"logFrames"`
	CheckpointedFrames int  `json:"checkpointedFrames"`
}

// Checkpoint must inspect SQLite's result row: SQLITE_OK can still mean BUSY.
// Maintenance yields instead of waiting behind a reader that pins the WAL.
func (s *LogStore) Checkpoint(ctx context.Context, truncate bool) (CheckpointResult, error) {
	var result CheckpointResult
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return result, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		return result, err
	}
	defer conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout=%d", sqliteBusyTimeout.Milliseconds()))
	mode := "PASSIVE"
	if truncate {
		mode = "TRUNCATE"
	}
	var busy int
	err = conn.QueryRowContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &result.LogFrames, &result.CheckpointedFrames)
	result.Busy = busy != 0 || (result.LogFrames >= 0 && result.CheckpointedFrames < result.LogFrames)
	return result, err
}

func (s *LogStore) ReclaimLogPages(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA incremental_vacuum(%d)", logReclaimPageLimit))
	return err
}

type LogContentStats struct {
	UsageBytes        int64 `json:"usageBytes"`
	UsageRecords      int64 `json:"usageRecords"`
	SystemBytes       int64 `json:"systemBytes"`
	SystemRecords     int64 `json:"systemRecords"`
	MediaBytes        int64 `json:"mediaBytes"`
	PendingMediaBytes int64 `json:"pendingMediaBytes"`
	MediaFiles        int64 `json:"mediaFiles"`
}

func (s *LogStore) LogContentStats(ctx context.Context) (LogContentStats, error) {
	var st LogContentStats
	err := s.readDB.QueryRowContext(ctx, `SELECT
		(SELECT coalesce(sum(content_bytes),0) FROM usage_records), (SELECT count(*) FROM usage_records),
		(SELECT coalesce(sum(content_bytes),0) FROM system_logs), (SELECT count(*) FROM system_logs),
		(SELECT coalesce(sum(size_bytes),0) FROM usage_assets a WHERE EXISTS(SELECT 1 FROM usage_asset_refs r WHERE r.asset_file=a.asset_file)),
		(SELECT coalesce(sum(size_bytes),0) FROM usage_assets a WHERE NOT EXISTS(SELECT 1 FROM usage_asset_refs r WHERE r.asset_file=a.asset_file)),
		(SELECT count(*) FROM usage_assets)`).Scan(&st.UsageBytes, &st.UsageRecords, &st.SystemBytes, &st.SystemRecords, &st.MediaBytes, &st.PendingMediaBytes, &st.MediaFiles)
	return st, err
}

type LogStorageStats struct {
	FileBytes         int64 `json:"fileBytes"`
	UsedBytes         int64 `json:"usedBytes"`
	FreeBytes         int64 `json:"freeBytes"`
	WALBytes          int64 `json:"walBytes"`
	RollupBytes       int64 `json:"rollupBytes"`
	IndexBytes        int64 `json:"indexBytes"`
	PageOverheadBytes int64 `json:"pageOverheadBytes"`
	FreePages         int64 `json:"freePages"`
}

func (s *LogStore) LogStorageStats(ctx context.Context) (LogStorageStats, error) {
	var st LogStorageStats
	pages, err := s.UsageDBPageStats(ctx)
	if err != nil {
		return st, err
	}
	st.UsedBytes, st.FreePages, st.FreeBytes = pages.LogicalBytes(), pages.FreePages, pages.FreePages*pages.PageSize
	info, err := os.Stat(s.path)
	if err != nil {
		return st, err
	}
	st.FileBytes = info.Size()
	info, err = os.Stat(s.path + "-wal")
	if err == nil {
		st.WALBytes = info.Size()
	} else if !os.IsNotExist(err) {
		return st, err
	}
	// Aggregate dbstat reports storage without reading JSON into Go. This is a
	// status query, never a quota decision or a per-request query.
	err = s.readDB.QueryRowContext(ctx, `SELECT
		coalesce(sum(CASE WHEN name IN ('usage_rollup_hour','usage_rollup_state') THEN pgsize ELSE 0 END),0),
		coalesce(sum(CASE WHEN name IN (SELECT name FROM sqlite_schema WHERE type='index') THEN pgsize ELSE 0 END),0),
		coalesce(sum(pgsize-payload),0) FROM dbstat WHERE aggregate=TRUE`).Scan(&st.RollupBytes, &st.IndexBytes, &st.PageOverheadBytes)
	return st, err
}

type LogPrunePolicy struct {
	CutoffMS        int64
	MaxRecords      int64
	MaxContentBytes int64
}
type LogDeleted struct {
	ByTTL     int `json:"byTTL"`
	ByRecords int `json:"byRecords"`
	ByContent int `json:"byContent"`
}

func (d LogDeleted) Total() int { return d.ByTTL + d.ByRecords + d.ByContent }

// LogPruneState carries exact table totals across consecutive prune batches
// within a single retention pass. When no concurrent write modifies the table
// between batches, subsequent batches skip the full-table count/sum scan while
// keeping exact byte-level quota decisions.
type LogPruneState struct {
	initialized     bool
	writeSeq        uint64
	count           int64
	bytes           int64
	hasMedia        bool
	trackAssetBytes bool
}

// PruneLogBatch makes decisions from exact content bytes, not database pages or
// an estimated average. Each transaction deletes at most 500 oldest records.
func (s *LogStore) PruneLogBatch(ctx context.Context, system bool, policy LogPrunePolicy) (LogDeleted, error) {
	return s.PruneLogBatchWithState(ctx, system, policy, nil)
}

// PruneLogBatchWithState runs one bounded prune batch, reusing incremental
// totals from state when the table has not been modified since the prior batch.
func (s *LogStore) PruneLogBatchWithState(ctx context.Context, system bool, policy LogPrunePolicy, state *LogPruneState) (LogDeleted, error) {
	var deleted LogDeleted
	if policy.CutoffMS == 0 && policy.MaxRecords == 0 && policy.MaxContentBytes == 0 {
		return deleted, nil
	}
	table, key, stamp := "usage_records", "request_id", "started_ms"
	seqCounter := &s.usageWriteSeq
	if system {
		table, key, stamp = "system_logs", "id", "created_ms"
		seqCounter = &s.systemWriteSeq
	}
	trackAssetBytes := !system && policy.MaxContentBytes > 0
	var (
		nextState LogPruneState
		curSeq    uint64
		didDelete bool
	)
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		curSeq = seqCounter.Load()
		var count, bytes int64
		var hasMedia bool
		if state != nil && state.initialized && state.writeSeq == curSeq && state.trackAssetBytes == trackAssetBytes {
			count, bytes, hasMedia = state.count, state.bytes, state.hasMedia
		} else {
			if err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(content_bytes),0) FROM `+table).Scan(&count, &bytes); err != nil {
				return err
			}
			if !system {
				var media int64
				if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(size_bytes),0) FROM usage_assets a WHERE EXISTS(SELECT 1 FROM usage_asset_refs r WHERE r.asset_file=a.asset_file)`).Scan(&media); err != nil {
					return err
				}
				hasMedia = media > 0
				bytes += media
			}
		}
		if policy.CutoffMS == 0 && (policy.MaxRecords == 0 || count <= policy.MaxRecords) && (policy.MaxContentBytes == 0 || bytes <= policy.MaxContentBytes) {
			nextState = LogPruneState{initialized: true, writeSeq: curSeq, count: count, bytes: bytes, hasMedia: hasMedia, trackAssetBytes: trackAssetBytes}
			return nil
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+key+`,content_bytes,`+stamp+` FROM `+table+` ORDER BY `+stamp+`,`+key+` LIMIT ?`, logPruneBatchSize)
		if err != nil {
			return err
		}
		type candidate struct {
			id           any
			bytes, stamp int64
		}
		batch := make([]candidate, 0, min(count, logPruneBatchSize))
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.id, &c.bytes, &c.stamp); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			nextState = LogPruneState{initialized: true, writeSeq: curSeq, count: count, bytes: bytes, hasMedia: hasMedia, trackAssetBytes: trackAssetBytes}
			return nil
		}

		// When enforcing a usage content byte budget with referenced media, load
		// all asset references for this batch in a single query instead of running
		// a correlated subquery per deleted row.
		var refsByReq map[string][]string
		var assetSize map[string]int64
		var assetRemRefs map[string]int
		if trackAssetBytes && hasMedia {
			args := make([]any, len(batch))
			for i, c := range batch {
				args[i] = c.id
			}
			refRows, err := tx.QueryContext(ctx,
				`SELECT r.request_id, r.asset_file, a.size_bytes, (SELECT count(*) FROM usage_asset_refs allr WHERE allr.asset_file=r.asset_file) `+
					`FROM usage_asset_refs r JOIN usage_assets a ON a.asset_file=r.asset_file `+
					`WHERE r.request_id IN (`+sqlPlaceholders(len(args))+`)`, args...)
			if err != nil {
				return err
			}
			for refRows.Next() {
				var reqID, file string
				var size int64
				var totalRefs int
				if err := refRows.Scan(&reqID, &file, &size, &totalRefs); err != nil {
					refRows.Close()
					return err
				}
				if refsByReq == nil {
					refsByReq = make(map[string][]string)
					assetSize = make(map[string]int64)
					assetRemRefs = make(map[string]int)
				}
				refsByReq[reqID] = append(refsByReq[reqID], file)
				assetSize[file] = size
				assetRemRefs[file] = totalRefs
			}
			err = refRows.Err()
			refRows.Close()
			if err != nil {
				return err
			}
		}

		deleteIDs := make([]any, 0, len(batch))
		for _, c := range batch {
			switch {
			case policy.CutoffMS > 0 && c.stamp < policy.CutoffMS:
				deleted.ByTTL++
			case policy.MaxRecords > 0 && count > policy.MaxRecords:
				deleted.ByRecords++
			case policy.MaxContentBytes > 0 && bytes > policy.MaxContentBytes:
				deleted.ByContent++
			default:
				goto flushDeletes
			}
			deleteIDs = append(deleteIDs, c.id)
			count--
			bytes -= c.bytes
			if len(refsByReq) > 0 {
				if reqID, ok := c.id.(string); ok {
					for _, file := range refsByReq[reqID] {
						assetRemRefs[file]--
						if assetRemRefs[file] == 0 {
							bytes -= assetSize[file]
						}
					}
				}
			}
		}

	flushDeletes:
		if len(deleteIDs) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE `+key+` IN (`+sqlPlaceholders(len(deleteIDs))+`)`, deleteIDs...); err != nil {
				return err
			}
			didDelete = true
		}
		nextState = LogPruneState{initialized: true, writeSeq: curSeq, count: count, bytes: bytes, hasMedia: hasMedia, trackAssetBytes: trackAssetBytes}
		return nil
	})
	if err != nil {
		return LogDeleted{}, err
	}
	if didDelete {
		if seqCounter.CompareAndSwap(curSeq, curSeq+1) {
			nextState.writeSeq = curSeq + 1
		} else {
			seqCounter.Add(1)
			nextState.initialized = false
		}
	}
	if state != nil {
		*state = nextState
	}
	return deleted, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}
