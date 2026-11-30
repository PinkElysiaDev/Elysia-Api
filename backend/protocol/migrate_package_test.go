package protocol

import (
	"errors"
	"testing"
)

// MigratePackage rewrites schema 4 / DSL 2 only. Anything it cannot migrate is
// rejected at its authored path and never runs through a legacy fallback.
func TestMigratePackageRejectsWithoutFallback(t *testing.T) {
	compiler, err := NewCompiler(DefaultLimits(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		mutate   func(*ProtocolPackage)
		wantPath string
	}{
		{"schema 4 with DSL 3", func(document *ProtocolPackage) { document.SchemaVersion = legacyPackageSchemaVersion }, "/mapping/dslVersion"},
		{"migrated form does not compile", func(document *ProtocolPackage) {
			document.SchemaVersion, document.Mapping.DSLVersion = legacyPackageSchemaVersion, legacyDSLVersion
			direction := document.Mapping.Directions[DecodeRequest]
			direction.Program.Fields["content"] = Expression{Op: "unknown"}
			document.Mapping.Directions[DecodeRequest] = direction
		}, "/mapping/directions/decode_request/program/fields/content"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			document := testDefinition("legacy", "model", "turns", "tools", "answer")
			test.mutate(&document)
			migrated, receipt, err := compiler.MigratePackage(mustTestValue(t, document))
			var failure *ConversionError
			if !errors.As(err, &failure) || len(failure.Issues) == 0 || receipt != nil || !migrated.IsZero() {
				t.Fatalf("migration result = %v %v %v, want a located rejection", migrated, receipt, err)
			}
			if issue := failure.Issues[0]; issue.Path != test.wantPath || issue.Severity != SeverityError {
				t.Fatalf("issue = %+v, want an error at %s", issue, test.wantPath)
			}
		})
	}

	document := testDefinition("current", "model", "turns", "tools", "answer")
	raw := mustTestValue(t, document)
	if migrated, receipt, err := compiler.MigratePackage(raw); err != nil || receipt != nil || string(migrated.Bytes()) != string(raw.Bytes()) {
		t.Fatalf("current package was touched: %v %v", receipt, err)
	}
}

func mustTestValue(t *testing.T, document ProtocolPackage) Value {
	t.Helper()
	value, err := EncodeValue(document)
	if err != nil {
		t.Fatal(err)
	}
	return value
}
