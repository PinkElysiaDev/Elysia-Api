package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/elysia-api/backend/protocol/builtin"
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
