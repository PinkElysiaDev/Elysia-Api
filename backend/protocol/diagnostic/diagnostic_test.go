package diagnostic

import (
	"errors"
	"testing"
)

func TestDiagnosticSinkAndErrors(t *testing.T) {
	var sink DiagnosticSink
	warn := ConversionIssue{Code: ConversionDegraded, Severity: SeverityWarning, Path: "/a", Reason: "warn"}
	sink.Add(warn)
	sink.Add(warn)
	if len(sink.Issues()) != 1 {
		t.Fatalf("expected deduplicated warning, got %d", len(sink.Issues()))
	}
	if err := IssuesError(sink.Issues()); err != nil {
		t.Fatalf("warning should not produce blocking error: %v", err)
	}
	root := errors.New("root cause")
	ce := &ConversionError{
		Cause:  root,
		Issues: []ConversionIssue{{Code: InvalidInput, Severity: SeverityError, Path: "/x", Reason: "bad"}},
	}
	if !errors.Is(ce, root) {
		t.Fatalf("expected Unwrap to match cause")
	}
	var buf [32]byte
	p := Path(buf[:0]).Suffix("/content").Index(2).Suffix("/text")
	if p.String() != "/content/2/text" {
		t.Fatalf("unexpected path %q", p.String())
	}
}
