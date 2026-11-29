package codegen

import (
	"go/format"
	"strings"
	"testing"

	"github.com/elysia-api/backend/protocol"
)

func TestGenerateCodecFileFormatsCleanly(t *testing.T) {
	src, err := GenerateCodecFile(protocol.NativePackageMetadata{
		PackageHash: "abc123def456",
		ProtocolID:  "openai-chat-completions",
		DecodeEventSlots: map[string]int{
			"response": 0, "model": 1, "started": 2, "created": 3,
		},
		DecodeEventIndexes:   map[string]int{"items": 0},
		DecodeStreamNS:       map[string]int{"choice_content": 0},
		DecodeStreamEntities: map[string]int{"content": 0},
		EncodeEventSlots: map[string]int{
			"attributes": 0, "hasFailed": 1, "hasGlobalMetadata": 2, "hasStarted": 3, "model": 4, "response": 5,
		},
		EncodeEventIndexes:   map[string]int{"targetItems": 0},
		EncodeStreamNS:       map[string]int{"choice_content": 0},
		EncodeStreamEntities: map[string]int{"content": 0},
	})
	if err != nil {
		t.Fatalf("GenerateCodecFile failed: %v", err)
	}
	formatted, err := format.Source(src)
	if err != nil {
		t.Fatalf("generated source failed gofmt: %v", err)
	}
	if !strings.Contains(string(formatted), `"abc123def456"`) {
		t.Fatalf("expected pinned PackageHash in output:\n%s", string(formatted))
	}
}
