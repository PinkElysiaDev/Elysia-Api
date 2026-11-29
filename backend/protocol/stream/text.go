// Package stream provides stateful streaming primitives for incremental text
// prefix verification, bounded sequence deduplication, and delivery coordinate
// range projection.
package stream

import (
	"bytes"
	"crypto/sha256"
	"encoding"
	"fmt"
	"hash"

	"github.com/elysia-api/backend/protocol/diagnostic"
)

const textTrackerScratchBytes = 256

type textTrackerScratch [textTrackerScratchBytes]byte

// TextTracker verifies cumulative snapshots against the prefix already sent.
// It retains a digest and byte count, not the entire forwarded text.
type TextTracker struct {
	digest  hash.Hash
	length  int
	scratch *textTrackerScratch
}

// Append records a delta without retaining its payload.
func (tracker *TextTracker) Append(delta string) {
	if tracker.digest == nil {
		tracker.digest = sha256.New()
		tracker.scratch = new(textTrackerScratch)
	}
	for offset := 0; offset < len(delta); {
		n := copy(tracker.scratch[:], delta[offset:])
		_, _ = tracker.digest.Write(tracker.scratch[:n])
		offset += n
	}
	// Retain neither the string nor its text in the owner-local workspace.
	clear(tracker.scratch[:])
	tracker.length += len(delta)
}

// Snapshot returns only a new suffix. An incompatible rewrite is an error;
// an append-only downstream cannot retract a prefix it has already received.
func (tracker *TextTracker) Snapshot(snapshot string) (string, error) {
	delta, err := tracker.SnapshotSuffix(snapshot)
	if err == nil {
		tracker.Append(delta)
	}
	return delta, err
}

// SnapshotSuffix checks the existing digest without advancing it. A staged
// mapping appends only when the complete event has succeeded.
func (tracker *TextTracker) SnapshotSuffix(snapshot string) (string, error) {
	if len(snapshot) < tracker.length {
		return "", Issue(diagnostic.UpstreamContractViolation, "snapshot", "cumulative content shortened an already forwarded prefix")
	}
	if tracker.length > 0 {
		prefix := sha256.Sum256([]byte(snapshot[:tracker.length]))
		matches := bytes.Equal(prefix[:], tracker.digest.Sum(tracker.scratch[:0]))
		clear(tracker.scratch[:])
		if !matches {
			return "", Issue(diagnostic.UpstreamContractViolation, "snapshot", "cumulative content rewrote an already forwarded prefix")
		}
	}
	return snapshot[tracker.length:], nil
}

// Length reports the number of bytes already forwarded.
func (tracker *TextTracker) Length() int { return tracker.length }

// Clone returns an independent copy of tracker's running digest and byte count.
func (tracker *TextTracker) Clone() (*TextTracker, error) {
	copy := &TextTracker{}
	if tracker == nil || tracker.digest == nil {
		return copy, nil
	}
	encoded, err := tracker.digest.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return nil, err
	}
	copy.digest = sha256.New()
	if err := copy.digest.(encoding.BinaryUnmarshaler).UnmarshalBinary(encoded); err != nil {
		return nil, err
	}
	copy.length = tracker.length
	copy.scratch = new(textTrackerScratch)
	return copy, nil
}

// Issue constructs a structured stream ConversionError.
func Issue(code diagnostic.IssueCode, path, reason string) error {
	return &diagnostic.ConversionError{Issues: []diagnostic.ConversionIssue{{
		Code: code, Severity: diagnostic.SeverityError, Direction: diagnostic.DecodeEvent, Stage: "stream",
		Path: path, Reason: reason, Suggestion: fmt.Sprintf("correct the upstream stream or declared %s rule", path),
	}}}
}
