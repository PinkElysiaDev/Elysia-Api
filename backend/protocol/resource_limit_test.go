package protocol

import (
	"errors"
	"strings"
	"testing"
)

// 包声明的三个限额在恰好达到时通过、少一个单位时以精确的观测值拒绝；
// 包级的字节限额经 DecodeRequest 解码时以 mapping_input 域报告。
func TestProtocolResourceLimitBoundaries(t *testing.T) {
	// 92 字节、22 个 JSON 记号（含键名与闭括号）、最深 5 层。
	const raw = `{"m":"x","h":[{"kind":"message","speaker":"user","parts":[{"kind":"text","payload":"hi"}]}]}`
	value, err := ParseValue([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		limits Limits
		want   *ResourceLimitError
	}{
		{"bytes at the limit", Limits{BufferBytes: 92, Nodes: 100, Depth: 10}, nil},
		{"bytes one under", Limits{BufferBytes: 91, Nodes: 100, Depth: 10}, &ResourceLimitError{Domain: "wire", Metric: "bytes", Limit: 91, Observed: 92, Path: "/"}},
		{"nodes at the limit", Limits{BufferBytes: 100, Nodes: 22, Depth: 10}, nil},
		{"nodes one under", Limits{BufferBytes: 100, Nodes: 21, Depth: 10}, &ResourceLimitError{Domain: "wire", Metric: "nodes", Limit: 21, Observed: 22, Path: "/"}},
		{"depth at the limit", Limits{BufferBytes: 100, Nodes: 100, Depth: 5}, nil},
		{"depth one under", Limits{BufferBytes: 100, Nodes: 100, Depth: 4}, &ResourceLimitError{Domain: "wire", Metric: "depth", Limit: 4, Observed: 5, Path: "/"}},
	} {
		err := checkValueLimits(value, test.limits)
		var failure *ResourceLimitError
		if errors.As(err, &failure) != (test.want != nil) || test.want != nil && *failure != *test.want {
			t.Fatalf("%s: got %v (%+v), want %v", test.name, err, failure, test.want)
		}
	}

	for _, test := range []struct {
		name   string
		bytes  int
		wantOK bool
	}{
		{"at the limit", 92, true},
		{"one under", 91, false},
	} {
		definition := testDefinition("limits", "m", "h", "f", "r")
		limits := DefaultLimits()
		limits.BufferBytes, limits.Nodes, limits.Depth = test.bytes, 100, 10
		definition.Mapping.Limits = &limits
		_, err := compileTestDefinition(t, definition).DecodeRequest(t.Context(), []byte(raw), EvaluationContext{})
		var failure *ResourceLimitError
		if test.wantOK {
			if err != nil {
				t.Fatalf("DecodeRequest under the limit: %v", err)
			}
			continue
		}
		if want := (ResourceLimitError{Domain: "mapping_input", Metric: "bytes", Limit: 91, Observed: 92, Path: "/"}); !errors.As(err, &failure) || *failure != want {
			t.Fatalf("DecodeRequest one byte under: %v (%+v), want %v", err, failure, &want)
		}
	}
}

// 协议包源码有自己的节点预算：120,000 个记号的包按默认限额可以解析，超过
// 250,000 仍以精确的观测值拒绝；显式传入限额的调用方按自己的限额。
func TestPackageSourceNodeBudget(t *testing.T) {
	own := DefaultLimits()
	own.BufferBytes++
	for _, test := range []struct {
		name   string
		ones   int
		limits Limits
		want   *ResourceLimitError
	}{
		{"between the runtime and package budgets", 120000, DefaultLimits(), nil},
		{"over the package budget", 250000, DefaultLimits(), &ResourceLimitError{Domain: "wire", Metric: "nodes", Limit: PackageSourceMaxNodes, Observed: PackageSourceMaxNodes + 1, Path: "/"}},
		{"caller's own limits", 120000, own, &ResourceLimitError{Domain: "wire", Metric: "nodes", Limit: 100000, Observed: 100001, Path: "/"}},
	} {
		pad := strings.Repeat("1,", test.ones-1) + "1"
		jsource := `{"schemaVersion":5,"spec":{"id":"budget","pad":[` + pad + `]},"mapping":{}}`
		_, err := decodeProtocolPackage([]byte(jsource), test.limits)
		var failure *ResourceLimitError
		if errors.As(err, &failure) != (test.want != nil) || test.want != nil && *failure != *test.want {
			t.Fatalf("%s: decodeProtocolPackage got %v (%+v), want %v", test.name, err, failure, test.want)
		}
		spec, specErr := ParseValueText(`{"id":"budget","pad":[` + pad + `]}`)
		if specErr != nil {
			t.Fatal(specErr)
		}
		mapping, _ := ParseValueText(`{}`)
		err = checkProtocolSourceLimits(spec, mapping, test.limits)
		if errors.As(err, &failure) != (test.want != nil) || test.want != nil && *failure != *test.want {
			t.Fatalf("%s: checkProtocolSourceLimits got %v (%+v), want %v", test.name, err, failure, test.want)
		}
	}
}
