// usage 原始行的写入/查询与保留期清理（TTL、条数、容量）及库文件统计。
package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

func (s *LogStore) SaveUsageRecordJSON(ctx context.Context, payload []byte, summary UsageLogItem, endedAt time.Time, assets ...UsageAsset) error {
	return s.SaveUsageBatch(ctx, []UsageRecordInput{{payload, summary, endedAt, assets}})
}

type UsageRecordInput struct {
	Payload []byte
	Summary UsageLogItem
	EndedAt time.Time
	Assets  []UsageAsset
}

const usageInsertBatchChunk = 30

var insertUsageRecordBatchSQL = buildInsertUsageBatchSQL(usageInsertBatchChunk)

func buildInsertUsageBatchSQL(rows int) string {
	const tuple = `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	var sb strings.Builder
	sb.Grow(len(insertUsageRecordPrefix) + rows*(len(tuple)+2) + 40)
	sb.WriteString(insertUsageRecordPrefix)
	for i := range rows {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(tuple)
	}
	sb.WriteString(" ON CONFLICT(request_id) DO NOTHING")
	return sb.String()
}

func appendUsageRecordArgs(args []any, payload []byte, summary UsageLogItem, endedAt time.Time) []any {
	return append(args,
		summary.RequestID,
		summary.StartedAt.UTC().Format(time.RFC3339Nano),
		summary.StartedAt.UnixMilli(),
		endedAt.UTC().Format(time.RFC3339Nano),
		summary.KeyName,
		summary.KeyHash,
		summary.RequestedModelGroup,
		summary.GroupName,
		summary.ModelName,
		summary.SourceID,
		summary.Platform,
		summary.SourceFormat,
		summary.TargetFormat,
		summary.RelayMode,
		summary.ResponsesMode,
		summary.UsageSource,
		sqlBoolToInt(summary.Stream),
		summary.StatusCode,
		summary.Error,
		summary.FirstByteMs,
		summary.DurationMs,
		summary.InputTokens,
		summary.OutputTokens,
		summary.TotalTokens,
		summary.CacheHitTokens,
		summary.CacheCreationTokens,
		summary.UsageReportMask,
		sqlBoolToInt(summary.RequestTruncated),
		sqlBoolToInt(summary.ResponseTruncated),
		string(payload),
		len(payload),
	)
}

var errUsageBatchConflict = errors.New("usage batch conflict")

func (s *LogStore) SaveUsageBatch(ctx context.Context, records []UsageRecordInput) error {
	// Raw records, attachment references and rollup increments commit together.
	err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var insert *sql.Stmt
		ensureInsert := func() *sql.Stmt {
			if insert == nil {
				insert = tx.StmtContext(ctx, s.usageInsert)
			}
			return insert
		}
		defer func() {
			if insert != nil {
				_ = insert.Close()
			}
		}()
		var insertBatch *sql.Stmt
		defer func() {
			if insertBatch != nil {
				_ = insertBatch.Close()
			}
		}()
		rollup := tx.StmtContext(ctx, s.usageRollup)
		defer rollup.Close()
		agg := make(map[usageRollupKey]*usageRollupDelta, min(len(records), 8))
		now := time.Now()
		var batchArgs []any
		for i := 0; i < len(records); {
			if i+usageInsertBatchChunk <= len(records) {
				chunk := records[i : i+usageInsertBatchChunk]
				hasAssets := false
				for j := range chunk {
					if len(chunk[j].Assets) > 0 {
						hasAssets = true
						break
					}
				}
				if !hasAssets {
					if insertBatch == nil {
						insertBatch = tx.StmtContext(ctx, s.usageInsertBatch)
					}
					if batchArgs == nil {
						batchArgs = make([]any, 0, usageInsertBatchChunk*31)
					} else {
						batchArgs = batchArgs[:0]
					}
					for j := range chunk {
						endedAt := chunk[j].EndedAt
						if endedAt.IsZero() {
							endedAt = now
						}
						summary := chunk[j].Summary
						if summary.StartedAt.IsZero() {
							summary.StartedAt = endedAt
						}
						batchArgs = appendUsageRecordArgs(batchArgs, chunk[j].Payload, summary, endedAt)
					}
					res, err := insertBatch.ExecContext(ctx, batchArgs...)
					if err != nil {
						return err
					}
					affected, err := res.RowsAffected()
					if err != nil {
						return err
					}
					if affected != usageInsertBatchChunk {
						return errUsageBatchConflict
					}
					for j := range chunk {
						summary := chunk[j].Summary
						if summary.StartedAt.IsZero() {
							endedAt := chunk[j].EndedAt
							if endedAt.IsZero() {
								endedAt = now
							}
							summary.StartedAt = endedAt
						}
						accumulateUsageRollup(agg, summary)
					}
					i += usageInsertBatchChunk
					continue
				}
			}
			record := records[i]
			if record.EndedAt.IsZero() {
				record.EndedAt = now
			}
			if record.Summary.StartedAt.IsZero() {
				record.Summary.StartedAt = record.EndedAt
			}
			inserted, err := saveUsageRecordTx(ctx, tx, ensureInsert(), record.Payload, record.Summary, record.EndedAt, record.Assets)
			if err != nil {
				return err
			}
			if inserted {
				accumulateUsageRollup(agg, record.Summary)
			}
			i++
		}
		for key, delta := range agg {
			if err := upsertUsageRollupDelta(ctx, rollup, key, delta); err != nil {
				return err
			}
		}
		s.usageWriteSeq.Add(1)
		return nil
	})
	if errors.Is(err, errUsageBatchConflict) {
		return s.saveUsageBatchPerRow(ctx, records)
	}
	return err
}

func (s *LogStore) saveUsageBatchPerRow(ctx context.Context, records []UsageRecordInput) error {
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		insert := tx.StmtContext(ctx, s.usageInsert)
		defer insert.Close()
		rollup := tx.StmtContext(ctx, s.usageRollup)
		defer rollup.Close()
		agg := make(map[usageRollupKey]*usageRollupDelta, min(len(records), 8))
		for _, record := range records {
			if record.EndedAt.IsZero() {
				record.EndedAt = time.Now()
			}
			if record.Summary.StartedAt.IsZero() {
				record.Summary.StartedAt = record.EndedAt
			}
			inserted, err := saveUsageRecordTx(ctx, tx, insert, record.Payload, record.Summary, record.EndedAt, record.Assets)
			if err != nil {
				return err
			}
			if inserted {
				accumulateUsageRollup(agg, record.Summary)
			}
		}
		for key, delta := range agg {
			if err := upsertUsageRollupDelta(ctx, rollup, key, delta); err != nil {
				return err
			}
		}
		s.usageWriteSeq.Add(1)
		return nil
	})
}

const insertUsageRecordPrefix = `INSERT INTO usage_records(request_id, started_at, started_ms, ended_at, key_name, key_hash, requested_model_group, group_name, model_name, source_id, platform, source_format, target_format, relay_mode, responses_mode, usage_source, stream, status_code, error, first_byte_ms, duration_ms, input_tokens, output_tokens, total_tokens, cache_hit_tokens, cache_creation_tokens, usage_report_mask, request_truncated, response_truncated, record_json, content_bytes) VALUES`
const insertUsageRecordSQL = insertUsageRecordPrefix + `(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(request_id) DO NOTHING`

func saveUsageRecordTx(ctx context.Context, tx *sql.Tx, insert *sql.Stmt, payload []byte, summary UsageLogItem, endedAt time.Time, assets []UsageAsset) (bool, error) {
	res, err := insert.ExecContext(ctx, summary.RequestID, summary.StartedAt.UTC().Format(time.RFC3339Nano), summary.StartedAt.UnixMilli(), endedAt.UTC().Format(time.RFC3339Nano), summary.KeyName, summary.KeyHash, summary.RequestedModelGroup, summary.GroupName, summary.ModelName, summary.SourceID, summary.Platform, summary.SourceFormat, summary.TargetFormat, summary.RelayMode, summary.ResponsesMode, summary.UsageSource, sqlBoolToInt(summary.Stream), summary.StatusCode, summary.Error, summary.FirstByteMs, summary.DurationMs, summary.InputTokens, summary.OutputTokens, summary.TotalTokens, summary.CacheHitTokens, summary.CacheCreationTokens, summary.UsageReportMask, sqlBoolToInt(summary.RequestTruncated), sqlBoolToInt(summary.ResponseTruncated), string(payload), len(payload))
	if err != nil {
		return false, err
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if inserted == 0 {
		// 同 request_id 已落库：禁止覆盖。覆盖会让 rollup 再 +1 而旧桶不回退。
		return false, nil
	}
	for _, asset := range assets {
		if err := saveUsageAssetTx(ctx, tx, summary.RequestID, asset); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *LogStore) QueryUsageLogs(ctx context.Context, q UsageQuery) (int, []UsageLogItem, error) {
	// logs 的 total 必须与 items 同口径(raw 行):rollup 计数包含已被 retention
	// 清理的历史行,分页数会永久大于实际可翻页数(筛选旧窗口时 total>0 页空)。
	// stats/trend 等聚合端点维持 rollup 口径不变。
	total, err := usageCountRaw(ctx, s.readDB, q)
	if err != nil {
		return 0, nil, err
	}
	limit, offset := clampPage(q.Limit, q.Offset, usageLogPageDefault, usageLogPageMax)
	where, args := usageWhere(q)
	args = append(args, limit, offset)
	// 排序只用 started_ms：索引可直接反向游走取前 offset+limit 条窄索引项、
	// 仅对页内行回表。若追加 started_at 次级排序，任何索引都无法满足复合顺序，
	// SQLite 会退化为全窗口临时 B-tree 排序并逐行回表读取 record_json 胖行。
	rows, err := s.readDB.QueryContext(ctx, `SELECT request_id, started_at, key_name, key_hash, requested_model_group, group_name, model_name, source_id, platform, source_format, target_format, relay_mode, responses_mode, usage_source, stream, status_code, error, first_byte_ms, duration_ms, input_tokens, output_tokens, total_tokens, cache_hit_tokens, cache_creation_tokens, usage_report_mask, request_truncated, response_truncated FROM usage_records `+where+` ORDER BY started_ms DESC LIMIT ? OFFSET ?`, args...)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	items := []UsageLogItem{}
	for rows.Next() {
		var item UsageLogItem
		var started string
		var stream, reqTrunc, respTrunc int
		if err := rows.Scan(&item.RequestID, &started, &item.KeyName, &item.KeyHash, &item.RequestedModelGroup, &item.GroupName, &item.ModelName, &item.SourceID, &item.Platform, &item.SourceFormat, &item.TargetFormat, &item.RelayMode, &item.ResponsesMode, &item.UsageSource, &stream, &item.StatusCode, &item.Error, &item.FirstByteMs, &item.DurationMs, &item.InputTokens, &item.OutputTokens, &item.TotalTokens, &item.CacheHitTokens, &item.CacheCreationTokens, &item.UsageReportMask, &reqTrunc, &respTrunc); err != nil {
			return 0, nil, err
		}
		item.StartedAt = parseTime(started)
		item.Stream = sqlIntToBool(stream)
		item.RequestTruncated = sqlIntToBool(reqTrunc)
		item.ResponseTruncated = sqlIntToBool(respTrunc)
		items = append(items, item)
	}
	return total, items, rows.Err()
}

// usageFilterClauses 构造维度筛选链（key/group/model 多选 IN、状态/状态码），
// Raw and rollup queries share filters; only raw queries include time bounds.
func usageFilterClauses(q UsageQuery, includeTime bool) (string, []any) {
	parts := []string{"1=1"}
	args := []any{}
	if includeTime {
		// 时间过滤用整型毫秒列：RFC3339Nano 字符串的字典序在整秒/带毫秒混合时
		// 不可靠（'.' < 'Z'），会把边界上的记录漏掉。
		if q.orphanTimestamps {
			parts = append(parts, "started_ms <= 0")
		} else {
			if !q.From.IsZero() {
				parts = append(parts, "started_ms >= ?")
				args = append(args, q.From.UnixMilli())
			}
			if !q.To.IsZero() {
				parts = append(parts, "started_ms < ?")
				args = append(args, q.To.UnixMilli())
			}
		}
	}
	appendInClause := func(column string, values []string) {
		if len(values) > 0 {
			parts = append(parts, usageInClause(column, len(values)))
			for _, v := range values {
				args = append(args, v)
			}
		}
	}
	appendInClause("key_name", q.KeyNames)
	appendInClause("group_name", q.GroupNames)
	appendInClause("model_name", q.ModelNames)
	if q.StatusCode > 0 {
		parts = append(parts, "status_code = ?")
		args = append(args, q.StatusCode)
	} else if q.Status == "success" {
		parts = append(parts, usageSuccessPredicate)
	} else if q.Status == "failed" {
		parts = append(parts, "("+usageFailedPredicate+")")
	}
	return strings.Join(parts, " AND "), args
}

// usageWhere 生成 raw 表（usage_records）的完整筛选条件。
// source_id 只加在 raw 路径：usage_rollup_hour 没有该列，带 source 过滤时
// rollupSplit 必须返回 ok=false，避免 rollup SQL 引用不存在的列。
func usageWhere(q UsageQuery) (string, []any) {
	clauses, args := usageFilterClauses(q, true)
	if len(q.SourceIDs) > 0 {
		clauses += " AND " + usageInClause("source_id", len(q.SourceIDs))
		for _, v := range q.SourceIDs {
			args = append(args, v)
		}
	}
	return "WHERE " + clauses, args
}

func (s *LogStore) GetUsageRecordJSON(ctx context.Context, id string) ([]byte, bool, error) {
	var payload string
	err := s.readDB.QueryRowContext(ctx, `SELECT record_json FROM usage_records WHERE request_id = ?`, id).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(payload), true, nil
}

// ClearUsage 清空全部 usage 数据。rollup 表与状态一并重置（through=until=now、
// ready 保持），后续记录继续由写入侧增量累积，无需重跑回填。
func (s *LogStore) ClearUsage(ctx context.Context) error {
	// 与后台回填互斥：ClearUsage 重置水位期间若回填循环在跑，其随后的
	// setRollupStateInt 会把水位写回旧值（状态卫生问题，数据本身无损）。
	// 抢不到锁立即失败（见 ErrRollupBackfillInProgress），绝不排队阻塞。
	if !s.rollupMu.TryLock() {
		return ErrRollupBackfillInProgress
	}
	defer s.rollupMu.Unlock()
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM usage_records`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM usage_rollup_hour`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM usage_asset_refs`); err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		_, err := tx.ExecContext(ctx, `INSERT INTO usage_rollup_state(key, int_value) VALUES(?, ?), (?, ?), (?, 1)
			ON CONFLICT(key) DO UPDATE SET int_value = excluded.int_value`,
			rollupStateUntil, now, rollupStateThrough, now, rollupStateReady)
		if err == nil {
			s.usageWriteSeq.Add(1)
		}
		return err
	}); err != nil {
		return err
	}
	s.rollupReady.Store(true)
	return nil
}

// CountUsageRecords 返回当前日志记录总数。
func (s *LogStore) CountUsageRecords(ctx context.Context) (int64, error) {
	var count int64
	err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_records`).Scan(&count)
	return count, err
}

func (st UsageDBStats) LogicalBytes() int64 {
	return (st.PageCount - st.FreePages) * st.PageSize
}

// UsageDBPageStats 单条语句原子读取 page_count/page_size/freelist_count：
// 并发写入时保持一致快照；只用于物理占用和回收，不参与内容配额判断。
func (s *LogStore) UsageDBPageStats(ctx context.Context) (UsageDBStats, error) {
	var st UsageDBStats
	err := s.readDB.QueryRowContext(ctx,
		`SELECT (SELECT page_count FROM pragma_page_count),
			(SELECT page_size FROM pragma_page_size),
			(SELECT freelist_count FROM pragma_freelist_count)`).
		Scan(&st.PageCount, &st.PageSize, &st.FreePages)
	return st, err
}

// UsageDBStats 是数据库页面统计：LogicalBytes = (PageCount-FreePages)*PageSize，
// 近似「扣掉空闲页后的实际占用」。删除释放整页进空闲链表，维护任务增量归还磁盘。
type UsageDBStats struct {
	PageCount int64 `json:"pageCount"`
	PageSize  int64 `json:"pageSize"`
	FreePages int64 `json:"freePages"`
}
