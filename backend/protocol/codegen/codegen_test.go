package codegen

import (
	"go/format"
	"strings"
	"testing"

	"github.com/elysia-api/backend/protocol/native"
)

func TestGenerateCodecFromIRForOpenAIChatAndCustomProtocol(t *testing.T) {
	// 1. OpenAI-Chat structural kernel
	src, err := GenerateCodecFromIR(native.CompiledIR{
		Metadata: native.PackageMetadata{
			PackageHash: "abc123def456",
			ProtocolID:  "openai-chat-completions",
		},
		Kernel:             native.KernelOpenAIChat,
		ContinuationMarker: "elysia_continuation",
		OpenAIChatStream: native.OpenAIChatStreamConfig{
			DecodeSlotResponse: 0, DecodeSlotModel: 1, DecodeSlotStarted: 2, DecodeSlotCreated: 3,
		},
	}, "builtin")
	if err != nil {
		t.Fatalf("GenerateCodecFromIR(OpenAIChat) failed: %v", err)
	}
	formatted, err := format.Source(src)
	if err != nil {
		t.Fatalf("generated OpenAIChat source failed gofmt: %v", err)
	}
	if !strings.Contains(string(formatted), `"abc123def456"`) || !strings.Contains(string(formatted), `NativeDecodeOpenAIChatRequest`) {
		t.Fatalf("unexpected OpenAIChat output:\n%s", string(formatted))
	}

	// 2. Arbitrary user-authored custom protocol via generic IR -> Go emitter!
	customSrc, err := GenerateCodecFromIR(native.CompiledIR{
		Metadata: native.PackageMetadata{
			PackageHash: "custom998877",
			ProtocolID:  "acme-prompt-v1",
		},
		Kernel: native.KernelGeneric,
		Request: native.RequestIR{
			Supported:      true,
			ModelKey:       "model_id",
			PromptKey:      "prompt",
			PromptRole:     `"user"`,
			RequiredKeys:   []string{"model_id", "prompt"},
			StaticLiterals: map[string]string{"version": `"v1"`},
			CanSpliceModel: true,
			PreserveNative: true,
			Fields: []native.RequestFieldSpec{
				{WireKey: "model_id", Type: native.FieldString, Required: true, TargetSlot: "model"},
				{WireKey: "prompt", Type: native.FieldString, Required: true, TargetSlot: "prompt"},
				{WireKey: "temp", Type: native.FieldNumber, TargetSlot: "param", ParamName: "temperature"},
			},
		},
		Response: native.ResponseIR{
			Supported:      true,
			IDKey:          "resp_id",
			ModelKey:       "model_id",
			TextKey:        "reply",
			StatusStatic:   `"completed"`,
			RequiredKeys:   []string{"resp_id", "model_id", "reply"},
			StaticLiterals: map[string]string{"kind": `"reply"`},
			AllowUnknown:   true,
			CanSpliceModel: true,
			PreserveNative: true,
		},
	}, "custompkg")
	if err != nil {
		t.Fatalf("GenerateCodecFromIR(custom) failed: %v", err)
	}
	customFormatted, err := format.Source(customSrc)
	if err != nil {
		t.Fatalf("generated custom source failed gofmt: %v", err)
	}
	text := string(customFormatted)
	for _, want := range []string{
		`package custompkg`,
		`"custom998877"`,
		`NativeDecodeGenericRequest`,
		`NativeEncodeGenericRequest`,
		`NativeDecodeGenericResponse`,
		`NativeEncodeGenericResponse`,
		`Fields: []native.RequestFieldSpec`,
		`StaticLiterals: map[string]string`,
		`RequiredKeys: []string{"resp_id", "model_id", "reply"}`,
		`AllowUnknown:   true`,
		`"model_id"`,
		`"prompt"`,
		`"reply"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in generated custom codec:\n%s", want, text)
		}
	}
}
