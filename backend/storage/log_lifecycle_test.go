package storage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLogDatabaseUsesIncrementalReclamation(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "logs.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var mode int
	if err := s.LogStore.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != 2 {
		t.Fatalf("auto_vacuum=%d; deleted pages cannot be incrementally reclaimed", mode)
	}
}

func TestLogContentBudgetAndAtomicAssets(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "logs.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	asset := UsageAsset{File: "0123456789abcdef.png", SizeBytes: 2 * 1024 * 1024}
	for i := 0; i < 3; i++ {
		body := []byte(fmt.Sprintf(`{"text":"中文-%d"}`, i))
		if err := s.SaveUsageRecordJSON(ctx, body, UsageLogItem{RequestID: fmt.Sprint(i), StartedAt: time.Now().Add(time.Duration(i) * time.Second), TotalTokens: 10}, time.Now(), asset); err != nil {
			t.Fatal(err)
		}
	}
	before, err := s.LogContentStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.MediaBytes != asset.SizeBytes || before.UsageRecords != 3 {
		t.Fatalf("dedup: %+v", before)
	}
	if err := s.SaveUsageRecordJSON(ctx, []byte(`{}`), UsageLogItem{RequestID: "0"}, time.Now(), UsageAsset{File: "1111111111111111.png", SizeBytes: 999}); err != nil {
		t.Fatal(err)
	}
	after, _ := s.LogContentStats(ctx)
	if after != before {
		t.Fatalf("duplicate changed content/refs: %+v -> %+v", before, after)
	}
	// A failed reference insertion rolls back both the raw row and its rollup.
	if err := s.SaveUsageRecordJSON(ctx, []byte(`{}`), UsageLogItem{RequestID: "bad"}, time.Now(), UsageAsset{File: "../invalid"}); err == nil {
		t.Fatal("invalid attachment accepted")
	}
	var bad int
	if err := s.LogStore.db.QueryRow(`SELECT count(*) FROM usage_records WHERE request_id='bad'`).Scan(&bad); err != nil || bad != 0 {
		t.Fatal("failed transaction left row", err)
	}
	deleted, err := s.PruneLogBatch(ctx, false, LogPrunePolicy{MaxRecords: 2})
	if err != nil {
		t.Fatal(err)
	}
	after, _ = s.LogContentStats(ctx)
	if deleted.ByRecords != 1 || after.MediaBytes != asset.SizeBytes || after.PendingMediaBytes != 0 {
		t.Fatalf("shared media released too early: %+v %+v", deleted, after)
	}
	// Content cap counts media, even when only a tiny JSON remains.
	deleted, err = s.PruneLogBatch(ctx, false, LogPrunePolicy{MaxContentBytes: 1024 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	after, _ = s.LogContentStats(ctx)
	if deleted.ByContent != 2 || after.UsageRecords != 0 || after.PendingMediaBytes != asset.SizeBytes {
		t.Fatalf("media quota: %+v %+v", deleted, after)
	}
	var tokens int
	if err := s.LogStore.db.QueryRow(`SELECT sum(total_tok) FROM usage_rollup_hour`).Scan(&tokens); err != nil || tokens != 30 {
		t.Fatalf("retention changed rollup: %d %v", tokens, err)
	}
}

func TestLogBudgetExcludesBusinessDataAndSystemIsIndependent(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "logs.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, err := s.db.Exec(`INSERT INTO settings(key,value,updated_at) VALUES('large',zeroblob(2*1024*1024),'now')`); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveUsageRecordJSON(ctx, []byte(`{"small":true}`), UsageLogItem{RequestID: "keep"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.PruneLogBatch(ctx, false, LogPrunePolicy{MaxContentBytes: 1024})
	if err != nil || deleted.Total() != 0 {
		t.Fatalf("business bytes caused usage deletion: %+v %v", deleted, err)
	}
	for i := 0; i < 4; i++ {
		if err := s.InsertSystemLog(ctx, "info", "系统日志", map[string]int{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	var expected int64
	if err := s.LogStore.db.QueryRow(`SELECT sum(length(CAST(created_at||level||message||fields_json AS BLOB))) FROM system_logs`).Scan(&expected); err != nil {
		t.Fatal(err)
	}
	stats, _ := s.LogContentStats(ctx)
	if stats.SystemBytes != expected {
		t.Fatalf("UTF-8 accounting: %+v expected=%d", stats, expected)
	}
	deleted, err = s.PruneLogBatch(ctx, true, LogPrunePolicy{MaxRecords: 2})
	if err != nil || deleted.ByRecords != 2 {
		t.Fatalf("system prune: %+v %v", deleted, err)
	}
	stats, _ = s.LogContentStats(ctx)
	if stats.SystemRecords != 2 || stats.UsageRecords != 1 {
		t.Fatalf("independent retention: %+v", stats)
	}
	if _, err := s.LogStorageStats(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIncrementalReclamationAndBusyCheckpoint(t *testing.T) {
	p := filepath.Join(t.TempDir(), "logs.sqlite3")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, err := s.LogStore.db.Exec(`INSERT INTO usage_records(request_id,started_at,ended_at,record_json,content_bytes) VALUES('large','now','now',zeroblob(4*1024*1024),4194304)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Checkpoint(ctx, true); err != nil {
		t.Fatal(err)
	}
	p = s.LogStore.Path()
	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRow(`SELECT count(*) FROM usage_records`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearUsage(ctx); err != nil {
		t.Fatal(err)
	}
	pages, _ := s.UsageDBPageStats(ctx)
	if err := s.ReclaimLogPages(ctx); err != nil {
		t.Fatal(err)
	}
	after, _ := s.UsageDBPageStats(ctx)
	if pages.FreePages-after.FreePages != 256 {
		t.Fatalf("batch did not consume all PRAGMA rows: %d -> %d", pages.FreePages, after.FreePages)
	}
	cp, err := s.Checkpoint(ctx, true)
	if err != nil || !cp.Busy {
		t.Fatalf("must report busy: %+v %v", cp, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for after.FreePages > 0 {
		if err := s.ReclaimLogPages(ctx); err != nil {
			t.Fatal(err)
		}
		after, err = s.UsageDBPageStats(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	cp, err = s.Checkpoint(ctx, true)
	if err != nil || cp.Busy {
		t.Fatalf("checkpoint retry: %+v %v", cp, err)
	}
	size, _ := os.Stat(p)
	wal, _ := os.Stat(p + "-wal")
	if size.Size() >= before.Size()/2 || (wal != nil && wal.Size() != 0) {
		t.Fatalf("physical size not reclaimed: %d -> %d", before.Size(), size.Size())
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.ReclaimLogPages(canceled); err == nil {
		t.Fatal("canceled maintenance executed")
	}
}

func TestPruneLogBatchWithStateRefreshesOnConcurrentWriteAndSharedMedia(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	shared := UsageAsset{File: "abcdef0123456789.png", SizeBytes: 1024 * 1024}
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	batch := make([]UsageRecordInput, 0, 520)
	for i := range 520 {
		ts := base.Add(time.Duration(i) * time.Second)
		var assets []UsageAsset
		if i == 0 || i == 519 {
			assets = []UsageAsset{shared}
		}
		batch = append(batch, UsageRecordInput{
			Payload: []byte(`{"ok":true}`),
			Summary: UsageLogItem{RequestID: fmt.Sprintf("r-%04d", i), StartedAt: ts, TotalTokens: 1},
			EndedAt: ts,
			Assets:  assets,
		})
	}
	if err := s.SaveUsageBatch(ctx, batch); err != nil {
		t.Fatal(err)
	}

	var state LogPruneState
	// First batch deletes 500 records (including r-0000); shared asset is still referenced by r-0519.
	deleted, err := s.PruneLogBatchWithState(ctx, false, LogPrunePolicy{MaxRecords: 10}, &state)
	if err != nil || deleted.ByRecords != 500 {
		t.Fatalf("batch 1: deleted=%+v err=%v", deleted, err)
	}
	// Simulate a concurrent write between batches; writeSeq must invalidate cached totals.
	if err := s.SaveUsageRecordJSON(ctx, []byte(`{"late":true}`), UsageLogItem{RequestID: "r-late", StartedAt: base.Add(time.Hour)}, base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	deleted, err = s.PruneLogBatchWithState(ctx, false, LogPrunePolicy{MaxRecords: 10}, &state)
	if err != nil || deleted.ByRecords != 11 {
		t.Fatalf("batch 2 after concurrent write: deleted=%+v want 11, err=%v", deleted, err)
	}
	stats, err := s.LogContentStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.UsageRecords != 10 || stats.MediaBytes != shared.SizeBytes {
		t.Fatalf("unexpected post-prune stats: %+v", stats)
	}
	// Now enforce a tight content budget that requires dropping r-0519 to free the 1 MiB shared asset.
	deleted, err = s.PruneLogBatchWithState(ctx, false, LogPrunePolicy{MaxContentBytes: 1024}, &state)
	if err != nil || deleted.ByContent != 9 {
		t.Fatalf("content prune: deleted=%+v want 9 (stops once r-0519 frees 1 MiB), err=%v", deleted, err)
	}
	stats, err = s.LogContentStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.UsageRecords != 1 || stats.MediaBytes != 0 || stats.PendingMediaBytes != shared.SizeBytes {
		t.Fatalf("unexpected stats after freeing shared media: %+v", stats)
	}
}

func TestPruneLogBatchWithStateRollbackLeavesStateUnchanged(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "prune_rollback.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()

	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := range 6 {
		ts := base.Add(time.Duration(i) * time.Second)
		if err := s.SaveUsageRecordJSON(ctx, []byte(`{"ok":true}`), UsageLogItem{RequestID: fmt.Sprintf("r-%d", i), StartedAt: ts}, ts); err != nil {
			t.Fatal(err)
		}
	}

	var state LogPruneState
	deleted, err := s.PruneLogBatchWithState(ctx, false, LogPrunePolicy{MaxRecords: 4}, &state)
	if err != nil || deleted.ByRecords != 2 {
		t.Fatalf("initial prune: deleted=%+v err=%v", deleted, err)
	}
	savedState := state
	savedSeq := s.LogStore.usageWriteSeq.Load()

	// Force DELETE inside withTx to fail and roll back; state and writeSeq must remain untouched.
	if _, err := s.LogStore.db.ExecContext(ctx, `CREATE TRIGGER fail_usage_delete BEFORE DELETE ON usage_records BEGIN SELECT RAISE(ABORT, 'simulated delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PruneLogBatchWithState(ctx, false, LogPrunePolicy{MaxRecords: 1}, &state); err == nil {
		t.Fatal("expected prune failure from trigger")
	}
	if state != savedState {
		t.Fatalf("state mutated on rollback: got %+v, want %+v", state, savedState)
	}
	if gotSeq := s.LogStore.usageWriteSeq.Load(); gotSeq != savedSeq {
		t.Fatalf("usageWriteSeq mutated on rollback: got %d, want %d", gotSeq, savedSeq)
	}

	// Dropping the failing trigger allows the next batch to prune cleanly using the preserved state.
	if _, err := s.LogStore.db.ExecContext(ctx, `DROP TRIGGER fail_usage_delete`); err != nil {
		t.Fatal(err)
	}
	deleted, err = s.PruneLogBatchWithState(ctx, false, LogPrunePolicy{MaxRecords: 1}, &state)
	if err != nil || deleted.ByRecords != 3 {
		t.Fatalf("post-recovery prune: deleted=%+v err=%v", deleted, err)
	}
	if gotSeq := s.LogStore.usageWriteSeq.Load(); gotSeq != savedSeq+1 {
		t.Fatalf("usageWriteSeq after successful prune = %d, want %d", gotSeq, savedSeq+1)
	}
}

func BenchmarkPruneLogBatchMultiBatch(b *testing.B) {
	ctx := context.Background()
	const totalRows = 3000
	const keepRows = 500
	body := []byte(`{"model":"gpt-4o","usage":{"total_tokens":42}}`)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	seed := func(b *testing.B) *Store {
		b.Helper()
		s, err := Open(filepath.Join(b.TempDir(), "bench.sqlite3"))
		if err != nil {
			b.Fatal(err)
		}
		batch := make([]UsageRecordInput, 0, 250)
		for i := range totalRows {
			ts := base.Add(time.Duration(i) * time.Second)
			batch = append(batch, UsageRecordInput{
				Payload: body,
				Summary: UsageLogItem{RequestID: fmt.Sprintf("req-%05d", i), StartedAt: ts, TotalTokens: 42},
				EndedAt: ts,
			})
			if len(batch) == cap(batch) {
				if err := s.SaveUsageBatch(ctx, batch); err != nil {
					b.Fatal(err)
				}
				batch = batch[:0]
			}
		}
		if len(batch) > 0 {
			if err := s.SaveUsageBatch(ctx, batch); err != nil {
				b.Fatal(err)
			}
		}
		return s
	}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		s := seed(b)
		b.StartTimer()
		var state LogPruneState
		for {
			deleted, err := s.PruneLogBatchWithState(ctx, false, LogPrunePolicy{MaxRecords: keepRows}, &state)
			if err != nil {
				b.Fatal(err)
			}
			if deleted.Total() == 0 {
				break
			}
		}
		b.StopTimer()
		_ = s.Close()
	}
}
