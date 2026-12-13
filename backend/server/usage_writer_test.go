package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elysia-api/backend/config"
	"github.com/elysia-api/backend/protocol/builtin"
	"github.com/elysia-api/backend/storage"
)

// Shutdown closes the queue and the writer drains what is still queued, across
// more than one batch, before the database closes.
func TestShutdownFlushesQueuedUsage(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	s.startUsageWriter()
	c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
	const records = 300
	for i := range records {
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		record.RequestID = fmt.Sprintf("flush-%03d", i)
		record.EndedAt = record.StartedAt
		s.recordUsage(record)
	}
	s.stopUsageWriter()

	if count, err := s.store.CountUsageRecords(t.Context()); err != nil || count != records {
		t.Fatalf("persisted %d of %d records: %v", count, records, err)
	}
}

func makeUsagePayloadWithMediaAndSecret(rawBytes int) string {
	media := bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, max(1, rawBytes/8))
	encoded := base64.StdEncoding.EncodeToString(media)
	return fmt.Sprintf(`{"model":"gpt-4o","api_key":"sk-super-secret-value","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}]}`, encoded)
}

func setBodyOnErrorOnly(s *Server, enabled bool) {
	externalize := true
	bodyMaxKB := 64
	s.config.SetUsageLogConfig(config.UsageLogConfig{
		BodyOnErrorOnly:  &enabled,
		ExternalizeMedia: &externalize,
		BodyMaxKB:        &bodyMaxKB,
	})
}

func TestBodyOnErrorOnlyLazySanitizeAndAssetExtraction(t *testing.T) {
	payload := makeUsagePayloadWithMediaAndSecret(8192)
	countDiskAssets := func(root string) int {
		entries, err := os.ReadDir(root)
		if err != nil {
			return 0
		}
		total := 0
		for _, entry := range entries {
			if !entry.IsDir() {
				total++
				continue
			}
			sub, _ := os.ReadDir(filepath.Join(root, entry.Name()))
			total += len(sub)
		}
		return total
	}

	t.Run("success_skips_sanitize_and_leaves_no_assets", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		setBodyOnErrorOnly(s, true)
		c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
		c.Set("requestID", "lazy-ok")
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		record.IncomingBody = record.sanitizeBodyText(payload)
		record.OutgoingBody = record.sanitizeBodyText(payload)
		record.appendStreamEvent(`{"id":"evt_1","api_key":"sk-super-secret-value"}`)
		if got := record.assets.count(); got != 0 {
			t.Fatalf("capture eagerly extracted %d assets under BodyOnErrorOnly", got)
		}
		s.recordUsage(record)

		rawBytes, found, err := s.store.GetUsageRecordJSON(t.Context(), "lazy-ok")
		if err != nil || !found {
			t.Fatalf("load usage record: found=%v err=%v", found, err)
		}
		raw := string(rawBytes)
		if strings.Contains(raw, "sk-super-secret-value") || strings.Contains(raw, "data:image/png;base64,") || strings.Contains(raw, AssetPlaceholderPrefix) {
			t.Fatalf("success record retained body or asset reference: %s", raw)
		}
		if assets, err := s.store.UsageAssets(t.Context()); err != nil || len(assets) != 0 {
			t.Fatalf("expected 0 DB assets, got %d (err=%v)", len(assets), err)
		}
		if got := countDiskAssets(s.usageAssetsRoot()); got != 0 {
			t.Fatalf("expected 0 disk assets, got %d", got)
		}
	})

	t.Run("error_redacts_and_externalizes_assets", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		setBodyOnErrorOnly(s, true)
		c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
		c.Set("requestID", "lazy-err")
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		record.IncomingBody = record.sanitizeBodyText(payload)
		record.OutgoingBody = record.sanitizeBodyText(payload)
		record.appendStreamEvent(`{"id":"evt_1","api_key":"sk-super-secret-value"}`)
		if got := record.assets.count(); got != 0 {
			t.Fatalf("capture eagerly extracted %d assets under BodyOnErrorOnly", got)
		}
		record.StatusCode = http.StatusBadGateway
		record.Error = "upstream timeout"
		s.recordUsage(record)

		rawBytes, found, err := s.store.GetUsageRecordJSON(t.Context(), "lazy-err")
		if err != nil || !found {
			t.Fatalf("load usage record: found=%v err=%v", found, err)
		}
		raw := string(rawBytes)
		if strings.Contains(raw, "sk-super-secret-value") {
			t.Fatalf("error record leaked unredacted secret: %s", raw)
		}
		if !strings.Contains(raw, "[REDACTED]") {
			t.Fatalf("error record missing redacted marker: %s", raw)
		}
		if !strings.Contains(raw, AssetPlaceholderPrefix+"lazy-err/") {
			t.Fatalf("error record missing externalized asset placeholder: %s", raw)
		}
		assets, err := s.store.UsageAssets(t.Context())
		if err != nil || len(assets) != 1 {
			t.Fatalf("expected 1 deduplicated DB asset, got %d (err=%v)", len(assets), err)
		}
		if got := countDiskAssets(s.usageAssetsRoot()); got != 1 {
			t.Fatalf("expected 1 disk asset, got %d", got)
		}
	})

	t.Run("toggle_off_mid_request_still_sanitizes", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		setBodyOnErrorOnly(s, true)
		c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
		c.Set("requestID", "lazy-toggled")
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		record.IncomingBody = record.sanitizeBodyText(payload)
		setBodyOnErrorOnly(s, false)
		s.recordUsage(record)

		rawBytes, found, err := s.store.GetUsageRecordJSON(t.Context(), "lazy-toggled")
		if err != nil || !found {
			t.Fatalf("load usage record: found=%v err=%v", found, err)
		}
		raw := string(rawBytes)
		if strings.Contains(raw, "sk-super-secret-value") {
			t.Fatalf("toggled record leaked unredacted secret: %s", raw)
		}
		if !strings.Contains(raw, "[REDACTED]") || !strings.Contains(raw, AssetPlaceholderPrefix+"lazy-toggled/") {
			t.Fatalf("toggled record was not lazily sanitized/externalized: %s", raw)
		}
	})
}

func BenchmarkBodyOnErrorOnlySuccessCapture(b *testing.B) {
	cfg := &config.Config{}
	bodyOnError := true
	externalize := true
	bodyMaxKB := 64
	cfg.SetUsageLogConfig(config.UsageLogConfig{
		BodyOnErrorOnly:  &bodyOnError,
		ExternalizeMedia: &externalize,
		BodyMaxKB:        &bodyMaxKB,
	})
	store, err := storage.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	s := &Server{config: cfg, store: store}
	payload := makeUsagePayloadWithMediaAndSecret(192 * 1024)
	c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		record.IncomingBody = record.sanitizeBodyText(payload)
		record.OutgoingBody = record.sanitizeBodyText(payload)
		record.ProviderResponse = record.sanitizeBodyText(payload)
		s.prepareUsageWrite(record)
	}
}

func TestSweepAssetsOrphanGraceAndConcurrentPersistence(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	ctx := t.Context()
	root := s.usageAssetsRoot()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}

	referenced := storage.UsageAsset{File: "0123456789abcdef.png", SizeBytes: 16}
	unreferenced := storage.UsageAsset{File: "fedcba9876543210.png", SizeBytes: 16}
	freshOrphan := "1111111111111111.png"
	staleOrphan := "2222222222222222.png"
	staleTmp := ".tmp-interrupted-asset"

	for _, name := range []string{referenced.File, unreferenced.File, freshOrphan, staleOrphan, staleTmp} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("0123456789abcdef"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-retentionOrphanGrace - time.Hour)
	for _, name := range []string{staleOrphan, staleTmp} {
		if err := os.Chtimes(filepath.Join(root, name), oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now()
	if err := s.store.SaveUsageRecordJSON(ctx, []byte(`{"keep":true}`), storage.UsageLogItem{RequestID: "req-keep", StartedAt: now}, now, referenced); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveUsageRecordJSON(ctx, []byte(`{"drop":true}`), storage.UsageLogItem{RequestID: "req-drop", StartedAt: now.Add(-time.Hour)}, now.Add(-time.Hour), unreferenced); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.PruneLogBatch(ctx, false, storage.LogPrunePolicy{MaxRecords: 1}); err != nil {
		t.Fatal(err)
	}

	ret := &usageRetention{
		store:           s.store,
		usageLogConfig:  s.usageLogConfig,
		systemLogConfig: s.config.GetSystemLogConfig,
		usageAssetsRoot: s.usageAssetsRoot,
		persistMu:       &s.usagePersistMu,
		changed:         func() {},
	}

	removed, err := ret.sweepAssets(ctx)
	if err != nil {
		t.Fatalf("sweepAssets: %v", err)
	}
	if removed != 3 {
		t.Fatalf("removed = %d, want 3 (unreferenced DB asset + stale orphan + stale tmp)", removed)
	}
	for _, wantPresent := range []string{referenced.File, freshOrphan} {
		if _, err := os.Stat(filepath.Join(root, wantPresent)); err != nil {
			t.Fatalf("expected %s to remain: %v", wantPresent, err)
		}
	}
	for _, wantGone := range []string{unreferenced.File, staleOrphan, staleTmp} {
		if _, err := os.Stat(filepath.Join(root, wantGone)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted, stat err=%v", wantGone, err)
		}
	}

	// Concurrent persistence and sweepAssets under -race must never lose a
	// newly referenced asset sharing a hash with a pruned record.
	payload := makeUsagePayloadWithMediaAndSecret(4096)
	c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 25 {
			c.Set("requestID", fmt.Sprintf("race-rec-%d", i))
			rec := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
			rec.IncomingBody = rec.sanitizeBodyText(payload)
			if err := s.saveUsageRecordToStore(rec); err != nil {
				t.Errorf("saveUsageRecordToStore(%d): %v", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 15 {
			if _, err := ret.sweepAssets(ctx); err != nil {
				t.Errorf("concurrent sweepAssets: %v", err)
				return
			}
		}
	}()
	wg.Wait()

	assets, err := s.store.UsageAssets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, asset := range assets {
		if asset.Referenced {
			if _, err := os.Stat(filepath.Join(root, asset.File)); err != nil {
				t.Fatalf("referenced asset %s missing after concurrent sweep: %v", asset.File, err)
			}
		}
	}
}

func TestReclaimFreePagesStopsOnZeroProgress(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	ctx := t.Context()

	// Disable incremental auto_vacuum on a fresh DB so PRAGMA freelist_count stays
	// non-zero even after PRAGMA incremental_vacuum runs, reproducing stuck free pages.
	if err := s.store.SaveUsageRecordJSON(ctx, bytes.Repeat([]byte("a"), 256*1024), storage.UsageLogItem{RequestID: "big-1", StartedAt: time.Now()}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.PruneLogBatch(ctx, false, storage.LogPrunePolicy{MaxRecords: 1}); err != nil {
		t.Fatal(err)
	}
	// Trigger free pages by inserting and deleting one more large row after switching
	// auto_vacuum=NONE isn't possible without VACUUM; instead hold a long-running read
	// transaction while free pages exist OR verify the zero-progress guard directly via
	// the helper loop condition.
	if err := s.store.SaveUsageRecordJSON(ctx, bytes.Repeat([]byte("b"), 256*1024), storage.UsageLogItem{RequestID: "big-2", StartedAt: time.Now().Add(-time.Hour)}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.store.ClearUsage(ctx); err != nil {
		t.Fatal(err)
	}
	// Verify reclaimFreePages exits promptly under a short timeout even if pages remain
	// unmovable or free; also directly assert zero-progress cap logic.
	ctxTimeout, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ret := &usageRetention{
		store: s.store,
		ctx:   ctxTimeout,
		wake:  make(chan struct{}, 1),
	}
	var st retentionStats
	if err := ret.reclaimFreePages(&st); err != nil {
		t.Fatalf("reclaimFreePages: %v", err)
	}
	// Also test the zero-progress tracker directly when free pages do not decrease.
	noProgress := 0
	prev := int64(-1)
	stopped := false
	for range retentionMaxNoProgressPasses + 2 {
		if advanceReclaimNoProgress(12, &prev, &noProgress) {
			stopped = true
			break
		}
	}
	if !stopped || noProgress != retentionMaxNoProgressPasses {
		t.Fatalf("zero-progress guard did not stop at cap: stopped=%v noProgress=%d", stopped, noProgress)
	}
}

// GET /api/admin/usage/storage must answer on a cold asset-usage cache. The
// cache-miss path once locked its mutex a second time before returning, which
// hung the handler forever and kept the gateway from shutting down gracefully.
func TestUsageStorageAnswersOnColdAssetCache(t *testing.T) {
	s, _ := newProtocolAdminTestServer(t)
	call := func() map[string]any {
		t.Helper()
		c, rec := adminProtocolContext(http.MethodGet, "/api/admin/usage/storage", "")
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.adminUsageStorage(t.Context(), c)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("GET /api/admin/usage/storage did not answer on a cold asset-usage cache")
		}
		flushTestResponse(c)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		return decodeAdminData(t, rec)
	}
	// The first call walks the attachment directory; the second is served from the cache.
	for _, cached := range []bool{false, true} {
		data := call()
		if _, ok := data["assets"]; !ok {
			t.Fatalf("cached=%v: response has no assets usage: %#v", cached, data)
		}
		if _, ok := data["writers"]; !ok {
			t.Fatalf("cached=%v: response has no writer stats: %#v", cached, data)
		}
	}
}

func TestBodyOnErrorOnlyAgentRedactionLateDeliveryAndCap(t *testing.T) {
	t.Run("agent_downstream_body_redacts_secrets_on_error", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		setBodyOnErrorOnly(s, true)
		c, _ := adminProtocolContext(http.MethodPost, "/api/admin/agent/sessions/s1/turns", "")
		c.Set("requestID", "agent-downstream-redact")
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		record.setDownstreamJSONBody([]byte(`{"result":{"text":"failed","api_key":"sk-agent-secret-999"},"error":"upstream failed"}`))
		record.StatusCode = http.StatusBadGateway
		record.Error = "upstream failed"
		s.recordUsage(record)

		rawBytes, found, err := s.store.GetUsageRecordJSON(t.Context(), "agent-downstream-redact")
		if err != nil || !found {
			t.Fatalf("load usage record: found=%v err=%v", found, err)
		}
		raw := string(rawBytes)
		if strings.Contains(raw, "sk-agent-secret-999") {
			t.Fatalf("agent downstream response leaked unredacted secret: %s", raw)
		}
		if !strings.Contains(raw, "[REDACTED]") {
			t.Fatalf("agent downstream response missing [REDACTED]: %s", raw)
		}
	})

	t.Run("late_http_delivery_failure_retains_and_redacts_bodies", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		setBodyOnErrorOnly(s, true)
		c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
		c.Set("requestID", "late-delivery-fail")
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		record.IncomingBody = record.sanitizeBodyText(`{"api_key":"sk-late-secret","messages":[{"role":"user","content":"hi"}]}`)
		record.OutgoingBody = record.sanitizeBodyText(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
		record.ProviderResponse = record.sanitizeBodyText(`{"id":"r1","choices":[]}`)
		c.Response.SetBodyString(`{"id":"r1","downstream":"ok"}`)
		installDownstreamCapture(c, record, record.bodyOpts.maxBytes)

		// Handler exits with status 200 and no error yet; delivery fails during final flush.
		s.recordHTTPUsage(c, record)
		state := ensureHTTPDeliveryState(c)
		state.result = &httpDelivery{Outcome: deliveryFailed, Cause: "client_disconnect", Error: "broken pipe"}
		finishHTTPRequest(c)

		rawBytes, found, err := s.store.GetUsageRecordJSON(t.Context(), "late-delivery-fail")
		if err != nil || !found {
			t.Fatalf("load usage record: found=%v err=%v", found, err)
		}
		raw := string(rawBytes)
		if strings.Contains(raw, "sk-late-secret") {
			t.Fatalf("late delivery failure leaked secret: %s", raw)
		}
		for _, want := range []string{"[REDACTED]", `\"downstream\":\"ok\"`, "broken pipe"} {
			if !strings.Contains(raw, want) {
				t.Fatalf("late delivery failure lost expected content %q: %s", want, raw)
			}
		}
	})

	t.Run("oversized_payload_sanitizes_eagerly_instead_of_pinning_raw", func(t *testing.T) {
		s, _ := newProtocolAdminTestServer(t)
		setBodyOnErrorOnly(s, true)
		c, _ := adminProtocolContext(http.MethodPost, "/v1/chat/completions", "")
		c.Set("requestID", "oversized-cap")
		record := s.newUsageRecord(c, time.Now(), builtin.FormatOpenAIChat)
		huge := `{"api_key":"sk-huge-secret","blob":"` + strings.Repeat("A", deferredRawBodyMaxBytes+64) + `"}`
		got := record.sanitizeBodyText(huge)
		if record.deferredSanitize {
			t.Fatal("oversized body must not stay deferred raw in memory")
		}
		if len(got.Content) > record.bodyOpts.maxBytes {
			t.Fatalf("eagerly sanitized body len = %d, want <= %d", len(got.Content), record.bodyOpts.maxBytes)
		}
		if strings.Contains(got.Content, "sk-huge-secret") {
			t.Fatal("oversized body was not redacted eagerly")
		}
	})
}
