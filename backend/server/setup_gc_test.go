package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
)

// tightenSetupGC changes GC settings for the whole process. Only the process
// start may reach it: initializeProtocolRuntime is its one caller and New is
// the only place that calls that, so no serving handler can throttle in-flight
// gateway requests, not even the manual repair reload.
func TestSetupGCTighteningStaysOutsideServingHandlers(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var callers, loaders []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(function.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				callee := ""
				switch fun := call.Fun.(type) {
				case *ast.Ident:
					callee = fun.Name
				case *ast.SelectorExpr:
					callee = fun.Sel.Name
				}
				switch callee {
				case "tightenSetupGC":
					callers = append(callers, function.Name.Name)
				case "initializeProtocolRuntime":
					loaders = append(loaders, function.Name.Name)
				}
				return true
			})
		}
	}
	slices.Sort(callers)
	if want := []string{"initializeProtocolRuntime"}; !slices.Equal(callers, want) {
		t.Fatalf("tightenSetupGC callers = %v, want %v", callers, want)
	}
	slices.Sort(loaders)
	if want := []string{"New"}; !slices.Equal(loaders, want) {
		t.Fatalf("initializeProtocolRuntime callers = %v, want %v", loaders, want)
	}
}
