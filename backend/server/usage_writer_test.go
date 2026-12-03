package server

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func TestBodyOnErrorOnlyLazySanitizeAndAssetExtraction(t *testing.T) {
	payload := makeUsagePayloadWithMediaAndSecret(8192)
	setBodyOnErrorOnly := func(s *Server, enabled bool) {
		externalize := true
		bodyMaxKB := 64
		s.config.SetUsageLogConfig(config.UsageLogConfig{
			BodyOnErrorOnly:  &enabled,
			ExternalizeMedia: &externalize,
			BodyMaxKB:        &bodyMaxKB,
		})
	}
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
